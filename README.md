<p align="center">
  <img src="docs/images/banner.png" alt="BasaltOS" width="100%">
</p>

<p align="center">
  <b>Turn a spare PC into a Minecraft server you run from your browser.</b>
</p>

<p align="center">
  <a href="https://github.com/ItsActuallyTJ/BasaltOS/actions/workflows/test.yml"><img src="https://github.com/ItsActuallyTJ/BasaltOS/actions/workflows/test.yml/badge.svg?branch=main" alt="Tests"></a>
  <a href="LICENSE"><img src="https://img.shields.io/badge/license-GPL--3.0-0f6a70" alt="License: GPL-3.0"></a>
</p>

BasaltOS is a free, open source operating system that does one thing: run
Minecraft servers. Install it from a USB stick, open its web page on any
computer in the house, and pick a version. There's no Linux to learn and no
hosting bill.

![The BasaltOS web page, showing how running servers share the machine's memory](docs/images/home.png)

> [!TIP]
> BasaltOS is new. Keep a USB drive plugged in for backups, so your worlds
> survive even if the PC's own disk fails.

## Features

- **Servers in a minute.** Choose Paper, Purpur, Fabric, Quilt, NeoForge, Forge
  or vanilla, a version
  and how much memory it gets. BasaltOS downloads it, picks the right Java and
  starts it.
- **Modpacks.** Upload a modpack's server files, for example All the Mods from
  CurseForge. BasaltOS installs the NeoForge, Forge, Fabric or Quilt version
  the pack asks for. When
  the pack updates, upload its new server files: the mods and configs are
  swapped, the world and settings stay, and you can go back if it goes wrong.
- **Plugins and mods.** Search Modrinth and install with one click, including
  anything a plugin depends on. Or upload your own `.jar`. The tab shows which
  ones from Modrinth have a newer version for your server, and updates one or
  all of them when you press the button, after a backup.
- **Game settings without a config file.** Difficulty, game mode, player limit,
  view distance, spawn protection, flight, command blocks, the message in the
  server list and its icon are all on the server's Settings page.
- **Your files, in the browser.** Edit configs, upload and download anything,
  unpack `.zip` files, and download whole folders as a `.zip`. Select several
  files to move, copy, cut and paste, zip or delete them together, or drag
  them onto a folder. Or use a file client such as FileZilla or WinSCP
  over SFTP, signing in with your own BasaltOS name. Bring a world from single-player by uploading its zip:
  BasaltOS backs up the old one and swaps it in.
- **Who can play.** Manage the whitelist, operators and bans from the page,
  without typing commands, whether the server is running or not.
- **Who played when.** See who's on and since when, each player's sessions
  over the last five weeks, and how long everyone has played in all.
- **Share the running of it.** Invite friends with a one-time link, as admins
  who run their own servers or moderators who start them and keep order.
  Each person has their own password and sees only the servers you give them,
  and can turn on two-step sign-in with an authenticator app on their phone.
- **Locked down from the start.** Each server sees only its own files, and every
  port stays closed until you open it.
- **Friends outside your home.** Choose "Through my router" and BasaltOS asks
  your router to forward the server's port. Or choose "Through BasaltOS Relay"
  for a free address like `mossy-otter.play.basaltos.app` that works behind any
  router. Either way, the page shows the address to share.
- **Bedrock players too.** Friends on phones, tablets and Windows can join
  Paper, Purpur, Fabric and NeoForge servers. Tick one box and BasaltOS adds
  Geyser and Floodgate.
- **A web map and voice chat in one press.** Add BlueMap to see the world as a
  map in any browser at home, or Simple Voice Chat so players can talk in the
  game. BasaltOS opens their ports only while the server runs.
- **Servers that sleep when nobody's on.** An empty server can stop itself
  to free memory for the others, and still shows in your friends' server
  lists. Joining wakes it in about a minute.
- **A world ready before anyone explores it.** Prepare the land around spawn
  ahead of time, with Chunky, so a new world doesn't make the server lag.
- **Know what's going on.** Live console, players online, tick speed, processor,
  memory and network, with graphs of the last day and week. The System page
  warns when a disk is wearing out or failing. Paste in a Discord webhook to
  get a message when a server crashes, a backup fails, a disk is nearly full or
  failing, or an update is ready, and if you like, when players join.
- **New versions without starting over.** Move a server to a newer Minecraft
  version or build. BasaltOS backs it up first, keeps the world, plugins and
  settings, and lets you go back if the new version doesn't work out.
- **Back on its own.** A server that crashes starts again by itself, and big
  modpacks can restart every day at a set time, with warnings in chat first.
- **Messages and commands on a timetable.** Remind players about your Discord
  every hour, or clear the weather every evening at eight. Pick every few
  minutes, every day or chosen days, and only when players are online if you
  like.
- **Cable or Wi-Fi.** Join Wi-Fi from the PC's own keyboard, and change networks
  later from the web page. Once connected, it stays on its network instead of
  scanning for others, so players don't feel a stutter. Join your own
  Tailscale network to manage it from anywhere.
- **Backups every night.** Servers are backed up while they run, and before an
  update or a delete, on the machine and on a USB drive or second disk if you
  plug one in. Restore one in place, as a new server next to it, or rebuild a
  dead machine's servers on a new one from the drive.
- **Cloud backups in storage you own.** Pick servers to copy to Backblaze B2,
  Cloudflare R2 or any S3-compatible storage, with your own keys. They are
  encrypted on the machine first, and kept under a limit (9 GB unless you
  change it) so a free tier stays free.
- **Updates with one button.** When a new version is out, the web page offers
  it. One press backs up your worlds, updates and starts everything again.
  Every update is signed and checked before anything changes.
- **Looks after itself.** Worlds are saved before the machine shuts down, and
  your servers come back when it starts.

| Plugins | Backups |
|---|---|
| ![Installing plugins from the web page](docs/images/plugins.png) | ![Nightly backups of two servers, also copied to a USB drive](docs/images/backups.png) |

![The status screen on the PC itself, with the address to open and a setup code](docs/images/screen.png)

## Install

**You need** a 64-bit PC with UEFI (most made since 2012), 4 GB of memory, a
12 GB disk you can erase, and an Ethernet cable or Wi-Fi.

1. **Download the installer**, the `.iso` file in the
   [latest release](https://github.com/ItsActuallyTJ/BasaltOS/releases/latest).
2. **Write it to a USB stick** with [balenaEtcher](https://etcher.balena.io), or
   with Rufus in DD image mode. On a [Ventoy](https://www.ventoy.net) stick, just
   copy the ISO file onto it.
3. **Turn off Secure Boot** in the PC's BIOS, then start it from the stick.
4. **Choose a disk.** Everything on it is erased, so the installer makes you
   confirm.
5. **Open the address on the PC's screen** from another computer, and type in the
   setup code next to it. No cable? Press **W** on the PC's keyboard to join
   Wi-Fi first.

To update later, open **System** in the web page and press **Download**, then
**Restart and update** when a new version is out. It takes a few minutes, keeps
your worlds and settings, and only happens when you press the button. Every
update is signed, and the machine checks the signature before changing
anything. A newer USB stick works too: choose **Update** instead of **Erase**.

Just curious? [Try it in a virtual machine](CONTRIBUTING.md#try-it-in-a-virtual-machine) first.

## Questions

**Can friends outside my home join?**
Yes, in one of two ways, chosen under "Who can join" in the server's settings:

- **Through my router.** BasaltOS asks your router to forward the server's
  port (most routers allow this through UPnP or NAT-PMP). If something is in
  the way, such as UPnP switched off, a second router, or an internet provider
  that shares one address among many homes, the page says so.
- **Through BasaltOS Relay.** Free, and works behind any router. Friends join
  at a short random address like `mossy-otter.play.basaltos.app`, or one you
  choose in the server's settings. Each server can have up to 10 players at
  once and 50 GB of traffic a month. An address is freed when its server has
  been off for 24 hours, or two minutes after you delete the server. Bedrock players use the same address with a port of
  their own. The relay sees players' addresses but not the game, which
  Minecraft encrypts. It passes each player's address on to your server, so
  the Players tab shows where they come from and can ban them by address.

You can always forward the port by hand instead. Never forward port 80, which
is the web page you manage it from.

**What if the PC's disk dies?**
Keep a USB drive or a second disk plugged in, and choose it on the Backups page.
Every backup is copied to it, and it can be unplugged between backups. On a new
PC, choose the same drive and press **Restore all servers here**: each server
comes back from its newest backup, with its ports and how friends join. The
backups are ordinary `.tar.gz` files, so any computer can open them too.

With cloud backups on, a new PC can do the same from your bucket: set up cloud
backups with the same storage and the recovery key you saved, then press
**Restore from the cloud**. Without that key nobody can open the copies, not
even the BasaltOS project, so keep it somewhere other than the PC.

**I already run a relay on a rented server. Can I keep it?**
Yes. If your relay reaches your home over Tailscale, join your Tailscale network
from the System page with an auth key, and point the relay at the address
BasaltOS shows there. Open any extra ports a plugin needs, such as Votifier's,
in the server's settings.

**Friends in my home can't connect to `basalt.local`.**
Use the address on the server page, such as `192.168.1.20`. Browsers can look up
`basalt.local`, but many Minecraft clients and all consoles can't.

**Is the web page secure?**
It works over HTTPS as well as plain HTTP, so your password isn't sent in the
clear. Use the "Secure page" address on the System page. Your browser warns the
first time, because the machine makes its own certificate. With Tailscale and
its HTTPS certificates turned on, you also get an address every browser trusts.

**How is this different from a panel on Linux?**
Panels such as Pterodactyl and Crafty are good, and more flexible. You also
install, update and secure the Linux underneath. BasaltOS is for people who want
a machine that only does this, and would rather not see the Linux part.

**Does it work with Forge, NeoForge or Bedrock?** Forge, NeoForge, Fabric and
Quilt, yes, modpacks included. New servers start at Java Edition 1.18; Forge
packs made for older Minecraft, back to 1.12, work too, and BasaltOS fetches
the older Java they need the first time one starts. Bedrock players on phones, tablets and Windows can join Paper,
Purpur, Fabric and NeoForge
servers: tick "Let Bedrock players join" in a server's settings, and BasaltOS
adds Geyser and Floodgate from GeyserMC. They join on the same port as
everyone else at home, through your router or over Tailscale. Through BasaltOS
Relay they use the same address with a port of their own, which the server
page shows.

**How do I bring a world I already have?**
Zip the world's folder, for example one from `.minecraft/saves`, stop the
server, and choose **Upload a world** on its Files tab. BasaltOS backs the
server up, puts the new world in place and keeps the old one in that backup.

**Does it come with Minecraft?**
No. Your machine downloads the server from Mojang, PaperMC, Purpur, Fabric,
Quilt, NeoForge or Forge after you
accept the [Minecraft EULA](https://aka.ms/MinecraftEULA). Players need their own
copy of the game.

## What's next

**Plugins and mods that stay current** ([milestone](https://github.com/ItsActuallyTJ/BasaltOS/milestone/7))
- [ ] Older modpacks, such as 1.12 and 1.16

**Run it like a host** ([milestone](https://github.com/ItsActuallyTJ/BasaltOS/milestone/8))
- [ ] Manage the machine from outside your home without Tailscale

**Later:** Raspberry Pi 5.

Missing something? [Open an issue](https://github.com/ItsActuallyTJ/BasaltOS/issues).

## Contributing

Bug reports and pull requests are welcome, and so is simply telling us which PC
you got it running on. [CONTRIBUTING.md](CONTRIBUTING.md) explains how to build
and test it.

## License

[GPL-3.0](LICENSE). The bundled fonts, B612 and Red Hat Mono, use the SIL Open
Font License.

BasaltOS is not an official Minecraft product. It is not approved by or
associated with Mojang or Microsoft.
