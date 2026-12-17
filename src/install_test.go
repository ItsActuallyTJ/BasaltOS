package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// fakeGPT builds the start of a disk. Parts are start and size in sectors.
func fakeGPT(parts ...[2]int) []byte {
	b := make([]byte, gptSize)
	copy(b[512:], "EFI PART")
	binary.LittleEndian.PutUint64(b[512+72:], 2)
	binary.LittleEndian.PutUint32(b[512+80:], 128)
	binary.LittleEndian.PutUint32(b[512+84:], 128)
	names := []string{"esp", "basalt-root", dataLabel}
	for i, p := range parts {
		e := b[1024+i*128:]
		e[0], e[16] = 1, byte(i+1)
		binary.LittleEndian.PutUint64(e[32:], uint64(p[0]))
		binary.LittleEndian.PutUint64(e[40:], uint64(p[0]+p[1]-1))
		for j, c := range names[i] {
			e[56+2*j] = byte(c)
		}
	}
	return b
}

func diskFile(t *testing.T, size int, fill byte, head []byte) *os.File {
	t.Helper()
	f, err := os.Create(filepath.Join(t.TempDir(), "disk"))
	if err != nil {
		t.Fatal(err)
	}
	f.Write(bytes.Repeat([]byte{fill}, size))
	f.WriteAt(head, 0)
	t.Cleanup(func() { f.Close() })
	return f
}

func TestInstallWritesWholeImage(t *testing.T) {
	img := append(fakeGPT([2]int{64, 64}, [2]int{128, 128}), bytes.Repeat([]byte{7}, 256*512-gptSize)...)
	sum := sha256.Sum256(img)
	d := diskFile(t, len(img)*2, 9, nil)
	if err := copyImage(bytes.NewReader(img), int64(len(img)), hex.EncodeToString(sum[:]), d, false, func(string, float64) {}); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(d.Name())
	if !bytes.Equal(got[:len(img)], img) {
		t.Error("the disk does not hold the image")
	}
	if err := copyImage(bytes.NewReader(img), int64(len(img)), strings.Repeat("0", 64), d, false, func(string, float64) {}); err == nil {
		t.Error("a damaged image was accepted")
	}
	if err := copyImage(bytes.NewReader(img[:len(img)-512]), int64(len(img)), hex.EncodeToString(sum[:]), d, false, func(string, float64) {}); err == nil {
		t.Error("a cut-off image was accepted")
	}
}

func TestUpdateNeverTouchesWorlds(t *testing.T) {
	img := append(fakeGPT([2]int{64, 64}, [2]int{128, 128}), bytes.Repeat([]byte{7}, 256*512-gptSize)...)
	sum := sha256.Sum256(img)
	// Layouts that do not match must be refused before a single byte changes.
	for name, head := range map[string][]byte{"empty disk": nil, "no worlds": fakeGPT([2]int{64, 64}, [2]int{128, 128}),
		"other sizes": fakeGPT([2]int{64, 64}, [2]int{128, 100}, [2]int{300, 200}), "overlap": fakeGPT([2]int{64, 64}, [2]int{128, 128}, [2]int{200, 200})} {
		d := diskFile(t, 512*512, 9, head)
		before, _ := os.ReadFile(d.Name())
		if err := copyImage(bytes.NewReader(img), int64(len(img)), hex.EncodeToString(sum[:]), d, true, func(string, float64) {}); err == nil {
			t.Errorf("%s: accepted", name)
		}
		if after, _ := os.ReadFile(d.Name()); !bytes.Equal(before, after) {
			t.Errorf("%s: the disk was changed", name)
		}
	}
	w := &regionWriter{disk: diskFile(t, 512*512, 9, nil), keep: []partition{{start: 100, size: 50}, {start: 200, size: 7}}, sum: sha256.New()}
	for _, n := range []int{1, 98, 3, 60, 300} { // pieces that straddle every edge
		io.CopyN(w, zeros{}, int64(n))
	}
	b, _ := os.ReadFile(w.disk.(*os.File).Name())
	for i, c := range b {
		in := i >= 100 && i < 150 || i >= 200 && i < 207
		if in != (c == 0) {
			t.Fatalf("byte %d is %d", i, c)
		}
	}
}

type zeros struct{}

func (zeros) Read(b []byte) (int, error) { clear(b); return len(b), nil }

// The reader must agree with the tool everyone else uses.
func TestParseGPTMatchesSfdisk(t *testing.T) {
	if _, err := exec.LookPath("sfdisk"); err != nil || testing.Short() {
		t.Skip("needs sfdisk")
	}
	p := filepath.Join(t.TempDir(), "d")
	os.WriteFile(p, make([]byte, 8<<20), 0o600)
	c := exec.Command("sfdisk", "--quiet", p)
	c.Stdin = strings.NewReader("label: gpt\nstart=2048, size=1024, uuid=01234567-89AB-CDEF-0123-456789ABCDEF, name=basalt-root\n")
	if out, err := c.CombinedOutput(); err != nil {
		t.Fatal(string(out))
	}
	b, _ := os.ReadFile(p)
	l, err := parseGPT(b)
	if err != nil || len(l) != 1 || l[0] != (partition{2048 * 512, 1024 * 512, "01234567-89ab-cdef-0123-456789abcdef", "basalt-root"}) {
		t.Errorf("%+v %v", l, err)
	}
}

func TestDiskList(t *testing.T) {
	js := `{"blockdevices":[
	{"name":"sda","path":"/dev/sda","size":500107862016,"model":"Samsung SSD 860","tran":"sata","type":"disk","ro":false,"log-sec":512,"children":[{"name":"sda1","fstype":"vfat"},{"name":"sda2","fstype":"ntfs"}]},
	{"name":"sdb","path":"/dev/sdb","size":31000000000,"model":"USB DISK","tran":"usb","type":"disk","ro":false,"log-sec":512,"label":"BASALTOS","children":[{"name":"sdb1","path":"/dev/sdb1","label":"BASALTOS"}]},
	{"name":"sr0","path":"/dev/sr0","size":1073741312,"type":"rom","log-sec":2048},{"name":"loop0","path":"/dev/loop0","size":99,"type":"loop","log-sec":512},
	{"name":"nvme0n1","path":"/dev/nvme0n1","size":64000000000,"type":"disk","tran":"nvme","log-sec":512,"children":[{"name":"p1","partlabel":"esp"},{"name":"p3","partlabel":"basalt-data"}]},
	{"name":"nvme1n1","path":"/dev/nvme1n1","size":64000000000,"type":"disk","log-sec":4096},{"name":"sdc","path":"/dev/sdc","size":4000000000,"type":"disk","log-sec":512}]}`
	l, err := parseDisks([]byte(js), "/dev/sdb")
	if err != nil || len(l) != 4 {
		t.Fatalf("%d disks, %v", len(l), err)
	}
	if l[0].hasBasalt() || l[0].holds() != "Windows files" || l[0].problem() != "" {
		t.Error(l[0].holds(), l[0].problem())
	}
	if !l[1].hasBasalt() || l[2].problem() == "" || l[3].problem() == "" {
		t.Error("wrong verdict on the other disks")
	}
}

func TestBootEntryPattern(t *testing.T) {
	m := bootEntry.FindAllStringSubmatch("BootOrder: 0001,0003\nBoot0001* Windows Boot Manager\tHD(1)\nBoot0003* BasaltOS\tHD(1)\nBoot000A  BasaltOS\nBoot0004* BasaltOSX\n", -1)
	if len(m) != 2 || m[0][1] != "0003" || m[1][1] != "000A" {
		t.Error(m)
	}
}
