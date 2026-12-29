---
name: hotbed-falsim
description: Run L0 bare-metal Falsim simulations in Hotbed backed by immutable CladeFS snapshot rootfs images, manage rootfs snapshots, fan out multi-node exploration shards, and upgrade managed L0 falsim binaries/kernels across the fleet.
---

# Hotbed L0 Falsim

Hotbed manages and runs `falsim` directly on bare-metal Linux workers' L0 `/dev/kvm` inside locked-down systemd transient units, eliminating L2/L3 nested virtualization overhead while keeping all builds inside Firecracker workspace VMs.

## Managed L0 `falsim` component

Bare-metal Linux workers (`amd64` / `arm64` with `/dev/kvm`) advertise the `falsim-l0` capability once their managed `falsim` binary, guest `vmlinux`, and `initrd` are staged under `WorkerSystemConfig`:

- Ship a pinned release from `semistrict/falsim` to R2 and update cluster config:
  ```sh
  ./scripts/release-falsim-local.sh <tag-or-dir>
  ```
- Inspect active fleet versions and capabilities:
  ```sh
  hotbed nodes --json
  ```
- Trigger an explicit upgrade across workers (non-disruptive when only `falsim*` changes):
  ```sh
  hotbed system upgrade
  ```
- Test an unreleased `semistrict/falsim` build without touching cluster config using per-run overrides:
  ```sh
  hotbed falsim explore --spec spec.json \
    --falsim-override "v0.0.0-pr,https://.../falsim,SHA256" \
    --kernel-override "v0.0.0-pr,https://.../vmlinux,SHA256" \
    --initrd-override "v0.0.0-pr,https://.../initrd,SHA256"
  ```

## Immutable CladeFS snapshot rootfs

Instead of building and uploading full `.erofs` images on every run, sync a rootfs staging directory incrementally into an immutable CladeFS ext4 disk cell:

```sh
# Incrementally diff + update a named rootfs cell (up_to_date skips upload completely)
hotbed falsim rootfs sync -p cladefs --name cladefs-falsim-base --dir ./rootfs-stage --size-mib 512

# Or publish a prebuilt raw .erofs / .ext4 image for backwards compatibility
hotbed falsim rootfs publish -p cladefs --name cladefs-legacy --image ./rootfs.erofs

# Inspect, list, or delete snapshots
hotbed falsim rootfs ls -p cladefs
hotbed falsim rootfs show -p cladefs cladefs-falsim-base
hotbed falsim rootfs rm fsnap-<id>
```

Reference snapshots in `ClusterSpecFile` node specs as `"root": "cladefs-snap://<id>"`. On L0 workers, Hotbed exposes the immutable CladeFS version read-only over a per-run Unix NBD socket (`nbd+unix://...`) backed by `cladefsd.ReadVersion` with a 64 KiB LRU singleflight cache — zero host FUSE mounts and lazy R2 extent paging.

## Running L0 simulations & multi-node sharding

```sh
# Single-node or multi-node sharded exploration (spread across distinct falsim-l0 workers)
hotbed falsim explore -p cladefs --spec spec.json --shards 2 --time-budget 10m \
  --nemesis --minimize --report-out report.json --report-html report.html --repro-out repro.json

# Single deterministic seed/schedule run
hotbed falsim run -p cladefs --spec spec.json --seed 42 --epoch 1795651200 --report-out run.json

# Replay an archived repro.json artifact (resolves cladefs-snap:// refs onto fresh NBD sockets)
hotbed falsim replay-repro -p cladefs --spec repro.json --report-out replay.json

# Inspect, list, cancel, or download archived R2 artifacts
hotbed falsim ls -p cladefs
hotbed falsim status fsim-<id>
hotbed falsim cancel fsim-<id>
hotbed falsim download fsim-<id> report.html -o report.html
```

## In-VM zero-credential bridge

Every Hotbed VM workspace exports `HOTBED_FALSIM_URL` (mounted alongside `HOTBED_PROGRESS_URL` over the existing vsock progress bridge, requiring zero credentials inside the VM):

- `POST $HOTBED_FALSIM_URL/rootfs/plan` — compare staging manifest against latest snapshot
- `POST $HOTBED_FALSIM_URL/rootfs/commit` — multipart `meta` JSON + `tar`/`image` bytes -> `{snapshot_id, root_ref, root_hash, size_bytes, cell}`
- `POST $HOTBED_FALSIM_URL/explore`, `/run`, and `/replay-repro` — dispatch to L0 bare metal and stream NDJSON events (`started`, `progress`, `result`, `error`)
- `GET $HOTBED_FALSIM_URL/runs/{runID}/artifacts/{name}` — stream archived R2 artifacts back into the VM

Inside a workspace VM, setting `FALSIM_BACKEND=hotbed` lets `falsim` SDK callers and `tools/falsim/explore.py` transparently dispatch to L0.
