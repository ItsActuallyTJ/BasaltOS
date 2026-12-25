package main

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// invitePerson makes an invite as the owner, joins with it, and returns the
// new person's cookie.
func invitePerson(t *testing.T, h http.Handler, owner *http.Cookie, name, body string) *http.Cookie {
	t.Helper()
	w := call(h, "POST", "/api/invites", body, owner)
	if w.Code != 200 {
		t.Fatalf("invite: %d %s", w.Code, w.Body)
	}
	var inv struct{ Token string }
	json.Unmarshal(w.Body.Bytes(), &inv)
	w = call(h, "POST", "/api/join", `{"token":"`+inv.Token+`","name":"`+name+`","password":"anotherpass1"}`)
	if w.Code != 200 || len(w.Result().Cookies()) == 0 {
		t.Fatalf("join: %d %s", w.Code, w.Body)
	}
	// The link works once.
	if w := call(h, "POST", "/api/join", `{"token":"`+inv.Token+`","name":"x`+name+`","password":"anotherpass1"}`); w.Code != 404 {
		t.Errorf("a used link worked again: %d", w.Code)
	}
	return w.Result().Cookies()[0]
}

func peopleRig(t *testing.T) (*App, http.Handler, *http.Cookie) {
	a, h, owner, _ := signedInApp(t)
	a.store.update(func(s *Settings) {
		s.Servers = append(s.Servers, &ServerConfig{ID: "t", Name: "T", Kind: "paper", Version: "26.3", Java: 21, MemoryMB: 1024, Port: 25566, Installed: true})
	})
	a.mgr = newManager(a.cfg, a.store)
	os.MkdirAll(a.cfg.serverDir("t"), 0o755)
	return a, h, owner
}

func TestRolesAndServers(t *testing.T) {
	_, h, owner := peopleRig(t)
	admin := invitePerson(t, h, owner, "Sam", `{"role":"admin","servers":["s","gone"]}`)
	mod := invitePerson(t, h, owner, "Kai", `{"role":"moderator","servers":["t"]}`)

	for _, c := range []struct {
		who  *http.Cookie
		req  string
		want int
	}{
		{admin, "GET /api/servers/s/files", 200},
		{admin, "PUT /api/servers/s/settings", 409}, // allowed; the empty request is wrong
		{admin, "GET /api/servers/t/files", 403},    // not their server
		{admin, "POST /api/servers/t/start", 403},
		{admin, "GET /api/wifi", 403},
		{admin, "POST /api/system/reboot", 403},
		{admin, "GET /api/people", 403},
		{admin, "PUT /api/backups/settings", 403},
		{admin, "GET /api/backups/cloud/key", 403},
		{admin, "GET /api/machine", 200},
		{admin, "PUT /api/servers/s/schedule", 200}, // an empty schedule
		{admin, "PUT /api/servers/t/schedule", 403},
		{mod, "PUT /api/servers/t/schedule", 403}, // the console, but not the timetable
		{mod, "GET /api/servers/t/players", 200},
		{mod, "GET /api/servers/t/sessions", 200},
		{mod, "GET /api/servers/s/sessions", 403},
		{mod, "GET /api/servers/t/files", 403},
		{mod, "GET /api/servers/t/addons", 403},
		{mod, "DELETE /api/servers/t", 403},
		{mod, "POST /api/servers", 403},
		{mod, "GET /api/backups", 403},
		{mod, "GET /api/servers/s/players", 403},
		{owner, "GET /api/servers/t/files", 200},
		{owner, "GET /api/people", 200},
	} {
		m, p, _ := strings.Cut(c.req, " ")
		if w := call(h, m, p, "{}", c.who); w.Code != c.want {
			t.Errorf("%s: %d, want %d (%s)", c.req, w.Code, c.want, strings.TrimSpace(w.Body.String()))
		}
	}

	// Each sees only their servers.
	var o struct{ Servers []ServerView }
	json.Unmarshal(call(h, "GET", "/api/overview", "", mod).Body.Bytes(), &o)
	if len(o.Servers) != 1 || o.Servers[0].ID != "t" {
		t.Errorf("moderator sees %+v", o.Servers)
	}
	var s struct{ Me PersonView }
	json.Unmarshal(call(h, "GET", "/api/session", "", admin).Body.Bytes(), &s)
	if s.Me.Name != "Sam" || s.Me.Role != "admin" || len(s.Me.Servers) != 1 || s.Me.Servers[0] != "s" {
		t.Errorf("admin's session: %+v (a server that doesn't exist should be dropped)", s.Me)
	}

	// A backup of someone else's server can't be started.
	if w := call(h, "POST", "/api/backups/run", `{"server":"t"}`, admin); w.Code != 403 {
		t.Errorf("backing up another's server: %d", w.Code)
	}
	if w := call(h, "POST", "/api/backups/run", `{}`, admin); w.Code != 403 {
		t.Errorf("backing up every server as an admin: %d", w.Code)
	}

	// A change of role applies at once, with no new sign-in.
	var p struct{ People []PersonView }
	json.Unmarshal(call(h, "GET", "/api/people", "", owner).Body.Bytes(), &p)
	var kai PersonView
	for _, x := range p.People {
		if x.Name == "Kai" {
			kai = x
		}
	}
	if w := call(h, "PUT", "/api/people/"+kai.ID, `{"role":"admin","all":true}`, owner); w.Code != 200 {
		t.Fatalf("change: %d %s", w.Code, w.Body)
	}
	if w := call(h, "GET", "/api/servers/s/files", "", mod); w.Code != 200 {
		t.Errorf("after becoming admin of all: %d", w.Code)
	}
	// Removing someone signs them out.
	if w := call(h, "DELETE", "/api/people/"+kai.ID, "", owner); w.Code != 200 {
		t.Fatalf("remove: %d %s", w.Code, w.Body)
	}
	if w := call(h, "GET", "/api/overview", "", mod); w.Code != 401 {
		t.Errorf("a removed person still gets in: %d", w.Code)
	}
}

func TestAdminKeepsServersTheyMake(t *testing.T) {
	a, h, owner := peopleRig(t)
	admin := invitePerson(t, h, owner, "Sam", `{"role":"admin","servers":[]}`)
	var s struct{ Me PersonView }
	json.Unmarshal(call(h, "GET", "/api/session", "", admin).Body.Bytes(), &s)
	a.store.update(func(st *Settings) {
		st.Servers = append(st.Servers, &ServerConfig{ID: "mine", Name: "Mine", Kind: "paper", Version: "26.3", Port: 25570, Installed: true, CreatedBy: s.Me.ID})
	})
	if w := call(h, "GET", "/api/servers/mine/players", "", admin); w.Code == 403 {
		t.Errorf("an admin can't use the server they made")
	}
	if w := call(h, "GET", "/api/servers/s/players", "", admin); w.Code != 403 {
		t.Errorf("an admin with no servers uses one: %d", w.Code)
	}
}

func TestOwnersStay(t *testing.T) {
	a, h, owner := peopleRig(t)
	me := a.store.view().People[0]
	if w := call(h, "PUT", "/api/people/"+me.ID, `{"role":"admin","all":true}`, owner); w.Code != 409 || !strings.Contains(w.Body.String(), "at least one owner") {
		t.Errorf("demoting the last owner: %d %s", w.Code, w.Body)
	}
	if w := call(h, "DELETE", "/api/people/"+me.ID, "", owner); w.Code != 409 || !strings.Contains(w.Body.String(), "yourself") {
		t.Errorf("removing yourself: %d %s", w.Code, w.Body)
	}
	if w := call(h, "POST", "/api/invites", `{"role":"boss"}`, owner); w.Code != 400 {
		t.Errorf("a made-up role: %d", w.Code)
	}
}

func TestSignInByName(t *testing.T) {
	_, h, owner := peopleRig(t)
	// With one person, the name can be left out, as before.
	if w := call(h, "POST", "/api/login", `{"password":"longenough1"}`); w.Code != 200 {
		t.Fatalf("one person, no name: %d %s", w.Code, w.Body)
	}
	invitePerson(t, h, owner, "Sam", `{"role":"moderator","all":true}`)
	for _, c := range []struct {
		body string
		want int
	}{
		{`{"name":"sam","password":"anotherpass1"}`, 200},
		{`{"name":"Owner","password":"longenough1"}`, 200},
		{`{"password":"longenough1"}`, 403}, // two people now: a name is needed
		{`{"name":"Sam","password":"longenough1"}`, 403},
		{`{"name":"Nobody","password":"anotherpass1"}`, 403},
	} {
		if w := call(h, "POST", "/api/login", c.body); w.Code != c.want {
			t.Errorf("%s: %d, want %d", c.body, w.Code, c.want)
		}
	}
	// Names are unique, whatever the case.
	w := call(h, "POST", "/api/invites", `{"role":"moderator","all":true}`, owner)
	var inv struct{ Token string }
	json.Unmarshal(w.Body.Bytes(), &inv)
	if w := call(h, "POST", "/api/join", `{"token":"`+inv.Token+`","name":"SAM","password":"anotherpass1"}`); w.Code != 400 || !strings.Contains(w.Body.String(), "already") {
		t.Errorf("a taken name: %d %s", w.Code, w.Body)
	}
	if w := call(h, "POST", "/api/join", `{"token":"`+inv.Token+`","name":"Robin","password":"anotherpass1"}`); w.Code != 200 {
		t.Errorf("the link should still work after a taken name: %d %s", w.Code, w.Body)
	}
}

func TestNewPasswordLinkAndOwnChanges(t *testing.T) {
	_, h, owner := peopleRig(t)
	sam := invitePerson(t, h, owner, "Sam", `{"role":"admin","all":true}`)
	var p struct{ People []PersonView }
	json.Unmarshal(call(h, "GET", "/api/people", "", owner).Body.Bytes(), &p)
	id := p.People[1].ID

	w := call(h, "POST", "/api/people/"+id+"/reset", "", owner)
	var inv struct{ Token string }
	json.Unmarshal(w.Body.Bytes(), &inv)
	var check struct{ For string }
	json.Unmarshal(call(h, "POST", "/api/join/check", `{"token":"`+inv.Token+`"}`).Body.Bytes(), &check)
	if check.For != "Sam" {
		t.Errorf("link is for %q", check.For)
	}
	if w := call(h, "POST", "/api/join", `{"token":"`+inv.Token+`","password":"brandnewpass1"}`); w.Code != 200 {
		t.Fatalf("new password: %d %s", w.Code, w.Body)
	}
	if w := call(h, "GET", "/api/overview", "", sam); w.Code != 401 {
		t.Errorf("old session survived a new password: %d", w.Code)
	}
	w = call(h, "POST", "/api/login", `{"name":"Sam","password":"brandnewpass1"}`)
	if w.Code != 200 {
		t.Fatalf("sign in with the new password: %d", w.Code)
	}
	sam = w.Result().Cookies()[0]

	// Changing your own needs your current password.
	if w := call(h, "PUT", "/api/account", `{"current":"wrong","password":"anotherone12"}`, sam); w.Code != 409 {
		t.Errorf("without the current password: %d", w.Code)
	}
	if w := call(h, "PUT", "/api/account", `{"current":"brandnewpass1","name":"Samantha","password":"anotherone12"}`, sam); w.Code != 200 {
		t.Errorf("own change: %d %s", w.Code, w.Body)
	}
	if w := call(h, "PUT", "/api/account", `{"current":"anotherone12","name":"owner"}`, sam); w.Code != 409 {
		t.Errorf("taking someone's name: %d", w.Code)
	}
	if w := call(h, "POST", "/api/login", `{"name":"samantha","password":"anotherone12"}`); w.Code != 200 {
		t.Errorf("sign in after own change: %d", w.Code)
	}
}

func TestResetFromTheScreenKeepsPeople(t *testing.T) {
	a, h, owner := peopleRig(t)
	sam := invitePerson(t, h, owner, "Sam", `{"role":"admin","all":true}`)
	a.auth.reset()
	var s struct{ NeedsSetup, Resetting bool }
	json.Unmarshal(call(h, "GET", "/api/session", "").Body.Bytes(), &s)
	if !s.NeedsSetup || !s.Resetting {
		t.Errorf("session during a reset: %+v", s)
	}
	if w := call(h, "GET", "/api/overview", "", sam); w.Code != 401 {
		t.Errorf("a reset should sign everyone out: %d", w.Code)
	}
	if w := call(h, "POST", "/api/setup", `{"code":"WRONG-CODE","password":"resetpass123"}`); w.Code != 403 {
		t.Errorf("wrong code: %d", w.Code)
	}
	if w := call(h, "POST", "/api/setup", `{"code":"`+a.auth.code()+`","password":"resetpass123"}`); w.Code != 200 {
		t.Fatalf("reset: %d %s", w.Code, w.Body)
	}
	if n := len(a.store.view().People); n != 2 {
		t.Errorf("people after reset: %d", n)
	}
	if w := call(h, "POST", "/api/login", `{"name":"Owner","password":"resetpass123"}`); w.Code != 200 {
		t.Errorf("owner with the new password: %d", w.Code)
	}
	if w := call(h, "POST", "/api/setup", `{"code":"`+a.auth.code()+`","password":"resetpass456"}`); w.Code != 409 {
		t.Errorf("setup again after the reset: %d", w.Code)
	}
}

func TestOldPasswordBecomesOwner(t *testing.T) {
	dir := t.TempDir()
	hash, _ := hashPassword("longenough1")
	b, _ := json.Marshal(map[string]any{"schema": 1, "admin": hash, "servers": []any{}})
	path := filepath.Join(dir, "state.json")
	os.WriteFile(path, b, 0o600)
	st, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.migratePeople(); err != nil {
		t.Fatal(err)
	}
	v := st.view()
	if v.Admin != nil || len(v.People) != 1 || v.People[0].Role != roleOwner || !v.People[0].Password.matches("longenough1") {
		t.Errorf("after moving: admin %v, people %+v", v.Admin, v.People)
	}
	again, _ := openStore(path)
	if p := again.view().People; len(p) != 1 || p[0].ID != v.People[0].ID {
		t.Errorf("not saved: %+v", p)
	}
}

// Every route in routeNeeds must exist, so a typo can't quietly leave a
// route owner-only, and every route not in it must be owner-only on purpose.
func TestRouteNeedsMatchRealRoutes(t *testing.T) {
	re := regexp.MustCompile(`HandleFunc\("([A-Z]+ /api/[^"]*)"`)
	have := map[string]bool{}
	files, _ := filepath.Glob("*.go")
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		b, _ := os.ReadFile(f)
		for _, m := range re.FindAllSubmatch(b, -1) {
			have[string(m[1])] = true
		}
	}
	for p := range routeNeeds {
		if !have[p] {
			t.Errorf("routeNeeds lists %q, which isn't a route", p)
		}
	}
	// Owner-only, signed out, or open to all: everything else.
	ownerOnly := 0
	for p := range have {
		if _, ok := routeNeeds[p]; !ok {
			ownerOnly++
		}
	}
	if ownerOnly < 30 {
		t.Errorf("only %d routes are owner-only; check routeNeeds", ownerOnly)
	}
}
