package main

import (
	"errors"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"os"
	"os/user"
	"path"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"
)

// Files inside a server's folder belong to the game account, so a plugin can
// replace any of them with a link at any moment. Everything here goes through
// os.Root, which refuses to leave the folder no matter what the links say, and
// ownership is only ever changed on a file that is already open.

const (
	maxEditSize   = 1 << 20
	maxUploadSize = 4 << 30
	keepDiskFree  = 512 << 20
)

type FileEntry struct {
	Name     string `json:"name"`
	Dir      bool   `json:"dir"`
	Size     int64  `json:"size"`
	Modified int64  `json:"modified"` // milliseconds
	Managed  bool   `json:"managed"`  // BasaltOS looks after this one
}

type ServerFiles struct {
	cfg  Config
	root *os.Root
}

func openFiles(cfg Config, id string) (*ServerFiles, error) {
	r, err := os.OpenRoot(cfg.serverDir(id))
	if err != nil {
		return nil, errors.New("This server has no files yet.")
	}
	return &ServerFiles{cfg, r}, nil
}

func (f *ServerFiles) Close() { f.root.Close() }

var errBadPath = errors.New("That is not a valid file name.")

// cleanPath turns a path from the browser into one relative to the folder.
func cleanPath(p string) (string, error) {
	if !utf8.ValidString(p) || strings.ContainsFunc(p, func(r rune) bool { return r < 32 || r == 127 || r == '\\' }) {
		return "", errBadPath
	}
	for _, part := range strings.Split(p, "/") {
		if part == ".." {
			return "", errBadPath
		}
	}
	p = strings.TrimPrefix(path.Clean("/"+p), "/")
	if p == "" {
		p = "."
	}
	return p, nil
}

func managed(p string) bool { return p == "server.jar" || p == "eula.txt" }

var errManaged = errors.New("BasaltOS looks after this file, so it can't be changed here.")

// explain turns file errors into something worth reading.
func explain(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, fs.ErrNotExist):
		return errors.New("That file or folder no longer exists.")
	case errors.Is(err, fs.ErrExist):
		return errors.New("Something with that name is already there.")
	case errors.Is(err, syscall.ENOSPC):
		return errors.New("The disk is full.")
	case errors.Is(err, syscall.ENOTDIR):
		return errors.New("That is not a folder.")
	}
	return err
}

func (f *ServerFiles) list(p string) ([]FileEntry, error) {
	d, err := f.root.Open(p)
	if err != nil {
		return nil, explain(err)
	}
	// Names first, then each looked up through os.Root: File.Readdir finds
	// them by a relative path, which isn't safe here (see readDir).
	names, err := d.Readdirnames(-1)
	d.Close()
	if err != nil {
		return nil, explain(err)
	}
	var infos []fs.FileInfo
	for _, n := range names {
		if fi, err := f.root.Lstat(path.Join(p, n)); err == nil {
			infos = append(infos, fi)
		}
	}
	out := []FileEntry{}
	for _, i := range infos {
		if strings.HasPrefix(i.Name(), tempPrefix) || !(i.IsDir() || i.Mode().IsRegular()) {
			continue
		}
		out = append(out, FileEntry{i.Name(), i.IsDir(), i.Size(), i.ModTime().UnixMilli(), managed(path.Join(p, i.Name()))})
	}
	sort.Slice(out, func(a, b int) bool {
		if out[a].Dir != out[b].Dir {
			return out[a].Dir
		}
		return strings.ToLower(out[a].Name) < strings.ToLower(out[b].Name)
	})
	return out, nil
}

// openRegular opens a file for reading. Not blocking matters: a plugin could
// leave a named pipe here, and waiting on it would hang the request forever.
func (f *ServerFiles) openRegular(p string) (*os.File, fs.FileInfo, error) {
	h, err := f.root.OpenFile(p, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, explain(err)
	}
	i, err := h.Stat()
	if err == nil && !i.Mode().IsRegular() {
		err = errors.New("That is not a file.")
	}
	if err != nil {
		h.Close()
		return nil, nil, err
	}
	return h, i, nil
}

func (f *ServerFiles) readText(p string) (text string, modified int64, err error) {
	h, i, err := f.openRegular(p)
	if err != nil {
		return "", 0, err
	}
	defer h.Close()
	b, err := io.ReadAll(io.LimitReader(h, maxEditSize+1))
	if err != nil {
		return "", 0, err
	}
	if len(b) > maxEditSize {
		return "", 0, errors.New("This file is too big to edit here. Download it instead.")
	}
	if !utf8.Valid(b) || strings.IndexByte(string(b), 0) >= 0 {
		return "", 0, errors.New("This isn't a text file, so it can't be edited here.")
	}
	return string(b), i.ModTime().UnixMilli(), nil
}

// writeText saves an edit, unless the file changed since it was opened.
// expect is the modified time the editor saw, or 0 for a new file.
func (f *ServerFiles) writeText(p, text string, expect int64) (int64, error) {
	if managed(p) {
		return 0, errManaged
	}
	if len(text) > maxEditSize {
		return 0, errors.New("Files edited here can be up to 1 MB.")
	}
	i, err := f.root.Stat(p)
	switch {
	case err == nil && expect == 0:
		return 0, errors.New("Something with that name is already there.")
	case err == nil && i.ModTime().UnixMilli() != expect:
		return 0, errors.New("This file changed while you were editing it. Copy your changes, then open it again.")
	case err != nil && expect != 0:
		return 0, explain(err)
	}
	if err := f.save(p, strings.NewReader(text), maxEditSize); err != nil {
		return 0, err
	}
	i, err = f.root.Stat(p)
	if err != nil {
		return 0, explain(err)
	}
	return i.ModTime().UnixMilli(), nil
}

const tempPrefix = ".basalt-"

// save writes a file next to its final place and moves it there when it is
// complete, so a dropped connection never leaves half a file behind.
func (f *ServerFiles) save(p string, src io.Reader, limit int64) error {
	dir, name := path.Split(p)
	dir = path.Clean(dir)
	if name == "" || name == "." || strings.HasPrefix(name, tempPrefix) {
		return errBadPath
	}
	if i, err := f.root.Lstat(p); err == nil && i.IsDir() {
		return errors.New("A folder with that name is already there.")
	}
	tmp := path.Join(dir, tempPrefix+newID("upload"))
	h, err := f.root.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return explain(err)
	}
	n, err := io.Copy(h, &spaceGuard{r: io.LimitReader(src, limit+1), dir: f.cfg.DataDir})
	if err == nil && n > limit {
		err = errors.New("That file is too big.")
	}
	if err == nil {
		err = f.own(h)
	}
	if err == nil {
		err = h.Sync()
	}
	if cerr := h.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = f.move(tmp, p)
	}
	if err != nil {
		f.root.Remove(tmp)
	}
	return explain(err)
}

// spaceGuard stops an upload before it fills the disk that worlds save to.
type spaceGuard struct {
	r    io.Reader
	dir  string
	next int64
	done int64
}

func (g *spaceGuard) Read(b []byte) (int, error) {
	if g.done >= g.next {
		if freeSpace(g.dir) < 0 {
			return 0, errors.New("The disk is nearly full, so this was stopped to leave room for your worlds.")
		}
		g.next = g.done + 64<<20
	}
	n, err := g.r.Read(b)
	g.done += int64(n)
	return n, err
}

// own gives an open file or folder to the game account.
func (f *ServerFiles) own(h *os.File) error {
	if f.cfg.Dev {
		return nil
	}
	uid, gid, err := gameUser(f.cfg)
	if err != nil {
		return err
	}
	return h.Chown(uid, gid)
}

func gameUser(cfg Config) (uid, gid int, err error) {
	u, err := user.Lookup(cfg.GameUser)
	if err != nil {
		return 0, 0, err
	}
	uid, _ = strconv.Atoi(u.Uid)
	gid, _ = strconv.Atoi(u.Gid)
	return uid, gid, nil
}

// move renames within the folder. It works on open parent folders, so nobody
// can swap one for a link halfway.
func (f *ServerFiles) move(from, to string) error {
	a, err := f.root.Open(path.Dir(from))
	if err != nil {
		return err
	}
	defer a.Close()
	b, err := f.root.Open(path.Dir(to))
	if err != nil {
		return err
	}
	defer b.Close()
	return syscall.Renameat(int(a.Fd()), path.Base(from), int(b.Fd()), path.Base(to))
}

func (f *ServerFiles) rename(from, to string) error {
	if from == "." || to == "." || strings.HasPrefix(path.Base(to), tempPrefix) {
		return errBadPath
	}
	if managed(from) || managed(to) {
		return errManaged
	}
	if _, err := f.root.Lstat(to); err == nil {
		return explain(fs.ErrExist)
	}
	if strings.HasPrefix(to+"/", from+"/") {
		return errors.New("A folder can't be moved into itself.")
	}
	return explain(f.move(from, to))
}

// mkdir makes a folder, and is happy if it already exists.
func (f *ServerFiles) mkdir(p string) error {
	if err := f.root.Mkdir(p, 0o755); err != nil {
		if i, serr := f.root.Stat(p); serr == nil && i.IsDir() {
			return nil
		}
		return explain(err)
	}
	h, err := f.root.Open(p)
	if err != nil {
		return explain(err)
	}
	defer h.Close()
	if i, err := h.Stat(); err != nil || !i.IsDir() {
		return errBadPath
	}
	return f.own(h)
}

func (f *ServerFiles) remove(p string) error {
	if p == "." {
		return errBadPath
	}
	if managed(p) {
		return errManaged
	}
	return explain(removeTree(f.root, p))
}

func removeTree(r *os.Root, p string) error {
	i, err := r.Lstat(p)
	if err != nil {
		return err
	}
	if i.IsDir() {
		sub, err := r.OpenRoot(p)
		if err != nil {
			return err
		}
		d, err := sub.Open(".")
		if err == nil {
			var names []string
			names, err = d.Readdirnames(-1)
			d.Close()
			for _, n := range names {
				if err == nil {
					err = removeTree(sub, n)
				}
			}
		}
		sub.Close()
		if err != nil {
			return err
		}
	}
	return r.Remove(p)
}

// setProperty changes one line of server.properties and keeps the rest.
func (f *ServerFiles) setProperty(key, value string) error {
	const name = "server.properties"
	text, _, err := f.readText(name)
	if err != nil {
		if _, serr := f.root.Lstat(name); serr == nil {
			return err
		}
		text = "" // the game fills in the rest
	}
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	found := false
	for i, l := range lines {
		if k, v, ok := strings.Cut(l, "="); ok && strings.TrimSpace(k) == key {
			if strings.TrimSpace(v) == value {
				return nil
			}
			lines[i], found = key+"="+value, true
		}
	}
	if !found {
		lines = append(lines, key+"="+value)
	}
	return f.save(name, strings.NewReader(strings.TrimLeft(strings.Join(lines, "\n"), "\n")+"\n"), maxEditSize+1024)
}

// readDir lists a folder reached through os.Root. File.Readdir can't be used
// for this: in a folder opened with Root.OpenRoot it looks the names up by a
// relative path and silently returns nothing (Go 1.24).
func readDir(r *os.Root) ([]fs.FileInfo, error) {
	d, err := r.Open(".")
	if err != nil {
		return nil, err
	}
	names, err := d.Readdirnames(-1)
	d.Close()
	var out []fs.FileInfo
	for _, n := range names {
		if fi, err := r.Lstat(n); err == nil {
			out = append(out, fi)
		}
	}
	return out, err
}

// size adds up a server's folder.
func (f *ServerFiles) size() int64 {
	var total int64
	var walk func(r *os.Root)
	deadline := time.Now().Add(5 * time.Second)
	walk = func(r *os.Root) {
		infos, _ := readDir(r)
		for _, i := range infos {
			if i.Mode().IsRegular() {
				total += i.Size()
			} else if i.IsDir() && time.Now().Before(deadline) {
				if sub, err := r.OpenRoot(i.Name()); err == nil {
					walk(sub)
					sub.Close()
				}
			}
		}
	}
	walk(f.root)
	return total
}

// fileRoutes are the web page's requests for files.
func (a *App) fileRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/servers/{id}/files", a.withFiles(func(w http.ResponseWriter, r *http.Request, s *ServerConfig, f *ServerFiles, p string) {
		l, err := f.list(p)
		if err != nil {
			replyErr(w, 404, err)
			return
		}
		reply(w, 200, l)
	}))
	mux.HandleFunc("GET /api/servers/{id}/files/text", a.withFiles(func(w http.ResponseWriter, r *http.Request, s *ServerConfig, f *ServerFiles, p string) {
		text, mod, err := f.readText(p)
		if err != nil {
			replyErr(w, 409, err)
			return
		}
		reply(w, 200, map[string]any{"text": text, "modified": mod, "managed": managed(p)})
	}))
	mux.HandleFunc("PUT /api/servers/{id}/files/text", a.withFiles(func(w http.ResponseWriter, r *http.Request, s *ServerConfig, f *ServerFiles, p string) {
		var req struct {
			Text     string
			Modified int64
		}
		if !readBodyUpTo(w, r, &req, 8*maxEditSize) { // JSON can need several bytes per character
			return
		}
		mod, err := f.writeText(p, req.Text, req.Modified)
		if err != nil {
			replyErr(w, 409, err)
			return
		}
		a.mgr.needsRestart(s.ID)
		reply(w, 200, map[string]int64{"modified": mod})
	}))
	mux.HandleFunc("GET /api/servers/{id}/files/download", a.withFiles(func(w http.ResponseWriter, r *http.Request, s *ServerConfig, f *ServerFiles, p string) {
		h, i, err := f.openRegular(p)
		if err != nil {
			replyErr(w, 404, err)
			return
		}
		defer h.Close()
		// Always a download, never a page: a plugin could have written HTML.
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": path.Base(p)}))
		w.Header().Set("Content-Length", strconv.FormatInt(i.Size(), 10))
		_, _ = io.CopyN(w, h, i.Size())
	}))
	mux.HandleFunc("PUT /api/servers/{id}/files/upload", a.withFiles(func(w http.ResponseWriter, r *http.Request, s *ServerConfig, f *ServerFiles, p string) {
		if managed(p) {
			done(w, errManaged)
			return
		}
		if _, err := f.root.Lstat(p); err == nil && r.URL.Query().Get("replace") != "1" {
			replyErr(w, 412, errors.New(path.Base(p)+" is already there."))
			return
		}
		err := f.save(p, http.MaxBytesReader(w, r.Body, maxUploadSize), maxUploadSize)
		if err == nil {
			a.mgr.needsRestart(s.ID)
		}
		done(w, err)
	}))
	mux.HandleFunc("POST /api/servers/{id}/files/folder", a.withFiles(func(w http.ResponseWriter, r *http.Request, s *ServerConfig, f *ServerFiles, p string) {
		done(w, f.mkdir(p))
	}))
	mux.HandleFunc("POST /api/servers/{id}/files/rename", a.withFiles(func(w http.ResponseWriter, r *http.Request, s *ServerConfig, f *ServerFiles, p string) {
		var req struct{ To string }
		if !readBody(w, r, &req) {
			return
		}
		to, err := cleanPath(req.To)
		if err == nil {
			err = f.rename(p, to)
		}
		done(w, err)
	}))
	mux.HandleFunc("DELETE /api/servers/{id}/files", a.withFiles(func(w http.ResponseWriter, r *http.Request, s *ServerConfig, f *ServerFiles, p string) {
		done(w, f.remove(p))
	}))
}
