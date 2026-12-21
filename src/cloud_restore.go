package main

// Restoring from cloud backups. Copies of every machine that shares the
// bucket and recovery key are listed, so a new machine can rebuild a lost
// one. A copy is downloaded and unsealed into this machine's own backups,
// then restored the usual way. Unsealing proves it was made with this key,
// not that its contents are safe: it is unpacked as warily as any archive.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"
)

// cloudLink opens the bucket with the saved keys.
func (b *Backups) cloudLink() (*S3, []byte, error) {
	set := b.store.view()
	if !set.Cloud.On {
		return nil, nil, errors.New("Cloud backups aren't set up.")
	}
	sec, err := b.secrets()
	if err != nil {
		return nil, nil, errors.New("The saved storage keys are missing. Set up cloud backups again.")
	}
	return b.s3(set.Cloud, sec.Secret), sec.Key, nil
}

// getSealed downloads a small sealed file and opens it.
func getSealed(ctx context.Context, c *S3, key []byte, name string) ([]byte, error) {
	body, _, err := c.Get(ctx, name)
	if err != nil {
		return nil, err
	}
	defer body.Close()
	var out limitedBuffer
	out.limit = 1 << 20
	if err := unseal(key, io.LimitReader(body, int64(1<<20+sealHeader+64<<10)), &out); err != nil {
		return nil, err
	}
	return out.b, nil
}

// limitedBuffer refuses to grow past its limit, so a huge "description"
// can't fill the memory.
type limitedBuffer struct {
	b     []byte
	limit int
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	if len(l.b)+len(p) > l.limit {
		return 0, errors.New("that file is too large")
	}
	l.b = append(l.b, p...)
	return len(p), nil
}

// cloudFind is one whole copy in the bucket, with its description opened.
type cloudFind struct {
	machine string
	copy    *cloudCopy
	info    backupInfo
}

// readCloud lists every whole copy in the bucket, of every machine, with
// each machine's name. Copies that don't open with this key are left out.
func (b *Backups) readCloud(ctx context.Context, c *S3, key []byte) ([]cloudFind, map[string]string, error) {
	objs, err := c.List(ctx, cloudRoot)
	if err != nil {
		return nil, nil, err
	}
	byMachine := map[string][]s3Object{}
	names := map[string]string{}
	for _, o := range objs {
		m, rest, ok := strings.Cut(strings.TrimPrefix(o.Key, cloudRoot), "/")
		if !ok || !machineRe.MatchString(m) {
			continue
		}
		if rest == "machine.json.sealed" {
			names[m] = ""
			continue
		}
		byMachine[m] = append(byMachine[m], o)
	}
	for m := range names {
		if raw, err := getSealed(ctx, c, key, cloudRoot+m+"/machine.json.sealed"); err == nil {
			var mf machineFile
			if json.Unmarshal(raw, &mf) == nil {
				names[m] = mf.Name
			}
		}
	}
	var out []cloudFind
	for m, list := range byMachine {
		for _, cc := range cloudCopies(list, cloudRoot+m+"/") {
			if !cc.complete || cc.tar == 0 {
				continue
			}
			raw, err := getSealed(ctx, c, key, cloudRoot+m+"/"+cc.server+"/"+cc.stamp+sealedJSON)
			if err != nil {
				continue
			}
			var info backupInfo
			if json.Unmarshal(raw, &info) != nil || info.Size <= 0 || sealedSize(info.Size) != cc.tar || len(info.SHA256) != 64 {
				continue
			}
			out = append(out, cloudFind{machine: m, copy: cc, info: info})
		}
	}
	return out, names, nil
}

// cloudBackups lists the bucket's copies like the drive's: this machine
// first, then the others, newest first within each.
func (b *Backups) cloudBackups() ([]DriveGroup, error) {
	c, key, err := b.cloudLink()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	found, names, err := b.readCloud(ctx, c, key)
	if err != nil {
		return nil, errors.New("couldn't reach your cloud storage: " + strings.TrimSuffix(err.Error(), "."))
	}
	me := b.machineID()
	sort.Slice(found, func(i, j int) bool {
		if (found[i].machine == me) != (found[j].machine == me) {
			return found[i].machine == me
		}
		if found[i].machine != found[j].machine {
			return found[i].machine < found[j].machine
		}
		return found[i].copy.stamp > found[j].copy.stamp
	})
	here, same := b.hereNow()
	out := []DriveGroup{}
	for i := 0; i < len(found); {
		j := i
		var list []storedBackup
		for ; j < len(found) && found[j].machine == found[i].machine; j++ {
			list = append(list, storedBackup{found[j].copy.server, found[j].copy.stamp, found[j].info})
		}
		out = append(out, b.groupBackups(found[i].machine, names[found[i].machine], list, here, same)...)
		i = j
	}
	return out, nil
}

// importFromCloud downloads a copy into this machine's own backups, where
// it can be restored like any other. Call with b.work held.
func (b *Backups) importFromCloud(machine, server, stamp string) (*storedBackup, error) {
	if !machineRe.MatchString(machine) || !serverIDRe.MatchString(server) || !backupStamp.MatchString(stamp) {
		return nil, errors.New("That backup doesn't exist.")
	}
	if sb, err := b.find(server, stamp); err == nil {
		return sb, nil // already here
	}
	c, key, err := b.cloudLink()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Hour)
	defer cancel()
	name := cloudRoot + machine + "/" + server + "/" + stamp
	b.setJob(&BackupJob{Server: server, Name: "the cloud", Doing: "Reading the backup in"})
	raw, err := getSealed(ctx, c, key, name+sealedJSON)
	if err != nil {
		if errors.Is(err, errSeal) {
			return nil, errors.New("that backup doesn't open with this machine's recovery key")
		}
		return nil, errors.New("couldn't read it from your cloud storage: " + strings.TrimSuffix(err.Error(), "."))
	}
	var info backupInfo
	if json.Unmarshal(raw, &info) != nil || info.Size <= 0 || len(info.SHA256) != 64 {
		return nil, errors.New("that backup's description is damaged")
	}
	var st syscall.Statfs_t
	if syscall.Statfs(b.cfg.DataDir, &st) == nil && int64(st.Bavail)*int64(st.Bsize)-keepDiskFree < info.Size+info.Bytes {
		return nil, errors.New("there isn't enough free space on this machine to restore it")
	}
	dir := filepath.Join(b.dir, server)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, explain(err)
	}
	tmp := filepath.Join(dir, ".part-"+stamp)
	if err := b.download(ctx, c, key, name+sealedTar, tmp, &info); err != nil {
		os.Remove(tmp)
		return nil, err
	}
	sb := &storedBackup{server, stamp, info}
	if err := os.Rename(tmp, sb.archive(b.dir)); err != nil {
		os.Remove(tmp)
		return nil, explain(err)
	}
	j, _ := json.MarshalIndent(info, "", "  ")
	if err := writeSynced(filepath.Join(dir, stamp+".json"), j); err != nil {
		os.Remove(sb.archive(b.dir))
		return nil, explain(err)
	}
	b.changed()
	return sb, nil
}

// download unseals the archive into file, and checks it is the one the
// description names before anything else sees it.
func (b *Backups) download(ctx context.Context, c *S3, key []byte, object, file string, info *backupInfo) error {
	body, _, err := c.Get(ctx, object)
	if err != nil {
		return errors.New("couldn't download it from your cloud storage: " + strings.TrimSuffix(err.Error(), "."))
	}
	defer body.Close()
	out, err := os.OpenFile(file, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return explain(err)
	}
	defer out.Close()
	job := &BackupJob{Server: info.Server.ID, Name: clipText(info.Server.Name, 40) + " from the cloud", Doing: "Downloading", Total: sealedSize(info.Size)}
	b.setJob(job)
	in := &progressReader{r: io.LimitReader(body, sealedSize(info.Size)+1), fn: func(n int64) {
		b.mu.Lock()
		job.Done = n
		b.mu.Unlock()
	}}
	sum := sha256.New()
	w := &capWriter{w: io.MultiWriter(out, sum), left: info.Size}
	if err := unseal(key, in, w); err != nil {
		if errors.Is(err, errSeal) || errors.Is(err, errTooBig) {
			return errors.New("the copy in the cloud is damaged or doesn't open with this machine's recovery key")
		}
		return errors.New("the download stopped: " + strings.TrimSuffix(err.Error(), "."))
	}
	if w.left != 0 || hex.EncodeToString(sum.Sum(nil)) != info.SHA256 {
		return errors.New("the copy in the cloud is damaged")
	}
	if err := out.Sync(); err != nil {
		return explain(err)
	}
	return explain(out.Close())
}

type progressReader struct {
	r  io.Reader
	n  int64
	fn func(int64)
}

func (p *progressReader) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	p.n += int64(n)
	p.fn(p.n)
	return n, err
}

var errTooBig = errors.New("more than it claims")

// capWriter refuses anything past what the description says, so a copy
// can't unpack to more than it claims.
type capWriter struct {
	w    io.Writer
	left int64
}

func (c *capWriter) Write(p []byte) (int, error) {
	if int64(len(p)) > c.left {
		return 0, errTooBig
	}
	n, err := c.w.Write(p)
	c.left -= int64(n)
	return n, err
}

// restoreFromCloud downloads a copy and restores it.
func (b *Backups) restoreFromCloud(machine, server, stamp string, r RestoreRequest) error {
	if _, _, err := b.cloudLink(); err != nil {
		return err
	}
	return b.restoreFrom(b.importFromCloud, machine, server, stamp, r)
}

// restoreCloudMachine rebuilds every server of a machine from its newest
// copy in the bucket, as new servers here.
func (b *Backups) restoreCloudMachine(machine string, eula bool) error {
	return b.restoreAllFrom(b.cloudBackups, b.importFromCloud, machine, eula)
}

// deleteFromCloud removes one copy from the bucket, when the person asks.
// It is how copies of a machine that's gone are cleared out: trimming only
// ever touches this machine's own.
func (b *Backups) deleteFromCloud(machine, server, stamp string) error {
	if !machineRe.MatchString(machine) || !serverIDRe.MatchString(server) || !backupStamp.MatchString(stamp) {
		return errors.New("That backup doesn't exist.")
	}
	c, _, err := b.cloudLink()
	if err != nil {
		return err
	}
	if !b.work.TryLock() {
		return errors.New("A backup or upload is running. Try again when it's done.")
	}
	defer b.work.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	name := cloudRoot + machine + "/" + server + "/" + stamp
	// The description first: without it the copy no longer counts as whole,
	// so a half-finished delete is cleared by the next trim.
	for _, k := range []string{name + sealedJSON, name + sealedTar} {
		if err := c.Delete(ctx, k); err != nil {
			return errors.New("Couldn't delete it from your cloud storage: " + strings.TrimSuffix(err.Error(), ".") + ".")
		}
	}
	if machine == b.machineID() {
		base := cloudRoot + machine + "/"
		if objs, err := c.List(ctx, base); err == nil {
			copies := cloudCopies(objs, base)
			var used int64
			for _, cc := range copies {
				used += cc.size
			}
			b.noteCopies(copies, used)
		}
	}
	return nil
}
