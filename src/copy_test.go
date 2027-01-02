package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCopyAServer(t *testing.T) {
	a := backupRig(t)
	fakeServerFiles(a)
	a.store.updateServer("s", func(c *ServerConfig) {
		c.Relay, c.Public, c.RelayToken, c.RelayName, c.RelayAsk = true, true, "secret", "survival", "survival"
		c.Bedrock, c.CrashRestartOff, c.RestartAt, c.Cloud = true, true, "04:00", true
		c.Schedule = []ScheduledItem{{ID: "x", Kind: "message", Text: "hi", Every: "interval", Minutes: 30}}
		c.Ports = []PortRule{{Note: "Map", Proto: "tcp", Port: 8100, To: 8100}}
		c.CreatedBy = "owner"
	})
	before := *a.store.server("s")

	if err := a.backups.copyServer("s", CopyRequest{Name: "Survival (copy)"}); err == nil || !strings.Contains(err.Error(), "EULA") {
		t.Errorf("no EULA: %v", err)
	}
	if err := a.backups.copyServer("s", CopyRequest{Name: "", Eula: true}); err == nil {
		t.Error("no name, yet copied")
	}
	if err := a.backups.copyServer("s", CopyRequest{Name: "Survival (copy)", Eula: true, by: "amy"}); err != nil {
		t.Fatal(err)
	}
	v := waitIdle(t, a.backups)
	var c *ServerConfig
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end) && c == nil; time.Sleep(10 * time.Millisecond) {
		for _, s := range a.store.view().Servers {
			if s.Name == "Survival (copy)" && s.Installed {
				c = s
			}
		}
	}
	if c == nil {
		t.Fatalf("no copy: %+v", v)
	}
	if c.ID == "s" || c.Port == before.Port || c.Kind != before.Kind || c.Version != before.Version || c.MemoryMB != before.MemoryMB {
		t.Errorf("copy %+v", c)
	}
	// What ties the original to the outside stays with it.
	if c.Relay || c.Public || c.RelayToken != "" || c.RelayName != "" || c.RelayAsk != "" || c.Cloud || c.RestartAt != "" || len(c.Schedule) != 0 || len(c.Ports) != 0 {
		t.Errorf("the copy took the original's connections: %+v", c)
	}
	if !c.Bedrock || !c.CrashRestartOff || c.CreatedBy != "amy" || c.RestoredFrom != "s" {
		t.Errorf("the copy lost its own settings: %+v", c)
	}
	// It waits to be started, so two of the same server don't run by surprise.
	// Installed is saved just before the status moves on, so wait for it.
	l := a.mgr.get(c.ID)
	status := func() Status { l.mu.Lock(); defer l.mu.Unlock(); return l.status }
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end) && status() == Installing; time.Sleep(10 * time.Millisecond) {
	}
	time.Sleep(50 * time.Millisecond) // long enough to see it start, if it were going to
	if c.WantRunning || status() != Stopped {
		t.Errorf("the copy started: want %v, status %s", c.WantRunning, status())
	}
	if b, _ := os.ReadFile(filepath.Join(a.cfg.serverDir(c.ID), "world/region/r.0.0.mca")); len(b) != 5000 {
		t.Error("the copy doesn't have the world")
	}
	if b, _ := os.ReadFile(filepath.Join(a.cfg.serverDir(c.ID), "plugins/Essentials.jar")); string(b) != "plugin" {
		t.Error("the copy doesn't have the plugins")
	}
	if _, err := os.Lstat(filepath.Join(a.cfg.serverDir(c.ID), "plugins/passwd")); err == nil {
		t.Error("a link in the original came along")
	}
	// The original is untouched, and the backup made for the copy is listed.
	after := *a.store.server("s")
	if after.Port != before.Port || after.RelayToken != "secret" || !after.Public || len(after.Schedule) != 1 {
		t.Errorf("the original changed: %+v", after)
	}
	if b, _ := os.ReadFile(filepath.Join(a.cfg.serverDir("s"), "world/region/r.0.0.mca")); len(b) != 5000 {
		t.Error("the original lost its world")
	}
	if st := a.backups.stored(); len(st) != 1 || st[0].info.Reason != "before-copy" {
		t.Errorf("backups %+v", st)
	}
}

func TestCopyNeedsRoom(t *testing.T) {
	a := backupRig(t)
	fakeServerFiles(a)
	a.backups.space = func(string) int64 { return 1000 }
	err := a.backups.copyServer("s", CopyRequest{Name: "Copy", Eula: true})
	if err == nil || !strings.Contains(err.Error(), "room") {
		t.Fatalf("got %v", err)
	}
	if len(a.backups.stored()) != 0 || len(a.store.view().Servers) != 1 {
		t.Error("something was written before refusing")
	}
}
