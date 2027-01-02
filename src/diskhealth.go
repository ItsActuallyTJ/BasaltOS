package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Disk health comes from each disk's own SMART report, read with smartctl,
// once a day. A failing SSD is how an owner loses a world, so the System
// page says how each disk is doing and a Discord alert goes out when one
// gets worse. Reading SMART changes nothing on the disk, and a disk that is
// asleep (a backup drive between copies) is left asleep.

type DiskHealth struct {
	Name     string `json:"name"` // sda, nvme0n1
	Model    string `json:"model"`
	State    string `json:"state"`         // healthy, wearing, failing, unknown
	Why      string `json:"why,omitempty"` // what the disk reported, in plain words
	Hours    int    `json:"hours,omitempty"`
	LifeUsed int    `json:"lifeUsed"` // percent of its rated wear; -1 if it doesn't say
	serial   string
	moved    int64 // reallocated sectors, to see them grow
}

// A disk is only reported worse, never better, by the alerts.
var healthRank = map[string]int{"unknown": 0, "healthy": 0, "wearing": 1, "failing": 2}

type diskSeen struct {
	State string `json:"state"`
	Moved int64  `json:"moved"`
}

type DiskHealthCheck struct {
	dev   bool
	file  string
	smart func(ctx context.Context, args ...string) ([]byte, error) // smartctl; tests replace it
	disks func() []string
	alert func(key, text string)
	now   func() time.Time

	mu   sync.Mutex
	last []DiskHealth
	at   time.Time
	seen map[string]diskSeen // by serial, saved so a restart doesn't alert again
}

func newDiskHealth(cfg Config, alert func(key, text string)) *DiskHealthCheck {
	d := &DiskHealthCheck{dev: cfg.Dev, file: filepath.Join(cfg.DataDir, "system", "diskhealth.json"), smart: smartctl,
		disks: physicalDisks, alert: alert, now: time.Now, seen: map[string]diskSeen{}}
	if b, err := os.ReadFile(d.file); err == nil {
		_ = json.Unmarshal(b, &d.seen)
	}
	return d
}

func smartctl(ctx context.Context, args ...string) ([]byte, error) {
	// smartctl's exit code is a set of flags, often not 0 on a disk that is
	// fine, so the JSON decides.
	out, err := exec.CommandContext(ctx, "/usr/sbin/smartctl", args...).Output()
	if len(out) > 0 {
		return out, nil
	}
	return nil, err
}

func physicalDisks() []string {
	var out []string
	ds, _ := os.ReadDir("/sys/block")
	for _, d := range ds {
		if physicalDisk(d.Name()) {
			out = append(out, d.Name())
		}
	}
	return out
}

// run checks the disks a minute after starting, so the page has something
// soon, then once a day.
func (d *DiskHealthCheck) run(ctx context.Context) {
	if d.dev { // dev mode runs on someone's own PC
		return
	}
	wait := time.Minute
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		d.check(ctx)
		wait = 24 * time.Hour
	}
}

// view is what the System page shows. Nothing in dev mode, and nothing
// before the first check.
func (d *DiskHealthCheck) view() []DiskHealth {
	if d == nil {
		return []DiskHealth{}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]DiskHealth{}, d.last...)
}

func (d *DiskHealthCheck) check(ctx context.Context) {
	d.mu.Lock()
	before := map[string]DiskHealth{}
	for _, h := range d.last {
		before[h.Name] = h
	}
	d.mu.Unlock()
	var got []DiskHealth
	for _, name := range d.disks() {
		h, asleep := d.read(ctx, name)
		if asleep {
			if b, ok := before[name]; ok {
				got = append(got, b) // what it said when it was awake
			}
			continue
		}
		got = append(got, h)
	}
	sort.Slice(got, func(i, j int) bool { return got[i].Name < got[j].Name })

	d.mu.Lock()
	defer d.mu.Unlock()
	changed := false
	for i := range got {
		h := &got[i]
		key := h.serial
		if key == "" {
			key = h.Name
		}
		was, known := d.seen[key]
		// A few replaced sectors are wear; more of them since the last check
		// mean the disk is going.
		if known && was.Moved > 0 && h.moved > was.Moved {
			h.State = "failing"
			h.Why = strings.TrimSpace(fmt.Sprintf("More worn-out sectors were replaced since the last check, %d in all. %s",
				h.moved, strings.TrimSpace(strings.Replace(h.Why, movedText(h.moved), "", 1))))
		}
		if h.State == "unknown" {
			continue
		}
		if healthRank[h.State] > healthRank[was.State] && d.alert != nil {
			d.alert("disk-health "+key, alertText(*h))
		}
		if !known || was.State != h.State || was.Moved != h.moved {
			d.seen[key] = diskSeen{State: h.State, Moved: h.moved}
			changed = true
		}
	}
	d.last, d.at = got, d.now()
	if changed {
		if b, err := json.Marshal(d.seen); err == nil {
			if err := writeFileAtomic(d.file, b, 0o600); err != nil {
				log.Printf("disk health: %v", err)
			}
		}
	}
}

func alertText(h DiskHealth) string {
	name := h.Model
	if name == "" {
		name = h.Name
	}
	if h.State == "failing" {
		return fmt.Sprintf("The disk %s is failing. %s Copy your backups to a USB drive or the cloud now, and replace the disk soon.", name, h.Why)
	}
	return fmt.Sprintf("The disk %s is wearing out. %s Nothing is lost, but keep backups off this machine and plan to replace it.", name, h.Why)
}

// read asks one disk. A USB case often needs to be told it's SATA inside.
func (d *DiskHealthCheck) read(ctx context.Context, name string) (h DiskHealth, asleep bool) {
	dev := "/dev/" + name
	// -n standby: a disk that is spun down stays down.
	ask := func(extra ...string) (DiskHealth, bool) {
		c, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		out, err := d.smart(c, append(append([]string{"--json", "--all", "-n", "standby"}, extra...), dev)...)
		if err != nil || len(out) == 0 {
			return DiskHealth{Name: name, State: "unknown", LifeUsed: -1}, false
		}
		return parseSmart(name, out)
	}
	h, asleep = ask()
	if h.State == "unknown" && !asleep && strings.HasPrefix(name, "sd") {
		h, asleep = ask("-d", "sat")
	}
	return h, asleep
}

type smartReport struct {
	Smartctl struct {
		ExitStatus int `json:"exit_status"`
	} `json:"smartctl"`
	Model   string                 `json:"model_name"`
	Serial  string                 `json:"serial_number"`
	Status  *struct{ Passed bool } `json:"smart_status"`
	PowerOn struct {
		Hours int `json:"hours"`
	} `json:"power_on_time"`
	ATA *struct {
		Table []struct {
			ID    int `json:"id"`
			Value int `json:"value"`
			Raw   struct {
				Value int64 `json:"value"`
			} `json:"raw"`
		} `json:"table"`
	} `json:"ata_smart_attributes"`
	NVMe *struct {
		CriticalWarning int   `json:"critical_warning"`
		PercentageUsed  int   `json:"percentage_used"`
		AvailableSpare  int   `json:"available_spare"`
		SpareThreshold  int   `json:"available_spare_threshold"`
		MediaErrors     int64 `json:"media_errors"`
	} `json:"nvme_smart_health_information_log"`
}

// parseSmart turns smartctl's JSON into a state and the reasons for it.
// asleep is a disk in standby, which smartctl didn't wake.
func parseSmart(name string, b []byte) (h DiskHealth, asleep bool) {
	h = DiskHealth{Name: name, State: "unknown", LifeUsed: -1}
	var r smartReport
	if json.Unmarshal(b, &r) != nil {
		return h, false
	}
	// Bit 1 with no report: the disk was in standby and left alone.
	if r.Smartctl.ExitStatus&2 != 0 && r.Status == nil && r.ATA == nil && r.NVMe == nil && r.Model == "" {
		return h, true
	}
	h.Model, h.serial, h.Hours = realText(clipText(r.Model, 60)), clipText(r.Serial, 60), r.PowerOn.Hours
	if r.Status == nil && r.ATA == nil && r.NVMe == nil {
		return h, false
	}
	var failing, wearing []string
	if r.Status != nil && !r.Status.Passed {
		failing = append(failing, "The disk's own check says it is failing.")
	}
	if r.ATA != nil {
		raw := map[int]int64{}
		for _, a := range r.ATA.Table {
			raw[a.ID] = a.Raw.Value & 0xffffffff // the high bytes are vendor data on some disks
			switch a.ID {
			// Remaining life as the normalised value, 100 when new.
			case 169, 177, 202, 231, 233:
				if a.Value > 0 && a.Value <= 100 && (h.LifeUsed < 0 || 100-a.Value > h.LifeUsed) {
					h.LifeUsed = 100 - a.Value
				}
			}
		}
		if n := raw[197]; n > 0 {
			failing = append(failing, fmt.Sprintf("%d %s can't be read reliably.", n, plural(n, "sector", "sectors")))
		}
		if n := raw[198]; n > 0 {
			failing = append(failing, fmt.Sprintf("%d %s couldn't be read at all.", n, plural(n, "sector", "sectors")))
		}
		if n := raw[5]; n > 0 {
			h.moved = n
			wearing = append(wearing, movedText(n))
		}
	}
	if n := r.NVMe; n != nil {
		h.LifeUsed = n.PercentageUsed
		if n.CriticalWarning != 0 {
			failing = append(failing, "The disk reports a critical warning.")
		}
		if n.MediaErrors > 0 {
			failing = append(failing, fmt.Sprintf("%d %s reading data.", n.MediaErrors, plural(n.MediaErrors, "error", "errors")))
		}
		if n.SpareThreshold > 0 && n.AvailableSpare < n.SpareThreshold+10 {
			wearing = append(wearing, "Its spare space is nearly used up.")
		}
	}
	if h.LifeUsed >= 80 {
		wearing = append(wearing, fmt.Sprintf("%d%% of its rated wear is used.", min(h.LifeUsed, 100)))
	}
	switch {
	case len(failing) > 0:
		h.State, h.Why = "failing", strings.Join(append(failing, wearing...), " ")
	case len(wearing) > 0:
		h.State, h.Why = "wearing", strings.Join(wearing, " ")
	default:
		h.State = "healthy"
	}
	return h, false
}

func movedText(n int64) string {
	return fmt.Sprintf("%d worn-out %s replaced.", n, plural(n, "sector was", "sectors were"))
}

func plural(n int64, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}
