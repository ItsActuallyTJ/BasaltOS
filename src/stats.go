package main

import (
	"context"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	sampleEvery = 2 * time.Second
	samplesKept = 300 // ten minutes
)

// Series is the recent past, oldest first, one value every sampleEvery.
type Series struct {
	CPU     []float64 `json:"cpu"`     // percent of the whole machine
	Memory  []float64 `json:"memory"`  // MB
	NetIn   []float64 `json:"netIn"`   // KB per second
	NetOut  []float64 `json:"netOut"`  //
	DiskIn  []float64 `json:"diskIn"`  // read, KB per second
	DiskOut []float64 `json:"diskOut"` // written
}

type ServerSeries struct {
	CPU    []float64 `json:"cpu"`
	Memory []float64 `json:"memory"`
}

func push(s *[]float64, v float64) {
	*s = append(*s, math.Round(v*10)/10)
	if len(*s) > samplesKept {
		*s = append([]float64(nil), (*s)[len(*s)-samplesKept:]...)
	}
}

type Sampler struct {
	mu      sync.Mutex
	last    counters
	box     Series
	cores   []float64
	load    [3]float64
	servers map[string]*serverSample
}

type serverSample struct {
	pid   int
	ticks uint64
	s     ServerSeries
}

type counters struct {
	at                             time.Time
	cores                          [][2]uint64 // busy, total
	netIn, netOut, diskIn, diskOut uint64
}

func readCounters() counters {
	c := counters{at: time.Now()}
	b, _ := os.ReadFile("/proc/stat")
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) < 9 || !strings.HasPrefix(f[0], "cpu") {
			continue
		}
		var total, idle uint64
		for i := 1; i <= 8; i++ { // later columns are already counted in user time
			v, _ := strconv.ParseUint(f[i], 10, 64)
			total += v
			if i == 4 || i == 5 {
				idle += v
			}
		}
		c.cores = append(c.cores, [2]uint64{total - idle, total}) // [0] is all of them
	}
	b, _ = os.ReadFile("/proc/net/dev")
	for _, line := range strings.Split(string(b), "\n") {
		name, rest, ok := strings.Cut(line, ":")
		f := strings.Fields(rest)
		if !ok || len(f) < 9 || !physicalNet(strings.TrimSpace(name)) {
			continue
		}
		in, _ := strconv.ParseUint(f[0], 10, 64)
		out, _ := strconv.ParseUint(f[8], 10, 64)
		c.netIn += in
		c.netOut += out
	}
	b, _ = os.ReadFile("/proc/diskstats")
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) < 10 || !physicalDisk(f[2]) {
			continue
		}
		in, _ := strconv.ParseUint(f[5], 10, 64)
		out, _ := strconv.ParseUint(f[9], 10, 64)
		c.diskIn += in * 512
		c.diskOut += out * 512
	}
	return c
}

func physicalNet(name string) bool {
	_, err := os.Stat(filepath.Join("/sys/class/net", name, "device"))
	return err == nil
}

func physicalDisk(name string) bool {
	_, err := os.Stat(filepath.Join("/sys/block", name, "device"))
	return err == nil && !strings.HasPrefix(name, "sr")
}

func percentBusy(now, before [2]uint64) float64 {
	if now[1] <= before[1] || now[0] < before[0] {
		return 0
	}
	return float64(now[0]-before[0]) * 100 / float64(now[1]-before[1])
}

func (s *Sampler) run(ctx context.Context, m *Manager) {
	s.mu.Lock()
	s.last = readCounters()
	s.mu.Unlock()
	t := time.NewTicker(sampleEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.sample(m.pids())
		}
	}
}

func (s *Sampler) sample(pids map[string]int) {
	now, mem := readCounters(), meminfo()
	s.mu.Lock()
	defer s.mu.Unlock()
	secs := now.at.Sub(s.last.at).Seconds()
	rate := func(a, b uint64) float64 {
		if a < b || secs <= 0 {
			return 0
		}
		return float64(a-b) / secs / 1024
	}
	var allTicks uint64
	if len(now.cores) > 0 && len(now.cores) == len(s.last.cores) {
		push(&s.box.CPU, percentBusy(now.cores[0], s.last.cores[0]))
		allTicks = now.cores[0][1] - s.last.cores[0][1]
		s.cores = s.cores[:0]
		for i := 1; i < len(now.cores); i++ {
			s.cores = append(s.cores, math.Round(percentBusy(now.cores[i], s.last.cores[i])))
		}
	}
	push(&s.box.Memory, float64(mem["MemTotal"]-mem["MemAvailable"]))
	push(&s.box.NetIn, rate(now.netIn, s.last.netIn))
	push(&s.box.NetOut, rate(now.netOut, s.last.netOut))
	push(&s.box.DiskIn, rate(now.diskIn, s.last.diskIn))
	push(&s.box.DiskOut, rate(now.diskOut, s.last.diskOut))
	s.last = now
	if b, err := os.ReadFile("/proc/loadavg"); err == nil {
		for i, f := range strings.Fields(string(b)) {
			if i < 3 {
				s.load[i], _ = strconv.ParseFloat(f, 64)
			}
		}
	}
	if s.servers == nil {
		s.servers = map[string]*serverSample{}
	}
	for id := range s.servers {
		if pids[id] == 0 {
			delete(s.servers, id)
		}
	}
	for id, pid := range pids {
		ticks, rss, ok := processUse(pid)
		if !ok {
			continue
		}
		p := s.servers[id]
		if p == nil || p.pid != pid {
			s.servers[id] = &serverSample{pid: pid, ticks: ticks}
			continue
		}
		if allTicks > 0 && ticks >= p.ticks {
			push(&p.s.CPU, math.Min(100, float64(ticks-p.ticks)*100/float64(allTicks)))
			push(&p.s.Memory, rss)
		}
		p.ticks = ticks
	}
}

// processUse returns processor time used so far and memory held now.
func processUse(pid int) (ticks uint64, rssMB float64, ok bool) {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return 0, 0, false
	}
	// The name in brackets may hold spaces, so start after the last bracket.
	f := strings.Fields(string(b)[strings.LastIndexByte(string(b), ')')+1:])
	if len(f) < 22 {
		return 0, 0, false
	}
	user, _ := strconv.ParseUint(f[11], 10, 64)
	sys, _ := strconv.ParseUint(f[12], 10, 64)
	pages, _ := strconv.ParseUint(f[21], 10, 64)
	return user + sys, float64(pages) * float64(os.Getpagesize()) / (1 << 20), true
}

func copySeries(s []float64) []float64 { return append([]float64{}, s...) }

func (s *Sampler) machine() (Series, []float64, [3]float64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b := s.box
	return Series{copySeries(b.CPU), copySeries(b.Memory), copySeries(b.NetIn), copySeries(b.NetOut), copySeries(b.DiskIn), copySeries(b.DiskOut)},
		copySeries(s.cores), s.load
}

func (s *Sampler) server(id string) ServerSeries {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p := s.servers[id]; p != nil {
		return ServerSeries{copySeries(p.s.CPU), copySeries(p.s.Memory)}
	}
	return ServerSeries{[]float64{}, []float64{}}
}

// pids finds the Java process of every server that is up.
func (m *Manager) pids() map[string]int {
	m.mu.Lock()
	live := make([]*Live, 0, len(m.live))
	for _, l := range m.live {
		live = append(live, l)
	}
	m.mu.Unlock()
	out := map[string]int{}
	for _, l := range live {
		l.mu.Lock()
		up, pid, cmd := l.status.alive(), l.pid, l.cmd
		l.mu.Unlock()
		if !up || cmd == nil {
			continue
		}
		if pid == 0 {
			if pid = mainPID(m.cfg, l.id, cmd); pid == 0 {
				continue
			}
			l.mu.Lock()
			if l.cmd == cmd {
				l.pid = pid
			}
			l.mu.Unlock()
		}
		out[l.id] = pid
	}
	return out
}

func mainPID(cfg Config, id string, cmd *exec.Cmd) int {
	if cfg.Dev {
		return cmd.Process.Pid
	}
	b, _ := exec.Command("systemctl", "show", "--property=MainPID", "--value", unitName(id)).Output()
	pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	return pid
}

// ---- Tick speed ----------------------------------------------------------

// The game runs 20 ticks a second. How long each one takes is the best single
// measure of lag, and since 1.20.3 every kind of server can report it. We ask
// only while someone is looking, and keep the answers out of the console.

type TickStats struct {
	TPS    float64   `json:"tps"`
	Millis float64   `json:"millis"` // average time per tick
	P95    float64   `json:"p95"`
	State  string    `json:"state"` // running, lagging, frozen, sprinting
	At     time.Time `json:"-"`
}

const tickEvery = 10 * time.Second

func supportsTick(v string) bool {
	var n [3]int
	for i, p := range strings.Split(v, ".") {
		if i < 3 {
			n[i], _ = strconv.Atoi(p)
		}
	}
	return n[0] > 1 || n[1] > 20 || n[1] == 20 && n[2] >= 3
}

func (l *Live) askTick(version string) *TickStats {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.status != Running || !supportsTick(version) {
		return nil
	}
	if time.Since(l.tickAsked) > tickEvery {
		l.tickAsked = time.Now()
		stdin := l.stdin
		go func() { _, _ = io.WriteString(stdin, "tick query\n") }()
	}
	if l.tick == nil || time.Since(l.tick.At) > 3*tickEvery {
		return nil
	}
	t := *l.tick
	return &t
}

var (
	tickRate  = regexp.MustCompile(`Target tick rate: ([\d.,]+) per second`)
	tickTime  = regexp.MustCompile(`Average time per tick: ([\d.,]+)\s*ms`)
	tickP95   = regexp.MustCompile(`Percentiles: P50: [\d.,]+\s*ms,? P95: ([\d.,]+)\s*ms`)
	tickState = regexp.MustCompile(`The game is (running normally|running, but can't keep up|frozen|sprinting)`)
)

func number(s string) float64 {
	v, _ := strconv.ParseFloat(strings.ReplaceAll(s, ",", "."), 64)
	return v
}

// takeTick picks the answer to askTick out of the server's output. It reports
// whether the line was part of it and should not be shown.
func (l *Live) takeTick(line string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if time.Since(l.tickAsked) > 8*time.Second {
		return false
	}
	hit := false
	t := TickStats{State: "running", TPS: 20}
	if l.tickNext != nil {
		t = *l.tickNext
	}
	if m := tickState.FindStringSubmatch(line); m != nil {
		hit = true
		t.State = map[string]string{"running normally": "running", "frozen": "frozen", "sprinting": "sprinting"}[m[1]]
		if t.State == "" {
			t.State = "lagging"
		}
	}
	if m := tickRate.FindStringSubmatch(line); m != nil {
		hit, t.TPS = true, number(m[1])
	}
	if m := tickTime.FindStringSubmatch(line); m != nil {
		hit, t.Millis = true, number(m[1])
		if t.Millis > 0 {
			t.TPS = math.Round(math.Min(t.TPS, 1000/t.Millis)*10) / 10
		}
	}
	if m := tickP95.FindStringSubmatch(line); m != nil {
		hit, t.P95 = true, number(m[1])
	}
	if !hit {
		return false
	}
	l.tickNext = &t
	if t.P95 > 0 { // the last line of the answer
		t.At = time.Now()
		l.tick, l.tickNext = &t, nil
	}
	return true
}
