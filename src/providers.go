package main

import (
	"context"
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// PaperMC asks API users to identify themselves with a way to reach them.
// If you publish your own version, put your project's address here.
var userAgent = "BasaltOS/" + version + " (+https://github.com/ItsActuallyTJ/BasaltOS)"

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
	MD5     string // only where nothing stronger is published (Purpur)
	Build   string
	Channel string
	Java    int
	Flags   []string
	Loader  string // the exact NeoForge build, which its start files are named after
}

var neoforgeProvider = &neoforge{}

var providers = map[string]Provider{
	"paper":    cached(&paper{}),
	"fabric":   cached(&fabric{}),
	"vanilla":  cached(&vanilla{}),
	"neoforge": cached(neoforgeProvider),
	"purpur":   cached(&purpur{}),
	"forge":    cached(forgeProvider),
	"quilt":    cached(quiltProvider),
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

// ---- NeoForge -------------------------------------------------------------

type neoforge struct{}

const neoforgeMaven = "https://maven.neoforged.net/releases/net/neoforged/neoforge"

// neoforgeBuild is a NeoForge version as it appears in file names. Checking
// it keeps a stored or uploaded one from being read as a path.
var neoforgeBuild = regexp.MustCompile(`^[0-9]+(\.[0-9]+){2,3}(-beta)?$`)

// neoforgeMC tells which Minecraft version a NeoForge build is for. Builds
// for 1.20.2 to 1.21.x are named after the part behind "1." (21.1.77 is for
// 1.21.1). From Minecraft 26.1 on they carry the whole version, with a zero
// where a release has no third number (26.4.0.34 is for 26.4).
func neoforgeMC(build string) string {
	if !neoforgeBuild.MatchString(build) {
		return ""
	}
	base, _, _ := strings.Cut(build, "-")
	p := strings.Split(base, ".")
	if n, _ := strconv.Atoi(p[0]); n >= 25 {
		if len(p) != 4 {
			return ""
		}
		mc := p[0] + "." + p[1]
		if p[2] != "0" {
			mc += "." + p[2]
		}
		return mc
	}
	if len(p) != 3 {
		return ""
	}
	mc := "1." + p[0]
	if p[1] != "0" {
		mc += "." + p[1]
	}
	return mc
}

// newerBuild compares two builds number by number.
func newerBuild(a, b string) bool {
	pa := strings.Split(strings.SplitN(a, "-", 2)[0], ".")
	pb := strings.Split(strings.SplitN(b, "-", 2)[0], ".")
	for i := 0; i < len(pa) && i < len(pb); i++ {
		x, _ := strconv.Atoi(pa[i])
		y, _ := strconv.Atoi(pb[i])
		if x != y {
			return x > y
		}
	}
	return len(pa) > len(pb)
}

func (*neoforge) builds(ctx context.Context) ([]string, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", neoforgeMaven+"/maven-metadata.xml", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", userAgent)
	res, err := httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("could not reach %s: %w", req.URL.Host, err)
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return nil, fmt.Errorf("%s answered %s", req.URL.Host, res.Status)
	}
	var m struct {
		Versions []string `xml:"versioning>versions>version"`
	}
	if err := xml.NewDecoder(io.LimitReader(res.Body, 8<<20)).Decode(&m); err != nil {
		return nil, errors.New("NeoForge's version list could not be read")
	}
	var out []string
	for _, v := range m.Versions {
		if neoforgeMC(v) != "" {
			out = append(out, v)
		}
	}
	return out, nil
}

// pickBuild prefers the newest stable build for a Minecraft version, and
// takes the newest beta when there is nothing else.
func pickBuild(builds []string, mc string) string {
	best, beta := "", ""
	for _, b := range builds {
		if neoforgeMC(b) != mc {
			continue
		}
		if strings.HasSuffix(b, "-beta") {
			if beta == "" || newerBuild(b, beta) {
				beta = b
			}
		} else if best == "" || newerBuild(b, best) {
			best = b
		}
	}
	if best == "" {
		return beta
	}
	return best
}

func (n *neoforge) Versions(ctx context.Context) ([]GameVersion, error) {
	builds, err := n.builds(ctx)
	if err != nil {
		return nil, err
	}
	rel, err := mojangReleases(ctx)
	if err != nil {
		return nil, err
	}
	var out []GameVersion
	for _, r := range rel {
		b := pickBuild(builds, r.ID)
		if b == "" {
			continue
		}
		v := GameVersion{ID: r.ID, Channel: "stable"}
		if strings.HasSuffix(b, "-beta") {
			v.Channel = "beta"
		}
		out = append(out, v)
	}
	for i := range out {
		if out[i].Channel == "stable" {
			out[i].Default = true
			break
		}
	}
	return out, nil
}

func (n *neoforge) Resolve(ctx context.Context, mc string) (*Artifact, error) {
	return n.resolveBuild(ctx, mc, "")
}

// resolveBuild finds the installer for one NeoForge build, or for the best
// one for a Minecraft version when build is empty. A modpack names the exact
// build it was made with.
func (n *neoforge) resolveBuild(ctx context.Context, mc, build string) (*Artifact, error) {
	builds, err := n.builds(ctx)
	if err != nil {
		return nil, err
	}
	if build == "" {
		if build = pickBuild(builds, mc); build == "" {
			return nil, errors.New("NeoForge has no build for Minecraft " + mc + " yet.")
		}
	} else if !slices.Contains(builds, build) {
		return nil, errors.New("NeoForge " + build + " doesn't exist, or was withdrawn.")
	} else if mc != neoforgeMC(build) {
		return nil, errors.New("NeoForge " + build + " is for Minecraft " + neoforgeMC(build) + ", not " + mc + ".")
	}
	base, err := (&vanilla{}).Resolve(ctx, mc) // for the Java version
	if err != nil {
		return nil, err
	}
	u := neoforgeMaven + "/" + build + "/neoforge-" + build + "-installer.jar"
	sum, err := getText(ctx, u+".sha256")
	if err != nil || len(sum) != 64 {
		return nil, errors.New("NeoForge's checksum for " + build + " could not be read")
	}
	a := &Artifact{URL: u, SHA256: sum, Build: "build " + build, Channel: "stable", Java: base.Java, Loader: build}
	if strings.HasSuffix(build, "-beta") {
		a.Channel = "beta"
	}
	return a, nil
}

func getText(ctx context.Context, u string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", u, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", userAgent)
	res, err := httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return "", fmt.Errorf("%s answered %s", req.URL.Host, res.Status)
	}
	b, err := io.ReadAll(io.LimitReader(res.Body, 4096))
	return strings.TrimSpace(string(b)), err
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

// stallTimeout is how long a download may go without receiving anything.
// Without it a broken connection sat at 0% until the 30-minute limit.
var stallTimeout = time.Minute

var errStalled = errors.New("stalled")

// downloadTo writes a to f and fails if the checksum does not match.
func downloadTo(ctx context.Context, a *Artifact, f *os.File, progress func(done, total int64)) error {
	if !strings.HasPrefix(a.URL, "https://") {
		return errors.New("refusing a download that is not HTTPS")
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	idle := time.AfterFunc(stallTimeout, func() { cancel(errStalled) })
	defer idle.Stop()
	err := downloadBody(ctx, a, f, func(done, total int64) {
		idle.Reset(stallTimeout)
		if progress != nil {
			progress(done, total)
		}
	})
	if err != nil && errors.Is(context.Cause(ctx), errStalled) {
		host := a.URL
		if u, perr := url.Parse(a.URL); perr == nil {
			host = u.Host
		}
		return fmt.Errorf("the download stopped: nothing arrived from %s for a minute. Check this PC's network connection, then try again", host)
	}
	return err
}

func downloadBody(ctx context.Context, a *Artifact, f *os.File, progress func(done, total int64)) error {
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
	case a.MD5 != "":
		h, want = md5.New(), a.MD5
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

// ---- Purpur ---------------------------------------------------------------

// Purpur is Paper with more settings, and runs the same plugins. Its API
// publishes an MD5 for each build, which is what there is to check.
type purpur struct{}

const purpurAPI = "https://api.purpurmc.org/v2/purpur"

func (*purpur) Versions(ctx context.Context) ([]GameVersion, error) {
	var list struct {
		Versions []string `json:"versions"`
	}
	if err := getJSON(ctx, purpurAPI, &list); err != nil {
		return nil, err
	}
	have := map[string]bool{}
	for _, v := range list.Versions {
		have[v] = true
	}
	rel, err := mojangReleases(ctx)
	if err != nil {
		return nil, err
	}
	var out []GameVersion
	for _, r := range rel {
		if have[r.ID] {
			out = append(out, GameVersion{ID: r.ID, Channel: "stable", Default: len(out) == 0})
		}
	}
	return out, nil
}

var purpurBuild = regexp.MustCompile(`^[0-9]{1,6}$`)

func (*purpur) Resolve(ctx context.Context, v string) (*Artifact, error) {
	if !releaseVersion.MatchString(v) {
		return nil, errors.New("that isn't a Minecraft version")
	}
	base, err := (&vanilla{}).Resolve(ctx, v) // for the Java version
	if err != nil {
		return nil, err
	}
	var b struct {
		Build  string `json:"build"`
		Result string `json:"result"`
		MD5    string `json:"md5"`
	}
	if err := getJSON(ctx, purpurAPI+"/"+v+"/latest", &b); err != nil {
		return nil, err
	}
	if !purpurBuild.MatchString(b.Build) || b.Result != "SUCCESS" || len(b.MD5) != 32 {
		return nil, errors.New("Purpur has no working build for Minecraft " + v + " yet.")
	}
	return &Artifact{URL: purpurAPI + "/" + v + "/" + b.Build + "/download", MD5: b.MD5, Build: "build " + b.Build, Channel: "stable", Java: base.Java}, nil
}

// ---- Forge ----------------------------------------------------------------

// Forge, for the many modpacks made before NeoForge. Like NeoForge, its
// installer puts the server together, inside the game's sandbox.
type forge struct{}

const (
	forgeMaven  = "https://maven.minecraftforge.net/net/minecraftforge/forge"
	forgePromos = "https://files.minecraftforge.net/net/minecraftforge/forge/promotions_slim.json"
)

var forgeProvider = &forge{}

// forgeBuild is Forge's own version, such as 47.4.32, which together with
// the Minecraft version names its files.
var forgeBuild = regexp.MustCompile(`^[0-9]{1,3}(\.[0-9]{1,4}){1,3}$`)

// promos lists the build Forge recommends for each Minecraft version, or its
// newest when none is recommended yet.
func (*forge) promos(ctx context.Context) (map[string]string, map[string]bool, error) {
	var p struct {
		Promos map[string]string `json:"promos"`
	}
	if err := getJSON(ctx, forgePromos, &p); err != nil {
		return nil, nil, err
	}
	best, recommended := map[string]string{}, map[string]bool{}
	for k, b := range p.Promos {
		mc, kind, ok := strings.Cut(k, "-")
		if !ok || !releaseVersion.MatchString(mc) || !forgeBuild.MatchString(b) {
			continue
		}
		if kind == "recommended" {
			best[mc], recommended[mc] = b, true
		} else if kind == "latest" && !recommended[mc] {
			best[mc] = b
		}
	}
	return best, recommended, nil
}

func (f *forge) Versions(ctx context.Context) ([]GameVersion, error) {
	best, rec, err := f.promos(ctx)
	if err != nil {
		return nil, err
	}
	rel, err := mojangReleases(ctx)
	if err != nil {
		return nil, err
	}
	var out []GameVersion
	for _, r := range rel {
		if best[r.ID] == "" {
			continue
		}
		v := GameVersion{ID: r.ID, Channel: "stable"}
		if !rec[r.ID] {
			v.Channel = "beta" // Forge hasn't recommended a build for it yet
		}
		out = append(out, v)
	}
	for i := range out {
		if out[i].Channel == "stable" {
			out[i].Default = true
			break
		}
	}
	return out, nil
}

func (f *forge) Resolve(ctx context.Context, mc string) (*Artifact, error) {
	return f.resolveBuild(ctx, mc, "")
}

// resolveBuild finds the installer for one Forge build, or the recommended
// one for a Minecraft version when build is empty.
func (f *forge) resolveBuild(ctx context.Context, mc, build string) (*Artifact, error) {
	if !releaseVersion.MatchString(mc) {
		return nil, errors.New("that isn't a Minecraft version")
	}
	channel := "stable"
	if build == "" {
		best, rec, err := f.promos(ctx)
		if err != nil {
			return nil, err
		}
		if build = best[mc]; build == "" {
			return nil, errors.New("Forge has no build for Minecraft " + mc + ".")
		}
		if !rec[mc] {
			channel = "beta"
		}
	} else if !forgeBuild.MatchString(build) {
		return nil, errors.New("Forge " + build + " isn't a version BasaltOS recognizes.")
	}
	base, err := (&vanilla{}).Resolve(ctx, mc) // for the Java version
	if err != nil {
		return nil, err
	}
	full := mc + "-" + build
	u := forgeMaven + "/" + full + "/forge-" + full + "-installer.jar"
	a := &Artifact{URL: u, Build: "Forge " + build, Channel: channel, Java: base.Java, Loader: build}
	if sum, err := getText(ctx, u+".sha256"); err == nil && len(sum) == 64 {
		a.SHA256 = sum
	} else if sum, err := getText(ctx, u+".sha1"); err == nil && len(sum) == 40 {
		a.SHA1 = sum
	} else {
		return nil, errors.New("Forge " + build + " for Minecraft " + mc + " doesn't exist, or its checksum couldn't be read.")
	}
	return a, nil
}

// ---- Quilt ----------------------------------------------------------------

// Quilt runs most Fabric mods as well as its own. Its installer puts the
// server together, inside the game's sandbox, downloading Minecraft itself.
type quilt struct{}

const quiltMeta = "https://meta.quiltmc.org/v3/versions"

var quiltProvider = &quilt{}

var quiltLoader = regexp.MustCompile(`^[0-9]+(\.[0-9]+){1,3}$`) // stable releases only

func (*quilt) Versions(ctx context.Context) ([]GameVersion, error) {
	var game []fabricVersion
	if err := getJSON(ctx, quiltMeta+"/game", &game); err != nil {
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

func (q *quilt) Resolve(ctx context.Context, mc string) (*Artifact, error) {
	return q.resolveBuild(ctx, mc, "")
}

func (*quilt) resolveBuild(ctx context.Context, mc, loader string) (*Artifact, error) {
	if !releaseVersion.MatchString(mc) {
		return nil, errors.New("that isn't a Minecraft version")
	}
	base, err := (&vanilla{}).Resolve(ctx, mc) // for the Java version
	if err != nil {
		return nil, err
	}
	if loader == "" {
		var l []struct {
			Version string `json:"version"`
		}
		if err := getJSON(ctx, quiltMeta+"/loader", &l); err != nil {
			return nil, err
		}
		for _, v := range l { // newest first
			if quiltLoader.MatchString(v.Version) {
				loader = v.Version
				break
			}
		}
		if loader == "" {
			return nil, errors.New("Quilt lists no stable loader")
		}
	} else if !quiltLoader.MatchString(loader) {
		return nil, errors.New("Quilt loader " + loader + " isn't a version BasaltOS recognizes.")
	}
	var inst []struct {
		URL     string `json:"url"`
		Version string `json:"version"`
	}
	if err := getJSON(ctx, quiltMeta+"/installer", &inst); err != nil {
		return nil, err
	}
	if len(inst) == 0 || !strings.HasPrefix(inst[0].URL, "https://maven.quiltmc.org/") || !strings.HasSuffix(inst[0].URL, ".jar") {
		return nil, errors.New("Quilt's installer list could not be read")
	}
	a := &Artifact{URL: inst[0].URL, Build: "loader " + loader, Channel: "stable", Java: base.Java, Loader: loader}
	if sum, err := getText(ctx, a.URL+".sha256"); err == nil && len(sum) == 64 {
		a.SHA256 = sum
	} else if sum, err := getText(ctx, a.URL+".sha1"); err == nil && len(sum) == 40 {
		a.SHA1 = sum
	} // else HTTPS is the only protection, as for Fabric's launcher
	return a, nil
}

// buildResolvers know an exact loader build, as a modpack or a backup names.
var buildResolvers = map[string]interface {
	resolveBuild(ctx context.Context, mc, build string) (*Artifact, error)
}{"neoforge": neoforgeProvider, "forge": forgeProvider, "quilt": quiltProvider}
