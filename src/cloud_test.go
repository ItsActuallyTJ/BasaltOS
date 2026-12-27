package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var testCloud = CloudRequest{Endpoint: "https://s3.example.com", Region: "us-west-004", Bucket: "worlds", KeyID: "keyid123", Secret: "secret123456"}

func cloudRig(t *testing.T, f *fakeS3) *App {
	t.Helper()
	a := backupRig(t)
	a.backups.cloudHTTP = &http.Client{Transport: f}
	return a
}

func TestCloudSetupMakesAKeyAndChecksIt(t *testing.T) {
	f := newFakeS3("worlds")
	a := cloudRig(t, f)
	ctx := context.Background()
	key, err := a.backups.cloudSetup(ctx, testCloud)
	if err != nil || !strings.HasPrefix(key, "BASALT-") {
		t.Fatalf("setup: %q %v", key, err)
	}
	if i, err := os.Stat(a.backups.secretsPath()); err != nil || i.Mode().Perm() != 0o600 {
		t.Errorf("secrets file: %v %v", i, err)
	}
	raw, _ := os.ReadFile(a.cfg.statePath())
	if bytes.Contains(raw, []byte("secret123456")) {
		t.Error("the secret ended up in the settings file")
	}
	if !a.store.view().Cloud.On || a.store.view().Cloud.CapMB != 0 || a.backups.cloudCap() != 9e9 {
		t.Errorf("settings: %+v", a.store.view().Cloud)
	}
	if check := f.objects[cloudKeyCheck]; check == nil || bytes.Contains(check, []byte(keyCheckText)) {
		t.Error("the key check is missing or readable without the key")
	}
	if shown, _ := a.backups.recoveryKey(); shown != key {
		t.Error("the saved key isn't the one shown")
	}
	// Changing the limit later needs neither the secret nor a new key.
	again := testCloud
	again.Secret, again.CapGB = "", 5
	if k, err := a.backups.cloudSetup(ctx, again); err != nil || k != "" || a.backups.cloudCap() != 5e9 {
		t.Errorf("changing the limit: %q %v %d", k, err, a.backups.cloudCap())
	}

	// Another machine (or this one after a reinstall) needs the same key.
	other := cloudRig(t, f)
	if _, err := other.backups.cloudSetup(ctx, testCloud); !errors.Is(err, errNeedKey) {
		t.Errorf("no key given: %v", err)
	}
	_, wrong, _ := newRecoveryKey()
	withKey := testCloud
	withKey.RecoveryKey = wrong
	if _, err := other.backups.cloudSetup(ctx, withKey); err == nil || !strings.Contains(err.Error(), "doesn't open") {
		t.Errorf("wrong key: %v", err)
	}
	withKey.RecoveryKey = strings.ToLower(key)
	if k, err := other.backups.cloudSetup(ctx, withKey); err != nil || k != "" {
		t.Errorf("right key: %q %v", k, err)
	}
	if other.store.view().Cloud.On != true {
		t.Error("not turned on")
	}

	f.fail = func(*http.Request) *http.Response { return s3Fail(403, "InvalidAccessKeyId", "") }
	if _, err := cloudRig(t, f).backups.cloudSetup(ctx, testCloud); err == nil || !strings.Contains(err.Error(), "didn't accept the key") {
		t.Errorf("bad key: %v", err)
	}
	bad := testCloud
	bad.Endpoint = "http://s3.example.com"
	if _, err := a.backups.cloudSetup(ctx, bad); err == nil || !strings.Contains(err.Error(), "endpoint") {
		t.Errorf("plain http: %v", err)
	}

	if err := a.backups.cloudOff(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(a.backups.secretsPath()); err == nil {
		t.Error("turning it off kept the keys")
	}
	if _, err := a.backups.recoveryKey(); err == nil {
		t.Error("a key is shown after turning off")
	}
}

// addServer gives the rig a second server with a world of its own.
func addServer(t *testing.T, a *App, id string, world []byte) {
	t.Helper()
	a.store.update(func(s *Settings) {
		s.Servers = append(s.Servers, &ServerConfig{ID: id, Name: strings.ToUpper(id), Kind: "paper", Version: "1.21.4", Port: 25570, MemoryMB: 1024, Java: 21, Installed: true})
	})
	a.mgr.live[id] = newLive(id)
	dir := a.cfg.serverDir(id)
	os.MkdirAll(filepath.Join(dir, "world"), 0o755)
	os.WriteFile(filepath.Join(dir, "world", "data.bin"), world, 0o644)
}

func randomBytes(n int) []byte {
	b := make([]byte, n)
	rand.Read(b)
	return b
}

func syncNow(a *App) {
	a.backups.work.Lock()
	a.backups.cloudSyncLocked()
	a.backups.work.Unlock()
}

func TestCloudUploadsOnlyChosenServers(t *testing.T) {
	f := newFakeS3("worlds")
	a := cloudRig(t, f)
	key, err := a.backups.cloudSetup(context.Background(), testCloud)
	if err != nil {
		t.Fatal(err)
	}
	master, _ := parseRecoveryKey(key)
	addServer(t, a, "t", []byte("other world"))
	a.backups.setCloudServer("s", true)
	info, _ := a.backups.backup("s", "manual")
	a.backups.backup("t", "manual")
	syncNow(a)

	stamp := info.Created.Format(stampLayout)
	base := cloudRoot + a.backups.machineID() + "/"
	sealed, ok := f.objects[base+"s/"+stamp+sealedTar]
	if !ok || f.objects[base+"s/"+stamp+sealedJSON] == nil {
		t.Fatalf("server s wasn't uploaded; bucket has %d objects", len(f.objects))
	}
	for k := range f.objects {
		if strings.Contains(k, "/t/") {
			t.Errorf("server t wasn't chosen but %s was uploaded", k)
		}
	}
	local, _ := os.ReadFile(filepath.Join(a.backups.dir, "s", stamp+".tar.gz"))
	var back bytes.Buffer
	if err := unseal(master, bytes.NewReader(sealed), &back); err != nil || !bytes.Equal(back.Bytes(), local) {
		t.Errorf("the cloud copy doesn't open to the backup: %v", err)
	}
	if bytes.Contains(sealed, local[:64]) {
		t.Error("the cloud copy isn't sealed")
	}
	v := a.backups.view().Cloud
	if v.UsedMB != 0 || v.Last == 0 || v.Problem != "" || len(v.Servers) != 2 || !v.Servers[0].On || v.Servers[0].Uploaded != info.Created.Unix() || v.Servers[1].Uploaded != 0 {
		t.Errorf("view: %+v", v)
	}
	// Nothing new: only the machine's description is written again.
	before := f.puts
	syncNow(a)
	if f.puts != before+1 {
		t.Errorf("a second round uploaded %d files", f.puts-before)
	}
	// A nightly round uploads; one before an update doesn't wait for it.
	a.backups.setCloudServer("t", true)
	before = f.puts
	a.backups.all("before-update", false)
	if f.puts != before {
		t.Error("uploaded before an update")
	}
	a.backups.now = func() time.Time { return time.Now().Add(2 * time.Second) }
	a.backups.all("nightly", false)
	n := 0
	for k := range f.objects {
		if strings.Contains(k, "/t/") {
			n++
		}
	}
	if n != 2 {
		t.Errorf("the nightly round didn't upload server t: %d files", n)
	}
}

func TestCloudStaysUnderTheLimit(t *testing.T) {
	f := newFakeS3("worlds")
	a := cloudRig(t, f)
	req := testCloud
	req.CapGB = 1
	a.backups.cloudSetup(context.Background(), req)
	a.store.update(func(s *Settings) { s.Cloud.CapMB = 1 }) // 1 MB, so small worlds can fill it
	world := filepath.Join(a.cfg.serverDir("s"), "world", "noise.bin")
	base := cloudRoot + a.backups.machineID() + "/"
	a.backups.setCloudServer("s", true)
	count := func(server string) (n int) {
		for k := range f.objects {
			if strings.HasPrefix(k, base+server+"/") && strings.HasSuffix(k, sealedJSON) {
				n++
			}
		}
		return
	}

	// A leftover from an upload that was cut off goes.
	f.objects[base+"s/20200101T000000.000Z"+sealedTar] = []byte("half")
	os.WriteFile(world, randomBytes(600_000), 0o644)
	first, _ := a.backups.backup("s", "manual")
	syncNow(a)
	if _, ok := f.objects[base+"s/20200101T000000.000Z"+sealedTar]; ok {
		t.Error("a piece of a cut-off upload was kept")
	}
	if v := a.backups.view().Cloud; v.Problem != "" || v.UsedMB > 1 {
		t.Errorf("view: %+v", v)
	}
	// The next backup doesn't fit beside it, so the copy already up stays
	// and the page says what limit would do (#141).
	os.WriteFile(world, randomBytes(600_000), 0o644)
	a.backups.now = func() time.Time { return time.Now().Add(2 * time.Second) }
	second, _ := a.backups.backup("s", "manual")
	syncNow(a)
	if count("s") != 1 || f.objects[base+"s/"+first.Created.Format(stampLayout)+sealedJSON] == nil || f.objects[base+"s/"+second.Created.Format(stampLayout)+sealedTar] != nil {
		t.Errorf("after the second backup: %d copies", count("s"))
	}
	if p := a.backups.view().Cloud.Problem; !strings.Contains(p, "old copy is kept") || !strings.Contains(p, "A limit of 1 GB would be enough") {
		t.Errorf("problem: %q", p)
	}
	// Room was made before each upload, so the bucket never went over (#104).
	if f.peak > 1_000_000 {
		t.Errorf("the bucket held %d bytes at one point, over the 1 MB limit", f.peak)
	}
	// With room for both, the new one goes up beside it.
	a.store.update(func(s *Settings) { s.Cloud.CapMB = 2 })
	syncNow(a)
	if count("s") != 2 || f.objects[base+"s/"+second.Created.Format(stampLayout)+sealedJSON] == nil {
		t.Errorf("with room for both: %d copies", count("s"))
	}
	if p := a.backups.view().Cloud.Problem; p != "" {
		t.Errorf("problem: %q", p)
	}
	a.store.update(func(s *Settings) { s.Cloud.CapMB = 1 })

	// A second server that doesn't fit next to the first is reported, not uploaded.
	addServer(t, a, "t", randomBytes(600_000))
	a.backups.setCloudServer("t", true)
	a.backups.backup("t", "manual")
	syncNow(a)
	if count("t") != 0 || count("s") != 1 {
		t.Errorf("copies: s %d, t %d", count("s"), count("t"))
	}
	if p := a.backups.view().Cloud.Problem; !strings.Contains(p, "doesn't fit under your cloud limit") {
		t.Errorf("problem: %q", p)
	}

	// One backup bigger than the whole limit is reported too.
	a.backups.setCloudServer("t", false)
	os.WriteFile(world, randomBytes(1_500_000), 0o644)
	a.backups.now = func() time.Time { return time.Now().Add(4 * time.Second) }
	a.backups.backup("s", "manual")
	syncNow(a)
	if p := a.backups.view().Cloud.Problem; !strings.Contains(p, "more than your cloud limit") {
		t.Errorf("problem: %q", p)
	}
	if count("s") != 1 {
		t.Error("the copy already in the cloud was removed to make room for one that can't fit")
	}
}

func TestCloudProblemsAreShown(t *testing.T) {
	f := newFakeS3("worlds")
	a := cloudRig(t, f)
	a.backups.cloudSetup(context.Background(), testCloud)
	a.backups.setCloudServer("s", true)
	a.backups.backup("s", "manual")
	f.fail = func(r *http.Request) *http.Response {
		if r.Method == "PUT" && strings.HasSuffix(r.URL.Path, sealedTar) {
			return s3Fail(403, "AccessDenied", "")
		}
		return nil
	}
	syncNow(a)
	if p := a.backups.view().Cloud.Problem; !strings.Contains(p, "Survival wasn't uploaded") || !strings.Contains(p, "isn't allowed") {
		t.Errorf("problem: %q", p)
	}
	f.fail = func(*http.Request) *http.Response { return s3Fail(500, "InternalError", "down") }
	syncNow(a)
	if p := a.backups.view().Cloud.Problem; !strings.Contains(p, "Couldn't reach your cloud storage") {
		t.Errorf("problem: %q", p)
	}
	os.Remove(a.backups.secretsPath())
	syncNow(a)
	if p := a.backups.view().Cloud.Problem; !strings.Contains(p, "setting up again") {
		t.Errorf("problem: %q", p)
	}
}

// A failed upload leaves the server's copy already in the cloud (#141).
func TestFailedUploadKeepsTheOldCopy(t *testing.T) {
	f := newFakeS3("worlds")
	a := cloudRig(t, f)
	a.backups.cloudSetup(context.Background(), testCloud)
	a.store.update(func(s *Settings) { s.Cloud.CapMB = 1 })
	world := filepath.Join(a.cfg.serverDir("s"), "world", "noise.bin")
	base := cloudRoot + a.backups.machineID() + "/"
	a.backups.setCloudServer("s", true)
	os.WriteFile(world, randomBytes(300_000), 0o644)
	first, _ := a.backups.backup("s", "manual")
	syncNow(a)
	old := base + "s/" + first.Created.Format(stampLayout) + sealedJSON
	if f.objects[old] == nil {
		t.Fatal("the first copy didn't go up")
	}
	a.backups.now = func() time.Time { return time.Now().Add(2 * time.Second) }
	a.backups.backup("s", "manual")
	f.fail = func(r *http.Request) *http.Response {
		if r.Method == "PUT" && strings.HasSuffix(r.URL.Path, sealedTar) {
			return s3Fail(500, "InternalError", "down")
		}
		return nil
	}
	syncNow(a)
	if f.objects[old] == nil {
		t.Error("the copy already in the cloud went, and the new one didn't arrive")
	}
	if p := a.backups.view().Cloud.Problem; !strings.Contains(p, "Survival wasn't uploaded") {
		t.Errorf("problem: %q", p)
	}
}
