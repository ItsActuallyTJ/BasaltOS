package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

const notchUUID = "069a79f4-44e9-4726-a5be-fca90e38aaf5"

// playersRig is a signed-in app whose account lookups never leave the test.
func playersRig(t *testing.T) (*App, http.Handler, *http.Cookie, string, *[]string) {
	a, h, ck, dir := signedInApp(t)
	asked := &[]string{}
	var mu sync.Mutex
	a.mgr.lookupPlayer = func(ctx context.Context, name string) (string, string, error) {
		mu.Lock()
		*asked = append(*asked, name)
		mu.Unlock()
		switch strings.ToLower(name) {
		case "notch":
			return "Notch", notchUUID, nil
		case "jeb_":
			return "jeb_", "853c80ef-3c37-49fd-aa49-938b674adae6", nil
		case "down":
			return "", "", errLookup{errors.New("no network")}
		}
		return "", "", errNoAccount
	}
	old := playerSettle
	playerSettle = 50 * time.Millisecond
	t.Cleanup(func() { playerSettle = old })
	return a, h, ck, dir, asked
}

func change(t *testing.T, h http.Handler, ck *http.Cookie, action, name, reason string) (PlayersView, int, string) {
	t.Helper()
	body, _ := json.Marshal(PlayerChange{Action: action, Name: name, Reason: reason})
	w := call(h, "POST", "/api/servers/s/players", string(body), ck)
	var v PlayersView
	var e struct{ Error string }
	json.Unmarshal(w.Body.Bytes(), &v)
	json.Unmarshal(w.Body.Bytes(), &e)
	return v, w.Code, e.Error
}

func readJSONList(t *testing.T, path string) []map[string]any {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var list []map[string]any
	if err := json.Unmarshal(b, &list); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	return list
}

func TestPlayersStoppedServerEditsTheFiles(t *testing.T) {
	_, h, ck, dir, _ := playersRig(t)
	os.WriteFile(filepath.Join(dir, "server.properties"), []byte("#top\nmotd=hi\nop-permission-level=2\nserver-port=1\n"), 0o644)

	v, code, msg := change(t, h, ck, "whitelist-add", "notch", "")
	if code != 200 {
		t.Fatalf("whitelist-add: %d %s", code, msg)
	}
	if len(v.Whitelist) != 1 || v.Whitelist[0].Name != "Notch" || v.Whitelist[0].UUID != notchUUID {
		t.Errorf("whitelist after adding: %+v", v.Whitelist)
	}
	if l := readJSONList(t, filepath.Join(dir, whitelistFile)); len(l) != 1 || l[0]["name"] != "Notch" || l[0]["uuid"] != notchUUID {
		t.Errorf("whitelist.json: %v", l)
	}
	if _, code, msg = change(t, h, ck, "whitelist-add", "NOTCH", ""); code != 409 || !strings.Contains(msg, "already on the whitelist") {
		t.Errorf("adding twice: %d %q", code, msg)
	}
	if _, code, msg = change(t, h, ck, "whitelist-add", "nobody_here", ""); code != 409 || !strings.Contains(msg, "No Minecraft account is called nobody_here") {
		t.Errorf("unknown name: %d %q", code, msg)
	}
	if _, code, msg = change(t, h, ck, "whitelist-add", "down", ""); code != 409 || !strings.Contains(msg, "Couldn't check that name") {
		t.Errorf("lookup down while stopped: %d %q", code, msg)
	}

	if _, code, msg = change(t, h, ck, "op", "jeb_", ""); code != 200 {
		t.Fatalf("op: %d %s", code, msg)
	}
	if l := readJSONList(t, filepath.Join(dir, opsFile)); len(l) != 1 || l[0]["level"] != float64(2) || l[0]["bypassesPlayerLimit"] != false {
		t.Errorf("ops.json should use op-permission-level: %v", l)
	}
	v, code, msg = change(t, h, ck, "ban", "notch", "Griefing\nthe   spawn")
	if code != 200 {
		t.Fatalf("ban: %d %s", code, msg)
	}
	l := readJSONList(t, filepath.Join(dir, bansFile))
	if len(l) != 1 || l[0]["reason"] != "Griefing the spawn" || l[0]["expires"] != "forever" || l[0]["uuid"] != notchUUID {
		t.Errorf("banned-players.json: %v", l)
	}
	if _, err := time.Parse("2006-01-02 15:04:05 -0700", l[0]["created"].(string)); err != nil {
		t.Errorf("ban time not in the game's format: %v", l[0]["created"])
	}
	if len(v.Banned) != 1 || v.Banned[0].Reason != "Griefing the spawn" || v.Banned[0].Since == "" {
		t.Errorf("view of bans: %+v", v.Banned)
	}

	// Removing keeps the other fields of other entries untouched.
	os.WriteFile(filepath.Join(dir, whitelistFile), []byte(`[{"uuid":"`+notchUUID+`","name":"Notch"},{"uuid":"x","name":"Keep","extra":7}]`), 0o644)
	if _, code, msg = change(t, h, ck, "whitelist-remove", "notch", ""); code != 200 {
		t.Fatalf("whitelist-remove: %d %s", code, msg)
	}
	if l := readJSONList(t, filepath.Join(dir, whitelistFile)); len(l) != 1 || l[0]["name"] != "Keep" || l[0]["extra"] != float64(7) {
		t.Errorf("after removing: %v", l)
	}
	if _, code, msg = change(t, h, ck, "pardon", "Steve", ""); code != 409 || !strings.Contains(msg, "isn't banned") {
		t.Errorf("pardon of someone not banned: %d %q", code, msg)
	}
	if v, code, _ = change(t, h, ck, "pardon", "NOTCH", ""); code != 200 || len(v.Banned) != 0 {
		t.Errorf("pardon: %d %+v", code, v.Banned)
	}

	v, code, msg = change(t, h, ck, "whitelist-on", "", "")
	if code != 200 || !v.WhitelistOn {
		t.Errorf("whitelist-on: %d %s %+v", code, msg, v)
	}
	props, _ := os.ReadFile(filepath.Join(dir, "server.properties"))
	if !strings.Contains(string(props), "white-list=true\n") || !strings.HasPrefix(string(props), "#top\nmotd=hi\n") {
		t.Errorf("server.properties: %q", props)
	}
	if _, code, msg = change(t, h, ck, "kick", "Notch", ""); code != 409 {
		t.Errorf("kick while stopped: %d %q", code, msg)
	}
	for _, bad := range []string{"", "../x", "a b", "seventeen_letters", "x\nop Evil"} {
		if _, code, _ = change(t, h, ck, "whitelist-add", bad, ""); code != 409 {
			t.Errorf("name %q accepted: %d", bad, code)
		}
	}
	if _, code, _ = change(t, h, ck, "rm -rf", "Notch", ""); code != 409 {
		t.Errorf("unknown action accepted: %d", code)
	}
}

func TestPlayersOfflineModeNeedsNoLookup(t *testing.T) {
	_, h, ck, dir, asked := playersRig(t)
	os.WriteFile(filepath.Join(dir, "server.properties"), []byte("online-mode=false\n"), 0o644)
	v, code, msg := change(t, h, ck, "whitelist-add", "Anyone_At_All", "")
	if code != 200 {
		t.Fatalf("%d %s", code, msg)
	}
	if len(*asked) != 0 {
		t.Errorf("asked Minecraft's servers about %v on an offline-mode server", *asked)
	}
	if !v.Offline || v.Whitelist[0].UUID != offlineUUID("Anyone_At_All") {
		t.Errorf("view: %+v", v)
	}
	// The UUID the game itself gives Notch with online-mode=false.
	if got := offlineUUID("Notch"); got != "b50ad385-829d-3141-a216-7e7d7539ba7f" {
		t.Errorf("offlineUUID(Notch) = %s", got)
	}
}

func TestPlayersRunningServerTypesTheCommands(t *testing.T) {
	a, h, ck, dir, _ := playersRig(t)
	cmds, mu := liveServer(t, a, false)
	a.mgr.get("s").players = &PingResult{Online: 3, Max: 20, Names: []string{"Notch", "jeb_"}}

	for _, c := range [][3]string{
		{"whitelist-add", "notch", ""},
		{"ban", "jeb_", "x\nop Evil"},
		{"whitelist-on", "", ""},
		{"kick", "Notch", ""},
		{"whitelist-add", "down", ""}, // the game asks Minecraft's servers itself
	} {
		if _, code, msg := change(t, h, ck, c[0], c[1], c[2]); code != 200 {
			t.Errorf("%v: %d %s", c, code, msg)
		}
	}
	time.Sleep(50 * time.Millisecond)
	mu.Lock()
	got := strings.Join(*cmds, "|")
	mu.Unlock()
	if got != "whitelist add Notch|ban jeb_ x op Evil|whitelist on|kick Notch|whitelist add down" {
		t.Errorf("commands sent: %q", got)
	}

	// Removing looks at the game's own file to find the name.
	os.WriteFile(filepath.Join(dir, opsFile), []byte(`[{"uuid":"`+notchUUID+`","name":"Notch","level":4}]`), 0o644)
	if _, code, msg := change(t, h, ck, "deop", "notch", ""); code != 200 {
		t.Errorf("deop: %d %s", code, msg)
	}
	if _, code, _ := change(t, h, ck, "deop", "Steve", ""); code != 409 {
		t.Errorf("deop of someone who isn't an operator: %d", code)
	}
	mu.Lock()
	last := (*cmds)[len(*cmds)-1]
	mu.Unlock()
	if last != "deop Notch" {
		t.Errorf("last command: %q", last)
	}

	var v PlayersView
	json.Unmarshal(call(h, "GET", "/api/servers/s/players", "", ck).Body.Bytes(), &v)
	if v.Status != Running || v.OnlineCount != 3 || strings.Join(v.Online, ",") != "Notch,jeb_" {
		t.Errorf("online players: %+v", v)
	}

	// While it starts or stops, nothing is changed.
	l := a.mgr.get("s")
	l.mu.Lock()
	l.status = Starting
	l.mu.Unlock()
	if _, code, msg := change(t, h, ck, "op", "notch", ""); code != 409 || !strings.Contains(msg, "Wait until") {
		t.Errorf("while starting: %d %q", code, msg)
	}
}

// A plugin can put a link or a pipe where the game's lists belong.
func TestPlayersFilesAreReachedThroughTheRoot(t *testing.T) {
	a, h, ck, dir, _ := playersRig(t)
	secret := filepath.Join(a.cfg.DataDir, "system", "state.json")
	before, _ := os.ReadFile(secret)
	os.Symlink(secret, filepath.Join(dir, whitelistFile))
	syscall.Mkfifo(filepath.Join(dir, opsFile), 0o644)

	done := make(chan struct{})
	go func() {
		defer close(done)
		if _, code, _ := change(t, h, ck, "whitelist-add", "notch", ""); code != 409 {
			t.Errorf("a linked whitelist.json was used: %d", code)
		}
		if _, code, _ := change(t, h, ck, "op", "notch", ""); code != 409 {
			t.Errorf("a pipe as ops.json was used: %d", code)
		}
		if w := call(h, "GET", "/api/servers/s/players", "", ck); w.Code != 409 {
			t.Errorf("reading through a link: %d", w.Code)
		}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("hung on the pipe")
	}
	if after, _ := os.ReadFile(secret); string(after) != string(before) {
		t.Error("the file outside the folder changed")
	}
	if i, err := os.Lstat(filepath.Join(dir, whitelistFile)); err != nil || i.Mode()&os.ModeSymlink == 0 {
		t.Error("the link was replaced or removed")
	}
}

func TestMojangLookup(t *testing.T) {
	old := httpClient.Transport
	t.Cleanup(func() { httpClient.Transport = old })
	var hosts []string
	answer := map[string]func() (int, string){}
	httpClient.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		hosts = append(hosts, r.URL.Host)
		f := answer[r.URL.Host]
		if f == nil {
			return nil, errors.New("unreachable")
		}
		code, body := f()
		return &http.Response{StatusCode: code, Status: http.StatusText(code), Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}}, nil
	})
	ok := func() (int, string) { return 200, `{"id":"069a79f444e94726a5befca90e38aaf5","name":"Notch"}` }

	answer["api.minecraftservices.com"] = ok
	if name, uuid, err := mojangLookup(context.Background(), "notch"); err != nil || name != "Notch" || uuid != notchUUID {
		t.Errorf("found: %q %q %v", name, uuid, err)
	}
	answer["api.minecraftservices.com"] = func() (int, string) { return 404, `{"errorMessage":"Couldn't find any profile"}` }
	if _, _, err := mojangLookup(context.Background(), "nobody"); !errors.Is(err, errNoAccount) {
		t.Errorf("not found: %v", err)
	}
	// The first place failing falls back to the second.
	hosts = nil
	answer["api.minecraftservices.com"] = func() (int, string) { return 500, "" }
	answer["api.mojang.com"] = ok
	if name, _, err := mojangLookup(context.Background(), "notch"); err != nil || name != "Notch" || len(hosts) != 2 {
		t.Errorf("fallback: %q %v %v", name, err, hosts)
	}
	// A strange answer is not trusted.
	answer["api.mojang.com"] = func() (int, string) { return 200, `{"id":"../../etc","name":"Notch\nop"}` }
	var down errLookup
	if _, _, err := mojangLookup(context.Background(), "notch"); !errors.As(err, &down) {
		t.Errorf("odd answer: %v", err)
	}
	delete(answer, "api.minecraftservices.com")
	delete(answer, "api.mojang.com")
	if _, _, err := mojangLookup(context.Background(), "notch"); !errors.As(err, &down) {
		t.Errorf("no network: %v", err)
	}
}
