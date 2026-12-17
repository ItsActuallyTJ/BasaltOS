# BasaltOS (placeholder name)

A small operating system that does one job: run Minecraft servers. You boot a
PC from it, open a web page from another computer, pick a version, and play.
There is no desktop and no login prompt.

This is prototype 0.3. It works, but **don't keep a world you care about on it
yet**: there are no backups, and updating is still done by hand.

## Try it in a virtual machine

On Ubuntu 24.04 or Debian 13:

```sh
sudo apt install qemu-system-x86 qemu-utils ovmf debian-archive-keyring git python3
scripts/build.sh        # a few minutes the first time, downloads about 1 GB
scripts/run-vm.sh
```

1. The VM's window shows the status screen with a setup code.
2. Open <http://localhost:8080>, type the code and choose a password.
3. Create a server. When it says "Running", add `localhost` in Minecraft.

If you have the ready-made `basaltos.qcow2.xz`, unpack it with `unxz`, put it in
a folder named `build` here and skip the first script. The VM needs UEFI. In VirtualBox or Hyper-V, convert the image with
`qemu-img convert`, enlarge the disk, and turn Secure Boot off.

You need hardware virtualization (KVM). Without it the script still works, but
QEMU has to imitate a CPU: everything is very slow, and Java can crash at
random in ways it does not on a real one.

The VM writes to its own copy of the image. After a new build or download,
`scripts/run-vm.sh --update` installs it in the VM and keeps the worlds, while
`--fresh` starts over and deletes them.

### Addresses and ports in the VM

By default the VM sits on a private network inside QEMU. Its own address
(10.0.2.15) and `basalt.local` can't be reached from there, not even from the
computer running it, so the VM's screen shows `localhost:8080` instead. Ports
25565 to 25569 are passed on. For a plugin with a port of its own, open it on
the server's Settings page *and* pass it on:

```sh
VM_PORTS="8123 24454/udp" scripts/run-vm.sh
```

On a real PC none of this applies. To get the same in a VM, connect it to a
network bridge with `VM_BRIDGE=br0`. It then gets an address from your router,
and `http://basalt.local` works. (QEMU also needs `allow br0` in
`/etc/qemu/bridge.conf`.)

## Install it on a real PC

You need a 64-bit PC from about 2012 or later with UEFI, 4 GB of memory or
more, a disk of at least 12 GB that may be **erased**, an Ethernet cable, and a
USB stick of 1 GB or more.

1. Get the ISO. Build it with
   `sudo apt install xorriso mtools dosfstools zstd && scripts/build.sh --iso`,
   which leaves `build/basaltos-VERSION-installer.iso`.
2. Write it to the stick with balenaEtcher, or with Rufus in "DD image" mode.
   On Linux: `sudo dd if=build/basaltos-VERSION-installer.iso of=/dev/sdX bs=4M
   conv=fsync status=progress`. Check `sdX` with `lsblk` first: the wrong one
   erases another disk.
3. In the PC's BIOS, turn **Secure Boot off**. If it later finds no disk, change
   the storage mode from RAID or Intel RST to AHCI.
4. Start the PC from the stick, choose the disk, and type `erase` to confirm.

The same stick works for any number of PCs. On one that already has BasaltOS it
offers to **update and keep the worlds**.

## What it does

- **Servers:** Paper, Fabric and vanilla, with a port and memory of your choice
- **Plugins and mods:** search and install from Modrinth, with whatever they
  depend on, or upload a `.jar`. Turn them off without deleting them
- **Files:** browse, edit, upload, download, rename and delete
- **Ports:** everything is closed except the web page and the game. Open extra
  ports per server, or redirect one. Ports that a plugin opens are detected
- **Performance:** tick speed, processor, memory, network and disk over the last
  ten minutes, plus the hardware inside the box
- **The attached screen:** press `C` to switch between the status and a live
  server console. It remembers which, also after a restart

## How it fits together

```
monitor  ──  basalt console ──┐ private socket, root only
                              │
browser  ──  web UI (port 80) ┴─ basalt daemon ── Paper / Fabric / vanilla
                                      │           one locked-down unit each
                                    /data         worlds and settings
```

| Where | What |
|---|---|
| `src/` | The control service: one Go program, standard library only |
| `src/web/` | The web page: plain HTML, CSS and JavaScript, no build step |
| `mkosi.conf` | What goes in the image: Debian 13, Java 21 and 25 |
| `mkosi.extra/` | Our own files on top of Debian: services, network, branding |
| `mkosi.repart/` | Disk layout of the image |
| `installer/` | The small system on the USB stick. Its program is `src/install.go` |
| `mkosi.profiles/dev/` | Adds a root shell for working on the system |

Design choices worth keeping:

- **Game files are never included.** Each box downloads them from PaperMC,
  Fabric or Mojang after you accept the Minecraft EULA. Paper and vanilla
  downloads are checked against their published checksums. Fabric doesn't
  publish one for its launcher, so that download relies on HTTPS.
- **Servers can't touch the system.** Each one runs as an account with no
  privileges, with a memory cap, and sees only its own folder.
- **The control service never trusts a server's folder.** A plugin could put
  links there to trick it, so all file access goes through Go's `os.Root`.
- **Closed by default.** The firewall is rebuilt from the settings, and checked
  every 15 seconds.
- **Memory is promised, not shared.** A server that doesn't fit won't start.
- **Worlds live on their own partition**, so the system can be replaced later.

## Working on it

Run the control service on your own PC, without any VM:

```sh
cd src
BASALT_DEV=1 go run . daemon      # http://localhost:8080, code in the terminal
BASALT_DEV=1 go run . console     # the status screen, in a second terminal
go test ./...
```

This needs Go 1.24 and the Java your server version asks for. In dev mode
servers run as you, without the sandbox.

`scripts/boot-test.sh` starts the built image in a throwaway VM and checks that
it comes up. GitHub runs all tests on every change, and `CLAUDE.md` holds the
design rules, for people as much as for Claude.

`scripts/build.sh --dev` and `scripts/run-vm.sh --dev` give you the whole
system with a root shell. Never release a dev image: the shell has no password.

## Not done yet

- System files are not locked, and there are no updates from the web page
- No backups or settings export
- Plugins are not updated automatically: install again to get a newer version
- UEFI only, with Secure Boot off. No disks with 4K sectors, and no RAID
- Wired network only, and not yet tested on many real PCs
- The web page uses plain HTTP. Keep port 80 off the internet
- Minecraft 1.18 and newer only. No Purpur, Forge or NeoForge

## Before a public release

- Choose a name and check that it is free
- Put your project's address in `userAgent` in `src/providers.go`. PaperMC
  asks API users to identify themselves
- An image contains Debian packages, many under the GPL, so publishing one
  means offering their source too

## License

Copyright (C) 2026 ItsActuallyTJ and contributors. BasaltOS is free software
under the [GNU General Public License, version 3](LICENSE): use, study, share
and change it, and if you pass on a changed version, share its source too. It
comes with no warranty.

The fonts in `src/web/fonts` (B612 and Red Hat Mono) use the SIL Open Font
License. This project is not an official Minecraft product and is not approved
by or associated with Mojang or Microsoft.
