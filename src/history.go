package main

// History keeps each server's numbers for the last week, so the Performance
// tab can show more than the last ten minutes: processor, memory, players
// and tick speed, five minutes to a point. It is saved every few minutes, so
// a restart of the machine loses little. Stopped servers have gaps.

import (
	"context"
	"encoding/json"
	"log"
	"math"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const (
	historyStep  = 5 * time.Minute
	historyKeep  = 8 * 24 * time.Hour // a week, and a day to spare
	historyEvery = 30 * time.Second
	historySave  = 10 * time.Minute
	historyMax   = int(historyKeep / historyStep)
)

type histPoint struct {
	T       int64   `json:"t"` // the start of its five minutes, Unix seconds
	CPU     float64 `json:"c"` // percent of the machine, on average
	Memory  float64 `json:"m"` // MB, on average
	Players int     `json:"p"` // the most at once
	TPS     float64 `json:"s,omitempty"`
	n, tn   int     // samples so far, and of them with a tick speed
}

type History struct {
	dir   string
	mu    sync.Mutex
	data  map[string][]histPoint
	dirty map[string]bool
	now   func() time.Time
}

func newHistory(cfg Config) *History { return newHistoryAt(cfg, time.Now) }

func newHistoryAt(cfg Config, now func() time.Time) *History {
	h := &History{dir: filepath.Join(cfg.DataDir, "system", "history"), data: map[string][]histPoint{}, dirty: map[string]bool{}, now: now}
	entries, _ := os.ReadDir(h.dir)
	for _, e := range entries {
		id, ok := cutJSON(e.Name())
		if !ok || !e.Type().IsRegular() {
			continue
		}
		if pts := h.load(id); len(pts) > 0 {
			h.data[id] = pts
		}
	}
	return h
}

func cutJSON(name string) (string, bool) {
	id := name[:max(0, len(name)-len(".json"))]
	return id, len(name) > len(".json") && name[len(id):] == ".json" && id[0] != '.'
}

func (h *History) path(id string) string { return filepath.Join(h.dir, filepath.Base(id)+".json") }

// load reads a saved history, keeping only points that make sense.
func (h *History) load(id string) []histPoint {
	b, err := os.ReadFile(h.path(id))
	if err != nil || len(b) > 4<<20 {
		return nil
	}
	var saved struct{ Points []histPoint }
	if json.Unmarshal(b, &saved) != nil {
		return nil
	}
	oldest, newest := h.now().Add(-historyKeep).Unix(), h.now().Add(historyStep).Unix()
	out := []histPoint{}
	for _, p := range saved.Points {
		ok := p.T > oldest && p.T < newest && p.T%int64(historyStep/time.Second) == 0 && (len(out) == 0 || p.T > out[len(out)-1].T)
		for _, v := range []float64{p.CPU, p.Memory, p.TPS} {
			ok = ok && v >= 0 && v < 1e9 && !math.IsNaN(v)
		}
		if ok && p.Players >= 0 && p.Players < 1e6 {
			p.n, p.tn = 1, 0
			if p.TPS > 0 {
				p.tn = 1
			}
			out = append(out, p)
		}
	}
	return out
}

// add counts one sample. tps is 0 when the game didn't say.
func (h *History) add(id string, cpu, mem float64, players int, tps float64) {
	now := h.now()
	t := now.Truncate(historyStep).Unix()
	h.mu.Lock()
	defer h.mu.Unlock()
	pts := h.data[id]
	if len(pts) == 0 || pts[len(pts)-1].T != t {
		pts = append(pts, histPoint{T: t})
	}
	p := &pts[len(pts)-1]
	p.n++
	p.CPU += (cpu - p.CPU) / float64(p.n)
	p.Memory += (mem - p.Memory) / float64(p.n)
	p.Players = max(p.Players, players)
	if tps > 0 {
		p.tn++
		p.TPS += (tps - p.TPS) / float64(p.tn)
	}
	oldest := now.Add(-historyKeep).Unix()
	drop := 0
	for drop < len(pts) && (pts[drop].T <= oldest || len(pts)-drop > historyMax) {
		drop++
	}
	if drop > 0 {
		pts = append([]histPoint(nil), pts[drop:]...)
	}
	h.data[id] = pts
	h.dirty[id] = true
}

// forget drops a deleted server's history.
func (h *History) forget(id string) {
	h.mu.Lock()
	delete(h.data, id)
	delete(h.dirty, id)
	h.mu.Unlock()
	os.Remove(h.path(id))
}

func (h *History) save() {
	h.mu.Lock()
	out := map[string][]byte{}
	for id := range h.dirty {
		pts := h.data[id]
		for i := range pts {
			pts[i].CPU, pts[i].Memory, pts[i].TPS = round1(pts[i].CPU), round1(pts[i].Memory), round1(pts[i].TPS)
		}
		out[id], _ = json.Marshal(map[string]any{"points": pts})
	}
	h.dirty = map[string]bool{}
	h.mu.Unlock()
	for id, b := range out {
		if err := writeFileAtomic(h.path(id), b, 0o600); err != nil {
			log.Printf("history: %v", err)
		}
	}
}

func round1(v float64) float64 { return math.Round(v*10) / 10 }

// HistoryView is one range, one value per step, oldest first; null where the
// server wasn't running.
type HistoryView struct {
	Step    int        `json:"step"` // seconds
	From    int64      `json:"from"` // the first step's start, Unix seconds
	CPU     []*float64 `json:"cpu"`
	Memory  []*float64 `json:"memory"`
	Players []*float64 `json:"players"`
	TPS     []*float64 `json:"tps"`
}

// view gives a day at five minutes to a point, or a week at thirty.
func (h *History) view(id string, week bool) HistoryView {
	step, span := historyStep, 24*time.Hour
	if week {
		step, span = 30*time.Minute, 7*24*time.Hour
	}
	n := int(span / step)
	from := h.now().Truncate(step).Add(step - span)
	v := HistoryView{Step: int(step / time.Second), From: from.Unix(),
		CPU: make([]*float64, n), Memory: make([]*float64, n), Players: make([]*float64, n), TPS: make([]*float64, n)}
	type sum struct {
		c, m, s  float64
		n, tn, p int
	}
	sums := make([]sum, n)
	h.mu.Lock()
	for _, p := range h.data[id] {
		i := int((p.T - from.Unix()) / int64(step/time.Second))
		if i < 0 || i >= n {
			continue
		}
		s := &sums[i]
		s.c += p.CPU
		s.m += p.Memory
		s.n++
		s.p = max(s.p, p.Players)
		if p.TPS > 0 {
			s.s += p.TPS
			s.tn++
		}
	}
	h.mu.Unlock()
	num := func(x float64) *float64 { x = round1(x); return &x }
	for i, s := range sums {
		if s.n == 0 {
			continue
		}
		v.CPU[i], v.Memory[i], v.Players[i] = num(s.c/float64(s.n)), num(s.m/float64(s.n)), num(float64(s.p))
		if s.tn > 0 {
			v.TPS[i] = num(s.s / float64(s.tn))
		}
	}
	return v
}

// run samples every running server now and then, and saves what it has.
func (h *History) run(ctx context.Context, stats *Sampler, m *Manager) {
	sample, save := time.NewTicker(historyEvery), time.NewTicker(historySave)
	defer sample.Stop()
	defer save.Stop()
	for {
		select {
		case <-ctx.Done():
			return // saved when shutting down, after the servers stop
		case <-save.C:
			h.save()
		case <-sample.C:
			h.record(stats, m)
		}
	}
}

func (h *History) record(stats *Sampler, m *Manager) {
	for _, s := range m.store.view().Servers {
		l := m.get(s.ID)
		if l == nil {
			continue
		}
		l.mu.Lock()
		up, players := l.status == Running, 0
		if l.players != nil {
			players = l.players.Online
		}
		l.mu.Unlock()
		if !up {
			continue
		}
		recent := stats.server(s.ID)
		if len(recent.CPU) == 0 {
			continue
		}
		tps := 0.0
		if t := l.askTick(s.Version); t != nil {
			tps = t.TPS
		}
		h.add(s.ID, lastMean(recent.CPU, int(historyEvery/sampleEvery)), lastMean(recent.Memory, int(historyEvery/sampleEvery)), players, tps)
	}
}

// lastMean is the average of the last n values.
func lastMean(s []float64, n int) float64 {
	s = s[max(0, len(s)-n):]
	if len(s) == 0 {
		return 0
	}
	t := 0.0
	for _, v := range s {
		t += v
	}
	return t / float64(len(s))
}
