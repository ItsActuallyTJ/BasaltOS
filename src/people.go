package main

// People: more than one person can sign in, each with a role and, unless
// they are an owner, a set of servers.
//
//   - Owners can do everything, including people, updates, Wi-Fi, Tailscale,
//     cloud keys, alerts and restarting the machine.
//   - Admins run the servers they're given: create, delete, files, plugins,
//     settings and backups. A server an admin makes is theirs.
//   - Moderators start and stop their servers, use the console and the
//     Players tab, and see the graphs.
//
// New people come in with a link that works once, for a day, and choose their
// own name and password, so nobody else ever knows it. Every request reads
// the person's role afresh, so a change applies at once.

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	roleOwner     = "owner"
	roleAdmin     = "admin"
	roleModerator = "moderator"
	inviteTTL     = 24 * time.Hour
	maxPeople     = 50
	maxInvites    = 20
)

type User struct {
	ID       string        `json:"id"`
	Name     string        `json:"name"`
	Role     string        `json:"role"`
	All      bool          `json:"all,omitempty"`     // every server, now and later
	Servers  []string      `json:"servers,omitempty"` // the ones given, when not all
	Password *PasswordHash `json:"password"`
	Added    time.Time     `json:"added"`
	Keys     []SSHKey      `json:"keys,omitempty"` // public keys for SFTP
	// TwoFactor is set while two-step sign-in is on (twofactor.go).
	TwoFactor *TwoFactor `json:"twoFactor,omitempty"`
}

// Invite is a link that works once. Only a hash of its token is kept, so the
// settings file can't be used to sign up. For set, it sets a new password for
// that person instead of adding someone.
type Invite struct {
	ID      string    `json:"id"`
	Hash    string    `json:"hash"`
	Role    string    `json:"role,omitempty"`
	All     bool      `json:"all,omitempty"`
	Servers []string  `json:"servers,omitempty"`
	For     string    `json:"for,omitempty"`
	Expires time.Time `json:"expires"`
}

var personName = regexp.MustCompile(`^[\p{L}\p{N}][\p{L}\p{N} ._-]*$`)

func checkName(n string) (string, error) {
	n = strings.Join(strings.Fields(n), " ")
	if c := utf8.RuneCountInString(n); c < 1 || c > 32 || !personName.MatchString(n) {
		return "", errors.New("Use a name of 1 to 32 letters, numbers, spaces, dots, dashes and underscores.")
	}
	return n, nil
}

func checkWebPassword(pw string) error {
	if n := utf8.RuneCountInString(pw); n < minPasswordLen || n > 200 {
		return errors.New("Use a password of at least 10 characters.")
	}
	return nil
}

// dummyHash is checked when nobody has the name typed, so a wrong name
// takes as long as a wrong password.
var dummyHash = sync.OnceValue(func() *PasswordHash { h, _ := hashPassword("not anyone's password"); return h })

func validRole(r string) bool { return r == roleOwner || r == roleAdmin || r == roleModerator }

func randomID() string {
	b := make([]byte, 9)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func inviteHash(t string) string {
	s := sha256.Sum256([]byte(t))
	return hex.EncodeToString(s[:])
}

// migratePeople turns the single password of earlier versions into an owner.
func (st *Store) migratePeople() error {
	st.mu.Lock()
	need := st.s.Admin != nil && len(st.s.People) == 0
	st.mu.Unlock()
	if !need {
		return nil
	}
	return st.update(func(s *Settings) {
		if s.Admin != nil && len(s.People) == 0 {
			s.People = []*User{{ID: randomID(), Name: "Owner", Role: roleOwner, All: true, Password: s.Admin, Added: time.Now().UTC()}}
			s.Admin = nil
		}
	})
}

// count says how many people can sign in, without copying anything.
func (st *Store) count() int {
	st.mu.Lock()
	defer st.mu.Unlock()
	return len(st.s.People)
}

func (st *Store) person(id string) *User {
	st.mu.Lock()
	defer st.mu.Unlock()
	for _, u := range st.s.People {
		if u.ID == id {
			return copyOf(u)
		}
	}
	return nil
}

func owners(people []*User) int {
	n := 0
	for _, u := range people {
		if u.Role == roleOwner {
			n++
		}
	}
	return n
}

// ---- What each person may do --------------------------------------------------

type need int

const (
	needOwner need = iota // also anything not listed below
	needAnyone
	needModerator // on that server
	needAdmin     // on that server, if the route names one
)

// Routes not listed here are for owners only, so a new route is safe until
// someone decides otherwise. A route that names a server in its path
// ({id} or {server}) also needs that server.
var routeNeeds = map[string]need{
	"GET /api/machine":  needAnyone,
	"GET /api/overview": needAnyone,
	"PUT /api/account":  needAnyone,

	"POST /api/account/two-factor/begin":    needAnyone,
	"POST /api/account/two-factor/confirm":  needAnyone,
	"POST /api/account/two-factor/recovery": needAnyone,
	"POST /api/account/two-factor/off":      needAnyone,

	"POST /api/servers/{id}/start":      needModerator,
	"POST /api/servers/{id}/stop":       needModerator,
	"POST /api/servers/{id}/restart":    needModerator,
	"GET /api/servers/{id}/console":     needModerator,
	"POST /api/servers/{id}/command":    needModerator,
	"GET /api/servers/{id}/players":     needModerator,
	"POST /api/servers/{id}/players":    needModerator,
	"GET /api/servers/{id}/performance": needModerator,
	"GET /api/servers/{id}/history":     needModerator,
	"GET /api/servers/{id}/sessions":    needModerator,

	"GET /api/versions/{kind}": needAdmin,
	"POST /api/servers":        needAdmin,
	"POST /api/packs":          needAdmin,
	"GET /api/backups":         needAdmin, // only their servers' backups
	"POST /api/backups/run":    needAdmin, // checked against the server asked for

	"POST /api/backups/{server}/{stamp}/restore": needAdmin,
	"DELETE /api/backups/{server}/{stamp}":       needAdmin,
	"GET /api/backups/{server}/{stamp}/download": needAdmin,
	"DELETE /api/servers/{id}":                   needAdmin,
	"POST /api/servers/{id}/copy":                needAdmin,
	"DELETE /api/servers/{id}/files":             needAdmin,
	"GET /api/servers/{id}/files":                needAdmin,
	"GET /api/servers/{id}/files/download":       needAdmin,
	"POST /api/servers/{id}/files/folder":        needAdmin,
	"POST /api/servers/{id}/files/rename":        needAdmin,
	"POST /api/servers/{id}/files/move":          needAdmin,
	"POST /api/servers/{id}/files/copy":          needAdmin,
	"POST /api/servers/{id}/files/delete":        needAdmin,
	"POST /api/servers/{id}/files/zip":           needAdmin,
	"GET /api/servers/{id}/files/text":           needAdmin,
	"PUT /api/servers/{id}/files/text":           needAdmin,
	"PUT /api/servers/{id}/files/upload":         needAdmin,
	"POST /api/servers/{id}/files/unpack":        needAdmin,
	"GET /api/servers/{id}/files/archive":        needAdmin,
	"GET /api/servers/{id}/files/zip":            needAdmin,
	"POST /api/servers/{id}/world":               needAdmin,
	"GET /api/servers/{id}/addons":               needAdmin,
	"POST /api/servers/{id}/addons/install":      needAdmin,
	"GET /api/servers/{id}/addons/search":        needAdmin,
	"POST /api/servers/{id}/addons/upload":       needAdmin,
	"GET /api/servers/{id}/addons/updates":       needAdmin,
	"POST /api/servers/{id}/addons/update":       needAdmin,
	"POST /api/servers/{id}/addons/{action}":     needAdmin,
	"PUT /api/servers/{id}/bedrock":              needAdmin,
	"PUT /api/servers/{id}/map":                  needAdmin,
	"POST /api/servers/{id}/prepare":             needAdmin,
	"PUT /api/servers/{id}/sleep":                needAdmin,
	"POST /api/servers/{id}/map/accept":          needAdmin,
	"PUT /api/servers/{id}/map/router":           needAdmin,
	"PUT /api/servers/{id}/map/port":             needAdmin,
	"PUT /api/servers/{id}/voice":                needAdmin,
	"PUT /api/servers/{id}/voice/port":           needAdmin,
	"PUT /api/servers/{id}/cloud":                needAdmin,
	"PUT /api/servers/{id}/internet":             needAdmin,
	"GET /api/servers/{id}/listening":            needAdmin,
	"POST /api/servers/{id}/pack":                needAdmin,
	"PUT /api/servers/{id}/ports":                needAdmin,
	"PUT /api/servers/{id}/reach":                needAdmin,
	"PUT /api/servers/{id}/relay-name":           needAdmin,
	"PUT /api/servers/{id}/relay-proxy":          needAdmin,
	"PUT /api/servers/{id}/restarts":             needAdmin,
	"PUT /api/servers/{id}/schedule":             needAdmin,
	"GET /api/account/keys":                      needAnyone,
	"POST /api/account/keys":                     needAnyone,
	"DELETE /api/account/keys":                   needAnyone,
	"PUT /api/servers/{id}/settings":             needAdmin,
	"GET /api/servers/{id}/game":                 needAdmin,
	"PUT /api/servers/{id}/game":                 needAdmin,
	"PUT /api/servers/{id}/icon":                 needAdmin,
	"DELETE /api/servers/{id}/icon":              needAdmin,
	"POST /api/servers/{id}/version":             needAdmin,
}

func rank(role string) need {
	switch role {
	case roleOwner:
		return needOwner + 10 // above everything
	case roleAdmin:
		return needAdmin
	case roleModerator:
		return needModerator
	}
	return -1
}

// mayUse says whether u may reach a server at all.
func mayUse(u *User, s *ServerConfig) bool {
	if u == nil || s == nil {
		return false
	}
	return u.Role == roleOwner || u.All || slices.Contains(u.Servers, s.ID) || (s.CreatedBy != "" && s.CreatedBy == u.ID)
}

// mayDo says whether u may use the route r matched.
func (a *App) mayDo(u *User, r *http.Request) bool {
	if u.Role == roleOwner {
		return true
	}
	n, ok := routeNeeds[r.Pattern]
	if !ok || n == needOwner {
		return false
	}
	if n == needAnyone {
		return true
	}
	if rank(u.Role) < n {
		return false
	}
	id := r.PathValue("id")
	if id == "" {
		id = r.PathValue("server")
	}
	if id == "" {
		return true // the handler checks anything the body names
	}
	s := a.store.server(id)
	if s == nil {
		// A deleted server's backups are the owner's to deal with.
		return false
	}
	return mayUse(u, s)
}

type userKey struct{}

func withUser(r *http.Request, u *User) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), userKey{}, u))
}

func currentUser(r *http.Request) *User {
	u, _ := r.Context().Value(userKey{}).(*User)
	return u
}

// mayServer is for handlers that get a server from the body.
func (a *App) mayServer(r *http.Request, id string) bool {
	return mayUse(currentUser(r), a.store.server(id))
}

// ---- Views -------------------------------------------------------------------

type PersonView struct {
	ID      string   `json:"id"`
	Name    string   `json:"name"`
	Role    string   `json:"role"`
	All     bool     `json:"all"`
	Servers []string `json:"servers"`
	Added   int64    `json:"added,omitempty"`
	// TwoFactor says two-step sign-in is on; Recovery is how many unused
	// recovery codes are left.
	TwoFactor bool `json:"twoFactor"`
	Recovery  int  `json:"recovery,omitempty"`
}

func viewPerson(u *User) PersonView {
	v := PersonView{ID: u.ID, Name: u.Name, Role: u.Role, All: u.All || u.Role == roleOwner, Servers: append([]string{}, u.Servers...), Added: u.Added.Unix()}
	if u.TwoFactor != nil {
		v.TwoFactor, v.Recovery = true, len(u.TwoFactor.Recovery)
	}
	return v
}

type InviteView struct {
	ID      string   `json:"id"`
	Role    string   `json:"role,omitempty"`
	All     bool     `json:"all"`
	Servers []string `json:"servers"`
	For     string   `json:"for,omitempty"` // a person's name, for a new-password link
	Expires int64    `json:"expires"`
}

func (a *App) peopleView() map[string]any {
	set := a.store.view()
	people := []PersonView{}
	names := map[string]string{}
	for _, u := range set.People {
		people = append(people, viewPerson(u))
		names[u.ID] = u.Name
	}
	invites := []InviteView{}
	now := time.Now()
	for _, i := range set.Invites {
		if now.Before(i.Expires) {
			invites = append(invites, InviteView{ID: i.ID, Role: i.Role, All: i.All, Servers: append([]string{}, i.Servers...), For: names[i.For], Expires: i.Expires.Unix()})
		}
	}
	return map[string]any{"people": people, "invites": invites}
}

// ---- Changes -----------------------------------------------------------------

type accessRequest struct {
	Role    string   `json:"role"`
	All     bool     `json:"all"`
	Servers []string `json:"servers"`
}

// clean checks a role and its servers, keeping only servers that exist.
func (a *App) clean(req accessRequest) (accessRequest, error) {
	if !validRole(req.Role) {
		return req, errors.New("Choose owner, admin or moderator.")
	}
	if req.Role == roleOwner {
		return accessRequest{Role: roleOwner, All: true}, nil
	}
	have := map[string]bool{}
	for _, s := range a.store.view().Servers {
		have[s.ID] = true
	}
	keep := []string{}
	for _, id := range req.Servers {
		if have[id] && !slices.Contains(keep, id) {
			keep = append(keep, id)
		}
	}
	if req.All {
		keep = nil
	}
	return accessRequest{Role: req.Role, All: req.All, Servers: keep}, nil
}

func (a *App) changePerson(by *User, id string, req accessRequest) error {
	req, err := a.clean(req)
	if err != nil {
		return err
	}
	var why error
	err = a.store.update(func(s *Settings) {
		for _, u := range s.People {
			if u.ID != id {
				continue
			}
			if u.Role == roleOwner && req.Role != roleOwner && owners(s.People) == 1 {
				why = errors.New("There has to be at least one owner. Make someone else an owner first.")
				return
			}
			u.Role, u.All, u.Servers = req.Role, req.All, req.Servers
			return
		}
		why = errors.New("That person no longer exists.")
	})
	if err == nil {
		err = why
	}
	return err
}

func (a *App) removePerson(by *User, id string) error {
	if id == by.ID {
		return errors.New("You can't remove yourself. Another owner can.")
	}
	var why error
	err := a.store.update(func(s *Settings) {
		for i, u := range s.People {
			if u.ID != id {
				continue
			}
			if u.Role == roleOwner && owners(s.People) == 1 {
				why = errors.New("There has to be at least one owner.")
				return
			}
			s.People = slices.Delete(s.People, i, i+1)
			s.Invites = slices.DeleteFunc(s.Invites, func(v *Invite) bool { return v.For == id })
			return
		}
		why = errors.New("That person no longer exists.")
	})
	if err == nil && why == nil {
		a.auth.signOutPerson(id, "")
	}
	if err == nil {
		err = why
	}
	return err
}

// invite makes a one-time link: for a new person, or a new password for
// someone who has lost theirs (for set).
func (a *App) invite(req accessRequest, forID string) (string, time.Time, error) {
	if forID == "" {
		var err error
		if req, err = a.clean(req); err != nil {
			return "", time.Time{}, err
		}
	} else if a.store.person(forID) == nil {
		return "", time.Time{}, errors.New("That person no longer exists.")
	}
	b := make([]byte, 24)
	rand.Read(b)
	token := base64.RawURLEncoding.EncodeToString(b)
	exp := time.Now().Add(inviteTTL).UTC()
	var why error
	err := a.store.update(func(s *Settings) {
		now := time.Now()
		s.Invites = slices.DeleteFunc(s.Invites, func(v *Invite) bool { return !now.Before(v.Expires) || (forID != "" && v.For == forID) })
		if len(s.Invites) >= maxInvites {
			why = errors.New("Too many links are waiting. Cancel some first.")
			return
		}
		if forID == "" && len(s.People) >= maxPeople {
			why = errors.New("That's as many people as one machine can have.")
			return
		}
		inv := &Invite{ID: randomID(), Hash: inviteHash(token), For: forID, Expires: exp}
		if forID == "" {
			inv.Role, inv.All, inv.Servers = req.Role, req.All, req.Servers
		}
		s.Invites = append(s.Invites, inv)
	})
	if err == nil {
		err = why
	}
	if err != nil {
		return "", time.Time{}, err
	}
	return token, exp, nil
}

func (a *App) cancelInvite(id string) error {
	return a.store.update(func(s *Settings) {
		s.Invites = slices.DeleteFunc(s.Invites, func(v *Invite) bool { return v.ID == id })
	})
}

// findInvite returns a waiting invite by its token.
func (a *App) findInvite(token string) *Invite {
	if token == "" || len(token) > 100 {
		return nil
	}
	h := inviteHash(token)
	now := time.Now()
	for _, i := range a.store.view().Invites {
		if now.Before(i.Expires) && i.Hash == h {
			return i
		}
	}
	return nil
}

// join uses an invite: it adds the person, or sets their new password.
func (a *App) join(token, name, password string) (*User, error) {
	if err := checkWebPassword(password); err != nil {
		return nil, err
	}
	inv := a.findInvite(token)
	if inv == nil {
		return nil, errors.New("This link has been used, cancelled or has run out. Ask for a new one.")
	}
	if inv.For == "" {
		var err error
		if name, err = checkName(name); err != nil {
			return nil, err
		}
	}
	h, err := hashPassword(password)
	if err != nil {
		return nil, err
	}
	var who *User
	var why error
	err = a.store.update(func(s *Settings) {
		i := slices.IndexFunc(s.Invites, func(v *Invite) bool { return v.ID == inv.ID })
		if i < 0 {
			why = errors.New("This link has just been used. Ask for a new one.")
			return
		}
		s.Invites = slices.Delete(s.Invites, i, i+1)
		if inv.For != "" {
			for _, u := range s.People {
				if u.ID == inv.For {
					u.Password = h
					c := *u
					who = &c
					return
				}
			}
			why = errors.New("That person no longer exists.")
			return
		}
		for _, u := range s.People {
			if strings.EqualFold(u.Name, name) {
				why = errors.New("Someone already uses that name. Choose another.")
				// The link stays usable, so put it back.
				s.Invites = append(s.Invites, inv)
				return
			}
		}
		u := &User{ID: randomID(), Name: name, Role: inv.Role, All: inv.All, Servers: inv.Servers, Password: h, Added: time.Now().UTC()}
		s.People = append(s.People, u)
		c := *u
		who = &c
	})
	if err == nil {
		err = why
	}
	if err != nil {
		return nil, err
	}
	if inv.For != "" {
		a.auth.signOutPerson(who.ID, "")
	}
	return who, nil
}

// changeOwn lets anyone change their own name or password. The current
// password is asked for, so a session left open can't be used to take over.
func (a *App) changeOwn(r *http.Request, name, current, password string) error {
	u := currentUser(r)
	if !u.Password.matches(current) {
		return errors.New("Your current password isn't right.")
	}
	var h *PasswordHash
	if password != "" {
		if err := checkWebPassword(password); err != nil {
			return err
		}
		var err error
		if h, err = hashPassword(password); err != nil {
			return err
		}
	}
	if name != "" {
		var err error
		if name, err = checkName(name); err != nil {
			return err
		}
	}
	var why error
	err := a.store.update(func(s *Settings) {
		for _, o := range s.People {
			if name != "" && o.ID != u.ID && strings.EqualFold(o.Name, name) {
				why = errors.New("Someone already uses that name. Choose another.")
				return
			}
		}
		for _, o := range s.People {
			if o.ID == u.ID {
				if name != "" {
					o.Name = name
				}
				if h != nil {
					o.Password = h
				}
			}
		}
	})
	if err == nil {
		err = why
	}
	if err == nil && h != nil {
		if c, e := r.Cookie(sessionCookie); e == nil {
			a.auth.signOutPerson(u.ID, c.Value) // everywhere else
		}
	}
	return err
}

// ---- Routes ------------------------------------------------------------------

func (a *App) peopleRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/people", a.protect(func(w http.ResponseWriter, r *http.Request) {
		reply(w, 200, a.peopleView())
	}))
	mux.HandleFunc("PUT /api/people/{person}", a.protect(func(w http.ResponseWriter, r *http.Request) {
		var req accessRequest
		if readBody(w, r, &req) {
			done(w, a.changePerson(currentUser(r), r.PathValue("person"), req))
		}
	}))
	mux.HandleFunc("DELETE /api/people/{person}", a.protect(func(w http.ResponseWriter, r *http.Request) {
		done(w, a.removePerson(currentUser(r), r.PathValue("person")))
	}))
	mux.HandleFunc("POST /api/people/{person}/reset", a.protect(func(w http.ResponseWriter, r *http.Request) {
		tok, exp, err := a.invite(accessRequest{}, r.PathValue("person"))
		if err != nil {
			replyErr(w, 400, err)
			return
		}
		reply(w, 200, map[string]any{"token": tok, "expires": exp.Unix()})
	}))
	mux.HandleFunc("POST /api/invites", a.protect(func(w http.ResponseWriter, r *http.Request) {
		var req accessRequest
		if !readBody(w, r, &req) {
			return
		}
		tok, exp, err := a.invite(req, "")
		if err != nil {
			replyErr(w, 400, err)
			return
		}
		reply(w, 200, map[string]any{"token": tok, "expires": exp.Unix()})
	}))
	mux.HandleFunc("DELETE /api/invites/{invite}", a.protect(func(w http.ResponseWriter, r *http.Request) {
		done(w, a.cancelInvite(r.PathValue("invite")))
	}))
	mux.HandleFunc("PUT /api/account", a.protect(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Name, Current, Password string }
		if readBody(w, r, &req) {
			done(w, a.changeOwn(r, req.Name, req.Current, req.Password))
		}
	}))

	// Signed out: what a link is for, and using it. Both count as tries, so
	// links can't be guessed.
	mux.HandleFunc("POST /api/join/check", func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Token string }
		if !readBody(w, r, &req) {
			return
		}
		var inv *Invite
		ok, err := a.auth.attempt(r, func() bool { inv = a.findInvite(req.Token); return inv != nil })
		if err != nil {
			replyErr(w, 429, err)
			return
		}
		if !ok {
			replyErr(w, 404, errors.New("This link has been used, cancelled or has run out. Ask for a new one."))
			return
		}
		out := map[string]any{"role": inv.Role}
		if inv.For != "" {
			if u := a.store.person(inv.For); u != nil {
				out["for"] = u.Name
			}
		}
		reply(w, 200, out)
	})
	mux.HandleFunc("POST /api/join", func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Token, Name, Password, Zone string }
		if !readBody(w, r, &req) {
			return
		}
		var who *User
		var jerr error
		ok, err := a.auth.attempt(r, func() bool {
			if a.findInvite(req.Token) == nil {
				return false
			}
			who, jerr = a.join(req.Token, req.Name, req.Password)
			return true // a real link: mistakes in the form aren't guesses
		})
		switch {
		case err != nil:
			replyErr(w, 429, err)
		case !ok:
			replyErr(w, 404, errors.New("This link has been used, cancelled or has run out. Ask for a new one."))
		case jerr != nil:
			replyErr(w, 400, jerr)
		default:
			a.auth.signIn(w, r, who.ID)
			done(w, nil)
		}
	})
}

// visibleViews is the server list someone may see.
func (a *App) visibleViews(u *User) []ServerView {
	all := a.mgr.views()
	if u.Role == roleOwner || u.All {
		return all
	}
	out := []ServerView{}
	for _, v := range all {
		if mayUse(u, a.store.server(v.ID)) {
			out = append(out, v)
		}
	}
	return out
}
