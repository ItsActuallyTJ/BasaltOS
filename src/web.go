package main

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

//go:embed web
var webFiles embed.FS

type App struct {
	cfg     Config
	store   *Store
	auth    *Auth
	mgr     *Manager
	stats   *Sampler
	wifi    *Wifi
	ts      *Tailscale
	certs   *Certs // nil if HTTPS could not be set up
	upd     *Updates
	backups *Backups
	restart *Restarts
	sched   *Schedule
	sftp    *SFTPServer
	health  *DiskHealthCheck
	setupMu sync.Mutex
	// addonLocks lets one add-on change at a time happen on each server,
	// while other servers' go ahead (#149).
	addonLocks keyedLocks
}

// keyedLocks is a lock for each key, made when first asked for.
type keyedLocks struct {
	mu sync.Mutex
	m  map[string]*sync.Mutex
}

func (k *keyedLocks) of(key string) *sync.Mutex {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.m == nil {
		k.m = map[string]*sync.Mutex{}
	}
	if k.m[key] == nil {
		k.m[key] = &sync.Mutex{}
	}
	return k.m[key]
}

func runDaemon(cfg Config) error {
	if err := os.MkdirAll(cfg.RunDir, 0o700); err != nil {
		return err
	}
	st, err := openStore(cfg.statePath())
	if err != nil {
		return err
	}
	if err := st.migratePeople(); err != nil {
		return err
	}
	a := &App{cfg: cfg, store: st, auth: newAuth(), mgr: newManager(cfg, st), stats: &Sampler{}, wifi: newWifi(cfg), ts: newTailscale(cfg, st)}
	a.health = newDiskHealth(cfg, func(key, text string) { a.mgr.alerts.send("disk", key, text) })
	a.backups = newBackups(cfg, st, a.mgr)
	a.restart = newRestarts(a.mgr, a.backups)
	a.sched = newSchedule(a.mgr, a.backups.zone)
	a.sftp = newSFTPServer(a)
	a.mgr.lastBackup = a.backups.lastBackup
	a.mgr.busy = func() bool {
		if a.backups.work.TryLock() {
			a.backups.work.Unlock()
			return false
		}
		return true
	}
	a.upd = newUpdates(cfg, st, func() error {
		// Every server is backed up once it has stopped, so a world is safe
		// even if the update went wrong.
		go func() {
			a.mgr.stopAll()
			a.backups.all("before-update", false)
			if err := a.power("reboot"); err != nil {
				log.Print(err)
			}
		}()
		return nil
	})
	a.upd.alerts = a.mgr.alerts
	a.upd.resume()
	if err := a.mgr.refreshFirewall(); err != nil {
		log.Print(err) // the web page must still come up, so it can be fixed
	}

	// The attached screen talks to this socket, which only root can open.
	os.Remove(cfg.socketPath())
	sock, err := net.Listen("unix", cfg.socketPath())
	if err != nil {
		return err
	}
	if err := os.Chmod(cfg.socketPath(), 0o600); err != nil {
		return err
	}
	ln, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		return err
	}
	web := &http.Server{Handler: a.routes(), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute, MaxHeaderBytes: 64 << 10}
	local := &http.Server{Handler: a.consoleRoutes(), ReadHeaderTimeout: 10 * time.Second}
	fail := make(chan error, 3)
	go func() { fail <- web.Serve(ln) }()
	go func() { fail <- local.Serve(sock) }()
	log.Printf("BasaltOS %s: web UI on %s", version, ln.Addr())
	// HTTPS is a second door, not the only one: if it can't open, the page
	// still works over plain HTTP.
	if c, err := newCerts(cfg); err != nil {
		log.Printf("https: %v", err)
	} else if tl, err := net.Listen("tcp", cfg.TLS); err != nil {
		log.Printf("https: %v", err)
	} else {
		a.certs = c
		web.TLSConfig = c.tlsConfig()
		go func() {
			if err := web.ServeTLS(tl, "", ""); err != nil && !errors.Is(err, http.ErrServerClosed) {
				log.Printf("https: %v", err)
			}
		}()
		log.Printf("web UI over HTTPS on %s", tl.Addr())
	}
	if cfg.Dev && st.count() == 0 {
		log.Printf("setup code: %s", a.auth.code())
	}

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer cancel()
	a.mgr.recoverRebuilds() // before anything starts on a half-made folder
	a.mgr.cleanDeleted()
	go a.mgr.startWanted()
	go a.mgr.pollPlayers(ctx)
	go a.mgr.sleepRun(ctx)
	go a.stats.run(ctx, a.mgr)
	go a.mgr.history.run(ctx, a.stats, a.mgr)
	go a.mgr.sessions.run(ctx)
	go a.mgr.guardFirewall(ctx)
	go a.mgr.javaUpkeep(ctx)
	a.wifi.roam = func() bool { return readSetting(a.store, func(s *Settings) bool { return s.WifiRoam }) }
	go a.wifi.keepOne(ctx)
	a.ts.changed = func() {
		if err := a.mgr.refreshFirewall(); err != nil {
			log.Print(err)
		}
		if a.certs != nil {
			a.certs.poke()
		}
	}
	go a.ts.resume()
	go a.upd.run(ctx)
	go a.mgr.alerts.run(ctx)
	go a.backups.run(ctx)
	go a.restart.run(ctx)
	go a.sched.run(ctx)
	go a.sftp.run(ctx)
	go a.health.run(ctx)
	if a.certs != nil {
		go a.certs.keepTailscaleCert(ctx, a.ts)
	}
	if !cfg.Dev {
		go a.mgr.portmap.run(ctx)
	}
	// The relay works in dev mode too, against a relay given in BASALT_RELAY.
	if !cfg.Dev || os.Getenv("BASALT_RELAY") != "" {
		go a.mgr.relays.run(ctx)
	}
	select {
	case err = <-fail:
	case <-ctx.Done():
		log.Print("stopping game servers")
	}
	a.mgr.stopAll()
	a.mgr.history.save()
	a.mgr.sessions.save()
	if !cfg.Dev {
		a.mgr.portmap.removeAll() // routers forget them within the hour anyway
	}
	web.Close()
	local.Close()
	return err
}

// ---- Helpers -------------------------------------------------------------

func reply(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func replyErr(w http.ResponseWriter, code int, err error) {
	reply(w, code, map[string]string{"error": err.Error()})
}

func done(w http.ResponseWriter, err error) {
	if err != nil {
		replyErr(w, http.StatusConflict, err)
		return
	}
	reply(w, 200, map[string]bool{"ok": true})
}

func readBody(w http.ResponseWriter, r *http.Request, v any) bool {
	return readBodyUpTo(w, r, v, 64<<10)
}

func readBodyUpTo(w http.ResponseWriter, r *http.Request, v any, limit int64) bool {
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, limit)).Decode(v); err != nil {
		replyErr(w, 400, errors.New("That request could not be read."))
		return false
	}
	return true
}

// protect lets in only someone signed in, and only to what their role
// allows (routeNeeds in people.go). Their role is read afresh each time.
func (a *App) protect(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		u := a.store.person(a.auth.person(r))
		if u == nil {
			replyErr(w, 401, errors.New("Sign in to continue."))
			return
		}
		if !a.mayDo(u, r) {
			replyErr(w, 403, errors.New("Your role doesn't allow this. Ask an owner of this machine."))
			return
		}
		h(w, withUser(r, u))
	}
}

// ---- Web UI and API ------------------------------------------------------

func (a *App) routes() http.Handler {
	mux := http.NewServeMux()
	sub, _ := fs.Sub(webFiles, "web")
	static, err := loadStatic(sub)
	if err != nil {
		panic(err) // the files are built into the program, so this can't happen
	}
	mux.Handle("GET /", static)

	mux.HandleFunc("GET /api/session", func(w http.ResponseWriter, r *http.Request) {
		people := a.store.count()
		out := map[string]any{"needsSetup": people == 0 || a.auth.isResetting(), "resetting": a.auth.isResetting() && people > 0,
			"signedIn": false, "onePerson": people == 1}
		if u := a.store.person(a.auth.person(r)); u != nil {
			out["signedIn"], out["me"] = true, viewPerson(u)
		}
		reply(w, 200, out)
	})
	mux.HandleFunc("POST /api/setup", a.setup)
	mux.HandleFunc("POST /api/login", a.login)
	mux.HandleFunc("POST /api/logout", func(w http.ResponseWriter, r *http.Request) {
		a.auth.signOut(w, r)
		done(w, nil)
	})

	mux.HandleFunc("GET /api/overview", a.protect(func(w http.ResponseWriter, r *http.Request) {
		reply(w, 200, map[string]any{"system": a.system(), "servers": a.visibleViews(currentUser(r))})
	}))
	mux.HandleFunc("GET /api/versions/{kind}", a.protect(func(w http.ResponseWriter, r *http.Request) {
		p, ok := providers[r.PathValue("kind")]
		if !ok {
			replyErr(w, 404, errors.New("Unknown server type."))
			return
		}
		l, err := p.Versions(r.Context())
		if err != nil {
			replyErr(w, 502, err)
			return
		}
		reply(w, 200, l)
	}))
	mux.HandleFunc("POST /api/servers", a.protect(func(w http.ResponseWriter, r *http.Request) {
		var req CreateRequest
		if !readBody(w, r, &req) {
			return
		}
		req.by = currentUser(r).ID
		id, err := a.mgr.create(r.Context(), req)
		if err != nil {
			replyErr(w, 400, err)
			return
		}
		reply(w, 201, map[string]string{"id": id})
	}))
	mux.HandleFunc("POST /api/servers/{id}/start", a.protect(func(w http.ResponseWriter, r *http.Request) {
		done(w, a.mgr.start(r.PathValue("id")))
	}))
	mux.HandleFunc("POST /api/servers/{id}/stop", a.protect(func(w http.ResponseWriter, r *http.Request) {
		done(w, a.mgr.stop(r.PathValue("id"), false))
	}))
	mux.HandleFunc("POST /api/servers/{id}/restart", a.protect(func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if err := a.mgr.stop(id, true); err != nil {
			done(w, err)
			return
		}
		done(w, a.mgr.start(id))
	}))
	mux.HandleFunc("POST /api/servers/{id}/command", a.protect(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Line string }
		if readBody(w, r, &req) {
			done(w, a.mgr.command(r.PathValue("id"), req.Line))
		}
	}))
	mux.HandleFunc("DELETE /api/servers/{id}", a.protect(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Name string }
		if !readBody(w, r, &req) {
			return
		}
		s := a.store.server(r.PathValue("id"))
		if s == nil || req.Name != s.Name {
			replyErr(w, 400, errors.New("Type the server's exact name to delete it."))
			return
		}
		// A last backup, kept like the others, in case it was a mistake.
		if l := a.mgr.get(s.ID); l != nil && s.Installed {
			l.mu.Lock()
			alive := l.busy()
			l.mu.Unlock()
			if !alive {
				if _, err := a.backups.backup(s.ID, "before-delete"); err != nil {
					log.Printf("backup before deleting %s: %v", s.ID, err)
				}
			}
		}
		done(w, a.mgr.remove(s.ID))
	}))
	mux.HandleFunc("GET /api/servers/{id}/console", a.protect(a.console))
	mux.HandleFunc("POST /api/system/{action}", a.protect(func(w http.ResponseWriter, r *http.Request) {
		done(w, a.power(r.PathValue("action")))
	}))

	a.machineRoutes(mux)
	a.serverRoutes(mux)
	a.tailscaleRoutes(mux)
	a.backupRoutes(mux)
	a.copyRoutes(mux)
	a.updateRoutes(mux)
	a.wifiRoutes(mux)
	a.addonRoutes(mux)
	a.packRoutes(mux)
	a.cloudRoutes(mux)
	a.versionRoutes(mux)
	a.alertRoutes(mux)
	a.bedrockRoutes(mux)
	a.packUpdateRoutes(mux)
	a.restartRoutes(mux)
	a.prepareRoutes(mux)
	a.sleepRoutes(mux)
	a.scheduleRoutes(mux)
	a.playerRoutes(mux)
	a.fileRoutes(mux)
	a.peopleRoutes(mux)
	a.archiveRoutes(mux)
	a.gameRoutes(mux)
	a.checklistRoutes(mux)
	a.sftpRoutes(mux)
	a.batchRoutes(mux)
	a.mapVoiceRoutes(mux)
	a.twoFactorRoutes(mux)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		// Another website cannot add this header without our permission, so
		// requiring it stops a hostile page from using your signed-in browser.
		if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Header.Get("X-Basalt") != "1" {
			replyErr(w, 403, errors.New("Request blocked."))
			return
		}
		mux.ServeHTTP(w, r)
	})
}

func (a *App) setup(w http.ResponseWriter, r *http.Request) {
	var req struct{ Code, Name, Password, Zone string }
	if !readBody(w, r, &req) {
		return
	}
	a.setupMu.Lock()
	defer a.setupMu.Unlock()
	resetting := a.auth.isResetting()
	if a.store.count() > 0 && !resetting {
		replyErr(w, 409, errors.New("This machine is already set up. Sign in instead."))
		return
	}
	ok, err := a.auth.attempt(r, func() bool { return a.auth.codeMatches(req.Code) })
	if err != nil {
		replyErr(w, 429, err)
		return
	}
	if !ok {
		replyErr(w, 403, errors.New("That code does not match the one on the machine's screen."))
		return
	}
	if err := checkWebPassword(req.Password); err != nil {
		replyErr(w, 400, err)
		return
	}
	name := "Owner"
	if strings.TrimSpace(req.Name) != "" {
		if name, err = checkName(req.Name); err != nil {
			replyErr(w, 400, err)
			return
		}
	}
	h, err := hashPassword(req.Password)
	if err != nil {
		replyErr(w, 500, err)
		return
	}
	// A reset from the screen gives the first owner a new password. Their
	// name stays, unless a new one was typed.
	var who string
	err = a.store.update(func(s *Settings) {
		for _, u := range s.People {
			if u.Role == roleOwner {
				// Someone at the machine may have lost the phone too.
				u.Password, u.TwoFactor, who = h, nil, u.ID
				if strings.TrimSpace(req.Name) != "" {
					u.Name = name
				}
				return
			}
		}
		u := &User{ID: randomID(), Name: name, Role: roleOwner, All: true, Password: h, Added: time.Now().UTC()}
		s.People, who = append(s.People, u), u.ID
		s.Admin = nil
	})
	if err != nil {
		replyErr(w, 500, err)
		return
	}
	a.auth.doneSetup()
	a.auth.signIn(w, r, who)
	a.noteZone(req.Zone)
	done(w, nil)
}

func (a *App) login(w http.ResponseWriter, r *http.Request) {
	var req struct{ Name, Password, Code, Zone string }
	if !readBody(w, r, &req) {
		return
	}
	people := a.store.view().People
	if len(people) == 0 {
		replyErr(w, 409, errors.New("This machine is not set up yet."))
		return
	}
	// With one person the name can be left out, as before there were more.
	var who *User
	name := strings.Join(strings.Fields(req.Name), " ")
	for _, u := range people {
		if strings.EqualFold(u.Name, name) || (name == "" && len(people) == 1) {
			who = u
		}
	}
	// With two-step sign-in on, the code is checked in the same try, so a
	// right password doesn't clear the count of wrong codes from here.
	var pwOK bool
	var cerr error
	ok, err := a.auth.attempt(r, func() bool {
		if who == nil {
			dummyHash().matches(req.Password) // take as long as a real check
			return false
		}
		pwOK = len(req.Password) <= 1000 && who.Password.matches(req.Password)
		if !pwOK || who.TwoFactor == nil {
			return pwOK
		}
		cerr = a.checkCode(who, req.Code)
		return cerr == nil
	})
	if err != nil {
		replyErr(w, 429, err)
		return
	}
	// 403, not 401: the page takes 401 to mean "signed out".
	if pwOK && cerr != nil {
		reply(w, 403, map[string]any{"error": cerr.Error(), "needCode": true})
		return
	}
	if !ok {
		if len(people) == 1 {
			replyErr(w, 403, errors.New("That password is not right."))
		} else {
			replyErr(w, 403, errors.New("That name and password don't match."))
		}
		return
	}
	a.auth.signIn(w, r, who.ID)
	a.noteZone(req.Zone)
	done(w, nil)
}

// noteZone remembers the person's time zone, which their browser knows and
// the machine doesn't, so nightly backups run at night for them.
func (a *App) noteZone(z string) {
	if z == "" || len(z) > 64 || z == readSetting(a.store, func(s *Settings) string { return s.Zone }) {
		return
	}
	if _, err := time.LoadLocation(z); err != nil {
		return
	}
	if err := a.store.update(func(s *Settings) { s.Zone = z }); err != nil {
		log.Printf("saving the time zone: %v", err)
	}
}

// console streams a server's output to the browser as it happens.
func (a *App) console(w http.ResponseWriter, r *http.Request) {
	l := a.mgr.get(r.PathValue("id"))
	if l == nil {
		replyErr(w, 404, errors.New("That server no longer exists."))
		return
	}
	rc := http.NewResponseController(w)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	backlog, ch := l.subscribe()
	defer l.unsubscribe(ch)
	if backlog == nil {
		backlog = []string{}
	}
	send := func(event string, v any) bool {
		b, _ := json.Marshal(v)
		_, err := w.Write([]byte("event: " + event + "\ndata: " + string(b) + "\n\n"))
		return err == nil && rc.Flush() == nil
	}
	if !send("backlog", backlog) {
		return
	}
	tick := time.NewTicker(20 * time.Second)
	defer tick.Stop()
	for {
		select {
		case line, ok := <-ch:
			if !ok || !send("line", line) {
				return
			}
		case <-tick.C:
			if u := a.store.person(a.auth.person(r)); u == nil || !mayUse(u, a.store.server(r.PathValue("id"))) || !send("ping", nil) {
				return
			}
		case <-r.Context().Done():
			return
		}
	}
}

// power saves every world before the machine goes down.
func (a *App) power(action string) error {
	if action != "reboot" && action != "poweroff" {
		return errors.New("Unknown action.")
	}
	if a.cfg.Dev {
		return errors.New("Not available in dev mode.")
	}
	go func() {
		a.mgr.stopAll()
		if out, err := exec.Command("systemctl", action).CombinedOutput(); err != nil {
			log.Printf("%s: %v %s", action, err, out)
		}
	}()
	return nil
}

// ---- The attached screen's socket ----------------------------------------

type ConsoleStatus struct {
	System    SystemView   `json:"system"`
	Servers   []ServerView `json:"servers"`
	SetupCode string       `json:"setupCode"`
	Resetting bool         `json:"resetting"` // the code sets a new owner password
	Screen    string       `json:"screen"`    // whose console to show, if any
	Lines     []string     `json:"lines"`
}

func (a *App) consoleRoutes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /status", func(w http.ResponseWriter, r *http.Request) {
		s := ConsoleStatus{System: a.system(), Servers: a.mgr.views()}
		if l := a.mgr.get(readSetting(a.store, func(s *Settings) string { return s.Screen })); l != nil {
			s.Screen, s.Lines = l.id, l.tail(200)
		}
		if a.store.count() == 0 || a.auth.isResetting() {
			s.SetupCode, s.Resetting = a.auth.code(), a.store.count() > 0
		}
		reply(w, 200, s)
	})
	mux.HandleFunc("POST /reset-password", func(w http.ResponseWriter, r *http.Request) {
		a.setupMu.Lock()
		defer a.setupMu.Unlock()
		a.auth.reset()
		done(w, nil)
	})
	// Remembered, so a monitor left on the console shows it after a reboot.
	mux.HandleFunc("POST /screen", func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Server string }
		if readBody(w, r, &req) {
			done(w, a.store.update(func(s *Settings) { s.Screen = req.Server }))
		}
	})
	mux.HandleFunc("POST /power/{action}", func(w http.ResponseWriter, r *http.Request) {
		done(w, a.power(r.PathValue("action")))
	})
	// Joining Wi-Fi from the machine's own keyboard is how a box with no
	// cable gets online at all, so the web page can be reached.
	mux.HandleFunc("GET /wifi", func(w http.ResponseWriter, r *http.Request) {
		reply(w, 200, a.wifi.status(true))
	})
	mux.HandleFunc("POST /wifi/join", a.wifiJoin)
	return mux
}

func consoleClient(cfg Config) *http.Client {
	return &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", filepath.Clean(cfg.socketPath()))
		}}}
}
