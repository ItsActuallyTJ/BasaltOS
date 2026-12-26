package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// A second disk or a USB drive for backups. The drive is found by its file
// system's id, so it can move between ports, and is only mounted while
// backups are copied or read: between times it can be unplugged.

// BackupDrive is the drive the person chose.
type BackupDrive struct {
	UUID string `json:"uuid"`
	FS   string `json:"fs"`
	Name string `json:"name"` // as the page shows it
}

// DriveView is a disk the page offers for backups.
type DriveView struct {
	Path      string      `json:"path"`
	Title     string      `json:"title"`
	SizeMB    int64       `json:"sizeMB"`
	Holds     string      `json:"holds"`
	USB       bool        `json:"usb"`
	CanErase  string      `json:"canErase,omitempty"` // why it can't be erased, if it can't
	Usable    []DrivePart `json:"usable"`             // file systems it can use as they are
	Unusable  string      `json:"unusable,omitempty"` // why none can be used as is
	Confirm   string      `json:"confirm"`            // what to type to erase it
	ChosenNow bool        `json:"chosen"`
}

type DrivePart struct {
	UUID   string `json:"uuid"`
	FS     string `json:"fs"`
	Label  string `json:"label"`
	SizeMB int64  `json:"sizeMB"`
	Chosen bool   `json:"chosen"`
}

// Drives can hold backups in these file systems. exFAT is what an erased
// drive gets, because Windows and macOS read it too.
var driveFS = map[string]struct{ kernel, options string }{
	"exfat": {"exfat", "uid=0,gid=0,fmask=0177,dmask=0077"},
	"vfat":  {"vfat", "uid=0,gid=0,fmask=0177,dmask=0077,shortname=mixed,utf8"},
	"ntfs":  {"ntfs3", "uid=0,gid=0,fmask=0177,dmask=0077"},
	"ext4":  {"ext4", ""},
}

var fsName = map[string]string{"exfat": "exFAT", "vfat": "FAT32", "ntfs": "NTFS", "ext4": "ext4"}

type lsblkDevice struct {
	Name      string        `json:"name"`
	Path      string        `json:"path"`
	Size      int64         `json:"size"`
	Model     string        `json:"model"`
	Transport string        `json:"tran"`
	Type      string        `json:"type"`
	ReadOnly  bool          `json:"ro"`
	Label     string        `json:"label"`
	PartLabel string        `json:"partlabel"`
	UUID      string        `json:"uuid"`
	FS        string        `json:"fstype"`
	Mounts    []string      `json:"mountpoints"`
	Children  []lsblkDevice `json:"children"`
}

func (d lsblkDevice) block() blockDevice {
	b := blockDevice{Name: d.Name, Model: d.Model, Transport: d.Transport, FS: d.FS, PartLabel: d.PartLabel}
	for _, c := range d.Children {
		b.Children = append(b.Children, c.block())
	}
	return b
}

// mounted reports whether anything on the disk is in use by the system.
func (d lsblkDevice) mounted() bool {
	for _, m := range d.Mounts {
		if m != "" {
			return true
		}
	}
	for _, c := range d.Children {
		if c.mounted() {
			return true
		}
	}
	return false
}

var lsblkJSON = func() ([]byte, error) {
	return exec.Command("lsblk", "--json", "--bytes", "--output", "NAME,PATH,SIZE,MODEL,TRAN,TYPE,RO,LABEL,PARTLABEL,UUID,FSTYPE,MOUNTPOINTS").Output()
}

// disks lists the disks other than the one BasaltOS runs from.
func disks() ([]lsblkDevice, error) {
	out, err := lsblkJSON()
	if err != nil {
		return nil, errors.New("the drives could not be listed")
	}
	var l struct {
		Devices []lsblkDevice `json:"blockdevices"`
	}
	if err := json.Unmarshal(out, &l); err != nil {
		return nil, err
	}
	var keep []lsblkDevice
	for _, d := range l.Devices {
		if d.Type != "disk" || d.Size == 0 || strings.HasPrefix(d.Name, "zram") || d.block().hasBasalt() {
			continue
		}
		keep = append(keep, d)
	}
	return keep, nil
}

// drives says, for each disk, how it could hold backups.
func drives(chosen *BackupDrive) ([]DriveView, error) {
	list, err := disks()
	if err != nil {
		return nil, err
	}
	out := []DriveView{}
	for _, d := range list {
		v := DriveView{Path: d.Path, Title: d.block().title(), SizeMB: d.Size / 1e6, Holds: d.block().holds(), USB: d.Transport == "usb",
			Usable: []DrivePart{}, Confirm: strings.TrimPrefix(d.Path, "/dev/")}
		parts := d.Children
		if len(parts) == 0 && d.FS != "" {
			parts = []lsblkDevice{d} // a file system on the whole disk, as some sticks come
		}
		for _, p := range parts {
			if _, ok := driveFS[p.FS]; ok && p.UUID != "" && !p.ReadOnly {
				dp := DrivePart{UUID: p.UUID, FS: fsName[p.FS], Label: p.Label, SizeMB: p.Size / 1e6}
				dp.Chosen = chosen != nil && chosen.UUID == p.UUID
				v.ChosenNow = v.ChosenNow || dp.Chosen
				v.Usable = append(v.Usable, dp)
			}
		}
		if len(v.Usable) == 0 {
			v.Unusable = "It has no exFAT, FAT32, NTFS or ext4 file system BasaltOS can write to."
		}
		switch {
		case d.ReadOnly:
			v.CanErase, v.Unusable = "It's write-protected.", "It's write-protected."
			v.Usable = []DrivePart{}
		case d.mounted():
			v.CanErase = "It's in use by the system."
		case d.Size < 1e9:
			v.CanErase = "It's smaller than 1 GB."
		}
		out = append(out, v)
	}
	return out, nil
}

// driveDevice finds the chosen drive's file system now, or says it isn't there.
func driveDevice(d *BackupDrive) (string, error) {
	if d == nil {
		return "", errors.New("no backup drive is chosen")
	}
	if !uuidRe.MatchString(d.UUID) {
		return "", errors.New("the backup drive's id is not valid")
	}
	dev, err := filepath.EvalSymlinks("/dev/disk/by-uuid/" + d.UUID)
	if err != nil {
		return "", errors.New("the backup drive isn't plugged in")
	}
	// Never the disk BasaltOS runs from, whatever the id says.
	list, err := disks()
	if err != nil {
		return "", err
	}
	for _, disk := range list {
		if disk.Path == dev {
			return dev, nil
		}
		for _, p := range disk.Children {
			if p.Path == dev {
				return dev, nil
			}
		}
	}
	return "", errors.New("the backup drive is part of the system disk, so it can't be used")
}

var uuidRe = regexp.MustCompile(`^[0-9A-Fa-f-]{4,36}$`)

// withDrive mounts the chosen drive for fn.
func (b *Backups) withDrive(d *BackupDrive, fn func(dir string) error) error {
	dev, err := b.driveDev(d)
	if err != nil {
		return err
	}
	k, ok := driveFS[d.FS]
	if !ok {
		return errors.New("BasaltOS can't write to this drive's file system")
	}
	err = b.mount(dev, k.kernel, k.options, fn)
	if errors.Is(err, os.ErrPermission) || (err != nil && strings.Contains(err.Error(), "read-only")) {
		return errors.New("the backup drive is write-protected")
	}
	return err
}

// eraseDrive gives a disk one partition with an exFAT file system for
// backups. Everything on it is lost; the page asks the person to type the
// disk's name first.
func eraseDrive(path, confirm string) (*BackupDrive, error) {
	list, err := drives(nil)
	if err != nil {
		return nil, err
	}
	var d *DriveView
	for i := range list {
		if list[i].Path == path {
			d = &list[i]
		}
	}
	switch {
	case d == nil:
		return nil, errors.New("That drive isn't plugged in, or it's the system disk.")
	case confirm != d.Confirm:
		return nil, fmt.Errorf("Type %s to confirm.", d.Confirm)
	case d.CanErase != "":
		return nil, errors.New(d.CanErase)
	}
	// A Microsoft basic data partition: what Windows and macOS expect.
	script := "label: gpt\n,,EBD0A0A2-B9E5-4433-87C0-68B6B72699C7\n"
	c := exec.Command("sfdisk", "--quiet", "--wipe", "always", "--wipe-partitions", "always", path)
	c.Stdin = strings.NewReader(script)
	if out, err := c.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("The drive couldn't be partitioned: %s", strings.TrimSpace(string(out)))
	}
	_ = exec.Command("udevadm", "settle", "--timeout=10").Run()
	var part lsblkDevice
	for i := 0; i < 20 && part.Path == ""; i++ {
		if all, err := disks(); err == nil {
			for _, disk := range all {
				if disk.Path == path && len(disk.Children) == 1 {
					part = disk.Children[0]
				}
			}
		}
		if part.Path == "" {
			time.Sleep(500 * time.Millisecond)
		}
	}
	if part.Path == "" {
		return nil, errors.New("The new partition didn't appear. Unplug the drive, plug it in again and try once more.")
	}
	if out, err := exec.Command("mkfs.exfat", "-L", "BasaltOS", part.Path).CombinedOutput(); err != nil {
		return nil, fmt.Errorf("The drive couldn't be formatted: %s", strings.TrimSpace(string(out)))
	}
	_ = exec.Command("udevadm", "settle", "--timeout=10").Run()
	for i := 0; i < 20; i++ {
		if all, err := disks(); err == nil {
			for _, disk := range all {
				for _, p := range disk.Children {
					if p.Path == part.Path && p.UUID != "" && p.FS == "exfat" {
						return &BackupDrive{UUID: p.UUID, FS: "exfat", Name: d.Title}, nil
					}
				}
			}
		}
		time.Sleep(500 * time.Millisecond)
	}
	return nil, errors.New("The drive was formatted, but didn't show up again. Unplug it, plug it in again and choose it.")
}

// machineID names this machine's folder on a drive. It lives with the
// settings, so it survives updates and reinstalling over the same worlds.
func (b *Backups) machineID() string {
	if id := readSetting(b.store, func(s *Settings) string { return s.MachineID }); id != "" {
		return id
	}
	r := make([]byte, 3)
	rand.Read(r)
	id := "basalt-" + hex.EncodeToString(r)
	_ = b.store.update(func(s *Settings) {
		if s.MachineID == "" {
			s.MachineID = id
		}
	})
	return readSetting(b.store, func(s *Settings) string { return s.MachineID })
}
