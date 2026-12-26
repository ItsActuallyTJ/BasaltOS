package main

import (
	"context"
	"errors"
	"io"
	"mime"
	"net/http"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"
)

// withServer wraps a handler that works on one existing, installed server.
func (a *App) withServer(h func(http.ResponseWriter, *http.Request, *ServerConfig)) http.HandlerFunc {
	return a.protect(func(w http.ResponseWriter, r *http.Request) {
		s := a.store.server(r.PathValue("id"))
		if s == nil {
			replyErr(w, 404, errors.New("That server no longer exists."))
			return
		}
		if !s.Installed {
			replyErr(w, 409, errors.New("This server has not finished installing."))
			return
		}
		h(w, r, s)
	})
}

// withFiles also opens its folder and checks the path in the address.
func (a *App) withFiles(h func(http.ResponseWriter, *http.Request, *ServerConfig, *ServerFiles, string)) http.HandlerFunc {
	return a.withServer(func(w http.ResponseWriter, r *http.Request, s *ServerConfig) {
		p, err := cleanPath(r.URL.Query().Get("path"))
		if err != nil {
			replyErr(w, 400, err)
			return
		}
		f, err := openFiles(a.cfg, s.ID)
		if err != nil {
			replyErr(w, 404, err)
			return
		}
		defer f.Close()
		h(w, r, s, f, p)
	})
}

func (a *App) moreRoutes(mux *http.ServeMux) {
	// ---- Machine
	mux.HandleFunc("GET /api/machine", a.protect(func(w http.ResponseWriter, r *http.Request) {
		after, _ := strconv.Atoi(r.URL.Query().Get("after"))
		hist, cores, load, feed := a.stats.machineSince(after, r.URL.Query().Get("from"))
		reply(w, 200, map[string]any{"system": a.system(), "hardware": hardware(a.mgr), "history": hist, "cores": cores, "load": load,
			"every": int(sampleEvery / time.Second), "feed": feed})
	}))

	// ---- One server's numbers and settings
	mux.HandleFunc("GET /api/servers/{id}/performance", a.withServer(func(w http.ResponseWriter, r *http.Request, s *ServerConfig) {
		l := a.mgr.get(s.ID)
		if l == nil {
			replyErr(w, 404, errors.New("That server no longer exists."))
			return
		}
		after, _ := strconv.Atoi(r.URL.Query().Get("after"))
		hist, feed := a.stats.serverSince(s.ID, after, r.URL.Query().Get("from"))
		reply(w, 200, map[string]any{"history": hist, "tick": l.askTick(s.Version), "tickSupported": supportsTick(s.Version),
			"limitMB": memoryLimit(s.MemoryMB), "folderMB": a.mgr.folderSize(s.ID) >> 20, "every": int(sampleEvery / time.Second), "feed": feed})
	}))
	mux.HandleFunc("GET /api/servers/{id}/sessions", a.withServer(func(w http.ResponseWriter, r *http.Request, s *ServerConfig) {
		before, _ := strconv.ParseInt(r.URL.Query().Get("before"), 10, 64)
		reply(w, 200, a.mgr.sessions.view(s.ID, max(before, 0)))
	}))
	mux.HandleFunc("GET /api/servers/{id}/history", a.withServer(func(w http.ResponseWriter, r *http.Request, s *ServerConfig) {
		v := a.mgr.history.view(s.ID, r.URL.Query().Get("range") == "week")
		reply(w, 200, map[string]any{"history": v, "limitMB": memoryLimit(s.MemoryMB), "tickSupported": supportsTick(s.Version)})
	}))
	mux.HandleFunc("PUT /api/servers/{id}/settings", a.withServer(func(w http.ResponseWriter, r *http.Request, s *ServerConfig) {
		var req struct{ Port, MemoryMB int }
		if readBody(w, r, &req) {
			done(w, a.mgr.configure(s.ID, req.Port, req.MemoryMB))
		}
	}))
	mux.HandleFunc("GET /api/servers/{id}/listening", a.withServer(func(w http.ResponseWriter, r *http.Request, s *ServerConfig) {
		out := []Listener{}
		if pid := a.mgr.pids()[s.ID]; pid != 0 {
			for _, l := range listeners(pid) {
				if l.Port != s.Port && !handled(s.Ports, l) {
					out = append(out, l)
				}
			}
		}
		reply(w, 200, out)
	}))
	mux.HandleFunc("PUT /api/servers/{id}/reach", a.withServer(func(w http.ResponseWriter, r *http.Request, s *ServerConfig) {
		var req struct{ Reach string }
		if readBody(w, r, &req) {
			done(w, a.mgr.setReach(s.ID, req.Reach))
		}
	}))
	mux.HandleFunc("PUT /api/servers/{id}/relay-name", a.withServer(func(w http.ResponseWriter, r *http.Request, s *ServerConfig) {
		var req struct{ Name string }
		if readBody(w, r, &req) {
			done(w, a.mgr.setRelayName(s.ID, req.Name))
		}
	}))
	mux.HandleFunc("PUT /api/servers/{id}/relay-proxy", a.withServer(func(w http.ResponseWriter, r *http.Request, s *ServerConfig) {
		var req struct {
			On bool `json:"on"`
		}
		if readBody(w, r, &req) {
			done(w, a.mgr.store.updateServer(s.ID, func(c *ServerConfig) { c.RelayProxy = req.On }))
		}
	}))
	mux.HandleFunc("PUT /api/servers/{id}/internet", a.withServer(func(w http.ResponseWriter, r *http.Request, s *ServerConfig) {
		var req struct{ Open bool }
		if readBody(w, r, &req) {
			done(w, a.mgr.setPublic(s.ID, req.Open))
		}
	}))
	mux.HandleFunc("PUT /api/servers/{id}/ports", a.withServer(func(w http.ResponseWriter, r *http.Request, s *ServerConfig) {
		rules := []PortRule{}
		if readBody(w, r, &rules) {
			done(w, a.mgr.setPorts(s.ID, rules))
		}
	}))

	// ---- Tailscale
	mux.HandleFunc("GET /api/tailscale", a.protect(func(w http.ResponseWriter, r *http.Request) {
		v := a.ts.status()
		if a.certs != nil && v.State == "connected" {
			v.Secure, v.CertProblem = a.certs.secureName()
		}
		reply(w, 200, v)
	}))
	mux.HandleFunc("POST /api/tailscale/join", a.protect(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Key, Name string }
		if readBody(w, r, &req) {
			done(w, a.ts.join(req.Key, req.Name))
		}
	}))
	mux.HandleFunc("POST /api/tailscale/leave", a.protect(func(w http.ResponseWriter, r *http.Request) {
		done(w, a.ts.leave())
	}))

	// ---- Backups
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

	// ---- Updates
	mux.HandleFunc("GET /api/update", a.protect(func(w http.ResponseWriter, r *http.Request) {
		reply(w, 200, a.upd.view())
	}))
	mux.HandleFunc("POST /api/update/check", a.protect(func(w http.ResponseWriter, r *http.Request) {
		if err := a.upd.check(r.Context(), true); err != nil {
			replyErr(w, http.StatusConflict, err)
			return
		}
		reply(w, 200, a.upd.view())
	}))
	mux.HandleFunc("POST /api/update/download", a.protect(func(w http.ResponseWriter, r *http.Request) {
		done(w, a.upd.download())
	}))
	mux.HandleFunc("POST /api/update/install", a.protect(func(w http.ResponseWriter, r *http.Request) {
		done(w, a.upd.install())
	}))
	mux.HandleFunc("PUT /api/update/test", a.protect(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ On bool }
		if readBody(w, r, &req) {
			done(w, a.upd.setTest(req.On))
		}
	}))

	// ---- Wi-Fi
	// The page only looks around when asked to (or when roaming, or not
	// connected): each scan takes the radio off the network for a moment.
	mux.HandleFunc("GET /api/wifi", a.protect(func(w http.ResponseWriter, r *http.Request) {
		reply(w, 200, a.wifi.status(r.URL.Query().Get("scan") == "1" || readSetting(a.store, func(s *Settings) bool { return s.WifiRoam })))
	}))
	mux.HandleFunc("PUT /api/wifi/roam", a.protect(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			On bool `json:"on"`
		}
		if !readBody(w, r, &req) {
			return
		}
		if a.cfg.Dev {
			replyErr(w, 409, errors.New("Wi-Fi isn't available in dev mode."))
			return
		}
		if err := a.store.update(func(s *Settings) { s.WifiRoam = req.On }); err != nil {
			replyErr(w, 500, err)
			return
		}
		// Wi-Fi drops while iwd restarts, which may be how this page is
		// reached, so the answer goes first.
		go func() {
			if err := a.wifi.setRoam(req.On); err != nil {
				a.wifi.noteFailure(err)
			}
		}()
		done(w, nil)
	}))
	mux.HandleFunc("POST /api/wifi/join", a.protect(a.wifiJoin))
	mux.HandleFunc("POST /api/wifi/forget", a.protect(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Name, Security string }
		if readBody(w, r, &req) {
			done(w, a.wifi.forget(req.Name, req.Security))
		}
	}))

	// ---- Plugins and mods
	a.addonUpdateRoutes(mux)
	mux.HandleFunc("GET /api/servers/{id}/addons", a.withServer(func(w http.ResponseWriter, r *http.Request, s *ServerConfig) {
		l, err := a.mgr.addons(s)
		if err != nil {
			replyErr(w, 409, err)
			return
		}
		reply(w, 200, l)
	}))
	mux.HandleFunc("GET /api/servers/{id}/addons/search", a.withServer(func(w http.ResponseWriter, r *http.Request, s *ServerConfig) {
		l, err := a.mgr.searchAddons(r.Context(), s, strings.TrimSpace(r.URL.Query().Get("q")))
		if err != nil {
			replyErr(w, 502, err)
			return
		}
		reply(w, 200, l)
	}))
	mux.HandleFunc("POST /api/servers/{id}/addons/install", a.withServer(func(w http.ResponseWriter, r *http.Request, s *ServerConfig) {
		var req struct{ Project string }
		if !readBody(w, r, &req) {
			return
		}
		a.addonMu.Lock()
		defer a.addonMu.Unlock()
		files, err := a.mgr.installAddon(r.Context(), a.store.server(s.ID), req.Project)
		if err != nil {
			replyErr(w, 409, err)
			return
		}
		reply(w, 200, map[string]any{"installed": files})
	}))
	// A modpack's server files, read before the server is created.
	mux.HandleFunc("POST /api/packs", a.protect(func(w http.ResponseWriter, r *http.Request) {
		info, err := a.mgr.packs.add(http.MaxBytesReader(w, r.Body, maxPackSize+1), r.URL.Query().Get("name"))
		if err != nil {
			replyErr(w, 400, err)
			return
		}
		reply(w, 200, info)
	}))
	mux.HandleFunc("POST /api/servers/{id}/addons/upload", a.withServer(func(w http.ResponseWriter, r *http.Request, s *ServerConfig) {
		t, err := a.mgr.tempFile()
		if err != nil {
			replyErr(w, 500, err)
			return
		}
		defer t.Close()
		if _, err := io.Copy(t, &spaceGuard{r: http.MaxBytesReader(w, r.Body, 512<<20), dir: a.cfg.DataDir}); err != nil {
			replyErr(w, 400, errors.New("The upload did not finish: "+err.Error()))
			return
		}
		a.addonMu.Lock()
		defer a.addonMu.Unlock()
		done(w, a.mgr.addAddon(a.store.server(s.ID), r.URL.Query().Get("name"), t, ""))
	}))
	mux.HandleFunc("PUT /api/servers/{id}/cloud", a.withServer(func(w http.ResponseWriter, r *http.Request, s *ServerConfig) {
		var req struct {
			On bool `json:"on"`
		}
		if !readBody(w, r, &req) {
			return
		}
		if err := a.backups.setCloudServer(s.ID, req.On); err != nil {
			replyErr(w, 409, err)
			return
		}
		reply(w, 200, map[string]bool{"ok": true})
	}))
	mux.HandleFunc("PUT /api/backups/cloud", a.protect(func(w http.ResponseWriter, r *http.Request) {
		var req CloudRequest
		if !readBody(w, r, &req) {
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), time.Minute)
		defer cancel()
		key, err := a.backups.cloudSetup(ctx, req)
		if errors.Is(err, errNeedKey) {
			reply(w, 409, map[string]any{"error": err.Error(), "needKey": true})
			return
		}
		if err != nil {
			replyErr(w, 400, err)
			return
		}
		reply(w, 200, map[string]string{"recoveryKey": key})
	}))
	mux.HandleFunc("DELETE /api/backups/cloud", a.protect(func(w http.ResponseWriter, r *http.Request) {
		if err := a.backups.cloudOff(); err != nil {
			replyErr(w, 500, err)
			return
		}
		reply(w, 200, map[string]bool{"ok": true})
	}))
	mux.HandleFunc("POST /api/backups/cloud/upload", a.protect(func(w http.ResponseWriter, r *http.Request) {
		if err := a.backups.cloudNow(); err != nil {
			replyErr(w, 409, err)
			return
		}
		reply(w, 202, map[string]bool{"ok": true})
	}))
	mux.HandleFunc("GET /api/backups/cloud/key", a.protect(func(w http.ResponseWriter, r *http.Request) {
		k, err := a.backups.recoveryKey()
		if err != nil {
			replyErr(w, 404, err)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		reply(w, 200, map[string]string{"recoveryKey": k})
	}))
	mux.HandleFunc("GET /api/backups/cloud/backups", a.protect(func(w http.ResponseWriter, r *http.Request) {
		l, err := a.backups.cloudBackups()
		if err != nil {
			replyErr(w, http.StatusConflict, errors.New(cap1(strings.TrimSuffix(err.Error(), "."))+"."))
			return
		}
		reply(w, 200, l)
	}))
	mux.HandleFunc("POST /api/backups/cloud/{machine}/{server}/{stamp}/restore", a.protect(func(w http.ResponseWriter, r *http.Request) {
		var req RestoreRequest
		if readBody(w, r, &req) {
			done(w, a.backups.restoreFromCloud(r.PathValue("machine"), r.PathValue("server"), r.PathValue("stamp"), req))
		}
	}))
	mux.HandleFunc("POST /api/backups/cloud/{machine}/restore-all", a.protect(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Eula bool }
		if readBody(w, r, &req) {
			done(w, a.backups.restoreCloudMachine(r.PathValue("machine"), req.Eula))
		}
	}))
	mux.HandleFunc("DELETE /api/backups/cloud/{machine}/{server}/{stamp}", a.protect(func(w http.ResponseWriter, r *http.Request) {
		done(w, a.backups.deleteFromCloud(r.PathValue("machine"), r.PathValue("server"), r.PathValue("stamp")))
	}))
	mux.HandleFunc("POST /api/servers/{id}/version", a.withServer(func(w http.ResponseWriter, r *http.Request, s *ServerConfig) {
		var req struct {
			Version string `json:"version"`
		}
		if !readBody(w, r, &req) {
			return
		}
		if err := a.backups.changeVersion(s.ID, req.Version); err != nil {
			replyErr(w, 409, err)
			return
		}
		reply(w, 202, map[string]bool{"ok": true})
	}))
	mux.HandleFunc("GET /api/alerts", a.protect(func(w http.ResponseWriter, r *http.Request) {
		reply(w, 200, a.mgr.alerts.view())
	}))
	mux.HandleFunc("PUT /api/alerts", a.protect(func(w http.ResponseWriter, r *http.Request) {
		var req AlertRequest
		if readBody(w, r, &req) {
			done(w, a.mgr.alerts.setup(req))
		}
	}))
	mux.HandleFunc("DELETE /api/alerts", a.protect(func(w http.ResponseWriter, r *http.Request) {
		done(w, a.mgr.alerts.off())
	}))
	mux.HandleFunc("POST /api/alerts/test", a.protect(func(w http.ResponseWriter, r *http.Request) {
		done(w, a.mgr.alerts.test(r.Context()))
	}))
	mux.HandleFunc("PUT /api/servers/{id}/bedrock", a.withServer(func(w http.ResponseWriter, r *http.Request, s *ServerConfig) {
		var req struct {
			On bool `json:"on"`
		}
		if !readBody(w, r, &req) {
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Minute)
		defer cancel()
		done(w, a.mgr.setBedrock(ctx, s.ID, req.On))
	}))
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
	mux.HandleFunc("PUT /api/servers/{id}/restarts", a.withServer(func(w http.ResponseWriter, r *http.Request, s *ServerConfig) {
		var req struct {
			CrashRestart bool   `json:"crashRestart"`
			RestartAt    string `json:"restartAt"`
		}
		if !readBody(w, r, &req) {
			return
		}
		if err := a.mgr.setRestarts(s.ID, req.CrashRestart, req.RestartAt); err != nil {
			replyErr(w, 400, err)
			return
		}
		reply(w, 200, map[string]bool{"ok": true})
	}))
	// The whole list at once, so the page never has to merge.
	mux.HandleFunc("PUT /api/servers/{id}/schedule", a.withServer(func(w http.ResponseWriter, r *http.Request, s *ServerConfig) {
		var req struct {
			Items []ScheduledItem `json:"items"`
		}
		if !readBody(w, r, &req) {
			return
		}
		items, err := a.mgr.setSchedule(s.ID, req.Items)
		if err != nil {
			replyErr(w, 400, err)
			return
		}
		reply(w, 200, map[string]any{"items": items})
	}))

	// ---- Players: whitelist, operators and bans
	mux.HandleFunc("GET /api/servers/{id}/players", a.withServer(func(w http.ResponseWriter, r *http.Request, s *ServerConfig) {
		v, err := a.mgr.players(s.ID)
		if err != nil {
			replyErr(w, 409, err)
			return
		}
		reply(w, 200, v)
	}))
	mux.HandleFunc("POST /api/servers/{id}/players", a.withServer(func(w http.ResponseWriter, r *http.Request, s *ServerConfig) {
		var c PlayerChange
		if !readBody(w, r, &c) {
			return
		}
		v, err := a.mgr.changePlayers(r.Context(), s.ID, c)
		if err != nil {
			replyErr(w, 409, err)
			return
		}
		reply(w, 200, v)
	}))
	mux.HandleFunc("POST /api/servers/{id}/addons/{action}", a.withServer(func(w http.ResponseWriter, r *http.Request, s *ServerConfig) {
		var req struct{ File string }
		if readBody(w, r, &req) {
			a.addonMu.Lock()
			defer a.addonMu.Unlock()
			done(w, a.mgr.changeAddon(s, req.File, r.PathValue("action")))
		}
	}))

	// ---- Files
	mux.HandleFunc("GET /api/servers/{id}/files", a.withFiles(func(w http.ResponseWriter, r *http.Request, s *ServerConfig, f *ServerFiles, p string) {
		l, err := f.list(p)
		if err != nil {
			replyErr(w, 404, err)
			return
		}
		reply(w, 200, l)
	}))
	mux.HandleFunc("GET /api/servers/{id}/files/text", a.withFiles(func(w http.ResponseWriter, r *http.Request, s *ServerConfig, f *ServerFiles, p string) {
		text, mod, err := f.readText(p)
		if err != nil {
			replyErr(w, 409, err)
			return
		}
		reply(w, 200, map[string]any{"text": text, "modified": mod, "managed": managed(p)})
	}))
	mux.HandleFunc("PUT /api/servers/{id}/files/text", a.withFiles(func(w http.ResponseWriter, r *http.Request, s *ServerConfig, f *ServerFiles, p string) {
		var req struct {
			Text     string
			Modified int64
		}
		if !readBodyUpTo(w, r, &req, 8*maxEditSize) { // JSON can need several bytes per character
			return
		}
		mod, err := f.writeText(p, req.Text, req.Modified)
		if err != nil {
			replyErr(w, 409, err)
			return
		}
		a.mgr.needsRestart(s.ID)
		reply(w, 200, map[string]int64{"modified": mod})
	}))
	mux.HandleFunc("GET /api/servers/{id}/files/download", a.withFiles(func(w http.ResponseWriter, r *http.Request, s *ServerConfig, f *ServerFiles, p string) {
		h, i, err := f.openRegular(p)
		if err != nil {
			replyErr(w, 404, err)
			return
		}
		defer h.Close()
		// Always a download, never a page: a plugin could have written HTML.
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": path.Base(p)}))
		w.Header().Set("Content-Length", strconv.FormatInt(i.Size(), 10))
		_, _ = io.CopyN(w, h, i.Size())
	}))
	mux.HandleFunc("PUT /api/servers/{id}/files/upload", a.withFiles(func(w http.ResponseWriter, r *http.Request, s *ServerConfig, f *ServerFiles, p string) {
		if managed(p) {
			done(w, errManaged)
			return
		}
		if _, err := f.root.Lstat(p); err == nil && r.URL.Query().Get("replace") != "1" {
			replyErr(w, 412, errors.New(path.Base(p)+" is already there."))
			return
		}
		err := f.save(p, http.MaxBytesReader(w, r.Body, maxUploadSize), maxUploadSize)
		if err == nil {
			a.mgr.needsRestart(s.ID)
		}
		done(w, err)
	}))
	mux.HandleFunc("POST /api/servers/{id}/files/folder", a.withFiles(func(w http.ResponseWriter, r *http.Request, s *ServerConfig, f *ServerFiles, p string) {
		done(w, f.mkdir(p))
	}))
	mux.HandleFunc("POST /api/servers/{id}/files/rename", a.withFiles(func(w http.ResponseWriter, r *http.Request, s *ServerConfig, f *ServerFiles, p string) {
		var req struct{ To string }
		if !readBody(w, r, &req) {
			return
		}
		to, err := cleanPath(req.To)
		if err == nil {
			err = f.rename(p, to)
		}
		done(w, err)
	}))
	mux.HandleFunc("DELETE /api/servers/{id}/files", a.withFiles(func(w http.ResponseWriter, r *http.Request, s *ServerConfig, f *ServerFiles, p string) {
		done(w, f.remove(p))
	}))
}

func (a *App) wifiJoin(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name, Password string
		Hidden         bool
	}
	if readBody(w, r, &req) {
		done(w, a.wifi.join(req.Name, req.Password, req.Hidden))
	}
}

// handled reports whether a port is already open, or reached by a redirect.
func handled(rules []PortRule, l Listener) bool {
	for _, r := range rules {
		for _, p := range r.protos() {
			if p == l.Proto && r.To == l.Port {
				return true
			}
		}
	}
	return false
}

func (a *App) system() SystemView {
	v := systemView(a.cfg)
	v.FirewallDown = a.mgr.firewallDown.Load()
	if a.certs != nil {
		v.TLSPort = a.cfg.tlsPort()
	}
	if h, _, _ := a.stats.machine(); len(h.CPU) > 0 {
		v.CPUPercent = int(h.CPU[len(h.CPU)-1] + .5)
	}
	return v
}
