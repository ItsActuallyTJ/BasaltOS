package main

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// stickDir is where a Ventoy-style stick is mounted while the installer reads
// the ISO file on it.
const stickDir = "/run/stick"

// Mount types for the file systems that boot-menu sticks such as Ventoy use.
var stickTypes = map[string]string{"exfat": "exfat", "vfat": "vfat", "ntfs": "ntfs3"}

func reboot() {
	_ = syscall.Unmount(mediaDir, syscall.MNT_DETACH)
	_ = syscall.Unmount(stickDir, syscall.MNT_DETACH)
	_ = exec.Command("systemctl", "reboot").Run()
	select {}
}

// findMedia finds the installer's files and returns the device they came
// from, so that device is left out of the list of disks to install on.
//
// Written straight to a stick, the ISO shows up as a disc labelled BASALTOS.
// Ventoy and similar tools boot the ISO's own boot file but can't change it to
// present the ISO as a disc, so the installer then looks for the ISO file on
// the stick's partitions and opens it itself.
func findMedia() (string, *Payload, error) {
	_ = os.MkdirAll(mediaDir, 0o755)
	link := "/dev/disk/by-label/" + mediaLabel
	for i := 0; i < 60; i++ { // USB sticks can take a while to appear
		if dev, err := filepath.EvalSymlinks(link); err == nil {
			if err := syscall.Mount(dev, mediaDir, "iso9660", syscall.MS_RDONLY, ""); err != nil && err != syscall.EBUSY {
				return "", nil, err
			}
			p, err := readPayload()
			return dev, p, err
		}
		// Give a written stick a few seconds before mounting other partitions.
		if i >= 6 && i%4 == 2 {
			if dev, p := findISOFile(); p != nil {
				return dev, p, nil
			}
		}
		time.Sleep(500 * time.Millisecond)
	}
	return "", nil, errors.New("not found")
}

func readPayload() (*Payload, error) {
	var p Payload
	b, err := os.ReadFile(filepath.Join(mediaDir, "basaltos.json"))
	if err == nil {
		err = json.Unmarshal(b, &p)
	}
	return &p, err
}

// findISOFile looks on every partition a boot-menu stick could use for a
// BasaltOS ISO of this installer's version, and leaves the first match mounted.
func findISOFile() (string, *Payload) {
	out, err := exec.Command("lsblk", "--json", "--output", "PATH,TYPE,FSTYPE").Output()
	if err != nil {
		return "", nil
	}
	_ = os.MkdirAll(stickDir, 0o755)
	for _, part := range stickPartitions(out) {
		if exec.Command("mount", "-o", "ro", "-t", stickTypes[part.FS], part.Path, stickDir).Run() != nil {
			continue
		}
		for _, iso := range isoFiles(stickDir, 2) {
			if exec.Command("mount", "-o", "loop,ro", "-t", "iso9660", iso, mediaDir).Run() != nil {
				continue
			}
			if p, err := readPayload(); err == nil && p.Version == version {
				return part.Path, p
			}
			_ = syscall.Unmount(mediaDir, 0) // the loop device goes with it
		}
		_ = syscall.Unmount(stickDir, 0)
	}
	return "", nil
}

type stickPartition struct {
	Path string `json:"path"`
	Type string `json:"type"`
	FS   string `json:"fstype"`
}

// stickPartitions lists the partitions whose file system could hold the ISO.
func stickPartitions(b []byte) []stickPartition {
	var l struct {
		Devices []struct {
			stickPartition
			Children []stickPartition `json:"children"`
		} `json:"blockdevices"`
	}
	if json.Unmarshal(b, &l) != nil {
		return nil
	}
	var out []stickPartition
	add := func(p stickPartition) {
		if (p.Type == "part" || p.Type == "disk") && stickTypes[p.FS] != "" {
			out = append(out, p)
		}
	}
	for _, d := range l.Devices {
		add(d.stickPartition)
		for _, c := range d.Children {
			add(c)
		}
	}
	return out
}

// isoFiles finds files named like basaltos*.iso, at most depth folders below
// root.
// Ventoy users often sort their ISOs into folders.
func isoFiles(root string, depth int) []string {
	var out []string
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		rel, _ := filepath.Rel(root, path)
		if d.IsDir() {
			if rel != "." && (strings.Count(rel, string(filepath.Separator)) >= depth || strings.HasPrefix(d.Name(), ".")) {
				return fs.SkipDir
			}
			return nil
		}
		name := strings.ToLower(d.Name())
		if d.Type().IsRegular() && strings.HasPrefix(name, "basaltos") && strings.HasSuffix(name, ".iso") {
			out = append(out, path)
		}
		return nil
	})
	return out
}
