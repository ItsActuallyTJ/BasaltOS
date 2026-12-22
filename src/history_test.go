package main

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

func historyAt(t *testing.T, now *time.Time) *History {
	return newHistoryAt(Config{DataDir: t.TempDir()}, func() time.Time { return *now })
}

func TestHistoryAveragesFiveMinutes(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	h := historyAt(t, &now)
	h.add("s", 10, 1000, 2, 20)
	now = now.Add(time.Minute)
	h.add("s", 30, 2000, 5, 0) // the game didn't say its tick speed
	now = now.Add(time.Minute)
	h.add("s", 20, 3000, 1, 16)
	pts := h.data["s"]
	if len(pts) != 1 || pts[0].CPU != 20 || pts[0].Memory != 2000 || pts[0].Players != 5 || pts[0].TPS != 18 {
		t.Fatalf("one five minutes: %+v", pts)
	}
	now = now.Add(5 * time.Minute)
	h.add("s", 50, 500, 0, 20)

	v := h.view("s", false)
	if v.Step != 300 || len(v.CPU) != 288 || v.From != now.Truncate(5*time.Minute).Add(5*time.Minute-24*time.Hour).Unix() {
		t.Fatalf("day: step %d, %d points, from %d", v.Step, len(v.CPU), v.From)
	}
	last, before := len(v.CPU)-1, len(v.CPU)-2
	if v.CPU[last] == nil || *v.CPU[last] != 50 || *v.Players[last] != 0 || *v.TPS[last] != 20 {
		t.Errorf("latest point wrong")
	}
	if v.CPU[before] == nil || *v.CPU[before] != 20 || *v.Players[before] != 5 {
		t.Errorf("the point before wrong")
	}
	if v.CPU[0] != nil || v.Memory[10] != nil {
		t.Errorf("hours when nothing ran should be empty")
	}

	w := h.view("s", true)
	if w.Step != 1800 || len(w.CPU) != 336 {
		t.Fatalf("week: step %d, %d points", w.Step, len(w.CPU))
	}
	got := w.CPU[len(w.CPU)-1]
	if got == nil || *got != 35 || *w.Players[len(w.Players)-1] != 5 {
		t.Errorf("week's last half hour: %v", got)
	}
}

func TestHistoryKeepsAWeekAndSurvivesARestart(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	h := historyAt(t, &now)
	for i := 0; i < 10*24*12; i++ { // ten days of five-minute points
		h.add("s", 1, 100, 1, 20)
		now = now.Add(5 * time.Minute)
	}
	if n := len(h.data["s"]); n > historyMax || n < historyMax-2 {
		t.Errorf("kept %d points, want about %d", n, historyMax)
	}
	h.save()
	again := newHistoryAt(Config{DataDir: filepath.Dir(filepath.Dir(h.dir))}, h.now)
	if a, b := len(again.data["s"]), len(h.data["s"]); a < b-1 || again.data["s"][a-1].T != h.data["s"][b-1].T {
		t.Errorf("after loading: %d points, had %d", a, b)
	}
	if i, err := os.Stat(h.path("s")); err != nil || i.Mode().Perm() != 0o600 {
		t.Errorf("saved file: %v %v", i, err)
	}

	// A broken or tampered file loads only what makes sense.
	os.WriteFile(h.path("odd"), []byte(`{"points":[{"t":1,"c":5},{"t":`+itoa(now.Truncate(5*time.Minute).Unix())+`,"c":5,"m":-3},`+
		`{"t":`+itoa(now.Truncate(5*time.Minute).Add(-5*time.Minute).Unix())+`,"c":5,"m":3,"p":2}]}`), 0o600)
	os.WriteFile(h.path("bad"), []byte(`not json`), 0o600)
	again = newHistoryAt(Config{DataDir: filepath.Dir(filepath.Dir(h.dir))}, h.now)
	if len(again.data["odd"]) != 1 || again.data["odd"][0].Players != 2 || len(again.data["bad"]) != 0 {
		t.Errorf("loaded odd %+v, bad %+v", again.data["odd"], again.data["bad"])
	}

	again.forget("s")
	if _, err := os.Stat(h.path("s")); !os.IsNotExist(err) || len(again.view("s", true).CPU) != 336 || again.view("s", true).CPU[335] != nil {
		t.Errorf("a deleted server's history stayed: %v", err)
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

func TestLastMean(t *testing.T) {
	if lastMean([]float64{100, 1, 2, 3}, 3) != 2 || lastMean(nil, 3) != 0 || lastMean([]float64{4}, 15) != 4 {
		t.Error("lastMean")
	}
}
