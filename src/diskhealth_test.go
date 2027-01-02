package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func smartFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "smart", name+".json"))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestParseSmart(t *testing.T) {
	for _, c := range []struct {
		file, state string
		life        int
		why         []string
	}{
		{"ssd-healthy", "healthy", 4, nil},
		{"hdd-failing", "failing", -1, []string{"own check says it is failing", "8 sectors can't be read", "1 sector couldn't be read", "1512 worn-out sectors were replaced"}},
		{"nvme-worn", "wearing", 86, []string{"86% of its rated wear"}},
		{"usb-nodata", "unknown", -1, nil},
	} {
		h, asleep := parseSmart("sda", smartFixture(t, c.file))
		if asleep || h.State != c.state || h.LifeUsed != c.life {
			t.Errorf("%s: state %q life %d asleep %v (%+v)", c.file, h.State, h.LifeUsed, asleep, h)
		}
		for _, w := range c.why {
			if !strings.Contains(h.Why, w) {
				t.Errorf("%s: why %q lacks %q", c.file, h.Why, w)
			}
		}
		if c.why == nil && h.Why != "" {
			t.Errorf("%s: why %q", c.file, h.Why)
		}
	}
	if h, _ := parseSmart("sda", smartFixture(t, "ssd-healthy")); h.Model != "Samsung SSD 870 EVO 500GB" || h.Hours != 12043 {
		t.Errorf("model %q hours %d", h.Model, h.Hours)
	}
	if _, asleep := parseSmart("sdb", smartFixture(t, "standby")); !asleep {
		t.Error("a disk in standby wasn't seen as asleep")
	}
	if h, _ := parseSmart("sda", []byte("not json")); h.State != "unknown" {
		t.Errorf("garbage: %+v", h)
	}
}

// fakeDisks answers smartctl from fixtures, which a test can change.
type fakeDisks struct {
	t     *testing.T
	files map[string]string // device to fixture, or to raw JSON after "raw:"
	asked []string
}

func (f *fakeDisks) smart(_ context.Context, args ...string) ([]byte, error) {
	dev := filepath.Base(args[len(args)-1])
	f.asked = append(f.asked, strings.Join(args, " "))
	v := f.files[dev]
	if raw, ok := strings.CutPrefix(v, "raw:"); ok {
		return []byte(raw), nil
	}
	return smartFixture(f.t, v), nil
}

func (f *fakeDisks) check(t *testing.T, dir string, alerts *[]string) *DiskHealthCheck {
	d := newDiskHealth(Config{DataDir: dir}, func(key, text string) { *alerts = append(*alerts, key+": "+text) })
	d.smart = f.smart
	d.disks = func() []string {
		var out []string
		for k := range f.files {
			out = append(out, k)
		}
		return out
	}
	d.check(context.Background())
	return d
}

func TestDiskHealthAlertsOnceWhenWorse(t *testing.T) {
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "system"), 0o700)
	f := &fakeDisks{t: t, files: map[string]string{"sda": "ssd-healthy"}}
	var alerts []string
	d := f.check(t, dir, &alerts)
	if v := d.view(); len(v) != 1 || v[0].State != "healthy" || len(alerts) != 0 {
		t.Fatalf("view %+v alerts %v", v, alerts)
	}

	// A few replaced sectors: wearing, said once.
	worn := strings.Replace(string(smartFixture(t, "ssd-healthy")), `"raw": {"value": 0, "string": "0"}},
    {"id": 9`, `"raw": {"value": 3, "string": "3"}},
    {"id": 9`, 1)
	f.files["sda"] = "raw:" + worn
	d.check(context.Background())
	d.check(context.Background())
	if len(alerts) != 1 || !strings.Contains(alerts[0], "wearing out") || !strings.Contains(alerts[0], "Samsung SSD 870 EVO") {
		t.Fatalf("alerts %v", alerts)
	}

	// More of them since the last check means the disk is going: failing.
	f.files["sda"] = "raw:" + strings.Replace(worn, `"value": 3, "string": "3"`, `"value": 9, "string": "9"`, 1)
	d.check(context.Background())
	if v := d.view(); v[0].State != "failing" || !strings.Contains(v[0].Why, "since the last check") {
		t.Fatalf("view %+v", v)
	}
	if len(alerts) != 2 || !strings.Contains(alerts[1], "is failing") || strings.Contains(alerts[1], "9 worn-out") || !strings.Contains(alerts[1], "Copy your backups") {
		t.Fatalf("alerts %v", alerts)
	}

	// A restart remembers what was said, so the same state isn't sent again.
	d2 := f.check(t, dir, &alerts)
	if len(alerts) != 2 {
		t.Errorf("alerted again after a restart: %v", alerts)
	}
	if b, _ := os.Stat(d2.file); b == nil || b.Mode().Perm() != 0o600 {
		t.Errorf("state file %v", b)
	}
}

func TestDiskHealthLeavesSleepingDisksAndAsksUSBCases(t *testing.T) {
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "system"), 0o700)
	f := &fakeDisks{t: t, files: map[string]string{"nvme0n1": "nvme-worn", "sdb": "hdd-failing"}}
	var alerts []string
	d := f.check(t, dir, &alerts)
	if len(alerts) != 2 {
		t.Fatalf("alerts %v", alerts)
	}
	for _, a := range f.asked {
		if !strings.Contains(a, "-n standby") {
			t.Errorf("asked without leaving a sleeping disk alone: %s", a)
		}
	}
	// Asleep at the next check: what it said when awake stays on the page.
	f.files["sdb"] = "standby"
	d.check(context.Background())
	if v := d.view(); len(v) != 2 || v[1].Name != "sdb" || v[1].State != "failing" {
		t.Errorf("view %+v", v)
	}
	// A USB case that says nothing is asked again as SATA.
	f.asked = nil
	f.files = map[string]string{"sdc": "usb-nodata"}
	d.check(context.Background())
	if len(f.asked) != 2 || !strings.Contains(f.asked[1], "-d sat") {
		t.Errorf("asked %v", f.asked)
	}
	if v := d.view(); len(v) != 1 || v[0].State != "unknown" {
		t.Errorf("view %+v", v)
	}
}

func TestDiskHealthOffInDevMode(t *testing.T) {
	d := newDiskHealth(Config{Dev: true, DataDir: t.TempDir()}, nil)
	d.smart = func(context.Context, ...string) ([]byte, error) { t.Error("smartctl ran in dev mode"); return nil, nil }
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	d.run(ctx)
	if v := d.view(); len(v) != 0 {
		t.Errorf("view %+v", v)
	}
	var none *DiskHealthCheck
	if v := none.view(); v == nil || len(v) != 0 {
		t.Errorf("nil view %v", v)
	}
}
