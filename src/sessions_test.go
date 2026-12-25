package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func sessionsAt(t *testing.T, dir string, now *time.Time) *Sessions {
	t.Helper()
	return newSessionsAt(Config{DataDir: dir}, func() time.Time { return *now })
}

func TestSessionLines(t *testing.T) {
	for _, c := range []struct {
		line   string
		name   string
		joined bool
	}{
		// Vanilla and Fabric
		{"[12:00:00] [Server thread/INFO]: Steve[/192.168.1.5:51234] logged in with entity id 123 at (0.5, 64.0, 0.5)", "Steve", true},
		{"[12:00:00] [Server thread/INFO]: Steve joined the game", "Steve", true},
		{"[12:30:00] [Server thread/INFO]: Steve lost connection: Disconnected", "Steve", false},
		{"[12:30:00] [Server thread/INFO]: Steve left the game", "Steve", false},
		{"[12:00:00] [Server thread/INFO]: Steve (formerly known as Steve_Old) joined the game", "Steve", true},
		// Paper and Purpur
		{"[12:00:00 INFO]: Alex joined the game", "Alex", true},
		{"[12:00:00 INFO]: Alex lost connection: Timed out", "Alex", false},
		{"[12:00:00 INFO]: Alex lost connection: Kicked by an operator", "Alex", false},
		{"[12:00:00 INFO]: .Bedrock_Kid joined the game", ".Bedrock_Kid", true}, // Floodgate
		{"[12:00:00 INFO]: .Bedrock_Kid[/127.0.0.1:40000] logged in with entity id 7 at ([world]1.0, 2.0, 3.0)", ".Bedrock_Kid", true},
		// Forge and NeoForge
		{"[12:00:00] [Server thread/INFO] [minecraft/MinecraftServer]: Notch joined the game", "Notch", true},
		{"[12:00:00] [Server thread/INFO] [minecraft/PlayerList]: Notch[/10.0.0.2:5000] logged in with entity id 99 at (1, 2, 3)", "Notch", true},
		{"[24Dec2026 12:00:00.123] [Server thread/INFO] [net.minecraft.server.MinecraftServer/]: Dinnerbone left the game", "Dinnerbone", false},
		{"[24Dec2026 12:00:00.123] [Server thread/INFO] [net.minecraft.server.network.ServerGamePacketListenerImpl/]: Dinnerbone lost connection: Disconnected", "Dinnerbone", false},

		// Not joins or leaves.
		{"[12:00:00 INFO]: <Steve> Bob joined the game", "", false},
		{"[12:00:00 INFO]: <Steve> x]: Bob joined the game", "", false},
		{"[12:00:00] [Server thread/INFO]: [Server] Bob joined the game", "", false},
		{"[12:00:00] [Server thread/INFO]: * Steve Bob joined the game", "", false},
		{"Bob joined the game", "", false},
		{"[12:00:00 INFO]: Bob joined the game!", "", false},
		{"[12:00:00 INFO]: Al joined the game", "", false},                // too short
		{"[12:00:00 INFO]: Abcdefghijklmnopq joined the game", "", false}, // too long
		{"[12:00:00 INFO]: Anonymous Player joined the game", "", false},
		{"[12:00:00 INFO]: Stéve joined the game", "", false},
		{"[12:00:00 INFO]: ..Steve joined the game", "", false},
		{"[12:00:00 INFO]: Steve (/1.2.3.4:5678) lost connection: You are not white-listed on this server!", "", false},
		{"[12:00:00 INFO]: com.mojang.authlib.GameProfile@1a2b lost connection: Disconnected", "", false},
		{"[12:00:00 INFO]: Steve lost connection", "", false},
		{"[12:00:00 INFO]: Done (3.2s)! For help, type \"help\"", "", false},
		{"[12:00:00 INFO]: Steve joined the game" + strings.Repeat(" ", 600), "", false},
		{"", "", false},
	} {
		name, joined, ok := sessionLine(c.line)
		if ok != (c.name != "") || name != c.name || joined != c.joined {
			t.Errorf("%q: got %q %v %v", c.line, name, joined, ok)
		}
	}
}

func TestSessionsFromTheConsole(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 20, 18, 0, 0, 0, time.UTC)
	s := sessionsAt(t, dir, &now)
	relay := func(name string) string {
		if name == "Alex" {
			return "::ffff:203.0.113.7"
		}
		return ""
	}
	feed := func(lines ...string) {
		for _, l := range lines {
			s.see("srv", l, relay)
		}
	}
	start := now.Unix()
	feed("[18:00:00] [Server thread/INFO]: Steve[/192.168.1.5:51234] logged in with entity id 1 at (0, 64, 0)",
		"[18:00:00] [Server thread/INFO]: Steve joined the game",
		"[18:00:00] [Server thread/INFO]: <Steve> hi Alex joined the game")
	now = now.Add(10 * time.Minute)
	feed("[18:10:00] [Server thread/INFO]: Alex joined the game", "[18:10:00 INFO]: .Bedrock_Kid joined the game")
	now = now.Add(20 * time.Minute)
	// Timed out: the game says both, and the second changes nothing.
	feed("[18:30:00] [Server thread/INFO]: Steve lost connection: Timed out")
	now = now.Add(time.Minute)
	feed("[18:31:00] [Server thread/INFO]: Steve left the game", "[18:31:00] [Server thread/INFO]: Nobody left the game")

	if on := s.onNow("srv"); len(on) != 2 || on["alex"].Joined != start+600 || on[".bedrock_kid"].Name != ".Bedrock_Kid" {
		t.Fatalf("on now: %+v", on)
	}
	// The server crashes with Alex and the Bedrock player on.
	now = now.Add(29 * time.Minute)
	s.endAll("srv", endCrash)
	if on := s.onNow("srv"); len(on) != 0 {
		t.Fatalf("still on after the crash: %+v", on)
	}

	want := []playSession{
		{Name: "Steve", Joined: start, Left: start + 1800},
		{Name: "Alex", Joined: start + 600, Left: start + 3600, End: endCrash, Addr: "203.0.113.7"},
		{Name: ".Bedrock_Kid", Joined: start + 600, Left: start + 3600, End: endCrash},
	}
	got := s.data["srv"].list
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("sessions:\n got %+v\nwant %+v", got, want)
	}

	v := s.view("srv", 0)
	if len(v.Online) != 0 || len(v.Sessions) != 3 || v.Sessions[0].Name != ".Bedrock_Kid" || v.Sessions[2].Name != "Steve" || v.Days != 35 {
		t.Errorf("view: %+v", v)
	}
	if v.PlayerCount != 3 || v.Players[0].Name != ".Bedrock_Kid" || v.Players[0].Seconds != 3000 || v.Players[2].Name != "Steve" || v.Players[2].Last != start+1800 {
		t.Errorf("totals: %+v", v.Players)
	}

	// Saved and read back the same.
	s.save()
	b, err := os.ReadFile(filepath.Join(dir, "system", "sessions", "srv.json"))
	if err != nil {
		t.Fatal(err)
	}
	if i, _ := os.Stat(filepath.Join(dir, "system", "sessions", "srv.json")); i.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", i.Mode())
	}
	again := sessionsAt(t, dir, &now)
	if fmt.Sprint(again.data["srv"].list) != fmt.Sprint(want) {
		t.Errorf("after reading back: %+v (%s)", again.data["srv"].list, b)
	}
}

// BasaltOS stops while players are on: the power goes, say. Their sessions
// end when it last saved, not never and not when it came back.
func TestSessionsSurviveARestart(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 20, 18, 0, 0, 0, time.UTC)
	s := sessionsAt(t, dir, &now)
	s.see("srv", "[18:00:00 INFO]: Steve joined the game", nil)
	now = now.Add(12 * time.Minute)
	s.save() // the regular save, with Steve on
	saved := now.Unix()

	now = now.Add(3 * time.Hour)
	s2 := sessionsAt(t, dir, &now)
	got := s2.data["srv"].list
	if len(got) != 1 || got[0].Left != saved || got[0].End != endLost || len(s2.onNow("srv")) != 0 {
		t.Fatalf("after the restart: %+v", got)
	}
	// And he can join again.
	s2.see("srv", "[21:12:00 INFO]: Steve joined the game", nil)
	if on := s2.onNow("srv"); on["steve"].Joined != now.Unix() {
		t.Errorf("rejoining: %+v", on)
	}
}

// A plugin or a log full of made-up lines can't grow the record without end.
func TestSessionsFloodIsCapped(t *testing.T) {
	now := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	s := sessionsAt(t, t.TempDir(), &now)
	for i := 0; i < 5000; i++ {
		s.see("srv", fmt.Sprintf("[00:00:00 INFO]: Fake%05d joined the game", i), nil)
	}
	if n := len(s.data["srv"].list); n != sessionsPerDay {
		t.Errorf("%d sessions from a flood of joins, want %d", n, sessionsPerDay)
	}
	// One player in and out all day long.
	s2 := sessionsAt(t, t.TempDir(), &now)
	for i := 0; i < 500; i++ {
		s2.see("srv", "[00:00:00 INFO]: Steve joined the game", nil)
		s2.see("srv", "[00:00:00 INFO]: Steve left the game", nil)
	}
	if n := len(s2.data["srv"].list); n != sessionsPerPlayer {
		t.Errorf("%d sessions for one player, want %d", n, sessionsPerPlayer)
	}
	s2.see("srv", "[00:00:00 INFO]: Alex joined the game", nil)
	now = now.Add(25 * time.Hour)
	s2.see("srv", "[00:00:00 INFO]: Steve joined the game", nil)
	if n := len(s2.data["srv"].list); n != sessionsPerPlayer+2 {
		t.Errorf("others, and the next day, should count: %d", n)
	}
	// Garbage lines change nothing.
	before := len(s2.data["srv"].list)
	for _, l := range []string{"\x00\x01", strings.Repeat("]: ", 1000), "[x]: ", "[x]: Steve", "[INFO]: Steve left the game the game"} {
		s2.see("srv", l, nil)
	}
	if len(s2.data["srv"].list) != before {
		t.Error("garbage made a session")
	}
}

func TestSessionsKeepFiveWeeks(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 10, 1, 20, 0, 0, 0, time.UTC)
	s := sessionsAt(t, dir, &now)
	for d := 0; d < 60; d++ { // an evening a day for sixty days
		s.see("srv", "[20:00:00 INFO]: Steve joined the game", nil)
		now = now.Add(2 * time.Hour)
		s.see("srv", "[22:00:00 INFO]: Steve left the game", nil)
		now = now.Add(22 * time.Hour)
	}
	s.save()
	list := s.data["srv"].list
	oldest := now.Add(-sessionsKeep).Unix()
	if len(list) != 35 || list[0].Left <= oldest || list[len(list)-1].Left != now.Add(-22*time.Hour).Unix() {
		t.Fatalf("kept %d, from %v", len(list), time.Unix(list[0].Joined, 0))
	}
	v := s.view("srv", 0)
	if len(v.Players) != 1 || v.Players[0].Seconds != 35*7200 || v.Players[0].Sessions != 35 {
		t.Errorf("totals: %+v", v.Players)
	}

	// Paging back through older sessions.
	now2 := now
	many := sessionsAt(t, t.TempDir(), &now2)
	for i := 0; i < sessionsPage+20; i++ {
		many.see("srv", fmt.Sprintf("[x]: Player%03d joined the game", i), nil)
		now2 = now2.Add(time.Second)
	}
	first := many.view("srv", 0)
	if len(first.Sessions) != sessionsPage || !first.More || first.Sessions[0].Name != fmt.Sprintf("Player%03d", sessionsPage+19) {
		t.Fatalf("first page: %d, more %v", len(first.Sessions), first.More)
	}
	next := many.view("srv", first.Sessions[len(first.Sessions)-1].Joined)
	if len(next.Sessions) != 20 || next.More || next.Sessions[19].Name != "Player000" {
		t.Errorf("second page: %d, more %v", len(next.Sessions), next.More)
	}
	if len(first.Online) != sessionsPage+20 {
		t.Errorf("on now: %d", len(first.Online))
	}

	// A deleted server's record goes with it.
	s.forget("srv")
	if _, err := os.Stat(filepath.Join(dir, "system", "sessions", "srv.json")); !os.IsNotExist(err) {
		t.Errorf("record left behind: %v", err)
	}
}

// A damaged or altered file loses only the entries that make no sense.
func TestSessionsFileIsChecked(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	n := now.Unix()
	bad := map[string]any{"alive": n - 60, "sessions": []map[string]any{
		{"n": "Steve", "j": n - 7200, "l": n - 3600},
		{"n": "<script>", "j": n - 7200, "l": n - 3600},
		{"n": "Alex", "j": n - 3600, "l": n - 7200},
		{"n": "Alex", "j": n - 3600, "l": n - 1800, "w": "exploded"},
		{"n": "Alex", "j": n - 3500, "l": n - 1800, "a": "not an address"},
		{"n": "Old", "j": n - 40*86400, "l": n - 39*86400},
		{"n": "Future", "j": n + 9*86400},
		{"n": "Still_On", "j": n - 600},
	}}
	b, _ := json.Marshal(bad)
	os.MkdirAll(filepath.Join(dir, "system", "sessions"), 0o700)
	os.WriteFile(filepath.Join(dir, "system", "sessions", "srv.json"), b, 0o600)
	os.WriteFile(filepath.Join(dir, "system", "sessions", "other.json"), []byte("{nonsense"), 0o600)
	os.WriteFile(filepath.Join(dir, "system", "sessions", "big.json"), make([]byte, 5<<20), 0o600)

	s := sessionsAt(t, dir, &now)
	want := []playSession{
		{Name: "Steve", Joined: n - 7200, Left: n - 3600},
		{Name: "Alex", Joined: n - 3500, Left: n - 1800},
		{Name: "Still_On", Joined: n - 600, Left: n - 60, End: endLost},
	}
	if got := s.data["srv"].list; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("\n got %+v\nwant %+v", got, want)
	}
	if s.data["other"] != nil || s.data["big"] != nil {
		t.Error("read a broken file")
	}
}

// The whole way: a game server prints its lines and crashes with players on.
func TestSessionsFromAServerThatCrashes(t *testing.T) {
	now := time.Now()
	s := sessionsAt(t, t.TempDir(), &now)
	l := newLive("srv")
	l.status, l.sessions = Running, s
	script := `printf '%s\n' '[12:00:00 INFO]: Steve joined the game' '[12:00:01 INFO]: Alex joined the game' '[12:00:02 INFO]: Alex left the game'; kill -9 $$`
	cmd := exec.Command("/bin/sh", "-c", script)
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stdout = pw
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pw.Close()
	done := make(chan struct{})
	go l.watch(cmd, pr, done)
	<-done
	list := s.data["srv"].list
	if len(list) != 2 || list[0].Name != "Steve" || list[0].End != endCrash || list[0].Left == 0 || list[1].End != "" || list[1].Left == 0 {
		t.Errorf("%+v", list)
	}
	if l.status != Crashed {
		t.Errorf("status %s", l.status)
	}
}

func TestPlayersTabShowsSince(t *testing.T) {
	a, h, ck, _ := signedInApp(t)
	l := a.mgr.get("s")
	l.mu.Lock()
	l.status = Running
	l.players = &PingResult{Online: 2, Names: []string{"steve"}}
	l.mu.Unlock()
	a.mgr.sessions.see("s", "[12:00:00 INFO]: Steve joined the game", nil)
	a.mgr.sessions.see("s", "[12:00:00 INFO]: Alex joined the game", nil)

	var v PlayersView
	w := call(h, "GET", "/api/servers/s/players", "", ck)
	json.Unmarshal(w.Body.Bytes(), &v)
	if len(v.Online) != 2 || v.Online[0] != "steve" || v.Online[1] != "Alex" || v.Since["steve"] == 0 || v.Since["Alex"] == 0 || v.OnlineCount != 2 {
		t.Errorf("%s", w.Body)
	}
	var sv SessionsView
	w = call(h, "GET", "/api/servers/s/sessions", "", ck)
	json.Unmarshal(w.Body.Bytes(), &sv)
	if w.Code != 200 || len(sv.Online) != 2 || len(sv.Sessions) != 2 {
		t.Errorf("%d %s", w.Code, w.Body)
	}
}
