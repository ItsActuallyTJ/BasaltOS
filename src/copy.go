package main

import (
	"errors"
	"fmt"
	"log"
	"net/http"
)

// A copy of a server is somewhere to try a new modpack version or a risky
// mod without touching the real one. It is a backup of the server restored
// as a new server, so it's made as warily as any restore: the archive is
// unpacked through os.Root before the game account owns the new folder.

// CopyRequest names the copy. Making one means running another Minecraft
// server, so it asks for the EULA like any new server.
type CopyRequest struct {
	Name string `json:"name"`
	Eula bool   `json:"eula"`
	by   string
}

// copyServer starts copying a server in the background. Mistakes the person
// can fix are reported at once; the rest shows on the Backups page, like a
// restore.
func (b *Backups) copyServer(id string, r CopyRequest) error {
	s := b.store.server(id)
	if s == nil {
		return errors.New("That server no longer exists.")
	}
	if !s.Installed {
		return errors.New("This server didn't finish installing, so there is nothing to copy.")
	}
	var ok bool
	if r.Name, ok = serverName(r.Name); !ok {
		return errors.New("Give the copy a name of 1 to 40 characters.")
	}
	if !r.Eula {
		return errors.New("Accept the Minecraft EULA to make a copy.")
	}
	// The backup and the unpacked copy both have to fit, with room left for
	// worlds. A backup is usually well under half the folder.
	size := b.mgr.folderSize(id)
	if need, free := size+size/2, b.space(b.cfg.DataDir); free < need {
		return fmt.Errorf("There isn't room for a copy. It needs about %s free, and %s is.", sizeText(need), sizeText(max(free, 0)))
	}
	if !b.work.TryLock() {
		return errors.New("A backup or restore is already running. Try again when it's done.")
	}
	b.setProblem(nil)
	from := *s
	go func() {
		defer b.work.Unlock()
		defer b.setJob(nil)
		err := b.copyLocked(&from, r)
		if err != nil {
			log.Printf("copy %s: %v", from.ID, err)
			b.setProblem(fmt.Errorf("The copy didn't work: %s", err))
		}
	}()
	return nil
}

func (b *Backups) copyLocked(from *ServerConfig, r CopyRequest) error {
	info, err := b.backupLocked(from.ID, "before-copy")
	if err != nil {
		return err
	}
	sb, err := b.find(from.ID, info.Created.Format(stampLayout))
	if err != nil {
		return err
	}
	return b.restoreNew(sb, r.Name, r.by, from)
}

func (a *App) copyRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/servers/{id}/copy", a.withServer(func(w http.ResponseWriter, r *http.Request, s *ServerConfig) {
		var req CopyRequest
		if readBody(w, r, &req) {
			req.by = currentUser(r).ID
			done(w, a.backups.copyServer(s.ID, req))
		}
	}))
}
