package main

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

type zipItem struct {
	name, body string
	mode       os.FileMode
}

func writeZip(t *testing.T, path string, items []zipItem) {
	t.Helper()
	var buf bytes.Buffer
	z := zip.NewWriter(&buf)
	for _, it := range items {
		h := &zip.FileHeader{Name: it.name, Method: zip.Deflate}
		if it.mode != 0 {
			h.SetMode(it.mode)
		}
		w, err := z.CreateHeader(h)
		if err != nil {
			t.Fatal(err)
		}
		w.Write([]byte(it.body))
	}
	z.Close()
	os.MkdirAll(filepath.Dir(path), 0o755)
	if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

func tree(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	filepath.Walk(dir, func(p string, i os.FileInfo, err error) error {
		if err == nil && p != dir {
			rel, _ := filepath.Rel(dir, p)
			if i.IsDir() {
				rel += "/"
			}
			out = append(out, filepath.ToSlash(rel))
		}
		return nil
	})
	sort.Strings(out)
	return out
}

func TestUnpackZip(t *testing.T) {
	a := backupRig(t)
	dir := a.cfg.serverDir("s")
	writeZip(t, filepath.Join(dir, "uploads", "Pack.zip"), []zipItem{
		{name: "config/", mode: os.ModeDir | 0o755},
		{name: "config/a.toml", body: "a=1"},
		{name: `config\windows.txt`, body: "backslashes"},
		{name: "./dot/start.txt", body: "dot"},
		{name: "../escape.txt", body: "no"},
		{name: "/etc/cron.d/evil", body: "no"},
		{name: "config/../../up.txt", body: "no"},
		{name: "__MACOSX/._a.toml", body: "clutter"},
		{name: "link", body: "/etc/passwd", mode: os.ModeSymlink | 0o777},
		{name: ".basalt-sneaky", body: "no"},
	})
	f, _ := openFiles(a.cfg, "s")
	defer f.Close()
	got, err := f.unpack("uploads/Pack.zip")
	if err != nil {
		t.Fatal(err)
	}
	if got != "uploads/Pack" {
		t.Errorf("unpacked to %q", got)
	}
	// An absolute name lands inside the folder, as unzip does it.
	want := []string{"config/", "config/a.toml", "config/windows.txt", "dot/", "dot/start.txt", "etc/", "etc/cron.d/", "etc/cron.d/evil"}
	if g := tree(t, filepath.Join(dir, "uploads", "Pack")); strings.Join(g, " ") != strings.Join(want, " ") {
		t.Errorf("unpacked:\n got %v\nwant %v", g, want)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "uploads", "Pack", "config", "a.toml")); string(b) != "a=1" {
		t.Errorf("contents %q", b)
	}
	for _, p := range []string{filepath.Join(dir, "escape.txt"), filepath.Join(dir, "up.txt"), filepath.Join(filepath.Dir(dir), "escape.txt")} {
		if _, err := os.Stat(p); err == nil {
			t.Errorf("%s was written outside", p)
		}
	}
	// Never over what's there: a second unpack gets its own folder.
	if got, err := f.unpack("uploads/Pack.zip"); err != nil || got != "uploads/Pack (2)" {
		t.Errorf("second unpack: %q %v", got, err)
	}
	// Nothing half-written is left.
	for _, n := range tree(t, filepath.Join(dir, "uploads")) {
		if strings.Contains(n, tempPrefix) {
			t.Errorf("left behind %s", n)
		}
	}
}

func TestUnpackTarAndLimits(t *testing.T) {
	a := backupRig(t)
	dir := a.cfg.serverDir("s")
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	add := func(h *tar.Header, body string) {
		h.Size = int64(len(body))
		if h.Typeflag != tar.TypeReg {
			h.Size = 0
		}
		tw.WriteHeader(h)
		tw.Write([]byte(body))
	}
	add(&tar.Header{Name: "maps/", Typeflag: tar.TypeDir, Mode: 0o755}, "")
	add(&tar.Header{Name: "maps/one.dat", Typeflag: tar.TypeReg, Mode: 0o644}, "map")
	add(&tar.Header{Name: "maps/link", Typeflag: tar.TypeSymlink, Linkname: "/etc/shadow"}, "")
	add(&tar.Header{Name: "maps/hard", Typeflag: tar.TypeLink, Linkname: "maps/one.dat"}, "")
	add(&tar.Header{Name: "maps/dev", Typeflag: tar.TypeChar, Devmajor: 1, Devminor: 3}, "")
	tw.Close()
	gz.Close()
	os.WriteFile(filepath.Join(dir, "maps.tar.gz"), buf.Bytes(), 0o644)
	f, _ := openFiles(a.cfg, "s")
	defer f.Close()
	if got, err := f.unpack("maps.tar.gz"); err != nil || got != "maps" {
		t.Fatalf("%q %v", got, err)
	}
	if g := tree(t, filepath.Join(dir, "maps")); strings.Join(g, " ") != "maps/ maps/one.dat" {
		t.Errorf("tar unpacked %v", g)
	}

	// Too many entries is refused, and leaves nothing.
	old := maxArchiveEntries
	maxArchiveEntries = 3
	defer func() { maxArchiveEntries = old }()
	writeZip(t, filepath.Join(dir, "many.zip"), []zipItem{{name: "1"}, {name: "2"}, {name: "3"}, {name: "4"}})
	if _, err := f.unpack("many.zip"); err == nil || !strings.Contains(err.Error(), "more than 3 files") {
		t.Errorf("too many: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "many")); err == nil {
		t.Errorf("a refused archive left a folder")
	}
	// An archive planted as a link to outside is not followed.
	outside := filepath.Join(t.TempDir(), "x.zip")
	writeZip(t, outside, []zipItem{{name: "secret", body: "s"}})
	os.Symlink(outside, filepath.Join(dir, "planted.zip"))
	if _, err := f.unpack("planted.zip"); err == nil {
		t.Errorf("unpacked an archive through a link to outside")
	}
	if _, err := f.unpack("server.properties"); err == nil {
		t.Errorf("unpacked something that isn't an archive")
	}
}

func TestWorldIn(t *testing.T) {
	a := backupRig(t)
	dir := a.cfg.serverDir("s")
	f, _ := openFiles(a.cfg, "s")
	defer f.Close()
	for _, c := range []struct {
		items []zipItem
		root  string
		extra string
	}{
		{[]zipItem{{name: "My World/level.dat"}, {name: "My World/region/r.0.0.mca"}, {name: "My World/DIM-1/region/r.mca"}}, "My World", ""},
		{[]zipItem{{name: "level.dat"}, {name: "region/r.0.0.mca"}, {name: "datapacks/x/level.dat"}}, ".", ""},
		{[]zipItem{{name: "srv/world/level.dat"}, {name: "srv/world_nether/level.dat"}, {name: "srv/world_the_end/level.dat"}, {name: "srv/plugins/x.jar"}}, "srv/world", "_nether _the_end"},
	} {
		writeZip(t, filepath.Join(dir, "w.zip"), c.items)
		root, extra, err := f.worldIn("w.zip")
		var ex []string
		for k := range extra {
			ex = append(ex, k)
		}
		sort.Strings(ex)
		if err != nil || root != c.root || strings.Join(ex, " ") != c.extra {
			t.Errorf("%v: root %q extra %v err %v", c.items, root, ex, err)
		}
	}
	writeZip(t, filepath.Join(dir, "w.zip"), []zipItem{{name: "plugins/x.jar"}})
	if _, _, err := f.worldIn("w.zip"); err == nil || !strings.Contains(err.Error(), "level.dat") {
		t.Errorf("no world: %v", err)
	}
}

func TestImportWorld(t *testing.T) {
	a := backupRig(t)
	dir := a.cfg.serverDir("s")
	os.Remove(filepath.Join(dir, "world", "pipe"))
	os.MkdirAll(filepath.Join(dir, "world_nether"), 0o755)
	os.WriteFile(filepath.Join(dir, "world_nether", "level.dat"), []byte("old nether"), 0o644)
	writeZip(t, filepath.Join(dir, "New World.zip"), []zipItem{
		{name: "New World/level.dat", body: "new level"},
		{name: "New World/session.lock", body: "lock"},
		{name: "New World/region/r.0.0.mca", body: "new chunk"},
		{name: "New World/playerdata/p.dat", body: "player"},
	})
	l := a.mgr.get("s")

	l.mu.Lock()
	l.status = Running
	l.mu.Unlock()
	if err := a.backups.importWorld("s", "New World.zip", true); err == nil || !strings.Contains(err.Error(), "Stop the server") {
		t.Errorf("while running: %v", err)
	}
	l.mu.Lock()
	l.status = Stopped
	l.mu.Unlock()

	if err := a.backups.importWorld("s", "New World.zip", true); err != nil {
		t.Fatal(err)
	}
	if err := a.mgr.start("s"); err == nil {
		t.Errorf("the server could start while its world was being swapped")
	}
	eventually(t, "the world is in", func() bool { st, _, _ := l.state(); return st == Stopped })
	if st, msg, lines := l.state(); msg != "" || !strings.Contains(lines, "is in place") {
		t.Fatalf("status %s, message %q, console:\n%s", st, msg, lines)
	}
	if g := tree(t, filepath.Join(dir, "world")); strings.Join(g, " ") != "level.dat playerdata/ playerdata/p.dat region/ region/r.0.0.mca" {
		t.Errorf("world now %v", g)
	}
	if _, err := os.Stat(filepath.Join(dir, "world_nether")); err == nil {
		t.Errorf("the old nether stayed next to a new world")
	}
	if _, err := os.Stat(filepath.Join(dir, "New World.zip")); err == nil {
		t.Errorf("the uploaded archive should be removed after")
	}
	for _, n := range tree(t, dir) {
		if strings.Contains(n, tempPrefix+"world") || strings.Contains(n, tempPrefix+"oldworld") {
			t.Errorf("left behind %s", n)
		}
	}
	// The old world is in the backup.
	list := a.backups.stored()
	if len(list) != 1 || list[0].info.Reason != "before-world-import" {
		t.Fatalf("backups: %+v", list)
	}
	files, _ := archiveFiles(t, list[0].archive(a.backups.dir))
	if files["world/level.dat"] != "level" || files["world_nether/level.dat"] != "old nether" {
		t.Errorf("backup holds %v", files)
	}
}

func TestImportWorldFailureKeepsTheOldOne(t *testing.T) {
	a := backupRig(t)
	dir := a.cfg.serverDir("s")
	os.Remove(filepath.Join(dir, "world", "pipe"))
	os.WriteFile(filepath.Join(dir, "broken.zip"), []byte("PK not really"), 0o644)
	if err := a.backups.importWorld("s", "broken.zip", false); err == nil {
		t.Errorf("a broken archive was accepted")
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "world", "level.dat")); string(b) != "level" {
		t.Errorf("old world touched: %q", b)
	}
}

func TestZipFolder(t *testing.T) {
	a := backupRig(t) // has a link and a pipe in it
	f, _ := openFiles(a.cfg, "s")
	defer f.Close()
	done := make(chan error, 1)
	var buf bytes.Buffer
	go func() { done <- f.zipFolder(&buf, ".") }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("zipping hung, probably on the named pipe")
	}
	z, err := zip.NewReader(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]string{}
	for _, e := range z.File {
		r, _ := e.Open()
		b, _ := io.ReadAll(r)
		r.Close()
		names[e.Name] = string(b)
	}
	if names["world/level.dat"] != "level" || names["plugins/Essentials.jar"] != "plugin" {
		t.Errorf("zip missing files: %v", names)
	}
	for _, bad := range []string{"plugins/passwd", "world/pipe", ".basalt-upload-x"} {
		if _, ok := names[bad]; ok {
			t.Errorf("zip holds %s", bad)
		}
	}
	// A subfolder alone, named from inside it.
	buf.Reset()
	if err := f.zipFolder(&buf, "world"); err != nil {
		t.Fatal(err)
	}
	z, _ = zip.NewReader(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
	if len(z.File) == 0 || z.File[0].Name == "" || strings.HasPrefix(z.File[0].Name, "world/") {
		t.Errorf("subfolder zip names: %v", z.File[0].Name)
	}
}
