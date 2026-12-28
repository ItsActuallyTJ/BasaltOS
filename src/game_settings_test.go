package main

import (
	"bytes"
	"encoding/json"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestGameSettingsRoundTrip(t *testing.T) {
	a, h, ck, _ := signedInApp(t)
	// The last version with every setting in the file.
	a.store.updateServer("s", func(c *ServerConfig) { c.Version = "1.21.8" })
	dir := a.cfg.serverDir("s")
	os.WriteFile(filepath.Join(dir, "server.properties"), []byte("#Minecraft server properties\n#a comment\nserver-port=25565\ndifficulty=2\ngamemode=0\nlevel-seed=12345\nmotd=Caf\\u00E9 night\\nsecond line\nview-distance=99\n"), 0o644)

	var g GameSettings
	w := call(h, "GET", "/api/servers/s/game", "", ck)
	json.Unmarshal(w.Body.Bytes(), &g)
	if g.Difficulty != "normal" || g.Mode != "survival" || g.MOTD != "Café night\nsecond line" || g.View != 32 || g.MaxPlayers != 20 || !g.PvP || g.SpawnArea != 16 {
		t.Fatalf("read: %+v", g)
	}

	g.Difficulty, g.Mode, g.ForceMode, g.SpawnArea, g.AllowFlight, g.Commands, g.MaxPlayers = "hard", "adventure", true, 0, true, true, 2
	g.View, g.Simulation = 8, 6
	g.MOTD = "Puzzle night \u2728\r\nbring a friend\x07"
	b, _ := json.Marshal(g)
	if w := call(h, "PUT", "/api/servers/s/game", string(b), ck); w.Code != 200 {
		t.Fatalf("save: %d %s", w.Code, w.Body)
	}
	text, _ := os.ReadFile(filepath.Join(dir, "server.properties"))
	for _, want := range []string{"#a comment\n", "level-seed=12345\n", "server-port=25565\n", "difficulty=hard\n", "gamemode=adventure\n", "force-gamemode=true\n",
		"spawn-protection=0\n", "allow-flight=true\n", "enable-command-block=true\n", "pvp=true\n", "max-players=2\n", "view-distance=8\n", "simulation-distance=6\n",
		"motd=Puzzle night \\u2728\\nbring a friend\n"} {
		if !strings.Contains(string(text), want) {
			t.Errorf("server.properties lacks %q:\n%s", want, text)
		}
	}
	if strings.Count(string(text), "difficulty=") != 1 {
		t.Errorf("a line was doubled:\n%s", text)
	}
	json.Unmarshal(call(h, "GET", "/api/servers/s/game", "", ck).Body.Bytes(), &g)
	if g.MOTD != "Puzzle night \u2728\nbring a friend" {
		t.Errorf("read back %q", g.MOTD)
	}

	for _, bad := range []string{
		`{"difficulty":"impossible","mode":"survival","maxPlayers":20,"view":10,"simulation":10}`,
		`{"difficulty":"easy","mode":"god","maxPlayers":20,"view":10,"simulation":10}`,
		`{"difficulty":"easy","mode":"survival","maxPlayers":0,"view":10,"simulation":10}`,
		`{"difficulty":"easy","mode":"survival","maxPlayers":20,"view":64,"simulation":10}`,
		`{"difficulty":"easy","mode":"survival","maxPlayers":20,"view":10,"simulation":10,"motd":"one\ntwo\nthree"}`,
		`{"difficulty":"easy","mode":"survival","maxPlayers":20,"view":10,"simulation":10,"motd":"` + strings.Repeat("x", 121) + `"}`,
		`{"difficulty":"easy","mode":"survival","maxPlayers":20,"view":10,"simulation":10,"motd":"a\u003dmotd\nview-distance=2"}`,
	} {
		before, _ := os.ReadFile(filepath.Join(dir, "server.properties"))
		w := call(h, "PUT", "/api/servers/s/game", bad, ck)
		after, _ := os.ReadFile(filepath.Join(dir, "server.properties"))
		if strings.Contains(bad, "view-distance=2") {
			// Two lines are allowed, but the second can't become a line of the file.
			if w.Code != 200 || strings.Contains(string(after), "\nview-distance=2\n") {
				t.Errorf("a message wrote its own line:\n%s", after)
			}
			continue
		}
		if w.Code != 409 || !bytes.Equal(before, after) {
			t.Errorf("%s: %d, file changed %v", bad, w.Code, !bytes.Equal(before, after))
		}
	}
}

func TestGameSettingsWithoutAFile(t *testing.T) {
	a, h, ck, _ := signedInApp(t)
	os.Remove(filepath.Join(a.cfg.serverDir("s"), "server.properties"))
	var g GameSettings
	json.Unmarshal(call(h, "GET", "/api/servers/s/game", "", ck).Body.Bytes(), &g)
	if g.Difficulty != "easy" || g.Mode != "survival" || g.MOTD != "A Minecraft Server" || g.View != 10 {
		t.Errorf("defaults: %+v", g)
	}
	// A link planted as server.properties is never written through.
	outside := filepath.Join(t.TempDir(), "x")
	os.WriteFile(outside, []byte("keep"), 0o644)
	os.Symlink(outside, filepath.Join(a.cfg.serverDir("s"), "server.properties"))
	b, _ := json.Marshal(GameSettings{Difficulty: "easy", Mode: "survival", MaxPlayers: 5, View: 10, Simulation: 10})
	call(h, "PUT", "/api/servers/s/game", string(b), ck)
	if got, _ := os.ReadFile(outside); string(got) != "keep" {
		t.Errorf("wrote through a link: %q", got)
	}
}

func TestIcon(t *testing.T) {
	a, h, ck, _ := signedInApp(t)
	dir := a.cfg.serverDir("s")
	// A wide JPEG photo: the middle square is kept.
	src := image.NewRGBA(image.Rect(0, 0, 300, 100))
	for y := 0; y < 100; y++ {
		for x := 0; x < 300; x++ {
			c := color.RGBA{0, 0, 255, 255}
			if x >= 100 && x < 200 {
				c = color.RGBA{255, 0, 0, 255}
			}
			src.Set(x, y, c)
		}
	}
	var buf bytes.Buffer
	jpeg.Encode(&buf, src, &jpeg.Options{Quality: 95})
	if w := call(h, "PUT", "/api/servers/s/icon", buf.String(), ck); w.Code != 200 {
		t.Fatalf("icon: %d %s", w.Code, w.Body)
	}
	f, err := os.Open(filepath.Join(dir, iconFile))
	if err != nil {
		t.Fatal(err)
	}
	icon, err := png.Decode(f)
	f.Close()
	if err != nil || icon.Bounds().Dx() != 64 || icon.Bounds().Dy() != 64 {
		t.Fatalf("icon %v %v", icon.Bounds(), err)
	}
	if r, _, b, _ := icon.At(32, 32).RGBA(); r>>8 < 200 || b>>8 > 60 {
		t.Errorf("the middle should be red, got %v", icon.At(32, 32))
	}
	var g GameSettings
	json.Unmarshal(call(h, "GET", "/api/servers/s/game", "", ck).Body.Bytes(), &g)
	if !g.Icon {
		t.Errorf("icon not reported")
	}
	if w := call(h, "PUT", "/api/servers/s/icon", "not a picture", ck); w.Code != 400 {
		t.Errorf("not a picture: %d", w.Code)
	}
	if w := call(h, "DELETE", "/api/servers/s/icon", "", ck); w.Code != 200 {
		t.Errorf("remove: %d", w.Code)
	}
	if _, err := os.Stat(filepath.Join(dir, iconFile)); err == nil {
		t.Errorf("icon still there")
	}
}
