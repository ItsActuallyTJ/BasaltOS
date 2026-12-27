package main

// Updating a modpack: the person uploads the pack's new server files, and
// the server moves to them without losing its world. Like a version change it
// is a restore with different files. The server is backed up first, its
// folder is built afresh from that backup, the pack's own folders are swapped
// for the new ones, and the backup is remembered so the page can go back.
// The new pack is data, never code, exactly like a first upload.

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path"
	"strings"
	"time"
)

// packFolders are the folders a pack owns outright. When the new pack has
// one, the old one goes first, so mods and scripts the pack dropped don't
// linger. Any other folder the pack brings is merged, file by file.
var packFolders = map[string]bool{
	"mods": true, "config": true, "defaultconfigs": true, "kubejs": true, "scripts": true,
	"global_packs": true, "openloader": true, "packmenu": true,
}

// keptFiles are the server's own settings and lists. A pack may ship its own
// copies, which are used only by a server that has none yet.
var keptFiles = map[string]bool{
	"server.properties": true, "whitelist.json": true, "ops.json": true,
	"banned-players.json": true, "banned-ips.json": true, "usercache.json": true,
}

// packKinds are the servers a modpack can run on.
var packKinds = map[string]bool{"neoforge": true, "forge": true, "fabric": true, "quilt": true}

// packUpdate builds the folder: the backup first, then the new pack over it.
type packUpdate struct {
	backup unpacker
	pk     *pack
	addons map[string]string // mods the person added on the Mods tab
	gone   int               // old mods left out, for the console
}

func (u *packUpdate) unpack(dir string) error {
	if err := u.backup.unpack(dir); err != nil {
		return err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()

	// A folder with a level.dat is a world, whatever it's called, and a pack
	// never writes into one.
	worlds := map[string]bool{}
	top, _ := readDir(root)
	for _, fi := range top {
		if fi.IsDir() {
			if st, err := root.Lstat(fi.Name() + "/level.dat"); err == nil && st.Mode().IsRegular() {
				worlds[fi.Name()] = true
			}
		}
	}
	brings := map[string]bool{}
	if err := u.pk.entries(func(rel string, _ *zip.File) {
		if t, _, nested := strings.Cut(rel, "/"); nested {
			brings[t] = true
		}
	}); err != nil {
		return err
	}

	disabled := map[string]bool{} // mods the person switched off stay off
	for f := range brings {
		if !packFolders[f] || worlds[f] {
			continue
		}
		if f != "mods" {
			if err := removeTree(root, f); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			continue
		}
		mods, err := root.OpenRoot("mods")
		if errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return err
		}
		list, _ := readDir(mods)
		for _, fi := range list {
			name := fi.Name()
			jar := strings.TrimSuffix(name, ".disabled")
			if name != jar {
				disabled[jar] = true
			}
			if _, mine := u.addons[jar]; mine && fi.Mode().IsRegular() {
				continue // added on the Mods tab, so it's the person's
			}
			if err := removeTree(mods, name); err != nil {
				mods.Close()
				return err
			}
			if strings.HasSuffix(strings.ToLower(jar), ".jar") {
				u.gone++
			}
		}
		mods.Close()
	}

	return u.pk.unpackWith(dir, func(rel string) string {
		t, _, nested := strings.Cut(rel, "/")
		if worlds[t] {
			return ""
		}
		if !nested && keptFiles[strings.ToLower(rel)] {
			if _, err := root.Lstat(rel); err == nil {
				return ""
			}
		}
		if d, name := path.Split(rel); d == "mods/" && disabled[name] {
			return rel + ".disabled"
		}
		return rel
	})
}

// updatePack checks the request and starts the update in the background.
// Mistakes the person can fix are reported at once.
func (b *Backups) updatePack(id, packID string) error {
	m := b.mgr
	s, l := b.store.server(id), m.get(id)
	if s == nil || l == nil {
		return errors.New("That server no longer exists.")
	}
	if !s.Installed {
		return errors.New("This server didn't finish installing.")
	}
	if !packKinds[s.Kind] {
		return errors.New("Only NeoForge, Forge, Fabric and Quilt servers run modpacks.")
	}
	pk, err := m.packs.take(packID)
	if err != nil {
		return err
	}
	used := false
	defer func() {
		if !used {
			m.packs.give(pk) // for another try
		}
	}()
	in := pk.info
	if in.Kind != s.Kind {
		return fmt.Errorf("This pack runs on %s, but this server runs %s. Create a new server from it instead.", kindNames[in.Kind], kindNames[s.Kind])
	}
	if compareDotted(in.Version, s.Version) < 0 {
		return fmt.Errorf("This pack is for Minecraft %s, older than the %s this world was last played in. Minecraft can't open a world in an older version.", in.Version, s.Version)
	}
	st := l.state()
	if st == Installing || st == Stopping {
		return errors.New("Wait until the server has finished what it's doing, then try again.")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	art, err := b.resolve(ctx, BackupServer{Kind: in.Kind, Version: in.Version, Loader: in.Loader})
	if err != nil {
		return err
	}
	if !m.canRunJava(art.Java) {
		return javaError(in.Version, art.Java)
	}
	if !b.work.TryLock() {
		return errors.New("A backup or restore is running. Try again when it's done.")
	}
	used = true
	b.setProblem(nil)
	go func() {
		defer b.work.Unlock()
		defer b.setJob(nil)
		defer pk.remove()
		if err := b.applyPack(id, pk, art); err != nil {
			log.Printf("pack update %s: %v", id, err)
			b.setProblem(fmt.Errorf("Updating the modpack didn't work: %s", err))
			l.addLine("[BasaltOS] Updating the modpack didn't work: " + err.Error())
			l.setMessage("Updating the modpack didn't work: " + strings.TrimSuffix(err.Error(), ".") + ".")
		}
	}()
	return nil
}

func (b *Backups) applyPack(id string, pk *pack, art *Artifact) error {
	s, l := b.store.server(id), b.mgr.get(id)
	if s == nil || l == nil {
		return errors.New("that server no longer exists")
	}
	in := pk.info
	l.addLine("[BasaltOS] Updating the modpack: backing up first")
	info, err := b.backupLocked(id, "before-pack-update")
	if err != nil {
		return fmt.Errorf("the server couldn't be backed up first, so nothing was changed (%s)", strings.TrimSuffix(err.Error(), "."))
	}
	stamp := info.Created.Format(stampLayout)
	sb, err := b.find(id, stamp)
	if err != nil {
		return err
	}
	before := VersionChange{Version: s.Version, Build: s.Build, Loader: s.Loader, Backup: stamp, At: time.Now().UTC(), Pack: true}
	next := *s
	next.Version, next.Loader = in.Version, art.Loader
	what := kindNames[in.Kind] + " for Minecraft " + in.Version
	if art.Loader != "" {
		what = kindNames[in.Kind] + " " + art.Loader + " for Minecraft " + in.Version
	}
	u := &packUpdate{backup: b.archiveFor(sb), pk: pk, addons: s.Addons}
	err = b.rebuild(s, l, &next, art, u, rebuildWords{
		doing: "Updating the modpack", start: "Putting the new pack's files in place, keeping the world and settings",
		failed: "Updating the modpack didn't work", done: "The modpack is updated, on " + what,
	}, func(c *ServerConfig) {
		c.Version, c.Loader, c.Previous = in.Version, art.Loader, &before
	})
	if err == nil && u.gone > 0 {
		files := fmt.Sprintf("%d mod files from before were", u.gone)
		if u.gone == 1 {
			files = "1 mod file from before was"
		}
		l.addLine(fmt.Sprintf("[BasaltOS] %s replaced by the new pack's. Mods added on the Mods tab were kept; any you uploaded yourself are in the backup from %s.",
			files, info.Created.In(b.zone()).Format("Jan 2, 15:04")))
	}
	return err
}

func (a *App) packUpdateRoutes(mux *http.ServeMux) {
	// A modpack's new server files, uploaded to /api/packs first.
	mux.HandleFunc("POST /api/servers/{id}/pack", a.withServer(func(w http.ResponseWriter, r *http.Request, s *ServerConfig) {
		var req struct {
			Pack string `json:"pack"`
		}
		if !readBody(w, r, &req) {
			return
		}
		if err := a.backups.updatePack(s.ID, req.Pack); err != nil {
			replyErr(w, 409, err)
			return
		}
		reply(w, 202, map[string]bool{"ok": true})
	}))
}
