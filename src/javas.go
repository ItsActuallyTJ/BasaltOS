package main

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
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
// if none here fits. say reports progress in the server's console.
func (m *Manager) javaFor(ctx context.Context, need int, say func(string)) (string, int, error) {
	if bin, major := chooseJava(need, m.javaList()); bin != "" {
		return bin, major, nil
	}
	v := downloadable(need)
	if v == 0 {
		return "", 0, fmt.Errorf("This server needs Java %d, which BasaltOS can't provide.", need)
	}
	m.javaGet.Lock() // one download per version at a time
	defer m.javaGet.Unlock()
	if bin, major := chooseJava(need, m.javaList()); bin != "" {
		return bin, major, nil // another server fetched it meanwhile
	}
	say("[BasaltOS] This version of Minecraft needs Java " + strconv.Itoa(v) + ". Downloading Eclipse Temurin " + strconv.Itoa(v) + " once, for every server that needs it.")
	bin, err := m.installJava(ctx, v, say)
	if err != nil {
		return "", 0, fmt.Errorf("Java %d couldn't be downloaded: %v", v, err)
	}
	m.javaMu.Lock()
	m.javas[v] = bin
	m.javaMu.Unlock()
	say("[BasaltOS] Java " + strconv.Itoa(v) + " is ready.")
	return bin, v, nil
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

// installJava downloads Temurin's runtime for major and unpacks it beside
// its final folder, which it replaces only once complete.
func (m *Manager) installJava(ctx context.Context, major int, say func(string)) (string, error) {
	var assets []adoptiumAsset
	q := url.Values{"architecture": {adoptiumArch()}, "image_type": {"jre"}, "os": {"linux"}, "vendor": {"eclipse"}}
	if err := getJSON(ctx, adoptiumAPI+"/assets/latest/"+strconv.Itoa(major)+"/hotspot?"+q.Encode(), &assets); err != nil {
		return "", err
	}
	if len(assets) == 0 {
		return "", errors.New("Adoptium lists no runtime for this machine")
	}
	p := assets[0].Binary.Package
	if !strings.HasPrefix(p.Link, "https://") || len(p.Checksum) != 64 || !strings.HasSuffix(p.Name, ".tar.gz") {
		return "", errors.New("Adoptium's answer is missing the download or its checksum")
	}
	if p.Size > 0 && freeSpace(m.cfg.DataDir) < 4*p.Size {
		return "", errors.New("there isn't enough free space for it")
	}
	root := javaDir(m.cfg)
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
	final := filepath.Join(root, strconv.Itoa(major))
	old := final + ".old"
	os.RemoveAll(old)
	if _, err := os.Stat(final); err == nil {
		if err := os.Rename(final, old); err != nil {
			return "", err
		}
	}
	if err := os.Rename(home, final); err != nil {
		os.Rename(old, final)
		return "", err
	}
	os.RemoveAll(old)
	return filepath.Join(final, "bin", "java"), nil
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
