#!/usr/bin/env bash
# Boots the image in a virtual PC.
#   scripts/run-vm.sh             keep the VM's disk between runs
#   scripts/run-vm.sh --update    put the newest image in the VM, keep its worlds
#   scripts/run-vm.sh --fresh     start over with an empty machine
#   scripts/run-vm.sh --dev       boot the dev image, with a root shell in this terminal
#   scripts/run-vm.sh --install   a blank PC that starts from the installer ISO, as a
#                                 real one would (starts over each time)
#   scripts/run-vm.sh --installed start the PC that --install set up again
#
# VM_PORTS="8123 24454/udp"   also pass these ports on, for plugins that need one
# VM_BRIDGE=br0               join a real network through a bridge you already have
# VM_WEB_PORT=8080            where the web page appears on this computer
# VM_MEMORY=6G VM_CPUS=4      size of the virtual PC
# VM_DISK=build/other.qcow2   use another disk, to leave your usual VM alone
# QEMU_ARGS                   anything else for QEMU
set -euo pipefail
cd "$(dirname "$0")/.."

name=basaltos disk=build/vm.qcow2 serial=none fresh=0 update=0 install=0
for a in "$@"; do
  case $a in
    --fresh) fresh=1 ;;
    --update) update=1 ;;
    --dev) name=basaltos-dev disk=build/vm-dev.qcow2 serial=mon:stdio ;;
    --install) install=1 disk=build/vm-installed.qcow2 ;;
    --installed) install=2 disk=build/vm-installed.qcow2 ;;
    *) sed -n '2,16p' "$0"; exit 2 ;;
  esac
done
first() { for f in "$@"; do [[ -f $f ]] && { echo "$f"; return; }; done; return 0; }
need_image() { echo "No image in build/. Run scripts/build.sh first, or put a downloaded $name.qcow2 there."; exit 1; }

disk=${VM_DISK:-$disk}

command -v qemu-system-x86_64 >/dev/null || { echo "Install QEMU first: sudo apt install qemu-system-x86 qemu-utils ovmf"; exit 1; }
image=$(first build/$name.raw build/$name.qcow2)
fw=$(first /usr/share/OVMF/OVMF_CODE_4M.fd /usr/share/edk2/x64/OVMF_CODE.4m.fd)
vars=$(first /usr/share/OVMF/OVMF_VARS_4M.fd /usr/share/edk2/x64/OVMF_VARS.4m.fd)
[[ -n $fw && -n $vars ]] || { echo "UEFI firmware not found. Install the ovmf package."; exit 1; }

cdrom=()
if [[ $install == 1 ]]; then
  iso=$(ls -t build/basaltos-*-installer.iso 2>/dev/null | head -n 1)
  [[ -n $iso ]] || { echo "No installer in build/. Run scripts/build.sh --iso first."; exit 1; }
  echo "Starting a blank 20 GB PC from $iso"
  rm -f "$disk" "$disk.vars"
  qemu-img create -q -f qcow2 "$disk" 20G
  cp "$vars" "$disk.vars"
  # It stays in the drive, as a forgotten stick would. The installer puts the
  # disk first in the boot order, so the PC should start from the disk anyway.
  cdrom=(-cdrom "$iso")
elif [[ $install == 2 ]]; then
  [[ -f $disk ]] || { echo "Nothing installed yet. Run scripts/run-vm.sh --install first."; exit 1; }
elif [[ $update == 1 && -f $disk && $fresh == 0 ]]; then
  [[ -n $image ]] || need_image
  scripts/update-disk.sh "$image" "$disk"
elif [[ $fresh == 1 || ! -f $disk ]]; then
  [[ -n $image ]] || need_image
  echo "Creating a 20 GB virtual disk (it only uses what it needs)"
  qemu-img convert -O qcow2 "$image" "$disk"
  qemu-img resize -q "$disk" 20G
  cp "$vars" "$disk.vars"
elif [[ -n $image && $image -nt $disk.image ]]; then
  echo "Note: build/ has a newer image than this VM. Use --update to install it and keep your worlds."
fi
[[ $install == 0 ]] && [[ $fresh == 1 || $update == 1 || ! -f $disk.image ]] && touch "$disk.image"

accel=(-accel kvm -cpu host)
if [[ ! -w /dev/kvm ]]; then
  # Java miscompiles on QEMU's parallel or newest emulated CPUs, so keep it simple.
  # shellcheck disable=SC2054
  accel=(-accel tcg,thread=single -cpu Nehalem)
  echo "Warning: no hardware virtualization (KVM), so the CPU is emulated."
  echo "Everything will be very slow, and Java itself can crash at random."
  echo "Turn on VT-x or AMD-V in the BIOS, or run: sudo usermod -aG kvm \$USER  (then log in again)"
fi

echo
if [[ -n ${VM_BRIDGE:-} ]]; then
  # A real place on the network: the VM gets an address of its own.
  # Each copy of the VM needs its own card number, or the network mixes them up.
  mac=52:54:00:$(echo "$PWD/$disk" | md5sum | sed 's/\(..\)\(..\)\(..\).*/\1:\2:\3/')
  net=(-netdev "bridge,id=n,br=$VM_BRIDGE" -device "virtio-net-pci,netdev=n,mac=$mac")
  echo "  The VM's screen shows its address. http://basalt.local should work too."
else
  # Private network: only ports passed on here can be reached, and only
  # through this computer. The VM is told, so its screen shows what works.
  web=${VM_WEB_PORT:-8080}
  fwd="hostfwd=tcp:127.0.0.1:$web-:80"
  for p in ${VM_GAME_PORTS-25565 25566 25567 25568 25569} ${VM_PORTS:-}; do
    proto=tcp; [[ $p == */udp ]] && proto=udp
    n=${p%/*}
    [[ $n =~ ^[0-9]+$ ]] || { echo "VM_PORTS: '$p' is not a port. Use for example VM_PORTS=\"8123 24454/udp\""; exit 2; }
    fwd+=",hostfwd=$proto:127.0.0.1:$n-:$n"
  done
  # shellcheck disable=SC2054
  net=(-netdev "user,id=n,$fwd" -device virtio-net-pci,netdev=n
       -smbios "type=11,value=io.systemd.credential:basalt.address=localhost:$web")
  echo "  Web page:   http://localhost:$web"
  echo "  Minecraft:  localhost     (add the port if it isn't 25565)"
fi
echo
exec qemu-system-x86_64 -name BasaltOS -machine q35 "${accel[@]}" \
  -smp "${VM_CPUS:-4}" -m "${VM_MEMORY:-6G}" \
  -drive if=pflash,format=raw,readonly=on,file="$fw" \
  -drive if=pflash,format=raw,file="$disk.vars" \
  -drive if=virtio,format=qcow2,file="$disk" "${cdrom[@]}" \
  "${net[@]}" \
  -device virtio-rng-pci -vga virtio -serial "$serial" ${QEMU_ARGS:-}
