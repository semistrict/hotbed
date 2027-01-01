---
name: hotbed-falsim
description: Run L0 bare-metal Falsim simulations in Hotbed backed by immutable CladeFS snapshot rootfs images, manage rootfs snapshots, fan out multi-node exploration shards, and upgrade managed L0 falsim binaries/kernels across the fleet.
---

# Hotbed L0 Falsim

Hotbed manages and runs `falsim` directly on bare-metal Linux workers' L0 `/dev/kvm` inside locked-down systemd transient units, eliminating L2/L3 nested virtualization overhead while keeping all builds inside Firecracker workspace VMs.

## Managed L0 `falsim` component

Use Falsim v0.9.0 or newer with matching guest kernel and initrd. The worker runs the top-level `run`, `explore`, `merge-reports` and `replay-repro` commands. Give the executable a release version such as `falsim-v0.9.0` or `v0.9.1-rc.1`, including for overrides. A commit hash alone cannot establish the runtime version.

Bare-metal Linux workers (`amd64` / `arm64` with `/dev/kvm`) advertise the `falsim-l0` capability once their managed `falsim` binary, guest `vmlinux`, and `initrd` are staged under `WorkerSystemConfig`. When a relocatable `system.falsimBpfToolchain` tarball (`falsim-bpf-toolchain-linux-<arch>.tar.gz`) is also staged and verified, workers advertise `falsim-ebpf-rust`, mount the toolchain read-only via `FALSIM_BPF_TOOLCHAIN_DIR` (and `FALSIM_BPF_VENDOR_DIR` when `vendor/` is present), and share a persistent read-write `FALSIM_EBPF_CACHE_DIR` across runs so `EbpfSpec::RustSource` programs compile offline and hit cache:

- Ship a pinned release (and optional relocatable BPF toolchain) from `semistrict/falsim` to R2 and update cluster config:
  ```sh
  ./scripts/release-falsim-local.sh --tarball falsim-x86_64-linux.tar.gz --bpf-toolchain falsim-bpf-toolchain-linux-amd64.tar.gz --tag v0.11.0 --apply
  ```
- Or publish/update only the managed BPF toolchain:
  ```sh
  ./scripts/release-falsim-local.sh --bpf-toolchain falsim-bpf-toolchain-linux-amd64.tar.gz --tag v0.11.0 --apply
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
    --falsim-override "v0.9.1-rc.1,https://.../falsim,SHA256" \
    --kernel-override "v0.9.1-rc.1,https://.../vmlinux,SHA256" \
    --initrd-override "v0.9.1-rc.1,https://.../initrd,SHA256"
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

Reference snapshots in `ClusterSpecFile` node specs as `"root": "cladefs-snap://<id>"`. On L0 workers, Hotbed exposes the immutable CladeFS version read-only over a per-run Unix NBD socket (`nbd+unix://...`) backed by `cladefsd.ReadVersion` with a 256 KiB LRU singleflight cache — zero host FUSE mounts and lazy R2 extent paging.

## Mounting runtime inputs separately from the OS

Publish one portable tree (an application, test executable, runfiles, scripts, fixtures or disk images). The CLI accepts a directory or a prepared uncompressed tar. Use the same project for publication and runs.

```sh
app=$(hotbed falsim mount -p demo --dir ./runtime --json | jq -er .data.rootRef)
# Or use hotbed falsim mount -p demo --tar runtime.tar --json
jq --arg app "$app" '.nodes |= map(if .name=="driver" then
  .mounts = [{source:$app, target:"/app", read_only:true},
             {source:($app+"/fixtures/state"), target:"/state", read_only:false}]
  | .command = ["/app/probe"] else . end)' base.json > spec.json
hotbed falsim run -p demo --spec spec.json --seed 42
hotbed falsim explore -p demo --spec spec.json --branches 4 --repro-out repro.json
# On a discovered failure, keep both snapshots and replay the exported reproducer.
hotbed falsim replay-repro -p demo --spec repro.json
```

- A source is `cladefs-snap://fsnap-ID` for the whole tree or that URI followed by `/relative/path` to a regular file or directory. Mount targets must be absolute and non-overlapping. Set `read_only:true` explicitly for application inputs. Falsim defaults an omitted flag to writable.
- The uploaded source stays immutable. Falsim owns the private VirtioFS edits, branch checkpoints and restart behavior. Selecting one source on two nodes reuses the inputs. It does not create a shared writable volume. For crash-persistent storage use Falsim's `disk_mib` and `disk_mount`, optionally with `disk_image` set to a snapshot URI ending in a raw image file. Leave named volumes and tmpfs translated by Falsim in their native forms.
- Materialize external Bazel links in the portable tree before packing. Internal relative symlinks are allowed. Use real paths for the mount sources themselves. Tar entries must be relative paths, regular files, directories or relative symlinks. No hard links or devices. The limit is 2 GiB and 100,000 entries. Executable permissions are preserved.
- Hotbed stores the archive in an independent raw CladeFS cell. Identical archive bytes reuse the project's snapshot. Each L0 worker verifies SHA256 before publishing its cached tree. Changing a binary creates a new input snapshot and leaves `node.root` unchanged. Keep the old IDs for replay. `hotbed falsim rootfs ls/show/rm` also manages these snapshots (format `mount-tar`).
- Check `hotbed nodes --json` for `falsim-mounts` on the intended L0 workers. For portable replays across cache eviction and workers the engine must support `FALSIM_SOURCE_DIGESTS`, a JSON object mapping each canonical source path to the lowercase archive SHA256 plus the selected `/relative/path`, if any. The original 0.9.0 release can include host directory timestamps in the cluster identity.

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

- `GET $HOTBED_FALSIM_URL/mounts/{sha256}` — look up a lowercase archive SHA256 in the workspace project (404 on cache miss)
- `POST $HOTBED_FALSIM_URL/mounts` — send the uncompressed tar directly as the request body. Both mount endpoints return `{snapshot_id, root_ref, root_hash}`. Use `root_ref` in the same spec as the CLI. The bridge cannot read a workspace path directly.
- `POST $HOTBED_FALSIM_URL/rootfs/plan` — compare staging manifest against latest snapshot
- `POST $HOTBED_FALSIM_URL/rootfs/commit` — multipart `meta` JSON + `tar`/`image` bytes -> `{snapshot_id, root_ref, root_hash, size_bytes, cell}`
- `POST $HOTBED_FALSIM_URL/explore`, `/run`, and `/replay-repro` — dispatch to L0 bare metal and stream NDJSON events (`started`, `progress`, `result`, `error`)
- `GET $HOTBED_FALSIM_URL/runs/{runID}/artifacts/{name}` — stream archived R2 artifacts back into the VM

Inside a workspace VM, setting `FALSIM_BACKEND=hotbed` lets `falsim` SDK callers and `tools/falsim/explore.py` transparently dispatch to L0.
