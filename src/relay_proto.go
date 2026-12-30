package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"net"
	"regexp"
	"strings"
	"time"
)

// BasaltOS Relay lets players reach a home server without touching the
// router. The box keeps one connection open to the relay; when a player
// arrives, the relay asks the box for a fresh connection and joins the two.
// Players find their server by name, which Minecraft sends in its first
// packet, so one public address serves every box.

const relayProtocol = 1

// relayMsg is one line of JSON on the control connection, in either direction.
type relayMsg struct {
	Op      string `json:"op"`                // hello, ready, open, data, ping, pong, notice, error, rename, renamed, bedrock, refuse, release, released
	Version int    `json:"version,omitempty"` // hello
	Token   string `json:"token,omitempty"`   // hello, data, release; ready when a new one was made
	Want    string `json:"want,omitempty"`    // hello from BasaltOS 0.3.0, which the relay now ignores
	Ask     string `json:"ask,omitempty"`     // hello: the address the person chose, if any
	Name    string `json:"name,omitempty"`    // ready, renamed; rename: the address wanted, or empty for a random one
	Host    string `json:"host,omitempty"`    // ready, renamed: what players type
	ID      string `json:"id,omitempty"`      // open, data
	Message string `json:"message,omitempty"` // notice, error; ready and renamed: why the address asked for wasn't given
	Players int    `json:"players,omitempty"` // ready: the limit at once
	MonthMB int64  `json:"monthMB,omitempty"` // ready: the monthly limit
	UsedMB  int64  `json:"usedMB,omitempty"`  // ready
	// Bedrock players, added later: a box that doesn't send them is a box
	// from before, and a relay that doesn't answer them is one from before.
	Bedrock bool   `json:"bedrock,omitempty"` // hello: let Bedrock players in too
	UDPPort int    `json:"udpPort,omitempty"` // ready: the relay's port for them
	Kind    string `json:"kind,omitempty"`    // open: "udp" for a Bedrock player
	Motd    string `json:"motd,omitempty"`    // bedrock: the game's list entry
	// Players' addresses, added later still. An old box ignores them and
	// never refuses anyone; an old relay sends none, so nobody is refused.
	Addr string `json:"addr,omitempty"` // open: the player's address and port
	Join bool   `json:"join,omitempty"` // open: joining, not just looking at the server list
}

// checkRelayName says what is wrong with an address a person chose, in
// words for the web page. Short on purpose: it is typed into Minecraft.
func checkRelayName(n string) error {
	switch {
	case len(n) < 3 || len(n) > 20:
		return errors.New("An address needs 3 to 20 characters.")
	case !relayNameRe.MatchString(n):
		return errors.New("Use only lowercase letters, numbers and single dashes, starting and ending with a letter or number.")
	case relayReserved[n]:
		return errors.New("That address is reserved. Choose another.")
	}
	return nil
}

var relayNameRe = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

// Names that would look like they belong to the project, or to someone else.
var relayReserved = map[string]bool{"relay": true, "play": true, "www": true, "api": true, "admin": true, "mail": true,
	"basalt": true, "basaltos": true, "official": true, "support": true, "help": true, "status": true, "staff": true,
	"minecraft": true, "mojang": true, "microsoft": true, "hypixel": true, "test": true, "localhost": true}

// relayConn reads and writes relayMsgs with a limit on line length, so a
// misbehaving peer can't make the other side hold an endless line.
type relayConn struct {
	c net.Conn
	r *bufio.Reader
}

func newRelayConn(c net.Conn) *relayConn { return &relayConn{c: c, r: bufio.NewReaderSize(c, 4096)} }

func (rc *relayConn) send(m relayMsg) error {
	b, _ := json.Marshal(m)
	_ = rc.c.SetWriteDeadline(time.Now().Add(15 * time.Second))
	_, err := rc.c.Write(append(b, '\n'))
	return err
}

func (rc *relayConn) recv(timeout time.Duration) (relayMsg, error) {
	var m relayMsg
	_ = rc.c.SetReadDeadline(time.Now().Add(timeout))
	line, err := rc.r.ReadSlice('\n')
	if err != nil {
		if errors.Is(err, bufio.ErrBufferFull) {
			return m, errors.New("message too long")
		}
		return m, err
	}
	err = json.Unmarshal(line, &m)
	return m, err
}

// ---- Minecraft's first packet ---------------------------------------------

// mcHandshake is what a Minecraft client says first: which server it wants and
// whether it is asking for the server list entry (1) or joining (2, 3).
type mcHandshake struct {
	Protocol int
	Host     string
	Next     int
	raw      []byte // the bytes read, to hand on to the server unchanged
}

var errNotMinecraft = errors.New("not a Minecraft connection")

func readVarint(r io.ByteReader) (int, error) {
	var v uint32
	for i := 0; i < 5; i++ {
		b, err := r.ReadByte()
		if err != nil {
			return 0, err
		}
		v |= uint32(b&0x7f) << (7 * i)
		if b&0x80 == 0 {
			return int(int32(v)), nil
		}
	}
	return 0, errNotMinecraft
}

func appendVarint(b []byte, v int) []byte {
	u := uint32(v)
	for u >= 0x80 {
		b = append(b, byte(u)|0x80)
		u >>= 7
	}
	return append(b, byte(u))
}

// recorder keeps every byte read through it.
type recorder struct {
	r   *bufio.Reader
	got []byte
}

func (rec *recorder) ReadByte() (byte, error) {
	b, err := rec.r.ReadByte()
	if err == nil {
		rec.got = append(rec.got, b)
	}
	return b, err
}

// readHandshake reads the first packet and refuses anything that isn't a
// Minecraft handshake, so the relay can't be used as a general tunnel.
func readHandshake(r *bufio.Reader) (*mcHandshake, error) {
	rec := &recorder{r: r}
	n, err := readVarint(rec)
	if err != nil || n < 7 || n > 300 {
		return nil, errNotMinecraft
	}
	body := make([]byte, n)
	if _, err := io.ReadFull(r, body); err != nil {
		return nil, errNotMinecraft
	}
	rec.got = append(rec.got, body...)
	br := &recorder{r: bufio.NewReader(strings.NewReader(string(body)))}
	if id, err := readVarint(br); err != nil || id != 0 {
		return nil, errNotMinecraft
	}
	h := &mcHandshake{}
	if h.Protocol, err = readVarint(br); err != nil {
		return nil, errNotMinecraft
	}
	l, err := readVarint(br)
	if err != nil || l < 1 || l > 255 {
		return nil, errNotMinecraft
	}
	host := make([]byte, l)
	if _, err := io.ReadFull(br.r, host); err != nil {
		return nil, errNotMinecraft
	}
	var port [2]byte
	if _, err := io.ReadFull(br.r, port[:]); err != nil {
		return nil, errNotMinecraft
	}
	if h.Next, err = readVarint(br); err != nil || h.Next < 1 || h.Next > 3 {
		return nil, errNotMinecraft
	}
	// Forge adds "\0FML..." after the name, and some clients a trailing dot.
	name, _, _ := strings.Cut(string(host), "\x00")
	h.Host = strings.TrimSuffix(strings.ToLower(name), ".")
	h.raw = rec.got
	return h, nil
}

// ---- What players see when a server can't be reached -----------------------

func mcPacket(id int, data []byte) []byte {
	body := appendVarint(nil, id)
	body = append(body, data...)
	return append(appendVarint(nil, len(body)), body...)
}

func mcString(s string) []byte {
	return append(appendVarint(nil, len(s)), s...)
}

// answerUnreachable replies in Minecraft's own terms: a server list entry
// that explains, or a message on the disconnect screen.
func answerUnreachable(c net.Conn, r *bufio.Reader, h *mcHandshake, why string) {
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	text, _ := json.Marshal(map[string]string{"text": why})
	if h.Next != 1 {
		_, _ = c.Write(mcPacket(0, mcString(string(text)))) // login disconnect
		return
	}
	// The client asks for the status, then pings; answer both.
	if _, err := readVarint(r); err != nil {
		return
	}
	if _, err := readVarint(r); err != nil {
		return
	}
	status, _ := json.Marshal(map[string]any{
		"version":     map[string]any{"name": "BasaltOS Relay", "protocol": -1},
		"players":     map[string]int{"max": 0, "online": 0},
		"description": map[string]string{"text": why},
	})
	if _, err := c.Write(mcPacket(0, mcString(string(status)))); err != nil {
		return
	}
	n, err := readVarint(r)
	if err != nil || n != 9 {
		return
	}
	ping := make([]byte, 9)
	if _, err := io.ReadFull(r, ping); err == nil && ping[0] == 1 {
		_, _ = c.Write(mcPacket(1, ping[1:]))
	}
}

// splice copies both ways until either side closes, counting what passed.
func splice(a, b net.Conn, count func(n int64)) {
	done := make(chan struct{}, 2)
	pipe := func(dst, src net.Conn) {
		buf := make([]byte, 32<<10)
		for {
			n, err := src.Read(buf)
			if n > 0 {
				if count != nil {
					count(int64(n))
				}
				if _, werr := dst.Write(buf[:n]); werr != nil {
					break
				}
			}
			if err != nil {
				break
			}
		}
		// Closing both ends ends the other direction too.
		a.Close()
		b.Close()
		done <- struct{}{}
	}
	go pipe(a, b)
	go pipe(b, a)
	<-done
	<-done
}
