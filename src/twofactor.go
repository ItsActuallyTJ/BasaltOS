package main

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base32"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Two-step sign-in: after the password, a six-digit code from an
// authenticator app (RFC 6238), or one of ten recovery codes, each good once.
//
// The secret has to be kept as it is for the codes to be checked, so it lives
// in the settings file, which only root can read. Recovery codes are kept
// hashed, like invite links.

// TwoFactor is a person's authenticator secret and unused recovery codes.
type TwoFactor struct {
	Secret   string    `json:"secret"`   // base32, as the app was given it
	Recovery []string  `json:"recovery"` // SHA-256 of each unused code
	Since    time.Time `json:"since"`
}

const (
	totpStep        = 30 * time.Second
	recoveryCount   = 10
	maxCodeMisses   = 10 // per person, across all addresses
	codeMissPause   = 5 * time.Minute
	pendingTOTPTime = 10 * time.Minute
)

var (
	sixDigits      = regexp.MustCompile(`^[0-9]{6}$`)
	errCodePause   = errors.New("Too many wrong codes for this person. Wait 5 minutes and try again.")
	errNeedCode    = errors.New("Enter the code from your authenticator app.")
	errWrongCode   = errors.New("That code isn't right. Codes change every 30 seconds; use the one showing now.")
	errNoTwoFactor = errors.New("Two-step sign-in isn't on.")
)

func newTOTPSecret() string {
	b := make([]byte, 20)
	rand.Read(b)
	return base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(b)
}

// totpAt is the code for one 30-second step.
func totpAt(secret string, step int64) string {
	key, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(strings.ToUpper(secret))
	if err != nil {
		return ""
	}
	var msg [8]byte
	binary.BigEndian.PutUint64(msg[:], uint64(step))
	m := hmac.New(sha1.New, key)
	m.Write(msg[:])
	sum := m.Sum(nil)
	off := sum[len(sum)-1] & 0x0f
	n := binary.BigEndian.Uint32(sum[off:off+4]) & 0x7fffffff
	return fmt.Sprintf("%06d", n%1_000_000)
}

// totpMatch finds the step a code belongs to, allowing one step either side
// for a phone clock that's a little off. It returns 0 for no match.
func totpMatch(secret, code string, now time.Time) int64 {
	if !sixDigits.MatchString(code) {
		return 0
	}
	cur := now.Unix() / int64(totpStep.Seconds())
	var found int64
	for _, s := range []int64{cur - 1, cur, cur + 1} {
		if subtle.ConstantTimeCompare([]byte(totpAt(secret, s)), []byte(code)) == 1 {
			found = s
		}
	}
	return found
}

// totpURI is the link an authenticator app reads. A long name in another
// script can make it too long for the QR code, so then the name is left out.
func totpURI(secret, person string) string {
	q := "?" + url.Values{"secret": {secret}, "issuer": {"BasaltOS"}}.Encode()
	if u := "otpauth://totp/" + url.PathEscape("BasaltOS:"+person) + q; len(u) <= 200 {
		return u
	}
	return "otpauth://totp/BasaltOS" + q
}

// newRecoveryCodes makes codes like 4KX7P-QM2RT from the setup code's
// letters, with no 0/O or 1/I/L to misread.
func newRecoveryCodes() (codes, hashes []string) {
	for range recoveryCount {
		c := normalizeCode(newSetupCode() + newSetupCode())[:10]
		codes = append(codes, c[:5]+"-"+c[5:])
		hashes = append(hashes, recoveryHash(c))
	}
	return codes, hashes
}

func recoveryHash(code string) string {
	s := sha256.Sum256([]byte("basalt-recovery:" + normalizeCode(code)))
	return hex.EncodeToString(s[:])
}

// codeGuard remembers what can't go in the settings file: the last step used
// per person, so a code can't be used twice, wrong codes per person, so many
// addresses can't share the guessing, and secrets waiting to be confirmed.
type codeGuard struct {
	mu      sync.Mutex
	last    map[string]int64
	misses  map[string]*failure
	pending map[string]pendingTOTP
}

type pendingTOTP struct {
	secret string
	until  time.Time
}

func newCodeGuard() *codeGuard {
	return &codeGuard{last: map[string]int64{}, misses: map[string]*failure{}, pending: map[string]pendingTOTP{}}
}

func (g *codeGuard) paused(person string, now time.Time) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	f := g.misses[person]
	return f != nil && now.Before(f.until)
}

func (g *codeGuard) miss(person string, now time.Time) {
	g.mu.Lock()
	defer g.mu.Unlock()
	f := g.misses[person]
	if f == nil || now.Sub(f.last) > time.Hour {
		f = &failure{}
		g.misses[person] = f
	}
	f.count++
	f.last = now
	if f.count >= maxCodeMisses {
		f.count = 0
		f.until = now.Add(codeMissPause)
	}
}

// useStep accepts a step only if it's later than the last one used.
func (g *codeGuard) useStep(person string, step int64) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if step <= g.last[person] {
		return false
	}
	g.last[person] = step
	delete(g.misses, person)
	return true
}

// checkCode checks a code from the app or a recovery code for someone with
// two-step sign-in on. A recovery code is crossed off when used.
func (a *App) checkCode(u *User, code string) error {
	now := time.Now()
	if a.auth.codes.paused(u.ID, now) {
		return errCodePause
	}
	code = strings.TrimSpace(code)
	if code == "" {
		return errNeedCode
	}
	tf := u.TwoFactor
	if tf == nil {
		return errNoTwoFactor
	}
	if digits := strings.ReplaceAll(code, " ", ""); sixDigits.MatchString(digits) {
		if step := totpMatch(tf.Secret, digits, now); step != 0 && a.auth.codes.useStep(u.ID, step) {
			return nil
		}
		a.auth.codes.miss(u.ID, now)
		return errWrongCode
	}
	h := recoveryHash(code)
	used := false
	err := a.store.update(func(s *Settings) {
		for _, o := range s.People {
			if o.ID != u.ID || o.TwoFactor == nil {
				continue
			}
			for i, have := range o.TwoFactor.Recovery {
				if subtle.ConstantTimeCompare([]byte(have), []byte(h)) == 1 {
					o.TwoFactor.Recovery = append(o.TwoFactor.Recovery[:i:i], o.TwoFactor.Recovery[i+1:]...)
					used = true
					return
				}
			}
		}
	})
	if err != nil {
		return err
	}
	if !used {
		a.auth.codes.miss(u.ID, now)
		return errors.New("That code isn't right. Use the six digits from your app, or a recovery code you haven't used.")
	}
	return nil
}

// ---- Turning it on and off ----------------------------------------------------

// beginTwoFactor makes a secret for the person to add to their app. It's kept
// in memory until they prove the app has it with a code.
func (a *App) beginTwoFactor(u *User, current string) (map[string]any, error) {
	if !u.Password.matches(current) {
		return nil, errors.New("Your current password isn't right.")
	}
	if u.TwoFactor != nil {
		return nil, errors.New("Two-step sign-in is already on. Turn it off first to move it to another app.")
	}
	secret := newTOTPSecret()
	a.auth.codes.mu.Lock()
	a.auth.codes.pending[u.ID] = pendingTOTP{secret, time.Now().Add(pendingTOTPTime)}
	a.auth.codes.mu.Unlock()
	uri := totpURI(secret, u.Name)
	qr, err := qrEncode([]byte(uri))
	if err != nil {
		return nil, err
	}
	return map[string]any{"secret": secret, "uri": uri, "qr": qr}, nil
}

// confirmTwoFactor turns it on once the app gives the right code, and hands
// out the recovery codes, which are never shown again.
func (a *App) confirmTwoFactor(r *http.Request, u *User, code string) ([]string, error) {
	a.auth.codes.mu.Lock()
	p, ok := a.auth.codes.pending[u.ID]
	a.auth.codes.mu.Unlock()
	if !ok || time.Now().After(p.until) {
		return nil, errors.New("This set-up has run out. Start again.")
	}
	if a.auth.codes.paused(u.ID, time.Now()) {
		return nil, errCodePause
	}
	step := totpMatch(p.secret, strings.ReplaceAll(strings.TrimSpace(code), " ", ""), time.Now())
	if step == 0 || !a.auth.codes.useStep(u.ID, step) {
		a.auth.codes.miss(u.ID, time.Now())
		return nil, errWrongCode
	}
	codes, hashes := newRecoveryCodes()
	err := a.store.update(func(s *Settings) {
		for _, o := range s.People {
			if o.ID == u.ID {
				o.TwoFactor = &TwoFactor{Secret: p.secret, Recovery: hashes, Since: time.Now().UTC()}
			}
		}
	})
	if err != nil {
		return nil, err
	}
	a.auth.codes.mu.Lock()
	delete(a.auth.codes.pending, u.ID)
	a.auth.codes.mu.Unlock()
	a.signOutOthers(r, u.ID)
	return codes, nil
}

// newRecovery replaces someone's recovery codes, after their password and a
// code.
func (a *App) newRecovery(u *User, current, code string) ([]string, error) {
	if !u.Password.matches(current) {
		return nil, errors.New("Your current password isn't right.")
	}
	if err := a.checkCode(u, code); err != nil {
		return nil, err
	}
	codes, hashes := newRecoveryCodes()
	err := a.store.update(func(s *Settings) {
		for _, o := range s.People {
			if o.ID == u.ID && o.TwoFactor != nil {
				o.TwoFactor.Recovery = hashes
			}
		}
	})
	return codes, err
}

// stopTwoFactor turns it off for yourself, with your password and a code.
func (a *App) stopTwoFactor(u *User, current, code string) error {
	if !u.Password.matches(current) {
		return errors.New("Your current password isn't right.")
	}
	if err := a.checkCode(u, code); err != nil {
		return err
	}
	return a.clearTwoFactor(u.ID)
}

// clearTwoFactor turns it off for someone: an owner can do this for a person
// who lost their phone and their recovery codes.
func (a *App) clearTwoFactor(id string) error {
	found := false
	err := a.store.update(func(s *Settings) {
		for _, o := range s.People {
			if o.ID == id {
				found = o.TwoFactor != nil
				o.TwoFactor = nil
			}
		}
	})
	if err == nil && !found {
		err = errNoTwoFactor
	}
	return err
}

func (a *App) signOutOthers(r *http.Request, id string) {
	if c, err := r.Cookie(sessionCookie); err == nil {
		a.auth.signOutPerson(id, c.Value)
	}
}

func (a *App) twoFactorRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/account/two-factor/begin", a.protect(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Current string }
		if !readBody(w, r, &req) {
			return
		}
		out, err := a.beginTwoFactor(currentUser(r), req.Current)
		if err != nil {
			replyErr(w, 400, err)
			return
		}
		reply(w, 200, out)
	}))
	mux.HandleFunc("POST /api/account/two-factor/confirm", a.protect(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Code string }
		if !readBody(w, r, &req) {
			return
		}
		codes, err := a.confirmTwoFactor(r, currentUser(r), req.Code)
		if err != nil {
			replyErr(w, 400, err)
			return
		}
		reply(w, 200, map[string]any{"recovery": codes})
	}))
	mux.HandleFunc("POST /api/account/two-factor/recovery", a.protect(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Current, Code string }
		if !readBody(w, r, &req) {
			return
		}
		codes, err := a.newRecovery(currentUser(r), req.Current, req.Code)
		if err != nil {
			replyErr(w, 400, err)
			return
		}
		reply(w, 200, map[string]any{"recovery": codes})
	}))
	mux.HandleFunc("POST /api/account/two-factor/off", a.protect(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Current, Code string }
		if readBody(w, r, &req) {
			done(w, a.stopTwoFactor(currentUser(r), req.Current, req.Code))
		}
	}))
	mux.HandleFunc("DELETE /api/people/{person}/two-factor", a.protect(func(w http.ResponseWriter, r *http.Request) {
		done(w, a.clearTwoFactor(r.PathValue("person")))
	}))
}
