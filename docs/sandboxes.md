# Leased Linux sandboxes

Use this opt-in API when a trusted service needs a disposable Firecracker VM without a build session. The caller supplies a unique boot ID, an image alias, resource requirements and a network policy. Hotbed chooses a worker. This feature is disabled until an operator authorizes clients and installs images.

## Operator prerequisites

* Use Linux workers with KVM, a working machined/Firecracker backend, CladeFS ephemeral storage, and a guest kernel matching the installed virtio-extent device protocol. Verify the worker's active vm.kernelPath against the installed machined release. An older file at the default path can have an incompatible protocol and hang root mount. The worker stages its configured kernel in machined's image directory.
* Install a credential-free exported root tar for the worker architecture using the admin workflow below.
  Each boot imports an independent sparse 20 GiB ext4 cell.
* Configure the edge secret `SANDBOX_CLIENTS` as a JSON object keyed by the lowercase SHA-256 hex digest of the **ASCII text** of each random 64-lowercase-hex service key, without a newline. Each value identifies a bound Hotbed organization, a stable owner unique within that organization and its authorized aliases. For example, a value could be `{"org":"org_example","owner":"automation","images":["agent-v3"]}`. Keep the original key in the calling service's secret store. Two keys with the same org and owner share access to the same handles for the images they can use. Use that only for deliberate rotation.
* For cold migration, configure the same CladeFS bucket and tenant, working peer addresses, the same site and architecture, and mutually authenticated peer transport on both workers. Both need the approved alias. Keep clocks synchronized. Allow at least 120 seconds on the lease before requesting a move.

## Live image installation

Sign in to Hotbed as an admin of the default fleet and verify the approved SHA-256 independently.
Use the same HTTPS controller and organization for upload and install.
Use a new alias for each revision and architecture.
From a Hotbed checkout, upload once and select each worker explicitly.

```sh
set -eu
image=agent-v3
file=/path/to/approved.tar
sha256=REPLACE_WITH_APPROVED_LOWERCASE_SHA256
printf '%s  %s\n' "$sha256" "$file" | sha256sum --check -
./scripts/upload-artifact.sh "sandboxes/$sha256/$image.tar" "$file"
hotbed system install-sandbox-image ubu1 "$image" --sha256 "$sha256"
hotbed nodes --json | jq '.data.nodes[] | {hostname, online, capabilities: .resources.capabilities}'
```

Wait for the target to advertise `sandbox-install-v1` before installation and `sandbox-v1:<alias>` on its next heartbeat afterward.
The first dispatch permanently pins the alias to the full digest even if the acknowledgement is lost.
Retry with the same values.
Only the selected worker and fleet admins can download that managed artifact.
A service key cannot install images, and installing an image does not grant a service access to it.

The worker verifies the download before publishing a read-only file in `<machined --images>/sandboxes/<alias>.tar` (normally under `/var/lib/machined/images`).
It verifies a preinstalled file in place and refuses to replace conflicting contents.
Keep the image directory and its parents under operator control.
Use regular, world-readable files with no additional hard links and no group or other write permissions.
No shell, worker, or machined restart is required.

## Diagnosing ext4 import failures

An advertised alias confirms that the tar is installed.
Booting a sandbox also requires machined to stream the tar into `mke2fs -d -`.
That requires e2fsprogs 1.47.1 or newer with libarchive support at build time and the libarchive shared library at runtime.
Ubuntu 24.04's stock 1.47.0 treats the dash as a directory and fails the import.

For an HTTP 502 during creation, check `hotbed daemon-logs --source NODE --query "sandbox ext4 image import failed"`.
The warning identifies the image alias, import stage and RPC status without recording the boot environment or raw error.
Check the formatter on **machined's service PATH**, which can differ from the login shell's.
New Hotbed cloud nodes build and verify a private copy before joining.
For a manually provisioned host, install the prerequisites from `cf-controller/src/cloud/bootstrap.ts` and run `sudo bash cf-controller/src/cloud/mke2fs.sh /opt/hotbed/ext4/bin` from the checkout.
The script imports a test file and reads it back with debugfs.
Put that directory first on machined's service PATH during planned maintenance.
Changing a unit's environment takes effect on its next start.
Leave active VMs running.

## Guest protocol

The tar supplies executable `/init`. Start a host-only HTTP server on vsock port 80 and reject any peer other than the host CID, including guest loopback. Accept these requests without redirects.

| Request | Guest behavior |
| --- | --- |
| GET /ready | Return 204 once the management agent is ready. This probe can repeat. |
| POST /start | Read JSON `{env,maintenance}`, start the image's workload once, return 204. Missing fields mean an empty map and false. Maintenance mode must support exec without starting the normal workload. |
| POST /exec | Read `{args,env?,stdin?}`. Return 200 with JSON `{stdout,stderr,exitCode}`. Inputs and outputs are UTF-8 text. |
| POST /stop | Gracefully stop the workload, flush changes, release external locks and return 204 within ten seconds. |

Each application port needs its own host-only vsock listener. It can forward to a guest loopback service. No host TCP port opens. Readiness means the guest acknowledged start. Check application readiness separately. A process exiting should cause the image to shut down.

## HTTP contract

Use HTTPS and send `X-Sandbox-Key` on every request. Generate a fresh random 32-character lowercase hex ID and save it **before** creating a sandbox. Never reuse a boot ID. All paths below are relative to `/v1/sandboxes/{id}`. Send JSON for control bodies, at most 256 KiB. Keys, environment and command data belong in headers or bodies, never in URLs. Disable automatic redirects. Validate that any caller-supplied path stays under the selected port prefix after URL normalization.

| Request | Input and result |
| --- | --- |
| POST /create | See below. Waits for agent readiness and start. Returns 200 with `{id,state:"running",expiresAt}`, in Unix milliseconds. |
| GET /inspect | Checks machine state. Same response as create. |
| POST /renew | `{"leaseSeconds":300}` sets expiry from now. Same response as create. |
| POST /exec | Forwards the guest exec request and streams its JSON result, including nonzero exit codes. |
| Any HTTP method or WebSocket upgrade on /ports/{port}/path?query | Forwards to a declared port, retaining the path, query and application headers. Treat application status and redirects as untrusted. |
| POST /migrate | Supply fresh `{env,maintenance}` for a cold boot. Returns the same handle and expiry after cutover. |
| POST /stop | Empty body. Returns 204 after cleanup or if already gone. |

Example create body

```json
{
  "image": "agent-v3",
  "vcpus": 2,
  "memoryMiB": 4096,
  "network": "none",
  "ports": [4747, 4748, 4749],
  "leaseSeconds": 300,
  "env": {},
  "maintenance": false
}
```

Aliases match `[a-z0-9][a-z0-9._-]{0,63}`. Choose 1–32 vCPUs, 256–65536 MiB, 120–3600 seconds, and at most 32 ports in 1–65535 excluding 80. Use `none` for no NIC or `public` for machined's globally routable wildcard policy. That policy excludes private, link-local and loopback destinations. Public endpoints remain reachable, including any reachable public addresses of your own services. Check the policy of the installed machined release before enabling public egress.

## CLI

Set `HOTBED_CONTROLLER` to the HTTPS origin and supply `HOTBED_SANDBOX_KEY` through the environment. The CLI reads the same JSON bodies from stdin. It never needs a project, checkout or Hotbed login.

```sh
id=$(openssl rand -hex 16)
printf '%s\n' "$id"
hotbed sandbox create "$id" < create.json
hotbed sandbox inspect "$id"
echo '{"leaseSeconds":300}' | hotbed sandbox renew "$id"
echo '{"args":["cat"],"stdin":"hello"}' | hotbed sandbox exec "$id"
socket_dir=$(mktemp -d)
hotbed sandbox proxy "$id" --port 4747 --socket "$socket_dir/http.sock" &
proxy_pid=$!
# Once the socket is listening
curl --unix-socket "$socket_dir/http.sock" http://localhost/health
kill "$proxy_pid"
hotbed sandbox migrate "$id" < fresh-boot.json
hotbed sandbox stop "$id"
```

The proxy accepts HTTP and WebSocket upgrades over a Unix socket in a private directory. Anyone with access to it can invoke that port. Exec writes the guest streams to their respective file descriptors and returns the process exit status. Use `--json` to receive the guest's result object instead.

## Failures, isolation and lifetime

* 400/405/413 indicate a malformed request, method or size. 403 indicates an unauthorized key or port. 422 indicates an invalid shape, image or unsupported move. 409 indicates a duplicate ID or transition. 503 indicates unavailable capacity, a disconnected worker or uncertain transport. 502 indicates a failed boot or handover. Only a control-plane 410 with `X-Sandbox-State: gone` is terminal. Guest responses cannot set this marker. Port and exec traffic can fail before the next inspect or renew observes a dead guest.
* The controller filters connected, healthy, non-draining, unreserved Linux VM workers by capabilities, admission, free disk and memory. The selected worker atomically charges sandbox vCPUs and memory and reserves disk against concurrent work. Only an explicit capacity refusal permits trying another node. An ambiguous create or move remains fenced. Stop the same ID or wait for expiry before starting a replacement. Treat an unacknowledged renewal as uncertain.
* Cold migration reserves the target first, stops the source, transfers the ephemeral root through CladeFS handover and boots the destination with fresh input. The caller must quiesce the application and fence external state. RAM, process state and connections end at cutover. No live restore, automatic restart after node loss or replay of boot secrets is attempted. Once cutover begins, failure can leave a stopped source or an uncertain destination. Stop the handle to clean both, or let their leases expire. Move or stop leases before draining or removing a worker.
* The worker denies new traffic at expiry and reaps independently of its tunnel every three seconds. It allows ten seconds for guest shutdown before forced deletion, retries failed cleanup and journals the disk identity for cleanup after worker restart. A disconnected or failed machine cannot confirm physical destruction until the worker recovers. Fence external writes independently. Do not assume expiry proves the old process has stopped.
* Trust the controller, organization operators, worker host, hypervisor, storage, approved image and service-key holder. The key permits arbitrary guest exec within its namespace. This is an alpha system for trusted services. Do not treat it as a hardened boundary against hostile tenants. There is no build workspace, repository sync, Git helper, host fallback, guest-to-host bridge or session API injected. Sandbox credentials do not grant workspace APIs. The controller stores only placement and lease metadata. Boot inputs, exec data and handover secrets are transient. Guests and downstream systems can persist what they receive, including data on the disk that migrates. Keep sensitive data out of guest logs, console output, files and proxy URLs. Use short-lived credentials and separate fencing for durable profiles.

## Disposable verification

`TestSandboxDisposableMachine` in `internal/worker/sandbox_test.go` accepts `HOTBED_TEST_SANDBOX_SOCKET` for an isolated machined daemon, `HOTBED_TEST_SANDBOX_IMAGE` for a maintenance-capable tar with sh and httpd, and a matching kernel named `kernel` in its images directory. For a two-peer test set `HOTBED_TEST_SANDBOX_DEST` to the second isolated socket and `HOTBED_TEST_SANDBOX_PEER` to the first daemon's peer address. Both daemons need separate disks, state and journals. Use disposable storage and run inside a Hotbed Linux workspace with nested KVM. Never point the test at a live fleet socket.
