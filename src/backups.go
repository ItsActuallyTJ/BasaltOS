package main

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
	_ "time/tzdata" // zone names work even where the system has no zone files
)

// Backups of servers, kept on this machine for now. A backup is a .tar.gz of
// the server's folder, minus what BasaltOS can download again, with the
// server's settings in a manifest next to it. A running server keeps going
// while it is backed up: saving is paused just long enough to copy a
// consistent world.

const (
	backupFormat    = 1
	backupManifest  = "basalt-backup.json" // the last entry in the archive
	backupFilesDir  = "files/"
	defaultCapShare = 10 // percent of the worlds partition
	defaultHour     = 4
	maxBackupFiles  = 2_000_000
)

type BackupSettings struct {
	Off  bool `json:"off,omitempty"`  // nightly backups switched off
	Hour *int `json:"hour,omitempty"` // of the nightly backup, in Settings.Zone
}

// BackupServer is what a backup remembers about its server, so it can be
// rebuilt even after the server was deleted.
type BackupServer struct {
	ID       string            `json:"id"`
	Name     string            `json:"name"`
	Kind     string            `json:"kind"`
	Version  string            `json:"version"`
	Build    string            `json:"build,omitempty"`
	Loader   string            `json:"loader,omitempty"`
	Java     int               `json:"java"`
	Flags    []string          `json:"flags,omitempty"`
	MemoryMB int               `json:"memoryMB"`
	Port     int               `json:"port"`
	Addons   map[string]string `json:"addons,omitempty"`
	Ports    []PortRule        `json:"ports,omitempty"` // extra ports, for a server rebuilt elsewhere
	Public   bool              `json:"public,omitempty"`
	Relay    bool              `json:"relay,omitempty"`
	RelayAsk string            `json:"relayAsk,omitempty"`
}

type BackupManifest struct {
	Format   int          `json:"format"`
	Created  time.Time    `json:"created"`
	Reason   string       `json:"reason"` // nightly, manual, before-update, before-restore, before-delete, before-version-change, before-addon-update
	BasaltOS string       `json:"basaltos"`
	Server   BackupServer `json:"server"`
	Files    int          `json:"files"`
	Bytes    int64        `json:"bytes"` // before compression
}

// backupInfo sits next to each archive, so listing needn't open them.
type backupInfo struct {
	BackupManifest
	Size   int64  `json:"size"` // of the archive
	SHA256 string `json:"sha256"`
}

type BackupView struct {
	ID       string `json:"id"` // server/stamp
	Created  int64  `json:"created"`
	Reason   string `json:"reason"`
	SizeMB   int64  `json:"sizeMB"`
	Version  string `json:"version"`
	Kind     string `json:"kind"`
	Basaltos string `json:"basaltos"`
}

type BackupGroup struct {
	Server  string       `json:"server"`
	Name    string       `json:"name"`
	Deleted bool         `json:"deleted"`
	Backups []BackupView `json:"backups"`
}

type BackupJob struct {
	Server string `json:"server"`
	Name   string `json:"name"`
	Doing  string `json:"doing"` // what the page shows, such as "Backing up"
	Done   int64  `json:"done"`
	Total  int64  `json:"total"`
}

type BackupsView struct {
	Enabled bool          `json:"enabled"`
	Hour    int           `json:"hour"`
	Zone    string        `json:"zone"`
	UsedMB  int64         `json:"usedMB"`
	CapMB   int64         `json:"capMB"`
	Next    int64         `json:"next,omitempty"` // when the next nightly backup runs
	Job     *BackupJob    `json:"job,omitempty"`
	Problem string        `json:"problem,omitempty"`
	Groups  []BackupGroup `json:"groups"`
	Drive   *DriveInfo    `json:"drive,omitempty"`
	Cloud   *CloudView    `json:"cloud"`
}

type Backups struct {
	cfg   Config
	store *Store
	mgr   *Manager
	dir   string
	now   func() time.Time
	// how long to wait for a running server to finish saving
	saveWait time.Duration
	resolve  func(ctx context.Context, s BackupServer) (*Artifact, error)
	space    func(dir string) int64 // freeSpace; tests replace it
	mount    func(dev, fstype, options string, fn func(dir string) error) error
	driveDev func(d *BackupDrive) (string, error)
	// cloudHTTP talks to the cloud storage; tests replace it. nil means cloudClient.
	cloudHTTP *http.Client
	cloud     cloudState

	work sync.Mutex // one backup or restore at a time
	// restoring is the backup being restored, which prune leaves alone.
	// Guarded by work.
	restoring *storedBackup

	mu      sync.Mutex
	job     *BackupJob
	problem string
	last    map[string]int64 // newest backup of each server, for the server pages
	drive   DriveStatus
}

func newBackups(cfg Config, st *Store, m *Manager) *Backups {
	b := &Backups{cfg: cfg, store: st, mgr: m, dir: filepath.Join(cfg.DataDir, "backups"), now: time.Now, saveWait: 2 * time.Minute, resolve: m.resolveFor, space: freeSpace}
	b.driveDev = func(d *BackupDrive) (string, error) {
		if cfg.Dev { // never a real disk of the PC dev mode runs on
			return "", errors.New("drives work on a BasaltOS machine, not in dev mode")
		}
		return driveDevice(d)
	}
	b.mount = func(dev, fstype, options string, fn func(string) error) error {
		return withMountData(cfg.RunDir, dev, fstype, options, fn)
	}
	return b
}

var (
	backupStamp = regexp.MustCompile(`^[0-9]{8}T[0-9]{6}\.[0-9]{3}Z$`)
	serverIDRe  = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,39}$`)
)

const stampLayout = "20060102T150405.000Z"

// ---- What is left out ---------------------------------------------------------

// leaveOut lists what BasaltOS downloads again when a backup is restored, and
// what no one restores: logs and crash reports.
func leaveOut(rel string, dir bool) bool {
	top, _, nested := strings.Cut(rel, "/")
	if strings.HasPrefix(path.Base(rel), tempPrefix) {
		return true
	}
	if nested {
		return false
	}
	switch top {
	case "libraries", "versions", "cache", ".fabric", ".quilt", "logs", "crash-reports", "debug":
		return dir
	case "server.jar", "eula.txt", "user_jvm_args.txt", neoforgeInstaller, "forge-installer.jar", "quilt-installer.jar", "quilt-server-launch.jar":
		return !dir
	}
	return false
}

// ---- Making a backup --------------------------------------------------------

func (b *Backups) setJob(j *BackupJob) {
	b.mu.Lock()
	b.job = j
	b.mu.Unlock()
}

func (b *Backups) setProblem(err error) {
	b.mu.Lock()
	b.problem = ""
	if err != nil {
		b.problem = cap1(strings.TrimSuffix(err.Error(), ".")) + "."
	}
	b.mu.Unlock()
}

// backup makes a backup of one server now.
func (b *Backups) backup(id, reason string) (*backupInfo, error) {
	b.work.Lock()
	defer b.work.Unlock()
	info, err := b.backupLocked(id, reason)
	if err == nil {
		b.copyToDriveLocked()
	}
	return info, err
}

func (b *Backups) backupLocked(id, reason string) (*backupInfo, error) {
	s := b.store.server(id)
	l := b.mgr.get(id)
	if s == nil || l == nil {
		return nil, errors.New("That server no longer exists.")
	}
	// Folder names come from the saved settings, never from a request, and
	// are checked all the same.
	if !serverIDRe.MatchString(s.ID) {
		return nil, errors.New("That server's name can't be used for a folder.")
	}
	id = filepath.Base(s.ID)
	if !s.Installed {
		return nil, errors.New("This server didn't finish installing, so there is nothing to back up.")
	}
	f, err := openFiles(b.cfg, id)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	job := &BackupJob{Server: id, Name: s.Name, Doing: "Backing up", Total: f.size()}
	b.setJob(job)
	defer b.setJob(nil)

	if freeSpace(b.cfg.DataDir) < job.Total/2 {
		return nil, errors.New("There isn't enough free space for a backup.")
	}
	dir := filepath.Join(b.dir, id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	now := b.now().UTC()
	stamp := now.Format(stampLayout)
	info := &backupInfo{BackupManifest: BackupManifest{Format: backupFormat, Created: now, Reason: reason, BasaltOS: version,
		Server: BackupServer{ID: s.ID, Name: s.Name, Kind: s.Kind, Version: s.Version, Build: s.Build, Loader: s.Loader,
			Java: s.Java, Flags: s.Flags, MemoryMB: s.MemoryMB, Port: s.Port, Addons: s.Addons,
			Ports: s.Ports, Public: s.Public, Relay: s.Relay, RelayAsk: s.RelayAsk}}}

	resume, err := b.pauseSaving(l)
	defer resume()
	if err != nil {
		return nil, err
	}
	tmp := filepath.Join(dir, ".part-"+stamp)
	err = b.writeArchive(f, tmp, info, func(done int64) {
		b.mu.Lock()
		job.Done = done
		b.mu.Unlock()
	})
	resume()
	if err == nil {
		err = os.Rename(tmp, filepath.Join(dir, stamp+".tar.gz"))
	}
	if err == nil {
		j, _ := json.MarshalIndent(info, "", "  ")
		err = writeSynced(filepath.Join(dir, stamp+".json"), j)
	}
	if err != nil {
		os.Remove(tmp)
		os.Remove(filepath.Join(dir, stamp+".tar.gz"))
		return nil, explain(err)
	}
	l.addLine(fmt.Sprintf("[BasaltOS] Backed up (%s)", sizeText(info.Size)))
	b.changed()
	b.prune()
	return info, nil
}

var savedLine = regexp.MustCompile(`Saved the game|All dimensions are saved`)

// pauseSaving makes a running server write everything and stop writing, so
// the copy is consistent. Players keep playing. resume undoes it, once.
func (b *Backups) pauseSaving(l *Live) (resume func(), err error) {
	resume = func() {}
	// A server on its way up or down is waited for: its files are changing.
	for end := time.Now().Add(b.saveWait); ; time.Sleep(time.Second) {
		st := l.state()
		if st != Starting && st != Stopping {
			break
		}
		if time.Now().After(end) {
			return resume, errors.New("The server was still starting or stopping, so it wasn't backed up. Try again in a moment.")
		}
	}
	l.mu.Lock()
	st, stdin := l.status, l.stdin
	l.mu.Unlock()
	if st != Running {
		return resume, nil
	}
	_, ch := l.subscribe()
	defer l.unsubscribe(ch)
	l.addLine("[BasaltOS] Backing up: saving is paused for a moment")
	if _, err := io.WriteString(stdin, "save-off\nsave-all flush\n"); err != nil {
		return resume, err
	}
	var once sync.Once
	resume = func() {
		once.Do(func() {
			l.mu.Lock()
			still := l.status == Running && l.stdin == stdin
			l.mu.Unlock()
			if still {
				_, _ = io.WriteString(stdin, "save-on\n")
			}
		})
	}
	timeout := time.After(b.saveWait)
	for {
		select {
		case line, ok := <-ch:
			if !ok {
				return resume, errors.New("The server stopped during the backup.")
			}
			if savedLine.MatchString(line) {
				return resume, nil
			}
		case <-timeout:
			// Older or modded servers may say it differently. The world was
			// asked to save, so carry on rather than skip the backup.
			l.addLine("[BasaltOS] The server didn't confirm saving, backing up anyway")
			return resume, nil
		}
	}
}

// writeArchive packs the folder into path. The folder is hostile: it is
// walked through os.Root, and only plain files and folders go in.
func (b *Backups) writeArchive(f *ServerFiles, file string, info *backupInfo, progress func(int64)) error {
	out, err := os.OpenFile(file, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer out.Close()
	sum := sha256.New()
	counted := &countWriter{w: io.MultiWriter(out, sum)}
	gz := newBackupGzip(counted)
	defer gz.Close() // on an error; the end closes it and checks
	tw := tar.NewWriter(gz)
	buf := make([]byte, 1<<20)
	var walk func(r *os.Root, rel string, depth int) error
	walk = func(r *os.Root, rel string, depth int) error {
		if depth > 64 {
			return nil
		}
		infos, err := readDir(r)
		if err != nil {
			return err
		}
		sort.Slice(infos, func(i, j int) bool { return infos[i].Name() < infos[j].Name() })
		for _, fi := range infos {
			name := path.Join(rel, fi.Name())
			if leaveOut(name, fi.IsDir()) || !(fi.IsDir() || fi.Mode().IsRegular()) {
				continue
			}
			if info.Files++; info.Files > maxBackupFiles {
				return errors.New("this server has too many files to back up")
			}
			if fi.IsDir() {
				if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: backupFilesDir + name + "/", Mode: 0o755, ModTime: fi.ModTime()}); err != nil {
					return err
				}
				sub, err := r.OpenRoot(fi.Name())
				if err != nil {
					continue // gone, or replaced by something else meanwhile
				}
				err = walk(sub, name, depth+1)
				sub.Close()
				if err != nil {
					return err
				}
				continue
			}
			h, err := r.OpenFile(fi.Name(), os.O_RDONLY|syscall.O_NONBLOCK, 0)
			if err != nil {
				continue
			}
			hi, err := h.Stat()
			if err != nil || !hi.Mode().IsRegular() {
				h.Close()
				continue
			}
			size := hi.Size()
			err = tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: backupFilesDir + name, Mode: int64(hi.Mode().Perm() | 0o600), Size: size, ModTime: hi.ModTime()})
			if err == nil {
				// A file that shrinks meanwhile is padded, one that grows is cut:
				// the archive must hold exactly what its header says.
				var n int64
				n, err = io.CopyBuffer(tw, io.LimitReader(h, size), buf)
				if err == nil && n < size {
					_, err = io.CopyN(tw, zeroReader{}, size-n)
				}
				info.Bytes += size
			}
			h.Close()
			if err != nil {
				return err
			}
			progress(info.Bytes)
		}
		return nil
	}
	if err := walk(f.root, "", 0); err != nil {
		return err
	}
	m, _ := json.MarshalIndent(info.BackupManifest, "", "  ")
	if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: backupManifest, Mode: 0o644, Size: int64(len(m)), ModTime: info.Created}); err != nil {
		return err
	}
	if _, err := tw.Write(m); err != nil {
		return err
	}
	if err := tw.Close(); err != nil {
		return err
	}
	if err := gz.Close(); err != nil {
		return err
	}
	if err := out.Sync(); err != nil {
		return err
	}
	info.Size, info.SHA256 = counted.n, hex.EncodeToString(sum.Sum(nil))
	return nil
}

type countWriter struct {
	w io.Writer
	n int64
}

func (c *countWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

func sizeText(n int64) string {
	if n >= 1e9 {
		return fmt.Sprintf("%.1f GB", float64(n)/1e9)
	}
	return fmt.Sprintf("%d MB", max(n/1e6, 1))
}

// ---- Listing and keeping ------------------------------------------------------

type storedBackup struct {
	server, stamp string
	info          backupInfo
}

func (s storedBackup) archive(dir string) string {
	return filepath.Join(dir, s.server, s.stamp+".tar.gz")
}

// stored lists every backup on this machine, newest first.
func (b *Backups) stored() []storedBackup { return storedIn(b.dir) }

// storedIn lists the backups in a folder laid out like b.dir: a folder
// for each server, with an archive and its description for each backup.
func storedIn(dir string) []storedBackup {
	var out []storedBackup
	servers, _ := os.ReadDir(dir)
	for _, sd := range servers {
		if !sd.IsDir() || !serverIDRe.MatchString(sd.Name()) {
			continue
		}
		files, _ := os.ReadDir(filepath.Join(dir, sd.Name()))
		for _, f := range files {
			stamp, ok := strings.CutSuffix(f.Name(), ".json")
			if !ok || !backupStamp.MatchString(stamp) {
				continue
			}
			var info backupInfo
			raw, err := os.ReadFile(filepath.Join(dir, sd.Name(), f.Name()))
			if err != nil || json.Unmarshal(raw, &info) != nil {
				continue
			}
			if fi, err := os.Stat(filepath.Join(dir, sd.Name(), stamp+".tar.gz")); err != nil || fi.Size() != info.Size {
				continue
			}
			out = append(out, storedBackup{sd.Name(), stamp, info})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].info.Created.After(out[j].info.Created) })
	return out
}

func (b *Backups) find(server, stamp string) (*storedBackup, error) {
	if !serverIDRe.MatchString(server) || !backupStamp.MatchString(stamp) {
		return nil, errors.New("That backup doesn't exist.")
	}
	for _, s := range b.stored() {
		if s.server == server && s.stamp == stamp {
			return &s, nil
		}
	}
	return nil, errors.New("That backup doesn't exist.")
}

func (b *Backups) remove(s storedBackup) {
	defer b.changed()
	removeIn(b.dir, s)
}

func removeIn(dir string, s storedBackup) {
	os.Remove(filepath.Join(dir, s.server, s.stamp+".json"))
	os.Remove(s.archive(dir))
	os.Remove(filepath.Join(dir, s.server)) // only if empty now
}

// capBytes is how much room backups on this machine may take.
func (b *Backups) capBytes() int64 {
	var st syscall.Statfs_t
	if err := syscall.Statfs(b.cfg.DataDir, &st); err != nil {
		return 0
	}
	return int64(st.Blocks) * int64(st.Bsize) * defaultCapShare / 100
}

// keepRules decides which backups to keep: for each server, everything
// from the last day, the newest backup of each of the last 7 days that have
// one, and of 4 weeks before. It returns what stays, newest first, and what
// goes.
func (b *Backups) keepRules(all []storedBackup) (kept, gone []storedBackup) {
	byServer := map[string][]storedBackup{}
	for _, s := range all {
		byServer[s.server] = append(byServer[s.server], s)
	}
	now, zone := b.now(), b.zone()  // the zone costs a settings copy, so once
	for _, list := range byServer { // newest first, so a day's first is its newest
		seenDay, weeks := map[string]bool{}, map[string]bool{}
		daily, weekly := 0, 0
		for i, s := range list {
			t := s.info.Created.In(zone)
			day := t.Format("2006-01-02")
			y, w := t.ISOWeek()
			week := fmt.Sprint(y, "-", w)
			keep := i == 0 || now.Sub(s.info.Created) < 24*time.Hour
			if !seenDay[day] {
				seenDay[day] = true
				switch {
				case daily < 7:
					keep, daily = true, daily+1
					weeks[week] = true
				case !weeks[week] && weekly < 4:
					keep, weekly = true, weekly+1
					weeks[week] = true
				}
			}
			if keep {
				kept = append(kept, s)
			} else {
				gone = append(gone, s)
			}
		}
	}
	sort.Slice(kept, func(i, j int) bool { return kept[i].info.Created.After(kept[j].info.Created) })
	return kept, gone
}

// trim chooses, oldest first, backups to delete until used is at most
// limit. Each server keeps its newest.
func trim(kept []storedBackup, used, limit int64) (gone []storedBackup) {
	newest := map[string]int{}
	for i, s := range kept {
		if _, ok := newest[s.server]; !ok {
			newest[s.server] = i
		}
	}
	for i := len(kept) - 1; i >= 0 && used > limit; i-- {
		if newest[kept[i].server] == i {
			continue
		}
		used -= kept[i].info.Size
		gone = append(gone, kept[i])
	}
	return gone
}

// prune applies the keep rules on this machine, then makes everything fit
// the room set aside for backups.
//
// Restoring makes a backup first, which can push out the very one being
// restored. That one stays until the next backup, even if it means going over
// the room for a while.
func (b *Backups) prune() {
	kept, gone := b.keepRules(b.stored())
	var used int64
	for _, s := range kept {
		used += s.info.Size
	}
	for _, s := range append(gone, trim(kept, used, b.capBytes())...) {
		if r := b.restoring; r != nil && s.server == r.server && s.stamp == r.stamp {
			continue
		}
		b.remove(s)
	}
}

// view is what the Backups page shows.
func (b *Backups) view() BackupsView {
	set := b.store.view()
	v := BackupsView{Enabled: !set.Backups.Off, Hour: b.hour(), Zone: set.Zone, CapMB: b.capBytes() / 1e6, Groups: []BackupGroup{}}
	if v.Enabled {
		v.Next = b.nextRun(b.now()).Unix()
	}
	b.mu.Lock()
	if b.job != nil {
		j := *b.job
		v.Job = &j
	}
	v.Problem = b.problem
	b.mu.Unlock()
	v.Drive = b.driveInfo()
	v.Cloud = b.cloudView()
	groups := map[string]*BackupGroup{}
	for _, s := range set.Servers {
		groups[s.ID] = &BackupGroup{Server: s.ID, Name: s.Name, Backups: []BackupView{}}
	}
	for _, s := range b.stored() {
		v.UsedMB += s.info.Size
		g := groups[s.server]
		if g == nil {
			g = &BackupGroup{Server: s.server, Name: s.info.Server.Name, Deleted: true, Backups: []BackupView{}}
			groups[s.server] = g
		}
		g.Backups = append(g.Backups, BackupView{ID: s.server + "/" + s.stamp, Created: s.info.Created.Unix(), Reason: s.info.Reason,
			SizeMB: max(s.info.Size/1e6, 1), Version: s.info.Server.Version, Kind: s.info.Server.Kind, Basaltos: s.info.BasaltOS})
	}
	v.UsedMB /= 1e6
	for _, s := range set.Servers {
		v.Groups = append(v.Groups, *groups[s.ID])
		delete(groups, s.ID)
	}
	var gone []BackupGroup
	for _, g := range groups {
		gone = append(gone, *g)
	}
	sort.Slice(gone, func(i, j int) bool { return gone[i].Backups[0].Created > gone[j].Backups[0].Created })
	v.Groups = append(v.Groups, gone...)
	return v
}

// lastBackup is when each server was last backed up. The server pages ask
// every few seconds, so it is remembered rather than read from disk.
func (b *Backups) lastBackup() map[string]int64 {
	b.mu.Lock()
	last := b.last
	b.mu.Unlock()
	if last != nil {
		return last
	}
	last = map[string]int64{}
	for _, s := range b.stored() {
		if last[s.server] == 0 {
			last[s.server] = s.info.Created.Unix()
		}
	}
	b.mu.Lock()
	b.last = last
	b.mu.Unlock()
	return last
}

// changed forgets what lastBackup remembered.
func (b *Backups) changed() {
	b.mu.Lock()
	b.last = nil
	b.mu.Unlock()
}

// ---- Settings and the nightly run ------------------------------------------------

func (b *Backups) hour() int {
	if h := b.store.view().Backups.Hour; h != nil {
		return *h
	}
	return defaultHour
}

func (b *Backups) zone() *time.Location {
	if z := readSetting(b.store, func(s *Settings) string { return s.Zone }); z != "" {
		if loc, err := time.LoadLocation(z); err == nil {
			return loc
		}
	}
	return time.Local
}

// nextRun is the next time the clock in the person's zone shows the hour.
func (b *Backups) nextRun(after time.Time) time.Time {
	loc := b.zone()
	t := after.In(loc)
	next := time.Date(t.Year(), t.Month(), t.Day(), b.hour(), 0, 0, 0, loc)
	if !next.After(t) {
		next = time.Date(t.Year(), t.Month(), t.Day()+1, b.hour(), 0, 0, 0, loc)
	}
	return next
}

func (b *Backups) configure(enabled bool, hour int) error {
	if hour < 0 || hour > 23 {
		return errors.New("Choose an hour from 0 to 23.")
	}
	return b.store.update(func(s *Settings) { s.Backups = BackupSettings{Off: !enabled, Hour: &hour} })
}

// run makes the nightly backups. A server nothing has changed in since its
// last backup is skipped.
func (b *Backups) run(ctx context.Context) {
	for {
		wait := time.Until(b.nextRun(b.now()))
		select {
		case <-ctx.Done():
			return
		case <-time.After(min(wait, time.Hour)): // the hour or the zone may change meanwhile
		}
		if b.store.view().Backups.Off || time.Until(b.nextRun(b.now().Add(-time.Minute))) > 0 {
			continue
		}
		b.all("nightly", true)
	}
}

// all backs up every installed server, one after another. changedOnly skips
// servers untouched since their last backup.
func (b *Backups) all(reason string, changedOnly bool) {
	b.work.Lock()
	defer b.work.Unlock()
	last := b.lastBackup()
	var failed []string
	for _, s := range b.store.view().Servers {
		if !s.Installed {
			continue
		}
		if changedOnly && last[s.ID] != 0 && !b.changedSince(s.ID, time.Unix(last[s.ID], 0)) {
			continue
		}
		if _, err := b.backupLocked(s.ID, reason); err != nil {
			log.Printf("backup %s: %v", s.ID, err)
			failed = append(failed, s.Name+": "+strings.TrimSuffix(err.Error(), "."))
		}
	}
	if failed != nil {
		b.setProblem(errors.New("Some servers weren't backed up. " + strings.Join(failed, "; ")))
		b.mgr.alerts.send("backup", "backup", "Some servers weren't backed up. "+discordEscape(strings.Join(failed, "; "))+".")
	} else {
		b.setProblem(nil)
	}
	b.copyToDriveLocked() // also catches up on anything the drive missed
	if reason == "nightly" {
		b.cloudSyncLocked() // not before an update: that would make it wait for an upload
	}
}

// changedSince looks for any file newer than t, or a running server.
func (b *Backups) changedSince(id string, t time.Time) bool {
	if l := b.mgr.get(id); l != nil {
		alive := l.state().alive()
		if alive {
			return true
		}
	}
	f, err := openFiles(b.cfg, id)
	if err != nil {
		return false
	}
	defer f.Close()
	var look func(r *os.Root, rel string, depth int) bool
	look = func(r *os.Root, rel string, depth int) bool {
		if depth > 64 {
			return false
		}
		infos, _ := readDir(r)
		for _, fi := range infos {
			name := path.Join(rel, fi.Name())
			if leaveOut(name, fi.IsDir()) || !(fi.IsDir() || fi.Mode().IsRegular()) {
				continue
			}
			if fi.ModTime().After(t) {
				return true
			}
			if fi.IsDir() {
				if sub, err := r.OpenRoot(fi.Name()); err == nil {
					found := look(sub, name, depth+1)
					sub.Close()
					if found {
						return true
					}
				}
			}
		}
		return false
	}
	return look(f.root, "", 0)
}

// startNow starts a backup now, of one server or of all, in the background.
func (b *Backups) startNow(server string) error {
	if server != "" && b.store.server(server) == nil {
		return errors.New("That server no longer exists.")
	}
	b.mu.Lock()
	busy := b.job != nil
	b.mu.Unlock()
	if busy {
		return errors.New("A backup or restore is already running. Try again when it's done.")
	}
	go func() {
		if server == "" {
			b.all("manual", false)
			return
		}
		_, err := b.backup(server, "manual")
		b.setProblem(err)
	}()
	return nil
}

// delete removes one backup on this machine.
func (b *Backups) delete(server, stamp string) error {
	sb, err := b.find(server, stamp)
	if err != nil {
		return err
	}
	b.work.Lock()
	defer b.work.Unlock()
	b.remove(*sb)
	return nil
}

// backupRoutes are the web page's requests for backups.
func (a *App) backupRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/backups", a.protect(func(w http.ResponseWriter, r *http.Request) {
		v := a.backups.view()
		if u := currentUser(r); u.Role != roleOwner {
			// Only their servers' backups; the drive, cloud and schedule are the owner's.
			v.Groups = slices.DeleteFunc(v.Groups, func(g BackupGroup) bool { return g.Deleted || !mayUse(u, a.store.server(g.Server)) })
			v.Drive, v.Cloud, v.Problem = nil, nil, ""
			if v.Job != nil && !mayUse(u, a.store.server(v.Job.Server)) {
				v.Job = nil
			}
		}
		reply(w, 200, v)
	}))
	mux.HandleFunc("PUT /api/backups/settings", a.protect(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Enabled bool
			Hour    int
			Zone    string
		}
		if readBody(w, r, &req) {
			a.noteZone(req.Zone)
			done(w, a.backups.configure(req.Enabled, req.Hour))
		}
	}))
	mux.HandleFunc("POST /api/backups/run", a.protect(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Server string }
		if !readBody(w, r, &req) {
			return
		}
		if req.Server != "" && !a.mayServer(r, req.Server) || req.Server == "" && currentUser(r).Role != roleOwner {
			replyErr(w, 403, errors.New("Your role doesn't allow this. Ask an owner of this machine."))
			return
		}
		done(w, a.backups.startNow(req.Server))
	}))
	mux.HandleFunc("GET /api/backups/drives", a.protect(func(w http.ResponseWriter, r *http.Request) {
		if a.cfg.Dev {
			replyErr(w, http.StatusConflict, errors.New("Drives work on a BasaltOS machine, not in dev mode."))
			return
		}
		l, err := drives(a.store.view().BackupDrive)
		if err != nil {
			replyErr(w, 500, err)
			return
		}
		reply(w, 200, l)
	}))
	mux.HandleFunc("PUT /api/backups/drive", a.protect(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ UUID string }
		if readBody(w, r, &req) {
			done(w, a.backups.chooseDrive(req.UUID))
		}
	}))
	mux.HandleFunc("POST /api/backups/drive/erase", a.protect(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Path, Confirm string }
		if !readBody(w, r, &req) {
			return
		}
		if a.cfg.Dev {
			replyErr(w, http.StatusConflict, errors.New("Drives work on a BasaltOS machine, not in dev mode."))
			return
		}
		d, err := eraseDrive(req.Path, req.Confirm)
		if err == nil {
			err = a.backups.chooseDrive(d.UUID)
		}
		done(w, err)
	}))
	mux.HandleFunc("POST /api/backups/drive/copy", a.protect(func(w http.ResponseWriter, r *http.Request) {
		if info := a.backups.driveInfo(); info == nil || !info.Present {
			replyErr(w, http.StatusConflict, errors.New("The backup drive isn't plugged in."))
			return
		}
		go a.backups.syncDrive()
		done(w, nil)
	}))
	mux.HandleFunc("GET /api/backups/drive/backups", a.protect(func(w http.ResponseWriter, r *http.Request) {
		l, err := a.backups.driveBackups()
		if err != nil {
			replyErr(w, http.StatusConflict, errors.New(cap1(err.Error())+"."))
			return
		}
		reply(w, 200, l)
	}))
	mux.HandleFunc("POST /api/backups/drive/{machine}/{server}/{stamp}/restore", a.protect(func(w http.ResponseWriter, r *http.Request) {
		var req RestoreRequest
		if readBody(w, r, &req) {
			done(w, a.backups.restoreFromDrive(r.PathValue("machine"), r.PathValue("server"), r.PathValue("stamp"), req))
		}
	}))
	mux.HandleFunc("POST /api/backups/drive/{machine}/restore-all", a.protect(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Eula bool }
		if readBody(w, r, &req) {
			done(w, a.backups.restoreMachine(r.PathValue("machine"), req.Eula))
		}
	}))
	mux.HandleFunc("POST /api/backups/{server}/{stamp}/restore", a.protect(func(w http.ResponseWriter, r *http.Request) {
		var req RestoreRequest
		if readBody(w, r, &req) {
			req.by = currentUser(r).ID
			done(w, a.backups.restore(r.PathValue("server"), r.PathValue("stamp"), req))
		}
	}))
	mux.HandleFunc("DELETE /api/backups/{server}/{stamp}", a.protect(func(w http.ResponseWriter, r *http.Request) {
		done(w, a.backups.delete(r.PathValue("server"), r.PathValue("stamp")))
	}))
	mux.HandleFunc("GET /api/backups/{server}/{stamp}/download", a.protect(func(w http.ResponseWriter, r *http.Request) {
		sb, err := a.backups.find(r.PathValue("server"), r.PathValue("stamp"))
		if err != nil {
			replyErr(w, 404, err)
			return
		}
		f, err := os.Open(sb.archive(a.backups.dir))
		if err != nil {
			replyErr(w, 404, err)
			return
		}
		defer f.Close()
		name := notSlug.ReplaceAllString(strings.ToLower(sb.info.Server.Name), "-") + "-" + sb.info.Created.In(a.backups.zone()).Format("2006-01-02-1504") + ".tar.gz"
		w.Header().Set("Content-Type", "application/gzip")
		w.Header().Set("Content-Disposition", `attachment; filename="`+strings.Trim(name, "-")+`"`)
		http.ServeContent(w, r, "", sb.info.Created, f)
	}))
}
