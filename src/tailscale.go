package main

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Tailscale puts this machine on the person's own Tailscale network, so a
// server they rent elsewhere can reach the game servers, as with the HAProxy
// relays people already run. It is off until they paste an auth key. The
// programs come from Tailscale's own site, checked against the published
// checksum, the same way game servers are downloaded.

const tailscaleIndex = "https://pkgs.tailscale.com/stable/"

// TailscaleSettings is saved; the machine's identity lives in Tailscale's
// own state folder, so the auth key is never kept.
type TailscaleSettings struct {
	Enabled bool   `json:"enabled"`
	Name    string `json:"name"`
}

type TailscaleView struct {
	State   string   `json:"state"` // off, working, connected, offline, needs-login
	Working string   `json:"working,omitempty"`
	Error   string   `json:"error,omitempty"`
	Name    string   `json:"name,omitempty"`
	DNSName string   `json:"dnsName,omitempty"`
	IPs     []string `json:"ips,omitempty"`
	Tailnet string   `json:"tailnet,omitempty"`
	// Secure is the ts.net name with a certificate browsers trust, once there
	// is one; CertProblem says why there isn't.
	Secure      string `json:"secure,omitempty"`
	CertProblem string `json:"certProblem,omitempty"`
}

type Tailscale struct {
	cfg   Config
	store *Store
	// cli runs the tailscale command; tests replace it.
	cli func(ctx context.Context, args ...string) ([]byte, error)
	// fetch and daemon reach the outside world; tests replace them too.
	fetch  func(ctx context.Context, url string) (io.ReadCloser, error)
	daemon func() error
	// changed runs after joining or leaving, so the firewall opens or closes
	// Tailscale's port.
	changed func()

	mu      sync.Mutex
	working string
	failed  string
}

func newTailscale(cfg Config, st *Store) *Tailscale {
	t := &Tailscale{cfg: cfg, store: st, fetch: fetchURL}
	t.cli = func(ctx context.Context, args ...string) ([]byte, error) {
		return exec.CommandContext(ctx, filepath.Join(t.dir(), "bin", "tailscale"), append([]string{"--socket=" + t.socket()}, args...)...).CombinedOutput()
	}
	t.daemon = t.startDaemon
	return t
}

func (t *Tailscale) dir() string    { return filepath.Join(t.cfg.DataDir, "system", "tailscale") }
func (t *Tailscale) socket() string { return filepath.Join(t.cfg.RunDir, "tailscaled.sock") }

// resume starts Tailscale at boot if it was set up before. Its saved state
// signs it back in, without a key.
func (t *Tailscale) resume() {
	if s := t.store.view().Tailscale; t.cfg.Dev || s == nil || !s.Enabled {
		return
	}
	if err := t.daemon(); err != nil {
		log.Printf("tailscale: %v", err)
	}
}

var (
	authKey     = regexp.MustCompile(`^tskey-[A-Za-z0-9_-]{10,200}$`)
	machineName = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
)

// join installs Tailscale if needed and signs in with an auth key. It
// returns at once; the status shows how it goes.
func (t *Tailscale) join(key, name string) error {
	key = strings.TrimSpace(key)
	name = strings.ToLower(strings.TrimSpace(name))
	if t.cfg.Dev {
		return errors.New("Tailscale isn't available in dev mode.")
	}
	if !authKey.MatchString(key) {
		return errors.New("That doesn't look like a Tailscale auth key. It starts with tskey-. Make one in the Tailscale admin console under Settings, Keys.")
	}
	if !machineName.MatchString(name) {
		return errors.New("Use a name of letters, digits and dashes, such as mc.")
	}
	t.mu.Lock()
	if t.working != "" {
		t.mu.Unlock()
		return errors.New("Tailscale is still busy. Wait a moment.")
	}
	t.working, t.failed = "Downloading Tailscale", ""
	t.mu.Unlock()
	go func() {
		err := t.connect(key, name)
		t.mu.Lock()
		t.working = ""
		if err != nil {
			t.failed = err.Error()
		}
		t.mu.Unlock()
		// Only now does the status say connected, which the certificate needs.
		if err == nil && t.changed != nil {
			t.changed()
		}
	}()
	return nil
}

func (t *Tailscale) step(s string) {
	t.mu.Lock()
	t.working = s
	t.mu.Unlock()
}

func (t *Tailscale) connect(key, name string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	if err := t.install(ctx); err != nil {
		return fmt.Errorf("Tailscale could not be downloaded: %v", err)
	}
	t.step("Starting Tailscale")
	if err := t.daemon(); err != nil {
		return fmt.Errorf("Tailscale could not be started: %v", err)
	}
	t.step("Signing in to your Tailscale network")
	// The key goes in a file, so it never shows in the list of running programs.
	kf, err := os.CreateTemp(t.cfg.RunDir, "tskey-")
	if err != nil {
		return err
	}
	defer os.Remove(kf.Name())
	_, err = kf.WriteString(key)
	if cerr := kf.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	// netfilter-mode=off: BasaltOS's own firewall decides what is open, and
	// already lets players reach the game ports from any network.
	out, err := t.cli(ctx, "up", "--auth-key=file:"+kf.Name(), "--hostname="+name, "--netfilter-mode=off",
		"--accept-dns=false", "--accept-routes=false", "--reset", "--timeout=90s")
	if err != nil {
		return explainTailscale(out, err)
	}
	return t.store.update(func(s *Settings) { s.Tailscale = &TailscaleSettings{Enabled: true, Name: name} })
}

// explainTailscale turns the command's complaint into something to act on.
func explainTailscale(out []byte, err error) error {
	msg := strings.TrimSpace(string(out))
	low := strings.ToLower(msg)
	switch {
	case strings.Contains(low, "invalid key") || strings.Contains(low, "authkey") && strings.Contains(low, "not valid") || strings.Contains(low, "expired"):
		return errors.New("Tailscale didn't accept the key. It may be used up or expired: make a new one and try again.")
	case strings.Contains(low, "timeout") || strings.Contains(low, "deadline"):
		return errors.New("Tailscale couldn't sign in within 90 seconds. Check this machine's internet connection, then try again.")
	}
	if msg == "" {
		msg = err.Error()
	}
	if len(msg) > 300 {
		msg = msg[:300] + "..."
	}
	return errors.New("Tailscale couldn't sign in: " + msg)
}

// leave signs out, so the machine leaves the network, and stops Tailscale.
func (t *Tailscale) leave() error {
	if s := t.store.view().Tailscale; s == nil || !s.Enabled {
		return errors.New("Tailscale isn't set up.")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if out, err := t.cli(ctx, "logout"); err != nil {
		log.Printf("tailscale logout: %v: %s", err, out)
	}
	_ = exec.Command("systemctl", "stop", "basalt-tailscale.service").Run()
	t.mu.Lock()
	t.failed = ""
	t.mu.Unlock()
	if err := t.store.update(func(s *Settings) { s.Tailscale.Enabled = false }); err != nil {
		return err
	}
	if t.changed != nil {
		t.changed()
	}
	return nil
}

func (t *Tailscale) status() TailscaleView {
	t.mu.Lock()
	v := TailscaleView{State: "off", Working: t.working, Error: t.failed}
	t.mu.Unlock()
	s := t.store.view().Tailscale
	if v.Working != "" {
		v.State = "working"
		return v
	}
	if s == nil || !s.Enabled {
		return v
	}
	v.Name = s.Name
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := t.cli(ctx, "status", "--json")
	var st struct {
		BackendState string
		Self         *struct {
			HostName     string
			DNSName      string
			TailscaleIPs []string
			Online       bool
		}
		CurrentTailnet *struct{ Name string }
	}
	if json.Unmarshal(out, &st) != nil {
		v.State = "offline"
		if v.Error == "" && err != nil {
			v.Error = "Tailscale isn't running. Restarting the machine may help."
		}
		return v
	}
	switch st.BackendState {
	case "Running":
		v.State = "connected"
	case "NeedsLogin", "NeedsMachineAuth":
		v.State = "needs-login"
		if v.Error == "" {
			v.Error = "Tailscale signed this machine out, for example because its key expired. Join again with a new auth key."
		}
	default:
		v.State = "offline"
	}
	if st.Self != nil {
		v.IPs = st.Self.TailscaleIPs
		v.DNSName = strings.TrimSuffix(st.Self.DNSName, ".")
		if st.Self.HostName != "" {
			v.Name = st.Self.HostName
		}
	}
	if st.CurrentTailnet != nil {
		v.Tailnet = st.CurrentTailnet.Name
	}
	return v
}

// ---- Installing and running -------------------------------------------------

// install downloads the newest stable Tailscale, unless it is already here.
func (t *Tailscale) install(ctx context.Context) error {
	bin := filepath.Join(t.dir(), "bin")
	if fileExists(filepath.Join(bin, "tailscaled")) && fileExists(filepath.Join(bin, "tailscale")) {
		return nil
	}
	var index struct {
		Tarballs map[string]string
	}
	r, err := t.fetch(ctx, tailscaleIndex+"?mode=json")
	if err != nil {
		return err
	}
	err = json.NewDecoder(io.LimitReader(r, 1<<20)).Decode(&index)
	r.Close()
	// Tailscale names architectures as Go does.
	name := index.Tarballs[runtime.GOARCH]
	if err != nil || !regexp.MustCompile(`^tailscale_[0-9.]+_`+runtime.GOARCH+`\.tgz$`).MatchString(name) {
		return errors.New("the list of downloads didn't make sense")
	}
	r, err = t.fetch(ctx, tailscaleIndex+name+".sha256")
	if err != nil {
		return err
	}
	b, _ := io.ReadAll(io.LimitReader(r, 200))
	r.Close()
	want := strings.TrimSpace(strings.Fields(string(b) + " x")[0])
	if len(want) != 64 {
		return errors.New("no checksum was published")
	}
	r, err = t.fetch(ctx, tailscaleIndex+name)
	if err != nil {
		return err
	}
	defer r.Close()
	return unpackTailscale(r, want, bin)
}

// unpackTailscale checks the archive against its checksum, then keeps only
// the two programs from it.
func unpackTailscale(r io.Reader, want, bin string) error {
	if err := os.MkdirAll(filepath.Dir(bin), 0o700); err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(filepath.Dir(bin), ".new-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	archive := filepath.Join(tmp, "tailscale.tgz")
	f, err := os.Create(archive)
	if err != nil {
		return err
	}
	h := sha256.New()
	_, err = io.Copy(io.MultiWriter(f, h), io.LimitReader(r, 300<<20))
	f.Close()
	if err != nil {
		return err
	}
	if hex.EncodeToString(h.Sum(nil)) != strings.ToLower(want) {
		return errors.New("the download didn't match its published checksum")
	}
	f, err = os.Open(archive)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	tr := tar.NewReader(gz)
	found := 0
	for {
		hd, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		name := filepath.Base(hd.Name)
		if hd.Typeflag != tar.TypeReg || (name != "tailscale" && name != "tailscaled") {
			continue
		}
		out, err := os.OpenFile(filepath.Join(tmp, name), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o755)
		if err != nil {
			return err
		}
		_, err = io.Copy(out, io.LimitReader(tr, 200<<20))
		if cerr := out.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return err
		}
		found++
	}
	if found != 2 {
		return errors.New("the download didn't contain Tailscale")
	}
	_ = os.Remove(archive)
	_ = os.RemoveAll(bin)
	return os.Rename(tmp, bin)
}

// startDaemon runs tailscaled as its own service, restarted if it stops, so
// it keeps the machine on the network even while BasaltOS restarts. It must
// run as root to manage its network device, so it gets only the rights that
// needs: network administration, its own state folder, and the run folder for
// its socket.
func (t *Tailscale) startDaemon() error {
	if exec.Command("systemctl", "is-active", "--quiet", "basalt-tailscale.service").Run() == nil {
		return nil
	}
	state := filepath.Join(t.dir(), "state")
	if err := os.MkdirAll(state, 0o700); err != nil {
		return err
	}
	_ = exec.Command("systemctl", "reset-failed", "basalt-tailscale.service").Run()
	args := []string{"--unit=basalt-tailscale", "--description=Tailscale"}
	for _, p := range tailscaledSandbox(t.cfg, state) {
		args = append(args, "--property="+p)
	}
	args = append(args, filepath.Join(t.dir(), "bin", "tailscaled"), "--statedir="+state, "--socket="+t.socket(),
		"--tun=tailscale0", "--port="+strconv.Itoa(tailscalePort))
	out, err := exec.Command("systemd-run", args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%v: %s", err, strings.TrimSpace(string(out)))
	}
	for i := 0; i < 50; i++ { // it takes a moment to open its socket
		if fileExists(t.socket()) {
			return nil
		}
		time.Sleep(200 * time.Millisecond)
	}
	return errors.New("it didn't start")
}

// tailscaledSandbox keeps tailscaled away from the worlds: it may write only
// its state and its socket.
func tailscaledSandbox(cfg Config, state string) []string {
	return []string{
		"Restart=always", "RestartSec=5",
		"CapabilityBoundingSet=CAP_NET_ADMIN CAP_NET_RAW", "AmbientCapabilities=",
		"ProtectSystem=strict", "ReadWritePaths=" + state + " " + cfg.RunDir,
		"ProtectHome=yes", "PrivateTmp=yes", "NoNewPrivileges=yes",
		"ProtectKernelModules=yes", "ProtectKernelLogs=yes", "ProtectControlGroups=yes",
		"ProtectClock=yes", "ProtectHostname=yes", "RestrictSUIDSGID=yes",
		"LockPersonality=yes", "RestrictRealtime=yes", "RestrictNamespaces=yes",
		"InaccessiblePaths=-" + filepath.Join(cfg.DataDir, "servers"),
	}
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func fetchURL(ctx context.Context, u string) (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", userAgent)
	res, err := (&http.Client{Timeout: 10 * time.Minute}).Do(req)
	if err != nil {
		return nil, err
	}
	if res.StatusCode != 200 {
		res.Body.Close()
		return nil, fmt.Errorf("%s answered %s", req.URL.Host, res.Status)
	}
	return res.Body, nil
}

// tailscaleRoutes are the web page's requests for Tailscale.
func (a *App) tailscaleRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/tailscale", a.protect(func(w http.ResponseWriter, r *http.Request) {
		v := a.ts.status()
		if a.certs != nil && v.State == "connected" {
			v.Secure, v.CertProblem = a.certs.secureName()
		}
		reply(w, 200, v)
	}))
	mux.HandleFunc("POST /api/tailscale/join", a.protect(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Key, Name string }
		if readBody(w, r, &req) {
			done(w, a.ts.join(req.Key, req.Name))
		}
	}))
	mux.HandleFunc("POST /api/tailscale/leave", a.protect(func(w http.ResponseWriter, r *http.Request) {
		done(w, a.ts.leave())
	}))
}
