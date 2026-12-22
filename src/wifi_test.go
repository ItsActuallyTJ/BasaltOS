package main

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeIwd answers busctl calls the way iwd does, and like iwd it reads the
// networks it knows from the files in its folder.
type fakeIwd struct {
	dir       string
	mu        sync.Mutex
	nets      []*fakeNet
	connected string
	scanned   bool
	scans     int
	manual    map[string]bool // known networks set not to join by themselves
}

type fakeNet struct {
	name, typ, password string
	signal              int
	hidden              bool // only seen after a scan asks for it by name
}

const station = "/net/connman/iwd/0/4"

func netPath(name, typ string) string {
	return station + "/" + hex.EncodeToString([]byte(name)) + "_" + typ
}
func knownPath(name, typ string) string {
	return "/net/connman/iwd/" + hex.EncodeToString([]byte(name)) + "_" + typ
}

func v(typ string, data any) map[string]any { return map[string]any{"type": typ, "data": data} }

// known reads the folder: name and type of each file, and its passphrase.
func (f *fakeIwd) known() map[[2]string]string {
	out := map[[2]string]string{}
	l, _ := os.ReadDir(f.dir)
	for _, e := range l {
		base, typ, ok := strings.Cut(e.Name(), ".")
		if !ok || (typ != "psk" && typ != "open") {
			continue
		}
		name := base
		if strings.HasPrefix(base, "=") {
			b, _ := hex.DecodeString(base[1:])
			name = string(b)
		}
		pass := ""
		b, _ := os.ReadFile(filepath.Join(f.dir, e.Name()))
		for _, line := range strings.Split(string(b), "\n") {
			if p, ok := strings.CutPrefix(line, "Passphrase="); ok {
				// iwd's settings format: \s is a space, \\ a backslash.
				pass = strings.NewReplacer(`\\`, `\`, `\s`, " ").Replace(p)
			}
		}
		out[[2]string{name, typ}] = pass
	}
	return out
}

func (f *fakeIwd) visible(n *fakeNet) bool {
	if !n.hidden {
		return true
	}
	_, ok := f.known()[[2]string{n.name, n.typ}]
	return ok && f.scanned
}

func (f *fakeIwd) call(args ...string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if args[0] == "set-property" {
		if len(args) == 7 && args[3] == iwd+".KnownNetwork" && args[4] == "AutoConnect" {
			if f.manual == nil {
				f.manual = map[string]bool{}
			}
			f.manual[args[2]] = args[6] == "false"
		}
		return nil, nil
	}
	path, method := args[2], args[4]
	switch method {
	case "GetManagedObjects":
		objs := map[string]any{
			station: map[string]any{
				iwd + ".Device":  map[string]any{"Name": v("s", "wlan0"), "Powered": v("b", true)},
				iwd + ".Station": map[string]any{"State": v("s", map[bool]string{true: "connected", false: "disconnected"}[f.connected != ""]), "Scanning": v("b", false)},
			},
		}
		known := f.known()
		for k := range known {
			hidden := false
			for _, n := range f.nets {
				if n.name == k[0] && n.hidden {
					hidden = true
				}
			}
			objs[knownPath(k[0], k[1])] = map[string]any{iwd + ".KnownNetwork": map[string]any{"Name": v("s", k[0]), "Type": v("s", k[1]), "Hidden": v("b", hidden),
				"AutoConnect": v("b", !f.manual[knownPath(k[0], k[1])])}}
		}
		for _, n := range f.nets {
			if !f.visible(n) {
				continue
			}
			p := map[string]any{"Name": v("s", n.name), "Type": v("s", n.typ), "Connected": v("b", f.connected == n.name)}
			if _, ok := known[[2]string{n.name, n.typ}]; ok {
				p["KnownNetwork"] = v("o", knownPath(n.name, n.typ))
			}
			objs[netPath(n.name, n.typ)] = map[string]any{iwd + ".Network": p}
		}
		return json.Marshal(map[string]any{"type": "a{oa{sa{sv}}}", "data": []any{objs}})
	case "GetOrderedNetworks":
		var l []*fakeNet
		for _, n := range f.nets {
			if f.visible(n) {
				l = append(l, n)
			}
		}
		sort.Slice(l, func(i, j int) bool { return l[i].signal > l[j].signal })
		pairs := []any{}
		for _, n := range l {
			pairs = append(pairs, []any{netPath(n.name, n.typ), n.signal})
		}
		return json.Marshal(map[string]any{"type": "a(on)", "data": []any{pairs}})
	case "Scan":
		f.scanned = true
		f.scans++
		return json.Marshal(map[string]any{"type": "", "data": []any{}})
	case "Connect":
		for _, n := range f.nets {
			if netPath(n.name, n.typ) != path {
				continue
			}
			pass, ok := f.known()[[2]string{n.name, n.typ}]
			if !ok {
				return nil, errors.New("No Agent registered")
			}
			if pass != n.password {
				return nil, errors.New("Operation failed")
			}
			f.connected = n.name
			return []byte(`{"type":"","data":[]}`), nil
		}
		return nil, errors.New("Object not found")
	case "Forget":
		for k := range f.known() {
			if knownPath(k[0], k[1]) == path {
				os.Remove(filepath.Join(f.dir, iwdFile(k[0], k[1])))
				if f.connected == k[0] {
					f.connected = ""
				}
				return []byte(`{"type":"","data":[]}`), nil
			}
		}
		return nil, errors.New("Object not found")
	}
	return nil, errors.New("unexpected call " + strings.Join(args, " "))
}

func fakeWifi(t *testing.T, nets ...*fakeNet) (*Wifi, *fakeIwd) {
	dir := t.TempDir()
	f := &fakeIwd{dir: dir, nets: nets}
	return &Wifi{dir: dir, call: f.call, adapter: func() bool { return true }, wait: time.Millisecond}, f
}

// joined waits for a join to finish and returns its error, if any.
func joined(t *testing.T, w *Wifi) string {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(2 * time.Millisecond) {
		if st := w.status(false); st.Joining == "" {
			return st.Error
		}
	}
	t.Fatal("joining never finished")
	return ""
}

func TestWifiFileNamesMatchIwd(t *testing.T) {
	for name, want := range map[string]string{"Home Net-2_": "Home Net-2_.psk", "Café": "=436166c3a9.psk", "a.b": "=612e62.psk", "../x": "=2e2e2f78.psk"} {
		if got := iwdFile(name, "psk"); got != want {
			t.Errorf("%q: got %q, want %q", name, got, want)
		}
	}
}

func TestWifiPasswordRules(t *testing.T) {
	for _, p := range []string{"short", strings.Repeat("x", 64), "pässwörd123", "line\nbreak1", "tab\there12"} {
		if checkPassword(p) == nil {
			t.Errorf("%q was accepted", p)
		}
	}
	for _, p := range []string{"12345678", ` sp\ce=#[x] `, strings.Repeat("y", 63)} {
		if err := checkPassword(p); err != nil {
			t.Errorf("%q: %v", p, err)
		}
	}
	for _, n := range []string{"", strings.Repeat("n", 33), "bad\x00name", "\xff"} {
		if checkNetworkName(n) == nil {
			t.Errorf("name %q was accepted", n)
		}
	}
}

func TestWifiJoinAndForget(t *testing.T) {
	home := &fakeNet{name: "Home", typ: "psk", password: `pa=ss\w#rd 1`, signal: -5200}
	spaced := &fakeNet{name: "Café wifi", typ: "psk", password: " spaced out ", signal: -7000}
	open := &fakeNet{name: "Library", typ: "open", signal: -7800}
	work := &fakeNet{name: "Work", typ: "8021x", signal: -6500}
	w, f := fakeWifi(t, home, spaced, open, work)

	st := w.status(false)
	if st.Problem != "" || len(st.Networks) != 4 || st.Networks[0].Name != "Home" || st.Networks[0].Signal != 4 || st.Networks[3].Signal != 1 {
		t.Fatalf("unexpected status: %+v", st)
	}
	if err := w.join("Work", "whatever123", false); err == nil || !strings.Contains(err.Error(), "work or school") {
		t.Errorf("an enterprise network was accepted: %v", err)
	}
	if err := w.join("Nowhere", "whatever123", false); err == nil {
		t.Error("a network that isn't there was accepted")
	}
	if err := w.join("Home", "short", false); err == nil {
		t.Error("a short password was accepted")
	}

	// A wrong password leaves nothing behind.
	if err := w.join("Home", "wrong password", false); err != nil {
		t.Fatal(err)
	}
	if e := joined(t, w); !strings.Contains(e, "Check the password") {
		t.Errorf("wrong password: %q", e)
	}
	if _, err := os.Stat(filepath.Join(w.dir, "Home.psk")); err == nil {
		t.Error("the file for a failed join was kept")
	}

	// Backslashes and spaces at the ends have to survive iwd's file format.
	for _, n := range []*fakeNet{home, spaced} {
		if err := w.join(n.name, n.password, false); err != nil {
			t.Fatal(err)
		}
		if e := joined(t, w); e != "" {
			t.Fatalf("%s: %s", n.name, e)
		}
		if st := w.status(false); st.Connected != n.name || st.Networks[0].Name != n.name {
			t.Errorf("%s: not shown as connected: %+v", n.name, st)
		}
	}
	if i, err := os.Stat(filepath.Join(w.dir, "Home.psk")); err != nil || i.Mode().Perm() != 0o600 {
		t.Errorf("the saved password is not private: %v %v", i, err)
	}
	if err := w.join("Café wifi", "", false); err == nil {
		t.Error("joining the network already in use was accepted")
	}

	// A saved network is joined again without asking for its password.
	if err := w.join("Home", "", false); err != nil {
		t.Fatal(err)
	}
	if e := joined(t, w); e != "" || f.connected != "Home" {
		t.Errorf("rejoining a saved network: %q, connected to %q", e, f.connected)
	}

	// A wrong new password for a saved network puts the old one back.
	if err := w.join("Library", "", false); err != nil {
		t.Fatal(err)
	}
	joined(t, w)
	if err := w.join("Home", "typo typo", false); err != nil {
		t.Fatal(err)
	}
	joined(t, w)
	if pass := f.known()[[2]string{"Home", "psk"}]; pass != home.password {
		t.Errorf("the old password was not restored: %q", pass)
	}

	if err := w.forget("Library", "open"); err != nil {
		t.Fatal(err)
	}
	if st := w.status(false); st.Connected != "" || len(st.Saved) != 2 {
		t.Errorf("after forgetting: %+v", st)
	}
	if err := w.forget("Library", "open"); err == nil {
		t.Error("forgetting twice worked")
	}
}

func TestWifiHiddenNetwork(t *testing.T) {
	w, f := fakeWifi(t, &fakeNet{name: "Attic", typ: "psk", password: "hidden away", signal: -6000, hidden: true})
	if n := len(w.status(false).Networks); n != 0 {
		t.Fatalf("a hidden network was listed before anyone asked for it: %d", n)
	}
	if err := w.join("Attic", "hidden away", true); err != nil {
		t.Fatal(err)
	}
	if e := joined(t, w); e != "" || f.connected != "Attic" {
		t.Fatalf("hidden network: %q, connected to %q", e, f.connected)
	}
	b, _ := os.ReadFile(filepath.Join(w.dir, "Attic.psk"))
	if !strings.Contains(string(b), "Hidden=true") {
		t.Errorf("not saved as hidden:\n%s", b)
	}
}

func TestWifiWithoutAdapter(t *testing.T) {
	w, _ := fakeWifi(t)
	w.adapter = func() bool { return false }
	if st := w.status(true); !strings.Contains(st.Problem, "No Wi-Fi adapter") {
		t.Errorf("got %+v", st)
	}
	if err := w.join("Home", "password1", false); err == nil {
		t.Error("joining without an adapter worked")
	}
}

// The whole first-time path on the machine's own keyboard: W, pick, type the
// password, wait.
func TestWifiFromTheScreen(t *testing.T) {
	devnull, _ := os.Open(os.DevNull)
	stdout := os.Stdout
	os.Stdout = devnull
	defer func() { os.Stdout = stdout }()

	a := testApp(t)
	w, f := fakeWifi(t, &fakeNet{name: "Home", typ: "psk", password: "secret pass", signal: -5000},
		&fakeNet{name: "Shed", typ: "open", signal: -8000})
	a.wifi = w
	// The same private socket the real screen uses, which also works where
	// the image is built, with no network at all.
	cfg := Config{RunDir: t.TempDir()}
	ln, err := net.Listen("unix", cfg.socketPath())
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: a.consoleRoutes()}
	go srv.Serve(ln)
	defer srv.Close()
	s := &screen{http: consoleClient(cfg), lastOK: time.Now()}
	s.last.System.Wifi = true
	typeIn := func(text string) {
		for _, b := range []byte(text) {
			s.input(b)
		}
	}
	waitJoin := func() {
		for i := 0; i < 500 && s.wifi != nil && s.wifi.stage == "joining"; i++ {
			time.Sleep(5 * time.Millisecond)
			s.drawWifi(80, 25)
		}
	}

	s.key('w')
	s.drawWifi(80, 25)
	typeIn("\x1b[B\x1b[A") // arrow keys move the choice, and don't count as Esc
	if s.wifi == nil || s.wifi.sel != 0 {
		t.Fatal("arrow keys closed the Wi-Fi screen or moved wrongly")
	}
	typeIn("1wrong one\n")
	waitJoin()
	if s.wifi == nil || s.wifi.stage != "password" || !strings.Contains(s.wifi.problem, "Check the password") {
		t.Fatalf("after a wrong password: %+v", s.wifi)
	}
	typeIn("secret pas\x7fss\n") // with a typo fixed by Backspace
	waitJoin()
	if s.wifi != nil || f.connected != "Home" || !strings.Contains(s.note, "Connected to Home") {
		t.Fatalf("not joined: %+v, connected to %q, note %q", s.wifi, f.connected, s.note)
	}
	if out := renderWifi(&wifiUI{stage: "list", st: w.status(false)}, 80, 25); !strings.Contains(out, "Connected to") || !strings.Contains(out, "Shed") {
		t.Errorf("list screen:\n%s", out)
	}
}

// A connected machine doesn't scan just because the page is open, since
// each scan takes the radio off the network for a moment. Asking, roaming,
// or not being connected still does.
func TestWifiScansOnlyWhenItShould(t *testing.T) {
	w, f := fakeWifi(t, &fakeNet{name: "home", typ: "psk", password: "correct horse", signal: -5000})
	scans := func() int {
		time.Sleep(20 * time.Millisecond) // the scan runs on its own
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.scans
	}
	w.status(false)
	if n := scans(); n != 1 {
		t.Fatalf("not connected: %d scans, want 1", n)
	}
	if err := w.join("home", "correct horse", false); err != nil {
		t.Fatal(err)
	}
	if e := joined(t, w); e != "" {
		t.Fatal(e)
	}
	w.lastScan = time.Time{}
	w.status(false)
	if n := scans(); n != 1 {
		t.Fatalf("connected: %d scans, want still 1", n)
	}
	w.status(true)
	if n := scans(); n != 2 {
		t.Fatalf("asked to look: %d scans, want 2", n)
	}
}

// Joining a network with roaming off leaves only that one joining by itself,
// so the machine doesn't hop to another saved network when its own drops.
// Turning roaming on lets them all join again.
func TestWifiStaysOnTheNetworkItJoined(t *testing.T) {
	w, f := fakeWifi(t,
		&fakeNet{name: "home", typ: "psk", password: "correct horse", signal: -5000},
		&fakeNet{name: "garage", typ: "psk", password: "battery staple", signal: -4000})
	for _, n := range []struct{ name, pass string }{{"garage", "battery staple"}, {"home", "correct horse"}} {
		if err := w.join(n.name, n.pass, false); err != nil {
			t.Fatal(err)
		}
		if e := joined(t, w); e != "" {
			t.Fatal(e)
		}
	}
	if !f.manual[knownPath("garage", "psk")] || f.manual[knownPath("home", "psk")] {
		t.Fatalf("after joining home: %v, want only garage set not to join by itself", f.manual)
	}

	w.conf = filepath.Join(t.TempDir(), "iwd-main.conf")
	restarts := 0
	w.restart = func() error { restarts++; return nil }
	on := true
	w.roam = func() bool { return on }
	if err := w.setRoam(true); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(w.conf); err != nil || !strings.Contains(string(b), "PowerSaveDisable=*") || strings.Contains(string(b), "DisableRoamingScan") {
		t.Fatalf("roaming settings: %q, %v", b, err)
	}
	if restarts != 1 || f.manual[knownPath("garage", "psk")] {
		t.Fatalf("roaming on: %d restarts, %v", restarts, f.manual)
	}
	if !w.status(false).Roam {
		t.Error("status doesn't say roaming is on")
	}

	on = false
	if err := w.setRoam(false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(w.conf); !os.IsNotExist(err) {
		t.Errorf("roaming off left its settings behind: %v", err)
	}
	if restarts != 2 || !f.manual[knownPath("garage", "psk")] || f.manual[knownPath("home", "psk")] {
		t.Fatalf("roaming off: %d restarts, %v", restarts, f.manual)
	}
}

// The settings used while roaming are the image's, minus the [Scan] part.
// If someone changes the image's file, this says to change both.
func TestRoamingSettingsMatchTheImage(t *testing.T) {
	b, err := os.ReadFile("../mkosi.extra/etc/iwd/main.conf")
	if err != nil {
		t.Skip("image files aren't here:", err)
	}
	want, section := []string{}, ""
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "[") {
			section = line
		}
		if line != "" && !strings.HasPrefix(line, "#") && section != "[Scan]" {
			want = append(want, line)
		}
	}
	got := []string{}
	for _, line := range strings.Split(roamingConf, "\n") {
		if line != "" && !strings.HasPrefix(line, "#") {
			got = append(got, line)
		}
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("roamingConf is\n%s\nbut the image has\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}
