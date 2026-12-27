package main

// The web map and voice chat. BlueMap draws the world as a map in a browser,
// and Simple Voice Chat lets players talk to those near them in the game.
// Both are ordinary plugins or mods from Modrinth, checked against Modrinth's
// published hash, and they run in the game's sandbox like any other.
//
// What BasaltOS adds is the port each one listens on. The firewall opens it
// only while the server runs. Through the router, voice chat's port is
// forwarded for a server set to "Through my router", and the map's only when
// the person turns that on too, since a map shows the whole world to anyone
// with the address. Neither goes through BasaltOS Relay, which only carries
// Minecraft.
//
// BlueMap won't draw until its own download terms are accepted in its
// settings: it fetches a Minecraft client file from Mojang. BasaltOS never
// sets that by itself; the person presses a button that says what they agree to.

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	mapProject       = "swbUV1cr" // BlueMap on Modrinth
	voiceProject     = "9eGKb6K1" // Simple Voice Chat on Modrinth
	mapDefaultPort   = 8100
	voiceDefaultPort = 24454
)

// The kinds of server each has builds for.
var (
	mapKinds   = map[string]bool{"paper": true, "purpur": true, "fabric": true, "neoforge": true, "forge": true}
	voiceKinds = map[string]bool{"paper": true, "purpur": true, "fabric": true, "neoforge": true, "forge": true, "quilt": true}
)

func isPluginKind(kind string) bool { return kind == "paper" || kind == "purpur" }

// mapFolder is where BlueMap keeps its settings.
func mapFolder(kind string) string {
	if isPluginKind(kind) {
		return "plugins/BlueMap"
	}
	return "config/bluemap"
}

// voiceSettings is Simple Voice Chat's server settings file.
func voiceSettings(kind string) string {
	if isPluginKind(kind) {
		return "plugins/voicechat/voicechat-server.properties"
	}
	return "config/voicechat/voicechat-server.properties"
}

// Builds made for the server's own loader, where Modrinth also lists a more
// general one: BlueMap's Paper build over its Spigot one, and so on.
func preferLoaders(kind string) []string {
	return map[string][]string{"paper": {"paper"}, "purpur": {"purpur", "paper"}, "quilt": {"quilt"}}[kind]
}

func (s *ServerConfig) hasProject(project string) bool {
	for _, p := range s.Addons {
		if p == project {
			return true
		}
	}
	return false
}

// webMap is the map's web port, or 0 without BlueMap.
func (s *ServerConfig) webMap() int {
	switch {
	case !s.hasProject(mapProject):
		return 0
	case s.MapPort > 0:
		return s.MapPort
	}
	return mapDefaultPort
}

// voice is voice chat's UDP port, or 0 without Simple Voice Chat.
func (s *ServerConfig) voice() int {
	switch {
	case !s.hasProject(voiceProject):
		return 0
	case s.VoicePort == -1:
		return s.Port
	case s.VoicePort > 0:
		return s.VoicePort
	}
	return voiceDefaultPort
}

// ---- Adding and removing ------------------------------------------------------

func (m *Manager) setMap(ctx context.Context, id string, on bool) error {
	s := m.store.server(id)
	if s == nil {
		return errors.New("That server no longer exists.")
	}
	if !mapKinds[s.Kind] {
		if _, ok := addonKinds[s.Kind]; !ok {
			return errors.New("Vanilla servers can't load plugins or mods, so they can't have a web map. Create a Paper, Purpur, Fabric, NeoForge or Forge server for one.")
		}
		return fmt.Errorf("BlueMap has no build for %s. It works on Paper, Purpur, Fabric, NeoForge and Forge servers.", kindName(s.Kind))
	}
	if !on {
		return m.removeProject(s, mapProject, func(c *ServerConfig) { c.MapRouter = false })
	}
	if _, err := m.installAddon(ctx, s, mapProject, preferLoaders(s.Kind)...); err != nil {
		return installFailed("BlueMap", s, err)
	}
	m.readMapVoice(m.store.server(id))
	m.portsChanged()
	return nil
}

func (m *Manager) setVoice(ctx context.Context, id string, on bool) error {
	s := m.store.server(id)
	if s == nil {
		return errors.New("That server no longer exists.")
	}
	if !voiceKinds[s.Kind] {
		return errors.New("Vanilla servers can't load plugins or mods, so they can't have voice chat. Create a Paper, Purpur, Fabric, Quilt, NeoForge or Forge server for it.")
	}
	if !on {
		return m.removeProject(s, voiceProject, nil)
	}
	if _, err := m.installAddon(ctx, s, voiceProject, preferLoaders(s.Kind)...); err != nil {
		return installFailed("Simple Voice Chat", s, err)
	}
	m.readMapVoice(m.store.server(id))
	m.portsChanged()
	return nil
}

func installFailed(name string, s *ServerConfig, err error) error {
	var nb *noBuildError
	if errors.As(err, &nb) && nb.first {
		return fmt.Errorf("%s has no build for %s %s yet, so nothing was installed. Try again once %s publishes one, or use a Minecraft version it supports.", name, kindName(s.Kind), s.Version, name)
	}
	return errors.New(name + " couldn't be installed: " + strings.TrimSuffix(err.Error(), ".") + ".")
}

// removeProject deletes a project's jars and keeps its settings for another
// time. Its port closes at once, even if the server still runs.
func (m *Manager) removeProject(s *ServerConfig, project string, also func(*ServerConfig)) error {
	k := addonKinds[s.Kind]
	f, err := openFiles(m.cfg, s.ID)
	if err != nil {
		return err
	}
	for file, p := range s.Addons {
		if p != project {
			continue
		}
		_, e1 := f.root.Lstat(path.Join(k.Folder, file))
		_, e2 := f.root.Lstat(path.Join(k.Folder, file+offSuffix))
		if e1 != nil && e2 != nil {
			continue // already deleted by hand
		}
		if err := m.changeAddon(s, file, "delete"); err != nil && !errors.Is(err, errBadPath) {
			f.Close()
			return err
		}
	}
	f.Close()
	err = m.store.updateServer(s.ID, func(c *ServerConfig) {
		for file, p := range c.Addons {
			if p == project {
				delete(c.Addons, file)
			}
		}
		if also != nil {
			also(c)
		}
	})
	if err != nil {
		return err
	}
	m.needsRestart(s.ID)
	m.portsChanged()
	return nil
}

// portsChanged brings the firewall and the router in line with the settings.
func (m *Manager) portsChanged() {
	if err := m.refreshFirewall(); err != nil {
		log.Printf("firewall: %v", err) // guardFirewall keeps trying
	}
	m.portmap.poke()
}

// ---- BlueMap's download terms -------------------------------------------------

var (
	acceptLine = regexp.MustCompile(`(?m)^accept-download[ \t]*[:=].*$`)
	acceptTrue = regexp.MustCompile(`(?m)^accept-download[ \t]*[:=][ \t]*true[ \t]*\r?$`)
	confPort   = regexp.MustCompile(`(?m)^port[ \t]*[:=].*$`)
	confPortN  = regexp.MustCompile(`(?m)^port[ \t]*[:=][ \t]*(-?[0-9]{1,5})[ \t]*\r?$`)
	propPort   = regexp.MustCompile(`(?m)^port[ \t]*=.*$`)
	propPortN  = regexp.MustCompile(`(?m)^port[ \t]*=[ \t]*(-?[0-9]{1,5})[ \t]*\r?$`)
)

// acceptMapTerms records that the person agreed to BlueMap's download terms,
// by pressing the button that says what they are. Only then is BlueMap's
// accept-download set.
func (m *Manager) acceptMapTerms(id string) error {
	s := m.store.server(id)
	if s == nil {
		return errors.New("That server no longer exists.")
	}
	if !s.hasProject(mapProject) {
		return errors.New("Add the web map first.")
	}
	f, err := openFiles(m.cfg, s.ID)
	if err != nil {
		return err
	}
	defer f.Close()
	fresh := "# BasaltOS wrote this when you agreed to BlueMap's download terms on the server's Settings page:\n" +
		"# Mojang's EULA (https://account.mojang.com/documents/minecraft_eula), that you own Minecraft: Java Edition,\n" +
		"# and that BlueMap downloads a Minecraft client file from Mojang's servers. BlueMap uses its defaults for the rest.\n" +
		"accept-download: true\n"
	if err := setSetting(f, mapFolder(s.Kind)+"/core.conf", acceptLine, "accept-download: true", fresh); err != nil {
		return err
	}
	if err := m.store.updateServer(id, func(c *ServerConfig) { c.MapAccepted = true }); err != nil {
		return err
	}
	m.needsRestart(id)
	return nil
}

// setMapRouter forwards the map's port through the router too, for a server
// set to "Through my router". It's off unless the person turns it on.
func (m *Manager) setMapRouter(id string, on bool) error {
	s := m.store.server(id)
	if s == nil {
		return errors.New("That server no longer exists.")
	}
	if on && !s.hasProject(mapProject) {
		return errors.New("Add the web map first.")
	}
	if on && !s.Public {
		return errors.New("Choose \"Through my router\" for this server first.")
	}
	if err := m.store.updateServer(id, func(c *ServerConfig) { c.MapRouter = on }); err != nil {
		return err
	}
	m.portmap.poke()
	return nil
}

// ---- Ports ----------------------------------------------------------------

// readMapVoice reads the ports BlueMap and Simple Voice Chat will use, and
// whether BlueMap's terms are accepted, from their own settings. It runs as
// a server starts, when they read them too. Without a settings file they use
// their defaults, and so does BasaltOS.
func (m *Manager) readMapVoice(s *ServerConfig) {
	if s == nil {
		return
	}
	hasMap, hasVoice := s.hasProject(mapProject), s.hasProject(voiceProject)
	if !hasMap && !hasVoice {
		return
	}
	f, err := openFiles(m.cfg, s.ID)
	if err != nil {
		return
	}
	defer f.Close()
	mapPort, accepted, voicePort := s.MapPort, s.MapAccepted, s.VoicePort
	if hasMap {
		mapPort, accepted = 0, false
		if t, _, err := f.readText(mapFolder(s.Kind) + "/webserver.conf"); err == nil {
			mapPort = settingPort(confPortN, t, false)
		}
		if t, _, err := f.readText(mapFolder(s.Kind) + "/core.conf"); err == nil {
			accepted = acceptTrue.MatchString(t)
		}
	}
	if hasVoice {
		voicePort = 0
		if t, _, err := f.readText(voiceSettings(s.Kind)); err == nil {
			voicePort = settingPort(propPortN, t, true)
		}
	}
	if mapPort == s.MapPort && accepted == s.MapAccepted && voicePort == s.VoicePort {
		return
	}
	_ = m.store.updateServer(s.ID, func(c *ServerConfig) {
		c.MapPort, c.MapAccepted, c.VoicePort = mapPort, accepted, voicePort
	})
}

// settingPort reads a port from a settings file a plugin may have changed,
// so anything odd counts as the default. -1 is kept only where it means the
// game's own port.
func settingPort(re *regexp.Regexp, text string, sameOK bool) int {
	mt := re.FindStringSubmatch(text)
	if mt == nil {
		return 0
	}
	n, _ := strconv.Atoi(mt[1])
	if n == -1 && sameOK || n >= 1 && n <= 65535 {
		return n
	}
	return 0
}

// setSetting changes one line of a plugin's settings file and keeps the rest.
// Before the plugin's first start there is no file yet: then it gets a short
// one, and the plugin uses its defaults for everything else.
func setSetting(f *ServerFiles, file string, line *regexp.Regexp, want, fresh string) error {
	text, _, err := f.readText(file)
	if err != nil {
		if _, serr := f.root.Lstat(file); serr == nil {
			return err // there, but not a plain text file
		}
		parts := strings.Split(path.Dir(file), "/")
		for i := range parts {
			if err := f.mkdir(path.Join(parts[:i+1]...)); err != nil {
				return err
			}
		}
		return f.save(file, strings.NewReader(fresh), maxEditSize)
	}
	if line.MatchString(text) {
		text = line.ReplaceAllLiteralString(text, want)
	} else {
		text = strings.TrimRight(text, "\n") + "\n" + want + "\n"
	}
	return f.save(file, strings.NewReader(text), maxEditSize+1024)
}

// portUser names what else uses a port, or "" if nothing does. self's own
// map or voice chat doesn't count, since that is what is being placed.
func portUser(cfg Config, servers []*ServerConfig, self *ServerConfig, udp bool, port int) string {
	if reservedPort(cfg, port) {
		return "BasaltOS itself"
	}
	if udp && port == tailscalePort {
		return "Tailscale"
	}
	proto := "tcp"
	if udp {
		proto = "udp"
	}
	for _, o := range servers {
		whose := o.Name + "'s"
		if o.ID == self.ID {
			whose = "this server's"
		}
		if o.Port == port { // the game listens on UDP too, for its query and for Geyser
			return whose + " game port"
		}
		for _, r := range o.Ports {
			for _, p := range r.protos() {
				if p == proto && r.Port == port {
					return whose + " extra ports"
				}
			}
		}
		if o.ID == self.ID {
			continue
		}
		if !udp && o.webMap() == port {
			return whose + " web map"
		}
		if udp && o.voice() == port {
			return whose + " voice chat"
		}
	}
	return ""
}

// AddonPort is the web map's or voice chat's port, as the page shows it.
type AddonPort struct {
	Port  int    `json:"port"`
	Clash string `json:"clash,omitempty"` // what else uses it, if anything
	Free  int    `json:"free,omitempty"`  // a free port to move it to, when it clashes
}

func addonPort(cfg Config, servers []*ServerConfig, s *ServerConfig, udp bool) *AddonPort {
	port, start := s.webMap(), mapDefaultPort
	if udp {
		port, start = s.voice(), voiceDefaultPort
	}
	if port == 0 {
		return nil
	}
	v := &AddonPort{Port: port, Clash: portUser(cfg, servers, s, udp, port)}
	if v.Clash != "" {
		for p := start; p < start+1000 && p <= 65535; p++ {
			if portUser(cfg, servers, s, udp, p) == "" {
				v.Free = p
				break
			}
		}
	}
	return v
}

// setAddonPort moves the web map or voice chat to another port, in its own
// settings. It takes effect when the server next starts.
func (m *Manager) setAddonPort(id string, udp bool, port int) error {
	s := m.store.server(id)
	if s == nil {
		return errors.New("That server no longer exists.")
	}
	project, name := mapProject, "the web map"
	if udp {
		project, name = voiceProject, "voice chat"
	}
	if !s.hasProject(project) {
		return errors.New("Add " + name + " first.")
	}
	if err := checkPortNumber(m.cfg, port); err != nil {
		return err
	}
	if who := portUser(m.cfg, m.store.view().Servers, s, udp, port); who != "" {
		return fmt.Errorf("Port %d is already used by %s. Choose another.", port, who)
	}
	f, err := openFiles(m.cfg, s.ID)
	if err != nil {
		return err
	}
	defer f.Close()
	if udp {
		err = setSetting(f, voiceSettings(s.Kind), propPort, "port="+strconv.Itoa(port),
			"# BasaltOS: voice chat's port, chosen on the server's Settings page.\nport="+strconv.Itoa(port)+"\n")
	} else {
		err = setSetting(f, mapFolder(s.Kind)+"/webserver.conf", confPort, "port: "+strconv.Itoa(port),
			"# BasaltOS: the web map's port, chosen on the server's Settings page. BlueMap uses its defaults for the rest.\nport: "+strconv.Itoa(port)+"\n")
	}
	if err != nil {
		return err
	}
	if err := m.store.updateServer(id, func(c *ServerConfig) {
		if udp {
			c.VoicePort = port
		} else {
			c.MapPort = port
		}
	}); err != nil {
		return err
	}
	m.needsRestart(id)
	m.portsChanged()
	return nil
}

// extraForwards lists what the router should forward besides the game port:
// voice chat always, the map only when the person turned that on.
func (m *Manager) extraForwards(s *ServerConfig) []extraForward {
	var out []extraForward
	if p := s.voice(); p > 0 && !reservedPort(m.cfg, p) && !(p == s.Port && s.Bedrock) {
		out = append(out, extraForward{p, true, "voice chat"})
	}
	if p := s.webMap(); p > 0 && s.MapRouter && !reservedPort(m.cfg, p) && p != s.Port {
		out = append(out, extraForward{p, false, "web map"})
	}
	return out
}

// ---- Routes ---------------------------------------------------------------

func (a *App) mapVoiceRoutes(mux *http.ServeMux) {
	toggle := func(set func(ctx context.Context, id string, on bool) error) http.HandlerFunc {
		return a.withServer(func(w http.ResponseWriter, r *http.Request, s *ServerConfig) {
			var req struct {
				On bool `json:"on"`
			}
			if !readBody(w, r, &req) {
				return
			}
			lock := a.addonLocks.of(s.ID)
			lock.Lock()
			defer lock.Unlock()
			ctx, cancel := context.WithTimeout(r.Context(), 3*time.Minute)
			defer cancel()
			done(w, set(ctx, s.ID, req.On))
		})
	}
	port := func(udp bool) http.HandlerFunc {
		return a.withServer(func(w http.ResponseWriter, r *http.Request, s *ServerConfig) {
			var req struct {
				Port int `json:"port"`
			}
			if !readBody(w, r, &req) {
				return
			}
			lock := a.addonLocks.of(s.ID)
			lock.Lock()
			defer lock.Unlock()
			done(w, a.mgr.setAddonPort(s.ID, udp, req.Port))
		})
	}
	mux.HandleFunc("PUT /api/servers/{id}/map", toggle(a.mgr.setMap))
	mux.HandleFunc("PUT /api/servers/{id}/voice", toggle(a.mgr.setVoice))
	mux.HandleFunc("PUT /api/servers/{id}/map/port", port(false))
	mux.HandleFunc("PUT /api/servers/{id}/voice/port", port(true))
	mux.HandleFunc("POST /api/servers/{id}/map/accept", a.withServer(func(w http.ResponseWriter, r *http.Request, s *ServerConfig) {
		lock := a.addonLocks.of(s.ID)
		lock.Lock()
		defer lock.Unlock()
		done(w, a.mgr.acceptMapTerms(s.ID))
	}))
	mux.HandleFunc("PUT /api/servers/{id}/map/router", a.withServer(func(w http.ResponseWriter, r *http.Request, s *ServerConfig) {
		var req struct {
			On bool `json:"on"`
		}
		if readBody(w, r, &req) {
			done(w, a.mgr.setMapRouter(s.ID, req.On))
		}
	}))
}
