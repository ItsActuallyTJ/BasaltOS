#!/usr/bin/env bash
# Wraps the installer and the system image into one ISO. It boots from a USB
# stick (written as is), from a CD, and in virtual machines. UEFI only.
#   scripts/make-iso.sh VERSION      called by scripts/build.sh --iso
set -euo pipefail
cd "$(dirname "$0")/.."
version=$1
uki=build/installer.efi raw=build/basaltos.raw iso=build/basaltos-$version-installer.iso
for t in xorriso mcopy mkfs.vfat zstd sha256sum; do
  command -v $t >/dev/null || PATH=$PATH:/usr/sbin:/sbin command -v $t >/dev/null || { echo "Missing $t. Run: sudo apt install xorriso mtools dosfstools zstd"; exit 1; }
done
PATH=$PATH:/usr/sbin:/sbin
work=$(mktemp -d build/iso.XXXXXX)
trap 'rm -rf "$work"' EXIT

# The compressed image and the installer are also what boxes download to
# update over the network, so they are kept next to the ISO.
echo "Compressing the system image"
mkdir "$work/root"
zstd -q -f -T0 -15 "$raw" -o "build/basaltos-$version.raw.zst"
ln "build/basaltos-$version.raw.zst" "$work/root/basaltos.raw.zst"
cp "$uki" "build/basaltos-$version-updater.efi"
printf '{"version":"%s","size":%s,"sha256":"%s"}\n' "$version" "$(stat -c %s "$raw")" "$(sha256sum "$raw" | cut -d' ' -f1)" > "$work/root/basaltos.json"

# The small FAT disk that a PC's firmware looks for, holding just the installer.
need=$(( $(stat -c %s "$uki") / 1048576 + 8 ))
mkfs.vfat -C -F 32 -n BASALTBOOT "$work/efi.img" $(( (need < 40 ? 40 : need) * 1024 )) >/dev/null
mmd -i "$work/efi.img" ::/EFI ::/EFI/BOOT
mcopy -i "$work/efi.img" "$uki" ::/EFI/BOOT/BOOTX64.EFI

# The boot files sit inside the disc's own file system, with a partition entry
# pointing at them. Firmware reading a USB stick uses the partition entry. When
# reading a CD it uses the boot record, and ignores anything past the disc's
# stated end, so appending them as a separate partition would not work there.
echo "Writing $iso"
mv "$work/efi.img" "$work/root/efi.img"
xorriso -as mkisofs -quiet -V BASALTOS -iso-level 3 -R -o "$iso" \
  -e efi.img -no-emul-boot -boot-load-size 0 \
  -efi-boot-part --efi-boot-image --protective-msdos-label \
  "$work/root" 2>&1 | grep -v '^xorriso\|^$' || true
[[ -s $iso ]] || { echo "The ISO could not be written."; exit 1; }
(cd build && sha256sum "$(basename "$iso")" > "$(basename "$iso").sha256")
