#!/usr/bin/env bash
# Runs the worker's tests of real VMs (internal/worker/real_vm_test.go) against
# two machineds of its own, as if of two nodes, with a throwaway key and a folder
# for a bucket: never a node's.
#
# Run it as root in a hotbed workspace (it needs /dev/kvm and about 12 GiB), as
#
#   go build -o DIR/guestd ./cmd/hotbed-guestd      # with CGO_ENABLED=0
#   go test -c -tags vmtest -o DIR/worker.test ./internal/worker
#   sudo scripts/test-real-vms.sh DIR [TESTS]
#
# where DIR also holds machined, firecracker and vmlinux, those of a node, and
# TESTS is a pattern for -test.run.
set -euo pipefail

[[ $# -ge 1 && $EUID == 0 ]] || { echo "usage, as root: $0 DIR [TESTS]" >&2; exit 2; }
bin=$(cd "$1" && pwd)
for f in machined firecracker vmlinux guestd worker.test; do
  [[ -s $bin/$f ]] || { echo "$0: no $f in $bin" >&2; exit 2; }
done

# Beside DIR's files, not in /tmp, which may be a tmpfs: cladefs wants reflinks.
state=$(mktemp -d "$bin/state.XXXXXX")
machineds=()
cleanup() {
  local status=$?
  if ((${#machineds[@]})); then
    kill "${machineds[@]}" 2>/dev/null || true
    wait "${machineds[@]}" 2>/dev/null || true
  fi
  if ((status)); then
    echo "--- the end of the machineds' logs" >&2
    tail -n 60 "$state"/node?/machined.log >&2 || true
  fi
  rm -rf "$state"
}
trap cleanup EXIT

mkdir "$state/bucket"
(umask 077 && openssl rand -hex 32 >"$state/key")
for n in 1 2; do
  node=$state/node$n
  mkdir -p "$node"/{disk,journal,images,vms}
  cat >"$node/cladefs.toml" <<TOML
[daemon]
vm_socket = "$node/vm.sock"
token = 1
[bucket]
url = "file://$state/bucket"
[memory]
bytes = "4GiB"
[disk]
part_cache = true
ephemeral_journal = "$node/journal"
[[disks]]
id = "disk0"
path = "$node/disk"
[peers]
address = "127.0.0.1:918$n"
site = "test"
insecure_disable_mtls = true
TOML
  CLADEFS_MASTER_KEY_FILE=$state/key "$bin/machined" --socket "$node/machined.sock" \
    --images "$node/images" --state "$node/vms" --helper "$bin/firecracker" \
    --cgroup-base "/sys/fs/cgroup/hotbed-test-$n" \
    --cladefs-config "$node/cladefs.toml" >"$node/machined.log" 2>&1 &
  machineds+=($!)
  # One at a time, as the first formats the bucket.
  until [[ -S $node/machined.sock ]]; do
    kill -0 "${machineds[@]}" 2>/dev/null || { echo "$0: a machined exited" >&2; exit 1; }
    ((SECONDS < 60)) || { echo "$0: machined opened no socket within a minute" >&2; exit 1; }
    sleep 0.1
  done
done

HOTBED_TEST_NODES=$state/node1,$state/node2 HOTBED_TEST_PEERS=127.0.0.1:9181,127.0.0.1:9182 \
  HOTBED_TEST_KERNEL=$bin/vmlinux HOTBED_TEST_GUESTD=$bin/guestd \
  "$bin/worker.test" -test.v -test.run "${2:-InVMs$}"
