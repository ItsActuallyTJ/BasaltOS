package main

import (
	"archive/zip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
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

func yamlField(b []byte, key string) string {
	m := regexp.MustCompile(`(?m)^` + key + `:[ \t]*(.*?)[ \t]*\r?$`).FindSubmatch(b)
	if m == nil {
		return ""
	}
	return strings.Trim(string(m[1]), `"'`)
}

// tomlField reads the first plain string with that key, which in a mod's
// description is the mod's own. A placeholder the build should have filled
// in, such as ${file.jarVersion}, counts as nothing.
func tomlField(b []byte, key string) string {
	m := regexp.MustCompile(`(?m)^[ \t]*` + key + `[ \t]*=[ \t]*["']([^"'\r\n]*)["']`).FindSubmatch(b)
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
	if m := regexp.MustCompile(`"` + key + `"\s*:\s*"([^"]*)"`).FindSubmatch(b); m != nil {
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

func (m *Manager) addons(s *ServerConfig) ([]Addon, error) {
	k, ok := addonKinds[s.Kind]
	if !ok {
		return nil, errNoAddons
	}
	f, err := openFiles(m.cfg, s.ID)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	out := []Addon{}
	entries, err := f.list(k.Folder)
	if err != nil {
		return out, nil // the folder appears on first start
	}
	for _, e := range entries {
		file := strings.TrimSuffix(e.Name, offSuffix)
		if e.Dir || !strings.HasSuffix(file, ".jar") {
			continue
		}
		a := Addon{File: file, Name: strings.TrimSuffix(file, ".jar"), Size: e.Size, Enabled: file == e.Name, Project: s.Addons[file]}
		if h, i, err := f.openRegular(path.Join(k.Folder, e.Name)); err == nil {
			if n, v, _ := describeJar(h, i.Size(), k.Files); n != "" {
				a.Name, a.Version = n, v
			}
			h.Close()
		}
		out = append(out, a)
	}
	return out, nil
}

// addAddon checks a jar and puts it in place, replacing replaces if given.
func (m *Manager) addAddon(s *ServerConfig, file string, jar *os.File, project string) error {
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
	if err := f.save(path.Join(k.Folder, file), jar, maxUploadSize); err != nil {
		return err
	}
	_ = f.root.Remove(path.Join(k.Folder, file+offSuffix))
	// A newer version usually has a new file name: take the old one out.
	for old, p := range s.Addons {
		if p == project && project != "" && old != file {
			_ = f.root.Remove(path.Join(k.Folder, old))
			_ = f.root.Remove(path.Join(k.Folder, old+offSuffix))
		}
	}
	m.needsRestart(s.ID)
	return m.store.updateServer(s.ID, func(c *ServerConfig) {
		for old, p := range c.Addons {
			if old == file || p == project && project != "" {
				delete(c.Addons, old)
			}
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
	l, _ := m.addons(s)
	for _, a := range l {
		if a.Project != "" {
			have[a.Project] = true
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
	ID      string `json:"id"`
	Project string `json:"project_id"`
	Number  string `json:"version_number"`
	Type    string `json:"version_type"`
	Files   []struct {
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
	have := m.installedProjects(s)
	type ready struct {
		file, project string
		jar           *os.File
	}
	var all []ready
	defer func() {
		for _, r := range all {
			r.jar.Close()
		}
	}()
	seen := map[string]bool{project: true}
	for queue := []string{project}; len(queue) > 0; queue = queue[1:] {
		p := queue[0]
		if !modrinthID.MatchString(p) || len(all) >= 25 {
			return nil, errors.New("Modrinth sent something unexpected, so nothing was installed.")
		}
		tries := [][]string{k.Loaders}
		if p == project && len(prefer) > 0 {
			tries = [][]string{prefer, k.Loaders}
		}
		var v *modrinthVersion
		for _, loaders := range tries {
			if v != nil {
				break
			}
			var vs []modrinthVersion
			q := url.Values{"loaders": {jsonList(loaders...)}, "game_versions": {jsonList(s.Version)}}
			if err := getJSON(ctx, modrinthAPI+"/project/"+p+"/version?"+q.Encode(), &vs); err != nil {
				return nil, err
			}
			v = bestAddonVersion(vs)
		}
		if v == nil {
			return nil, &noBuildError{k.Word, s.Version, p == project}
		}
		f := v.Files[0]
		for _, o := range v.Files {
			if o.Primary {
				f = o
			}
		}
		if !strings.HasPrefix(f.URL, "https://cdn.modrinth.com/") || f.Hashes["sha512"] == "" || !jarName.MatchString(f.Filename) {
			return nil, errors.New("Modrinth sent something unexpected, so nothing was installed.")
		}
		jar, err := m.tempFile()
		if err != nil {
			return nil, err
		}
		all = append(all, ready{f.Filename, p, jar})
		if err := downloadTo(ctx, &Artifact{URL: f.URL, SHA512: f.Hashes["sha512"]}, jar, nil); err != nil {
			return nil, err
		}
		for _, d := range v.Dependencies {
			if d.Type == "required" && d.Project != "" && !seen[d.Project] && !have[d.Project] {
				seen[d.Project] = true
				queue = append(queue, d.Project)
			}
		}
	}
	var names []string
	for i := len(all) - 1; i >= 0; i-- { // what it needs first, itself last
		if err := m.addAddon(m.store.server(s.ID), all[i].file, all[i].jar, all[i].project); err != nil {
			return names, err
		}
		names = append(names, all[i].file)
	}
	return names, nil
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
