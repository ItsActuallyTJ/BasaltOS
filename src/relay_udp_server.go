package main

import (
	"bufio"
	"errors"
	"log"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The relay's side of Bedrock players: a UDP port for each server that asks,
// kept with its account so the port players saved goes on working.

const (
	udpNewPerMinute = 30  // new players a minute per server, so spoofed starts can't keep a box busy
	pingsPerWindow  = 20  // list pings answered per network every 10 seconds
	pingsPerPort    = 500 // and in all, per port, so the relay can't be used to flood someone
)

// udpListener is one server's port.
type udpListener struct {
	port int
	pc   net.PacketConn

	mu       sync.Mutex
	box      *boxSession
	acct     *relayAccount
	sessions map[string]*udpSession // by player address
	window   time.Time
	pings    map[string]int
	pingsAll int
	starts   []time.Time
}

// udpSession is one Bedrock player, seen by the relay as a connection: the
// player's datagrams come in on a channel, and replies go back from the
// server's port.
type udpSession struct {
	pc     net.PacketConn
	addr   net.Addr
	in     chan []byte
	closed chan struct{}
	once   sync.Once
}

func newUDPSession(pc net.PacketConn, addr net.Addr) *udpSession {
	return &udpSession{pc: pc, addr: addr, in: make(chan []byte, 32), closed: make(chan struct{})}
}

func (u *udpSession) Read(p []byte) (int, error) {
	select {
	case b := <-u.in:
		return copy(p, b), nil
	case <-u.closed:
		return 0, net.ErrClosed
	}
}

func (u *udpSession) Write(p []byte) (int, error) {
	select {
	case <-u.closed:
		return 0, net.ErrClosed
	default:
	}
	return u.pc.WriteTo(p, u.addr)
}

func (u *udpSession) Close() error                     { u.once.Do(func() { close(u.closed) }); return nil }
func (u *udpSession) LocalAddr() net.Addr              { return u.pc.LocalAddr() }
func (u *udpSession) RemoteAddr() net.Addr             { return u.addr }
func (u *udpSession) SetDeadline(time.Time) error      { return nil }
func (u *udpSession) SetReadDeadline(time.Time) error  { return nil }
func (u *udpSession) SetWriteDeadline(time.Time) error { return nil }

// bedrockPort finds the account a port, keeping the one it had. Call with
// s.mu held. It returns 0 when every port is taken.
func (s *relayServer) bedrockPort(a *relayAccount) int {
	lo, hi := s.cfg.BedrockPorts[0], s.cfg.BedrockPorts[1]
	if lo == 0 {
		return 0
	}
	if a.UDPPort >= lo && a.UDPPort <= hi {
		return a.UDPPort
	}
	used := map[int]bool{}
	for _, x := range s.accounts {
		used[x.UDPPort] = true
	}
	for p := lo; p <= hi; p++ {
		if !used[p] {
			a.UDPPort = p
			s.dirty = true
			return p
		}
	}
	return 0
}

// openBedrock opens the account's port for a box that wants Bedrock players,
// and returns the port, or why it can't.
func (s *relayServer) openBedrock(b *boxSession, a *relayAccount) (int, string) {
	s.mu.Lock()
	port := s.bedrockPort(a)
	s.mu.Unlock()
	if s.cfg.BedrockPorts[0] == 0 {
		return 0, "This relay doesn't take Bedrock players."
	}
	if port == 0 {
		return 0, "Bedrock players can't join through the relay right now: it has no ports left for them."
	}
	listen := s.cfg.ListenUDP
	if listen == nil {
		listen = func(p int) (net.PacketConn, error) { return net.ListenPacket("udp", ":"+strconv.Itoa(p)) }
	}
	pc, err := listen(port)
	if err != nil {
		log.Printf("bedrock port %d: %v", port, err)
		return 0, "Bedrock players can't join through the relay right now. Try again later."
	}
	l := &udpListener{port: port, pc: pc, box: b, acct: a, sessions: map[string]*udpSession{}, pings: map[string]int{}}
	s.mu.Lock() // a newer connection from the same machine closes it under s.mu
	b.udp = l
	s.mu.Unlock()
	go s.serveUDP(l)
	return port, ""
}

// closeBedrock ends a box's port and its players when the box goes.
func (l *udpListener) close() {
	l.pc.Close()
	l.mu.Lock()
	for _, u := range l.sessions {
		u.Close()
	}
	l.mu.Unlock()
}

func (s *relayServer) serveUDP(l *udpListener) {
	buf := make([]byte, maxDatagram+1)
	var wait time.Duration
	for {
		n, addr, err := l.pc.ReadFrom(buf)
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			wait = nextWait(wait)
			time.Sleep(wait)
			continue
		}
		wait = 0
		if n > maxDatagram {
			continue
		}
		b := append([]byte(nil), buf[:n]...)
		l.mu.Lock()
		u := l.sessions[addr.String()]
		l.mu.Unlock()
		switch {
		case u != nil:
			select {
			case u.in <- b:
			default: // the box is behind; Bedrock sends again
			}
		case isRaknetPing(b):
			l.answerPing(b, addr, s.now())
		case isRaknetOpen(b):
			s.startBedrock(l, b, addr)
		}
		// Anything else from an address the relay doesn't know is dropped.
	}
}

// answerPing gives the server list the entry the box last reported. Pings
// are rationed, since anyone can send one with someone else's address on it.
func (l *udpListener) answerPing(ping []byte, addr net.Addr, now time.Time) {
	host := networkOf(addr.String())
	l.mu.Lock()
	if now.Sub(l.window) > 10*time.Second {
		l.window, l.pings, l.pingsAll = now, map[string]int{}, 0
	}
	if l.pings[host] >= pingsPerWindow || l.pingsAll >= pingsPerPort || l.box == nil {
		l.mu.Unlock()
		return
	}
	l.pings[host]++
	l.pingsAll++
	entry, guid := l.box.bedrockEntry, l.box.bedrockGUID
	l.mu.Unlock()
	if entry == "" {
		return // nothing heard from the game yet
	}
	_, _ = l.pc.WriteTo(raknetPongFor(ping, guid, entry), addr)
}

// startBedrock lets a player in who opened with RakNet's first request: the
// box is asked for a connection, and the player's datagrams queue until it
// arrives.
func (s *relayServer) startBedrock(l *udpListener, first []byte, addr net.Addr) {
	now := s.now()
	l.mu.Lock()
	recent := l.starts[:0]
	for _, t := range l.starts {
		if now.Sub(t) < time.Minute {
			recent = append(recent, t)
		}
	}
	l.starts = recent
	b, a := l.box, l.acct
	if b == nil || len(l.starts) >= udpNewPerMinute || l.sessions[addr.String()] != nil {
		l.mu.Unlock()
		return
	}
	l.starts = append(l.starts, now)
	u := newUDPSession(l.pc, addr)
	u.in <- first
	l.sessions[addr.String()] = u
	l.mu.Unlock()
	end := func() {
		u.Close()
		l.mu.Lock()
		if l.sessions[addr.String()] == u {
			delete(l.sessions, addr.String())
		}
		l.mu.Unlock()
	}

	s.mu.Lock()
	if a.Month == s.month() && a.UsedBytes/1e6 >= s.cfg.MonthMB || b.players >= s.cfg.MaxPlay {
		s.mu.Unlock()
		end() // Bedrock shows the player that the server didn't answer
		return
	}
	id := randomToken()[:24]
	ch, refuse := make(chan net.Conn, 1), make(chan string, 1)
	s.pending[id] = pendingConn{acct: a, ch: ch, refuse: refuse}
	b.players++
	s.mu.Unlock()

	go func() {
		defer end()
		defer s.stopWaiting(id, ch)
		defer func() {
			s.mu.Lock()
			b.players--
			s.mu.Unlock()
		}()
		if b.send(relayMsg{Op: "open", ID: id, Kind: "udp", Addr: addr.String(), Join: true}) != nil {
			return
		}
		var box net.Conn
		select {
		case box = <-ch:
		case <-refuse: // Bedrock shows the player that the server didn't answer
			return
		case <-time.After(s.joinWait):
			return
		}
		r, ok := box.(*bufferedConn)
		if !ok {
			r = &bufferedConn{Conn: box, r: bufio.NewReader(box)}
		}
		pumpDatagrams(box, r.r, u, func(n int64) {
			s.mu.Lock()
			if a.Month != s.month() {
				a.Month, a.UsedBytes = s.month(), 0
			}
			a.UsedBytes += n
			s.dirty = true
			s.mu.Unlock()
		})
	}()
}

// noteBedrock keeps the list entry a box reported, with the relay's port in it.
func (b *boxSession) noteBedrock(entry string) {
	l := b.udp
	if l == nil {
		return
	}
	clean := cleanBedrockEntry(entry, l.port)
	if clean == "" {
		return
	}
	var guid uint64
	if f := strings.Split(clean, ";"); len(f) > 6 {
		guid, _ = strconv.ParseUint(f[6], 10, 64)
	}
	l.mu.Lock()
	b.bedrockEntry, b.bedrockGUID = clean, guid
	l.mu.Unlock()
}
