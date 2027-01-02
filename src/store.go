package main

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Settings is everything BasaltOS remembers apart from the worlds themselves.
// One file, so exporting and restoring a box can later be a single download.
type Settings struct {
	Schema  int             `json:"schema"`
	Admin   *PasswordHash   `json:"admin,omitempty"`
	Servers []*ServerConfig `json:"servers"`
	// Screen is the server whose console the attached monitor shows, if any.
	Screen string `json:"screen,omitempty"`
	// Tailscale is set once the machine has joined the person's Tailscale network.
	Tailscale   *TailscaleSettings `json:"tailscale,omitempty"`
	TestUpdates bool               `json:"testUpdates,omitempty"` // offer pre-releases as updates too
	Backups     BackupSettings     `json:"backups"`
	Zone        string             `json:"zone,omitempty"` // the person's time zone, from their browser
	BackupDrive *BackupDrive       `json:"backupDrive,omitempty"`
	MachineID   string             `json:"machineID,omitempty"` // names this machine's folder on a backup drive
	Cloud       CloudSettings      `json:"cloud"`
	Alerts      AlertSettings      `json:"alerts"`
	// People who can sign in, and links waiting to be used. Admin above is
	// the single password of earlier versions, moved into People at start.
	WifiRoam  bool              `json:"wifiRoam,omitempty"` // look for other networks and access points while connected
	Checklist ChecklistSettings `json:"checklist"`
	SFTP      SFTPSettings      `json:"sftp"`
	People    []*User           `json:"people,omitempty"`
	Invites   []*Invite         `json:"invites,omitempty"`
}

type ServerConfig struct {
	ID           string            `json:"id"`
	Name         string            `json:"name"`
	Kind         string            `json:"kind"` // paper, fabric, vanilla, neoforge
	Version      string            `json:"version"`
	Build        string            `json:"build"`
	Channel      string            `json:"channel"`
	Port         int               `json:"port"`
	MemoryMB     int               `json:"memoryMB"`         // Java heap
	Java         int               `json:"java"`             // minimum major version
	Loader       string            `json:"loader,omitempty"` // NeoForge build
	Flags        []string          `json:"flags,omitempty"`
	WantRunning  bool              `json:"wantRunning"` // start again after a reboot
	Installed    bool              `json:"installed"`
	Ports        []PortRule        `json:"ports,omitempty"`
	Public       bool              `json:"public,omitempty"`     // ask the router to forward the game port while it runs
	Relay        bool              `json:"relay,omitempty"`      // reachable through BasaltOS Relay while it runs
	Bedrock      bool              `json:"bedrock,omitempty"`    // Geyser and Floodgate let Bedrock players in
	CreatedBy    string            `json:"createdBy,omitempty"`  // the person who made it, who may always use it
	RelayProxy   bool              `json:"relayProxy,omitempty"` // relay players' addresses go to the game by the PROXY protocol
	RelayToken   string            `json:"relayToken,omitempty"`
	RelayName    string            `json:"relayName,omitempty"`
	RelayAsk     string            `json:"relayAsk,omitempty"`     // the address the person chose; empty for a random one
	Addons       map[string]string `json:"addons,omitempty"`       // jar file to Modrinth project
	RestoredFrom string            `json:"restoredFrom,omitempty"` // the server a backup made this one from
	Rebuilt      string            `json:"rebuilt,omitempty"`      // the last rebuild that finished, matched against its marker after a power cut
	// Off so that servers made before this setting existed restart too.
	CrashRestartOff bool   `json:"crashRestartOff,omitempty"`
	RestartAt       string `json:"restartAt,omitempty"` // daily, "15:04" in Settings.Zone; empty for never
	Cloud           bool   `json:"cloud,omitempty"`     // its newest backup goes to the person's cloud storage
	// Messages and commands sent on a timetable while it runs.
	Schedule []ScheduledItem `json:"schedule,omitempty"`
	// What it ran before its last version change, and the backup made then.
	Previous     *VersionChange `json:"previous,omitempty"`
	EulaAccepted time.Time      `json:"eulaAccepted"`
	Created      time.Time      `json:"created"`
	// The web map (BlueMap) and voice chat (Simple Voice Chat) are on while
	// their project is in Addons. Their ports are read from their own
	// settings at each start; 0 means the default, and -1 for voice chat
	// means the game's own port number.
	MapPort     int  `json:"mapPort,omitempty"`
	VoicePort   int  `json:"voicePort,omitempty"`
	MapRouter   bool `json:"mapRouter,omitempty"`   // the person chose to forward the map's port through the router too
	MapAccepted bool `json:"mapAccepted,omitempty"` // BlueMap's settings say its download terms are accepted
	// Minutes with nobody on before it sleeps; 0 never (sleep.go).
	SleepMinutes int `json:"sleepMinutes,omitempty"`
}

type VersionChange struct {
	Version string    `json:"version"`
	Build   string    `json:"build,omitempty"`
	Loader  string    `json:"loader,omitempty"`
	Backup  string    `json:"backup"` // its stamp
	At      time.Time `json:"at"`
	Pack    bool      `json:"pack,omitempty"` // the change was a modpack update
}

type Store struct {
	mu   sync.Mutex
	path string
	s    Settings
}

func openStore(path string) (*Store, error) {
	st := &Store{path: path, s: Settings{Schema: 1}}
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return st, nil
	}
	if err != nil {
		return nil, err
	}
	// Refuse to start on a damaged file rather than silently forgetting the
	// admin password, which would reopen first-time setup.
	if err := json.Unmarshal(b, &st.s); err != nil {
		return nil, errors.New("settings file is damaged: " + path + ": " + err.Error())
	}
	return st, nil
}

// update changes the settings and saves them before returning. If saving
// fails, the in-memory copy goes back to what is on disk.
func (st *Store) update(fn func(*Settings)) error {
	st.mu.Lock()
	defer st.mu.Unlock()
	before, err := json.Marshal(st.s)
	if err != nil {
		return err
	}
	fn(&st.s)
	b, err := json.MarshalIndent(st.s, "", "  ")
	if err == nil {
		err = writeFileAtomic(st.path, b, 0o600)
	}
	if err != nil {
		var old Settings
		_ = json.Unmarshal(before, &old)
		st.s = old
	}
	return err
}

// view returns a deep copy, so callers can read it without holding the lock.
func (st *Store) view() Settings {
	st.mu.Lock()
	defer st.mu.Unlock()
	b, _ := json.Marshal(st.s)
	var c Settings
	_ = json.Unmarshal(b, &c)
	return c
}

// copyOf deep-copies one item of the settings, so a caller may change what
// it gets without changing the store.
func copyOf[T any](v *T) *T {
	if v == nil {
		return nil
	}
	b, _ := json.Marshal(v)
	c := new(T)
	_ = json.Unmarshal(b, c)
	return c
}

// readSetting copies out just what fn takes from the settings, which costs far
// less than view when a page asks for one thing every few seconds.
func readSetting[T any](st *Store, fn func(*Settings) T) T {
	st.mu.Lock()
	v := fn(&st.s)
	st.mu.Unlock()
	return *copyOf(&v)
}

func (st *Store) server(id string) *ServerConfig {
	st.mu.Lock()
	defer st.mu.Unlock()
	for _, s := range st.s.Servers {
		if s.ID == id {
			return copyOf(s)
		}
	}
	return nil
}

func (st *Store) updateServer(id string, fn func(*ServerConfig)) error {
	return st.update(func(s *Settings) {
		for _, c := range s.Servers {
			if c.ID == id {
				fn(c)
			}
		}
	})
}

func writeFileAtomic(path string, b []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err = f.Chmod(mode); err == nil {
		if _, err = f.Write(b); err == nil {
			err = f.Sync()
		}
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if err := os.Rename(f.Name(), path); err != nil {
		return err
	}
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		d.Close()
	}
	return nil
}
