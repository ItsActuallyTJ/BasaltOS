package main

// Game settings on the page: the lines of server.properties people change
// most, and the server's icon. Only the lines shown are written; every other
// line and comment stays as it was, and "Edit server.properties" is still
// there for the rest. The game reads the file when it starts, so a running
// server takes changes at its next restart. Two of the switches are game
// rules in newer versions, and those go through the game (game_rules.go).

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	"image/color"
	_ "image/gif" // pictures people upload as an icon
	_ "image/jpeg"
	"image/png"
	"io"
	"net/http"
	"strconv"
	"strings"
	"unicode"
)

const iconFile = "server-icon.png"

type GameSettings struct {
	Difficulty  string `json:"difficulty"` // peaceful, easy, normal, hard
	Mode        string `json:"mode"`       // survival, creative, adventure, spectator
	ForceMode   bool   `json:"forceMode"`  // put everyone in the mode when they join
	Hardcore    bool   `json:"hardcore"`
	MaxPlayers  int    `json:"maxPlayers"`
	PvP         bool   `json:"pvp"`
	View        int    `json:"view"`       // chunks
	Simulation  int    `json:"simulation"` // chunks
	SpawnArea   int    `json:"spawnArea"`  // spawn-protection, in blocks
	AllowFlight bool   `json:"allowFlight"`
	Commands    bool   `json:"commandBlocks"`
	MOTD        string `json:"motd"`
	Icon        bool   `json:"icon"` // read only: whether server-icon.png is there
	// Rules says where PvP and Commands stand when they are game rules, and
	// is empty when they are lines of server.properties. The page sends it
	// back, so only switches it could show are ever changed.
	Rules string `json:"rules"`
}

var (
	difficulties = []string{"peaceful", "easy", "normal", "hard"}
	gameModes    = []string{"survival", "creative", "adventure", "spectator"}
)

// named reads a setting older versions wrote as a number (0 is the first).
func named(v string, names []string, fallback string) string {
	v = strings.ToLower(strings.TrimSpace(v))
	for i, n := range names {
		if v == n || v == strconv.Itoa(i) {
			return n
		}
	}
	return fallback
}

// unescapeProperty reads a value written the .properties way, as the game
// does for its message: \n, \uXXXX and a backslash before anything else.
func unescapeProperty(s string) string {
	var b strings.Builder
	rs := []rune(s)
	for i := 0; i < len(rs); i++ {
		if rs[i] != '\\' || i+1 == len(rs) {
			b.WriteRune(rs[i])
			continue
		}
		i++
		switch rs[i] {
		case 'n':
			b.WriteRune('\n')
		case 't':
			b.WriteRune('\t')
		case 'u':
			if i+4 < len(rs) {
				if n, err := strconv.ParseUint(string(rs[i+1:i+5]), 16, 16); err == nil { // four hex digits: at most 0xffff
					b.WriteRune(rune(n))
					i += 4
					continue
				}
			}
			b.WriteRune('u')
		default:
			b.WriteRune(rs[i])
		}
	}
	// A pair of \u escapes for one character outside the basic plane.
	return strings.ToValidUTF8(fixSurrogates(b.String()), "")
}

func fixSurrogates(s string) string {
	rs := []rune(s)
	var out []rune
	for i := 0; i < len(rs); i++ {
		if rs[i] >= 0xd800 && rs[i] < 0xdc00 && i+1 < len(rs) && rs[i+1] >= 0xdc00 && rs[i+1] < 0xe000 {
			out = append(out, 0x10000+(rs[i]-0xd800)<<10+(rs[i+1]-0xdc00))
			i++
			continue
		}
		if rs[i] >= 0xd800 && rs[i] < 0xe000 {
			continue
		}
		out = append(out, rs[i])
	}
	return string(out)
}

func (f *ServerFiles) gameSettings() GameSettings {
	text, _, _ := f.readText("server.properties")
	props := map[string]string{}
	for _, l := range strings.Split(text, "\n") {
		if k, v, ok := strings.Cut(l, "="); ok && !strings.HasPrefix(strings.TrimSpace(k), "#") {
			props[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	num := func(k string, def, lo, hi int) int {
		n, err := strconv.Atoi(props[k])
		if err != nil {
			return def
		}
		return min(max(n, lo), hi)
	}
	flag := func(k string, def bool) bool {
		if v, ok := props[k]; ok {
			return strings.EqualFold(v, "true")
		}
		return def
	}
	g := GameSettings{
		Difficulty:  named(props["difficulty"], difficulties, "easy"),
		Mode:        named(props["gamemode"], gameModes, "survival"),
		ForceMode:   flag("force-gamemode", false),
		Hardcore:    flag("hardcore", false),
		MaxPlayers:  num("max-players", 20, 1, 1000),
		PvP:         flag("pvp", true),
		View:        num("view-distance", 10, 3, 32),
		Simulation:  num("simulation-distance", 10, 3, 32),
		SpawnArea:   num("spawn-protection", 16, 0, 1000),
		AllowFlight: flag("allow-flight", false),
		Commands:    flag("enable-command-block", false),
		MOTD:        "A Minecraft Server",
	}
	if v, ok := props["motd"]; ok {
		g.MOTD = unescapeProperty(v)
	}
	_, err := f.root.Lstat(iconFile)
	g.Icon = err == nil
	return g
}

// cleanMOTD keeps the message to the two lines the server list shows, with
// no other control characters. § colour codes are the game's, so they stay.
func cleanMOTD(s string) (string, error) {
	s = strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n")
	lines := strings.Split(s, "\n")
	if len(lines) > 2 {
		return "", errors.New("The message can have two lines at most.")
	}
	for i, l := range lines {
		lines[i] = strings.TrimSpace(strings.Map(func(r rune) rune {
			if unicode.IsControl(r) {
				return -1
			}
			return r
		}, l))
	}
	s = strings.TrimRight(strings.Join(lines, "\n"), "\n")
	if n := len([]rune(s)); n > 120 {
		return "", errors.New("Keep the message to 120 characters.")
	}
	return s, nil
}

// setGameSettings writes the form's lines. With rules, the two switches that
// are game rules are left out: the game would ignore and drop them.
func (f *ServerFiles) setGameSettings(g GameSettings, rules bool) error {
	if named(g.Difficulty, difficulties, "") != g.Difficulty || g.Difficulty == "" {
		return errors.New("Choose peaceful, easy, normal or hard.")
	}
	if named(g.Mode, gameModes, "") != g.Mode || g.Mode == "" {
		return errors.New("Choose survival, creative, adventure or spectator.")
	}
	switch {
	case g.MaxPlayers < 1 || g.MaxPlayers > 1000:
		return errors.New("The player limit has to be between 1 and 1000.")
	case g.View < 3 || g.View > 32, g.Simulation < 3 || g.Simulation > 32:
		return errors.New("Distances have to be between 3 and 32 chunks.")
	case g.SpawnArea < 0 || g.SpawnArea > 1000:
		return errors.New("Spawn protection has to be between 0 and 1000 blocks.")
	}
	motd, err := cleanMOTD(g.MOTD)
	if err != nil {
		return err
	}
	b := strconv.FormatBool
	kv := [][2]string{
		{"difficulty", g.Difficulty}, {"gamemode", g.Mode}, {"force-gamemode", b(g.ForceMode)}, {"hardcore", b(g.Hardcore)},
		{"max-players", strconv.Itoa(g.MaxPlayers)},
		{"view-distance", strconv.Itoa(g.View)}, {"simulation-distance", strconv.Itoa(g.Simulation)},
		{"spawn-protection", strconv.Itoa(g.SpawnArea)}, {"allow-flight", b(g.AllowFlight)},
		{"motd", strings.ReplaceAll(escapeProperty(motd), "\n", `\n`)},
	}
	if !rules {
		kv = append(kv, [2]string{"pvp", b(g.PvP)}, [2]string{"enable-command-block", b(g.Commands)})
	}
	return f.setProperties(kv)
}

// setProperties changes several lines of server.properties in one write and
// keeps the rest, comments included.
func (f *ServerFiles) setProperties(kv [][2]string) error {
	const name = "server.properties"
	text, _, err := f.readText(name)
	if err != nil {
		if _, serr := f.root.Lstat(name); serr == nil {
			return err
		}
		text = ""
	}
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	before := strings.Join(lines, "\n")
	for _, p := range kv {
		found := false
		for i, l := range lines {
			if k, _, ok := strings.Cut(l, "="); ok && strings.TrimSpace(k) == p[0] {
				lines[i], found = p[0]+"="+p[1], true
			}
		}
		if !found {
			lines = append(lines, p[0]+"="+p[1])
		}
	}
	after := strings.TrimLeft(strings.Join(lines, "\n"), "\n")
	if after == strings.TrimLeft(before, "\n") {
		return nil
	}
	return f.save(name, strings.NewReader(after+"\n"), maxEditSize+4096)
}

// ---- The icon ----------------------------------------------------------------

const maxIconUpload = 8 << 20

// makeIcon turns any picture into the 64×64 PNG the game shows in its server
// list: the middle square, scaled by averaging, so a photo still looks right.
func makeIcon(r io.Reader) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxIconUpload+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxIconUpload {
		return nil, errors.New("That picture is too big. Use one under 8 MB.")
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, errors.New("That isn't a picture BasaltOS can read. Use a PNG, JPEG or GIF.")
	}
	if cfg.Width < 1 || cfg.Height < 1 || cfg.Width*cfg.Height > 40_000_000 {
		return nil, errors.New("That picture is too large. Use one under 40 megapixels.")
	}
	src, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, errors.New("That picture couldn't be read. Try saving it again as a PNG.")
	}
	bounds := src.Bounds()
	side := min(bounds.Dx(), bounds.Dy())
	x0, y0 := bounds.Min.X+(bounds.Dx()-side)/2, bounds.Min.Y+(bounds.Dy()-side)/2
	out := image.NewNRGBA(image.Rect(0, 0, 64, 64))
	for y := 0; y < 64; y++ {
		for x := 0; x < 64; x++ {
			// The source pixels this one covers, at least one.
			sx0, sx1 := x0+x*side/64, x0+max((x+1)*side/64, x*side/64+1)
			sy0, sy1 := y0+y*side/64, y0+max((y+1)*side/64, y*side/64+1)
			var r, g, b, a, n uint64
			for sy := sy0; sy < sy1; sy++ {
				for sx := sx0; sx < sx1; sx++ {
					c := color.NRGBAModel.Convert(src.At(sx, sy)).(color.NRGBA)
					// Weighted by alpha, so see-through edges don't go dark.
					r += uint64(c.R) * uint64(c.A)
					g += uint64(c.G) * uint64(c.A)
					b += uint64(c.B) * uint64(c.A)
					a += uint64(c.A)
					n++
				}
			}
			px := color.NRGBA{A: uint8(a / n)}
			if a > 0 {
				px.R, px.G, px.B = uint8(r/a), uint8(g/a), uint8(b/a)
			}
			out.SetNRGBA(x, y, px)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, out); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func (a *App) gameRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/servers/{id}/game", a.withServer(func(w http.ResponseWriter, r *http.Request, s *ServerConfig) {
		f, err := openFiles(a.cfg, s.ID)
		if err != nil {
			replyErr(w, 409, err)
			return
		}
		defer f.Close()
		g := f.gameSettings()
		if l := a.mgr.get(s.ID); l != nil && hasGameRules(s.Version) {
			l.readRules(s.Version, &g)
		}
		reply(w, 200, g)
	}))
	mux.HandleFunc("PUT /api/servers/{id}/game", a.withServer(func(w http.ResponseWriter, r *http.Request, s *ServerConfig) {
		var g GameSettings
		if !readBody(w, r, &g) {
			return
		}
		f, err := openFiles(a.cfg, s.ID)
		if err != nil {
			replyErr(w, 409, err)
			return
		}
		defer f.Close()
		rules := hasGameRules(s.Version)
		before, _, _ := f.readText("server.properties")
		if err := f.setGameSettings(g, rules); err != nil {
			replyErr(w, 409, err)
			return
		}
		// A game rule works at once, so only the file asks for a restart.
		after, _, _ := f.readText("server.properties")
		if after != before {
			a.mgr.needsRestart(s.ID)
		}
		if l := a.mgr.get(s.ID); l != nil && rules && g.Rules == rulesLive {
			if err := l.setRules(s.Version, g); err != nil {
				replyErr(w, 409, fmt.Errorf("The rest is saved, but not whether players can hurt each other or command blocks work: %w", err))
				return
			}
		}
		reply(w, 200, map[string]bool{"ok": true, "restart": after != before})
	}))
	mux.HandleFunc("PUT /api/servers/{id}/icon", a.withServer(func(w http.ResponseWriter, r *http.Request, s *ServerConfig) {
		icon, err := makeIcon(r.Body)
		if err != nil {
			replyErr(w, 400, err)
			return
		}
		f, err := openFiles(a.cfg, s.ID)
		if err != nil {
			replyErr(w, 409, err)
			return
		}
		defer f.Close()
		if err := f.save(iconFile, bytes.NewReader(icon), int64(len(icon))+1); err != nil {
			replyErr(w, 409, fmt.Errorf("The icon couldn't be saved: %w", err))
			return
		}
		a.mgr.needsRestart(s.ID)
		done(w, nil)
	}))
	mux.HandleFunc("DELETE /api/servers/{id}/icon", a.withServer(func(w http.ResponseWriter, r *http.Request, s *ServerConfig) {
		f, err := openFiles(a.cfg, s.ID)
		if err != nil {
			replyErr(w, 409, err)
			return
		}
		defer f.Close()
		if _, err := f.root.Lstat(iconFile); err == nil {
			if err := f.remove(iconFile); err != nil {
				replyErr(w, 409, err)
				return
			}
		}
		a.mgr.needsRestart(s.ID)
		done(w, nil)
	}))
}
