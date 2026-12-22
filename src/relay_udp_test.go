package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"net"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// memNet carries datagrams between in-memory sockets, since the image build
// has no network for real UDP.
type memNet struct {
	mu    sync.Mutex
	socks map[string]*memPacket
}

type memDatagram struct {
	b    []byte
	from net.Addr
}

type memPacket struct {
	n      *memNet
	addr   *net.UDPAddr
	in     chan memDatagram
	closed chan struct{}
	once   sync.Once
}

func newMemNet() *memNet { return &memNet{socks: map[string]*memPacket{}} }

func (n *memNet) listen(ip string, port int) (*memPacket, error) {
	a := &net.UDPAddr{IP: net.ParseIP(ip), Port: port}
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.socks[a.String()] != nil {
		return nil, os.ErrExist
	}
	p := &memPacket{n: n, addr: a, in: make(chan memDatagram, 256), closed: make(chan struct{})}
	n.socks[a.String()] = p
	return p, nil
}

func (p *memPacket) ReadFrom(b []byte) (int, net.Addr, error) {
	select {
	case d := <-p.in:
		return copy(b, d.b), d.from, nil
	case <-p.closed:
		return 0, nil, net.ErrClosed
	}
}

func (p *memPacket) WriteTo(b []byte, to net.Addr) (int, error) {
	p.n.mu.Lock()
	dst := p.n.socks[to.String()]
	p.n.mu.Unlock()
	if dst != nil {
		select {
		case dst.in <- memDatagram{append([]byte(nil), b...), p.addr}:
		default:
		}
	}
	return len(b), nil
}

func (p *memPacket) Close() error {
	p.once.Do(func() {
		close(p.closed)
		p.n.mu.Lock()
		delete(p.n.socks, p.addr.String())
		p.n.mu.Unlock()
	})
	return nil
}
func (p *memPacket) LocalAddr() net.Addr              { return p.addr }
func (p *memPacket) SetDeadline(time.Time) error      { return nil }
func (p *memPacket) SetReadDeadline(time.Time) error  { return nil }
func (p *memPacket) SetWriteDeadline(time.Time) error { return nil }

// read waits for one datagram.
func (p *memPacket) read(t *testing.T) []byte {
	t.Helper()
	select {
	case d := <-p.in:
		return d.b
	case <-time.After(5 * time.Second):
		t.Fatal("no datagram")
		return nil
	}
}

func (p *memPacket) quiet(t *testing.T) {
	t.Helper()
	select {
	case d := <-p.in:
		t.Fatalf("unexpected datagram %q", d.b)
	case <-time.After(100 * time.Millisecond):
	}
}

const testEntry = "MCPE;Friday survival;800;1.21.50;1;10;12345;BasaltOS;Survival;1;25565;25565;"

func raknetPingFor(at uint64) []byte {
	b := []byte{raknetPing}
	b = binary.BigEndian.AppendUint64(b, at)
	b = append(b, raknetMagic...)
	return binary.BigEndian.AppendUint64(b, 99)
}

func raknetOpenRequest() []byte {
	b := append([]byte{raknetOpen1}, raknetMagic...)
	b = append(b, 11) // RakNet protocol
	return append(b, make([]byte, 400)...)
}

// bedrockRig is a relay with Bedrock ports and a box whose game answers
// RakNet's first request with 0x06 and echoes the rest.
func bedrockRig(t *testing.T) (*relayRig, *memNet, *Relays, context.CancelFunc) {
	t.Helper()
	rig := newRelayRig(t)
	n := newMemNet()
	rig.s.cfg.BedrockPorts = [2]int{19132, 19133}
	rig.s.cfg.ListenUDP = func(port int) (net.PacketConn, error) { return n.listen("203.0.113.1", port) }
	r := rig.client(map[string]relayWant{"friday": {port: 25565, bedrock: true}})
	r.bedrockPing = func(context.Context, int) (string, error) { return testEntry, nil }
	r.dialLocalUDP = func(ctx context.Context, port int) (net.Conn, error) {
		a, b := net.Pipe()
		go func() {
			defer b.Close()
			buf := make([]byte, 4096)
			for {
				k, err := b.Read(buf)
				if err != nil {
					return
				}
				if buf[0] == raknetOpen1 {
					b.Write([]byte{0x06, 'o', 'k'})
				} else {
					b.Write(append([]byte("game:"), buf[:k]...))
				}
			}
		}()
		return a, nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	go r.run(ctx)
	t.Cleanup(cancel)
	return rig, n, r, cancel
}

func waitBedrockPort(t *testing.T, r *Relays, id string) int {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if v := r.view(id); v != nil && v.BedrockPort != 0 {
			return v.BedrockPort
		}
	}
	t.Fatalf("no Bedrock port: %+v", r.view(id))
	return 0
}

func TestRelayBedrockEndToEnd(t *testing.T) {
	old := udpIdle
	udpIdle = 300 * time.Millisecond
	t.Cleanup(func() { udpIdle = old })
	rig, n, r, _ := bedrockRig(t)
	rig.waitAddress(r, "friday")
	port := waitBedrockPort(t, r, "friday")
	if port != 19132 {
		t.Fatalf("port %d", port)
	}
	relay := &net.UDPAddr{IP: net.ParseIP("203.0.113.1"), Port: port}
	player, _ := n.listen("198.51.100.7", 50000)

	// The server list: answered by the relay, with its own port in the entry.
	var pong []byte
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end) && pong == nil; {
		player.WriteTo(raknetPingFor(777), relay)
		select {
		case d := <-player.in:
			pong = d.b
		case <-time.After(50 * time.Millisecond): // the box hasn't reported yet
		}
	}
	guid, entry, err := parseRaknetPong(pong)
	if err != nil || guid != 12345 || !strings.Contains(entry, ";19132;19132;") || binary.BigEndian.Uint64(pong[1:9]) != 777 {
		t.Fatalf("pong %v %d %q", err, guid, entry)
	}

	// Anything that isn't Bedrock gets nothing, and opens nothing.
	player.WriteTo([]byte("GET / HTTP/1.1\r\n"), relay)
	player.quiet(t)
	rig.s.mu.Lock()
	pending := len(rig.s.pending)
	rig.s.mu.Unlock()
	if pending != 0 {
		t.Error("a non-Bedrock datagram asked the box for a connection")
	}

	// Joining: the opening request reaches the game, and after it everything.
	player.WriteTo(raknetOpenRequest(), relay)
	if b := player.read(t); !bytes.Equal(b, []byte{0x06, 'o', 'k'}) {
		t.Fatalf("reply %q", b)
	}
	player.WriteTo([]byte("frame"), relay)
	if b := player.read(t); string(b) != "game:frame" {
		t.Fatalf("echo %q", b)
	}
	rig.s.mu.Lock()
	players, used := rig.s.online[rig.name].players, rig.s.accounts[rig.name].UsedBytes
	rig.s.mu.Unlock()
	if players != 1 || used == 0 {
		t.Errorf("players %d, used %d", players, used)
	}
	// A player who goes quiet is let go.
	eventually(t, "the player to be let go", func() bool {
		rig.s.mu.Lock()
		defer rig.s.mu.Unlock()
		return rig.s.online[rig.name].players == 0
	})

	// The port stays the server's, on disk too.
	rig.s.save()
	if b, _ := os.ReadFile(rig.s.cfg.State); !strings.Contains(string(b), `"udpPort": 19132`) {
		t.Errorf("state %s", b)
	}
}

func TestRelayBedrockLimits(t *testing.T) {
	rig, n, r, _ := bedrockRig(t)
	rig.waitAddress(r, "friday")
	port := waitBedrockPort(t, r, "friday")
	relay := &net.UDPAddr{IP: net.ParseIP("203.0.113.1"), Port: port}

	// Pings are rationed per address.
	p, _ := n.listen("198.51.100.8", 1)
	eventually(t, "the entry", func() bool {
		rig.s.mu.Lock()
		defer rig.s.mu.Unlock()
		b := rig.s.online[rig.name]
		b.udp.mu.Lock()
		defer b.udp.mu.Unlock()
		return b.bedrockEntry != ""
	})
	for i := 0; i < pingsPerWindow+10; i++ {
		p.WriteTo(raknetPingFor(uint64(i)), relay)
	}
	time.Sleep(200 * time.Millisecond)
	if got := len(p.in); got != pingsPerWindow {
		t.Errorf("%d pongs, want %d", got, pingsPerWindow)
	}

	// Java and Bedrock share the player limit (2 here).
	var players []*memPacket
	for i := 0; i < 3; i++ {
		pl, _ := n.listen("198.51.100.9", 100+i)
		pl.WriteTo(raknetOpenRequest(), relay)
		players = append(players, pl)
	}
	players[0].read(t)
	players[1].read(t)
	players[2].quiet(t)
}

func TestRelayBedrockOnlyWhenAsked(t *testing.T) {
	rig := newRelayRig(t)
	n := newMemNet()
	rig.s.cfg.BedrockPorts = [2]int{19132, 19133}
	rig.s.cfg.ListenUDP = func(port int) (net.PacketConn, error) { return n.listen("203.0.113.1", port) }
	r := rig.client(map[string]relayWant{"friday": {port: 25565}})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go r.run(ctx)
	rig.waitAddress(r, "friday")
	time.Sleep(50 * time.Millisecond)
	rig.s.mu.Lock()
	acct := rig.s.accounts[rig.name]
	rig.s.mu.Unlock()
	if acct.UDPPort != 0 || r.view("friday").BedrockPort != 0 || len(n.socks) != 0 {
		t.Errorf("a box that didn't ask got a Bedrock port: %+v", acct)
	}
}

func TestRelayWithoutBedrock(t *testing.T) {
	rig := newRelayRig(t) // no Bedrock ports, like a relay from before
	r := rig.client(map[string]relayWant{"friday": {port: 25565, bedrock: true}})
	r.bedrockPing = func(context.Context, int) (string, error) { return testEntry, nil }
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go r.run(ctx)
	rig.waitAddress(r, "friday")
	if v := r.view("friday"); v.BedrockPort != 0 || !strings.Contains(v.Notice, "doesn't take Bedrock players") {
		t.Errorf("view %+v", v)
	}
	// Java players are unaffected.
	c, _, line := rig.join(rig.name + ".play.test")
	defer c.Close()
	if line != "hello from game\n" {
		t.Errorf("java join: %q", line)
	}
}

func TestRelayBedrockPortsRunOut(t *testing.T) {
	s := &relayServer{cfg: RelayConfig{BedrockPorts: [2]int{19132, 19132}}, accounts: map[string]*relayAccount{}}
	a, b := &relayAccount{Name: "a"}, &relayAccount{Name: "b"}
	s.accounts["a"], s.accounts["b"] = a, b
	first := s.bedrockPort(a)
	if again := s.bedrockPort(a); first != 19132 || again != first {
		t.Errorf("the first server got %d, then %d", first, again)
	}
	if p := s.bedrockPort(b); p != 0 {
		t.Errorf("a second server got %d from a range of one", p)
	}
	delete(s.accounts, "a") // freed when its address expires
	if p := s.bedrockPort(b); p != 19132 {
		t.Errorf("after the first was freed: %d", p)
	}
}

func TestRaknetShapes(t *testing.T) {
	if !isRaknetPing(raknetPingFor(1)) || isRaknetPing(raknetOpenRequest()) || isRaknetPing(make([]byte, 33)) {
		t.Error("ping recognition")
	}
	if !isRaknetOpen(raknetOpenRequest()) || isRaknetOpen(raknetPingFor(1)) || isRaknetOpen(append([]byte{raknetOpen1}, make([]byte, 40)...)) {
		t.Error("open request recognition")
	}
	pong := raknetPongFor(raknetPingFor(5), 9, testEntry)
	if g, e, err := parseRaknetPong(pong); err != nil || g != 9 || e != testEntry {
		t.Errorf("round trip %d %q %v", g, e, err)
	}
	if _, _, err := parseRaknetPong(pong[:len(pong)-1]); err == nil {
		t.Error("cut pong accepted")
	}
	for in, want := range map[string]string{
		testEntry:                   "MCPE;Friday survival;800;1.21.50;1;10;12345;BasaltOS;Survival;1;19140;19140;",
		"MCPE;short;800;1.21;0;10":  "MCPE;short;800;1.21;0;10",
		"HTTP/1.1 200 OK":           "",
		"MCPE;bad\x00name;1;2;3;4;": "",
		"MCPE;a":                    "",
	} {
		if got := cleanBedrockEntry(in, 19140); got != want {
			t.Errorf("%q: got %q, want %q", in, got, want)
		}
	}
}
