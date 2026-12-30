package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/ssh"
)

// SFTP for file clients such as FileZilla and WinSCP. The SSH server lives
// inside basaltd, so people sign in with their own BasaltOS name and see only
// the servers they may use on the Files tab. It carries SFTP and nothing
// else: no shell, no commands, no port forwarding. It's off until an owner
// turns it on, answers only on the home network and Tailscale (the router is
// never asked to forward it), and signing in with the BasaltOS password is a
// separate choice, off by default, since keys can't be guessed.

const sftpPort = 2222

// SFTPSettings are an owner's choices on the System page.
type SFTPSettings struct {
	On        bool `json:"on,omitempty"`
	Passwords bool `json:"passwords,omitempty"` // sign in with the BasaltOS password, not only a key
}

// SSHKey is a public key a person added on their Account page.
type SSHKey struct {
	Key   string    `json:"key"`   // the public key, as in authorized_keys
	Name  string    `json:"name"`  // its comment, to tell keys apart
	Added time.Time `json:"added"` // when it was added
}

const (
	sshMaxSessions   = 8
	sshMaxPerAddress = 3
	sshIdle          = 15 * time.Minute
	sshMaxKeys       = 10
)

// sshHandshake is how long a connection has to sign in. A variable so a
// test needn't wait half a minute.
var sshHandshake = 30 * time.Second

type SFTPServer struct {
	a    *App
	mu   sync.Mutex
	ln   net.Listener
	conn map[net.Conn]string // open connections, by address
	kmu  sync.Mutex          // guards key, which connections ask for at once
	key  ssh.Signer
	news map[string][]time.Time
	// listen is net.Listen; tests use a local port.
	listen func(network, addr string) (net.Listener, error)
	addr   string
}

func newSFTPServer(a *App) *SFTPServer {
	addr := fmt.Sprintf(":%d", sftpPort)
	if a.cfg.Dev {
		addr = fmt.Sprintf("127.0.0.1:%d", sftpPort)
		if v := os.Getenv("BASALT_LISTEN_SFTP"); v != "" {
			addr = v
		}
	}
	return &SFTPServer{a: a, conn: map[net.Conn]string{}, news: map[string][]time.Time{}, listen: net.Listen, addr: addr}
}

// hostKey is made once and kept with the settings, so clients that trusted
// this machine keep trusting it after an update.
func (s *SFTPServer) hostKey() (ssh.Signer, error) {
	s.kmu.Lock()
	defer s.kmu.Unlock()
	if s.key != nil {
		return s.key, nil
	}
	p := filepath.Join(s.a.cfg.DataDir, "system", "ssh", "host_ed25519")
	if b, err := os.ReadFile(p); err == nil {
		k, err := ssh.ParsePrivateKey(b)
		if err != nil {
			return nil, fmt.Errorf("the SFTP host key is damaged: %w", err)
		}
		s.key = k
		return k, nil
	}
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	block, err := ssh.MarshalPrivateKey(priv, "basaltos")
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return nil, err
	}
	if err := writeFileAtomic(p, pem.EncodeToMemory(block), 0o600); err != nil {
		return nil, err
	}
	k, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		return nil, err
	}
	s.key = k
	return k, nil
}

func (s *SFTPServer) fingerprint() string {
	k, err := s.hostKey()
	if err != nil {
		return ""
	}
	return ssh.FingerprintSHA256(k.PublicKey())
}

// apply starts or stops the listener to match the settings.
func (s *SFTPServer) apply() error {
	on := readSetting(s.a.store, func(s *Settings) SFTPSettings { return s.SFTP }).On
	s.mu.Lock()
	defer s.mu.Unlock()
	if !on {
		if s.ln != nil {
			s.ln.Close()
			s.ln = nil
		}
		for c := range s.conn {
			c.Close()
		}
		return nil
	}
	if s.ln != nil {
		return nil
	}
	if _, err := s.hostKey(); err != nil {
		return err
	}
	ln, err := s.listen("tcp", s.addr)
	if err != nil {
		return fmt.Errorf("SFTP couldn't start on port %d: %w", sftpPort, err)
	}
	s.ln = ln
	go s.accept(ln)
	log.Printf("sftp: listening on %s", ln.Addr())
	return nil
}

// accept serves connections until the listener is closed. An error that
// passes, such as too many open files, only pauses it (acceptAll), so SFTP
// doesn't quietly stop while the page still shows it as on.
func (s *SFTPServer) accept(ln net.Listener) {
	acceptAll(ln, func(c net.Conn) {
		ip := networkOf(c.RemoteAddr().String())
		if !s.admit(c, ip) {
			c.Close()
			return
		}
		go func() {
			defer s.forget(c)
			s.serve(c, ip)
		}()
	})
}

// admit keeps a few connections at a time, and few new ones per minute from
// one address, so nobody can tie the machine up.
func (s *SFTPServer) admit(c net.Conn, ip string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	recent := s.news[ip][:0]
	for _, t := range s.news[ip] {
		if now.Sub(t) < time.Minute {
			recent = append(recent, t)
		}
	}
	for k, v := range s.news {
		if k != ip && (len(v) == 0 || now.Sub(v[len(v)-1]) > time.Minute) {
			delete(s.news, k)
		}
	}
	same := 0
	for _, a := range s.conn {
		if a == ip {
			same++
		}
	}
	if len(s.conn) >= sshMaxSessions || same >= sshMaxPerAddress || len(recent) >= 20 {
		s.news[ip] = recent
		return false
	}
	s.news[ip] = append(recent, now)
	s.conn[c] = ip
	return true
}

func (s *SFTPServer) forget(c net.Conn) {
	c.Close()
	s.mu.Lock()
	delete(s.conn, c)
	s.mu.Unlock()
}

// idleConn closes a connection nothing has crossed for a while, once someone
// has signed in. Until then the sign-in limit stands: pushing it back on
// every read let a connection that never signs in hold a place for the
// whole idle limit.
type idleConn struct {
	net.Conn
	signedIn *atomic.Bool
}

func (c idleConn) Read(b []byte) (int, error) {
	if c.signedIn.Load() {
		c.SetDeadline(time.Now().Add(sshIdle))
	}
	return c.Conn.Read(b)
}

func (c idleConn) Write(b []byte) (int, error) {
	if c.signedIn.Load() {
		c.SetDeadline(time.Now().Add(sshIdle))
	}
	return c.Conn.Write(b)
}

// person finds who a user name belongs to, the way the sign-in page does.
func (s *SFTPServer) person(name string) *User {
	name = strings.Join(strings.Fields(name), " ")
	// Only the one person is copied, not all the settings (#147).
	return readSetting(s.a.store, func(st *Settings) *User {
		for _, u := range st.People {
			if strings.EqualFold(u.Name, name) {
				return u
			}
		}
		return nil
	})
}

func (s *SFTPServer) config(ip string) (*ssh.ServerConfig, error) {
	key, err := s.hostKey()
	if err != nil {
		return nil, err
	}
	cfg := &ssh.ServerConfig{
		MaxAuthTries:  6,
		ServerVersion: "SSH-2.0-BasaltOS",
		PublicKeyCallback: func(m ssh.ConnMetadata, k ssh.PublicKey) (*ssh.Permissions, error) {
			u := s.person(m.User())
			if u == nil || !s.mayUse(u) {
				return nil, errors.New("no")
			}
			for _, have := range u.Keys {
				if pk, _, _, _, err := ssh.ParseAuthorizedKey([]byte(have.Key)); err == nil && bytes.Equal(pk.Marshal(), k.Marshal()) {
					return &ssh.Permissions{Extensions: map[string]string{"user": u.ID, "how": "a key", "key": have.Key}}, nil
				}
			}
			return nil, errors.New("no")
		},
		PasswordCallback: func(m ssh.ConnMetadata, pw []byte) (*ssh.Permissions, error) {
			if !readSetting(s.a.store, func(s *Settings) SFTPSettings { return s.SFTP }).Passwords {
				return nil, errors.New("passwords are off")
			}
			u := s.person(m.User())
			ok, err := s.a.auth.attemptFrom(ip, func() bool {
				if u == nil {
					dummyHash().matches(string(pw)) // take as long as a real check
					return false
				}
				return len(pw) <= 1000 && u.Password.matches(string(pw))
			})
			// A password alone would skip their second step, so they use a key.
			if ok && u.TwoFactor != nil {
				return nil, errors.New("no")
			}
			if err != nil || !ok || !s.mayUse(u) {
				return nil, errors.New("no")
			}
			return &ssh.Permissions{Extensions: map[string]string{"user": u.ID, "how": "a password"}}, nil
		},
	}
	cfg.AddHostKey(key)
	return cfg, nil
}

// mayUse says whether a person may use SFTP at all: the same people as the
// Files tab, which needs an admin.
func (s *SFTPServer) mayUse(u *User) bool {
	return u != nil && u.Password != nil && rank(u.Role) >= needAdmin
}

func (s *SFTPServer) serve(c net.Conn, ip string) {
	cfg, err := s.config(ip)
	if err != nil {
		log.Printf("sftp: %v", err)
		return
	}
	c.SetDeadline(time.Now().Add(sshHandshake))
	signedIn := new(atomic.Bool)
	conn, chans, reqs, err := ssh.NewServerConn(idleConn{c, signedIn}, cfg)
	if err != nil {
		return
	}
	defer conn.Close()
	signedIn.Store(true)
	c.SetDeadline(time.Now().Add(sshIdle))
	id, how := conn.Permissions.Extensions["user"], conn.Permissions.Extensions["how"]
	u := s.a.store.person(id)
	if u == nil {
		return
	}
	log.Printf("sftp: %s signed in with %s from %s", u.Name, how, ip)
	defer log.Printf("sftp: %s signed out", u.Name)
	go ssh.DiscardRequests(reqs) // port forwarding and the like are refused
	acc := &appAccess{a: s.a, id: id, password: how == "a password", key: conn.Permissions.Extensions["key"]}
	var wg sync.WaitGroup
	defer wg.Wait()
	for nc := range chans {
		if nc.ChannelType() != "session" {
			nc.Reject(ssh.Prohibited, "BasaltOS only offers SFTP")
			continue
		}
		ch, creqs, err := nc.Accept()
		if err != nil {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.session(ch, creqs, acc)
		}()
	}
}

// session waits for the client to ask for SFTP, and refuses a shell,
// commands and everything else.
func (s *SFTPServer) session(ch ssh.Channel, reqs <-chan *ssh.Request, acc sftpAccess) {
	defer ch.Close()
	started := false
	for req := range reqs {
		ok := !started && req.Type == "subsystem" && bytes.Equal(req.Payload, append([]byte{0, 0, 0, 4}, "sftp"...))
		if req.WantReply {
			req.Reply(ok, nil)
		}
		if !ok {
			if req.Type == "shell" || req.Type == "exec" {
				io.WriteString(ch.Stderr(), "BasaltOS only offers SFTP. Use a file client such as FileZilla or WinSCP.\r\n")
				ch.SendRequest("exit-status", false, []byte{0, 0, 0, 1})
				return
			}
			continue
		}
		started = true
		go func() {
			for r := range reqs {
				if r.WantReply {
					r.Reply(false, nil)
				}
			}
		}()
		err := serveSFTP(acc, ch, ch)
		status := byte(0)
		if err != nil {
			status = 1
		}
		ch.SendRequest("exit-status", false, []byte{0, 0, 0, status})
		return
	}
}

// appAccess answers a session's questions from the settings as they are now.
type appAccess struct {
	a        *App
	id       string
	password bool
	key      string // the key they signed in with, which they may remove
}

func (x *appAccess) person() *User {
	st := readSetting(x.a.store, func(s *Settings) SFTPSettings { return s.SFTP })
	if !st.On || (x.password && !st.Passwords) {
		return nil
	}
	u := x.a.store.person(x.id)
	if u == nil || rank(u.Role) < needAdmin || (x.key != "" && !slicesHasKey(u.Keys, x.key)) || (x.password && u.TwoFactor != nil) {
		return nil
	}
	return u
}

func (x *appAccess) servers() ([]string, bool) {
	u := x.person()
	if u == nil {
		return nil, false
	}
	// Checked afresh for every request, so a change on the People page
	// ends a session at once, but only the ids are copied out (#147).
	ids := readSetting(x.a.store, func(s *Settings) []string {
		var ids []string
		for _, c := range s.Servers {
			if mayUse(u, c) {
				ids = append(ids, c.ID)
			}
		}
		return ids
	})
	return ids, true
}

func (x *appAccess) open(id string) (*ServerFiles, error) {
	u := x.person()
	if u == nil || !readSetting(x.a.store, func(s *Settings) bool {
		for _, c := range s.Servers {
			if c.ID == id {
				return mayUse(u, c)
			}
		}
		return false
	}) {
		return nil, errSFTPDenied
	}
	return openFiles(x.a.cfg, id)
}

func (x *appAccess) dataDir() string { return x.a.cfg.DataDir }

// checkSSHKey reads a public key someone pasted. It keeps one key per entry,
// and turns away kinds too weak to trust.
func checkSSHKey(text string) (SSHKey, error) {
	text = strings.TrimSpace(text)
	if len(text) > 16<<10 || strings.ContainsAny(text, "\r\n") {
		return SSHKey{}, errors.New("Paste one public key, the single line from your .pub file.")
	}
	k, comment, opts, rest, err := ssh.ParseAuthorizedKey([]byte(text))
	if err != nil || len(rest) > 0 {
		return SSHKey{}, errors.New("That isn't a public key. It should start with ssh-ed25519, ecdsa-sha2 or ssh-rsa.")
	}
	if len(opts) > 0 {
		return SSHKey{}, errors.New("Paste the key without options in front of it.")
	}
	switch k.Type() {
	case ssh.KeyAlgoED25519, ssh.KeyAlgoECDSA256, ssh.KeyAlgoECDSA384, ssh.KeyAlgoECDSA521, ssh.KeyAlgoSKED25519, ssh.KeyAlgoSKECDSA256:
	case ssh.KeyAlgoRSA:
		if ck, ok := k.(ssh.CryptoPublicKey); ok {
			if r, ok := ck.CryptoPublicKey().(interface{ Size() int }); ok && r.Size()*8 < 2048 {
				return SSHKey{}, errors.New("That RSA key is too short. Make one of at least 3072 bits, or an ed25519 key.")
			}
		}
	default:
		return SSHKey{}, errors.New("BasaltOS doesn't take that kind of key. Use ed25519, ecdsa or RSA.")
	}
	comment = strings.Map(func(r rune) rune {
		if r < 32 || r == 127 {
			return -1
		}
		return r
	}, comment)
	if len(comment) > 100 {
		comment = comment[:100]
	}
	line := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(k)))
	if comment == "" {
		comment = ssh.FingerprintSHA256(k)
	}
	return SSHKey{Key: line, Name: comment, Added: time.Now().UTC()}, nil
}

type keyView struct {
	Name        string    `json:"name"`
	Fingerprint string    `json:"fingerprint"`
	Added       time.Time `json:"added"`
}

func keyViews(u *User) []keyView {
	out := []keyView{}
	for _, k := range u.Keys {
		fp := ""
		if pk, _, _, _, err := ssh.ParseAuthorizedKey([]byte(k.Key)); err == nil {
			fp = ssh.FingerprintSHA256(pk)
		}
		out = append(out, keyView{k.Name, fp, k.Added})
	}
	return out
}

// keysView is a person's keys, and whether SFTP is on with its port, so the
// Account page can show the command to sign in or say it's off.
func (a *App) keysView(u *User) map[string]any {
	st := readSetting(a.store, func(s *Settings) SFTPSettings { return s.SFTP })
	return map[string]any{"keys": keyViews(u), "allowed": a.sftp.mayUse(u), "on": st.On, "port": sftpPort, "fingerprint": a.sftp.fingerprint()}
}

func (a *App) sftpRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/sftp", a.protect(func(w http.ResponseWriter, r *http.Request) {
		st := readSetting(a.store, func(s *Settings) SFTPSettings { return s.SFTP })
		reply(w, 200, map[string]any{"on": st.On, "passwords": st.Passwords, "port": sftpPort, "fingerprint": a.sftp.fingerprint()})
	}))
	mux.HandleFunc("PUT /api/sftp", a.protect(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			On        *bool `json:"on"`
			Passwords *bool `json:"passwords"`
		}
		if !readBody(w, r, &req) {
			return
		}
		if err := a.store.update(func(s *Settings) {
			if req.On != nil {
				s.SFTP.On = *req.On
			}
			if req.Passwords != nil {
				s.SFTP.Passwords = *req.Passwords
			}
		}); err != nil {
			replyErr(w, 500, err)
			return
		}
		err := a.sftp.apply()
		if ferr := a.mgr.refreshFirewall(); err == nil {
			err = ferr
		}
		done(w, err)
	}))
	// Each person's own keys, from their Account page.
	mux.HandleFunc("GET /api/account/keys", a.protect(func(w http.ResponseWriter, r *http.Request) {
		u := a.store.person(currentUser(r).ID)
		if u == nil {
			replyErr(w, 403, errors.New("Sign in again."))
			return
		}
		reply(w, 200, a.keysView(u))
	}))
	mux.HandleFunc("POST /api/account/keys", a.protect(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Key string `json:"key"`
		}
		if !readBody(w, r, &req) {
			return
		}
		k, err := checkSSHKey(req.Key)
		if err != nil {
			replyErr(w, 400, err)
			return
		}
		id := currentUser(r).ID
		err = a.store.update(func(s *Settings) {
			for _, u := range s.People {
				if u.ID != id {
					continue
				}
				for _, have := range u.Keys {
					if have.Key == k.Key {
						return
					}
				}
				if len(u.Keys) < sshMaxKeys {
					u.Keys = append(u.Keys, k)
				}
			}
		})
		if err != nil {
			replyErr(w, 500, err)
			return
		}
		u := a.store.person(id)
		if u == nil || !slicesHasKey(u.Keys, k.Key) {
			replyErr(w, 409, fmt.Errorf("You can keep up to %d keys. Remove one first.", sshMaxKeys))
			return
		}
		reply(w, 200, a.keysView(u))
	}))
	mux.HandleFunc("DELETE /api/account/keys", a.protect(func(w http.ResponseWriter, r *http.Request) {
		fp := r.URL.Query().Get("fingerprint")
		id := currentUser(r).ID
		err := a.store.update(func(s *Settings) {
			for _, u := range s.People {
				if u.ID != id {
					continue
				}
				var keep []SSHKey
				for _, k := range u.Keys {
					if pk, _, _, _, err := ssh.ParseAuthorizedKey([]byte(k.Key)); err == nil && ssh.FingerprintSHA256(pk) == fp {
						continue
					}
					keep = append(keep, k)
				}
				u.Keys = keep
			}
		})
		if err != nil {
			replyErr(w, 500, err)
			return
		}
		u := a.store.person(id)
		if u == nil {
			replyErr(w, 403, errors.New("Sign in again."))
			return
		}
		reply(w, 200, a.keysView(u))
	}))
}

func slicesHasKey(keys []SSHKey, key string) bool {
	for _, k := range keys {
		if k.Key == key {
			return true
		}
	}
	return false
}

// runSFTP starts SFTP if it was on, and closes it with the service.
func (s *SFTPServer) run(ctx context.Context) {
	if err := s.apply(); err != nil {
		log.Printf("sftp: %v", err)
	}
	<-ctx.Done()
	s.mu.Lock()
	if s.ln != nil {
		s.ln.Close()
	}
	for c := range s.conn {
		c.Close()
	}
	s.mu.Unlock()
}
