package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

// sleepRig is server s asleep on a free port, with wakes recorded.
func sleepRig(t *testing.T) (a *App, port int, wakes *[]string, mu *sync.Mutex) {
	old := wakeDeadline
	wakeDeadline = 300 * time.Millisecond
	t.Cleanup(func() { wakeDeadline = old })
	a = backupRig(t)
	port = freePort(t)
	a.store.updateServer("s", func(c *ServerConfig) { c.Port, c.SleepMinutes = port, 15 })
	wakes, mu = &[]string{}, &sync.Mutex{}
	a.mgr.wakeStart = func(id string) error { mu.Lock(); *wakes = append(*wakes, id); mu.Unlock(); return nil }
	l := a.mgr.get("s")
	l.mu.Lock()
	l.sleeping = true
	l.mu.Unlock()
	if err := a.mgr.listenAsleep("s", l, port, sleepCard{motd: "Friday night", max: 12, version: "1.21.4"}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(l.endSleep)
	return a, port, wakes, mu
}

func sleepHandshake(next int32) []byte {
	var b bytes.Buffer
	b.WriteByte(0)
	writeVarInt(&b, 770)
	b.Write(mcString("play.example.com"))
	b.Write([]byte{0x63, 0xdd})
	writeVarInt(&b, next)
	return packet(b.Bytes())
}

func loginStart(name string) []byte {
	var b bytes.Buffer
	b.WriteByte(0)
	b.Write(mcString(name))
	b.Write(make([]byte, 16)) // the player's UUID
	return packet(b.Bytes())
}

// talk speaks to server s's sleeping answer through a pipe, as the image
// build has no network to dial, not even 127.0.0.1.
func talk(t *testing.T, m *Manager, send ...[]byte) []byte {
	t.Helper()
	l := m.get("s")
	l.mu.Lock()
	w := l.waker
	l.mu.Unlock()
	if w == nil {
		t.Fatal("not asleep")
	}
	a, b := net.Pipe()
	go w.answer(b, func(addr string) error { return m.wakeUp("s", addr) })
	a.SetDeadline(time.Now().Add(6 * time.Second))
	go func() {
		for _, p := range send {
			if _, err := a.Write(p); err != nil {
				return
			}
		}
	}()
	out, _ := io.ReadAll(a)
	a.Close()
	return out
}

// listing asks a sleeping server for its server list entry.
func listing(t *testing.T, m *Manager) map[string]any {
	t.Helper()
	ping := append([]byte{1}, 1, 2, 3, 4, 5, 6, 7, 8)
	return readReply(t, talk(t, m, sleepHandshake(1), packet([]byte{0}), packet(ping)))
}

// portFree says whether the port can be taken, as the game would.
func portFree(port int) bool {
	ln, err := net.Listen("tcp", ":"+strconv.Itoa(port))
	if err != nil {
		return false
	}
	ln.Close()
	return true
}

func readReply(t *testing.T, b []byte) map[string]any {
	t.Helper()
	r := bufio.NewReader(bytes.NewReader(b))
	body, err := readPacket(bufio.NewReaderSize(r, 1<<16))
	if err != nil && len(b) < wakePacketMax {
		t.Fatalf("no reply: %v (%q)", err, b)
	}
	if body == nil { // a status reply may be bigger than a request may be
		n, _ := readVarInt(r)
		body = make([]byte, n)
		io.ReadFull(r, body)
	}
	br := bytes.NewReader(body[1:])
	n, _ := readVarInt(br)
	j := make([]byte, n)
	br.Read(j)
	var v map[string]any
	if err := json.Unmarshal(j, &v); err != nil {
		t.Fatalf("reply %q: %v", j, err)
	}
	return v
}

func TestSleepingServerAnswersTheList(t *testing.T) {
	a, port, wakes, mu := sleepRig(t)
	if portFree(port) {
		t.Error("nothing is holding the port")
	}
	v := listing(t, a.mgr)
	if p, _ := v["players"].(map[string]any); p["online"] != float64(0) || p["max"] != float64(12) {
		t.Errorf("players %v", p)
	}
	desc, _ := v["description"].(map[string]any)
	if text, _ := desc["text"].(string); !strings.Contains(text, "Friday night") || !strings.Contains(text, "Sleeping. Join to wake it.") {
		t.Errorf("description %v", desc)
	}
	if ver, _ := v["version"].(map[string]any); ver["protocol"] != float64(770) || ver["name"] != "1.21.4" {
		t.Errorf("version %v", ver)
	}
	// The relay's PROXY header, for a server that asks for addresses, is skipped.
	head := append(append([]byte{}, proxyV2...), 0x21, 0x11, 0, 12)
	head = append(head, make([]byte, 12)...)
	if v := readReply(t, talk(t, a.mgr, head, sleepHandshake(1), packet([]byte{0}))); v["players"] == nil {
		t.Errorf("behind PROXY: %v", v)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(*wakes) != 0 {
		t.Errorf("the list woke it: %v", *wakes)
	}
}

func TestJoiningWakesASleepingServer(t *testing.T) {
	a, _, wakes, mu := sleepRig(t)
	// Junk, oversized packets and names no player could have don't wake it.
	for _, junk := range [][]byte{
		[]byte("GET / HTTP/1.1\r\nHost: x\r\n\r\n"),
		{0xfe, 0x01}, // the old server list ping
		{0xff, 0xff, 0x7f},
		append(sleepHandshake(2), loginStart("a")...),
		append(sleepHandshake(2), loginStart("bad name!")...),
		sleepHandshake(2),
	} {
		if out := talk(t, a.mgr, junk); len(out) != 0 {
			t.Errorf("answered %q with %q", junk, out)
		}
	}
	mu.Lock()
	if len(*wakes) != 0 {
		t.Errorf("woken by junk: %v", *wakes)
	}
	mu.Unlock()

	v := readReply(t, talk(t, a.mgr, sleepHandshake(2), loginStart("Steve")))
	if text, _ := v["text"].(string); !strings.Contains(text, "starting") {
		t.Errorf("disconnect %v", v)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(*wakes) != 1 || (*wakes)[0] != "s" {
		t.Errorf("wakes %v", *wakes)
	}
}

func TestSleepAfterBeingEmpty(t *testing.T) {
	a := backupRig(t)
	var slept []string
	var mu sync.Mutex
	a.mgr.sleepNow = func(id string, minutes int) error { mu.Lock(); slept = append(slept, id); mu.Unlock(); return nil }
	count := func() int { mu.Lock(); defer mu.Unlock(); return len(slept) }
	l := a.mgr.get("s")
	set := func(online int) {
		l.mu.Lock()
		l.status, l.players = Running, &PingResult{Online: online, Max: 20}
		l.mu.Unlock()
	}
	wait := func() { time.Sleep(20 * time.Millisecond) }
	t0 := time.Now()
	set(0)
	a.mgr.sleepCheck(t0)
	a.mgr.sleepCheck(t0.Add(30 * time.Minute))
	wait()
	if count() != 0 {
		t.Fatal("slept with the setting off")
	}
	a.store.updateServer("s", func(c *ServerConfig) { c.SleepMinutes = 15 })
	a.mgr.sleepCheck(t0)
	a.mgr.sleepCheck(t0.Add(10 * time.Minute))
	set(1) // someone joins, and the wait starts again once they leave
	a.mgr.sleepCheck(t0.Add(12 * time.Minute))
	set(0)
	a.mgr.sleepCheck(t0.Add(13 * time.Minute))
	a.mgr.sleepCheck(t0.Add(20 * time.Minute))
	wait()
	if count() != 0 {
		t.Fatal("slept although someone was on within 15 minutes")
	}
	// A world being prepared keeps it awake with nobody on.
	l.mu.Lock()
	l.prep = &PrepareView{State: "running"}
	l.mu.Unlock()
	a.mgr.sleepCheck(t0.Add(40 * time.Minute))
	wait()
	if count() != 0 {
		t.Fatal("slept while preparing the world")
	}
	l.mu.Lock()
	l.prep = nil
	l.mu.Unlock()
	a.mgr.sleepCheck(t0.Add(41 * time.Minute))
	a.mgr.sleepCheck(t0.Add(56 * time.Minute))
	wait()
	if count() != 1 {
		t.Fatalf("slept %v", slept)
	}
	// If the game can't be asked who's on, it doesn't count as empty.
	l.mu.Lock()
	l.players = nil
	l.mu.Unlock()
	a.mgr.sleepCheck(t0.Add(57 * time.Minute))
	a.mgr.sleepCheck(t0.Add(90 * time.Minute))
	wait()
	if count() != 1 {
		t.Fatalf("slept without knowing who's on: %v", slept)
	}
}

func TestStoppingOrTurningOffEndsSleep(t *testing.T) {
	a, port, _, _ := sleepRig(t)
	a.store.updateServer("s", func(c *ServerConfig) { c.Relay, c.Public = true, true })
	if _, ok := a.mgr.wantedRelays()["s"]; !ok {
		t.Error("the relay lets go of a sleeping server")
	}
	if f, ok := a.mgr.wantedForwards()["s"]; !ok || f.udp || len(f.extra) != 0 || f.port != port {
		t.Errorf("router forward while asleep: %+v %v", f, ok)
	}
	if v := a.mgr.views()[0]; !v.Sleeping || v.SleepMinutes != 15 {
		t.Errorf("view %+v", v)
	}
	if err := a.mgr.stop("s", false); err != nil {
		t.Fatal(err)
	}
	if !portFree(port) {
		t.Error("still answering after Stop")
	}
	if a.store.server("s").WantRunning || a.mgr.views()[0].Sleeping {
		t.Error("Stop didn't end the sleep")
	}
	if _, ok := a.mgr.wantedRelays()["s"]; ok {
		t.Error("the relay kept a stopped server")
	}

	// Turning the setting off, or moving the port, ends it at the next check.
	l := a.mgr.get("s")
	l.mu.Lock()
	l.sleeping = true
	l.mu.Unlock()
	a.mgr.listenAsleep("s", l, port, sleepCard{})
	a.store.updateServer("s", func(c *ServerConfig) { c.SleepMinutes = 0 })
	a.mgr.sleepCheck(time.Now())
	if !portFree(port) {
		t.Error("still answering with the setting off")
	}
}

func TestSleepSetting(t *testing.T) {
	a, h, ck, _ := signedInApp(t)
	if w := call(h, "PUT", "/api/servers/s/sleep", `{"minutes":7}`, ck); w.Code != 400 {
		t.Errorf("7 minutes: %d", w.Code)
	}
	if w := call(h, "PUT", "/api/servers/s/sleep", `{"minutes":15}`, ck); w.Code != 200 || a.store.server("s").SleepMinutes != 15 {
		t.Errorf("15 minutes: %d %s", w.Code, w.Body)
	}
}

func TestAServerThatCantWakeGoesBackToSleep(t *testing.T) {
	a, _, _, _ := sleepRig(t)
	// Like start: the sleep ends first, then there isn't the memory for it.
	a.mgr.wakeStart = func(id string) error {
		a.mgr.get(id).endSleep()
		return errors.New("Not enough memory: this server needs 3072 MB and 1024 MB is free. Stop another server first.")
	}
	v := readReply(t, talk(t, a.mgr, sleepHandshake(2), loginStart("Steve")))
	if text, _ := v["text"].(string); !strings.Contains(text, "couldn't start") || !strings.Contains(text, "Not enough memory") {
		t.Errorf("disconnect %v", v)
	}
	if p, _ := listing(t, a.mgr)["players"].(map[string]any); p["max"] != float64(12) {
		t.Errorf("not answering again: %v", p)
	}
	if !a.mgr.views()[0].Sleeping {
		t.Error("not shown as sleeping")
	}
}

// The whole round: a running server goes to sleep, answers the list, and a
// player joining starts the game again on its port.
func TestSleepAndWakeARealServer(t *testing.T) {
	old := wakeDeadline
	wakeDeadline = time.Second
	defer func() { wakeDeadline = old }()
	port := freePort(t)
	m, l := runFakeWith(t, `echo '[INFO]: Done (1.2s)! For help, type "help"'
while read line; do [ "$line" = stop ] && exit 0; done`, func(m *Manager) {
		m.store.updateServer("s", func(c *ServerConfig) { c.Port, c.SleepMinutes = port, 15 })
	})
	l.waitFor(t, Running)
	if err := m.sleep("s", 15); err != nil {
		t.Fatal(err)
	}
	if v := m.views()[0]; !v.Sleeping || v.Status != Stopped {
		t.Fatalf("view %+v", v)
	}
	if !m.store.server("s").WantRunning {
		t.Error("sleep forgot the server should run after a reboot")
	}
	if portFree(port) {
		t.Fatal("asleep, nothing holds the port")
	}
	if p, _ := listing(t, m)["players"].(map[string]any); p["online"] != float64(0) {
		t.Fatalf("asleep, the list gets %v", p)
	}
	if !strings.Contains(strings.Join(l.lines, "|"), "going to sleep") {
		t.Error("the console doesn't say it went to sleep")
	}
	talk(t, m, sleepHandshake(2), loginStart("Steve"))
	l.waitFor(t, Running)
	if v := m.views()[0]; v.Sleeping {
		t.Error("still shown as sleeping after waking")
	}
	l.mu.Lock()
	w := l.waker
	l.mu.Unlock()
	if w != nil {
		t.Error("still answering for a running server")
	}
	m.stop("s", false)
	l.waitFor(t, Stopped)
}
