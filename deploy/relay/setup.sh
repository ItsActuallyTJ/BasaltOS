#!/bin/sh
# Sets up BasaltOS Relay on a fresh Debian or Ubuntu server. Run as root,
# after the DNS records point here (see README.md):
#   sudo sh setup.sh you@example.com
# It needs the basalt program next to it, from a release or built with
#   cd src && CGO_ENABLED=0 go build -o ../deploy/relay/basalt .
set -eu
email=${1:?usage: sh setup.sh your-email-for-certificate-notices}
here=$(cd "$(dirname "$0")" && pwd)
[ -x "$here/basalt" ] || { echo "Put the basalt program next to this script first."; exit 1; }

apt-get update
apt-get install -y certbot

id basalt-relay >/dev/null 2>&1 || useradd --system --no-create-home --shell /usr/sbin/nologin basalt-relay
install -m 0755 "$here/basalt" /usr/local/bin/basalt
install -d -m 0700 -o basalt-relay -g basalt-relay /var/lib/basalt-relay /var/lib/basalt-relay/tls

# certbot keeps its files readable by root only. After each renewal this
# hook copies the certificate where the relay, which doesn't run as root,
# can read it. The relay notices the new one within a minute.
mkdir -p /etc/letsencrypt/renewal-hooks/deploy
cat > /etc/letsencrypt/renewal-hooks/deploy/basalt-relay.sh <<'HOOK'
#!/bin/sh
install -m 0600 -o basalt-relay -g basalt-relay /etc/letsencrypt/live/relay.basaltos.app/fullchain.pem /etc/letsencrypt/live/relay.basaltos.app/privkey.pem /var/lib/basalt-relay/tls/
HOOK
chmod 0755 /etc/letsencrypt/renewal-hooks/deploy/basalt-relay.sh

# Port 80 is needed for a moment to prove the name is ours, and again at each
# renewal.
certbot certonly --standalone --non-interactive --agree-tos -m "$email" -d relay.basaltos.app
/etc/letsencrypt/renewal-hooks/deploy/basalt-relay.sh

if command -v ufw >/dev/null; then
  ufw allow OpenSSH
  ufw allow 25565/tcp comment 'Minecraft players'
  ufw allow 7443/tcp comment 'BasaltOS machines'
  ufw allow 80/tcp comment 'certificate renewal'
  ufw allow 19132:19231/udp comment 'Bedrock players'
fi

install -m 0644 "$here/basalt-relay.service" /etc/systemd/system/basalt-relay.service
systemctl daemon-reload
systemctl enable --now basalt-relay
sleep 1
systemctl --no-pager status basalt-relay | head -n 5
echo "BasaltOS Relay is running. Logs: journalctl -u basalt-relay -f"
