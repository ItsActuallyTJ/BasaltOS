package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// The firewall lets in the web page, each server's game port, and the extra
// ports listed for a server. Everything else a plugin opens stays private
// until it is added here, so nothing becomes reachable by surprise.

// PortRule opens Port to the network. When To differs, traffic arriving on
// Port is handed to To instead, which is where the plugin listens.
type PortRule struct {
	Note  string `json:"note"`
	Proto string `json:"proto"` // tcp, udp or both
	Port  int    `json:"port"`
	To    int    `json:"to"`
}

func (p PortRule) protos() []string {
	if p.Proto == "both" {
		return []string{"tcp", "udp"}
	}
	return []string{p.Proto}
}

// Ports BasaltOS itself needs, whatever the protocol.
func reservedPort(cfg Config, p int) bool {
	return p < 1024 || p == 5353 || p == sftpPort || p == cfg.webPort() || p == cfg.tlsPort()
}

func (c Config) webPort() int {
	_, s, _ := net.SplitHostPort(c.Listen)
	p, _ := strconv.Atoi(s)
	return p
}

// tlsPort is the web page's HTTPS port, or 0 without one.
func (c Config) tlsPort() int {
	_, s, _ := net.SplitHostPort(c.TLS)
	p, _ := strconv.Atoi(s)
	return p
}

// webPorts lists the ports the web page answers on.
func (c Config) webPorts() []int {
	if p := c.tlsPort(); p > 0 {
		return []int{c.webPort(), p}
	}
	return []int{c.webPort()}
}

func checkPortNumber(cfg Config, p int) error {
	if p > 65535 || p < 1 {
		return errors.New("Ports go from 1024 to 65535.")
	}
	if reservedPort(cfg, p) {
		return fmt.Errorf("Port %d is kept for BasaltOS. Choose one from 1024 to 65535.", p)
	}
	return nil
}

// portOwner names the server that already uses an outside port, if any.
func portOwner(servers []*ServerConfig, proto string, port int, except func(s *ServerConfig, rule int) bool) string {
	for _, s := range servers {
		if s.Port == port && !except(s, -1) {
			return s.Name
		}
		for i, r := range s.Ports {
			if except(s, i) || r.Port != port {
				continue
			}
			for _, p := range r.protos() {
				if proto == "both" || p == proto {
					return s.Name
				}
			}
		}
	}
	return ""
}

func portTaken(port int, name string) error {
	return fmt.Errorf("Port %d is already used by %s.", port, name)
}

// checkRules validates a server's whole list of extra ports.
func checkRules(cfg Config, servers []*ServerConfig, id string, rules []PortRule) error {
	if len(rules) > 50 {
		return errors.New("That is too many ports for one server.")
	}
	used := map[string]bool{}
	for i := range rules {
		r := &rules[i]
		r.Note = clipText(r.Note, 40)
		if r.To == 0 {
			r.To = r.Port
		}
		if r.Proto != "tcp" && r.Proto != "udp" && r.Proto != "both" {
			return errors.New("Choose TCP, UDP or both.")
		}
		if err := checkPortNumber(cfg, r.Port); err != nil {
			return err
		}
		if err := checkPortNumber(cfg, r.To); err != nil {
			return err
		}
		for _, p := range r.protos() {
			k := p + strconv.Itoa(r.Port)
			if used[k] {
				return fmt.Errorf("Port %d is in the list twice.", r.Port)
			}
			used[k] = true
		}
		if o := portOwner(servers, r.Proto, r.Port, func(s *ServerConfig, rule int) bool { return s.ID == id && rule >= 0 }); o != "" {
			return portTaken(r.Port, o)
		}
	}
	return nil
}

// firewallExtras is what the rules need beyond the servers' ports.
type firewallExtras struct {
	gameUID   int  // the game account, kept off the web page; -1 if unknown
	tailscale bool // Tailscale is set up, so peers may reach it directly
	sftp      bool // SFTP is on: its port opens, and the router never forwards it
	// The servers whose game is running now. Only they get their web map's
	// and voice chat's ports, so nothing answers there while they're off.
	running map[string]bool
}

// tailscalePort is where tailscaled listens for peers. Open, it lets them
// connect directly instead of through Tailscale's relays, which adds lag.
const tailscalePort = 41641

// firewallRules uses numbers for ping (1 and 58), because the image has no
// /etc/protocols to look the names up in.
func firewallRules(cfg Config, servers []*ServerConfig, x firewallExtras) string {
	open := map[string]map[int]bool{"tcp": {}, "udp": {}}
	for _, p := range cfg.webPorts() {
		open["tcp"][p] = true
	}
	if x.tailscale {
		open["udp"][tailscalePort] = true
	}
	if x.sftp {
		open["tcp"][sftpPort] = true
	}
	var redirects []string
	for _, s := range servers {
		open["tcp"][s.Port] = true
		open["udp"][s.Port] = true // the game's query protocol uses the same number
		for _, r := range s.Ports {
			for _, p := range r.protos() {
				if r.To == r.Port {
					open[p][r.Port] = true
				} else {
					redirects = append(redirects, fmt.Sprintf("\t\t%s dport %d redirect to :%d\n", p, r.Port, r.To))
				}
			}
		}
		if x.running[s.ID] {
			if p := s.webMap(); p > 0 && !reservedPort(cfg, p) {
				open["tcp"][p] = true
			}
			if p := s.voice(); p > 0 && !reservedPort(cfg, p) {
				open["udp"][p] = true
			}
		}
	}
	set := func(m map[int]bool) string {
		var l []int
		for p := range m {
			l = append(l, p)
		}
		sort.Ints(l)
		return strings.Trim(strings.ReplaceAll(fmt.Sprint(l), " ", ", "), "[]")
	}
	sort.Strings(redirects)
	var b strings.Builder
	b.WriteString("table inet basalt\ndelete table inet basalt\ntable inet basalt {\n")
	b.WriteString("\tchain arriving {\n\t\ttype nat hook prerouting priority dstnat; policy accept;\n" + strings.Join(redirects, "") + "\t}\n")
	b.WriteString("\tchain input {\n\t\ttype filter hook input priority filter; policy drop;\n" +
		"\t\tct state established,related accept\n\t\tct state invalid drop\n\t\tiif lo accept\n\t\tct status dnat accept\n" +
		"\t\tmeta l4proto { 1, 58 } accept\n\t\tudp dport { 68, 546, 5353 } accept\n" +
		"\t\ttcp dport { " + set(open["tcp"]) + " } accept\n")
	if len(open["udp"]) > 0 {
		b.WriteString("\t\tudp dport { " + set(open["udp"]) + " } accept\n")
	}
	b.WriteString("\t}\n")
	// A plugin runs as the game account. It has no business with the web page
	// on this machine, at any of its addresses, so it can't guess passwords there.
	if x.gameUID > 0 {
		web := map[int]bool{sftpPort: true} // nor with SFTP, to guess passwords there
		for _, p := range cfg.webPorts() {
			web[p] = true
		}
		fmt.Fprintf(&b, "\tchain leaving {\n\t\ttype filter hook output priority filter; policy accept;\n"+
			"\t\tmeta skuid %d tcp dport { %s } fib daddr type local reject with tcp reset\n\t}\n", x.gameUID, set(web))
	}
	b.WriteString("}\n")
	return b.String()
}

// applyFirewall replaces all rules in one step, so there is no moment where
// the box is open or where existing players are cut off.
func applyFirewall(cfg Config, rules string) error {
	if cfg.Dev {
		return nil
	}
	c := exec.Command("nft", "-f", "-")
	c.Stdin = strings.NewReader(rules)
	if out, err := c.CombinedOutput(); err != nil {
		log.Printf("firewall: %v: %s", err, bytes.TrimSpace(out))
		return errors.New("The firewall could not be updated.")
	}
	return nil
}

// guardFirewall puts the rules back if anything ever removes them, and keeps
// trying if they could not be set. The panel shows a warning in the meantime.
func (m *Manager) guardFirewall(ctx context.Context) {
	if m.cfg.Dev {
		return
	}
	for {
		out, err := exec.Command("nft", "list", "chain", "inet", "basalt", "input").Output()
		ok := err == nil && bytes.Contains(out, []byte("policy drop"))
		if !ok {
			log.Print("firewall rules are missing, setting them again")
			ok = m.refreshFirewall() == nil
		} else if m.firewallStale() {
			// Something changed without a refresh, such as a web map
			// deleted on the Mods tab, whose port should close.
			ok = m.refreshFirewall() == nil
		}
		m.firewallDown.Store(!ok)
		select {
		case <-ctx.Done():
			return
		case <-time.After(15 * time.Second):
		}
	}
}

// ---- What a server is actually listening on ------------------------------

type Listener struct {
	Proto string `json:"proto"`
	Port  int    `json:"port"`
}

// listeners finds the ports a process accepts connections on from elsewhere.
func listeners(pid int) []Listener {
	proc := filepath.Join("/proc", strconv.Itoa(pid))
	mine := map[string]bool{}
	fds, _ := os.ReadDir(filepath.Join(proc, "fd"))
	for _, fd := range fds {
		if l, err := os.Readlink(filepath.Join(proc, "fd", fd.Name())); err == nil && strings.HasPrefix(l, "socket:[") {
			mine[strings.Trim(l, "socket:[]")] = true
		}
	}
	seen := map[Listener]bool{}
	out := []Listener{}
	for _, t := range []string{"tcp", "tcp6", "udp", "udp6"} {
		b, _ := os.ReadFile(filepath.Join(proc, "net", t))
		for _, line := range strings.Split(string(b), "\n")[1:] {
			f := strings.Fields(line)
			if len(f) < 10 || !mine[f[9]] {
				continue
			}
			l, ok := parseSocket(t, f[1], f[3])
			if ok && !seen[l] {
				seen[l] = true
				out = append(out, l)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Port < out[j].Port })
	return out
}

// parseSocket reads one row of /proc/net/tcp or udp.
func parseSocket(table, local, state string) (Listener, bool) {
	addr, portHex, _ := strings.Cut(local, ":")
	port, err := strconv.ParseInt(portHex, 16, 32)
	if err != nil {
		return Listener{}, false
	}
	proto := strings.TrimSuffix(table, "6")
	if proto == "tcp" && state != "0A" { // LISTEN
		return Listener{}, false
	}
	// A UDP socket has no listening state. High numbers are nearly always the
	// short-lived local end of an outgoing request.
	if proto == "udp" && (state != "07" || port >= 32768) {
		return Listener{}, false
	}
	b, _ := hex.DecodeString(addr)
	for i := 0; i+4 <= len(b); i += 4 { // stored as little-endian words
		b[i], b[i+1], b[i+2], b[i+3] = b[i+3], b[i+2], b[i+1], b[i]
	}
	if net.IP(b).IsLoopback() {
		return Listener{}, false
	}
	return Listener{proto, int(port)}, true
}

// handled reports whether a port is already open, or reached by a redirect.
func handled(rules []PortRule, l Listener) bool {
	for _, r := range rules {
		for _, p := range r.protos() {
			if p == l.Proto && r.To == l.Port {
				return true
			}
		}
	}
	return false
}
