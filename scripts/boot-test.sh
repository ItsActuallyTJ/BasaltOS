#!/usr/bin/env bash
# Boots build/basaltos.raw on a throwaway disk and checks that the web page
# comes up and keeps private pages private. Your usual VM is left alone.
set -euo pipefail
cd "$(dirname "$0")/.."
port=18080 disk=build/boot-test.qcow2 log=build/boot-test.log pid=""
cleanup() {
  [[ -z $pid ]] || kill "$pid" 2>/dev/null || true
  [[ -z $pid ]] || wait "$pid" 2>/dev/null || true
  rm -f "$disk" "$disk.vars" "$disk.image"
}
trap cleanup EXIT

VM_DISK=$disk VM_WEB_PORT=$port VM_GAME_PORTS="" VM_MEMORY=2G VM_CPUS=2 QEMU_ARGS="-display none" scripts/run-vm.sh --fresh > "$log" 2>&1 &
pid=$!
limit=$((SECONDS + 300))
until answer=$(curl --noproxy '*' -sf -m 3 "http://localhost:$port/api/session"); do
  kill -0 "$pid" 2>/dev/null || { echo "The VM stopped by itself:"; cat "$log"; exit 1; }
  (( SECONDS < limit )) || { echo "The web page did not come up within 5 minutes:"; cat "$log"; exit 1; }
  sleep 2
done
[[ $answer == *'"needsSetup":true'* ]] || { echo "Unexpected answer: $answer"; exit 1; }
# Nothing private may be readable before setup.
code=$(curl --noproxy '*' -s -o /dev/null -w '%{http_code}' "http://localhost:$port/api/overview")
[[ $code == 401 ]] || { echo "The overview answered $code before anyone signed in"; exit 1; }
echo "It boots, and the web page works (${SECONDS}s)."
