package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeTarball is laid out like Tailscale's, with a few extra files.
func fakeTarball(t *testing.T, names ...string) ([]byte, string) {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, n := range names {
		body := []byte("#!/bin/sh\necho " + n + "\n")
		if err := tw.WriteHeader(&tar.Header{Name: "tailscale_1.106.6_amd64/" + n, Mode: 0o755, Size: int64(len(body)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		tw.Write(body)
	}
	tw.WriteHeader(&tar.Header{Name: "tailscale_1.106.6_amd64/link", Linkname: "/etc/passwd", Typeflag: tar.TypeSymlink})
	tw.Close()
	gz.Close()
	sum := sha256.Sum256(buf.Bytes())
	return buf.Bytes(), hex.EncodeToString(sum[:])
}

func TestUnpackTailscale(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	tgz, sum := fakeTarball(t, "tailscale", "tailscaled", "systemd/tailscaled.service")
	if err := unpackTailscale(bytes.NewReader(tgz), strings.Repeat("0", 64), bin); err == nil || !strings.Contains(err.Error(), "checksum") {
		t.Errorf("a wrong checksum gave %v", err)
	}
	if fileExists(bin) {
		t.Error("something was kept from a download that failed its checksum")
	}
	if err := unpackTailscale(bytes.NewReader(tgz), sum, bin); err != nil {
		t.Fatal(err)
	}
	l, _ := os.ReadDir(bin)
	var got []string
	for _, e := range l {
		got = append(got, e.Name())
	}
	if strings.Join(got, " ") != "tailscale tailscaled" {
		t.Errorf("kept %v", got)
	}
	if fi, _ := os.Stat(filepath.Join(bin, "tailscaled")); fi.Mode().Perm() != 0o755 {
		t.Errorf("mode %v", fi.Mode())
	}
	half, sum2 := fakeTarball(t, "tailscale")
	if err := unpackTailscale(bytes.NewReader(half), sum2, filepath.Join(dir, "bin2")); err == nil {
		t.Error("a download without tailscaled was accepted")
	}
}

type fakeTS struct {
	t       *testing.T
	calls   [][]string
	key     string // what the auth key file held during "up"
	state   string // BackendState that status reports
	upErr   string
	started int
}

func (f *fakeTS) cli(_ context.Context, args ...string) ([]byte, error) {
	f.calls = append(f.calls, args)
	switch args[0] {
	case "up":
		for _, a := range args {
			if p, ok := strings.CutPrefix(a, "--auth-key=file:"); ok {
				b, _ := os.ReadFile(p)
				f.key = string(b)
				if fi, err := os.Stat(p); err == nil && fi.Mode().Perm()&0o077 != 0 {
					f.t.Errorf("the key file can be read by others: %v", fi.Mode())
				}
			}
		}
		if f.upErr != "" {
			return []byte(f.upErr), errors.New("exit status 1")
		}
		f.state = "Running"
		return nil, nil
	case "status":
		if f.state == "" {
			return []byte("failed to connect to local tailscaled"), errors.New("exit status 1")
		}
		return []byte(`{"BackendState":"` + f.state + `","Self":{"HostName":"mc","DNSName":"mc.tail1234.ts.net.","TailscaleIPs":["100.121.210.28","fd7a:115c:a1e0::1"],"Online":true},"CurrentTailnet":{"Name":"tj@example.com"}}`), nil
	case "logout":
		f.state = "NeedsLogin"
		return nil, nil
	}
	return nil, errors.New("unexpected " + strings.Join(args, " "))
}

func fakeTailscale(t *testing.T) (*Tailscale, *fakeTS) {
	t.Helper()
	cfg := Config{DataDir: t.TempDir(), RunDir: t.TempDir()}
	st, err := openStore(filepath.Join(cfg.DataDir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	tgz, sum := fakeTarball(t, "tailscale", "tailscaled")
	f := &fakeTS{t: t}
	ts := newTailscale(cfg, st)
	ts.cli = f.cli
	ts.daemon = func() error { f.started++; return nil }
	ts.fetch = func(_ context.Context, u string) (io.ReadCloser, error) {
		var b string
		switch {
		case strings.HasSuffix(u, "?mode=json"):
			b = `{"Tarballs":{"amd64":"tailscale_1.106.6_amd64.tgz","arm64":"tailscale_1.106.6_arm64.tgz"}}`
		case strings.HasSuffix(u, ".tgz.sha256"):
			b = sum + "\n"
		case strings.HasSuffix(u, ".tgz"):
			return io.NopCloser(bytes.NewReader(tgz)), nil
		default:
			return nil, errors.New("unexpected " + u)
		}
		return io.NopCloser(strings.NewReader(b)), nil
	}
	return ts, f
}

func waitTailscale(t *testing.T, ts *Tailscale) TailscaleView {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if v := ts.status(); v.State != "working" {
			return v
		}
	}
	t.Fatal("joining never finished")
	return TailscaleView{}
}

func TestTailscaleJoinAndLeave(t *testing.T) {
	ts, f := fakeTailscale(t)
	if v := ts.status(); v.State != "off" {
		t.Errorf("before setup: %+v", v)
	}
	for _, bad := range [][2]string{{"hunter2", "mc"}, {"tskey-auth-k123 rm -rf", "mc"}, {"tskey-auth-kAAAAAAAAAAAA", "MC server"}, {"tskey-auth-kAAAAAAAAAAAA", "-mc"}} {
		if err := ts.join(bad[0], bad[1]); err == nil {
			t.Errorf("%q / %q was accepted", bad[0], bad[1])
		}
	}
	key := "tskey-auth-kXYZ123-ABCDEFGHIJKLMNOP"
	if err := ts.join(" "+key+" ", "MC"); err != nil {
		t.Fatal(err)
	}
	v := waitTailscale(t, ts)
	if v.State != "connected" || v.IPs[0] != "100.121.210.28" || v.DNSName != "mc.tail1234.ts.net" || v.Tailnet != "tj@example.com" || v.Error != "" {
		t.Errorf("got %+v", v)
	}
	if f.key != key || f.started != 1 {
		t.Errorf("key file held %q, started %d times", f.key, f.started)
	}
	up := strings.Join(f.calls[0], " ")
	for _, want := range []string{"--hostname=mc", "--netfilter-mode=off", "--accept-dns=false", "--accept-routes=false"} {
		if !strings.Contains(up, want) {
			t.Errorf("up lacks %s: %s", want, up)
		}
	}
	for _, c := range f.calls {
		if strings.Contains(strings.Join(c, " "), key) {
			t.Errorf("the key appeared in a command line: %v", c)
		}
	}
	if l, _ := filepath.Glob(filepath.Join(ts.cfg.RunDir, "tskey-*")); len(l) != 0 {
		t.Errorf("the key file was left behind: %v", l)
	}
	if s := ts.store.view().Tailscale; s == nil || !s.Enabled || s.Name != "mc" {
		t.Errorf("saved %+v", s)
	}
	b, _ := os.ReadFile(filepath.Join(ts.cfg.DataDir, "state.json"))
	if bytes.Contains(b, []byte("tskey")) {
		t.Error("the key was saved")
	}

	// Started again at boot, without a key.
	ts.resume()
	if f.started != 2 {
		t.Errorf("not resumed: %d", f.started)
	}

	if err := ts.leave(); err != nil {
		t.Fatal(err)
	}
	if v := ts.status(); v.State != "off" {
		t.Errorf("after leaving: %+v", v)
	}
	ts.resume()
	if f.started != 2 {
		t.Error("started at boot after leaving")
	}
}

func TestTailscaleProblems(t *testing.T) {
	ts, f := fakeTailscale(t)
	f.upErr = "backend error: invalid key: API key does not exist"
	if err := ts.join("tskey-auth-kXYZ123-ABCDEFGHIJKLMNOP", "mc"); err != nil {
		t.Fatal(err)
	}
	if v := waitTailscale(t, ts); v.State != "off" || !strings.Contains(v.Error, "didn't accept the key") {
		t.Errorf("got %+v", v)
	}
	if ts.store.view().Tailscale != nil {
		t.Error("saved as set up after a failed join")
	}

	// Signed out later, for example when the key expired.
	f.upErr = ""
	ts.join("tskey-auth-kXYZ123-ABCDEFGHIJKLMNOP", "mc")
	waitTailscale(t, ts)
	f.state = "NeedsLogin"
	if v := ts.status(); v.State != "needs-login" || !strings.Contains(v.Error, "Join again") {
		t.Errorf("got %+v", v)
	}
	f.state = ""
	if v := ts.status(); v.State != "offline" || !strings.Contains(v.Error, "isn't running") {
		t.Errorf("got %+v", v)
	}
}

func TestTailscaleDownloadChecked(t *testing.T) {
	ts, _ := fakeTailscale(t)
	inner := ts.fetch
	ts.fetch = func(ctx context.Context, u string) (io.ReadCloser, error) {
		if strings.HasSuffix(u, ".sha256") {
			return io.NopCloser(strings.NewReader(strings.Repeat("a", 64))), nil
		}
		return inner(ctx, u)
	}
	if err := ts.install(context.Background()); err == nil || !strings.Contains(err.Error(), "checksum") {
		t.Errorf("got %v", err)
	}
	ts.fetch = func(ctx context.Context, u string) (io.ReadCloser, error) {
		if strings.HasSuffix(u, "?mode=json") {
			return io.NopCloser(strings.NewReader(`{"Tarballs":{"amd64":"../../evil.tgz"}}`)), nil
		}
		return inner(ctx, u)
	}
	if err := ts.install(context.Background()); err == nil {
		t.Error("a strange file name was accepted")
	}
}

func TestTailscaledSandbox(t *testing.T) {
	got := strings.Join(tailscaledSandbox(Config{DataDir: "/data", RunDir: "/run/basalt"}, "/data/system/tailscale/state"), "\n")
	for _, want := range []string{"CapabilityBoundingSet=CAP_NET_ADMIN CAP_NET_RAW", "ProtectSystem=strict",
		"ReadWritePaths=/data/system/tailscale/state /run/basalt", "InaccessiblePaths=-/data/servers", "NoNewPrivileges=yes", "ProtectHome=yes"} {
		if !strings.Contains(got, want) {
			t.Errorf("tailscaled's sandbox lacks %s", want)
		}
	}
}
