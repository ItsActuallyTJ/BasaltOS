package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

// Wi-Fi is run by iwd. It keeps the networks it knows as files in its state
// folder, which the image binds to /data/system/wifi so they survive updates.
// Questions go to it over D-Bus through busctl, which comes with systemd, so
// no D-Bus library is needed.

const iwd = "net.connman.iwd"

type WifiNetwork struct {
	Name      string `json:"name"`
	Security  string `json:"security"` // open, psk, 8021x or wep, as iwd calls them
	Signal    int    `json:"signal"`   // 0 to 4 bars
	Known     bool   `json:"known"`
	Connected bool   `json:"connected"`
	path      string
}

type SavedNetwork struct {
	Name     string `json:"name"`
	Security string `json:"security"`
	Hidden   bool   `json:"hidden"`
	path     string
}

type WifiStatus struct {
	Roam      bool           `json:"roam"`      // looks for other networks and access points while connected
	Problem   string         `json:"problem"`   // why Wi-Fi can't be used at all, in plain words
	Connected string         `json:"connected"` // the network in use, if any
	Joining   string         `json:"joining"`
	Error     string         `json:"error"` // why the last join failed
	Networks  []WifiNetwork  `json:"networks"`
	Saved     []SavedNetwork `json:"saved"`
	station   string
}

type Wifi struct {
	dir      string // where iwd keeps the networks it knows
	dev      bool
	call     func(args ...string) ([]byte, error) // busctl; tests replace it
	adapter  func() bool
	usb      func(iface string) bool // whether an adapter is plugged in by USB
	wait     time.Duration           // between looks while waiting on iwd
	restart  func() error            // restarts iwd; tests replace it
	roam     func() bool             // the person's choice; off means stay put once connected
	conf     string                  // BasaltOS's own iwd settings, used while roaming is on
	mu       sync.Mutex
	joining  string
	failed   string
	lastScan time.Time
}

func newWifi(cfg Config) *Wifi {
	return &Wifi{dir: filepath.Join(cfg.DataDir, "system", "wifi"), dev: cfg.Dev, call: busctl, adapter: hasWifi, usb: onUSB, wait: 250 * time.Millisecond,
		conf:    filepath.Join(cfg.DataDir, "system", "iwd-main.conf"),
		restart: func() error { return exec.Command("systemctl", "restart", "iwd.service").Run() }}
}

func busctl(args ...string) ([]byte, error) {
	cmd := exec.Command("busctl", append([]string{"--system", "--json=short", "--timeout=45"}, args...)...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		msg := strings.TrimPrefix(strings.TrimSpace(stderr.String()), "Call failed: ")
		if msg == "" {
			msg = err.Error()
		}
		return nil, errors.New(msg)
	}
	return out, nil
}

// hasWifi reports whether the kernel found a Wi-Fi adapter it can drive.
func hasWifi() bool {
	m, _ := filepath.Glob("/sys/class/net/*/wireless")
	return len(m) > 0
}

// onUSB reports whether a network interface is on a USB adapter.
func onUSB(iface string) bool {
	p, err := filepath.EvalSymlinks("/sys/class/net/" + iface + "/device")
	return err == nil && strings.Contains(p, "/usb")
}

// ---- Reading what iwd knows ------------------------------------------------

// variant is how busctl writes a D-Bus value as JSON.
type variant struct {
	Type string          `json:"type"`
	Data json.RawMessage `json:"data"`
}

type props map[string]variant

func (p props) str(k string) string {
	var s string
	if v, ok := p[k]; ok {
		_ = json.Unmarshal(v.Data, &s)
	}
	return s
}

func (p props) boolean(k string) bool {
	var b bool
	if v, ok := p[k]; ok {
		_ = json.Unmarshal(v.Data, &b)
	}
	return b
}

// objects maps each object path to its interfaces and their properties.
type objects map[string]map[string]props

func (w *Wifi) objects() (objects, error) {
	out, err := w.call("call", iwd, "/", "org.freedesktop.DBus.ObjectManager", "GetManagedObjects")
	if err != nil {
		return nil, err
	}
	var r struct{ Data []objects }
	if err := json.Unmarshal(out, &r); err != nil || len(r.Data) != 1 {
		return nil, errors.New("unexpected answer from iwd")
	}
	return r.Data[0], nil
}

// with lists the paths that have an interface, in a fixed order.
func (o objects) with(iface string) []string {
	var l []string
	for p, ifs := range o {
		if _, ok := ifs[iface]; ok {
			l = append(l, p)
		}
	}
	sort.Strings(l)
	return l
}

func bars(dbm100 int) int {
	switch {
	case dbm100 >= -6000:
		return 4
	case dbm100 >= -6700:
		return 3
	case dbm100 >= -7400:
		return 2
	case dbm100 >= -8100:
		return 1
	}
	return 0
}

// status says what the machine's Wi-Fi is doing. With scan, it also asks for
// a fresh look around now and then, since someone is watching the list. A
// machine that isn't connected always looks, so it can be set up.
func (w *Wifi) status(scan bool) WifiStatus {
	st := WifiStatus{Networks: []WifiNetwork{}, Saved: []SavedNetwork{}, Roam: w.roaming()}
	w.mu.Lock()
	st.Joining, st.Error = w.joining, w.failed
	w.mu.Unlock()
	if w.dev {
		st.Problem = "Wi-Fi isn't available in dev mode."
		return st
	}
	if !w.adapter() {
		st.Problem = "No Wi-Fi adapter was found. If this machine has one, BasaltOS may not include the software it needs yet."
		return st
	}
	objs, err := w.objects()
	if err != nil {
		st.Problem = "Wi-Fi isn't working right now (" + err.Error() + "). Restarting the machine may help."
		return st
	}
	dev := w.useOne(objs)
	if objs[dev][iwd+".Station"] == nil {
		// Switched off in software is something iwd can undo.
		adapters := objs.with(iwd + ".Adapter")
		if a := objs[dev][iwd+".Device"].str("Adapter"); a != "" {
			adapters = []string{a}
		}
		for _, p := range adapters {
			_, _ = w.call("set-property", iwd, p, iwd+".Adapter", "Powered", "b", "true")
		}
		if dev != "" {
			_, _ = w.call("set-property", iwd, dev, iwd+".Device", "Powered", "b", "true")
		}
		if objs, err = w.objects(); err == nil {
			dev = w.useOne(objs)
		}
		if objs[dev][iwd+".Station"] == nil {
			st.Problem = "Wi-Fi is switched off on this machine. If it has a Wi-Fi switch or key, turn it on."
			return st
		}
	}
	st.station = dev
	sp := objs[st.station][iwd+".Station"]

	for _, p := range objs.with(iwd + ".KnownNetwork") {
		k := objs[p][iwd+".KnownNetwork"]
		st.Saved = append(st.Saved, SavedNetwork{Name: k.str("Name"), Security: k.str("Type"), Hidden: k.boolean("Hidden"), path: p})
	}
	sort.Slice(st.Saved, func(i, j int) bool { return strings.ToLower(st.Saved[i].Name) < strings.ToLower(st.Saved[j].Name) })

	// iwd lists what it can hear, strongest first.
	if out, err := w.call("call", iwd, st.station, iwd+".Station", "GetOrderedNetworks"); err == nil {
		var r struct{ Data [][][]json.RawMessage }
		if json.Unmarshal(out, &r) == nil && len(r.Data) == 1 {
			for _, pair := range r.Data[0] {
				var path string
				var signal int
				if len(pair) != 2 || json.Unmarshal(pair[0], &path) != nil || json.Unmarshal(pair[1], &signal) != nil {
					continue
				}
				n := objs[path][iwd+".Network"]
				if n == nil {
					continue
				}
				net := WifiNetwork{Name: n.str("Name"), Security: n.str("Type"), Signal: bars(signal),
					Known: n.str("KnownNetwork") != "", Connected: n.boolean("Connected"), path: path}
				if net.Connected {
					st.Connected = net.Name
					st.Networks = append([]WifiNetwork{net}, st.Networks...)
				} else {
					st.Networks = append(st.Networks, net)
				}
			}
		}
	}
	if st.Connected == "" && sp.str("State") == "connected" {
		if n := objs[sp.str("ConnectedNetwork")][iwd+".Network"]; n != nil {
			st.Connected = n.str("Name")
		}
	}

	if (scan || st.Connected == "") && st.Joining == "" && !sp.boolean("Scanning") {
		w.mu.Lock()
		due := time.Since(w.lastScan) > 15*time.Second
		if due {
			w.lastScan = time.Now()
		}
		w.mu.Unlock()
		if due {
			go func() { _, _ = w.call("call", iwd, st.station, iwd+".Station", "Scan") }()
		}
	}
	return st
}

// useOne keeps a single Wi-Fi adapter switched on and returns it. iwd joins
// a known network with every adapter it has, so a PC with a built-in card and
// a USB stick got two addresses on one network and two equal routes, and big
// downloads stalled. One that is already connected is kept, so a working
// connection isn't dropped; otherwise the built-in card is preferred.
func (w *Wifi) useOne(objs objects) string {
	devs := objs.with(iwd + ".Device")
	if len(devs) == 0 {
		return ""
	}
	score := func(p string) int {
		n := 0
		if s := objs[p][iwd+".Station"].str("State"); s == "connected" || s == "connecting" {
			n += 2
		}
		if w.usb == nil || !w.usb(objs[p][iwd+".Device"].str("Name")) {
			n++
		}
		return n
	}
	best := devs[0]
	for _, p := range devs[1:] {
		if score(p) > score(best) {
			best = p
		}
	}
	for _, p := range devs {
		if p != best && objs[p][iwd+".Device"].boolean("Powered") {
			_, _ = w.call("set-property", iwd, p, iwd+".Device", "Powered", "b", "false")
		}
	}
	return best
}

// keepOne applies useOne now and then, because iwd switches on an adapter
// that is plugged in later and joins with it too. With roaming off it also
// keeps the network in use the only one that joins by itself, which covers
// machines set up before BasaltOS did that when joining.
func (w *Wifi) keepOne(ctx context.Context) {
	if w.dev {
		return
	}
	t := time.NewTicker(15 * time.Second)
	defer t.Stop()
	for {
		if w.adapter() {
			if objs, err := w.objects(); err == nil {
				dev := w.useOne(objs)
				if name := connectedTo(objs, dev); name != "" && !w.roaming() {
					w.pin(name)
				}
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// ---- Joining and forgetting ------------------------------------------------

func checkNetworkName(name string) error {
	if name == "" || len(name) > 32 || !utf8.ValidString(name) {
		return errors.New("Type the network's name, up to 32 characters.")
	}
	for _, r := range name {
		if unicode.IsControl(r) {
			return errors.New("A network name can't contain that character.")
		}
	}
	return nil
}

// checkPassword follows the Wi-Fi standard: 8 to 63 plain keyboard characters.
// That also keeps line breaks out of the file iwd reads.
func checkPassword(p string) error {
	if len(p) < 8 || len(p) > 63 {
		return errors.New("Wi-Fi passwords have 8 to 63 characters.")
	}
	for i := 0; i < len(p); i++ {
		if p[i] < 32 || p[i] > 126 {
			return errors.New("Wi-Fi passwords use only letters, digits, spaces and the symbols on a US keyboard.")
		}
	}
	return nil
}

// iwdFile is iwd's own rule for naming a network's file: a name of only
// letters, digits and " _-" is used as it is, anything else as "=" and hex.
func iwdFile(name, security string) string {
	for i := 0; i < len(name); i++ {
		c := name[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == ' ' || c == '_' || c == '-') {
			return "=" + hex.EncodeToString([]byte(name)) + "." + security
		}
	}
	return name + "." + security
}

// networkFile is what iwd reads. Its settings format drops spaces at either
// end of a value and treats backslashes as escapes, so those are escaped.
func networkFile(password string, hidden bool) []byte {
	var b strings.Builder
	if hidden {
		b.WriteString("[Settings]\nHidden=true\n\n")
	}
	if password != "" {
		p := strings.ReplaceAll(password, `\`, `\\`)
		if strings.HasPrefix(p, " ") {
			p = `\s` + p[1:]
		}
		if strings.HasSuffix(p, " ") {
			p = p[:len(p)-1] + `\s`
		}
		b.WriteString("[Security]\nPassphrase=" + p + "\n")
	}
	return []byte(b.String())
}

// join starts joining a network and returns once the request makes sense.
// How it went shows in status, since it can take half a minute.
func (w *Wifi) join(name, password string, hidden bool) error {
	if w.dev {
		return errors.New("Wi-Fi isn't available in dev mode.")
	}
	if err := checkNetworkName(name); err != nil {
		return err
	}
	st := w.status(false)
	if st.Problem != "" {
		return errors.New(st.Problem)
	}
	security := "psk"
	var target *WifiNetwork
	if hidden {
		if password == "" {
			security = "open"
		}
	} else {
		for i := range st.Networks {
			if st.Networks[i].Name == name {
				target = &st.Networks[i]
				break
			}
		}
		if target == nil {
			return errors.New(name + " is out of range. Check the name, or move the machine closer to the router.")
		}
		security = target.Security
		if target.Connected {
			return errors.New("This machine is already connected to " + name + ".")
		}
	}
	switch security {
	case "open":
		password = ""
	case "psk":
		if password != "" || target == nil || !target.Known {
			if err := checkPassword(password); err != nil {
				return err
			}
		}
	case "8021x":
		return errors.New(name + " needs a work or school login, which BasaltOS doesn't support yet.")
	default:
		return errors.New(name + " uses old WEP security, which BasaltOS doesn't support. Switch the router to WPA2 or WPA3.")
	}

	w.mu.Lock()
	if w.joining != "" {
		busy := w.joining
		w.mu.Unlock()
		return errors.New("Still joining " + busy + ". Wait for it to finish.")
	}
	w.joining, w.failed = name, ""
	w.mu.Unlock()
	go func() {
		err := w.connect(st.station, target, name, password, security, hidden)
		if err == nil && !w.roaming() {
			w.pin(name)
		}
		w.mu.Lock()
		w.joining = ""
		if err != nil {
			w.failed = err.Error()
		}
		w.mu.Unlock()
	}()
	return nil
}

// roaming is the person's choice; without one, the machine stays put.
func (w *Wifi) roaming() bool { return w.roam != nil && w.roam() }

func (w *Wifi) noteFailure(err error) {
	w.mu.Lock()
	w.failed = err.Error()
	w.mu.Unlock()
}

// connectedTo names the network a station is using, or "".
func connectedTo(objs objects, station string) string {
	sp := objs[station][iwd+".Station"]
	if sp.str("State") != "connected" {
		return ""
	}
	return objs[sp.str("ConnectedNetwork")][iwd+".Network"].str("Name")
}

// pin lets only the named network join by itself; "" lets every saved one.
// iwd keeps this in each network's file, so it lasts past restarts.
func (w *Wifi) pin(name string) {
	objs, err := w.objects()
	if err != nil {
		return
	}
	for _, p := range objs.with(iwd + ".KnownNetwork") {
		k := objs[p][iwd+".KnownNetwork"]
		want := name == "" || k.str("Name") == name
		if k.boolean("AutoConnect") != want {
			_, _ = w.call("set-property", iwd, p, iwd+".KnownNetwork", "AutoConnect", "b", strconv.FormatBool(want))
		}
	}
}

// roamingConf is the image's iwd settings (mkosi.extra/etc/iwd/main.conf)
// without the part that stops roaming scans.
const roamingConf = `# Written by BasaltOS because roaming is turned on in the System page.
[DriverQuirks]
PowerSaveDisable=*
`

// setRoam applies the person's choice: iwd restarts with or without roaming
// scans, and saved networks other than the current one stop or start
// joining by themselves. Wi-Fi drops for a few seconds while iwd restarts.
func (w *Wifi) setRoam(on bool) error {
	if w.dev {
		return errors.New("Wi-Fi isn't available in dev mode.")
	}
	var err error
	if on {
		err = writeFileAtomic(w.conf, []byte(roamingConf), 0o644)
	} else if err = os.Remove(w.conf); errors.Is(err, os.ErrNotExist) {
		err = nil
	}
	if err != nil {
		return err
	}
	if err := w.restart(); err != nil {
		return errors.New("Wi-Fi couldn't restart with the new setting. Restart the machine to use it.")
	}
	// Once iwd is back, reconnected to the network it knows.
	connected := ""
	for i := 0; i < 120 && connected == ""; i++ {
		time.Sleep(w.wait)
		connected = w.status(false).Connected
	}
	if on {
		w.pin("")
	} else if connected != "" {
		w.pin(connected)
	}
	return nil
}

func (w *Wifi) connect(station string, target *WifiNetwork, name, password, security string, hidden bool) error {
	// A known network picked again is joined with what iwd already has.
	if target != nil && target.Known && password == "" && security == "psk" {
		_, err := w.call("call", iwd, target.path, iwd+".Network", "Connect")
		return explainJoin(name, err)
	}
	file := filepath.Join(w.dir, iwdFile(name, security))
	old, oldErr := os.ReadFile(file)
	undo := func() {
		if oldErr == nil {
			_ = writeFileAtomic(file, old, 0o600)
		} else {
			os.Remove(file)
		}
	}
	if err := writeFileAtomic(file, networkFile(password, hidden), 0o600); err != nil {
		return errors.New("Couldn't save the network: " + err.Error())
	}
	limit := 5 * time.Second
	if hidden {
		limit = 30 * time.Second
	}
	// iwd notices the file by itself. Asking it to connect before then would
	// make it ask for the password, and nobody is there to answer.
	path, err := w.await(func(o objects) string {
		for _, p := range o.with(iwd + ".Network") {
			n := o[p][iwd+".Network"]
			if n.str("Name") == name && n.str("Type") == security && n.str("KnownNetwork") != "" {
				return p
			}
		}
		if hidden { // a hidden network only shows up once a scan has asked for it by name
			w.mu.Lock()
			due := time.Since(w.lastScan) > 5*time.Second
			if due {
				w.lastScan = time.Now()
			}
			w.mu.Unlock()
			if due {
				go func() { _, _ = w.call("call", iwd, station, iwd+".Station", "Scan") }()
			}
		}
		return ""
	}, limit)
	if err != nil {
		undo()
		if hidden {
			return errors.New("Couldn't find " + name + ". Check the name, and that the router is in range.")
		}
		return errors.New("Wi-Fi didn't pick up " + name + " in time. Try again.")
	}
	if _, err := w.call("call", iwd, path, iwd+".Network", "Connect"); err != nil {
		undo()
		return explainJoin(name, err)
	}
	return nil
}

// await looks at iwd's objects until find returns a path, or time runs out.
func (w *Wifi) await(find func(objects) string, limit time.Duration) (string, error) {
	end := time.Now().Add(limit)
	for {
		if o, err := w.objects(); err == nil {
			if p := find(o); p != "" {
				return p, nil
			}
		}
		if time.Now().After(end) {
			return "", errors.New("timed out")
		}
		time.Sleep(w.wait)
	}
}

func explainJoin(name string, err error) error {
	if err == nil {
		return nil
	}
	m := err.Error()
	switch {
	case strings.Contains(m, "Operation failed"), strings.Contains(m, "Invalid"):
		return errors.New("Couldn't join " + name + ". Check the password and try again.")
	case strings.Contains(m, "aborted"), strings.Contains(m, "Aborted"):
		return errors.New("Joining " + name + " was interrupted. Try again.")
	case strings.Contains(m, "imed out"), strings.Contains(m, "imeout"):
		return errors.New(name + " didn't answer. Move the machine closer to the router, or try again.")
	}
	return fmt.Errorf("Couldn't join %s: %s.", name, strings.TrimSuffix(m, "."))
}

// forget makes iwd drop a network, which also disconnects from it.
func (w *Wifi) forget(name, security string) error {
	if w.dev {
		return errors.New("Wi-Fi isn't available in dev mode.")
	}
	st := w.status(false)
	for _, s := range st.Saved {
		if s.Name == name && s.Security == security {
			if _, err := w.call("call", iwd, s.path, iwd+".KnownNetwork", "Forget"); err != nil {
				return errors.New("Couldn't forget " + name + ": " + err.Error())
			}
			return nil
		}
	}
	return errors.New(name + " isn't saved on this machine.")
}

// wifiRoutes are the web page's requests for Wi-Fi.
func (a *App) wifiRoutes(mux *http.ServeMux) {
	// The page only looks around when asked to (or when roaming, or not
	// connected): each scan takes the radio off the network for a moment.
	mux.HandleFunc("GET /api/wifi", a.protect(func(w http.ResponseWriter, r *http.Request) {
		reply(w, 200, a.wifi.status(r.URL.Query().Get("scan") == "1" || readSetting(a.store, func(s *Settings) bool { return s.WifiRoam })))
	}))
	mux.HandleFunc("PUT /api/wifi/roam", a.protect(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			On bool `json:"on"`
		}
		if !readBody(w, r, &req) {
			return
		}
		if a.cfg.Dev {
			replyErr(w, 409, errors.New("Wi-Fi isn't available in dev mode."))
			return
		}
		if err := a.store.update(func(s *Settings) { s.WifiRoam = req.On }); err != nil {
			replyErr(w, 500, err)
			return
		}
		// Wi-Fi drops while iwd restarts, which may be how this page is
		// reached, so the answer goes first.
		go func() {
			if err := a.wifi.setRoam(req.On); err != nil {
				a.wifi.noteFailure(err)
			}
		}()
		done(w, nil)
	}))
	mux.HandleFunc("POST /api/wifi/join", a.protect(a.wifiJoin))
	mux.HandleFunc("POST /api/wifi/forget", a.protect(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Name, Security string }
		if readBody(w, r, &req) {
			done(w, a.wifi.forget(req.Name, req.Security))
		}
	}))
}

func (a *App) wifiJoin(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name, Password string
		Hidden         bool
	}
	if readBody(w, r, &req) {
		done(w, a.wifi.join(req.Name, req.Password, req.Hidden))
	}
}
