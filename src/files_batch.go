package main

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"strings"
	"syscall"
)

// Several files at once, on the Files tab: move, copy, delete and zip what is
// selected in one folder. Everything goes through the server's os.Root, so
// nothing reaches outside its folder, and links are never followed.

// batchNames checks that each name is one entry of a folder.
func batchNames(names []string) error {
	if len(names) == 0 {
		return errors.New("Pick at least one file or folder.")
	}
	if len(names) > 5000 {
		return errors.New("That's too many at once. Pick fewer.")
	}
	seen := map[string]bool{}
	for _, n := range names {
		c, err := cleanPath(n)
		if err != nil || c != n || c == "." || strings.Contains(n, "/") || strings.HasPrefix(n, tempPrefix) || seen[n] {
			return errBadPath
		}
		seen[n] = true
	}
	return nil
}

// folderThere checks that p is a folder, and not a link to one.
func (f *ServerFiles) folderThere(p string) error {
	if p == "." {
		return nil
	}
	i, err := f.root.Lstat(p)
	if err != nil {
		return errors.New("That folder isn't there any more.")
	}
	if !i.IsDir() {
		return errors.New(path.Base(p) + " isn't a folder.")
	}
	return nil
}

// where works out the source and destination of each name, and refuses the
// moves and copies that can't be done.
func (f *ServerFiles) where(dir string, names []string, to string, replace bool) (from, dest []string, err error) {
	if err := batchNames(names); err != nil {
		return nil, nil, err
	}
	if err := f.folderThere(dir); err != nil {
		return nil, nil, err
	}
	if err := f.folderThere(to); err != nil {
		return nil, nil, err
	}
	conflict := &ConflictError{}
	for _, n := range names {
		src, dst := path.Join(dir, n), path.Join(to, n)
		if _, err := f.root.Lstat(src); err != nil {
			return nil, nil, errors.New(n + " isn't there any more.")
		}
		if managed(src) || managed(dst) {
			return nil, nil, errManaged
		}
		if dst == to || strings.HasPrefix(to+"/", src+"/") {
			return nil, nil, errors.New("A folder can't go inside itself.")
		}
		if src != dst {
			if _, err := f.root.Lstat(dst); err == nil {
				conflict.Count++
				if len(conflict.Names) < 20 {
					conflict.Names = append(conflict.Names, n)
				}
			}
		}
		from, dest = append(from, src), append(dest, dst)
	}
	if conflict.Count > 0 && !replace {
		return nil, nil, conflict
	}
	return from, dest, nil
}

// place moves a finished file or folder to dst. Whatever was at dst is put
// aside first, and put back if the move fails, so it's never lost halfway.
func (f *ServerFiles) place(src, dst string) error {
	aside := ""
	if _, err := f.root.Lstat(dst); err == nil {
		aside = path.Join(path.Dir(dst), tempPrefix+newID("old"))
		if err := f.move(dst, aside); err != nil {
			return err
		}
	}
	if err := f.move(src, dst); err != nil {
		if aside != "" {
			_ = f.move(aside, dst)
		}
		return err
	}
	if aside != "" {
		return removeTree(f.root, aside)
	}
	return nil
}

func (f *ServerFiles) moveItems(dir string, names []string, to string, replace bool) error {
	from, dest, err := f.where(dir, names, to, replace)
	if err != nil {
		return err
	}
	for i := range from {
		if from[i] == dest[i] {
			continue // already there
		}
		if err := f.place(from[i], dest[i]); err != nil {
			return explain(err)
		}
	}
	return nil
}

// copyItems copies into to. Copied into their own folder, they get a new
// name ("world copy"). It returns how many links and other special files it
// left out.
func (f *ServerFiles) copyItems(dir string, names []string, to string, replace bool) (skipped int, err error) {
	from, dest, err := f.where(dir, names, to, replace)
	if err != nil {
		return 0, err
	}
	var need int64
	for _, src := range from {
		need += treeSize(f.root, src)
	}
	if free := freeSpace(f.cfg.DataDir); need > free {
		return 0, fmt.Errorf("The copy needs %s, but the disk can spare only %s.", sizeText(need), sizeText(max(free, 0)))
	}
	for i := range from {
		dst := dest[i]
		if from[i] == dst {
			dst = f.copyName(dst)
		}
		tmp := path.Join(to, tempPrefix+newID("copy"))
		n, err := f.copyTree(from[i], tmp)
		skipped += n
		if err == nil {
			err = f.place(tmp, dst)
		}
		if err != nil {
			_ = removeTree(f.root, tmp)
			return skipped, explain(err)
		}
	}
	return skipped, nil
}

// copyName finds a free name for a copy beside the original: "world copy",
// "world copy 2", and "notes copy.txt" for a file.
func (f *ServerFiles) copyName(p string) string {
	dir, base := path.Split(p)
	ext := path.Ext(base)
	if i, err := f.root.Lstat(p); err == nil && i.IsDir() || ext == base {
		ext = ""
	}
	stem := strings.TrimSuffix(base, ext)
	for n := 1; ; n++ {
		name := stem + " copy" + ext
		if n > 1 {
			name = fmt.Sprintf("%s copy %d%s", stem, n, ext)
		}
		if _, err := f.root.Lstat(path.Join(dir, name)); errors.Is(err, fs.ErrNotExist) {
			return path.Join(dir, name)
		}
	}
}

// treeSize adds up the files under p, without following links.
func treeSize(r *os.Root, p string) int64 {
	i, err := r.Lstat(p)
	if err != nil {
		return 0
	}
	if i.Mode().IsRegular() {
		return i.Size()
	}
	if !i.IsDir() {
		return 0
	}
	sub, err := r.OpenRoot(p)
	if err != nil {
		return 0
	}
	defer sub.Close()
	infos, err := readDir(sub)
	if err != nil {
		return 0
	}
	var total int64
	for _, c := range infos {
		total += treeSize(sub, c.Name())
	}
	return total
}

// copyTree copies src to dst, which must not exist yet. Links, pipes and
// devices are left out and counted.
func (f *ServerFiles) copyTree(src, dst string) (skipped int, err error) {
	i, err := f.root.Lstat(src)
	if err != nil {
		return 0, err
	}
	switch {
	case i.IsDir():
		if err := f.root.Mkdir(dst, 0o755); err != nil {
			return 0, err
		}
		h, err := f.root.Open(dst)
		if err != nil {
			return 0, err
		}
		err = f.own(h)
		h.Close()
		if err != nil {
			return 0, err
		}
		sub, err := f.root.OpenRoot(src)
		if err != nil {
			return 0, err
		}
		infos, err := readDir(sub)
		sub.Close()
		if err != nil {
			return 0, err
		}
		for _, c := range infos {
			if strings.HasPrefix(c.Name(), tempPrefix) {
				continue
			}
			n, err := f.copyTree(path.Join(src, c.Name()), path.Join(dst, c.Name()))
			skipped += n
			if err != nil {
				return skipped, err
			}
		}
		return skipped, nil
	case i.Mode().IsRegular():
		return 0, f.copyFile(src, dst)
	default:
		return 1, nil
	}
}

func (f *ServerFiles) copyFile(src, dst string) error {
	in, info, err := f.openRegular(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := f.root.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, info.Mode().Perm()&0o755|0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, &spaceGuard{r: io.LimitReader(in, info.Size()), dir: f.cfg.DataDir})
	if err == nil {
		err = f.own(out)
	}
	if err == nil { // keep the date, as a file manager does
		t := syscall.NsecToTimeval(info.ModTime().UnixNano())
		_ = syscall.Futimes(int(out.Fd()), []syscall.Timeval{t, t})
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	return err
}

func (f *ServerFiles) removeItems(dir string, names []string) error {
	if err := batchNames(names); err != nil {
		return err
	}
	if err := f.folderThere(dir); err != nil {
		return err
	}
	for _, n := range names {
		if managed(path.Join(dir, n)) {
			return errManaged
		}
	}
	for _, n := range names {
		if err := removeTree(f.root, path.Join(dir, n)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return explain(err)
		}
	}
	return nil
}

// zipHere makes a .zip of the names beside them, and returns its name.
func (f *ServerFiles) zipHere(dir string, names []string, server string) (string, error) {
	if err := batchNames(names); err != nil {
		return "", err
	}
	if err := f.folderThere(dir); err != nil {
		return "", err
	}
	for _, n := range names {
		if _, err := f.root.Lstat(path.Join(dir, n)); err != nil {
			return "", errors.New(n + " isn't there any more.")
		}
	}
	var need int64
	for _, n := range names {
		need += treeSize(f.root, path.Join(dir, n))
	}
	if free := freeSpace(f.cfg.DataDir); need > free {
		return "", fmt.Errorf("The .zip could need %s, but the disk can spare only %s.", sizeText(need), sizeText(max(free, 0)))
	}
	base := strings.TrimSuffix(zipName(server, dir), ".zip")
	if len(names) == 1 {
		base = names[0]
	}
	name := path.Base(f.freeName(path.Join(dir, base), ".zip"))
	tmp := path.Join(dir, tempPrefix+newID("zip"))
	h, err := f.root.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return "", explain(err)
	}
	err = f.zipItems(h, dir, names)
	if err == nil {
		err = f.own(h)
	}
	if cerr := h.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = f.move(tmp, path.Join(dir, name))
	}
	if err != nil {
		f.root.Remove(tmp)
		return "", explain(err)
	}
	return name, nil
}

// freeName is p plus ext, or p 2 plus ext and so on if that's taken.
func (f *ServerFiles) freeName(p, ext string) string {
	for n := 1; ; n++ {
		name := p + ext
		if n > 1 {
			name = fmt.Sprintf("%s %d%s", p, n, ext)
		}
		if _, err := f.root.Lstat(name); errors.Is(err, fs.ErrNotExist) {
			return name
		}
	}
}

// holdsWorld says whether any of the names is a world, or inside one.
// Copying or moving one while the game saves to it can catch it half-saved.
func (f *ServerFiles) holdsWorld(dir string, names []string) bool {
	for d := dir; ; d = path.Dir(d) {
		if _, err := f.root.Lstat(path.Join(d, "level.dat")); err == nil {
			return true
		}
		if d == "." {
			break
		}
	}
	for _, n := range names {
		if _, err := f.root.Lstat(path.Join(dir, n, "level.dat")); err == nil {
			return true
		}
	}
	return false
}

func (m *Manager) alive(id string) bool {
	l := m.get(id)
	if l == nil {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.status.alive()
}

func (a *App) batchRoutes(mux *http.ServeMux) {
	type batch struct {
		Names         []string `json:"names"`
		To            string   `json:"to"`
		Replace       bool     `json:"replace"`
		EvenIfRunning bool     `json:"evenIfRunning"`
	}
	// path is the folder the names are in, to the folder they go to.
	moveOrCopy := func(copy bool) http.HandlerFunc {
		return a.withFiles(func(w http.ResponseWriter, r *http.Request, s *ServerConfig, f *ServerFiles, p string) {
			var req batch
			if !readBody(w, r, &req) {
				return
			}
			to, err := cleanPath(req.To)
			if err != nil {
				replyErr(w, 400, err)
				return
			}
			if !req.EvenIfRunning && a.mgr.alive(s.ID) && (f.holdsWorld(p, req.Names) || f.holdsWorld(to, nil)) {
				reply(w, 412, map[string]any{"world": true,
					"error": "The server is running, so the world may be caught half-saved. Stop the server first for a clean copy."})
				return
			}
			skipped := 0
			if copy {
				skipped, err = f.copyItems(p, req.Names, to, req.Replace)
			} else {
				err = f.moveItems(p, req.Names, to, req.Replace)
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
			reply(w, 200, map[string]int{"skipped": skipped})
		})
	}
	mux.HandleFunc("POST /api/servers/{id}/files/move", moveOrCopy(false))
	mux.HandleFunc("POST /api/servers/{id}/files/copy", moveOrCopy(true))
	mux.HandleFunc("POST /api/servers/{id}/files/delete", a.withFiles(func(w http.ResponseWriter, r *http.Request, s *ServerConfig, f *ServerFiles, p string) {
		var req batch
		if !readBody(w, r, &req) {
			return
		}
		err := f.removeItems(p, req.Names)
		if err == nil {
			a.mgr.needsRestart(s.ID)
		}
		done(w, err)
	}))
	mux.HandleFunc("POST /api/servers/{id}/files/zip", a.withFiles(func(w http.ResponseWriter, r *http.Request, s *ServerConfig, f *ServerFiles, p string) {
		var req batch
		if !readBody(w, r, &req) {
			return
		}
		name, err := f.zipHere(p, req.Names, s.Name)
		if err != nil {
			replyErr(w, 409, err)
			return
		}
		reply(w, 200, map[string]string{"name": name})
	}))
}
