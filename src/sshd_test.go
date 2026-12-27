package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// sftpRig is a machine with SFTP on, an owner with a key, and a moderator
// with one too. Connections go over a socket pair, so no port is opened.
type sftpRig struct {
	a     *App
	owner string
	key   ssh.Signer
	mod   ssh.Signer
}

func newSFTPRig(t *testing.T) *sftpRig {
	t.Helper()
	a, _, _, _ := signedInApp(t)
	signer := func() (ssh.Signer, string) {
		_, priv, _ := ed25519.GenerateKey(rand.Reader)
		s, _ := ssh.NewSignerFromKey(priv)
		return s, strings.TrimSpace(string(ssh.MarshalAuthorizedKey(s.PublicKey())))
	}
	key, line := signer()
	mod, modLine := signer()
	hash, _ := hashPassword("moderator1")
	a.store.update(func(s *Settings) {
		s.SFTP.On = true
		s.People[0].Name = "TJ"
		s.People[0].Keys = []SSHKey{{Key: line, Name: "laptop"}}
		s.People = append(s.People, &User{ID: "m", Name: "Mod", Role: roleModerator, Servers: []string{"s"}, Password: hash, Keys: []SSHKey{{Key: modLine}}})
	})
	return &sftpRig{a: a, owner: "TJ", key: key, mod: mod}
}

// connPair is two ends of a Unix socket pair: buffered like a real
// connection, which net.Pipe isn't (both sides of SSH write first), and no
// port or network is needed.
func connPair(t *testing.T) (net.Conn, net.Conn) {
	t.Helper()
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	conn := func(fd int) net.Conn {
		f := os.NewFile(uintptr(fd), "pair")
		defer f.Close()
		c, err := net.FileConn(f)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	return conn(fds[0]), conn(fds[1])
}

// dial connects a client to the SSH server over a socket pair.
func (r *sftpRig) dial(t *testing.T, user string, auth ...ssh.AuthMethod) (*ssh.Client, error) {
	t.Helper()
	sc, cc := connPair(t)
	go r.a.sftp.serve(sc, "192.0.2.7")
	host, err := r.a.sftp.hostKey()
	if err != nil {
		t.Fatal(err)
	}
	conn, chans, reqs, err := ssh.NewClientConn(cc, "basalt", &ssh.ClientConfig{
		User: user, Auth: auth, HostKeyCallback: ssh.FixedHostKey(host.PublicKey()), Timeout: 10 * time.Second,
	})
	if err != nil {
		cc.Close()
		return nil, err
	}
	c := ssh.NewClient(conn, chans, reqs)
	t.Cleanup(func() { c.Close() })
	return c, nil
}

func sftpOver(t *testing.T, c *ssh.Client) *sftpClient {
	t.Helper()
	s, err := c.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	in, _ := s.StdinPipe()
	out, _ := s.StdoutPipe()
	if err := s.RequestSubsystem("sftp"); err != nil {
		t.Fatal(err)
	}
	sc := &sftpClient{t: t, in: out, out: in, done: make(chan error, 1)}
	go func() { sc.done <- s.Wait() }()
	sc.hello()
	return sc
}

func TestSFTPSignInWithKey(t *testing.T) {
	r := newSFTPRig(t)
	c, err := r.dial(t, "tj", ssh.PublicKeys(r.key))
	if err != nil {
		t.Fatal(err)
	}
	s := sftpOver(t, c)
	if l := s.list("/"); len(l) != 1 {
		t.Fatalf("/ lists %v", l)
	}
	if got, _ := s.get("/s/server.properties"); !strings.Contains(got, "motd=hi") {
		t.Errorf("read %q", got)
	}
	// Removing the key ends the session at its next request.
	r.a.store.update(func(st *Settings) { st.People[0].Keys = nil })
	s.send(fxpStat, nil, true, strb("/"))
	select {
	case <-s.done:
	case <-time.After(5 * time.Second):
		t.Error("the session went on after its key was removed")
	}
}

func TestSFTPRefusesEverythingElse(t *testing.T) {
	r := newSFTPRig(t)
	c, err := r.dial(t, "TJ", ssh.PublicKeys(r.key))
	if err != nil {
		t.Fatal(err)
	}
	for _, try := range []func(*ssh.Session) error{
		func(s *ssh.Session) error { return s.Shell() },
		func(s *ssh.Session) error { return s.Run("id") },
		func(s *ssh.Session) error { return s.RequestSubsystem("not-sftp") },
	} {
		s, err := c.NewSession()
		if err != nil {
			t.Fatal(err)
		}
		if err := try(s); err == nil {
			t.Error("a session did more than SFTP")
		}
		s.Close()
	}
	if _, err := c.Dial("tcp", "127.0.0.1:80"); err == nil {
		t.Error("port forwarding was allowed")
	}
	if ok, _, _ := c.SendRequest("tcpip-forward", true, nil); ok {
		t.Error("remote forwarding was allowed")
	}
	// The wrong key, an unknown name and a moderator get nowhere.
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	other, _ := ssh.NewSignerFromKey(priv)
	if _, err := r.dial(t, "TJ", ssh.PublicKeys(other)); err == nil {
		t.Error("a key nobody added signed in")
	}
	if _, err := r.dial(t, "nobody", ssh.PublicKeys(r.key)); err == nil {
		t.Error("an unknown name signed in")
	}
	if _, err := r.dial(t, "Mod", ssh.PublicKeys(r.mod)); err == nil {
		t.Error("a moderator signed in")
	}
}

func TestSFTPPasswords(t *testing.T) {
	r := newSFTPRig(t)
	if _, err := r.dial(t, "TJ", ssh.Password("longenough1")); err == nil {
		t.Fatal("a password worked while passwords are off")
	}
	r.a.store.update(func(s *Settings) { s.SFTP.Passwords = true })
	c, err := r.dial(t, "TJ", ssh.Password("longenough1"))
	if err != nil {
		t.Fatal(err)
	}
	s := sftpOver(t, c)
	if l := s.list("/"); len(l) != 1 {
		t.Fatalf("/ lists %v", l)
	}
	// Turning passwords off ends a password session at its next request.
	r.a.store.update(func(st *Settings) { st.SFTP.Passwords = false })
	s.send(fxpStat, nil, true, strb("/"))
	select {
	case <-s.done:
	case <-time.After(5 * time.Second):
		t.Error("a password session went on after passwords were turned off")
	}

	// Wrong guesses share the web page's lockout.
	r.a.store.update(func(st *Settings) { st.SFTP.Passwords = true })
	for i := 0; i < maxFailures; i++ {
		r.dial(t, "TJ", ssh.Password("wrong-guess"))
	}
	if _, err := r.dial(t, "TJ", ssh.Password("longenough1")); err == nil {
		t.Error("the right password worked during a lockout")
	}
	if _, err := r.dial(t, "Mod", ssh.Password("moderator1")); err == nil {
		t.Error("a moderator signed in with a password")
	}

	// With two-step sign-in on, a password alone isn't enough, and a password
	// session already open ends.
	r.a.auth.failures = map[string]*failure{}
	c, err = r.dial(t, "TJ", ssh.Password("longenough1"))
	if err != nil {
		t.Fatal(err)
	}
	s = sftpOver(t, c)
	setTwo := func(on *TwoFactor) {
		r.a.store.update(func(st *Settings) {
			for _, u := range st.People {
				if u.Name == "TJ" {
					u.TwoFactor = on
				}
			}
		})
	}
	setTwo(&TwoFactor{Secret: newTOTPSecret()})
	s.send(fxpStat, nil, true, strb("/"))
	select {
	case <-s.done:
	case <-time.After(5 * time.Second):
		t.Error("a password session went on after two-step sign-in was turned on")
	}
	if _, err := r.dial(t, "TJ", ssh.Password("longenough1")); err == nil {
		t.Error("a password alone signed in someone with two-step sign-in")
	}
}

func TestSFTPHostKeyStays(t *testing.T) {
	a := testApp(t)
	first := a.sftp.fingerprint()
	if first == "" || first != newSFTPServer(a).fingerprint() {
		t.Errorf("host key changed: %q", first)
	}
}

func TestCheckSSHKey(t *testing.T) {
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	s, _ := ssh.NewSignerFromKey(priv)
	line := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(s.PublicKey())))
	k, err := checkSSHKey(line + " tj@laptop")
	if err != nil || k.Name != "tj@laptop" || k.Key != line {
		t.Fatalf("%+v %v", k, err)
	}
	for _, bad := range []string{"", "hello", line + "\n" + line, `command="sh" ` + line, "ssh-dss AAAAB3NzaC1kc3MAAACBAP"} {
		if _, err := checkSSHKey(bad); err == nil {
			t.Errorf("took %q", bad)
		}
	}
}

func TestSFTPFirewall(t *testing.T) {
	cfg := Config{Listen: ":80"}
	if strings.Contains(firewallRules(cfg, nil, firewallExtras{}), "2222 }") {
		t.Error("the SFTP port is open while SFTP is off")
	}
	if r := firewallRules(cfg, nil, firewallExtras{sftp: true}); !strings.Contains(r, "tcp dport { 80, 2222 } accept") {
		t.Errorf("SFTP on:\n%s", r)
	}
}

// errOnceListener fails its first Accept with a passing error, then hands out
// one connection, then is closed.
type errOnceListener struct {
	net.Listener
	n    int
	conn net.Conn
}

func (l *errOnceListener) Accept() (net.Conn, error) {
	l.n++
	switch l.n {
	case 1:
		return nil, errors.New("accept: too many open files")
	case 2:
		return l.conn, nil
	}
	return nil, net.ErrClosed
}

// An error that passes doesn't end SFTP (#142).
func TestSFTPKeepsListeningAfterAnError(t *testing.T) {
	r := newSFTPRig(t)
	client, server := net.Pipe()
	defer client.Close()
	r.a.sftp.accept(&errOnceListener{conn: server})
	// The connection after the error was served: the SSH version line comes.
	client.SetReadDeadline(time.Now().Add(5 * time.Second))
	buf := make([]byte, 8)
	if _, err := io.ReadFull(client, buf); err != nil || string(buf[:4]) != "SSH-" {
		t.Fatalf("got %q, %v", buf, err)
	}
}

// Checking access on each request copies only ids, not every server's
// settings (#147): with 5 servers of 60 add-ons, a full copy was about 1,700
// allocations.
func TestSFTPAccessCheckIsCheap(t *testing.T) {
	r := newSFTPRig(t)
	r.a.store.update(func(s *Settings) {
		for i := range 5 {
			c := &ServerConfig{ID: fmt.Sprintf("srv%d", i), Name: "S", Kind: "paper", Addons: map[string]string{}}
			for j := range 60 {
				c.Addons[fmt.Sprintf("plugin-%d.jar", j)] = "project1"
			}
			s.Servers = append(s.Servers, c)
		}
	})
	x := &appAccess{a: r.a, id: r.a.store.view().People[0].ID}
	ids, ok := x.servers()
	if !ok || len(ids) != 6 {
		t.Fatalf("ids %v", ids)
	}
	if n := testing.AllocsPerRun(20, func() { x.servers() }); n > 100 {
		t.Errorf("%v allocations for one check", n)
	}
	os.MkdirAll(r.a.cfg.serverDir("srv3"), 0o755)
	if _, err := x.open("srv3"); err != nil {
		t.Error(err)
	}
	if _, err := x.open("nope"); err != errSFTPDenied {
		t.Errorf("an unknown server: %v", err)
	}
}

// A connection that never signs in is closed at the sign-in limit, even if
// it keeps sending a byte now and then (GHSA-7r2g-cj3f-vp4c).
func TestSFTPSignInLimitHolds(t *testing.T) {
	r := newSFTPRig(t)
	old := sshHandshake
	sshHandshake = 400 * time.Millisecond
	t.Cleanup(func() { sshHandshake = old })
	client, server := connPair(t)
	defer client.Close()
	served := make(chan struct{})
	go func() {
		r.a.sftp.serve(server, "192.0.2.1")
		close(served)
	}()
	go func() {
		// A version line, then the start of a packet that says it's 1000
		// bytes long, whose body comes a byte at a time.
		client.Write([]byte("SSH-2.0-slow\r\n\x00\x00\x03\xe8"))
		for range 40 { // a trickle that would keep an idle limit open
			if _, err := client.Write([]byte{0}); err != nil {
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
	}()
	go io.Copy(io.Discard, client)
	select {
	case <-served:
	case <-time.After(1500 * time.Millisecond):
		t.Fatal("a connection that never signed in outlived the sign-in limit")
	}
}
