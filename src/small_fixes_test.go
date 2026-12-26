package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// The Files tab lists through os.Root: a link shows as nothing to follow,
// a pipe is left out, and a subfolder lists its own files.
func TestListShowsFilesAndSkipsLinksAndPipes(t *testing.T) {
	cfg := Config{DataDir: t.TempDir()}
	dir := filepath.Join(cfg.DataDir, "servers", "s")
	os.MkdirAll(filepath.Join(dir, "plugins", "deep"), 0o755)
	os.WriteFile(filepath.Join(dir, "server.properties"), []byte("motd=hi\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "plugins", "a.jar"), []byte("jar"), 0o644)
	os.Symlink("/etc", filepath.Join(dir, "plugins", "sneaky"))
	if err := syscall.Mkfifo(filepath.Join(dir, "plugins", "pipe"), 0o644); err != nil {
		t.Fatal(err)
	}
	f, err := openFiles(cfg, "s")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ path, want string }{
		{".", "[plugins/ server.properties]"},
		{"plugins", "[deep/ a.jar]"},
		{"plugins/deep", "[]"},
	} {
		list, err := f.list(c.path)
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, e := range list {
			n := e.Name
			if e.Dir {
				n += "/"
			}
			names = append(names, n)
		}
		if got := fmt.Sprint(names); got != c.want && !(c.want == "[]" && len(names) == 0) {
			t.Errorf("%s lists %s, want %s", c.path, got, c.want)
		}
	}
}

func TestConsoleKeepsTheLastThousandLines(t *testing.T) {
	l := &Live{subs: map[chan string]struct{}{}}
	for i := 0; i < 3*keepLines+7; i++ {
		l.addLine(fmt.Sprint(i))
		if len(l.lines) > keepLines+keepLines/4 {
			t.Fatalf("holding %d lines", len(l.lines))
		}
	}
	back, _ := l.subscribe()
	if len(back) != keepLines || back[0] != fmt.Sprint(2*keepLines+7) || back[len(back)-1] != fmt.Sprint(3*keepLines+6) {
		t.Errorf("backlog of %d lines, %s to %s", len(back), back[0], back[len(back)-1])
	}
	if got := l.tail(5); len(got) != 5 || got[4] != fmt.Sprint(3*keepLines+6) {
		t.Errorf("last lines %v", got)
	}
}

func TestServerName(t *testing.T) {
	for in, want := range map[string]string{"  Friday survival ": "Friday survival", "Ünïcødé 🧱": "Ünïcødé 🧱"} {
		if got, ok := serverName(in); !ok || got != want {
			t.Errorf("serverName(%q) = %q, %v", in, got, ok)
		}
	}
	for _, in := range []string{"", "   ", "line\nbreak", "tab\there", strings.Repeat("a", 41)} {
		if _, ok := serverName(in); ok {
			t.Errorf("serverName(%q) was accepted", in)
		}
	}
}
