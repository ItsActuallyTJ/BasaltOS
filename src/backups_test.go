package main

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// backupRig is a dev-mode app with one installed server, "s", whose folder
// holds a world, a plugin, the files BasaltOS downloads, and things a plugin
// could plant: a link out of the folder and a named pipe.
func backupRig(t *testing.T) *App {
	t.Helper()
	a := testApp(t)
	a.store.update(func(s *Settings) {
		s.Servers = []*ServerConfig{{ID: "s", Name: "Survival", Kind: "paper", Version: "1.21.4", Port: 25565, MemoryMB: 2048, Java: 21, Installed: true}}
	})
	a.mgr = newManager(a.cfg, a.store)
	a.mgr.javas = map[int]string{21: "/nonexistent/java"}
	a.backups = newBackups(a.cfg, a.store, a.mgr)
	a.mgr.lastBackup = a.backups.lastBackup
	dir := a.cfg.serverDir("s")
	for name, body := range map[string]string{
		"world/level.dat": "level", "world/region/r.0.0.mca": strings.Repeat("chunk", 1000), "plugins/Essentials.jar": "plugin",
		"server.properties": "server-port=25565\n", "server.jar": "paper", "eula.txt": "eula=true", "logs/latest.log": "log",
		"libraries/big.jar": "lib", "cache/mojang.jar": "mojang", "versions/1.21.4/paper.jar": "v", ".basalt-upload-x": "half",
		"config/libraries/keep.txt": "nested folders with these names stay",
	} {
		p := filepath.Join(dir, name)
		os.MkdirAll(filepath.Dir(p), 0o755)
		os.WriteFile(p, []byte(body), 0o644)
	}
	os.Symlink("/etc/passwd", filepath.Join(dir, "plugins", "passwd"))
	syscall.Mkfifo(filepath.Join(dir, "world", "pipe"), 0o644)
	return a
}

// archiveFiles reads a backup's file names and contents.
func archiveFiles(t *testing.T, file string) (map[string]string, *BackupManifest) {
	t.Helper()
	f, err := os.Open(file)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(gz)
	out := map[string]string{}
	var m *BackupManifest
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(tr)
		if h.Name == backupManifest {
			m = &BackupManifest{}
			json.Unmarshal(b, m)
			continue
		}
		if h.Typeflag == tar.TypeReg {
			out[strings.TrimPrefix(h.Name, backupFilesDir)] = string(b)
		}
	}
	return out, m
}

func TestBackupOfStoppedServer(t *testing.T) {
	a := backupRig(t)
	done := make(chan error)
	var info *backupInfo
	go func() {
		var err error
		info, err = a.backups.backup("s", "manual")
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the backup hung, probably on the named pipe")
	}
	list := a.backups.stored()
	if len(list) != 1 {
		t.Fatalf("%d backups", len(list))
	}
	files, m := archiveFiles(t, list[0].archive(a.backups.dir))
	var names []string
	for n := range files {
		names = append(names, n)
	}
	sort.Strings(names)
	want := []string{"config/libraries/keep.txt", "plugins/Essentials.jar", "server.properties", "world/level.dat", "world/region/r.0.0.mca"}
	if strings.Join(names, " ") != strings.Join(want, " ") {
		t.Errorf("archive holds %v, want %v", names, want)
	}
	if m == nil || m.Server.Kind != "paper" || m.Server.Version != "1.21.4" || m.Reason != "manual" || m.Files != 10 {
		t.Errorf("manifest %+v", m)
	}
	if sum, _ := fileSHA256(list[0].archive(a.backups.dir)); sum != info.SHA256 {
		t.Error("checksum doesn't match the archive")
	}
	if last := a.backups.lastBackup()["s"]; last == 0 {
		t.Error("the server page doesn't know about the backup")
	}
	if v := a.mgr.views(); v[0].LastBackup == 0 {
		t.Error("ServerView has no LastBackup")
	}
}

// liveServer pretends server s is running: it reads commands from stdin and
// answers save-all like the game, unless quiet.
func liveServer(t *testing.T, a *App, quiet bool) (cmds *[]string, mu *sync.Mutex) {
	l := a.mgr.get("s")
	r, w := io.Pipe()
	l.mu.Lock()
	l.status, l.stdin = Running, w
	l.mu.Unlock()
	cmds, mu = &[]string{}, &sync.Mutex{}
	go func() {
		s := bufio.NewScanner(r)
		for s.Scan() {
			mu.Lock()
			*cmds = append(*cmds, s.Text())
			mu.Unlock()
			if s.Text() == "save-all flush" && !quiet {
				time.Sleep(50 * time.Millisecond)
				l.addLine("[12:00:00] [Server thread/INFO]: Saved the game")
			}
		}
	}()
	t.Cleanup(func() { w.Close() })
	return cmds, mu
}

func TestBackupOfRunningServerPausesSaving(t *testing.T) {
	a := backupRig(t)
	cmds, mu := liveServer(t, a, false)
	// Watch what the server was told while the archive was being written.
	var during []string
	a.backups.now = func() time.Time {
		mu.Lock()
		during = append([]string{}, *cmds...)
		mu.Unlock()
		return time.Now()
	}
	if _, err := a.backups.backup("s", "nightly"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	mu.Lock()
	got := strings.Join(*cmds, ",")
	mu.Unlock()
	if got != "save-off,save-all flush,save-on" {
		t.Errorf("commands %q", got)
	}
	_ = during
	lines := strings.Join(a.mgr.get("s").tail(10), "\n")
	if !strings.Contains(lines, "saving is paused") || !strings.Contains(lines, "Backed up") {
		t.Errorf("console: %s", lines)
	}
}

func TestBackupCarriesOnWithoutConfirmation(t *testing.T) {
	a := backupRig(t)
	a.backups.saveWait = 200 * time.Millisecond
	cmds, mu := liveServer(t, a, true)
	if _, err := a.backups.backup("s", "manual"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if strings.Join(*cmds, ",") != "save-off,save-all flush,save-on" {
		t.Errorf("commands %v", *cmds)
	}
	if !strings.Contains(strings.Join(a.mgr.get("s").tail(10), "\n"), "didn't confirm") {
		t.Error("no note in the console")
	}
}

// writeTar makes a hostile archive by hand.
func writeTar(t *testing.T, entries []tar.Header, bodies map[string]string) string {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, h := range entries {
		body := bodies[h.Name]
		h.Size = int64(len(body))
		if h.Typeflag != tar.TypeReg {
			h.Size = 0
		}
		h.Mode = 0o644
		tw.WriteHeader(&h)
		if h.Typeflag == tar.TypeReg {
			tw.Write([]byte(body))
		}
	}
	tw.Close()
	gz.Close()
	p := filepath.Join(t.TempDir(), "x.tar.gz")
	os.WriteFile(p, buf.Bytes(), 0o600)
	return p
}

func TestRestoreTreatsArchiveAsHostile(t *testing.T) {
	outside := t.TempDir()
	file := writeTar(t, []tar.Header{
		{Name: "files/world/level.dat", Typeflag: tar.TypeReg},
		{Name: "files/../../escape.txt", Typeflag: tar.TypeReg},
		{Name: "/etc/evil", Typeflag: tar.TypeReg},
		{Name: "files/link", Typeflag: tar.TypeSymlink, Linkname: outside},
		{Name: "files/link/through.txt", Typeflag: tar.TypeReg},
		{Name: "files/server.jar", Typeflag: tar.TypeReg},
		{Name: "files/dev", Typeflag: tar.TypeChar},
		{Name: "not-files/x", Typeflag: tar.TypeReg},
	}, map[string]string{"files/world/level.dat": "level", "files/../../escape.txt": "x", "/etc/evil": "x",
		"files/link/through.txt": "x", "files/server.jar": "fake", "not-files/x": "x"})
	dir := filepath.Join(t.TempDir(), "new")
	os.Mkdir(dir, 0o755)
	if err := (backupArchive{file: file, limit: 1 << 20}).unpack(dir); err != nil {
		t.Fatal(err)
	}
	var got []string
	filepath.Walk(dir, func(p string, i os.FileInfo, _ error) error {
		if !i.IsDir() {
			rel, _ := filepath.Rel(dir, p)
			got = append(got, rel+":"+i.Mode().Type().String())
		}
		return nil
	})
	sort.Strings(got)
	// The link entry is skipped, so link/through.txt lands in a plain folder.
	if strings.Join(got, " ") != "link/through.txt:---------- world/level.dat:----------" {
		t.Errorf("unpacked %v", got)
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Error("something was written outside the folder")
	}
	// An archive that unpacks to more than it should is stopped.
	big := writeTar(t, []tar.Header{{Name: "files/a", Typeflag: tar.TypeReg}}, map[string]string{"files/a": strings.Repeat("x", 2000)})
	dir2 := filepath.Join(t.TempDir(), "n")
	os.Mkdir(dir2, 0o755)
	if err := (backupArchive{file: big, limit: 1000}).unpack(dir2); err == nil || !strings.Contains(err.Error(), "more than") {
		t.Errorf("oversized: %v", err)
	}
	// Garbage is reported, not unpacked.
	junk := filepath.Join(t.TempDir(), "junk")
	os.WriteFile(junk, []byte("not a backup"), 0o600)
	if err := (backupArchive{file: junk, limit: 1000}).unpack(dir2); err == nil || !strings.Contains(err.Error(), "damaged") {
		t.Errorf("junk: %v", err)
	}
}

func waitIdle(t *testing.T, b *Backups) BackupsView {
	t.Helper()
	time.Sleep(20 * time.Millisecond)
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if b.work.TryLock() {
			b.work.Unlock()
			return b.view()
		}
	}
	t.Fatal("the restore didn't finish")
	return BackupsView{}
}

func fakeServerFiles(a *App) {
	a.backups.resolve = func(context.Context, BackupServer) (*Artifact, error) {
		return &Artifact{Build: "99", Java: 21}, nil
	}
	a.mgr.fetch = func(_ context.Context, _ *Artifact, path string, _ func(int64, int64)) error {
		return os.WriteFile(path, []byte("downloaded"), 0o644)
	}
}

func TestRestoreReplacesAndCanBeUndone(t *testing.T) {
	a := backupRig(t)
	fakeServerFiles(a)
	info, err := a.backups.backup("s", "manual")
	if err != nil {
		t.Fatal(err)
	}
	stamp := info.Created.Format(stampLayout)
	dir := a.cfg.serverDir("s")
	// The world is griefed and the version changed after the backup.
	os.Remove(filepath.Join(dir, "world/level.dat"))
	os.WriteFile(filepath.Join(dir, "world/griefed.txt"), []byte("oops"), 0o644)
	a.store.updateServer("s", func(c *ServerConfig) { c.Version = "1.21.5" })
	a.backups.now = func() time.Time { return time.Now().Add(time.Second) } // a distinct stamp for the next backup

	if err := a.backups.restore("s", stamp, RestoreRequest{Mode: "replace"}); err != nil {
		t.Fatal(err)
	}
	v := waitIdle(t, a.backups)
	if v.Problem != "" {
		t.Fatalf("problem: %s", v.Problem)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "world/level.dat")); string(b) != "level" {
		t.Error("the world wasn't restored")
	}
	if _, err := os.Stat(filepath.Join(dir, "world/griefed.txt")); err == nil {
		t.Error("a file from after the backup is still there")
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "server.jar")); string(b) != "downloaded" {
		t.Error("the server files weren't downloaded again")
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "eula.txt")); !strings.Contains(string(b), "eula=true") {
		t.Error("no eula.txt")
	}
	if c := a.store.server("s"); c.Version != "1.21.4" || c.Build != "99" || !c.Installed {
		t.Errorf("settings after restore: %+v", c)
	}
	if _, err := os.Stat(dir + rebuildMarker); err == nil || a.store.server("s").Rebuilt == "" {
		t.Error("a finished restore left its marker, or didn't record its token")
	}
	if _, err := os.Stat(dir + ".before-restore"); err == nil {
		t.Error("the old folder was left behind")
	}
	// The state before the restore was kept as a backup of its own.
	var reasons []string
	for _, s := range a.backups.stored() {
		reasons = append(reasons, s.info.Reason)
	}
	if strings.Join(reasons, ",") != "before-restore,manual" {
		t.Errorf("backups: %v", reasons)
	}
}

// The backup made before a restore can push out the one being restored:
// it counts as a new day, which can drop the oldest of seven, and it takes
// room, which can trim old ones once the room for backups is used up.
func TestRestoreKeepsTheBackupItUses(t *testing.T) {
	now := time.Date(2026, 3, 11, 12, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		name string
		days int  // how old the restored backup is, with one for each day since
		full bool // the room for backups is used up
	}{
		{"oldest of seven days", 7, false},
		{"no room left", 2, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			a := backupRig(t)
			fakeServerFiles(a)
			b := a.backups
			at := now.AddDate(0, 0, -c.days)
			b.now = func() time.Time { return at }
			info, err := b.backup("s", "manual")
			if err != nil {
				t.Fatal(err)
			}
			stamp := info.Created.Format(stampLayout)
			for d := 1; d < c.days; d++ {
				fakeBackup(t, b, "s", now.AddDate(0, 0, -d), 1000)
			}
			if c.full {
				// Another server's only backup, which is never trimmed.
				fakeBackup(t, b, "other", now.AddDate(0, 0, -1), int(b.capBytes()))
			}
			os.Remove(filepath.Join(a.cfg.serverDir("s"), "world/level.dat"))

			at = now
			if err := b.restore("s", stamp, RestoreRequest{Mode: "replace"}); err != nil {
				t.Fatal(err)
			}
			if v := waitIdle(t, b); v.Problem != "" {
				t.Fatalf("problem: %s", v.Problem)
			}
			if got, _ := os.ReadFile(filepath.Join(a.cfg.serverDir("s"), "world/level.dat")); string(got) != "level" {
				t.Error("the world wasn't restored")
			}
			if _, err := b.find("s", stamp); err != nil {
				t.Error("the restored backup is gone")
			}
			// Afterwards the usual rules apply to it again.
			b.prune()
			if _, err := b.find("s", stamp); err == nil {
				t.Error("the backup is still kept once the restore is done")
			}
		})
	}
}

func TestFailedRestoreChangesNothing(t *testing.T) {
	a := backupRig(t)
	fakeServerFiles(a)
	info, _ := a.backups.backup("s", "manual")
	dir := a.cfg.serverDir("s")
	os.WriteFile(filepath.Join(dir, "world/newer.txt"), []byte("keep me"), 0o644)
	a.mgr.fetch = func(context.Context, *Artifact, string, func(int64, int64)) error {
		return errors.New("the download failed")
	}
	a.backups.now = func() time.Time { return time.Now().Add(time.Second) }
	a.backups.restore("s", info.Created.Format(stampLayout), RestoreRequest{Mode: "replace"})
	v := waitIdle(t, a.backups)
	if !strings.Contains(v.Problem, "download failed") {
		t.Errorf("problem %q", v.Problem)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "world/newer.txt")); string(b) != "keep me" {
		t.Error("the server's folder wasn't put back")
	}
	if l := a.mgr.get("s"); l.status != Stopped {
		t.Errorf("status %s", l.status)
	}
}

func TestRestoreAsNewServer(t *testing.T) {
	a := backupRig(t)
	fakeServerFiles(a)
	info, _ := a.backups.backup("s", "manual")
	stamp := info.Created.Format(stampLayout)
	if err := a.backups.restore("s", stamp, RestoreRequest{Mode: "new", Name: "Copy"}); err == nil {
		t.Error("no EULA, yet restored")
	}
	// A deleted server can only come back as a new one.
	a.store.update(func(s *Settings) { s.Servers = nil })
	if err := a.backups.restore("s", stamp, RestoreRequest{Mode: "replace"}); err == nil || !strings.Contains(err.Error(), "deleted") {
		t.Errorf("replace a deleted server: %v", err)
	}
	if v := a.backups.view(); len(v.Groups) != 1 || !v.Groups[0].Deleted || v.Groups[0].Name != "Survival" {
		t.Errorf("groups %+v", v.Groups)
	}
	if err := a.backups.restore("s", stamp, RestoreRequest{Mode: "new", Name: "Survival again", Eula: true}); err != nil {
		t.Fatal(err)
	}
	waitIdle(t, a.backups)
	var id string
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end) && id == ""; time.Sleep(10 * time.Millisecond) {
		for _, s := range a.store.view().Servers {
			if s.Name == "Survival again" && s.Installed {
				id = s.ID
			}
		}
	}
	if id == "" {
		t.Fatalf("no new server: %+v", a.backups.view())
	}
	if b, _ := os.ReadFile(filepath.Join(a.cfg.serverDir(id), "world/region/r.0.0.mca")); len(b) != 5000 {
		t.Error("the new server doesn't have the world")
	}
}

// fakeBackup writes a sidecar and an archive of size n, made at t.
func fakeBackup(t *testing.T, b *Backups, server string, at time.Time, n int) {
	stamp := at.UTC().Format(stampLayout)
	dir := filepath.Join(b.dir, server)
	os.MkdirAll(dir, 0o700)
	f, _ := os.Create(filepath.Join(dir, stamp+".tar.gz"))
	f.Truncate(int64(n)) // sparse, so a huge one costs nothing
	f.Close()
	j, _ := json.Marshal(backupInfo{BackupManifest: BackupManifest{Created: at, Server: BackupServer{ID: server}}, Size: int64(n)})
	os.WriteFile(filepath.Join(dir, stamp+".json"), j, 0o600)
}

func TestBackupsKept(t *testing.T) {
	a := testApp(t)
	b := a.backups
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	b.now = func() time.Time { return now }
	a.store.update(func(s *Settings) { s.Zone = "UTC" })
	// Two a day for 60 days, plus three in the last hours.
	for d := 0; d < 60; d++ {
		for _, h := range []int{3, 15} {
			if at := now.Add(-time.Duration(d) * 24 * time.Hour).Truncate(24 * time.Hour).Add(time.Duration(h) * time.Hour); at.Before(now) {
				fakeBackup(t, b, "s", at, 10)
			}
		}
	}
	fakeBackup(t, b, "s", now.Add(-time.Hour), 10)
	fakeBackup(t, b, "s", now.Add(-2*time.Hour), 10)
	b.prune()
	var kept []string
	for _, s := range b.stored() {
		kept = append(kept, s.info.Created.Format("01-02 15h"))
	}
	// Everything from the last day, the newest of each of 7 days, then one
	// each from the 4 weeks before (12-12 shares a week with 12-13).
	want := "12-19 11h,12-19 10h,12-19 03h,12-18 15h,12-17 15h,12-16 15h,12-15 15h,12-14 15h,12-13 15h,12-06 15h,11-29 15h"
	if got := strings.Join(kept[:11], ","); got != want {
		t.Errorf("kept\n %s\nwant\n %s", got, want)
	}
	if len(kept) != 13 {
		t.Errorf("kept %d: %v", len(kept), kept)
	}
	// Over the cap, the oldest go, but never a server's only backup.
	b2 := testApp(t).backups
	b2.now = b.now
	fakeBackup(t, b2, "a", now.Add(-time.Hour), 10)
	fakeBackup(t, b2, "b", now.Add(-30*time.Hour), 10)
	limit := b2.capBytes()
	fakeBackup(t, b2, "a", now.Add(-26*time.Hour), int(limit)) // too big to fit with the rest
	b2.prune()
	var left []string
	for _, s := range b2.stored() {
		left = append(left, s.server+" "+s.info.Created.Format("15h"))
	}
	if strings.Join(left, ",") != "a 11h,b 06h" {
		t.Errorf("after the cap: %v", left)
	}
}

func TestNightlyTime(t *testing.T) {
	a := testApp(t)
	b := a.backups
	a.store.update(func(s *Settings) { s.Zone = "America/Los_Angeles" })
	at := time.Date(2026, 12, 19, 20, 0, 0, 0, time.UTC) // 12:00 in Los Angeles
	if n := b.nextRun(at); n.UTC() != time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC) {
		t.Errorf("next run %v", n.UTC())
	}
	if err := b.configure(true, 25); err == nil {
		t.Error("hour 25 accepted")
	}
	b.configure(false, 2)
	if v := b.view(); v.Enabled || v.Hour != 2 || v.Next != 0 || v.Zone != "America/Los_Angeles" {
		t.Errorf("view %+v", v)
	}
}

func TestChangedSince(t *testing.T) {
	a := backupRig(t)
	past := time.Now().Add(-time.Hour)
	if !a.backups.changedSince("s", past) {
		t.Error("new files not noticed")
	}
	if a.backups.changedSince("s", time.Now().Add(time.Hour)) {
		t.Error("nothing changed, yet changed")
	}
	// Only what goes into a backup counts.
	future := time.Now().Add(time.Hour)
	filepath.Walk(a.cfg.serverDir("s"), func(p string, i os.FileInfo, _ error) error {
		if i.Mode().IsRegular() || i.IsDir() { // not through the link to /etc/passwd
			os.Chtimes(p, past, past)
		}
		return nil
	})
	os.Chtimes(filepath.Join(a.cfg.serverDir("s"), "logs/latest.log"), future, future)
	if a.backups.changedSince("s", time.Now().Add(-time.Minute)) {
		t.Error("a new log line counted as a change")
	}
}

// A power cut during a rebuild leaves the old folder aside. At start-up a
// half-made folder goes and the old one comes back; a finished rebuild only
// loses its leftover (#100).
func TestRecoverRebuilds(t *testing.T) {
	a := backupRig(t)
	dir := a.cfg.serverDir("s")
	put := func(p, body string) {
		os.MkdirAll(filepath.Dir(p), 0o755)
		os.WriteFile(p, []byte(body), 0o644)
	}
	read := func(p string) string { b, _ := os.ReadFile(p); return string(b) }
	gone := func(p string) bool { _, err := os.Lstat(p); return os.IsNotExist(err) }

	// Cut off while unpacking: the settings never got the token.
	os.Rename(dir, dir+".before-restore")
	put(filepath.Join(dir, "world", "half.mca"), "half")
	os.WriteFile(dir+rebuildMarker, []byte("token1"), 0o600)
	a.mgr.recoverRebuilds()
	if read(filepath.Join(dir, "world", "level.dat")) != "level" || !gone(filepath.Join(dir, "world", "half.mca")) {
		t.Error("the old folder wasn't put back")
	}
	if !gone(dir+".before-restore") || !gone(dir+rebuildMarker) {
		t.Error("leftovers after putting the old folder back")
	}
	if lines := strings.Join(a.mgr.get("s").tail(10), "\n"); !strings.Contains(lines, "was cut short") {
		t.Errorf("the console doesn't say what happened: %q", lines)
	}

	// Cut off after the settings were written: the new folder stays.
	put(dir+".before-restore/world/level.dat", "old")
	os.WriteFile(dir+rebuildMarker, []byte("token2"), 0o600)
	a.store.updateServer("s", func(c *ServerConfig) { c.Rebuilt = "token2" })
	a.mgr.recoverRebuilds()
	if read(filepath.Join(dir, "world", "level.dat")) != "level" || !gone(dir+".before-restore") || !gone(dir+rebuildMarker) {
		t.Error("a finished rebuild wasn't kept, or its leftovers stayed")
	}

	// Cut off before the old folder was moved: nothing changed.
	os.WriteFile(dir+rebuildMarker, []byte("token3"), 0o600)
	a.mgr.recoverRebuilds()
	if read(filepath.Join(dir, "world", "level.dat")) != "level" || !gone(dir+rebuildMarker) {
		t.Error("an untouched folder was changed")
	}
}

// While its folder is rebuilt the server is reserved, so a start is refused
// (#143). And if the settings can't be saved at the end, the old folder comes
// back and the console doesn't say "Restored" (#144).
func TestRebuildHoldsTheServerAndOwnsUpToFailures(t *testing.T) {
	a := backupRig(t)
	fakeServerFiles(a)
	info, _ := a.backups.backup("s", "manual")
	dir := a.cfg.serverDir("s")
	os.WriteFile(filepath.Join(dir, "world/newer.txt"), []byte("keep me"), 0o644)
	download := a.mgr.fetch
	var startErr error
	var status Status
	a.mgr.fetch = func(ctx context.Context, art *Artifact, path string, p func(int64, int64)) error {
		l := a.mgr.get("s")
		l.mu.Lock()
		status = l.status
		l.mu.Unlock()
		startErr = a.mgr.start("s")
		// Saving settings will fail: a folder stands where the file goes.
		os.Remove(a.store.path)
		os.MkdirAll(filepath.Join(a.store.path, "x"), 0o755)
		return download(ctx, art, path, p)
	}
	a.backups.now = func() time.Time { return time.Now().Add(time.Second) }
	a.backups.restore("s", info.Created.Format(stampLayout), RestoreRequest{Mode: "replace"})
	v := waitIdle(t, a.backups)
	if status != Installing || startErr == nil {
		t.Errorf("during the rebuild: status %s, start gave %v", status, startErr)
	}
	if !strings.Contains(v.Problem, "settings couldn't be saved") {
		t.Errorf("problem %q", v.Problem)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "world/newer.txt")); string(b) != "keep me" {
		t.Error("the old folder wasn't put back")
	}
	if _, err := os.Stat(dir + rebuildMarker); err == nil {
		t.Error("the marker was left")
	}
	l := a.mgr.get("s")
	l.mu.Lock()
	console := strings.Join(l.lines, "\n")
	l.mu.Unlock()
	if strings.Contains(console, "] Restored") || !strings.Contains(console, "The restore didn't work, so the server is as it was") {
		t.Errorf("console:\n%s", console)
	}
	if l.status != Stopped {
		t.Errorf("status after: %s", l.status)
	}
}
