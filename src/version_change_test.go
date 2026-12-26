package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// newerBuilds fakes the version lists: 1.21.4 has build 99, 1.21.5 build 120.
func newerBuilds(a *App) *[]string {
	asked := &[]string{}
	fakeServerFiles(a)
	a.backups.resolve = func(_ context.Context, s BackupServer) (*Artifact, error) {
		*asked = append(*asked, s.Kind+" "+s.Version)
		switch s.Version {
		case "1.21.4":
			return &Artifact{Build: "99", Java: 21}, nil
		case "1.21.5":
			return &Artifact{Build: "120", Java: 21}, nil
		case "26.1":
			return &Artifact{Build: "7", Java: 25}, nil
		}
		return nil, errors.New("no such version")
	}
	return asked
}

func TestChangeVersionKeepsTheWorldAndCanGoBack(t *testing.T) {
	a := backupRig(t)
	newerBuilds(a)
	a.store.updateServer("s", func(c *ServerConfig) { c.Build = "99" })
	dir := a.cfg.serverDir("s")

	if err := a.backups.changeVersion("s", "1.21.5"); err != nil {
		t.Fatal(err)
	}
	if v := waitIdle(t, a.backups); v.Problem != "" {
		t.Fatalf("problem: %s", v.Problem)
	}
	c := a.store.server("s")
	if c.Version != "1.21.5" || c.Build != "120" || !c.Installed {
		t.Errorf("settings after the change: %+v", c)
	}
	if c.Previous == nil || c.Previous.Version != "1.21.4" || c.Previous.Build != "99" || c.Previous.Backup == "" {
		t.Fatalf("previous version not remembered: %+v", c.Previous)
	}
	for name, want := range map[string]string{"world/level.dat": "level", "plugins/Essentials.jar": "plugin", "server.jar": "downloaded", "config/libraries/keep.txt": "nested folders with these names stay"} {
		if b, _ := os.ReadFile(filepath.Join(dir, name)); string(b) != want {
			t.Errorf("%s = %q, want %q", name, b, want)
		}
	}
	for _, gone := range []string{"libraries/big.jar", "versions/1.21.4/paper.jar", "plugins/passwd", "world/pipe"} {
		if _, err := os.Lstat(filepath.Join(dir, gone)); err == nil {
			t.Errorf("%s came along to the new version", gone)
		}
	}
	if _, err := os.Stat(dir + ".before-restore"); err == nil {
		t.Error("the old folder was left behind")
	}
	sb, err := a.backups.find("s", c.Previous.Backup)
	if err != nil || sb.info.Reason != "before-version-change" || sb.info.Server.Version != "1.21.4" {
		t.Fatalf("the backup from before the change: %v %+v", err, sb)
	}
	var seen bool
	for _, v := range a.mgr.views() {
		seen = seen || v.ID == "s" && v.Previous != nil && v.Previous.Version == "1.21.4"
	}
	if !seen {
		t.Error("the page isn't told what it ran before")
	}

	// Going back is restoring that backup.
	a.backups.now = func() time.Time { return time.Now().Add(time.Second) }
	if err := a.backups.restore("s", c.Previous.Backup, RestoreRequest{Mode: "replace"}); err != nil {
		t.Fatal(err)
	}
	if v := waitIdle(t, a.backups); v.Problem != "" {
		t.Fatalf("problem going back: %s", v.Problem)
	}
	if c := a.store.server("s"); c.Version != "1.21.4" || c.Build != "99" || c.Previous != nil {
		t.Errorf("after going back: %+v", c)
	}
}

func TestChangeVersionRefusals(t *testing.T) {
	a := backupRig(t)
	asked := newerBuilds(a)
	a.store.updateServer("s", func(c *ServerConfig) { c.Build = "99" })
	for ver, want := range map[string]string{
		"1.20.1":       "only moves servers forward",
		"1.21":         "only moves servers forward",
		"26.1-pre1":    "Choose a Minecraft version",
		"../1.21.5":    "Choose a Minecraft version",
		"1.21.4":       "already runs the newest Paper for Minecraft 1.21.4",
		"26.1":         "needs Java 25",
		"1.99.9":       "no such version",
		"1.21.5\nop x": "Choose a Minecraft version",
	} {
		if err := a.backups.changeVersion("s", ver); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v, want %q", ver, err, want)
		}
	}
	for _, q := range *asked {
		if strings.Contains(q, "1.20.1") || strings.Contains(q, "pre") {
			t.Errorf("looked up %q, which should be refused before asking", q)
		}
	}
	// A newer build of the same version is fine.
	a.store.updateServer("s", func(c *ServerConfig) { c.Build = "98" })
	a.backups.work.Lock()
	if err := a.backups.changeVersion("s", "1.21.4"); err == nil || !strings.Contains(err.Error(), "backup or restore is running") {
		t.Errorf("while a backup runs: %v", err)
	}
	a.backups.work.Unlock()
	if err := a.backups.changeVersion("s", "1.21.4"); err != nil {
		t.Errorf("a newer build: %v", err)
	}
	waitIdle(t, a.backups)
	if c := a.store.server("s"); c.Build != "99" || c.Previous == nil || c.Previous.Build != "98" {
		t.Errorf("after a build update: %+v", c)
	}
	a.store.update(func(s *Settings) { s.Servers[0].Kind = "spigot" })
	if err := a.backups.changeVersion("s", "1.21.5"); err == nil {
		t.Error("changed a kind of server BasaltOS can't download")
	}
}

func TestFailedVersionChangeChangesNothing(t *testing.T) {
	a := backupRig(t)
	newerBuilds(a)
	a.store.updateServer("s", func(c *ServerConfig) { c.Build = "99" })
	dir := a.cfg.serverDir("s")
	a.mgr.fetch = func(context.Context, *Artifact, string, func(int64, int64)) error {
		return errors.New("the download failed")
	}
	if err := a.backups.changeVersion("s", "1.21.5"); err != nil {
		t.Fatal(err)
	}
	v := waitIdle(t, a.backups)
	if !strings.Contains(v.Problem, "download failed") {
		t.Errorf("problem %q", v.Problem)
	}
	if c := a.store.server("s"); c.Version != "1.21.4" || c.Build != "99" || c.Previous != nil {
		t.Errorf("settings changed: %+v", c)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "server.jar")); string(b) != "paper" {
		t.Error("the old server files weren't put back")
	}
	l := a.mgr.get("s")
	if st, msg, lines := l.snapshot(); st != Stopped || !strings.Contains(msg, "download failed") || !strings.Contains(lines, "so the server is as it was") {
		t.Errorf("%s %q\n%s", st, msg, lines)
	}
}
