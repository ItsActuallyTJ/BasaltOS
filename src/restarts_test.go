package main

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// countingServer is a fake game server that counts how often it was started
// and records what it was told. crashOn says which starts crash after "Done".
const countingServer = `n=$(cat starts 2>/dev/null || echo 0); n=$((n+1)); echo $n > starts
echo '[INFO]: Done (1.0s)! For help, type "help"'
case " $CRASH " in *" $n "*|*" all "*) sleep 0.2; exit 1;; esac
while read line; do echo "$line" >> told; [ "$line" = stop ] && exit 0; done`

func crashy(t *testing.T, crashOn string, tries int, crashOff bool) (*Manager, *Live) {
	t.Helper()
	return runFakeWith(t, "CRASH='"+crashOn+"'\n"+countingServer, func(m *Manager) {
		m.crash = crashRule{tries: tries, window: 10 * time.Minute, wait: 30 * time.Millisecond}
		if crashOff {
			m.store.updateServer("s", func(c *ServerConfig) { c.CrashRestartOff = true })
		}
	})
}

func starts(t *testing.T, m *Manager) int {
	b, _ := os.ReadFile(filepath.Join(m.cfg.serverDir("s"), "starts"))
	n, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	return n
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for i := 0; i < 300; i++ {
		if ok() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("never happened: " + what)
}

func (l *Live) snapshot() (Status, string, string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.status, l.message, strings.Join(l.lines, "\n")
}

func TestCrashedServerStartsAgain(t *testing.T) {
	m, l := crashy(t, "1", 3, false)
	eventually(t, "started a second time", func() bool { st, _, _ := l.snapshot(); return starts(t, m) == 2 && st == Running })
	_, _, lines := l.snapshot()
	if !strings.Contains(lines, "Starting it again in 0 seconds (try 1 of 3)") {
		t.Errorf("console doesn't say it restarts:\n%s", lines)
	}
	m.stop("s", false)
	l.waitFor(t, Stopped)
	time.Sleep(100 * time.Millisecond)
	if n := starts(t, m); n != 2 {
		t.Errorf("a server stopped by hand was started again: %d starts", n)
	}
}

func TestServerThatKeepsCrashingIsLeftAlone(t *testing.T) {
	m, l := crashy(t, "all", 2, false)
	eventually(t, "gave up", func() bool { _, msg, _ := l.snapshot(); return strings.Contains(msg, "stopped starting it again") })
	time.Sleep(150 * time.Millisecond)
	if n := starts(t, m); n != 3 {
		t.Errorf("want the first start and 2 tries, got %d starts", n)
	}
	if st, msg, _ := l.snapshot(); st != Crashed || !strings.Contains(msg, "crashed 3 times within 10 minutes") {
		t.Errorf("%s: %q", st, msg)
	}
	// Starting it by hand still works, and counts afresh only after the window.
	if err := m.start("s"); err != nil {
		t.Fatal(err)
	}
	eventually(t, "crashed again", func() bool { st, _, _ := l.snapshot(); return starts(t, m) == 4 && st == Crashed })
	time.Sleep(150 * time.Millisecond)
	if n := starts(t, m); n != 4 {
		t.Errorf("crashes within the window should still count: %d starts", n)
	}
}

func TestCrashRestartCanBeTurnedOff(t *testing.T) {
	m, l := crashy(t, "1", 3, true)
	l.waitFor(t, Crashed)
	time.Sleep(150 * time.Millisecond)
	if n := starts(t, m); n != 1 {
		t.Errorf("started again with the setting off: %d starts", n)
	}
	if st, _, _ := l.snapshot(); st != Crashed {
		t.Errorf("status %s", st)
	}
}

func TestRestartSettings(t *testing.T) {
	_, h, ck, _ := signedInApp(t)
	for _, bad := range []string{"25:00", "5:00", "05:60", "noon", "05:00\nop x"} {
		if w := call(h, "PUT", "/api/servers/s/restarts", `{"crashRestart":true,"restartAt":"`+strings.ReplaceAll(bad, "\n", `\n`)+`"}`, ck); w.Code != 400 {
			t.Errorf("%q accepted: %d", bad, w.Code)
		}
	}
	if w := call(h, "PUT", "/api/servers/s/restarts", `{"crashRestart":false,"restartAt":"05:30"}`, ck); w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	w := call(h, "GET", "/api/overview", "", ck)
	if !strings.Contains(w.Body.String(), `"crashRestart":false,"restartAt":"05:30"`) {
		t.Errorf("overview: %s", w.Body)
	}
}

func TestInWords(t *testing.T) {
	for d, want := range map[time.Duration]string{
		15 * time.Minute: "15 minutes", 14*time.Minute + 58*time.Second: "15 minutes", 5 * time.Minute: "5 minutes",
		61 * time.Second: "1 minute", 10 * time.Second: "10 seconds", 1200 * time.Millisecond: "1 second", 0: "1 second",
	} {
		if got := inWords(d); got != want {
			t.Errorf("inWords(%s) = %q, want %q", d, got, want)
		}
	}
}

func TestDailyRestart(t *testing.T) {
	m, l := runFake(t, countingServer)
	l.waitFor(t, Running)
	m.store.update(func(s *Settings) { s.Zone = "America/Los_Angeles" })
	m.store.updateServer("s", func(c *ServerConfig) { c.RestartAt = "05:00" })
	r := newRestarts(m, newBackups(m.cfg, m.store, m))
	la, _ := time.LoadLocation("America/Los_Angeles")
	day := func(hh, mm, ss int) time.Time { return time.Date(2026, 12, 21, hh, mm, ss, 0, la) }
	told := func() string {
		b, _ := os.ReadFile(filepath.Join(m.cfg.serverDir("s"), "told"))
		return string(b)
	}
	for _, at := range []time.Time{day(4, 44, 50), day(4, 45, 0), day(4, 45, 5), day(4, 55, 0), day(4, 59, 0), day(4, 59, 50), day(4, 59, 55)} {
		r.now = func() time.Time { return at }
		r.check()
	}
	eventually(t, "four warnings", func() bool { return strings.Count(told(), "say ") == 4 })
	if got := told(); got != "say The server restarts in 15 minutes.\nsay The server restarts in 5 minutes.\nsay The server restarts in 1 minute.\nsay The server restarts in 10 seconds.\n" {
		t.Errorf("warnings:\n%s", got)
	}
	r.now = func() time.Time { return day(5, 0, 2) }
	r.check()
	eventually(t, "restarted", func() bool { st, _, _ := l.snapshot(); return starts(t, m) == 2 && st == Running })
	if _, _, lines := l.snapshot(); !strings.Contains(lines, "[BasaltOS] Daily restart") {
		t.Errorf("console:\n%s", lines)
	}
	if !m.store.server("s").WantRunning {
		t.Error("a daily restart must leave it set to start after a reboot")
	}

	// Started after its time, it isn't restarted until the next day, and a
	// plan made late skips the warnings it is past.
	os.Remove(filepath.Join(m.cfg.serverDir("s"), "told"))
	r.now = func() time.Time { return day(5, 0, 30) }
	r.check()
	r.now = func() time.Time { return day(5, 1, 0) }
	r.check()
	m.store.updateServer("s", func(c *ServerConfig) { c.RestartAt = "05:04" })
	r.now = func() time.Time { return day(5, 2, 0) }
	r.check()
	r.now = func() time.Time { return day(5, 3, 0) }
	r.check()
	eventually(t, "a late plan's warning", func() bool { return strings.Contains(told(), "say ") })
	time.Sleep(100 * time.Millisecond)
	if got := told(); got != "say The server restarts in 1 minute.\n" {
		t.Errorf("a plan made 2 minutes before should only give the 1-minute warning, got:\n%s", got)
	}
	if n := starts(t, m); n != 2 {
		t.Errorf("restarted when it shouldn't: %d starts", n)
	}
	// A machine that slept through the time doesn't restart late.
	r.now = func() time.Time { return day(5, 9, 0) }
	r.check()
	time.Sleep(200 * time.Millisecond)
	if n := starts(t, m); n != 2 {
		t.Errorf("restarted long after its time: %d starts", n)
	}
	m.stop("s", false)
}
