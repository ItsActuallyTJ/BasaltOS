#!/usr/bin/env bash
# Builds build/basaltos.raw.
#   scripts/build.sh         the normal image
#   scripts/build.sh --iso   the normal image, plus an installer ISO for real PCs
#   scripts/build.sh --dev   with a password-free root shell on the serial port
set -euo pipefail
cd "$(dirname "$0")/.."

MKOSI_VERSION=v27.1
args=() iso=0
case "${1:-}" in
  "") ;;
  --iso) iso=1 ;;
  --dev) args+=(--profile dev) ;;
  *) sed -n '2,5p' "$0"; exit 2 ;;
esac
for t in git python3 apt-get; do
  command -v $t >/dev/null || { echo "Missing $t. This script expects Ubuntu or Debian."; exit 1; }
done
[[ -f /usr/share/keyrings/debian-archive-keyring.gpg ]] || { echo "Run first: sudo apt install debian-archive-keyring"; exit 1; }
if [[ $iso == 1 ]]; then
  for t in xorriso mcopy zstd; do
    command -v $t >/dev/null || { echo "Run first: sudo apt install xorriso mtools dosfstools zstd"; exit 1; }
  done
fi

mkosi=${MKOSI:-$PWD/.tools/mkosi/bin/mkosi}
if [[ ! -x $mkosi ]]; then
  git clone --quiet --depth 1 --branch "$MKOSI_VERSION" -c advice.detachedHead=false https://github.com/systemd/mkosi .tools/mkosi
fi
sudo=()
[[ $EUID == 0 ]] || sudo=(sudo)
mkdir -p build/packages
"${sudo[@]}" "$mkosi" "${args[@]}" --force build
if [[ $iso == 1 ]]; then
  version=$(sed -n 's/^ImageVersion=//p' mkosi.conf)
  "${sudo[@]}" "$mkosi" --directory installer --image-version "$version" --force build
fi
[[ $EUID == 0 ]] || sudo chown "$(id -u):$(id -g)" build build/basaltos* build/installer* 2>/dev/null || true
echo
if [[ $iso == 1 ]]; then
  scripts/make-iso.sh "$version"
  echo "Done: build/basaltos-$version-installer.iso"
else
  echo "Done. Boot it with scripts/run-vm.sh ${1:-}"
fi
