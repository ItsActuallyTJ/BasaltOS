package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestVersionOrder(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want int
	}{
		{"0.4.0", "0.3.0", 1}, {"0.10.0", "0.9.9", 1}, {"v0.4.0", "0.4.0", 0}, {"0.4.0", "0.4.0-rc1", 1},
		{"0.4.0-rc2", "0.4.0-rc1", 1}, {"0.4.0-rc10", "0.4.0-rc9", 1}, {"0.4.1-rc1", "0.4.0", 1}, {"1.0", "0.99.99", 1},
		{"0.4", "0.4.0", 0}, {"0.1.0-dev", "0.1.0", -1},
	} {
		if got := compareVersions(c.a, c.b); got != c.want {
			t.Errorf("%s vs %s: %d, want %d", c.a, c.b, got, c.want)
		}
		if got := compareVersions(c.b, c.a); got != -c.want {
			t.Errorf("%s vs %s: %d, want %d", c.b, c.a, got, -c.want)
		}
	}
}

func TestBuiltInKey(t *testing.T) {
	if _, err := parsePublicKey(updatePublicKey); err != nil {
		t.Fatal(err)
	}
}

func testKey(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return pub, priv
}

func fileFor(name string, b []byte) UpdateFile {
	h := sha256.Sum256(b)
	return UpdateFile{Name: name, Size: int64(len(b)), SHA256: hex.EncodeToString(h[:])}
}

func TestManifestSignature(t *testing.T) {
	pub, priv := testKey(t)
	m := UpdateManifest{Version: "0.4.0", Image: fileFor("i.zst", []byte("image")), Raw: fileFor("", []byte("raw")), Updater: fileFor("u.efi", []byte("updater"))}
	body, sig := signManifest(priv, m)
	if got, err := verifyManifest(pub, body, sig); err != nil || got.Version != "0.4.0" {
		t.Fatalf("good manifest: %v", err)
	}
	if _, err := verifyManifest(pub, bytes.Replace(body, []byte("0.4.0"), []byte("0.9.0"), 1), sig); err == nil {
		t.Error("a changed manifest was accepted")
	}
	other, _ := testKey(t)
	if _, err := verifyManifest(other, body, sig); err == nil {
		t.Error("another key was accepted")
	}
	m.Image.Name = "../../etc/x"
	body, sig = signManifest(priv, m)
	if _, err := verifyManifest(pub, body, sig); err == nil {
		t.Error("a file name with a path was accepted, even signed")
	}
}

// fakeGitHub serves a list of releases and their files, and can cut a
// download short once, to try resuming.
type fakeGitHub struct {
	mu       sync.Mutex
	files    map[string][]byte
	releases []map[string]any
	cutOnce  string // a file to break off halfway through, once
	ranges   []string
	listDown bool // the list of releases can't be had
}

func (g *fakeGitHub) add(tag string, draft, pre bool, files map[string][]byte) {
	var assets []map[string]any
	for n, b := range files {
		g.files[tag+"/"+n] = b
		assets = append(assets, map[string]any{"name": n, "browser_download_url": "https://github.test/" + tag + "/" + n})
	}
	g.releases = append(g.releases, map[string]any{"tag_name": tag, "draft": draft, "prerelease": pre, "html_url": "https://github.test/r/" + tag, "assets": assets})
}

func (g *fakeGitHub) RoundTrip(r *http.Request) (*http.Response, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	resp := func(code int, b []byte, h http.Header) (*http.Response, error) {
		if h == nil {
			h = http.Header{}
		}
		return &http.Response{StatusCode: code, Status: strconv.Itoa(code), Header: h, Body: io.NopCloser(bytes.NewReader(b)), Request: r}, nil
	}
	if r.URL.Host == "api.github.test" {
		if g.listDown {
			return resp(503, nil, nil)
		}
		b, _ := json.Marshal(g.releases)
		return resp(200, b, nil)
	}
	key := strings.TrimPrefix(r.URL.Path, "/")
	b, ok := g.files[key]
	if !ok {
		return resp(404, nil, nil)
	}
	if rg := r.Header.Get("Range"); rg != "" {
		g.ranges = append(g.ranges, rg)
		from, _ := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(rg, "bytes="), "-"))
		h := http.Header{"Content-Range": {fmt.Sprintf("bytes %d-%d/%d", from, len(b)-1, len(b))}}
		return resp(206, b[from:], h)
	}
	if g.cutOnce == key {
		g.cutOnce = ""
		return &http.Response{StatusCode: 200, Status: "200", Header: http.Header{}, Request: r,
			Body: io.NopCloser(io.MultiReader(bytes.NewReader(b[:len(b)/2]), errReader{}))}, nil
	}
	return resp(200, b, nil)
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("connection reset") }

// release makes the files of a signed release for version v.
func release(t *testing.T, priv ed25519.PrivateKey, v string) map[string][]byte {
	image := bytes.Repeat([]byte(v), 50000)
	updater := bytes.Repeat([]byte("efi"+v), 1000)
	m := UpdateManifest{Version: v, Image: fileFor("basaltos-"+v+".raw.zst", image), Raw: fileFor("", []byte("raw"+v)), Updater: fileFor("basaltos-"+v+"-updater.efi", updater)}
	body, sig := signManifest(priv, m)
	return map[string][]byte{manifestName: body, signatureName: sig, m.Image.Name: image, m.Updater.Name: updater}
}

func testUpdates(t *testing.T) (*Updates, *fakeGitHub, ed25519.PrivateKey, string) {
	pub, priv := testKey(t)
	a := testApp(t)
	g := &fakeGitHub{files: map[string][]byte{}}
	esp := t.TempDir()
	os.MkdirAll(filepath.Join(esp, "loader"), 0o755)
	os.WriteFile(filepath.Join(esp, "loader/loader.conf"), []byte("timeout 0\n"), 0o644)
	u := a.upd
	u.pub, u.keyErr = pub, nil
	u.releases = "https://api.github.test/releases"
	u.client.Transport = g
	u.esp = func(fn func(string) error) error { return fn(esp) }
	u.cfg.Dev = false
	return u, g, priv, esp
}

func waitState(t *testing.T, u *Updates, want string) UpdateView {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if v := u.view(); v.State == want {
			return v
		}
	}
	t.Fatalf("state %+v, want %s", u.view(), want)
	return UpdateView{}
}

func TestUpdateCheckDownloadInstall(t *testing.T) {
	u, g, priv, esp := testUpdates(t)
	g.add("v99.0.0", false, false, release(t, priv, "99.0.0"))
	g.add("v99.1.0", true, false, release(t, priv, "99.1.0"))         // a draft: never offered
	g.add("v99.2.0-rc1", false, true, release(t, priv, "99.2.0-rc1")) // a test version
	g.add("v0.0.1", false, false, release(t, priv, "0.0.1"))          // older
	other, otherPriv := testKey(t)
	_ = other
	g.add("v98.0.0", false, false, release(t, otherPriv, "98.0.0")) // signed by someone else, but older anyway

	ctx := context.Background()
	if err := u.check(ctx, true); err != nil {
		t.Fatal(err)
	}
	if v := u.view(); v.Available != "99.0.0" || v.Test || v.Page != "https://github.test/r/v99.0.0" || v.Problem != "" {
		t.Fatalf("offered %+v", v)
	}
	// Test versions on: the release candidate wins.
	u.setTest(true)
	u.check(ctx, true)
	if v := u.view(); v.Available != "99.2.0-rc1" || !v.Test {
		t.Fatalf("with test versions: %+v", v)
	}
	u.setTest(false)
	if v := u.view(); v.Available != "" {
		t.Errorf("test version still offered after switching off: %+v", v)
	}
	u.check(ctx, true)

	// The download breaks off once and carries on where it stopped.
	g.cutOnce = "v99.0.0/basaltos-99.0.0.raw.zst"
	u.download()
	if v := waitState(t, u, "idle"); !strings.Contains(v.Problem, "carries on") {
		t.Fatalf("interrupted: %+v", v)
	}
	u.download()
	waitState(t, u, "ready")
	if len(g.ranges) != 1 || g.ranges[0] != "bytes=150000-" {
		t.Errorf("resumed with %v", g.ranges)
	}
	img, _ := os.ReadFile(filepath.Join(u.dir, "basaltos-99.0.0.raw.zst"))
	if !bytes.Equal(img, g.files["v99.0.0/basaltos-99.0.0.raw.zst"]) {
		t.Fatal("the image on disk is wrong")
	}

	// A restart of the control service finds the finished download.
	u2 := newUpdates(u.cfg, u.store, func() error { return nil })
	u2.pub, u2.keyErr = u.pub, nil
	u2.resume()
	if v := u2.view(); v.State != "ready" || v.Available != "99.0.0" {
		t.Fatalf("after restart: %+v", v)
	}

	restarted := false
	u.restart = func() error { restarted = true; return nil }
	if err := u.install(); err != nil || !restarted {
		t.Fatalf("install: %v, restarted %v", err, restarted)
	}
	var p Payload
	b, _ := os.ReadFile(filepath.Join(u.dir, "apply.json"))
	json.Unmarshal(b, &p)
	raw := sha256.Sum256([]byte("raw99.0.0"))
	if p.Version != "99.0.0" || p.Image != "basaltos-99.0.0.raw.zst" || p.SHA256 != hex.EncodeToString(raw[:]) || p.Size != 9 {
		t.Errorf("instructions for the updater: %+v", p)
	}
	conf, _ := os.ReadFile(filepath.Join(esp, "loader/loader.conf"))
	entry, _ := os.ReadFile(filepath.Join(esp, "loader/entries", updateEntryID))
	efi, _ := os.ReadFile(filepath.Join(esp, updaterEFI))
	if string(conf) != "timeout 0\ndefault basalt-update*\n" || !strings.Contains(string(entry), "efi /"+updaterEFI) || !bytes.Equal(efi, g.files["v99.0.0/basaltos-99.0.0-updater.efi"]) {
		t.Errorf("boot partition: conf %q entry %q updater %d bytes", conf, entry, len(efi))
	}

	// If the PC comes back without having run the updater, the entry goes.
	u3 := newUpdates(u.cfg, u.store, func() error { return nil })
	u3.esp = u.esp
	u3.resume()
	if v := u3.view(); v.Result == nil || v.Result.OK || !strings.Contains(v.Result.Message, "without running") {
		t.Errorf("result %+v", v.Result)
	}
	conf, _ = os.ReadFile(filepath.Join(esp, "loader/loader.conf"))
	if string(conf) != "timeout 0\n" {
		t.Errorf("loader.conf not restored: %q", conf)
	}
	if _, err := os.Stat(filepath.Join(esp, "loader/entries", updateEntryID)); err == nil {
		t.Error("the entry was left")
	}
	if left, _ := os.ReadDir(u.dir); len(left) != 0 {
		t.Errorf("left behind: %v", left)
	}
}

func TestUpdateRefusals(t *testing.T) {
	u, g, priv, _ := testUpdates(t)
	ctx := context.Background()
	// Signed with another key: refused, and the person is told.
	_, otherPriv := testKey(t)
	g.add("v99.0.0", false, false, release(t, otherPriv, "99.0.0"))
	if err := u.check(ctx, true); err == nil || !strings.Contains(u.view().Problem, "signature") {
		t.Errorf("wrong key: %v %+v", err, u.view())
	}
	// A manifest naming a different version than its release.
	g.releases = nil
	files := release(t, priv, "99.0.0")
	g.add("v99.5.0", false, false, files)
	if err := u.check(ctx, true); err == nil {
		t.Error("a mismatched release was accepted")
	}
	// A release without the update files: told to use a USB stick.
	g.releases = nil
	g.add("v99.6.0", false, false, map[string][]byte{"basaltos-99.6.0-installer.iso": []byte("x")})
	if err := u.check(ctx, true); err == nil || !strings.Contains(err.Error(), "USB stick") {
		t.Errorf("no update files: %v", err)
	}
	// Nothing to install yet, and never in dev mode.
	if err := u.install(); err == nil {
		t.Error("installed nothing")
	}
	u.cfg.Dev = true
	if v := u.view(); v.CanInstall {
		t.Error("dev mode can install")
	}
	// A damaged download is thrown away.
	u.cfg.Dev = false
	g.releases = nil
	files = release(t, priv, "99.0.0")
	g.add("v99.0.0", false, false, files)
	u.check(ctx, true)
	g.files["v99.0.0/basaltos-99.0.0-updater.efi"] = []byte("tampered")
	u.download()
	if v := waitState(t, u, "idle"); !strings.Contains(v.Problem, "checksum") {
		t.Errorf("tampered: %+v", v)
	}
}

func TestUpdateResultShown(t *testing.T) {
	u, _, _, _ := testUpdates(t)
	os.MkdirAll(u.dir, 0o700)
	os.WriteFile(filepath.Join(u.dir, "result.json"), []byte(`{"version":"`+version+`","ok":true}`), 0o600)
	os.WriteFile(filepath.Join(u.dir, "big.raw.zst"), []byte("old"), 0o600)
	u.resume()
	if v := u.view(); v.Result == nil || !v.Result.OK {
		t.Errorf("result %+v", v.Result)
	}
	if left, _ := os.ReadDir(u.dir); len(left) != 0 {
		t.Errorf("left behind: %v", left)
	}
}

// The updater writes the system first and the boot files last, so an update
// cut short still starts the updater again.
func TestUpdateWritesSystemThenBoot(t *testing.T) {
	head := fakeGPT([2]int{64, 64}, [2]int{128, 128})
	img := append(head[:len(head):len(head)], bytes.Repeat([]byte{7}, 256*512-gptSize)...)
	for i := 64 * 512; i < 128*512; i++ {
		img[i] = 5 // the boot partition looks different
	}
	sum := sha256.Sum256(img)
	p := &Payload{Size: int64(len(img)), SHA256: hex.EncodeToString(sum[:])}
	disk := diskFile(t, 512*512, 9, fakeGPT([2]int{64, 64}, [2]int{128, 128}, [2]int{256, 256}))
	opens := 0
	open := func() (io.Reader, func(), error) {
		opens++
		if opens == 2 {
			return nil, nil, errors.New("power cut")
		}
		return bytes.NewReader(img), func() {}, nil
	}
	var ids []int
	setIDs := func(_ *os.File, _ []partition, which ...int) error { ids = append(ids, which...); return nil }
	started, err := writeUpdate(open, p, disk, setIDs, func(string, float64) {})
	if err == nil || !started {
		t.Fatalf("cut short: %v %v", started, err)
	}
	b, _ := os.ReadFile(disk.Name())
	if !bytes.Equal(b[128*512:256*512], img[128*512:256*512]) || b[64*512] != 9 || len(ids) != 1 || ids[0] != 1 {
		t.Fatalf("after the first pass: system written %v, boot untouched %v, ids %v", bytes.Equal(b[128*512:256*512], img[128*512:256*512]), b[64*512] == 9, ids)
	}
	opens, ids = 2, nil // the third open works
	if _, err := writeUpdate(open, p, disk, setIDs, func(string, float64) {}); err != nil {
		t.Fatal(err)
	}
	b, _ = os.ReadFile(disk.Name())
	if !bytes.Equal(b[64*512:256*512], img[64*512:]) || len(ids) != 2 || ids[0] != 1 || ids[1] != 0 {
		t.Errorf("after both passes: ids %v", ids)
	}
	for _, c := range b[256*512:] {
		if c != 9 {
			t.Fatal("the worlds were touched")
		}
	}
	// A disk laid out differently is refused before anything is written.
	other := diskFile(t, 512*512, 9, fakeGPT([2]int{64, 64}, [2]int{128, 100}, [2]int{256, 256}))
	opens = 0
	started, err = writeUpdate(func() (io.Reader, func(), error) { return bytes.NewReader(img), func() {}, nil }, p, other, setIDs, func(string, float64) {})
	if err == nil || started {
		t.Errorf("other layout: started %v, %v", started, err)
	}
}

func TestEFIString(t *testing.T) {
	b := []byte{6, 0, 0, 0}
	for _, c := range updateEntryID {
		b = append(b, byte(c), 0)
	}
	b = append(b, 0, 0)
	if got := efiString(b); got != updateEntryID {
		t.Errorf("got %q", got)
	}
	if efiString(nil) != "" {
		t.Error("empty")
	}
}

func TestPartitionOf(t *testing.T) {
	root := t.TempDir()
	disk := filepath.Join(root, "devices", "nvme0n1")
	for i, n := range []string{"nvme0n1p1", "nvme0n1p2", "nvme0n1p3"} {
		os.MkdirAll(filepath.Join(disk, n), 0o755)
		os.WriteFile(filepath.Join(disk, n, "partition"), []byte(strconv.Itoa(i+1)+"\n"), 0o644)
	}
	os.MkdirAll(filepath.Join(root, "class"), 0o755)
	os.Symlink(filepath.Join(disk, "nvme0n1p3"), filepath.Join(root, "class", "nvme0n1p3"))
	dev := filepath.Join(root, "nvme0n1p3")
	os.WriteFile(dev, nil, 0o644)
	link := filepath.Join(root, "basalt-data")
	os.Symlink(dev, link)
	old := sysBlock
	sysBlock = filepath.Join(root, "class")
	defer func() { sysBlock = old }()
	part, d, err := partitionOf(link, 1)
	if err != nil || part != "/dev/nvme0n1p1" || d != "/dev/nvme0n1" {
		t.Errorf("got %q %q %v", part, d, err)
	}
}

// Signing with a key the boxes don't know would publish an update nobody can
// install, so the release workflow stops instead.
func TestSignRefusesUnknownKey(t *testing.T) {
	_, priv := testKey(t)
	der, _ := x509.MarshalPKCS8PrivateKey(priv)
	t.Setenv("BASALT_UPDATE_KEY", string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})))
	dir := t.TempDir()
	f := filepath.Join(dir, "f")
	os.WriteFile(f, []byte("x"), 0o644)
	err := runUpdateSign([]string{"-version", "1.0.0", "-image", f, "-raw", f, "-updater", f, "-out", dir})
	if err == nil || !strings.Contains(err.Error(), "doesn't match") {
		t.Errorf("got %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, manifestName)); err == nil {
		t.Error("a manifest was written anyway")
	}
}

// A check can be a day old by the time someone presses Download, so it looks
// again, and a box two versions behind gets the newest in one go.
func TestDownloadTakesTheNewest(t *testing.T) {
	ctx := context.Background()
	t.Run("a newer release came out", func(t *testing.T) {
		u, g, priv, _ := testUpdates(t)
		g.add("v99.0.0", false, false, release(t, priv, "99.0.0"))
		u.check(ctx, false)
		g.add("v99.1.0", false, false, release(t, priv, "99.1.0"))
		if err := u.download(); err != nil {
			t.Fatal(err)
		}
		if v := waitState(t, u, "ready"); v.Available != "99.1.0" {
			t.Fatalf("downloaded %+v", v)
		}
		img, _ := os.ReadFile(filepath.Join(u.dir, "basaltos-99.1.0.raw.zst"))
		if !bytes.Equal(img, g.files["v99.1.0/basaltos-99.1.0.raw.zst"]) {
			t.Error("the newer image isn't on disk")
		}
	})
	t.Run("GitHub can't be reached", func(t *testing.T) {
		u, g, priv, _ := testUpdates(t)
		g.add("v99.0.0", false, false, release(t, priv, "99.0.0"))
		u.check(ctx, false)
		g.mu.Lock()
		g.listDown = true
		g.mu.Unlock()
		u.download()
		if v := waitState(t, u, "ready"); v.Available != "99.0.0" {
			t.Fatalf("downloaded %+v", v)
		}
	})
	t.Run("the release was withdrawn", func(t *testing.T) {
		u, g, priv, _ := testUpdates(t)
		g.add("v99.0.0", false, false, release(t, priv, "99.0.0"))
		u.check(ctx, false)
		g.mu.Lock()
		g.releases = nil
		g.mu.Unlock()
		u.download()
		if v := waitState(t, u, "idle"); v.Available != "" || !strings.Contains(v.Problem, "no longer offered") {
			t.Fatalf("after withdrawing: %+v", v)
		}
	})
}

// An update for machines of another kind is refused, even signed, and its
// description has its own name so boxes from earlier releases never look at
// it (#44).
func TestUpdateIsForThisArchitecture(t *testing.T) {
	pub, priv := testKey(t)
	m := UpdateManifest{Version: "0.8.0", Image: fileFor("i.zst", []byte("image")), Raw: fileFor("", []byte("raw")), Updater: fileFor("u.efi", []byte("updater"))}
	other := "arm64"
	if runtime.GOARCH == "arm64" {
		other = "amd64"
	}
	m.Arch = other
	body, sig := signManifest(priv, m)
	if _, err := verifyManifest(pub, body, sig); err == nil || !strings.Contains(err.Error(), other) {
		t.Errorf("an update for %s machines: %v", other, err)
	}
	m.Arch = runtime.GOARCH
	body, sig = signManifest(priv, m)
	if _, err := verifyManifest(pub, body, sig); err != nil {
		t.Errorf("one for this machine: %v", err)
	}
	if a, b := manifestFor("amd64"); a != manifestName || b != signatureName {
		t.Errorf("amd64 names changed: %s %s", a, b)
	}
	if a, _ := manifestFor("arm64"); a != "basaltos-update-arm64.json" {
		t.Errorf("arm64: %s", a)
	}
}
