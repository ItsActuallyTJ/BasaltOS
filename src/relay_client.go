package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log"
	"net"
	"net/netip"
	"os"
	"strconv"
	"sync"
	"time"
)

// The BasaltOS side of the relay: while a server set to use it runs, keep a
// connection to the relay, and open a fresh one for each player it sends.

const defaultRelay = "relay.basaltos.app:7443"

type relayWant struct {
	port    int
	ask     string // the address the person chose; empty for a random one
	token   string // empty until the relay has given this server one
	bedrock bool   // Bedrock players too, through Geyser on the same port
	proxy   bool   // tell the game each Java player's address with the PROXY protocol
}

// relayGuest is one player the relay brings, as far as the relay told us.
type relayGuest struct {
	addr    *net.TCPAddr // nil from a relay that doesn't say
	join    bool         // joining, not just looking at the server list
	bedrock bool
}

func (g relayGuest) ip() string {
	if g.addr == nil {
		return ""
	}
	return g.addr.IP.String()
}

type relayState struct {
	cancel  context.CancelFunc
	port    int
	bedrock bool
	udpPort int // the relay's port for Bedrock players, once it gave one
	address string
	problem string
	notice  string
	// While connected: send writes on the control connection, and renamed
	// gets the relay's answer to a change of address.
	send    func(relayMsg) error
	renamed chan relayMsg
}

type Relays struct {
	wanted func() map[string]relayWant
	save   func(id, token, name string) error // keeps the token the relay gave
	addr   string
	// dial reaches the relay; dialLocal reaches a game server on this machine.
	dial      func(ctx context.Context) (net.Conn, error)
	dialLocal func(ctx context.Context, port int) (net.Conn, error)
	// For Bedrock players: a datagram connection to the game, and its list entry.
	dialLocalUDP func(ctx context.Context, port int) (net.Conn, error)
	bedrockPing  func(ctx context.Context, port int) (string, error)
	retry        time.Duration // first wait after losing the relay
	// admit may turn a player away, saying why; arrived learns which local
	// connection is theirs, to name their address in the console.
	admit   func(id string, g relayGuest) string
	arrived func(id string, g relayGuest, local net.Addr)

	mu       sync.Mutex
	runs     map[string]*relayState
	renaming sync.Mutex // one change of address at a time
}

func newRelays(cfg Config, wanted func() map[string]relayWant, save func(id, token, name string) error) *Relays {
	r := &Relays{wanted: wanted, save: save, addr: defaultRelay, retry: 2 * time.Second, runs: map[string]*relayState{}}
	// In dev mode a relay running on the same PC can stand in for the real one.
	tc := &tls.Config{MinVersion: tls.VersionTLS13}
	if a := os.Getenv("BASALT_RELAY"); a != "" && cfg.Dev {
		r.addr = a
		if f := os.Getenv("BASALT_RELAY_CA"); f != "" {
			if b, err := os.ReadFile(f); err == nil {
				pool := x509.NewCertPool()
				pool.AppendCertsFromPEM(b)
				tc.RootCAs = pool
			}
		}
	}
	host, _, _ := net.SplitHostPort(r.addr)
	tc.ServerName = host
	r.dial = func(ctx context.Context) (net.Conn, error) {
		d := &tls.Dialer{NetDialer: &net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}, Config: tc}
		return d.DialContext(ctx, "tcp", r.addr)
	}
	r.dialLocal = func(ctx context.Context, port int) (net.Conn, error) {
		return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	}
	r.dialLocalUDP = func(ctx context.Context, port int) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "udp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	}
	r.bedrockPing = bedrockPing
	return r
}

func (r *Relays) view(id string) *InternetView {
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.runs[id]
	if st == nil {
		return nil
	}
	return &InternetView{Address: st.address, Problem: st.problem, Notice: st.notice, Waiting: st.address == "" && st.problem == "", BedrockPort: st.udpPort}
}

func (r *Relays) set(id string, f func(*relayState)) {
	r.mu.Lock()
	if st := r.runs[id]; st != nil {
		f(st)
	}
	r.mu.Unlock()
}

func (r *Relays) run(ctx context.Context) {
	t := time.NewTicker(3 * time.Second)
	defer t.Stop()
	for {
		r.step(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// step starts a connection for each server that wants one and stops the rest.
func (r *Relays) step(ctx context.Context) {
	want := r.wanted()
	r.mu.Lock()
	defer r.mu.Unlock()
	for id, st := range r.runs {
		if w, ok := want[id]; !ok || w.port != st.port || w.bedrock != st.bedrock {
			st.cancel()
			delete(r.runs, id)
		}
	}
	for id, w := range want {
		if r.runs[id] != nil {
			continue
		}
		c, cancel := context.WithCancel(ctx)
		r.runs[id] = &relayState{cancel: cancel, port: w.port, bedrock: w.bedrock}
		go r.keep(c, id, w)
	}
}

// keep holds one server's connection to the relay, reconnecting with a
// growing wait when it drops.
func (r *Relays) keep(ctx context.Context, id string, w relayWant) {
	wait := r.retry
	for ctx.Err() == nil {
		if cur, ok := r.wanted()[id]; ok {
			w.ask = cur.ask // the person may have chosen an address since
		}
		start := time.Now()
		err := r.session(ctx, id, &w)
		if ctx.Err() != nil {
			return
		}
		if errors.Is(err, errRelayRefused) {
			wait = 10 * time.Minute // the relay said why; asking again at once won't change it
		} else {
			r.set(id, func(st *relayState) {
				st.address = ""
				st.problem = "Can't reach BasaltOS Relay right now (" + err.Error() + "). Trying again."
			})
			if time.Since(start) > time.Minute {
				wait = r.retry // it was working; start over quickly
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		if wait < time.Minute {
			wait *= 2
		}
	}
}

var errRelayRefused = errors.New("refused")

func (r *Relays) session(ctx context.Context, id string, w *relayWant) error {
	c, err := r.dial(ctx)
	if err != nil {
		return err
	}
	defer c.Close()
	// Closing the connection when the server stops unblocks every read. A
	// goroutine waiting for that would outlive each reconnect, so the wait
	// is dropped when the session ends.
	stop := context.AfterFunc(ctx, func() { c.Close() })
	defer stop()
	rc := newRelayConn(c)
	if err := rc.send(relayMsg{Op: "hello", Version: relayProtocol, Token: w.token, Ask: w.ask, Bedrock: w.bedrock}); err != nil {
		return err
	}
	m, err := rc.recv(20 * time.Second)
	if err != nil {
		return err
	}
	if m.Op == "error" {
		if m.Message == "unknown token" && w.token != "" {
			// The relay forgot this server, for example after a long time
			// unused. Ask for a new address next time.
			w.token = ""
			_ = r.save(id, "", "")
			return errors.New("the relay asked for a new address")
		}
		r.set(id, func(st *relayState) { st.address, st.problem = "", m.Message })
		return errRelayRefused
	}
	if m.Op != "ready" || m.Host == "" {
		return errors.New("unexpected answer from the relay")
	}
	if m.Token != "" {
		w.token = m.Token
	}
	if err := r.save(id, w.token, m.Name); err != nil {
		log.Printf("relay: saving the address: %v", err)
	}
	var wmu sync.Mutex
	send := func(m relayMsg) error {
		wmu.Lock()
		defer wmu.Unlock()
		return rc.send(m)
	}
	renamed := make(chan relayMsg, 1)
	notice := fmt.Sprintf("Free relay: up to %d players at once and %d GB a month. %d MB used this month.", m.Players, m.MonthMB/1000, m.UsedMB)
	if m.Message != "" {
		notice = m.Message + " " + notice
	} else if w.bedrock && m.UDPPort == 0 {
		notice = "Bedrock players can't join through the relay yet. " + notice // a relay from before Bedrock
	}
	r.set(id, func(st *relayState) {
		st.address, st.problem, st.notice, st.udpPort = m.Host, "", notice, m.UDPPort
		st.send, st.renamed = send, renamed
	})
	defer r.set(id, func(st *relayState) { st.send, st.udpPort = nil, 0 })
	if m.UDPPort != 0 {
		ended := make(chan struct{})
		defer close(ended)
		go r.reportBedrock(ctx, ended, send, w.port)
	}
	for {
		m, err := rc.recv(2 * time.Minute) // the relay pings every 30 seconds
		if err != nil {
			return err
		}
		switch m.Op {
		case "ping":
			if err := send(relayMsg{Op: "pong"}); err != nil {
				return err
			}
		case "renamed":
			if m.Host != "" {
				r.set(id, func(st *relayState) { st.address = m.Host })
				if err := r.save(id, w.token, m.Name); err != nil {
					log.Printf("relay: saving the address: %v", err)
				}
			}
			select {
			case renamed <- m:
			default:
			}
		case "open":
			g := relayGuest{addr: playerAddr(m.Addr), join: m.Join, bedrock: m.Kind == "udp"}
			if g.bedrock && !w.bedrock {
				continue
			}
			want := *w
			if cur, ok := r.wanted()[id]; ok {
				want.proxy = cur.proxy // switched on the server's page since connecting
			}
			go func() {
				if why := r.check(id, g); why != "" {
					_ = send(relayMsg{Op: "refuse", ID: m.ID, Message: why})
					return
				}
				if g.bedrock {
					r.bedrockPlayer(ctx, id, m.ID, want.token, want.port, g)
				} else {
					r.player(ctx, id, m.ID, want, g)
				}
			}()
		case "notice":
			r.set(id, func(st *relayState) { st.notice = m.Message })
		}
	}
}

var errRelayOffline = errors.New("not connected to the relay")

// rename asks the relay for a new address while the server is connected:
// name, or a random one when name is empty. It returns the new address, or
// errRelayOffline when the server isn't connected right now.
func (r *Relays) rename(id, name string) (string, error) {
	r.renaming.Lock()
	defer r.renaming.Unlock()
	r.mu.Lock()
	var send func(relayMsg) error
	var answer chan relayMsg
	if st := r.runs[id]; st != nil {
		send, answer = st.send, st.renamed
	}
	r.mu.Unlock()
	if send == nil {
		return "", errRelayOffline
	}
	select {
	case <-answer: // a late answer to an earlier try
	default:
	}
	if err := send(relayMsg{Op: "rename", Name: name}); err != nil {
		return "", errRelayOffline
	}
	select {
	case m := <-answer:
		if m.Message != "" {
			return "", errors.New(m.Message)
		}
		return m.Host, nil
	case <-time.After(10 * time.Second):
		return "", errors.New("BasaltOS Relay didn't answer. Try again in a moment.")
	}
}

// release tells the relay that a deleted server's address can go (#165). It
// tries a few times in case the relay can't be reached; if it never can,
// the address expires after a day offline, as it always did. A relay from
// before doesn't answer "released", which is the same as never reaching it.
func (r *Relays) release(ctx context.Context, token string) {
	for i, wait := range []time.Duration{0, time.Minute, 10 * time.Minute} {
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		err := r.releaseOnce(ctx, token)
		if err == nil {
			return
		}
		var refused relayRefusal
		if errors.As(err, &refused) {
			log.Printf("relay: releasing a deleted server's address: %v", err)
			return // asking again won't change the answer
		}
		if i == 2 {
			log.Printf("relay: releasing a deleted server's address: %v; it expires in a day instead", err)
		}
	}
}

type relayRefusal string

func (e relayRefusal) Error() string { return string(e) }

func (r *Relays) releaseOnce(ctx context.Context, token string) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	c, err := r.dial(ctx)
	if err != nil {
		return err
	}
	defer c.Close()
	rc := newRelayConn(c)
	if err := rc.send(relayMsg{Op: "release", Token: token}); err != nil {
		return err
	}
	m, err := rc.recv(15 * time.Second)
	switch {
	case err != nil:
		return err
	case m.Op == "released":
		return nil
	case m.Op == "error":
		return relayRefusal(m.Message)
	}
	return errors.New("unexpected answer " + m.Op)
}

// playerAddr reads the address the relay gave for a player. Only a plain
// public-looking address is kept: anything else is treated as not given.
func playerAddr(s string) *net.TCPAddr {
	ap, err := netip.ParseAddrPort(s)
	if err != nil || ap.Port() == 0 {
		return nil
	}
	a := ap.Addr().Unmap()
	if !a.IsValid() || a.IsUnspecified() || a.IsLoopback() || a.IsMulticast() || a.Zone() != "" {
		return nil
	}
	return net.TCPAddrFromAddrPort(netip.AddrPortFrom(a, ap.Port()))
}

func (r *Relays) check(id string, g relayGuest) string {
	if r.admit == nil {
		return ""
	}
	return r.admit(id, g)
}

// player opens a fresh connection to the relay for one player and joins it
// to the game server.
func (r *Relays) player(ctx context.Context, id, playerID string, w relayWant, g relayGuest) {
	dctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	game, err := r.dialLocal(dctx, w.port)
	if err != nil {
		return // the relay tells the player the server didn't answer
	}
	if w.proxy && g.addr != nil {
		dst, _ := game.RemoteAddr().(*net.TCPAddr)
		if _, err := game.Write(proxyHeader(g.addr, dst)); err != nil {
			game.Close()
			return
		}
	}
	if r.arrived != nil {
		r.arrived(id, g, game.LocalAddr())
	}
	c, err := r.dial(dctx)
	if err != nil {
		game.Close()
		return
	}
	rc := newRelayConn(c)
	if err := rc.send(relayMsg{Op: "data", ID: playerID, Token: w.token}); err != nil {
		c.Close()
		game.Close()
		return
	}
	_ = c.SetDeadline(time.Time{})
	splice(&bufferedConn{Conn: c, r: rc.r}, game, nil)
}

// reportBedrock tells the relay the game's list entry now and then, so the
// relay can answer Bedrock's server list itself. It stops when the session
// ends.
func (r *Relays) reportBedrock(ctx context.Context, ended chan struct{}, send func(relayMsg) error, port int) {
	t := time.NewTicker(15 * time.Second)
	defer t.Stop()
	last := ""
	for {
		pctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		entry, err := r.bedrockPing(pctx, port)
		cancel()
		if err == nil && entry != last {
			if send(relayMsg{Op: "bedrock", Motd: entry}) != nil {
				return
			}
			last = entry
		}
		select {
		case <-ctx.Done():
			return
		case <-ended:
			return
		case <-t.C:
		}
	}
}

// bedrockPlayer opens a connection to the relay for one Bedrock player and
// joins its frames to the game's UDP port.
func (r *Relays) bedrockPlayer(ctx context.Context, id, playerID, token string, port int, g relayGuest) {
	dctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	game, err := r.dialLocalUDP(dctx, port)
	if err != nil {
		return
	}
	if r.arrived != nil {
		r.arrived(id, g, game.LocalAddr())
	}
	c, err := r.dial(dctx)
	if err != nil {
		game.Close()
		return
	}
	rc := newRelayConn(c)
	if err := rc.send(relayMsg{Op: "data", ID: playerID, Token: token}); err != nil {
		c.Close()
		game.Close()
		return
	}
	_ = c.SetDeadline(time.Time{})
	pumpDatagrams(c, rc.r, game, nil)
}
