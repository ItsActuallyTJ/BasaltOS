package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"
)

type Status string

const (
	Installing Status = "installing"
	Failed     Status = "failed" // install did not finish
	Stopped    Status = "stopped"
	Starting   Status = "starting"
	Running    Status = "running"
	Stopping   Status = "stopping"
	Crashed    Status = "crashed"
)

func (s Status) alive() bool { return s == Starting || s == Running || s == Stopping }

const (
	firstPort     = 25565
	minMemoryMB   = 1024
	systemReserve = 512 // kept free for BasaltOS itself
	keepLines     = 1000
	stopTimeout   = 60 * time.Second
)

// Live is the part of a server that is not saved: what it is doing now.
type Live struct {
	id string
	// onPlayer hears players join and leave; set before the game starts.
	onPlayer func(name, verb string)

	mu       sync.Mutex
	status   Status
	starting bool   // start has claimed it and is getting ready, outside the Manager's lock
	message  string // why it failed or crashed
	progress int    // install percentage
	since    time.Time
	cmd      *exec.Cmd
	stdin    io.WriteCloser
	done     chan struct{} // closed when the process has exited
	players  *PingResult
	pid      int
	changed  bool // add-ons or files changed since it started
	lines    []string
	subs     map[chan string]struct{}
	deleted  bool

	tick, tickNext *TickStats
	// Preparing the world: Chunky's progress, and whether it was added
	// since the server started, so it isn't loaded yet.
	prep          *PrepareView
	chunkyPending bool
	// Sleeping: stopped for being empty, with basaltd answering on its port.
	sleeping   bool
	waker      *waker
	emptySince time.Time
	tickAsked  time.Time

	rule   *ruleAsk // the game rule we wait to hear about (game_rules.go)
	ruleMu sync.Mutex

	size   int64 // of its folder
	sizeAt time.Time

	crashes []time.Time // recent crashes, for giving up on a server that keeps crashing

	// Players through BasaltOS Relay: their connections waiting to log in, by
	// local port, and the real addresses of those on now, by name.
	relayPorts map[int]relayPort
	relayNames map[string]string

	// sessions hears who joins and leaves; set before the game starts.
	sessions *Sessions
}

type Manager struct {
	jars    jarCache // what each plugin or mod says about itself
	cfg     Config
	store   *Store
	javas   map[int]string // read through javaList: a download adds to it
	javaMu  sync.Mutex
	javaGet sync.Mutex // one Java download at a time
	// javaUse counts the processes running from each Java's folder, so an
	// update never removes one in use (javas.go).
	javaUse map[string]int
	packs   *Packs
	// history: each server's numbers over the last week
	history *History
	// sessions: who played when on each server, for the last five weeks
	sessions *Sessions

	firewallDown atomic.Bool
	fwMu         sync.Mutex      // one firewall change at a time; guards fwRunning and fwLast
	fwRunning    map[string]bool // servers whose game is running, for their web map and voice ports
	fwLast       string          // the rules last set
	portmap      *Portmap
	playersMu    sync.Mutex // one whitelist, operator or ban change at a time
	crash        crashRule  // when a crashed server is started again
	// lookupPlayer finds a Minecraft account by name; tests replace it.
	lookupPlayer func(ctx context.Context, name string) (proper, uuid string, err error)
	relays       *Relays
	alerts       *Alerts

	mu       sync.Mutex // guards live, and makes create/start/delete one at a time
	live     map[string]*Live
	stopping bool
	// removeAll deletes a deleted server's folder; tests check what it holds.
	removeAll func(string) error
	// releaseRelay tells the relay a deleted server's address can go.
	releaseRelay func(token string)

	updates addonUpdates // what Modrinth said about each server's add-ons

	lastBackup func() map[string]int64            // set once backups are ready
	busy       func() bool                        // a backup or restore is running; set with lastBackup
	wakeStart  func(id string) error              // start, unless a test replaces it
	sleepNow   func(id string, minutes int) error // sleep, unless a test replaces it
	fetch      func(ctx context.Context, a *Artifact, path string, progress func(done, total int64)) error
}

func newManager(cfg Config, st *Store) *Manager {
	m := &Manager{cfg: cfg, store: st, javas: installedJavas(cfg), packs: newPacks(cfg), live: map[string]*Live{}, fetch: download, crash: defaultCrashRule, fwRunning: map[string]bool{}, removeAll: os.RemoveAll}
	m.alerts = newAlerts(cfg, st)
	m.portmap = newPortmap(m.wantedForwards)
	m.history = newHistory(cfg)
	m.sessions = newSessions(cfg)
	m.relays = newRelays(cfg, m.wantedRelays, m.saveRelay)
	m.relays.admit, m.relays.arrived = m.relayAdmit, m.relayArrived
	m.releaseRelay = func(token string) { go m.relays.release(context.Background(), token) }
	for _, s := range st.view().Servers {
		l := newLive(s.ID)
		if !s.Installed {
			l.status, l.message = Failed, "Setting it up was interrupted. Delete this server and create it again."
		}
		m.live[s.ID] = l
	}
	return m
}

func newLive(id string) *Live {
	return &Live{id: id, status: Stopped, since: time.Now(), subs: map[chan string]struct{}{}}
}

func (m *Manager) get(id string) *Live {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.live[id]
}

func (l *Live) set(s Status, msg string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.status, l.message, l.since = s, msg, time.Now()
	if s != Running {
		l.players = nil
	}
}

// ---- Create --------------------------------------------------------------

type CreateRequest struct {
	Name     string `json:"name"`
	Kind     string `json:"kind"`
	Version  string `json:"version"`
	MemoryMB int    `json:"memoryMB"`
	Port     int    `json:"port"` // 0 picks a free one
	Eula     bool   `json:"eula"`
	Pack     string `json:"pack"` // an uploaded modpack, which then decides kind and version
	Public   bool   `json:"public"`
	Relay    bool   `json:"relay"`
	by       string // the person making it
}

var notSlug = regexp.MustCompile(`[^a-z0-9]+`)

func newID(name string) string {
	slug := strings.Trim(notSlug.ReplaceAllString(strings.ToLower(name), "-"), "-")
	if len(slug) > 24 {
		slug = strings.Trim(slug[:24], "-")
	}
	if slug == "" {
		slug = "server"
	}
	b := make([]byte, 3)
	rand.Read(b)
	return slug + "-" + hex.EncodeToString(b)
}

// serverName tidies a name typed for a new server, or says it won't do.
func serverName(s string) (string, bool) {
	s = strings.TrimSpace(s)
	ok := s != "" && utf8.RuneCountInString(s) <= 40 && !strings.ContainsFunc(s, func(c rune) bool { return c < 32 || c == 127 })
	return s, ok
}

func (m *Manager) create(ctx context.Context, r CreateRequest) (string, error) {
	var ok bool
	if r.Name, ok = serverName(r.Name); !ok {
		return "", errors.New("Give the server a name of 1 to 40 characters.")
	}
	if !r.Eula {
		return "", errors.New("Accept the Minecraft EULA to create a server.")
	}
	var pk *pack
	if r.Pack != "" {
		var err error
		if pk, err = m.packs.take(r.Pack); err != nil {
			return "", err
		}
		// Kept for another try if anything below fails; used up otherwise.
		defer func() {
			if pk != nil {
				m.packs.give(pk)
			}
		}()
		r.Kind, r.Version = pk.info.Kind, pk.info.Version
	}
	p, ok := providers[r.Kind]
	if !ok {
		return "", errors.New("Choose Paper, Purpur, Fabric, Quilt, NeoForge, Forge or vanilla.")
	}
	if !releaseVersion.MatchString(r.Version) {
		return "", errors.New("Choose a Minecraft version.")
	}
	usable := totalMemoryMB() - systemReserve
	if r.MemoryMB < minMemoryMB || memoryLimit(r.MemoryMB) > usable {
		return "", fmt.Errorf("Choose between %d MB and %d MB of memory.", minMemoryMB, maxHeapMB(usable))
	}
	if r.Port != 0 {
		if err := checkPortNumber(m.cfg, r.Port); err != nil {
			return "", err
		}
	}
	var art *Artifact
	var err error
	if b := buildResolvers[r.Kind]; pk != nil && pk.info.Loader != "" && b != nil {
		art, err = b.resolveBuild(ctx, r.Version, pk.info.Loader)
	} else {
		art, err = p.Resolve(ctx, r.Version)
	}
	if err != nil {
		return "", err
	}
	now := time.Now().UTC()
	s := &ServerConfig{Name: r.Name, Kind: r.Kind, Version: r.Version, MemoryMB: r.MemoryMB, Port: r.Port, CreatedBy: r.by,
		Public: r.Public && !r.Relay, Relay: r.Relay, EulaAccepted: now}
	var u unpacker
	var done func()
	if pk != nil {
		used := pk
		u, done = used, used.remove
	}
	id, err := m.add(s, art, u, done)
	if err == nil {
		pk = nil // it belongs to the install now
	}
	return id, err
}

// add saves a new server and installs it in the background, with files from
// u if there are any. done runs when the install is over.
func (m *Manager) add(s *ServerConfig, art *Artifact, u unpacker, done func()) (string, error) {
	return m.addServer(s, art, u, done, true)
}

// addServer is add, with the choice of starting it once it's installed. A
// copy made to try things on waits to be started.
func (m *Manager) addServer(s *ServerConfig, art *Artifact, u unpacker, done func(), start bool) (string, error) {
	if !m.canRunJava(art.Java) {
		return "", javaError(s.Version, art.Java)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	s.ID, s.Build, s.Channel, s.Java, s.Flags, s.Loader = newID(s.Name), art.Build, art.Channel, art.Java, art.Flags, art.Loader
	s.WantRunning, s.Created = start, time.Now().UTC()
	others := m.store.view().Servers
	none := func(*ServerConfig, int) bool { return false }
	if s.Port == 0 {
		for s.Port = firstPort; portOwner(others, "both", s.Port, none) != ""; s.Port++ {
		}
	} else if o := portOwner(others, "both", s.Port, none); o != "" {
		return "", portTaken(s.Port, o)
	}
	if err := m.store.update(func(st *Settings) { st.Servers = append(st.Servers, s) }); err != nil {
		return "", err
	}
	if err := m.refreshFirewall(); err != nil {
		log.Print(err)
	}
	l := newLive(s.ID)
	l.status = Installing
	m.live[s.ID] = l
	saved := *s
	go m.install(l, &saved, art, u, done, start)
	return s.ID, nil
}

// maxHeapMB is the largest heap whose memoryLimit fits in usable.
func maxHeapMB(usable int) int {
	h := usable * 4 / 5
	if h < 768*4 {
		h = usable - 768
	}
	return h / 256 * 256
}

func (m *Manager) install(l *Live, s *ServerConfig, art *Artifact, u unpacker, done func(), start bool) {
	if done != nil {
		defer done()
	}
	err := m.buildFolder(l, s, art, u)
	if err == nil {
		err = m.store.updateServer(s.ID, func(c *ServerConfig) { c.Installed = true })
	}
	if err != nil {
		log.Printf("install %s: %v", s.ID, err)
		os.RemoveAll(m.cfg.serverDir(s.ID))
		l.set(Failed, err.Error())
		return
	}
	l.set(Stopped, "")
	if !start {
		return
	}
	if err := m.start(s.ID); err != nil {
		l.set(Stopped, err.Error())
	}
}

// unpacker puts files into a new server's folder: an uploaded modpack, or a
// backup being restored.
type unpacker interface{ unpack(dir string) error }

// buildFolder makes a server's folder from nothing, as for its first start.
func (m *Manager) buildFolder(l *Live, s *ServerConfig, art *Artifact, u unpacker) error {
	err := m.prepareFolder(l, s, art, u)
	if _, ok := loaders[s.Kind]; err == nil && ok {
		err = m.runInstaller(l, s)
	}
	return err
}

// prepareFolder writes the files a server needs before its first start. This
// is the only time the control service writes into a server's folder. Once the
// game account owns it, a plugin could plant a link there and trick a root
// process into overwriting a system file.
func (m *Manager) prepareFolder(l *Live, s *ServerConfig, art *Artifact, pk unpacker) error {
	dir := m.cfg.serverDir(s.ID)
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		return err
	}
	if err := os.Mkdir(dir, 0o750); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	jar := "server.jar"
	if lk, ok := loaders[s.Kind]; ok {
		jar = lk.installer
	}
	err := m.fetch(ctx, art, filepath.Join(dir, jar), func(done, total int64) {
		if total > 0 {
			l.mu.Lock()
			l.progress = int(done * 100 / total)
			l.mu.Unlock()
		}
	})
	if err != nil {
		return err
	}
	// Written only because the person ticked the EULA box in the web UI.
	eula := "# Accepted in the BasaltOS web UI on " + s.EulaAccepted.Format(time.RFC3339) + "\neula=true\n"
	if err := os.WriteFile(filepath.Join(dir, "eula.txt"), []byte(eula), 0o644); err != nil {
		return err
	}
	if pk != nil {
		l.addLine("[BasaltOS] Unpacking the files")
		if err := pk.unpack(dir); err != nil {
			return err
		}
	}
	// A pack's own settings stay; the port is set again at every start.
	props := fmt.Sprintf("server-port=%d\nmotd=%s\n", s.Port, escapeProperty(s.Name))
	if f, err := os.OpenFile(filepath.Join(dir, "server.properties"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644); err == nil {
		_, err = f.WriteString(props)
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrExist) {
		return err
	}
	return giveToGameUser(m.cfg, dir)
}

// runInstaller lets the loader's own installer put the server together. It
// fetches the loader's libraries and Mojang's server itself, checking each
// download.
func (m *Manager) runInstaller(l *Live, s *ServerConfig) error {
	lk := loaders[s.Kind]
	java, _, err := m.javaFor(context.Background(), s.Java, l.addLine)
	if err != nil {
		return err
	}
	defer m.doneJava(java)
	l.addLine("[BasaltOS] Running " + lk.name + "'s installer for " + s.Loader)
	if !m.cfg.Dev {
		_ = exec.Command("systemctl", "stop", installUnitName(s.ID)).Run()
	}
	cmd := installerCommand(m.cfg, s, java)
	pr, pw, err := os.Pipe()
	if err != nil {
		return err
	}
	cmd.Stdout, cmd.Stderr = pw, pw
	if err := cmd.Start(); err != nil {
		pr.Close()
		pw.Close()
		return err
	}
	pw.Close()
	timer := time.AfterFunc(30*time.Minute, func() {
		if m.cfg.Dev {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		} else {
			_ = exec.Command("systemctl", "stop", installUnitName(s.ID)).Run()
		}
	})
	defer timer.Stop()
	last := ""
	sc := bufio.NewScanner(pr)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		if line := cleanLine(sc.Text()); line != "" {
			last = line
			l.addLine(line)
		}
	}
	pr.Close()
	if err := cmd.Wait(); err != nil {
		return errors.New(lk.name + "'s installer stopped with an error: " + clipText(last, 200))
	}
	f, err := openFiles(m.cfg, s.ID)
	if err != nil {
		return err
	}
	defer f.Close()
	// Forge 1.12 builds before 14.23.5.2851 name their jar "-universal".
	if s.Kind == "forge" && oldForge(s) {
		if _, err := f.root.Lstat(forgeOldJar(s)); err != nil {
			uni := strings.TrimSuffix(forgeOldJar(s), ".jar") + "-universal.jar"
			if i, err := f.root.Lstat(uni); err == nil && i.Mode().IsRegular() {
				f.move(uni, forgeOldJar(s))
			}
		}
	}
	if i, err := f.root.Lstat(lk.ready(s)); err != nil || !i.Mode().IsRegular() {
		return errors.New(lk.name + "'s installer finished, but left nothing to start the server with.")
	}
	// Its start scripts and memory file are for running it by hand. Modpack
	// guides say to edit user_jvm_args.txt, which BasaltOS never reads, so
	// none of them stay to mislead anyone. Memory is set in Settings.
	for _, name := range []string{lk.installer, lk.installer + ".log", "installer.log", "run.sh", "run.bat", "user_jvm_args.txt"} {
		f.root.Remove(name)
	}
	return nil
}

// escapeProperty writes a value the way Java's .properties format expects.
func escapeProperty(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r == '\\':
			b.WriteString(`\\`)
		case r > 126 && r <= 0xffff:
			fmt.Fprintf(&b, `\u%04x`, r)
		case r > 0xffff:
			r -= 0x10000
			fmt.Fprintf(&b, `\u%04x\u%04x`, 0xd800+(r>>10), 0xdc00+(r&0x3ff))
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// ---- Start and stop ------------------------------------------------------

// busy says whether a server is running, being set up, or about to start,
// so nothing else may change its folder or settings. The caller holds l.mu.
func (l *Live) busy() bool { return l.status.alive() || l.status == Installing || l.starting }

func (m *Manager) start(id string) error {
	s, l, err := m.claimStart(id)
	if err != nil {
		return err
	}
	l.endSleep() // the game needs its port back
	defer func() {
		l.mu.Lock()
		l.starting = false
		l.mu.Unlock()
	}()
	java, major, err := m.javaFor(context.Background(), s.Java, l.addLine)
	if err != nil {
		return err
	}
	started := false
	defer func() {
		if !started {
			m.doneJava(java)
		}
	}()
	// The slow part, files and systemctl, happens outside the Manager's lock,
	// so the other servers' pages don't wait. The claim keeps a second start,
	// a delete or a change of settings out meanwhile.
	if err := m.syncPort(s); err != nil {
		return err
	}
	if s.Bedrock {
		// A plugin or the person may have put Geyser back on its own port.
		if err := m.geyserSettings(s, ""); err != nil {
			log.Printf("geyser settings for %s: %v", id, err)
		}
	}
	// The web map and voice chat read their ports now, and so do we.
	m.readMapVoice(s)
	clearOldUnit(m.cfg, id)
	cmd := serverCommand(m.cfg, s, java)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	pr, pw, err := os.Pipe()
	if err != nil {
		return err
	}
	cmd.Stdout, cmd.Stderr = pw, pw
	// Starting the process holds the lock again, so a shutdown that began
	// meanwhile either stops it or is seen here.
	m.mu.Lock()
	if m.stopping {
		m.mu.Unlock()
		pr.Close()
		pw.Close()
		return errors.New("The machine is shutting down.")
	}
	if err := cmd.Start(); err != nil {
		m.mu.Unlock()
		pr.Close()
		pw.Close()
		return err
	}
	pw.Close()
	done := make(chan struct{})
	l.mu.Lock()
	l.cmd, l.stdin, l.done = cmd, stdin, done
	l.status, l.message, l.since, l.players = Starting, "", time.Now(), nil
	l.pid, l.changed, l.tick, l.tickNext, l.tickAsked = 0, false, nil, nil, time.Time{}
	l.prep, l.chunkyPending = nil, false
	l.relayPorts, l.relayNames, l.sessions = nil, nil, m.sessions
	l.mu.Unlock()
	m.mu.Unlock()
	l.addLine(fmt.Sprintf("[BasaltOS] Starting %s %s with Java %d", s.Kind, s.Version, major))
	l.onPlayer = func(name, verb string) {
		if s := m.store.server(id); s != nil {
			m.alerts.send("players", "", fmt.Sprintf("%s %s %s.", discordEscape(name), verb, discordEscape(s.Name)))
		}
	}
	m.serverUp(id, true)
	started = true
	go func() { <-done; m.doneJava(java) }()
	go l.watch(cmd, pr, done)
	go m.afterExit(id, done)
	if err := m.store.updateServer(id, func(c *ServerConfig) { c.WantRunning = true }); err != nil {
		log.Printf("save: %v", err) // it is running all the same
	}
	return nil
}

// claimStart checks a server may start, under the Manager's lock, and marks
// it as starting. Memory is promised, not shared: it refuses rather than let
// two servers fight over it and have the kernel kill one mid-save.
func (m *Manager) claimStart(id string) (*ServerConfig, *Live, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.stopping {
		return nil, nil, errors.New("The machine is shutting down.")
	}
	s, l := m.store.server(id), m.live[id]
	if s == nil || l == nil {
		return nil, nil, errors.New("That server no longer exists.")
	}
	if !s.Installed {
		return nil, nil, errors.New("This server did not finish installing.")
	}
	l.mu.Lock()
	st, starting := l.status, l.starting
	l.mu.Unlock()
	if starting {
		return nil, nil, errors.New("This server is already starting.")
	}
	if st.alive() || st == Installing {
		return nil, nil, errors.New("This server is already " + string(st) + ".")
	}
	free := totalMemoryMB() - systemReserve
	for _, o := range m.store.view().Servers {
		if ol := m.live[o.ID]; ol != nil && o.ID != id {
			ol.mu.Lock()
			if ol.status.alive() || ol.starting {
				free -= memoryLimit(o.MemoryMB)
			}
			ol.mu.Unlock()
		}
	}
	if need := memoryLimit(s.MemoryMB); need > free {
		return nil, nil, fmt.Errorf("Not enough memory: this server needs %d MB and %d MB is free. Stop another server first.", need, max(free, 0))
	}
	l.mu.Lock()
	l.starting = true
	l.mu.Unlock()
	return s, l, nil
}

// Every server type logs this line, with its own prefix, once it is joinable.
var readyLine = regexp.MustCompile(`\bDone \([0-9.,]+s\)!`)

func (l *Live) watch(cmd *exec.Cmd, out *os.File, done chan struct{}) {
	r := bufio.NewReaderSize(out, 64<<10)
	for {
		b, long, err := r.ReadLine()
		text := string(b)        // copied: the next read reuses the buffer
		for long && err == nil { // keep the first 64 KB of an absurd line
			_, long, err = r.ReadLine()
		}
		if text != "" {
			line := cleanLine(text)
			if l.takeTick(line) || l.takeRule(line) || l.takePrepare(line) {
				continue
			}
			l.addLine(line)
			if m := relayLogin.FindStringSubmatch(line); m != nil {
				l.seeLogin(m[1], m[2])
			}
			l.sessions.see(l.id, line, l.relayAddress)
			if m := joinLine.FindStringSubmatch(line); m != nil {
				if m[2] == "left" {
					l.seeLeave(m[1])
				}
				if l.onPlayer != nil {
					l.onPlayer(m[1], m[2])
				}
			}
			if readyLine.MatchString(line) {
				l.mu.Lock()
				if l.status == Starting {
					l.status, l.since = Running, time.Now()
				}
				l.mu.Unlock()
			}
		}
		if err != nil {
			break
		}
	}
	out.Close()
	err := cmd.Wait()
	was := l.state()
	// The game may not say who it dropped on the way out.
	end := endCrash
	if was == Stopping || was == Running && err == nil {
		end = endStop
	}
	l.sessions.endAll(l.id, end)
	switch {
	case was == Stopping, was == Running && err == nil: // an operator can also stop it from in the game
		l.set(Stopped, "")
		l.addLine("[BasaltOS] Server stopped")
	case err == nil: // some startup errors still exit "successfully"
		l.set(Crashed, "The server quit before it finished starting. The console shows why.")
		l.addLine("[BasaltOS] Server quit before it finished starting")
	default:
		l.set(Crashed, "The server stopped unexpectedly ("+err.Error()+"). The console shows its last messages.")
		l.addLine("[BasaltOS] Server stopped unexpectedly: " + err.Error())
	}
	close(done)
}

var ansi = regexp.MustCompile("\x1b\\[[0-9;?]*[ -/]*[@-~]")

func cleanLine(s string) string {
	s = strings.ToValidUTF8(ansi.ReplaceAllString(s, ""), "\uFFFD")
	return strings.Map(func(r rune) rune {
		if r < 32 && r != '\t' || r == 127 {
			return -1
		}
		return r
	}, s)
}

// stop asks the server to save and quit, and waits. keep leaves it marked to
// start again at the next boot.
func (m *Manager) stop(id string, keep bool) error {
	l := m.get(id)
	if l == nil {
		return errors.New("That server no longer exists.")
	}
	l.mu.Lock()
	if l.sleeping && !l.status.alive() {
		// Stopping a sleeping server ends the sleep: it stops answering.
		l.mu.Unlock()
		l.endSleep()
		if !keep {
			return m.store.updateServer(id, func(c *ServerConfig) { c.WantRunning = false })
		}
		return nil
	}
	if l.status != Starting && l.status != Running {
		st := l.status
		l.mu.Unlock()
		if st == Stopping {
			return errors.New("This server is already stopping.")
		}
		return errors.New("This server is not running.")
	}
	l.status, l.since = Stopping, time.Now()
	cmd, stdin, done := l.cmd, l.stdin, l.done
	l.mu.Unlock()
	if !keep {
		if err := m.store.updateServer(id, func(c *ServerConfig) { c.WantRunning = false }); err != nil {
			log.Printf("save: %v", err)
		}
	}
	go func() { _, _ = io.WriteString(stdin, "stop\n") }()
	// Ask, then insist (the game still saves on SIGTERM), then pull the plug.
	for _, step := range []struct {
		wait time.Duration
		sig  syscall.Signal
		say  string
	}{
		{stopTimeout, syscall.SIGTERM, "No answer after 60 seconds, telling it to quit"},
		{30 * time.Second, syscall.SIGKILL, "Still running, forcing it to stop"},
	} {
		select {
		case <-done:
			return nil
		case <-time.After(step.wait):
			l.addLine("[BasaltOS] " + step.say)
			signalServer(m.cfg, id, cmd, step.sig)
		}
	}
	<-done
	return nil
}

func (m *Manager) command(id, line string) error {
	l := m.get(id)
	if l == nil {
		return errors.New("That server no longer exists.")
	}
	line = strings.TrimPrefix(strings.TrimSpace(cleanLine(line)), "/")
	if line == "" || len(line) > 1000 {
		return errors.New("Type a command of up to 1000 characters.")
	}
	if line == "stop" {
		// Through the normal path, so it is not mistaken for a crash.
		go m.stop(id, false)
		return nil
	}
	l.mu.Lock()
	st, stdin := l.status, l.stdin
	l.mu.Unlock()
	if st != Running {
		return errors.New("The server is not ready for commands yet.")
	}
	l.addLine("> " + line)
	_, err := io.WriteString(stdin, line+"\n")
	return err
}

func (m *Manager) remove(id string) error {
	m.mu.Lock()
	l := m.live[id]
	if l == nil {
		m.mu.Unlock()
		return errors.New("That server no longer exists.")
	}
	l.mu.Lock()
	busy := l.busy()
	l.mu.Unlock()
	if busy {
		m.mu.Unlock()
		return errors.New("Stop the server before deleting it.")
	}
	// The folder is renamed under the lock, which is quick, and deleted
	// after it, which can take a long time for a big world: every other
	// page needs this lock to look up servers.
	dir := m.cfg.serverDir(id)
	gone := filepath.Join(filepath.Dir(dir), deletingPrefix+id+"-"+randomID())
	if err := os.Rename(dir, gone); err != nil && !errors.Is(err, os.ErrNotExist) {
		m.mu.Unlock()
		return err
	}
	delete(m.live, id)
	l.endSleep()
	l.closeSubs()
	m.history.forget(id)
	m.sessions.forget(id)
	m.jars.keep(id, nil)
	m.updates.drop(id)
	token := ""
	err := m.store.update(func(s *Settings) {
		for _, u := range s.People {
			u.Servers = slices.DeleteFunc(u.Servers, func(v string) bool { return v == id })
		}
		for _, v := range s.Invites {
			v.Servers = slices.DeleteFunc(v.Servers, func(v string) bool { return v == id })
		}
		for i, c := range s.Servers {
			if c.ID == id {
				token = c.RelayToken
				s.Servers = append(s.Servers[:i], s.Servers[i+1:]...)
				return
			}
		}
	})
	m.mu.Unlock()
	// Its relay address can go to someone else in a couple of minutes,
	// instead of a day (#165).
	if err == nil && token != "" && m.releaseRelay != nil {
		m.releaseRelay(token)
	}
	if rerr := m.removeAll(gone); rerr != nil {
		log.Printf("deleting %s: %v", id, rerr) // cleanDeleted tries again at the next start
	}
	if err == nil {
		err = m.refreshFirewall()
	}
	return err
}

// deletingPrefix marks a deleted server's folder that isn't gone yet. A
// server's own folder can't start with a dot.
const deletingPrefix = ".deleting-"

// cleanDeleted finishes deleting folders a power cut or an error left.
func (m *Manager) cleanDeleted() {
	left, _ := filepath.Glob(filepath.Join(m.cfg.DataDir, "servers", deletingPrefix+"*"))
	for _, d := range left {
		if err := os.RemoveAll(d); err != nil {
			log.Printf("deleting %s: %v", filepath.Base(d), err)
		}
	}
}

// ---- Settings ------------------------------------------------------------

// wantedForwards lists the servers that should be open to the internet now:
// switched on, and running or on the way.
func (m *Manager) wantedForwards() map[string]wantedForward {
	out := map[string]wantedForward{}
	for _, s := range m.store.view().Servers {
		if l := m.get(s.ID); s.Public && l != nil {
			l.mu.Lock()
			if l.status.alive() {
				out[s.ID] = wantedForward{port: s.Port, name: s.Name, udp: s.Bedrock, extra: m.extraForwards(s)}
			} else if l.sleeping { // only the game port answers while it sleeps
				out[s.ID] = wantedForward{port: s.Port, name: s.Name}
			}
			l.mu.Unlock()
		}
	}
	return out
}

// wantedRelays lists the running servers set to use BasaltOS Relay.
func (m *Manager) wantedRelays() map[string]relayWant {
	out := map[string]relayWant{}
	for _, s := range m.store.view().Servers {
		if l := m.get(s.ID); s.Relay && l != nil {
			l.mu.Lock()
			if l.status.alive() || l.sleeping { // a sleeping server still answers
				out[s.ID] = relayWant{port: s.Port, ask: s.RelayAsk, token: s.RelayToken, bedrock: s.Bedrock, proxy: s.RelayProxy}
			}
			l.mu.Unlock()
		}
	}
	return out
}

func (m *Manager) saveRelay(id, token, name string) error {
	return m.store.updateServer(id, func(c *ServerConfig) { c.RelayToken, c.RelayName = token, name })
}

// setRelayName chooses the server's relay address: name, or a random one
// when name is empty. While the server is connected the relay answers at
// once, so a taken name is reported here; otherwise the choice is tried when
// the server next starts.
func (m *Manager) setRelayName(id, name string) error {
	name = strings.TrimSuffix(strings.TrimSpace(strings.ToLower(name)), ".play.basaltos.app")
	if name != "" {
		if err := checkRelayName(name); err != nil {
			return err
		}
	}
	s := m.store.server(id)
	if s == nil || m.get(id) == nil {
		return errors.New("That server no longer exists.")
	}
	if !s.Relay {
		return errors.New("Choose \"Through BasaltOS Relay\" first.")
	}
	_, err := m.relays.rename(id, name)
	switch {
	case err == nil:
		return m.store.updateServer(id, func(c *ServerConfig) { c.RelayAsk = name })
	case errors.Is(err, errRelayOffline):
		return m.store.updateServer(id, func(c *ServerConfig) {
			c.RelayAsk = name
			if name == "" { // a fresh random address at the next start
				c.RelayToken, c.RelayName = "", ""
			}
		})
	}
	return err
}

// setReach decides who can join: only the home network, through the router,
// or through BasaltOS Relay. It works while the server runs.
func (m *Manager) setReach(id, reach string) error {
	if m.get(id) == nil {
		return errors.New("That server no longer exists.")
	}
	if reach != "home" && reach != "router" && reach != "relay" {
		return errors.New("Choose who can join.")
	}
	if err := m.store.updateServer(id, func(c *ServerConfig) { c.Public, c.Relay = reach == "router", reach == "relay" }); err != nil {
		return err
	}
	m.portmap.poke()
	return nil
}

// setPublic switches "Open to the internet". It works while the server runs.
func (m *Manager) setPublic(id string, open bool) error {
	if m.get(id) == nil {
		return errors.New("That server no longer exists.")
	}
	if err := m.store.updateServer(id, func(c *ServerConfig) { c.Public, c.Relay = open, c.Relay && !open }); err != nil {
		return err
	}
	m.portmap.poke()
	return nil
}

// refreshFirewall sets the rules for how things are now. One at a time, so
// the last one to finish always reflects the latest change.
func (m *Manager) refreshFirewall() error {
	m.fwMu.Lock()
	defer m.fwMu.Unlock()
	rules := m.firewallNow()
	if err := applyFirewall(m.cfg, rules); err != nil {
		return err
	}
	m.fwLast = rules
	return nil
}

// firewallNow builds the rules wanted now. The caller holds fwMu.
func (m *Manager) firewallNow() string {
	st := m.store.view()
	x := firewallExtras{gameUID: -1, tailscale: st.Tailscale != nil && st.Tailscale.Enabled, sftp: st.SFTP.On, running: m.fwRunning}
	if uid, _, err := gameUser(m.cfg); err == nil {
		x.gameUID = uid
	}
	return firewallRules(m.cfg, st.Servers, x)
}

// firewallStale says the rules last set are no longer the ones wanted.
func (m *Manager) firewallStale() bool {
	m.fwMu.Lock()
	defer m.fwMu.Unlock()
	return m.firewallNow() != m.fwLast
}

// serverUp records that a server's game started or ended, which opens or
// closes the ports only a running server needs: its web map and voice chat.
// It takes no other lock, so start can call it while holding m.mu.
func (m *Manager) serverUp(id string, up bool) {
	m.fwMu.Lock()
	if up {
		m.fwRunning[id] = true
	} else {
		delete(m.fwRunning, id)
	}
	m.fwMu.Unlock()
	if err := m.refreshFirewall(); err != nil {
		log.Printf("firewall after %s started or stopped: %v", id, err)
	}
}

// syncPort makes the game's own settings agree with the panel.
func (m *Manager) syncPort(s *ServerConfig) error {
	f, err := openFiles(m.cfg, s.ID)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := f.setProperty("server-port", strconv.Itoa(s.Port)); err != nil {
		return fmt.Errorf("server.properties could not be updated: %w", err)
	}
	return nil
}

func (m *Manager) needsRestart(id string) {
	if l := m.get(id); l != nil {
		l.mu.Lock()
		l.changed = l.status.alive()
		l.mu.Unlock()
	}
}

// configure changes the game port and memory of a stopped server.
func (m *Manager) configure(id string, port, memoryMB int) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, l := m.store.server(id), m.live[id]
	if s == nil || l == nil {
		return errors.New("That server no longer exists.")
	}
	l.mu.Lock()
	busy := l.busy()
	l.mu.Unlock()
	if busy {
		return errors.New("Stop the server before changing its port or memory.")
	}
	if err := checkPortNumber(m.cfg, port); err != nil {
		return err
	}
	if o := portOwner(m.store.view().Servers, "both", port, func(o *ServerConfig, rule int) bool { return o.ID == id && rule < 0 }); o != "" {
		return portTaken(port, o)
	}
	if usable := totalMemoryMB() - systemReserve; memoryMB != s.MemoryMB && (memoryMB < minMemoryMB || memoryLimit(memoryMB) > usable) {
		return fmt.Errorf("Choose between %d MB and %d MB of memory.", minMemoryMB, maxHeapMB(usable))
	}
	return m.saveWithFirewall(id, func(c *ServerConfig) { c.Port, c.MemoryMB = port, memoryMB })
}

// setPorts replaces a server's extra ports. It works while the server runs.
func (m *Manager) setPorts(id string, rules []PortRule) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.live[id] == nil {
		return errors.New("That server no longer exists.")
	}
	if err := checkRules(m.cfg, m.store.view().Servers, id, rules); err != nil {
		return err
	}
	return m.saveWithFirewall(id, func(c *ServerConfig) { c.Ports = rules })
}

// saveWithFirewall keeps settings and firewall in step: if the firewall
// refuses, the settings go back too.
func (m *Manager) saveWithFirewall(id string, change func(*ServerConfig)) error {
	old := m.store.server(id)
	if err := m.store.updateServer(id, change); err != nil {
		return err
	}
	if err := m.refreshFirewall(); err != nil {
		_ = m.store.updateServer(id, func(c *ServerConfig) { c.Port, c.MemoryMB, c.Ports = old.Port, old.MemoryMB, old.Ports })
		return err
	}
	return nil
}

// folderSize is measured at most once a minute, since big worlds take a while.
func (m *Manager) folderSize(id string) int64 {
	l := m.get(id)
	if l == nil {
		return 0
	}
	l.mu.Lock()
	size, fresh := l.size, time.Since(l.sizeAt) < time.Minute
	if !fresh {
		l.sizeAt = time.Now()
	}
	l.mu.Unlock()
	if fresh {
		return size
	}
	if f, err := openFiles(m.cfg, id); err == nil {
		size = f.size()
		f.Close()
	}
	l.mu.Lock()
	l.size = size
	l.mu.Unlock()
	return size
}

// state reads the server's status under its lock, so callers can't forget
// the lock or hold it while doing something slow.
func (l *Live) state() Status {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.status
}

// setMessage says why something failed, for the server's page.
func (l *Live) setMessage(m string) {
	l.mu.Lock()
	l.message = m
	l.mu.Unlock()
}

func (l *Live) tail(n int) []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string{}, l.lines[max(0, len(l.lines)-n):]...)
}

// startWanted brings back every server that was running before a reboot.
func (m *Manager) startWanted() {
	for _, s := range m.store.view().Servers {
		if s.Installed && s.WantRunning {
			if err := m.start(s.ID); err != nil {
				log.Printf("start %s: %v", s.ID, err)
				if l := m.get(s.ID); l != nil {
					l.set(Stopped, err.Error())
				}
			}
		}
	}
}

func (m *Manager) stopAll() {
	m.mu.Lock()
	m.stopping = true
	var ids []string
	for id := range m.live {
		ids = append(ids, id)
	}
	m.mu.Unlock()
	var wg sync.WaitGroup
	for _, id := range ids {
		wg.Add(1)
		go func() { defer wg.Done(); _ = m.stop(id, true) }()
	}
	wg.Wait()
}

// pollPlayers asks each running server who is online, like a game client does.
func (m *Manager) pollPlayers(ctx context.Context) {
	for {
		for _, s := range m.store.view().Servers {
			l := m.get(s.ID)
			if l == nil {
				continue
			}
			l.mu.Lock()
			up := l.status == Running
			l.mu.Unlock()
			if !up {
				continue
			}
			res, err := pingServer(s.Port)
			l.mu.Lock()
			if l.status == Running {
				l.players = nil
				if err == nil {
					l.players = res
				}
			}
			l.mu.Unlock()
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(5 * time.Second):
		}
	}
}

// ---- Console output ------------------------------------------------------

func (l *Live) addLine(s string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, s)
	// Cut back only once there's a quarter extra, so a busy console doesn't
	// copy every line it keeps for each new one.
	if len(l.lines) > keepLines+keepLines/4 {
		l.lines = append([]string(nil), l.lines[len(l.lines)-keepLines:]...)
	}
	for ch := range l.subs {
		select {
		case ch <- s:
		default: // a browser too slow to keep up is dropped; it reconnects
			delete(l.subs, ch)
			close(ch)
		}
	}
}

// subscribe returns the backlog and a channel with everything after it.
func (l *Live) subscribe() ([]string, chan string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	ch := make(chan string, 512)
	if l.deleted {
		close(ch)
		return nil, ch
	}
	l.subs[ch] = struct{}{}
	return append([]string(nil), l.lines[max(0, len(l.lines)-keepLines):]...), ch
}

func (l *Live) unsubscribe(ch chan string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, ok := l.subs[ch]; ok {
		delete(l.subs, ch)
		close(ch)
	}
}

func (l *Live) closeSubs() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.deleted = true
	for ch := range l.subs {
		delete(l.subs, ch)
		close(ch)
	}
}

// ---- Overview ------------------------------------------------------------

type ServerView struct {
	ID         string        `json:"id"`
	Name       string        `json:"name"`
	Kind       string        `json:"kind"`
	Version    string        `json:"version"`
	Build      string        `json:"build"`
	Channel    string        `json:"channel"`
	Port       int           `json:"port"`
	MemoryMB   int           `json:"memoryMB"`
	ReservedMB int           `json:"reservedMB"` // what it holds right now
	Status     Status        `json:"status"`
	Message    string        `json:"message,omitempty"`
	Progress   int           `json:"progress"`
	Seconds    int           `json:"seconds"` // in this status
	Players    *PingResult   `json:"players,omitempty"`
	Ports      []PortRule    `json:"ports"`
	Changed    bool          `json:"changed"` // restart to apply
	Public     bool          `json:"public"`
	Relay      bool          `json:"relay"`
	Bedrock    bool          `json:"bedrock"`
	RelayProxy bool          `json:"relayProxy"`
	RelayName  string        `json:"relayName,omitempty"` // the address the relay gave, before .play.basaltos.app
	RelayAsk   string        `json:"relayAsk,omitempty"`
	LastBackup int64         `json:"lastBackup,omitempty"` // Unix seconds
	Internet   *InternetView `json:"internet,omitempty"`   // the router forward, while there is one
	// The web map and voice chat, while they're added.
	Map       *AddonPort `json:"map,omitempty"`
	MapReady  bool       `json:"mapReady,omitempty"` // its download terms are accepted, so it can draw
	MapRouter bool       `json:"mapRouter,omitempty"`
	Voice     *AddonPort `json:"voice,omitempty"`
	// Preparing the world with Chunky, on servers that can load it.
	Prepare *PrepareView `json:"prepare,omitempty"`
	// Sleep when nobody's on.
	Sleeping     bool `json:"sleeping,omitempty"`
	SleepMinutes int  `json:"sleepMinutes,omitempty"`
	// Restarts
	CrashRestart bool            `json:"crashRestart"`
	RestartAt    string          `json:"restartAt,omitempty"`
	Schedule     []ScheduledItem `json:"schedule"`
	// What it ran before its last version change, to offer going back.
	Previous *VersionChange `json:"previous,omitempty"`
}

func (m *Manager) views() []ServerView {
	out := []ServerView{}
	var last map[string]int64
	if m.lastBackup != nil {
		last = m.lastBackup()
	}
	all := m.store.view().Servers
	for _, s := range all {
		l := m.get(s.ID)
		if l == nil {
			continue
		}
		l.mu.Lock()
		v := ServerView{Map: addonPort(m.cfg, all, s, false), MapReady: s.MapAccepted, MapRouter: s.MapRouter, Voice: addonPort(m.cfg, all, s, true),
			ID: s.ID, Name: s.Name, Kind: s.Kind, Version: s.Version, Build: s.Build, Channel: s.Channel,
			Port: s.Port, MemoryMB: s.MemoryMB, Status: l.status, Message: l.message, Progress: l.progress,
			Seconds: int(time.Since(l.since).Seconds()), Players: l.players, Ports: append([]PortRule{}, s.Ports...), Changed: l.changed, Public: s.Public, Relay: s.Relay, Bedrock: s.Bedrock, RelayProxy: s.RelayProxy,
			RelayName: s.RelayName, RelayAsk: s.RelayAsk, LastBackup: last[s.ID],
			CrashRestart: !s.CrashRestartOff, RestartAt: s.RestartAt, Schedule: append([]ScheduledItem{}, s.Schedule...), Previous: s.Previous}
		if l.status.alive() {
			v.ReservedMB = memoryLimit(s.MemoryMB)
		}
		v.Prepare = prepareView(s, l)
		v.Sleeping, v.SleepMinutes = l.sleeping && !l.status.alive(), s.SleepMinutes
		alive := l.status.alive()
		l.mu.Unlock()
		if s.Relay && alive {
			v.Internet = m.relays.view(s.ID)
		} else if s.Public && alive {
			v.Internet = m.portmap.view(s.ID)
			if m.cfg.Dev {
				v.Internet = &InternetView{Problem: "Port forwarding is off in dev mode."}
			}
		}
		out = append(out, v)
	}
	return out
}

// serverRoutes are the web page's requests for one server's numbers and settings.
func (a *App) serverRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/servers/{id}/performance", a.withServer(func(w http.ResponseWriter, r *http.Request, s *ServerConfig) {
		l := a.mgr.get(s.ID)
		if l == nil {
			replyErr(w, 404, errors.New("That server no longer exists."))
			return
		}
		after, _ := strconv.Atoi(r.URL.Query().Get("after"))
		hist, feed := a.stats.serverSince(s.ID, after, r.URL.Query().Get("from"))
		reply(w, 200, map[string]any{"history": hist, "tick": l.askTick(s.Version), "tickSupported": supportsTick(s.Version),
			"limitMB": memoryLimit(s.MemoryMB), "folderMB": a.mgr.folderSize(s.ID) >> 20, "every": int(sampleEvery / time.Second), "feed": feed})
	}))
	mux.HandleFunc("GET /api/servers/{id}/sessions", a.withServer(func(w http.ResponseWriter, r *http.Request, s *ServerConfig) {
		before, _ := strconv.ParseInt(r.URL.Query().Get("before"), 10, 64)
		reply(w, 200, a.mgr.sessions.view(s.ID, max(before, 0)))
	}))
	mux.HandleFunc("GET /api/servers/{id}/history", a.withServer(func(w http.ResponseWriter, r *http.Request, s *ServerConfig) {
		v := a.mgr.history.view(s.ID, r.URL.Query().Get("range") == "week")
		reply(w, 200, map[string]any{"history": v, "limitMB": memoryLimit(s.MemoryMB), "tickSupported": supportsTick(s.Version)})
	}))
	mux.HandleFunc("PUT /api/servers/{id}/settings", a.withServer(func(w http.ResponseWriter, r *http.Request, s *ServerConfig) {
		var req struct{ Port, MemoryMB int }
		if readBody(w, r, &req) {
			done(w, a.mgr.configure(s.ID, req.Port, req.MemoryMB))
		}
	}))
	mux.HandleFunc("GET /api/servers/{id}/listening", a.withServer(func(w http.ResponseWriter, r *http.Request, s *ServerConfig) {
		out := []Listener{}
		if pid := a.mgr.pids()[s.ID]; pid != 0 {
			for _, l := range listeners(pid) {
				if l.Port != s.Port && !handled(s.Ports, l) {
					out = append(out, l)
				}
			}
		}
		reply(w, 200, out)
	}))
	mux.HandleFunc("PUT /api/servers/{id}/reach", a.withServer(func(w http.ResponseWriter, r *http.Request, s *ServerConfig) {
		var req struct{ Reach string }
		if readBody(w, r, &req) {
			done(w, a.mgr.setReach(s.ID, req.Reach))
		}
	}))
	mux.HandleFunc("PUT /api/servers/{id}/relay-name", a.withServer(func(w http.ResponseWriter, r *http.Request, s *ServerConfig) {
		var req struct{ Name string }
		if readBody(w, r, &req) {
			done(w, a.mgr.setRelayName(s.ID, req.Name))
		}
	}))
	mux.HandleFunc("PUT /api/servers/{id}/relay-proxy", a.withServer(func(w http.ResponseWriter, r *http.Request, s *ServerConfig) {
		var req struct {
			On bool `json:"on"`
		}
		if readBody(w, r, &req) {
			done(w, a.mgr.store.updateServer(s.ID, func(c *ServerConfig) { c.RelayProxy = req.On }))
		}
	}))
	mux.HandleFunc("PUT /api/servers/{id}/internet", a.withServer(func(w http.ResponseWriter, r *http.Request, s *ServerConfig) {
		var req struct{ Open bool }
		if readBody(w, r, &req) {
			done(w, a.mgr.setPublic(s.ID, req.Open))
		}
	}))
	mux.HandleFunc("PUT /api/servers/{id}/ports", a.withServer(func(w http.ResponseWriter, r *http.Request, s *ServerConfig) {
		rules := []PortRule{}
		if readBody(w, r, &rules) {
			done(w, a.mgr.setPorts(s.ID, rules))
		}
	}))
}
