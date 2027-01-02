package main

import (
	"archive/zip"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// signedInApp has one installed server, "s", with an ordinary folder.
func signedInApp(t *testing.T) (*App, http.Handler, *http.Cookie, string) {
	t.Helper()
	a := testApp(t)
	a.store.update(func(s *Settings) {
		s.Servers = []*ServerConfig{{ID: "s", Name: "S", Kind: "paper", Version: "26.3", Java: 21, MemoryMB: 1024, Port: 25565, Installed: true}}
	})
	a.mgr = newManager(a.cfg, a.store)
	dir := a.cfg.serverDir("s")
	os.MkdirAll(filepath.Join(dir, "plugins"), 0o755)
	os.WriteFile(filepath.Join(dir, "server.jar"), []byte("jar"), 0o644)
	os.WriteFile(filepath.Join(dir, "server.properties"), []byte("#top\nmotd=hi\nserver-port=1\nlevel=x\n"), 0o644)
	w := call(a.routes(), "POST", "/api/setup", `{"code":"`+a.auth.code()+`","password":"longenough1"}`)
	return a, a.routes(), w.Result().Cookies()[0], dir
}

func TestNewPagesNeedSignIn(t *testing.T) {
	_, h, _, _ := signedInApp(t)
	for _, c := range []string{"GET /api/machine", "GET /api/servers/s/performance", "PUT /api/servers/s/settings", "GET /api/servers/s/listening",
		"PUT /api/servers/s/ports", "PUT /api/servers/s/internet", "PUT /api/servers/s/reach", "GET /api/update", "GET /api/backups", "PUT /api/backups/settings", "POST /api/backups/run", "POST /api/backups/s/20260101T000000.000Z/restore", "DELETE /api/backups/s/20260101T000000.000Z", "GET /api/backups/s/20260101T000000.000Z/download", "GET /api/backups/drives", "PUT /api/backups/drive", "POST /api/backups/drive/erase", "POST /api/backups/drive/copy", "GET /api/backups/drive/backups", "POST /api/backups/drive/m/s/20260101T000000.000Z/restore", "POST /api/backups/drive/m/restore-all", "POST /api/update/check", "POST /api/update/download", "POST /api/update/install", "PUT /api/update/test", "PUT /api/servers/s/relay-name", "PUT /api/servers/s/relay-proxy", "GET /api/servers/s/history", "GET /api/servers/s/addons", "GET /api/servers/s/addons/search", "POST /api/servers/s/addons/install",
		"POST /api/servers/s/addons/upload", "POST /api/servers/s/addons/delete", "GET /api/servers/s/addons/updates", "GET /api/servers/s/sessions", "POST /api/servers/s/addons/update", "GET /api/servers/s/files", "GET /api/servers/s/files/text",
		"PUT /api/servers/s/files/text", "GET /api/servers/s/files/download", "PUT /api/servers/s/files/upload", "POST /api/servers/s/files/folder",
		"POST /api/servers/s/files/rename", "DELETE /api/servers/s/files",
		"GET /api/wifi", "POST /api/wifi/join", "POST /api/wifi/forget", "POST /api/packs", "GET /api/servers/s/players", "PUT /api/servers/s/restarts", "PUT /api/servers/s/schedule", "POST /api/servers/s/version", "POST /api/servers/s/pack", "PUT /api/servers/s/bedrock", "GET /api/alerts", "PUT /api/alerts", "DELETE /api/alerts", "POST /api/alerts/test", "PUT /api/servers/s/cloud", "PUT /api/backups/cloud", "DELETE /api/backups/cloud", "POST /api/backups/cloud/upload", "GET /api/backups/cloud/key", "GET /api/backups/cloud/backups", "POST /api/backups/cloud/m/s/20260101-000000/restore", "POST /api/backups/cloud/m/restore-all", "DELETE /api/backups/cloud/m/s/20260101-000000", "POST /api/servers/s/players",
		"GET /api/tailscale", "POST /api/tailscale/join", "POST /api/tailscale/leave",
		"GET /api/people", "PUT /api/people/x", "DELETE /api/people/x", "POST /api/people/x/reset", "POST /api/invites", "DELETE /api/invites/x", "PUT /api/account",
		"POST /api/servers/s/files/unpack", "GET /api/servers/s/files/archive", "GET /api/servers/s/files/zip", "POST /api/servers/s/world", "POST /api/servers/s/copy",
		"GET /api/servers/s/game", "PUT /api/servers/s/game", "PUT /api/servers/s/icon", "DELETE /api/servers/s/icon",
		"POST /api/servers/s/files/move", "POST /api/servers/s/files/copy", "POST /api/servers/s/files/delete", "POST /api/servers/s/files/zip", "PUT /api/wifi/roam", "GET /api/checklist", "PUT /api/checklist", "GET /api/sftp", "PUT /api/sftp", "GET /api/account/keys", "POST /api/account/keys", "DELETE /api/account/keys",
		"PUT /api/servers/s/map", "POST /api/servers/s/prepare", "PUT /api/servers/s/sleep", "POST /api/servers/s/map/accept", "PUT /api/servers/s/map/router", "PUT /api/servers/s/map/port", "PUT /api/servers/s/voice", "PUT /api/servers/s/voice/port",
		"POST /api/account/two-factor/begin", "POST /api/account/two-factor/confirm", "POST /api/account/two-factor/recovery", "POST /api/account/two-factor/off", "DELETE /api/people/x/two-factor"} {
		m, p, _ := strings.Cut(c, " ")
		if w := call(h, m, p, "{}"); w.Code != 401 {
			t.Errorf("%s: got %d, want 401", c, w.Code)
		}
	}
}

// Everything a malicious plugin could set up to reach files outside its own
// folder through the control service, which runs as root.
func TestFilesCannotLeaveTheFolder(t *testing.T) {
	a, h, ck, dir := signedInApp(t)
	secret := filepath.Join(a.cfg.DataDir, "system", "state.json")
	before, _ := os.ReadFile(secret)
	os.Symlink(secret, filepath.Join(dir, "link"))
	os.Symlink(filepath.Dir(secret), filepath.Join(dir, "dirlink"))
	os.Symlink("../../system/state.json", filepath.Join(dir, "rel"))
	syscall.Mkfifo(filepath.Join(dir, "pipe"), 0o644)

	for _, p := range []string{"link", "dirlink/state.json", "rel", "../../system/state.json", "/../../system/state.json", "plugins/../../../system/state.json", "pipe"} {
		q := "?path=" + url.QueryEscape(p)
		if w := call(h, "GET", "/api/servers/s/files/text"+q, "", ck); w.Code == 200 {
			t.Errorf("read %s: %s", p, w.Body)
		}
		if w := call(h, "GET", "/api/servers/s/files/download"+q, "", ck); w.Code == 200 {
			t.Errorf("downloaded %s", p)
		}
		call(h, "PUT", "/api/servers/s/files/upload"+q+"&replace=1", "evil", ck)
		call(h, "PUT", "/api/servers/s/files/text"+q, `{"text":"evil"}`, ck)
	}
	if w := call(h, "GET", "/api/servers/s/files?path=dirlink", "", ck); w.Code == 200 {
		t.Error("listed a folder outside")
	}
	call(h, "PUT", "/api/servers/s/files/upload?path=dirlink/new", "evil", ck)
	call(h, "POST", "/api/servers/s/files/folder?path=dirlink/newdir", "", ck)
	call(h, "POST", "/api/servers/s/files/rename?path=server.properties", `{"to":"dirlink/state.json"}`, ck)
	call(h, "DELETE", "/api/servers/s/files?path=dirlink/state.json", "", ck)
	// Deleting a link must delete the link, not what it points to.
	os.Symlink(filepath.Dir(secret), filepath.Join(dir, "plugins", "deep"))
	call(h, "DELETE", "/api/servers/s/files?path=plugins", "", ck)
	if after, err := os.ReadFile(secret); err != nil || string(after) != string(before) {
		t.Fatal("a file outside the folder was changed")
	}
	if l, _ := os.ReadDir(filepath.Dir(secret)); len(l) != 1 {
		t.Error("something was created outside the folder:", l)
	}
	if _, err := os.Stat(filepath.Join(dir, "plugins")); err == nil {
		t.Error("the folder itself was not deleted")
	}
}

func TestEditing(t *testing.T) {
	_, h, ck, _ := signedInApp(t)
	put := func(p, body string) int { return call(h, "PUT", "/api/servers/s/files/text?path="+p, body, ck).Code }
	if c := put("server.properties", `{"text":"x","modified":5}`); c != 409 {
		t.Errorf("overwrote a file that changed meanwhile: %d", c)
	}
	if c := put("new.yml", `{"text":"a: 1"}`); c != 200 {
		t.Errorf("new file: %d", c)
	}
	if c := put("new.yml", `{"text":"b: 2"}`); c != 409 {
		t.Errorf("a new file replaced an old one: %d", c)
	}
	for _, p := range []string{"server.jar", "eula.txt", "./server.jar", "plugins/../server.jar"} {
		if c := put(p, `{"text":"x"}`); c == 200 {
			t.Errorf("changed %s", p)
		}
		if w := call(h, "DELETE", "/api/servers/s/files?path="+p, "", ck); w.Code == 200 {
			t.Errorf("deleted %s", p)
		}
	}
	if w := call(h, "DELETE", "/api/servers/s/files?path=", "", ck); w.Code == 200 {
		t.Error("deleted the whole folder")
	}
}

func TestPortIsWrittenAndTheRestKept(t *testing.T) {
	a, _, _, dir := signedInApp(t)
	if err := a.mgr.syncPort(a.store.server("s")); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "server.properties")); string(b) != "#top\nmotd=hi\nserver-port=25565\nlevel=x\n" {
		t.Errorf("%q", b)
	}
}

func jarWith(t *testing.T, name, content string) *os.File {
	t.Helper()
	f, _ := os.Create(filepath.Join(t.TempDir(), "x.jar"))
	z := zip.NewWriter(f)
	e, _ := z.Create(name)
	e.Write([]byte(content))
	z.Close()
	t.Cleanup(func() { f.Close() })
	return f
}

func TestAddons(t *testing.T) {
	a, _, _, dir := signedInApp(t)
	srv := func() *ServerConfig { return a.store.server("s") }
	if err := a.mgr.addAddon(srv(), "Mod.jar", jarWith(t, "fabric.mod.json", `{"name":"M","version":"1"}`), ""); err == nil || !strings.Contains(err.Error(), "Fabric") {
		t.Error("a Fabric mod was accepted on Paper:", err)
	}
	if err := a.mgr.addAddon(srv(), "../evil.jar", jarWith(t, "plugin.yml", "name: X"), ""); err == nil {
		t.Error("a path was accepted as a name")
	}
	if err := a.mgr.addAddon(srv(), "Map-1.jar", jarWith(t, "plugin.yml", "name: 'Map'\nversion: 1.0\n"), "proj1234"); err != nil {
		t.Fatal(err)
	}
	if err := a.mgr.changeAddon(srv(), "Map-1.jar", "disable"); err != nil {
		t.Fatal(err)
	}
	l, _ := a.mgr.addons(srv())
	if len(l) != 1 || l[0].Enabled || l[0].Name != "Map" || l[0].Version != "1.0" {
		t.Fatalf("%+v", l)
	}
	if err := a.mgr.addAddon(srv(), "Map-2.jar", jarWith(t, "plugin.yml", "name: Map\nversion: 2.0\n"), "proj1234"); err != nil {
		t.Fatal(err)
	}
	if l, _ := a.mgr.addons(srv()); len(l) != 1 || l[0].File != "Map-2.jar" || !a.mgr.installedProjects(srv())["proj1234"] {
		t.Errorf("an update must replace the old version: %+v", l)
	}
	os.Remove(filepath.Join(dir, "plugins", "Map-2.jar"))
	if a.mgr.installedProjects(srv())["proj1234"] {
		t.Error("a deleted plugin still counts as installed")
	}
}

func TestPortRules(t *testing.T) {
	cfg := Config{Listen: ":80"}
	all := []*ServerConfig{{ID: "a", Name: "A", Port: 25565, Ports: []PortRule{{Proto: "tcp", Port: 8123, To: 8123}}}, {ID: "b", Name: "B", Port: 25566}}
	ok := func(r ...PortRule) error { return checkRules(cfg, all, "b", r) }
	for name, r := range map[string][]PortRule{
		"web page": {{Proto: "tcp", Port: 80}}, "game port": {{Proto: "tcp", Port: 25565}}, "own game port": {{Proto: "udp", Port: 25566}},
		"other's extra": {{Proto: "both", Port: 8123}}, "twice": {{Proto: "tcp", Port: 9000}, {Proto: "both", Port: 9000}},
		"range": {{Proto: "tcp", Port: 70000}}, "injection": {{Proto: "tcp dport 1 accept", Port: 9000}}, "redirect to system": {{Proto: "tcp", Port: 9000, To: 80}},
	} {
		if ok(r...) == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	if err := ok(PortRule{Proto: "udp", Port: 8123}, PortRule{Proto: "tcp", Port: 8124, To: 8123}); err != nil {
		t.Error(err)
	}
}

func TestFirewallIsValid(t *testing.T) {
	servers := []*ServerConfig{{Port: 25565, Ports: []PortRule{{Proto: "both", Port: 24454, To: 24454}, {Proto: "tcp", Port: 8124, To: 8123}}}}
	rules := firewallRules(Config{Listen: ":80", TLS: ":443"}, servers, firewallExtras{gameUID: 999, tailscale: true})
	for _, want := range []string{"tcp dport { 80, 443, 24454, 25565 } accept", "udp dport { 24454, 25565, 41641 } accept", "tcp dport 8124 redirect to :8123", "policy drop",
		"meta skuid 999 tcp dport { 80, 443, 2222 } fib daddr type local reject with tcp reset"} {
		if !strings.Contains(rules, want) {
			t.Errorf("missing %q in\n%s", want, rules)
		}
	}
	plain := firewallRules(Config{Listen: ":80"}, servers, firewallExtras{gameUID: -1})
	if strings.Contains(plain, "41641") || strings.Contains(plain, "skuid") {
		t.Errorf("Tailscale's port or the game account rule without a reason:\n%s", plain)
	}
	if nft, err := exec.LookPath("nft"); err == nil && os.Getuid() == 0 && !testing.Short() {
		c := exec.Command(nft, "-c", "-f", "-")
		c.Stdin = strings.NewReader(rules)
		if out, err := c.CombinedOutput(); err != nil {
			t.Errorf("nft refuses the rules: %s", out)
		}
	}
}

func TestParseSocket(t *testing.T) {
	for _, c := range []struct {
		table, local, state string
		ok                  bool
		port                int
	}{{"tcp6", "00000000000000000000000000000000:1FBB", "0A", true, 8123}, {"tcp", "0100007F:1FBB", "0A", false, 0},
		{"tcp6", "0000000000000000FFFF00000100007F:1FBB", "0A", false, 0}, {"tcp", "00000000:1FBB", "01", false, 0},
		{"udp6", "00000000000000000000000000000000:5F86", "07", true, 24454}, {"udp", "00000000:C350", "07", false, 0}} {
		if l, ok := parseSocket(c.table, c.local, c.state); ok != c.ok || ok && l.Port != c.port {
			t.Errorf("%+v gave %+v %v", c, l, ok)
		}
	}
}

func TestTickAnswerIsHidden(t *testing.T) {
	l := newLive("x")
	if l.takeTick("[INFO]: The game is running normally") {
		t.Error("hid a line nobody asked for")
	}
	l.tickAsked = time.Now()
	for _, s := range []string{"[10:00:00 INFO]: The game is running normally", "[10:00:00 INFO]: Target tick rate: 20.0 per second.",
		"Average time per tick: 62.5ms (Target: 50.0ms)", "Percentiles: P50: 2.1ms P95: 80.9ms P99: 91.0ms, sample: 100"} {
		if !l.takeTick(s) {
			t.Errorf("showed %q", s)
		}
	}
	if l.tick == nil || l.tick.TPS != 16 || l.tick.P95 != 80.9 || l.takeTick("[INFO]: Alex joined the game") {
		t.Errorf("%+v", l.tick)
	}
}

func TestConsoleViewFits(t *testing.T) {
	st := ConsoleStatus{Screen: "s", Servers: []ServerView{{ID: "s", Name: "S", Status: Running}, {ID: "b"}}}
	for i := 0; i < 200; i++ {
		st.Lines = append(st.Lines, strings.Repeat("long line ", i%40))
	}
	for _, size := range [][2]int{{80, 25}, {160, 50}, {40, 10}} {
		lines := strings.Split(renderConsole(st, size[0], size[1], "", ""), "\r\n")
		if len(lines) > size[1]-1 {
			t.Errorf("%v: %d lines", size, len(lines))
		}
		for _, l := range lines {
			if n := len([]rune(ansi.ReplaceAllString(l, ""))); n > size[0]+size[0] {
				t.Errorf("%v: line is %d wide", size, n)
			}
		}
	}
}
