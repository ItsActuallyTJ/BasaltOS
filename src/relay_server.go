package main

import (
	"bufio"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base32"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// basalt relay runs BasaltOS Relay on a rented server. It is the same
// program as the appliance, started differently, so both ends of the tunnel
// are built and tested together.

type RelayConfig struct {
	Players   string        // where players connect, normally :25565
	Boxes     string        // where boxes connect, over TLS
	State     string        // accounts and usage, as JSON
	Suffix    string        // players type <name>.<Suffix>
	CertFile  string        // TLS certificate for the boxes' side, such as Let's Encrypt's
	KeyFile   string        //
	MaxPlay   int           // players at once per server
	MonthMB   int64         // traffic per server per month
	NewPerDay int           // new servers per address per day
	Expire    time.Duration // accounts not seen for this long are removed
}

type relayAccount struct {
	Name      string    `json:"name"`
	TokenHash string    `json:"tokenHash"`
	Created   time.Time `json:"created"`
	LastSeen  time.Time `json:"lastSeen"`
	Month     string    `json:"month"` // the month UsedBytes counts, as 2006-01
	UsedBytes int64     `json:"usedBytes"`
}

type boxSession struct {
	name    string
	rc      *relayConn
	wmu     sync.Mutex // one message at a time on the control connection
	players int
}

func (b *boxSession) send(m relayMsg) error {
	b.wmu.Lock()
	defer b.wmu.Unlock()
	return b.rc.send(m)
}

type pendingConn struct {
	name string
	ch   chan net.Conn
}

type relayServer struct {
	cfg RelayConfig
	now func() time.Time

	mu       sync.Mutex
	accounts map[string]*relayAccount // by name
	online   map[string]*boxSession   // by name
	pending  map[string]pendingConn   // by id
	newByIP  map[string][]time.Time
	banned   map[string]bool
	dirty    bool
}

func newRelayServer(cfg RelayConfig) (*relayServer, error) {
	s := &relayServer{cfg: cfg, now: time.Now, accounts: map[string]*relayAccount{}, online: map[string]*boxSession{},
		pending: map[string]pendingConn{}, newByIP: map[string][]time.Time{}, banned: map[string]bool{}}
	if b, err := os.ReadFile(cfg.State); err == nil {
		var list []*relayAccount
		if err := json.Unmarshal(b, &list); err != nil {
			return nil, fmt.Errorf("reading %s: %w", cfg.State, err)
		}
		for _, a := range list {
			s.accounts[a.Name] = a
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	s.tidy()
	return s, nil
}

func runRelay(args []string) error {
	fs := flag.NewFlagSet("relay", flag.ExitOnError)
	cfg := RelayConfig{}
	fs.StringVar(&cfg.Players, "players", ":25565", "address players connect to")
	fs.StringVar(&cfg.Boxes, "boxes", ":7443", "address BasaltOS machines connect to")
	fs.StringVar(&cfg.State, "state", "/var/lib/basalt-relay/accounts.json", "where accounts and usage are kept")
	fs.StringVar(&cfg.Suffix, "suffix", "play.basaltos.app", "players join at <name>.<suffix>")
	fs.StringVar(&cfg.CertFile, "cert", "/etc/letsencrypt/live/relay.basaltos.app/fullchain.pem", "TLS certificate")
	fs.StringVar(&cfg.KeyFile, "key", "/etc/letsencrypt/live/relay.basaltos.app/privkey.pem", "TLS key")
	fs.IntVar(&cfg.MaxPlay, "max-players", 10, "players at once per server")
	monthGB := fs.Int64("month-gb", 50, "traffic per server per month, in GB")
	fs.IntVar(&cfg.NewPerDay, "new-per-day", 3, "new servers per address per day")
	expireDays := fs.Int("expire-days", 60, "remove servers not seen for this many days")
	_ = fs.Parse(args)
	cfg.MonthMB = *monthGB * 1000
	cfg.Expire = time.Duration(*expireDays) * 24 * time.Hour

	s, err := newRelayServer(cfg)
	if err != nil {
		return err
	}
	certs := &reloadingCert{cert: cfg.CertFile, key: cfg.KeyFile}
	if _, err := certs.get(nil); err != nil {
		return fmt.Errorf("TLS certificate: %w", err)
	}
	boxes, err := tls.Listen("tcp", cfg.Boxes, &tls.Config{GetCertificate: certs.get, MinVersion: tls.VersionTLS13})
	if err != nil {
		return err
	}
	players, err := net.Listen("tcp", cfg.Players)
	if err != nil {
		return err
	}
	log.Printf("BasaltOS Relay %s: players on %s, machines on %s, addresses *.%s", version, cfg.Players, cfg.Boxes, cfg.Suffix)
	go s.housekeeping()
	go s.serveBoxes(boxes)
	return s.servePlayers(players)
}

// reloadingCert picks up a renewed certificate without a restart.
type reloadingCert struct {
	cert, key string
	mu        sync.Mutex
	c         *tls.Certificate
	checked   time.Time
	mod       time.Time
}

func (r *reloadingCert) get(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.c != nil && time.Since(r.checked) < time.Minute {
		return r.c, nil
	}
	r.checked = time.Now()
	fi, err := os.Stat(r.cert)
	if err == nil && r.c != nil && fi.ModTime().Equal(r.mod) {
		return r.c, nil
	}
	c, err := tls.LoadX509KeyPair(r.cert, r.key)
	if err != nil {
		if r.c != nil {
			return r.c, nil // keep serving the old one
		}
		return nil, err
	}
	r.c = &c
	if fi != nil {
		r.mod = fi.ModTime()
	}
	return r.c, nil
}

// ---- Accounts ----------------------------------------------------------

func tokenHash(t string) string {
	h := sha256.Sum256([]byte(t))
	return hex.EncodeToString(h[:])
}

var slugPart = regexp.MustCompile(`[^a-z0-9]+`)

// relayName starts with what the person called their server, so it is easy
// to tell friends, and ends with a few random letters, so nobody can guess
// or claim someone else's.
func relayName(want string) string {
	slug := strings.Trim(slugPart.ReplaceAllString(strings.ToLower(want), "-"), "-")
	if len(slug) > 20 {
		slug = strings.Trim(slug[:20], "-")
	}
	if slug == "" {
		slug = "server"
	}
	b := make([]byte, 3)
	rand.Read(b)
	return slug + "-" + strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(b))[:4]
}

func randomToken() string {
	b := make([]byte, 32)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func (s *relayServer) month() string { return s.now().UTC().Format("2006-01") }

// tidy removes accounts that haven't been seen for a long time.
func (s *relayServer) tidy() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for name, a := range s.accounts {
		if s.online[name] == nil && s.now().Sub(a.LastSeen) > s.cfg.Expire {
			delete(s.accounts, name)
			s.dirty = true
		}
	}
	for ip, l := range s.newByIP {
		var keep []time.Time
		for _, t := range l {
			if s.now().Sub(t) < 24*time.Hour {
				keep = append(keep, t)
			}
		}
		if keep == nil {
			delete(s.newByIP, ip)
		} else {
			s.newByIP[ip] = keep
		}
	}
}

func (s *relayServer) save() error {
	s.mu.Lock()
	if !s.dirty {
		s.mu.Unlock()
		return nil
	}
	list := make([]relayAccount, 0, len(s.accounts))
	for _, a := range s.accounts {
		list = append(list, *a)
	}
	s.dirty = false
	s.mu.Unlock()
	b, _ := json.MarshalIndent(list, "", " ")
	return writeFileAtomic(s.cfg.State, b, 0o600)
}

// loadBans reads banned.txt next to the state file: one name per line.
func (s *relayServer) loadBans() {
	b, err := os.ReadFile(filepath.Join(filepath.Dir(s.cfg.State), "banned.txt"))
	bans := map[string]bool{}
	if err == nil {
		for _, l := range strings.Split(string(b), "\n") {
			if l = strings.TrimSpace(l); l != "" && !strings.HasPrefix(l, "#") {
				bans[l] = true
			}
		}
	}
	s.mu.Lock()
	s.banned = bans
	for name, b := range s.online {
		if bans[name] {
			b.rc.c.Close()
		}
	}
	s.mu.Unlock()
}

func (s *relayServer) housekeeping() {
	s.loadBans()
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for range t.C {
		s.loadBans()
		s.tidy()
		if err := s.save(); err != nil {
			log.Printf("saving accounts: %v", err)
		}
	}
}

// ---- Machines ----------------------------------------------------------

func (s *relayServer) serveBoxes(ln net.Listener) {
	for {
		c, err := ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			continue
		}
		go s.handleBox(c)
	}
}

func remoteHost(c net.Conn) string {
	h, _, err := net.SplitHostPort(c.RemoteAddr().String())
	if err != nil {
		return c.RemoteAddr().String()
	}
	return h
}

func (s *relayServer) handleBox(c net.Conn) {
	rc := newRelayConn(c)
	m, err := rc.recv(15 * time.Second)
	if err != nil {
		c.Close()
		return
	}
	switch m.Op {
	case "data":
		s.mu.Lock()
		p, ok := s.pending[m.ID]
		a := s.accounts[p.name]
		if ok && a != nil && a.TokenHash == tokenHash(m.Token) {
			delete(s.pending, m.ID)
		} else {
			ok = false
		}
		s.mu.Unlock()
		if !ok {
			c.Close()
			return
		}
		_ = c.SetDeadline(time.Time{})
		p.ch <- &bufferedConn{Conn: c, r: rc.r}
	case "hello":
		s.handleHello(c, rc, m)
	default:
		c.Close()
	}
}

func (s *relayServer) handleHello(c net.Conn, rc *relayConn, m relayMsg) {
	defer c.Close()
	fail := func(msg string) { _ = rc.send(relayMsg{Op: "error", Message: msg}) }
	if m.Version != relayProtocol {
		fail("This version of BasaltOS doesn't match the relay. Update BasaltOS.")
		return
	}
	now := s.now()
	s.mu.Lock()
	var a *relayAccount
	newToken := ""
	if m.Token != "" {
		h := tokenHash(m.Token)
		for _, x := range s.accounts {
			if x.TokenHash == h {
				a = x
				break
			}
		}
		if a == nil {
			s.mu.Unlock()
			fail("unknown token")
			return
		}
	} else {
		ip := remoteHost(c)
		if len(s.newByIP[ip]) >= s.cfg.NewPerDay {
			s.mu.Unlock()
			fail(fmt.Sprintf("This network has added %d servers to the relay today, the most allowed. Try again tomorrow.", s.cfg.NewPerDay))
			return
		}
		s.newByIP[ip] = append(s.newByIP[ip], now)
		name := relayName(m.Want)
		for s.accounts[name] != nil {
			name = relayName(m.Want)
		}
		newToken = randomToken()
		a = &relayAccount{Name: name, TokenHash: tokenHash(newToken), Created: now}
		s.accounts[name] = a
		log.Printf("new server %s", name)
	}
	if s.banned[a.Name] {
		s.mu.Unlock()
		fail("This server's relay address was switched off for misuse.")
		return
	}
	if old := s.online[a.Name]; old != nil {
		old.rc.c.Close() // the newest connection from a machine wins
	}
	b := &boxSession{name: a.Name, rc: rc}
	s.online[a.Name] = b
	a.LastSeen = now
	if a.Month != s.month() {
		a.Month, a.UsedBytes = s.month(), 0
	}
	used := a.UsedBytes
	s.dirty = true
	s.mu.Unlock()

	defer func() {
		s.mu.Lock()
		if s.online[a.Name] == b {
			delete(s.online, a.Name)
		}
		s.mu.Unlock()
	}()
	if err := b.send(relayMsg{Op: "ready", Name: a.Name, Host: a.Name + "." + s.cfg.Suffix, Token: newToken,
		Players: s.cfg.MaxPlay, MonthMB: s.cfg.MonthMB, UsedMB: used / 1e6}); err != nil {
		return
	}
	// The relay pings every 30 seconds; a machine that stops answering is gone.
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		t := time.NewTicker(30 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				if b.send(relayMsg{Op: "ping"}) != nil {
					return
				}
			}
		}
	}()
	for {
		m, err := rc.recv(90 * time.Second)
		if err != nil {
			return
		}
		if m.Op == "pong" {
			s.mu.Lock()
			a.LastSeen = s.now()
			s.mu.Unlock()
		}
	}
}

// bufferedConn reads what its reader already holds before the connection.
type bufferedConn struct {
	net.Conn
	r *bufio.Reader
}

func (b *bufferedConn) Read(p []byte) (int, error) { return b.r.Read(p) }

// ---- Players -----------------------------------------------------------

func (s *relayServer) servePlayers(ln net.Listener) error {
	for {
		c, err := ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return nil
			}
			continue
		}
		go s.handlePlayer(c)
	}
}

func (s *relayServer) handlePlayer(c net.Conn) {
	defer c.Close()
	_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
	r := bufio.NewReader(c)
	h, err := readHandshake(r)
	if err != nil {
		return // not Minecraft: say nothing
	}
	name, ok := strings.CutSuffix(h.Host, "."+s.cfg.Suffix)
	if !ok || name == "" || strings.Contains(name, ".") {
		answerUnreachable(c, r, h, "Join with your server's address, which ends in ."+s.cfg.Suffix)
		return
	}
	joining := h.Next != 1
	s.mu.Lock()
	a, b := s.accounts[name], s.online[name]
	why := ""
	switch {
	case a == nil:
		why = "There's no BasaltOS server at this address. Check it for typos."
	case b == nil:
		why = "This server is offline right now."
	case a.Month == s.month() && a.UsedBytes/1e6 >= s.cfg.MonthMB:
		why = fmt.Sprintf("This server has used its free relay allowance (%d GB) for this month. It works again next month.", s.cfg.MonthMB/1000)
	case joining && b.players >= s.cfg.MaxPlay:
		why = fmt.Sprintf("This server is full: the free relay allows %d players at once.", s.cfg.MaxPlay)
	}
	if why != "" {
		s.mu.Unlock()
		answerUnreachable(c, r, h, why)
		return
	}
	id := randomToken()[:24]
	ch := make(chan net.Conn, 1)
	s.pending[id] = pendingConn{name: name, ch: ch}
	if joining {
		b.players++
	}
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.pending, id)
		if joining {
			b.players--
		}
		s.mu.Unlock()
	}()

	if b.send(relayMsg{Op: "open", ID: id}) != nil {
		answerUnreachable(c, r, h, "This server is offline right now.")
		return
	}
	var box net.Conn
	select {
	case box = <-ch:
	case <-time.After(10 * time.Second):
		answerUnreachable(c, r, h, "The server didn't answer in time. Try again in a moment.")
		return
	}
	defer box.Close()
	_ = c.SetReadDeadline(time.Time{})
	if _, err := box.Write(h.raw); err != nil {
		return
	}
	count := func(n int64) {
		s.mu.Lock()
		if a.Month != s.month() {
			a.Month, a.UsedBytes = s.month(), 0
		}
		a.UsedBytes += n
		s.dirty = true
		s.mu.Unlock()
	}
	splice(&bufferedConn{Conn: c, r: r}, box, count)
}
