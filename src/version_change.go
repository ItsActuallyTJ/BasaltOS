package main

// Changing a server's version: Paper 26.2 to 26.3, a newer build of the same
// version, or a newer NeoForge. It is a restore with different server files.
// The server is backed up first, the folder is built afresh from that backup
// with the new files, and the backup is remembered so the page can offer to
// go back if the new version won't start.

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"
)

var kindNames = map[string]string{"paper": "Paper", "fabric": "Fabric", "vanilla": "Minecraft", "neoforge": "NeoForge", "purpur": "Purpur", "forge": "Forge", "quilt": "Quilt"}

// changeVersion checks the request and starts the change in the background.
// Mistakes the person can fix are reported at once.
func (b *Backups) changeVersion(id, ver string) error {
	m := b.mgr
	s, l := b.store.server(id), m.get(id)
	if s == nil || l == nil {
		return errors.New("That server no longer exists.")
	}
	if !s.Installed {
		return errors.New("This server didn't finish installing.")
	}
	if _, ok := providers[s.Kind]; !ok {
		return errors.New("BasaltOS can't change the version of this kind of server.")
	}
	ver = strings.TrimSpace(ver)
	if !releaseVersion.MatchString(ver) {
		return errors.New("Choose a Minecraft version.")
	}
	if compareDotted(ver, s.Version) < 0 {
		return fmt.Errorf("Minecraft can't open a world in an older version than it was last played in, so BasaltOS only moves servers forward. To go back, restore a backup from before Minecraft %s.", s.Version)
	}
	l.mu.Lock()
	st := l.status
	l.mu.Unlock()
	if st == Installing || st == Stopping {
		return errors.New("Wait until the server has finished what it's doing, then try again.")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	art, err := b.resolve(ctx, BackupServer{Kind: s.Kind, Version: ver})
	if err != nil {
		return err
	}
	if ver == s.Version && art.Build == s.Build && art.Loader == s.Loader {
		return fmt.Errorf("This server already runs the newest %s for Minecraft %s.", kindNames[s.Kind], ver)
	}
	if bin, _ := pickJava(art.Java, m.javas); bin == "" {
		return fmt.Errorf("Minecraft %s needs Java %d, which this version of BasaltOS does not include. Update BasaltOS first.", ver, art.Java)
	}
	if !b.work.TryLock() {
		return errors.New("A backup or restore is running. Try again when it's done.")
	}
	b.setProblem(nil)
	go func() {
		defer b.work.Unlock()
		defer b.setJob(nil)
		if err := b.change(id, ver, art); err != nil {
			log.Printf("version change %s: %v", id, err)
			b.setProblem(fmt.Errorf("Changing the version didn't work: %s", err))
			l.addLine("[BasaltOS] Changing the version didn't work: " + err.Error())
			l.mu.Lock()
			l.message = "Changing the version didn't work: " + strings.TrimSuffix(err.Error(), ".") + "."
			l.mu.Unlock()
		}
	}()
	return nil
}

func (b *Backups) change(id, ver string, art *Artifact) error {
	s, l := b.store.server(id), b.mgr.get(id)
	if s == nil || l == nil {
		return errors.New("that server no longer exists")
	}
	l.addLine(fmt.Sprintf("[BasaltOS] Changing to %s for Minecraft %s: backing up first", kindNames[s.Kind], ver))
	info, err := b.backupLocked(id, "before-version-change")
	if err != nil {
		return fmt.Errorf("the server couldn't be backed up first, so nothing was changed (%s)", strings.TrimSuffix(err.Error(), "."))
	}
	stamp := info.Created.Format(stampLayout)
	sb, err := b.find(id, stamp)
	if err != nil {
		return err
	}
	before := VersionChange{Version: s.Version, Build: s.Build, Loader: s.Loader, Backup: stamp, At: time.Now().UTC()}
	next := *s
	next.Version, next.Loader = ver, art.Loader
	what := kindNames[s.Kind] + " for Minecraft " + ver
	if art.Build != "" {
		what += ", " + art.Build
	}
	return b.rebuild(s, l, &next, art, b.archiveFor(sb), rebuildWords{
		doing: "Changing the version", start: "Setting up " + what + " with this server's world and settings",
		failed: "Changing the version didn't work", done: "Now running " + what,
	}, func(c *ServerConfig) {
		c.Version, c.Loader, c.Previous = ver, art.Loader, &before
	})
}
