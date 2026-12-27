package main

// Discord alerts: short messages to a channel the person picks, through a
// webhook they paste in, when something needs them. Off by default, and the
// project runs nothing for it: the box talks to Discord directly.
//
// The webhook URL lets anyone who has it post to that channel, so it is kept
// like the other secrets, in a 0600 file outside the settings, and the page
// only ever sees its first digits. It must be a Discord webhook URL, and
// requests always go to discord.com, whatever host it was pasted with.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// AlertSettings says what is sent. It holds no secret.
type AlertSettings struct {
	On      bool `json:"on,omitempty"`
	Crashes bool `json:"crashes,omitempty"`
	Backups bool `json:"backups,omitempty"`
	Disk    bool `json:"disk,omitempty"`
	Updates bool `json:"updates,omitempty"`
	Players bool `json:"players,omitempty"`
}

func (s AlertSettings) wants(kind string) bool {
	switch kind {
	case "crash":
		return s.Crashes
	case "backup":
		return s.Backups
	case "disk":
		return s.Disk
	case "update":
		return s.Updates
	case "players":
		return s.Players
	}
	return false
}

// How long the same alert stays quiet after it was sent, so a crash loop or
// a drive left unplugged doesn't fill the channel.
var alertQuiet = map[string]time.Duration{
	"crash": 10 * time.Minute, "backup": 12 * time.Hour, "disk": 24 * time.Hour,
	"update": 30 * 24 * time.Hour, "players": 0,
}

// At most this many alerts an hour, whatever happens.
const alertsPerHour = 30

var webhookRe = regexp.MustCompile(`^https://(?:(?:ptb|canary)\.)?discord(?:app)?\.com/api(?:/v[0-9]{1,2})?/webhooks/([0-9]{15,22})/([A-Za-z0-9_-]{30,100})/?$`)

type alertSecret struct {
	ID    string `json:"id"`
	Token string `json:"token"`
}

type AlertsView struct {
	AlertSettings
	Hook     string `json:"hook,omitempty"` // enough to recognise it, never the token
	LastSent int64  `json:"lastSent,omitempty"`
	Problem  string `json:"problem,omitempty"`
}

type AlertRequest struct {
	Webhook string `json:"webhook"` // empty keeps the saved one
	AlertSettings
}

type Alerts struct {
	cfg    Config
	store  *Store
	client *http.Client
	queue  chan string
	wait   func(time.Duration) // tests replace it
	now    func() time.Time
	// freeSpace reports the worlds disk's free and total bytes; tests replace it.
	freeSpace func() (free, total uint64, err error)

	mu      sync.Mutex
	last    map[string]time.Time
	hour    []time.Time
	sent    time.Time
	problem string
}

func newAlerts(cfg Config, st *Store) *Alerts {
	a := &Alerts{cfg: cfg, store: st, queue: make(chan string, 64), wait: time.Sleep, now: time.Now, last: map[string]time.Time{}}
	a.client = &http.Client{Timeout: 20 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	a.freeSpace = func() (uint64, uint64, error) {
		var st syscall.Statfs_t
		if err := syscall.Statfs(cfg.DataDir, &st); err != nil {
			return 0, 0, err
		}
		return st.Bavail * uint64(st.Bsize), st.Blocks * uint64(st.Bsize), nil
	}
	return a
}

func (a *Alerts) secretPath() string { return filepath.Join(a.cfg.DataDir, "system", "discord.json") }

func (a *Alerts) secret() (*alertSecret, error) {
	b, err := os.ReadFile(a.secretPath())
	if err != nil {
		return nil, err
	}
	var s alertSecret
	if err := json.Unmarshal(b, &s); err != nil || s.ID == "" || s.Token == "" {
		return nil, errors.New("the saved webhook is damaged")
	}
	return &s, nil
}

func parseWebhook(u string) (*alertSecret, error) {
	m := webhookRe.FindStringSubmatch(strings.TrimSpace(u))
	if m == nil {
		return nil, errors.New("That isn't a Discord webhook link. In Discord, open the channel's settings, then Integrations, Webhooks, and copy the webhook URL.")
	}
	return &alertSecret{ID: m[1], Token: m[2]}, nil
}

// setup saves the webhook and what to send. It sends nothing; the page has
// a test button for that.
func (a *Alerts) setup(r AlertRequest) error {
	if strings.TrimSpace(r.Webhook) != "" {
		sec, err := parseWebhook(r.Webhook)
		if err != nil {
			return err
		}
		b, _ := json.Marshal(sec)
		if err := writeFileAtomic(a.secretPath(), b, 0o600); err != nil {
			return explain(err)
		}
	} else if _, err := a.secret(); err != nil {
		return errors.New("Paste the channel's webhook link.")
	}
	set := r.AlertSettings
	set.On = true
	a.mu.Lock()
	a.problem = ""
	a.mu.Unlock()
	return a.store.update(func(s *Settings) { s.Alerts = set })
}

// off turns alerts off and removes the webhook from the machine.
func (a *Alerts) off() error {
	if err := os.Remove(a.secretPath()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return explain(err)
	}
	return a.store.update(func(s *Settings) { s.Alerts = AlertSettings{} })
}

func (a *Alerts) view() AlertsView {
	v := AlertsView{AlertSettings: readSetting(a.store, func(s *Settings) AlertSettings { return s.Alerts })}
	if sec, err := a.secret(); err == nil && v.On {
		v.Hook = "discord.com/api/webhooks/" + sec.ID[:min(6, len(sec.ID))] + "..."
	} else {
		v.AlertSettings = AlertSettings{}
	}
	a.mu.Lock()
	if !a.sent.IsZero() {
		v.LastSent = a.sent.Unix()
	}
	v.Problem = a.problem
	a.mu.Unlock()
	return v
}

// send queues an alert unless the person doesn't want this kind, the same
// one went out recently, or too many went out this hour. key names the
// alert for that check, such as "crash friday-survival".
func (a *Alerts) send(kind, key, text string) bool {
	if a == nil {
		return false
	}
	set := readSetting(a.store, func(s *Settings) AlertSettings { return s.Alerts })
	if !set.On || !set.wants(kind) {
		return false
	}
	now := a.now()
	a.mu.Lock()
	defer a.mu.Unlock()
	if t, ok := a.last[key]; ok && now.Sub(t) < alertQuiet[kind] {
		return false
	}
	recent := a.hour[:0]
	for _, t := range a.hour {
		if now.Sub(t) < time.Hour {
			recent = append(recent, t)
		}
	}
	a.hour = recent
	if len(a.hour) >= alertsPerHour {
		return false
	}
	select {
	case a.queue <- text:
		a.last[key] = now
		a.hour = append(a.hour, now)
		return true
	default:
		return false
	}
}

// test sends a message now, so the person sees it arrive.
func (a *Alerts) test(ctx context.Context) error {
	if !readSetting(a.store, func(s *Settings) AlertSettings { return s.Alerts }).On {
		return errors.New("Set up Discord alerts first.")
	}
	return a.post(ctx, "This is a test from BasaltOS. Alerts from this machine will arrive in this channel.")
}

// post sends one message, waiting once if Discord asks it to slow down.
func (a *Alerts) post(ctx context.Context, text string) error {
	sec, err := a.secret()
	if err != nil {
		return errors.New("The webhook isn't saved. Set up Discord alerts again.")
	}
	host, _ := os.Hostname()
	if host == "" {
		host = "BasaltOS"
	}
	content := "**" + discordEscape(host) + "**: " + text
	if len(content) > 1900 {
		content = strings.ToValidUTF8(content[:1900], "") + "..."
	}
	// Names of servers and players are the person's or their players'. An
	// empty list stops @everyone or a role in one from pinging anybody.
	body, _ := json.Marshal(map[string]any{"username": "BasaltOS", "content": content, "allowed_mentions": map[string]any{"parse": []string{}}})
	url := "https://discord.com/api/webhooks/" + sec.ID + "/" + sec.Token
	for try := 0; ; try++ {
		req, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(body))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("User-Agent", "BasaltOS/"+version)
		resp, err := a.client.Do(req)
		if err != nil {
			return a.fail("Couldn't reach Discord. Check the machine's internet connection.")
		}
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
		resp.Body.Close()
		switch {
		case resp.StatusCode/100 == 2:
			a.mu.Lock()
			a.sent, a.problem = a.now(), ""
			a.mu.Unlock()
			return nil
		case resp.StatusCode == 429 && try == 0:
			var r struct {
				RetryAfter float64 `json:"retry_after"`
			}
			json.Unmarshal(raw, &r)
			if s, err := strconv.ParseFloat(resp.Header.Get("Retry-After"), 64); err == nil && r.RetryAfter == 0 {
				r.RetryAfter = s
			}
			a.wait(time.Duration(min(max(r.RetryAfter, 1), 30) * float64(time.Second)))
			continue
		case resp.StatusCode == 401 || resp.StatusCode == 403 || resp.StatusCode == 404:
			return a.fail("Discord says this webhook doesn't exist any more. Make a new one in the channel's settings and paste it here.")
		default:
			return a.fail(fmt.Sprintf("Discord didn't take the message (it answered %d). Try again later.", resp.StatusCode))
		}
	}
}

func (a *Alerts) fail(msg string) error {
	a.mu.Lock()
	a.problem = msg
	a.mu.Unlock()
	return errors.New(msg)
}

var discordMarks = strings.NewReplacer(`\`, `\\`, "*", `\*`, "_", `\_`, "~", `\~`, "`", "\\`", "|", `\|`, ">", `\>`, "#", `\#`, "[", `\[`, "]", `\]`)

// discordEscape keeps a name from turning into formatting or a link.
func discordEscape(s string) string { return discordMarks.Replace(s) }

// run sends what is queued, and looks at the free disk space now and then.
func (a *Alerts) run(ctx context.Context) {
	tick := time.NewTicker(10 * time.Minute)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case text := <-a.queue:
			c, cancel := context.WithTimeout(ctx, time.Minute)
			if err := a.post(c, text); err != nil {
				log.Printf("discord alert: %v", err)
			}
			cancel()
		case <-tick.C:
			a.checkDisk()
		}
	}
}

// checkDisk warns when the disk with the worlds and backups is nearly full:
// under 10% free, or under 5 GB, whichever is less.
func (a *Alerts) checkDisk() {
	free, total, err := a.freeSpace()
	if err != nil || total == 0 {
		return
	}
	if free < min(total/10, 5<<30) {
		a.send("disk", "disk", fmt.Sprintf("The disk is nearly full: %s free of %s. Servers can't save their worlds once it is full. Delete old backups or servers, or lower how much the backups keep.",
			sizeText(int64(free)), sizeText(int64(total))))
	}
}

// joinLine is the game's own log line for a player joining or leaving. A
// chat message can't look like it: the name must follow the log prefix
// directly, where chat puts the sender in angle brackets. The prefix is
// anchored to the start, or a chat message ending in "]: Bob joined the
// game" would pass.
var joinLine = regexp.MustCompile(`^\[[^\]]{0,40}\](?: \[[^\]]{0,80}\])*: ([A-Za-z0-9_]{1,16}) (joined|left) the game$`)

func (a *App) alertRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/alerts", a.protect(func(w http.ResponseWriter, r *http.Request) {
		reply(w, 200, a.mgr.alerts.view())
	}))
	mux.HandleFunc("PUT /api/alerts", a.protect(func(w http.ResponseWriter, r *http.Request) {
		var req AlertRequest
		if readBody(w, r, &req) {
			done(w, a.mgr.alerts.setup(req))
		}
	}))
	mux.HandleFunc("DELETE /api/alerts", a.protect(func(w http.ResponseWriter, r *http.Request) {
		done(w, a.mgr.alerts.off())
	}))
	mux.HandleFunc("POST /api/alerts/test", a.protect(func(w http.ResponseWriter, r *http.Request) {
		done(w, a.mgr.alerts.test(r.Context()))
	}))
}
