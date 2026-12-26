package main

import (
	"errors"
	"net/http"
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
