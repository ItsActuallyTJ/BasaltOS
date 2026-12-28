# Contributing

Thanks for helping out. Small fixes can go straight to a pull request. For
anything bigger, open an issue first so we can agree on the approach.

- [Work on the web page or the service](#work-on-the-web-page-or-the-service)
- [Try it in a virtual machine](#try-it-in-a-virtual-machine)
- [Build the installer](#build-the-installer)
- [How it fits together](#how-it-fits-together)
- [Pull requests](#pull-requests)
- [Releases](#releases)

## Work on the web page or the service

This needs only Go (any recent version fetches the one `src/go.mod` names by
itself), and no virtual machine:

```sh
cd src
BASALT_DEV=1 go run . daemon      # http://localhost:8080, setup code in the terminal
BASALT_DEV=1 go run . console     # the PC's status screen, in a second terminal
go test ./...
```

To start a game server this way you also need the Java version it asks for.
Servers then run as you, without the isolation they get on a real machine.

## Try it in a virtual machine

On Ubuntu 24.04 or Debian 13, with virtualization turned on in the BIOS:

```sh
sudo apt install qemu-system-x86 qemu-utils ovmf debian-archive-keyring git python3
git clone https://github.com/ItsActuallyTJ/BasaltOS && cd BasaltOS
scripts/build.sh      # a few minutes, downloads about 1 GB the first time
scripts/run-vm.sh
```

Open <http://localhost:8080> and type in the setup code from the VM's window. In
Minecraft, the server address is `localhost`.

| Command | What it does |
|---|---|
| `scripts/run-vm.sh` | Starts the VM again where you left it |
| `scripts/run-vm.sh --update` | Installs your newest build in it and keeps the worlds |
| `scripts/run-vm.sh --fresh` | Starts over, deleting the worlds in it |
| `scripts/build.sh --dev`, then `scripts/run-vm.sh --dev` | A version with a root shell in your terminal. Never share this one, it has no password |
| `scripts/boot-test.sh` | Checks that your build starts, in a throwaway VM |
| `scripts/build.sh --iso`, then `scripts/update-test.sh` | Stages your build as an update in a throwaway VM and checks the updater applies it |
| `scripts/build.sh --iso`, then `scripts/run-vm.sh --install` | Starts a blank VM from the installer, as a real PC would. `--installed` starts it again later |
| `QEMU_ARGS="-display vnc=127.0.0.1:0"` | Shows the VM's screen over VNC instead of a window, for a machine you reach over SSH |

**Ports.** The VM passes on 25565 to 25569. If a plugin needs its own, open it on
the server's Settings page and pass it on too:
`VM_PORTS="8123 24454/udp" scripts/run-vm.sh`.

**Addresses.** The VM sits on a private network, so only `localhost` reaches it.
To give it a real address and `basalt.local`, connect it to a network bridge with
`VM_BRIDGE=br0`, and put `allow br0` in `/etc/qemu/bridge.conf`.

**Wi-Fi.** A VM has no Wi-Fi adapter, so the dev version brings a pretend one.
In its root shell, `fake-wifi BasaltTest "correct horse"` starts a simulated
router with that name and password, which the status screen and the System page
can then join. Run it again after each restart.

**VirtualBox and others.** Use the installer ISO with EFI on, Secure Boot off and
a bridged network adapter.

## Build the installer

```sh
sudo apt install debian-archive-keyring git python3 xorriso mtools dosfstools zstd
git clone https://github.com/ItsActuallyTJ/BasaltOS && cd BasaltOS
scripts/build.sh --iso
```

The result is `build/basaltos-VERSION-installer.iso`. It starts from a USB stick
or as a CD.

## How it fits together

```mermaid
flowchart LR
  Browser -- web page --> Service
  Screen[PC's own screen] -- private socket --> Service
  Service[Control service] --> A[Server] & B[Server]
  A & B --> Data[(Worlds partition)]
  Service --> Data
```

The base is Debian 13, put together with [mkosi](https://github.com/systemd/mkosi).
On top runs one Go program that serves the web page, manages the game servers and
draws the status screen.

| Path | Contents |
|---|---|
| `src/` | The program, using only Go's standard library |
| `src/api.go` | `withServer` and `withFiles`, which every route about one server goes through. Each part's routes sit at the end of its own file, such as `backupRoutes` in `backups.go` |
| `src/providers.go` | Where each kind of server comes from (Mojang, Paper, Purpur, Fabric, Quilt, NeoForge, Forge), and checking downloads against published checksums |
| `src/runner.go` | Starting servers and loader installers in the game's sandbox |
| `src/game_rules.go` | The two game settings that became game rules in Minecraft 1.21.9 (players hurting each other, command blocks): asking the running game through its console |
| `src/game_settings.go` | The game settings form: reads and writes only its lines of `server.properties`, and turns any picture into the 64×64 server icon |
| `src/archives.go` | Unpacking a `.zip` or `.tar.gz` in a server's folder, putting a world from one in place, and downloading a folder as a `.zip` |
| `src/files_batch.go` | Several files at once on the Files tab: moving, copying, deleting and zipping what's selected |
| `src/sshd.go` | SFTP's SSH server: the listener and its limits, sign-in with a key or the BasaltOS password, the host key, and the routes for the System and Account pages |
| `src/sftp.go` | The SFTP protocol itself (version 3), with every file operation going through `ServerFiles` |
| `src/vendor/` | Go's own SSH package, the one outside library, kept here so the image builds offline. Update it with `go get golang.org/x/crypto@vX` and `go mod vendor` |
| `scripts/go-toolchain.sh` | The Go release everything ships with, pinned with its checksums. `build.sh` runs it first, as the image build has no network. To move Go forward, change it and the `go` line in `src/go.mod` together |
| `src/checklist.go` | The getting-started list on the home page, ticked from what the machine already knows |
| `src/twofactor.go` | Two-step sign-in: authenticator codes (TOTP), recovery codes, the per-person limit on wrong codes, and the Account page's routes |
| `src/qr.go` | A small QR code encoder, so the Account page can show the authenticator link without a dependency |
| `src/people.go` | People who can sign in, their roles and servers, one-time invite links, and `routeNeeds`: what each route needs (anything not listed is owner-only) |
| `src/auth.go` | Passwords, sessions and the code on the machine's screen for setup and owner resets |
| `src/addon_updates.go` | Updates for plugins and mods: knowing Modrinth's jars by their SHA-512, batched and cached checks, and swapping in checked downloads after a backup |
| `src/players.go` | A server's whitelist, operators and bans: commands while it runs, its own files while it is stopped |
| `src/cloud.go` | Cloud backups: setup, which servers go up, uploading after the nightly backup, the size limit |
| `src/cloud_restore.go` | Listing every machine's copies in the bucket, downloading and unsealing one, deleting one |
| `src/cloudcrypt.go` | Sealing backups before upload (chunked AES-256-GCM) and recovery keys |
| `src/s3.go` | A small S3 client with Signature Version 4, standard library only |
| `src/packs.go`, `src/pack_update.go` | Reading and unpacking a modpack's server files, and updating a server to a new release of its pack |
| `src/mapvoice.go` | The web map (BlueMap) and voice chat (Simple Voice Chat): adding them, reading and moving their ports, BlueMap's download terms |
| `src/bedrock.go` | Letting Bedrock players in: installing Geyser and Floodgate, and giving Geyser the server's own port |
| `src/alerts.go` | Discord alerts: the webhook, which messages go out, and how often |
| `src/version_change.go` | Moving a server to a newer version: a backup, then a restore with the new server files |
| `src/restarts.go` | Starting a crashed server again, and daily restarts with warnings in chat |
| `src/schedule.go` | Scheduled messages and commands: checking what the page sends, and sending them to the console on time while the server runs |
| `src/portmap.go` | "Open to the internet": asks the router for port forwards, by NAT-PMP or UPnP |
| `src/tailscale.go` | Joining the person's own Tailscale network, for relays they run elsewhere |
| `src/tls.go` | The web page over HTTPS: the machine's own certificate, or Tailscale's |
| `src/relay_*.go` | BasaltOS Relay: the protocol, the relay server (`basalt relay`) and the box's side |
| `src/history.go` | A week of each server's numbers, five minutes to a point, kept in `/data/system/history` for the day and week graphs |
| `src/sessions.go` | Who played when: each player's sessions read from the console's join and leave lines, five weeks kept in `/data/system/sessions`, capped per day |
| `src/relay_guests.go` | Relay players' real addresses: turning away banned ones, naming them in the console, bans by address, the PROXY header |
| `src/backups.go`, `src/restore.go` | Backups of servers while they run, keeping and trimming them, and restoring |
| `src/drive.go`, `src/backups_drive.go` | Backup drives: finding, erasing and mounting them, copying backups over, and restoring from them, another machine's too |
| `src/update*.go` | Updates over the network: signed manifests, the box's download, and the updater that writes them |
| `deploy/relay/` | Setting up the relay on a rented server |
| `src/web/` | The web page: plain HTML, CSS and JavaScript, no build step |
| `src/web/ui.js` | The pieces pages are built from: `panel` for a section with a clear edge, `setting` for a row that shows a value and opens its controls in place, and `chip` for a short state |
| `mkosi.conf`, `mkosi.*/` | What goes into the system, and its disk layout |
| `installer/` | The small system on the USB stick |
| `scripts/` | Building, testing and the virtual machine |

[CLAUDE.md](CLAUDE.md) lists the design rules and the traps to avoid. It's written
for Claude Code, but worth reading for anyone, especially the part about safety.

## Pull requests

- Run `gofmt`, `go vet` and `go test` in `src/`. GitHub also builds the whole
  system and starts it.
- Add a test for anything that touches files, ports, sign-in or the installer.
- Say what you changed and how you tried it. For the web page, add a screenshot.

By contributing you agree to license your work under the GPL-3.0.

**Found a security problem?** Please don't open a public issue. Use
[private reporting](https://github.com/ItsActuallyTJ/BasaltOS/security/advisories/new).

## The website

`site/` is basaltos.app: one HTML page with its own copies of the fonts and
screenshots. Open `site/index.html` in a browser to see changes. Merging to
`main` publishes it through GitHub Pages.

## Releases

1. On an up-to-date `main`, push a tag such as `v0.4.0`. The tag is the
   version: GitHub writes it into the build, builds the ISO, tries the update
   in a VM, signs it and drafts a release. A tag that isn't on `main` is
   refused. A tag such as `v0.4.1-rc1` makes a test version, which boxes see
   only with "Offer test versions" on. `ImageVersion=` in `mkosi.conf` only
   names builds made by hand.
2. Install that ISO on a real PC before publishing. Boxes are offered the
   update as soon as the release is published, not while it is a draft.
3. The ISO contains Debian packages under the GPL and other licenses. Make their
   source available along with it.

The update is signed with `BASALT_UPDATE_KEY`, a secret of the repository holding
an ed25519 key in PEM form. Its public half is in `src/update_key.go`, and a
release whose signature doesn't match it is refused by every box. Keep a copy of
the private key somewhere safe: boxes can only move to a new key through an ISO.

To try a branch on a real PC without releasing it, open the Release workflow on
the Actions page and press **Run workflow**. Its ISO lands in a hidden draft
release called "Test build", which each run replaces.
