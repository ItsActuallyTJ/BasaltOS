package main

import (
	"os"
	"path/filepath"
)

// Config is fixed at start. On the appliance every value is the default; the
// environment overrides exist so the service can run on a normal PC (dev mode).
type Config struct {
	Dev      bool   // run servers as plain child processes, never touch the machine
	DataDir  string // survives updates: worlds and settings
	RunDir   string // cleared on boot: the console socket
	Listen   string // web UI address
	TLS      string // the same over HTTPS
	GameUser string // unprivileged account that game servers run as
}

func loadConfig() Config {
	get := func(key, def string) string {
		if v := os.Getenv(key); v != "" {
			return v
		}
		return def
	}
	c := Config{Dev: os.Getenv("BASALT_DEV") == "1", GameUser: "minecraft"}
	if c.Dev {
		c.DataDir = get("BASALT_DATA", "./dev-data")
		c.RunDir = get("BASALT_RUN", filepath.Join(c.DataDir, "run"))
		c.Listen = get("BASALT_LISTEN", "127.0.0.1:8080")
		c.TLS = get("BASALT_LISTEN_TLS", "127.0.0.1:8443")
	} else {
		c.DataDir = get("BASALT_DATA", "/data")
		c.RunDir = get("BASALT_RUN", "/run/basalt")
		c.Listen = get("BASALT_LISTEN", ":80")
		c.TLS = get("BASALT_LISTEN_TLS", ":443")
	}
	c.DataDir, _ = filepath.Abs(c.DataDir)
	c.RunDir, _ = filepath.Abs(c.RunDir)
	return c
}

func (c Config) serverDir(id string) string { return filepath.Join(c.DataDir, "servers", id) }
func (c Config) statePath() string          { return filepath.Join(c.DataDir, "system", "state.json") }
func (c Config) socketPath() string         { return filepath.Join(c.RunDir, "console.sock") }
