#!/usr/bin/env bash
# Replaces the system on a VM's disk and leaves the worlds and settings alone.
#   scripts/update-disk.sh build/basaltos.raw build/vm.qcow2
# The disk has three parts: boot files, system, worlds. Only the first two are
# rewritten. The old disk is kept next to the new one until you delete it.
set -euo pipefail
image=$1 disk=$2
PATH=$PATH:/usr/sbin:/sbin
for t in qemu-img sfdisk python3; do command -v $t >/dev/null || { echo "Missing $t. Run: sudo apt install qemu-utils fdisk python3"; exit 1; }; done
if command -v fuser >/dev/null && fuser -s "$disk" 2>/dev/null; then echo "Shut the VM down first."; exit 1; fi

work=$(mktemp -d "$(dirname "$disk")/update.XXXXXX")
trap 'rm -rf "$work"' EXIT
echo "Updating the system on $disk. Worlds and settings stay."
qemu-img convert -O raw "$image" "$work/new"
qemu-img convert -O raw "$disk" "$work/vm"

part() { sfdisk --json "$1" | python3 -c "
import json,sys
p=json.load(sys.stdin)['partitiontable']['partitions'][int(sys.argv[1])]
print(p['start'],p['size'],p['uuid'],p.get('name',''))" "$2"; }
for i in 0 1; do
  read -r start size uuid label < <(part "$work/new" $i)
  read -r start2 size2 _ _ < <(part "$work/vm" $i)
  if [[ $start != "$start2" || $size != "$size2" ]]; then
    echo "This image has a different disk layout, so the VM can't be updated in place."; exit 1
  fi
  dd if="$work/new" of="$work/vm" bs=1M iflag=skip_bytes,count_bytes oflag=seek_bytes \
    skip=$((start * 512)) seek=$((start * 512)) count=$((size * 512)) conv=notrunc status=none
  # The boot files look the system up by this id.
  sfdisk --quiet --part-uuid "$work/vm" $((i + 1)) "$uuid"
  sfdisk --quiet --part-label "$work/vm" $((i + 1)) "$label"
done
qemu-img convert -O qcow2 "$work/vm" "$work/done"
mv "$disk" "$disk.old"
mv "$work/done" "$disk"
echo "Done. The previous disk is $disk.old; delete it once you're happy."
