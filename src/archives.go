package main

// Archives in a server's folder: unpacking a .zip or .tar.gz into a new
// folder, putting a world from one in place, and downloading a folder as a
// .zip. An archive is as hostile as the folder it sits in: names go through
// os.Root, links and devices inside it are skipped, and it may not unpack to
// more than the disk can spare.

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path"
	"strings"
	"syscall"
	"time"
)

var maxArchiveEntries = 200_000 // a var so tests can lower it

// archiveKind says how a file name is unpacked, or "" for not at all.
func archiveKind(name string) string {
	n := strings.ToLower(name)
	switch {
	case strings.HasSuffix(n, ".zip"):
		return "zip"
	case strings.HasSuffix(n, ".tar.gz"), strings.HasSuffix(n, ".tgz"):
		return "tgz"
	case strings.HasSuffix(n, ".tar"):
		return "tar"
	}
	return ""
}

func archiveStem(name string) string {
	n := strings.ToLower(name)
	for _, ext := range []string{".tar.gz", ".tgz", ".zip", ".tar"} {
		if strings.HasSuffix(n, ext) {
			return name[:len(name)-len(ext)]
		}
	}
	return name
}

// archEntry is one thing in an archive, with a name already made safe.
type archEntry struct {
	name string // relative, cleaned, using /
	dir  bool
	size int64 // what it says it unpacks to
}

// entryName cleans a name from an archive, or returns "" to skip it. Zips
// made on Windows use backslashes, and macOS adds its own clutter.
func entryName(raw string) string {
	n := strings.ReplaceAll(raw, "\\", "/")
	n = strings.TrimLeft(n, "/")
	for strings.HasPrefix(n, "./") {
		n = n[2:]
	}
	n = strings.TrimSuffix(n, "/")
	if n == "" || n == "." {
		return ""
	}
	clean, err := cleanPath(n)
	if err != nil || clean != n || clean == "." {
		return "" // it tried to climb out, or held something odd
	}
	for _, part := range strings.Split(clean, "/") {
		if part == "__MACOSX" || part == ".DS_Store" || strings.HasPrefix(part, tempPrefix) {
			return ""
		}
	}
	return clean
}

// walkArchive calls fn for each directory and regular file, in order. The
// reader given with a file yields at most its stated size.
func walkArchive(h *os.File, size int64, kind string, fn func(e archEntry, r io.Reader) error) error {
	count := 0
	tooMany := func() error {
		count++
		if count > maxArchiveEntries {
			return fmt.Errorf("This archive holds more than %d files, which is more than BasaltOS unpacks.", maxArchiveEntries)
		}
		return nil
	}
	if kind == "zip" {
		z, err := zip.NewReader(h, size)
		if err != nil {
			return errors.New("This isn't a zip file BasaltOS can read.")
		}
		for _, f := range z.File {
			if err := tooMany(); err != nil {
				return err
			}
			name := entryName(f.Name)
			mode := f.Mode()
			if name == "" || !(mode.IsDir() || mode.IsRegular()) {
				continue // links and devices are left out
			}
			e := archEntry{name: name, dir: mode.IsDir(), size: int64(f.UncompressedSize64)}
			if e.dir {
				if err := fn(e, nil); err != nil {
					return err
				}
				continue
			}
			r, err := f.Open()
			if err != nil {
				return fmt.Errorf("%s can't be read from the archive: %w", name, err)
			}
			err = fn(e, io.LimitReader(r, e.size))
			r.Close()
			if err != nil {
				return err
			}
		}
		return nil
	}
	var src io.Reader = h
	if kind == "tgz" {
		gz, err := gzip.NewReader(h)
		if err != nil {
			return errors.New("This isn't a .tar.gz file BasaltOS can read.")
		}
		defer gz.Close()
		src = gz
	}
	t := tar.NewReader(src)
	for {
		hd, err := t.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return errors.New("This archive is damaged or isn't one BasaltOS can read.")
		}
		if err := tooMany(); err != nil {
			return err
		}
		name := entryName(hd.Name)
		if name == "" || hd.Size < 0 {
			continue
		}
		switch hd.Typeflag {
		case tar.TypeDir:
			err = fn(archEntry{name: name, dir: true}, nil)
		case tar.TypeReg:
			err = fn(archEntry{name: name, size: hd.Size}, io.LimitReader(t, hd.Size))
		default:
			continue // links, devices and the rest
		}
		if err != nil {
			return err
		}
	}
}

// openArchive opens an archive in the folder for reading.
func (f *ServerFiles) openArchive(p string) (*os.File, int64, string, error) {
	kind := archiveKind(p)
	if kind == "" {
		return nil, 0, "", errors.New("BasaltOS can unpack .zip, .tar.gz and .tar files.")
	}
	h, info, err := f.openRegular(p)
	if err != nil {
		return nil, 0, "", err
	}
	return h, info.Size(), kind, nil
}

// freeSpace is what can be written in dir while leaving room for worlds. If
// the disk can't be asked, it says there's plenty, so nothing is refused.
func freeSpace(dir string) int64 {
	var s syscall.Statfs_t
	if syscall.Statfs(dir, &s) != nil {
		return 1 << 62
	}
	return int64(s.Bavail)*int64(s.Bsize) - keepDiskFree
}

// extract writes the entries that keep returns a place for under dest, a
// folder that must not exist yet. keep returns "" to skip an entry.
func (f *ServerFiles) extract(p, dest string, keep func(name string) string) error {
	h, size, kind, err := f.openArchive(p)
	if err != nil {
		return err
	}
	defer h.Close()
	// A zip says what it unpacks to up front, so a too-big one is refused
	// before anything is written. Every archive is also watched as it goes.
	if kind == "zip" {
		var total int64
		if err := walkArchive(h, size, kind, func(e archEntry, r io.Reader) error {
			if keep(e.name) != "" {
				total += e.size
			}
			return nil
		}); err != nil {
			return err
		}
		if free := freeSpace(f.cfg.DataDir); total > free {
			return fmt.Errorf("This unpacks to %s, but only %s is free.", sizeText(total), sizeText(max(free, 0)))
		}
	}
	// mkdir is happy with a folder that's there, and leaves its owner alone.
	// So it has to be the one to make this, or the game couldn't write in it.
	if _, err := f.root.Lstat(dest); err == nil {
		return explain(os.ErrExist)
	}
	if err := f.mkdir(dest); err != nil {
		return err
	}
	made := map[string]bool{dest: true}
	var mkdirs func(dir string) error
	mkdirs = func(dir string) error {
		if made[dir] {
			return nil
		}
		if err := mkdirs(path.Dir(dir)); err != nil {
			return err
		}
		if err := f.mkdir(dir); err != nil {
			return err
		}
		made[dir] = true
		return nil
	}
	return walkArchive(h, size, kind, func(e archEntry, r io.Reader) error {
		rel := keep(e.name)
		if rel == "" {
			return nil
		}
		to := path.Join(dest, rel)
		if e.dir {
			return mkdirs(to)
		}
		if err := mkdirs(path.Dir(to)); err != nil {
			return err
		}
		removeTree(f.root, to) // the same name twice: the later one wins, as with unzip
		w, err := f.root.OpenFile(to, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if err != nil {
			return explain(err)
		}
		_, err = io.Copy(w, &spaceGuard{r: r, dir: f.cfg.DataDir})
		if err == nil {
			err = f.own(w)
		}
		if cerr := w.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return fmt.Errorf("%s couldn't be unpacked: %w", rel, explain(err))
		}
		return nil
	})
}

// unpack puts an archive's files in a new folder next to it, named after it,
// so nothing already there is ever overwritten. It returns the folder.
func (f *ServerFiles) unpack(p string) (string, error) {
	dir, name := path.Split(p)
	stem := strings.TrimSpace(archiveStem(name))
	if stem == "" || stem == name {
		stem = "unpacked"
	}
	dest := ""
	for i := 1; i < 100; i++ {
		try := path.Join(dir, stem)
		if i > 1 {
			try = path.Join(dir, fmt.Sprintf("%s (%d)", stem, i))
		}
		if _, err := f.root.Lstat(try); err != nil {
			dest = try
			break
		}
	}
	if dest == "" {
		return "", errors.New("There are too many folders with this name already. Rename some first.")
	}
	tmp := path.Join(path.Clean(dir), tempPrefix+newID("unpack"))
	if err := f.extract(p, tmp, func(n string) string { return n }); err != nil {
		removeTree(f.root, tmp)
		return "", err
	}
	if err := f.move(tmp, dest); err != nil {
		removeTree(f.root, tmp)
		return "", explain(err)
	}
	return dest, nil
}

// ArchiveInfo is what the unpack dialog shows: how much is in an archive, and
// the one folder everything in it sits in, if there is one.
type ArchiveInfo struct {
	Files int    `json:"files"`
	Size  int64  `json:"size"`
	Top   string `json:"top"` // "" when the archive's top holds more than one thing
}

func (f *ServerFiles) archiveInfo(p string) (ArchiveInfo, error) {
	h, size, kind, err := f.openArchive(p)
	if err != nil {
		return ArchiveInfo{}, err
	}
	defer h.Close()
	var info ArchiveInfo
	tops := map[string]bool{}
	loose := false // a file right at the top
	err = walkArchive(h, size, kind, func(e archEntry, r io.Reader) error {
		top, _, nested := strings.Cut(e.name, "/")
		tops[top] = true
		if !e.dir {
			info.Files++
			info.Size += e.size
			loose = loose || !nested
		}
		return nil
	})
	if len(tops) == 1 && !loose {
		for t := range tops {
			info.Top = t
		}
	}
	return info, err
}

// ConflictError says which files unpacking would replace.
type ConflictError struct {
	Count int
	Names []string
}

func (e *ConflictError) Error() string {
	if e.Count == 1 {
		return e.Names[0] + " is already there."
	}
	return fmt.Sprintf("%d files are already there, such as %s.", e.Count, e.Names[0])
}

// unpackInto unpacks into a folder that exists, such as the one the archive
// is in. With strip, the archive's single top folder is left out, so a zip
// of a folder doesn't leave that folder nested inside. Files already there
// are only replaced with replace; without it the answer lists them. The
// files BasaltOS looks after are never touched. Everything is unpacked
// beside the target first, so a damaged archive changes nothing.
func (f *ServerFiles) unpackInto(p, to string, strip, replace bool) error {
	if i, err := f.root.Stat(to); err != nil || !i.IsDir() {
		return errors.New("Choose a folder that exists to unpack into.")
	}
	top := ""
	if strip {
		info, err := f.archiveInfo(p)
		if err != nil {
			return err
		}
		if info.Top == "" {
			return errors.New("This archive doesn't keep everything in one folder, so there's no top folder to leave out.")
		}
		top = info.Top
	}
	rel := func(name string) string {
		if strip {
			name = under(top, name)
		}
		if name == "" || managed(path.Join(to, name)) {
			return ""
		}
		return name
	}
	// What would be replaced, before anything is written.
	h, size, kind, err := f.openArchive(p)
	if err != nil {
		return err
	}
	conflict := &ConflictError{}
	seen := map[string]bool{}
	note := func(n string) {
		if !seen[n] {
			seen[n] = true
			conflict.Count++
			if len(conflict.Names) < 5 {
				conflict.Names = append(conflict.Names, n)
			}
		}
	}
	err = walkArchive(h, size, kind, func(e archEntry, r io.Reader) error {
		n := rel(e.name)
		if n == "" {
			return nil
		}
		// A file or link where one of its folders would go is in the way too.
		parts := strings.Split(n, "/")
		for k := 1; k < len(parts); k++ {
			d := strings.Join(parts[:k], "/")
			if i, err := f.root.Lstat(path.Join(to, d)); err == nil && !i.IsDir() {
				note(d)
				return nil
			}
		}
		if i, err := f.root.Lstat(path.Join(to, n)); err == nil && !(e.dir && i.IsDir()) {
			note(n)
		}
		return nil
	})
	h.Close()
	if err != nil {
		return err
	}
	if conflict.Count > 0 && !replace {
		return conflict
	}
	tmp := path.Join(to, tempPrefix+newID("unpack"))
	if err := f.extract(p, tmp, rel); err != nil {
		removeTree(f.root, tmp)
		return err
	}
	err = f.mergeInto(tmp, to)
	removeTree(f.root, tmp)
	return err
}

// mergeInto moves what's in src into dst, folder by folder. Something in the
// way, even a link, is replaced rather than followed.
func (f *ServerFiles) mergeInto(src, dst string) error {
	sub, err := f.root.OpenRoot(src)
	if err != nil {
		return explain(err)
	}
	infos, err := readDir(sub)
	sub.Close()
	if err != nil {
		return err
	}
	for _, i := range infos {
		from, to := path.Join(src, i.Name()), path.Join(dst, i.Name())
		if managed(to) || strings.HasPrefix(i.Name(), tempPrefix) {
			continue
		}
		t, err := f.root.Lstat(to)
		switch {
		case err != nil:
			err = f.move(from, to)
		case i.IsDir() && t.IsDir():
			err = f.mergeInto(from, to)
		default:
			if err = removeTree(f.root, to); err == nil {
				err = f.move(from, to)
			}
		}
		if err != nil {
			return fmt.Errorf("%s couldn't be put in place: %w", to, explain(err))
		}
	}
	return nil
}

// ---- A world from an archive ---------------------------------------------------

// worldIn finds the world in an archive: the folder with level.dat nearest the
// top, and, for a server's world, its _nether and _the_end next to it.
func (f *ServerFiles) worldIn(p string) (root string, extra map[string]string, err error) {
	h, size, kind, err := f.openArchive(p)
	if err != nil {
		return "", nil, err
	}
	defer h.Close()
	levels := map[string]bool{}
	best := ""
	found := false
	if err := walkArchive(h, size, kind, func(e archEntry, r io.Reader) error {
		if !e.dir && path.Base(e.name) == "level.dat" {
			d := path.Dir(e.name)
			levels[d] = true
			if !found || strings.Count(d, "/") < strings.Count(best, "/") || (strings.Count(d, "/") == strings.Count(best, "/") && len(d) < len(best)) {
				best, found = d, true
			}
		}
		return nil
	}); err != nil {
		return "", nil, err
	}
	if !found {
		return "", nil, errors.New("There's no world in this archive: a world has a level.dat file. Zip the world's folder itself, such as one from .minecraft/saves.")
	}
	extra = map[string]string{}
	if best != "." {
		for _, s := range []string{"_nether", "_the_end"} {
			if levels[best+s] {
				extra[s] = best + s
			}
		}
	}
	return best, extra, nil
}

// under returns the part of name inside dir, or "" if it isn't inside.
func under(dir, name string) string {
	if dir == "." {
		return name
	}
	if rest, ok := strings.CutPrefix(name, dir+"/"); ok {
		return rest
	}
	return ""
}

// importWorld replaces a stopped server's world with the one in an archive in
// its folder. The server is backed up first, and its old world (with its
// nether and end, which wouldn't match a new world) is only removed once the
// new one is in place. With removeAfter, the archive goes once it worked.
func (b *Backups) importWorld(id, archive string, removeAfter bool) error {
	s, l := b.store.server(id), b.mgr.get(id)
	if s == nil || l == nil {
		return errors.New("That server no longer exists.")
	}
	if !s.Installed {
		return errors.New("This server didn't finish installing.")
	}
	st := l.state()
	if st != Stopped && st != Crashed {
		return errors.New("Stop the server first. A world can't be swapped while it's being played.")
	}
	f, err := openFiles(b.cfg, id)
	if err != nil {
		return err
	}
	root, extra, err := f.worldIn(archive)
	level, _ := f.property("level-name")
	f.Close()
	if err != nil {
		return err
	}
	if level == "" {
		level = "world"
	}
	if c, err := cleanPath(level); err != nil || c != level || strings.Contains(level, "/") || strings.HasPrefix(level, tempPrefix) {
		return errors.New("This server's level-name in server.properties isn't a plain folder name. Fix it, then try again.")
	}
	if !b.work.TryLock() {
		return errors.New("A backup or restore is running. Try again when it's done.")
	}
	// Nothing may start the server while its world is out of place.
	if !b.mgr.hold(id) {
		b.work.Unlock()
		return errors.New("Stop the server first. A world can't be swapped while it's being played.")
	}
	b.setProblem(nil)
	go func() {
		defer b.work.Unlock()
		defer b.setJob(nil)
		err := b.putWorld(s, l, archive, root, level, extra)
		b.mgr.release(id, err)
		if err != nil {
			log.Printf("world import %s: %v", id, err)
			b.setProblem(fmt.Errorf("Putting in the new world didn't work: %s", err))
			l.addLine("[BasaltOS] Putting in the new world didn't work: " + err.Error())
			return
		}
		if removeAfter {
			if f, err := openFiles(b.cfg, id); err == nil {
				f.remove(archive)
				f.Close()
			}
		}
	}()
	return nil
}

func (b *Backups) putWorld(s *ServerConfig, l *Live, archive, root, level string, extra map[string]string) error {
	name := path.Base(archive)
	b.setJob(&BackupJob{Server: s.ID, Name: s.Name, Doing: "Backing up before the new world for"})
	l.addLine("[BasaltOS] Putting in the world from " + name + ": backing up first")
	if _, err := b.backupLocked(s.ID, "before-world-import"); err != nil {
		return fmt.Errorf("the server couldn't be backed up first, so nothing was changed (%s)", strings.TrimSuffix(err.Error(), "."))
	}
	b.setJob(&BackupJob{Server: s.ID, Name: s.Name, Doing: "Unpacking the new world for"})
	f, err := openFiles(b.cfg, s.ID)
	if err != nil {
		return err
	}
	defer f.Close()
	// Unpacked beside the old world first, so a failure leaves it as it was.
	parts := map[string]string{level: root}
	for suffix, dir := range extra {
		parts[level+suffix] = dir
	}
	tmp := map[string]string{}
	cleanup := func() {
		for _, t := range tmp {
			removeTree(f.root, t)
		}
	}
	for final, dir := range parts {
		t := tempPrefix + newID("world")
		tmp[final] = t
		err := f.extract(archive, t, func(n string) string {
			rest := under(dir, n)
			if rest == "" || rest == "session.lock" {
				return ""
			}
			// The world's own folder shouldn't swallow its siblings when it
			// is the archive's top.
			if dir == "." {
				for _, d := range extra {
					if under(d, n) != "" {
						return ""
					}
				}
			}
			return rest
		})
		if err != nil {
			cleanup()
			return err
		}
	}
	// Swap: the old world and its nether and end aside, the new in place.
	aside := map[string]string{}
	putBack := func() {
		for final, old := range aside {
			removeTree(f.root, final)
			f.move(old, final)
		}
	}
	for _, final := range []string{level, level + "_nether", level + "_the_end"} {
		if _, err := f.root.Lstat(final); err == nil {
			old := tempPrefix + newID("oldworld")
			if err := f.move(final, old); err != nil {
				putBack()
				cleanup()
				return explain(err)
			}
			aside[final] = old
		}
	}
	for final, t := range tmp {
		if err := f.move(t, final); err != nil {
			putBack()
			cleanup()
			return explain(err)
		}
		delete(tmp, final)
	}
	for _, old := range aside {
		removeTree(f.root, old)
	}
	l.addLine("[BasaltOS] The world from " + name + " is in place. Start the server to play it. The old one is in the backup from just now.")
	return nil
}

// ---- A folder as a .zip -----------------------------------------------------

// zipFolder writes a folder of the server as a zip, skipping links, pipes and
// BasaltOS's own half-written files. Files are opened without blocking, so a
// pipe planted by a plugin can't hang the download.
func (f *ServerFiles) zipFolder(w io.Writer, p string) error { return f.zipItems(w, p, nil) }

// zipItems zips the named entries of the folder p, or all of them.
func (f *ServerFiles) zipItems(w io.Writer, p string, names []string) error {
	r := f.root
	if p != "." {
		var err error
		if r, err = f.root.OpenRoot(p); err != nil {
			return explain(err)
		}
		defer r.Close()
	}
	only := map[string]bool{}
	for _, n := range names {
		only[n] = true
	}
	z := zip.NewWriter(w)
	var walk func(dir *os.Root, prefix string) error
	walk = func(dir *os.Root, prefix string) error {
		infos, err := readDir(dir)
		if err != nil {
			return err
		}
		for _, i := range infos {
			n := i.Name()
			if strings.HasPrefix(n, tempPrefix) || n == "session.lock" || prefix == "" && len(only) > 0 && !only[n] {
				continue
			}
			rel := path.Join(prefix, n)
			if i.IsDir() {
				sub, err := dir.OpenRoot(n)
				if err != nil {
					continue
				}
				err = walk(sub, rel)
				sub.Close()
				if err != nil {
					return err
				}
				continue
			}
			if !i.Mode().IsRegular() {
				continue
			}
			h, err := dir.OpenFile(n, os.O_RDONLY|syscall.O_NONBLOCK, 0)
			if err != nil {
				continue
			}
			st, err := h.Stat()
			if err != nil || !st.Mode().IsRegular() {
				h.Close()
				continue
			}
			method := zip.Deflate
			if k := strings.ToLower(path.Ext(n)); k == ".jar" || k == ".zip" || k == ".gz" || k == ".png" || k == ".mca" {
				method = zip.Store // already packed: squeezing again only costs time
			}
			hw, err := z.CreateHeader(&zip.FileHeader{Name: rel, Method: method, Modified: st.ModTime()})
			if err == nil {
				_, err = io.Copy(hw, io.LimitReader(h, st.Size()))
			}
			h.Close()
			if err != nil {
				return err
			}
		}
		return nil
	}
	if err := walk(r, ""); err != nil {
		return err
	}
	return z.Close()
}

// zipName is what a downloaded folder is called.
func zipName(server, p string) string {
	base := path.Base(p)
	if p == "." {
		base = server
	}
	base = strings.Map(func(r rune) rune {
		if r < 32 || r == '"' || r == '\\' || r == '/' || r == 127 {
			return '-'
		}
		return r
	}, base)
	return base + "-" + time.Now().Format("2006-01-02") + ".zip"
}

func (a *App) archiveRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/servers/{id}/files/archive", a.withFiles(func(w http.ResponseWriter, r *http.Request, s *ServerConfig, f *ServerFiles, p string) {
		info, err := f.archiveInfo(p)
		if err != nil {
			replyErr(w, 409, err)
			return
		}
		reply(w, 200, info)
	}))
	// Unpack into a new folder named after the archive, or, with to, into a
	// folder that exists (the server's top is "."), leaving out the
	// archive's top folder with strip=1 and replacing files with replace=1.
	mux.HandleFunc("POST /api/servers/{id}/files/unpack", a.withFiles(func(w http.ResponseWriter, r *http.Request, s *ServerConfig, f *ServerFiles, p string) {
		q := r.URL.Query()
		dest, err := "", error(nil)
		if q.Has("to") {
			if dest, err = cleanPath(q.Get("to")); err == nil {
				err = f.unpackInto(p, dest, q.Get("strip") == "1", q.Get("replace") == "1")
			}
		} else {
			dest, err = f.unpack(p)
		}
		var c *ConflictError
		switch {
		case errors.As(err, &c):
			reply(w, 412, map[string]any{"error": c.Error(), "count": c.Count, "names": c.Names})
			return
		case err != nil:
			replyErr(w, 409, err)
			return
		}
		a.mgr.needsRestart(s.ID)
		reply(w, 200, map[string]string{"folder": dest})
	}))
	mux.HandleFunc("POST /api/servers/{id}/world", a.withFiles(func(w http.ResponseWriter, r *http.Request, s *ServerConfig, f *ServerFiles, p string) {
		done(w, a.backups.importWorld(s.ID, p, r.URL.Query().Get("remove") == "1"))
	}))
	// A folder as a .zip, or with name=… repeated, only those entries of it.
	mux.HandleFunc("GET /api/servers/{id}/files/zip", a.withFiles(func(w http.ResponseWriter, r *http.Request, s *ServerConfig, f *ServerFiles, p string) {
		if i, err := f.root.Stat(p); err != nil || !i.IsDir() {
			replyErr(w, 404, errors.New("That folder isn't there."))
			return
		}
		names := r.URL.Query()["name"]
		filename := zipName(s.Name, p)
		if len(names) > 0 {
			if err := batchNames(names); err != nil {
				replyErr(w, 400, err)
				return
			}
			if len(names) == 1 {
				filename = zipName(s.Name, path.Join(p, names[0]))
			}
		}
		w.Header().Set("Content-Type", "application/zip")
		w.Header().Set("Content-Disposition", `attachment; filename="`+filename+`"`)
		if err := f.zipItems(w, p, names); err != nil {
			log.Printf("zip %s/%s: %v", s.ID, p, err) // the download is already under way
		}
	}))
}

// hold marks a stopped server busy, so nothing starts it while BasaltOS
// changes its folder. release lets it start again.
func (m *Manager) hold(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	l := m.live[id]
	if l == nil {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.status != Stopped && l.status != Crashed || l.starting {
		return false
	}
	l.status, l.message, l.since = Installing, "", time.Now()
	return true
}

func (m *Manager) release(id string, err error) {
	l := m.get(id)
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.status, l.since, l.message = Stopped, time.Now(), ""
	if err != nil {
		l.message = "Putting in the new world didn't work: " + strings.TrimSuffix(err.Error(), ".") + "."
	}
}
