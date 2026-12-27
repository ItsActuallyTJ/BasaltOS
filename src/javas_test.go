package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type tarEntry struct {
	name, body, link string
	mode             int64
	dir              bool
}

func makeTarGz(t *testing.T, entries ...tarEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(zw)
	for _, e := range entries {
		hd := &tar.Header{Name: e.name, Mode: 0o644, Size: int64(len(e.body)), Typeflag: tar.TypeReg}
		if e.mode != 0 {
			hd.Mode = e.mode
		}
		switch {
		case e.dir:
			hd.Typeflag, hd.Size, hd.Mode = tar.TypeDir, 0, 0o755
		case e.link != "":
			hd.Typeflag, hd.Linkname, hd.Size = tar.TypeSymlink, e.link, 0
		}
		if err := tw.WriteHeader(hd); err != nil {
			t.Fatal(err)
		}
		if hd.Typeflag == tar.TypeReg {
			tw.Write([]byte(e.body))
		}
	}
	tw.Close()
	zw.Close()
	return buf.Bytes()
}

// fakeAdoptium answers Adoptium's API for one version with archive, and
// serves the archive through the Manager's fetch, checking its checksum the
// way the real download does.
func fakeAdoptium(t *testing.T, m *Manager, major string, archive []byte, sum string) *int {
	t.Helper()
	asked := new(int)
	old := httpClient.Transport
	t.Cleanup(func() { httpClient.Transport = old })
	httpClient.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "api.adoptium.net" || !strings.Contains(r.URL.Path, "/assets/latest/"+major+"/hotspot") || r.URL.Query().Get("image_type") != "jre" {
			return nil, errors.New("unexpected request to " + r.URL.String())
		}
		*asked++
		var a adoptiumAsset
		a.Binary.Package.Link = "https://github.com/adoptium/temurin" + major + "-binaries/releases/download/x/OpenJDK.tar.gz"
		a.Binary.Package.Checksum = sum
		a.Binary.Package.Size = int64(len(archive))
		a.Binary.Package.Name = "OpenJDK.tar.gz"
		b, _ := json.Marshal([]adoptiumAsset{a})
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(b)), Header: http.Header{}}, nil
	})
	m.fetch = func(ctx context.Context, a *Artifact, path string, progress func(done, total int64)) error {
		got := sha256.Sum256(archive)
		if hex.EncodeToString(got[:]) != a.SHA256 {
			return errors.New("checksum mismatch")
		}
		progress(int64(len(archive)), int64(len(archive)))
		return os.WriteFile(path, archive, 0o644)
	}
	return asked
}

func sumOf(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }

func TestJavaIsDownloadedOnce(t *testing.T) {
	cfg := Config{DataDir: t.TempDir()}
	m := &Manager{cfg: cfg, javas: map[int]string{21: "/usr/lib/jvm/21/bin/java"}}
	archive := makeTarGz(t,
		tarEntry{name: "jdk8u412-b08-jre/", dir: true},
		tarEntry{name: "jdk8u412-b08-jre/release", body: "JAVA_VERSION=\"1.8.0_412\"\n"},
		tarEntry{name: "jdk8u412-b08-jre/bin/java", body: "#!/bin/sh\n", mode: 0o755},
		tarEntry{name: "jdk8u412-b08-jre/lib/rt.jar", body: "classes"},
		tarEntry{name: "jdk8u412-b08-jre/lib/same", link: "rt.jar"},
		tarEntry{name: "jdk8u412-b08-jre/lib/chain", link: "./same"},
		tarEntry{name: "jdk8u412-b08-jre/x", link: ".."},
		tarEntry{name: "jdk8u412-b08-jre/x/esc", body: "stays inside"},
		tarEntry{name: "jdk8u412-b08-jre/lib/away", link: "../../../etc/passwd"},
		tarEntry{name: "../outside", body: "no"},
		tarEntry{name: "/abs", body: "no"},
	)
	asked := fakeAdoptium(t, m, "8", archive, sumOf(archive))
	var said []string
	bin, major, err := m.javaFor(context.Background(), 8, func(s string) { said = append(said, s) })
	if err != nil {
		t.Fatal(err)
	}
	home8 := filepath.Join(cfg.DataDir, "java", "8-"+sumOf(archive)[:12])
	if major != 8 || bin != filepath.Join(home8, "bin", "java") {
		t.Fatalf("got %s, Java %d", bin, major)
	}
	if i, err := os.Stat(bin); err != nil || i.Mode().Perm() != 0o755 {
		t.Errorf("java binary: %v %v", i, err)
	}
	// Links become copies of the file they point at, so none is left to follow.
	for _, n := range []string{"same", "chain"} {
		p := filepath.Join(home8, "lib", n)
		if b, err := os.ReadFile(p); err != nil || string(b) != "classes" {
			t.Errorf("%s: %q %v", n, b, err)
		}
		if i, err := os.Lstat(p); err != nil || !i.Mode().IsRegular() {
			t.Errorf("%s is %v", n, i)
		}
	}
	if b, err := os.ReadFile(filepath.Join(home8, "x", "esc")); err != nil || string(b) != "stays inside" {
		t.Errorf("x/esc: %q %v", b, err)
	}
	for _, bad := range []string{filepath.Join(home8, "lib", "away"), filepath.Join(cfg.DataDir, "outside"), filepath.Join(cfg.DataDir, "java", "outside")} {
		if _, err := os.Lstat(bad); err == nil {
			t.Errorf("%s was unpacked", bad)
		}
	}
	if len(said) == 0 || !strings.Contains(said[0], "Java 8") {
		t.Errorf("console said %q", said)
	}
	// A second server needing Java 8 uses the one already here.
	if _, _, err := m.javaFor(context.Background(), 8, func(string) {}); err != nil || *asked != 1 {
		t.Errorf("asked Adoptium %d times: %v", *asked, err)
	}
	// And it's found again after a restart.
	if got := installedJavas(cfg)[8]; got != bin {
		t.Errorf("after a restart Java 8 is %q", got)
	}
	// Java 21 servers aren't moved onto it, and Java 17 is fetched for 1.17.
	if bin, _, _ := m.javaFor(context.Background(), 21, nil); bin != "/usr/lib/jvm/21/bin/java" {
		t.Errorf("a Java 21 server got %s", bin)
	}
	if !m.canRunJava(16) || m.canRunJava(26) {
		t.Error("canRunJava is wrong")
	}
	leftovers, _ := filepath.Glob(filepath.Join(cfg.DataDir, "java", ".*"))
	if len(leftovers) != 0 {
		t.Errorf("left behind %v", leftovers)
	}
}

func TestJavaDownloadsThatAreWrong(t *testing.T) {
	good := makeTarGz(t, tarEntry{name: "jdk/release", body: "JAVA_VERSION=\"17.0.11\"\n"}, tarEntry{name: "jdk/bin/java", body: "x", mode: 0o755})
	for _, c := range []struct {
		name    string
		archive []byte
		sum     string
		want    string
	}{
		{"wrong checksum", good, strings.Repeat("0", 64), "checksum"},
		{"another version", makeTarGz(t, tarEntry{name: "jdk/release", body: "JAVA_VERSION=\"21.0.3\"\n"}, tarEntry{name: "jdk/bin/java", body: "x"}), "", "not 17"},
		{"two folders", makeTarGz(t, tarEntry{name: "a/release", body: "JAVA_VERSION=\"17\"\n"}, tarEntry{name: "b/x", body: "x"}), "", "one Java folder"},
	} {
		t.Run(c.name, func(t *testing.T) {
			cfg := Config{DataDir: t.TempDir()}
			m := &Manager{cfg: cfg, javas: map[int]string{}}
			sum := c.sum
			if sum == "" {
				sum = sumOf(c.archive)
			}
			fakeAdoptium(t, m, "17", c.archive, sum)
			if _, _, err := m.javaFor(context.Background(), 16, func(string) {}); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("got %v, want %q", err, c.want)
			}
			if got, _ := filepath.Glob(filepath.Join(cfg.DataDir, "java", "17*")); len(got) != 0 {
				t.Error("a bad download was kept")
			}
			if len(m.javaList()) != 0 {
				t.Error("a bad download was used")
			}
		})
	}
}

// The game sees a downloaded Java read-only, and nothing else of /data.
func TestSandboxSeesOnlyItsJava(t *testing.T) {
	cfg := Config{DataDir: "/data", RunDir: "/run/basalt", GameUser: "minecraft"}
	s := &ServerConfig{ID: "s", MemoryMB: 1024, Kind: "paper"}
	args := strings.Join(serverCommand(cfg, s, "/data/java/8/bin/java").Args, " ")
	if !strings.Contains(args, "BindReadOnlyPaths=/data/java/8 ") || !strings.Contains(args, "TemporaryFileSystem=/data:ro") {
		t.Errorf("sandbox: %s", args)
	}
	args = strings.Join(serverCommand(cfg, s, "/usr/lib/jvm/java-21-openjdk-amd64/bin/java").Args, " ")
	if strings.Contains(args, "BindReadOnlyPaths") {
		t.Errorf("the image's own Java needs no bind: %s", args)
	}
	old := &ServerConfig{ID: "s", Kind: "forge", Version: "1.12.2", Loader: "14.23.5.2860"}
	if got := loaders["forge"].start(old); strings.Join(got, " ") != "-jar forge-1.12.2-14.23.5.2860.jar nogui" {
		t.Errorf("old Forge starts with %v", got)
	}
	if got := loaders["forge"].ready(&ServerConfig{Version: "1.20.1", Loader: "47.3.0"}); !strings.HasSuffix(got, "unix_args.txt") {
		t.Errorf("new Forge waits for %s", got)
	}
}

// A newer build of a downloaded Java replaces the old one for the next
// start, and the old folder stays until the server running from it stops
// (#140).
func TestDownloadedJavaIsKeptUpToDate(t *testing.T) {
	cfg := Config{DataDir: t.TempDir()}
	m := &Manager{cfg: cfg, javas: map[int]string{21: "/usr/lib/jvm/21/bin/java"}}
	build := func(rel string) []byte {
		return makeTarGz(t, tarEntry{name: rel + "-jre/release", body: "JAVA_VERSION=\"1.8.0_" + rel[len(rel)-3:] + "\"\n"},
			tarEntry{name: rel + "-jre/bin/java", body: "#!/bin/sh\n", mode: 0o755})
	}
	var release string
	var archive []byte
	down := false
	offer := func(rel string) { release, archive = rel, build(rel) }
	old := httpClient.Transport
	t.Cleanup(func() { httpClient.Transport = old })
	httpClient.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		if down || r.URL.Host != "api.adoptium.net" {
			return nil, errors.New("unreachable")
		}
		var a adoptiumAsset
		a.ReleaseName = release
		a.Binary.Package.Link = "https://github.com/adoptium/x/" + release + ".tar.gz"
		a.Binary.Package.Checksum = sumOf(archive)
		a.Binary.Package.Size = int64(len(archive))
		a.Binary.Package.Name = release + ".tar.gz"
		b, _ := json.Marshal([]adoptiumAsset{a})
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(b)), Header: http.Header{}}, nil
	})
	m.fetch = func(ctx context.Context, a *Artifact, path string, progress func(done, total int64)) error {
		if sumOf(archive) != a.SHA256 {
			return errors.New("checksum mismatch")
		}
		return os.WriteFile(path, archive, 0o644)
	}

	offer("jdk8u412-b08")
	running, _, err := m.javaFor(context.Background(), 8, func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	oldHome := filepath.Dir(filepath.Dir(running))
	if filepath.Base(oldHome) != "8-jdk8u412-b08" {
		t.Fatalf("first build in %s", oldHome)
	}

	// Nothing newer: nothing changes. Adoptium down: nothing changes either.
	m.refreshJavas(context.Background())
	down = true
	offer("jdk8u422-b05")
	m.refreshJavas(context.Background())
	if m.javaList()[8] != running {
		t.Fatal("a check that failed changed the Java")
	}

	// A newer build: the next start gets it, the running server keeps its own.
	down = false
	m.refreshJavas(context.Background())
	next, _, _ := m.javaFor(context.Background(), 8, func(string) {})
	if filepath.Base(filepath.Dir(filepath.Dir(next))) != "8-jdk8u422-b05" {
		t.Fatalf("after the update a start gets %s", next)
	}
	if _, err := os.Stat(running); err != nil {
		t.Fatal("the Java a running server uses was removed")
	}
	if got := installedJavas(cfg)[8]; got != next {
		t.Errorf("after a restart the box would use %s", got)
	}
	// Once that server stops, its old folder goes.
	m.doneJava(running)
	if _, err := os.Stat(oldHome); err == nil {
		t.Error("the old build stayed after nothing used it")
	}
	m.doneJava(next)
	if _, err := os.Stat(next); err != nil {
		t.Error("the current build was removed when its server stopped")
	}
}

// A box from 0.7.0 has its Java in a folder named just "8"; it's still used
// until a newer build comes.
func TestJavaFolderFromBefore(t *testing.T) {
	cfg := Config{DataDir: t.TempDir()}
	home := filepath.Join(javaDir(cfg), "8")
	os.MkdirAll(filepath.Join(home, "bin"), 0o755)
	os.WriteFile(filepath.Join(home, "release"), []byte("JAVA_VERSION=\"1.8.0_412\"\n"), 0o644)
	os.WriteFile(filepath.Join(home, "bin", "java"), []byte("x"), 0o755)
	if got := installedJavas(cfg)[8]; got != filepath.Join(home, "bin", "java") {
		t.Errorf("got %q", got)
	}
}
