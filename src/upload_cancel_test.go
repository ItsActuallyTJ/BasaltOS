package main

import (
	"errors"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// cutOff gives some bytes, then fails as a cancelled upload's body does.
type cutOff struct{ left int }

func (c *cutOff) Read(p []byte) (int, error) {
	if c.left <= 0 {
		return 0, errors.New("connection reset by peer")
	}
	n := min(len(p), c.left)
	for i := range p[:n] {
		p[i] = 'x'
	}
	c.left -= n
	return n, nil
}

func leftovers(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	filepath.Walk(dir, func(p string, i os.FileInfo, err error) error {
		if err == nil && strings.HasPrefix(i.Name(), tempPrefix) {
			out = append(out, p)
		}
		return nil
	})
	return out
}

// A cancelled upload leaves nothing behind: no half file under its name, and
// no temporary file either.
func TestCancelledUploadsLeaveNothing(t *testing.T) {
	a, h, ck, _ := signedInApp(t)
	dir := a.cfg.serverDir("s")

	r := httptest.NewRequest("PUT", "/api/servers/s/files/upload?path=big.zip", &cutOff{left: 1 << 20})
	r.Header.Set("X-Basalt", "1")
	r.AddCookie(ck)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code == 200 {
		t.Errorf("a cut-off upload was accepted")
	}
	if _, err := os.Stat(filepath.Join(dir, "big.zip")); err == nil {
		t.Errorf("a half file was left under its name")
	}
	if l := leftovers(t, dir); len(l) > 0 {
		t.Errorf("temporary files left: %v", l)
	}

	// A modpack and a plugin upload clean up the same way.
	before, _ := os.ReadDir(filepath.Join(a.cfg.DataDir, "system", "packs"))
	if _, err := a.mgr.packs.add(&cutOff{left: 1 << 20}, "pack.zip"); err == nil {
		t.Errorf("a cut-off modpack was accepted")
	}
	after, _ := os.ReadDir(filepath.Join(a.cfg.DataDir, "system", "packs"))
	if len(after) != len(before) {
		t.Errorf("a cut-off modpack left a file")
	}
	r = httptest.NewRequest("POST", "/api/servers/s/addons/upload?name=x.jar", io.MultiReader(&cutOff{left: 4096}))
	r.Header.Set("X-Basalt", "1")
	r.AddCookie(ck)
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code == 200 {
		t.Errorf("a cut-off plugin was accepted")
	}
	for _, sub := range []string{"plugins", "mods"} {
		if _, err := os.Stat(filepath.Join(dir, sub, "x.jar")); err == nil {
			t.Errorf("a cut-off plugin was installed in %s", sub)
		}
	}
}
