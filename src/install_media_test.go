package main

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestStickPartitions(t *testing.T) {
	out := []byte(`{"blockdevices":[
	 {"path":"/dev/nvme0n1","type":"disk","fstype":null,"children":[
	  {"path":"/dev/nvme0n1p1","type":"part","fstype":"vfat"},
	  {"path":"/dev/nvme0n1p2","type":"part","fstype":"ext4"}]},
	 {"path":"/dev/sdb","type":"disk","fstype":null,"children":[
	  {"path":"/dev/sdb1","type":"part","fstype":"exfat"},
	  {"path":"/dev/sdb2","type":"part","fstype":"vfat"}]},
	 {"path":"/dev/sdc","type":"disk","fstype":"ntfs"},
	 {"path":"/dev/loop0","type":"loop","fstype":"squashfs"}]}`)
	var got []string
	for _, p := range stickPartitions(out) {
		got = append(got, p.Path)
	}
	want := []string{"/dev/nvme0n1p1", "/dev/sdb1", "/dev/sdb2", "/dev/sdc"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if stickPartitions([]byte("nonsense")) != nil {
		t.Fatal("bad lsblk output should give nothing")
	}
}

func TestISOFiles(t *testing.T) {
	root := t.TempDir()
	files := []string{
		"BasaltOS-0.4.0-installer.ISO",
		"linux/basaltos-0.4.0-installer.iso",
		"isos/linux/basaltos.iso",
		"a/b/c/basaltos-deep.iso",
		".Trashes/basaltos-old.iso",
		"ubuntu.iso",
		"basaltos-notes.txt",
	}
	for _, f := range files {
		p := filepath.Join(root, f)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(root, "ubuntu.iso"), filepath.Join(root, "basaltos-link.iso")); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, p := range isoFiles(root, 2) {
		rel, _ := filepath.Rel(root, p)
		got = append(got, rel)
	}
	want := []string{"BasaltOS-0.4.0-installer.ISO", "isos/linux/basaltos.iso", "linux/basaltos-0.4.0-installer.iso"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}
