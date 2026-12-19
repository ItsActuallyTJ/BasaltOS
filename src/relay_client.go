package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"strconv"
	"sync"
	"time"
)

// The BasaltOS side of the relay: while a server set to use it runs, keep a
// connection to the relay, and open a fresh one for each player it sends.

const defaultRelay = "relay.basaltos.app:7443"

type relayWant struct {
	port  int
	name  string // the server's own name, to start a new address with
	token string // empty until the relay has given this server one
}

type relayState struct {
	cancel  context.CancelFunc
	port    int
	address string
	problem string
	notice  string
}

type Relays struct {
	wanted func() map[string]relayWant
	save   func(id, token, name string) error // keeps the token the relay gave
	addr   string
	// dial reaches the relay; dialLocal reaches a game server on this machine.
	dial      func(ctx context.Context) (net.Conn, error)
	dialLocal func(ctx context.Context, port int) (net.Conn, error)
	retry     time.Duration // first wait after losing the relay

	mu   sync.Mutex
	runs map[string]*relayState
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
	return r
}

func (r *Relays) view(id string) *InternetView {
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.runs[id]
	if st == nil {
		return nil
	}
	return &InternetView{Address: st.address, Problem: st.problem, Notice: st.notice, Waiting: st.address == "" && st.problem == ""}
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
		if w, ok := want[id]; !ok || w.port != st.port {
			st.cancel()
			delete(r.runs, id)
		}
	}
	for id, w := range want {
		if r.runs[id] != nil {
			continue
		}
		c, cancel := context.WithCancel(ctx)
		r.runs[id] = &relayState{cancel: cancel, port: w.port}
		go r.keep(c, id, w)
	}
}

// keep holds one server's connection to the relay, reconnecting with a
// growing wait when it drops.
func (r *Relays) keep(ctx context.Context, id string, w relayWant) {
	wait := r.retry
	for ctx.Err() == nil {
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
	go func() { <-ctx.Done(); c.Close() }()
	rc := newRelayConn(c)
	if err := rc.send(relayMsg{Op: "hello", Version: relayProtocol, Token: w.token, Want: w.name}); err != nil {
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
		if err := r.save(id, m.Token, m.Name); err != nil {
			log.Printf("relay: saving the address: %v", err)
		}
	}
	r.set(id, func(st *relayState) {
		st.address, st.problem = m.Host, ""
		st.notice = fmt.Sprintf("Free relay: up to %d players at once and %d GB a month. %d MB used this month.", m.Players, m.MonthMB/1000, m.UsedMB)
	})
	var wmu sync.Mutex
	for {
		m, err := rc.recv(2 * time.Minute) // the relay pings every 30 seconds
		if err != nil {
			return err
		}
		switch m.Op {
		case "ping":
			wmu.Lock()
			err = rc.send(relayMsg{Op: "pong"})
			wmu.Unlock()
			if err != nil {
				return err
			}
		case "open":
			go r.player(ctx, m.ID, w.token, w.port)
		case "notice":
			r.set(id, func(st *relayState) { st.notice = m.Message })
		}
	}
}

// player opens a fresh connection to the relay for one player and joins it
// to the game server.
func (r *Relays) player(ctx context.Context, playerID, token string, port int) {
	dctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	game, err := r.dialLocal(dctx, port)
	if err != nil {
		return // the relay tells the player the server didn't answer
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
	splice(&bufferedConn{Conn: c, r: rc.r}, game, nil)
}
