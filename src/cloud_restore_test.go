package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// cloudMachine sets up a machine with cloud backups on the given bucket,
// using key if one is given, and returns the key it uses.
func cloudMachine(t *testing.T, f *fakeS3, key string) (*App, string) {
	t.Helper()
	a := cloudRig(t, f)
	req := testCloud
	req.RecoveryKey = key
	shown, err := a.backups.cloudSetup(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if key == "" {
		key = shown
	}
	return a, key
}

func TestRestoreAnotherMachineFromCloud(t *testing.T) {
	f := newFakeS3("worlds")
	old, key := cloudMachine(t, f, "")
	old.store.updateServer("s", func(c *ServerConfig) {
		c.Ports = []PortRule{{Note: "map", Proto: "tcp", Port: 8123}}
	})
	old.backups.setCloudServer("s", true)
	if _, err := old.backups.backup("s", "manual"); err != nil {
		t.Fatal(err)
	}
	syncNow(old)
	oldID := old.backups.machineID()

	// The old machine is gone; a fresh one joins the bucket with its key.
	fresh, _ := cloudMachine(t, f, key)
	fresh.store.update(func(s *Settings) { s.Servers = nil })
	delete(fresh.mgr.live, "s")
	os.RemoveAll(fresh.cfg.serverDir("s"))
	fakeServerFiles(fresh)
	if fresh.backups.machineID() == oldID {
		t.Fatal("both machines have the same id")
	}

	groups, err := fresh.backups.cloudBackups()
	if err != nil || len(groups) != 1 {
		t.Fatalf("groups %+v %v", groups, err)
	}
	g := groups[0]
	if g.Machine != oldID || g.ThisMachine || g.Here || g.Name != "Survival" || len(g.Backups) != 1 || g.MachineName == "" {
		t.Errorf("group %+v", g)
	}
	if err := fresh.backups.restoreCloudMachine(oldID, false); err == nil {
		t.Error("restored without the EULA")
	}
	if err := fresh.backups.restoreCloudMachine(oldID, true); err != nil {
		t.Fatal(err)
	}
	waitIdle(t, fresh.backups)
	var got *ServerConfig
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end) && got == nil; time.Sleep(10 * time.Millisecond) {
		for _, s := range fresh.store.view().Servers {
			if s.Installed {
				got = s
			}
		}
	}
	if got == nil {
		t.Fatalf("nothing restored: %+v", fresh.backups.view())
	}
	settle(t, fresh, got.ID)
	if got.Name != "Survival" || len(got.Ports) != 1 || got.Ports[0].Port != 8123 {
		t.Errorf("restored server %+v", got)
	}
	if b, _ := os.ReadFile(filepath.Join(fresh.cfg.serverDir(got.ID), "world/level.dat")); string(b) != "level" {
		t.Error("the world didn't come back")
	}
	// The copy now sits on this machine too, and stays in the cloud.
	if len(fresh.backups.stored()) != 1 {
		t.Error("the backup wasn't downloaded")
	}
	if groups, _ := fresh.backups.cloudBackups(); len(groups) != 1 || !groups[0].Here {
		t.Errorf("after the restore: %+v", groups)
	}
	if err := fresh.backups.restoreCloudMachine(oldID, true); err == nil {
		t.Error("restored twice")
	}
}

func TestCloudRestoreRefusesDamagedCopies(t *testing.T) {
	f := newFakeS3("worlds")
	a, _ := cloudMachine(t, f, "")
	fakeServerFiles(a)
	a.backups.setCloudServer("s", true)
	info, _ := a.backups.backup("s", "manual")
	syncNow(a)
	stamp := info.Created.Format(stampLayout)
	me := a.backups.machineID()
	tarKey := cloudRoot + me + "/s/" + stamp + sealedTar
	good := bytes.Clone(f.objects[tarKey])
	a.backups.remove(storedBackup{"s", stamp, *info})

	// A flipped byte fails to open, and leaves nothing behind.
	bad := bytes.Clone(good)
	bad[len(bad)/2] ^= 1
	f.objects[tarKey] = bad
	a.backups.work.Lock()
	_, err := a.backups.importFromCloud(me, "s", stamp)
	a.backups.work.Unlock()
	if err == nil || !strings.Contains(err.Error(), "damaged") {
		t.Errorf("flipped byte: %v", err)
	}
	if len(a.backups.stored()) != 0 {
		t.Error("a damaged copy was kept")
	}
	if left, _ := filepath.Glob(filepath.Join(a.backups.dir, "s", ".part-*")); len(left) != 0 {
		t.Errorf("leftovers: %v", left)
	}

	// Cut short also fails.
	f.objects[tarKey] = good[:len(good)-100]
	a.backups.work.Lock()
	_, err = a.backups.importFromCloud(me, "s", stamp)
	a.backups.work.Unlock()
	if err == nil {
		t.Error("a cut copy was accepted")
	}

	// Names from a request are checked before anything is fetched.
	before := f.gets
	a.backups.work.Lock()
	_, err = a.backups.importFromCloud(me, "../s", stamp)
	a.backups.work.Unlock()
	if err == nil || f.gets != before {
		t.Errorf("bad name: %v, %d requests", err, f.gets-before)
	}

	// The whole copy works, and the restore uses it like any other.
	f.objects[tarKey] = good
	if err := a.backups.restoreFromCloud(me, "s", stamp, RestoreRequest{Mode: "replace"}); err != nil {
		t.Fatal(err)
	}
	if v := waitIdle(t, a.backups); v.Problem != "" {
		t.Errorf("restore: %s", v.Problem)
	}
	if len(a.backups.stored()) < 1 {
		t.Error("the copy wasn't downloaded")
	}
}

func TestCloudCopiesOfAnotherKeyAreLeftOut(t *testing.T) {
	f := newFakeS3("worlds")
	a, _ := cloudMachine(t, f, "")
	a.backups.setCloudServer("s", true)
	a.backups.backup("s", "manual")
	syncNow(a)
	// Someone else's machine shares the bucket with another key.
	otherKey, _, _ := newRecoveryKey()
	sealed, _ := sealBytes(otherKey, []byte(`{"size":1}`))
	f.objects[cloudRoot+"basalt-ffffff/x/20260101T000000.000Z"+sealedJSON] = sealed
	f.objects[cloudRoot+"basalt-ffffff/x/20260101T000000.000Z"+sealedTar] = []byte("not sealed")
	groups, err := a.backups.cloudBackups()
	if err != nil || len(groups) != 1 || !groups[0].ThisMachine {
		t.Errorf("groups %+v %v", groups, err)
	}
}

func TestDeleteFromCloud(t *testing.T) {
	f := newFakeS3("worlds")
	a, _ := cloudMachine(t, f, "")
	a.backups.setCloudServer("s", true)
	info, _ := a.backups.backup("s", "manual")
	syncNow(a)
	stamp := info.Created.Format(stampLayout)
	me := a.backups.machineID()
	if a.backups.view().Cloud.Servers[0].Uploaded == 0 {
		t.Fatal("not uploaded")
	}
	if err := a.backups.deleteFromCloud(me, "s", stamp); err != nil {
		t.Fatal(err)
	}
	for k := range f.objects {
		if strings.Contains(k, "/s/") {
			t.Errorf("%s is still there", k)
		}
	}
	if v := a.backups.view().Cloud; v.Servers[0].Uploaded != 0 || v.UsedMB != 0 {
		t.Errorf("view after delete: %+v", v)
	}
	if err := a.backups.deleteFromCloud(me, "s/../..", stamp); err == nil {
		t.Error("bad name accepted")
	}
	a.backups.cloudOff()
	if err := a.backups.deleteFromCloud(me, "s", stamp); err == nil {
		t.Error("deleted with cloud backups off")
	}
	if _, err := a.backups.cloudBackups(); err == nil {
		t.Error("listed with cloud backups off")
	}
}
