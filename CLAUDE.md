# BasaltOS

An appliance OS for running Minecraft servers, in the spirit of TrueNAS: boot
it, open the web page, never see Linux. Debian 13 underneath, built with mkosi.
README.md is for people deciding whether to use it, so keep internals out of it.
CONTRIBUTING.md covers building, testing and how the parts fit together.

## Commands

Use the quickest one that covers the change.

| Change | Check |
|---|---|
| Go or web code | `cd src && gofmt -l . && go vet ./... && go test ./...` |
| Try it by hand | `cd src && BASALT_DEV=1 go run . daemon` (http://localhost:8080, setup code in the terminal) |
| Anything in the image | `scripts/build.sh && scripts/boot-test.sh` |
| Look around inside | `scripts/build.sh --dev && scripts/run-vm.sh --dev` (root shell) |
| Installer | `scripts/build.sh --iso`, then boot the ISO in a VM, both as USB stick and as CD |

- `scripts/build.sh` uses sudo. Ask before running it. `.claude/settings.json`
  enforces this and the rules below.
- `scripts/run-vm.sh --fresh` deletes the worlds in the VM. Use `--update`.
- Never write to a real disk or USB stick. No `dd`, `sfdisk` or `mkfs` on
  anything under `/dev`. The person does that.
- Starting a game server means accepting the Minecraft EULA. Ask first.

## Rules that keep it safe

- **Go standard library only**, with one exception: Go's own SSH package
  (`golang.org/x/crypto/ssh`, with the `golang.org/x/sys` it needs), vendored
  in `src/vendor` for SFTP, because SSH is not something to write ourselves.
  Add nothing else without asking TJ. No npm, no build step for the web. The
  image build runs without any network access.
- **Everything ships with one pinned Go**, fetched by `scripts/go-toolchain.sh`
  from go.dev and checked against its published checksum before the build,
  never Debian's. The `go` line in `src/go.mod` names the same version, so
  tests use what ships. govulncheck runs on every pull request and weekly
  (`vulncheck.yml`); when it finds something, move Go or the SSH package
  forward and release.
- **The control service runs as root, and a server's folder is hostile.** A
  plugin can plant links or pipes there at any moment. Reach it only through
  `ServerFiles` in `files.go` (`os.Root`), never with plain `os` calls. The one
  exception is `prepareFolder`, before the game account owns the folder.
- **Game servers stay locked in.** They run from the sandboxed unit in
  `serverCommand`. Don't loosen it to make a plugin work.
- **Never ship Mojang, Paper, Purpur, Fabric, Quilt, NeoForge or Forge files.**
  Boxes download them from the source after the person accepts the EULA. Only
  HTTPS, and check the published checksum wherever there is one (Purpur
  publishes only MD5, Fabric's launcher none). The installers of NeoForge,
  Forge and Quilt run inside the game server's sandbox, as the game account
  (`loaders` in `runner.go`).
- **Older Java comes from Eclipse Temurin, only when a server needs it.** The
  image carries Java 21 and 25. Java 8, 11 or 17 is downloaded from Adoptium's
  API into `/data/java/<n>` over HTTPS, checked against its published SHA-256
  and its own `release` file, and unpacked with no links leading out. The game
  sandbox sees only that one Java folder, read-only (`javas.go`). Once a day
  the box looks for a newer build of each and fetches it the same way, into
  its own folder; a server uses it at its next start, and an old folder goes
  only when nothing runs from it.
- **An uploaded modpack is data, never code.** BasaltOS runs nothing from it
  and drops its start scripts and installers. Names in the zip go through
  `os.Root`, and links in it are skipped. No CurseForge key ships in the repo: its terms
  forbid sharing one. Updating a pack is a restore with the new pack laid over
  the backup (`pack_update.go`): it never writes into a folder with a
  `level.dat`, never replaces the server's own settings and lists, and keeps
  mods added on the Mods tab.
- **An archive in a server's folder is as hostile as the folder.** It
  unpacks, through `os.Root`, into a new folder named after it or a folder the
  person picks, first beside the target so a damaged archive changes nothing.
  It replaces a file (or a link in the way) only after they say yes, and never
  `eula.txt` or `server.jar`. Links, devices and names that climb out are
  skipped, and it may not unpack to more than the disk can spare. A world from one replaces the old only on a
  stopped server, after a backup, and only once it's fully unpacked
  (`archives.go`).
- **Moving and copying files stays inside one server.** Several files at once
  go through `os.Root` too: links are moved as links and left out of copies, a
  copy is checked against the free space first and built beside its target,
  `eula.txt` and `server.jar` stay put, and copying or moving a world while
  the server runs asks first (`files_batch.go`).
- **Plugin and mod updates are pressed by a person, never automatic.** A jar
  counts as Modrinth's only if Modrinth knows its SHA-512; others are left
  alone. Checks are batched and kept for hours, so opening the tab doesn't ask
  Modrinth again, and a newer version must be a later one of the same project,
  for this game version and loader, never a test build for someone on a
  release. Downloads come only from cdn.modrinth.com and must match the
  published SHA-512 before the server is backed up, and each new jar goes in
  before its old one goes (`addon_updates.go`).
- **Bedrock players come in through Geyser and Floodgate, as ordinary
  plugins or mods** in the game's sandbox, downloaded from GeyserMC's releases
  (Modrinth, or download.geysermc.org for Floodgate on Paper) with their
  checksums. BasaltOS changes one setting, `clone-remote-port`, so Bedrock
  uses the server's own port number over UDP and no new port is needed
  (`bedrock.go`).
- **The web map and voice chat are ordinary plugins or mods** too: BlueMap
  and Simple Voice Chat from Modrinth, checked against its hash, in the
  game's sandbox. Their ports, read from their own settings at each start,
  open in `firewallRules` only while the server runs. Through the router,
  voice chat is forwarded for "Through my router" servers, the map only when
  the person also turns that on, since it shows the whole world. Neither goes
  through the relay, which only carries Minecraft. BlueMap's
  `accept-download` is set only when the person presses the button that says
  what they agree to, never by BasaltOS on its own (`mapvoice.go`).
- **Preparing a world is Chunky's work**, an ordinary plugin or mod from
  Modrinth like BlueMap, added only when the person presses Add. BasaltOS
  types its commands through `Manager.command` and reads its progress from
  console lines straight after the log prefix, so chat can't fake them; the
  running lines are kept off the console (`prepare.go`).
- **A sleeping server is answered by basaltd, warily.** After the minutes
  the person chose with nobody on (never while a world is prepared or a
  backup runs), the server stops and `basaltd` listens on its game port,
  which is open to the world. It reads the handshake with the relay's own
  `readHandshake`, answers the server list from the server's MOTD, icon and
  player limit (read through `ServerFiles`), and a login with a real-looking
  name starts the game and gets a message; anything else, oversized or slow
  is dropped, and at most 16 connections are answered at once. `start` ends
  the sleep before the game takes the port. Stop, turning the setting off
  or a new port end it too. The relay and the router keep the game port
  while it sleeps, never the map or voice ports (`sleep.go`).
- **Wi-Fi passwords stay private.** iwd keeps the networks it knows in
  `/data/system/wifi`, bound to `/var/lib/iwd`, so updates keep them. Files there
  are 0600, and passwords are checked before they reach a file iwd reads.
- **Connected Wi-Fi stays quiet.** A scan takes the radio off the network for
  a moment, which players feel. So iwd doesn't roam (`DisableRoamingScan`),
  the page scans only when asked or while not connected, and only the network
  in use joins by itself. It must still rejoin after a drop. "Look for other
  networks" on the System page undoes all three (`setRoam` in `wifi.go`).
- **Ports are closed by default.** Anything that opens one goes through
  `firewallRules`. The router forwards a port only for a server set to "Through
  my router", only its game port (over UDP too when Bedrock players can join)
  and the ports below for the web map and voice chat, and only while it runs
  (`portmap.go`). BasaltOS talks only to the router itself, never asks the
  whole network, and never uses a service outside the home for this. The game
  account can't connect to the web page at any of the machine's addresses.
- **Tailscale is the person's, and off by default.** It joins their own
  tailnet with an auth key that is used once, passed in a 0600 file, and never
  saved or put on a command line. The programs are downloaded from
  pkgs.tailscale.com and checked against the published checksum. tailscaled
  runs with `--netfilter-mode=off`, so `firewallRules` alone decides what is
  open, including its UDP port while it is set up. It runs as root but
  sandboxed: network rights only, and it can write just its state and socket
  (`tailscale.go`).
- **The web page also answers over HTTPS**, on a certificate the machine makes
  (`/data/system/tls`, key 0600), or Tailscale's for its ts.net name. HTTPS is
  a second door: if it fails to open, plain HTTP must still work. Sessions
  made over HTTPS get a `Secure` cookie (`tls.go`).
- **BasaltOS Relay is opt-in per server, and the project runs it.** It only
  carries Minecraft: a connection whose first packet isn't a handshake is
  dropped, and a Bedrock player gets through only after RakNet's opening
  request (`relay_udp*.go`). Bedrock players can't be routed by name, so a
  server that asks gets its own UDP port, kept with its account. The relay
  answers Bedrock's server list itself and rations those answers per
  address, since a UDP reply can be aimed at someone else. Boxes reach it over TLS 1.3 and verify its certificate; tokens are
  stored hashed on the relay. Keep its limits (players, monthly traffic, new
  servers and address changes per network, open connections and server list
  checks per network, an IPv6 /64 counting as one) and the ban list working, since
  it's open to anyone (`relay_*.go`, `deploy/relay`). The relay is updated in
  minutes, boxes only when their owner installs a new ISO, so protocol changes
  must stay additive: a box from any earlier release keeps working. A box
  that deletes a server tells the relay with its token, and the address is
  freed two minutes later instead of after a day offline (`release`).
  The relay tells the box each player's address. The box turns away the
  ones in the game's `banned-ips.json` and names them in the console, since
  the game itself sees only 127.0.0.1 and must never ban it
  (`relay_guests.go`). It tells the game only for a server that asks (PROXY
  protocol v2), as that breaks joins without a plugin that reads it.
- **Updates over the network are signed and never automatic.** A box installs
  only a release whose manifest verifies against `updatePublicKey`, with every
  file's checksum, and only when the person presses the button. It never
  downgrades. The updater writes the system partition first and the boot
  partition last, so an interrupted update starts the updater again
  (`update*.go`, `scripts/update-test.sh`). Never put the private key in the
  repository.
- **Backups never stop a server and never trust an archive.** A running
  server gets `save-off` and `save-all flush`, then `save-on` once copied.
  Restoring builds the folder afresh like a new server: the archive is
  unpacked through `os.Root` before the game account owns the folder, links
  and devices are skipped, and it may not unpack to more than it claims. A
  replaced server keeps its old folder until the new one is complete, and is
  backed up first (`backups.go`, `restore.go`). A version change is that same
  restore with new server files, and only ever moves forward, since Minecraft
  can't open a world in an older version (`version_change.go`).
- **A backup drive is the person's, and never the system disk.** It is found
  by its file system's id, mounted only while backups are copied or read,
  and only this machine's folder on it is ever trimmed. Erasing one needs the
  person to type its name, and refuses a disk in use. Dev mode never touches
  a drive, since it runs on someone's own PC (`drive.go`,
  `backups_drive.go`). A backup from a drive is as hostile as any other.
- **Disk health is read, never changed.** Once a day `basaltd` runs
  `smartctl --json --all -n standby` on each disk, so a spun-down backup drive
  stays asleep, and alerts only when a disk gets worse, remembering in
  `/data/system/diskhealth.json` what it last said. smartd is masked. Dev mode
  doesn't read disks (`diskhealth.go`).
- **Cloud backups use the person's own storage and keys, never the project's.**
  Off by default, and only servers they pick go up. Every file is sealed on the
  box (`cloudcrypt.go`) with a key derived from a recovery key that is shown to
  them once and kept in `/data/system/cloud.json` (0600) with the storage
  secret; neither is ever in the settings, a log or a URL. The bucket stays
  under the person's limit (9 GB by default) and a server's newest copy is
  never trimmed (`cloud.go`). A copy downloaded from the bucket is checked
  against its description's size and SHA-256, then restored as warily as any
  other archive (`cloud_restore.go`). Test against the fake S3 in `s3_test.go`,
  never a real bucket.
- **Discord alerts are the person's, and off by default.** Only a Discord
  webhook URL is accepted, and messages always go to discord.com. The
  webhook lives in `/data/system/discord.json` (0600), never in the settings
  or the page. Messages can't mention anyone, names in them are escaped, and
  each alert is rationed so a crash loop can't flood the channel
  (`alerts.go`).
- **A scheduled message or command is one console line.** It goes in through
  `Manager.command`, like the Console tab, so editing schedules needs the same
  admin role as other server settings. Line breaks, control characters and
  invisible marks are stripped when saved, text is capped (256 for a message,
  500 for a command), and a server has at most 20. They run only while it
  runs; a missed run is skipped, never saved up (`schedule.go`).
- **Who played when is read from untrusted console lines.** Only proper
  names count (3 to 16 letters, digits and underscores, or Floodgate's dot),
  and only straight after the log prefix, so chat can't fake a join. Each
  server keeps at most 400 sessions a day, 40 per player, and five weeks in
  all, in `/data/system/sessions` where plugins can't reach. Sessions still
  open end when the server stops or crashes (`sessions.go`).
- **SFTP carries files and nothing else.** The SSH server is inside
  `basaltd` (`sshd.go`), off until an owner turns it on, on port 2222 at home
  and over Tailscale, never forwarded by the router or carried by the relay.
  Sessions get only the `sftp` subsystem: no shell, commands, forwarding or
  agent. People sign in with their own BasaltOS name and a key; their
  BasaltOS password works only while an owner allows it, and wrong guesses
  share the web page's lockout. Only owners and admins get in, and only to
  the servers they may use. Who they are, their role, their key and the
  settings are read again for every request, so a change ends a session at
  once. Every file operation goes through `ServerFiles` (`sftp.go`): links
  are shown but never followed, `eula.txt` and `server.jar` stay put, uploads
  land beside the target and replace it only when closed, and the disk keeps
  room for worlds. The host key is in `/data/system/ssh` (0600).
- **The worlds partition is sacred.** Updates rewrite partitions 1 and 2 only,
  and their size can't change without breaking updates of existing machines.
- **Settings are read by newer versions.** Add fields to `Settings`, don't
  rename or remove them.
- **People sign in with their own name and password, and a role.** Owners
  can do everything; admins run the servers they're given or made; moderators
  start and stop theirs and use the console and Players tab (`people.go`).
  New people come in with a one-time link that lasts a day, and only a hash of
  it is kept. Roles are read afresh on every request. There is always at least
  one owner, and P on the machine's own screen shows a code that sets a new
  owner password without touching anyone else.
- **Two-step sign-in is each person's own, and off by default.** A code from
  an authenticator app (`twofactor.go`), checked in the same try as the
  password so a right password can't clear the count of wrong codes. Wrong
  codes are also counted per person, across addresses, and a code works once.
  Recovery codes are kept hashed and work once. The secret has to stay
  readable to check codes, so it's only in the settings file (0600). With it
  on, SFTP takes a key, never the password alone. An owner can turn it off
  for someone who lost their phone, and P on the screen turns it off for the
  owner it resets.
- New API routes go behind `a.protect`, `a.withServer` or `a.withFiles`, and
  into the sign-in tests. They are owner-only until listed in `routeNeeds`;
  a route that names a server in its path also needs that server. Every
  route that changes something needs the `X-Basalt` header, which the
  shared handler checks.
- In the web page, put text in with `h()` and `setText`, never `innerHTML`.

## Traps we already fell into

- The image is much smaller than your PC. Rules using protocol *names* passed
  `nft` here and failed there, because it has no `/etc/protocols`. Check inside
  the image.
- Debian's `nftables.service` wipes all rules at boot. It is masked on purpose.
- Java packages don't install unless `/usr/share/man/man1` exists, hence
  `mkosi.skeleton`.
- `mkosi.conf` and `installer/mkosi.conf` share a package cache, so they need
  the same `Repositories=`. Otherwise the second build fails.
- Without KVM, Java crashes at random inside QEMU. That is the emulator, not us.
- In a VM with private networking, 10.0.2.15 and `basalt.local` can never be
  reached. `run-vm.sh` tells the VM which address to show.
- On WSL, `/etc/resolv.conf` is a link that mkosi's sandbox can't follow, so every
  download fails to find its server. `build.sh` hands it the real file.
- The ISO's boot files must sit inside its file system. Appended as a separate
  partition they work from USB but not from a CD.
- Dependencies in a systemd unit can't be cleared with a drop-in file.
- Tests also run inside the image build, which has no network. A test that
  talks to a local test server passed on a PC and failed there. Feed fakes
  through `http.RoundTripper` or function fields instead, and check with
  `unshare -rn sh -c 'ip link set lo up; go test ./...'`.
- `basaltd` runs with `ProtectSystem=strict`: it can write only `/data` and
  `/run/basalt`. Anything it must run unconfined, like Tailscale, starts as
  its own unit through `systemd-run`.
- The web files are embedded when the program is built. Restart
  `go run . daemon` to see a change.
- iwd joins a known network with every Wi-Fi adapter. Two on one network gave
  the box two equal routes and stalled downloads, so `Wifi.useOne` keeps one.
- In a folder opened with `Root.OpenRoot`, `File.Readdir` silently returns
  nothing (Go 1.24): it looks names up by a relative path. Use `readDir`.
- Ventoy boots the ISO's boot file but can't present the ISO as a disc,
  because that file is sealed. So the installer looks for the ISO file on the
  stick itself (`install_media.go`). Keep the ISO's name starting `basaltos`.

## Style

- Comments say why, not what. Plain words, short sentences.
- Text for people is plain and specific: what happened, and what to do next.
  No jargon such as "daemon" or "unit" in the web page or on the screen.
- The look is documented by `src/web/style.css`: pale fog, dark basalt, lichen
  yellow, and the column bed as the one decorative element. Keep it quiet.
- Each part of a page is a panel (`ui.js`), and a setting is a row with its
  value that opens in place. Keep explanations to a line; longer ones go in
  the row that opens, not on the page.
- Nothing may look like an official Minecraft product.
- Every page works on a phone about 380 px wide: no sideways scrolling, and
  touch targets of at least 44 px. Check new pages at that width.

## Releasing

Push a tag such as `v0.4.0` on an up-to-date `main`. The tag is the version:
the Release workflow writes it into `mkosi.conf` for the build and refuses a
tag that isn't on `main`, so no version change needs merging first. GitHub
builds the ISO and drafts a release. Test that ISO on a real PC before
publishing it. For an ISO of any branch without a release, "Run workflow" on
the Release workflow makes a hidden "Test build" draft.

## Next

Backlog: Raspberry Pi 5 and other arm64 machines (#44), after everything
else; the plan is in the issue. Managing the machine from outside the home
through the relay (#76) is parked: Tailscale is the way in from outside.
