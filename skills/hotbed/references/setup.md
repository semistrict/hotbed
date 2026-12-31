# Setting up a hotbed cluster

The controller is a Cloudflare Worker (`cf-controller/`, deployed via `./scripts/release-local.sh` or CI) at an HTTPS URL; it also
serves the cockpit. Workers listen on no network address: each connects out to the controller
over an authenticated WebSocket tunnel, so a machine needs only outbound HTTPS. Auth is Bouncer
sign-in for people and org-scoped tokens for machines (`hbj_` join, `hbw_` worker, `hbu_` personal
API); there is no tailnet and no controller to install on a machine.

```sh
# Sign in once per client machine (uses a one-time device code, so it works identically locally
# and over SSH without a localhost callback). Stores the controller URL for later commands:
hotbed login https://CONTROLLER

# A join token (hbj_...) comes from the cockpit's Organization page ("Mint join token").
# Fresh machine one-liner (downloads hotbed, verifies SHA-256, and runs `hotbed worker setup`):
# - Linux (run with sudo or directly as root; sets up /var/lib/hotbed, cladefsd user, KVM/userfaultfd,
#   machined, firecracker, guest kernel, hotbed-guestd, cladefs secrets, systemd units, and enables
#   automatic zero-intervention upgrades of hotbed, hotbed-guestd, machined, firecracker, kernel & units):
curl -fsSL https://CONTROLLER/worker-setup.sh | sudo bash -s -- --token hbj_...
#   Or omit --token to sign in interactively via one-time device code:
curl -fsSL https://CONTROLLER/worker-setup.sh | sudo bash
#   Or if `hotbed` is already installed:
sudo hotbed worker setup https://CONTROLLER --token hbj_...
# - macOS (Apple silicon; run without sudo):
curl -fsSL https://CONTROLLER/worker-setup.sh | bash -s -- --token hbj_...
#   or: hotbed worker setup https://CONTROLLER --token hbj_...
#   hotbed worker status | start | stop | destroy

# Existing lower-level init (joins into ~/.hotbed without provisioning host machined/firecracker/secrets):
sudo hotbed worker init https://CONTROLLER --token hbj_...
hotbed worker init https://CONTROLLER --token hbj_...

# Or manually on Linux (as root):
sudo hotbed join https://CONTROLLER /var/lib/hotbed --user you --token hbj_...
sudo hotbed serve /var/lib/hotbed       # runs the worker; it exchanges the join token for its own hbw_ token
#   --unit-property DeviceAllow=/dev/kvm  grant what builds need, repeatable

# Client commands call the controller you signed in to (or HOTBED_CONTROLLER=https://CONTROLLER;
# HOTBED_TOKEN=hbu_... for a machine with no browser login).
# For private GitHub repos and `gh` inside worker commands, log in ONCE on the controller
# (no per-node GitHub setup or SSH keys are needed on workers — git HTTPS, git SSH, and `gh`
# REST/GraphQL all delegate automatically to every worker, session, and command):
hotbed auth login
# Or headless/non-interactive via stdin:
# gh auth token | hotbed auth set github --token-file -
hotbed repo add ratel https://github.com/you/ratel     # makes project ratel holding it
hotbed repo add lnx https://github.com/you/lnx -p ratel  # a second repo of the same project
# Each repo's setup steps are committed in it, in .hotbed/steps (see the hotbed-setup-steps skill), e.g.
# ratel/.hotbed/steps/30-build.sh:  # hotbed: every-pull
#                                    (cd ../lnx && cargo build) && cargo build --all-targets
hotbed repo ls
hotbed nodes
```

A project's workspaces hold each of its repos at `/work/REPO`, side by side. Each repo's setup
steps, the scripts in its `.hotbed/steps` run in its checkout in file name order, are what
brings those checkouts up to date. They work like database migrations: a base runs a step once
and again only when its script changes. Steps with a `# hotbed: every-pull` line also run
whenever any repo moved; use that for builds and lockfile installs. Agents add their own steps
with `hotbed step add` when they find something missing, and commit them (see the
hotbed-setup-steps skill).

Nothing builds when a repo is added. A worker freshens a new base of a project when a workspace
is asked for and a repo's branch has moved or a step changed. The worker is one of those named
with `hotbed project hosts PROJECT HOST...`, or any. It forks its newest base, pulls each repo's
branch head with its submodules, runs the steps that need to run, and snapshots the result as
the next base. So a freshen is incremental. Only a project's first base builds from nothing,
and that can take a while. `hotbed project rebuild PROJECT` makes the next base build from
nothing again, for when incremental state has gone bad.

## Cloud nodes

A cloud node is a worker on a rented server with `/dev/kvm` for Firecracker: Vultr bare metal, or on
AWS an Intel metal server or a VM with nested virtualization (below). The cockpit's Nodes page adds one
("Add cloud node") and destroys it; `hotbed cloud` does the same from the CLI. The controller orders
the server with a first-boot script that installs machined, Firecracker and hotbed, guards the
public interface (nothing listens) and the metadata service (root only), takes the cladefs secrets
from the controller with a join token of its own (never in the server's user data), joins and
reports each step (`hotbed cloud ls`, its log `/var/log/hotbed-bootstrap.log` on the server). Its
server is deleted once the node has had no work (commands, workspaces in use, bases building) while
online for its idle time, 30 minutes by default; a node that never came up is deleted after the
same time (30 minutes when it is 0), kept for a look. Every server carries the tag
`hotbed-CLUSTER_ID`: one no cloud node owns is deleted, and a provider's key cannot change while its
cloud nodes are up.

First boot builds the CladeFS-pinned e2fsprogs formatter for machined under `/opt/hotbed/ext4/bin`.
It verifies a streamed tar import and reads the file back before joining.
The system formatter stays in place.
For existing workers, check `hotbed daemon-logs --source NODE --query "sandbox ext4 image import failed"` and see `docs/sandboxes.md` in the Hotbed checkout.

Once per organization (an admin):

```sh
hotbed cloud set-secret vultr --file -              # my.vultr.com → Account → API; allow any IP
ssh HOST sudo cat /etc/cladefs/cladefsd.env | hotbed cloud set-secret cladefsd-env --file -
ssh HOST sudo cat /etc/cladefs/master-key   | hotbed cloud set-secret cladefs-master-key --file -
hotbed config show                                  # system.cladefsd and system.firecracker name amd64 builds
hotbed cloud offers --region ewr                    # what is in stock, and its price
hotbed cloud create                                 # the default plan in New Jersey
```

An organization admin can add one OpenSSH Ed25519 public key to the write-only provisioning list.
The first key enables key-only root SSH on port 22 for **future** cloud nodes.
Use the second command separately for each existing ready cloud node that already has Hotbed SSH enabled.

```sh
hotbed cloud ensure-ssh-key --file ~/.ssh/id_ed25519.pub
hotbed cloud authorize-ssh HOST --file ~/.ssh/id_ed25519.pub
```

Both commands preserve existing keys and ignore changes to the key comment.
The live command checks the provisioning list, appends only to that host's existing root authorized_keys and returns its public Ed25519 host key over the worker tunnel.
Verify the server against that key when connecting as `root` to the IP in `hotbed cloud ls`.
Replacing or deleting the provisioning list does not revoke keys already on servers.

The cladefs secrets are every node's, not only cloud nodes': each node's cladefs daemon must run
with them, so all cells are in one bucket. `hotbed node show NAME` prints the bucket a node's
daemon keeps its cells in (`cladefs bucket ...`), and `hotbed nodes` flags a node that is "not on
the cluster's cladefs bucket"; the controller places no work on it until it is. A Linux host's
worker (root) moves its `machined.service` (or legacy `cladefsd.service`) onto the cluster's secrets itself: it writes them over
`/etc/cladefs/cladefsd.env` (keeping the host's own variables, those other than `CLADEFSD_BUCKET`,
`CLADEFSD_TOKEN` and `AWS_*`) and `master-key`, waits up to 10 minutes for its commands to end, and
restarts the service. On macOS, the worker shares `CladeFS.app`'s single `cladefsd` service and cache
under `~/.cladefs/` (`~/.cladefs/cladefsd.sock`): stopping `CladeFS.app` cleanly stops the Mac
worker until `CladeFS.app` runs again, and saving a new config in `CladeFS.app` (which drains and
relaunches its daemon) brings the Mac worker back up on the new config; `hotbed node show NAME`
reports any bucket or secrets mismatch against the cluster. Changing a secret moves every Linux
node; the cells a node recorded in the bucket it left are forgotten, none deleted.

Vultr refuses every request from Cloudflare Workers (an nginx 403 at its edge, whatever the key),
so the controller makes its Vultr calls through an online worker that is no cloud node
(`RelayCloudRequest` over the worker's tunnel; the worker sees the API key in each call). With no
such worker online, nothing can be created or deleted until one is. The key's access control on
Vultr must allow any IP.

### AWS

AWS nodes are for work that needs cladefs's production CPU, Intel Granite Rapids: `r8id.2xlarge` (the
default, a VM with nested virtualization) up to `r8id.metal-48xl`, production's own type.
`hotbed cloud offers --provider aws` lists them with AWS's prices, and why the account can't have one
(its vCPU limit in the region, or no default network there).

```sh
scripts/setup-aws-cloud.sh --profile PROFILE         # once: a narrow access key, given to the controller
hotbed cloud create --provider aws                   # in us-east-2 unless --region says otherwise
hotbed cloud ls                                      # its HOST, once ready
hotbed run --node HOST --kvm -- cargo test           # a run on it
hotbed cloud destroy HOST                            # when done; it is billed by the second
```

Workspaces there have `/dev/kvm`. On the VM types a guest in a workspace is the third level of
virtualization, and slow at whatever leaves it: 130 µs an exit, and 6.6s to boot a small Linux,
against 11 µs and 1.1s on bare metal (Vultr's EPYC 7443P; measured 2026-12-26). Use a metal type for
timings.

They differ from Vultr's in what keeps them from costing money unseen:

- An AWS node is **reserved**: it takes only the runs that name it with `--node`, and no workspace
  that is moved off another node, so ordinary work never keeps it up. Each run must name it: a
  session's next run without `--node` goes elsewhere.
- Its server is deleted `--max-lifetime` after its order (4h by default, at most 24h), **whatever
  runs on it**, besides being deleted once idle. That can't be moved later: 10 minutes after it, the
  server shuts itself down, which deletes it, even if the controller can't.
- The access key can order only those types, only in the regions `offers` lists, only tagged as this
  cluster's, and can end only servers so tagged.

The controller calls AWS itself, through no worker. AWS nodes join no cladefs peer mesh: they read
bases from the bucket.

## Measurements

A worker takes measurements (`hotbed run --bench`) once its config, `hotbed.json` in its state
directory, names its measurement CPUs under `worker.bench`; it reads it when it starts:

```json
"bench": {"cpus": "4-7,12-15", "l3": "fff0", "workL3": "000f", "workMB": 40, "capClocks": true, "disk": "/mnt/scratch"}
```

- `cpus`: a cpulist the measurement has to itself, a cpuset partition; at least one CPU must be
  left for everything else.
- `l3` and `workL3` (both or neither): the measurement's and everyone else's L3 ways, capacity
  bitmasks for resctrl (Intel CAT, AMD L3 CAT). `workMB`: everyone else's memory bandwidth, in
  resctrl MBA's units. Leave them out where there is no resctrl (Apple Silicon).
- `capClocks`: cap the other CPUs at their nominal clock (ACPI CPPC). Refused where a CPU shares
  its clock with a measurement CPU (a cluster, on Apple Silicon).
- `disk`: a path on the disk measurements keep their stores on; other commands' IO on it is
  capped while one runs.

The cockpit is at the controller's HTTPS URL (sign in with Bouncer).
