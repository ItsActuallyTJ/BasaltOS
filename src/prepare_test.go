package main

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestChunkyProgressLines(t *testing.T) {
	l := newLive("s")
	for _, c := range []struct {
		line    string
		taken   bool
		state   string
		chunks  int64
		percent float64
	}{
		// Paper, Fabric and NeoForge put different prefixes in front.
		{"[12:00:00 INFO]: [Chunky] Task started in world for the square region centered at 0, 0 with radius 2000.", false, "running", 0, 0},
		{"[12:00:01 INFO]: [Chunky] Task running for world. Processed: 1184 chunks (12.50%), ETA: 0:01:23, Rate: 45.2 cps, Current: 10, -3", true, "running", 1184, 12.5},
		{"[12:00:02] [Server thread/INFO]: [Chunky] Task running for minecraft:overworld. Processed: 2,368 chunks (25,00%), ETA: 0:00:59, Rate: 44.0 cps, Current: 4, 7", true, "running", 2368, 25},
		{"[12:00:03] [Server thread/INFO] [minecraft/MinecraftServer]: [Chunky] Task paused for minecraft:overworld.", false, "paused", 2368, 25},
		{"[12:00:04] [Server thread/INFO]: [Chunky] Task continuing for minecraft:overworld.", false, "running", 2368, 25},
		{"[12:00:05 INFO]: [Chunky] Task finished for world. Processed: 63001 chunks (100.00%), Total time: 0:12:41", false, "done", 63001, 100},
		// Chat can't pass for Chunky: the sender comes first, in angle brackets.
		{"[12:00:06 INFO]: <Bob> [Chunky] Task running for world. Processed: 1 chunks (1.00%), ETA: 9:59:59", false, "done", 63001, 100},
		{"[12:00:07 INFO]: [Not Secure] <Bob> [Chunky] Task cancelled for world.", false, "done", 63001, 100},
		{"[12:00:08 INFO]: Bob joined the game", false, "done", 63001, 100},
		{"[12:00:09 INFO]: [Chunky] Task cancelled for world.", false, "cancelled", 63001, 100},
	} {
		if got := l.takePrepare(c.line); got != c.taken {
			t.Errorf("%q: taken %v", c.line, got)
		}
		p := l.prep
		if p == nil || p.State != c.state || p.Chunks != c.chunks || p.Percent != c.percent {
			t.Errorf("%q: %+v", c.line, p)
		}
	}
}

func TestPrepareTheWorld(t *testing.T) {
	a := backupRig(t)
	ctx := context.Background()
	if err := a.mgr.prepare(ctx, "s", "start", 2000); err == nil || !strings.Contains(err.Error(), "Add Chunky") {
		t.Errorf("without Chunky: %v", err)
	}
	a.store.updateServer("s", func(c *ServerConfig) { c.Addons = map[string]string{"Chunky-Bukkit-1.4.40.jar": chunkyProject} })
	if err := a.mgr.prepare(ctx, "s", "start", 2000); err == nil || !strings.Contains(err.Error(), "Start the server") {
		t.Errorf("stopped: %v", err)
	}
	cmds, mu := liveServer(t, a, true)
	l := a.mgr.get("s")
	l.mu.Lock()
	l.chunkyPending = true
	l.mu.Unlock()
	if err := a.mgr.prepare(ctx, "s", "start", 2000); err == nil || !strings.Contains(err.Error(), "Restart") {
		t.Errorf("added while running: %v", err)
	}
	l.mu.Lock()
	l.chunkyPending = false
	l.mu.Unlock()
	for _, r := range []int{0, 499, 2250, 10500} {
		if err := a.mgr.prepare(ctx, "s", "start", r); err == nil {
			t.Errorf("radius %d accepted", r)
		}
	}
	if err := a.mgr.prepare(ctx, "s", "start", 2000); err != nil {
		t.Fatal(err)
	}
	if err := a.mgr.prepare(ctx, "s", "cancel", 0); err != nil {
		t.Fatal(err)
	}
	if err := a.mgr.prepare(ctx, "s", "rm -rf", 0); err == nil {
		t.Error("an unknown action was accepted")
	}
	want := []string{"chunky spawn", "chunky radius 2000", "chunky start", "chunky confirm", "chunky cancel", "chunky confirm"}
	for end := time.Now().Add(2 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		mu.Lock()
		n := len(*cmds)
		mu.Unlock()
		if n >= len(want) {
			break
		}
	}
	mu.Lock()
	got := strings.Join(*cmds, "\n")
	mu.Unlock()
	if got != strings.Join(want, "\n") {
		t.Errorf("commands:\n%s", got)
	}
	if v := a.mgr.views()[0].Prepare; v == nil || !v.Added || v.State != "starting" || v.Radius != 2000 {
		t.Errorf("view %+v", v)
	}

	// Vanilla servers can't load Chunky, and their page doesn't offer it.
	a.store.updateServer("s", func(c *ServerConfig) { c.Kind = "vanilla" })
	if err := a.mgr.prepare(ctx, "s", "start", 2000); err == nil || !strings.Contains(err.Error(), "Vanilla") {
		t.Errorf("vanilla: %v", err)
	}
	if v := a.mgr.views()[0].Prepare; v != nil {
		t.Errorf("vanilla view %+v", v)
	}
}

func TestPrepareEstimate(t *testing.T) {
	// 2000 blocks each way is 251 chunks a side.
	if got := prepareBytes(2000); got != 251*251*prepareChunkBytes {
		t.Errorf("got %d", got)
	}
}
