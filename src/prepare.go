package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Preparing a world generates the land around spawn before anyone walks
// there, which is where most of the lag on a new server comes from. Chunky
// does the work, as an ordinary plugin or mod from Modrinth, checked against
// Modrinth's hash and run in the game's sandbox, like BlueMap. BasaltOS
// types Chunky's commands into the console, the same way as the Console tab,
// and reads its progress back from the console.

const chunkyProject = "fALzjamp" // Chunky on Modrinth

// Radius limits for the page, in blocks around spawn.
const (
	prepareMin  = 500
	prepareMax  = 10000
	prepareStep = 500
	// A generated overworld chunk takes about this much disk on average.
	// The page uses the same figure for its estimate.
	prepareChunkBytes = 6 << 10
)

type PrepareView struct {
	Added   bool    `json:"added"`             // Chunky is in the server's mods or plugins
	Pending bool    `json:"pending,omitempty"` // added since the server started, so it isn't loaded yet
	State   string  `json:"state,omitempty"`   // starting, running, paused, done, cancelled
	Chunks  int64   `json:"chunks,omitempty"`
	Percent float64 `json:"percent,omitempty"`
	ETA     string  `json:"eta,omitempty"` // h:mm:ss, as Chunky says it
	Radius  int     `json:"radius,omitempty"`
}

// prepareBytes is about how much disk preparing a square of this radius
// takes, counting the whole square as new.
func prepareBytes(radius int) int64 {
	side := int64(2*radius/16 + 1)
	return side * side * prepareChunkBytes
}

// Chunky's console lines, straight after the game's log prefix, so a chat
// message (which puts the sender in angle brackets first) can't pass for
// one. Chunky adds "[Chunky] " in front of its own messages.
const chunkyPrefix = `^\[[^\]]{0,40}\](?: \[[^\]]{0,80}\])*: \[Chunky\] `

var (
	chunkyRunning = regexp.MustCompile(chunkyPrefix + `Task running for \S{1,100}\. Processed: ([\d,.]{1,20}) chunks \(([\d.,]{1,8})%\), ETA: (\d{1,4}:\d\d:\d\d)`)
	chunkyDone    = regexp.MustCompile(chunkyPrefix + `Task finished for \S{1,100}\. Processed: ([\d,.]{1,20}) chunks`)
	chunkyStarted = regexp.MustCompile(chunkyPrefix + `Task (?:started|continuing) (?:in|for) \S{1,100}`)
	chunkyEnded   = regexp.MustCompile(chunkyPrefix + `Task (paused|stopped|cancelled) for \S{1,100}\.`)
)

// count reads a chunk count, whatever separates the thousands.
func count(s string) int64 {
	n, _ := strconv.ParseInt(strings.NewReplacer(",", "", ".", "").Replace(s), 10, 64)
	return n
}

// takePrepare follows Chunky's progress. The running lines come every second
// or so and would bury the console, so they are kept off it (the page shows
// them); the rest stay.
func (l *Live) takePrepare(line string) bool {
	if !strings.Contains(line, "[Chunky] Task ") {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	p := l.prep
	if p == nil {
		p = &PrepareView{}
	}
	hide := false
	if m := chunkyRunning.FindStringSubmatch(line); m != nil {
		p.State, p.Chunks, p.Percent, p.ETA, hide = "running", count(m[1]), min(number(m[2]), 100), m[3], true
	} else if m := chunkyDone.FindStringSubmatch(line); m != nil {
		p.State, p.Chunks, p.Percent, p.ETA = "done", count(m[1]), 100, ""
	} else if m := chunkyEnded.FindStringSubmatch(line); m != nil {
		p.State, p.ETA = map[string]string{"paused": "paused", "stopped": "paused", "cancelled": "cancelled"}[m[1]], ""
	} else if chunkyStarted.MatchString(line) {
		p.State = "running"
	} else {
		return false
	}
	l.prep = p
	return hide
}

// prepare adds Chunky, or starts, pauses, continues or cancels preparing
// the world. Adding changes the server's files, so the caller holds its
// add-on lock.
func (m *Manager) prepare(ctx context.Context, id, action string, radius int) error {
	s := m.store.server(id)
	l := m.get(id)
	if s == nil || l == nil {
		return errors.New("That server no longer exists.")
	}
	if _, ok := addonKinds[s.Kind]; !ok {
		return errors.New("Vanilla servers can't load plugins or mods, so BasaltOS can't prepare their world. Create a Paper, Purpur, Fabric, Quilt, NeoForge or Forge server for this.")
	}
	if action == "add" {
		if s.hasProject(chunkyProject) {
			return nil
		}
		if _, err := m.installAddon(ctx, s, chunkyProject, preferLoaders(s.Kind)...); err != nil {
			return installFailed("Chunky", s, err)
		}
		l.mu.Lock()
		l.chunkyPending = l.status.alive()
		l.mu.Unlock()
		return nil
	}
	if !s.hasProject(chunkyProject) {
		return errors.New("Add Chunky first. It does the work.")
	}
	l.mu.Lock()
	st, pending := l.status, l.chunkyPending
	l.mu.Unlock()
	if st != Running {
		return errors.New("Start the server first. The world is prepared while it runs.")
	}
	if pending {
		return errors.New("Restart the server first, so Chunky loads.")
	}
	var lines []string
	switch action {
	case "start":
		if radius < prepareMin || radius > prepareMax || radius%prepareStep != 0 {
			return fmt.Errorf("Choose a distance from %d to %d blocks, in steps of %d.", prepareMin, prepareMax, prepareStep)
		}
		if need, free := prepareBytes(radius), freeSpace(m.cfg.DataDir); need > free {
			return fmt.Errorf("That needs about %s of disk and %s is free. Choose a smaller distance.", sizeText(need), sizeText(max(free, 0)))
		}
		// Around the world's spawn. confirm starts afresh if Chunky still
		// has an old task for this world, and does nothing otherwise.
		lines = []string{"chunky spawn", "chunky radius " + strconv.Itoa(radius), "chunky start", "chunky confirm"}
		l.mu.Lock()
		l.prep = &PrepareView{State: "starting", Radius: radius}
		l.mu.Unlock()
	case "pause":
		lines = []string{"chunky pause"}
	case "continue":
		lines = []string{"chunky continue"}
	case "cancel":
		lines = []string{"chunky cancel", "chunky confirm"}
	default:
		return errors.New("Choose to start, pause, continue or cancel.")
	}
	for _, line := range lines {
		if err := m.command(id, line); err != nil {
			return err
		}
	}
	return nil
}

// prepareView is what the server's page shows, for servers that can load
// Chunky.
func prepareView(s *ServerConfig, l *Live) *PrepareView {
	if _, ok := addonKinds[s.Kind]; !ok {
		return nil
	}
	v := &PrepareView{Added: s.hasProject(chunkyProject), Pending: l.chunkyPending}
	if l.prep != nil && l.status.alive() {
		p := *l.prep
		p.Added, p.Pending = v.Added, v.Pending
		v = &p
	}
	return v
}

func (a *App) prepareRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/servers/{id}/prepare", a.withServer(func(w http.ResponseWriter, r *http.Request, s *ServerConfig) {
		var req struct {
			Action string `json:"action"`
			Radius int    `json:"radius"`
		}
		if !readBody(w, r, &req) {
			return
		}
		if req.Action == "add" {
			lock := a.addonLocks.of(s.ID)
			lock.Lock()
			defer lock.Unlock()
		}
		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Minute)
		defer cancel()
		done(w, a.mgr.prepare(ctx, s.ID, req.Action, req.Radius))
	}))
}
