#!/usr/bin/env bash
# Fetches the Go release the image, the installer and the relay are built
# with, checked against the checksum go.dev publishes, into .toolchain/go.
# The image build runs without a network, so this runs before it.
# To move to a newer Go: change GO_VERSION and both checksums (from
# https://go.dev/dl/?mode=json) and the go line in src/go.mod, together.
set -euo pipefail
cd "$(dirname "$0")/.."

GO_VERSION=1.26.12
declare -A GO_SHA256=(
  [amd64]=625e6b3f7170876645a980a9c5813c1bba8b3182ba2d06f002b8dcbb599b9f1f
  [arm64]=f9d17b1a3568a74cf5ff519f43de64dd6b90460fb0fc875324b3df8aba991428
)

case "$(uname -m)" in
  x86_64) arch=amd64 ;;
  aarch64 | arm64) arch=arm64 ;;
  *) echo "No Go release is pinned for $(uname -m)."; exit 1 ;;
esac
want=${GO_SHA256[$arch]}

# Already there and the right one: nothing to do.
if [[ -x .toolchain/go/bin/go ]] && [[ "$(cat .toolchain/go/.checked 2>/dev/null)" == "go$GO_VERSION $want" ]]; then
  exit 0
fi

tarball=go$GO_VERSION.linux-$arch.tar.gz
mkdir -p build/toolchain .toolchain
if [[ ! -f build/toolchain/$tarball ]] || ! echo "$want  build/toolchain/$tarball" | sha256sum -c --quiet - 2>/dev/null; then
  echo "Downloading Go $GO_VERSION"
  curl --fail --silent --show-error --location --proto '=https' --tlsv1.2 \
    -o "build/toolchain/$tarball.part" "https://go.dev/dl/$tarball"
  mv "build/toolchain/$tarball.part" "build/toolchain/$tarball"
fi
if ! echo "$want  build/toolchain/$tarball" | sha256sum -c --quiet -; then
  rm -f "build/toolchain/$tarball"
  echo "The Go download doesn't match its published checksum, so it was removed. Try again."
  exit 1
fi
rm -rf .toolchain/go .toolchain/go.new
mkdir .toolchain/go.new
tar -xzf "build/toolchain/$tarball" -C .toolchain/go.new --strip-components=1
.toolchain/go.new/bin/go version | grep -q "go$GO_VERSION " || { echo "The Go download isn't Go $GO_VERSION."; exit 1; }
echo "go$GO_VERSION $want" > .toolchain/go.new/.checked
mv .toolchain/go.new .toolchain/go
echo "Go $GO_VERSION is ready in .toolchain/go"
