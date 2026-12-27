package main

// Updates for plugins and mods. Modrinth knows its own files by their
// SHA-512, so BasaltOS asks it about every jar in the folder, whoever put
// it there: a jar Modrinth knows is that exact file, and its project's
// newer versions are offered. Anything else is left alone. Checks are
// batched and kept for a while, and nothing is updated until a person
// presses the button.

import (
	"bytes"
	"context"
	"crypto/sha512"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	updatesKeptFor  = 3 * time.Hour   // how long a check's answer is used
	updatesRecheck  = time.Minute     // "Check again" sooner than this reuses the last answer
	updatesPerBatch = 100             // hashes in one request to Modrinth
	maxUpdateJars   = 500             // jars looked at in one folder
	maxHashSize     = maxUploadSize   // bigger files aren't add-ons BasaltOS installs
	modrinthAnswer  = int64(16 << 20) // the most read of one answer
)

// AddonUpdate is what the page shows next to one add-on.
type AddonUpdate struct {
	File    string `json:"file"`
	From    string `json:"from"` // "modrinth" or "other"
	Project string `json:"project,omitempty"`
	Version string `json:"version,omitempty"` // what is there, as Modrinth names it
	Latest  string `json:"latest,omitempty"`  // a newer version, if there is one
}

type UpdateCheck struct {
	Checked int64         `json:"checked"` // milliseconds
	Addons  []AddonUpdate `json:"addons"`
}

// knownJar is one jar as last seen: its hash, and what Modrinth said.
type knownJar struct {
	file    string // without ".disabled"
	off     bool
	sha512  string
	current *modrinthVersion // nil if Modrinth doesn't know the file
	latest  *modrinthVersion // nil if nothing newer
}

type updateCheck struct {
	key     string // kind, version and hashes it was made for
	checked time.Time
	jars    []knownJar
}

type failedCheck struct {
	at  time.Time
	err error
}

type hashedJar struct {
	size, modified int64
	sha512         string
}

// addonUpdates keeps checks and file hashes, so opening the tab again
// neither reads every jar nor asks Modrinth again.
type addonUpdates struct {
	// servers has a lock per server, held through a whole check, so two
	// visits to one server ask Modrinth once while other servers' checks
	// go ahead (#148). mu guards only the maps below, briefly.
	servers keyedLocks
	mu      sync.Mutex
	checks  map[string]*updateCheck
	hashes  map[string]map[string]hashedJar // server, then file name
	failed  map[string]failedCheck          // so an outage isn't asked about on every visit
	now     func() time.Time
}

func (u *addonUpdates) clock() time.Time {
	if u.now != nil {
		return u.now()
	}
	return time.Now()
}

// hashJars reads the SHA-512 of every jar in the add-on folder, through
// the server's root, again only for files whose size or time changed.
func (u *addonUpdates) hashJars(cfg Config, s *ServerConfig, k addonKind) ([]knownJar, error) {
	f, err := openFiles(cfg, s.ID)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	entries, err := f.list(k.Folder)
	if err != nil {
		return nil, nil // the folder appears on first start
	}
	u.mu.Lock()
	old, seen := u.hashes[s.ID], map[string]hashedJar{}
	u.mu.Unlock()
	var out []knownJar
	for _, e := range entries {
		file := strings.TrimSuffix(e.Name, offSuffix)
		if e.Dir || !strings.HasSuffix(file, ".jar") || e.Size > maxHashSize || len(out) >= maxUpdateJars {
			continue
		}
		h, ok := old[e.Name]
		if !ok || h.size != e.Size || h.modified != e.Modified {
			sum, err := hashFile(f, path.Join(k.Folder, e.Name))
			if err != nil {
				continue // a pipe, a link or a file that just went
			}
			h = hashedJar{e.Size, e.Modified, sum}
		}
		seen[e.Name] = h
		out = append(out, knownJar{file: file, off: file != e.Name, sha512: h.sha512})
	}
	u.mu.Lock()
	if u.hashes == nil {
		u.hashes = map[string]map[string]hashedJar{}
	}
	u.hashes[s.ID] = seen
	u.mu.Unlock()
	sort.Slice(out, func(i, j int) bool {
		if out[i].file != out[j].file {
			return out[i].file < out[j].file
		}
		return !out[i].off
	})
	return out, nil
}

func hashFile(f *ServerFiles, p string) (string, error) {
	h, _, err := f.openRegular(p)
	if err != nil {
		return "", err
	}
	defer h.Close()
	sum := sha512.New()
	if _, err := io.Copy(sum, io.LimitReader(h, maxHashSize)); err != nil {
		return "", err
	}
	return hex.EncodeToString(sum.Sum(nil)), nil
}

func checkKey(s *ServerConfig, jars []knownJar) string {
	var b strings.Builder
	b.WriteString(s.Kind + " " + s.Version)
	for _, j := range jars {
		b.WriteString(" " + j.file + "=" + j.sha512)
	}
	return b.String()
}

// check returns what has updates. A recent answer for the same files is
// used again; again asks Modrinth anyway, but not more than once a minute.
func (m *Manager) checkUpdates(ctx context.Context, s *ServerConfig, again bool) (*updateCheck, error) {
	k, ok := addonKinds[s.Kind]
	if !ok {
		return nil, errNoAddons
	}
	u := &m.updates
	sl := u.servers.of(s.ID)
	sl.Lock()
	defer sl.Unlock()
	jars, err := u.hashJars(m.cfg, s, k)
	if err != nil {
		return nil, err
	}
	key, now := checkKey(s, jars), u.clock()
	u.mu.Lock()
	if c := u.checks[s.ID]; c != nil && c.key == key {
		age := now.Sub(c.checked)
		if age < updatesRecheck || !again && age < updatesKeptFor {
			// Turning one off or on doesn't change what it is, but an
			// update must keep it the way it is now.
			for i := range c.jars {
				c.jars[i].off = jars[i].off
			}
			out := c.copy()
			u.mu.Unlock()
			return out, nil
		}
	}
	if f, ok := u.failed[s.ID]; ok && now.Sub(f.at) < updatesRecheck {
		u.mu.Unlock()
		return nil, f.err
	}
	u.mu.Unlock()
	// Modrinth can be slow, so only this server waits for it.
	err = askModrinth(ctx, s, k, jars)
	u.mu.Lock()
	defer u.mu.Unlock()
	if err != nil {
		if u.failed == nil {
			u.failed = map[string]failedCheck{}
		}
		u.failed[s.ID] = failedCheck{now, err}
		return nil, err
	}
	delete(u.failed, s.ID)
	c := &updateCheck{key: key, checked: now, jars: jars}
	if u.checks == nil {
		u.checks = map[string]*updateCheck{}
	}
	u.checks[s.ID] = c
	return c.copy(), nil
}

// askModrinth fills in what each jar is and whether something newer is
// out, in a few batched requests.
func askModrinth(ctx context.Context, s *ServerConfig, k addonKind, jars []knownJar) error {
	var hashes []string
	for _, j := range jars {
		if !slices.Contains(hashes, j.sha512) {
			hashes = append(hashes, j.sha512)
		}
	}
	known := map[string]*modrinthVersion{}
	for part := range slices.Chunk(hashes, updatesPerBatch) {
		var r map[string]*modrinthVersion
		if err := postJSON(ctx, modrinthAPI+"/version_files", map[string]any{"hashes": part, "algorithm": "sha512"}, &r); err != nil {
			return err
		}
		for h, v := range r {
			// Only an answer about the very file asked for counts.
			if v != nil && slices.Contains(part, h) && modrinthID.MatchString(v.Project) && modrinthID.MatchString(v.ID) && hasFile(v, h) {
				known[h] = v
			}
		}
	}
	// Someone on a release isn't offered a test build. Each kind of
	// version is asked about on its own.
	byType := map[string][]string{}
	for h, v := range known {
		byType[v.Type] = append(byType[v.Type], h)
	}
	newer := map[string]*modrinthVersion{}
	for _, t := range []string{"release", "beta", "alpha"} {
		types := map[string][]string{"release": {"release"}, "beta": {"release", "beta"}, "alpha": {"release", "beta", "alpha"}}[t]
		sort.Strings(byType[t])
		for part := range slices.Chunk(byType[t], updatesPerBatch) {
			var r map[string]*modrinthVersion
			body := map[string]any{"hashes": part, "algorithm": "sha512", "loaders": k.Loaders, "game_versions": []string{s.Version}, "version_types": types}
			if err := postJSON(ctx, modrinthAPI+"/version_files/update", body, &r); err != nil {
				return err
			}
			for h, v := range r {
				if cur := known[h]; cur != nil && slices.Contains(part, h) && isNewer(v, cur, s, k, types) {
					newer[h] = v
				}
			}
		}
	}
	for i := range jars {
		jars[i].current, jars[i].latest = known[jars[i].sha512], newer[jars[i].sha512]
	}
	return nil
}

// isNewer checks an offered version is really a later one of the same
// project, for this server, that BasaltOS can download safely.
func isNewer(v, cur *modrinthVersion, s *ServerConfig, k addonKind, types []string) bool {
	if v == nil || v.ID == cur.ID || v.Project != cur.Project || !modrinthID.MatchString(v.ID) || !v.Published.After(cur.Published) {
		return false
	}
	if !slices.Contains(types, v.Type) || !slices.Contains(v.GameVersions, s.Version) || !slices.ContainsFunc(v.Loaders, func(l string) bool { return slices.Contains(k.Loaders, l) }) {
		return false
	}
	_, _, _, ok := addonFile(v)
	return ok
}

func hasFile(v *modrinthVersion, sha string) bool {
	for _, f := range v.Files {
		if strings.EqualFold(f.Hashes["sha512"], sha) {
			return true
		}
	}
	return false
}

func postJSON(ctx context.Context, u string, body, out any) error {
	b, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, "POST", u, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Content-Type", "application/json")
	res, err := httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("could not reach %s: %w", req.URL.Host, err)
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return fmt.Errorf("%s answered %s", req.URL.Host, res.Status)
	}
	return json.NewDecoder(io.LimitReader(res.Body, modrinthAnswer)).Decode(out)
}

// copy is for use outside the lock, while a later visit may change the kept one.
func (c *updateCheck) copy() *updateCheck {
	out := *c
	out.jars = slices.Clone(c.jars)
	return &out
}

// view is the check as the page sees it.
func (c *updateCheck) view() UpdateCheck {
	out := UpdateCheck{Checked: c.checked.UnixMilli(), Addons: []AddonUpdate{}}
	for _, j := range c.jars {
		a := AddonUpdate{File: j.file, From: "other"}
		if j.current != nil {
			a.From, a.Project, a.Version = "modrinth", j.current.Project, clipText(j.current.Number, 40)
		}
		if j.latest != nil {
			a.Latest = clipText(j.latest.Number, 40)
		}
		out.Addons = append(out.Addons, a)
	}
	return out
}

// forget drops what is known about a server's add-ons, after they change.
func (u *addonUpdates) forget(id string) {
	u.mu.Lock()
	delete(u.checks, id)
	u.mu.Unlock()
}

// drop forgets everything about a deleted server.
func (u *addonUpdates) drop(id string) {
	u.mu.Lock()
	delete(u.checks, id)
	delete(u.hashes, id)
	delete(u.failed, id)
	u.mu.Unlock()
}

type UpdateResult struct {
	Updated []string `json:"updated"` // the add-ons' new files
	Added   []string `json:"added"`   // what the new versions need that wasn't there
	Restart bool     `json:"restart"` // the server runs, and uses them after a restart
}

// updateAddons updates the named add-ons to the versions the last check
// found. Every download is checked first, then the server is backed up,
// then the new jars go in, each before its old one goes.
func (a *App) updateAddons(ctx context.Context, id string, files []string) (*UpdateResult, error) {
	m := a.mgr
	s, l := a.store.server(id), m.get(id)
	if s == nil || l == nil {
		return nil, errors.New("That server no longer exists.")
	}
	k, ok := addonKinds[s.Kind]
	if !ok {
		return nil, errNoAddons
	}
	if len(files) == 0 || len(files) > maxUpdateJars {
		return nil, fmt.Errorf("Choose the %ss to update.", k.Word)
	}
	if !s.Installed {
		return nil, errors.New("This server didn't finish installing.")
	}
	if err := updatableNow(l); err != nil {
		return nil, err
	}
	c, err := m.checkUpdates(ctx, s, false)
	if err != nil {
		return nil, fmt.Errorf("Couldn't ask Modrinth for updates, so nothing was changed: %s.", strings.TrimSuffix(err.Error(), "."))
	}
	byFile := map[string]knownJar{}
	have := m.installedProjects(s)
	for _, j := range c.jars {
		byFile[j.file] = j
		if j.current != nil {
			have[j.current.Project] = true
		}
	}
	var want []*modrinthVersion
	replaces := map[string]knownJar{} // project to the jar it replaces
	for _, file := range files {
		j, ok := byFile[file]
		if !ok || j.latest == nil {
			return nil, fmt.Errorf("%s has no update waiting. Check again for updates.", file)
		}
		if _, dup := replaces[j.latest.Project]; dup {
			return nil, fmt.Errorf("Two of these are the same %s. Delete one of them first.", k.Word)
		}
		replaces[j.latest.Project] = j
		want = append(want, j.latest)
	}

	all, err := m.fetchAddons(ctx, s, k, want, have)
	defer closeJars(all)
	if errors.Is(err, errUnexpected) {
		err = errors.New("Modrinth sent something unexpected, so nothing was updated.")
	}
	if err != nil {
		return nil, err
	}

	if !a.backups.work.TryLock() {
		return nil, errors.New("A backup or restore is running. Try again when it's done.")
	}
	defer a.backups.work.Unlock()
	// Nothing may start the server while its jars are swapped. A running
	// one keeps the jars it opened, and uses the new ones after a restart.
	held := m.hold(id)
	if held {
		defer m.release(id, nil)
	} else if err := updatableNow(l); err != nil {
		return nil, err
	}
	if _, err := a.backups.backupLocked(id, "before-addon-update"); err != nil {
		return nil, fmt.Errorf("The server couldn't be backed up first, so nothing was changed: %s.", strings.TrimSuffix(err.Error(), "."))
	}
	defer m.updates.forget(id)

	res := &UpdateResult{Updated: []string{}, Added: []string{}}
	for i := len(all) - 1; i >= 0; i-- { // what they need first
		r := all[i]
		j, isUpdate := replaces[r.version.Project]
		var err error
		if isUpdate {
			err = m.putAddon(a.store.server(id), r.file, r.jar, r.version.Project, j.file, j.off)
		} else {
			err = m.addAddon(a.store.server(id), r.file, r.jar, r.version.Project)
		}
		if err != nil {
			return res, partialUpdate(l, k.Word, res, r.file, err)
		}
		if isUpdate {
			res.Updated = append(res.Updated, r.file)
		} else {
			res.Added = append(res.Added, r.file)
		}
	}
	l.mu.Lock()
	res.Restart = l.status.alive()
	l.mu.Unlock()
	l.addLine(fmt.Sprintf("[BasaltOS] Updated %d %s(s) from Modrinth", len(res.Updated), k.Word))
	return res, nil
}

// partialUpdate says what changed before one jar failed, since those before
// it are already in place (#145): the person needs to know what to check,
// that a running server wants a restart, and where the backup is.
func partialUpdate(l *Live, word string, res *UpdateResult, file string, err error) error {
	msg := fmt.Sprintf("%s couldn't be put in place: %s.", file, strings.TrimSuffix(err.Error(), "."))
	if done := append(append([]string{}, res.Updated...), res.Added...); len(done) > 0 {
		msg += " These were already put in: " + strings.Join(done, ", ") + "."
		if l.state().alive() {
			msg += " Restart the server to use them."
		}
	}
	msg += " The backup made just before is on the Backups page, to go back to."
	l.addLine("[BasaltOS] " + msg)
	return errors.New(msg)
}

// updatableNow refuses while the game is reading its jars or BasaltOS is
// changing its folder.
func updatableNow(l *Live) error {
	st := l.state()
	switch st {
	case Starting, Stopping:
		return errors.New("Wait until the server has finished starting or stopping, then update.")
	case Installing:
		return errors.New("Wait until the server has finished what it's doing, then update.")
	}
	return nil
}

func (a *App) addonUpdateRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/servers/{id}/addons/updates", a.withServer(func(w http.ResponseWriter, r *http.Request, s *ServerConfig) {
		ctx, cancel := context.WithTimeout(r.Context(), time.Minute)
		defer cancel()
		c, err := a.mgr.checkUpdates(ctx, s, r.URL.Query().Get("again") == "1")
		if errors.Is(err, errNoAddons) {
			replyErr(w, 409, err)
			return
		}
		if err != nil {
			replyErr(w, 502, fmt.Errorf("Couldn't ask Modrinth for updates: %s. Try again later.", strings.TrimSuffix(err.Error(), ".")))
			return
		}
		reply(w, 200, c.view())
	}))
	mux.HandleFunc("POST /api/servers/{id}/addons/update", a.withServer(func(w http.ResponseWriter, r *http.Request, s *ServerConfig) {
		var req struct {
			Files []string `json:"files"`
		}
		if !readBody(w, r, &req) {
			return
		}
		lock := a.addonLocks.of(s.ID)
		lock.Lock()
		defer lock.Unlock()
		res, err := a.updateAddons(r.Context(), s.ID, req.Files)
		if err != nil {
			replyErr(w, 409, err)
			return
		}
		reply(w, 200, res)
	}))
}
