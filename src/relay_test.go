package main

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// memListener hands out the far ends of in-memory pipes, so the relay can be
// tested end to end without a network (the image build has none).
type memListener struct {
	ch   chan net.Conn
	once sync.Once
	done chan struct{}
	from net.Addr // what the far end calls the dialer's address, when set
}

func newMemListener() *memListener {
	return &memListener{ch: make(chan net.Conn), done: make(chan struct{})}
}

func (l *memListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.ch:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}
func (l *memListener) Close() error   { l.once.Do(func() { close(l.done) }); return nil }
func (l *memListener) Addr() net.Addr { return &net.TCPAddr{} }

func (l *memListener) dial() net.Conn {
	a, b := net.Pipe()
	if l.from != nil {
		b = fromConn{b, l.from}
	}
	l.ch <- b
	return a
}

type fromConn struct {
	net.Conn
	from net.Addr
}

func (c fromConn) RemoteAddr() net.Addr { return c.from }

// rawClose closes the pipe under a TLS connection first. Go's TLS Close
// sends a goodbye and waits up to 5 seconds for it to be read, and over an
// unbuffered in-memory pipe both ends wait on each other. Real connections
// have buffers, so this only matters in tests.
type rawClose struct {
	*tls.Conn
	raw net.Conn
}

func (c rawClose) Close() error { c.raw.Close(); return c.Conn.Close() }

type tlsListener struct {
	net.Listener
	conf *tls.Config
}

func (l tlsListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return rawClose{tls.Server(c, l.conf), c}, nil
}

// relayTLS makes a certificate for relay.test and a pool that trusts it.
func relayTLS(t *testing.T) (*tls.Config, *x509.CertPool) {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "relay.test"}, DNSNames: []string{"relay.test"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	leaf, _ := x509.ParseCertificate(der)
	pool := x509.NewCertPool()
	pool.AddCert(leaf)
	return &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}}, MinVersion: tls.VersionTLS13}, pool
}

func handshakePacket(host string, next int) []byte {
	body := appendVarint(nil, 0)
	body = appendVarint(body, 770)
	body = append(body, mcString(host)...)
	body = append(body, 0x63, 0xdd)
	body = appendVarint(body, next)
	return append(appendVarint(nil, len(body)), body...)
}

// readMCString reads one packet and returns the string it carries.
func readMCString(t *testing.T, r *bufio.Reader) string {
	t.Helper()
	if _, err := readVarint(r); err != nil {
		t.Fatalf("no reply: %v", err)
	}
	if id, err := readVarint(r); err != nil || id != 0 {
		t.Fatalf("packet id %d %v", id, err)
	}
	n, _ := readVarint(r)
	b := make([]byte, n)
	io.ReadFull(r, b)
	return string(b)
}

type relayRig struct {
	t       *testing.T
	s       *relayServer
	players *memListener
	boxes   *memListener
	pool    *x509.CertPool
	gotHS   chan []byte // what the fake game server received first
	token   string
	name    string
	mu      sync.Mutex
}

func newRelayRig(t *testing.T) *relayRig {
	t.Helper()
	conf, pool := relayTLS(t)
	s, err := newRelayServer(RelayConfig{State: filepath.Join(t.TempDir(), "accounts.json"), Suffix: "play.test", MaxPlay: 2,
		MonthMB: 50000, NewPerDay: 3, Expire: 24 * time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	rig := &relayRig{t: t, s: s, players: newMemListener(), boxes: newMemListener(), pool: pool, gotHS: make(chan []byte, 10)}
	go s.serveBoxes(tlsListener{rig.boxes, conf})
	go s.servePlayers(rig.players)
	t.Cleanup(func() { rig.players.Close(); rig.boxes.Close() })
	return rig
}

// client makes the BasaltOS side, with a fake game server that answers
// "hello from game" after the handshake and then echoes.
func (rig *relayRig) client(want map[string]relayWant) *Relays {
	r := &Relays{retry: 10 * time.Millisecond, runs: map[string]*relayState{}}
	r.wanted = func() map[string]relayWant {
		rig.mu.Lock()
		defer rig.mu.Unlock()
		out := map[string]relayWant{}
		for id, w := range want {
			w.token = rig.token
			out[id] = w
		}
		return out
	}
	r.save = func(id, token, name string) error {
		rig.mu.Lock()
		rig.token, rig.name = token, name
		rig.mu.Unlock()
		return nil
	}
	r.dial = func(ctx context.Context) (net.Conn, error) {
		raw := rig.boxes.dial()
		c := tls.Client(raw, &tls.Config{RootCAs: rig.pool, ServerName: "relay.test", MinVersion: tls.VersionTLS13})
		return rawClose{c, raw}, c.HandshakeContext(ctx)
	}
	r.dialLocal = func(ctx context.Context, port int) (net.Conn, error) {
		a, b := net.Pipe()
		go func() {
			defer b.Close()
			br := bufio.NewReader(b)
			h, err := readHandshake(br)
			if err != nil {
				return
			}
			rig.gotHS <- h.raw
			b.Write([]byte("hello from game\n"))
			io.Copy(b, br)
		}()
		return a, nil
	}
	return r
}

func (rig *relayRig) waitAddress(r *Relays, id string) string {
	rig.t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if v := r.view(id); v != nil && v.Address != "" {
			return v.Address
		}
	}
	rig.t.Fatalf("never connected: %+v", r.view(id))
	return ""
}

// status asks the relay for a server's list entry and returns its text.
func (rig *relayRig) status(host string) string {
	rig.t.Helper()
	c := rig.players.dial()
	defer c.Close()
	c.SetDeadline(time.Now().Add(5 * time.Second))
	go func() {
		c.Write(handshakePacket(host, 1))
		c.Write([]byte{1, 0})
	}()
	r := bufio.NewReader(c)
	var st struct{ Description struct{ Text string } }
	if err := json.Unmarshal([]byte(readMCString(rig.t, r)), &st); err != nil {
		rig.t.Fatal(err)
	}
	go c.Write(append([]byte{9, 1}, binary.BigEndian.AppendUint64(nil, 42)...))
	if n, _ := readVarint(r); n != 9 {
		rig.t.Errorf("no answer to the ping")
	}
	return st.Description.Text
}

// join connects as a player and returns the connection after the game spoke.
func (rig *relayRig) join(host string) (net.Conn, *bufio.Reader, string) {
	rig.t.Helper()
	c := rig.players.dial()
	c.SetDeadline(time.Now().Add(5 * time.Second))
	go c.Write(handshakePacket(host, 2))
	r := bufio.NewReader(c)
	line, err := r.ReadString('\n')
	if err != nil {
		// Refused: the relay sent a login disconnect instead.
		return c, r, ""
	}
	return c, r, line
}

func TestRelayEndToEnd(t *testing.T) {
	rig := newRelayRig(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	want := map[string]relayWant{"friday": {port: 25565}}
	r := rig.client(want)
	r.step(ctx)
	host := rig.waitAddress(r, "friday")
	if !regexp.MustCompile(`^[a-z]+-[a-z]+\.play\.test$`).MatchString(host) || rig.token == "" || rig.name+".play.test" != host {
		t.Fatalf("address %q, saved name %q, token %q", host, rig.name, rig.token)
	}
	if v := r.view("friday"); !strings.Contains(v.Notice, "up to 2 players") {
		t.Errorf("notice %q", v.Notice)
	}

	// A player reaches the game; the game gets the player's own handshake.
	c, br, line := rig.join(host)
	if line != "hello from game\n" {
		t.Fatalf("player got %q", line)
	}
	if hs := <-rig.gotHS; string(hs) != string(handshakePacket(host, 2)) {
		t.Errorf("the game got a different handshake")
	}
	go c.Write([]byte("chat message\n"))
	if echo, _ := br.ReadString('\n'); echo != "chat message\n" {
		t.Errorf("echo %q", echo)
	}
	// The server list works through the relay too (the fake game ignores it,
	// so check a status for a name the relay answers itself instead).
	if got := rig.status("nobody-zzzz.play.test"); !strings.Contains(got, "no BasaltOS server") {
		t.Errorf("unknown name: %q", got)
	}
	if got := rig.status("example.com"); !strings.Contains(got, "ends in .play.test") {
		t.Errorf("wrong address: %q", got)
	}

	// Full: the limit is two at once.
	c2, _, line2 := rig.join(host)
	if line2 == "" {
		t.Fatal("second player refused")
	}
	<-rig.gotHS
	_, r3, line3 := rig.join(host)
	if line3 != "" {
		t.Fatal("a third player got in")
	}
	_ = r3
	c.Close()
	c2.Close()

	// Not Minecraft: dropped without a word.
	junk := rig.players.dial()
	go junk.Write([]byte("GET / HTTP/1.1\r\nHost: x\r\n\r\n" + strings.Repeat("x", 200)))
	junk.SetReadDeadline(time.Now().Add(3 * time.Second))
	if n, err := junk.Read(make([]byte, 10)); n != 0 || !errors.Is(err, io.EOF) {
		t.Errorf("junk wasn't dropped at once: read %d, %v", n, err)
	}

	// Stopped: the relay says so in the server list.
	cancel()
	r.mu.Lock()
	for _, st := range r.runs {
		st.cancel()
	}
	r.mu.Unlock()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		rig.s.mu.Lock()
		gone := len(rig.s.online) == 0
		rig.s.mu.Unlock()
		if gone {
			break
		}
	}
	if got := rig.status(host); !strings.Contains(got, "offline") {
		t.Errorf("stopped server: %q", got)
	}

	// Started again: same address, from the saved token.
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	r2 := rig.client(want)
	r2.step(ctx2)
	if again := rig.waitAddress(r2, "friday"); again != host {
		t.Errorf("address changed from %s to %s", host, again)
	}

	// Over the monthly allowance: refused with a reason.
	rig.s.mu.Lock()
	for _, a := range rig.s.accounts {
		a.UsedBytes = 60_000 * 1e6
	}
	rig.s.mu.Unlock()
	if got := rig.status(host); !strings.Contains(got, "allowance") {
		t.Errorf("over the limit: %q", got)
	}

	// Accounts survive a relay restart.
	if err := rig.s.save(); err != nil {
		t.Fatal(err)
	}
	s2, err := newRelayServer(rig.s.cfg)
	if err != nil || len(s2.accounts) != 1 {
		t.Fatalf("after restart: %v %d accounts", err, len(s2.accounts))
	}
	for _, a := range s2.accounts {
		if a.TokenHash == rig.token || a.TokenHash != tokenHash(rig.token) {
			t.Error("the token is kept in the clear, or not at all")
		}
	}
}

func TestRelayRefusals(t *testing.T) {
	rig := newRelayRig(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	hello := func(m relayMsg) relayMsg {
		raw := rig.boxes.dial()
		c := tls.Client(raw, &tls.Config{RootCAs: rig.pool, ServerName: "relay.test"})
		defer rawClose{c, raw}.Close()
		rc := newRelayConn(c)
		if err := rc.send(m); err != nil {
			t.Fatal(err)
		}
		got, err := rc.recv(5 * time.Second)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	if m := hello(relayMsg{Op: "hello", Version: 99}); m.Op != "error" || !strings.Contains(m.Message, "Update BasaltOS") {
		t.Errorf("old version: %+v", m)
	}
	if m := hello(relayMsg{Op: "hello", Version: relayProtocol, Token: "made-up"}); m.Message != "unknown token" {
		t.Errorf("made-up token: %+v", m)
	}
	// Three new servers a day from one network, then no more.
	for i := 0; i < 3; i++ {
		if m := hello(relayMsg{Op: "hello", Version: relayProtocol, Want: "an old BasaltOS sends this"}); m.Op != "ready" || !regexp.MustCompile(`^[a-z]+-[a-z]+$`).MatchString(m.Name) {
			t.Fatalf("new server %d: %+v", i, m)
		}
	}
	if m := hello(relayMsg{Op: "hello", Version: relayProtocol}); m.Op != "error" || !strings.Contains(m.Message, "today") {
		t.Errorf("fourth new server: %+v", m)
	}
	// A banned name is turned away, and the client shows why.
	var name string
	rig.s.mu.Lock()
	for n := range rig.s.accounts {
		name = n
		break
	}
	rig.s.banned[name] = true
	tok := randomToken()
	rig.s.accounts[name].TokenHash = tokenHash(tok)
	rig.s.mu.Unlock()
	rig.token = tok
	r := rig.client(map[string]relayWant{"x": {port: 1}})
	r.step(ctx)
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if v := r.view("x"); v != nil && strings.Contains(v.Problem, "misuse") {
			return
		}
	}
	t.Errorf("ban not shown: %+v", r.view("x"))
}

func TestHandshakeParsing(t *testing.T) {
	read := func(b []byte) (*mcHandshake, error) {
		return readHandshake(bufio.NewReader(strings.NewReader(string(b))))
	}
	h, err := read(handshakePacket("Friday-AB12.Play.Test.\x00FML3\x00", 2))
	if err != nil || h.Host != "friday-ab12.play.test" || h.Next != 2 || h.Protocol != 770 {
		t.Errorf("got %+v %v", h, err)
	}
	for _, bad := range [][]byte{[]byte("GET / HTTP/1.1\r\n"), {0xfe, 0x01, 0xfa}, handshakePacket("x", 7), {0x05, 0x00}, {}} {
		if _, err := read(bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestRelayNames(t *testing.T) {
	for _, l := range [][]string{relayAdjectives, relayNouns} {
		seen := map[string]bool{}
		for _, w := range l {
			if seen[w] || !regexp.MustCompile(`^[a-z]{2,9}$`).MatchString(w) {
				t.Errorf("word %q repeated or unfit", w)
			}
			seen[w] = true
		}
		if len(l) < 150 {
			t.Errorf("only %d words", len(l))
		}
	}
	s := &relayServer{accounts: map[string]*relayAccount{}, banned: map[string]bool{}}
	for i := 0; i < 2000; i++ {
		n := s.randomName()
		if s.accounts[n] != nil || checkRelayName(n) != nil {
			t.Fatalf("random name %q taken or not a valid address", n)
		}
		s.accounts[n] = &relayAccount{Name: n}
	}
	for n, ok := range map[string]bool{"tjs-world": true, "abc": true, "a1-b2-c3": true, "ab": false, "Big-Base": false, "-x-": false,
		"two--dashes": false, "has.dot": false, "relay": false, "minecraft": false, "twenty-one-chars-long": false} {
		if (checkRelayName(n) == nil) != ok {
			t.Errorf("%q: allowed %v, want %v", n, !ok, ok)
		}
	}
}

// The person picks an address; it is theirs while in use, and for a day
// after the server stops, then free for anyone.
func TestRelayChosenAddress(t *testing.T) {
	rig := newRelayRig(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	want := map[string]relayWant{"a": {port: 25565}}
	r := rig.client(want)
	r.step(ctx)
	first := rig.waitAddress(r, "a")

	// Changing it while connected: the old address stops working at once.
	host, err := r.rename("a", "tjs-world")
	if err != nil || host != "tjs-world.play.test" || rig.name != "tjs-world" {
		t.Fatalf("rename: %q %v, saved %q", host, err, rig.name)
	}
	if v := r.view("a"); v.Address != host {
		t.Errorf("shown address %q", v.Address)
	}
	if _, _, line := rig.join(host); line != "hello from game\n" {
		t.Errorf("joining at the new address: %q", line)
	}
	<-rig.gotHS
	if got := rig.status(first); !strings.Contains(got, "no BasaltOS server") {
		t.Errorf("old address still answers: %q", got)
	}

	// Someone else can't take it, and gets told why.
	other := newOtherBox(t, rig)
	if m := other.ask("rename", "tjs-world"); !strings.Contains(m.Message, "Another server is using tjs-world") || m.Name == "tjs-world" {
		t.Errorf("second server took it: %+v", m)
	}
	if m := other.ask("rename", "Not Valid"); !strings.Contains(m.Message, "lowercase") {
		t.Errorf("invalid name: %+v", m)
	}
	if m := other.ask("rename", ""); m.Message != "" || m.Name == "" || m.Name == other.name {
		t.Errorf("a new random name: %+v", m)
	}

	// Stopped for a day: the address is freed, and the server asks for it
	// back with its next hello.
	cancel()
	rig.waitOffline("tjs-world")
	rig.s.mu.Lock()
	rig.s.now = func() time.Time { return time.Now().Add(25 * time.Hour) }
	rig.s.mu.Unlock()
	rig.s.tidy()
	rig.s.mu.Lock()
	freed := rig.s.accounts["tjs-world"] == nil
	rig.s.mu.Unlock()
	if !freed {
		t.Fatal("address kept after a day offline")
	}
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	want["a"] = relayWant{port: 25565, ask: "tjs-world"}
	r2 := rig.client(want)
	r2.step(ctx2)
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if v := r2.view("a"); v != nil && v.Address == "tjs-world.play.test" {
			return
		}
	}
	t.Errorf("didn't get its address back: %+v", r2.view("a"))
}

// otherBox is a second machine speaking the protocol by hand.
type otherBox struct {
	t    *testing.T
	rc   *relayConn
	name string
}

func newOtherBox(t *testing.T, rig *relayRig) *otherBox {
	raw := rig.boxes.dial()
	c := tls.Client(raw, &tls.Config{RootCAs: rig.pool, ServerName: "relay.test"})
	t.Cleanup(func() { rawClose{c, raw}.Close() })
	b := &otherBox{t: t, rc: newRelayConn(c)}
	if m := b.ask("hello", ""); m.Op != "ready" {
		t.Fatalf("second server: %+v", m)
	} else {
		b.name = m.Name
	}
	return b
}

func (b *otherBox) ask(op, name string) relayMsg {
	m := relayMsg{Op: op, Name: name}
	if op == "hello" {
		m.Version = relayProtocol
	}
	if err := b.rc.send(m); err != nil {
		b.t.Fatal(err)
	}
	for {
		got, err := b.rc.recv(5 * time.Second)
		if err != nil {
			b.t.Fatal(err)
		}
		if got.Op != "ping" {
			return got
		}
	}
}

func (rig *relayRig) waitOffline(name string) {
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		rig.s.mu.Lock()
		gone := rig.s.online[name] == nil
		rig.s.mu.Unlock()
		if gone {
			return
		}
	}
	rig.t.Fatalf("%s still online", name)
}

// Choosing an address while the server is stopped is kept for its next start.
func TestSetRelayName(t *testing.T) {
	a := testApp(t)
	a.store.update(func(s *Settings) {
		s.Servers = []*ServerConfig{{ID: "s", Name: "S", Port: 1, Installed: true, RelayToken: "t", RelayName: "mossy-otter"}}
	})
	a.mgr = newManager(a.cfg, a.store)
	if err := a.mgr.setRelayName("s", "tjs-world"); err == nil || !strings.Contains(err.Error(), "first") {
		t.Errorf("not using the relay: %v", err)
	}
	a.store.updateServer("s", func(c *ServerConfig) { c.Relay = true })
	if err := a.mgr.setRelayName("s", "Bad Name"); err == nil {
		t.Error("accepted a bad name")
	}
	if err := a.mgr.setRelayName("s", " TJs-World.play.basaltos.app "); err != nil || a.store.server("s").RelayAsk != "tjs-world" {
		t.Errorf("pasted address: %v, saved %q", err, a.store.server("s").RelayAsk)
	}
	if c := a.store.server("s"); c.RelayToken != "t" {
		t.Error("the token was dropped")
	}
	if err := a.mgr.setRelayName("s", ""); err != nil {
		t.Fatal(err)
	}
	if c := a.store.server("s"); c.RelayAsk != "" || c.RelayToken != "" || c.RelayName != "" {
		t.Errorf("a random address wasn't arranged: %+v", c)
	}
}

// Each session that ends while the server still runs mustn't leave anything
// behind, or a box on a shaky connection collects goroutines (#117).
func TestRelaySessionsLeaveNothingBehind(t *testing.T) {
	r := &Relays{runs: map[string]*relayState{}}
	r.dial = func(ctx context.Context) (net.Conn, error) {
		a, b := net.Pipe()
		go func() { io.Copy(io.Discard, b); b.Close() }() // reads the hello, then the relay is gone
		go func() { time.Sleep(time.Millisecond); b.Close() }()
		return a, nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	before := runtime.NumGoroutine()
	for i := 0; i < 50; i++ {
		if err := r.session(ctx, "s", &relayWant{}); err == nil {
			t.Fatal("a session with no relay worked")
		}
	}
	deadline := time.Now().Add(2 * time.Second)
	for runtime.NumGoroutine() > before+5 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if n := runtime.NumGoroutine(); n > before+5 {
		t.Errorf("%d goroutines before 50 sessions, %d after", before, n)
	}
}

func TestNetworkOf(t *testing.T) {
	for _, c := range []struct{ addr, want string }{
		{"203.0.113.7:51234", "203.0.113.7"},
		{"[2001:db8:1:2:aaaa::1]:25565", "2001:db8:1:2::"},
		{"[2001:db8:1:2:bbbb::9]:4000", "2001:db8:1:2::"}, // same home, another address
		{"[2001:db8:1:3::1]:4000", "2001:db8:1:3::"},
		{"not an address", "not an address"},
	} {
		if got := networkOf(c.addr); got != c.want {
			t.Errorf("networkOf(%q) = %q, want %q", c.addr, got, c.want)
		}
	}
}

// failingListener fails a few times, hands over one connection, then closes.
type failingListener struct {
	fails int
	gave  bool
}

func (l *failingListener) Accept() (net.Conn, error) {
	if l.fails > 0 {
		l.fails--
		return nil, errors.New("too many open files")
	}
	if !l.gave {
		l.gave = true
		a, b := net.Pipe()
		a.Close()
		return b, nil
	}
	return nil, net.ErrClosed
}
func (l *failingListener) Close() error   { return nil }
func (l *failingListener) Addr() net.Addr { return &net.TCPAddr{} }

func TestAcceptWaitsAfterErrors(t *testing.T) {
	var waits []time.Duration
	for d := time.Duration(0); len(waits) < 10; {
		d = nextWait(d)
		waits = append(waits, d)
	}
	if waits[0] != 5*time.Millisecond || waits[1] != 10*time.Millisecond || waits[9] != time.Second {
		t.Errorf("waits %v", waits)
	}

	start, handled := time.Now(), 0
	acceptAll(&failingListener{fails: 4}, func(c net.Conn) { handled++; c.Close() })
	if took := time.Since(start); took < 75*time.Millisecond { // 5+10+20+40
		t.Errorf("four failures in a row took only %v", took)
	}
	if handled != 1 {
		t.Errorf("handled %d connections, want 1", handled)
	}
}

// relayCounts reads what the relay counts now.
func (rig *relayRig) relayCounts() (conns, nets, checks int) {
	rig.s.mu.Lock()
	defer rig.s.mu.Unlock()
	for _, n := range rig.s.checksByNet {
		checks += n
	}
	return rig.s.conns, len(rig.s.connsByNet), checks
}

func (rig *relayRig) waitCounts(conns, checks int) {
	rig.t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if c, _, k := rig.relayCounts(); c == conns && k == checks {
			return
		}
	}
	c, n, k := rig.relayCounts()
	rig.t.Fatalf("relay counts %d connections from %d networks and %d checks, want %d and %d", c, n, k, conns, checks)
}

// closedAtOnce tells whether the relay hung up without waiting for a word.
func closedAtOnce(c net.Conn) bool {
	c.SetReadDeadline(time.Now().Add(time.Second))
	_, err := c.Read(make([]byte, 1))
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrClosedPipe)
}

func TestRelayLimitsConnectionsPerNetwork(t *testing.T) {
	rig := newRelayRig(t)
	rig.players.from = &net.TCPAddr{IP: net.ParseIP("2001:db8:1:2::1"), Port: 1}
	var held []net.Conn
	for i := 0; i < maxConnsPerNet; i++ {
		held = append(held, rig.players.dial()) // say nothing, as a slow attacker would
	}
	rig.waitCounts(maxConnsPerNet, 0)

	// Another address in the same home is the same network.
	rig.players.from = &net.TCPAddr{IP: net.ParseIP("2001:db8:1:2::ffff"), Port: 2}
	if c := rig.players.dial(); !closedAtOnce(c) {
		t.Error("one network got more connections than its share")
	}
	// Someone else still gets in.
	rig.players.from = &net.TCPAddr{IP: net.ParseIP("203.0.113.9"), Port: 3}
	other := rig.players.dial()
	rig.waitCounts(maxConnsPerNet+1, 0)
	other.Close()

	for _, c := range held {
		c.Close()
	}
	rig.waitCounts(0, 0)
	if _, n, _ := rig.relayCounts(); n != 0 {
		t.Errorf("%d networks still counted with nothing open", n)
	}
}

func TestRelayLimitsServerListChecks(t *testing.T) {
	rig := newRelayRig(t)
	rig.s.checkTime = 300 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := rig.client(map[string]relayWant{"friday": {port: 25565}})
	r.step(ctx)
	host := rig.waitAddress(r, "friday")
	go func() { // the fake game server reports each handshake here
		for range rig.gotHS {
		}
	}()

	rig.players.from = &net.TCPAddr{IP: net.ParseIP("198.51.100.4"), Port: 1}
	check := func() net.Conn {
		c := rig.players.dial()
		go c.Write(handshakePacket(host, 1))
		return c
	}
	var held []net.Conn
	for i := 0; i < maxChecksPerNet; i++ {
		c := check()
		held = append(held, c)
		go io.Copy(io.Discard, c)
	}
	rig.waitCounts(maxChecksPerNet, maxChecksPerNet)
	if c := check(); !closedAtOnce(c) {
		t.Error("one network got more server list checks than its share")
	}

	// A check that lingers is cut off, and its count goes with it.
	start := time.Now()
	rig.waitCounts(0, 0)
	if took := time.Since(start); took > 3*time.Second {
		t.Errorf("idle checks lasted %v", took)
	}
	for _, c := range held {
		c.Close()
	}
	// Joining isn't a check, so it isn't cut off.
	c, _, line := rig.join(host)
	defer c.Close()
	if line != "hello from game\n" {
		t.Fatalf("join got %q", line)
	}
	time.Sleep(2 * rig.s.checkTime)
	c.SetDeadline(time.Now().Add(time.Second))
	go c.Write([]byte("still here\n"))
	if got, err := bufio.NewReader(c).ReadString('\n'); err != nil || got != "still here\n" {
		t.Errorf("a player who joined was cut off: %q %v", got, err)
	}
}

func TestStopWaitingClosesALateConnection(t *testing.T) {
	s := &relayServer{pending: map[string]pendingConn{}}
	ch := make(chan net.Conn, 1)
	s.pending["x"] = pendingConn{ch: ch}
	a, b := net.Pipe()
	ch <- b // the box answered just as the player gave up
	s.stopWaiting("x", ch)
	if _, ok := s.pending["x"]; ok {
		t.Error("still waiting")
	}
	if !closedAtOnce(a) {
		t.Error("the box's connection was left open")
	}
	s.stopWaiting("x", ch) // nothing there: returns at once
}

// A deleted server's address is freed two minutes later, not after a day
// offline, and only its own box can do that (#165).
func TestRelayReleasesADeletedServersAddress(t *testing.T) {
	rig := newRelayRig(t)
	ctx, cancel := context.WithCancel(context.Background())
	r := rig.client(map[string]relayWant{"a": {port: 25565, ask: "my-world"}})
	r.step(ctx)
	rig.waitAddress(r, "a")
	rig.mu.Lock()
	token, name := rig.token, rig.name
	rig.mu.Unlock()
	cancel()
	rig.waitOffline(name)

	if err := r.releaseOnce(context.Background(), "not-the-token"); err == nil || !strings.Contains(err.Error(), "unknown token") {
		t.Errorf("a wrong token: %v", err)
	}
	renames := func() (n int) {
		rig.s.mu.Lock()
		defer rig.s.mu.Unlock()
		for _, l := range rig.s.renames {
			n += len(l)
		}
		return n
	}
	before := renames()
	if err := r.releaseOnce(context.Background(), token); err != nil {
		t.Fatal(err)
	}
	if renames() != before+1 {
		t.Error("a release didn't count as an address change")
	}
	if err := r.releaseOnce(context.Background(), token); err != nil {
		t.Errorf("asking again after a lost answer: %v", err)
	}
	taken := func(after time.Duration) bool {
		rig.s.mu.Lock()
		rig.s.now = func() time.Time { return time.Now().Add(after) }
		rig.s.mu.Unlock()
		rig.s.tidy()
		rig.s.mu.Lock()
		defer rig.s.mu.Unlock()
		return rig.s.accounts[name] != nil
	}
	if !taken(time.Minute) {
		t.Fatal("freed before two minutes")
	}
	if taken(2*time.Minute + time.Second) {
		t.Fatal("still taken after two minutes")
	}
	// Someone else can now have it.
	other := newOtherBox(t, rig)
	if m := other.ask("rename", name); m.Message != "" || m.Name != name {
		t.Errorf("claiming the freed address: %+v", m)
	}
}

// A box that comes back before the address is freed keeps it.
func TestRelayReleaseIsUndoneByAHello(t *testing.T) {
	rig := newRelayRig(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := rig.client(map[string]relayWant{"a": {port: 25565}})
	r.step(ctx)
	rig.waitAddress(r, "a")
	rig.mu.Lock()
	token, name := rig.token, rig.name
	rig.mu.Unlock()
	rig.s.mu.Lock()
	rig.s.accounts[name].ReleaseAt = time.Now().Add(time.Minute)
	rig.s.mu.Unlock()
	// The running box reconnects: drop its connection and let it come back.
	rig.s.mu.Lock()
	rig.s.online[name].rc.c.Close()
	rig.s.mu.Unlock()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		rig.s.mu.Lock()
		cleared := rig.s.accounts[name].ReleaseAt.IsZero()
		rig.s.mu.Unlock()
		if cleared {
			return
		}
	}
	t.Errorf("a hello didn't keep %s (token %s…)", name, token[:6])
}

// Deleting a server asks the relay to release its address, once, with its
// token; a server that never used the relay asks nothing.
func TestDeletingAServerReleasesItsRelayAddress(t *testing.T) {
	a := testApp(t)
	var got []string
	a.mgr.releaseRelay = func(token string) { got = append(got, token) }
	addServer(t, a, "r", nil)
	addServer(t, a, "n", nil)
	a.store.updateServer("r", func(c *ServerConfig) { c.RelayToken, c.RelayName = "tok-r", "my-world" })
	if err := a.mgr.remove("r"); err != nil {
		t.Fatal(err)
	}
	if err := a.mgr.remove("n"); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != "tok-r" {
		t.Errorf("released %v", got)
	}
}

// A relay from before closes the connection on a message it doesn't know.
// That's not a refusal, so the box tries again later and, failing that,
// leaves the address to expire as it always did.
func TestReleaseAgainstAnOldRelay(t *testing.T) {
	r := &Relays{}
	r.dial = func(ctx context.Context) (net.Conn, error) {
		a, b := net.Pipe()
		go func() {
			newRelayConn(b).recv(time.Second) // reads the message, then hangs up
			b.Close()
		}()
		return a, nil
	}
	err := r.releaseOnce(context.Background(), "tok")
	var refused relayRefusal
	if err == nil || errors.As(err, &refused) {
		t.Errorf("got %v", err)
	}
}
