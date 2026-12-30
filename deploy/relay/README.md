# Running BasaltOS Relay

BasaltOS Relay lets players reach a home server without touching the router.
Each BasaltOS machine that chooses "Through BasaltOS Relay" keeps one
connection open to the relay. Players join at `<name>.play.basaltos.app`. The
relay reads the name from the player's first Minecraft packet, asks that
machine for a fresh connection, and joins the two.

Bedrock players can't be told apart by name: their first packets carry the IP
address they dialled, not the address they typed. So each server that lets
Bedrock players in gets a UDP port of its own on the relay, from a range,
and keeps it while its address lives. Bedrock players type the same address
and that port.

It's the same `basalt` program as the appliance, started as `basalt relay`.

## What it needs

- A small Linux server with a public IPv4 address and good bandwidth. Traffic
  matters more than CPU or memory. A VPS with unmetered traffic and DDoS
  protection included, such as OVHcloud's, suits it well. Expect roughly
  100 MB per player per hour.
- Debian 12 or 13, or Ubuntu 24.04.
- The `basaltos.app` DNS records below.

## 1. DNS

In Cloudflare, add two records pointing at the server's IPv4 address. Set
both to **DNS only** (grey cloud), since Cloudflare's proxy doesn't carry
Minecraft:

| Type | Name | Content |
|---|---|---|
| A | `relay` | the server's IPv4 |
| A | `*.play` | the server's IPv4 |

## 2. Install

Get the `basalt` program from a release (`basalt-linux-amd64`, renamed to
`basalt`), or build it with `cd src && CGO_ENABLED=0 go build -o ../deploy/relay/basalt .`.
Copy this folder to the server, then run:

```sh
sudo sh setup.sh you@example.com
```

It installs certbot, gets a certificate for `relay.basaltos.app` (the email
gets expiry warnings), opens ports 25565, 7443 and 80 and the Bedrock range
19132 to 19231 over UDP if `ufw` is in use, and starts the `basalt-relay`
service. Certificates renew by themselves, and the
relay picks up a new one within a minute.

If the provider has its own firewall in its control panel, open TCP 25565,
7443 and 80, and UDP 19132 to 19231, there as well.

## 3. Check it

```sh
journalctl -u basalt-relay -f
```

On a BasaltOS machine, open a server's Settings, choose **Through BasaltOS
Relay**, and start it. The log shows `new server mossy-otter`, and the server
page shows the address for friends.

## Limits

They're flags on `ExecStart` in `/etc/systemd/system/basalt-relay.service`.
Run `systemctl daemon-reload && systemctl restart basalt-relay` after changing
one.

| Flag | Default | Means |
|---|---|---|
| `-max-players` | 10 | players at once per server |
| `-month-gb` | 50 | traffic per server per month |
| `-new-per-day` | 3 | new servers per network per day |
| `-expire-hours` | 24 | a server offline this long loses its address |
| `-bedrock-ports` | 19132-19231 | UDP ports for Bedrock players, one per server, or `none` |

Bedrock players count towards the same player and traffic limits. The relay
also answers Bedrock's server list itself, from what the machine last
reported, and answers each network at most 20 times in 10 seconds, so it
can't be used to flood someone else. A port range that's full means new
servers get no Bedrock port until an address expires.

Players see a plain message when a limit is reached, in the server list or on
the disconnect screen.

A few limits are fixed rather than flags, and sit far above what players
need: 100 open connections from one network, 20 server list checks at once
from one network and 50 of one server, and 20,000 connections in all. A home
on IPv6 counts as one network. A server list check is cut off after 15
seconds. A network over these limits just gets no answer.

## Addresses

A new server gets a random adjective and noun, such as `mossy-otter`. The
person can choose their own in the server's settings: 3 to 20 lowercase
letters, numbers and dashes, if no other server holds it. Each network can
change addresses 10 times a day. Once a server has been offline for
`-expire-hours`, its address is free for anyone. When a box deletes a server
it says so, and the address is freed two minutes later; that counts as one of
the network's address changes. A chosen address is asked for
again each time the server connects, so it comes back if it is still free.

## Updating the relay

A relay update that adds something, like Bedrock players, keeps working with
every BasaltOS machine already out there: older machines don't ask for it.

Copy the new `basalt` program over and restart. Machines reconnect within
seconds and keep their addresses; players in a game are dropped once and can
rejoin.

```sh
scp basalt debian@relay.basaltos.app:~/
ssh debian@relay.basaltos.app 'sudo install -m 0755 basalt /usr/local/bin/basalt && sudo systemctl restart basalt-relay'
```

## Switching a server off

Put its name, such as `mossy-otter`, on a line of its own in
`/var/lib/basalt-relay/banned.txt`. Within a minute the relay disconnects it,
and refuses it from then on. Lines starting with `#` are notes.

## What the relay keeps

`/var/lib/basalt-relay/accounts.json` holds each server's name, a hash of its
token (never the token itself), when it was made and last seen, its traffic
this month, and its Bedrock port if it has one. Players' addresses pass through the relay but aren't stored.
Minecraft encrypts logged-in players' traffic itself, so the relay can't read
the game.
