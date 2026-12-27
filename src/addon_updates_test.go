package main

import (
	"bytes"
	"context"
	"crypto/sha512"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func sha512Of(b []byte) string { s := sha512.Sum512(b); return hex.EncodeToString(s[:]) }

// fakeModrinth answers like Modrinth's hash lookups, its project versions
// and its CDN, for the jars in files. It records every request.
type fakeModrinth struct {
	files    map[string][]byte           // CDN path to bytes
	versions map[string]map[string]any   // hash to the version that has that file
	newest   map[string]map[string]any   // hash to the newest version
	projects map[string][]map[string]any // project to its versions
	asked    []string                    // method, path and body
	bodies   map[string][]map[string]any // path to request bodies
	tamper   bool                        // CDN sends other bytes
}

func modrinthVersionJSON(id, project, number, typ, published string, file, url string, data []byte, deps ...string) map[string]any {
	d := []map[string]any{}
	for _, p := range deps {
		d = append(d, map[string]any{"project_id": p, "dependency_type": "required"})
	}
	return map[string]any{"id": id, "project_id": project, "version_number": number, "version_type": typ, "date_published": published,
		"loaders": []string{"paper", "spigot"}, "game_versions": []string{"26.2", "26.3"}, "dependencies": d,
		"files": []map[string]any{{"url": url, "filename": file, "primary": true, "hashes": map[string]string{"sha512": sha512Of(data), "sha1": "x"}}}}
}

func (f *fakeModrinth) install(t *testing.T) {
	t.Helper()
	f.bodies = map[string][]map[string]any{}
	old, oldDefault := httpClient.Transport, http.DefaultTransport
	t.Cleanup(func() { httpClient.Transport, http.DefaultTransport = old, oldDefault })
	fake := roundTrip(func(r *http.Request) (*http.Response, error) {
		var body any
		var raw []byte
		if r.Body != nil {
			raw, _ = io.ReadAll(r.Body)
		}
		f.asked = append(f.asked, r.Method+" "+r.URL.Host+r.URL.Path)
		var req map[string]any
		json.Unmarshal(raw, &req)
		f.bodies[r.URL.Path] = append(f.bodies[r.URL.Path], req)
		hashes := func() []string {
			var out []string
			for _, h := range req["hashes"].([]any) {
				out = append(out, h.(string))
			}
			return out
		}
		switch {
		case r.URL.Scheme != "https":
			return nil, io.ErrUnexpectedEOF
		case r.Method == "POST" && r.URL.Host == "api.modrinth.com" && r.URL.Path == "/v2/version_files":
			m := map[string]any{}
			for _, h := range hashes() {
				if v, ok := f.versions[h]; ok {
					m[h] = v
				}
			}
			body = m
		case r.Method == "POST" && r.URL.Host == "api.modrinth.com" && r.URL.Path == "/v2/version_files/update":
			m := map[string]any{}
			for _, h := range hashes() {
				if v, ok := f.newest[h]; ok {
					m[h] = v
				}
			}
			body = m
		case r.Method == "GET" && r.URL.Host == "api.modrinth.com" && strings.HasPrefix(r.URL.Path, "/v2/project/"):
			body = f.projects[strings.Split(r.URL.Path, "/")[3]]
		case r.Method == "GET" && r.URL.Host == "cdn.modrinth.com":
			b, ok := f.files[r.URL.Path]
			if !ok {
				break
			}
			if f.tamper {
				b = append([]byte("x"), b...)
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(b)), Header: http.Header{}, ContentLength: int64(len(b)), Request: r}, nil
		}
		if body == nil {
			return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader("")), Header: http.Header{}, Request: r}, nil
		}
		b, _ := json.Marshal(body)
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(b)), Header: http.Header{}, ContentLength: int64(len(b)), Request: r}, nil
	})
	httpClient.Transport, http.DefaultTransport = fake, fake
}

// updatesApp is a Paper server with three plugins: one from Modrinth, one
// from Modrinth that is turned off, and one uploaded by hand.
func updatesApp(t *testing.T) (*App, http.Handler, *http.Cookie, string, *fakeModrinth, *time.Time) {
	t.Helper()
	a, h, ck, dir := signedInApp(t)
	a.backups = newBackups(a.cfg, a.store, a.mgr) // for the manager signedInApp made
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	a.mgr.updates.now = func() time.Time { return now }

	map1 := jarBytes(t, "plugin.yml", "name: Map\nversion: 1.0\n")
	map2 := jarBytes(t, "plugin.yml", "name: Map\nversion: 2.0\n")
	off1 := jarBytes(t, "plugin.yml", "name: Off\nversion: 1\n")
	off2 := jarBytes(t, "plugin.yml", "name: Off\nversion: 2\n")
	lib := jarBytes(t, "plugin.yml", "name: Lib\nversion: 5\n")
	hand := jarBytes(t, "plugin.yml", "name: Hand\nversion: 9\n")
	os.WriteFile(filepath.Join(dir, "plugins/Map-1.0.jar"), map1, 0o644)
	os.WriteFile(filepath.Join(dir, "plugins/Off-1.jar.disabled"), off1, 0o644)
	os.WriteFile(filepath.Join(dir, "plugins/Hand.jar"), hand, 0o644)

	cdn := "https://cdn.modrinth.com/data/"
	f := &fakeModrinth{
		files: map[string][]byte{"/data/map2.jar": map2, "/data/off2.jar": off2, "/data/lib.jar": lib},
		versions: map[string]map[string]any{
			sha512Of(map1): modrinthVersionJSON("mapv0001", "mapproj1", "1.0", "release", "2026-01-01T00:00:00Z", "Map-1.0.jar", cdn+"map1.jar", map1),
			sha512Of(off1): modrinthVersionJSON("offv0001", "offproj1", "1", "beta", "2026-01-01T00:00:00Z", "Off-1.jar", cdn+"off1.jar", off1),
		},
		newest: map[string]map[string]any{
			sha512Of(map1): modrinthVersionJSON("mapv0002", "mapproj1", "2.0", "release", "2026-06-01T00:00:00Z", "Map-2.0.jar", cdn+"map2.jar", map2, "libproj1"),
			sha512Of(off1): modrinthVersionJSON("offv0002", "offproj1", "2", "release", "2026-06-01T00:00:00Z", "Off-2.jar", cdn+"off2.jar", off2),
		},
		projects: map[string][]map[string]any{
			"libproj1": {modrinthVersionJSON("libv0005", "libproj1", "5", "release", "2026-05-01T00:00:00Z", "Lib.jar", cdn+"lib.jar", lib)},
		},
	}
	f.install(t)
	return a, h, ck, dir, f, &now
}

func TestAddonUpdatesCheck(t *testing.T) {
	a, h, ck, _, f, now := updatesApp(t)
	w := call(h, "GET", "/api/servers/s/addons/updates", "", ck)
	if w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	var v UpdateCheck
	json.Unmarshal(w.Body.Bytes(), &v)
	got := map[string]AddonUpdate{}
	for _, x := range v.Addons {
		got[x.File] = x
	}
	if x := got["Map-1.0.jar"]; x.From != "modrinth" || x.Version != "1.0" || x.Latest != "2.0" || x.Project != "mapproj1" {
		t.Errorf("Map: %+v", x)
	}
	if x := got["Off-1.jar"]; x.From != "modrinth" || x.Latest != "2" {
		t.Errorf("a turned-off plugin: %+v", x)
	}
	if x := got["Hand.jar"]; x.From != "other" || x.Latest != "" {
		t.Errorf("a plugin uploaded by hand: %+v", x)
	}
	// One lookup, then one question per kind of version: someone on a
	// release is offered releases only.
	if len(f.asked) != 3 {
		t.Fatalf("asked %v", f.asked)
	}
	for _, b := range f.bodies["/v2/version_files/update"] {
		types := b["version_types"].([]any)
		if b["algorithm"] != "sha512" || b["game_versions"].([]any)[0] != "26.3" || len(b["hashes"].([]any)) != 1 {
			t.Errorf("update question %v", b)
		}
		if len(types) == 1 && types[0] != "release" || len(types) == 3 {
			t.Errorf("version types %v", types)
		}
	}

	// Opening the tab again, or checking again at once, asks nothing.
	call(h, "GET", "/api/servers/s/addons/updates", "", ck)
	call(h, "GET", "/api/servers/s/addons/updates?again=1", "", ck)
	if len(f.asked) != 3 {
		t.Errorf("asked again: %v", f.asked)
	}
	*now = now.Add(2 * time.Minute)
	call(h, "GET", "/api/servers/s/addons/updates?again=1", "", ck)
	if len(f.asked) != 6 {
		t.Errorf("checking again a while later: %v", f.asked)
	}
	*now = now.Add(4 * time.Hour)
	call(h, "GET", "/api/servers/s/addons/updates", "", ck)
	if len(f.asked) != 9 {
		t.Errorf("the answer is kept too long: %v", f.asked)
	}
	// A changed file is a new question.
	os.WriteFile(filepath.Join(a.cfg.serverDir("s"), "plugins/Hand.jar"), []byte("other"), 0o644)
	call(h, "GET", "/api/servers/s/addons/updates", "", ck)
	if len(f.asked) != 12 {
		t.Errorf("a changed file wasn't asked about: %v", f.asked)
	}
}

func TestAddonUpdate(t *testing.T) {
	a, h, ck, dir, f, _ := updatesApp(t)
	if w := call(h, "POST", "/api/servers/s/addons/update", `{"files":["Hand.jar"]}`, ck); w.Code != 409 || !strings.Contains(w.Body.String(), "no update waiting") {
		t.Errorf("a plugin uploaded by hand was updated: %d %s", w.Code, w.Body)
	}

	// A download that doesn't match changes nothing, and makes no backup.
	f.tamper = true
	if w := call(h, "POST", "/api/servers/s/addons/update", `{"files":["Map-1.0.jar"]}`, ck); w.Code != 409 || !strings.Contains(w.Body.String(), "checksum") {
		t.Errorf("a bad download: %d %s", w.Code, w.Body)
	}
	if _, err := os.Stat(filepath.Join(dir, "plugins/Map-1.0.jar")); err != nil {
		t.Error("the old jar went after a bad download")
	}
	if len(a.backups.stored()) != 0 {
		t.Error("a backup was made for nothing")
	}
	f.tamper = false

	// Nothing changes while the game is reading its jars.
	l := a.mgr.get("s")
	l.mu.Lock()
	l.status = Starting
	l.mu.Unlock()
	if w := call(h, "POST", "/api/servers/s/addons/update", `{"files":["Map-1.0.jar"]}`, ck); w.Code != 409 || !strings.Contains(w.Body.String(), "starting") {
		t.Errorf("updated while starting: %d %s", w.Code, w.Body)
	}
	l.mu.Lock()
	l.status = Stopped
	l.mu.Unlock()

	w := call(h, "POST", "/api/servers/s/addons/update", `{"files":["Map-1.0.jar","Off-1.jar"]}`, ck)
	if w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	var res UpdateResult
	json.Unmarshal(w.Body.Bytes(), &res)
	if strings.Join(res.Updated, ",") != "Off-2.jar,Map-2.0.jar" && strings.Join(res.Updated, ",") != "Map-2.0.jar,Off-2.jar" || strings.Join(res.Added, ",") != "Lib.jar" || res.Restart {
		t.Errorf("result %+v", res)
	}
	for file, want := range map[string]bool{"Map-2.0.jar": true, "Map-1.0.jar": false, "Off-2.jar.disabled": true, "Off-2.jar": false,
		"Off-1.jar.disabled": false, "Lib.jar": true, "Hand.jar": true} {
		if _, err := os.Stat(filepath.Join(dir, "plugins", file)); (err == nil) != want {
			t.Errorf("%s there: %v, want %v", file, err == nil, want)
		}
	}
	s := a.store.server("s")
	if s.Addons["Map-2.0.jar"] != "mapproj1" || s.Addons["Off-2.jar"] != "offproj1" || s.Addons["Lib.jar"] != "libproj1" || len(s.Addons) != 3 {
		t.Errorf("recorded %v", s.Addons)
	}
	if st := a.mgr.get("s").status; st != Stopped {
		t.Errorf("left %s", st)
	}
	b := a.backups.stored()
	if len(b) != 1 || b[0].info.Reason != "before-addon-update" {
		t.Fatalf("backups %+v", b)
	}
}

func TestAddonUpdateWhileRunning(t *testing.T) {
	a, h, ck, dir, _, _ := updatesApp(t)
	cmds, mu := liveServer(t, a, false)
	w := call(h, "POST", "/api/servers/s/addons/update", `{"files":["Off-1.jar"]}`, ck)
	if w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	var res UpdateResult
	json.Unmarshal(w.Body.Bytes(), &res)
	l := a.mgr.get("s")
	l.mu.Lock()
	changed, st := l.changed, l.status
	l.mu.Unlock()
	if !res.Restart || !changed || st != Running {
		t.Errorf("a running server isn't told to restart: %+v %v %s", res, changed, st)
	}
	if _, err := os.Stat(filepath.Join(dir, "plugins/Off-2.jar.disabled")); err != nil {
		t.Error(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if !strings.Contains(strings.Join(*cmds, "\n"), "save-all flush") {
		t.Errorf("the backup didn't pause saving: %v", *cmds)
	}
}

func TestIsNewer(t *testing.T) {
	s := &ServerConfig{Kind: "paper", Version: "26.3"}
	k := addonKinds["paper"]
	jar := []byte("jar")
	cur := &modrinthVersion{}
	mk := func(edit func(m map[string]any)) *modrinthVersion {
		m := modrinthVersionJSON("newv0001", "proj0001", "2", "release", "2026-06-01T00:00:00Z", "P-2.jar", "https://cdn.modrinth.com/data/p.jar", jar)
		if edit != nil {
			edit(m)
		}
		b, _ := json.Marshal(m)
		var v modrinthVersion
		json.Unmarshal(b, &v)
		return &v
	}
	b, _ := json.Marshal(modrinthVersionJSON("oldv0001", "proj0001", "1", "release", "2026-01-01T00:00:00Z", "P-1.jar", "https://cdn.modrinth.com/data/o.jar", jar))
	json.Unmarshal(b, cur)
	rel := []string{"release"}
	if !isNewer(mk(nil), cur, s, k, rel) {
		t.Fatal("a newer release isn't offered")
	}
	for name, edit := range map[string]func(map[string]any){
		"older":            func(m map[string]any) { m["date_published"] = "2025-01-01T00:00:00Z" },
		"another project":  func(m map[string]any) { m["project_id"] = "other001" },
		"a test build":     func(m map[string]any) { m["version_type"] = "beta" },
		"another version":  func(m map[string]any) { m["game_versions"] = []string{"26.2"} },
		"another loader":   func(m map[string]any) { m["loaders"] = []string{"fabric"} },
		"not Modrinth's":   func(m map[string]any) { m["files"].([]map[string]any)[0]["url"] = "https://example.com/p.jar" },
		"plain HTTP":       func(m map[string]any) { m["files"].([]map[string]any)[0]["url"] = "http://cdn.modrinth.com/p.jar" },
		"no checksum":      func(m map[string]any) { m["files"].([]map[string]any)[0]["hashes"] = map[string]string{"sha1": "ab"} },
		"a path for name":  func(m map[string]any) { m["files"].([]map[string]any)[0]["filename"] = "../x.jar" },
		"the same version": func(m map[string]any) { m["id"] = "oldv0001" },
	} {
		if isNewer(mk(edit), cur, s, k, rel) {
			t.Errorf("%s is offered", name)
		}
	}
}

func TestAddonUpdatesOutage(t *testing.T) {
	a, h, ck, _, _, now := updatesApp(t)
	asked := 0
	httpClient.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		asked++
		return &http.Response{StatusCode: 503, Status: "503 Service Unavailable", Body: io.NopCloser(strings.NewReader("")), Header: http.Header{}, Request: r}, nil
	})
	for range 3 {
		if w := call(h, "GET", "/api/servers/s/addons/updates?again=1", "", ck); w.Code != 502 || !strings.Contains(w.Body.String(), "Try again later") {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
	}
	if asked != 1 {
		t.Errorf("Modrinth was asked %d times while it was down", asked)
	}
	*now = now.Add(2 * time.Minute)
	call(h, "GET", "/api/servers/s/addons/updates", "", ck)
	if asked != 2 {
		t.Errorf("not asked again later: %d", asked)
	}
	if w := call(h, "POST", "/api/servers/s/addons/update", `{"files":["Map-1.0.jar"]}`, ck); w.Code != 409 || len(a.backups.stored()) != 0 {
		t.Errorf("updated without Modrinth: %d %s", w.Code, w.Body)
	}
}

// When one jar can't go in, the page hears which ones already did (#145).
func TestAddonUpdateSaysWhatWentInBeforeAFailure(t *testing.T) {
	a, h, ck, dir, _, _ := updatesApp(t)
	// Something stands where the new Map jar goes, so it can't be written.
	os.MkdirAll(filepath.Join(dir, "plugins", "Map-2.0.jar", "in-the-way"), 0o755)
	w := call(h, "POST", "/api/servers/s/addons/update", `{"files":["Map-1.0.jar","Off-1.jar"]}`, ck)
	body := w.Body.String()
	if w.Code != 409 || !strings.Contains(body, "Map-2.0.jar couldn't be put in place") || !strings.Contains(body, "already put in: ") || !strings.Contains(body, "Lib.jar") || !strings.Contains(body, "Backups page") {
		t.Errorf("%d %s", w.Code, body)
	}
	l := a.mgr.get("s")
	l.mu.Lock()
	console := strings.Join(l.lines, "\n")
	l.mu.Unlock()
	if !strings.Contains(console, "Lib.jar") {
		t.Errorf("console: %s", console)
	}
}

// A slow Modrinth answer for one server doesn't hold up another's check, and
// two visits to one server still ask once (#148). A change on one server
// doesn't wait for a change on another (#149).
func TestAddonLocksArePerServer(t *testing.T) {
	a, h, ck, dir, f, _ := updatesApp(t)
	addServer(t, a, "t", nil)
	tdir := a.cfg.serverDir("t")
	os.MkdirAll(filepath.Join(tdir, "plugins"), 0o755)
	hand, _ := os.ReadFile(filepath.Join(dir, "plugins/Hand.jar"))
	os.WriteFile(filepath.Join(tdir, "plugins/Hand.jar"), hand, 0o644)
	mapHash := sha512Of(mustRead(t, filepath.Join(dir, "plugins/Map-1.0.jar")))

	blocked, release := make(chan bool, 8), make(chan bool)
	inner := httpClient.Transport
	httpClient.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		raw, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(raw))
		if bytes.Contains(raw, []byte(mapHash)) {
			blocked <- true
			<-release
		}
		return inner.RoundTrip(r)
	})

	results := make(chan error, 2)
	for range 2 {
		go func() {
			_, err := a.mgr.checkUpdates(context.Background(), a.store.server("s"), false)
			results <- err
		}()
	}
	<-blocked
	done := make(chan error, 1)
	go func() {
		_, err := a.mgr.checkUpdates(context.Background(), a.store.server("t"), false)
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("server t's check: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("server t's check waited for server s's")
	}
	// And a change on t doesn't wait for one on s.
	lock := a.addonLocks.of("s")
	lock.Lock()
	changed := make(chan int, 1)
	go func() { changed <- call(h, "POST", "/api/servers/t/addons/disable", `{"file":"Hand.jar"}`, ck).Code }()
	select {
	case code := <-changed:
		if code != 200 {
			t.Errorf("disabling on t: %d", code)
		}
	case <-time.After(5 * time.Second):
		t.Error("a change on t waited for s")
	}
	lock.Unlock()

	close(release)
	for range 2 {
		if err := <-results; err != nil {
			t.Error(err)
		}
	}
	asks := 0
	for _, b := range f.bodies["/v2/version_files"] {
		if strings.Contains(fmt.Sprint(b["hashes"]), mapHash) {
			asks++
		}
	}
	if asks != 1 {
		t.Errorf("two visits to s asked Modrinth %d times", asks)
	}
}

func mustRead(t *testing.T, p string) []byte {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
