package main

import (
	"archive/zip"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func noTemps(t *testing.T, dir string) {
	t.Helper()
	for _, p := range tree(t, dir) {
		if strings.Contains(p, tempPrefix) && p != ".basalt-upload-x" {
			t.Errorf("left behind: %s", p)
		}
	}
}

func TestCopyItems(t *testing.T) {
	a := backupRig(t) // a link in plugins, a pipe in world
	dir := a.cfg.serverDir("s")
	f, _ := openFiles(a.cfg, "s")
	defer f.Close()

	skipped, err := f.copyItems(".", []string{"world", "server.properties"}, ".", false)
	if err != nil {
		t.Fatal(err)
	}
	if skipped != 1 {
		t.Errorf("skipped %d, want the pipe", skipped)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "world copy", "region", "r.0.0.mca")); len(b) != 5000 {
		t.Errorf("world copy region: %d bytes", len(b))
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "server copy.properties")); string(b) != "server-port=25565\n" {
		t.Errorf("copied file: %q", b)
	}
	if _, err := f.copyItems(".", []string{"world"}, ".", false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "world copy 2", "level.dat")); err != nil {
		t.Error("second copy:", err)
	}

	// Into another folder, leaving the link out.
	if _, err := f.copyItems(".", []string{"plugins"}, "config", false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(dir, "config", "plugins", "passwd")); !os.IsNotExist(err) {
		t.Error("the link was copied")
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "config", "plugins", "Essentials.jar")); string(b) != "plugin" {
		t.Errorf("copied plugin: %q", b)
	}
	// There already: refused, then replaced when asked.
	os.WriteFile(filepath.Join(dir, "config", "plugins", "old.txt"), []byte("old"), 0o644)
	var c *ConflictError
	if _, err := f.copyItems(".", []string{"plugins"}, "config", false); !errors.As(err, &c) || c.Names[0] != "plugins" {
		t.Fatalf("copy over: %v", err)
	}
	if _, err := f.copyItems(".", []string{"plugins"}, "config", true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "config", "plugins", "old.txt")); !os.IsNotExist(err) {
		t.Error("replacing kept the old folder's files")
	}

	for name, try := range map[string]func() error{
		"into itself": func() error { _, err := f.copyItems(".", []string{"world"}, "world/region", false); return err },
		"eula":        func() error { _, err := f.copyItems(".", []string{"eula.txt"}, "config", false); return err },
		"climb":       func() error { _, err := f.copyItems(".", []string{"../x"}, ".", false); return err },
		"temp":        func() error { _, err := f.copyItems(".", []string{".basalt-upload-x"}, "config", false); return err },
		"missing":     func() error { _, err := f.copyItems(".", []string{"nope"}, "config", false); return err },
		"to a file":   func() error { _, err := f.copyItems(".", []string{"world"}, "eula.txt", false); return err },
		"to a link":   func() error { _, err := f.copyItems(".", []string{"world"}, "plugins/passwd", false); return err },
	} {
		if err := try(); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	noTemps(t, dir)
}

func TestMoveItems(t *testing.T) {
	a := backupRig(t)
	dir := a.cfg.serverDir("s")
	f, _ := openFiles(a.cfg, "s")
	defer f.Close()
	if err := f.moveItems(".", []string{"logs", "cache"}, "config", false); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "config", "logs", "latest.log")); string(b) != "log" {
		t.Errorf("moved log: %q", b)
	}
	if _, err := os.Stat(filepath.Join(dir, "logs")); !os.IsNotExist(err) {
		t.Error("logs is still at the top")
	}
	// Moving a link moves the link itself, never what it points at.
	if err := f.moveItems("plugins", []string{"passwd"}, ".", false); err != nil {
		t.Fatal(err)
	}
	if i, err := os.Lstat(filepath.Join(dir, "passwd")); err != nil || i.Mode()&os.ModeSymlink == 0 {
		t.Errorf("moved link: %v %v", i, err)
	}

	os.MkdirAll(filepath.Join(dir, "config", "plugins"), 0o755)
	var c *ConflictError
	if err := f.moveItems(".", []string{"plugins"}, "config", false); !errors.As(err, &c) {
		t.Fatalf("move over: %v", err)
	}
	if err := f.moveItems(".", []string{"plugins"}, "config", true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "config", "plugins", "Essentials.jar")); err != nil {
		t.Error("replacing move:", err)
	}
	for _, try := range []error{
		f.moveItems(".", []string{"server.jar"}, "config", false),
		f.moveItems(".", []string{"world"}, "world/region", false),
		f.moveItems(".", []string{"world"}, "world", false),
		f.moveItems("config", []string{"logs"}, "..", false),
	} {
		if try == nil {
			t.Error("a move that should be refused went through")
		}
	}
	noTemps(t, dir)
}

func TestRemoveItems(t *testing.T) {
	a := backupRig(t)
	dir := a.cfg.serverDir("s")
	f, _ := openFiles(a.cfg, "s")
	defer f.Close()
	if err := f.removeItems(".", []string{"logs", "eula.txt"}); err != errManaged {
		t.Fatalf("with eula: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "logs")); err != nil {
		t.Error("a refused delete removed something")
	}
	if err := f.removeItems(".", []string{"logs", "cache", "world"}); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"logs", "cache", "world"} {
		if _, err := os.Lstat(filepath.Join(dir, n)); !os.IsNotExist(err) {
			t.Errorf("%s is still there", n)
		}
	}
}

func TestZipHere(t *testing.T) {
	a := backupRig(t)
	dir := a.cfg.serverDir("s")
	f, _ := openFiles(a.cfg, "s")
	defer f.Close()
	name, err := f.zipHere(".", []string{"world"}, "Survival")
	if err != nil || name != "world.zip" {
		t.Fatalf("zip: %q %v", name, err)
	}
	if name, _ = f.zipHere(".", []string{"world"}, "Survival"); name != "world 2.zip" {
		t.Errorf("second zip: %q", name)
	}
	name, err = f.zipHere(".", []string{"plugins", "logs"}, "Survival")
	if err != nil || !strings.HasPrefix(name, "Survival-") {
		t.Fatalf("zip of two: %q %v", name, err)
	}
	z, err := zip.OpenReader(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	defer z.Close()
	got := map[string]bool{}
	for _, e := range z.File {
		got[e.Name] = true
	}
	if !got["plugins/Essentials.jar"] || !got["logs/latest.log"] || got["world/level.dat"] || got["plugins/passwd"] {
		t.Errorf("zip holds %v", got)
	}
	noTemps(t, dir)
}

func TestHoldsWorld(t *testing.T) {
	a := backupRig(t)
	f, _ := openFiles(a.cfg, "s")
	defer f.Close()
	for _, c := range []struct {
		dir   string
		names []string
		want  bool
	}{
		{".", []string{"world"}, true},
		{"world", []string{"region"}, true},
		{"world/region", nil, true},
		{".", []string{"plugins", "logs"}, false},
	} {
		if got := f.holdsWorld(c.dir, c.names); got != c.want {
			t.Errorf("holdsWorld(%q, %v) = %v", c.dir, c.names, got)
		}
	}
}
