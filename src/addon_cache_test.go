package main

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Listing remembers what each jar says, reads a jar again once it changes,
// and forgets jars that are gone.
func TestAddonDetailsAreRemembered(t *testing.T) {
	a, _, _, dir := signedInApp(t)
	srv := func() *ServerConfig { return a.store.server("s") }
	os.MkdirAll(filepath.Join(dir, "plugins"), 0o755)
	jar := filepath.Join(dir, "plugins", "Map.jar")
	os.WriteFile(jar, jarBytes(t, "plugin.yml", "name: Map\nversion: 1.0\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "plugins", "Other.jar"), jarBytes(t, "plugin.yml", "name: Other\nversion: 3\n"), 0o644)

	l, _ := a.mgr.addons(srv())
	if len(l) != 2 || l[0].Name != "Map" || l[0].Version != "1.0" {
		t.Fatalf("first listing %+v", l)
	}
	// The second listing doesn't open the jar: garbage of the same size and
	// date still shows what the jar said before.
	before, _ := os.Stat(jar)
	os.WriteFile(jar, make([]byte, before.Size()), 0o644)
	os.Chtimes(jar, before.ModTime(), before.ModTime())
	if l, _ := a.mgr.addons(srv()); l[0].Name != "Map" || l[0].Version != "1.0" {
		t.Errorf("second listing %+v", l)
	}
	if d, ok := a.mgr.jars.get("s", "Map.jar", l[0].Size, mtimeMs(t, jar)); !ok || d.version != "1.0" {
		t.Errorf("not remembered: %+v %v", d, ok)
	}

	// A new version under the same name is read again.
	os.WriteFile(jar, jarBytes(t, "plugin.yml", "name: Map\nversion: 2.0-longer\n"), 0o644)
	os.Chtimes(jar, time.Now(), time.Now().Add(time.Minute))
	if l, _ := a.mgr.addons(srv()); l[0].Version != "2.0-longer" {
		t.Errorf("a changed jar wasn't read again: %+v", l)
	}

	os.Remove(filepath.Join(dir, "plugins", "Other.jar"))
	a.mgr.addons(srv())
	a.mgr.jars.mu.Lock()
	_, still := a.mgr.jars.jars["s"]["Other.jar"]
	a.mgr.jars.mu.Unlock()
	if still {
		t.Error("a deleted jar is still remembered")
	}
}

func mtimeMs(t *testing.T, p string) int64 {
	i, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	return i.ModTime().UnixMilli()
}

func BenchmarkListAddons(b *testing.B) {
	t := &testing.T{}
	a, _, _, dir := signedInApp(t)
	os.MkdirAll(filepath.Join(dir, "plugins"), 0o755)
	for i := 0; i < 300; i++ {
		os.WriteFile(filepath.Join(dir, "plugins", fmt.Sprintf("p%d.jar", i)), jarBytes(t, "plugin.yml", fmt.Sprintf("name: P%d\nversion: 1.%d\n", i, i)), 0o644)
	}
	s := a.store.server("s")
	b.Run("listing", func(b *testing.B) {
		for b.Loop() {
			a.mgr.addons(s)
		}
	})
	b.Run("first listing", func(b *testing.B) {
		for b.Loop() {
			a.mgr.jars.keep("s", nil)
			a.mgr.addons(s)
		}
	})
	b.Run("installed", func(b *testing.B) {
		for b.Loop() {
			a.mgr.installedProjects(s)
		}
	})
}
