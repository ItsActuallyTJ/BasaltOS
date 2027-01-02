package main

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
)

// Restoring a backup builds the server's folder afresh, exactly like a new
// server: BasaltOS downloads the server files, then unpacks the backup into
// the empty folder before the game account owns it. Replacing a server keeps
// its old folder aside until the new one is complete, so a failed restore
// changes nothing.

// backupArchive unpacks a backup. The archive is treated as hostile, like an
// uploaded modpack: names go through os.Root, links and devices are left
// out, and it may not unpack to more than it claims or than the disk holds.
type backupArchive struct {
	file  string
	limit int64 // unpacked bytes it may write
}

func (a backupArchive) unpack(dir string) error {
	f, err := os.Open(a.file)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return errors.New("the backup is damaged")
	}
	tr := tar.NewReader(gz)
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	limit := a.limit
	if freeSpace(dir) < limit {
		return errors.New("there isn't enough free space to restore this backup")
	}
	made := map[string]bool{}
	mkdirs := func(p string) error {
		cur := ""
		for _, part := range strings.Split(p, "/") {
			cur = path.Join(cur, part)
			if made[cur] {
				continue
			}
			if err := root.Mkdir(cur, 0o755); err != nil && !errors.Is(err, os.ErrExist) {
				return err
			}
			made[cur] = true
		}
		return nil
	}
	var written int64
	for n := 0; ; n++ {
		h, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return errors.New("the backup is damaged")
		}
		if n > maxBackupFiles {
			return errors.New("the backup holds too many files")
		}
		rest, ok := strings.CutPrefix(h.Name, backupFilesDir)
		if !ok {
			continue // the manifest, or something that isn't ours
		}
		rel := packPath(strings.TrimSuffix(rest, "/"))
		isDir := h.Typeflag == tar.TypeDir
		if rel == "" || leaveOut(rel, isDir) {
			continue
		}
		switch {
		case isDir:
			if err := mkdirs(rel); err != nil {
				return err
			}
		case h.Typeflag == tar.TypeReg:
			if written += h.Size; h.Size < 0 || written > limit {
				return errors.New("the backup unpacks to more than it says")
			}
			if d := path.Dir(rel); d != "." {
				if err := mkdirs(d); err != nil {
					return err
				}
			}
			root.Remove(rel) // a repeated name: the later one wins
			w, err := root.OpenFile(rel, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
			if err != nil {
				return fmt.Errorf("%s could not be restored: %w", clipText(rel, 80), err)
			}
			_, err = io.Copy(w, io.LimitReader(tr, h.Size))
			if cerr := w.Close(); err == nil {
				err = cerr
			}
			if err != nil {
				return explain(err)
			}
		}
		// Links, devices and anything else have no place in a server's folder.
	}
}

// resolveFor finds the server files for what a backup describes. The exact
// build may be gone; the newest build of the same version is close enough,
// as it is for a new server.
func (m *Manager) resolveFor(ctx context.Context, s BackupServer) (*Artifact, error) {
	if b := buildResolvers[s.Kind]; b != nil && s.Loader != "" {
		return b.resolveBuild(ctx, s.Version, s.Loader)
	}
	p, ok := providers[s.Kind]
	if !ok {
		return nil, fmt.Errorf("this BasaltOS can't run %s servers", s.Kind)
	}
	return p.Resolve(ctx, s.Version)
}

// ---- Starting a restore ---------------------------------------------------------

type RestoreRequest struct {
	Mode string `json:"mode"` // replace or new
	Name string `json:"name"` // for a new server
	Eula bool   `json:"eula"` // for a new server, which will start
	by   string // the person restoring, who may use the new server
}

// restore starts restoring a backup in the background. Mistakes the person
// can fix are reported at once; the rest shows on the Backups page.
func (b *Backups) restore(server, stamp string, r RestoreRequest) error {
	sb, err := b.find(server, stamp)
	if err != nil {
		return err
	}
	switch r.Mode {
	case "replace":
		if b.store.server(server) == nil {
			return errors.New("That server was deleted. Restore the backup as a new server instead.")
		}
	case "new":
		var ok bool
		if r.Name, ok = serverName(r.Name); !ok {
			return errors.New("Give the new server a name of 1 to 40 characters.")
		}
		if !r.Eula {
			return errors.New("Accept the Minecraft EULA to restore as a new server.")
		}
	default:
		return errors.New("Choose whether to replace the server or make a new one.")
	}
	if !b.work.TryLock() {
		return errors.New("A backup or restore is already running. Try again when it's done.")
	}
	b.setProblem(nil)
	go func() {
		defer b.work.Unlock()
		defer b.setJob(nil)
		var err error
		if r.Mode == "replace" {
			err = b.replace(sb)
		} else {
			err = b.restoreNew(sb, r.Name, r.by, nil)
		}
		if err != nil {
			log.Printf("restore %s/%s: %v", sb.server, sb.stamp, err)
			b.setProblem(fmt.Errorf("The restore didn't work: %s", err))
		}
	}()
	return nil
}

// check makes sure the archive is the one that was written.
func (b *Backups) check(sb *storedBackup, name string) error {
	b.setJob(&BackupJob{Server: sb.server, Name: name, Doing: "Checking the backup"})
	sum, err := fileSHA256(sb.archive(b.dir))
	if err != nil || sum != sb.info.SHA256 {
		return errors.New("the backup file is damaged")
	}
	return nil
}

func (b *Backups) archiveFor(sb *storedBackup) backupArchive {
	return backupArchive{file: sb.archive(b.dir), limit: sb.info.Bytes}
}

// restoreNew makes a new server from a backup. With from, the server the
// backup was just made of, it's a copy: it starts stopped, and what ties the
// original to the outside (its relay address, the router, extra ports,
// cloud backups and timetables) stays with the original.
func (b *Backups) restoreNew(sb *storedBackup, name, by string, from *ServerConfig) error {
	if err := b.check(sb, name); err != nil {
		return err
	}
	b.setJob(&BackupJob{Server: sb.server, Name: name, Doing: "Downloading the server files"})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	src := sb.info.Server
	art, err := b.resolve(ctx, src)
	if err != nil {
		return err
	}
	mem := src.MemoryMB
	if most := maxHeapMB(totalMemoryMB() - systemReserve); mem > most {
		mem = most
	}
	s := &ServerConfig{Name: name, Kind: src.Kind, Version: src.Version, MemoryMB: max(mem, minMemoryMB),
		Addons: cleanAddons(src.Addons), RestoredFrom: sb.server, EulaAccepted: time.Now().UTC(), CreatedBy: by}
	// Its old port, if nothing here uses it; otherwise the next free one.
	none := func(*ServerConfig, int) bool { return false }
	if !reservedPort(b.cfg, src.Port) && src.Port < 65536 && portOwner(b.store.view().Servers, "both", src.Port, none) == "" {
		s.Port = src.Port
	}
	if from != nil {
		s.RestoredFrom, s.Bedrock, s.CrashRestartOff = from.ID, from.Bedrock, from.CrashRestartOff
		s.MapPort, s.VoicePort, s.MapAccepted = from.MapPort, from.VoicePort, from.MapAccepted
	}
	id, err := b.mgr.addServer(s, art, b.archiveFor(sb), nil, from == nil)
	if err != nil || from != nil {
		return err
	}
	// The rest of how it was set up, where it still fits on this machine.
	if len(src.Ports) > 0 {
		if err := b.mgr.setPorts(id, src.Ports); err != nil {
			log.Printf("restore %s: extra ports: %v", id, err)
		}
	}
	reach := map[bool]string{true: "router"}[src.Public]
	if src.Relay {
		reach = "relay"
	}
	if reach != "" {
		_ = b.mgr.setReach(id, reach)
	}
	if src.RelayAsk != "" && checkRelayName(src.RelayAsk) == nil {
		_ = b.store.updateServer(id, func(c *ServerConfig) { c.RelayAsk = src.RelayAsk })
	}
	return nil
}

// cleanAddons keeps only sensible entries from a backup, which may come from
// a drive anyone could have written to.
func cleanAddons(m map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range m {
		if len(out) < 500 && len(k) <= 200 && len(v) <= 64 && k == path.Base(k) && !strings.ContainsAny(k+v, "\x00/\n") {
			out[k] = v
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// replace puts a backup in place of the server it came from. The server is
// backed up first, so a restore can itself be undone.
func (b *Backups) replace(sb *storedBackup) error {
	m := b.mgr
	s, l := b.store.server(sb.server), m.get(sb.server)
	if s == nil || l == nil {
		return errors.New("that server no longer exists")
	}
	if err := b.check(sb, s.Name); err != nil {
		return err
	}
	st := l.state()
	if st == Installing {
		return errors.New("the server is being set up. Try again when it's done")
	}
	// The backup made first must not push out the one being restored.
	b.restoring = sb
	defer func() { b.restoring = nil }()
	if s.Installed {
		if _, err := b.backupLocked(s.ID, "before-restore"); err != nil {
			return fmt.Errorf("the server couldn't be backed up first, so nothing was changed (%s)", strings.TrimSuffix(err.Error(), "."))
		}
	}
	b.setJob(&BackupJob{Server: s.ID, Name: s.Name, Doing: "Downloading the server files"})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	art, err := b.resolve(ctx, sb.info.Server)
	if err != nil {
		return err
	}
	if !m.canRunJava(art.Java) {
		return javaError(sb.info.Server.Version, art.Java)
	}
	src := sb.info.Server
	next := *s
	next.Kind, next.Version, next.Loader, next.Addons = src.Kind, src.Version, src.Loader, src.Addons
	return b.rebuild(s, l, &next, art, b.archiveFor(sb), rebuildWords{
		doing: "Restoring", start: "Restoring the backup from " + sb.info.Created.In(b.zone()).Format("Jan 2, 15:04"),
		failed: "The restore didn't work", done: "Restored",
	}, func(c *ServerConfig) {
		c.Kind, c.Version, c.Loader, c.Addons = src.Kind, src.Version, src.Loader, src.Addons
		c.Previous = nil // it is back on what the backup had
	})
}

type rebuildWords struct{ doing, start, failed, done string }

// rebuildMarker sits beside a server's folder while it's rebuilt.
const rebuildMarker = ".rebuilding"

// recoverRebuilds finishes what a power cut interrupted, before any server
// starts. A rebuild whose token reached the settings finished, so only its
// leftover old folder goes. Otherwise the folder may be half unpacked, so
// the old one is put back, and the console says so.
func (m *Manager) recoverRebuilds() {
	markers, _ := filepath.Glob(filepath.Join(m.cfg.DataDir, "servers", "*"+rebuildMarker))
	for _, marker := range markers {
		dir := strings.TrimSuffix(marker, rebuildMarker)
		id := filepath.Base(dir)
		token, _ := os.ReadFile(marker)
		aside := dir + ".before-restore"
		s := m.store.server(id)
		if s != nil && s.Rebuilt != "" && s.Rebuilt == string(token) {
			os.RemoveAll(aside)
			os.Remove(marker)
			continue
		}
		if _, err := os.Lstat(aside); err != nil {
			os.Remove(marker) // cut off before the old folder was moved: nothing changed
			continue
		}
		if err := os.RemoveAll(dir); err != nil {
			log.Printf("recover %s: %v", id, err)
			continue
		}
		if err := os.Rename(aside, dir); err != nil {
			log.Printf("recover %s: %v", id, err)
			continue
		}
		os.Remove(marker)
		log.Printf("recover %s: a restore was cut short, so the server was put back as it was", id)
		if l := m.get(id); l != nil {
			l.addLine("[BasaltOS] The last restore or version change was cut short, so the server was put back as it was before. Its backup from just before is on the Backups page.")
		}
	}
}

// rebuild makes a server's folder afresh from a backup, with the server files
// in art, and starts it again if it was running. The old folder stays until
// the new one is complete, and comes back if anything fails. apply records
// the change in the server's settings.
func (b *Backups) rebuild(s *ServerConfig, l *Live, next *ServerConfig, art *Artifact, u unpacker, w rebuildWords, apply func(*ServerConfig)) error {
	m := b.mgr
	l.mu.Lock()
	wasRunning, starting := l.status.alive(), l.starting
	l.mu.Unlock()
	if starting {
		return errors.New("the server is starting. Try again in a moment")
	}
	if wasRunning {
		b.setJob(&BackupJob{Server: s.ID, Name: s.Name, Doing: "Stopping the server"})
		if err := m.stop(s.ID, true); err != nil {
			return err
		}
	}
	// Reserve the server in one step before its folder moves, so a start
	// pressed now is refused instead of running with no folder (#143).
	if !m.hold(s.ID) {
		return errors.New("the server was started again. Stop it and try again")
	}
	held := true
	defer func() {
		if held {
			l.set(Stopped, "")
		}
	}()
	b.setJob(&BackupJob{Server: s.ID, Name: s.Name, Doing: w.doing})
	dir := b.cfg.serverDir(s.ID)
	aside := dir + ".before-restore"
	os.RemoveAll(aside) // from an earlier restore that was cut short
	// The marker says a rebuild is under way. Its token goes into the
	// settings in the same write that records the rebuild, so after a power
	// cut recoverRebuilds can tell a finished one from a half-made folder.
	token := randomID()
	marker := dir + rebuildMarker
	if err := writeFileAtomic(marker, []byte(token), 0o600); err != nil {
		return err
	}
	if err := os.Rename(dir, aside); err != nil && !errors.Is(err, os.ErrNotExist) {
		os.Remove(marker)
		return err
	}
	l.addLine("[BasaltOS] " + w.start)
	// undo puts the old folder back and says why, for a failure at any step.
	undo := func(err error) error {
		os.RemoveAll(dir)
		if rerr := os.Rename(aside, dir); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
			log.Printf("rebuild: putting the old folder back: %v", rerr)
		} else {
			os.Remove(marker)
		}
		held = false
		l.set(Stopped, "")
		l.addLine("[BasaltOS] " + w.failed + ", so the server is as it was: " + err.Error())
		if wasRunning {
			_ = m.start(s.ID)
		}
		return err
	}
	if err := m.buildFolder(l, next, art, u); err != nil {
		return undo(err)
	}
	err := b.store.updateServer(s.ID, func(c *ServerConfig) {
		apply(c)
		c.Build, c.Channel, c.Java, c.Flags, c.Installed = art.Build, art.Channel, art.Java, art.Flags, true
		c.Rebuilt = token
	})
	if err != nil {
		// The new folder is complete, but without its settings it would
		// run as the old version, so it's not kept (#144).
		return undo(fmt.Errorf("its settings couldn't be saved: %w", err))
	}
	os.Remove(marker)
	os.RemoveAll(aside)
	held = false
	l.set(Stopped, "")
	l.addLine("[BasaltOS] " + w.done)
	if wasRunning {
		return m.start(s.ID)
	}
	return nil
}
