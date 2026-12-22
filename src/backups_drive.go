package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
)

// Backups copied to a drive. Every backup made on this machine is copied
// there as soon as the drive is plugged in, into a folder of this machine's
// own, so one drive can serve several machines. The drive keeps backups by
// the same rules, and makes room by deleting its oldest. Backups on it can be
// restored here, including those of another machine, which is how a dead
// machine's servers come back on a new one.

const driveFolder = "BasaltOS Backups"

// fat32Max is the largest file FAT32 can hold.
var fat32Max int64 = 4<<30 - 1

type DriveStatus struct {
	Present  bool   `json:"present"`
	FreeMB   int64  `json:"freeMB,omitempty"`
	TotalMB  int64  `json:"totalMB,omitempty"`
	LastCopy int64  `json:"lastCopy,omitempty"`
	Problem  string `json:"problem,omitempty"`
}

type DriveInfo struct {
	*BackupDrive
	DriveStatus
}

// machineFile describes a machine's folder on a drive, so a new machine can
// tell whose backups are whose and rebuild them.
type machineFile struct {
	ID       string    `json:"id"`
	Name     string    `json:"name"`
	BasaltOS string    `json:"basaltos"`
	Zone     string    `json:"zone,omitempty"`
	Updated  time.Time `json:"updated"`
}

var machineRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

func (b *Backups) driveInfo() *DriveInfo {
	d := b.store.view().BackupDrive
	if d == nil {
		return nil
	}
	b.mu.Lock()
	st := b.drive
	b.mu.Unlock()
	_, err := b.driveDev(d)
	st.Present = err == nil
	return &DriveInfo{d, st}
}

func (b *Backups) setDrive(fn func(st *DriveStatus)) {
	b.mu.Lock()
	fn(&b.drive)
	b.mu.Unlock()
}

// chooseDrive starts using a drive, or stops when uuid is empty. Backups
// already on it stay there.
func (b *Backups) chooseDrive(uuid string) error {
	if uuid == "" {
		b.setDrive(func(st *DriveStatus) { *st = DriveStatus{} })
		return b.store.update(func(s *Settings) { s.BackupDrive = nil })
	}
	list, err := drives(nil)
	if err != nil {
		return err
	}
	for _, d := range list {
		for _, p := range d.Usable {
			if p.UUID != uuid {
				continue
			}
			fs := ""
			for k, v := range fsName {
				if v == p.FS {
					fs = k
				}
			}
			name := d.Title
			if p.Label != "" {
				name = p.Label + " on " + d.Title
			}
			bd := &BackupDrive{UUID: uuid, FS: fs, Name: name}
			// Make sure it can really be written to before saying yes.
			if err := b.withDrive(bd, func(dir string) error { return b.measure(dir) }); err != nil {
				return errors.New(cap1(err.Error()) + ".")
			}
			if err := b.store.update(func(s *Settings) { s.BackupDrive = bd }); err != nil {
				return err
			}
			go b.syncDrive()
			return nil
		}
	}
	return errors.New("That drive isn't plugged in any more.")
}

// measure checks the drive takes a file, and notes how full it is.
func (b *Backups) measure(dir string) error {
	probe := filepath.Join(dir, ".basaltos-write-test")
	if err := os.WriteFile(probe, []byte("ok"), 0o600); err != nil {
		return fmt.Errorf("the drive can't be written to (%w)", err)
	}
	os.Remove(probe)
	var st syscall.Statfs_t
	if syscall.Statfs(dir, &st) == nil {
		b.setDrive(func(s *DriveStatus) {
			s.FreeMB, s.TotalMB = int64(st.Bavail)*int64(st.Bsize)/1e6, int64(st.Blocks)*int64(st.Bsize)/1e6
		})
	}
	return nil
}

// syncDrive copies what the drive is missing, if it is plugged in.
func (b *Backups) syncDrive() {
	b.work.Lock()
	defer b.work.Unlock()
	b.copyToDriveLocked()
}

// copyToDriveLocked copies every backup on this machine that the drive
// doesn't have, newest first, then trims the drive. Call with b.work held.
func (b *Backups) copyToDriveLocked() {
	d := b.store.view().BackupDrive
	if d == nil {
		return
	}
	if info := b.driveInfo(); !info.Present {
		b.setDrive(func(st *DriveStatus) {
			st.Problem = "The backup drive isn't plugged in. Backups are copied to it as soon as it is."
		})
		b.mgr.alerts.send("backup", "drive missing", "The backup drive "+discordEscape(d.Name)+" isn't plugged in, so backups aren't being copied to it. They're copied as soon as it is.")
		return
	}
	b.setJob(&BackupJob{Name: d.Name, Doing: "Copying backups to"})
	defer b.setJob(nil)
	var skipped []string
	err := b.withDrive(d, func(root string) error {
		base := filepath.Join(root, driveFolder, b.machineID())
		if err := os.MkdirAll(base, 0o700); err != nil {
			return err
		}
		host, _ := os.Hostname()
		mf, _ := json.MarshalIndent(machineFile{ID: b.machineID(), Name: host, BasaltOS: version, Zone: b.store.view().Zone, Updated: b.now().UTC()}, "", "  ")
		if err := writeSynced(filepath.Join(base, "machine.json"), mf); err != nil {
			return err
		}
		have := map[string]bool{}
		for _, s := range storedIn(base) {
			have[s.server+"/"+s.stamp] = true
		}
		for _, s := range b.stored() {
			if have[s.server+"/"+s.stamp] {
				continue
			}
			if d.FS == "vfat" && s.info.Size > fat32Max {
				skipped = append(skipped, s.info.Server.Name)
				continue
			}
			if err := b.roomOnDrive(base, s.info.Size); err != nil {
				return err
			}
			if err := copyBackup(b.dir, base, s); err != nil {
				return err
			}
		}
		_, gone := b.keepRules(storedIn(base))
		for _, s := range gone {
			removeIn(base, s)
		}
		return b.measure(root)
	})
	b.setDrive(func(st *DriveStatus) {
		st.Problem = ""
		switch {
		case err != nil:
			st.Problem = "Backups couldn't be copied to the drive: " + strings.TrimSuffix(err.Error(), ".") + "."
		case skipped != nil:
			st.Problem = "Backups of " + strings.Join(dedupe(skipped), ", ") + " are over 4 GB, which a FAT32 drive can't hold. Erase the drive from \"Choose a drive\" to switch it to exFAT."
		}
		if err == nil {
			st.LastCopy = b.now().Unix()
		}
	})
	b.mu.Lock()
	p := b.drive.Problem
	b.mu.Unlock()
	if p != "" {
		b.mgr.alerts.send("backup", "drive", discordEscape(p))
	}
	if err != nil {
		log.Printf("copying backups to the drive: %v", err)
	}
}

func dedupe(l []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range l {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

// roomOnDrive deletes this machine's oldest backups on the drive until need
// fits, leaving each server its newest. Other machines' backups are never
// touched.
func (b *Backups) roomOnDrive(base string, need int64) error {
	free := func() int64 {
		var st syscall.Statfs_t
		if syscall.Statfs(base, &st) != nil {
			return 0
		}
		return int64(st.Bavail)*int64(st.Bsize) - 64<<20 // some to spare
	}
	if free() >= need {
		return nil
	}
	kept, _ := b.keepRules(storedIn(base))
	var used int64
	for _, s := range kept {
		used += s.info.Size
	}
	for _, s := range trim(kept, used, used-(need-free())) {
		removeIn(base, s)
		if free() >= need {
			return nil
		}
	}
	if free() >= need {
		return nil
	}
	return errors.New("the drive is full")
}

// copyBackup copies one backup from one folder to another, archive first,
// so a backup is only listed once it is whole.
func copyBackup(from, to string, s storedBackup) error {
	if err := os.MkdirAll(filepath.Join(to, s.server), 0o700); err != nil {
		return err
	}
	src := s.archive(from)
	dst := s.archive(to)
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := filepath.Join(to, s.server, ".part-"+s.stamp)
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	if err == nil {
		err = out.Sync()
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, dst)
	}
	if err != nil {
		os.Remove(tmp)
		return explain(err)
	}
	j, _ := json.MarshalIndent(s.info, "", "  ")
	return writeSynced(filepath.Join(to, s.server, s.stamp+".json"), j)
}

// ---- Reading the drive ----------------------------------------------------------

type DriveGroup struct {
	Machine     string       `json:"machine"`
	MachineName string       `json:"machineName"`
	ThisMachine bool         `json:"thisMachine"`
	Server      string       `json:"server"`
	Name        string       `json:"name"`
	Here        bool         `json:"here"`    // the server, or one restored from it, is on this machine
	Replace     bool         `json:"replace"` // the server itself is, so it can be replaced
	Backups     []BackupView `json:"backups"`
}

// hereNow says which servers are on this machine: here also counts a server
// restored from it, same only the server itself.
func (b *Backups) hereNow() (here, same map[string]bool) {
	here, same = map[string]bool{}, map[string]bool{}
	for _, s := range b.store.view().Servers {
		here[s.ID], same[s.ID] = true, true
		if s.RestoredFrom != "" {
			here[s.RestoredFrom] = true
		}
	}
	return here, same
}

func backupView(s storedBackup) BackupView {
	return BackupView{ID: s.server + "/" + s.stamp, Created: s.info.Created.Unix(), Reason: s.info.Reason,
		SizeMB: max(s.info.Size/1e6, 1), Version: clipText(s.info.Server.Version, 30), Kind: s.info.Server.Kind, Basaltos: clipText(s.info.BasaltOS, 20)}
}

// groupBackups sorts one machine's backups into a group per server, in the
// order given.
func (b *Backups) groupBackups(machine, machineName string, list []storedBackup, here, same map[string]bool) []DriveGroup {
	groups := map[string]*DriveGroup{}
	var order []string
	for _, s := range list {
		g := groups[s.server]
		if g == nil {
			g = &DriveGroup{Machine: machine, MachineName: clipText(machineName, 40), ThisMachine: machine == b.machineID(),
				Server: s.server, Name: clipText(s.info.Server.Name, 40), Here: here[s.server], Replace: same[s.server], Backups: []BackupView{}}
			groups[s.server] = g
			order = append(order, s.server)
		}
		g.Backups = append(g.Backups, backupView(s))
	}
	out := make([]DriveGroup, 0, len(order))
	for _, id := range order {
		out = append(out, *groups[id])
	}
	return out
}

// driveBackups lists every backup on the drive, of every machine.
func (b *Backups) driveBackups() ([]DriveGroup, error) {
	d := b.store.view().BackupDrive
	out := []DriveGroup{}
	err := b.withDrive(d, func(root string) error {
		machines, _ := os.ReadDir(filepath.Join(root, driveFolder))
		here, same := b.hereNow()
		for _, m := range machines {
			if !m.IsDir() || !machineRe.MatchString(m.Name()) {
				continue
			}
			base := filepath.Join(root, driveFolder, m.Name())
			var mf machineFile
			if raw, err := os.ReadFile(filepath.Join(base, "machine.json")); err == nil {
				json.Unmarshal(raw, &mf)
			}
			out = append(out, b.groupBackups(m.Name(), mf.Name, storedIn(base), here, same)...)
		}
		return nil
	})
	return out, err
}

// importFromDrive copies a backup from the drive into this machine's own
// backups, where it can be restored like any other. The copy on the drive
// stays. Call with b.work held.
func (b *Backups) importFromDrive(machine, server, stamp string) (*storedBackup, error) {
	if !machineRe.MatchString(machine) || !serverIDRe.MatchString(server) || !backupStamp.MatchString(stamp) {
		return nil, errors.New("That backup doesn't exist.")
	}
	if sb, err := b.find(server, stamp); err == nil {
		return sb, nil // already here
	}
	d := b.store.view().BackupDrive
	b.setJob(&BackupJob{Server: server, Name: d.Name, Doing: "Copying the backup from"})
	var found *storedBackup
	err := b.withDrive(d, func(root string) error {
		base := filepath.Join(root, driveFolder, machine)
		for _, s := range storedIn(base) {
			if s.server == server && s.stamp == stamp {
				var st syscall.Statfs_t
				if syscall.Statfs(b.cfg.DataDir, &st) == nil && int64(st.Bavail)*int64(st.Bsize)-keepDiskFree < s.info.Size+s.info.Bytes {
					return errors.New("there isn't enough free space on this machine to restore it")
				}
				if err := copyBackup(base, b.dir, s); err != nil {
					return err
				}
				f := s
				found = &f
				return nil
			}
		}
		return errors.New("that backup isn't on the drive any more")
	})
	b.changed()
	if err != nil {
		return nil, err
	}
	return found, nil
}

// fetchFunc brings one backup from elsewhere into this machine's backups.
// It is called with b.work held.
type fetchFunc func(machine, server, stamp string) (*storedBackup, error)

// restoreFromDrive brings a backup over from the drive and restores it.
func (b *Backups) restoreFromDrive(machine, server, stamp string, r RestoreRequest) error {
	if b.store.view().BackupDrive == nil {
		return errors.New("Choose a backup drive first.")
	}
	return b.restoreFrom(b.importFromDrive, machine, server, stamp, r)
}

// restoreFrom fetches a backup, then restores it like one made here.
func (b *Backups) restoreFrom(fetch fetchFunc, machine, server, stamp string, r RestoreRequest) error {
	if r.Mode == "replace" && b.store.server(server) == nil {
		return errors.New("That server isn't on this machine. Restore the backup as a new server instead.")
	}
	if r.Mode == "new" && !r.Eula {
		return errors.New("Accept the Minecraft EULA to restore as a new server.")
	}
	if !b.work.TryLock() {
		return errors.New("A backup or restore is already running. Try again when it's done.")
	}
	b.setProblem(nil)
	go func() {
		_, err := fetch(machine, server, stamp)
		b.setJob(nil)
		b.work.Unlock()
		if err == nil {
			err = b.restore(server, stamp, r)
		}
		if err != nil {
			b.setProblem(fmt.Errorf("The restore didn't work: %s", err))
		}
	}()
	return nil
}

// restoreMachine rebuilds every server of a machine from its newest backup
// on the drive, as new servers here. Servers already here are left alone.
func (b *Backups) restoreMachine(machine string, eula bool) error {
	return b.restoreAllFrom(b.driveBackups, b.importFromDrive, machine, eula)
}

func (b *Backups) restoreAllFrom(list func() ([]DriveGroup, error), fetch fetchFunc, machine string, eula bool) error {
	if !eula {
		return errors.New("Accept the Minecraft EULA to restore these servers.")
	}
	groups, err := list()
	if err != nil {
		return errors.New(cap1(strings.TrimSuffix(err.Error(), ".")) + ".")
	}
	var todo []DriveGroup
	for _, g := range groups {
		if g.Machine == machine && !g.Here && len(g.Backups) > 0 {
			todo = append(todo, g)
		}
	}
	if len(todo) == 0 {
		return errors.New("Every server from that machine is already here.")
	}
	if !b.work.TryLock() {
		return errors.New("A backup or restore is already running. Try again when it's done.")
	}
	b.setProblem(nil)
	go func() {
		defer b.work.Unlock()
		defer b.setJob(nil)
		var failed []string
		for _, g := range todo {
			_, stamp, _ := strings.Cut(g.Backups[0].ID, "/")
			sb, err := fetch(machine, g.Server, stamp)
			if err == nil {
				err = b.restoreNew(sb, g.Name, "") // the owner restores a whole machine
			}
			if err != nil {
				failed = append(failed, g.Name+": "+strings.TrimSuffix(err.Error(), "."))
			}
		}
		if failed != nil {
			b.setProblem(errors.New("Some servers weren't restored. " + strings.Join(failed, "; ")))
		}
	}()
	return nil
}
