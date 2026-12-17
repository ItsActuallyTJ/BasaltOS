package main

import (
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// PaperMC asks API users to identify themselves with a contact address.
// Put your project's URL here before you publish a release.
var userAgent = "basaltos-prototype/" + version + " (+https://example.invalid/set-your-project-url)"

// A Provider knows where one kind of server software comes from. BasaltOS
// never ships game files: each box downloads them from the official source.
type Provider interface {
	Versions(ctx context.Context) ([]GameVersion, error)
	Resolve(ctx context.Context, version string) (*Artifact, error)
}

type GameVersion struct {
	ID      string `json:"id"`
	Channel string `json:"channel"` // stable, beta, alpha, or "" when not looked up
	Default bool   `json:"default"`
}

type Artifact struct {
	URL     string
	SHA256  string
	SHA1    string
	SHA512  string
	Build   string
	Channel string
	Java    int
	Flags   []string
}

var providers = map[string]Provider{
	"paper":   cached(&paper{}),
	"fabric":  cached(&fabric{}),
	"vanilla": cached(&vanilla{}),
}

// Java 17 (Minecraft 1.18) is the oldest generation we offer: it also runs on
// the bundled Java 21. Earlier versions would need Java 8 to 16 as well.
const oldestJava = 17

var (
	oldestRelease  = time.Date(2021, 11, 30, 0, 0, 0, 0, time.UTC) // Minecraft 1.18
	releaseVersion = regexp.MustCompile(`^\d+(\.\d+){1,3}$`)
	httpClient     = &http.Client{Timeout: 30 * time.Second}
)

func getJSON(ctx context.Context, u string, out any) error {
	req, err := http.NewRequestWithContext(ctx, "GET", u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", userAgent)
	res, err := httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("could not reach %s: %w", req.URL.Host, err)
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return fmt.Errorf("%s answered %s", req.URL.Host, res.Status)
	}
	return json.NewDecoder(io.LimitReader(res.Body, 32<<20)).Decode(out)
}

// ---- Paper ---------------------------------------------------------------

type paper struct{}

const paperAPI = "https://fill.papermc.io/v3/projects/paper"

type paperBuild struct {
	ID        int    `json:"id"`
	Channel   string `json:"channel"`
	Downloads map[string]struct {
		URL       string            `json:"url"`
		Checksums map[string]string `json:"checksums"`
	} `json:"downloads"`
}

type paperVersion struct {
	Version struct {
		ID   string `json:"id"`
		Java struct {
			Version struct{ Minimum int }          `json:"version"`
			Flags   struct{ Recommended []string } `json:"flags"`
		} `json:"java"`
	} `json:"version"`
}

func (p *paper) Versions(ctx context.Context) ([]GameVersion, error) {
	var r struct {
		Versions []paperVersion `json:"versions"`
	}
	if err := getJSON(ctx, paperAPI+"/versions", &r); err != nil {
		return nil, err
	}
	var out []GameVersion
	for _, v := range r.Versions {
		if releaseVersion.MatchString(v.Version.ID) && v.Version.Java.Version.Minimum >= oldestJava {
			out = append(out, GameVersion{ID: v.Version.ID})
		}
	}
	// The newest Minecraft release often has only alpha builds for a while.
	// Look up the recent ones so the default is a build Paper calls stable.
	var wg sync.WaitGroup
	for i := range out[:min(len(out), 5)] {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if b, err := p.bestBuild(ctx, out[i].ID); err == nil {
				out[i].Channel = strings.ToLower(b.Channel)
			}
		}()
	}
	wg.Wait()
	for i := range out {
		if out[i].Channel == "stable" {
			out[i].Default = true
			break
		}
	}
	return out, nil
}

// bestBuild returns the newest stable build, or the newest of any kind.
func (p *paper) bestBuild(ctx context.Context, v string) (*paperBuild, error) {
	var stable []paperBuild
	base := paperAPI + "/versions/" + url.PathEscape(v) + "/builds"
	if err := getJSON(ctx, base+"?channel=STABLE", &stable); err != nil {
		return nil, err
	}
	if len(stable) > 0 {
		best := &stable[0]
		for i := range stable {
			if stable[i].ID > best.ID {
				best = &stable[i]
			}
		}
		return best, nil
	}
	var latest paperBuild
	if err := getJSON(ctx, base+"/latest", &latest); err != nil {
		return nil, err
	}
	return &latest, nil
}

func (p *paper) Resolve(ctx context.Context, v string) (*Artifact, error) {
	var info paperVersion
	if err := getJSON(ctx, paperAPI+"/versions/"+url.PathEscape(v), &info); err != nil {
		return nil, err
	}
	b, err := p.bestBuild(ctx, v)
	if err != nil {
		return nil, err
	}
	d, ok := b.Downloads["server:default"]
	if !ok || d.Checksums["sha256"] == "" {
		return nil, errors.New("Paper has no server download for " + v)
	}
	return &Artifact{URL: d.URL, SHA256: d.Checksums["sha256"], Build: "build " + strconv.Itoa(b.ID),
		Channel: strings.ToLower(b.Channel), Java: info.Version.Java.Version.Minimum,
		Flags: safeFlags(info.Version.Java.Flags.Recommended)}, nil
}

// safeFlags lets a remote service tune the JVM, but not make it load or run
// anything: only -XX options that are a switch or a plain value get through.
var tuningFlag = regexp.MustCompile(`^-XX:(\+|-)?[A-Za-z0-9]+(=[0-9]+[kKmMgG]?)?$`)

func safeFlags(in []string) []string {
	var out []string
	for _, f := range in {
		if tuningFlag.MatchString(f) {
			out = append(out, f)
		}
	}
	return out
}

// ---- Vanilla -------------------------------------------------------------

type vanilla struct{}

type mojangVersion struct {
	ID          string    `json:"id"`
	Type        string    `json:"type"`
	URL         string    `json:"url"`
	ReleaseTime time.Time `json:"releaseTime"`
}

func mojangReleases(ctx context.Context) ([]mojangVersion, error) {
	var m struct {
		Versions []mojangVersion `json:"versions"`
	}
	if err := getJSON(ctx, "https://piston-meta.mojang.com/mc/game/version_manifest_v2.json", &m); err != nil {
		return nil, err
	}
	var out []mojangVersion
	for _, v := range m.Versions {
		if v.Type == "release" && !v.ReleaseTime.Before(oldestRelease) {
			out = append(out, v)
		}
	}
	return out, nil
}

func (*vanilla) Versions(ctx context.Context) ([]GameVersion, error) {
	rel, err := mojangReleases(ctx)
	if err != nil {
		return nil, err
	}
	var out []GameVersion
	for i, v := range rel {
		out = append(out, GameVersion{ID: v.ID, Channel: "stable", Default: i == 0})
	}
	return out, nil
}

func (*vanilla) Resolve(ctx context.Context, v string) (*Artifact, error) {
	rel, err := mojangReleases(ctx)
	if err != nil {
		return nil, err
	}
	for _, m := range rel {
		if m.ID != v {
			continue
		}
		var d struct {
			JavaVersion struct{ MajorVersion int } `json:"javaVersion"`
			Downloads   struct {
				Server struct{ SHA1, URL string } `json:"server"`
			} `json:"downloads"`
		}
		if err := getJSON(ctx, m.URL, &d); err != nil {
			return nil, err
		}
		if d.Downloads.Server.URL == "" || d.Downloads.Server.SHA1 == "" {
			return nil, errors.New("Mojang has no server download for " + v)
		}
		return &Artifact{URL: d.Downloads.Server.URL, SHA1: d.Downloads.Server.SHA1, Build: "release",
			Channel: "stable", Java: d.JavaVersion.MajorVersion}, nil
	}
	return nil, errors.New("unknown Minecraft version " + v)
}

// ---- Fabric --------------------------------------------------------------

type fabric struct{}

const fabricAPI = "https://meta.fabricmc.net/v2/versions"

type fabricVersion struct {
	Version string `json:"version"`
	Stable  bool   `json:"stable"`
}

func (*fabric) Versions(ctx context.Context) ([]GameVersion, error) {
	var game []fabricVersion
	if err := getJSON(ctx, fabricAPI+"/game", &game); err != nil {
		return nil, err
	}
	rel, err := mojangReleases(ctx)
	if err != nil {
		return nil, err
	}
	supported := map[string]bool{}
	for _, v := range rel {
		supported[v.ID] = true
	}
	var out []GameVersion
	for _, g := range game {
		if g.Stable && supported[g.Version] {
			out = append(out, GameVersion{ID: g.Version, Channel: "stable", Default: len(out) == 0})
		}
	}
	return out, nil
}

func newestStable(ctx context.Context, u string) (string, error) {
	var l []fabricVersion
	if err := getJSON(ctx, u, &l); err != nil {
		return "", err
	}
	for _, v := range l {
		if v.Stable {
			return v.Version, nil
		}
	}
	return "", errors.New("Fabric lists no stable release")
}

func (*fabric) Resolve(ctx context.Context, v string) (*Artifact, error) {
	base, err := (&vanilla{}).Resolve(ctx, v) // for the Java version
	if err != nil {
		return nil, err
	}
	loader, err := newestStable(ctx, fabricAPI+"/loader")
	if err != nil {
		return nil, err
	}
	installer, err := newestStable(ctx, fabricAPI+"/installer")
	if err != nil {
		return nil, err
	}
	// Fabric builds this launcher on request and publishes no checksum for
	// it, so HTTPS is the only protection on this one download.
	return &Artifact{URL: fabricAPI + "/loader/" + url.PathEscape(v) + "/" + url.PathEscape(loader) + "/" + url.PathEscape(installer) + "/server/jar",
		Build: "loader " + loader, Channel: "stable", Java: base.Java}, nil
}

// ---- Version list cache --------------------------------------------------

type cache struct {
	Provider
	mu   sync.Mutex
	at   time.Time
	list []GameVersion
}

func cached(p Provider) *cache { return &cache{Provider: p} }

func (c *cache) Versions(ctx context.Context) ([]GameVersion, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.list != nil && time.Since(c.at) < 10*time.Minute {
		return c.list, nil
	}
	l, err := c.Provider.Versions(ctx)
	if err != nil {
		return nil, err
	}
	c.list, c.at = l, time.Now()
	return l, nil
}

// ---- Download ------------------------------------------------------------

// download saves a to a new file at path, or leaves nothing there.
func download(ctx context.Context, a *Artifact, path string, progress func(done, total int64)) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	err = downloadTo(ctx, a, f, progress)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(path)
	}
	return err
}

// downloadTo writes a to f and fails if the checksum does not match.
func downloadTo(ctx context.Context, a *Artifact, f *os.File, progress func(done, total int64)) error {
	if !strings.HasPrefix(a.URL, "https://") {
		return errors.New("refusing a download that is not HTTPS")
	}
	req, err := http.NewRequestWithContext(ctx, "GET", a.URL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", userAgent)
	res, err := (&http.Client{Timeout: 30 * time.Minute}).Do(req)
	if err != nil {
		return fmt.Errorf("download failed: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return fmt.Errorf("download failed: %s answered %s", req.URL.Host, res.Status)
	}
	var h hash.Hash
	want := ""
	switch {
	case a.SHA512 != "":
		h, want = sha512.New(), a.SHA512
	case a.SHA256 != "":
		h, want = sha256.New(), a.SHA256
	case a.SHA1 != "":
		h, want = sha1.New(), a.SHA1
	}
	var w io.Writer = f
	if h != nil {
		w = io.MultiWriter(f, h)
	}
	n, err := io.Copy(w, io.TeeReader(res.Body, &counter{total: res.ContentLength, fn: progress}))
	if err != nil {
		return fmt.Errorf("download was interrupted: %w", err)
	}
	if n == 0 {
		return errors.New("download was empty")
	}
	if h != nil && !strings.EqualFold(hex.EncodeToString(h.Sum(nil)), want) {
		return errors.New("the download did not match its published checksum, so it was discarded")
	}
	return f.Sync()
}

type counter struct {
	done, total int64
	fn          func(done, total int64)
}

func (c *counter) Write(p []byte) (int, error) {
	c.done += int64(len(p))
	if c.fn != nil {
		c.fn(c.done, c.total)
	}
	return len(p), nil
}
