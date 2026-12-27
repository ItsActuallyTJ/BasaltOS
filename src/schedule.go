package main

// Scheduled messages and commands: a broadcast every hour, a command every
// Sunday night. They go into the game console as if typed on the Console
// tab, and only while the server runs. A run missed while it was stopped,
// or while the machine slept, is skipped rather than saved up, so a server
// that starts doesn't fire a burst of old messages.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

// ScheduledItem is one message or command on a server's schedule.
type ScheduledItem struct {
	ID   string `json:"id"`   // stays the same through edits, so its timing does too
	Kind string `json:"kind"` // "message" (sent with say) or "command"
	Text string `json:"text"`
	// How often: "interval" every Minutes; "daily" at At; "weekly" on Days
	// at At. Times are in Settings.Zone, like daily restarts.
	Every       string `json:"every"`
	Minutes     int    `json:"minutes,omitempty"`
	At          string `json:"at,omitempty"`   // "15:04"
	Days        []int  `json:"days,omitempty"` // 0 is Sunday
	PlayersOnly bool   `json:"playersOnly,omitempty"`
	On          bool   `json:"on"`
}

const (
	maxScheduled    = 20
	maxMessageLen   = 256 // what a player can type in chat
	maxCommandLen   = 500
	minEveryMinutes = 5 // more often than this is spam
	maxEveryMinutes = 7 * 24 * 60
)

var scheduleID = regexp.MustCompile(`^[0-9a-f]{8}$`)

// oneLine keeps text to a single console line. The game reads its console
// line by line, so a line break here would be a second command nobody
// typed. Other control characters, Unicode line breaks and invisible
// format marks go too, as they could hide what an item really sends.
func oneLine(s string) string {
	s = strings.ToValidUTF8(s, "")
	s = strings.Map(func(r rune) rune {
		switch {
		case r == '\t':
			return ' '
		case unicode.IsControl(r), r == '\u2028', r == '\u2029', unicode.Is(unicode.Cf, r):
			return -1
		}
		return r
	}, s)
	return strings.TrimSpace(s)
}

func newScheduleID() string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// cleanSchedule checks a schedule the page sent, and tidies it.
func cleanSchedule(in []ScheduledItem) ([]ScheduledItem, error) {
	if len(in) > maxScheduled {
		return nil, fmt.Errorf("A server can have up to %d scheduled items.", maxScheduled)
	}
	out := make([]ScheduledItem, 0, len(in))
	seen := map[string]bool{}
	for _, it := range in {
		c := ScheduledItem{Kind: it.Kind, Every: it.Every, PlayersOnly: it.PlayersOnly, On: it.On}
		c.ID = it.ID
		if !scheduleID.MatchString(c.ID) || seen[c.ID] {
			c.ID = newScheduleID()
		}
		seen[c.ID] = true
		c.Text = oneLine(it.Text)
		switch c.Kind {
		case "message":
			if c.Text == "" {
				return nil, errors.New("Type the message to send.")
			}
			if utf8.RuneCountInString(c.Text) > maxMessageLen {
				return nil, fmt.Errorf("A message can be up to %d characters.", maxMessageLen)
			}
		case "command":
			c.Text = strings.TrimSpace(strings.TrimPrefix(c.Text, "/"))
			if c.Text == "" {
				return nil, errors.New("Type the command to run.")
			}
			if utf8.RuneCountInString(c.Text) > maxCommandLen {
				return nil, fmt.Errorf("A command can be up to %d characters.", maxCommandLen)
			}
		default:
			return nil, errors.New("Choose a message or a command.")
		}
		switch c.Every {
		case "interval":
			if it.Minutes < minEveryMinutes || it.Minutes > maxEveryMinutes {
				return nil, fmt.Errorf("Choose every %d minutes or longer, up to once a week.", minEveryMinutes)
			}
			c.Minutes = it.Minutes
		case "daily", "weekly":
			if !restartTime.MatchString(it.At) {
				return nil, errors.New("Choose a time like 20:00.")
			}
			c.At = it.At
			if c.Every == "weekly" {
				for _, d := range it.Days {
					if d < 0 || d > 6 {
						return nil, errors.New("Choose days of the week.")
					}
					if !slices.Contains(c.Days, d) {
						c.Days = append(c.Days, d)
					}
				}
				if len(c.Days) == 0 {
					return nil, errors.New("Choose at least one day.")
				}
				slices.Sort(c.Days)
			}
		default:
			return nil, errors.New("Choose how often it runs.")
		}
		out = append(out, c)
	}
	return out, nil
}

func (m *Manager) setSchedule(id string, items []ScheduledItem) ([]ScheduledItem, error) {
	clean, err := cleanSchedule(items)
	if err != nil {
		return nil, err
	}
	if m.store.server(id) == nil {
		return nil, errors.New("That server no longer exists.")
	}
	return clean, m.store.updateServer(id, func(c *ServerConfig) { c.Schedule = clean })
}

// line is what goes into the console.
func (it ScheduledItem) line() string {
	if it.Kind == "message" {
		return "say " + it.Text
	}
	return it.Text
}

var dayNames = []string{"Sunday", "Monday", "Tuesday", "Wednesday", "Thursday", "Friday", "Saturday"}

// when says how often it runs, for the console: "every day at 20:00".
func (it ScheduledItem) when() string {
	switch it.Every {
	case "interval":
		if it.Minutes%60 == 0 {
			if it.Minutes == 60 {
				return "every hour"
			}
			return fmt.Sprintf("every %d hours", it.Minutes/60)
		}
		return fmt.Sprintf("every %d minutes", it.Minutes)
	case "daily":
		return "every day at " + it.At
	}
	var names []string
	for _, d := range it.Days {
		names = append(names, dayNames[d])
	}
	if len(names) == 7 {
		return "every day at " + it.At
	}
	list := names[0]
	if len(names) > 1 {
		list = strings.Join(names[:len(names)-1], ", ") + " and " + names[len(names)-1]
	}
	return "every " + list + " at " + it.At
}

// ---- Running them -----------------------------------------------------------

type Schedule struct {
	store *Store
	zone  func() *time.Location
	now   func() time.Time
	tick  time.Duration
	// Reaching the game, through function fields so tests need no server.
	state func(id string) (running bool, players int)
	send  func(id, line string) error // as if typed on the Console tab
	note  func(id, line string)

	mu    sync.Mutex
	plans map[string]schedPlan // by server and item, while the server runs
}

type schedPlan struct {
	at   time.Time // the next run
	sig  string    // the timing this plan was made for
	last string    // the day of the last daily or weekly run, "2006-01-02"
}

func newSchedule(m *Manager, zone func() *time.Location) *Schedule {
	return &Schedule{
		store: m.store, zone: zone, now: time.Now, tick: 5 * time.Second, plans: map[string]schedPlan{},
		state: func(id string) (bool, int) {
			l := m.get(id)
			if l == nil {
				return false, 0
			}
			l.mu.Lock()
			defer l.mu.Unlock()
			n := 0
			if l.players != nil {
				n = l.players.Online
			}
			return l.status == Running, n
		},
		send: m.command,
		note: func(id, line string) {
			if l := m.get(id); l != nil {
				l.addLine(line)
			}
		},
	}
}

func (s *Schedule) run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(s.tick):
		}
		s.check()
	}
}

// nextRun is the first time after `after` that the item is due. A daily or
// weekly item never runs twice on one day, which matters when clocks go
// back and the same time comes round again an hour later.
func (it ScheduledItem) nextRun(after time.Time, loc *time.Location, last string) time.Time {
	var hh, mm int
	fmt.Sscanf(it.At, "%d:%d", &hh, &mm)
	t := after.In(loc)
	for i := 0; i <= 8; i++ {
		day := time.Date(t.Year(), t.Month(), t.Day()+i, 12, 0, 0, 0, loc)
		if it.Every == "weekly" && !slices.Contains(it.Days, int(day.Weekday())) || day.Format(time.DateOnly) == last {
			continue
		}
		at := time.Date(day.Year(), day.Month(), day.Day(), hh, mm, 0, 0, loc)
		if h, m, _ := at.Clock(); h != hh || m != mm {
			// The clocks skip this time tonight, and Go may pick an hour
			// early. It runs as they jump past it instead: 02:30 on the
			// night they go forward runs at 03:30.
			_, before := at.Add(-6 * time.Hour).Zone()
			at = time.Date(day.Year(), day.Month(), day.Day(), hh, mm, 0, 0, time.UTC).Add(-time.Duration(before) * time.Second).In(loc)
		}
		if at.After(after) {
			return at
		}
	}
	return after.Add(24 * time.Hour) // not reached: some day in 8 always fits
}

type schedRun struct {
	server string
	item   ScheduledItem
}

// check runs the items whose time has come. Only a running server's items
// have plans, so one started after an item's time doesn't run it at once.
func (s *Schedule) check() {
	now := s.now()
	loc := s.zone()
	var due []schedRun
	s.mu.Lock()
	seen := map[string]bool{}
	for _, srv := range s.store.view().Servers {
		if len(srv.Schedule) == 0 {
			continue
		}
		running, players := s.state(srv.ID)
		if !running {
			continue
		}
		for _, it := range srv.Schedule {
			if !it.On {
				continue
			}
			key := srv.ID + "/" + it.ID
			seen[key] = true
			// A new time zone moves the clock times, so it makes a new plan too.
			sig := fmt.Sprint(it.Every, it.Minutes, it.At, it.Days, loc)
			p, had := s.plans[key]
			if had && p.sig != sig {
				had = false
			}
			if !had {
				p = schedPlan{sig: sig}
				if it.Every == "interval" {
					p.at = now.Add(time.Duration(it.Minutes) * time.Minute)
				} else {
					p.at = it.nextRun(now, loc, "")
				}
				s.plans[key] = p
				continue
			}
			if now.Before(p.at) {
				continue
			}
			// A tick that was late by more than a minute (the machine
			// slept) skips this run, as do players who aren't there.
			if now.Sub(p.at) < time.Minute && (!it.PlayersOnly || players > 0) {
				due = append(due, schedRun{srv.ID, it})
			}
			if it.Every == "interval" {
				every := time.Duration(it.Minutes) * time.Minute
				for !p.at.After(now) {
					p.at = p.at.Add(every)
				}
			} else {
				p.last = p.at.In(loc).Format(time.DateOnly)
				p.at = it.nextRun(now, loc, p.last)
			}
			s.plans[key] = p
		}
	}
	for key := range s.plans {
		if !seen[key] {
			delete(s.plans, key)
		}
	}
	s.mu.Unlock()
	for _, r := range due {
		what := "command"
		if r.item.Kind == "message" {
			what = "message"
		}
		s.note(r.server, "[BasaltOS] Scheduled "+what+", "+r.item.when())
		if err := s.send(r.server, r.item.line()); err != nil {
			s.note(r.server, "[BasaltOS] The scheduled "+what+" couldn't be sent: "+err.Error())
		}
	}
}

func (a *App) scheduleRoutes(mux *http.ServeMux) {
	// The whole list at once, so the page never has to merge.
	mux.HandleFunc("PUT /api/servers/{id}/schedule", a.withServer(func(w http.ResponseWriter, r *http.Request, s *ServerConfig) {
		var req struct {
			Items []ScheduledItem `json:"items"`
		}
		if !readBody(w, r, &req) {
			return
		}
		items, err := a.mgr.setSchedule(s.ID, req.Items)
		if err != nil {
			replyErr(w, 400, err)
			return
		}
		reply(w, 200, map[string]any{"items": items})
	}))
}
