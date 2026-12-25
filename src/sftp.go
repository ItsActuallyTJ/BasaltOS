package main

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"sort"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"
)

// An SFTP server (version 3, the one every client speaks) for one person's
// session. "/" lists the servers they may use on the Files tab, and each
// server's folder is reached only through its ServerFiles, so the same
// rules hold as on the Files tab: links are never followed, eula.txt and
// server.jar stay put, BasaltOS's own temp files are hidden, and uploads
// can't fill the disk. Who the person is and what they may do is read again
// for every request, so a change on the People page applies at once.

const (
	fxpInit     = 1
	fxpVersion  = 2
	fxpOpen     = 3
	fxpClose    = 4
	fxpRead     = 5
	fxpWrite    = 6
	fxpLstat    = 7
	fxpFstat    = 8
	fxpSetstat  = 9
	fxpFsetstat = 10
	fxpOpendir  = 11
	fxpReaddir  = 12
	fxpRemove   = 13
	fxpMkdir    = 14
	fxpRmdir    = 15
	fxpRealpath = 16
	fxpStat     = 17
	fxpRename   = 18
	fxpReadlink = 19
	fxpSymlink  = 20
	fxpStatus   = 101
	fxpHandle   = 102
	fxpData     = 103
	fxpName     = 104
	fxpAttrs    = 105
	fxpExtended = 200

	fxOK               = 0
	fxEOF              = 1
	fxNoSuchFile       = 2
	fxPermissionDenied = 3
	fxFailure          = 4
	fxBadMessage       = 5
	fxOpUnsupported    = 8

	fxfRead   = 0x01
	fxfWrite  = 0x02
	fxfAppend = 0x04
	fxfCreat  = 0x08
	fxfTrunc  = 0x10
	fxfExcl   = 0x20

	attrSize        = 0x01
	attrUIDGID      = 0x02
	attrPermissions = 0x04
	attrACModTime   = 0x08
	attrExtended    = 0x80000000

	sftpMaxPacket  = 256<<10 + 1024 // OpenSSH's limit, plus room for the header
	sftpMaxData    = 255 << 10      // the most one read or write carries
	sftpMaxHandles = 64
	sftpMaxListing = 50000 // entries in one folder listing
	sftpBatch      = 100   // entries per READDIR answer
)

// sftpAccess is what a session needs from the rest of BasaltOS. Tests give
// it a fake; the real one asks the App each time.
type sftpAccess interface {
	// servers lists the servers the person may open, by ID, right now. ok is
	// false once they may not use SFTP at all any more.
	servers() (ids []string, ok bool)
	// open opens a server's folder, if the person may use it right now.
	open(id string) (*ServerFiles, error)
	dataDir() string
}

type sftpHandle struct {
	server  string
	rel     string // where the file goes, inside the server
	file    *os.File
	tmp     string // an upload's hidden file, renamed to rel when closed
	append  bool
	written int64
	next    int64 // when to look at the free space again
	list    []fs.FileInfo
	root    bool // a listing of "/"
	ids     []string
}

type sftpSession struct {
	acc     sftpAccess
	in      io.Reader
	out     io.Writer
	handles map[string]*sftpHandle
	files   map[string]*ServerFiles
	count   int
}

var errSFTPDenied = errors.New("permission denied")

func serveSFTP(acc sftpAccess, in io.Reader, out io.Writer) error {
	s := &sftpSession{acc: acc, in: in, out: out, handles: map[string]*sftpHandle{}, files: map[string]*ServerFiles{}}
	defer s.close()
	for {
		pkt, err := s.readPacket()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		if _, ok := acc.servers(); !ok {
			return errors.New("SFTP was turned off, or this person may no longer use it")
		}
		if err := s.handle(pkt); err != nil {
			return err
		}
	}
}

// close throws away uploads that never finished, so the old file stays whole.
func (s *sftpSession) close() {
	for _, h := range s.handles {
		s.release(h, false)
	}
	for _, f := range s.files {
		f.Close()
	}
}

func (s *sftpSession) readPacket() ([]byte, error) {
	var n [4]byte
	if _, err := io.ReadFull(s.in, n[:]); err != nil {
		return nil, err
	}
	size := binary.BigEndian.Uint32(n[:])
	if size == 0 || size > sftpMaxPacket {
		return nil, fmt.Errorf("an SFTP packet of %d bytes is out of bounds", size)
	}
	pkt := make([]byte, size)
	if _, err := io.ReadFull(s.in, pkt); err != nil {
		return nil, err
	}
	return pkt, nil
}

// buf reads the fields of a packet. Running out of bytes sets bad, and the
// request is answered as a bad message.
type buf struct {
	b   []byte
	bad bool
}

func (r *buf) u32() uint32 {
	if len(r.b) < 4 {
		r.bad = true
		return 0
	}
	v := binary.BigEndian.Uint32(r.b)
	r.b = r.b[4:]
	return v
}

func (r *buf) u64() uint64 {
	if len(r.b) < 8 {
		r.bad = true
		return 0
	}
	v := binary.BigEndian.Uint64(r.b)
	r.b = r.b[8:]
	return v
}

func (r *buf) str() string {
	n := r.u32()
	if r.bad || uint64(n) > uint64(len(r.b)) {
		r.bad = true
		return ""
	}
	v := string(r.b[:n])
	r.b = r.b[n:]
	return v
}

type fxAttrs struct {
	flags        uint32
	size         uint64
	perm         uint32
	atime, mtime uint32
}

func (r *buf) attrs() fxAttrs {
	var a fxAttrs
	a.flags = r.u32()
	if a.flags&attrSize != 0 {
		a.size = r.u64()
	}
	if a.flags&attrUIDGID != 0 {
		r.u32()
		r.u32()
	}
	if a.flags&attrPermissions != 0 {
		a.perm = r.u32()
	}
	if a.flags&attrACModTime != 0 {
		a.atime, a.mtime = r.u32(), r.u32()
	}
	if a.flags&attrExtended != 0 {
		n := r.u32()
		if n > 64 {
			r.bad = true
		}
		for i := uint32(0); i < n && !r.bad; i++ {
			r.str()
			r.str()
		}
	}
	return a
}

// out builds a reply.
type outPkt struct{ b []byte }

func newOut(typ byte, id uint32, withID bool) *outPkt {
	o := &outPkt{b: make([]byte, 4, 64)}
	o.b = append(o.b, typ)
	if withID {
		o.u32(id)
	}
	return o
}

func (o *outPkt) u32(v uint32) { o.b = binary.BigEndian.AppendUint32(o.b, v) }
func (o *outPkt) u64(v uint64) { o.b = binary.BigEndian.AppendUint64(o.b, v) }
func (o *outPkt) str(v string) { o.u32(uint32(len(v))); o.b = append(o.b, v...) }

func (o *outPkt) attrs(i fs.FileInfo) {
	o.u32(attrSize | attrPermissions | attrACModTime)
	o.u64(uint64(max(i.Size(), 0)))
	o.u32(unixMode(i.Mode()))
	t := uint32(i.ModTime().Unix())
	o.u32(t)
	o.u32(t)
}

func (s *sftpSession) send(o *outPkt) error {
	binary.BigEndian.PutUint32(o.b, uint32(len(o.b)-4))
	_, err := s.out.Write(o.b)
	return err
}

func (s *sftpSession) status(id uint32, code uint32, msg string) error {
	o := newOut(fxpStatus, id, true)
	o.u32(code)
	o.str(msg)
	o.str("en")
	return s.send(o)
}

// fail turns an error into the nearest SFTP status, in words a client shows.
func (s *sftpSession) fail(id uint32, err error) error {
	switch {
	case err == nil:
		return s.status(id, fxOK, "OK")
	case errors.Is(err, fs.ErrNotExist):
		return s.status(id, fxNoSuchFile, "No such file or folder")
	case errors.Is(err, errSFTPDenied), errors.Is(err, fs.ErrPermission), errors.Is(err, errManaged), errors.Is(err, errBadPath):
		return s.status(id, fxPermissionDenied, "BasaltOS doesn't allow that here")
	}
	msg := err.Error()
	if !utf8.ValidString(msg) || len(msg) > 300 {
		msg = "That didn't work"
	}
	return s.status(id, fxFailure, msg)
}

func (s *sftpSession) handle(pkt []byte) error {
	typ := pkt[0]
	r := &buf{b: pkt[1:]}
	if typ == fxpInit {
		r.u32() // the client's version; ours is 3 whatever it says
		o := newOut(fxpVersion, 0, false)
		o.u32(3)
		o.str("posix-rename@openssh.com")
		o.str("1")
		return s.send(o)
	}
	id := r.u32()
	if r.bad {
		return errors.New("an SFTP packet was too short")
	}
	var err error
	switch typ {
	case fxpRealpath:
		p := r.str()
		if r.bad {
			break
		}
		return s.realpath(id, p)
	case fxpStat, fxpLstat:
		p := r.str()
		if r.bad {
			break
		}
		return s.stat(id, p)
	case fxpFstat:
		h := r.str()
		if r.bad {
			break
		}
		return s.fstat(id, h)
	case fxpOpendir:
		p := r.str()
		if r.bad {
			break
		}
		return s.opendir(id, p)
	case fxpReaddir:
		h := r.str()
		if r.bad {
			break
		}
		return s.readdir(id, h)
	case fxpOpen:
		p, flags := r.str(), r.u32()
		a := r.attrs()
		if r.bad {
			break
		}
		return s.open(id, p, flags, a)
	case fxpRead:
		h, off, n := r.str(), r.u64(), r.u32()
		if r.bad {
			break
		}
		return s.read(id, h, off, n)
	case fxpWrite:
		h, off, data := r.str(), r.u64(), r.str()
		if r.bad {
			break
		}
		return s.fail(id, s.write(h, off, data))
	case fxpClose:
		h := r.str()
		if r.bad {
			break
		}
		return s.fail(id, s.closeHandle(h))
	case fxpSetstat:
		p := r.str()
		a := r.attrs()
		if r.bad {
			break
		}
		return s.fail(id, s.setstat(p, a))
	case fxpFsetstat:
		h := r.str()
		a := r.attrs()
		if r.bad {
			break
		}
		return s.fail(id, s.fsetstat(h, a))
	case fxpRemove:
		p := r.str()
		if r.bad {
			break
		}
		return s.fail(id, s.remove(p, false))
	case fxpRmdir:
		p := r.str()
		if r.bad {
			break
		}
		return s.fail(id, s.remove(p, true))
	case fxpMkdir:
		p := r.str()
		r.attrs()
		if r.bad {
			break
		}
		return s.fail(id, s.mkdir(p))
	case fxpRename:
		from, to := r.str(), r.str()
		if r.bad {
			break
		}
		return s.fail(id, s.rename(from, to, false))
	case fxpExtended:
		name := r.str()
		if name == "posix-rename@openssh.com" {
			from, to := r.str(), r.str()
			if r.bad {
				break
			}
			return s.fail(id, s.rename(from, to, true))
		}
		return s.status(id, fxOpUnsupported, "Not supported")
	case fxpReadlink, fxpSymlink:
		return s.status(id, fxOpUnsupported, "BasaltOS doesn't follow or make links")
	default:
		return s.status(id, fxOpUnsupported, "Not supported")
	}
	if r.bad {
		return s.status(id, fxBadMessage, "Bad message")
	}
	return err
}

// spath is a place: "/" (server ""), a server's own folder (rel "."), or
// something inside one.
type spath struct {
	server, rel string
}

func (p spath) String() string {
	if p.server == "" {
		return "/"
	}
	if p.rel == "." {
		return "/" + p.server
	}
	return "/" + p.server + "/" + p.rel
}

// where works out a client's path. Paths that aren't absolute start at "/",
// and ".." can't climb above it.
func where(p string) (spath, error) {
	if !utf8.ValidString(p) || strings.ContainsFunc(p, func(r rune) bool { return r < 32 || r == 127 || r == '\\' }) {
		return spath{}, errBadPath
	}
	c := path.Clean("/" + p)
	if c == "/" {
		return spath{}, nil
	}
	server, rest, _ := strings.Cut(c[1:], "/")
	if rest == "" {
		rest = "."
	}
	for _, part := range strings.Split(rest, "/") {
		if strings.HasPrefix(part, tempPrefix) {
			return spath{}, fs.ErrNotExist // BasaltOS's own, half-made files
		}
	}
	return spath{server: server, rel: rest}, nil
}

// files opens the server's folder for this request, checking afresh that
// the person may use it.
func (s *sftpSession) filesFor(server string) (*ServerFiles, error) {
	ids, _ := s.acc.servers()
	found := false
	for _, id := range ids {
		found = found || id == server
	}
	if !found {
		return nil, fs.ErrNotExist // the same answer as for a server that isn't there
	}
	if f := s.files[server]; f != nil {
		return f, nil
	}
	f, err := s.acc.open(server)
	if err != nil {
		return nil, err
	}
	s.files[server] = f
	return f, nil
}

// dirInfo stands in for "/" and other folders that only exist here.
type dirInfo struct {
	name string
	mod  time.Time
}

func (d dirInfo) Name() string       { return d.name }
func (d dirInfo) Size() int64        { return 0 }
func (d dirInfo) Mode() fs.FileMode  { return fs.ModeDir | 0o755 }
func (d dirInfo) ModTime() time.Time { return d.mod }
func (d dirInfo) IsDir() bool        { return true }
func (d dirInfo) Sys() any           { return nil }

func (s *sftpSession) lstat(p spath) (fs.FileInfo, *ServerFiles, error) {
	if p.server == "" {
		return dirInfo{"/", time.Now()}, nil, nil
	}
	f, err := s.filesFor(p.server)
	if err != nil {
		return nil, nil, err
	}
	i, err := f.root.Lstat(p.rel)
	if err != nil {
		return nil, nil, err
	}
	if p.rel == "." {
		i = dirInfo{p.server, i.ModTime()}
	}
	return i, f, nil
}

func (s *sftpSession) realpath(id uint32, raw string) error {
	p, err := where(raw)
	if err != nil {
		return s.fail(id, err)
	}
	o := newOut(fxpName, id, true)
	o.u32(1)
	o.str(p.String())
	o.str(p.String())
	o.u32(0)
	return s.send(o)
}

// stat never follows a link: a link is shown as one, as on the Files tab.
func (s *sftpSession) stat(id uint32, raw string) error {
	p, err := where(raw)
	if err != nil {
		return s.fail(id, err)
	}
	i, _, err := s.lstat(p)
	if err != nil {
		return s.fail(id, err)
	}
	o := newOut(fxpAttrs, id, true)
	o.attrs(i)
	return s.send(o)
}

func (s *sftpSession) fstat(id uint32, hs string) error {
	h := s.handles[hs]
	if h == nil || h.file == nil {
		return s.status(id, fxFailure, "That handle isn't open")
	}
	i, err := h.file.Stat()
	if err != nil {
		return s.fail(id, err)
	}
	o := newOut(fxpAttrs, id, true)
	o.attrs(i)
	return s.send(o)
}

func (s *sftpSession) newHandle(h *sftpHandle) (string, error) {
	if len(s.handles) >= sftpMaxHandles {
		return "", errors.New("Too many files open at once. Close some and try again.")
	}
	s.count++
	name := fmt.Sprint(s.count)
	s.handles[name] = h
	return name, nil
}

func (s *sftpSession) sendHandle(id uint32, h *sftpHandle) error {
	name, err := s.newHandle(h)
	if err != nil {
		s.release(h, false)
		return s.fail(id, err)
	}
	o := newOut(fxpHandle, id, true)
	o.str(name)
	return s.send(o)
}

func (s *sftpSession) opendir(id uint32, raw string) error {
	p, err := where(raw)
	if err != nil {
		return s.fail(id, err)
	}
	if p.server == "" {
		ids, _ := s.acc.servers()
		sort.Strings(ids)
		return s.sendHandle(id, &sftpHandle{root: true, ids: ids})
	}
	i, f, err := s.lstat(p)
	if err != nil {
		return s.fail(id, err)
	}
	if !i.IsDir() {
		return s.status(id, fxFailure, "That isn't a folder")
	}
	r := f.root
	if p.rel != "." {
		if r, err = f.root.OpenRoot(p.rel); err != nil {
			return s.fail(id, err)
		}
		defer r.Close()
	}
	infos, err := readDir(r)
	if err != nil {
		return s.fail(id, err)
	}
	list := make([]fs.FileInfo, 0, len(infos))
	for _, i := range infos {
		if !strings.HasPrefix(i.Name(), tempPrefix) {
			list = append(list, i)
		}
	}
	if len(list) > sftpMaxListing {
		list = list[:sftpMaxListing]
	}
	return s.sendHandle(id, &sftpHandle{server: p.server, rel: p.rel, list: list})
}

func (s *sftpSession) readdir(id uint32, hs string) error {
	h := s.handles[hs]
	if h == nil || (h.list == nil && !h.root) {
		return s.status(id, fxFailure, "That handle isn't an open folder")
	}
	if h.root {
		for _, sid := range h.ids {
			if f, err := s.filesFor(sid); err == nil {
				mod := time.Now()
				if i, err := f.root.Stat("."); err == nil {
					mod = i.ModTime()
				}
				h.list = append(h.list, dirInfo{sid, mod})
			}
		}
		h.root, h.ids = false, nil
		if h.list == nil {
			h.list = []fs.FileInfo{}
		}
	}
	if len(h.list) == 0 {
		return s.status(id, fxEOF, "End of the folder")
	}
	n := min(len(h.list), sftpBatch)
	o := newOut(fxpName, id, true)
	o.u32(uint32(n))
	for _, i := range h.list[:n] {
		o.str(i.Name())
		o.str(longName(i))
		o.attrs(i)
	}
	h.list = h.list[n:]
	if len(h.list) == 0 {
		h.list = []fs.FileInfo{} // the next READDIR answers with the end
	}
	return s.send(o)
}

// longName is the "ls -l" line some clients show or read.
func longName(i fs.FileInfo) string {
	return fmt.Sprintf("%s 1 minecraft minecraft %8d %s %s", i.Mode().String(), max(i.Size(), 0), i.ModTime().Format("Jan _2 15:04"), i.Name())
}

func unixMode(m fs.FileMode) uint32 {
	v := uint32(m.Perm())
	switch {
	case m.IsDir():
		v |= syscall.S_IFDIR
	case m&fs.ModeSymlink != 0:
		v |= syscall.S_IFLNK
	case m.IsRegular():
		v |= syscall.S_IFREG
	case m&fs.ModeNamedPipe != 0:
		v |= syscall.S_IFIFO
	case m&fs.ModeSocket != 0:
		v |= syscall.S_IFSOCK
	case m&fs.ModeCharDevice != 0:
		v |= syscall.S_IFCHR
	case m&fs.ModeDevice != 0:
		v |= syscall.S_IFBLK
	}
	return v
}

// openNoLink opens a regular file that isn't a link. Checking the opened
// file is the same one Lstat saw stops a link swapped in between.
func openNoLink(f *ServerFiles, rel string) (*os.File, error) {
	before, err := f.root.Lstat(rel)
	if err != nil {
		return nil, err
	}
	if !before.Mode().IsRegular() {
		return nil, errors.New("That isn't a file BasaltOS can open")
	}
	h, i, err := f.openRegular(rel)
	if err != nil {
		return nil, err
	}
	if !os.SameFile(before, i) {
		h.Close()
		return nil, errors.New("That file changed while it was opened")
	}
	return h, nil
}

func (s *sftpSession) open(id uint32, raw string, flags uint32, _ fxAttrs) error {
	p, err := where(raw)
	if err != nil {
		return s.fail(id, err)
	}
	if p.server == "" || p.rel == "." {
		return s.status(id, fxPermissionDenied, "That's a folder")
	}
	f, err := s.filesFor(p.server)
	if err != nil {
		return s.fail(id, err)
	}
	if flags&(fxfWrite|fxfAppend|fxfCreat|fxfTrunc) == 0 {
		h, err := openNoLink(f, p.rel)
		if err != nil {
			return s.fail(id, err)
		}
		return s.sendHandle(id, &sftpHandle{server: p.server, rel: p.rel, file: h})
	}
	h, err := s.startUpload(f, p, flags)
	if err != nil {
		return s.fail(id, err)
	}
	return s.sendHandle(id, h)
}

// startUpload writes to a hidden file beside the target, which takes its
// place only when the client closes it. A dropped connection leaves the old
// file as it was.
func (s *sftpSession) startUpload(f *ServerFiles, p spath, flags uint32) (*sftpHandle, error) {
	if managed(p.rel) {
		return nil, errManaged
	}
	dir := path.Dir(p.rel)
	if d, err := f.root.Lstat(dir); err != nil || !d.IsDir() {
		return nil, fs.ErrNotExist
	}
	old, err := f.root.Lstat(p.rel)
	exists := err == nil
	switch {
	case exists && flags&fxfExcl != 0:
		return nil, errors.New("That file already exists")
	case exists && old.IsDir():
		return nil, errors.New("That's a folder")
	case !exists && flags&fxfCreat == 0:
		return nil, fs.ErrNotExist
	}
	if free := freeSpace(s.acc.dataDir()); free < 0 {
		return nil, errors.New("The disk is nearly full, so BasaltOS keeps the room for your worlds.")
	}
	tmp := path.Join(dir, tempPrefix+newID("sftp"))
	h, err := f.root.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	up := &sftpHandle{server: p.server, rel: p.rel, file: h, tmp: tmp, append: flags&fxfAppend != 0}
	fail := func(err error) (*sftpHandle, error) {
		h.Close()
		f.root.Remove(tmp)
		return nil, err
	}
	if err := f.own(h); err != nil {
		return fail(err)
	}
	// Writing on into a file that's there (a resumed upload, or an append)
	// starts from a copy of it.
	if exists && flags&fxfTrunc == 0 && old.Mode().IsRegular() {
		src, err := openNoLink(f, p.rel)
		if err != nil {
			return fail(err)
		}
		n, err := io.Copy(h, &spaceGuard{r: io.LimitReader(src, old.Size()), dir: s.acc.dataDir()})
		src.Close()
		if err != nil {
			return fail(err)
		}
		up.written = n
		_ = h.Chmod(old.Mode().Perm())
	}
	return up, nil
}

func (s *sftpSession) read(id uint32, hs string, off uint64, n uint32) error {
	h := s.handles[hs]
	if h == nil || h.file == nil || h.tmp != "" {
		return s.status(id, fxFailure, "That handle isn't open for reading")
	}
	if off > 1<<62 {
		return s.status(id, fxEOF, "End of the file")
	}
	b := make([]byte, min(int(n), sftpMaxData))
	got, err := h.file.ReadAt(b, int64(off))
	if got == 0 && err != nil {
		if errors.Is(err, io.EOF) {
			return s.status(id, fxEOF, "End of the file")
		}
		return s.fail(id, err)
	}
	o := newOut(fxpData, id, true)
	o.str(string(b[:got]))
	return s.send(o)
}

func (s *sftpSession) write(hs string, off uint64, data string) error {
	h := s.handles[hs]
	if h == nil || h.tmp == "" {
		return errors.New("That handle isn't open for writing")
	}
	if off > 1<<50 {
		return errors.New("That's past the end of any file BasaltOS keeps")
	}
	if h.written >= h.next {
		if freeSpace(s.acc.dataDir()) < 0 {
			return errors.New("The disk is nearly full, so this upload was stopped to leave room for your worlds.")
		}
		h.next = h.written + 64<<20
	}
	var err error
	if h.append {
		_, err = h.file.Seek(0, io.SeekEnd)
		if err == nil {
			_, err = h.file.WriteString(data)
		}
	} else {
		_, err = h.file.WriteAt([]byte(data), int64(off))
	}
	h.written += int64(len(data))
	return err
}

func (s *sftpSession) closeHandle(hs string) error {
	h := s.handles[hs]
	if h == nil {
		return errors.New("That handle isn't open")
	}
	delete(s.handles, hs)
	return s.release(h, true)
}

// release closes a handle. An upload takes the target's place only when
// keep is true and it was closed cleanly.
func (s *sftpSession) release(h *sftpHandle, keep bool) error {
	if h.file == nil {
		return nil
	}
	err := h.file.Close()
	if h.tmp == "" {
		return nil
	}
	f := s.files[h.server] // opened with the upload
	if f == nil {
		return errSFTPDenied
	}
	if _, denied := s.filesFor(h.server); denied != nil && err == nil {
		err = errSFTPDenied // they may not use this server any more
	}
	if keep && err == nil {
		if err = f.move(h.tmp, h.rel); err == nil {
			return nil
		}
	}
	f.root.Remove(h.tmp)
	return err
}

// setTimes sets a file's or folder's times. Anything else in the request,
// such as permissions, is left alone, since clients send it with every upload.
func setTimes(h *os.File, a fxAttrs) error {
	if a.flags&attrACModTime == 0 {
		return nil
	}
	tv := []syscall.Timeval{{Sec: int64(a.atime)}, {Sec: int64(a.mtime)}}
	return syscall.Futimes(int(h.Fd()), tv)
}

func (s *sftpSession) setstat(raw string, a fxAttrs) error {
	p, err := where(raw)
	if err != nil {
		return err
	}
	if p.server == "" {
		return errSFTPDenied
	}
	i, f, err := s.lstat(p)
	if err != nil {
		return err
	}
	if a.flags&attrSize != 0 {
		return errors.New("Change a file's size by uploading it again")
	}
	if a.flags&attrACModTime == 0 {
		return nil
	}
	if !i.IsDir() && !i.Mode().IsRegular() {
		return nil // never through a link
	}
	h, err := f.root.OpenFile(p.rel, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer h.Close()
	if now, err := h.Stat(); err != nil || !os.SameFile(i, now) {
		return errors.New("That changed while BasaltOS looked at it")
	}
	return setTimes(h, a)
}

func (s *sftpSession) fsetstat(hs string, a fxAttrs) error {
	h := s.handles[hs]
	if h == nil || h.file == nil {
		return errors.New("That handle isn't open")
	}
	if a.flags&attrSize != 0 {
		if h.tmp == "" {
			return errSFTPDenied
		}
		if a.size > 1<<50 {
			return errors.New("That's past the end of any file BasaltOS keeps")
		}
		if err := h.file.Truncate(int64(a.size)); err != nil {
			return err
		}
	}
	return setTimes(h.file, a)
}

func (s *sftpSession) remove(raw string, dir bool) error {
	p, err := where(raw)
	if err != nil {
		return err
	}
	if p.server == "" || p.rel == "." || managed(p.rel) {
		return errSFTPDenied
	}
	i, f, err := s.lstat(p)
	if err != nil {
		return err
	}
	if i.IsDir() != dir {
		if dir {
			return errors.New("That isn't a folder")
		}
		return errors.New("That's a folder. Remove it as a folder")
	}
	return f.root.Remove(p.rel) // a folder must be empty, as SFTP expects
}

func (s *sftpSession) mkdir(raw string) error {
	p, err := where(raw)
	if err != nil {
		return err
	}
	if p.server == "" || p.rel == "." {
		return errSFTPDenied
	}
	f, err := s.filesFor(p.server)
	if err != nil {
		return err
	}
	if err := f.root.Mkdir(p.rel, 0o755); err != nil {
		return err
	}
	h, err := f.root.Open(p.rel)
	if err != nil {
		return err
	}
	defer h.Close()
	return f.own(h)
}

// rename moves within one server. Plain SFTP refuses to replace what's
// there; the posix-rename extension, which clients use to finish uploads,
// replaces a file the way Linux does.
func (s *sftpSession) rename(rawFrom, rawTo string, replace bool) error {
	from, err := where(rawFrom)
	if err != nil {
		return err
	}
	to, err := where(rawTo)
	if err != nil {
		return err
	}
	if from.server == "" || to.server == "" || from.rel == "." || to.rel == "." || managed(from.rel) || managed(to.rel) {
		return errSFTPDenied
	}
	if from.server != to.server {
		return errors.New("Files can't move between servers. Download and upload them instead")
	}
	if strings.HasPrefix(to.rel+"/", from.rel+"/") {
		return errors.New("A folder can't go inside itself")
	}
	_, f, err := s.lstat(from)
	if err != nil {
		return err
	}
	if t, err := f.root.Lstat(to.rel); err == nil {
		if !replace {
			return errors.New("Something with that name is already there")
		}
		if t.IsDir() {
			return errors.New("A folder with that name is already there")
		}
	}
	return f.move(from.rel, to.rel)
}
