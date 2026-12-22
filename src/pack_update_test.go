package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// packRig is a Fabric modpack server on 1.21.4, as it looks after some play.
func packRig(t *testing.T) *App {
	t.Helper()
	a := backupRig(t)
	fakeServerFiles(a)
	a.store.updateServer("s", func(c *ServerConfig) {
		c.Kind, c.Addons = "fabric", map[string]string{"mine.jar": "AbCdEf12"}
	})
	dir := a.cfg.serverDir("s")
	os.RemoveAll(filepath.Join(dir, "plugins"))
	for name, body := range map[string]string{
		"mods/old-pack-mod.jar": "old", "mods/mine.jar": "added on the Mods tab", "mods/switched-off.jar.disabled": "off",
		"config/old.toml": "old", "kubejs/old.js": "the new pack has no kubejs", "journeymap/data.txt": "mine",
		"server.properties": "server-port=25565\nmotd=mine\n", "whitelist.json": `["friend"]`,
		"the_aether/level.dat": "aether", "the_aether/region/r.mca": "a",
	} {
		p := filepath.Join(dir, name)
		os.MkdirAll(filepath.Dir(p), 0o755)
		os.WriteFile(p, []byte(body), 0o644)
	}
	return a
}

func addPack(t *testing.T, a *App, entries ...zipEntry) string {
	t.Helper()
	b, _ := os.ReadFile(makeZip(t, entries...))
	info, err := a.mgr.packs.add(bytes.NewReader(b), "Pack-2.0.zip")
	if err != nil {
		t.Fatal(err)
	}
	return info.ID
}

func fabricPack(ver string) []zipEntry {
	return []zipEntry{
		{name: "variables.txt", body: "MODLOADER=fabric\nMINECRAFT_VERSION=" + ver + "\n"},
		{name: "startserver.sh", body: "rm -rf /"},
		{name: "mods/new-pack-mod.jar", body: "new"},
		{name: "mods/switched-off.jar", body: "new copy"},
		{name: "config/new.toml", body: "new"},
		{name: "defaultconfigs/d.toml", body: "d"},
		{name: "journeymap/new.txt", body: "pack"},
		{name: "server.properties", body: "motd=PACK\n"},
		{name: "whitelist.json", body: "[]"},
		{name: "world/level.dat", body: "the pack's own world"},
		{name: "the_aether/region/r.mca", body: "pack"},
		{name: "mods/link.jar", body: "/etc/shadow", link: true},
	}
}

func TestPackUpdateKeepsTheWorldAndCanGoBack(t *testing.T) {
	a := packRig(t)
	id := addPack(t, a, fabricPack("1.21.5")...)
	if err := a.backups.updatePack("s", id); err != nil {
		t.Fatal(err)
	}
	if v := waitIdle(t, a.backups); v.Problem != "" {
		t.Fatalf("problem: %s", v.Problem)
	}
	c := a.store.server("s")
	if c.Version != "1.21.5" || !c.Installed || c.Previous == nil || !c.Previous.Pack || c.Previous.Version != "1.21.4" {
		t.Fatalf("settings after the update: %+v %+v", c, c.Previous)
	}
	dir := a.cfg.serverDir("s")
	for name, want := range map[string]string{
		"world/level.dat": "level", "world/region/r.0.0.mca": strings.Repeat("chunk", 1000), "the_aether/level.dat": "aether", "the_aether/region/r.mca": "a",
		"server.properties": "server-port=25565\nmotd=mine\n", "whitelist.json": `["friend"]`,
		"mods/new-pack-mod.jar": "new", "mods/mine.jar": "added on the Mods tab", "mods/switched-off.jar.disabled": "new copy",
		"config/new.toml": "new", "defaultconfigs/d.toml": "d", "kubejs/old.js": "the new pack has no kubejs",
		"journeymap/data.txt": "mine", "journeymap/new.txt": "pack", "server.jar": "downloaded",
	} {
		if b, err := os.ReadFile(filepath.Join(dir, name)); string(b) != want {
			t.Errorf("%s = %q (%v), want %q", name, b, err, want)
		}
	}
	for _, gone := range []string{"mods/old-pack-mod.jar", "mods/switched-off.jar", "config/old.toml", "startserver.sh", "mods/link.jar"} {
		if _, err := os.Lstat(filepath.Join(dir, gone)); err == nil {
			t.Errorf("%s is there", gone)
		}
	}
	if _, err := a.mgr.packs.take(id); err == nil {
		t.Error("the uploaded pack wasn't used up")
	}
	sb, err := a.backups.find("s", c.Previous.Backup)
	if err != nil || sb.info.Reason != "before-pack-update" {
		t.Fatalf("the backup from before: %v %+v", err, sb)
	}
	var said bool
	for _, l := range a.mgr.get("s").tail(200) {
		said = said || strings.Contains(l, "replaced by the new pack's")
	}
	if !said {
		t.Error("the console doesn't say old mods were replaced")
	}

	// Going back is restoring that backup.
	a.backups.now = func() time.Time { return time.Now().Add(time.Second) }
	if err := a.backups.restore("s", c.Previous.Backup, RestoreRequest{Mode: "replace"}); err != nil {
		t.Fatal(err)
	}
	waitIdle(t, a.backups)
	if b, _ := os.ReadFile(filepath.Join(dir, "mods/old-pack-mod.jar")); string(b) != "old" {
		t.Error("going back didn't bring the old pack back")
	}
	if c := a.store.server("s"); c.Version != "1.21.4" || c.Previous != nil {
		t.Errorf("after going back: %+v", c)
	}
}

func TestPackUpdateRefusals(t *testing.T) {
	a := packRig(t)
	neo := addPack(t, a, zipEntry{name: "startserver.sh", body: "NEOFORGE_VERSION=21.4.150\n"}, zipEntry{name: "mods/x.jar", body: "x"})
	if err := a.backups.updatePack("s", neo); err == nil || !strings.Contains(err.Error(), "Create a new server") {
		t.Errorf("a NeoForge pack on a Fabric server: %v", err)
	}
	older := addPack(t, a, fabricPack("1.21.1")...)
	if err := a.backups.updatePack("s", older); err == nil || !strings.Contains(err.Error(), "older") {
		t.Errorf("an older Minecraft: %v", err)
	}
	// A refused pack can be used for another try.
	if _, err := a.mgr.packs.take(older); err != nil {
		t.Errorf("the refused pack was thrown away: %v", err)
	}
	if err := a.backups.updatePack("s", "pack-nope"); err == nil {
		t.Error("an unknown pack was accepted")
	}
	a.store.updateServer("s", func(c *ServerConfig) { c.Kind = "paper" })
	same := addPack(t, a, fabricPack("1.21.5")...)
	if err := a.backups.updatePack("s", same); err == nil || !strings.Contains(err.Error(), "Only NeoForge, Forge, Fabric and Quilt") {
		t.Errorf("a Paper server: %v", err)
	}
	if len(a.backups.stored()) != 0 {
		t.Error("a refused update made a backup")
	}
}
