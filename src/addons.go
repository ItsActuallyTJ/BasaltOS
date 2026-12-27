package main

import (
	"archive/zip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// Add-ons are plugins on Paper and mods on Fabric: the same idea, with a
// different folder and a different description file inside the jar.

type addonKind struct {
	Folder  string
	Word    string
	Loaders []string // what Modrinth calls compatible builds
	Files   []string // description files, best first
}

var addonKinds = map[string]addonKind{
	"paper":    {"plugins", "plugin", []string{"paper", "spigot", "bukkit"}, []string{"paper-plugin.yml", "plugin.yml"}},
	"fabric":   {"mods", "mod", []string{"fabric"}, []string{"fabric.mod.json"}},
	"neoforge": {"mods", "mod", []string{"neoforge"}, []string{"META-INF/neoforge.mods.toml", "META-INF/mods.toml"}},
	"purpur":   {"plugins", "plugin", []string{"purpur", "paper", "spigot", "bukkit"}, []string{"paper-plugin.yml", "plugin.yml"}},
	"forge":    {"mods", "mod", []string{"forge"}, []string{"META-INF/mods.toml"}},
	"quilt":    {"mods", "mod", []string{"quilt", "fabric"}, []string{"quilt.mod.json", "fabric.mod.json"}},
}

var errNoAddons = errors.New("Vanilla servers can't load plugins or mods. Create a Paper, Purpur, Fabric, Quilt, NeoForge or Forge server for that.")

type Addon struct {
	File    string `json:"file"` // without ".disabled"
	Name    string `json:"name"`
	Version string `json:"version"`
	Size    int64  `json:"size"`
	Enabled bool   `json:"enabled"`
	Project string `json:"project,omitempty"` // Modrinth project, if installed from there
}

const offSuffix = ".disabled"

var jarName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 ._+()\[\]'!,&@~-]{0,150}\.jar$`)

// describeJar reads the name and version out of a jar, and reports which kind
// of description file it has.
func describeJar(r io.ReaderAt, size int64, names []string) (name, version, found string) {
	z, err := zip.NewReader(r, size)
	if err != nil {
		return "", "", ""
	}
	for _, want := range names {
		for _, e := range z.File {
			if e.Name != want {
				continue
			}
			f, err := e.Open()
			if err != nil {
				continue
			}
			b, _ := io.ReadAll(io.LimitReader(f, 256<<10))
			f.Close()
			if strings.HasSuffix(want, ".json") {
				name, version = jsonField(b, "name"), jsonField(b, "version")
			} else if strings.HasSuffix(want, ".toml") {
				name, version = tomlField(b, "displayName"), tomlField(b, "version")
			} else {
				name, version = yamlField(b, "name"), yamlField(b, "version")
			}
			return clipText(name, 60), clipText(version, 40), want
		}
	}
	return "", "", ""
}

// fieldPatterns keeps each compiled pattern, as listing a big modpack reads
// hundreds of descriptions.
var fieldPatterns sync.Map

func fieldPattern(expr string) *regexp.Regexp {
	if re, ok := fieldPatterns.Load(expr); ok {
		return re.(*regexp.Regexp)
	}
	re, _ := fieldPatterns.LoadOrStore(expr, regexp.MustCompile(expr))
	return re.(*regexp.Regexp)
}

func yamlField(b []byte, key string) string {
	m := fieldPattern(`(?m)^` + key + `:[ \t]*(.*?)[ \t]*\r?$`).FindSubmatch(b)
	if m == nil {
		return ""
	}
	return strings.Trim(string(m[1]), `"'`)
}

// tomlField reads the first plain string with that key, which in a mod's
// description is the mod's own. A placeholder the build should have filled
// in, such as ${file.jarVersion}, counts as nothing.
func tomlField(b []byte, key string) string {
	m := fieldPattern(`(?m)^[ \t]*` + key + `[ \t]*=[ \t]*["']([^"'\r\n]*)["']`).FindSubmatch(b)
	if m == nil || strings.Contains(string(m[1]), "${") {
		return ""
	}
	return string(m[1])
}

func jsonField(b []byte, key string) string {
	var v map[string]any
	if json.Unmarshal(b, &v) == nil {
		s, _ := v[key].(string)
		return s
	}
	// Some mods ship JSON with raw line breaks in it, which the game accepts.
	if m := fieldPattern(`"` + key + `"\s*:\s*"([^"]*)"`).FindSubmatch(b); m != nil {
		return string(m[1])
	}
	return ""
}

func clipText(s string, n int) string {
	s = strings.TrimSpace(cleanLine(s))
	if utf8.RuneCountInString(s) > n {
		return string([]rune(s)[:n-1]) + "…"
	}
	return s
}

// jarCache remembers what each jar says about itself, by server, file name,
// size and date, so listing a modpack opens only the jars that changed.
type jarCache struct {
	mu   sync.Mutex
	jars map[string]map[string]jarDetail // server, then file name on disk
}

type jarDetail struct {
	size, mod     int64
	name, version string
}

func (c *jarCache) get(server, file string, size, mod int64) (jarDetail, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	d, ok := c.jars[server][file]
	return d, ok && d.size == size && d.mod == mod
}

// keep stores what was read this time and forgets jars that are gone.
func (c *jarCache) keep(server string, now map[string]jarDetail) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.jars == nil {
		c.jars = map[string]map[string]jarDetail{}
	}
	if len(now) == 0 {
		delete(c.jars, server)
	} else {
		c.jars[server] = now
	}
}

// addonFiles lists the jars without opening them, which is all that knowing
// what is installed needs.
func (m *Manager) addonFiles(s *ServerConfig) (*ServerFiles, []FileEntry, error) {
	k, ok := addonKinds[s.Kind]
	if !ok {
		return nil, nil, errNoAddons
	}
	f, err := openFiles(m.cfg, s.ID)
	if err != nil {
		return nil, nil, err
	}
	entries, err := f.list(k.Folder)
	if err != nil {
		return f, nil, nil // the folder appears on first start
	}
	var jars []FileEntry
	for _, e := range entries {
		if !e.Dir && strings.HasSuffix(strings.TrimSuffix(e.Name, offSuffix), ".jar") {
			jars = append(jars, e)
		}
	}
	return f, jars, nil
}

func (m *Manager) addons(s *ServerConfig) ([]Addon, error) {
	f, jars, err := m.addonFiles(s)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	k := addonKinds[s.Kind]
	out, seen := []Addon{}, map[string]jarDetail{}
	for _, e := range jars {
		file := strings.TrimSuffix(e.Name, offSuffix)
		a := Addon{File: file, Name: strings.TrimSuffix(file, ".jar"), Size: e.Size, Enabled: file == e.Name, Project: s.Addons[file]}
		d, ok := m.jars.get(s.ID, e.Name, e.Size, e.Modified)
		if !ok {
			d = jarDetail{size: e.Size, mod: e.Modified}
			if h, i, err := f.openRegular(path.Join(k.Folder, e.Name)); err == nil {
				d.name, d.version, _ = describeJar(h, i.Size(), k.Files)
				h.Close()
			}
		}
		seen[e.Name] = d
		if d.name != "" {
			a.Name, a.Version = d.name, d.version
		}
		out = append(out, a)
	}
	m.jars.keep(s.ID, seen)
	return out, nil
}

// addAddon checks a jar and puts it in place. A jar from the same Modrinth
// project takes the place of the one already there.
func (m *Manager) addAddon(s *ServerConfig, file string, jar *os.File, project string) error {
	return m.putAddon(s, file, jar, project, "", false)
}

// putAddon is addAddon for an update: replaces names the jar this one takes
// the place of, even if BasaltOS didn't install it, and off keeps the new
// one turned off like the old. The old jar goes only once the new one is in
// place.
func (m *Manager) putAddon(s *ServerConfig, file string, jar *os.File, project, replaces string, off bool) error {
	k, ok := addonKinds[s.Kind]
	if !ok {
		return errNoAddons
	}
	if !jarName.MatchString(file) {
		return errors.New("The file needs to be a .jar with a plain name.")
	}
	i, err := jar.Stat()
	if err != nil {
		return err
	}
	if _, _, found := describeJar(jar, i.Size(), k.Files); found == "" {
		// In a fixed order, so a Fabric mod is called one, not a Quilt mod.
		for _, other := range []string{"paper", "fabric", "neoforge", "forge", "purpur", "quilt"} {
			ok := addonKinds[other]
			if _, _, found := describeJar(jar, i.Size(), ok.Files); other != s.Kind && found != "" {
				return fmt.Errorf("%s is a %s for %s, but this is a %s server.", file, ok.Word, kindName(other), kindName(s.Kind))
			}
		}
		return fmt.Errorf("%s is not a %s %s.", file, kindName(s.Kind), k.Word)
	}
	f, err := openFiles(m.cfg, s.ID)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := f.mkdir(k.Folder); err != nil {
		return err
	}
	if _, err := jar.Seek(0, io.SeekStart); err != nil {
		return err
	}
	target, twin := path.Join(k.Folder, file), path.Join(k.Folder, file+offSuffix)
	if off {
		target, twin = twin, target
	}
	if err := f.save(target, jar, maxUploadSize); err != nil {
		return err
	}
	_ = f.root.Remove(twin)
	// A newer version usually has a new file name: take the old one out.
	var olds []string
	for old, p := range s.Addons {
		if p == project && project != "" && old != file {
			olds = append(olds, old)
		}
	}
	if replaces != "" && replaces != file {
		olds = append(olds, replaces)
	}
	for _, old := range olds {
		_ = f.root.Remove(path.Join(k.Folder, old))
		_ = f.root.Remove(path.Join(k.Folder, old+offSuffix))
	}
	m.needsRestart(s.ID)
	return m.store.updateServer(s.ID, func(c *ServerConfig) {
		for old, p := range c.Addons {
			if old == file || p == project && project != "" {
				delete(c.Addons, old)
			}
		}
		for _, old := range olds {
			delete(c.Addons, old)
		}
		if project != "" {
			if c.Addons == nil {
				c.Addons = map[string]string{}
			}
			c.Addons[file] = project
		}
	})
}

func kindName(k string) string {
	return map[string]string{"paper": "Paper", "fabric": "Fabric", "neoforge": "NeoForge", "vanilla": "vanilla", "purpur": "Purpur", "forge": "Forge", "quilt": "Quilt"}[k]
}

// changeAddon turns an add-on on or off, or deletes it.
func (m *Manager) changeAddon(s *ServerConfig, file, action string) error {
	k, ok := addonKinds[s.Kind]
	if !ok {
		return errNoAddons
	}
	if path.Base(file) != file || !strings.HasSuffix(file, ".jar") {
		return errBadPath
	}
	f, err := openFiles(m.cfg, s.ID)
	if err != nil {
		return err
	}
	defer f.Close()
	on := path.Join(k.Folder, file)
	switch action {
	case "enable":
		err = f.rename(on+offSuffix, on)
	case "disable":
		err = f.rename(on, on+offSuffix)
	case "delete":
		err = f.remove(on)
		if f.remove(on+offSuffix) == nil {
			err = nil
		}
		if err == nil {
			err = m.store.updateServer(s.ID, func(c *ServerConfig) { delete(c.Addons, file) })
		}
	default:
		err = errors.New("Unknown action.")
	}
	if err == nil {
		m.needsRestart(s.ID)
	}
	return err
}

// tempFile makes a private scratch file that is gone once closed.
func (m *Manager) tempFile() (*os.File, error) {
	dir := filepath.Join(m.cfg.DataDir, "system", "tmp")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	f, err := os.CreateTemp(dir, "jar-*")
	if err == nil {
		os.Remove(f.Name())
	}
	return f, err
}

// ---- Modrinth ------------------------------------------------------------

const modrinthAPI = "https://api.modrinth.com/v2"

type SearchHit struct {
	ID          string `json:"id"`
	Slug        string `json:"slug"`
	Title       string `json:"title"`
	Description string `json:"description"`
	Author      string `json:"author"`
	Downloads   int    `json:"downloads"`
	Installed   bool   `json:"installed"`
}

func jsonList(v ...string) string { b, _ := json.Marshal(v); return string(b) }

// installedProjects goes by the files that are really there, since one may
// have been deleted by hand.
func (m *Manager) installedProjects(s *ServerConfig) map[string]bool {
	have := map[string]bool{}
	f, jars, err := m.addonFiles(s)
	if err != nil {
		return have
	}
	f.Close()
	for _, e := range jars {
		if p := s.Addons[strings.TrimSuffix(e.Name, offSuffix)]; p != "" {
			have[p] = true
		}
	}
	return have
}

func (m *Manager) searchAddons(ctx context.Context, s *ServerConfig, query string) ([]SearchHit, error) {
	k, ok := addonKinds[s.Kind]
	if !ok {
		return nil, errNoAddons
	}
	var loaders []string
	for _, l := range k.Loaders {
		loaders = append(loaders, "categories:"+l)
	}
	facets, _ := json.Marshal([][]string{loaders, {"versions:" + s.Version},
		{"project_type:" + k.Word}, {"server_side:required", "server_side:optional"}})
	q := url.Values{"query": {query}, "limit": {"20"}, "facets": {string(facets)}}
	if query == "" {
		q.Set("index", "downloads")
	}
	var r struct {
		Hits []struct {
			Project     string `json:"project_id"`
			Slug        string `json:"slug"`
			Title       string `json:"title"`
			Description string `json:"description"`
			Author      string `json:"author"`
			Downloads   int    `json:"downloads"`
		} `json:"hits"`
	}
	if err := getJSON(ctx, modrinthAPI+"/search?"+q.Encode(), &r); err != nil {
		return nil, err
	}
	have := m.installedProjects(s)
	out := []SearchHit{}
	for _, h := range r.Hits {
		out = append(out, SearchHit{h.Project, h.Slug, clipText(h.Title, 60), clipText(h.Description, 200), clipText(h.Author, 40), h.Downloads, have[h.Project]})
	}
	return out, nil
}

type modrinthVersion struct {
	ID           string    `json:"id"`
	Project      string    `json:"project_id"`
	Number       string    `json:"version_number"`
	Type         string    `json:"version_type"`
	Published    time.Time `json:"date_published"`
	Loaders      []string  `json:"loaders"`
	GameVersions []string  `json:"game_versions"`
	Files        []struct {
		URL      string            `json:"url"`
		Filename string            `json:"filename"`
		Primary  bool              `json:"primary"`
		Hashes   map[string]string `json:"hashes"`
	} `json:"files"`
	Dependencies []struct {
		Project string `json:"project_id"`
		Type    string `json:"dependency_type"`
	} `json:"dependencies"`
}

var modrinthID = regexp.MustCompile(`^[A-Za-z0-9]{6,12}$`)

// noBuildError says Modrinth has no build of a project for this server.
// first is true when it is the project asked for, not something it needs.
type noBuildError struct {
	word, version string
	first         bool
}

func (e *noBuildError) Error() string {
	return fmt.Sprintf("Something this %s needs has no version for Minecraft %s, so nothing was installed.", e.word, e.version)
}

// installAddon installs a project and everything it says it cannot run
// without. Nothing is put in place until every download has been checked.
// prefer names loaders to try first for the project itself, for one that
// publishes a build made for this server's loader beside a more general one.
func (m *Manager) installAddon(ctx context.Context, s *ServerConfig, project string, prefer ...string) ([]string, error) {
	k, ok := addonKinds[s.Kind]
	if !ok {
		return nil, errNoAddons
	}
	if !modrinthID.MatchString(project) {
		return nil, errUnexpected
	}
	v, err := newestAddonVersion(ctx, s, k, project, prefer...)
	if err != nil {
		if nb := (*noBuildError)(nil); errors.As(err, &nb) {
			nb.first = true // the project itself, not something it needs
		}
		return nil, err
	}
	all, err := m.fetchAddons(ctx, s, k, []*modrinthVersion{v}, m.installedProjects(s))
	defer closeJars(all)
	if err != nil {
		return nil, err
	}
	var names []string
	for i := len(all) - 1; i >= 0; i-- { // what it needs first, itself last
		if err := m.addAddon(m.store.server(s.ID), all[i].file, all[i].jar, all[i].version.Project); err != nil {
			return names, err
		}
		names = append(names, all[i].file)
	}
	return names, nil
}

var errUnexpected = errors.New("Modrinth sent something unexpected, so nothing was installed.")

// readyJar is a download that matched Modrinth's checksum, in a private
// file the game can't reach.
type readyJar struct {
	file    string
	jar     *os.File
	version *modrinthVersion
}

func closeJars(all []readyJar) {
	for _, r := range all {
		r.jar.Close()
	}
}

// newestAddonVersion asks Modrinth for a project's best version for this
// server's game version and loader. prefer names loaders to try first, for a
// project that publishes a build made for this server's loader beside a more
// general one.
func newestAddonVersion(ctx context.Context, s *ServerConfig, k addonKind, project string, prefer ...string) (*modrinthVersion, error) {
	tries := [][]string{k.Loaders}
	if len(prefer) > 0 {
		tries = [][]string{prefer, k.Loaders}
	}
	var v *modrinthVersion
	for _, loaders := range tries {
		var vs []modrinthVersion
		q := url.Values{"loaders": {jsonList(loaders...)}, "game_versions": {jsonList(s.Version)}}
		if err := getJSON(ctx, modrinthAPI+"/project/"+project+"/version?"+q.Encode(), &vs); err != nil {
			return nil, err
		}
		if v = bestAddonVersion(vs); v != nil {
			break
		}
	}
	if v == nil {
		return nil, &noBuildError{k.Word, s.Version, false}
	}
	if v.Project == "" {
		v.Project = project
	}
	if v.Project != project {
		return nil, errUnexpected
	}
	return v, nil
}

// addonFile picks the file to download from a version, and checks it comes
// from Modrinth's own CDN with a SHA-512 to check it against.
func addonFile(v *modrinthVersion) (name, link, sha512 string, ok bool) {
	if len(v.Files) == 0 {
		return "", "", "", false
	}
	f := v.Files[0]
	for _, o := range v.Files {
		if o.Primary {
			f = o
		}
	}
	sum := strings.ToLower(f.Hashes["sha512"])
	if !strings.HasPrefix(f.URL, "https://cdn.modrinth.com/") || !sha512Hex.MatchString(sum) || !jarName.MatchString(f.Filename) {
		return "", "", "", false
	}
	return f.Filename, f.URL, sum, true
}

var sha512Hex = regexp.MustCompile(`^[0-9a-f]{128}$`)

// fetchAddons downloads each of start, then everything they say they cannot
// run without that isn't in have. The caller closes what it returns, even
// with an error.
func (m *Manager) fetchAddons(ctx context.Context, s *ServerConfig, k addonKind, start []*modrinthVersion, have map[string]bool) ([]readyJar, error) {
	var all []readyJar
	seen := map[string]bool{}
	for _, v := range start {
		seen[v.Project] = true
	}
	for queue := start; len(queue) > 0; queue = queue[1:] {
		v := queue[0]
		if !modrinthID.MatchString(v.Project) || len(all) >= 25 {
			return all, errUnexpected
		}
		name, link, sum, ok := addonFile(v)
		if !ok {
			return all, errUnexpected
		}
		jar, err := m.tempFile()
		if err != nil {
			return all, err
		}
		all = append(all, readyJar{name, jar, v})
		if err := downloadTo(ctx, &Artifact{URL: link, SHA512: sum}, jar, nil); err != nil {
			return all, err
		}
		for _, d := range v.Dependencies {
			if d.Type != "required" || d.Project == "" || seen[d.Project] || have[d.Project] {
				continue
			}
			seen[d.Project] = true
			if !modrinthID.MatchString(d.Project) {
				return all, errUnexpected
			}
			need, err := newestAddonVersion(ctx, s, k, d.Project)
			if err != nil {
				return all, err
			}
			queue = append(queue, need)
		}
	}
	return all, nil
}

// bestAddonVersion prefers the newest finished release over newer test builds.
func bestAddonVersion(vs []modrinthVersion) *modrinthVersion {
	for _, want := range []string{"release", "beta", "alpha"} {
		for i := range vs {
			if vs[i].Type == want && len(vs[i].Files) > 0 {
				return &vs[i]
			}
		}
	}
	return nil
}

// addonRoutes are the web page's requests for plugins and mods.
func (a *App) addonRoutes(mux *http.ServeMux) {
	a.addonUpdateRoutes(mux)
	mux.HandleFunc("GET /api/servers/{id}/addons", a.withServer(func(w http.ResponseWriter, r *http.Request, s *ServerConfig) {
		l, err := a.mgr.addons(s)
		if err != nil {
			replyErr(w, 409, err)
			return
		}
		reply(w, 200, l)
	}))
	mux.HandleFunc("GET /api/servers/{id}/addons/search", a.withServer(func(w http.ResponseWriter, r *http.Request, s *ServerConfig) {
		l, err := a.mgr.searchAddons(r.Context(), s, strings.TrimSpace(r.URL.Query().Get("q")))
		if err != nil {
			replyErr(w, 502, err)
			return
		}
		reply(w, 200, l)
	}))
	mux.HandleFunc("POST /api/servers/{id}/addons/install", a.withServer(func(w http.ResponseWriter, r *http.Request, s *ServerConfig) {
		var req struct{ Project string }
		if !readBody(w, r, &req) {
			return
		}
		lock := a.addonLocks.of(s.ID)
		lock.Lock()
		defer lock.Unlock()
		files, err := a.mgr.installAddon(r.Context(), a.store.server(s.ID), req.Project)
		if err != nil {
			replyErr(w, 409, err)
			return
		}
		reply(w, 200, map[string]any{"installed": files})
	}))
	// A modpack's server files, read before the server is created.
	mux.HandleFunc("POST /api/packs", a.protect(func(w http.ResponseWriter, r *http.Request) {
		info, err := a.mgr.packs.add(http.MaxBytesReader(w, r.Body, maxPackSize+1), r.URL.Query().Get("name"))
		if err != nil {
			replyErr(w, 400, err)
			return
		}
		reply(w, 200, info)
	}))
	mux.HandleFunc("POST /api/servers/{id}/addons/upload", a.withServer(func(w http.ResponseWriter, r *http.Request, s *ServerConfig) {
		t, err := a.mgr.tempFile()
		if err != nil {
			replyErr(w, 500, err)
			return
		}
		defer t.Close()
		if _, err := io.Copy(t, &spaceGuard{r: http.MaxBytesReader(w, r.Body, 512<<20), dir: a.cfg.DataDir}); err != nil {
			replyErr(w, 400, errors.New("The upload did not finish: "+err.Error()))
			return
		}
		lock := a.addonLocks.of(s.ID)
		lock.Lock()
		defer lock.Unlock()
		done(w, a.mgr.addAddon(a.store.server(s.ID), r.URL.Query().Get("name"), t, ""))
	}))
	mux.HandleFunc("PUT /api/servers/{id}/cloud", a.withServer(func(w http.ResponseWriter, r *http.Request, s *ServerConfig) {
		var req struct {
			On bool `json:"on"`
		}
		if !readBody(w, r, &req) {
			return
		}
		if err := a.backups.setCloudServer(s.ID, req.On); err != nil {
			replyErr(w, 409, err)
			return
		}
		reply(w, 200, map[string]bool{"ok": true})
	}))
	mux.HandleFunc("PUT /api/backups/cloud", a.protect(func(w http.ResponseWriter, r *http.Request) {
		var req CloudRequest
		if !readBody(w, r, &req) {
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), time.Minute)
		defer cancel()
		key, err := a.backups.cloudSetup(ctx, req)
		if errors.Is(err, errNeedKey) {
			reply(w, 409, map[string]any{"error": err.Error(), "needKey": true})
			return
		}
		if err != nil {
			replyErr(w, 400, err)
			return
		}
		reply(w, 200, map[string]string{"recoveryKey": key})
	}))
	mux.HandleFunc("DELETE /api/backups/cloud", a.protect(func(w http.ResponseWriter, r *http.Request) {
		if err := a.backups.cloudOff(); err != nil {
			replyErr(w, 500, err)
			return
		}
		reply(w, 200, map[string]bool{"ok": true})
	}))
	mux.HandleFunc("POST /api/backups/cloud/upload", a.protect(func(w http.ResponseWriter, r *http.Request) {
		if err := a.backups.cloudNow(); err != nil {
			replyErr(w, 409, err)
			return
		}
		reply(w, 202, map[string]bool{"ok": true})
	}))
	mux.HandleFunc("GET /api/backups/cloud/key", a.protect(func(w http.ResponseWriter, r *http.Request) {
		k, err := a.backups.recoveryKey()
		if err != nil {
			replyErr(w, 404, err)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		reply(w, 200, map[string]string{"recoveryKey": k})
	}))
	mux.HandleFunc("GET /api/backups/cloud/backups", a.protect(func(w http.ResponseWriter, r *http.Request) {
		l, err := a.backups.cloudBackups()
		if err != nil {
			replyErr(w, http.StatusConflict, errors.New(cap1(strings.TrimSuffix(err.Error(), "."))+"."))
			return
		}
		reply(w, 200, l)
	}))
	mux.HandleFunc("POST /api/backups/cloud/{machine}/{server}/{stamp}/restore", a.protect(func(w http.ResponseWriter, r *http.Request) {
		var req RestoreRequest
		if readBody(w, r, &req) {
			done(w, a.backups.restoreFromCloud(r.PathValue("machine"), r.PathValue("server"), r.PathValue("stamp"), req))
		}
	}))
	mux.HandleFunc("POST /api/backups/cloud/{machine}/restore-all", a.protect(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Eula bool }
		if readBody(w, r, &req) {
			done(w, a.backups.restoreCloudMachine(r.PathValue("machine"), req.Eula))
		}
	}))
	mux.HandleFunc("DELETE /api/backups/cloud/{machine}/{server}/{stamp}", a.protect(func(w http.ResponseWriter, r *http.Request) {
		done(w, a.backups.deleteFromCloud(r.PathValue("machine"), r.PathValue("server"), r.PathValue("stamp")))
	}))
	mux.HandleFunc("POST /api/servers/{id}/version", a.withServer(func(w http.ResponseWriter, r *http.Request, s *ServerConfig) {
		var req struct {
			Version string `json:"version"`
		}
		if !readBody(w, r, &req) {
			return
		}
		if err := a.backups.changeVersion(s.ID, req.Version); err != nil {
			replyErr(w, 409, err)
			return
		}
		reply(w, 202, map[string]bool{"ok": true})
	}))
	mux.HandleFunc("GET /api/alerts", a.protect(func(w http.ResponseWriter, r *http.Request) {
		reply(w, 200, a.mgr.alerts.view())
	}))
	mux.HandleFunc("PUT /api/alerts", a.protect(func(w http.ResponseWriter, r *http.Request) {
		var req AlertRequest
		if readBody(w, r, &req) {
			done(w, a.mgr.alerts.setup(req))
		}
	}))
	mux.HandleFunc("DELETE /api/alerts", a.protect(func(w http.ResponseWriter, r *http.Request) {
		done(w, a.mgr.alerts.off())
	}))
	mux.HandleFunc("POST /api/alerts/test", a.protect(func(w http.ResponseWriter, r *http.Request) {
		done(w, a.mgr.alerts.test(r.Context()))
	}))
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
	// A modpack's new server files, uploaded to /api/packs first.
	mux.HandleFunc("POST /api/servers/{id}/pack", a.withServer(func(w http.ResponseWriter, r *http.Request, s *ServerConfig) {
		var req struct {
			Pack string `json:"pack"`
		}
		if !readBody(w, r, &req) {
			return
		}
		if err := a.backups.updatePack(s.ID, req.Pack); err != nil {
			replyErr(w, 409, err)
			return
		}
		reply(w, 202, map[string]bool{"ok": true})
	}))
	mux.HandleFunc("PUT /api/servers/{id}/restarts", a.withServer(func(w http.ResponseWriter, r *http.Request, s *ServerConfig) {
		var req struct {
			CrashRestart bool   `json:"crashRestart"`
			RestartAt    string `json:"restartAt"`
		}
		if !readBody(w, r, &req) {
			return
		}
		if err := a.mgr.setRestarts(s.ID, req.CrashRestart, req.RestartAt); err != nil {
			replyErr(w, 400, err)
			return
		}
		reply(w, 200, map[string]bool{"ok": true})
	}))
	// The whole list at once, so the page never has to merge.
	mux.HandleFunc("PUT /api/servers/{id}/schedule", a.withServer(func(w http.ResponseWriter, r *http.Request, s *ServerConfig) {
		var req struct {
			Items []ScheduledItem `json:"items"`
		}
		if !readBody(w, r, &req) {
			return
		}
		items, err := a.mgr.setSchedule(s.ID, req.Items)
		if err != nil {
			replyErr(w, 400, err)
			return
		}
		reply(w, 200, map[string]any{"items": items})
	}))
}
