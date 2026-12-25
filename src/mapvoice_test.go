package main

import (
	"bytes"
	"crypto/sha512"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// fakeBuild is one version of a project, as Modrinth lists it.
type fakeBuild struct {
	loaders []string
	file    string // its name on the fake CDN
	name    string // its file name
	deps    []string
	badHash bool
}

// fakeMapVoiceModrinth answers like Modrinth: a project's builds for the loaders
// asked for, in the order given, and their jars with a SHA-512 each.
func fakeMapVoiceModrinth(t *testing.T, builds map[string][]fakeBuild, jars map[string][]byte) {
	t.Helper()
	old, oldDefault := httpClient.Transport, http.DefaultTransport
	t.Cleanup(func() { httpClient.Transport, http.DefaultTransport = old, oldDefault })
	fake := roundTrip(func(r *http.Request) (*http.Response, error) {
		var body []byte
		switch {
		case r.URL.Host == "api.modrinth.com" && strings.HasPrefix(r.URL.Path, "/v2/project/") && strings.HasSuffix(r.URL.Path, "/version"):
			p := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v2/project/"), "/version")
			var asked []string
			json.Unmarshal([]byte(r.URL.Query().Get("loaders")), &asked)
			out := []map[string]any{}
			for _, b := range builds[p] {
				if !slices.ContainsFunc(b.loaders, func(l string) bool { return slices.Contains(asked, l) }) {
					continue
				}
				sum := sha512.Sum512(jars[b.file])
				hash := hex.EncodeToString(sum[:])
				if b.badHash {
					hash = strings.Repeat("0", 128)
				}
				d := []map[string]string{}
				for _, dep := range b.deps {
					d = append(d, map[string]string{"project_id": dep, "dependency_type": "required"})
				}
				out = append(out, map[string]any{"version_type": "release", "loaders": b.loaders, "dependencies": d,
					"files": []map[string]any{{"url": "https://cdn.modrinth.com/data" + b.file, "filename": b.name, "primary": true, "hashes": map[string]string{"sha512": hash}}}})
			}
			body, _ = json.Marshal(out)
		case r.URL.Host == "cdn.modrinth.com":
			body = jars[strings.TrimPrefix(r.URL.Path, "/data")]
		default:
			return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader("")), Header: http.Header{}}, nil
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(body)), Header: http.Header{}, ContentLength: int64(len(body)), Request: r}, nil
	})
	httpClient.Transport, http.DefaultTransport = fake, fake
}

func mapVoiceJars(t *testing.T) map[string][]byte {
	return map[string][]byte{
		"/bm-spigot.jar":  jarBytes(t, "plugin.yml", "name: BlueMap\nversion: 5.16\n"),
		"/bm-paper.jar":   jarBytes(t, "paper-plugin.yml", "name: BlueMap\nversion: 5.16\n"),
		"/bm-fabric.jar":  jarBytes(t, "fabric.mod.json", `{"name":"BlueMap","version":"5.7"}`),
		"/fabric-api.jar": jarBytes(t, "fabric.mod.json", `{"name":"Fabric API"}`),
		"/svc-bukkit.jar": jarBytes(t, "plugin.yml", "name: voicechat\nversion: 2.6.28\n"),
		"/svc-fabric.jar": jarBytes(t, "fabric.mod.json", `{"name":"Simple Voice Chat"}`),
		"/svc-quilt.jar":  jarBytes(t, "quilt.mod.json", `{"name":"Simple Voice Chat"}`),
	}
}

// Like the real Modrinth: the Spigot build is listed before the Paper one.
func mapVoiceBuilds() map[string][]fakeBuild {
	return map[string][]fakeBuild{
		mapProject: {
			{loaders: []string{"spigot"}, file: "/bm-spigot.jar", name: "bluemap-5.16-spigot.jar"},
			{loaders: []string{"folia", "paper", "purpur"}, file: "/bm-paper.jar", name: "bluemap-5.16-paper.jar"},
			{loaders: []string{"fabric"}, file: "/bm-fabric.jar", name: "bluemap-5.7-fabric.jar", deps: []string{"P7dR8mSH"}},
		},
		"P7dR8mSH": {{loaders: []string{"fabric"}, file: "/fabric-api.jar", name: "fabric-api.jar"}},
		voiceProject: {
			{loaders: []string{"bukkit", "paper", "purpur", "spigot"}, file: "/svc-bukkit.jar", name: "voicechat-bukkit-2.6.28.jar"},
			{loaders: []string{"fabric"}, file: "/svc-fabric.jar", name: "voicechat-fabric-2.6.28.jar"},
			{loaders: []string{"quilt"}, file: "/svc-quilt.jar", name: "voicechat-quilt-2.6.28.jar"},
		},
	}
}

func TestMapOnPaper(t *testing.T) {
	a, h, ck, dir := signedInApp(t)
	fakeMapVoiceModrinth(t, mapVoiceBuilds(), mapVoiceJars(t))
	// BlueMap's settings from an earlier time, terms not accepted.
	core := "# By changing the setting (accept-download) below to TRUE you are indicating...\naccept-download: false\n\ndata: \"bluemap\"\n"
	os.MkdirAll(filepath.Join(dir, "plugins/BlueMap"), 0o755)
	os.WriteFile(filepath.Join(dir, "plugins/BlueMap/core.conf"), []byte(core), 0o644)

	if w := call(h, "PUT", "/api/servers/s/map", `{"on":true}`, ck); w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	s := a.store.server("s")
	if s.Addons["bluemap-5.16-paper.jar"] != mapProject || len(s.Addons) != 1 {
		t.Fatalf("wanted BlueMap's Paper build, got %v", s.Addons)
	}
	if _, err := os.Stat(filepath.Join(dir, "plugins/bluemap-5.16-paper.jar")); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "plugins/BlueMap/core.conf")); string(b) != core || s.MapAccepted {
		t.Fatalf("adding the map touched its download terms:\n%s", b)
	}
	if w := call(h, "GET", "/api/overview", "", ck); !strings.Contains(w.Body.String(), `"map":{"port":8100}`) || strings.Contains(w.Body.String(), `"mapReady"`) {
		t.Errorf("overview: %s", w.Body)
	}

	// The person presses the button: only that one line changes.
	if w := call(h, "POST", "/api/servers/s/map/accept", "{}", ck); w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "plugins/BlueMap/core.conf")); string(b) != strings.Replace(core, "false", "true", 1) {
		t.Errorf("core.conf:\n%s", b)
	}
	if w := call(h, "GET", "/api/overview", "", ck); !strings.Contains(w.Body.String(), `"mapReady":true`) {
		t.Errorf("overview: %s", w.Body)
	}

	// Through the router only on a server set to it, and only when asked.
	if w := call(h, "PUT", "/api/servers/s/map/router", `{"on":true}`, ck); w.Code == 200 {
		t.Error("forwarding the map on a home-only server")
	}
	a.store.updateServer("s", func(c *ServerConfig) { c.Public = true })
	if got := a.mgr.extraForwards(a.store.server("s")); len(got) != 0 {
		t.Errorf("the map was forwarded without asking: %v", got)
	}
	if w := call(h, "PUT", "/api/servers/s/map/router", `{"on":true}`, ck); w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if got := a.mgr.extraForwards(a.store.server("s")); len(got) != 1 || got[0] != (extraForward{8100, false, "web map"}) {
		t.Errorf("forwards %v", got)
	}

	if w := call(h, "PUT", "/api/servers/s/map", `{"on":false}`, ck); w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if s := a.store.server("s"); len(s.Addons) != 0 || s.MapRouter || s.webMap() != 0 {
		t.Errorf("after removing: %+v", s)
	}
	if _, err := os.Stat(filepath.Join(dir, "plugins/bluemap-5.16-paper.jar")); err == nil {
		t.Error("BlueMap is still there")
	}
	if _, err := os.Stat(filepath.Join(dir, "plugins/BlueMap/core.conf")); err != nil {
		t.Error("BlueMap's settings were thrown away")
	}
}

// Accepting before BlueMap's first start writes a short file of its own.
func TestMapTermsBeforeFirstStart(t *testing.T) {
	a, _, _, dir := signedInApp(t)
	a.store.updateServer("s", func(c *ServerConfig) { c.Kind = "fabric"; c.Addons = map[string]string{"bluemap.jar": mapProject} })
	if err := a.mgr.acceptMapTerms("s"); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "config/bluemap/core.conf"))
	if !acceptTrue.Match(b) || !strings.Contains(string(b), "minecraft_eula") {
		t.Errorf("core.conf:\n%s", b)
	}
	if !a.store.server("s").MapAccepted {
		t.Error("not recorded")
	}
	a.store.updateServer("s", func(c *ServerConfig) { c.Addons = nil })
	if err := a.mgr.acceptMapTerms("s"); err == nil {
		t.Error("accepted terms for a map that isn't there")
	}
}

func TestMapAndVoiceBuilds(t *testing.T) {
	a, _, _, dir := signedInApp(t)
	fakeMapVoiceModrinth(t, mapVoiceBuilds(), mapVoiceJars(t))
	set := func(kind string) {
		a.store.updateServer("s", func(c *ServerConfig) { c.Kind, c.Addons = kind, nil })
	}

	set("fabric")
	if err := a.mgr.setMap(t.Context(), "s", true); err != nil {
		t.Fatal(err)
	}
	if s := a.store.server("s"); s.Addons["bluemap-5.7-fabric.jar"] != mapProject || s.Addons["fabric-api.jar"] != "P7dR8mSH" {
		t.Errorf("fabric: %v", s.Addons)
	}

	set("quilt")
	if err := a.mgr.setVoice(t.Context(), "s", true); err != nil {
		t.Fatal(err)
	}
	if s := a.store.server("s"); s.Addons["voicechat-quilt-2.6.28.jar"] != voiceProject {
		t.Errorf("quilt wanted the Quilt build: %v", s.Addons)
	}
	if err := a.mgr.setMap(t.Context(), "s", true); err == nil || !strings.Contains(err.Error(), "BlueMap has no build for Quilt") {
		t.Errorf("quilt map: %v", err)
	}

	set("neoforge") // no build for it in the fake
	err := a.mgr.setMap(t.Context(), "s", true)
	if err == nil || err.Error() != "BlueMap has no build for NeoForge 26.3 yet, so nothing was installed. Try again once BlueMap publishes one, or use a Minecraft version it supports." {
		t.Errorf("neoforge: %v", err)
	}

	set("vanilla")
	if err := a.mgr.setVoice(t.Context(), "s", true); err == nil || !strings.Contains(err.Error(), "Vanilla servers can't") {
		t.Errorf("vanilla: %v", err)
	}

	// A jar that doesn't match Modrinth's hash is never put in place.
	b := mapVoiceBuilds()
	b[voiceProject][0].badHash = true
	fakeMapVoiceModrinth(t, b, mapVoiceJars(t))
	set("paper")
	if err := a.mgr.setVoice(t.Context(), "s", true); err == nil {
		t.Error("installed a jar with the wrong hash")
	}
	if s := a.store.server("s"); len(s.Addons) != 0 {
		t.Errorf("recorded %v", s.Addons)
	}
	if _, err := os.Stat(filepath.Join(dir, "plugins/voicechat-bukkit-2.6.28.jar")); err == nil {
		t.Error("the jar was put in place")
	}
}

func TestVoicePortClash(t *testing.T) {
	a, h, ck, dir := signedInApp(t)
	fakeMapVoiceModrinth(t, mapVoiceBuilds(), mapVoiceJars(t))
	a.store.update(func(st *Settings) {
		st.Servers = append(st.Servers, &ServerConfig{ID: "t", Name: "Friday", Kind: "fabric", Port: 25566, Installed: true,
			Addons: map[string]string{"svc.jar": voiceProject}, Ports: []PortRule{{Proto: "udp", Port: 24455, To: 24455}}})
	})
	if w := call(h, "PUT", "/api/servers/s/voice", `{"on":true}`, ck); w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	all := a.store.view().Servers
	v := addonPort(a.cfg, all, a.store.server("s"), true)
	if v == nil || v.Port != 24454 || v.Clash != "Friday's voice chat" || v.Free != 24456 {
		t.Fatalf("got %+v", v)
	}
	for body, want := range map[string]string{`{"port":25566}`: "Friday's game port", `{"port":24455}`: "Friday's extra ports", `{"port":80}`: "kept for BasaltOS", `{"port":25565}`: "this server's game port"} {
		if w := call(h, "PUT", "/api/servers/s/voice/port", body, ck); w.Code == 200 || !strings.Contains(w.Body.String(), want) {
			t.Errorf("%s: %d %s", body, w.Code, w.Body)
		}
	}
	if w := call(h, "PUT", "/api/servers/s/voice/port", `{"port":24456}`, ck); w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	file := filepath.Join(dir, "plugins/voicechat/voicechat-server.properties")
	if b, _ := os.ReadFile(file); !strings.HasSuffix(string(b), "\nport=24456\n") {
		t.Errorf("new settings file:\n%s", b)
	}
	if v := addonPort(a.cfg, a.store.view().Servers, a.store.server("s"), true); v.Port != 24456 || v.Clash != "" {
		t.Errorf("after moving: %+v", v)
	}
	// Simple Voice Chat's own file keeps everything else.
	os.WriteFile(file, []byte("# Simple Voice Chat server config v1.0\nport=24456\nbind_address=\nmax_voice_distance=48.0\n"), 0o644)
	if err := a.mgr.setAddonPort("s", true, 24457); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(file); string(b) != "# Simple Voice Chat server config v1.0\nport=24457\nbind_address=\nmax_voice_distance=48.0\n" {
		t.Errorf("changed settings:\n%s", b)
	}
}

func TestMapVoicePortsFromSettings(t *testing.T) {
	a, _, _, dir := signedInApp(t)
	a.store.updateServer("s", func(c *ServerConfig) {
		c.Addons = map[string]string{"bm.jar": mapProject, "svc.jar": voiceProject}
	})
	os.MkdirAll(filepath.Join(dir, "plugins/BlueMap"), 0o755)
	os.MkdirAll(filepath.Join(dir, "plugins/voicechat"), 0o755)
	os.WriteFile(filepath.Join(dir, "plugins/BlueMap/webserver.conf"), []byte("enabled: true\nport: 8123\nlog: {\n  port: 1\n}\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "plugins/BlueMap/core.conf"), []byte("accept-download: true\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "plugins/voicechat/voicechat-server.properties"), []byte("port=-1\n"), 0o644)
	a.mgr.readMapVoice(a.store.server("s"))
	s := a.store.server("s")
	if s.webMap() != 8123 || s.voice() != 25565 || !s.MapAccepted {
		t.Errorf("map %d voice %d accepted %v", s.webMap(), s.voice(), s.MapAccepted)
	}
	// A plugin may write anything there: odd values count as the default.
	os.WriteFile(filepath.Join(dir, "plugins/BlueMap/webserver.conf"), []byte("port: 99999\n"), 0o644)
	os.Remove(filepath.Join(dir, "plugins/voicechat/voicechat-server.properties"))
	os.Symlink("/etc/passwd", filepath.Join(dir, "plugins/voicechat/voicechat-server.properties"))
	a.mgr.readMapVoice(a.store.server("s"))
	if s := a.store.server("s"); s.webMap() != 8100 || s.voice() != 24454 {
		t.Errorf("map %d voice %d", s.webMap(), s.voice())
	}
}

func TestMapVoiceFirewall(t *testing.T) {
	cfg := Config{Listen: ":80"}
	servers := []*ServerConfig{
		{ID: "a", Port: 25565, Addons: map[string]string{"bm.jar": mapProject, "svc.jar": voiceProject}},
		{ID: "b", Port: 25566, MapPort: 5353, Addons: map[string]string{"bm.jar": mapProject}}, // a plugin aimed it at a port BasaltOS keeps
	}
	off := firewallRules(cfg, servers, firewallExtras{gameUID: -1})
	if strings.Contains(off, "8100") || strings.Contains(off, "24454") {
		t.Errorf("open while stopped:\n%s", off)
	}
	on := firewallRules(cfg, servers, firewallExtras{gameUID: -1, running: map[string]bool{"a": true, "b": true}})
	for _, want := range []string{"tcp dport { 80, 8100, 25565, 25566 } accept", "udp dport { 24454, 25565, 25566 } accept"} {
		if !strings.Contains(on, want) {
			t.Errorf("missing %q in\n%s", want, on)
		}
	}

	if nft, err := exec.LookPath("nft"); err == nil && os.Getuid() == 0 && !testing.Short() {
		c := exec.Command(nft, "-c", "-f", "-")
		c.Stdin = strings.NewReader(on)
		if out, err := c.CombinedOutput(); err != nil {
			t.Errorf("nft refuses the rules: %s", out)
		}
	}

	// The manager opens them when the game starts and closes them when it ends.
	a, _, _, _ := signedInApp(t)
	a.store.updateServer("s", func(c *ServerConfig) { c.Addons = map[string]string{"bm.jar": mapProject, "svc.jar": voiceProject} })
	a.mgr.serverUp("s", true)
	if r := a.mgr.firewallNow(); !strings.Contains(r, "8100") || !strings.Contains(r, "24454") || a.mgr.firewallStale() {
		t.Errorf("running:\n%s", r)
	}
	a.store.updateServer("s", func(c *ServerConfig) { c.Addons = nil }) // deleted on the Mods tab
	if !a.mgr.firewallStale() {
		t.Error("the guard wouldn't notice the map is gone")
	}
	a.mgr.serverUp("s", false)
	if r := a.mgr.firewallNow(); strings.Contains(r, "8100") || strings.Contains(r, "24454") {
		t.Errorf("stopped:\n%s", r)
	}
}

func TestPortmapMapAndVoice(t *testing.T) {
	m := &Manager{cfg: Config{Listen: ":80"}}
	s := &ServerConfig{Port: 25565, Public: true, Addons: map[string]string{"svc.jar": voiceProject, "bm.jar": mapProject}}
	if got := m.extraForwards(s); len(got) != 1 || got[0] != (extraForward{24454, true, "voice chat"}) {
		t.Errorf("forwards %v", got)
	}
	s.VoicePort, s.Bedrock = -1, true // on the game's own port, already forwarded over UDP for Bedrock
	if got := m.extraForwards(s); len(got) != 0 {
		t.Errorf("forwards %v", got)
	}

	want := map[string]wantedForward{"a": {port: 25565, name: "A", extra: []extraForward{{24454, true, "voice chat"}, {8100, false, "web map"}}}}
	r := &fakeRouter{ext: "203.0.113.7"}
	p := newPortmap(func() map[string]wantedForward { return want })
	p.discover = func() (router, error) { return r, nil }
	now := time.Unix(1e9, 0)
	p.step(now)
	v := p.view("a")
	if !slices.Equal(r.added, []int{25565, 8100}) || !slices.Equal(r.udp, []int{24454}) || v.MapAddress != "http://203.0.113.7:8100" || v.Problem != "" {
		t.Fatalf("tcp %v udp %v view %+v", r.added, r.udp, v)
	}
	// The map's forward switched off: everything is asked again without it.
	want["a"] = wantedForward{port: 25565, name: "A", extra: []extraForward{{24454, true, "voice chat"}}}
	p.step(now.Add(time.Second))
	if !slices.Contains(r.gone, 8100) || !slices.Contains(r.gone, -24454) || p.view("a").MapAddress != "" {
		t.Errorf("gone %v view %+v", r.gone, p.view("a"))
	}
	delete(want, "a")
	r.gone = nil
	p.step(now.Add(2 * time.Second))
	if !slices.Equal(r.gone, []int{25565, -24454}) {
		t.Errorf("left on the router: %v", r.gone)
	}

	r2 := &fakeRouter{ext: "203.0.113.7", udpBad: true}
	p2 := newPortmap(func() map[string]wantedForward {
		return map[string]wantedForward{"a": {port: 25565, name: "A", extra: []extraForward{{24454, true, "voice chat"}}}}
	})
	p2.discover = func() (router, error) { return r2, nil }
	p2.step(now)
	if v := p2.view("a"); v.Address == "" || !strings.Contains(v.Problem, "Voice chat doesn't reach players outside yet: your router didn't forward UDP port 24454 (no UDP). Forward UDP port 24454 to 192.168.4.60") {
		t.Errorf("udp refused: %+v", v)
	}
}
