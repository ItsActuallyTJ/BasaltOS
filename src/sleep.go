package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// A server set to sleep stops once nobody has been on for a while, which
// frees its memory for the others. While it sleeps, basaltd answers on its
// game port itself: players still see it in their server list, marked as
// sleeping, and joining starts it. Only the empty timer puts a server to
// sleep; stopping it from the page is an ordinary stop.
//
// The port is open to the world, so the answering side speaks as little of
// the protocol as it can: a handshake, the server list reply and its ping,
// and a login, which is turned away with a message once the server starts.
// Anything else, and anything too big or too slow, is dropped. Bedrock
// players come in over UDP through Geyser, which isn't running, so they
// can't wake it.

var sleepChoices = []int{5, 10, 15, 30, 60} // minutes, for the page

const (
	sleepEvery     = 30 * time.Second
	wakeDeadline   = 5 * time.Second // for one connection, start to finish
	wakePacketMax  = 2048            // a handshake or a login start is far smaller
	wakeConnsAtMax = 16              // answered at once; more are dropped
	wakeIconMax    = 24 << 10        // so the reply stays under the game's size for it
)

// sleepCard is what the server list shows while it sleeps, read from the
// server's own files as it goes to sleep.
type sleepCard struct {
	motd    string
	icon    string // data: URL, or empty
	max     int
	version string
}

type waker struct {
	ln    net.Listener
	port  int
	done  chan struct{}
	conns chan struct{}
	card  sleepCard
}

// sleepRun puts servers to sleep once they've been empty long enough.
func (m *Manager) sleepRun(ctx context.Context) {
	t := time.NewTicker(sleepEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			m.sleepCheck(time.Now())
		}
	}
}

func (m *Manager) sleepCheck(now time.Time) {
	for _, s := range m.store.view().Servers {
		l := m.get(s.ID)
		if l == nil {
			continue
		}
		l.mu.Lock()
		// A waker that no longer matches the settings goes: the setting was
		// turned off, or the port changed.
		if l.waker != nil && (s.SleepMinutes == 0 || s.Port != l.waker.port) {
			w := l.waker
			l.waker, l.sleeping = nil, false
			l.mu.Unlock()
			w.close()
			continue
		}
		preparing := l.prep != nil && (l.prep.State == "running" || l.prep.State == "starting")
		empty := l.status == Running && l.players != nil && l.players.Online == 0 && !preparing
		switch {
		case s.SleepMinutes == 0 || !empty:
			l.emptySince = time.Time{}
		case l.emptySince.IsZero():
			l.emptySince = now
		case now.Sub(l.emptySince) >= time.Duration(s.SleepMinutes)*time.Minute:
			l.emptySince = time.Time{}
			go func(id string, minutes int) {
				sleep := m.sleepNow
				if sleep == nil {
					sleep = m.sleep
				}
				if err := sleep(id, minutes); err != nil {
					log.Printf("sleep %s: %v", id, err)
				}
			}(s.ID, s.SleepMinutes)
		}
		l.mu.Unlock()
	}
}

// sleep stops an empty server and starts answering for it.
func (m *Manager) sleep(id string, minutes int) error {
	if m.busy != nil && m.busy() { // a backup or restore; the next check tries again
		return nil
	}
	s, l := m.store.server(id), m.get(id)
	if s == nil || l == nil {
		return errors.New("gone")
	}
	card := m.readCard(s)
	l.mu.Lock()
	l.sleeping = true
	l.mu.Unlock()
	l.addLine(fmt.Sprintf("[BasaltOS] Nobody has been on for %d minutes, so the server is going to sleep. It wakes when someone joins.", minutes))
	if err := m.stop(id, true); err != nil {
		l.mu.Lock()
		l.sleeping = false
		l.mu.Unlock()
		return err
	}
	// stop returns once the game has exited; its status settles just after.
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end) && l.state().alive(); time.Sleep(50 * time.Millisecond) {
	}
	return m.listenAsleep(id, l, s.Port, card)
}

// readCard reads what the server list should show, from a folder plugins
// can write to, so through ServerFiles and with limits.
func (m *Manager) readCard(s *ServerConfig) sleepCard {
	c := sleepCard{max: 20, version: s.Version}
	f, err := openFiles(m.cfg, s.ID)
	if err != nil {
		return c
	}
	defer f.Close()
	g := f.gameSettings()
	c.motd, c.max = firstLine(g.MOTD), g.MaxPlayers
	if h, info, err := f.openRegular(iconFile); err == nil {
		if info.Size() <= wakeIconMax {
			b, _ := io.ReadAll(io.LimitReader(h, wakeIconMax))
			if bytes.HasPrefix(b, []byte("\x89PNG\r\n\x1a\n")) {
				c.icon = "data:image/png;base64," + base64.StdEncoding.EncodeToString(b)
			}
		}
		h.Close()
	}
	return c
}

func firstLine(s string) string {
	s, _, _ = strings.Cut(strings.ReplaceAll(s, `\n`, "\n"), "\n")
	return clipText(s, 60)
}

func (m *Manager) listenAsleep(id string, l *Live, port int, card sleepCard) error {
	ln, err := net.Listen("tcp", ":"+strconv.Itoa(port))
	if err != nil {
		l.mu.Lock()
		l.sleeping = false
		l.mu.Unlock()
		l.addLine("[BasaltOS] It stays stopped: something else is using port " + strconv.Itoa(port) + ", so joining can't wake it.")
		return err
	}
	w := &waker{ln: ln, port: port, done: make(chan struct{}), conns: make(chan struct{}, wakeConnsAtMax), card: card}
	l.mu.Lock()
	if !l.sleeping || l.status.alive() || l.waker != nil { // woken or stopped meanwhile
		l.mu.Unlock()
		ln.Close()
		return nil
	}
	l.waker = w
	l.mu.Unlock()
	go w.serve(func(addr string) error { return m.wakeUp(id, addr) })
	return nil
}

// endSleep stops answering for a server. It's safe to call on any server.
func (l *Live) endSleep() {
	l.mu.Lock()
	w := l.waker
	l.waker, l.sleeping = nil, false
	l.mu.Unlock()
	if w != nil {
		w.close()
	}
}

// close stops accepting. Connections already in hand finish on their own;
// they don't hold the port, so the game can take it at once.
func (w *waker) close() {
	w.ln.Close()
	<-w.done
}

// wakeUp starts a sleeping server because someone joined. If it can't
// start, it goes back to sleep, so it still answers.
func (m *Manager) wakeUp(id, who string) error {
	l := m.get(id)
	if l == nil {
		return errors.New("That server no longer exists.")
	}
	l.mu.Lock()
	w := l.waker
	l.mu.Unlock()
	if w == nil {
		return nil // already waking
	}
	l.addLine("[BasaltOS] Someone joined from " + who + ", so the server is waking up")
	start := m.wakeStart
	if start == nil {
		start = m.start
	}
	err := start(id) // start ends the sleep before the game takes the port
	if err != nil {
		l.addLine("[BasaltOS] It couldn't wake: " + err.Error())
		if s := m.store.server(id); s != nil && s.SleepMinutes > 0 && !l.state().alive() {
			l.mu.Lock()
			l.sleeping = true
			l.mu.Unlock()
			_ = m.listenAsleep(id, l, s.Port, w.card)
		}
	}
	return err
}

func (w *waker) serve(wake func(addr string) error) {
	defer close(w.done)
	for {
		c, err := w.ln.Accept()
		if err != nil {
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				continue
			}
			return
		}
		select {
		case w.conns <- struct{}{}:
			go func() {
				defer func() { <-w.conns }()
				w.answer(c, wake)
			}()
		default:
			c.Close() // too many at once
		}
	}
}

// proxyV2 starts a PROXY protocol v2 header, which the relay adds for a
// server that asks for players' addresses.
var proxyV2 = []byte("\r\n\r\n\x00\r\nQUIT\n")

func (w *waker) answer(c net.Conn, wake func(addr string) error) {
	defer c.Close()
	c.SetDeadline(time.Now().Add(wakeDeadline))
	r := bufio.NewReaderSize(c, 512)
	who := c.RemoteAddr().String()
	if head, err := r.Peek(len(proxyV2)); err == nil && bytes.Equal(head, proxyV2) {
		var h [16]byte
		if _, err := io.ReadFull(r, h[:]); err != nil {
			return
		}
		n := int(binary.BigEndian.Uint16(h[14:]))
		if n > 512 {
			return
		}
		if _, err := r.Discard(n); err != nil {
			return
		}
		who = "the relay"
	}
	hs, err := readPacket(r)
	if err != nil {
		return
	}
	proto, next, ok := parseHandshake(hs)
	if !ok {
		return
	}
	switch next {
	case 1: // the server list
		req, err := readPacket(r)
		if err != nil || !bytes.Equal(req, []byte{0}) {
			return
		}
		if _, err := c.Write(w.statusReply(proto)); err != nil {
			return
		}
		ping, err := readPacket(r)
		if err != nil || len(ping) != 9 || ping[0] != 1 {
			return
		}
		c.Write(packet(ping)) // the same eight bytes back
	case 2, 3: // a login, or a transfer from another server
		start, err := readPacket(r)
		if err != nil || len(start) < 2 || start[0] != 0 || !loginName(start[1:]) {
			return
		}
		why := "The server was asleep and is starting now. Join again in a minute."
		result := make(chan error, 1)
		go func() { result <- wake(who) }()
		select {
		case err := <-result:
			if err != nil {
				why = "The server is asleep and couldn't start: " + err.Error()
			}
		case <-time.After(3 * time.Second): // still starting, which is fine
		}
		c.Write(disconnect(why))
	}
}

// readPacket reads one length-prefixed packet, refusing anything larger
// than a handshake or a login start could be.
func readPacket(r *bufio.Reader) ([]byte, error) {
	n, err := readVarInt(r)
	if err != nil {
		return nil, err
	}
	if n < 1 || n > wakePacketMax {
		return nil, errors.New("packet size")
	}
	b := make([]byte, n)
	_, err = io.ReadFull(r, b)
	return b, err
}

// parseHandshake reads the client's protocol number and what it wants next.
func parseHandshake(b []byte) (proto int32, next int32, ok bool) {
	r := bytes.NewReader(b)
	id, err := readVarInt(r)
	if err != nil || id != 0 {
		return 0, 0, false
	}
	if proto, err = readVarInt(r); err != nil {
		return 0, 0, false
	}
	n, err := readVarInt(r) // the address the player typed
	if err != nil || n < 0 || n > 255*4 || int64(n) > int64(r.Len()) {
		return 0, 0, false
	}
	r.Seek(int64(n)+2, io.SeekCurrent) // and its port
	if next, err = readVarInt(r); err != nil || next < 1 || next > 3 {
		return 0, 0, false
	}
	return proto, next, true
}

// loginName checks a login start begins with a name a player could have.
func loginName(b []byte) bool {
	r := bytes.NewReader(b)
	n, err := readVarInt(r)
	if err != nil || n < 3 || n > 16 || int(n) > r.Len() {
		return false
	}
	name := make([]byte, n)
	r.Read(name)
	for _, c := range name {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_') {
			return false
		}
	}
	return true
}

func writeString(b *bytes.Buffer, s string) {
	writeVarInt(b, int32(len(s)))
	b.WriteString(s)
}

func (w *waker) statusReply(proto int32) []byte {
	motd := w.card.motd
	if motd != "" {
		motd += "\n"
	}
	reply := map[string]any{
		// The player's own protocol number, so the list doesn't call it a
		// different version just because it's asleep.
		"version":     map[string]any{"name": w.card.version, "protocol": proto},
		"players":     map[string]any{"max": w.card.max, "online": 0},
		"description": map[string]any{"text": motd + "§7Sleeping. Join to wake it."},
	}
	if w.card.icon != "" {
		reply["favicon"] = w.card.icon
	}
	j, _ := json.Marshal(reply)
	var b bytes.Buffer
	b.WriteByte(0)
	writeString(&b, string(j))
	return packet(b.Bytes())
}

func disconnect(text string) []byte {
	j, _ := json.Marshal(map[string]string{"text": text})
	var b bytes.Buffer
	b.WriteByte(0)
	writeString(&b, string(j))
	return packet(b.Bytes())
}

func (a *App) sleepRoutes(mux *http.ServeMux) {
	mux.HandleFunc("PUT /api/servers/{id}/sleep", a.withServer(func(w http.ResponseWriter, r *http.Request, s *ServerConfig) {
		var req struct {
			Minutes int `json:"minutes"`
		}
		if !readBody(w, r, &req) {
			return
		}
		ok := req.Minutes == 0
		for _, c := range sleepChoices {
			ok = ok || req.Minutes == c
		}
		if !ok {
			replyErr(w, 400, errors.New("Choose how long the server waits before it sleeps."))
			return
		}
		err := a.mgr.store.updateServer(s.ID, func(c *ServerConfig) { c.SleepMinutes = req.Minutes })
		if err == nil && req.Minutes == 0 {
			if l := a.mgr.get(s.ID); l != nil {
				l.endSleep()
			}
		}
		done(w, err)
	}))
}
