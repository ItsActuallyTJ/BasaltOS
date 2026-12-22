package main

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// jarBytes makes a jar of name, content pairs.
func jarBytes(t *testing.T, pairs ...string) []byte {
	t.Helper()
	var b bytes.Buffer
	z := zip.NewWriter(&b)
	for i := 0; i+1 < len(pairs); i += 2 {
		e, _ := z.Create(pairs[i])
		e.Write([]byte(pairs[i+1]))
	}
	z.Close()
	return b.Bytes()
}

const geyserDefaultConfig = "bedrock:\n  address: 0.0.0.0\n  port: 19132\n  clone-remote-port: false\nmetrics:\n  uuid: generateduuid\nconfig-version: 4\n"

// fakeGeyserMC answers like Modrinth and GeyserMC's download site, with
// real jars and their checksums. It returns what was asked for.
func fakeGeyserMC(t *testing.T, kind string) *[]string {
	t.Helper()
	meta := map[string]string{"paper": "plugin.yml", "fabric": "fabric.mod.json", "neoforge": "META-INF/neoforge.mods.toml"}[kind]
	files := map[string][]byte{
		"/geyser.jar":       jarBytes(t, meta, "name: Geyser\nversion: 2.12.2\n", "config.yml", geyserDefaultConfig),
		"/floodgate.jar":    jarBytes(t, meta, "name: floodgate\nversion: 2.2.5\n"),
		"/fabric-api.jar":   jarBytes(t, meta, "name: Fabric API\n"),
		"/floodgate-spigot": jarBytes(t, "plugin.yml", "name: floodgate\nversion: 2.2.5\n"),
	}
	version := func(file, name string, deps ...string) []byte {
		sum := sha512.Sum512(files[file])
		d := []map[string]string{}
		for _, p := range deps {
			d = append(d, map[string]string{"project_id": p, "dependency_type": "required"})
		}
		b, _ := json.Marshal([]map[string]any{{"version_type": "release", "dependencies": d,
			"files": []map[string]any{{"url": "https://cdn.modrinth.com/data" + file, "filename": name, "primary": true, "hashes": map[string]string{"sha512": hex.EncodeToString(sum[:])}}}}})
		return b
	}
	var asked []string
	old, oldDefault := httpClient.Transport, http.DefaultTransport
	t.Cleanup(func() { httpClient.Transport, http.DefaultTransport = old, oldDefault })
	fake := roundTrip(func(r *http.Request) (*http.Response, error) {
		asked = append(asked, r.URL.Host+r.URL.Path)
		var body []byte
		switch {
		case r.URL.Host == "api.modrinth.com" && strings.HasPrefix(r.URL.Path, "/v2/project/"+geyserProject+"/"):
			if kind == "fabric" {
				body = version("/geyser.jar", "Geyser-Fabric.jar", "P7dR8mSH")
			} else {
				body = version("/geyser.jar", "Geyser-Spigot.jar")
			}
		case r.URL.Host == "api.modrinth.com" && strings.HasPrefix(r.URL.Path, "/v2/project/"+floodgateProject+"/"):
			body = version("/floodgate.jar", "Floodgate-Fabric.jar", "P7dR8mSH")
		case r.URL.Host == "api.modrinth.com" && strings.HasPrefix(r.URL.Path, "/v2/project/P7dR8mSH/"):
			body = version("/fabric-api.jar", "fabric-api.jar")
		case r.URL.Host == "cdn.modrinth.com":
			body = files[strings.TrimPrefix(r.URL.Path, "/data")]
		case r.URL.Host == "download.geysermc.org" && strings.HasSuffix(r.URL.Path, "/builds/latest"):
			sum := sha256.Sum256(files["/floodgate-spigot"])
			body, _ = json.Marshal(map[string]any{"version": "2.2.5", "build": 143,
				"downloads": map[string]any{"spigot": map[string]string{"name": "floodgate-spigot.jar", "sha256": hex.EncodeToString(sum[:])}}})
		case r.URL.Host == "download.geysermc.org" && r.URL.Path == "/v2/projects/floodgate/versions/2.2.5/builds/143/downloads/spigot":
			body = files["/floodgate-spigot"]
		default:
			return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader("")), Header: http.Header{}}, nil
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(body)), Header: http.Header{}, ContentLength: int64(len(body)), Request: r}, nil
	})
	httpClient.Transport, http.DefaultTransport = fake, fake // downloads use the default one
	return &asked
}

func TestBedrockOnPaper(t *testing.T) {
	a, h, ck, dir := signedInApp(t)
	asked := fakeGeyserMC(t, "paper")
	if w := call(h, "PUT", "/api/servers/s/bedrock", `{"on":true}`, ck); w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	s := a.store.server("s")
	if !s.Bedrock || s.Addons["Geyser-Spigot.jar"] != geyserProject || s.Addons["floodgate-spigot.jar"] != floodgatePaper {
		t.Fatalf("settings %+v", s)
	}
	for _, f := range []string{"plugins/Geyser-Spigot.jar", "plugins/floodgate-spigot.jar"} {
		if _, err := os.Stat(filepath.Join(dir, f)); err != nil {
			t.Errorf("%s: %v", f, err)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "plugins/Geyser-Spigot/config.yml")); !strings.Contains(string(b), "  clone-remote-port: true\n") || !strings.Contains(string(b), "config-version: 4") {
		t.Errorf("config before the first start:\n%s", b)
	}
	if !strings.Contains(strings.Join(*asked, " "), "download.geysermc.org/v2/projects/floodgate/versions/2.2.5/builds/143/downloads/spigot") {
		t.Errorf("asked %v", *asked)
	}
	w := call(h, "GET", "/api/overview", "", ck)
	if !strings.Contains(w.Body.String(), `"bedrock":true`) {
		t.Error("the page isn't told Bedrock players can join")
	}

	// Geyser rewrote its config with its own port; the next start puts the
	// shared port back, and leaves the rest alone.
	cfgFile := filepath.Join(dir, "plugins/Geyser-Spigot/config.yml")
	os.WriteFile(cfgFile, []byte("bedrock:\n  address: 0.0.0.0\n  port: 19132\n  clone-remote-port: false\n  motd1: \"Geyser\"\nremote:\n  auth-type: online\n"), 0o644)
	if err := a.mgr.geyserSettings(a.store.server("s"), ""); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(cfgFile); string(b) != "bedrock:\n  address: 0.0.0.0\n  port: 19132\n  clone-remote-port: true\n  motd1: \"Geyser\"\nremote:\n  auth-type: online\n" {
		t.Errorf("patched config:\n%s", b)
	}

	if w := call(h, "PUT", "/api/servers/s/bedrock", `{"on":false}`, ck); w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if s := a.store.server("s"); s.Bedrock || len(s.Addons) != 0 {
		t.Errorf("after turning off: %+v", s)
	}
	if _, err := os.Stat(filepath.Join(dir, "plugins/Geyser-Spigot.jar")); err == nil {
		t.Error("Geyser is still there")
	}
	if _, err := os.Stat(cfgFile); err != nil {
		t.Error("Geyser's settings were thrown away")
	}
}

func TestBedrockOnFabric(t *testing.T) {
	a, _, _, dir := signedInApp(t)
	a.store.updateServer("s", func(c *ServerConfig) { c.Kind = "fabric" })
	fakeGeyserMC(t, "fabric")
	if err := a.mgr.setBedrock(context.Background(), "s", true); err != nil {
		t.Fatal(err)
	}
	s := a.store.server("s")
	if s.Addons["Geyser-Fabric.jar"] != geyserProject || s.Addons["Floodgate-Fabric.jar"] != floodgateProject || s.Addons["fabric-api.jar"] != "P7dR8mSH" {
		t.Errorf("addons %v", s.Addons)
	}
	// Its jar has the config it would write itself: that, with the shared port.
	if b, _ := os.ReadFile(filepath.Join(dir, "config/Geyser-Fabric/config.yml")); string(b) != strings.Replace(geyserDefaultConfig, "clone-remote-port: false", "clone-remote-port: true", 1) {
		t.Errorf("config:\n%s", b)
	}
	// Turning off takes Geyser and Floodgate, not the Fabric API other mods use.
	a.mgr.setBedrock(context.Background(), "s", false)
	if s := a.store.server("s"); len(s.Addons) != 1 || s.Addons["fabric-api.jar"] == "" {
		t.Errorf("after turning off: %v", s.Addons)
	}
}

func TestBedrockRefusals(t *testing.T) {
	a, _, _, _ := signedInApp(t)
	a.store.updateServer("s", func(c *ServerConfig) { c.Kind = "vanilla" })
	if err := a.mgr.setBedrock(context.Background(), "s", true); err == nil || !strings.Contains(err.Error(), "Paper, Purpur, Fabric and NeoForge") {
		t.Errorf("vanilla: %v", err)
	}
	a.store.updateServer("s", func(c *ServerConfig) { c.Kind = "paper" })
	old := httpClient.Transport
	t.Cleanup(func() { httpClient.Transport = old })
	httpClient.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("[]")), Header: http.Header{}}, nil
	})
	if err := a.mgr.setBedrock(context.Background(), "s", true); err == nil || !strings.Contains(err.Error(), "Geyser couldn't be installed") {
		t.Errorf("no Geyser for this version: %v", err)
	}
	if a.store.server("s").Bedrock {
		t.Error("switched on although Geyser wasn't installed")
	}
}

// A Geyser that builds its config in code has none in its jar: it gets a
// file with just the shared port, and fills in the rest itself.
func TestGeyserSettingsWithoutDefaults(t *testing.T) {
	a, _, _, dir := signedInApp(t)
	if err := a.mgr.geyserSettings(a.store.server("s"), ""); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "plugins/Geyser-Spigot/config.yml")); !strings.HasSuffix(string(b), "bedrock:\n  clone-remote-port: true\n") {
		t.Errorf("config:\n%s", b)
	}
	// A layout BasaltOS doesn't know is left alone.
	odd := "bedrock:\n  port-mode: own\n"
	os.WriteFile(filepath.Join(dir, "plugins/Geyser-Spigot/config.yml"), []byte(odd), 0o644)
	a.mgr.geyserSettings(a.store.server("s"), "")
	if b, _ := os.ReadFile(filepath.Join(dir, "plugins/Geyser-Spigot/config.yml")); string(b) != odd {
		t.Errorf("changed an unknown config:\n%s", b)
	}
}
