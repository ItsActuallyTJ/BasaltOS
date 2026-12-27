package main

import (
	"archive/zip"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// A modpack's server files arrive as a zip that someone downloaded from the
// pack's page, CurseForge's included, so no API key is needed. BasaltOS reads
// which loader the pack wants, installs that loader from its official source,
// and unpacks the rest into the new server. Nothing the zip contains is run.

const (
	maxPackSize    = 4 << 30
	maxPackFiles   = 200_000
	maxPackOpened  = 16 << 30 // unpacked, to stop a zip that expands without end
	packKeep       = 6 * time.Hour
	packTextLimit  = 256 << 10
	packIDPrefixed = "pack-"
)

type PackInfo struct {
	ID      string `json:"id"`
	Kind    string `json:"kind"`    // neoforge or fabric
	Version string `json:"version"` // Minecraft
	Loader  string `json:"loader"`  // NeoForge build; empty for Fabric
	Mods    int    `json:"mods"`
	Size    int64  `json:"size"` // unpacked
	Name    string `json:"name"` // a suggestion, from the file name
}

type pack struct {
	info   PackInfo
	file   string
	prefix string // a folder the whole pack sits in, left out when unpacking
	at     time.Time
}

type Packs struct {
	dir   string
	mu    sync.Mutex
	items map[string]*pack
}

func newPacks(cfg Config) *Packs {
	dir := filepath.Join(cfg.DataDir, "system", "packs")
	os.RemoveAll(dir) // uploads from before a restart were never used
	return &Packs{dir: dir, items: map[string]*pack{}}
}

// add saves an upload and reads it. A pack that can't be used is not kept.
func (p *Packs) add(r io.Reader, fileName string) (PackInfo, error) {
	if err := os.MkdirAll(p.dir, 0o700); err != nil {
		return PackInfo{}, err
	}
	b := make([]byte, 6)
	rand.Read(b)
	id := packIDPrefixed + hex.EncodeToString(b)
	file := filepath.Join(p.dir, id+".zip")
	f, err := os.OpenFile(file, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return PackInfo{}, err
	}
	n, err := io.Copy(f, &spaceGuard{r: io.LimitReader(r, maxPackSize+1), dir: p.dir})
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil && n > maxPackSize {
		err = errors.New("That file is bigger than 4 GB, which no server pack should be.")
	}
	if err != nil {
		os.Remove(file)
		return PackInfo{}, errors.New("The upload did not finish: " + err.Error())
	}
	pk, err := inspectPack(file)
	if err != nil {
		os.Remove(file)
		return PackInfo{}, err
	}
	pk.info.ID, pk.file, pk.at = id, file, time.Now()
	pk.info.Name = packName(fileName)
	p.mu.Lock()
	defer p.mu.Unlock()
	p.expire()
	p.items[id] = pk
	return pk.info, nil
}

// take hands a pack over to a server being created. Whoever takes it removes
// the file when done.
func (p *Packs) take(id string) (*pack, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.expire()
	pk := p.items[id]
	if pk == nil {
		return nil, errors.New("That upload is gone. Upload the server pack again.")
	}
	delete(p.items, id)
	return pk, nil
}

// give puts a pack back, when creating the server failed before it was used.
func (p *Packs) give(pk *pack) {
	p.mu.Lock()
	defer p.mu.Unlock()
	pk.at = time.Now()
	p.items[pk.info.ID] = pk
}

func (p *Packs) expire() {
	for id, pk := range p.items {
		if time.Since(pk.at) > packKeep {
			os.Remove(pk.file)
			delete(p.items, id)
		}
	}
}

var packNameJunk = regexp.MustCompile(`(?i)[-_ ]*(server[-_ ]?(files|pack)|serverfiles)[-_ ]*|\.zip$`)

func packName(file string) string {
	n := strings.TrimSpace(packNameJunk.ReplaceAllString(path.Base(strings.ReplaceAll(file, `\`, "/")), " "))
	n = strings.Join(strings.Fields(n), " ")
	if n == "" || !utf8.ValidString(n) {
		return ""
	}
	return clipText(n, 40)
}

// ---- Reading a pack --------------------------------------------------------

var (
	neoforgeSetting = regexp.MustCompile(`(?im)^[ \t]*(?:set[ \t]+|export[ \t]+)?"?NEOFORGE_VERSION"?[ \t]*=[ \t]*"?([0-9][0-9A-Za-z.\-]*)`)
	forgeSetting    = regexp.MustCompile(`(?im)^[ \t]*(?:set[ \t]+|export[ \t]+)?"?FORGE_VERSION"?[ \t]*=`)
	loaderSetting   = regexp.MustCompile(`(?im)^[ \t]*MODLOADER[ \t]*=[ \t]*"?([A-Za-z]+)`)
	loaderVersion   = regexp.MustCompile(`(?im)^[ \t]*MODLOADER_VERSION[ \t]*=[ \t]*"?([0-9][0-9A-Za-z.\-]*)`)
	minecraftSet    = regexp.MustCompile(`(?im)^[ \t]*MINECRAFT_VERSION[ \t]*=[ \t]*"?([0-9][0-9.]*)`)
	neoforgeJar     = regexp.MustCompile(`(?:^|/)neoforge-([0-9][0-9A-Za-z.\-]*?)-installer\.jar$`)
	neoforgeLibrary = regexp.MustCompile(`^libraries/net/neoforged/neoforge/([0-9][0-9A-Za-z.\-]*)/`)
	packText        = regexp.MustCompile(`(?i)\.(sh|bat|cmd|txt|cfg|conf|properties|env|ps1)$`)
	packScript      = regexp.MustCompile(`(?i)\.(sh|bat|cmd|command|ps1|exe)$`)
	windowsDrive    = regexp.MustCompile(`^[A-Za-z]:`)
	forgeJar        = regexp.MustCompile(`(?:^|/)forge-([0-9]+(?:\.[0-9]+){1,3})-([0-9][0-9.]*?)-installer\.jar$`)
	forgeLibrary    = regexp.MustCompile(`^libraries/net/minecraftforge/forge/([0-9]+(?:\.[0-9]+){1,3})-([0-9][0-9.]*)/`)
	forgeVersion    = regexp.MustCompile(`(?im)^[ \t]*(?:set[ \t]+|export[ \t]+)?"?FORGE_VERSION"?[ \t]*=[ \t]*"?([0-9][0-9.]*)`)
)

// packPath turns a name inside the zip into a safe relative path, or "".
func packPath(name string) string {
	name = strings.ReplaceAll(name, `\`, "/") // zips made on Windows
	if !utf8.ValidString(name) || strings.ContainsFunc(name, func(r rune) bool { return r < 32 || r == 127 }) {
		return ""
	}
	if strings.HasPrefix(name, "/") || windowsDrive.MatchString(name) {
		return ""
	}
	for _, part := range strings.Split(name, "/") {
		if part == ".." {
			return ""
		}
	}
	p := path.Clean(name)
	if p == "." || p == "" {
		return ""
	}
	return p
}

func inspectPack(file string) (*pack, error) {
	z, err := zip.OpenReader(file)
	if err != nil {
		return nil, errors.New("That isn't a zip file. Upload the server pack as it was downloaded, still zipped.")
	}
	defer z.Close()
	if len(z.File) > maxPackFiles {
		return nil, errors.New("That zip has too many files to be a server pack.")
	}

	// Some packs put everything in one folder; look inside it.
	prefix, first := "", true
	for _, e := range z.File {
		p := packPath(e.Name)
		if p == "" || strings.HasPrefix(p, "__MACOSX") {
			continue
		}
		top, _, nested := strings.Cut(p, "/")
		if !nested && !e.FileInfo().IsDir() {
			prefix, first = "", false
			break
		}
		if first {
			prefix, first = top, false
		} else if top != prefix {
			prefix = ""
			break
		}
	}
	// A pack that is nothing but its mods folder has no wrapper to take off.
	if map[string]bool{"mods": true, "config": true, "defaultconfigs": true, "kubejs": true, "world": true, "libraries": true}[strings.ToLower(prefix)] {
		prefix = ""
	}
	if prefix != "" {
		prefix += "/"
	}

	pk := &pack{prefix: prefix}
	var text []string
	var opened uint64
	jars := map[string]bool{}
	forgeFound := map[string]bool{} // "1.20.1-47.4.32", from installers and libraries
	client := false
	for _, e := range z.File {
		p := packPath(e.Name)
		if p == "" || !strings.HasPrefix(p+"/", prefix) {
			continue
		}
		rel := strings.TrimPrefix(p, prefix)
		if rel == "" || e.FileInfo().IsDir() {
			continue
		}
		opened += e.UncompressedSize64
		if m := neoforgeJar.FindStringSubmatch(rel); m != nil {
			jars[m[1]] = true
		}
		if m := neoforgeLibrary.FindStringSubmatch(rel); m != nil {
			jars[m[1]] = true
		}
		if m := forgeJar.FindStringSubmatch(rel); m != nil {
			forgeFound[m[1]+"-"+m[2]] = true
		}
		if m := forgeLibrary.FindStringSubmatch(rel); m != nil {
			forgeFound[m[1]+"-"+m[2]] = true
		}
		dir, name := path.Split(rel)
		if dir == "mods/" && strings.HasSuffix(strings.ToLower(name), ".jar") {
			pk.info.Mods++
		}
		switch {
		case rel == "manifest.json" || rel == "modrinth.index.json":
			client = true
		case dir == "" && e.UncompressedSize64 <= packTextLimit && packText.MatchString(name):
			if r, err := e.Open(); err == nil {
				b, _ := io.ReadAll(io.LimitReader(r, packTextLimit))
				r.Close()
				text = append(text, string(b))
			}
		}
	}
	if opened > maxPackOpened {
		return nil, errors.New("That zip unpacks to more than 16 GB, which no server pack should.")
	}
	pk.info.Size = int64(opened)

	all := strings.Join(text, "\n")
	build := ""
	if m := neoforgeSetting.FindStringSubmatch(all); m != nil {
		build = m[1]
	} else if m := loaderSetting.FindStringSubmatch(all); m != nil {
		switch strings.ToLower(m[1]) {
		case "neoforge":
			if v := loaderVersion.FindStringSubmatch(all); v != nil {
				build = v[1]
			}
		case "fabric", "quilt":
			kind := strings.ToLower(m[1])
			mc := minecraftSet.FindStringSubmatch(all)
			if mc == nil || !releaseVersion.MatchString(mc[1]) {
				return nil, fmt.Errorf("This is a %s pack, but it doesn't say which Minecraft version it's for.", kindNames[kind])
			}
			pk.info.Kind, pk.info.Version = kind, mc[1]
			if v := loaderVersion.FindStringSubmatch(all); kind == "quilt" && v != nil && quiltLoader.MatchString(v[1]) {
				pk.info.Loader = v[1]
			}
			return pk, nil
		case "forge":
			mc := minecraftSet.FindStringSubmatch(all)
			v := loaderVersion.FindStringSubmatch(all)
			if mc != nil && v != nil {
				return forgePack(pk, mc[1], v[1])
			}
		}
	}
	if forgeSetting.MatchString(all) || len(forgeFound) > 0 {
		mc, v := minecraftSet.FindStringSubmatch(all), forgeVersion.FindStringSubmatch(all)
		if mc != nil && v != nil {
			return forgePack(pk, mc[1], v[1])
		}
		if len(forgeFound) == 1 {
			for full := range forgeFound {
				mcv, b, _ := strings.Cut(full, "-")
				return forgePack(pk, mcv, b)
			}
		}
		return nil, errors.New("This is a Forge pack, but it doesn't say which Minecraft and Forge versions it needs. Make sure it's the pack's server files.")
	}
	if build == "" && len(jars) == 1 {
		for b := range jars {
			build = b
		}
	}
	if build == "" {
		if client {
			return nil, errors.New("This looks like the pack for players, not the one for servers. On the modpack's page, open its files and download the server files or server pack instead.")
		}
		return nil, errors.New("Couldn't tell which NeoForge version this pack needs. Make sure it's the pack's server files.")
	}
	mc := neoforgeMC(build)
	if mc == "" {
		return nil, fmt.Errorf("The pack asks for NeoForge %q, which isn't a version BasaltOS recognizes.", clipText(build, 30))
	}
	pk.info.Kind, pk.info.Version, pk.info.Loader = "neoforge", mc, build
	return pk, nil
}

func forgePack(pk *pack, mc, build string) (*pack, error) {
	if !releaseVersion.MatchString(mc) || !forgeBuild.MatchString(build) {
		return nil, fmt.Errorf("The pack asks for Forge %q for Minecraft %q, which BasaltOS doesn't recognize.", clipText(build, 30), clipText(mc, 20))
	}
	if compareDotted(mc, "1.12") < 0 {
		return nil, fmt.Errorf("This pack is for Minecraft %s. BasaltOS runs Forge packs for Minecraft 1.12 and newer.", mc)
	}
	pk.info.Kind, pk.info.Version, pk.info.Loader = "forge", mc, build
	return pk, nil
}

// ---- Unpacking ---------------------------------------------------------------

// skipInPack lists what BasaltOS provides itself, or what would never run here.
func skipInPack(rel string) bool {
	top, _, nested := strings.Cut(rel, "/")
	lower := strings.ToLower(rel)
	switch {
	case top == "__MACOSX" || path.Base(rel) == ".DS_Store":
		return true
	case top == "libraries" && nested: // NeoForge's installer fills this
		return true
	case nested:
		return false
	case lower == "eula.txt" || lower == "server.jar" || lower == "user_jvm_args.txt" || lower == "quilt-server-launch.jar":
		return true
	case strings.HasSuffix(lower, ".jar") && (strings.HasPrefix(lower, "forge-") || strings.HasPrefix(lower, "minecraft_server")):
		return true // the installer makes these
	case packScript.MatchString(lower):
		return true
	case strings.HasSuffix(lower, ".jar") && strings.Contains(lower, "installer"):
		return true
	}
	return false
}

// unpack writes the pack into a new server's folder before the game account
// owns it. The folder is reached through os.Root all the same, so a name in
// the zip can never point outside it, and links in the zip are left out.
func (pk *pack) unpack(dir string) error { return pk.unpackWith(dir, nil) }

// entries calls fn with each file and folder of the pack that BasaltOS would
// unpack, by its path inside the pack.
func (pk *pack) entries(fn func(rel string, e *zip.File)) error {
	z, err := zip.OpenReader(pk.file)
	if err != nil {
		return err
	}
	defer z.Close()
	for _, e := range z.File {
		p := packPath(e.Name)
		if p == "" || !strings.HasPrefix(p+"/", pk.prefix) {
			continue
		}
		if rel := strings.TrimPrefix(p, pk.prefix); rel != "" && !skipInPack(rel) {
			fn(rel, e)
		}
	}
	return nil
}

// unpackWith is unpack, with place deciding where each file goes: its path,
// another one, or "" to leave it out.
func (pk *pack) unpackWith(dir string, place func(rel string) string) error {
	z, err := zip.OpenReader(pk.file)
	if err != nil {
		return err
	}
	defer z.Close()
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()

	if freeSpace(dir) < pk.info.Size {
		return errors.New("There isn't enough free space for this pack.")
	}
	made := map[string]bool{}
	mkdirs := func(p string) error {
		cur := ""
		for _, part := range strings.Split(p, "/") {
			cur = path.Join(cur, part)
			if made[cur] {
				continue
			}
			if err := root.Mkdir(cur, 0o755); err != nil && !errors.Is(err, os.ErrExist) {
				return err
			}
			made[cur] = true
		}
		return nil
	}
	for _, e := range z.File {
		p := packPath(e.Name)
		if p == "" || !strings.HasPrefix(p+"/", pk.prefix) {
			continue
		}
		rel := strings.TrimPrefix(p, pk.prefix)
		if rel == "" || skipInPack(rel) {
			continue
		}
		if place != nil {
			if rel = place(rel); rel == "" {
				continue
			}
		}
		mode := e.Mode()
		if mode.IsDir() {
			if err := mkdirs(rel); err != nil {
				return err
			}
			continue
		}
		if !mode.IsRegular() {
			continue // links and devices have no place in a server pack
		}
		if d := path.Dir(rel); d != "." {
			if err := mkdirs(d); err != nil {
				return err
			}
		}
		if err := writePackFile(root, rel, e); err != nil {
			return fmt.Errorf("%s could not be unpacked: %w", clipText(rel, 80), err)
		}
	}
	return nil
}

func writePackFile(root *os.Root, rel string, e *zip.File) error {
	r, err := e.Open()
	if err != nil {
		return err
	}
	defer r.Close()
	// Two entries with the same name: the later one wins, as with unzip.
	root.Remove(rel)
	w, err := root.OpenFile(rel, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	_, err = io.Copy(w, io.LimitReader(r, int64(e.UncompressedSize64)+1))
	if cerr := w.Close(); err == nil {
		err = cerr
	}
	return err
}

func (pk *pack) remove() { os.Remove(pk.file) }

func (a *App) packRoutes(mux *http.ServeMux) {
	// A modpack's server files, read before the server is created.
	mux.HandleFunc("POST /api/packs", a.protect(func(w http.ResponseWriter, r *http.Request) {
		info, err := a.mgr.packs.add(http.MaxBytesReader(w, r.Body, maxPackSize+1), r.URL.Query().Get("name"))
		if err != nil {
			replyErr(w, 400, err)
			return
		}
		reply(w, 200, info)
	}))
}
