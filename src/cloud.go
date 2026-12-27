package main

// Cloud backups: copies of chosen servers' newest backups, sealed on this
// machine and kept in S3-compatible storage the person owns, with their own
// keys. The project never pays for, sees or holds any of it.
//
// Off by default. Only servers the person picks are uploaded, after the
// nightly backup or when asked, and the bucket is kept under a limit (9 GB
// unless changed) so a free tier stays free.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	cloudRoot     = "BasaltOS Backups/"
	cloudKeyCheck = cloudRoot + "key-check"
	keyCheckText  = "BasaltOS recovery key check"
	defaultCloud  = 9000 // MB: under the 10 GB that Backblaze B2 and Cloudflare R2 give free
	sealedTar     = ".tar.gz.sealed"
	sealedJSON    = ".json.sealed"
)

type CloudSettings struct {
	On       bool   `json:"on,omitempty"`
	Endpoint string `json:"endpoint,omitempty"`
	Region   string `json:"region,omitempty"`
	Bucket   string `json:"bucket,omitempty"`
	KeyID    string `json:"keyId,omitempty"`
	CapMB    int64  `json:"capMB,omitempty"` // 0 for the default
}

// cloudSecrets are kept apart from the settings, readable by root alone.
type cloudSecrets struct {
	Secret string `json:"secret"`
	Key    []byte `json:"key"` // the recovery key
}

type cloudState struct {
	mu      sync.Mutex
	last    time.Time        // the last upload round that finished
	used    int64            // bytes this machine keeps in the bucket
	newest  map[string]int64 // newest copy in the bucket, by server, Unix seconds
	problem string
}

type CloudView struct {
	On       bool          `json:"on"`
	Endpoint string        `json:"endpoint,omitempty"`
	Region   string        `json:"region,omitempty"`
	Bucket   string        `json:"bucket,omitempty"`
	KeyID    string        `json:"keyId,omitempty"`
	CapMB    int64         `json:"capMB"`
	UsedMB   int64         `json:"usedMB"`
	Last     int64         `json:"last,omitempty"`
	Problem  string        `json:"problem,omitempty"`
	Servers  []CloudServer `json:"servers"`
	HasKey   bool          `json:"hasKey"`
}

type CloudServer struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	On       bool   `json:"on"`
	Uploaded int64  `json:"uploaded,omitempty"` // when its newest copy in the bucket was made
}

func (b *Backups) secretsPath() string { return filepath.Join(b.cfg.DataDir, "system", "cloud.json") }

func (b *Backups) secrets() (*cloudSecrets, error) {
	raw, err := os.ReadFile(b.secretsPath())
	if err != nil {
		return nil, err
	}
	var s cloudSecrets
	if err := json.Unmarshal(raw, &s); err != nil || len(s.Key) != recoveryLen || s.Secret == "" {
		return nil, errors.New("the saved cloud keys can't be read; set up cloud backups again")
	}
	return &s, nil
}

func (b *Backups) cloudCap() int64 {
	if c := b.store.view().Cloud.CapMB; c > 0 {
		return c * 1e6
	}
	return defaultCloud * 1e6
}

func (b *Backups) s3(set CloudSettings, secret string) *S3 {
	return &S3{Endpoint: set.Endpoint, Region: set.Region, Bucket: set.Bucket, KeyID: set.KeyID, Secret: secret, client: b.cloudHTTP}
}

func (b *Backups) setCloudProblem(msg string) {
	b.cloud.mu.Lock()
	b.cloud.problem = msg
	b.cloud.mu.Unlock()
}

// sealBytes seals a small file whole.
func sealBytes(key, plain []byte) ([]byte, error) {
	s, err := newSealer(key, bytes.NewReader(plain), int64(len(plain)))
	if err != nil {
		return nil, err
	}
	out := make([]byte, s.Size())
	_, err = s.ReadAt(out, 0)
	return out, err
}

// ---- Setting up --------------------------------------------------------------

type CloudRequest struct {
	Endpoint    string `json:"endpoint"`
	Region      string `json:"region"`
	Bucket      string `json:"bucket"`
	KeyID       string `json:"keyId"`
	Secret      string `json:"secret"`
	RecoveryKey string `json:"recoveryKey"` // when the bucket already holds BasaltOS backups
	CapGB       int64  `json:"capGB"`
}

// errNeedKey asks the page for the recovery key a bucket was set up with.
var errNeedKey = errors.New("This bucket already has BasaltOS backups in it. Type the recovery key you saved when you first set it up, so they can be opened.")

// cloudSetup checks the storage and the keys, and turns cloud backups on. It
// returns a new recovery key when it made one, to be shown to the person once.
func (b *Backups) cloudSetup(ctx context.Context, r CloudRequest) (string, error) {
	set := b.store.view().Cloud
	secret := strings.TrimSpace(r.Secret)
	if secret == "" && set.Endpoint != "" {
		// Changing the limit or a typo in the bucket keeps the saved secret.
		if s, err := b.secrets(); err == nil {
			secret = s.Secret
		}
	}
	c := &S3{Endpoint: r.Endpoint, Region: strings.TrimSpace(strings.ToLower(r.Region)), Bucket: strings.TrimSpace(r.Bucket),
		KeyID: strings.TrimSpace(r.KeyID), Secret: secret, client: b.cloudHTTP}
	if err := checkS3(c); err != nil {
		return "", err
	}
	if r.CapGB < 0 || r.CapGB > 100000 {
		return "", errors.New("Choose a limit in whole gigabytes.")
	}
	if _, err := c.List(ctx, cloudKeyCheck); err != nil {
		return "", fmt.Errorf("Couldn't use that storage: %s.", err)
	}
	var key []byte
	var shown string
	if r.RecoveryKey != "" {
		k, err := parseRecoveryKey(r.RecoveryKey)
		if err != nil {
			return "", err
		}
		key = k
	} else if s, err := b.secrets(); err == nil && set.Bucket == c.Bucket && set.Endpoint == c.Endpoint {
		key = s.Key // the same bucket as before keeps its key
	}
	rc, _, err := c.Get(ctx, cloudKeyCheck)
	switch {
	case err == nil:
		var got bytes.Buffer
		err := func() error {
			defer rc.Close()
			if key == nil {
				return errNeedKey
			}
			return unseal(key, rc, &got)
		}()
		if errors.Is(err, errNeedKey) {
			return "", err
		}
		if err != nil || got.String() != keyCheckText {
			return "", errors.New("That recovery key doesn't open the BasaltOS backups already in this bucket. Check it against the one you saved.")
		}
	case notFound(err):
		if key == nil {
			if key, shown, err = newRecoveryKey(); err != nil {
				return "", err
			}
		}
		check, err := sealBytes(key, []byte(keyCheckText))
		if err != nil {
			return "", err
		}
		if err := c.Put(ctx, cloudKeyCheck, bytes.NewReader(check), int64(len(check)), nil); err != nil {
			return "", fmt.Errorf("Couldn't write to that bucket: %s.", err)
		}
	default:
		return "", fmt.Errorf("Couldn't use that storage: %s.", err)
	}
	raw, _ := json.Marshal(cloudSecrets{Secret: c.Secret, Key: key})
	if err := writeFileAtomic(b.secretsPath(), raw, 0o600); err != nil {
		return "", err
	}
	capMB := set.CapMB
	if r.CapGB > 0 {
		capMB = r.CapGB * 1000
	}
	err = b.store.update(func(s *Settings) {
		s.Cloud = CloudSettings{On: true, Endpoint: c.Endpoint, Region: c.Region, Bucket: c.Bucket, KeyID: c.KeyID, CapMB: capMB}
	})
	b.setCloudProblem("")
	return shown, err
}

// cloudOff stops uploading and forgets the keys. What is in the bucket stays.
func (b *Backups) cloudOff() error {
	if err := os.Remove(b.secretsPath()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	b.setCloudProblem("")
	return b.store.update(func(s *Settings) { s.Cloud.On = false })
}

// recoveryKey is the saved key, to show again to someone signed in.
func (b *Backups) recoveryKey() (string, error) {
	s, err := b.secrets()
	if err != nil {
		return "", errors.New("Cloud backups aren't set up.")
	}
	return recoveryText(s.Key), nil
}

func (b *Backups) setCloudServer(id string, on bool) error {
	if b.store.server(id) == nil {
		return errors.New("That server no longer exists.")
	}
	return b.store.updateServer(id, func(c *ServerConfig) { c.Cloud = on })
}

// ---- Uploading ---------------------------------------------------------------

type cloudCopy struct {
	server, stamp string
	size          int64 // both files together
	tar           int64 // the sealed archive alone
	complete      bool  // its description arrived too, so the archive is whole
	keys          []string
}

// cloudCopies reads what this machine keeps in the bucket.
func cloudCopies(objs []s3Object, base string) map[string]*cloudCopy {
	out := map[string]*cloudCopy{}
	for _, o := range objs {
		rel := strings.TrimPrefix(o.Key, base)
		server, file, ok := strings.Cut(rel, "/")
		if !ok || !serverIDRe.MatchString(server) || strings.Contains(file, "/") {
			continue
		}
		stamp, kind := "", ""
		switch {
		case strings.HasSuffix(file, sealedTar):
			stamp, kind = strings.TrimSuffix(file, sealedTar), "tar"
		case strings.HasSuffix(file, sealedJSON):
			stamp, kind = strings.TrimSuffix(file, sealedJSON), "json"
		}
		if !backupStamp.MatchString(stamp) {
			continue
		}
		c := out[server+"/"+stamp]
		if c == nil {
			c = &cloudCopy{server: server, stamp: stamp}
			out[server+"/"+stamp] = c
		}
		c.size += o.Size
		if kind == "tar" {
			c.tar = o.Size
		}
		c.keys = append(c.keys, o.Key)
		if kind == "json" {
			c.complete = true
		}
	}
	return out
}

// cloudNow uploads in the background, when the person asks.
func (b *Backups) cloudNow() error {
	if !b.store.view().Cloud.On {
		return errors.New("Cloud backups aren't set up.")
	}
	if !b.work.TryLock() {
		return errors.New("A backup or restore is running. The upload starts when you press again after it's done.")
	}
	go func() {
		defer b.work.Unlock()
		b.cloudSyncLocked()
	}()
	return nil
}

// cloudSyncLocked uploads the newest backup of every chosen server that the
// bucket doesn't have yet, then trims the bucket to the limit. The caller
// holds b.work.
func (b *Backups) cloudSyncLocked() {
	set := b.store.view()
	if !set.Cloud.On {
		return
	}
	sec, err := b.secrets()
	if err != nil {
		b.setCloudProblem("Cloud backups need setting up again: the saved keys are missing.")
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Hour)
	defer cancel()
	c := b.s3(set.Cloud, sec.Secret)
	base := cloudRoot + b.machineID() + "/"
	defer b.setJob(nil)
	b.setJob(&BackupJob{Doing: "Checking the cloud"})
	objs, err := c.List(ctx, base)
	if err != nil {
		b.setCloudProblem("Couldn't reach your cloud storage: " + err.Error() + ".")
		return
	}
	copies := cloudCopies(objs, base)
	limit := b.cloudCap()
	var problems []string

	host, _ := os.Hostname()
	if mf, err := json.Marshal(machineFile{ID: b.machineID(), Name: host, BasaltOS: version, Zone: set.Zone, Updated: b.now().UTC()}); err == nil {
		if sealed, err := sealBytes(sec.Key, mf); err == nil {
			_ = c.Put(ctx, base+"machine.json.sealed", bytes.NewReader(sealed), int64(len(sealed)), nil)
		}
	}

	stored := b.stored()
	for _, s := range set.Servers {
		if !s.Cloud || !s.Installed {
			continue
		}
		var newest *storedBackup
		for i := range stored {
			if stored[i].server == s.ID && (newest == nil || stored[i].stamp > newest.stamp) {
				newest = &stored[i]
			}
		}
		if newest == nil {
			continue
		}
		if cc := copies[s.ID+"/"+newest.stamp]; cc != nil && cc.complete {
			continue
		}
		archive := newest.archive(b.dir)
		info, err := os.Stat(archive)
		if err != nil {
			continue
		}
		desc, err := os.ReadFile(filepath.Join(b.dir, s.ID, newest.stamp+".json"))
		if err != nil {
			continue
		}
		size := sealedSize(info.Size()) + sealedSize(int64(len(desc)))
		if size > limit {
			problems = append(problems, fmt.Sprintf("%s's newest backup is %s, more than your cloud limit of %s, so it wasn't uploaded. Raise the limit if your storage allows it.", s.Name, sizeText(size), sizeText(limit)))
			continue
		}
		// What has to stay: the newest whole copy of every other server.
		need := size
		for _, cc := range newestCopies(copies) {
			if cc.server != s.ID {
				need += cc.size
			}
		}
		if need > limit {
			problems = append(problems, fmt.Sprintf("%s's newest backup (%s) doesn't fit under your cloud limit of %s next to the other servers' copies, so it wasn't uploaded. Raise the limit or turn off another server's cloud copy.", s.Name, sizeText(size), sizeText(limit)))
			continue
		}
		// This server's own newest copy stays until the new one is safely
		// up, so both have to fit for a moment (#141). If they don't, the old
		// one is kept rather than risking having none.
		if own := newestCopies(copies)[s.ID]; own != nil && need+own.size > limit {
			problems = append(problems, fmt.Sprintf("%s's new backup wasn't uploaded: it and the copy already in the cloud don't both fit under your limit of %s, and the old copy is kept until a new one is safely up. A limit of %s would be enough.", s.Name, sizeText(limit), roundUpGB(need+own.size)))
			continue
		}
		if err := b.makeCloudRoom(ctx, c, copies, size, limit); err != nil {
			problems = append(problems, fmt.Sprintf("%s wasn't uploaded: %s.", s.Name, strings.TrimSuffix(err.Error(), ".")))
			continue
		}
		if err := b.upload(ctx, c, sec.Key, base, s, newest, archive, info.Size(), desc); err != nil {
			problems = append(problems, fmt.Sprintf("%s wasn't uploaded: %s.", s.Name, strings.TrimSuffix(err.Error(), ".")))
			continue
		}
		copies[s.ID+"/"+newest.stamp] = &cloudCopy{server: s.ID, stamp: newest.stamp, size: size, complete: true,
			keys: []string{base + s.ID + "/" + newest.stamp + sealedTar, base + s.ID + "/" + newest.stamp + sealedJSON}}
	}

	used := b.trimCloud(ctx, c, copies, limit)
	b.noteCopies(copies, used)
	b.cloud.mu.Lock()
	b.cloud.problem = strings.Join(problems, " ")
	b.cloud.mu.Unlock()
	if problems != nil {
		b.mgr.alerts.send("backup", "cloud", "Cloud backups: "+discordEscape(strings.Join(problems, " ")))
	}
}

// noteCopies records what this machine keeps in the bucket, for the page.
func (b *Backups) noteCopies(copies map[string]*cloudCopy, used int64) {
	newest := map[string]int64{}
	for _, cc := range newestCopies(copies) {
		if t, err := time.Parse(stampLayout, cc.stamp); err == nil {
			newest[cc.server] = t.Unix()
		}
	}
	b.cloud.mu.Lock()
	b.cloud.last, b.cloud.used, b.cloud.newest = b.now(), used, newest
	b.cloud.mu.Unlock()
}

func (b *Backups) upload(ctx context.Context, c *S3, key []byte, base string, s *ServerConfig, sb *storedBackup, archive string, size int64, desc []byte) error {
	f, err := os.Open(archive)
	if err != nil {
		return err
	}
	defer f.Close()
	sealed, err := newSealer(key, f, size)
	if err != nil {
		return err
	}
	job := &BackupJob{Server: s.ID, Name: s.Name + " to the cloud", Doing: "Uploading", Total: sealed.Size()}
	b.setJob(job)
	name := base + s.ID + "/" + sb.stamp
	err = c.Put(ctx, name+sealedTar, sealed, sealed.Size(), func(done int64) {
		b.mu.Lock()
		job.Done = done
		b.mu.Unlock()
	})
	if err != nil {
		return err
	}
	// The description goes last: its arrival marks the archive as whole.
	d, err := sealBytes(key, desc)
	if err != nil {
		return err
	}
	if err := c.Put(ctx, name+sealedJSON, bytes.NewReader(d), int64(len(d)), nil); err != nil {
		return err
	}
	if l := b.mgr.get(s.ID); l != nil {
		l.addLine(fmt.Sprintf("[BasaltOS] Uploaded the backup to the cloud (%s)", sizeText(sealed.Size())))
	}
	return nil
}

// makeCloudRoom deletes old copies until one of size more fits under the
// limit, before it's uploaded: a storage service with a hard cap would
// refuse an upload that goes over, every time. Every server's newest copy
// stays, this one's too, so a failed upload never leaves it with none. The
// caller has checked they all fit; this only fails if old copies couldn't
// be removed.
func (b *Backups) makeCloudRoom(ctx context.Context, c *S3, copies map[string]*cloudCopy, size, limit int64) error {
	if used := b.trimCloud(ctx, c, copies, limit-size); used+size > limit {
		return errors.New("there was no room, and old copies couldn't be removed")
	}
	return nil
}

// roundUpGB is a limit to suggest: whole gigabytes, at least one.
func roundUpGB(n int64) string {
	return fmt.Sprintf("%d GB", max((n+1e9-1)/1e9, 1))
}

// newestCopies is the newest whole copy of each server in the bucket.
func newestCopies(copies map[string]*cloudCopy) map[string]*cloudCopy {
	out := map[string]*cloudCopy{}
	for _, cc := range copies {
		if cc.complete && (out[cc.server] == nil || cc.stamp > out[cc.server].stamp) {
			out[cc.server] = cc
		}
	}
	return out
}

// trimCloud removes leftovers of cut-off uploads, then the oldest copies until
// the bucket fits the limit. A server's newest whole copy is never removed.
// It returns what this machine keeps in the bucket afterwards.
func (b *Backups) trimCloud(ctx context.Context, c *S3, copies map[string]*cloudCopy, limit int64) int64 {
	keep := newestCopies(copies)
	var used int64
	var old []*cloudCopy
	for _, cc := range copies {
		used += cc.size
		if keep[cc.server] != cc {
			old = append(old, cc)
		}
	}
	sort.Slice(old, func(i, j int) bool {
		if old[i].complete != old[j].complete {
			return !old[i].complete // pieces of failed uploads go first
		}
		return old[i].stamp < old[j].stamp
	})
	for _, cc := range old {
		if cc.complete && used <= limit {
			break
		}
		ok := true
		for _, k := range cc.keys {
			if err := c.Delete(ctx, k); err != nil {
				log.Printf("cloud: removing %s: %v", path.Base(k), err)
				ok = false
			}
		}
		if ok {
			used -= cc.size
			delete(copies, cc.server+"/"+cc.stamp)
		}
	}
	return used
}

func (b *Backups) cloudView() *CloudView {
	set := b.store.view()
	v := &CloudView{On: set.Cloud.On, Endpoint: set.Cloud.Endpoint, Region: set.Cloud.Region, Bucket: set.Cloud.Bucket,
		KeyID: set.Cloud.KeyID, CapMB: b.cloudCap() / 1e6, Servers: []CloudServer{}}
	_, err := b.secrets()
	v.HasKey = err == nil
	b.cloud.mu.Lock()
	if !b.cloud.last.IsZero() {
		v.Last = b.cloud.last.Unix()
	}
	v.UsedMB, v.Problem = b.cloud.used/1e6, b.cloud.problem
	for _, s := range set.Servers {
		v.Servers = append(v.Servers, CloudServer{ID: s.ID, Name: s.Name, On: s.Cloud, Uploaded: b.cloud.newest[s.ID]})
	}
	b.cloud.mu.Unlock()
	return v
}

func (a *App) cloudRoutes(mux *http.ServeMux) {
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
}
