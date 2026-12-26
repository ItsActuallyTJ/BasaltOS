package main

import (
	"encoding/binary"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
)

type Hardware struct {
	Machine    string        `json:"machine"`
	Board      string        `json:"board"`
	Firmware   string        `json:"firmware"`
	Virtual    bool          `json:"virtual"`
	CPU        string        `json:"cpu"`
	Cores      int           `json:"cores"`
	Threads    int           `json:"threads"`
	MHz        int           `json:"mhz"`
	Memory     []MemoryStick `json:"memory"`
	Disks      []Disk        `json:"disks"`
	Networks   []Network     `json:"networks"`
	Temps      []Temp        `json:"temps"`
	Kernel     string        `json:"kernel"`
	JavaMajors []int         `json:"java"`
}

type MemoryStick struct {
	Slot   string `json:"slot"`
	SizeMB int    `json:"sizeMB"`
	Type   string `json:"type"`
	Speed  int    `json:"speed"` // MT/s
	Maker  string `json:"maker"`
}

type Disk struct {
	Name   string `json:"name"`
	Model  string `json:"model"`
	SizeMB int    `json:"sizeMB"`
	Kind   string `json:"kind"`
}

type Network struct {
	Name      string   `json:"name"`
	Up        bool     `json:"up"`
	Speed     int      `json:"speed"` // Mbit/s
	Wireless  bool     `json:"wireless"`
	MAC       string   `json:"mac"`
	Addresses []string `json:"addresses"`
}

type Temp struct {
	Name    string  `json:"name"`
	Celsius float64 `json:"celsius"`
}

func readLine(p ...string) string {
	b, _ := os.ReadFile(filepath.Join(p...))
	return strings.TrimSpace(string(b))
}

// Boards that were never filled in by their maker report text like this.
func realText(s string) string {
	switch l := strings.ToLower(s); {
	case strings.Contains(l, "to be filled"), strings.Contains(l, "default string"), l == "not specified", l == "unknown", l == "system product name", l == "system manufacturer", l == "none":
		return ""
	}
	return s
}

func dmi(names ...string) string {
	var out []string
	for _, n := range names {
		if s := realText(readLine("/sys/class/dmi/id", n)); s != "" {
			out = append(out, s)
		}
	}
	return strings.Join(out, " ")
}

func hardware(m *Manager) Hardware {
	h := Hardware{Machine: dmi("sys_vendor", "product_name"), Board: dmi("board_vendor", "board_name"),
		Firmware: dmi("bios_vendor", "bios_version", "bios_date"), Threads: runtime.NumCPU(),
		Memory: memorySticks(), Disks: []Disk{}, Networks: []Network{}, Temps: temps(), JavaMajors: []int{}}
	cores := map[string]bool{}
	var phys string
	b, _ := os.ReadFile("/proc/cpuinfo")
	for _, line := range strings.Split(string(b), "\n") {
		k, v, _ := strings.Cut(line, ":")
		v = strings.TrimSpace(v)
		switch strings.TrimSpace(k) {
		case "model name":
			h.CPU = strings.Join(strings.Fields(strings.NewReplacer("(R)", "", "(TM)", "", "(tm)", "").Replace(v)), " ")
		case "physical id":
			phys = v
		case "core id":
			cores[phys+"/"+v] = true
		case "cpu MHz":
			if f, _ := strconv.ParseFloat(v, 64); int(f) > h.MHz {
				h.MHz = int(f)
			}
		case "flags":
			h.Virtual = strings.Contains(" "+v+" ", " hypervisor ")
		}
	}
	h.Cores = max(1, len(cores))
	if f, err := strconv.Atoi(readLine("/sys/devices/system/cpu/cpu0/cpufreq/cpuinfo_max_freq")); err == nil {
		h.MHz = f / 1000
	}
	disks, _ := os.ReadDir("/sys/block")
	for _, d := range disks {
		if !physicalDisk(d.Name()) {
			continue
		}
		p := filepath.Join("/sys/block", d.Name())
		n, _ := strconv.Atoi(readLine(p, "size"))
		kind := "SSD"
		switch {
		case strings.HasPrefix(d.Name(), "nvme"):
			kind = "NVMe SSD"
		case strings.HasPrefix(d.Name(), "vd"):
			kind = "Virtual disk"
		case readLine(p, "queue/rotational") == "1":
			kind = "Hard disk"
		}
		if n > 0 {
			h.Disks = append(h.Disks, Disk{d.Name(), realText(readLine(p, "device/model")), n / 2048, kind})
		}
	}
	ifs, _ := net.Interfaces()
	for _, i := range ifs {
		if !physicalNet(i.Name) {
			continue
		}
		n := Network{Name: i.Name, MAC: i.HardwareAddr.String(), Up: readLine("/sys/class/net", i.Name, "carrier") == "1", Addresses: []string{}}
		_, err := os.Stat(filepath.Join("/sys/class/net", i.Name, "wireless"))
		n.Wireless = err == nil
		if s, _ := strconv.Atoi(readLine("/sys/class/net", i.Name, "speed")); s > 0 {
			n.Speed = s
		}
		as, _ := i.Addrs()
		for _, a := range as {
			if ip, ok := a.(*net.IPNet); ok && ip.IP.IsGlobalUnicast() {
				n.Addresses = append(n.Addresses, ip.IP.String())
			}
		}
		h.Networks = append(h.Networks, n)
	}
	var u syscall.Utsname
	if syscall.Uname(&u) == nil {
		for _, c := range u.Release {
			if c == 0 {
				break
			}
			h.Kernel += string(rune(c))
		}
	}
	for v := range m.javaList() {
		h.JavaMajors = append(h.JavaMajors, v)
	}
	sort.Ints(h.JavaMajors)
	return h
}

func temps() []Temp {
	out := []Temp{}
	names := map[string]string{"coretemp": "Processor", "k10temp": "Processor", "zenpower": "Processor", "cpu_thermal": "Processor", "nvme": "NVMe SSD", "drivetemp": "Disk"}
	mons, _ := filepath.Glob("/sys/class/hwmon/hwmon*")
	for _, p := range mons {
		name := names[readLine(p, "name")]
		if name == "" {
			continue
		}
		// The first sensor is the one for the whole part.
		if t, err := strconv.Atoi(readLine(p, "temp1_input")); err == nil && t > 0 {
			out = append(out, Temp{name, float64(t/100) / 10})
		}
	}
	return out
}

// memorySticks reads the table in which the firmware lists its memory slots.
func memorySticks() []MemoryStick {
	b, _ := os.ReadFile("/sys/firmware/dmi/tables/DMI")
	return parseMemory(b)
}

func parseMemory(b []byte) []MemoryStick {
	types := map[byte]string{0x18: "DDR3", 0x1a: "DDR4", 0x1d: "LPDDR3", 0x1e: "LPDDR4", 0x22: "DDR5", 0x23: "LPDDR5"}
	out := []MemoryStick{}
	for len(b) >= 4 {
		kind, n := b[0], int(b[1])
		if n < 4 || n > len(b) {
			break
		}
		d := b[:n]
		// Each entry is followed by its texts, and ends with an empty one.
		rest := b[n:]
		var texts []string
		for len(rest) > 0 && rest[0] != 0 {
			i := 0
			for i < len(rest) && rest[i] != 0 {
				i++
			}
			texts = append(texts, strings.TrimSpace(string(rest[:i])))
			rest = rest[min(i+1, len(rest)):]
		}
		if len(texts) == 0 {
			rest = rest[min(1, len(rest)):]
		}
		b = rest[min(1, len(rest)):]
		if kind != 17 || n < 0x15 {
			continue
		}
		text := func(i byte) string {
			if i == 0 || int(i) > len(texts) {
				return ""
			}
			return realText(texts[i-1])
		}
		size := int(binary.LittleEndian.Uint16(d[0x0c:]))
		switch {
		case size == 0 || size == 0xffff:
			continue // an empty slot
		case size == 0x7fff && n >= 0x20:
			size = int(binary.LittleEndian.Uint32(d[0x1c:]) & 0x7fffffff)
		case size&0x8000 != 0:
			size = (size & 0x7fff) / 1024
		}
		s := MemoryStick{Slot: text(d[0x10]), SizeMB: size, Type: types[d[0x12]]}
		if n >= 0x18 {
			s.Speed, s.Maker = int(binary.LittleEndian.Uint16(d[0x15:])), text(d[0x17])
		}
		if n >= 0x22 { // the speed it runs at, not only what it is rated for
			if v := int(binary.LittleEndian.Uint16(d[0x20:])); v > 0 && v != 0xffff {
				s.Speed = v
			}
		}
		out = append(out, s)
	}
	return out
}
