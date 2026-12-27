package main

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// The box's side of updates: find a newer published release, download and
// check it, then hand over to the updater. Nothing is installed without the
// person pressing the button, and only releases signed with the project's key.

const releasesURL = "https://api.github.com/repos/ItsActuallyTJ/BasaltOS/releases?per_page=30"

type UpdateView struct {
	Current     string        `json:"current"`
	Available   string        `json:"available,omitempty"`
	Test        bool          `json:"test,omitempty"` // the one available is a test version
	Page        string        `json:"page,omitempty"` // what's new in it
	SizeMB      int64         `json:"sizeMB,omitempty"`
	State       string        `json:"state"` // idle, checking, downloading, ready, restarting
	Progress    int           `json:"progress"`
	Problem     string        `json:"problem,omitempty"`
	Checked     int64         `json:"checked,omitempty"` // when, in Unix seconds
	Result      *updateResult `json:"result,omitempty"`  // how the last update went
	TestUpdates bool          `json:"testUpdates"`
	CanInstall  bool          `json:"canInstall"`
}

type Updates struct {
	cfg      Config
	store    *Store
	dir      string
	pub      ed25519.PublicKey
	keyErr   error
	releases string
	client   *http.Client
	restart  func() error
	esp      func(fn func(dir string) error) error // mounts the boot partition for fn
	alerts   *Alerts                               // nil until the daemon sets it

	mu    sync.Mutex
	v     UpdateView
	found *foundUpdate
}

type foundUpdate struct {
	m         *UpdateManifest
	body, sig []byte
	urls      map[string]string // file name to download address
}

func newUpdates(cfg Config, st *Store, restart func() error) *Updates {
	u := &Updates{cfg: cfg, store: st, dir: filepath.Join(cfg.DataDir, updateDirName), releases: releasesURL, restart: restart}
	u.pub, u.keyErr = parsePublicKey(updatePublicKey)
	u.client = &http.Client{CheckRedirect: func(r *http.Request, via []*http.Request) error {
		if r.URL.Scheme != "https" || len(via) > 5 {
			return errors.New("refusing a download that is not HTTPS")
		}
		return nil
	}}
	u.esp = func(fn func(string) error) error {
		b, err := os.ReadFile(loaderDevicePart)
		if err != nil || efiString(b) == "" {
			return errors.New("this PC didn't start through BasaltOS's boot menu, so it can't be updated over the network. Update it from a USB stick instead")
		}
		// The control service may only write under its own run folder.
		return withMount(cfg.RunDir, "/dev/disk/by-partuuid/"+strings.ToLower(efiString(b)), "vfat", fn)
	}
	u.v = UpdateView{Current: version, State: "idle"}
	return u
}

func (u *Updates) view() UpdateView {
	u.mu.Lock()
	defer u.mu.Unlock()
	v := u.v
	v.TestUpdates = readSetting(u.store, func(s *Settings) bool { return s.TestUpdates })
	v.CanInstall = !u.cfg.Dev
	return v
}

func (u *Updates) set(fn func(v *UpdateView)) {
	u.mu.Lock()
	fn(&u.v)
	u.mu.Unlock()
}

// ---- After a restart ----------------------------------------------------------

// resume picks up where the last run left off: the outcome of an update that
// just ran, or a download that already finished.
func (u *Updates) resume() {
	path := func(n string) string { return filepath.Join(u.dir, n) }
	// The outcome is kept outside the update folder, so it is still shown if
	// the control service restarts, for a few days.
	last := filepath.Join(filepath.Dir(u.dir), "last-update.json")
	defer func() {
		var r updateResult
		if b, err := os.ReadFile(last); err == nil && json.Unmarshal(b, &r) == nil && time.Since(r.At) < 3*24*time.Hour {
			u.v.Result = &r
		}
	}()
	if b, err := os.ReadFile(path("result.json")); err == nil {
		var r updateResult
		if json.Unmarshal(b, &r) == nil {
			if r.OK && r.Version != version {
				r = updateResult{Message: "The update was written, but BasaltOS " + version + " started instead of " + r.Version + ".", At: r.At}
			}
			u.remember(r)
		}
		u.clear()
		return
	}
	if _, err := os.Stat(path("apply.json")); err == nil {
		// The PC restarted without the updater running, for example because
		// its own boot menu skipped BasaltOS's. Don't leave the entry behind.
		_ = u.esp(removeUpdateEntry)
		u.remember(updateResult{Message: "The PC restarted without running the update, so nothing changed. Try again, or update from a USB stick.", At: time.Now()})
		u.clear()
		return
	}
	body, err1 := os.ReadFile(path("manifest.json"))
	sig, err2 := os.ReadFile(path("manifest.sig"))
	if err1 != nil || err2 != nil || u.keyErr != nil {
		return
	}
	m, err := verifyManifest(u.pub, body, sig)
	if err != nil || !newerVersion(m.Version, version) || !u.staged(m) {
		u.clear()
		return
	}
	u.found = &foundUpdate{m: m, body: body, sig: sig}
	u.v.Available, u.v.State, u.v.SizeMB = m.Version, "ready", (m.Image.Size+m.Updater.Size)/1e6
	u.v.Test = strings.Contains(m.Version, "-")
}

func (u *Updates) remember(r updateResult) {
	if r.At.IsZero() {
		r.At = time.Now()
	}
	b, _ := json.Marshal(r)
	if err := writeSynced(filepath.Join(filepath.Dir(u.dir), "last-update.json"), b); err != nil {
		log.Printf("update: %v", err)
	}
	log.Printf("update to %s: ok %v %s", r.Version, r.OK, r.Message)
}

// staged reports whether both files of the update are downloaded whole.
func (u *Updates) staged(m *UpdateManifest) bool {
	for _, f := range []UpdateFile{m.Image, m.Updater} {
		if fi, err := os.Stat(filepath.Join(u.dir, f.Name)); err != nil || fi.Size() != f.Size {
			return false
		}
	}
	return true
}

// clear removes everything staged, including unfinished downloads.
func (u *Updates) clear() {
	entries, _ := os.ReadDir(u.dir)
	for _, e := range entries {
		os.Remove(filepath.Join(u.dir, e.Name()))
	}
}

// ---- Checking -------------------------------------------------------------------

// run checks once a day, a while after starting. It only looks: downloading
// and installing wait for the person.
func (u *Updates) run(ctx context.Context) {
	wait := 2 * time.Minute
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		wait = 24 * time.Hour
		if err := u.check(ctx, false); err != nil {
			log.Printf("checking for updates: %v", err)
		}
	}
}

type ghRelease struct {
	Tag        string `json:"tag_name"`
	Draft      bool   `json:"draft"`
	Prerelease bool   `json:"prerelease"`
	Page       string `json:"html_url"`
	Assets     []struct {
		Name string `json:"name"`
		URL  string `json:"browser_download_url"`
	} `json:"assets"`
}

// check looks for the newest release this box should be offered. manual
// says the person asked, so a failure is shown to them.
func (u *Updates) check(ctx context.Context, manual bool) error {
	u.mu.Lock()
	if state := u.v.State; state != "idle" {
		u.mu.Unlock()
		if manual && state == "ready" {
			return nil // already downloaded
		}
		return errors.New("Wait for the update in progress to finish.")
	}
	u.v.State, u.v.Problem = "checking", ""
	u.mu.Unlock()
	err := u.lookUp(ctx)
	u.set(func(v *UpdateView) {
		v.State = "idle"
		v.Checked = time.Now().Unix()
		if err != nil && manual {
			v.Problem = cap1(err.Error()) + "."
		}
	})
	return err
}

func (u *Updates) lookUp(ctx context.Context) error {
	if u.keyErr != nil {
		return u.keyErr
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	b, err := u.get(ctx, u.releases, 4<<20)
	if err != nil {
		return fmt.Errorf("couldn't reach GitHub to check for updates (%w)", err)
	}
	var list []ghRelease
	if err := json.Unmarshal(b, &list); err != nil {
		return errors.New("GitHub's list of releases couldn't be read")
	}
	test := readSetting(u.store, func(s *Settings) bool { return s.TestUpdates })
	var best *ghRelease
	for i, r := range list {
		if r.Draft || (r.Prerelease && !test) || !newerVersion(r.Tag, version) {
			continue
		}
		if best == nil || newerVersion(r.Tag, best.Tag) {
			best = &list[i]
		}
	}
	var f *foundUpdate
	if best != nil {
		if f, err = u.fetchManifest(ctx, best); err != nil {
			return err
		}
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	u.found = f
	u.v.Available, u.v.Page, u.v.SizeMB, u.v.Test = "", "", 0, false
	if f != nil {
		u.v.Available, u.v.Page, u.v.Test = f.m.Version, best.Page, best.Prerelease
		u.v.SizeMB = (f.m.Image.Size + f.m.Updater.Size) / 1e6
		u.alerts.send("update", "update "+f.m.Version, fmt.Sprintf("BasaltOS %s is ready to install. Open the System page and press the update button when it suits you; servers stop while it installs.", f.m.Version))
	}
	return nil
}

func (u *Updates) fetchManifest(ctx context.Context, r *ghRelease) (*foundUpdate, error) {
	f := &foundUpdate{urls: map[string]string{}}
	for _, a := range r.Assets {
		f.urls[a.Name] = a.URL
	}
	mName, sName := manifestFor(runtime.GOARCH)
	if f.urls[mName] == "" || f.urls[sName] == "" {
		return nil, fmt.Errorf("release %s can't be installed over the network. Update from a USB stick", r.Tag)
	}
	var err error
	if f.body, err = u.get(ctx, f.urls[mName], 64<<10); err != nil {
		return nil, err
	}
	if f.sig, err = u.get(ctx, f.urls[sName], 4<<10); err != nil {
		return nil, err
	}
	if f.m, err = verifyManifest(u.pub, f.body, f.sig); err != nil {
		return nil, err
	}
	if f.m.Version != strings.TrimPrefix(r.Tag, "v") || f.urls[f.m.Image.Name] == "" || f.urls[f.m.Updater.Name] == "" {
		return nil, fmt.Errorf("release %s doesn't match its description", r.Tag)
	}
	return f, nil
}

func (u *Updates) get(ctx context.Context, addr string, limit int64) ([]byte, error) {
	if !strings.HasPrefix(addr, "https://") {
		return nil, errors.New("refusing a download that is not HTTPS")
	}
	req, err := http.NewRequestWithContext(ctx, "GET", addr, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept", "application/vnd.github+json, application/octet-stream")
	res, err := u.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return nil, fmt.Errorf("%s answered %s", req.URL.Host, res.Status)
	}
	b, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err == nil && int64(len(b)) > limit {
		err = errors.New("the answer was too long")
	}
	return b, err
}

// ---- Downloading ----------------------------------------------------------------

// download fetches the update in the background. An interrupted download
// carries on where it stopped next time.
// download looks for the newest release again first, since the last check
// can be a day old and a box should never install a version only to be
// offered the next one straight after. If GitHub can't be reached, it takes
// what the last check found, which is still signed and newer than this.
func (u *Updates) download() error {
	u.mu.Lock()
	if u.found == nil || u.found.urls == nil || u.v.State != "idle" {
		u.mu.Unlock()
		return errors.New("There's no update to download. Check for updates first.")
	}
	u.v.State, u.v.Progress, u.v.Problem = "checking", 0, ""
	u.mu.Unlock()
	go func() {
		if err := u.lookUp(context.Background()); err != nil {
			log.Printf("checking for updates before downloading: %v", err)
		}
		u.mu.Lock()
		f := u.found
		if f == nil {
			u.v.State, u.v.Problem = "idle", "That version is no longer offered, and there's nothing newer to install."
			u.mu.Unlock()
			return
		}
		u.v.State = "downloading"
		u.mu.Unlock()
		err := u.fetchAll(f)
		u.set(func(v *UpdateView) {
			if err != nil {
				v.State, v.Problem = "idle", cap1(err.Error())+"."
			} else {
				v.State, v.Progress = "ready", 100
			}
		})
	}()
	return nil
}

func (u *Updates) fetchAll(f *foundUpdate) error {
	if err := os.MkdirAll(u.dir, 0o700); err != nil {
		return err
	}
	// Leftovers of another version only take up room.
	entries, _ := os.ReadDir(u.dir)
	for _, e := range entries {
		if n := strings.TrimSuffix(e.Name(), ".part"); n != f.m.Image.Name && n != f.m.Updater.Name {
			os.Remove(filepath.Join(u.dir, e.Name()))
		}
	}
	total := f.m.Image.Size + f.m.Updater.Size
	var st syscall.Statfs_t
	if syscall.Statfs(u.dir, &st) == nil && int64(st.Bavail)*st.Bsize < total+1<<30 {
		return fmt.Errorf("the update needs %d MB of free space, with some to spare. Free some up by deleting a server you don't need", (total+1<<30)>>20)
	}
	var before int64
	for _, file := range []UpdateFile{f.m.Image, f.m.Updater} {
		err := u.fetchFile(f.urls[file.Name], file, func(done int64) {
			u.set(func(v *UpdateView) { v.Progress = int((before + done) * 100 / max(total, 1)) })
		})
		if err != nil {
			return err
		}
		before += file.Size
	}
	// The manifest goes last: its presence means the rest is complete.
	if err := writeSynced(filepath.Join(u.dir, "manifest.sig"), f.sig); err != nil {
		return err
	}
	return writeSynced(filepath.Join(u.dir, "manifest.json"), f.body)
}

func (u *Updates) fetchFile(addr string, want UpdateFile, progress func(done int64)) error {
	path := filepath.Join(u.dir, want.Name)
	if fi, err := os.Stat(path); err == nil && fi.Size() == want.Size {
		if sum, err := fileSHA256(path); err == nil && sum == want.SHA256 {
			progress(want.Size)
			return nil
		}
		os.Remove(path)
	}
	f, err := os.OpenFile(path+".part", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	have, err := io.Copy(h, f)
	if err != nil || have > want.Size {
		have, h = 0, sha256.New()
		if err := f.Truncate(0); err != nil {
			return err
		}
		f.Seek(0, io.SeekStart)
	}
	if have < want.Size {
		if err := u.fetchRest(addr, f, h, have, progress); err != nil {
			return err
		}
	}
	if fi, _ := f.Stat(); fi == nil || fi.Size() != want.Size || hex.EncodeToString(h.Sum(nil)) != want.SHA256 {
		os.Remove(path + ".part")
		return errors.New("the download didn't match the update's checksum, so it was thrown away. Try again")
	}
	if err := f.Sync(); err != nil {
		return err
	}
	return os.Rename(path+".part", path)
}

// fetchRest downloads from have onwards into f, starting over if the
// server won't resume.
func (u *Updates) fetchRest(addr string, f *os.File, h hash.Hash, have int64, progress func(int64)) error {
	if !strings.HasPrefix(addr, "https://") {
		return errors.New("refusing a download that is not HTTPS")
	}
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	idle := time.AfterFunc(stallTimeout, func() { cancel(errStalled) })
	defer idle.Stop()
	req, err := http.NewRequestWithContext(ctx, "GET", addr, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", userAgent)
	if have > 0 {
		req.Header.Set("Range", "bytes="+strconv.FormatInt(have, 10)+"-")
	}
	res, err := u.client.Do(req)
	if err != nil {
		return fmt.Errorf("the download failed (%w)", err)
	}
	defer res.Body.Close()
	switch {
	case res.StatusCode == 206 && strings.HasPrefix(res.Header.Get("Content-Range"), "bytes "+strconv.FormatInt(have, 10)+"-"):
	case res.StatusCode == 200:
		have = 0
		h.Reset()
		if err := f.Truncate(0); err != nil {
			return err
		}
		f.Seek(0, io.SeekStart)
	default:
		return fmt.Errorf("the download failed: %s answered %s", req.URL.Host, res.Status)
	}
	c := &counter{done: have, fn: func(done, _ int64) { idle.Reset(stallTimeout); progress(done) }}
	if _, err := io.Copy(io.MultiWriter(f, h, c), res.Body); err != nil {
		if errors.Is(context.Cause(ctx), errStalled) {
			host := addr
			if p, perr := url.Parse(addr); perr == nil {
				host = p.Host
			}
			return fmt.Errorf("the download stopped: nothing arrived from %s for a minute. It carries on where it stopped when you try again", host)
		}
		return fmt.Errorf("the download was interrupted. It carries on where it stopped when you try again (%w)", err)
	}
	return nil
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// ---- Installing -----------------------------------------------------------------

// install hands over to the updater: it leaves instructions on the worlds
// partition, adds the boot entry and restarts. Servers stop first, and
// start again by themselves afterwards.
func (u *Updates) install() error {
	if u.cfg.Dev {
		return errors.New("Updating works on a BasaltOS machine, not in dev mode.")
	}
	u.mu.Lock()
	f := u.found
	if u.v.State != "ready" || f == nil {
		u.mu.Unlock()
		return errors.New("Download the update first.")
	}
	u.v.State = "restarting"
	u.mu.Unlock()
	err := u.handOver(f.m)
	if err != nil {
		os.Remove(filepath.Join(u.dir, "apply.json"))
		u.set(func(v *UpdateView) { v.State, v.Problem = "ready", cap1(err.Error())+"." })
		return err
	}
	return u.restart()
}

func (u *Updates) handOver(m *UpdateManifest) error {
	if !u.staged(m) {
		return errors.New("the downloaded update is incomplete. Download it again")
	}
	p := Payload{Version: m.Version, Size: m.Raw.Size, SHA256: m.Raw.SHA256, Image: m.Image.Name}
	b, _ := json.Marshal(p)
	if err := writeSynced(filepath.Join(u.dir, "apply.json"), b); err != nil {
		return err
	}
	return u.esp(func(dir string) error {
		var st syscall.Statfs_t
		if err := syscall.Statfs(dir, &st); err == nil {
			have := int64(st.Bavail) * st.Bsize
			if fi, err := os.Stat(filepath.Join(dir, updaterEFI)); err == nil {
				have += fi.Size() // a copy from an earlier try gets replaced
			}
			if need := m.Updater.Size + 4<<20; have < need {
				return fmt.Errorf("the boot partition has %d MB free and the updater needs %d MB. Update from a USB stick instead", have>>20, need>>20)
			}
		}
		return addUpdateEntry(dir, filepath.Join(u.dir, m.Updater.Name))
	})
}

// setTest switches whether test versions are offered.
func (u *Updates) setTest(on bool) error {
	if err := u.store.update(func(s *Settings) { s.TestUpdates = on }); err != nil {
		return err
	}
	u.mu.Lock()
	if !on && u.v.State == "idle" && u.v.Test {
		u.found, u.v.Available, u.v.Page, u.v.SizeMB, u.v.Test = nil, "", "", 0, false
	}
	u.mu.Unlock()
	return nil
}

// updateRoutes are the web page's requests for updates.
func (a *App) updateRoutes(mux *http.ServeMux) {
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
}
