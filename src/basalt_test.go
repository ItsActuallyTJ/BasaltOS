package main

import (
	"bufio"
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func testApp(t *testing.T) *App {
	t.Helper()
	cfg := Config{Dev: true, DataDir: t.TempDir()}
	st, err := openStore(cfg.statePath())
	if err != nil {
		t.Fatal(err)
	}
	a := &App{cfg: cfg, store: st, auth: newAuth(), mgr: newManager(cfg, st), stats: &Sampler{}, wifi: newWifi(cfg), upd: newUpdates(cfg, st, func() error { return nil })}
	a.backups = newBackups(cfg, st, a.mgr)
	a.mgr.lastBackup = a.backups.lastBackup
	a.sftp = newSFTPServer(a)
	return a
}

func call(h http.Handler, method, path, body string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("X-Basalt", "1")
	for _, c := range cookies {
		r.AddCookie(c)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestEverythingPrivateNeedsSignIn(t *testing.T) {
	h := testApp(t).routes()
	for _, c := range [][2]string{{"GET", "/api/overview"}, {"GET", "/api/versions/paper"}, {"POST", "/api/servers"},
		{"POST", "/api/servers/x/start"}, {"POST", "/api/servers/x/stop"}, {"POST", "/api/servers/x/restart"},
		{"POST", "/api/servers/x/command"}, {"DELETE", "/api/servers/x"}, {"GET", "/api/servers/x/console"}, {"POST", "/api/system/poweroff"}} {
		if w := call(h, c[0], c[1], "{}"); w.Code != 401 {
			t.Errorf("%s %s: got %d, want 401", c[0], c[1], w.Code)
		}
	}
}

func TestSetupCodeLockoutAndReset(t *testing.T) {
	a := testApp(t)
	h := a.routes()
	for i := 0; i < maxFailures; i++ {
		if w := call(h, "POST", "/api/setup", `{"code":"AAAA-AAAA","password":"longenough1"}`); w.Code != 403 {
			t.Fatalf("wrong code: got %d", w.Code)
		}
	}
	good := `{"code":"` + a.auth.code() + `","password":"longenough1"}`
	if w := call(h, "POST", "/api/setup", good); w.Code != 429 {
		t.Fatalf("after too many tries even the right code must wait: got %d", w.Code)
	}
	a.auth.failures = map[string]*failure{}
	w := call(h, "POST", "/api/setup", good)
	if w.Code != 200 {
		t.Fatalf("setup: %d %s", w.Code, w.Body)
	}
	session := w.Result().Cookies()[0]
	if !session.HttpOnly || session.SameSite != http.SameSiteStrictMode {
		t.Error("session cookie is not locked down")
	}
	if w := call(h, "GET", "/api/overview", "", session); w.Code != 200 {
		t.Fatalf("signed in but got %d", w.Code)
	}
	if w := call(h, "POST", "/api/setup", good); w.Code != 409 {
		t.Fatalf("second setup must be refused: got %d", w.Code)
	}
	old := a.auth.code()
	if w := call(a.consoleRoutes(), "POST", "/reset-password", ""); w.Code != 200 {
		t.Fatal(w.Body)
	}
	if a.auth.code() == old {
		t.Error("reset must issue a new code")
	}
	if w := call(h, "GET", "/api/overview", "", session); w.Code != 401 {
		t.Error("reset must sign everyone out")
	}
}

func TestOtherWebsitesCannotAct(t *testing.T) {
	r := httptest.NewRequest("POST", "/api/system/poweroff", strings.NewReader("{}"))
	w := httptest.NewRecorder()
	testApp(t).routes().ServeHTTP(w, r)
	if w.Code != 403 {
		t.Errorf("got %d, want 403", w.Code)
	}
}

func TestSettingsSurviveAndDamageIsNotIgnored(t *testing.T) {
	p := filepath.Join(t.TempDir(), "s", "state.json")
	st, _ := openStore(p)
	if err := st.update(func(s *Settings) { s.Servers = append(s.Servers, &ServerConfig{ID: "a", Name: "A"}) }); err != nil {
		t.Fatal(err)
	}
	if st2, err := openStore(p); err != nil || st2.server("a") == nil {
		t.Fatal("server was not saved", err)
	}
	if fi, _ := os.Stat(p); fi.Mode().Perm() != 0o600 {
		t.Errorf("settings readable by others: %v", fi.Mode())
	}
	os.WriteFile(p, []byte("{broken"), 0o600)
	if _, err := openStore(p); err == nil {
		t.Error("a damaged settings file must stop the service, not reopen setup")
	}
}

// The image build runs tests with -short, in a sandbox without any network.
func needsNetwork(t *testing.T) {
	if testing.Short() {
		t.Skip("needs a local network")
	}
}

func TestDownloadChecksum(t *testing.T) {
	needsNetwork(t)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("hello")) }))
	defer srv.Close()
	old := http.DefaultTransport
	http.DefaultTransport = srv.Client().Transport
	defer func() { http.DefaultTransport = old }()
	const sum = "2cf24dba5fb0a30e26e83b2ac5b9e29e1b161e5c1fa7425e73043362938b9824"
	p := filepath.Join(t.TempDir(), "f")
	if err := download(context.Background(), &Artifact{URL: srv.URL, SHA256: strings.Repeat("0", 64)}, p, nil); err == nil {
		t.Error("wrong checksum accepted")
	}
	if _, err := os.Stat(p); err == nil {
		t.Error("a bad download was left on disk")
	}
	if err := download(context.Background(), &Artifact{URL: srv.URL, SHA256: sum}, p, nil); err != nil {
		t.Error(err)
	}
	if err := download(context.Background(), &Artifact{URL: "http://example.com/x"}, p+"2", nil); err == nil {
		t.Error("plain HTTP accepted")
	}
}

func TestOnlyTuningFlagsAreAccepted(t *testing.T) {
	got := safeFlags([]string{"-XX:+UseG1GC", "-XX:G1HeapRegionSize=8M", "-XX:OnOutOfMemoryError=sh", "-javaagent:x.jar", "-Dx=y", "-XX:Flags=/etc/x"})
	if strings.Join(got, " ") != "-XX:+UseG1GC -XX:G1HeapRegionSize=8M" {
		t.Error(got)
	}
}

// A stand-in for Java: a script that behaves like a game server.
func runFake(t *testing.T, script string) (*Manager, *Live) {
	t.Helper()
	return runFakeWith(t, script, nil)
}

// runFakeWith lets a test change the manager before the server starts.
func runFakeWith(t *testing.T, script string, setup func(*Manager)) (*Manager, *Live) {
	t.Helper()
	a := testApp(t)
	bin := filepath.Join(t.TempDir(), "java")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	a.store.update(func(s *Settings) {
		s.Servers = []*ServerConfig{{ID: "s", Name: "S", Java: 21, MemoryMB: 1, Port: 1, Installed: true}}
	})
	a.mgr = newManager(a.cfg, a.store)
	a.mgr.javas = map[int]string{21: bin}
	if setup != nil {
		setup(a.mgr)
	}
	os.MkdirAll(a.cfg.serverDir("s"), 0o755)
	if err := a.mgr.start("s"); err != nil {
		t.Skip(err) // a build machine with very little memory
	}
	return a.mgr, a.mgr.get("s")
}

func (l *Live) waitFor(t *testing.T, want Status) {
	t.Helper()
	for i := 0; i < 500; i++ {
		l.mu.Lock()
		got := l.status
		l.mu.Unlock()
		if got == want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("status is %s, want %s", l.status, want)
}

func TestServerLifeCycle(t *testing.T) {
	m, l := runFake(t, `echo '[INFO]: Done (1.2s)! For help, type "help"'
while read line; do [ "$line" = stop ] && exit 0; echo "got $line"; done`)
	l.waitFor(t, Running)
	if err := m.start("s"); err == nil {
		t.Error("started twice")
	}
	if err := m.remove("s"); err == nil {
		t.Error("deleted a running server")
	}
	if err := m.command("s", "/say hi\nstop"); err != nil {
		t.Error(err)
	}
	if err := m.stop("s", false); err != nil {
		t.Error(err)
	}
	l.waitFor(t, Stopped)
	if m.store.server("s").WantRunning {
		t.Error("a server stopped by hand must stay stopped after a reboot")
	}
	if all := strings.Join(l.lines, "|"); !strings.Contains(all, "got say histop") {
		t.Error("a pasted line break must not become a second command:", all)
	}
}

func TestEarlyExitsAreReportedAsCrashes(t *testing.T) {
	for _, script := range []string{"exit 0", "exit 3"} {
		_, l := runFake(t, script)
		l.waitFor(t, Crashed)
		if _, msg, _ := l.snapshot(); msg == "" {
			t.Error("no reason given")
		}
	}
}

func TestChooseJava(t *testing.T) {
	have := map[int]string{21: "j21", 25: "j25"}
	for need, want := range map[int]string{17: "j21", 21: "j21", 25: "j25", 26: "", 8: "", 16: ""} {
		if got, _ := chooseJava(need, have); got != want {
			t.Errorf("need %d: got %q want %q", need, got, want)
		}
	}
	// Old servers break on a newer Java, so 8 means 8 and 16 means 16 or 17.
	have = map[int]string{8: "j8", 11: "j11", 17: "j17", 21: "j21"}
	for need, want := range map[int]string{8: "j8", 7: "j8", 11: "j11", 16: "j17", 17: "j17", 18: "j21"} {
		if got, _ := chooseJava(need, have); got != want {
			t.Errorf("need %d: got %q want %q", need, got, want)
		}
	}
	for need, want := range map[int]int{8: 8, 11: 11, 16: 17, 17: 17, 21: 0, 25: 0} {
		if got := downloadable(need); got != want {
			t.Errorf("downloadable(%d) = %d, want %d", need, got, want)
		}
	}
}

func TestMemorySliderLimitAlwaysFits(t *testing.T) {
	for usable := 2048; usable < 131072; usable += 137 {
		if h := maxHeapMB(usable); memoryLimit(h) > usable {
			t.Fatalf("usable %d: heap %d needs %d", usable, h, memoryLimit(h))
		}
	}
}

func TestIDsAreSafeFolderNames(t *testing.T) {
	for _, n := range []string{"../../etc", "Friday café", "....", "日本語", strings.Repeat("x", 99)} {
		if id := newID(n); notSlug.MatchString(strings.ReplaceAll(id, "-", "")) || strings.HasPrefix(id, "-") || len(id) > 31 {
			t.Errorf("%q gave %q", n, id)
		}
	}
}

func TestPing(t *testing.T) {
	needsNetwork(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		bufio.NewReader(c).Peek(1)
		js := `{"players":{"online":2,"max":20,"sample":[{"name":"Alex"},{"name":"Steve"}]}}`
		c.Write(packet(append([]byte{0, byte(len(js))}, js...)))
	}()
	r, err := pingServer(ln.Addr().(*net.TCPAddr).Port)
	if err != nil || r.Online != 2 || r.Max != 20 || len(r.Names) != 2 {
		t.Fatalf("%+v %v", r, err)
	}
}

func TestStatusScreenFits(t *testing.T) {
	st := ConsoleStatus{SetupCode: "ABCD-2345", System: SystemView{Hostname: "basalt", Addresses: []string{"192.168.1.40"}, MemTotalMB: 8192, ReserveMB: 512, DiskTotalMB: 100000, DiskFreeMB: 90000}}
	for i := 0; i < 30; i++ {
		st.Servers = append(st.Servers, ServerView{Name: "A very long server name that keeps going on", Status: Running, Port: 25565 + i})
	}
	for _, size := range [][2]int{{80, 25}, {160, 50}, {60, 20}, {240, 67}} {
		lines := strings.Split(render(st, nil, size[0], size[1], "", ""), "\r\n")
		if len(lines) > size[1]-1 {
			t.Errorf("%v: %d lines", size, len(lines))
		}
		for _, l := range lines[:len(lines)-1] {
			if n := len([]rune(ansi.ReplaceAllString(l, ""))); n >= size[0] {
				t.Errorf("%v: line is %d wide", size, n)
			}
		}
	}
}

// Deleting a server renames its folder under the Manager's lock and deletes
// it after, so other pages don't wait for a big world to go (#99).
func TestDeleteDoesNotHoldTheLock(t *testing.T) {
	a := backupRig(t)
	m := a.mgr
	free := false
	m.removeAll = func(p string) error {
		if m.mu.TryLock() {
			free = true
			m.mu.Unlock()
		}
		return os.RemoveAll(p)
	}
	if err := m.remove("s"); err != nil {
		t.Fatal(err)
	}
	if !free {
		t.Error("the lock was held while the folder was deleted")
	}
	left, _ := filepath.Glob(filepath.Join(a.cfg.DataDir, "servers", "*"))
	if len(left) != 0 {
		t.Errorf("left behind: %v", left)
	}
	// A folder a power cut left half deleted goes at the next start.
	os.MkdirAll(filepath.Join(a.cfg.DataDir, "servers", deletingPrefix+"x-1", "world"), 0o755)
	m.cleanDeleted()
	if left, _ := filepath.Glob(filepath.Join(a.cfg.DataDir, "servers", "*")); len(left) != 0 {
		t.Errorf("after cleaning: %v", left)
	}
}

// Starting does its slow part outside the lock, so two starts at once must
// still give one running server.
func TestStartsDoNotOverlap(t *testing.T) {
	m, l := runFakeWith(t, countingServer, nil)
	l.waitFor(t, Running)
	if err := m.stop("s", true); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	ok := 0
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if m.start("s") == nil {
				mu.Lock()
				ok++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if ok != 1 {
		t.Fatalf("%d starts worked at once", ok)
	}
	l.waitFor(t, Running)
	if err := m.remove("s"); err == nil {
		t.Error("a running server was deleted")
	}
	m.stop("s", true)
	if n := starts(t, m); n != 2 {
		t.Errorf("the game was started %d times, want 2", n)
	}
}
