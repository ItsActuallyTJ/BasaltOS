package main

import (
	"net"
	"os"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
)

type SystemView struct {
	Version       string   `json:"version"`
	Hostname      string   `json:"hostname"`
	Addresses     []string `json:"addresses"`
	Address       string   `json:"address"`           // set when Addresses do not work from outside
	TLSPort       int      `json:"tlsPort,omitempty"` // the web page over HTTPS, when it is
	BehindNAT     bool     `json:"behindNAT"`
	FirewallDown  bool     `json:"firewallDown"`
	Wifi          bool     `json:"wifi"` // has a Wi-Fi adapter
	UptimeSeconds int      `json:"uptimeSeconds"`
	CPUPercent    int      `json:"cpuPercent"`
	Cores         int      `json:"cores"`
	MemTotalMB    int      `json:"memTotalMB"`
	MemUsedMB     int      `json:"memUsedMB"`
	ReserveMB     int      `json:"reserveMB"`
	MinHeapMB     int      `json:"minHeapMB"`
	MaxHeapMB     int      `json:"maxHeapMB"`
	DiskTotalMB   int      `json:"diskTotalMB"`
	DiskFreeMB    int      `json:"diskFreeMB"`
}

func meminfo() map[string]int {
	out := map[string]int{}
	b, _ := os.ReadFile("/proc/meminfo")
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) >= 2 {
			kb, _ := strconv.Atoi(f[1])
			out[strings.TrimSuffix(f[0], ":")] = kb / 1024
		}
	}
	return out
}

func totalMemoryMB() int { return meminfo()["MemTotal"] }

// addresses lists the IPs other machines can use, IPv4 first.
func addresses() []string {
	var out []string
	ifs, _ := net.Interfaces()
	for _, i := range ifs {
		if i.Flags&net.FlagUp == 0 || i.Flags&net.FlagLoopback != 0 {
			continue
		}
		as, _ := i.Addrs()
		for _, a := range as {
			if n, ok := a.(*net.IPNet); ok && n.IP.IsGlobalUnicast() {
				out = append(out, n.IP.String())
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return !strings.Contains(out[i], ":") && strings.Contains(out[j], ":") })
	return out
}

// shownAddress is the address to print on the attached screen, when it is not
// simply this machine's own. Inside a virtual machine with private networking
// only the host knows it, so scripts/run-vm.sh passes it in.
func shownAddress() string {
	a := os.Getenv("BASALT_ADDRESS")
	if d := os.Getenv("CREDENTIALS_DIRECTORY"); d != "" && a == "" {
		a = readLine(d, "basalt.address")
	}
	if h, p, err := net.SplitHostPort(a); err != nil || h == "" || p == "" || len(a) > 100 || cleanLine(a) != a {
		return ""
	}
	return a
}

// behindNAT spots QEMU's private network, whose addresses nobody else can use.
func behindNAT(addrs []string) bool {
	return len(addrs) > 0 && addrs[0] == "10.0.2.15" && strings.Contains(readLine("/proc/net/route"), "0202000A")
}

func systemView(cfg Config) SystemView {
	mem := meminfo()
	host, _ := os.Hostname()
	v := SystemView{Version: version, Hostname: host, Addresses: addresses(), Cores: runtime.NumCPU(),
		MemTotalMB: mem["MemTotal"], MemUsedMB: mem["MemTotal"] - mem["MemAvailable"], ReserveMB: systemReserve,
		MinHeapMB: minMemoryMB, MaxHeapMB: maxHeapMB(mem["MemTotal"] - systemReserve)}
	v.Address = shownAddress()
	v.Wifi = !cfg.Dev && hasWifi()
	v.BehindNAT = v.Address == "" && behindNAT(v.Addresses)
	if b, err := os.ReadFile("/proc/uptime"); err == nil {
		f, _, _ := strings.Cut(string(b), ".")
		v.UptimeSeconds, _ = strconv.Atoi(f)
	}
	var fs syscall.Statfs_t
	if syscall.Statfs(cfg.DataDir, &fs) == nil {
		v.DiskTotalMB = int(fs.Blocks * uint64(fs.Bsize) >> 20)
		v.DiskFreeMB = int(fs.Bavail * uint64(fs.Bsize) >> 20)
	}
	return v
}
