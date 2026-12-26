package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// schedRig runs a schedule against a fake clock and a fake game.
type schedRig struct {
	t       *testing.T
	s       *Schedule
	st      *Store
	loc     *time.Location
	now     time.Time
	running bool
	players int
	sent    []time.Time
	lines   []string
	notes   []string
}

func newSchedRig(t *testing.T, items ...ScheduledItem) *schedRig {
	t.Helper()
	loc, err := time.LoadLocation("America/Los_Angeles")
	if err != nil {
		t.Skip(err) // no time zone data on this machine
	}
	st := testApp(t).store
	clean, err := cleanSchedule(items)
	if err != nil {
		t.Fatal(err)
	}
	st.update(func(s *Settings) { s.Servers = []*ServerConfig{{ID: "s", Name: "S", Installed: true, Schedule: clean}} })
	r := &schedRig{t: t, st: st, loc: loc, running: true}
	r.s = &Schedule{store: st, zone: func() *time.Location { return loc }, now: func() time.Time { return r.now }, tick: 5 * time.Second, plans: map[string]schedPlan{},
		state: func(id string) (bool, int) { return r.running, r.players },
		send: func(id, line string) error {
			r.sent = append(r.sent, r.now)
			r.lines = append(r.lines, line)
			return nil
		},
		note: func(id, line string) { r.notes = append(r.notes, line) },
	}
	return r
}

// walk ticks from one time to another, like the real loop does.
func (r *schedRig) walk(from, to time.Time, step time.Duration) {
	for t := from; !t.After(to); t = t.Add(step) {
		r.now = t
		r.s.check()
	}
}

func (r *schedRig) local(y int, mo time.Month, d, hh, mm int) time.Time {
	return time.Date(y, mo, d, hh, mm, 0, 0, r.loc)
}

func (r *schedRig) times() []string {
	var out []string
	for _, t := range r.sent {
		out = append(out, t.In(r.loc).Format("Mon 01-02 15:04:05 MST"))
	}
	return out
}

func (r *schedRig) want(times ...string) {
	r.t.Helper()
	if got := strings.Join(r.times(), ", "); got != strings.Join(times, ", ") {
		r.t.Errorf("ran at:\n  %s\nwant:\n  %s", got, strings.Join(times, ", "))
	}
}

func TestScheduleInterval(t *testing.T) {
	r := newSchedRig(t, ScheduledItem{Kind: "message", Text: "Vote for us!", Every: "interval", Minutes: 30, On: true})
	r.walk(r.local(2026, 12, 21, 10, 0), r.local(2026, 12, 21, 12, 0), 5*time.Second)
	r.want("Mon 12-21 10:30:00 PST", "Mon 12-21 11:00:00 PST", "Mon 12-21 11:30:00 PST", "Mon 12-21 12:00:00 PST")
	if r.lines[0] != "say Vote for us!" {
		t.Errorf("sent %q", r.lines[0])
	}
	if r.notes[0] != "[BasaltOS] Scheduled message, every 30 minutes" {
		t.Errorf("console note %q", r.notes[0])
	}
}

func TestScheduleDailyAndWeekly(t *testing.T) {
	r := newSchedRig(t,
		ScheduledItem{Kind: "command", Text: "/time set day", Every: "daily", At: "20:00", On: true},
		ScheduledItem{Kind: "message", Text: "Market day", Every: "weekly", At: "18:00", Days: []int{5, 1, 3, 1}, On: true},
		ScheduledItem{Kind: "message", Text: "off", Every: "daily", At: "19:00"})
	// Sunday the 20th to Saturday the 26th.
	r.walk(r.local(2026, 12, 20, 0, 0), r.local(2026, 12, 26, 23, 59), time.Minute)
	r.want("Sun 12-20 20:00:00 PST",
		"Mon 12-21 18:00:00 PST", "Mon 12-21 20:00:00 PST",
		"Tue 12-22 20:00:00 PST",
		"Wed 12-23 18:00:00 PST", "Wed 12-23 20:00:00 PST",
		"Thu 12-24 20:00:00 PST",
		"Fri 12-25 18:00:00 PST", "Fri 12-25 20:00:00 PST",
		"Sat 12-26 20:00:00 PST")
	if r.lines[0] != "time set day" || r.lines[1] != "say Market day" {
		t.Errorf("sent %q", r.lines[:2])
	}
	if r.notes[1] != "[BasaltOS] Scheduled message, every Monday, Wednesday and Friday at 18:00" {
		t.Errorf("console note %q", r.notes[1])
	}
}

func TestScheduleClocksChange(t *testing.T) {
	// Clocks go back at 02:00 on 1 November, so 01:30 comes round twice.
	// It runs once that night and again the next.
	r := newSchedRig(t, ScheduledItem{Kind: "message", Text: "Night", Every: "daily", At: "01:30", On: true})
	r.walk(r.local(2026, 10, 31, 23, 0), r.local(2026, 11, 2, 4, 0), time.Minute)
	r.want("Sun 11-01 01:30:00 PDT", "Mon 11-02 01:30:00 PST")

	// Clocks go forward at 02:00 on 8 March, so 02:30 never comes. It runs
	// when the clock reaches it, at 03:30.
	r = newSchedRig(t, ScheduledItem{Kind: "message", Text: "Night", Every: "daily", At: "02:30", On: true})
	r.walk(r.local(2026, 3, 7, 23, 0), r.local(2026, 3, 9, 4, 0), time.Minute)
	r.want("Sun 03-08 03:30:00 PDT", "Mon 03-09 02:30:00 PDT")

	// Every hour means every hour that passes, whatever the clock says.
	r = newSchedRig(t, ScheduledItem{Kind: "message", Text: "Hour", Every: "interval", Minutes: 60, On: true})
	r.walk(r.local(2026, 11, 1, 0, 0), r.local(2026, 11, 1, 3, 0), time.Minute)
	r.want("Sun 11-01 01:00:00 PDT", "Sun 11-01 01:00:00 PST", "Sun 11-01 02:00:00 PST", "Sun 11-01 03:00:00 PST")
}

func TestScheduleSkipsWhileStopped(t *testing.T) {
	r := newSchedRig(t,
		ScheduledItem{Kind: "message", Text: "Ten", Every: "interval", Minutes: 10, On: true},
		ScheduledItem{Kind: "message", Text: "Evening", Every: "daily", At: "20:00", On: true})
	r.walk(r.local(2026, 12, 21, 19, 0), r.local(2026, 12, 21, 19, 15), 5*time.Second)
	r.want("Mon 12-21 19:10:00 PST")
	// Stopped through 20:00, started at 20:00:30: nothing is made up, and
	// the interval counts afresh from the start.
	r.running = false
	r.walk(r.local(2026, 12, 21, 19, 15), r.local(2026, 12, 21, 20, 0), 5*time.Second)
	r.running = true
	r.walk(r.local(2026, 12, 21, 20, 0).Add(30*time.Second), r.local(2026, 12, 21, 20, 10).Add(30*time.Second), 5*time.Second)
	r.want("Mon 12-21 19:10:00 PST", "Mon 12-21 20:10:30 PST")

	// A machine that slept through 20:00 doesn't send it late.
	r = newSchedRig(t, ScheduledItem{Kind: "message", Text: "Evening", Every: "daily", At: "20:00", On: true})
	r.walk(r.local(2026, 12, 21, 19, 58), r.local(2026, 12, 21, 19, 59), 5*time.Second)
	r.walk(r.local(2026, 12, 21, 20, 3), r.local(2026, 12, 21, 20, 4), 5*time.Second)
	r.want()
	r.walk(r.local(2026, 12, 22, 19, 59), r.local(2026, 12, 22, 20, 1), 5*time.Second)
	r.want("Tue 12-22 20:00:00 PST")
}

func TestScheduleOnlyWithPlayers(t *testing.T) {
	r := newSchedRig(t,
		ScheduledItem{Kind: "message", Text: "Hi all", Every: "interval", Minutes: 5, PlayersOnly: true, On: true},
		ScheduledItem{Kind: "command", Text: "save-all", Every: "interval", Minutes: 15, On: true})
	r.walk(r.local(2026, 12, 21, 10, 0), r.local(2026, 12, 21, 10, 15), 5*time.Second)
	if strings.Join(r.lines, "|") != "save-all" {
		t.Errorf("with nobody on, sent %q", r.lines)
	}
	r.players = 2
	r.walk(r.local(2026, 12, 21, 10, 15).Add(5*time.Second), r.local(2026, 12, 21, 10, 20), 5*time.Second)
	if strings.Join(r.lines, "|") != "save-all|say Hi all" {
		t.Errorf("with players on, sent %q", r.lines)
	}
	if len(r.notes) != 2 {
		t.Errorf("a skipped run shouldn't fill the console: %q", r.notes)
	}
}

func TestScheduleEditsKeepTiming(t *testing.T) {
	r := newSchedRig(t, ScheduledItem{ID: "0000beef", Kind: "message", Text: "A", Every: "interval", Minutes: 10, On: true})
	r.walk(r.local(2026, 12, 21, 10, 0), r.local(2026, 12, 21, 10, 5), 5*time.Second)
	// New words keep the timing; a new interval starts it again.
	r.st.updateServer("s", func(c *ServerConfig) { c.Schedule[0].Text = "B" })
	r.walk(r.local(2026, 12, 21, 10, 5).Add(5*time.Second), r.local(2026, 12, 21, 10, 10), 5*time.Second)
	r.want("Mon 12-21 10:10:00 PST")
	r.st.updateServer("s", func(c *ServerConfig) { c.Schedule[0].Minutes = 20 })
	r.walk(r.local(2026, 12, 21, 10, 15), r.local(2026, 12, 21, 10, 35), 5*time.Second)
	r.want("Mon 12-21 10:10:00 PST", "Mon 12-21 10:35:00 PST")
	if r.lines[0] != "say B" {
		t.Errorf("sent %q", r.lines[0])
	}
}

func TestScheduleCantInjectLines(t *testing.T) {
	for in, want := range map[string]string{
		"hello\nop Steve":           "helloop Steve",
		"hi\r\nstop":                "histop",
		"a\u2028b\u2029c\u0085d":    "abcd",
		"\x1b[31mred\x00\x7f":       "[31mred",
		"tab\there":                 "tab here",
		"zero\u200bwidth\u202eflip": "zerowidthflip",
		"bad \xff utf8":             "bad  utf8",
	} {
		got, err := cleanSchedule([]ScheduledItem{{Kind: "message", Text: in, Every: "interval", Minutes: 5}})
		if err != nil {
			t.Fatalf("%q: %v", in, err)
		}
		if got[0].Text != want {
			t.Errorf("%q became %q, want %q", in, got[0].Text, want)
		}
	}
	// Through the page, and on to the game: one line, however it was typed.
	_, h, ck, _ := signedInApp(t)
	w := call(h, "PUT", "/api/servers/s/schedule", `{"items":[{"kind":"command","text":"/say hi\nop Steve\r","every":"daily","at":"20:00","on":true}]}`, ck)
	if w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	var o struct{ Servers []ServerView }
	json.Unmarshal(call(h, "GET", "/api/overview", "", ck).Body.Bytes(), &o)
	if s := o.Servers[0].Schedule; len(s) != 1 || s[0].Text != "say hiop Steve" || !scheduleID.MatchString(s[0].ID) {
		t.Errorf("stored %+v", s)
	}
}

func TestScheduleLimits(t *testing.T) {
	ok := ScheduledItem{Kind: "message", Text: "hi", Every: "interval", Minutes: 5}
	many := make([]ScheduledItem, maxScheduled+1)
	for i := range many {
		many[i] = ok
	}
	if _, err := cleanSchedule(many[:maxScheduled]); err != nil {
		t.Errorf("%d items refused: %v", maxScheduled, err)
	}
	with := func(f func(*ScheduledItem)) []ScheduledItem { c := ok; f(&c); return []ScheduledItem{c} }
	for name, items := range map[string][]ScheduledItem{
		"too many":         many,
		"long message":     with(func(c *ScheduledItem) { c.Text = strings.Repeat("x", maxMessageLen+1) }),
		"long command":     with(func(c *ScheduledItem) { c.Kind, c.Text = "command", strings.Repeat("x", maxCommandLen+1) }),
		"empty":            with(func(c *ScheduledItem) { c.Text = "\n\r\t " }),
		"just a slash":     with(func(c *ScheduledItem) { c.Kind, c.Text = "command", "/" }),
		"too often":        with(func(c *ScheduledItem) { c.Minutes = 4 }),
		"too rarely":       with(func(c *ScheduledItem) { c.Minutes = maxEveryMinutes + 1 }),
		"bad time":         with(func(c *ScheduledItem) { c.Every, c.At = "daily", "8pm" }),
		"time with a line": with(func(c *ScheduledItem) { c.Every, c.At = "daily", "20:00\nop x" }),
		"no days":          with(func(c *ScheduledItem) { c.Every, c.At = "weekly", "20:00" }),
		"bad day":          with(func(c *ScheduledItem) { c.Every, c.At, c.Days = "weekly", "20:00", []int{7} }),
		"bad kind":         with(func(c *ScheduledItem) { c.Kind = "script" }),
		"bad every":        with(func(c *ScheduledItem) { c.Every = "monthly" }),
	} {
		if _, err := cleanSchedule(items); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// IDs are kept, and made for new items and copies.
	got, _ := cleanSchedule([]ScheduledItem{{ID: "0000beef", Kind: "message", Text: "a", Every: "interval", Minutes: 5},
		{ID: "0000beef", Kind: "message", Text: "b", Every: "interval", Minutes: 5}, {ID: "../x", Kind: "message", Text: "c", Every: "interval", Minutes: 5}})
	if got[0].ID != "0000beef" || got[1].ID == "0000beef" || !scheduleID.MatchString(got[2].ID) {
		t.Errorf("ids %q %q %q", got[0].ID, got[1].ID, got[2].ID)
	}
	_, h, ck, _ := signedInApp(t)
	if w := call(h, "PUT", "/api/servers/s/schedule", `{"items":[{"kind":"message","text":"hi","every":"interval","minutes":1}]}`, ck); w.Code != 400 {
		t.Errorf("every minute accepted: %d", w.Code)
	}
}

// The real path: into the game's console, noted there like other BasaltOS
// actions.
func TestScheduleReachesTheGame(t *testing.T) {
	m, l := runFake(t, countingServer)
	l.waitFor(t, Running)
	if _, err := m.setSchedule("s", []ScheduledItem{{Kind: "message", Text: "Hello\nop Steve", Every: "interval", Minutes: 5, On: true}}); err != nil {
		t.Fatal(err)
	}
	s := newSchedule(m, func() *time.Location { return time.Local })
	start := time.Now()
	s.now = func() time.Time { return start }
	s.check()
	s.now = func() time.Time { return start.Add(5 * time.Minute) }
	s.check()
	told := func() string {
		b, _ := os.ReadFile(filepath.Join(m.cfg.serverDir("s"), "told"))
		return string(b)
	}
	eventually(t, "the message", func() bool { return strings.Contains(told(), "say ") })
	if got := told(); got != "say Helloop Steve\n" {
		t.Errorf("the game was told %q", got)
	}
	if _, _, lines := l.snapshot(); !strings.Contains(lines, "[BasaltOS] Scheduled message, every 5 minutes\n> say Helloop Steve") {
		t.Errorf("console:\n%s", lines)
	}
	m.stop("s", false)
}
