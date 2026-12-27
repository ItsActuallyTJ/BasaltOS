package main

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// Older Minecraft needs older Java than the image ships: 8 for 1.16 and
// earlier, 17 for 1.17. Debian 13 has neither, and the image builds without
// a network, so BasaltOS downloads Eclipse Temurin the first time a server
// needs it, checked against the SHA-256 Adoptium publishes. It lives in
// /data/java, where updates leave it, and the game's sandbox sees only the
// one Java it runs, read-only.

// onDemandJavas are the versions BasaltOS will download.
var onDemandJavas = []int{8, 11, 17}

const adoptiumAPI = "https://api.adoptium.net/v3"

func javaDir(cfg Config) string { return filepath.Join(cfg.DataDir, "java") }

// javaRange is the Java a server needing at least need may run on. Before
// 17, a newer Java breaks old servers and mods, which reach into parts of
// Java that were taken out, so 8 means exactly 8 and 16 means at most 17.
func javaRange(need int) (lo, hi int) {
	switch {
	case need <= 8:
		return 8, 8
	case need < 17:
		return need, 17
	}
	return need, 0
}

// chooseJava picks the oldest Java in have that fits need.
func chooseJava(need int, have map[int]string) (bin string, major int) {
	lo, hi := javaRange(need)
	for v, b := range have {
		if v >= lo && (hi == 0 || v <= hi) && (major == 0 || v < major) {
			bin, major = b, v
		}
	}
	return bin, major
}

// downloadable is the Java BasaltOS would fetch for need, or 0.
func downloadable(need int) int {
	lo, hi := javaRange(need)
	for _, v := range onDemandJavas {
		if v >= lo && (hi == 0 || v <= hi) {
			return v
		}
	}
	return 0
}

func (m *Manager) javaList() map[int]string {
	m.javaMu.Lock()
	defer m.javaMu.Unlock()
	out := make(map[int]string, len(m.javas))
	for k, v := range m.javas {
		out[k] = v
	}
	return out
}

// canRunJava says whether a server needing need can run, now or once its
// Java is downloaded.
func (m *Manager) canRunJava(need int) bool {
	bin, _ := chooseJava(need, m.javaList())
	return bin != "" || downloadable(need) != 0
}

// javaError is what to say when a server can't get the Java it needs.
func javaError(version string, need int) error {
	return fmt.Errorf("Minecraft %s needs Java %d, which BasaltOS can't provide.", version, need)
}

// javaFor returns the Java for a server needing need, downloading it first
// if none here fits. say reports progress in the server's console. The
// choice and the count that keeps its folder happen under one lock, so an
// update can't remove it in between; the caller calls doneJava once its
// process has ended.
func (m *Manager) javaFor(ctx context.Context, need int, say func(string)) (string, int, error) {
	if bin, major := m.pickJava(need); bin != "" {
		return bin, major, nil
	}
	v := downloadable(need)
	if v == 0 {
		return "", 0, fmt.Errorf("This server needs Java %d, which BasaltOS can't provide.", need)
	}
	m.javaGet.Lock() // one download per version at a time
	defer m.javaGet.Unlock()
	if bin, major := m.pickJava(need); bin != "" {
		return bin, major, nil // another server fetched it meanwhile
	}
	say("[BasaltOS] This version of Minecraft needs Java " + strconv.Itoa(v) + ". Downloading Eclipse Temurin " + strconv.Itoa(v) + " once, for every server that needs it.")
	asset, err := latestJava(ctx, v)
	if err != nil {
		return "", 0, fmt.Errorf("Java %d couldn't be downloaded: %v", v, err)
	}
	bin, err := m.installJava(ctx, v, asset, say)
	if err != nil {
		return "", 0, fmt.Errorf("Java %d couldn't be downloaded: %v", v, err)
	}
	m.javaMu.Lock()
	m.javas[v] = bin
	m.countJava(bin)
	m.javaMu.Unlock()
	say("[BasaltOS] Java " + strconv.Itoa(v) + " is ready.")
	return bin, v, nil
}

// pickJava chooses from what's here and counts it as in use.
func (m *Manager) pickJava(need int) (string, int) {
	m.javaMu.Lock()
	defer m.javaMu.Unlock()
	bin, major := chooseJava(need, m.javas)
	if bin != "" {
		m.countJava(bin)
	}
	return bin, major
}

// countJava notes one more process from bin's folder. Hold javaMu.
func (m *Manager) countJava(bin string) {
	if m.javaUse == nil {
		m.javaUse = map[string]int{}
	}
	m.javaUse[javaHome(bin)]++
}

// doneJava notes that a process from bin's folder ended, and lets an old
// version go if that was the last one using it.
func (m *Manager) doneJava(bin string) {
	m.javaMu.Lock()
	drop(m.javaUse, javaHome(bin))
	m.javaMu.Unlock()
	m.tidyJavas()
}

func javaHome(bin string) string { return filepath.Dir(filepath.Dir(bin)) }

// ---- Keeping downloaded Java up to date (#140) ----------------------------
//
// Java 8, 11 and 17 get security fixes like any Java, but come from Adoptium,
// not with BasaltOS. So once a day the box asks whether there's a newer
// build of each it downloaded, and fetches it with the same checks as the
// first time. Each build has its own folder, named for its release, and a
// small file names the one to use. A server uses the new one when it next
// starts; the old folder goes once nothing runs from it.

const javaCheckEvery = 24 * time.Hour

// javaUpkeep tidies up at boot, then checks for newer builds daily.
func (m *Manager) javaUpkeep(ctx context.Context) {
	m.tidyJavas()
	wait := time.Hour // not while everything is starting
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		wait = javaCheckEvery
		m.refreshJavas(ctx)
	}
}

// refreshJavas looks for a newer build of each downloaded Java. A failure
// leaves the one there in use, and is tried again next time.
func (m *Manager) refreshJavas(ctx context.Context) {
	root := javaDir(m.cfg) + string(filepath.Separator)
	for major, bin := range m.javaList() {
		if !strings.HasPrefix(bin, root) {
			continue // the image's own, updated with BasaltOS
		}
		asset, err := latestJava(ctx, major)
		if err != nil {
			log.Printf("java %d: checking for a newer build: %v", major, err)
			continue
		}
		if filepath.Base(javaHome(bin)) == javaFolder(major, asset) {
			continue // up to date
		}
		m.javaGet.Lock()
		newBin, err := m.installJava(ctx, major, asset, func(string) {})
		if err == nil {
			m.javaMu.Lock()
			m.javas[major] = newBin
			m.javaMu.Unlock()
			log.Printf("java %d: updated to %s", major, asset.ReleaseName)
		} else {
			log.Printf("java %d: downloading %s: %v", major, asset.ReleaseName, err)
		}
		m.javaGet.Unlock()
	}
	m.tidyJavas()
}

// tidyJavas removes downloaded Java folders that aren't the current one of
// their version and that nothing runs from.
func (m *Manager) tidyJavas() {
	root := javaDir(m.cfg)
	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	m.javaMu.Lock()
	defer m.javaMu.Unlock()
	keep := map[string]bool{}
	for _, bin := range m.javas {
		keep[javaHome(bin)] = true
	}
	for home := range m.javaUse {
		keep[home] = true
	}
	for _, e := range entries {
		home := filepath.Join(root, e.Name())
		if !e.IsDir() || !javaFolderName.MatchString(e.Name()) || keep[home] {
			continue
		}
		if err := os.RemoveAll(home); err != nil {
			log.Printf("java: removing %s: %v", e.Name(), err)
		}
	}
}

// javaFolderName matches what installJava makes: "8" (from 0.7.0) or
// "8-jdk8u412-b08". Pieces of a download start with a dot and are left.
var javaFolderName = regexp.MustCompile(`^[0-9]+(-[A-Za-z0-9._+-]+)?$`)

// javaFolder is the folder for one build: its version and release name.
func javaFolder(major int, a *adoptiumAsset) string {
	name := strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("._+-", r) {
			return r
		}
		return -1
	}, a.ReleaseName)
	if name == "" {
		name = a.Binary.Package.Checksum[:12]
	}
	return strconv.Itoa(major) + "-" + name
}

// currentFile names the folder in use for one version.
func currentFile(cfg Config, major int) string {
	return filepath.Join(javaDir(cfg), "current-"+strconv.Itoa(major))
}

// adoptiumAsset is the part of Adoptium's answer BasaltOS uses.
type adoptiumAsset struct {
	Binary struct {
		Package struct {
			Link     string `json:"link"`
			Checksum string `json:"checksum"`
			Size     int64  `json:"size"`
			Name     string `json:"name"`
		} `json:"package"`
	} `json:"binary"`
	ReleaseName string `json:"release_name"`
}

func adoptiumArch() string {
	if runtime.GOARCH == "arm64" {
		return "aarch64"
	}
	return "x64"
}

// latestJava asks Adoptium for its newest runtime of one version.
func latestJava(ctx context.Context, major int) (*adoptiumAsset, error) {
	var assets []adoptiumAsset
	q := url.Values{"architecture": {adoptiumArch()}, "image_type": {"jre"}, "os": {"linux"}, "vendor": {"eclipse"}}
	if err := getJSON(ctx, adoptiumAPI+"/assets/latest/"+strconv.Itoa(major)+"/hotspot?"+q.Encode(), &assets); err != nil {
		return nil, err
	}
	if len(assets) == 0 {
		return nil, errors.New("Adoptium lists no runtime for this machine")
	}
	a := &assets[0]
	p := a.Binary.Package
	if !strings.HasPrefix(p.Link, "https://") || len(p.Checksum) != 64 || !strings.HasSuffix(p.Name, ".tar.gz") {
		return nil, errors.New("Adoptium's answer is missing the download or its checksum")
	}
	return a, nil
}

// installJava downloads one Temurin build and unpacks it beside its own
// folder, then makes it the current one of its version. A build already
// here is used as it is.
func (m *Manager) installJava(ctx context.Context, major int, a *adoptiumAsset, say func(string)) (string, error) {
	p := a.Binary.Package
	root := javaDir(m.cfg)
	final := filepath.Join(root, javaFolder(major, a))
	bin := filepath.Join(final, "bin", "java")
	if javaMajor(final) == major {
		return bin, setCurrentJava(m.cfg, major, final)
	}
	if p.Size > 0 && freeSpace(m.cfg.DataDir) < 4*p.Size {
		return "", errors.New("there isn't enough free space for it")
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return "", err
	}
	archive := filepath.Join(root, ".download-"+strconv.Itoa(major)+".tar.gz")
	os.Remove(archive)
	defer os.Remove(archive)
	last := -1
	err := m.fetch(ctx, &Artifact{URL: p.Link, SHA256: p.Checksum}, archive, func(done, total int64) {
		if total > 0 && int(done*10/total) != last {
			last = int(done * 10 / total)
			say(fmt.Sprintf("[BasaltOS] Downloading Java %d: %d%%", major, last*10))
		}
	})
	if err != nil {
		return "", err
	}
	tmp := filepath.Join(root, ".unpack-"+strconv.Itoa(major))
	os.RemoveAll(tmp)
	defer os.RemoveAll(tmp)
	if err := unpackJava(archive, tmp, 4*max(p.Size, 64<<20)); err != nil {
		return "", err
	}
	// The archive holds one folder, such as jdk8u412-b08-jre.
	entries, err := os.ReadDir(tmp)
	if err != nil || len(entries) != 1 || !entries[0].IsDir() {
		return "", errors.New("the download doesn't hold one Java folder")
	}
	home := filepath.Join(tmp, entries[0].Name())
	if got := javaMajor(home); got != major {
		return "", fmt.Errorf("the download is Java %d, not %d", got, major)
	}
	os.RemoveAll(final) // a half-made copy, since javaMajor didn't find it whole
	if err := os.Rename(home, final); err != nil {
		return "", err
	}
	return bin, setCurrentJava(m.cfg, major, final)
}

// setCurrentJava names home as the one to use for major, whole or not at all.
func setCurrentJava(cfg Config, major int, home string) error {
	return writeFileAtomic(currentFile(cfg, major), []byte(filepath.Base(home)+"\n"), 0o644)
}

// javaMajor reads the major version from a Java folder's release file.
func javaMajor(home string) int {
	b, err := os.ReadFile(filepath.Join(home, "release"))
	if err != nil {
		return 0
	}
	m := javaRelease.FindSubmatch(b)
	if m == nil {
		return 0
	}
	v, _ := strconv.Atoi(string(m[1]))
	if v == 1 { // Java 8 says "1.8.0_412"
		if m2 := javaRelease8.FindSubmatch(b); m2 != nil {
			v, _ = strconv.Atoi(string(m2[1]))
		}
	}
	return v
}

// unpackJava unpacks a checked Temurin archive into dir. The checksum makes
// it trusted, but it is unpacked as warily as any other archive: through
// os.Root, so no name can leave dir, and to no more than limit. Links are
// not made at all. One that points at a file inside becomes a copy of it
// (Java 8 needs libjsig.so that way); the rest, such as folders of manual
// pages, are left out.
func unpackJava(archive, dir string, limit int64) error {
	f, err := os.Open(archive)
	if err != nil {
		return err
	}
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	if err := os.Mkdir(dir, 0o755); err != nil {
		return err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	var total int64
	write := func(name string, mode os.FileMode, r io.Reader, size int64) error {
		total += size
		if total > limit {
			return errors.New("the download unpacks to more than it should")
		}
		if err := rootMkdirAll(root, path.Dir(name)); err != nil {
			return err
		}
		out, err := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
		if err != nil {
			return err
		}
		_, err = io.Copy(out, io.LimitReader(r, size))
		if cerr := out.Close(); err == nil {
			err = cerr
		}
		return err
	}
	links := map[string]string{} // name: the file inside it points at
	tr := tar.NewReader(zr)
	for {
		hd, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		name, ok := insideName(hd.Name)
		if !ok {
			continue
		}
		switch hd.Typeflag {
		case tar.TypeDir:
			if err := rootMkdirAll(root, name); err != nil {
				return err
			}
		case tar.TypeReg:
			mode := os.FileMode(0o644)
			if hd.Mode&0o111 != 0 {
				mode = 0o755
			}
			if err := write(name, mode, tr, hd.Size); err != nil {
				return err
			}
		case tar.TypeSymlink:
			if !path.IsAbs(hd.Linkname) {
				if to, ok := insideName(path.Join(path.Dir(name), hd.Linkname)); ok {
					links[name] = to
				}
			}
		}
	}
	// A link to a link is copied once the first one is, so go round until
	// nothing more can be done.
	for progress := true; progress && len(links) > 0; {
		progress = false
		for name, to := range links {
			src, err := root.Open(to)
			if err != nil {
				continue
			}
			info, err := src.Stat()
			if err == nil && info.Mode().IsRegular() {
				err = write(name, info.Mode().Perm()&0o755, src, info.Size())
				delete(links, name)
				progress = true
			}
			src.Close()
			if err != nil && !errors.Is(err, os.ErrExist) {
				return err
			}
		}
	}
	return nil
}

// insideName cleans a name from an archive, refusing one that is absolute or
// climbs out.
func insideName(n string) (string, bool) {
	n = path.Clean(strings.TrimPrefix(n, "./"))
	if n == "." || n == ".." || path.IsAbs(n) || strings.HasPrefix(n, "../") {
		return "", false
	}
	return n, true
}

func rootMkdirAll(root *os.Root, name string) error {
	if name == "." || name == "" {
		return nil
	}
	if err := rootMkdirAll(root, path.Dir(name)); err != nil {
		return err
	}
	if err := root.Mkdir(name, 0o755); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	return nil
}
