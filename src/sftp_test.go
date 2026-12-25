package main

import (
	"encoding/binary"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// fakeAccess gives a session one server, until the test takes it away.
type fakeAccess struct {
	a       *App
	mu      sync.Mutex
	ids     []string
	allowed bool
}

func (f *fakeAccess) servers() ([]string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.ids...), f.allowed
}

func (f *fakeAccess) open(id string) (*ServerFiles, error) {
	ids, _ := f.servers()
	for _, x := range ids {
		if x == id {
			return openFiles(f.a.cfg, id)
		}
	}
	return nil, errSFTPDenied
}

func (f *fakeAccess) dataDir() string { return f.a.cfg.DataDir }

// sftpClient speaks just enough SFTP to test the server.
type sftpClient struct {
	t    *testing.T
	in   io.Reader
	out  io.Writer
	id   uint32
	done chan error
}

func newSFTPClient(t *testing.T, acc sftpAccess) *sftpClient {
	t.Helper()
	sr, cw := io.Pipe()
	cr, sw := io.Pipe()
	c := &sftpClient{t: t, in: cr, out: cw, done: make(chan error, 1)}
	go func() {
		err := serveSFTP(acc, sr, sw)
		sw.CloseWithError(io.EOF)
		c.done <- err
	}()
	t.Cleanup(func() { cw.Close() })
	c.hello()
	return c
}

func (c *sftpClient) hello() {
	t := c.t
	t.Helper()
	c.send(fxpInit, nil, false, u32b(3))
	typ, body := c.recv()
	if typ != fxpVersion || binary.BigEndian.Uint32(body) != 3 {
		t.Fatalf("version: %d %v", typ, body)
	}
}

func u32b(v uint32) []byte { return binary.BigEndian.AppendUint32(nil, v) }
func u64b(v uint64) []byte { return binary.BigEndian.AppendUint64(nil, v) }
func strb(s string) []byte { return append(u32b(uint32(len(s))), s...) }

func (c *sftpClient) send(typ byte, _ []byte, withID bool, parts ...[]byte) uint32 {
	c.id++
	body := []byte{typ}
	if withID {
		body = append(body, u32b(c.id)...)
	}
	for _, p := range parts {
		body = append(body, p...)
	}
	if _, err := c.out.Write(append(u32b(uint32(len(body))), body...)); err != nil {
		c.t.Fatal(err)
	}
	return c.id
}

func (c *sftpClient) recv() (byte, []byte) {
	var n [4]byte
	if _, err := io.ReadFull(c.in, n[:]); err != nil {
		c.t.Fatal(err)
	}
	b := make([]byte, binary.BigEndian.Uint32(n[:]))
	if _, err := io.ReadFull(c.in, b); err != nil {
		c.t.Fatal(err)
	}
	return b[0], b[1:]
}

// call sends a request and returns the reply after its ID.
func (c *sftpClient) call(typ byte, parts ...[]byte) (byte, *buf) {
	c.t.Helper()
	id := c.send(typ, nil, true, parts...)
	rt, body := c.recv()
	r := &buf{b: body}
	if got := r.u32(); got != id {
		c.t.Fatalf("reply for %d, want %d", got, id)
	}
	return rt, r
}

func (c *sftpClient) status(typ byte, parts ...[]byte) uint32 {
	c.t.Helper()
	rt, r := c.call(typ, parts...)
	if rt != fxpStatus {
		c.t.Fatalf("got packet %d, want a status", rt)
	}
	return r.u32()
}

func (c *sftpClient) handle(typ byte, parts ...[]byte) string {
	c.t.Helper()
	rt, r := c.call(typ, parts...)
	if rt != fxpHandle {
		code := r.u32()
		c.t.Fatalf("got packet %d (status %d: %s), want a handle", rt, code, r.str())
	}
	return r.str()
}

func (c *sftpClient) list(p string) map[string]uint32 {
	c.t.Helper()
	h := c.handle(fxpOpendir, strb(p))
	out := map[string]uint32{}
	for {
		rt, r := c.call(fxpReaddir, strb(h))
		if rt == fxpStatus {
			if code := r.u32(); code != fxEOF {
				c.t.Fatalf("readdir %s: status %d", p, code)
			}
			break
		}
		n := r.u32()
		for i := uint32(0); i < n; i++ {
			name := r.str()
			r.str()
			a := r.attrs()
			out[name] = a.perm
		}
	}
	c.status(fxpClose, strb(h))
	return out
}

func (c *sftpClient) get(p string) (string, uint32) {
	c.t.Helper()
	rt, r := c.call(fxpOpen, strb(p), u32b(fxfRead), u32b(0))
	if rt == fxpStatus {
		return "", r.u32()
	}
	h := r.str()
	var got strings.Builder
	for off := uint64(0); ; {
		rt, r := c.call(fxpRead, strb(h), u64b(off), u32b(32768))
		if rt == fxpStatus {
			break
		}
		d := r.str()
		got.WriteString(d)
		off += uint64(len(d))
	}
	c.status(fxpClose, strb(h))
	return got.String(), fxOK
}

func (c *sftpClient) put(p string, flags uint32, chunks ...string) uint32 {
	c.t.Helper()
	rt, r := c.call(fxpOpen, strb(p), u32b(flags), u32b(0))
	if rt == fxpStatus {
		return r.u32()
	}
	h := r.str()
	off := uint64(0)
	for _, ch := range chunks {
		if code := c.status(fxpWrite, strb(h), u64b(off), strb(ch)); code != fxOK {
			return code
		}
		off += uint64(len(ch))
	}
	return c.status(fxpClose, strb(h))
}

func noTempFiles(t *testing.T, dir string) {
	t.Helper()
	filepath.Walk(dir, func(p string, i os.FileInfo, err error) error {
		if err == nil && strings.HasPrefix(i.Name(), tempPrefix) && i.Name() != ".basalt-upload-x" {
			t.Errorf("left behind: %s", p)
		}
		return nil
	})
}

func TestSFTPFiles(t *testing.T) {
	a := backupRig(t)
	dir := a.cfg.serverDir("s")
	acc := &fakeAccess{a: a, ids: []string{"s"}, allowed: true}
	c := newSFTPClient(t, acc)

	if rt, r := c.call(fxpRealpath, strb(".")); rt != fxpName || r.u32() != 1 || r.str() != "/" {
		t.Fatal("realpath . isn't /")
	}
	if rt, r := c.call(fxpRealpath, strb("/s/../../../etc")); rt != fxpName || (func() string { r.u32(); return r.str() })() != "/etc" {
		t.Fatal("realpath climbs above /")
	}
	if l := c.list("/"); len(l) != 1 || l["s"]&0o170000 != 0o040000 {
		t.Fatalf("/ lists %v", l)
	}
	l := c.list("/s")
	if _, ok := l[".basalt-upload-x"]; ok {
		t.Error("BasaltOS's temp file is listed")
	}
	if l["world"]&0o170000 != 0o040000 || l["eula.txt"]&0o170000 != 0o100000 {
		t.Errorf("listing of /s: %v", l)
	}
	if p := c.list("/s/plugins"); p["passwd"]&0o170000 != 0o120000 {
		t.Errorf("the link isn't shown as a link: %o", p["passwd"])
	}

	if got, _ := c.get("/s/world/level.dat"); got != "level" {
		t.Errorf("read %q", got)
	}
	if got, _ := c.get("s/world/region/r.0.0.mca"); len(got) != 5000 { // relative to /
		t.Errorf("read %d bytes", len(got))
	}
	// Links aren't followed, and other servers or places aren't there.
	for _, p := range []string{"/s/plugins/passwd", "/s/world/pipe", "/etc/passwd", "/s/../../etc/passwd", "/other/x", "/s/.basalt-upload-x"} {
		if got, code := c.get(p); code == fxOK {
			t.Errorf("%s was read: %q", p, got)
		}
	}

	// An upload lands only when closed.
	if code := c.put("/s/config/new.txt", fxfWrite|fxfCreat|fxfTrunc, "hello ", "world"); code != fxOK {
		t.Fatalf("upload: %d", code)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "config", "new.txt")); string(b) != "hello world" {
		t.Errorf("uploaded %q", b)
	}
	// Writing on without truncating continues the file, as a resumed upload does.
	if code := c.put("/s/config/new.txt", fxfWrite|fxfAppend, "!"); code != fxOK {
		t.Fatalf("append: %d", code)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "config", "new.txt")); string(b) != "hello world!" {
		t.Errorf("appended %q", b)
	}
	// Replacing a link replaces the link, never what it points at.
	if code := c.put("/s/plugins/passwd", fxfWrite|fxfCreat|fxfTrunc, "x"); code != fxOK {
		t.Fatalf("upload over a link: %d", code)
	}
	if i, err := os.Lstat(filepath.Join(dir, "plugins", "passwd")); err != nil || !i.Mode().IsRegular() {
		t.Errorf("the link is still there: %v %v", i, err)
	}

	for _, p := range []string{"/s/eula.txt", "/s/server.jar", "/s", "/", "/s/nofolder/x.txt", "/other/x.txt", "/s/.basalt-x"} {
		if code := c.put(p, fxfWrite|fxfCreat|fxfTrunc, "x"); code == fxOK {
			t.Errorf("wrote %s", p)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "eula.txt")); string(b) != "eula=true" {
		t.Error("eula.txt changed")
	}
	if code := c.put("/s/config/new.txt", fxfWrite|fxfCreat|fxfExcl, "x"); code == fxOK {
		t.Error("an exclusive create replaced a file")
	}

	// Folders, removing and renaming.
	if code := c.status(fxpMkdir, strb("/s/maps"), u32b(0)); code != fxOK {
		t.Fatalf("mkdir: %d", code)
	}
	if code := c.status(fxpRename, strb("/s/config/new.txt"), strb("/s/maps/new.txt")); code != fxOK {
		t.Fatalf("rename: %d", code)
	}
	c.put("/s/maps/other.txt", fxfWrite|fxfCreat|fxfTrunc, "other")
	if code := c.status(fxpRename, strb("/s/maps/other.txt"), strb("/s/maps/new.txt")); code == fxOK {
		t.Error("plain rename replaced a file")
	}
	if code := c.status(fxpExtended, strb("posix-rename@openssh.com"), strb("/s/maps/other.txt"), strb("/s/maps/new.txt")); code != fxOK {
		t.Fatalf("posix-rename: %d", code)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "maps", "new.txt")); string(b) != "other" {
		t.Errorf("after posix-rename: %q", b)
	}
	for _, try := range [][2]string{{"/s/server.jar", "/s/x.jar"}, {"/s/maps/new.txt", "/s/eula.txt"}, {"/s/maps", "/s/maps/inner"}, {"/s/maps/new.txt", "/other/new.txt"}} {
		if code := c.status(fxpRename, strb(try[0]), strb(try[1])); code == fxOK {
			t.Errorf("renamed %s to %s", try[0], try[1])
		}
	}
	if code := c.status(fxpRmdir, strb("/s/maps")); code == fxOK {
		t.Error("removed a folder that isn't empty")
	}
	if code := c.status(fxpRemove, strb("/s/maps/new.txt")); code != fxOK {
		t.Fatalf("remove: %d", code)
	}
	if code := c.status(fxpRmdir, strb("/s/maps")); code != fxOK {
		t.Fatalf("rmdir: %d", code)
	}
	for _, p := range []string{"/s/server.jar", "/s/eula.txt", "/s", "/s/world"} {
		if code := c.status(fxpRemove, strb(p)); code == fxOK {
			t.Errorf("removed %s", p)
		}
	}
	if code := c.status(fxpSymlink, strb("/s/l"), strb("/etc")); code != fxOpUnsupported {
		t.Errorf("symlink: %d", code)
	}
	// Setting times works; permissions are left alone without failing.
	if code := c.status(fxpSetstat, strb("/s/logs/latest.log"), u32b(attrACModTime|attrPermissions), u32b(0o777), u32b(1000), u32b(2000)); code != fxOK {
		t.Fatalf("setstat: %d", code)
	}
	if i, _ := os.Stat(filepath.Join(dir, "logs", "latest.log")); i.ModTime().Unix() != 2000 || i.Mode().Perm() == 0o777 {
		t.Errorf("after setstat: %v %v", i.ModTime().Unix(), i.Mode())
	}
	noTempFiles(t, dir)
}

// A connection that drops mid-upload leaves the old file whole.
func TestSFTPDroppedUpload(t *testing.T) {
	a := backupRig(t)
	dir := a.cfg.serverDir("s")
	acc := &fakeAccess{a: a, ids: []string{"s"}, allowed: true}
	c := newSFTPClient(t, acc)
	h := c.handle(fxpOpen, strb("/s/server.properties"), u32b(fxfWrite|fxfCreat|fxfTrunc), u32b(0))
	if code := c.status(fxpWrite, strb(h), u64b(0), strb("half a file")); code != fxOK {
		t.Fatal(code)
	}
	c.out.(io.Closer).Close()
	<-c.done
	if b, _ := os.ReadFile(filepath.Join(dir, "server.properties")); string(b) != "server-port=25565\n" {
		t.Errorf("after a dropped upload: %q", b)
	}
	noTempFiles(t, dir)
}

// Taking a server away, or SFTP itself, applies to the very next request.
func TestSFTPAccessChanges(t *testing.T) {
	a := backupRig(t)
	acc := &fakeAccess{a: a, ids: []string{"s"}, allowed: true}
	c := newSFTPClient(t, acc)
	if got, _ := c.get("/s/eula.txt"); got != "eula=true" {
		t.Fatal(got)
	}
	acc.mu.Lock()
	acc.ids = nil
	acc.mu.Unlock()
	if _, code := c.get("/s/eula.txt"); code != fxNoSuchFile {
		t.Errorf("after losing the server: %d", code)
	}
	if l := c.list("/"); len(l) != 0 {
		t.Errorf("/ still lists %v", l)
	}
	acc.mu.Lock()
	acc.allowed = false
	acc.mu.Unlock()
	c.send(fxpStat, nil, true, strb("/"))
	if err := <-c.done; err == nil {
		t.Error("the session went on after SFTP was taken away")
	}
}

func TestSFTPBadPackets(t *testing.T) {
	a := backupRig(t)
	acc := &fakeAccess{a: a, ids: []string{"s"}, allowed: true}
	for _, raw := range [][]byte{
		u32b(0),                     // empty
		u32b(sftpMaxPacket + 1),     // too big
		append(u32b(2), fxpStat, 0), // too short for an ID
	} {
		r, w := io.Pipe()
		done := make(chan error, 1)
		go func() { done <- serveSFTP(acc, r, io.Discard) }()
		w.Write(raw)
		w.Close()
		if err := <-done; err == nil || errors.Is(err, io.EOF) {
			t.Errorf("%v: %v", raw, err)
		}
	}
	// A string longer than the packet is a bad message, not a crash.
	c := newSFTPClient(t, acc)
	if code := c.status(fxpStat, u32b(1000), []byte("abc")); code != fxBadMessage {
		t.Errorf("long string: %d", code)
	}
}

func FuzzSFTPPacket(f *testing.F) {
	f.Add([]byte{fxpStat, 0, 0, 0, 1, 0, 0, 0, 1, '/'})
	f.Add([]byte{fxpOpen, 0, 0, 0, 1, 0, 0, 0, 2, '/', 's', 0, 0, 0, 1, 0x80, 0, 0, 0, 0, 0, 0, 9})
	f.Fuzz(func(t *testing.T, pkt []byte) {
		if len(pkt) == 0 || len(pkt) > 4096 {
			return
		}
		s := &sftpSession{acc: &fakeAccess{allowed: true}, out: io.Discard, handles: map[string]*sftpHandle{}, files: map[string]*ServerFiles{}}
		_ = s.handle(pkt)
	})
}
