package main

// Sessions remembers who played when on each server: when each player
// joined, when they left, and how long they stayed, for the last five weeks.
// It is read from the game's own console lines, so it works the same for
// every loader and needs nothing installed in the game.
//
// Console lines are written by the game and its plugins, so they are
// untrusted text. Only proper Minecraft names are accepted, and each server
// keeps a limited number of sessions a day, per player and in all, so a log
// flooded with made-up joins can't fill the disk. The record lives in
// /data/system, outside the server's folder, so a plugin can't change it.

import (
	"context"
	"encoding/json"
	"log"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	sessionsKeep      = 35 * 24 * time.Hour // five weeks
	sessionsSave      = 5 * time.Minute
	sessionsPerDay    = 400   // sessions begun on one server in 24 hours
	sessionsPerPlayer = 40    // of them by one player
	sessionsMax       = 15000 // in all, whatever the clock says
	sessionsPage      = 150   // sessions sent to the page at a time
	sessionsPlayers   = 200   // players sent with their totals
)

// How a session ended, when it wasn't by the player leaving.
const (
	endStop  = "stop"  // the server stopped
	endCrash = "crash" // the server crashed
	endLost  = "lost"  // BasaltOS itself stopped; the time is when it last looked
)

// A Java name, or a Bedrock one from Floodgate, which starts with a dot.
var sessionName = regexp.MustCompile(`^\.?[A-Za-z0-9_]{3,16}$`)

// What follows the log prefix in the lines that mean a player is in or out.
// The vanilla game writes these for every loader: "logged in" and "lost
// connection" even when a plugin hides the join and leave messages.
var (
	sessionJoin = regexp.MustCompile(`^(\.?[A-Za-z0-9_]{3,16})(?: \(formerly known as \.?[A-Za-z0-9_]{1,16}\))? joined the game$`)
	sessionIn   = regexp.MustCompile(`^(\.?[A-Za-z0-9_]{3,16})\[[^\]]{0,80}\] logged in with entity id [0-9]+`)
	sessionOut  = regexp.MustCompile(`^(\.?[A-Za-z0-9_]{3,16})(?: left the game$| lost connection: )`)
)

// sessionLine reads a join or a leave from one console line. The name must
// come straight after the first "]: ", where the log prefix ends, so a chat
// message that contains such a line can't pass for one: chat puts the
// sender's name there, in angle brackets.
func sessionLine(line string) (name string, joined, ok bool) {
	if !strings.HasPrefix(line, "[") || len(line) > 512 {
		return "", false, false
	}
	i := strings.Index(line, "]: ")
	if i < 0 {
		return "", false, false
	}
	rest := line[i+3:]
	if m := sessionJoin.FindStringSubmatch(rest); m != nil {
		return m[1], true, true
	}
	if m := sessionIn.FindStringSubmatch(rest); m != nil {
		return m[1], true, true
	}
	if m := sessionOut.FindStringSubmatch(rest); m != nil {
		return m[1], false, true
	}
	return "", false, false
}

type playSession struct {
	Name   string `json:"n"`
	Joined int64  `json:"j"`           // Unix seconds
	Left   int64  `json:"l,omitempty"` // 0 while they're on
	End    string `json:"w,omitempty"` // endStop, endCrash or endLost; empty when they left
	Addr   string `json:"a,omitempty"` // their real address, if they came through BasaltOS Relay
}

type sessionLog struct {
	list  []playSession  // oldest first
	open  map[string]int // lowercased name → their open session in list
	alive int64          // when the server was last seen with players on
}

func (g *sessionLog) reindex() {
	g.open = map[string]int{}
	for i, e := range g.list {
		if e.Left == 0 {
			g.open[strings.ToLower(e.Name)] = i
		}
	}
}

type Sessions struct {
	dir   string
	mu    sync.Mutex
	data  map[string]*sessionLog
	dirty map[string]bool
	now   func() time.Time
}

func newSessions(cfg Config) *Sessions { return newSessionsAt(cfg, time.Now) }

func newSessionsAt(cfg Config, now func() time.Time) *Sessions {
	s := &Sessions{dir: filepath.Join(cfg.DataDir, "system", "sessions"), data: map[string]*sessionLog{}, dirty: map[string]bool{}, now: now}
	entries, _ := os.ReadDir(s.dir)
	for _, e := range entries {
		id, ok := cutJSON(e.Name())
		if !ok || !e.Type().IsRegular() {
			continue
		}
		if g := s.load(id); g != nil {
			s.data[id] = g
		}
	}
	return s
}

func (s *Sessions) path(id string) string { return filepath.Join(s.dir, filepath.Base(id)+".json") }

// load reads a saved record, keeping only sessions that make sense. Anyone
// still on when it was saved was cut off when BasaltOS stopped, since the
// game servers stop with it, so their session ends when it last looked.
func (s *Sessions) load(id string) *sessionLog {
	b, err := os.ReadFile(s.path(id))
	if err != nil || len(b) > 4<<20 {
		return nil
	}
	var saved struct {
		Alive    int64
		Sessions []playSession
	}
	if json.Unmarshal(b, &saved) != nil {
		return nil
	}
	now := s.now().Unix()
	oldest, newest := s.now().Add(-sessionsKeep).Unix(), now+86400
	g := &sessionLog{alive: saved.Alive}
	changed := false
	for _, e := range saved.Sessions {
		if !sessionName.MatchString(e.Name) || e.Joined <= 0 || e.Joined > newest || e.Left < 0 || e.Left > newest ||
			(e.Left != 0 && e.Left < e.Joined) || !slices.Contains([]string{"", endStop, endCrash, endLost}, e.End) {
			changed = true
			continue
		}
		if e.Addr != "" {
			a, err := netip.ParseAddr(e.Addr)
			if err != nil || a.Zone() != "" {
				e.Addr = ""
			} else {
				e.Addr = a.Unmap().String()
			}
		}
		if e.Left == 0 {
			e.Left, e.End, changed = min(max(saved.Alive, e.Joined), max(now, e.Joined)), endLost, true
		}
		if e.Left <= oldest {
			changed = true
			continue
		}
		g.list = append(g.list, e)
	}
	slices.SortStableFunc(g.list, func(a, b playSession) int { return int(a.Joined - b.Joined) })
	if len(g.list) > sessionsMax {
		g.list, changed = g.list[len(g.list)-sessionsMax:], true
	}
	g.reindex()
	if changed {
		s.dirty[id] = true
	}
	return g
}

func (s *Sessions) server(id string) *sessionLog {
	g := s.data[id]
	if g == nil {
		g = &sessionLog{open: map[string]int{}}
		s.data[id] = g
	}
	return g
}

// see reads one console line of a running server. addr gives the real
// address of a player who came through BasaltOS Relay.
func (s *Sessions) see(id, line string, addr func(name string) string) {
	if s == nil {
		return
	}
	name, joined, ok := sessionLine(line)
	switch {
	case !ok:
	case joined:
		a := ""
		if addr != nil {
			a = addr(name)
		}
		s.join(id, name, a)
	default:
		s.leave(id, name)
	}
}

func (s *Sessions) join(id, name, addr string) {
	if !sessionName.MatchString(name) {
		return
	}
	now := s.now().Unix()
	s.mu.Lock()
	defer s.mu.Unlock()
	g := s.server(id)
	key := strings.ToLower(name)
	if _, on := g.open[key]; on {
		return // the second line about the same join
	}
	// Count back over the last day. Sessions are in order, and there are at
	// most sessionsPerDay of them, so this stays short however many lines come.
	day, mine := 0, 0
	for i := len(g.list) - 1; i >= 0 && g.list[i].Joined > now-86400; i-- {
		day++
		if strings.EqualFold(g.list[i].Name, name) {
			mine++
		}
	}
	if day >= sessionsPerDay || mine >= sessionsPerPlayer {
		return
	}
	if a, err := netip.ParseAddr(addr); err == nil && a.Zone() == "" {
		addr = a.Unmap().String()
	} else {
		addr = ""
	}
	g.list = append(g.list, playSession{Name: name, Joined: now, Addr: addr})
	g.open[key] = len(g.list) - 1
	if len(g.list) > sessionsMax {
		s.trim(g, now)
	}
	s.dirty[id] = true
}

func (s *Sessions) leave(id, name string) {
	now := s.now().Unix()
	s.mu.Lock()
	defer s.mu.Unlock()
	g := s.data[id]
	if g == nil {
		return
	}
	key := strings.ToLower(name)
	i, on := g.open[key]
	if !on {
		return
	}
	g.list[i].Left = max(now, g.list[i].Joined)
	delete(g.open, key)
	s.dirty[id] = true
}

// endAll ends the session of everyone still on, when the server stops or
// crashes: the game may not say they left.
func (s *Sessions) endAll(id, why string) {
	if s == nil {
		return
	}
	now := s.now().Unix()
	s.mu.Lock()
	defer s.mu.Unlock()
	g := s.data[id]
	if g == nil || len(g.open) == 0 {
		return
	}
	for _, i := range g.open {
		g.list[i].Left, g.list[i].End = max(now, g.list[i].Joined), why
	}
	g.open = map[string]int{}
	s.dirty[id] = true
}

// trim drops sessions that ended over five weeks ago, and the oldest past
// sessionsMax.
func (s *Sessions) trim(g *sessionLog, now int64) bool {
	oldest := now - int64(sessionsKeep/time.Second)
	n := len(g.list)
	g.list = slices.DeleteFunc(g.list, func(e playSession) bool { return e.Left != 0 && e.Left <= oldest })
	if len(g.list) > sessionsMax {
		g.list = g.list[len(g.list)-sessionsMax:]
	}
	if len(g.list) == n {
		return false
	}
	g.list = slices.Clip(g.list)
	g.reindex()
	return true
}

// forget drops a deleted server's record.
func (s *Sessions) forget(id string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	delete(s.data, id)
	delete(s.dirty, id)
	s.mu.Unlock()
	os.Remove(s.path(id))
}

// save writes what changed. A server with players on is written each time
// with the time, so after a power cut their sessions end close to when it
// happened.
func (s *Sessions) save() {
	now := s.now().Unix()
	s.mu.Lock()
	out := map[string][]byte{}
	for id, g := range s.data {
		if s.trim(g, now) {
			s.dirty[id] = true
		}
		if len(g.open) > 0 {
			g.alive, s.dirty[id] = now, true
		}
		if !s.dirty[id] {
			continue
		}
		list := g.list
		if list == nil {
			list = []playSession{}
		}
		out[id], _ = json.Marshal(map[string]any{"alive": g.alive, "sessions": list})
	}
	s.dirty = map[string]bool{}
	s.mu.Unlock()
	for id, b := range out {
		if err := writeFileAtomic(s.path(id), b, 0o600); err != nil {
			log.Printf("sessions: %v", err)
		}
	}
}

func (s *Sessions) run(ctx context.Context) {
	t := time.NewTicker(sessionsSave)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return // saved when shutting down, after the servers stop
		case <-t.C:
			s.save()
		}
	}
}

// ---- For the page --------------------------------------------------------

type SessionEntry struct {
	Name   string `json:"name"`
	Joined int64  `json:"joined"`
	Left   int64  `json:"left,omitempty"` // missing while they're on
	End    string `json:"end,omitempty"`  // stop, crash or lost, when they didn't leave themselves
	Addr   string `json:"addr,omitempty"`
}

type PlayerTime struct {
	Name     string `json:"name"`
	Seconds  int64  `json:"seconds"`
	Sessions int    `json:"sessions"`
	Last     int64  `json:"last,omitempty"` // when they last left; missing while they're on
}

type SessionsView struct {
	Now         int64          `json:"now"`
	Days        int            `json:"days"`
	Online      []SessionEntry `json:"online"`
	Sessions    []SessionEntry `json:"sessions"` // newest first
	More        bool           `json:"more"`     // older ones can be asked for with ?before=
	Players     []PlayerTime   `json:"players"`  // on now first, then by when they were last seen
	PlayerCount int            `json:"playerCount"`
}

// The same fields with the page's names; the file keeps short ones.
func entryOf(e playSession) SessionEntry { return SessionEntry(e) }

// view gives the sessions begun before before (all, if 0), and everyone's
// time over the whole five weeks.
func (s *Sessions) view(id string, before int64) SessionsView {
	now := s.now().Unix()
	oldest := now - int64(sessionsKeep/time.Second)
	v := SessionsView{Now: now, Days: int(sessionsKeep / (24 * time.Hour)), Online: []SessionEntry{}, Sessions: []SessionEntry{}, Players: []PlayerTime{}}
	s.mu.Lock()
	var list []playSession
	if g := s.data[id]; g != nil {
		list = slices.Clone(g.list)
	}
	s.mu.Unlock()

	totals := map[string]*PlayerTime{}
	for _, e := range list {
		end := e.Left
		if end == 0 {
			end = now
			v.Online = append(v.Online, entryOf(e))
		}
		if end <= oldest {
			continue
		}
		key := strings.ToLower(e.Name)
		p := totals[key]
		if p == nil {
			p = &PlayerTime{}
			totals[key] = p
		}
		p.Name = e.Name // the latest spelling
		p.Seconds += max(0, end-max(e.Joined, oldest))
		p.Sessions++
		p.Last = max(p.Last, e.Left)
	}
	// Someone on now hasn't left yet, whatever they did before.
	for _, e := range v.Online {
		totals[strings.ToLower(e.Name)].Last = 0
	}
	for i := len(list) - 1; i >= 0; i-- {
		if before > 0 && list[i].Joined >= before {
			continue
		}
		if len(v.Sessions) == sessionsPage {
			v.More = true
			break
		}
		v.Sessions = append(v.Sessions, entryOf(list[i]))
	}
	for _, p := range totals {
		v.Players = append(v.Players, *p)
	}
	v.PlayerCount = len(v.Players)
	slices.SortFunc(v.Players, func(a, b PlayerTime) int {
		switch {
		case (a.Last == 0) != (b.Last == 0):
			if a.Last == 0 {
				return -1
			}
			return 1
		case a.Last != b.Last:
			return int(b.Last - a.Last)
		}
		return strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name))
	})
	if len(v.Players) > sessionsPlayers {
		v.Players = v.Players[:sessionsPlayers]
	}
	return v
}

// onNow gives the open session of each player still on, by lowercased name.
func (s *Sessions) onNow(id string) map[string]SessionEntry {
	out := map[string]SessionEntry{}
	if s == nil {
		return out
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if g := s.data[id]; g != nil {
		for key, i := range g.open {
			out[key] = entryOf(g.list[i])
		}
	}
	return out
}
