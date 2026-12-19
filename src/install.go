package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
	"unicode/utf16"
)

// The installer. It boots from the USB stick, runs entirely in memory, and
// copies a finished system image onto a disk. It changes nothing until the
// person has picked a disk and typed a word to confirm.

const (
	mediaLabel = "BASALTOS"
	mediaDir   = "/run/media"
	dataLabel  = "basalt-data"
	minDiskMB  = 12 << 10
)

// Payload describes the system image on the USB stick.
type Payload struct {
	Version string `json:"version"`
	Size    int64  `json:"size"`
	SHA256  string `json:"sha256"`
	Image   string `json:"image,omitempty"` // an update staged on the box: the compressed image's file name
}

// ---- Disks ---------------------------------------------------------------

type blockDevice struct {
	Name      string        `json:"name"`
	Path      string        `json:"path"`
	Size      int64         `json:"size"`
	Model     string        `json:"model"`
	Serial    string        `json:"serial"`
	Transport string        `json:"tran"`
	Type      string        `json:"type"`
	ReadOnly  bool          `json:"ro"`
	Sector    int           `json:"log-sec"`
	Label     string        `json:"label"`
	PartLabel string        `json:"partlabel"`
	FS        string        `json:"fstype"`
	Children  []blockDevice `json:"children"`
}

func (d blockDevice) title() string {
	name := strings.TrimSpace(d.Model)
	if name == "" {
		name = "Disk " + d.Name
	}
	kind := map[string]string{"usb": "USB", "nvme": "NVMe", "sata": "SATA", "sas": "SAS"}[d.Transport]
	if kind != "" {
		name += " (" + kind + ")"
	}
	return name
}

// holds says in plain words what is on the disk now.
func (d blockDevice) holds() string {
	if d.hasBasalt() {
		return "BasaltOS, with its worlds"
	}
	var names []string
	seen := map[string]bool{}
	var walk func(l []blockDevice)
	walk = func(l []blockDevice) {
		for _, c := range l {
			n := map[string]string{"ntfs": "Windows", "BitLocker": "Windows (encrypted)", "apfs": "macOS", "hfsplus": "macOS", "ext4": "Linux", "btrfs": "Linux",
				"xfs": "Linux", "exfat": "exFAT", "crypto_LUKS": "Linux (encrypted)", "LVM2_member": "Linux", "zfs_member": "a ZFS pool", "linux_raid_member": "part of a RAID"}[c.FS]
			if n == "" && c.FS != "" && c.FS != "vfat" && c.FS != "swap" {
				n = c.FS
			}
			if n != "" && !seen[n] {
				seen[n] = true
				names = append(names, n)
			}
			walk(c.Children)
		}
	}
	walk(append([]blockDevice{{FS: d.FS}}, d.Children...))
	switch {
	case len(names) > 0:
		return strings.Join(names, ", ") + " files"
	case len(d.Children) > 0:
		return "partitions, but no files I recognize"
	}
	return "nothing"
}

func (d blockDevice) hasBasalt() bool {
	for _, c := range d.Children {
		if c.PartLabel == dataLabel {
			return true
		}
	}
	return false
}

// problem says why a disk can't be used, or "" if it can.
func (d blockDevice) problem() string {
	switch {
	case d.ReadOnly:
		return "write-protected"
	case d.Size>>20 < minDiskMB:
		return "too small, 12 GB is the minimum"
	case d.Sector != 512:
		return "uses 4K sectors, which isn't supported yet"
	}
	return ""
}

func listDisks(media string) ([]blockDevice, error) {
	out, err := exec.Command("lsblk", "--json", "--bytes", "--output", "NAME,PATH,SIZE,MODEL,SERIAL,TRAN,TYPE,RO,LOG-SEC,LABEL,PARTLABEL,FSTYPE").Output()
	if err != nil {
		return nil, errors.New("the disks could not be listed")
	}
	return parseDisks(out, media)
}

// parseDisks leaves out the stick the installer is running from.
func parseDisks(b []byte, media string) ([]blockDevice, error) {
	var l struct {
		Devices []blockDevice `json:"blockdevices"`
	}
	if err := json.Unmarshal(b, &l); err != nil {
		return nil, err
	}
	var out []blockDevice
	for _, d := range l.Devices {
		own := d.Path == media || d.Label == mediaLabel
		for _, c := range d.Children {
			own = own || c.Path == media || c.Label == mediaLabel
		}
		if d.Type == "disk" && !own && d.Size > 0 && !strings.HasPrefix(d.Name, "zram") {
			out = append(out, d)
		}
	}
	return out, nil
}

// ---- Partition table -----------------------------------------------------

type partition struct {
	start, size int64 // bytes
	uuid, label string
}

// gptSize is how much of a disk's start holds the whole partition table.
const gptSize = 34 * 512

// parseGPT reads the partitions from the start of a disk with 512-byte sectors.
func parseGPT(b []byte) ([]partition, error) {
	if len(b) < gptSize || string(b[512:520]) != "EFI PART" {
		return nil, errors.New("no partition table found")
	}
	h := b[512:]
	first, n, size := int64(binary.LittleEndian.Uint64(h[72:])), int(binary.LittleEndian.Uint32(h[80:])), int(binary.LittleEndian.Uint32(h[84:]))
	if first != 2 || size != 128 || n > 128 {
		return nil, errors.New("unusual partition table")
	}
	var out []partition
	for i := 0; i < n; i++ {
		e := b[1024+i*128:][:128]
		if bytes.Equal(e[:16], make([]byte, 16)) {
			continue
		}
		u := e[16:32]
		var name []uint16
		for j := 56; j < 128; j += 2 {
			c := binary.LittleEndian.Uint16(e[j:])
			if c == 0 {
				break
			}
			name = append(name, c)
		}
		from, to := int64(binary.LittleEndian.Uint64(e[32:])), int64(binary.LittleEndian.Uint64(e[40:]))
		out = append(out, partition{from * 512, (to - from + 1) * 512,
			fmt.Sprintf("%08x-%04x-%04x-%x-%x", binary.LittleEndian.Uint32(u), binary.LittleEndian.Uint16(u[4:]), binary.LittleEndian.Uint16(u[6:]), u[8:10], u[10:16]),
			string(utf16.Decode(name))})
	}
	return out, nil
}

// canUpdate checks that the new system fits exactly where the old one is, with
// the worlds behind it, so that updating can't touch them.
func canUpdate(disk, image []partition) error {
	if len(image) != 2 || len(disk) != 3 || disk[2].label != dataLabel {
		return errors.New("this disk is laid out differently, so it can't be updated in place")
	}
	for i := range image {
		if disk[i].start != image[i].start || disk[i].size != image[i].size {
			return errors.New("the new version is laid out differently, so it can't be updated in place")
		}
	}
	if end := image[1].start + image[1].size; disk[2].start < end {
		return errors.New("the worlds are not where they should be, so nothing was changed")
	}
	return nil
}

// ---- Writing -------------------------------------------------------------

// regionWriter writes only the parts of a stream that fall inside keep, at the
// same place on the disk, and remembers a checksum of exactly those bytes.
type regionWriter struct {
	disk io.WriterAt
	keep []partition
	pos  int64
	sum  hash.Hash
}

func (w *regionWriter) Write(b []byte) (int, error) {
	from, to := w.pos, w.pos+int64(len(b))
	for _, p := range w.keep {
		a, z := max(from, p.start), min(to, p.start+p.size)
		if a >= z {
			continue
		}
		part := b[a-from : z-from]
		if _, err := w.disk.WriteAt(part, a); err != nil {
			return 0, err
		}
		w.sum.Write(part)
	}
	w.pos = to
	return len(b), nil
}

// copyImage unpacks the image onto the disk and reads it back to make sure
// the disk really holds it. update leaves everything but the system alone.
func copyImage(src io.Reader, size int64, want string, disk *os.File, update bool, progress func(stage string, part float64)) error {
	img, err := startImage(src)
	if err != nil {
		return err
	}
	keep := []partition{{start: 0, size: size}}
	if update {
		if err := img.fitsOn(disk); err != nil {
			return err
		}
		keep = img.parts
	}
	if err := img.write(size, want, disk, keep, "Writing", progress); err != nil {
		return err
	}
	if update { // the boot files look the system up by this id
		if err := setPartitionIDs(disk, img.parts, 0, 1); err != nil {
			return err
		}
	}
	return disk.Sync()
}

// imageStream is a system image being read, with its partition table.
type imageStream struct {
	in    io.Reader
	whole hash.Hash
	head  []byte
	parts []partition
}

func startImage(src io.Reader) (*imageStream, error) {
	img := &imageStream{head: make([]byte, gptSize), whole: sha256.New()}
	img.in = io.TeeReader(src, img.whole)
	if _, err := io.ReadFull(img.in, img.head); err != nil {
		return nil, errors.New("the system image could not be read")
	}
	var err error
	if img.parts, err = parseGPT(img.head); err != nil {
		return nil, fmt.Errorf("the system image is damaged: %w", err)
	}
	return img, nil
}

// fitsOn checks the disk's BasaltOS can be updated in place with this image.
func (img *imageStream) fitsOn(disk io.ReaderAt) error {
	old := make([]byte, gptSize)
	if _, err := disk.ReadAt(old, 0); err != nil {
		return err
	}
	have, err := parseGPT(old)
	if err == nil {
		err = canUpdate(have, img.parts)
	}
	return err
}

// write copies the parts of the image inside keep to the disk, checks the
// whole image against its checksum, and reads keep back from the disk.
func (img *imageStream) write(size int64, want string, disk *os.File, keep []partition, stage string, progress func(stage string, part float64)) error {
	w := &regionWriter{disk: disk, keep: keep, sum: sha256.New()}
	if _, err := w.Write(img.head); err != nil {
		return writeError(err)
	}
	buf := make([]byte, 4<<20)
	for {
		n, err := io.ReadFull(img.in, buf)
		if _, werr := w.Write(buf[:n]); werr != nil {
			return writeError(werr)
		}
		progress(stage, float64(w.pos)/float64(size))
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			break
		}
		if err != nil {
			return errors.New("the system image could not be read")
		}
	}
	if w.pos != size || hex.EncodeToString(img.whole.Sum(nil)) != want {
		return errors.New("the system image is damaged. Repeat this with a good copy, because the disk is incomplete now")
	}
	progress("Finishing", 1)
	if err := disk.Sync(); err != nil {
		return writeError(err)
	}
	_ = ioctl(disk.Fd(), 0x1261, nil) // BLKFLSBUF: read back from the disk, not from memory

	check := sha256.New()
	var done, total int64
	for _, p := range keep {
		total += p.size
	}
	for _, p := range keep {
		for at := int64(0); at < p.size; {
			n, err := disk.ReadAt(buf[:min(int64(len(buf)), p.size-at)], p.start+at)
			if n == 0 && err != nil {
				return errors.New("the disk could not be read back. It may be failing")
			}
			check.Write(buf[:n])
			at += int64(n)
			done += int64(n)
			progress("Checking", float64(done)/float64(total))
		}
	}
	if !bytes.Equal(check.Sum(nil), w.sum.Sum(nil)) {
		return errors.New("the disk did not keep what was written to it. It may be failing")
	}
	return nil
}

// setPartitionIDs gives the disk's partitions the image's ids and names.
// The boot files look the system up by them. which counts from 0.
func setPartitionIDs(disk *os.File, parts []partition, which ...int) error {
	for _, i := range which {
		p, n := parts[i], fmt.Sprint(i+1)
		for _, a := range [][]string{{"--part-uuid", disk.Name(), n, p.uuid}, {"--part-label", disk.Name(), n, p.label}} {
			if out, err := exec.Command("sfdisk", append([]string{"--quiet", "--no-reread", "--no-tell-kernel"}, a...)...).CombinedOutput(); err != nil {
				return fmt.Errorf("the partition table could not be updated: %s", bytes.TrimSpace(out))
			}
		}
	}
	return disk.Sync()
}

func writeError(err error) error {
	return fmt.Errorf("writing to the disk failed, it may be faulty (%w)", err)
}

// openImage starts unpacking the system image from the stick.
func openImage() (io.Reader, func(), error) {
	return openImageFile(filepath.Join(mediaDir, "basaltos.raw.zst"))
}

func openImageFile(path string) (io.Reader, func(), error) {
	c := exec.Command("zstd", "-dcq", path)
	out, err := c.StdoutPipe()
	if err == nil {
		err = c.Start()
	}
	if err != nil {
		return nil, nil, err
	}
	return out, func() { _ = c.Process.Kill(); _ = c.Wait() }, nil
}

func checkImage(in io.Reader, p *Payload, progress func(float64)) error {
	h := sha256.New()
	n, err := io.Copy(h, io.TeeReader(in, &counter{total: p.Size, fn: func(done, total int64) { progress(float64(done) / float64(total)) }}))
	if err != nil || n != p.Size || hex.EncodeToString(h.Sum(nil)) != p.SHA256 {
		return errors.New("the USB stick is damaged, so nothing on the disk was changed. Make the stick again")
	}
	return nil
}

var bootEntry = regexp.MustCompile(`(?m)^Boot([0-9A-Fa-f]{4})[* ] BasaltOS(\s|$)`)

// addBootEntry puts BasaltOS first in the PC's own boot menu. Without it most
// PCs still find the system by themselves, so a failure is not serious.
func addBootEntry(disk string) error {
	out, err := exec.Command("efibootmgr").Output()
	if err != nil {
		return err
	}
	for _, m := range bootEntry.FindAllSubmatch(out, -1) {
		_ = exec.Command("efibootmgr", "--quiet", "--bootnum", string(m[1]), "--delete-bootnum").Run()
	}
	return exec.Command("efibootmgr", "--quiet", "--create", "--disk", disk, "--part", "1", "--label", "BasaltOS", "--loader", `\EFI\BOOT\BOOTX64.EFI`).Run()
}

// ---- Screens -------------------------------------------------------------

type installer struct {
	keys chan byte
}

func (s *installer) show(menu string, lines ...string) {
	const margin = "   "
	cols, rows := termSize()
	out := []string{""}
	for _, l := range wordmark {
		out = append(out, margin+cGold+l+cReset)
	}
	out = append(out, "")
	for _, l := range lines {
		out = append(out, margin+l)
	}
	fmt.Print(frame(out, menu, margin, cols, rows))
}

func (s *installer) key() byte {
	k, ok := <-s.keys
	if !ok {
		os.Exit(1)
	}
	return k
}

// word asks the person to type something, and reports whether they did.
func (s *installer) word(want string, lines ...string) bool {
	typed := ""
	for {
		s.show(cWhite+"Enter"+cReset+" Confirm    "+cWhite+"Esc"+cReset+" Go back", append(lines, "", "Type "+cBold+cWhite+want+cReset+" to go ahead:  "+cGold+typed+"_"+cReset)...)
		switch k := s.key(); {
		case k == 27:
			return false
		case k == '\r' || k == '\n':
			if strings.EqualFold(typed, want) {
				return true
			}
			typed = ""
		case k == 127 || k == 8:
			typed = typed[:max(0, len(typed)-1)]
		case k > 32 && k < 127 && len(typed) < 20:
			typed += string(rune(k))
		}
	}
}

func (s *installer) stuck(lines ...string) {
	s.show(cWhite+"R"+cReset+" Restart", lines...)
	for k := s.key(); k != 'r' && k != 'R'; k = s.key() {
	}
	reboot()
}

func runInstaller() error {
	if readLine("/usr/lib/basalt-installer") == "" {
		return errors.New("this only runs from the installer USB stick")
	}
	keys, restore, err := openScreen()
	if err != nil {
		return err
	}
	defer restore()
	s := &installer{keys}
	if bootedForUpdate() {
		s.show("", "Starting the update...")
		s.applyUpdate()
	}
	s.show("", "Starting the installer...")
	media, p, err := findMedia()
	if err != nil {
		s.stuck(cRed+"The installer can't find its own files."+cReset, "",
			"Write the ISO straight to the USB stick with balenaEtcher or Rufus in \"DD image\"",
			"mode. On a Ventoy stick, the ISO file's name must start with basaltos.")
	}
	for {
		d, update := s.pickDisk(media, p)
		s.install(d, update, p)
	}
}

func (s *installer) pickDisk(media string, p *Payload) (blockDevice, bool) {
	for {
		disks, err := listDisks(media)
		lines := []string{"Install BasaltOS " + p.Version, ""}
		if err != nil {
			lines = append(lines, cRed+cap1(err.Error())+cReset)
		} else if len(disks) == 0 {
			lines = append(lines, cRed+"No disk found."+cReset, "", "If this PC has one, look in its BIOS for a RAID or Intel RST setting, and", "change it to AHCI.")
		} else {
			lines = append(lines, "Which disk should it go on?", "")
		}
		for i, d := range disks {
			if i == 9 {
				break
			}
			lines = append(lines, fmt.Sprintf("%s%d%s  %s%s  %s", cBold+cWhite, i+1, cReset, cWhite+pad(d.title(), 44)+cReset, cReset, gb(int(d.Size>>20))))
			if why := d.problem(); why != "" {
				lines = append(lines, cRed+"   Can't be used: "+why+cReset, "")
			} else {
				lines = append(lines, cDim+"   Contains "+d.holds()+cReset, "")
			}
		}
		s.show(cWhite+"1-9"+cReset+" Choose a disk    "+cWhite+"L"+cReset+" Look again    "+cWhite+"R"+cReset+" Restart without installing", lines...)
		k := s.key()
		if k == 'r' || k == 'R' {
			reboot()
		}
		i := int(k) - '1'
		if i < 0 || i >= min(9, len(disks)) || disks[i].problem() != "" {
			continue
		}
		d := disks[i]
		name := cWhite + d.title() + ", " + gb(int(d.Size>>20)) + cReset
		if d.hasBasalt() {
			s.show(cWhite+"U"+cReset+" Update, keep the worlds    "+cWhite+"E"+cReset+" Erase and start over    "+cWhite+"Esc"+cReset+" Go back",
				name, "", "This disk already has BasaltOS on it.", "",
				cWhite+"Update"+cReset+" replaces the system with version "+p.Version+". Servers, worlds, settings and",
				"your password stay as they are.", "",
				cWhite+"Erase"+cReset+" deletes all of it and installs from scratch.")
			switch k := s.key(); k {
			case 'u', 'U':
				if s.word("update", name, "", "The system will be replaced. The worlds are not touched, but a copy of", "anything you can't lose is always wise.") {
					return d, true
				}
				continue
			case 'e', 'E':
			default:
				continue
			}
		}
		warning := []string{name, "", cRed + "Everything on this disk will be deleted." + cReset, "It contains " + d.holds() + ". There is no way to get it back."}
		if d.holds() == "nothing" {
			warning = []string{name, "", "This disk looks empty. Anything that is on it will be deleted."}
		}
		if s.word("erase", warning...) {
			return d, false
		}
	}
}

func cap1(s string) string { return strings.ToUpper(s[:1]) + s[1:] }

func (s *installer) install(d blockDevice, update bool, p *Payload) {
	title := "Installing BasaltOS " + p.Version + " on " + d.title()
	if update {
		title = "Updating " + d.title() + " to BasaltOS " + p.Version
	}
	last := time.Time{}
	progress := func(stage string, part float64) {
		if time.Since(last) < 200*time.Millisecond && part < 1 {
			return
		}
		last = time.Now()
		cols, _ := termSize()
		s.show("Don't turn the PC off.", title, "", fmt.Sprintf("%s  %s  %3.0f%%", pad(stage, 9), meter(int(part*1000), 1000, min(50, cols-30)), part*100))
	}
	progress("Writing", 0)
	err := func() error {
		// Exclusive: refused if anything on this disk is in use.
		disk, err := os.OpenFile(d.Path, os.O_RDWR|syscall.O_EXCL, 0)
		if err != nil {
			return errors.New("the disk is in use or can't be opened")
		}
		defer disk.Close()
		// A stick that went bad should be noticed while the disk is still whole.
		in, stop, err := openImage()
		if err != nil {
			return err
		}
		err = checkImage(in, p, func(part float64) { progress("Reading", part) })
		stop()
		if err != nil {
			return err
		}
		if in, stop, err = openImage(); err != nil {
			return err
		}
		defer stop()
		return copyImage(in, p.Size, p.SHA256, disk, update, progress)
	}()
	// Throw away keys pressed while it was working.
	for empty := false; !empty; {
		select {
		case <-s.keys:
		default:
			empty = true
		}
	}
	if err != nil {
		s.show(cWhite+"Enter"+cReset+" Go back", title, "", cRed+"This did not work: "+err.Error()+"."+cReset)
		for k := s.key(); k != '\r' && k != '\n'; k = s.key() {
		}
		return
	}
	lines := []string{cTeal + map[bool]string{true: "Updated.", false: "Installed."}[update] + cReset, "",
		"Take the USB stick out, then press Enter. The PC restarts into BasaltOS, and",
		"its screen shows the address to open in your browser."}
	if addBootEntry(d.Path) != nil {
		lines = append(lines, "", cDim+"If it starts something else instead, choose this disk in the PC's boot menu."+cReset)
	}
	s.show(cWhite+"Enter"+cReset+" Restart", lines...)
	for k := s.key(); k != '\r' && k != '\n'; k = s.key() {
	}
	reboot()
}
