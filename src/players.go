package main

// Players: a server's whitelist, operators and bans, without typing commands.
// While the server runs, a change goes in as the command an operator would
// type, so it applies at once and the game writes its own files. While it is
// stopped, BasaltOS edits the files the game reads at its next start. They sit
// in the server's folder, so they are reached only through ServerFiles.

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
)

const (
	whitelistFile = "whitelist.json"
	opsFile       = "ops.json"
	bansFile      = "banned-players.json"
)

// How long to wait for a running server to write its file after a command,
// so the page shows the change straight away. Tests shorten it.
var playerSettle = 3 * time.Second

var (
	playerName = regexp.MustCompile(`^[A-Za-z0-9_]{1,16}$`)
	playerUUID = regexp.MustCompile(`^[0-9a-f]{8}-?[0-9a-f]{4}-?[0-9a-f]{4}-?[0-9a-f]{4}-?[0-9a-f]{12}$`)
)

// The two places Minecraft accounts can be looked up by name. The first is
// the current one; the second is older but still answers.
var playerLookups = []string{
	"https://api.minecraftservices.com/minecraft/profile/lookup/name/",
	"https://api.mojang.com/users/profiles/minecraft/",
}

type PlayerEntry struct {
	Name   string `json:"name"`
	UUID   string `json:"uuid,omitempty"`
	Reason string `json:"reason,omitempty"`
	Since  string `json:"since,omitempty"` // when they were banned, as the game wrote it
}

type PlayersView struct {
	Status      Status            `json:"status"`
	Online      []string          `json:"online"` // names the game shows, which can be only some of them
	OnlineCount int               `json:"onlineCount"`
	WhitelistOn bool              `json:"whitelistOn"`
	Whitelist   []PlayerEntry     `json:"whitelist"`
	Ops         []PlayerEntry     `json:"ops"`
	Banned      []PlayerEntry     `json:"banned"`
	BannedIPs   []AddressEntry    `json:"bannedIPs"`
	RelayAddrs  map[string]string `json:"relayAddrs,omitempty"` // real addresses of players on through the relay, by name
	Since       map[string]int64  `json:"since,omitempty"`      // when each player on now joined, Unix seconds, by name
	Offline     bool              `json:"offline"`              // online-mode=false: names aren't checked with Minecraft's servers
}

type PlayerChange struct {
	Action string `json:"action"`
	Name   string `json:"name"`
	Reason string `json:"reason"`
}

var errNoAccount = errors.New("no such account")

// errLookup means Minecraft's servers couldn't be asked, not that the name is wrong.
type errLookup struct{ err error }

func (e errLookup) Error() string { return e.err.Error() }

// mojangLookup finds an account by name and returns its proper spelling and
// UUID.
func mojangLookup(ctx context.Context, name string) (string, string, error) {
	var last error
	for _, base := range playerLookups {
		req, err := http.NewRequestWithContext(ctx, "GET", base+url.PathEscape(name), nil)
		if err != nil {
			return "", "", err
		}
		req.Header.Set("User-Agent", userAgent)
		res, err := httpClient.Do(req)
		if err != nil {
			last = err
			continue
		}
		var p struct{ ID, Name string }
		err = json.NewDecoder(io.LimitReader(res.Body, 64<<10)).Decode(&p)
		res.Body.Close()
		switch {
		case res.StatusCode == 404 || res.StatusCode == 204:
			return "", "", errNoAccount
		case res.StatusCode != 200:
			last = fmt.Errorf("%s answered %s", req.URL.Host, res.Status)
		case err != nil || !playerName.MatchString(p.Name) || !playerUUID.MatchString(strings.ToLower(p.ID)):
			last = fmt.Errorf("%s gave an answer BasaltOS can't read", req.URL.Host)
		default:
			return p.Name, dashedUUID(p.ID), nil
		}
	}
	return "", "", errLookup{last}
}

func dashedUUID(s string) string {
	s = strings.ToLower(strings.ReplaceAll(s, "-", ""))
	if len(s) != 32 {
		return s
	}
	return s[:8] + "-" + s[8:12] + "-" + s[12:16] + "-" + s[16:20] + "-" + s[20:]
}

// offlineUUID is the UUID a server with online-mode=false gives a name, the
// same way Java's UUID.nameUUIDFromBytes does.
func offlineUUID(name string) string {
	b := md5.Sum([]byte("OfflinePlayer:" + name))
	b[6] = b[6]&0x0f | 0x30
	b[8] = b[8]&0x3f | 0x80
	return dashedUUID(hex.EncodeToString(b[:]))
}

// ---- Reading -----------------------------------------------------------------

// readList reads one of the game's JSON lists. A missing file is an empty list.
func (f *ServerFiles) readList(name string) ([]map[string]any, error) {
	text, _, err := f.readText(name)
	if err != nil {
		if _, serr := f.root.Lstat(name); serr != nil {
			return nil, nil
		}
		return nil, fmt.Errorf("%s can't be read: %w", name, err)
	}
	if strings.TrimSpace(text) == "" {
		return nil, nil
	}
	var list []map[string]any
	if err := json.Unmarshal([]byte(text), &list); err != nil {
		return nil, fmt.Errorf("%s isn't valid, so BasaltOS won't change it. Fix or delete it under Files.", name)
	}
	return list, nil
}

func (f *ServerFiles) writeList(name string, list []map[string]any) error {
	if list == nil {
		list = []map[string]any{}
	}
	b, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return err
	}
	return f.save(name, strings.NewReader(string(b)+"\n"), maxEditSize)
}

// property reads one value from server.properties.
func (f *ServerFiles) property(key string) (string, bool) {
	text, _, err := f.readText("server.properties")
	if err != nil {
		return "", false
	}
	for _, l := range strings.Split(text, "\n") {
		if k, v, ok := strings.Cut(l, "="); ok && strings.TrimSpace(k) == key {
			return strings.TrimSpace(v), true
		}
	}
	return "", false
}

func str(m map[string]any, k string) string {
	s, _ := m[k].(string)
	return s
}

func entries(list []map[string]any) []PlayerEntry {
	out := []PlayerEntry{}
	for _, e := range list {
		name := str(e, "name")
		if name == "" {
			continue
		}
		out = append(out, PlayerEntry{Name: name, UUID: str(e, "uuid"), Reason: clipText(str(e, "reason"), 200), Since: str(e, "created")})
	}
	return out
}

func findEntry(list []map[string]any, name string) int {
	for i, e := range list {
		if strings.EqualFold(str(e, "name"), name) {
			return i
		}
	}
	return -1
}

func (m *Manager) players(id string) (PlayersView, error) {
	v := PlayersView{Online: []string{}}
	l := m.get(id)
	if l == nil {
		return v, errors.New("That server no longer exists.")
	}
	l.mu.Lock()
	v.Status = l.status
	if l.status == Running && l.players != nil {
		v.Online = append(v.Online, l.players.Names...)
		v.OnlineCount = l.players.Online
	}
	if l.status == Running && len(l.relayNames) > 0 {
		v.RelayAddrs = map[string]string{}
		for _, n := range v.Online {
			if ip := l.relayNames[strings.ToLower(n)]; ip != "" {
				v.RelayAddrs[n] = ip
			}
		}
	}
	l.mu.Unlock()
	if v.Status == Running {
		m.addSince(&v, id)
	}

	f, err := openFiles(m.cfg, id)
	if err != nil {
		return v, err
	}
	defer f.Close()
	on, _ := f.property("white-list")
	v.WhitelistOn = on == "true"
	mode, _ := f.property("online-mode")
	v.Offline = mode == "false"
	for _, x := range []struct {
		file string
		to   *[]PlayerEntry
	}{{whitelistFile, &v.Whitelist}, {opsFile, &v.Ops}, {bansFile, &v.Banned}} {
		list, err := f.readList(x.file)
		if err != nil {
			return v, err
		}
		*x.to = entries(list)
	}
	list, err := f.readList(ipBansFile)
	if err != nil {
		return v, err
	}
	v.BannedIPs = addressEntries(list)
	return v, nil
}

// ---- Changing ----------------------------------------------------------------

type playerAction struct {
	file    string
	add     bool   // looks the name up, and refuses one already listed
	command string // what an operator would type, before the name
	already string // why it can't be done, when the name is or isn't listed
}

var playerActions = map[string]playerAction{
	"whitelist-add":    {file: whitelistFile, add: true, command: "whitelist add", already: "%s is already on the whitelist."},
	"whitelist-remove": {file: whitelistFile, command: "whitelist remove", already: "%s isn't on the whitelist."},
	"op":               {file: opsFile, add: true, command: "op", already: "%s is already an operator."},
	"deop":             {file: opsFile, command: "deop", already: "%s isn't an operator."},
	"ban":              {file: bansFile, add: true, command: "ban", already: "%s is already banned."},
	"pardon":           {file: bansFile, command: "pardon", already: "%s isn't banned."},
}

// changePlayers applies one change and returns the lists as they are after it.
func (m *Manager) changePlayers(ctx context.Context, id string, c PlayerChange) (PlayersView, error) {
	m.playersMu.Lock()
	defer m.playersMu.Unlock()
	l := m.get(id)
	if l == nil {
		return PlayersView{}, errors.New("That server no longer exists.")
	}
	st := l.state()
	running := st == Running
	if !running && st != Stopped && st != Crashed {
		return PlayersView{}, errors.New("Wait until the server has started or stopped, then try again.")
	}
	f, err := openFiles(m.cfg, id)
	if err != nil {
		return PlayersView{}, err
	}
	defer f.Close()

	switch c.Action {
	case "whitelist-on", "whitelist-off":
		on := c.Action == "whitelist-on"
		if running {
			before := f.modified("server.properties")
			if err := m.command(id, "whitelist "+map[bool]string{true: "on", false: "off"}[on]); err != nil {
				return PlayersView{}, err
			}
			f.settle(ctx, "server.properties", before)
		} else if err := f.setProperty("white-list", strconv.FormatBool(on)); err != nil {
			return PlayersView{}, err
		}
		return m.players(id)
	case "ban-ip", "pardon-ip":
		return m.banAddress(ctx, id, l, f, running, c)
	case "kick":
		if !running {
			return PlayersView{}, errors.New("The server isn't running, so nobody is there to remove.")
		}
		if !playerName.MatchString(c.Name) {
			return PlayersView{}, errors.New("Type a Minecraft name: up to 16 letters, digits and underscores.")
		}
		if err := m.command(id, "kick "+c.Name); err != nil {
			return PlayersView{}, err
		}
		return m.players(id)
	}

	act, ok := playerActions[c.Action]
	if !ok {
		return PlayersView{}, errors.New("That request could not be read.")
	}
	name := strings.TrimSpace(c.Name)
	if !playerName.MatchString(name) {
		return PlayersView{}, errors.New("Type a Minecraft name: up to 16 letters, digits and underscores.")
	}
	// A reason goes into a command line, so line breaks and other control
	// characters become spaces and can't start a second command.
	reason := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, c.Reason)
	reason = clipText(strings.Join(strings.Fields(cleanLine(reason)), " "), 200)
	list, err := f.readList(act.file)
	if err != nil {
		return PlayersView{}, err
	}
	at := findEntry(list, name)
	if act.add == (at >= 0) {
		if at >= 0 {
			name = str(list[at], "name")
		}
		return PlayersView{}, fmt.Errorf(act.already, name)
	}

	uuid := ""
	if act.add {
		mode, _ := f.property("online-mode")
		if mode == "false" {
			uuid = offlineUUID(name)
		} else {
			lookup := m.lookupPlayer
			if lookup == nil {
				lookup = mojangLookup
			}
			proper, uid, err := lookup(ctx, name)
			var down errLookup
			switch {
			case errors.Is(err, errNoAccount):
				return PlayersView{}, fmt.Errorf("No Minecraft account is called %s. Check the spelling.", name)
			case errors.As(err, &down) && running:
				// The game asks Minecraft's servers itself; let it try.
			case err != nil:
				return PlayersView{}, errors.New("Couldn't check that name with Minecraft's servers. Check this machine's internet connection, or start the server and try again.")
			default:
				name, uuid = proper, uid
			}
		}
	} else {
		name = str(list[at], "name")
	}

	if running {
		line := act.command + " " + name
		if c.Action == "ban" && reason != "" {
			line += " " + reason
		}
		before := f.modified(act.file)
		if err := m.command(id, line); err != nil {
			return PlayersView{}, err
		}
		f.settle(ctx, act.file, before)
		return m.players(id)
	}

	if act.add {
		e := map[string]any{"uuid": uuid, "name": name}
		switch c.Action {
		case "op":
			level := 4
			if s, ok := f.property("op-permission-level"); ok {
				if n, err := strconv.Atoi(s); err == nil && n >= 1 && n <= 4 {
					level = n
				}
			}
			e["level"], e["bypassesPlayerLimit"] = level, false
		case "ban":
			if reason == "" {
				reason = "Banned by an operator."
			}
			e["created"] = time.Now().Format("2006-01-02 15:04:05 -0700")
			e["source"], e["expires"], e["reason"] = "BasaltOS", "forever", reason
		}
		list = append(list, e)
	} else {
		list = append(list[:at], list[at+1:]...)
	}
	if err := f.writeList(act.file, list); err != nil {
		return PlayersView{}, err
	}
	return m.players(id)
}

func (f *ServerFiles) modified(name string) time.Time {
	if i, err := f.root.Stat(name); err == nil {
		return i.ModTime()
	}
	return time.Time{}
}

// settle waits a moment for the game to write a file after a command.
func (f *ServerFiles) settle(ctx context.Context, name string, before time.Time) {
	end := time.Now().Add(playerSettle)
	for time.Now().Before(end) && ctx.Err() == nil {
		if !f.modified(name).Equal(before) {
			time.Sleep(100 * time.Millisecond) // let it finish writing
			return
		}
		time.Sleep(150 * time.Millisecond)
	}
}

// addSince says since when each player has been on. The game's own list
// names at most a dozen of them, at random, so anyone else the console saw
// join is added to it.
func (m *Manager) addSince(v *PlayersView, id string) {
	on := m.sessions.onNow(id)
	if len(on) == 0 {
		return
	}
	v.Since = map[string]int64{}
	listed := map[string]bool{}
	for _, n := range v.Online {
		listed[strings.ToLower(n)] = true
	}
	for _, key := range slices.Sorted(maps.Keys(on)) {
		if !listed[key] {
			v.Online = append(v.Online, on[key].Name)
		}
	}
	for _, n := range v.Online {
		if e, ok := on[strings.ToLower(n)]; ok {
			v.Since[n] = e.Joined
		}
	}
	v.OnlineCount = max(v.OnlineCount, len(v.Online))
}

// playerRoutes are the web page's requests for players: whitelist, operators and bans.
func (a *App) playerRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/servers/{id}/players", a.withServer(func(w http.ResponseWriter, r *http.Request, s *ServerConfig) {
		v, err := a.mgr.players(s.ID)
		if err != nil {
			replyErr(w, 409, err)
			return
		}
		reply(w, 200, v)
	}))
	mux.HandleFunc("POST /api/servers/{id}/players", a.withServer(func(w http.ResponseWriter, r *http.Request, s *ServerConfig) {
		var c PlayerChange
		if !readBody(w, r, &c) {
			return
		}
		v, err := a.mgr.changePlayers(r.Context(), s.ID, c)
		if err != nil {
			replyErr(w, 409, err)
			return
		}
		reply(w, 200, v)
	}))
	mux.HandleFunc("POST /api/servers/{id}/addons/{action}", a.withServer(func(w http.ResponseWriter, r *http.Request, s *ServerConfig) {
		var req struct{ File string }
		if readBody(w, r, &req) {
			lock := a.addonLocks.of(s.ID)
			lock.Lock()
			defer lock.Unlock()
			done(w, a.mgr.changeAddon(s, req.File, r.PathValue("action")))
		}
	}))
}
