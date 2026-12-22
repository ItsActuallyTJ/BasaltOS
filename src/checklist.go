package main

import (
	"net/http"
)

// The getting-started list on the home page. Each step is ticked from what
// the machine already knows, or from the owner saying it's handled, so
// nothing new is collected and nothing leaves the machine.

// ChecklistSettings remembers what the owner told the list.
type ChecklistSettings struct {
	Hidden      bool `json:"hidden,omitempty"`      // dismissed; brought back from the System page
	NoWhitelist bool `json:"noWhitelist,omitempty"` // decided to leave the server open
	Shared      bool `json:"shared,omitempty"`      // has told friends how to join
}

type ChecklistStep struct {
	ID   string `json:"id"`
	Done bool   `json:"done"`
}

type ChecklistView struct {
	Hidden bool            `json:"hidden"`
	Steps  []ChecklistStep `json:"steps"`
	Server string          `json:"server,omitempty"` // the first server, for links to its tabs
	Port   int             `json:"port,omitempty"`
}

func (a *App) checklist() ChecklistView {
	s := a.store.view()
	v := ChecklistView{Hidden: s.Checklist.Hidden}
	whitelist, reached := s.Checklist.NoWhitelist, s.Checklist.Shared
	for _, sc := range s.Servers {
		if v.Server == "" {
			v.Server, v.Port = sc.ID, sc.Port
		}
		if sc.Public || sc.Relay {
			reached = true
		}
		if !whitelist {
			if f, err := openFiles(a.cfg, sc.ID); err == nil {
				on, _ := f.property("white-list")
				f.Close()
				whitelist = on == "true"
			}
		}
	}
	v.Steps = []ChecklistStep{
		{ID: "server", Done: len(s.Servers) > 0},
		{ID: "backups", Done: s.BackupDrive != nil || s.Cloud.On},
		{ID: "whitelist", Done: whitelist},
		{ID: "share", Done: reached},
	}
	return v
}

func (a *App) checklistRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/checklist", a.protect(func(w http.ResponseWriter, r *http.Request) {
		reply(w, 200, a.checklist())
	}))
	// Each field that's sent changes; the others stay as they are.
	mux.HandleFunc("PUT /api/checklist", a.protect(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Hidden      *bool `json:"hidden"`
			NoWhitelist *bool `json:"noWhitelist"`
			Shared      *bool `json:"shared"`
		}
		if !readBody(w, r, &req) {
			return
		}
		err := a.store.update(func(s *Settings) {
			c := &s.Checklist
			for _, f := range []struct {
				from *bool
				to   *bool
			}{{req.Hidden, &c.Hidden}, {req.NoWhitelist, &c.NoWhitelist}, {req.Shared, &c.Shared}} {
				if f.from != nil {
					*f.to = *f.from
				}
			}
		})
		if err != nil {
			replyErr(w, 500, err)
			return
		}
		reply(w, 200, a.checklist())
	}))
}
