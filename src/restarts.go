package main

// Restarts: bringing a crashed server back, and restarting servers once a day.
// Big modpacks leak memory over days of play, so a daily restart keeps them
// smooth; players get warnings in chat before it happens.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"
)

// A server that keeps crashing is left alone after crashTries tries within
// crashWindow, so a broken mod doesn't make it start and crash forever.
type crashRule struct {
	tries  int
	window time.Duration
	wait   time.Duration // before starting it again
}

var defaultCrashRule = crashRule{tries: 3, window: 10 * time.Minute, wait: 10 * time.Second}

// afterExit runs when a server's process has ended. If it crashed, it is
// started again, unless it keeps crashing.
func (m *Manager) afterExit(id string, done chan struct{}) {
	<-done
	m.serverUp(id, false)
	l := m.get(id)
	s := m.store.server(id)
	if l == nil || s == nil {
		return
	}
	l.mu.Lock()
	crashed, why, gone := l.status == Crashed, l.message, l.deleted
	l.mu.Unlock()
	if crashed && !gone && (s.CrashRestartOff || !s.WantRunning) {
		m.alerts.send("crash", "crash "+id, discordEscape(s.Name)+": "+why+" Restarting after a crash is off, so it stays stopped.")
	}
	if s.CrashRestartOff || !s.WantRunning {
		return
	}
	rule := m.crash
	now := time.Now()
	l.mu.Lock()
	if l.status != Crashed || l.deleted {
		l.mu.Unlock()
		return
	}
	recent := []time.Time{now}
	for _, t := range l.crashes {
		if now.Sub(t) < rule.window {
			recent = append(recent, t)
		}
	}
	l.crashes = recent
	why = l.message
	l.mu.Unlock()
	if len(recent) > rule.tries {
		m.alerts.send("crash", "gave up "+id, fmt.Sprintf("%s crashed %d times within %d minutes, so BasaltOS stopped starting it again. Its console shows why.", discordEscape(s.Name), len(recent), int(rule.window.Minutes())))
		l.addLine(fmt.Sprintf("[BasaltOS] It crashed %d times within %d minutes, so BasaltOS won't start it again by itself", len(recent), int(rule.window.Minutes())))
		l.set(Crashed, fmt.Sprintf("It crashed %d times within %d minutes, so BasaltOS stopped starting it again. The console shows why. Start it yourself once it's fixed.", len(recent), int(rule.window.Minutes())))
		return
	}
	m.alerts.send("crash", "crash "+id, fmt.Sprintf("%s: %s BasaltOS is starting it again.", discordEscape(s.Name), why))
	l.addLine(fmt.Sprintf("[BasaltOS] Starting it again in %d seconds (try %d of %d)", int(rule.wait.Seconds()), len(recent), rule.tries))
	l.setMessage(strings.TrimSuffix(why, ".") + fmt.Sprintf(". BasaltOS starts it again in %d seconds.", int(rule.wait.Seconds())))
	time.Sleep(rule.wait)

	// Someone may have started, stopped or deleted it meanwhile.
	l.mu.Lock()
	still := l.status == Crashed && !l.deleted
	l.mu.Unlock()
	m.mu.Lock()
	shutting := m.stopping
	m.mu.Unlock()
	if s := m.store.server(id); !still || shutting || s == nil || s.CrashRestartOff || !s.WantRunning {
		return
	}
	if err := m.start(id); err != nil {
		l.addLine("[BasaltOS] Couldn't start it again: " + err.Error())
		l.set(Crashed, "It crashed, and starting it again failed: "+err.Error())
	}
}

var restartTime = regexp.MustCompile(`^([01][0-9]|2[0-3]):[0-5][0-9]$`)

// setRestarts changes whether a server comes back after a crash, and when it
// restarts each day ("" for never).
func (m *Manager) setRestarts(id string, crash bool, at string) error {
	at = strings.TrimSpace(at)
	if at != "" && !restartTime.MatchString(at) {
		return errors.New("Choose a time like 05:00, or leave it empty for no daily restart.")
	}
	if m.store.server(id) == nil {
		return errors.New("That server no longer exists.")
	}
	return m.store.updateServer(id, func(c *ServerConfig) { c.CrashRestartOff, c.RestartAt = !crash, at })
}

// ---- Daily restarts ----------------------------------------------------------

// Warnings in chat before a daily restart.
var restartWarnings = []time.Duration{15 * time.Minute, 5 * time.Minute, time.Minute, 10 * time.Second}

type Restarts struct {
	mgr     *Manager
	backups *Backups // a restart waits for a backup in progress
	now     func() time.Time
	tick    time.Duration

	mu    sync.Mutex
	plans map[string]restartPlan // by server, while it runs
}

type restartPlan struct {
	at     time.Time // the restart this plan is for
	warned int       // how many of restartWarnings have been said
}

func newRestarts(m *Manager, b *Backups) *Restarts {
	return &Restarts{mgr: m, backups: b, now: time.Now, tick: 5 * time.Second, plans: map[string]restartPlan{}}
}

// nextAt is the next time the clock in the person's zone shows hh:mm.
func nextAt(after time.Time, hhmm string, loc *time.Location) time.Time {
	var hh, mm int
	fmt.Sscanf(hhmm, "%d:%d", &hh, &mm)
	t := after.In(loc)
	next := time.Date(t.Year(), t.Month(), t.Day(), hh, mm, 0, 0, loc)
	if !next.After(t) {
		next = time.Date(t.Year(), t.Month(), t.Day()+1, hh, mm, 0, 0, loc)
	}
	return next
}

func (r *Restarts) run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(r.tick):
		}
		r.check()
	}
}

// check warns and restarts servers whose time has come. Only a running server
// has a plan, so one started after its restart time isn't restarted at once.
func (r *Restarts) check() {
	now := r.now()
	loc := r.backups.zone()
	var due []string
	r.mu.Lock()
	seen := map[string]bool{}
	for _, s := range r.mgr.store.view().Servers {
		l := r.mgr.get(s.ID)
		if l == nil || s.RestartAt == "" || !restartTime.MatchString(s.RestartAt) {
			continue
		}
		l.mu.Lock()
		running := l.status == Running
		l.mu.Unlock()
		if !running {
			continue
		}
		seen[s.ID] = true
		p, had := r.plans[s.ID]
		if had && !now.Before(p.at) {
			// Its time came while it ran. A tick that was late by more than
			// a minute (the machine slept) skips this one.
			delete(r.plans, s.ID)
			if now.Sub(p.at) < time.Minute {
				due = append(due, s.ID)
			}
			continue
		}
		next := nextAt(now, s.RestartAt, loc)
		if !had || !p.at.Equal(next) {
			p = restartPlan{at: next}
			// Warnings whose time had already passed when the plan was made
			// (it was just started, or the time was just set) are skipped.
			for p.warned < len(restartWarnings) && next.Sub(now) < restartWarnings[p.warned]-r.tick {
				p.warned++
			}
		}
		left := next.Sub(now)
		if p.warned < len(restartWarnings) && left <= restartWarnings[p.warned] {
			for p.warned < len(restartWarnings) && left <= restartWarnings[p.warned] {
				p.warned++
			}
			_ = r.mgr.command(s.ID, "say The server restarts in "+inWords(left)+".")
		}
		r.plans[s.ID] = p
	}
	for id := range r.plans {
		if !seen[id] {
			delete(r.plans, id)
		}
	}
	r.mu.Unlock()
	for _, id := range due {
		go r.restart(id)
	}
}

// inWords says a short wait the way the warnings do: "5 minutes", "10 seconds".
func inWords(d time.Duration) string {
	if d >= time.Minute {
		n := int((d + 30*time.Second) / time.Minute)
		if n == 1 {
			return "1 minute"
		}
		return fmt.Sprintf("%d minutes", n)
	}
	n := max(int((d+500*time.Millisecond)/time.Second), 1)
	if n == 1 {
		return "1 second"
	}
	return fmt.Sprintf("%d seconds", n)
}

// restart stops a server and starts it again, after any backup in progress.
func (r *Restarts) restart(id string) {
	r.backups.work.Lock()
	defer r.backups.work.Unlock()
	l := r.mgr.get(id)
	if l == nil {
		return
	}
	l.mu.Lock()
	running := l.status == Running
	l.mu.Unlock()
	if !running {
		return
	}
	l.addLine("[BasaltOS] Daily restart")
	if err := r.mgr.stop(id, true); err != nil {
		l.addLine("[BasaltOS] The daily restart couldn't stop it: " + err.Error())
		return
	}
	if err := r.mgr.start(id); err != nil {
		l.addLine("[BasaltOS] The daily restart couldn't start it again: " + err.Error())
		l.set(Stopped, "The daily restart couldn't start it again: "+err.Error())
	}
}

func (a *App) restartRoutes(mux *http.ServeMux) {
	mux.HandleFunc("PUT /api/servers/{id}/restarts", a.withServer(func(w http.ResponseWriter, r *http.Request, s *ServerConfig) {
		var req struct {
			CrashRestart bool   `json:"crashRestart"`
			RestartAt    string `json:"restartAt"`
		}
		if !readBody(w, r, &req) {
			return
		}
		if err := a.mgr.setRestarts(s.ID, req.CrashRestart, req.RestartAt); err != nil {
			replyErr(w, 400, err)
			return
		}
		reply(w, 200, map[string]bool{"ok": true})
	}))
}
