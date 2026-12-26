package main

import (
	"archive/zip"
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestNeoforgeVersionNumbers(t *testing.T) {
	for build, mc := range map[string]string{
		"21.1.77": "1.21.1", "20.4.237": "1.20.4", "21.0.167": "1.21", "20.2.3-beta": "1.20.2",
		"26.1.2.78": "26.1.2", "26.4.0.34-beta": "26.4", "26.1.0.5": "26.1",
		"../21.1.1": "", "21.1": "", "26.1.2": "", "21.1.77/../../x": "", "21.1.77-rc": "",
	} {
		if got := neoforgeMC(build); got != mc {
			t.Errorf("%s: got %q, want %q", build, got, mc)
		}
	}
	builds := []string{"21.1.99", "21.1.100", "21.1.101-beta", "26.1.2.5-beta", "26.1.2.7-beta", "20.4.1"}
	for mc, want := range map[string]string{"1.21.1": "21.1.100", "26.1.2": "26.1.2.7-beta", "1.20.4": "20.4.1", "1.19.2": ""} {
		if got := pickBuild(builds, mc); got != want {
			t.Errorf("best for %s: got %q, want %q", mc, got, want)
		}
	}
}

func TestNeoforgeStartsFromItsArgumentFile(t *testing.T) {
	cfg := Config{Dev: true, DataDir: t.TempDir()}
	s := &ServerConfig{ID: "atm", Kind: "neoforge", Loader: "26.1.2.78", MemoryMB: 8192}
	args := serverCommand(cfg, s, "/usr/bin/java").Args
	if !slices.Contains(args, "@libraries/net/neoforged/neoforge/26.1.2.78/unix_args.txt") || slices.Contains(args, "-jar") {
		t.Errorf("neoforge start: %v", args)
	}
	if args := installerCommand(cfg, s, "/usr/bin/java").Args; !slices.Contains(args, "--installServer") || !slices.Contains(args, neoforgeInstaller) {
		t.Errorf("installer: %v", args)
	}
	s.Kind = "paper"
	if args := serverCommand(cfg, s, "/usr/bin/java").Args; !slices.Contains(args, "server.jar") {
		t.Errorf("paper start: %v", args)
	}
}

type zipEntry struct {
	name, body string
	link       bool
}

func makeZip(t *testing.T, entries ...zipEntry) string {
	t.Helper()
	var buf bytes.Buffer
	z := zip.NewWriter(&buf)
	for _, e := range entries {
		h := &zip.FileHeader{Name: e.name, Method: zip.Deflate}
		if e.link {
			h.SetMode(os.ModeSymlink | 0o777)
		} else if strings.HasSuffix(e.name, "/") {
			h.SetMode(os.ModeDir | 0o755)
		} else {
			h.SetMode(0o644)
		}
		w, err := z.CreateHeader(h)
		if err != nil {
			t.Fatal(err)
		}
		w.Write([]byte(e.body))
	}
	z.Close()
	f := filepath.Join(t.TempDir(), "pack.zip")
	os.WriteFile(f, buf.Bytes(), 0o600)
	return f
}

func TestPackLikeATM(t *testing.T) {
	p := "Server-Files-0.2.1/"
	file := makeZip(t,
		zipEntry{name: p},
		zipEntry{name: p + "startserver.sh", body: "#!/usr/bin/env sh\nset -eu\nNEOFORGE_VERSION=26.1.2.78\nATM11_JAVA=java\n"},
		zipEntry{name: p + "startserver.bat", body: "@echo off\r\nset NEOFORGE_VERSION=26.1.2.78\r\n"},
		zipEntry{name: p + "mods/", body: ""},
		zipEntry{name: p + "mods/allthemodium.jar", body: "jar"},
		zipEntry{name: p + "mods/mekanism.jar", body: "jar"},
		zipEntry{name: p + "config/allthemodium.toml", body: "x=1"},
		zipEntry{name: p + "kubejs/server_scripts/a.js", body: "//"},
		zipEntry{name: p + "server.properties", body: "motd=ATM11\nallow-flight=true\n"},
		zipEntry{name: p + "eula.txt", body: "eula=true"},
		zipEntry{name: p + "user_jvm_args.txt", body: "-Xmx99G"},
		zipEntry{name: p + "neoforge-26.1.2.78-installer.jar", body: "not run"},
		zipEntry{name: p + "libraries/net/neoforged/neoforge/26.1.2.78/unix_args.txt", body: "planted"},
		// What a hostile zip might try:
		zipEntry{name: p + "../escaped.txt", body: "x"},
		zipEntry{name: "/etc/cron.d/evil", body: "x"},
		zipEntry{name: `C:\Windows\evil.txt`, body: "x"},
		zipEntry{name: p + "mods/link.jar", body: "/etc/shadow", link: true},
		zipEntry{name: p + "config/link", body: "/", link: true},
		zipEntry{name: "__MACOSX/" + p + "._mods", body: "x"},
	)
	pk, err := inspectPack(file)
	if err != nil {
		t.Fatal(err)
	}
	if pk.info.Kind != "neoforge" || pk.info.Version != "26.1.2" || pk.info.Loader != "26.1.2.78" || pk.prefix != p {
		t.Fatalf("read as %+v (prefix %q)", pk.info, pk.prefix)
	}
	if pk.info.Mods != 3 { // the link has a .jar name; it is left out when unpacking
		t.Errorf("mods: %d", pk.info.Mods)
	}
	pk.file = file
	base := t.TempDir()
	dir := filepath.Join(base, "server")
	os.Mkdir(dir, 0o750)
	if err := pk.unpack(dir); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"mods/allthemodium.jar", "mods/mekanism.jar", "config/allthemodium.toml", "kubejs/server_scripts/a.js", "server.properties"} {
		if i, err := os.Lstat(filepath.Join(dir, want)); err != nil || !i.Mode().IsRegular() {
			t.Errorf("%s missing: %v", want, err)
		}
	}
	for _, gone := range []string{"startserver.sh", "startserver.bat", "eula.txt", "user_jvm_args.txt", "neoforge-26.1.2.78-installer.jar", "libraries", "mods/link.jar", "config/link", "__MACOSX"} {
		if _, err := os.Lstat(filepath.Join(dir, gone)); err == nil {
			t.Errorf("%s was unpacked", gone)
		}
	}
	if _, err := os.Lstat(filepath.Join(base, "escaped.txt")); err == nil {
		t.Error("a file escaped the server folder")
	}
	filepath.Walk(base, func(p string, i os.FileInfo, err error) error {
		if err == nil && i.Mode()&os.ModeSymlink != 0 {
			t.Errorf("a link was created: %s", p)
		}
		return nil
	})
}

func TestPackDetection(t *testing.T) {
	cases := []struct {
		name    string
		entries []zipEntry
		kind    string
		mc      string
		problem string
	}{
		{"ServerPackCreator NeoForge", []zipEntry{{name: "variables.txt", body: "MINECRAFT_VERSION=1.21.1\nMODLOADER=NeoForge\nMODLOADER_VERSION=21.1.77\n"}, {name: "mods/a.jar"}}, "neoforge", "1.21.1", ""},
		{"ServerPackCreator Fabric", []zipEntry{{name: "variables.txt", body: "MINECRAFT_VERSION=1.21.1\nMODLOADER=Fabric\nMODLOADER_VERSION=0.16.9\n"}, {name: "mods/a.jar"}}, "fabric", "1.21.1", ""},
		{"only a mods folder", []zipEntry{{name: "mods/a.jar"}, {name: "mods/libraries/net/neoforged/neoforge/21.1.77/x"}}, "", "", "Couldn't tell"},
		{"installer only", []zipEntry{{name: "neoforge-21.1.77-installer.jar"}, {name: "config/a.toml"}}, "neoforge", "1.21.1", ""},
		{"Forge without Minecraft", []zipEntry{{name: "startserver.sh", body: "FORGE_VERSION=47.3.0\n"}, {name: "mods/a.jar"}}, "", "", "Minecraft and Forge versions"},
		{"Forge script", []zipEntry{{name: "startserver.sh", body: "MINECRAFT_VERSION=1.20.1\nFORGE_VERSION=47.3.0\n"}, {name: "mods/a.jar"}}, "forge", "1.20.1", ""},
		{"Forge installer", []zipEntry{{name: "forge-1.20.1-47.3.0-installer.jar"}}, "forge", "1.20.1", ""},
		{"Forge libraries", []zipEntry{{name: "libraries/net/minecraftforge/forge/1.19.2-43.4.0/forge-1.19.2-43.4.0-server.jar"}}, "forge", "1.19.2", ""},
		{"ServerPackCreator Forge", []zipEntry{{name: "variables.txt", body: "MINECRAFT_VERSION=1.20.1\nMODLOADER=Forge\nMODLOADER_VERSION=47.4.0\n"}}, "forge", "1.20.1", ""},
		{"Forge for 1.16.5", []zipEntry{{name: "forge-1.16.5-36.2.35-installer.jar"}}, "forge", "1.16.5", ""},
		{"Forge for 1.12.2", []zipEntry{{name: "forge-1.12.2-14.23.5.2860-installer.jar"}}, "forge", "1.12.2", ""},
		{"Forge too old", []zipEntry{{name: "forge-1.7.10-10.13.4.1614-installer.jar"}}, "", "", "1.12 and newer"},
		{"Quilt", []zipEntry{{name: "variables.txt", body: "MODLOADER=Quilt\nMINECRAFT_VERSION=1.20.1\nMODLOADER_VERSION=0.26.4\n"}}, "quilt", "1.20.1", ""},
		{"the players' pack", []zipEntry{{name: "manifest.json", body: `{"minecraft":{"version":"26.1.2"},"files":[{"projectID":1}]}`}, {name: "overrides/config/a.toml"}}, "", "", "for players"},
		{"made-up version", []zipEntry{{name: "startserver.sh", body: "NEOFORGE_VERSION=99.9.9.9.9\n"}}, "", "", "recognize"},
	}
	for _, c := range cases {
		pk, err := inspectPack(makeZip(t, c.entries...))
		switch {
		case c.problem != "":
			if err == nil || !strings.Contains(err.Error(), c.problem) {
				t.Errorf("%s: got %v, want a problem with %q", c.name, err, c.problem)
			}
		case err != nil:
			t.Errorf("%s: %v", c.name, err)
		case pk.info.Kind != c.kind || pk.info.Version != c.mc:
			t.Errorf("%s: read as %+v", c.name, pk.info)
		}
	}
	notZip := filepath.Join(t.TempDir(), "x.zip")
	os.WriteFile(notZip, []byte("hello"), 0o600)
	if _, err := inspectPack(notZip); err == nil || !strings.Contains(err.Error(), "isn't a zip") {
		t.Errorf("not a zip: %v", err)
	}
}

func TestPacksAreKeptAWhile(t *testing.T) {
	p := &Packs{dir: t.TempDir(), items: map[string]*pack{}}
	b, _ := os.ReadFile(makeZip(t, zipEntry{name: "startserver.sh", body: "NEOFORGE_VERSION=21.1.77\n"}))
	info, err := p.add(bytes.NewReader(b), "All the Mods 11-Server-Files-0.2.1.zip")
	if err != nil {
		t.Fatal(err)
	}
	if info.Name != "All the Mods 11 0.2.1" || info.Loader != "21.1.77" {
		t.Errorf("info: %+v", info)
	}
	pk, err := p.take(info.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.take(info.ID); err == nil {
		t.Error("a pack was taken twice")
	}
	p.give(pk)
	p.items[info.ID].at = time.Now().Add(-packKeep - time.Minute)
	if _, err := p.take(info.ID); err == nil {
		t.Error("an old upload was still there")
	}
	if _, err := os.Stat(pk.file); err == nil {
		t.Error("an old upload's file was kept")
	}
	if _, err := p.add(bytes.NewReader([]byte("not a zip")), "x.zip"); err == nil {
		t.Error("a broken upload was accepted")
	}
	if l, _ := os.ReadDir(p.dir); len(l) != 0 {
		t.Errorf("files left behind: %v", l)
	}
}
