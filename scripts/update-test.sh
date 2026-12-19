#!/usr/bin/env bash
# Tries an update over the network from start to finish, minus the download:
# boots the image once, stages the image as an update the way the web page
# does, boots again and checks that the updater ran, rewrote the system and
# left the worlds partition alone. Needs scripts/build.sh --iso first.
set -euo pipefail
cd "$(dirname "$0")/.."
PATH=$PATH:/usr/sbin:/sbin
version=$(sed -n 's/^ImageVersion=//p' mkosi.conf)
image=build/basaltos-$version.raw.zst updater=build/basaltos-$version-updater.efi
port=18081 disk=build/update-test.qcow2 raw=build/update-test.raw log=build/update-test.log pid=""
for f in build/basaltos.raw "$image" "$updater"; do
  [[ -f $f ]] || { echo "Missing $f. Run scripts/build.sh --iso first."; exit 1; }
done
for t in debugfs mcopy sfdisk jq qemu-img; do
  command -v $t >/dev/null || { echo "Missing $t. Run: sudo apt install e2fsprogs mtools fdisk jq qemu-utils"; exit 1; }
done
cleanup() {
  stop_vm
  rm -f "$disk" "$disk.vars" "$disk.image" "$raw" build/update-test.part
}
stop_vm() {
  [[ -z $pid ]] || kill "$pid" 2>/dev/null || true
  [[ -z $pid ]] || wait "$pid" 2>/dev/null || true
  pid=""
}
trap cleanup EXIT

boot() { # $1: --fresh or nothing, $2: seconds to wait for the web page
  VM_DISK=$disk VM_WEB_PORT=$port VM_GAME_PORTS="" VM_MEMORY=3G VM_CPUS=2 QEMU_ARGS="-display none" scripts/run-vm.sh ${1:+"$1"} >> "$log" 2>&1 &
  pid=$!
  local limit=$((SECONDS + $2))
  until curl --noproxy '*' -sf -m 3 "http://localhost:$port/api/session" >/dev/null; do
    kill -0 "$pid" 2>/dev/null || { echo "The VM stopped by itself:"; cat "$log"; exit 1; }
    (( SECONDS < limit )) || { echo "The web page did not come up in time:"; cat "$log"; exit 1; }
    sleep 3
  done
  sleep 5 # let the control service finish starting
}

# Where partition $1 starts and how long it is, in bytes.
part() { sfdisk -J "$raw" | jq -r ".partitiontable.partitions[$(($1 - 1))] | \"\(.start * 512) \(.size * 512)\""; }
# Copy partition $1 out of the disk, or back in.
take() { read -r at size < <(part "$1"); dd if="$raw" of=build/update-test.part bs=1M iflag=skip_bytes,count_bytes skip="$at" count="$size" status=none; }
give() { read -r at _ < <(part "$1"); dd if=build/update-test.part of="$raw" bs=1M oflag=seek_bytes seek="$at" conv=notrunc status=none; }

echo "First start: makes the worlds partition"
: > "$log"
boot --fresh 300
stop_vm
qemu-img convert -O raw "$disk" "$raw"

echo "Staging the update"
read -r esp_at _ < <(part 1)
printf '{"version":"%s","size":%s,"sha256":"%s","image":"%s"}' "$version" "$(stat -c %s build/basaltos.raw)" \
  "$(sha256sum build/basaltos.raw | cut -d' ' -f1)" "$(basename "$image")" > build/apply.json
take 3
e2fsck -fy build/update-test.part >/dev/null 2>&1 || true # the VM was switched off, not shut down
debugfs -w -R "mkdir /system/update" build/update-test.part >/dev/null 2>&1 || true
debugfs -w -f - build/update-test.part >/dev/null <<EOF
write $image /system/update/$(basename "$image")
write build/apply.json /system/update/apply.json
EOF
echo "test data" > build/keep.txt
debugfs -w -R "write build/keep.txt /keep.txt" build/update-test.part >/dev/null
give 3
printf 'title BasaltOS update\nefi /EFI/basalt-update/updater.efi\n' > build/entry.conf
printf 'timeout 0\ndefault basalt-update*\n' > build/loader.conf
mmd -i "$raw@@$esp_at" ::/EFI/basalt-update 2>/dev/null || true
mcopy -o -i "$raw@@$esp_at" "$updater" ::/EFI/basalt-update/updater.efi
mcopy -o -i "$raw@@$esp_at" build/entry.conf ::/loader/entries/basalt-update.conf
mcopy -o -i "$raw@@$esp_at" build/loader.conf ::/loader/loader.conf
rm -f build/apply.json build/entry.conf build/loader.conf build/keep.txt
qemu-img convert -O qcow2 "$raw" "$disk"
rm -f "$raw"

echo "Second start: the updater runs, then BasaltOS starts again"
start=$SECONDS
boot "" 900
stop_vm
echo "Back after $((SECONDS - start))s"
qemu-img convert -O raw "$disk" "$raw"

read -r esp_at _ < <(part 1)
if mdir -i "$raw@@$esp_at" ::/EFI/basalt-update >/dev/null 2>&1; then
  echo "The updater is still on the boot partition, so it didn't finish."; exit 1
fi
take 3
e2fsck -fy build/update-test.part >/dev/null 2>&1 || true
result=$(debugfs -R "cat /system/last-update.json" build/update-test.part 2>/dev/null)
echo "Result: $result"
[[ $(jq -r .ok <<<"$result") == true && $(jq -r .version <<<"$result") == "$version" ]] || { echo "The update did not report success."; exit 1; }
[[ $(debugfs -R "cat /keep.txt" build/update-test.part 2>/dev/null) == "test data" ]] || { echo "The worlds partition lost a file."; exit 1; }
echo "Updating works ($((SECONDS))s in all)."
