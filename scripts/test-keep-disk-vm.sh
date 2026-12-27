#!/usr/bin/env bash
# Runs TestKeepDiskInVMs, which copies the disks of real VMs, against a machined
# of its own with a throwaway key and a folder for a bucket: never a node's.
#
# Run it as root in a hotbed workspace (it needs /dev/kvm and about 12 GiB), as
#
#   go build -o DIR/guestd ./cmd/hotbed-guestd      # with CGO_ENABLED=0
#   go test -c -tags vmtest -o DIR/worker.test ./internal/worker
#   sudo scripts/test-keep-disk-vm.sh DIR
#
# where DIR also holds machined, firecracker and vmlinux, those of a node.
set -euo pipefail

[[ $# == 1 && $EUID == 0 ]] || { echo "usage, as root: $0 DIR" >&2; exit 2; }
bin=$(cd "$1" && pwd)
for f in machined firecracker vmlinux guestd worker.test; do
  [[ -s $bin/$f ]] || { echo "$0: no $f in $bin" >&2; exit 2; }
done

# Beside DIR's files, not in /tmp, which may be a tmpfs: cladefs wants reflinks.
state=$(mktemp -d "$bin/state.XXXXXX")
machined=
cleanup() {
  local status=$?
  if [[ -n $machined ]]; then
    kill "$machined" 2>/dev/null || true
    wait "$machined" 2>/dev/null || true
  fi
  if ((status)); then
    echo "--- the end of machined's log" >&2
    tail -n 60 "$state/machined.log" >&2 || true
  fi
  rm -rf "$state"
}
trap cleanup EXIT

mkdir "$state"/{bucket,disk,journal,images,vms}
(umask 077 && openssl rand -hex 32 >"$state/key")
cat >"$state/cladefs.toml" <<TOML
[daemon]
vm_socket = "$state/vm.sock"
token = 1
[bucket]
url = "file://$state/bucket"
[memory]
bytes = "5GiB"
[disk]
part_cache = true
ephemeral_journal = "$state/journal"
[[disks]]
id = "disk0"
path = "$state/disk"
TOML
CLADEFS_MASTER_KEY_FILE=$state/key "$bin/machined" --socket "$state/machined.sock" \
  --images "$state/images" --state "$state/vms" --helper "$bin/firecracker" \
  --cladefs-config "$state/cladefs.toml" >"$state/machined.log" 2>&1 &
machined=$!
until [[ -S $state/machined.sock ]]; do
  kill -0 "$machined" 2>/dev/null || { echo "$0: machined exited" >&2; exit 1; }
  ((SECONDS < 60)) || { echo "$0: machined opened no socket within a minute" >&2; exit 1; }
  sleep 0.1
done

HOTBED_TEST_MACHINED_SOCK=$state/machined.sock HOTBED_TEST_MACHINED_IMAGES=$state/images \
  HOTBED_TEST_KERNEL=$bin/vmlinux HOTBED_TEST_GUESTD=$bin/guestd \
  "$bin/worker.test" -test.v -test.run '^TestKeepDiskInVMs$'
