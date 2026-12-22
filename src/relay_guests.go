package main

// Players who come through BasaltOS Relay reach the game from this machine
// itself, so on their own the game would log 127.0.0.1 for all of them and
// a ban by address would ban everyone. The relay tells the box each
// player's real address. BasaltOS turns away addresses the game has banned,
// names the address in the console, and remembers it for the Players tab, so
// a relay player can be banned by address like anyone else. A server can
// also pass the address on to the game with the PROXY protocol, for plugins
// that read it.

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
)

const ipBansFile = "banned-ips.json"

// The line every Java server writes when a player is in, with the address
// their connection came from. Floodgate's Bedrock names start with a dot.
var relayLogin = regexp.MustCompile(`\]: (\.?[A-Za-z0-9_]{1,16})\[/127\.0\.0\.1:([0-9]{1,5})\] logged in with entity id`)

// How long a connection from the relay waits for its player to log in.
const relayLoginWait = 2 * time.Minute

type relayPort struct {
	ip string
	at time.Time
}

// relayAdmit hears of each player the relay brings, before they reach the
// game, and returns why to turn them away if their address is banned.
func (m *Manager) relayAdmit(id string, g relayGuest) string {
	l, ip := m.get(id), g.ip()
	if l == nil || ip == "" || !g.join {
		return "" // a look at the server list, or a relay that doesn't say
	}
	if reason, banned := m.bannedIP(id, ip); banned {
		l.addLine("[BasaltOS] Turned away a player from " + ip + " who came through BasaltOS Relay: that address is banned")
		why := "Your IP address is banned from this server."
		if reason != "" {
			why += " Reason: " + reason
		}
		return why
	}
	if g.bedrock {
		// Geyser joins the game on their behalf, so there's no line to match later.
		l.addLine("[BasaltOS] A Bedrock player is joining through BasaltOS Relay from " + ip)
	}
	return ""
}

// relayArrived remembers which local connection is a Java player's, so the
// game's "logged in" line can be matched to their real address.
func (m *Manager) relayArrived(id string, g relayGuest, local net.Addr) {
	a, ok := local.(*net.TCPAddr)
	if l := m.get(id); l != nil && ok && !g.bedrock && g.ip() != "" {
		l.noteRelayPort(a.Port, g.ip())
	}
}

func (l *Live) noteRelayPort(port int, ip string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.relayPorts == nil {
		l.relayPorts = map[int]relayPort{}
	}
	now := time.Now()
	for p, v := range l.relayPorts {
		if now.Sub(v.at) > relayLoginWait {
			delete(l.relayPorts, p)
		}
	}
	if len(l.relayPorts) < 1000 {
		l.relayPorts[port] = relayPort{ip: ip, at: now}
	}
}

// seeLogin matches a "logged in" line to a relay player's address.
func (l *Live) seeLogin(name, port string) {
	p, err := strconv.Atoi(port)
	if err != nil {
		return
	}
	l.mu.Lock()
	v, ok := l.relayPorts[p]
	if ok {
		delete(l.relayPorts, p)
		if l.relayNames == nil {
			l.relayNames = map[string]string{}
		}
		l.relayNames[strings.ToLower(name)] = v.ip
	}
	l.mu.Unlock()
	if ok && time.Since(v.at) <= relayLoginWait {
		l.addLine("[BasaltOS] " + name + " joined through BasaltOS Relay from " + v.ip)
	}
}

func (l *Live) seeLeave(name string) {
	l.mu.Lock()
	delete(l.relayNames, strings.ToLower(name))
	l.mu.Unlock()
}

// relayAddress is the real address of a player online through the relay.
func (l *Live) relayAddress(name string) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.relayNames[strings.ToLower(name)]
}

// bannedIP says whether the game's own list bans ip, and why.
func (m *Manager) bannedIP(id, ip string) (string, bool) {
	f, err := openFiles(m.cfg, id)
	if err != nil {
		return "", false
	}
	defer f.Close()
	list, err := f.readList(ipBansFile)
	if err != nil {
		return "", false // the game reads the file itself all the same
	}
	want, err := netip.ParseAddr(ip)
	if err != nil {
		return "", false
	}
	for _, e := range list {
		got, err := netip.ParseAddr(str(e, "ip"))
		if err != nil || got.Unmap() != want.Unmap() {
			continue
		}
		if exp := str(e, "expires"); exp != "" && exp != "forever" {
			if t, err := time.Parse("2006-01-02 15:04:05 -0700", exp); err == nil && time.Now().After(t) {
				continue
			}
		}
		reason := str(e, "reason")
		if reason == "Banned by an operator." {
			reason = "" // the game's default says nothing more
		}
		return clipText(reason, 200), true
	}
	return "", false
}

// proxyHeader is the PROXY protocol (version 2) header that tells the game
// who a player really is. dst is where the box reached the game.
func proxyHeader(src, dst *net.TCPAddr) []byte {
	if dst == nil {
		dst = &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)}
	}
	s4, d4 := src.IP.To4(), dst.IP.To4()
	b := []byte("\r\n\r\n\x00\r\nQUIT\n\x21")
	if s4 != nil && d4 != nil {
		b = append(b, 0x11, 0, 12)
		b = append(b, s4...)
		b = append(b, d4...)
	} else {
		b = append(b, 0x21, 0, 36)
		b = append(b, src.IP.To16()...)
		b = append(b, dst.IP.To16()...)
	}
	b = binary.BigEndian.AppendUint16(b, uint16(src.Port))
	return binary.BigEndian.AppendUint16(b, uint16(dst.Port))
}

// ---- Bans by address on the Players tab --------------------------------------

type AddressEntry struct {
	IP     string `json:"ip"`
	Reason string `json:"reason,omitempty"`
	Since  string `json:"since,omitempty"`
}

func addressEntries(list []map[string]any) []AddressEntry {
	out := []AddressEntry{}
	for _, e := range list {
		if ip := str(e, "ip"); ip != "" {
			out = append(out, AddressEntry{IP: clipText(ip, 64), Reason: clipText(str(e, "reason"), 200), Since: str(e, "created")})
		}
	}
	return out
}

func findAddress(list []map[string]any, ip netip.Addr) int {
	for i, e := range list {
		if a, err := netip.ParseAddr(str(e, "ip")); err == nil && a.Unmap() == ip {
			return i
		}
	}
	return -1
}

// banAddress bans or pardons an address. For "ban-ip", the target can also
// be the name of a player who is on through the relay.
func (m *Manager) banAddress(ctx context.Context, id string, l *Live, f *ServerFiles, running bool, c PlayerChange) (PlayersView, error) {
	target := strings.TrimSpace(c.Name)
	ip, err := netip.ParseAddr(target)
	if err != nil && c.Action == "ban-ip" {
		if a := l.relayAddress(target); a != "" {
			ip, err = netip.ParseAddr(a)
		}
	}
	if err != nil || ip.Zone() != "" {
		if c.Action == "ban-ip" {
			return PlayersView{}, errors.New("Type an address such as 203.0.113.7, or the name of a player who is on through BasaltOS Relay.")
		}
		return PlayersView{}, errors.New("Type the address to pardon, such as 203.0.113.7.")
	}
	ip = ip.Unmap()
	if c.Action == "ban-ip" && (ip.IsLoopback() || ip.IsUnspecified()) {
		return PlayersView{}, errors.New("That's this machine's own address. Everyone who comes through BasaltOS Relay or Geyser arrives from it, so banning it would turn them all away.")
	}
	list, err := f.readList(ipBansFile)
	if err != nil {
		return PlayersView{}, err
	}
	at := findAddress(list, ip)
	switch {
	case c.Action == "ban-ip" && at >= 0:
		return PlayersView{}, fmt.Errorf("%s is already banned.", ip)
	case c.Action == "pardon-ip" && at < 0:
		return PlayersView{}, fmt.Errorf("%s isn't banned.", ip)
	}
	reason := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, c.Reason)
	reason = clipText(strings.Join(strings.Fields(cleanLine(reason)), " "), 200)

	if running {
		line := c.Action + " " + ip.String()
		if c.Action == "ban-ip" && reason != "" {
			line += " " + reason
		}
		before := f.modified(ipBansFile)
		if err := m.command(id, line); err != nil {
			return PlayersView{}, err
		}
		f.settle(ctx, ipBansFile, before)
		return m.players(id)
	}
	if c.Action == "ban-ip" {
		if reason == "" {
			reason = "Banned by an operator."
		}
		list = append(list, map[string]any{"ip": ip.String(), "created": time.Now().Format("2006-01-02 15:04:05 -0700"),
			"source": "BasaltOS", "expires": "forever", "reason": reason})
	} else {
		list = append(list[:at], list[at+1:]...)
	}
	if err := f.writeList(ipBansFile, list); err != nil {
		return PlayersView{}, err
	}
	return m.players(id)
}
