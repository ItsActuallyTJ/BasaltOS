package main

import (
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	pbkdf2Rounds   = 600_000
	sessionTTL     = 12 * time.Hour
	sessionCookie  = "basalt_session"
	minPasswordLen = 10
	maxFailures    = 5
	lockoutTime    = 30 * time.Second
)

type PasswordHash struct {
	Salt   string `json:"salt"`
	Hash   string `json:"hash"`
	Rounds int    `json:"rounds"`
}

func hashPassword(pw string) (*PasswordHash, error) {
	salt := make([]byte, 16)
	rand.Read(salt)
	k, err := pbkdf2.Key(sha256.New, pw, salt, pbkdf2Rounds, 32)
	if err != nil {
		return nil, err
	}
	return &PasswordHash{hex.EncodeToString(salt), hex.EncodeToString(k), pbkdf2Rounds}, nil
}

func (p *PasswordHash) matches(pw string) bool {
	salt, err1 := hex.DecodeString(p.Salt)
	want, err2 := hex.DecodeString(p.Hash)
	if err1 != nil || err2 != nil || len(want) == 0 || p.Rounds < 1 {
		return false
	}
	got, err := pbkdf2.Key(sha256.New, pw, salt, p.Rounds, len(want))
	return err == nil && subtle.ConstantTimeCompare(got, want) == 1
}

// Auth holds sign-in state in memory only, so a reboot signs everyone out.
type Auth struct {
	mu        sync.Mutex
	setupCode string
	resetting bool // the owner's password is being reset from the machine's screen
	sessions  map[[32]byte]session
	failures  map[string]*failure
	codes     *codeGuard // two-step sign-in (twofactor.go)
}

type session struct {
	person string
	until  time.Time
}

type failure struct {
	count int
	until time.Time
	last  time.Time
}

func newAuth() *Auth {
	return &Auth{setupCode: newSetupCode(), sessions: map[[32]byte]session{}, failures: map[string]*failure{}, codes: newCodeGuard()}
}

// The setup code appears only on the attached screen. Whoever claims a new box
// must be able to see it, not merely share a network with it.
func newSetupCode() string {
	const alphabet = "23456789ABCDEFGHJKMNPQRSTUVWXYZ" // no 0/O, 1/I/L
	out := make([]byte, 0, 9)
	for len(out) < 9 {
		if len(out) == 4 {
			out = append(out, '-')
			continue
		}
		var b [1]byte
		rand.Read(b[:])
		if int(b[0]) < 256-256%len(alphabet) { // keep the choice unbiased
			out = append(out, alphabet[int(b[0])%len(alphabet)])
		}
	}
	return string(out)
}

func normalizeCode(s string) string {
	return strings.ToUpper(strings.NewReplacer("-", "", " ", "").Replace(s))
}

func (a *Auth) code() string { a.mu.Lock(); defer a.mu.Unlock(); return a.setupCode }

func (a *Auth) codeMatches(s string) bool {
	return subtle.ConstantTimeCompare([]byte(normalizeCode(s)), []byte(normalizeCode(a.code()))) == 1
}

// reset signs everyone out and issues a new code for the screen, which sets
// a new password for the owner. Only someone at the machine sees it.
func (a *Auth) reset() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.setupCode = newSetupCode()
	a.resetting = true
	a.sessions = map[[32]byte]session{}
}

func (a *Auth) isResetting() bool { a.mu.Lock(); defer a.mu.Unlock(); return a.resetting }

// doneSetup retires the code once it has been used.
func (a *Auth) doneSetup() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.setupCode = newSetupCode()
	a.resetting = false
}

var errLockedOut = errors.New("Too many wrong attempts. Wait 30 seconds and try again.")

// attempt counts the try before check runs, so parallel guesses cannot slip
// past the limit. A correct answer clears the count.
func (a *Auth) attempt(r *http.Request, check func() bool) (bool, error) {
	return a.attemptFrom(clientIP(r), check)
}

// attemptFrom is attempt for an address known some other way, such as an
// SFTP sign-in, which shares the web page's count and lockout.
func (a *Auth) attemptFrom(ip string, check func() bool) (bool, error) {
	now := time.Now()
	a.mu.Lock()
	for k, f := range a.failures {
		if now.Sub(f.last) > 10*time.Minute {
			delete(a.failures, k)
		}
	}
	f := a.failures[ip]
	if f == nil {
		f = &failure{}
		a.failures[ip] = f
	}
	if now.Before(f.until) {
		a.mu.Unlock()
		return false, errLockedOut
	}
	f.count++
	f.last = now
	if f.count >= maxFailures {
		f.count = 0
		f.until = now.Add(lockoutTime)
	}
	a.mu.Unlock()
	if !check() {
		return false, nil
	}
	a.mu.Lock()
	delete(a.failures, ip)
	a.mu.Unlock()
	return true, nil
}

func clientIP(r *http.Request) string { return networkOf(r.RemoteAddr) }

// networkOf is what limits count by: the address without its port. One IPv6
// household has a whole /64 of addresses, so that counts as one.
func networkOf(addr string) string {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return addr
	}
	if ip := net.ParseIP(host); ip != nil && ip.To4() == nil {
		return ip.Mask(net.CIDRMask(64, 128)).String()
	}
	return host
}

// signIn marks the cookie Secure over HTTPS, so a session made there is never
// sent over plain HTTP.
func (a *Auth) signIn(w http.ResponseWriter, r *http.Request, person string) {
	tok := make([]byte, 32)
	rand.Read(tok)
	value := hex.EncodeToString(tok)
	now := time.Now()
	a.mu.Lock()
	for k, v := range a.sessions {
		if now.After(v.until) {
			delete(a.sessions, k)
		}
	}
	a.sessions[sha256.Sum256([]byte(value))] = session{person, now.Add(sessionTTL)}
	a.mu.Unlock()
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: value, Path: "/", HttpOnly: true, Secure: r.TLS != nil,
		SameSite: http.SameSiteStrictMode, MaxAge: int(sessionTTL.Seconds())})
}

// person says who is signed in, or "" for nobody.
func (a *Auth) person(r *http.Request) string {
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return ""
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	v, ok := a.sessions[sha256.Sum256([]byte(c.Value))]
	if !ok || !time.Now().Before(v.until) {
		return ""
	}
	return v.person
}

// signOutPerson ends someone's sessions, except the one with the cookie keep.
func (a *Auth) signOutPerson(person, keep string) {
	k := sha256.Sum256([]byte(keep))
	a.mu.Lock()
	defer a.mu.Unlock()
	for h, v := range a.sessions {
		if v.person == person && (keep == "" || h != k) {
			delete(a.sessions, h)
		}
	}
}

func (a *Auth) signOut(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookie); err == nil {
		a.mu.Lock()
		delete(a.sessions, sha256.Sum256([]byte(c.Value)))
		a.mu.Unlock()
	}
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode, MaxAge: -1})
}
