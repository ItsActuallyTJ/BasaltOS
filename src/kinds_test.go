package main

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// fakeSources answers like Mojang, Purpur, Forge and Quilt do.
func fakeSources(t *testing.T, extra map[string]string) {
	t.Helper()
	pages := map[string]string{
		"https://piston-meta.mojang.com/mc/game/version_manifest_v2.json": `{"versions":[
			{"id":"1.21.4","type":"release","url":"https://piston-meta.mojang.com/v/1.21.4.json","releaseTime":"2024-12-03T10:12:57+00:00"},
			{"id":"1.20.1","type":"release","url":"https://piston-meta.mojang.com/v/1.20.1.json","releaseTime":"2023-06-12T13:25:51+00:00"},
			{"id":"1.16.5","type":"release","url":"https://piston-meta.mojang.com/v/1.16.5.json","releaseTime":"2021-01-14T16:05:32+00:00"}]}`,
		"https://piston-meta.mojang.com/v/1.21.4.json":     `{"javaVersion":{"majorVersion":21},"downloads":{"server":{"sha1":"aa","url":"https://piston-data.mojang.com/server.jar"}}}`,
		"https://piston-meta.mojang.com/v/1.20.1.json":     `{"javaVersion":{"majorVersion":17},"downloads":{"server":{"sha1":"aa","url":"https://piston-data.mojang.com/server.jar"}}}`,
		"https://api.purpurmc.org/v2/purpur":               `{"project":"purpur","versions":["1.20.1","1.21.4","1.21.5"]}`,
		"https://api.purpurmc.org/v2/purpur/1.21.4/latest": `{"build":"2416","result":"SUCCESS","md5":"e3832b46efa4a2a56d31bc7ce26df6f0"}`,
		"https://api.purpurmc.org/v2/purpur/1.20.1/latest": `{"build":"2062","result":"FAILURE","md5":"e3832b46efa4a2a56d31bc7ce26df6f0"}`,
		"https://files.minecraftforge.net/net/minecraftforge/forge/promotions_slim.json": `{"promos":{
			"1.20.1-latest":"47.4.32","1.20.1-recommended":"47.4.30","1.21.4-latest":"54.1.22","1.16.5-recommended":"36.2.34","bad-latest":"x"}}`,
		"https://maven.minecraftforge.net/net/minecraftforge/forge/1.20.1-47.4.30/forge-1.20.1-47.4.30-installer.jar.sha256": strings.Repeat("ab", 32) + "\n",
		"https://maven.minecraftforge.net/net/minecraftforge/forge/1.21.4-54.1.22/forge-1.21.4-54.1.22-installer.jar.sha1":   strings.Repeat("cd", 20),
		"https://meta.quiltmc.org/v3/versions/game":      `[{"version":"1.21.4","stable":true},{"version":"25w01a","stable":false},{"version":"1.20.1","stable":true}]`,
		"https://meta.quiltmc.org/v3/versions/loader":    `[{"version":"0.29.0-beta.3"},{"version":"0.28.4"},{"version":"0.28.3"}]`,
		"https://meta.quiltmc.org/v3/versions/installer": `[{"url":"https://maven.quiltmc.org/repository/release/org/quiltmc/quilt-installer/0.15.1/quilt-installer-0.15.1.jar","version":"0.15.1"}]`,
	}
	for k, v := range extra {
		pages[k] = v
	}
	old := httpClient.Transport
	t.Cleanup(func() { httpClient.Transport = old })
	httpClient.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		body, ok := pages[r.URL.String()]
		code := 200
		if !ok {
			code, body = 404, "not found"
		}
		return &http.Response{StatusCode: code, Status: http.StatusText(code), Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}, Request: r}, nil
	})
}

func TestPurpur(t *testing.T) {
	fakeSources(t, nil)
	p := &purpur{}
	vs, err := p.Versions(context.Background())
	if err != nil || len(vs) != 2 || vs[0].ID != "1.21.4" || !vs[0].Default || vs[1].ID != "1.20.1" {
		t.Fatalf("versions %+v %v", vs, err) // 1.21.5 isn't a Minecraft release here
	}
	a, err := p.Resolve(context.Background(), "1.21.4")
	if err != nil || a.URL != "https://api.purpurmc.org/v2/purpur/1.21.4/2416/download" || a.MD5 != "e3832b46efa4a2a56d31bc7ce26df6f0" || a.Java != 21 {
		t.Fatalf("artifact %+v %v", a, err)
	}
	if _, err := p.Resolve(context.Background(), "1.20.1"); err == nil {
		t.Error("a failed build was offered")
	}
	if _, err := p.Resolve(context.Background(), "../x"); err == nil {
		t.Error("a path was accepted as a version")
	}
}

// The checksum Purpur publishes is checked like any other.
func TestDownloadChecksMD5(t *testing.T) {
	body := "purpur jar"
	sum := md5.Sum([]byte(body))
	old := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = old })
	http.DefaultTransport = roundTrip(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}, Request: r}, nil
	})
	dir := t.TempDir()
	if err := download(context.Background(), &Artifact{URL: "https://x.test/a", MD5: hex.EncodeToString(sum[:])}, filepath.Join(dir, "good"), nil); err != nil {
		t.Errorf("matching MD5: %v", err)
	}
	if err := download(context.Background(), &Artifact{URL: "https://x.test/a", MD5: strings.Repeat("0", 32)}, filepath.Join(dir, "bad"), nil); err == nil {
		t.Error("a wrong MD5 passed")
	}
	if _, err := os.Stat(filepath.Join(dir, "bad")); err == nil {
		t.Error("the bad download was kept")
	}
}

func TestForge(t *testing.T) {
	fakeSources(t, nil)
	f := forgeProvider
	vs, err := f.Versions(context.Background())
	if err != nil || len(vs) != 2 || vs[0].ID != "1.21.4" || vs[0].Channel != "beta" || vs[1].Channel != "stable" || !vs[1].Default {
		t.Fatalf("versions %+v %v", vs, err) // 1.16.5 is older than BasaltOS runs
	}
	a, err := f.Resolve(context.Background(), "1.20.1")
	if err != nil || a.Loader != "47.4.30" || a.SHA256 != strings.Repeat("ab", 32) || a.Java != 17 || a.Channel != "stable" ||
		a.URL != "https://maven.minecraftforge.net/net/minecraftforge/forge/1.20.1-47.4.30/forge-1.20.1-47.4.30-installer.jar" {
		t.Fatalf("recommended build %+v %v", a, err)
	}
	if a, err := f.Resolve(context.Background(), "1.21.4"); err != nil || a.SHA1 != strings.Repeat("cd", 20) || a.Channel != "beta" {
		t.Errorf("latest build with only a SHA-1: %+v %v", a, err)
	}
	if _, err := f.resolveBuild(context.Background(), "1.20.1", "47.9.99"); err == nil {
		t.Error("a build with no published checksum was accepted")
	}
	if _, err := f.resolveBuild(context.Background(), "1.20.1", "47/../x"); err == nil {
		t.Error("a path was accepted as a build")
	}
}

func TestQuilt(t *testing.T) {
	sha := strings.Repeat("ef", 32)
	fakeSources(t, map[string]string{"https://maven.quiltmc.org/repository/release/org/quiltmc/quilt-installer/0.15.1/quilt-installer-0.15.1.jar.sha256": sha})
	q := quiltProvider
	vs, err := q.Versions(context.Background())
	if err != nil || len(vs) != 2 || vs[0].ID != "1.21.4" {
		t.Fatalf("versions %+v %v", vs, err)
	}
	a, err := q.Resolve(context.Background(), "1.21.4")
	if err != nil || a.Loader != "0.28.4" || a.SHA256 != sha || !strings.HasSuffix(a.URL, "quilt-installer-0.15.1.jar") {
		t.Fatalf("artifact %+v %v", a, err) // the beta loader is passed over
	}
	if _, err := q.resolveBuild(context.Background(), "1.21.4", "0.29.0-beta.3"); err == nil {
		t.Error("a beta loader named by a pack was accepted")
	}
}

func TestLoaderCommands(t *testing.T) {
	cfg := Config{Dev: true, DataDir: t.TempDir()}
	forge := &ServerConfig{ID: "f", Kind: "forge", Version: "1.20.1", Loader: "47.4.30", MemoryMB: 4096}
	if args := serverCommand(cfg, forge, "java").Args; !slices.Contains(args, "@libraries/net/minecraftforge/forge/1.20.1-47.4.30/unix_args.txt") {
		t.Errorf("forge start %v", args)
	}
	if args := installerCommand(cfg, forge, "java").Args; !slices.Contains(args, "forge-installer.jar") || !slices.Contains(args, "--installServer") {
		t.Errorf("forge install %v", args)
	}
	q := &ServerConfig{ID: "q", Kind: "quilt", Version: "1.21.4", Loader: "0.28.4", MemoryMB: 4096}
	if args := serverCommand(cfg, q, "java").Args; !slices.Contains(args, "quilt-server-launch.jar") {
		t.Errorf("quilt start %v", args)
	}
	if args := strings.Join(installerCommand(cfg, q, "java").Args, " "); !strings.Contains(args, "quilt-installer.jar install server 1.21.4 0.28.4 --download-server --install-dir=.") {
		t.Errorf("quilt install %s", args)
	}
	p := &ServerConfig{ID: "p", Kind: "purpur", Version: "1.21.4", MemoryMB: 2048}
	if args := serverCommand(cfg, p, "java").Args; !slices.Contains(args, "server.jar") {
		t.Errorf("purpur start %v", args)
	}
}
