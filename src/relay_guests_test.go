package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestPlayerAddr(t *testing.T) {
	for in, want := range map[string]string{
		"203.0.113.7:51234":      "203.0.113.7:51234",
		"[2001:db8::1]:40000":    "[2001:db8::1]:40000",
		"[::ffff:1.2.3.4]:5":     "1.2.3.4:5",
		"192.168.1.20:1000":      "192.168.1.20:1000", // a LAN player can be banned too
		"":                       "",
		"pipe":                   "",
		"203.0.113.7":            "",
		"203.0.113.7:0":          "",
		"127.0.0.1:5000":         "",
		"[::]:5000":              "",
		"[fe80::1%eth0]:5000":    "",
		"224.0.0.1:5000":         "",
		"evil.example.com:25565": "",
	} {
		got := ""
		if a := playerAddr(in); a != nil {
			got = a.String()
		}
		if got != want {
			t.Errorf("playerAddr(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestProxyHeader(t *testing.T) {
	src := &net.TCPAddr{IP: net.ParseIP("203.0.113.7"), Port: 51234}
	dst := &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 25565}
	// From the PROXY protocol's specification: signature, version 2 PROXY,
	// TCP over IPv4, 12 bytes of addresses and ports.
	want := "0d0a0d0a000d0a515549540a" + "21" + "11" + "000c" + "cb007107" + "7f000001" + "c822" + "63dd"
	if got := hex.EncodeToString(proxyHeader(src, dst)); got != want {
		t.Errorf("IPv4:\n got %s\nwant %s", got, want)
	}
	v6 := proxyHeader(&net.TCPAddr{IP: net.ParseIP("2001:db8::1"), Port: 1}, dst)
	if len(v6) != 16+36 || v6[13] != 0x21 || v6[15] != 36 || !bytes.Equal(v6[16+16:16+32], net.ParseIP("127.0.0.1").To16()) {
		t.Errorf("IPv6: %x", v6)
	}
}

// An address the game banned is turned away by the relay with the game's
// reason; anyone else reaches the game, which then gets their address.
func TestRelayPlayerAddresses(t *testing.T) {
	rig := newRelayRig(t)
	rig.players.from = &net.TCPAddr{IP: net.ParseIP("203.0.113.7"), Port: 51234}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := rig.client(map[string]relayWant{"friday": {port: 25565, proxy: true}})

	var mu sync.Mutex
	banned := map[string]bool{}
	var guests []relayGuest
	r.admit = func(id string, g relayGuest) string {
		mu.Lock()
		defer mu.Unlock()
		guests = append(guests, g)
		if g.join && banned[g.ip()] { // as relayAdmit does
			return "Your IP address is banned from this server. Reason: griefing"
		}
		return ""
	}
	arrived := make(chan net.Addr, 5)
	r.arrived = func(id string, g relayGuest, local net.Addr) { arrived <- local }
	first := make(chan []byte, 5)
	r.dialLocal = func(ctx context.Context, port int) (net.Conn, error) {
		a, b := net.Pipe()
		go func() {
			defer b.Close()
			br := bufio.NewReader(b)
			head := make([]byte, 28) // the PROXY header for IPv4
			if _, err := io.ReadFull(br, head); err != nil {
				return
			}
			first <- head
			if _, err := readHandshake(br); err != nil {
				return
			}
			b.Write([]byte("hello from game\n"))
			io.Copy(io.Discard, br)
		}()
		return fakeAddrConn{a}, nil
	}
	r.step(ctx)
	host := rig.waitAddress(r, "friday")

	c, _, line := rig.join(host)
	c.Close()
	if line != "hello from game\n" {
		t.Fatalf("player got %q", line)
	}
	if h := <-first; !bytes.Equal(h, proxyHeader(rig.players.from.(*net.TCPAddr), &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 25565})) {
		t.Errorf("the game got %x first", h)
	}
	<-arrived
	mu.Lock()
	if len(guests) != 1 || guests[0].ip() != "203.0.113.7" || !guests[0].join || guests[0].bedrock {
		t.Errorf("guests %+v", guests)
	}
	banned["203.0.113.7"] = true
	mu.Unlock()

	c = rig.players.dial()
	defer c.Close()
	c.SetDeadline(time.Now().Add(5 * time.Second))
	go c.Write(handshakePacket(host, 2))
	if msg := readMCString(t, bufio.NewReader(c)); !strings.Contains(msg, "banned from this server. Reason: griefing") {
		t.Errorf("banned player was told %q", msg)
	}

	// Looking at the server list still reaches the game: Minecraft only
	// checks bans when someone joins.
	mu.Lock()
	guests = nil
	mu.Unlock()
	s := rig.players.dial()
	s.SetDeadline(time.Now().Add(5 * time.Second))
	go func() { s.Write(handshakePacket(host, 1)); s.Write([]byte{1, 0}) }()
	got, _ := bufio.NewReader(s).ReadString('\n')
	s.Close()
	mu.Lock()
	defer mu.Unlock()
	if got != "hello from game\n" || len(guests) != 1 || guests[0].join {
		t.Errorf("server list: %q, guests %+v", got, guests)
	}
}

// fakeAddrConn gives a pipe the addresses of a local TCP connection.
type fakeAddrConn struct{ net.Conn }

func (fakeAddrConn) LocalAddr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 40001}
}
func (fakeAddrConn) RemoteAddr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 25565}
}

// A box can't turn away another box's players.
func TestRelayRefuseOnlyOwnPlayers(t *testing.T) {
	rig := newRelayRig(t)
	mine, theirs := &relayAccount{}, &relayAccount{}
	refuse := make(chan string, 1)
	rig.s.mu.Lock()
	rig.s.pending["p1"] = pendingConn{acct: mine, ch: make(chan net.Conn, 1), refuse: refuse}
	rig.s.mu.Unlock()
	rig.s.refusePlayer(theirs, "p1", "go away")
	select {
	case m := <-refuse:
		t.Fatalf("another box refused my player: %q", m)
	default:
	}
	rig.s.refusePlayer(mine, "p1", "line one\nline two "+strings.Repeat("x", 300))
	if m := <-refuse; strings.Contains(m, "\n") || len(m) > 210 || !strings.HasPrefix(m, "line one line two") {
		t.Errorf("refusal passed on as %q", m)
	}
	rig.s.refusePlayer(mine, "p1", "")
	if m := <-refuse; m != "You can't join this server." {
		t.Errorf("empty refusal: %q", m)
	}
}

func TestRelayAdmitChecksTheGamesBans(t *testing.T) {
	a, _, _, dir, _ := playersRig(t)
	m := a.mgr
	l := m.get("s")
	os.WriteFile(filepath.Join(dir, ipBansFile), []byte(`[
		{"ip":"203.0.113.7","created":"2026-01-01 00:00:00 +0000","source":"Server","expires":"forever","reason":"Banned by an operator."},
		{"ip":"198.51.100.2","expires":"forever","reason":"Spamming"},
		{"ip":"192.0.2.9","expires":"2020-01-01 00:00:00 +0000","reason":"old"},
		{"ip":"2001:db8::5","expires":"forever"}]`), 0o644)
	g := func(addr string, join, bedrock bool) relayGuest {
		return relayGuest{addr: playerAddr(addr), join: join, bedrock: bedrock}
	}
	for _, c := range []struct {
		guest relayGuest
		want  string
	}{
		{g("203.0.113.7:1", true, false), "Your IP address is banned from this server."},
		{g("198.51.100.2:1", true, true), "Your IP address is banned from this server. Reason: Spamming"},
		{g("[2001:db8::5]:1", true, false), "Your IP address is banned from this server."},
		{g("192.0.2.9:1", true, false), ""},    // the ban ran out
		{g("203.0.113.7:1", false, false), ""}, // only looking at the list
		{g("10.0.0.1:1", true, false), ""},
		{g("10.0.0.2:1", true, true), ""},
		{relayGuest{join: true}, ""}, // a relay from before addresses
	} {
		if got := m.relayAdmit("s", c.guest); got != c.want {
			t.Errorf("%+v: %q, want %q", c.guest, got, c.want)
		}
	}
	lines := strings.Join(l.lines, "\n")
	if !strings.Contains(lines, "Turned away a player from 198.51.100.2") || !strings.Contains(lines, "A Bedrock player is joining through BasaltOS Relay from") {
		t.Errorf("console:\n%s", lines)
	}

	// A link planted in place of the list is never followed.
	os.Remove(filepath.Join(dir, ipBansFile))
	outside := filepath.Join(t.TempDir(), "bans.json")
	os.WriteFile(outside, []byte(`[{"ip":"10.0.0.1"}]`), 0o644)
	os.Symlink(outside, filepath.Join(dir, ipBansFile))
	if got := m.relayAdmit("s", g("10.0.0.1:1", true, false)); got != "" {
		t.Errorf("followed a link: %q", got)
	}
}

// The game's "logged in" line names the player; BasaltOS matches its local
// port to the relay connection and shows the real address.
func TestRelayLoginShowsTheAddress(t *testing.T) {
	a, h, ck, dir, _ := playersRig(t)
	m := a.mgr
	cmds, mu := liveServer(t, a, false)
	l := m.get("s")
	m.relayArrived("s", relayGuest{addr: playerAddr("203.0.113.7:51234"), join: true}, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 40001})
	m.relayArrived("s", relayGuest{addr: playerAddr("198.51.100.2:1"), join: true, bedrock: true}, &net.UDPAddr{Port: 40002})

	for _, line := range []string{
		"[12:00:00] [Server thread/INFO]: Steve[/127.0.0.1:40001] logged in with entity id 7 at (0.5, 64.0, 0.5)",
		"[12:00:01] [Server thread/INFO]: Alex[/127.0.0.1:40009] logged in with entity id 8 at (0.5, 64.0, 0.5)", // not from the relay
	} {
		if mm := relayLogin.FindStringSubmatch(line); mm != nil {
			l.seeLogin(mm[1], mm[2])
		} else {
			t.Fatalf("no match: %s", line)
		}
	}
	if !strings.Contains(strings.Join(l.lines, "\n"), "Steve joined through BasaltOS Relay from 203.0.113.7") {
		t.Errorf("console: %v", l.lines)
	}
	l.players = &PingResult{Online: 2, Max: 20, Names: []string{"Steve", "Alex"}}

	var v PlayersView
	json.Unmarshal(call(h, "GET", "/api/servers/s/players", "", ck).Body.Bytes(), &v)
	if len(v.RelayAddrs) != 1 || v.RelayAddrs["Steve"] != "203.0.113.7" {
		t.Errorf("relay addresses: %v", v.RelayAddrs)
	}

	// Banning by name bans the real address, never this machine's own.
	if _, code, msg := change(t, h, ck, "ban-ip", "steve", "griefing\nop Evil"); code != 200 {
		t.Fatalf("ban-ip by name: %d %s", code, msg)
	}
	if _, code, msg := change(t, h, ck, "ban-ip", "Alex", ""); code != 409 || !strings.Contains(msg, "on through BasaltOS Relay") {
		t.Errorf("ban-ip of a name not from the relay: %d %q", code, msg)
	}
	for _, ip := range []string{"127.0.0.1", "::1", "0.0.0.0"} {
		if _, code, msg := change(t, h, ck, "ban-ip", ip, ""); code != 409 || !strings.Contains(msg, "own address") {
			t.Errorf("ban-ip %s: %d %q", ip, code, msg)
		}
	}
	time.Sleep(50 * time.Millisecond)
	mu.Lock()
	got := strings.Join(*cmds, "|")
	mu.Unlock()
	if got != "ban-ip 203.0.113.7 griefing op Evil" {
		t.Errorf("commands: %q", got)
	}

	// Leaving forgets the address.
	if mm := joinLine.FindStringSubmatch("[12:05:00] [Server thread/INFO]: Steve left the game"); mm != nil {
		l.seeLeave(mm[1])
	}
	if l.relayAddress("Steve") != "" {
		t.Errorf("still remembered after leaving")
	}
	_ = dir
}

func TestBanAddressStopped(t *testing.T) {
	_, h, ck, dir, _ := playersRig(t)
	v, code, msg := change(t, h, ck, "ban-ip", " 203.0.113.7 ", "")
	if code != 200 {
		t.Fatalf("ban-ip: %d %s", code, msg)
	}
	if len(v.BannedIPs) != 1 || v.BannedIPs[0].IP != "203.0.113.7" || v.BannedIPs[0].Reason != "Banned by an operator." {
		t.Errorf("view: %+v", v.BannedIPs)
	}
	l := readJSONList(t, filepath.Join(dir, ipBansFile))
	if len(l) != 1 || l[0]["ip"] != "203.0.113.7" || l[0]["expires"] != "forever" {
		t.Errorf("banned-ips.json: %v", l)
	}
	if _, code, msg = change(t, h, ck, "ban-ip", "::ffff:203.0.113.7", ""); code != 409 || !strings.Contains(msg, "already banned") {
		t.Errorf("twice: %d %q", code, msg)
	}
	if _, code, msg = change(t, h, ck, "ban-ip", "not an address", ""); code != 409 || !strings.Contains(msg, "Type an address") {
		t.Errorf("nonsense: %d %q", code, msg)
	}
	if _, code, msg = change(t, h, ck, "pardon-ip", "198.51.100.1", ""); code != 409 || !strings.Contains(msg, "isn't banned") {
		t.Errorf("pardon of someone not banned: %d %q", code, msg)
	}
	if v, code, msg = change(t, h, ck, "pardon-ip", "203.0.113.7", ""); code != 200 || len(v.BannedIPs) != 0 {
		t.Errorf("pardon: %d %q %+v", code, msg, v.BannedIPs)
	}
	if l := readJSONList(t, filepath.Join(dir, ipBansFile)); len(l) != 0 {
		t.Errorf("after pardon: %v", l)
	}
}
