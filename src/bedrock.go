package main

// Bedrock players: phones, consoles and Windows can join a Java server
// through Geyser, which translates between the two editions, and Floodgate,
// which lets Bedrock players in without a Java account. Both are made by
// GeyserMC and are ordinary plugins or mods, so they run inside the game
// server's sandbox like any other. BasaltOS only downloads them from GeyserMC's
// own releases, checks their checksums, and sets one thing: Bedrock players
// use the same port number as the server, over UDP, so nothing new needs
// choosing, opening or forwarding by hand.

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"regexp"
	"strings"
	"time"
)

// The GeyserMC projects on Modrinth, by id, which the Mods tab also uses.
const (
	geyserProject    = "wKkoqHrH"
	floodgateProject = "bWrNNfkb"
	// Floodgate for Paper isn't on Modrinth. GeyserMC's own download site
	// has it, and records it under this name instead of a Modrinth id.
	floodgatePaper = "geysermc-floodgate"
	geyserDownload = "https://download.geysermc.org/v2/projects/floodgate/versions/latest/builds/latest"
)

// geyserConfig is where Geyser keeps its settings on each kind of server.
var geyserConfig = map[string]string{
	"paper":    "plugins/Geyser-Spigot/config.yml",
	"purpur":   "plugins/Geyser-Spigot/config.yml",
	"fabric":   "config/Geyser-Fabric/config.yml",
	"neoforge": "config/Geyser-NeoForge/config.yml",
}

// setBedrock lets Bedrock players in, or stops letting them in. Turning it on
// installs Geyser and Floodgate; turning it off removes them.
func (m *Manager) setBedrock(ctx context.Context, id string, on bool) error {
	s := m.store.server(id)
	if s == nil {
		return errors.New("That server no longer exists.")
	}
	if _, ok := geyserConfig[s.Kind]; !ok {
		return errors.New("Bedrock players can join Paper, Purpur, Fabric and NeoForge servers. Create one of those for them.")
	}
	if !on {
		return m.bedrockOff(s)
	}
	if _, err := m.installAddon(ctx, s, geyserProject); err != nil {
		return bedrockFailed(err)
	}
	if s.Kind == "paper" || s.Kind == "purpur" {
		if err := m.installFloodgatePaper(ctx, m.store.server(id)); err != nil {
			return bedrockFailed(err)
		}
	} else if _, err := m.installAddon(ctx, m.store.server(id), floodgateProject); err != nil {
		return bedrockFailed(err)
	}
	if err := m.geyserSettings(m.store.server(id), m.geyserDefaults(m.store.server(id))); err != nil {
		return err
	}
	if err := m.store.updateServer(id, func(c *ServerConfig) { c.Bedrock = true }); err != nil {
		return err
	}
	m.needsRestart(id)
	m.portmap.poke()
	return nil
}

func bedrockFailed(err error) error {
	return errors.New("Geyser couldn't be installed: " + strings.TrimSuffix(err.Error(), ".") + ".")
}

// bedrockOff removes the two, keeping Geyser's settings for another time.
func (m *Manager) bedrockOff(s *ServerConfig) error {
	for file, p := range s.Addons {
		if p == geyserProject || p == floodgateProject || p == floodgatePaper {
			if err := m.changeAddon(s, file, "delete"); err != nil && !errors.Is(err, errBadPath) {
				return err
			}
		}
	}
	if err := m.store.updateServer(s.ID, func(c *ServerConfig) { c.Bedrock = false }); err != nil {
		return err
	}
	m.needsRestart(s.ID)
	m.portmap.poke()
	return nil
}

// installFloodgatePaper fetches Floodgate for Paper from GeyserMC's download
// site, which publishes a SHA-256 for every file.
func (m *Manager) installFloodgatePaper(ctx context.Context, s *ServerConfig) error {
	var b struct {
		Version   string `json:"version"`
		Build     int    `json:"build"`
		Downloads map[string]struct {
			Name   string `json:"name"`
			SHA256 string `json:"sha256"`
		} `json:"downloads"`
	}
	if err := getJSON(ctx, geyserDownload, &b); err != nil {
		return err
	}
	d, ok := b.Downloads["spigot"]
	if !ok || !sha256Hex.MatchString(d.SHA256) || !jarName.MatchString(d.Name) || !geyserVersion.MatchString(b.Version) || b.Build <= 0 {
		return errors.New("GeyserMC's download site sent something unexpected")
	}
	jar, err := m.tempFile()
	if err != nil {
		return err
	}
	defer jar.Close()
	url := fmt.Sprintf("https://download.geysermc.org/v2/projects/floodgate/versions/%s/builds/%d/downloads/spigot", b.Version, b.Build)
	if err := downloadTo(ctx, &Artifact{URL: url, SHA256: d.SHA256}, jar, nil); err != nil {
		return err
	}
	return m.addAddon(s, d.Name, jar, floodgatePaper)
}

var (
	sha256Hex     = regexp.MustCompile(`^[0-9a-f]{64}$`)
	geyserVersion = regexp.MustCompile(`^[0-9]+(\.[0-9]+){1,3}$`)
	cloneLine     = regexp.MustCompile(`(?m)^([ \t]+clone-remote-port:[ \t]*)false[ \t]*$`)
)

// geyserDefaults reads the config Geyser would write on its first start, out
// of its own jar, so it can start with the shared port already set. Newer
// Geyser builds its config in code instead; then this finds nothing.
func (m *Manager) geyserDefaults(s *ServerConfig) string {
	k, ok := addonKinds[s.Kind]
	if !ok {
		return ""
	}
	f, err := openFiles(m.cfg, s.ID)
	if err != nil {
		return ""
	}
	defer f.Close()
	for file, p := range s.Addons {
		if p != geyserProject {
			continue
		}
		h, err := f.root.Open(path.Join(k.Folder, file))
		if err != nil {
			continue
		}
		defer h.Close()
		st, err := h.Stat()
		if err != nil || !st.Mode().IsRegular() {
			continue
		}
		z, err := zip.NewReader(h, st.Size())
		if err != nil {
			continue
		}
		for _, e := range z.File {
			if e.Name != "config.yml" || e.UncompressedSize64 > 256<<10 {
				continue
			}
			r, err := e.Open()
			if err != nil {
				break
			}
			b, _ := io.ReadAll(io.LimitReader(r, 256<<10))
			r.Close()
			if cloneLine.Match(b) {
				return string(b)
			}
		}
	}
	return ""
}

// geyserSettings makes Geyser take the server's own port for Bedrock players,
// so each server has its own and they never clash. A config Geyser already
// wrote is changed in that one line. Before its first start it gets Geyser's
// own defaults with that line changed, or, from a Geyser that builds its
// config in code, a file with just that setting, and Geyser fills in the rest.
func (m *Manager) geyserSettings(s *ServerConfig, defaults string) error {
	p, ok := geyserConfig[s.Kind]
	if !ok {
		return nil
	}
	f, err := openFiles(m.cfg, s.ID)
	if err != nil {
		return err
	}
	defer f.Close()
	var now string
	if h, err := f.root.Open(p); err == nil {
		b, err := io.ReadAll(io.LimitReader(h, 1<<20))
		h.Close()
		if err != nil {
			return explain(err)
		}
		now = string(b)
		if !cloneLine.MatchString(now) {
			return nil // already on, or a layout we don't know: leave it be
		}
		now = cloneLine.ReplaceAllString(now, "${1}true")
	} else if defaults != "" {
		now = cloneLine.ReplaceAllString(defaults, "${1}true")
	} else {
		now = "# BasaltOS: Bedrock players join on the same port as Java players.\nbedrock:\n  clone-remote-port: true\n"
	}
	parts := strings.Split(path.Dir(p), "/")
	for i := range parts {
		if err := f.mkdir(path.Join(parts[:i+1]...)); err != nil {
			return err
		}
	}
	return f.save(p, strings.NewReader(now), 1<<20)
}

func (a *App) bedrockRoutes(mux *http.ServeMux) {
	mux.HandleFunc("PUT /api/servers/{id}/bedrock", a.withServer(func(w http.ResponseWriter, r *http.Request, s *ServerConfig) {
		var req struct {
			On bool `json:"on"`
		}
		if !readBody(w, r, &req) {
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Minute)
		defer cancel()
		done(w, a.mgr.setBedrock(ctx, s.ID, req.On))
	}))
}
