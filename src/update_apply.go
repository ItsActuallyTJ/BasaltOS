package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Applying an update. The running system can't overwrite its own partitions,
// so the box stages the update on the worlds partition, adds a boot entry for
// the updater (the installer program, run from memory) and restarts. The
// updater writes the system partition first and the boot partition last:
// until the boot partition is rewritten, it still starts the updater, so a
// power cut midway means the next start simply tries again.

const (
	updateDirName = "system/update" // on the worlds partition
	updateEntryID = "basalt-update.conf"
	updaterEFI    = "EFI/basalt-update/updater.efi"
	// systemd-boot records which entry it started in this EFI variable.
	loaderEntrySelected = "/sys/firmware/efi/efivars/LoaderEntrySelected-4a67b082-0a4c-41cf-b6c7-440b29bb8c4f"
	// and the boot partition it started from.
	loaderDevicePart = "/sys/firmware/efi/efivars/LoaderDevicePartUUID-4a67b082-0a4c-41cf-b6c7-440b29bb8c4f"
	dataMount        = "/run/data"
	updateRAM        = "/run/update"
)

// updateResult is what the updater leaves for the box to show afterwards.
type updateResult struct {
	Version string    `json:"version"`
	OK      bool      `json:"ok"`
	Message string    `json:"message,omitempty"`
	At      time.Time `json:"at"`
}

// efiString reads an EFI variable holding a UTF-16 string, as systemd-boot
// writes them: four bytes of attributes, then the text.
func efiString(b []byte) string {
	if len(b) < 4 {
		return ""
	}
	var r []rune
	for i := 4; i+1 < len(b); i += 2 {
		c := rune(b[i]) | rune(b[i+1])<<8
		if c == 0 {
			break
		}
		r = append(r, c)
	}
	return string(r)
}

// bootedForUpdate reports whether systemd-boot started the update entry. The
// installer started straight from a USB stick never is.
func bootedForUpdate() bool {
	b, err := os.ReadFile(loaderEntrySelected)
	id := efiString(b)
	// Some versions of systemd-boot leave .conf off an entry's id.
	return err == nil && (id == updateEntryID || id == strings.TrimSuffix(updateEntryID, ".conf"))
}

// ---- Partitions -------------------------------------------------------------

var sysBlock = "/sys/class/block"

// partitionOf finds partition n of the disk that holds the partition dev,
// such as /dev/nvme0n1p1 for /dev/nvme0n1p3. It also returns the disk.
func partitionOf(dev string, n int) (part, disk string, err error) {
	real, err := filepath.EvalSymlinks(dev)
	if err != nil {
		return "", "", err
	}
	self, err := filepath.EvalSymlinks(filepath.Join(sysBlock, filepath.Base(real)))
	if err != nil {
		return "", "", err
	}
	parent := filepath.Dir(self)
	entries, err := os.ReadDir(parent)
	if err != nil {
		return "", "", err
	}
	for _, e := range entries {
		if readLine(parent, e.Name(), "partition") == strconv.Itoa(n) {
			return "/dev/" + e.Name(), "/dev/" + filepath.Base(parent), nil
		}
	}
	return "", "", fmt.Errorf("partition %d of %s not found", n, filepath.Base(parent))
}

// ---- The boot entry -----------------------------------------------------------

// addUpdateEntry puts the updater on the boot partition (mounted at esp) and
// makes systemd-boot start it next, and every time after, until the boot
// partition is rewritten by the update or the entry is taken away.
func addUpdateEntry(esp, updater string) error {
	if err := os.MkdirAll(filepath.Join(esp, filepath.Dir(updaterEFI)), 0o755); err != nil {
		return err
	}
	if err := copyFileSynced(updater, filepath.Join(esp, updaterEFI)); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(esp, "loader/entries"), 0o755); err != nil {
		return err
	}
	entry := "title BasaltOS update\nefi /" + updaterEFI + "\n"
	if err := writeSynced(filepath.Join(esp, "loader/entries", updateEntryID), []byte(entry)); err != nil {
		return err
	}
	conf, before := filepath.Join(esp, "loader/loader.conf"), filepath.Join(esp, "loader/loader.conf.before-update")
	if _, err := os.Stat(before); err != nil {
		old, _ := os.ReadFile(conf)
		if err := writeSynced(before, old); err != nil {
			return err
		}
	}
	old, _ := os.ReadFile(before)
	var lines []string
	for _, l := range strings.Split(strings.TrimSpace(string(old)), "\n") {
		if f := strings.Fields(l); len(f) > 0 && f[0] != "default" {
			lines = append(lines, l)
		}
	}
	lines = append(lines, "default "+strings.TrimSuffix(updateEntryID, ".conf")+"*") // matches the id with or without .conf
	return writeSynced(conf, []byte(strings.Join(lines, "\n")+"\n"))
}

// removeUpdateEntry undoes addUpdateEntry, for an update that won't happen.
func removeUpdateEntry(esp string) error {
	before := filepath.Join(esp, "loader/loader.conf.before-update")
	if old, err := os.ReadFile(before); err == nil {
		if err := writeSynced(filepath.Join(esp, "loader/loader.conf"), old); err != nil {
			return err
		}
		os.Remove(before)
	}
	os.Remove(filepath.Join(esp, "loader/entries", updateEntryID))
	return os.RemoveAll(filepath.Join(esp, filepath.Dir(updaterEFI)))
}

func writeSynced(path string, b []byte) error {
	f, err := os.Create(path + ".tmp")
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Rename(path+".tmp", path)
}

func copyFileSynced(from, to string) error {
	in, err := os.Open(from)
	if err != nil {
		return err
	}
	defer in.Close()
	f, err := os.Create(to + ".tmp")
	if err != nil {
		return err
	}
	_, err = io.Copy(f, in)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(to + ".tmp")
		return err
	}
	return os.Rename(to+".tmp", to)
}

// ---- Writing the update ---------------------------------------------------

// writeUpdate puts a new system on the disk in two passes: the system
// partition, then the boot partition. open starts reading the image afresh.
func writeUpdate(open func() (io.Reader, func(), error), p *Payload, disk *os.File,
	setIDs func(disk *os.File, parts []partition, which ...int) error, progress func(stage string, part float64)) (started bool, err error) {
	for pass, i := range []int{1, 0} {
		in, stop, err := open()
		if err != nil {
			return started, err
		}
		err = func() error {
			defer stop()
			img, err := startImage(in)
			if err != nil {
				return err
			}
			if pass == 0 {
				if err := img.fitsOn(disk); err != nil {
					return err
				}
			}
			started = true
			stage := map[int]string{1: "System", 0: "Boot"}[i]
			if err := img.write(p.Size, p.SHA256, disk, img.parts[i:i+1], stage, progress); err != nil {
				return err
			}
			return setIDs(disk, img.parts, i)
		}()
		if err != nil {
			return started, err
		}
	}
	return started, nil
}

// ---- The updater's screen -----------------------------------------------------

// applyUpdate runs instead of the installer's menus when the PC started the
// update entry. It never returns.
func (s *installer) applyUpdate() {
	p, disk, err := stageForUpdate()
	if err != nil {
		s.updateFailed(err, false)
	}
	title := "Updating to BasaltOS " + p.Version
	last := time.Time{}
	progress := func(stage string, part float64) {
		if time.Since(last) < 200*time.Millisecond && part < 1 {
			return
		}
		last = time.Now()
		cols, _ := termSize()
		s.show("Don't turn the PC off.", title, "", fmt.Sprintf("%s  %s  %3.0f%%", pad(stage, 9), meter(int(part*1000), 1000, min(50, cols-30)), part*100),
			"", cDim+"Servers, worlds and settings are not touched. This takes a few minutes."+cReset)
	}
	progress("Reading", 0)
	image := filepath.Join(updateRAM, p.Image)
	started, err := func() (bool, error) {
		f, err := os.OpenFile(disk, os.O_RDWR|syscall.O_EXCL, 0)
		if err != nil {
			return false, errors.New("the disk is in use or can't be opened")
		}
		defer f.Close()
		in, stop, err := openImageFile(image)
		if err != nil {
			return false, err
		}
		err = checkImage(in, p, func(part float64) { progress("Reading", part) })
		stop()
		if err != nil {
			return false, errors.New("the downloaded update is damaged")
		}
		return writeUpdate(func() (io.Reader, func(), error) { return openImageFile(image) }, p, f, setPartitionIDs, progress)
	}()
	if err != nil {
		s.updateFailed(err, started)
	}
	_ = recordUpdate(updateResult{Version: p.Version, OK: true, At: time.Now()})
	s.show("", title, "", cTeal+"Updated. Restarting into BasaltOS "+p.Version+"..."+cReset)
	time.Sleep(2 * time.Second)
	reboot()
}

// stageForUpdate finds the staged update on the worlds partition and copies
// it into memory, so the worlds partition can be let go before the disk is
// opened for writing. It returns the update and the disk it is for.
func stageForUpdate() (*Payload, string, error) {
	data := "/dev/disk/by-partlabel/" + dataLabel
	for i := 0; i < 60; i++ { // the disk may still be appearing
		if _, err := os.Stat(data); err == nil {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	_, disk, err := partitionOf(data, 3)
	if err != nil {
		return nil, "", fmt.Errorf("the worlds partition wasn't found (%w)", err)
	}
	if err := mountData(true); err != nil {
		return nil, "", err
	}
	defer syscall.Unmount(dataMount, 0)
	dir := filepath.Join(dataMount, updateDirName)
	var p Payload
	b, err := os.ReadFile(filepath.Join(dir, "apply.json"))
	if err == nil {
		err = json.Unmarshal(b, &p)
	}
	if err != nil || p.Image == "" || p.Image != filepath.Base(p.Image) {
		return nil, disk, errors.New("no update is waiting")
	}
	fi, err := os.Stat(filepath.Join(dir, p.Image))
	if err != nil {
		return nil, disk, errors.New("the downloaded update is missing")
	}
	if free := memAvailable(); free < fi.Size()+300<<20 {
		return nil, disk, fmt.Errorf("this PC needs %d MB of free memory to update, and has %d MB", (fi.Size()+300<<20)>>20, free>>20)
	}
	_ = os.MkdirAll(updateRAM, 0o700)
	if err := syscall.Mount("tmpfs", updateRAM, "tmpfs", 0, fmt.Sprintf("size=%d,mode=0700", fi.Size()+64<<20)); err != nil {
		return nil, disk, err
	}
	if err := copyFileSynced(filepath.Join(dir, p.Image), filepath.Join(updateRAM, p.Image)); err != nil {
		return nil, disk, errors.New("the downloaded update could not be read")
	}
	return &p, disk, nil
}

func mountData(readOnly bool) error {
	_ = os.MkdirAll(dataMount, 0o700)
	var flags uintptr = syscall.MS_NOSUID | syscall.MS_NODEV | syscall.MS_NOEXEC
	if readOnly {
		flags |= syscall.MS_RDONLY
	}
	if err := syscall.Mount("/dev/disk/by-partlabel/"+dataLabel, dataMount, "ext4", flags, ""); err != nil {
		return fmt.Errorf("the worlds partition couldn't be opened (%w)", err)
	}
	return nil
}

func memAvailable() int64 {
	b, _ := os.ReadFile("/proc/meminfo")
	for _, l := range strings.Split(string(b), "\n") {
		if f := strings.Fields(l); len(f) >= 2 && f[0] == "MemAvailable:" {
			kb, _ := strconv.ParseInt(f[1], 10, 64)
			return kb << 10
		}
	}
	return 0
}

// recordUpdate leaves the outcome on the worlds partition for the box to show.
func recordUpdate(r updateResult) error {
	if err := mountData(false); err != nil {
		return err
	}
	defer syscall.Unmount(dataMount, 0)
	b, _ := json.Marshal(r)
	return writeSynced(filepath.Join(dataMount, updateDirName, "result.json"), b)
}

// updateFailed says what went wrong. Before anything was written, the old
// system starts again as if nothing happened. Once writing has begun the
// update entry still starts the updater, so restarting tries again.
func (s *installer) updateFailed(err error, started bool) {
	msg := cap1(err.Error()) + "."
	if !started {
		_ = recordUpdate(updateResult{OK: false, Message: msg, At: time.Now()})
		// The boot partition systemd-boot started from holds the entry.
		esp := "/dev/disk/by-partuuid/" + strings.ToLower(efiString(must(os.ReadFile(loaderDevicePart))))
		if werr := withMount("/run", esp, "vfat", removeUpdateEntry); werr != nil {
			s.stuck(cRed+"The update didn't happen: "+msg+cReset, "", "Nothing was changed, but the PC would start the update again.",
				"Update from a USB stick with the BasaltOS installer instead. The worlds stay.")
		}
		s.show("", cRed+"The update didn't happen: "+msg+cReset, "", "Nothing was changed. Restarting into the system you had...")
		time.Sleep(8 * time.Second)
		reboot()
	}
	s.stuck(cRed+"The update stopped partway: "+msg+cReset, "",
		"Servers, worlds and settings are safe. Restart to try the update again.",
		"If it keeps stopping, update from a USB stick with the BasaltOS installer.")
}

func must(b []byte, _ error) []byte { return b }

// withMount mounts a file system for the length of fn, in a new folder
// under parent.
func withMount(parent, dev, fstype string, fn func(dir string) error) error {
	return withMountData(parent, dev, fstype, "", fn)
}

// withMountData is withMount with file system options, such as who owns
// the files on a drive whose file system can't record it.
func withMountData(parent, dev, fstype, data string, fn func(dir string) error) error {
	dir, err := os.MkdirTemp(parent, "mnt-")
	if err != nil {
		return err
	}
	defer os.Remove(dir)
	if err := syscall.Mount(dev, dir, fstype, syscall.MS_NOSUID|syscall.MS_NODEV|syscall.MS_NOEXEC|syscall.MS_NOATIME, data); err != nil {
		return err
	}
	err = fn(dir)
	syscall.Sync()
	if uerr := syscall.Unmount(dir, 0); err == nil {
		err = uerr
	}
	return err
}
