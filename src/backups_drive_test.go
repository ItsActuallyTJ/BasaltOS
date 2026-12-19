package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// withFakeDrive points the rig's backups at a folder standing in for a
// mounted drive. plugged switches it in and out.
func withFakeDrive(t *testing.T, a *App, fs string) (dir string, plugged *bool) {
	dir = t.TempDir()
	on := true
	plugged = &on
	a.backups.driveDev = func(*BackupDrive) (string, error) {
		if !on {
			return "", errors.New("the backup drive isn't plugged in")
		}
		return "/dev/fake1", nil
	}
	a.backups.mount = func(dev, fstype, options string, fn func(string) error) error {
		if dev != "/dev/fake1" {
			t.Errorf("mounted %s", dev)
		}
		return fn(dir)
	}
	a.store.update(func(s *Settings) { s.BackupDrive = &BackupDrive{UUID: "ABCD-1234", FS: fs, Name: "Stick"} })
	return dir, plugged
}

func onDrive(t *testing.T, dir, machine string) []storedBackup {
	return storedIn(filepath.Join(dir, driveFolder, machine))
}

func TestBackupsCopiedToDrive(t *testing.T) {
	a := backupRig(t)
	dir, plugged := withFakeDrive(t, a, "exfat")
	m := a.backups.machineID()
	if !strings.HasPrefix(m, "basalt-") || a.backups.machineID() != m {
		t.Fatalf("machine id %q isn't stable", m)
	}
	if _, err := a.backups.backup("s", "manual"); err != nil {
		t.Fatal(err)
	}
	if got := onDrive(t, dir, m); len(got) != 1 || got[0].info.Server.Name != "Survival" {
		t.Fatalf("on the drive: %+v", got)
	}
	if _, err := os.Stat(filepath.Join(dir, driveFolder, m, "machine.json")); err != nil {
		t.Error("no machine.json")
	}
	if v := a.backups.view(); v.Drive == nil || !v.Drive.Present || v.Drive.LastCopy == 0 || v.Drive.Problem != "" {
		t.Errorf("drive status %+v", v.Drive)
	}

	// Unplugged: the backup still happens here, and is copied later.
	*plugged = false
	a.backups.now = func() time.Time { return time.Now().Add(time.Minute) }
	if _, err := a.backups.backup("s", "manual"); err != nil {
		t.Fatal(err)
	}
	if v := a.backups.view(); v.Drive.Present || !strings.Contains(v.Drive.Problem, "isn't plugged in") {
		t.Errorf("unplugged: %+v", v.Drive)
	}
	*plugged = true
	a.backups.syncDrive()
	if got := onDrive(t, dir, m); len(got) != 2 {
		t.Errorf("after plugging in: %d on the drive", len(got))
	}
}

func TestFAT32TooSmallForBigBackups(t *testing.T) {
	a := backupRig(t)
	dir, _ := withFakeDrive(t, a, "vfat")
	old := fat32Max
	fat32Max = 100
	defer func() { fat32Max = old }()
	a.backups.backup("s", "manual")
	if got := onDrive(t, dir, a.backups.machineID()); len(got) != 0 {
		t.Error("an oversized backup went onto FAT32")
	}
	if p := a.backups.view().Drive.Problem; !strings.Contains(p, "FAT32") || !strings.Contains(p, "Survival") {
		t.Errorf("problem %q", p)
	}
}

// A machine died. Its drive comes to a new machine, which lists the old
// machine's backups and rebuilds its servers, ports and all.
func TestRestoreAnotherMachineFromDrive(t *testing.T) {
	old := backupRig(t)
	old.store.updateServer("s", func(c *ServerConfig) {
		c.Ports = []PortRule{{Note: "map", Proto: "tcp", Port: 8123}}
		c.Relay, c.RelayAsk = true, "tjs-world"
	})
	dir, _ := withFakeDrive(t, old, "exfat")
	if _, err := old.backups.backup("s", "manual"); err != nil {
		t.Fatal(err)
	}
	oldID := old.backups.machineID()

	fresh := testApp(t)
	fresh.mgr.javas = map[int]string{21: "/nonexistent/java"}
	fresh.backups = newBackups(fresh.cfg, fresh.store, fresh.mgr)
	fakeServerFiles(fresh)
	fresh.backups.driveDev = old.backups.driveDev
	fresh.backups.mount = old.backups.mount
	fresh.store.update(func(s *Settings) { s.BackupDrive = &BackupDrive{UUID: "ABCD-1234", FS: "exfat", Name: "Stick"} })

	groups, err := fresh.backups.driveBackups()
	if err != nil || len(groups) != 1 {
		t.Fatalf("groups %+v %v", groups, err)
	}
	g := groups[0]
	if g.Machine != oldID || g.ThisMachine || g.Here || g.Name != "Survival" || len(g.Backups) != 1 {
		t.Errorf("group %+v", g)
	}
	if err := fresh.backups.restoreMachine(oldID, false); err == nil {
		t.Error("restored without the EULA")
	}
	if err := fresh.backups.restoreMachine(oldID, true); err != nil {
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
	if got.Name != "Survival" || got.Port != 25565 || !got.Relay || got.RelayAsk != "tjs-world" || len(got.Ports) != 1 || got.Ports[0].Port != 8123 {
		t.Errorf("restored server %+v", got)
	}
	if b, _ := os.ReadFile(filepath.Join(fresh.cfg.serverDir(got.ID), "world/level.dat")); string(b) != "level" {
		t.Error("the world didn't come back")
	}
	// The backup now sits on this machine too, and on the drive still.
	if len(fresh.backups.stored()) != 1 || len(onDrive(t, dir, oldID)) != 1 {
		t.Error("the backup wasn't copied over, or left the drive")
	}
	if err := fresh.backups.restoreMachine(oldID, true); err == nil {
		t.Error("restored twice")
	}
}

func TestRestoreOneFromDrive(t *testing.T) {
	a := backupRig(t)
	fakeServerFiles(a)
	dir, _ := withFakeDrive(t, a, "exfat")
	info, _ := a.backups.backup("s", "manual")
	stamp := info.Created.Format(stampLayout)
	// It was trimmed from this machine but is still on the drive.
	for _, s := range a.backups.stored() {
		a.backups.remove(s)
	}
	m := a.backups.machineID()
	if err := a.backups.restoreFromDrive(m, "s", stamp, RestoreRequest{Mode: "new", Name: "Copy"}); err == nil {
		t.Error("new server without the EULA")
	}
	if err := a.backups.restoreFromDrive(m, "../x", stamp, RestoreRequest{Mode: "replace"}); err == nil {
		t.Error("a bad name was accepted")
	}
	a.backups.now = func() time.Time { return time.Now().Add(time.Second) }
	if err := a.backups.restoreFromDrive(m, "s", stamp, RestoreRequest{Mode: "replace"}); err != nil {
		t.Fatal(err)
	}
	waitIdle(t, a.backups)
	time.Sleep(50 * time.Millisecond)
	waitIdle(t, a.backups)
	if p := a.backups.view().Problem; p != "" {
		t.Fatalf("problem %s", p)
	}
	if len(onDrive(t, dir, m)) < 1 {
		t.Error("the drive lost the backup")
	}
}

const fakeLsblk = `{"blockdevices":[
 {"name":"nvme0n1","path":"/dev/nvme0n1","size":500107862016,"model":"Samsung SSD 980 PRO","tran":"nvme","type":"disk","ro":false,"children":[
   {"name":"nvme0n1p1","path":"/dev/nvme0n1p1","size":536870912,"type":"part","partlabel":"esp","fstype":"vfat","uuid":"AAAA-0001","mountpoints":[null]},
   {"name":"nvme0n1p3","path":"/dev/nvme0n1p3","size":400000000000,"type":"part","partlabel":"basalt-data","fstype":"ext4","uuid":"1111-2222","mountpoints":["/data"]}]},
 {"name":"sda","path":"/dev/sda","size":64000000000,"model":"SanDisk Ultra","tran":"usb","type":"disk","ro":false,"children":[
   {"name":"sda1","path":"/dev/sda1","size":63999000000,"type":"part","label":"STICK","fstype":"exfat","uuid":"5E2F-91A0","mountpoints":[null]}]},
 {"name":"sdb","path":"/dev/sdb","size":2000000000000,"model":"WD Elements","tran":"usb","type":"disk","ro":false,"children":[
   {"name":"sdb1","path":"/dev/sdb1","size":2000000000000,"type":"part","fstype":"crypto_LUKS","uuid":"9999-0000","mountpoints":[null]}]},
 {"name":"sdc","path":"/dev/sdc","size":1000000000000,"model":"Old disk","tran":"sata","type":"disk","ro":false,"children":[
   {"name":"sdc1","path":"/dev/sdc1","size":1000000000000,"type":"part","fstype":"ntfs","uuid":"ABCDEF0123456789","mountpoints":["/mnt/x"]}]},
 {"name":"zram0","path":"/dev/zram0","size":1000000,"type":"disk"}
]}`

func TestDrivesOffered(t *testing.T) {
	old := lsblkJSON
	lsblkJSON = func() ([]byte, error) { return []byte(fakeLsblk), nil }
	defer func() { lsblkJSON = old }()
	l, err := drives(&BackupDrive{UUID: "5E2F-91A0"})
	if err != nil {
		t.Fatal(err)
	}
	if len(l) != 3 {
		t.Fatalf("offered %d drives: %+v", len(l), l)
	}
	stick, wd, sata := l[0], l[1], l[2]
	if !stick.USB || len(stick.Usable) != 1 || stick.Usable[0].FS != "exFAT" || !stick.Usable[0].Chosen || !stick.ChosenNow || stick.CanErase != "" || stick.Confirm != "sda" {
		t.Errorf("stick %+v", stick)
	}
	if len(wd.Usable) != 0 || wd.Unusable == "" || wd.CanErase != "" || !strings.Contains(wd.Holds, "encrypted") {
		t.Errorf("encrypted disk %+v", wd)
	}
	if len(sata.Usable) != 1 || sata.Usable[0].FS != "NTFS" || !strings.Contains(sata.CanErase, "in use") {
		t.Errorf("mounted disk %+v", sata)
	}
	// Erasing needs the name typed, and never reaches the system disk.
	if _, err := eraseDrive("/dev/sda", "sdb"); err == nil || !strings.Contains(err.Error(), "Type sda") {
		t.Errorf("wrong name: %v", err)
	}
	if _, err := eraseDrive("/dev/nvme0n1", "nvme0n1"); err == nil || !strings.Contains(err.Error(), "system disk") {
		t.Errorf("system disk: %v", err)
	}
	if _, err := eraseDrive("/dev/sdc", "sdc"); err == nil || !strings.Contains(err.Error(), "in use") {
		t.Errorf("mounted disk: %v", err)
	}
}

// settle waits for a server's install and first start to be over, so the
// test's folders can be removed.
func settle(t *testing.T, a *App, id string) {
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		l := a.mgr.get(id)
		l.mu.Lock()
		st := l.status
		l.mu.Unlock()
		if st != Installing && st != Starting {
			return
		}
	}
}
