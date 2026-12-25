package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

const testHook = "https://discordapp.com/api/webhooks/123456789012345678/abcDEF_ghi-JKLmnopqrstuvwxyz0123456789ABCDEFGHIJKLMNOPQRSTUVWXyz"

// fakeDiscord answers webhook posts with the given status codes in turn,
// then 204, and keeps what it was sent.
type fakeDiscord struct {
	mu    sync.Mutex
	codes []int
	posts []map[string]any
	hosts []string
	paths []string
}

func (f *fakeDiscord) RoundTrip(r *http.Request) (*http.Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var body map[string]any
	b, _ := io.ReadAll(r.Body)
	json.Unmarshal(b, &body)
	f.posts, f.hosts, f.paths = append(f.posts, body), append(f.hosts, r.URL.Host), append(f.paths, r.URL.Path)
	code := 204
	if len(f.codes) > 0 {
		code, f.codes = f.codes[0], f.codes[1:]
	}
	text := ""
	if code == 429 {
		text = `{"retry_after": 2.5}`
	}
	return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(text)), Header: http.Header{}, Request: r}, nil
}

func (f *fakeDiscord) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.posts)
}

func alertRig(t *testing.T) (*App, *fakeDiscord) {
	t.Helper()
	a := testApp(t)
	f := &fakeDiscord{}
	a.mgr.alerts.client = &http.Client{Transport: f}
	a.mgr.alerts.wait = func(time.Duration) {}
	if err := a.mgr.alerts.setup(AlertRequest{Webhook: testHook, AlertSettings: AlertSettings{Crashes: true, Backups: true, Disk: true, Updates: true}}); err != nil {
		t.Fatal(err)
	}
	return a, f
}

// sendQueued sends everything queued, the way the running daemon would.
func sendQueued(t *testing.T, al *Alerts) {
	t.Helper()
	for {
		select {
		case text := <-al.queue:
			al.post(context.Background(), text)
		default:
			return
		}
	}
}

func TestWebhookLinks(t *testing.T) {
	for _, ok := range []string{testHook,
		"https://discord.com/api/webhooks/123456789012345678/abcDEF_ghi-JKLmnopqrstuvwxyz0123456789",
		"https://ptb.discord.com/api/v10/webhooks/123456789012345678/abcDEF_ghi-JKLmnopqrstuvwxyz0123456789/",
		"  https://canary.discord.com/api/webhooks/123456789012345678/abcDEF_ghi-JKLmnopqrstuvwxyz0123456789 \n",
	} {
		if _, err := parseWebhook(ok); err != nil {
			t.Errorf("%q refused", ok)
		}
	}
	for _, bad := range []string{"", "http://discord.com/api/webhooks/123456789012345678/abcDEF_ghi-JKLmnopqrstuvwxyz0123456789",
		"https://discord.com.evil.test/api/webhooks/123456789012345678/abcDEF_ghi-JKLmnopqrstuvwxyz0123456789",
		"https://evil.test/discord.com/api/webhooks/123456789012345678/abcDEF_ghi-JKLmnopqrstuvwxyz0123456789",
		"https://discord.com/api/webhooks/123456789012345678/abcDEF_ghi-JKLmnopqrstuvwxyz0123456789/slack",
		"https://discord.com/api/webhooks/123456789012345678/abcDEF_ghi-JKLmnopqrstuvwxyz0123456789?wait=1",
		"https://user@discord.com/api/webhooks/123456789012345678/abcDEF_ghi-JKLmnopqrstuvwxyz0123456789",
		"https://discord.com/api/webhooks/1234/short",
	} {
		if _, err := parseWebhook(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestAlertSetupKeepsTheWebhookPrivate(t *testing.T) {
	a, f := alertRig(t)
	al := a.mgr.alerts
	if fi, err := os.Stat(al.secretPath()); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("secret file: %v %v", fi, err)
	}
	state, _ := os.ReadFile(a.cfg.statePath())
	if strings.Contains(string(state), "abcDEF") || strings.Contains(string(state), "123456789012345678") {
		t.Error("the webhook is in the settings")
	}
	v := al.view()
	if !v.On || !v.Crashes || v.Players || v.Hook != "discord.com/api/webhooks/123456..." {
		t.Errorf("view %+v", v)
	}
	if b, _ := json.Marshal(v); strings.Contains(string(b), "abcDEF") {
		t.Error("the page is sent the token")
	}
	// Changing what is sent keeps the webhook.
	if err := al.setup(AlertRequest{AlertSettings: AlertSettings{Players: true}}); err != nil {
		t.Fatal(err)
	}
	if v := al.view(); !v.Players || v.Crashes || v.Hook == "" {
		t.Errorf("after changing: %+v", v)
	}
	if err := al.test(context.Background()); err != nil {
		t.Fatal(err)
	}
	if f.hosts[0] != "discord.com" || f.paths[0] != "/api/webhooks/123456789012345678/abcDEF_ghi-JKLmnopqrstuvwxyz0123456789ABCDEFGHIJKLMNOPQRSTUVWXyz" {
		t.Errorf("sent to %s%s", f.hosts[0], f.paths[0])
	}
	if p := f.posts[0]; p["username"] != "BasaltOS" || !strings.Contains(p["content"].(string), "This is a test") {
		t.Errorf("post %+v", p)
	} else if m, _ := p["allowed_mentions"].(map[string]any); m == nil || len(m["parse"].([]any)) != 0 {
		t.Errorf("mentions aren't switched off: %+v", p)
	}

	if err := al.off(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(al.secretPath()); err == nil {
		t.Error("the webhook was kept after turning alerts off")
	}
	if v := al.view(); v.On || v.Hook != "" {
		t.Errorf("after off: %+v", v)
	}
	if err := al.setup(AlertRequest{AlertSettings: AlertSettings{Crashes: true}}); err == nil {
		t.Error("set up without a webhook")
	}
	if al.send("crash", "x", "y") {
		t.Error("sent with alerts off")
	}
}

func TestAlertsAreRationed(t *testing.T) {
	a, f := alertRig(t)
	al := a.mgr.alerts
	now := time.Now()
	al.now = func() time.Time { return now }
	if al.send("players", "", "Alex joined") {
		t.Error("player alerts were off")
	}
	if !al.send("crash", "crash s", "one") || al.send("crash", "crash s", "two") {
		t.Error("the same crash alert went out twice in a row")
	}
	if !al.send("crash", "crash other", "another server") {
		t.Error("another server's crash was held back")
	}
	now = now.Add(11 * time.Minute)
	if !al.send("crash", "crash s", "three") {
		t.Error("held back after the quiet time")
	}
	for i := 0; i < alertsPerHour+5; i++ {
		al.send("crash", "crash "+string(rune('a'+i)), "flood")
	}
	if n := len(al.queue); n != alertsPerHour {
		t.Errorf("%d queued in an hour, want %d", n, alertsPerHour)
	}
	sendQueued(t, al)
	if f.count() != alertsPerHour {
		t.Errorf("%d sent", f.count())
	}
}

func TestAlertPostAnswers(t *testing.T) {
	a, f := alertRig(t)
	al := a.mgr.alerts
	var waited time.Duration
	al.wait = func(d time.Duration) { waited = d }
	f.codes = []int{429}
	if err := al.post(context.Background(), "x"); err != nil || waited != 2500*time.Millisecond || f.count() != 2 {
		t.Errorf("slow down: %v, waited %v, %d posts", err, waited, f.count())
	}
	f.codes = []int{404}
	if err := al.post(context.Background(), "x"); err == nil || !strings.Contains(al.view().Problem, "doesn't exist any more") {
		t.Errorf("gone webhook: %v %q", err, al.view().Problem)
	}
	if err := al.post(context.Background(), "x"); err != nil || al.view().Problem != "" || al.view().LastSent == 0 {
		t.Errorf("after it works again: %v %+v", err, al.view())
	}
	f.codes = []int{500, 500}
	if err := al.post(context.Background(), "x"); err == nil {
		t.Error("a server error passed")
	}
	// Names can't format, link or ping.
	al.post(context.Background(), discordEscape("**@everyone** [x](https://evil.test)")+" joined")
	if c := f.posts[len(f.posts)-1]["content"].(string); strings.Contains(c, "[x](") || strings.Contains(c, ": **@") {
		t.Errorf("content %q", c)
	}
}

func TestCrashSendsAnAlert(t *testing.T) {
	m, l := crashy(t, "1", 3, false)
	al := m.alerts
	al.client = &http.Client{Transport: &fakeDiscord{}}
	if err := al.setup(AlertRequest{Webhook: testHook, AlertSettings: AlertSettings{Crashes: true}}); err != nil {
		t.Fatal(err)
	}
	m.stop("s", false)
	l.waitFor(t, Stopped)
	m.store.updateServer("s", func(c *ServerConfig) { c.WantRunning = true })
	os.Remove(m.cfg.serverDir("s") + "/starts")
	if err := m.start("s"); err != nil {
		t.Fatal(err)
	}
	eventually(t, "an alert", func() bool { return len(al.queue) > 0 })
	if text := <-al.queue; !strings.HasPrefix(text, "S: The server stopped unexpectedly") || !strings.Contains(text, "starting it again") {
		t.Errorf("alert %q", text)
	}
	m.stop("s", false)
}

func TestPlayerLines(t *testing.T) {
	for line, want := range map[string]string{
		"[12:00:00] [Server thread/INFO]: Alex_99 joined the game":                            "Alex_99 joined",
		"[12:00:00 INFO]: Steve left the game":                                                "Steve left",
		"[12:00:00] [Server thread/INFO]: <Bob> Alex joined the game":                         "",
		"[12:00:00] [Server thread/INFO]: [Not Secure] <Bob> Alex joined the game":            "",
		"[12:00:00] [Server thread/INFO]: Alex joined the game and then some":                 "",
		"[12:00:00] [Server thread/INFO]: A_name_much_too_long_for_minecraft joined the game": "",
	} {
		got := ""
		if m := joinLine.FindStringSubmatch(line); m != nil {
			got = m[1] + " " + m[2]
		}
		if got != want {
			t.Errorf("%q: got %q, want %q", line, got, want)
		}
	}
}

func TestDiskAlert(t *testing.T) {
	a, _ := alertRig(t)
	al := a.mgr.alerts
	al.freeSpace = func() (uint64, uint64, error) { return 40 << 30, 100 << 30, nil }
	al.checkDisk()
	if len(al.queue) != 0 {
		t.Error("alerted with 40% free")
	}
	al.freeSpace = func() (uint64, uint64, error) { return 3 << 30, 100 << 30, nil }
	al.checkDisk()
	al.checkDisk()
	if len(al.queue) != 1 {
		t.Fatalf("%d alerts for a nearly full disk", len(al.queue))
	}
	if text := <-al.queue; !strings.Contains(text, "nearly full") {
		t.Errorf("alert %q", text)
	}
}

func TestUpdateSendsAnAlertOnce(t *testing.T) {
	u, g, priv, _ := testUpdates(t)
	a, _ := alertRig(t)
	u.alerts = a.mgr.alerts
	g.add("v99.0.0", false, false, release(t, priv, "99.0.0"))
	u.check(context.Background(), true)
	u.check(context.Background(), true)
	if n := len(a.mgr.alerts.queue); n != 1 {
		t.Fatalf("%d update alerts", n)
	}
	if text := <-a.mgr.alerts.queue; !strings.Contains(text, "99.0.0 is ready") {
		t.Errorf("alert %q", text)
	}
}

// A chat message that ends like a join line mustn't count as one.
func TestJoinLineIgnoresChat(t *testing.T) {
	for line, want := range map[string]bool{
		"[12:05:00] [Server thread/INFO]: Steve joined the game":                           true,
		"[12:05:00] [Server thread/INFO] [minecraft/MinecraftServer]: Steve left the game": true,
		"[12:05:00] [Server thread/INFO]: <Bob> ]: Steve joined the game":                  false,
		"[12:05:00] [Server thread/INFO]: [Not Secure] <Bob> x]: Steve joined the game":    false,
		"Steve joined the game": false,
		"[12:05:00] [Server thread/INFO]: [Server] ]: Steve joined the game": false,
	} {
		if got := joinLine.MatchString(line); got != want {
			t.Errorf("%q: %v, want %v", line, got, want)
		}
	}
}
