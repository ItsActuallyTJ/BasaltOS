package main

import (
	"bufio"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// basalt relay runs BasaltOS Relay on a rented server. It is the same
// program as the appliance, started differently, so both ends of the tunnel
// are built and tested together.

// What one relay takes on at once. They are far above what players need, and
// keep one network, or one server, from using up the relay for everyone.
const (
	maxPlayerConns   = 20_000 // each is two connections, and the service may have 65,536 open
	maxConnsPerNet   = 100    // player connections from one network
	maxChecksPerNet  = 20     // server list checks from one network
	maxChecksPerName = 50     // server list checks of one server
)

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
	Expire    time.Duration // addresses of servers offline this long are freed
	// BedrockPorts is the range of UDP ports handed to servers with Bedrock
	// players, one each; {0, 0} gives none.
	BedrockPorts [2]int
	ListenUDP    func(port int) (net.PacketConn, error) // tests replace it
}

type relayAccount struct {
	Name      string    `json:"name"`
	TokenHash string    `json:"tokenHash"`
	Created   time.Time `json:"created"`
	LastSeen  time.Time `json:"lastSeen"`
	Month     string    `json:"month"` // the month UsedBytes counts, as 2006-01
	UsedBytes int64     `json:"usedBytes"`
	UDPPort   int       `json:"udpPort,omitempty"` // for Bedrock players, once asked for
	// ReleaseAt is when tidy frees the address of a server its box deleted
	// (#165): a couple of minutes after, so its players' connections end.
	ReleaseAt time.Time `json:"releaseAt,omitzero"`
}

// releaseAfter is how long a deleted server's address stays taken.
const releaseAfter = 2 * time.Minute

type boxSession struct {
	name    string
	rc      *relayConn
	wmu     sync.Mutex // one message at a time on the control connection
	players int        // Java and Bedrock together
	// Bedrock players: the server's port, and its list entry as the game last
	// gave it (guarded by udp.mu).
	udp          *udpListener
	bedrockEntry string
	bedrockGUID  uint64
}

func (b *boxSession) send(m relayMsg) error {
	b.wmu.Lock()
	defer b.wmu.Unlock()
	return b.rc.send(m)
}

type pendingConn struct {
	acct   *relayAccount // not the name, which can change while a player waits
	ch     chan net.Conn
	refuse chan string // the box turned the player away, saying why
}

type relayServer struct {
	cfg RelayConfig
	now func() time.Time

	mu       sync.Mutex
	accounts map[string]*relayAccount // by name
	online   map[string]*boxSession   // by name
	pending  map[string]pendingConn   // by id
	newByIP  map[string][]time.Time
	renames  map[string][]time.Time // address changes per network, to stop name grabbing
	banned   map[string]bool
	dirty    bool
	// Players' connections open now, in all and by network, and how many of
	// them only check the server list, by network and by account.
	conns       int
	connsByNet  map[string]int
	checksByNet map[string]int
	checks      map[*relayAccount]int

	checkTime time.Duration // how long a server list check may take
	joinWait  time.Duration // how long a box has to answer for a player
}

func newRelayServer(cfg RelayConfig) (*relayServer, error) {
	s := &relayServer{cfg: cfg, now: time.Now, accounts: map[string]*relayAccount{}, online: map[string]*boxSession{},
		pending: map[string]pendingConn{}, newByIP: map[string][]time.Time{}, renames: map[string][]time.Time{}, banned: map[string]bool{},
		connsByNet: map[string]int{}, checksByNet: map[string]int{}, checks: map[*relayAccount]int{},
		checkTime: 15 * time.Second, joinWait: 10 * time.Second}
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
	expireHours := fs.Int("expire-hours", 24, "free the address of a server offline for this many hours")
	bedrock := fs.String("bedrock-ports", "19132-19231", "UDP ports for Bedrock players, one per server, or none")
	_ = fs.Parse(args)
	if *bedrock != "none" {
		lo, hi, ok := strings.Cut(*bedrock, "-")
		a, err1 := strconv.Atoi(lo)
		b, err2 := strconv.Atoi(hi)
		if !ok || err1 != nil || err2 != nil || a < 1024 || b < a || b > 65535 {
			return fmt.Errorf("-bedrock-ports: want a range such as 19132-19231, or none")
		}
		cfg.BedrockPorts = [2]int{a, b}
	}
	cfg.MonthMB = *monthGB * 1000
	cfg.Expire = time.Duration(*expireHours) * time.Hour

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
	log.Printf("BasaltOS Relay %s: players on %s, machines on %s, addresses *.%s, Bedrock on UDP %d-%d", version, cfg.Players, cfg.Boxes, cfg.Suffix, cfg.BedrockPorts[0], cfg.BedrockPorts[1])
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

func pick(l []string) string {
	n, _ := rand.Int(rand.Reader, big.NewInt(int64(len(l))))
	return l[n.Int64()]
}

// randomName gives a short address nobody holds, such as mossy-otter. The
// address is only what friends type; the token is what proves a server owns
// it, so a guessable name gives nobody else control of it. Call with s.mu held.
func (s *relayServer) randomName() string {
	for i := 0; ; i++ {
		n := pick(relayAdjectives) + "-" + pick(relayNouns)
		if i >= 20 { // nearly every pair is taken: add a number
			d, _ := rand.Int(rand.Reader, big.NewInt(900))
			n += "-" + strconv.Itoa(int(d.Int64())+100)
		}
		if s.accounts[n] == nil && !s.banned[n] && !relayReserved[n] {
			return n
		}
	}
}

// claim gives account a the address want, if nobody else holds it. It
// returns why not otherwise. ip is the network asking. Call with s.mu held.
func (s *relayServer) claim(a *relayAccount, want, ip string) string {
	if want == a.Name {
		return ""
	}
	if err := checkRelayName(want); err != nil {
		return err.Error()
	}
	if s.banned[want] {
		return "That address can't be used. Choose another."
	}
	if s.accounts[want] != nil {
		return "Another server is using " + want + "." + s.cfg.Suffix + ". Choose another."
	}
	if !s.countRename(ip) {
		return "Too many address changes from this network today. Try again tomorrow."
	}
	s.rename(a, want)
	return ""
}

// rename moves an account to a new address. Players already in the game stay
// connected. Call with s.mu held.
func (s *relayServer) rename(a *relayAccount, name string) {
	old := a.Name
	delete(s.accounts, old)
	a.Name = name
	s.accounts[name] = a
	if b := s.online[old]; b != nil {
		delete(s.online, old)
		b.name = name
		s.online[name] = b
	}
	s.dirty = true
	log.Printf("%s is now %s", old, name)
}

// countRename allows each network a few address changes a day, so nobody can
// cycle through names to grab or squat them. Call with s.mu held.
func (s *relayServer) countRename(ip string) bool {
	if len(s.renames[ip]) >= 10 {
		return false
	}
	s.renames[ip] = append(s.renames[ip], s.now())
	return true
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
		released := !a.ReleaseAt.IsZero() && !s.now().Before(a.ReleaseAt)
		if s.online[name] == nil && (released || s.now().Sub(a.LastSeen) > s.cfg.Expire) {
			delete(s.accounts, name)
			s.dirty = true
		}
	}
	for _, m := range []map[string][]time.Time{s.newByIP, s.renames} {
		for ip, l := range m {
			var keep []time.Time
			for _, t := range l {
				if s.now().Sub(t) < 24*time.Hour {
					keep = append(keep, t)
				}
			}
			if keep == nil {
				delete(m, ip)
			} else {
				m[ip] = keep
			}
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
	acceptAll(ln, func(c net.Conn) { go s.handleBox(c) })
}

// acceptAll hands over connections until the listener closes. An error such
// as too many open files lasts a while, so it waits longer after each one
// instead of trying again at once.
func acceptAll(ln net.Listener, handle func(net.Conn)) {
	var wait time.Duration
	for {
		c, err := ln.Accept()
		if errors.Is(err, net.ErrClosed) {
			return
		}
		if err != nil {
			wait = nextWait(wait)
			log.Printf("accepting connections: %v; trying again in %v", err, wait)
			time.Sleep(wait)
			continue
		}
		wait = 0
		handle(c)
	}
}

func nextWait(d time.Duration) time.Duration { return min(max(2*d, 5*time.Millisecond), time.Second) }

func (s *relayServer) handleBox(c net.Conn) {
	rc := newRelayConn(c)
	m, err := rc.recv(15 * time.Second)
	if err != nil {
		c.Close()
		return
	}
	switch m.Op {
	case "data":
		_ = c.SetDeadline(time.Time{})
		s.mu.Lock()
		p, ok := s.pending[m.ID]
		if ok && p.acct.TokenHash == tokenHash(m.Token) {
			delete(s.pending, m.ID)
			// Handed over under the lock, so a player who gives up either
			// finds it in stopWaiting or was gone before. It never blocks:
			// there is room for one, and only one can come.
			p.ch <- &bufferedConn{Conn: c, r: rc.r}
		} else {
			ok = false
		}
		s.mu.Unlock()
		if !ok {
			c.Close()
		}
	case "hello":
		s.handleHello(c, rc, m)
	case "release":
		s.handleRelease(c, rc, m)
	default:
		c.Close()
	}
}

// handleRelease marks the address of a server its box has deleted to be
// freed shortly, so it can be used again without waiting for it to expire.
// Only the token's own account, and it counts as an address change, so it
// can't be used to churn names. A relay from before answers nothing, and the
// box's name then expires as it always has.
func (s *relayServer) handleRelease(c net.Conn, rc *relayConn, m relayMsg) {
	defer c.Close()
	ip := networkOf(c.RemoteAddr().String())
	s.mu.Lock()
	var a *relayAccount
	if m.Token != "" {
		h := tokenHash(m.Token)
		for _, x := range s.accounts {
			if x.TokenHash == h {
				a = x
				break
			}
		}
	}
	msg := ""
	switch {
	case a == nil:
		msg = "unknown token"
	case !a.ReleaseAt.IsZero():
		// Asked again after an answer was lost: nothing more to count.
	case !s.countRename(ip):
		msg = "Too many address changes from this network today. Try again tomorrow."
	default:
		a.ReleaseAt = s.now().Add(releaseAfter)
		s.dirty = true
		log.Printf("%s was deleted; its address is freed in %s", a.Name, releaseAfter)
	}
	s.mu.Unlock()
	if msg != "" {
		_ = rc.send(relayMsg{Op: "error", Message: msg})
		return
	}
	_ = rc.send(relayMsg{Op: "released"})
}

func (s *relayServer) handleHello(c net.Conn, rc *relayConn, m relayMsg) {
	defer c.Close()
	fail := func(msg string) { _ = rc.send(relayMsg{Op: "error", Message: msg}) }
	if m.Version != relayProtocol {
		fail("This version of BasaltOS doesn't match the relay. Update BasaltOS.")
		return
	}
	now := s.now()
	ip := networkOf(c.RemoteAddr().String())
	note := "" // why the address asked for wasn't given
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
		if len(s.newByIP[ip]) >= s.cfg.NewPerDay {
			s.mu.Unlock()
			fail(fmt.Sprintf("This network has added %d servers to the relay today, the most allowed. Try again tomorrow.", s.cfg.NewPerDay))
			return
		}
		s.newByIP[ip] = append(s.newByIP[ip], now)
		name := s.randomName()
		newToken = randomToken()
		a = &relayAccount{Name: name, TokenHash: tokenHash(newToken), Created: now}
		s.accounts[name] = a
		log.Printf("new server %s", name)
	}
	// The address the person chose comes along with every hello, so a server
	// gets it back after being away long enough to lose it, if it is still free.
	if m.Ask != "" {
		note = s.claim(a, m.Ask, ip)
	}
	if s.banned[a.Name] {
		s.mu.Unlock()
		fail("This server's relay address was switched off for misuse.")
		return
	}
	if old := s.online[a.Name]; old != nil {
		old.rc.c.Close() // the newest connection from a machine wins
		if old.udp != nil {
			old.udp.close()
		}
	}
	b := &boxSession{name: a.Name, rc: rc}
	s.online[a.Name] = b
	a.LastSeen = now
	a.ReleaseAt = time.Time{} // back after all, so it keeps its address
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
	udpPort := 0
	if m.Bedrock {
		var why string
		if udpPort, why = s.openBedrock(b, a); why != "" {
			note = strings.TrimSpace(note + " " + why)
		}
		if b.udp != nil {
			defer b.udp.close()
		}
	}
	if err := b.send(relayMsg{Op: "ready", Name: a.Name, Host: a.Name + "." + s.cfg.Suffix, Token: newToken, Message: note,
		Players: s.cfg.MaxPlay, MonthMB: s.cfg.MonthMB, UsedMB: used / 1e6, UDPPort: udpPort}); err != nil {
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
		switch m.Op {
		case "pong":
			s.mu.Lock()
			a.LastSeen = s.now()
			s.mu.Unlock()
		case "bedrock":
			b.noteBedrock(m.Motd)
		case "refuse":
			s.refusePlayer(a, m.ID, m.Message)
		case "rename":
			s.mu.Lock()
			why := ""
			switch {
			case m.Name != "":
				why = s.claim(a, m.Name, ip)
			case !s.countRename(ip):
				why = "Too many address changes from this network today. Try again tomorrow."
			default:
				s.rename(a, s.randomName())
			}
			name := a.Name
			s.mu.Unlock()
			if b.send(relayMsg{Op: "renamed", Name: name, Host: name + "." + s.cfg.Suffix, Message: why}) != nil {
				return
			}
		}
	}
}

// refusePlayer passes on a box's reason for turning a waiting player away,
// such as a banned address. A box can refuse only its own players.
func (s *relayServer) refusePlayer(a *relayAccount, id, why string) {
	why = clipText(cleanLine(strings.Join(strings.Fields(why), " ")), 200)
	if why == "" {
		why = "You can't join this server."
	}
	s.mu.Lock()
	p, ok := s.pending[id]
	s.mu.Unlock()
	if !ok || p.acct != a || p.refuse == nil {
		return
	}
	select {
	case p.refuse <- why:
	default:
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
	acceptAll(ln, func(c net.Conn) {
		network := networkOf(c.RemoteAddr().String())
		if !s.takeConn(network) {
			c.Close()
			return
		}
		go func() {
			defer s.leaveConn(network)
			s.handlePlayer(c)
		}()
	})
	return nil
}

// takeConn counts a player's connection, unless there are too many.
func (s *relayServer) takeConn(network string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.conns >= maxPlayerConns || s.connsByNet[network] >= maxConnsPerNet {
		return false
	}
	s.conns++
	s.connsByNet[network]++
	return true
}

func (s *relayServer) leaveConn(network string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.conns--
	drop(s.connsByNet, network)
}

// drop counts one less, and forgets a key at zero.
func drop[K comparable](m map[K]int, k K) {
	if m[k]--; m[k] <= 0 {
		delete(m, k)
	}
}

// stopWaiting ends a player's wait for the box. A connection the box sent
// that nobody took is closed.
func (s *relayServer) stopWaiting(id string, ch chan net.Conn) {
	s.mu.Lock()
	delete(s.pending, id)
	s.mu.Unlock()
	select {
	case late := <-ch:
		late.Close()
	default:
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
	joining, network := h.Next != 1, networkOf(c.RemoteAddr().String())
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
	if why == "" && !joining && (s.checksByNet[network] >= maxChecksPerNet || s.checks[a] >= maxChecksPerName) {
		s.mu.Unlock()
		return // the list shows no answer until the player refreshes it
	}
	if why != "" {
		s.mu.Unlock()
		answerUnreachable(c, r, h, why)
		return
	}
	id := randomToken()[:24]
	ch, refuse := make(chan net.Conn, 1), make(chan string, 1)
	s.pending[id] = pendingConn{acct: a, ch: ch, refuse: refuse}
	if joining {
		b.players++
	} else {
		s.checksByNet[network]++
		s.checks[a]++
	}
	s.mu.Unlock()
	defer func() {
		s.stopWaiting(id, ch)
		s.mu.Lock()
		if joining {
			b.players--
		} else {
			drop(s.checksByNet, network)
			drop(s.checks, a)
		}
		s.mu.Unlock()
	}()

	if b.send(relayMsg{Op: "open", ID: id, Addr: c.RemoteAddr().String(), Join: joining}) != nil {
		answerUnreachable(c, r, h, "This server is offline right now.")
		return
	}
	var box net.Conn
	select {
	case box = <-ch:
	case why := <-refuse:
		answerUnreachable(c, r, h, why)
		return
	case <-time.After(s.joinWait):
		answerUnreachable(c, r, h, "The server didn't answer in time. Try again in a moment.")
		return
	}
	defer box.Close()
	if joining {
		_ = c.SetReadDeadline(time.Time{})
	} else {
		// One question, one answer and a ping: it has no reason to stay.
		end := time.Now().Add(s.checkTime)
		_ = c.SetDeadline(end)
		_ = box.SetDeadline(end)
	}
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
