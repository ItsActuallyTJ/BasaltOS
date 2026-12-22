package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestChecklist(t *testing.T) {
	a := testApp(t)
	done := func() map[string]bool {
		m := map[string]bool{}
		for _, s := range a.checklist().Steps {
			m[s.ID] = s.Done
		}
		return m
	}
	if d := done(); d["server"] || d["backups"] || d["whitelist"] || d["share"] {
		t.Fatalf("a new machine has steps done: %v", d)
	}

	a = backupRig(t) // one server, white-list not set
	if d := done(); !d["server"] || d["whitelist"] || d["share"] || d["backups"] {
		t.Fatalf("with a server: %v", d)
	}
	os.WriteFile(filepath.Join(a.cfg.serverDir("s"), "server.properties"), []byte("white-list=true\n"), 0o644)
	a.store.update(func(s *Settings) { s.Servers[0].Relay = true; s.Cloud.On = true })
	if d := done(); !d["whitelist"] || !d["share"] || !d["backups"] {
		t.Fatalf("after setting things up: %v", d)
	}
	if v := a.checklist(); v.Server != "s" || v.Port != 25565 {
		t.Errorf("first server: %q %d", v.Server, v.Port)
	}
}

// The owner can say a step is handled, and hide the list, through the page.
func TestChecklistAnswers(t *testing.T) {
	a, h, ck, _ := signedInApp(t)
	w := call(h, "PUT", "/api/checklist", `{"noWhitelist":true,"shared":true}`, ck)
	if w.Code != 200 {
		t.Fatalf("PUT: %d %s", w.Code, w.Body)
	}
	var v ChecklistView
	json.Unmarshal(w.Body.Bytes(), &v)
	if v.Hidden || !v.Steps[2].Done || !v.Steps[3].Done {
		t.Fatalf("after answers: %+v", v)
	}
	call(h, "PUT", "/api/checklist", `{"hidden":true}`, ck)
	if s := a.store.view().Checklist; !s.Hidden || !s.NoWhitelist || !s.Shared {
		t.Errorf("hiding changed the answers: %+v", s)
	}
}
