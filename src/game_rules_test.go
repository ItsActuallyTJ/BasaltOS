package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// fakeGame answers gamerule commands the way the game does.
type fakeGame struct {
	mu    sync.Mutex
	l     *Live
	rules map[string]string
	asked []string
	deaf  bool
}

func (g *fakeGame) Close() error { return nil }

func (g *fakeGame) Write(b []byte) (int, error) {
	line := strings.TrimSpace(string(b))
	g.mu.Lock()
	defer g.mu.Unlock()
	g.asked = append(g.asked, line)
	p := strings.Fields(line)
	if g.deaf || len(p) < 2 || p[0] != "gamerule" || g.rules[p[1]] == "" {
		return len(b), nil
	}
	word := "currently"
	if len(p) == 3 {
		g.rules[p[1]], word = p[2], "now"
	}
	g.l.takeRule("[12:00:00] [Server thread/INFO]: Gamerule minecraft:" + p[1] + " is " + word + " set to: " + g.rules[p[1]])
	return len(b), nil
}

func TestGameRules(t *testing.T) {
	for version, rule := range map[string]string{"1.21.9": "commandBlocksEnabled", "1.21.11": "command_blocks_work", "26.1.2": "command_blocks_work"} {
		a, h, ck, dir := signedInApp(t)
		a.store.updateServer("s", func(c *ServerConfig) { c.Version = version })
		read := func() (g GameSettings) {
			json.Unmarshal(call(h, "GET", "/api/servers/s/game", "", ck).Body.Bytes(), &g)
			return
		}
		save := func(g GameSettings) (int, string) {
			b, _ := json.Marshal(g)
			w := call(h, "PUT", "/api/servers/s/game", string(b), ck)
			return w.Code, w.Body.String()
		}
		// Stopped: the page can't know, and nothing useless goes in the file.
		g := read()
		if g.Rules != rulesOffline {
			t.Fatalf("%s stopped: %+v", version, g)
		}
		if code, body := save(g); code != 200 {
			t.Fatalf("%s stopped: %d %s", version, code, body)
		}
		text, _ := os.ReadFile(filepath.Join(dir, "server.properties"))
		if strings.Contains(string(text), "pvp") || strings.Contains(string(text), "enable-command-block") {
			t.Errorf("%s: a line the game ignores was written:\n%s", version, text)
		}

		l := a.mgr.get("s")
		game := &fakeGame{l: l, rules: map[string]string{"pvp": "true", rule: "true"}}
		l.mu.Lock()
		l.status, l.stdin = Running, game
		l.mu.Unlock()
		g = read()
		if g.Rules != rulesLive || !g.PvP || !g.Commands {
			t.Fatalf("%s running: %+v", version, g)
		}
		g.PvP = false
		code, body := save(g)
		if code != 200 || !strings.Contains(body, `"restart":false`) {
			t.Errorf("%s: a game rule alone needs no restart: %d %s", version, code, body)
		}
		if g = read(); g.PvP || !g.Commands || game.rules["pvp"] != "false" {
			t.Errorf("%s: PvP is still on: %+v %v", version, g, game.rules)
		}
		for _, c := range game.asked {
			if c == "gamerule "+rule+" true" {
				t.Errorf("%s: a rule that didn't change was set again", version)
			}
		}
		g.MaxPlayers = 4
		if _, body := save(g); !strings.Contains(body, `"restart":true`) {
			t.Errorf("%s: a change to the file needs a restart: %s", version, body)
		}
		// A form filled in while the server was stopped never changes a rule.
		g.Rules, g.PvP = rulesOffline, true
		if save(g); game.rules["pvp"] != "false" {
			t.Errorf("%s: a switch the page couldn't show was changed", version)
		}
	}
}

func TestGameRulesNoAnswer(t *testing.T) {
	a, h, ck, _ := signedInApp(t)
	l := a.mgr.get("s")
	l.mu.Lock()
	l.status, l.stdin = Running, &fakeGame{l: l, deaf: true}
	l.mu.Unlock()
	var g GameSettings
	json.Unmarshal(call(h, "GET", "/api/servers/s/game", "", ck).Body.Bytes(), &g)
	if g.Rules != rulesUnknown {
		t.Errorf("got %+v", g)
	}
	if l.takeRule("[12:00:00] [Server thread/INFO]: Gamerule pvp is currently set to: true") {
		t.Error("a line nobody waits for was hidden")
	}
}

func TestGameRuleAnswers(t *testing.T) {
	for line, want := range map[string]bool{
		"[12:00:00] [Server thread/INFO]: Gamerule pvp is currently set to: false":                                                true,
		"[12:00:00 INFO]: Gamerule minecraft:pvp is now set to: true":                                                             true,
		"[27Dec2026 12:00:00.123] [Server thread/INFO] [net.minecraft.server.MinecraftServer/]: Gamerule pvp is now set to: true": true,
		"[12:00:00] [Server thread/INFO]: <Steve> Gamerule pvp is currently set to: false":                                        false,
		"[12:00:00] [Server thread/INFO]: [Server] Gamerule pvp is currently set to: false":                                       false,
		"[12:00:00] [Server thread/INFO]: [Steve: Gamerule pvp is now set to: false]":                                             false,
		"[12:00:00] [Server thread/INFO]: Gamerule keep_inventory is currently set to: true":                                      false,
	} {
		l := &Live{rule: &ruleAsk{"pvp", make(chan bool, 1)}}
		if got := l.takeRule(line); got != want {
			t.Errorf("%q: %v", line, got)
		}
	}
}
