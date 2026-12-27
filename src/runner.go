package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
)

// ---- Java ----------------------------------------------------------------

var (
	javaRelease  = regexp.MustCompile(`(?m)^JAVA_VERSION="(\d+)`)
	javaRelease8 = regexp.MustCompile(`(?m)^JAVA_VERSION="1\.(\d+)`)
	onlyDigits   = regexp.MustCompile(`^[0-9]+$`)
)

// installedJavas maps each major version found on this system, and among
// those BasaltOS downloaded, to its binary.
func installedJavas(cfg Config) map[int]string {
	out := map[int]string{}
	homes, _ := filepath.Glob("/usr/lib/jvm/*")
	homes = append(homes, downloadedJavas(cfg)...)
	if h := os.Getenv("BASALT_JAVA_HOME"); h != "" {
		homes = append(homes, h)
	}
	for _, h := range homes {
		major := javaMajor(h)
		bin := filepath.Join(h, "bin", "java")
		if _, err := os.Stat(bin); major == 0 || err != nil {
			continue
		}
		if _, ok := out[major]; !ok || !strings.HasPrefix(h, "/usr/") {
			out[major] = bin
		}
	}
	return out
}

// downloadedJavas are the folders in use of each Java BasaltOS downloaded:
// the one named in current-<n>, or the folder "<n>" a box from 0.7.0 made.
func downloadedJavas(cfg Config) []string {
	root := javaDir(cfg)
	entries, _ := os.ReadDir(root)
	named := map[string]string{}
	for _, e := range entries {
		n, ok := strings.CutPrefix(e.Name(), "current-")
		if !ok {
			continue
		}
		b, _ := os.ReadFile(filepath.Join(root, e.Name()))
		folder := strings.TrimSpace(string(b))
		if javaFolderName.MatchString(folder) && strings.HasPrefix(folder, n+"-") {
			named[n] = folder
		}
	}
	var out []string
	for _, folder := range named {
		out = append(out, filepath.Join(root, folder))
	}
	for _, e := range entries {
		if _, done := named[e.Name()]; e.IsDir() && !done && onlyDigits.MatchString(e.Name()) {
			out = append(out, filepath.Join(root, e.Name()))
		}
	}
	return out
}

// ---- Process -------------------------------------------------------------

// memoryLimit is the cap for the whole process. Java needs room beyond its
// heap for threads, compiled code and network buffers.
func memoryLimit(heapMB int) int { return heapMB + max(768, heapMB/4) }

func unitName(id string) string { return "basalt-mc-" + id + ".service" }

// serverCommand builds the command that runs one game server.
//
// On the appliance that is a transient systemd unit: the server gets its own
// memory cap and unprivileged user, and can see no files but its own. A bad
// plugin can damage its own world, not the box or the other worlds.
func serverCommand(cfg Config, s *ServerConfig, java string) *exec.Cmd {
	heap := strconv.Itoa(s.MemoryMB) + "M"
	args := append([]string{java, "-Xms" + heap, "-Xmx" + heap}, s.Flags...)
	args = append(args, "-Dfile.encoding=UTF-8")
	if lk, ok := loaders[s.Kind]; ok {
		args = append(args, lk.start(s)...)
	} else {
		args = append(args, "-jar", "server.jar", "nogui")
	}
	return sandboxed(cfg, s, unitName(s.ID), "Game server "+s.ID, args)
}

// loaderKind is a server whose loader's own installer puts it together
// before its first start: NeoForge, Forge and Quilt.
type loaderKind struct {
	name      string
	installer string // what the installer is saved as
	install   func(s *ServerConfig) []string
	start     func(s *ServerConfig) []string
	ready     func(s *ServerConfig) string // a file the installer must leave
}

// The installers of NeoForge and Forge write out the rest of the command
// line. Java reads that file itself, as the game account, in the sandbox.
var loaders = map[string]loaderKind{
	"neoforge": {name: "NeoForge", installer: neoforgeInstaller,
		install: func(*ServerConfig) []string { return []string{"--installServer"} },
		start:   func(s *ServerConfig) []string { return []string{"@" + neoforgeArgsFile(s.Loader), "nogui"} },
		ready:   func(s *ServerConfig) string { return neoforgeArgsFile(s.Loader) }},
	"forge": {name: "Forge", installer: "forge-installer.jar",
		install: func(*ServerConfig) []string { return []string{"--installServer"} },
		start: func(s *ServerConfig) []string {
			if oldForge(s) {
				return []string{"-jar", forgeOldJar(s), "nogui"}
			}
			return []string{"@" + forgeArgsFile(s), "nogui"}
		},
		ready: func(s *ServerConfig) string {
			if oldForge(s) {
				return forgeOldJar(s)
			}
			return forgeArgsFile(s)
		}},
	"quilt": {name: "Quilt", installer: "quilt-installer.jar",
		install: func(s *ServerConfig) []string {
			return []string{"install", "server", s.Version, s.Loader, "--download-server", "--install-dir=."}
		},
		start: func(*ServerConfig) []string { return []string{"-jar", "quilt-server-launch.jar", "nogui"} },
		ready: func(*ServerConfig) string { return "quilt-server-launch.jar" }},
}

const neoforgeInstaller = "neoforge-installer.jar"

func neoforgeArgsFile(build string) string {
	return "libraries/net/neoforged/neoforge/" + build + "/unix_args.txt"
}

// Forge before Minecraft 1.17 leaves one jar to start instead of a file of
// arguments.
func oldForge(s *ServerConfig) bool { return compareDotted(s.Version, "1.17") < 0 }

func forgeOldJar(s *ServerConfig) string { return "forge-" + s.Version + "-" + s.Loader + ".jar" }

func forgeArgsFile(s *ServerConfig) string {
	return "libraries/net/minecraftforge/forge/" + s.Version + "-" + s.Loader + "/unix_args.txt"
}

func installUnitName(id string) string { return "basalt-install-" + id + ".service" }

// installerCommand runs the loader's installer in the same box as the game
// itself, since it is code from the internet like the game server is.
func installerCommand(cfg Config, s *ServerConfig, java string) *exec.Cmd {
	lk := loaders[s.Kind]
	return sandboxed(cfg, s, installUnitName(s.ID), "Installing game server "+s.ID,
		append([]string{java, "-Xmx1G", "-jar", lk.installer}, lk.install(s)...))
}

func sandboxed(cfg Config, s *ServerConfig, unit, description string, args []string) *exec.Cmd {
	dir := cfg.serverDir(s.ID)
	if cfg.Dev {
		c := exec.Command(args[0], args[1:]...)
		c.Dir = dir
		c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		return c
	}
	run := []string{"--quiet", "--pipe", "--wait", "--collect", "--service-type=exec",
		"--unit=" + unit, "--description=" + description}
	for _, p := range []string{
		"User=" + cfg.GameUser, "Group=" + cfg.GameUser,
		"WorkingDirectory=" + dir,
		// Stop when the control service stops, and before it does on shutdown.
		"BindsTo=basaltd.service", "After=basaltd.service",
		"SuccessExitStatus=143", "TimeoutStopSec=90", "KillMode=mixed",
		"MemoryMax=" + strconv.Itoa(memoryLimit(s.MemoryMB)) + "M", "TasksMax=2048",
		"TemporaryFileSystem=/data:ro", "BindPaths=" + dir, "ReadWritePaths=" + dir,
		"InaccessiblePaths=-" + cfg.RunDir,
		"ProtectSystem=strict", "ProtectHome=yes", "PrivateTmp=yes", "PrivateDevices=yes",
		"NoNewPrivileges=yes", "CapabilityBoundingSet=", "RestrictSUIDSGID=yes",
		"ProtectKernelTunables=yes", "ProtectKernelModules=yes", "ProtectKernelLogs=yes",
		"ProtectControlGroups=yes", "ProtectClock=yes", "ProtectHostname=yes", "LockPersonality=yes",
		"RestrictNamespaces=yes", "RestrictRealtime=yes",
		"RestrictAddressFamilies=AF_INET AF_INET6 AF_UNIX AF_NETLINK",
	} {
		run = append(run, "-p", p)
	}
	// A Java that BasaltOS downloaded sits under /data, which the game can't
	// see. It gets that one Java folder, read-only, and nothing beside it.
	if home := filepath.Dir(filepath.Dir(args[0])); strings.HasPrefix(home, javaDir(cfg)+string(filepath.Separator)) {
		run = append(run, "-p", "BindReadOnlyPaths="+home)
	}
	// Lets someone behind a proxy hand Java its settings through basaltd.
	if os.Getenv("JAVA_TOOL_OPTIONS") != "" {
		run = append(run, "-E", "JAVA_TOOL_OPTIONS")
	}
	return exec.Command("systemd-run", append(append(run, "--"), args...)...)
}

// clearOldUnit waits out a unit left by a control service that crashed.
func clearOldUnit(cfg Config, id string) {
	if !cfg.Dev {
		_ = exec.Command("systemctl", "stop", unitName(id)).Run()
	}
}

func signalServer(cfg Config, id string, c *exec.Cmd, sig syscall.Signal) {
	if cfg.Dev {
		_ = syscall.Kill(-c.Process.Pid, sig)
		return
	}
	_ = exec.Command("systemctl", "kill", "--signal="+strconv.Itoa(int(sig)), unitName(id)).Run()
}

// giveToGameUser hands a freshly created server folder to the game account.
func giveToGameUser(cfg Config, dir string) error {
	if cfg.Dev {
		return nil
	}
	uid, gid, err := gameUser(cfg)
	if err != nil {
		return err
	}
	return filepath.Walk(dir, func(p string, _ os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		return os.Lchown(p, uid, gid)
	})
}
