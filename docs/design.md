# hotbed design

hotbed runs agents' builds, tests and dev servers on a fleet of machines (old PCs and Apple
Silicon laptops on Linux, Apple Silicon Macs running macOS natively) that dial out to one
controller. Its one trick: every workspace is a copy-on-write fork of
a **warm base**, a checkout of main that is already built, so a branch compiles only what it changed.

Scope comes from two ends: the agent experience (the CLI, `hotbed skills get hotbed`, and MCP) and
the human experience (the web cockpit in `ui/` and mobile app in `mobile/`, sharing protobuf types,
Connect-RPC clients, and view models through `@hotbed/core` in `packages/core/`). Whatever the
cockpit does, the CLI does too, generated directly from `proto/hotbed/v1/hotbed.proto`.

## Pieces

Three binaries plus the controller and frontends:

- **Controller** (`cf-controller/`, deployed to Cloudflare Workers via `./scripts/release-local.sh`
  or CI): the truth about what spans nodes — repos, projects and their steps, sessions, placement,
  CI workflows, board & tasks, questions, reviews, memories, skills, persistent agents, schedules,
  cloud nodes, and history. One SQLite Durable Object per organization (`ControllerDO`, schema in
  `cf-controller/src/db/schema.ts`, Drizzle migrations that run at startup) holds control-plane
  state; heavy per-command data (profiles, diagnostics, samples, cached output) lives in a
  `CommandDO` per command; per-worker telemetry (slog logs, 5 s samples, feed events) lives in a
  `WorkerDO` per worker; each worker's persistent `/ws/worker` tunnel, `/proxy/*` HTTP/WS proxy,
  and `/ws/pipe` byte pipes terminate in a dedicated zero-SQLite `WorkerTunnelDO`; and a global
  `TenantRegistryDO` gives each organization its CladeFS tenant ID. The controller serves the
  ConnectRPC API, hosted HTTP MCP (`/mcp`), and the cockpit (`ui/`, served by Workers Static
  Assets), and keeps a view of each worker folded from its events (below). It is not the truth
  about any worker's own state.
- **Worker** (the `hotbed` Go binary: `hotbed serve` as root on Linux, `macworker` under `hotbed
  daemon` on macOS): the truth about its own bases, workspaces and commands, in its SQLite
  (`worker.db`), so it picks everything up again after a restart. Admits commands, manages
  Firecracker / `machined` VMs (and native `host` workspaces on macOS), captures/freshens bases,
  and streams telemetry. It listens on no network address: it connects out to the controller,
  which relays clients' calls about its workspaces (below).
- **Guest agent** (`cmd/hotbed-guestd/`): the init and vsock agent baked into Linux VM images. It
  executes commands and setup steps inside `/sys/fs/cgroup/hotbed/<id>`, applies synced git
  bundles, serves interactive SSH shells, runs `internal/inspect` diagnostics, and runs the
  always-on OpenTelemetry eBPF profiler inside the guest.
- **Client** (`hotbed` CLI, `hotbed mcp`, `ui/`, and `mobile/`): agents and people. Every CLI
  command prints concise plain text by default, or one JSON envelope with `--json` (`--jq` to
  filter).

Auth is Bouncer (bouncer.semistrict.com). People sign in to the cockpit and `hotbed login` (device
login) with Bouncer, which keeps new users on a waitlist until an admin approves them and gives
the controller no email addresses (a user is their Hotbed username). Each Bouncer organization
gets its own `ControllerDO`. Machines use organization-scoped tokens:
join tokens (`hbj_`) that a worker exchanges at join for its own node-bound worker token
(`hbw_`), and personal API tokens (`hbu_`) for clients with no browser. Every request is
checked by the controller; workers admit only the controller's tunnel (on a Mac, also its local
Unix socket, whose file mode says who may connect).

The controller may be far from its workers (they go where hardware is cheapest), so nothing
between them assumes it is near or always there.

## Workers' state: an event stream

Every change to a worker's bases, workspaces and commands is written to `worker.db` together with
an **event** saying what changed, in one transaction, numbered by a sequence that only grows. An
event carries the whole entity as it now is (`Event` in `hotbed.proto`: `BaseChange` building, warm,
stale, failed, dropped, collected; `WorkspaceChange` created, ready, rebased, failed, synced,
active, idle, released, forgotten; `CommandChange` queued, waiting, admitted, parked, thawed,
exited, cancelled, forgotten, with the history entry when a command ends), plus a line for the
cockpit's feed when it is worth one. The records are the events folded.

- **Push.** The worker pushes its events in order (`PushEvents`), as soon as they are written,
  from after the controller's **applied** offset for it. The controller folds each into its view of
  the node (`node_state`), the session's timeline, history and the feed, in one transaction with the
  offset, so an event applies once however often it is sent.
- **Epochs and checkpoints.** A worker's database has an **epoch**, a random name. A controller
  that does not know the epoch (it is new, or the worker's database is), or whose next event is not
  the one after its applied (a gap, or a different event at the applied one: the push names its
  time), asks for a **checkpoint**: the worker's records and the last event they include, with the
  newest events the worker kept up to it. The controller applies those events first, for history
  and sessions' timelines, then makes the checkpoint its view. What the view still had and the
  checkpoint lacks is reported to its sessions as lost (commands cancelled, workspaces failed and
  released, scheduled runs cancelled). A worker whose database is an older copy (the controller
  has applied events it never wrote) starts a new epoch, and one that could not save a change (a
  full disk) sends its state as it holds it.
- **Retention.** A worker keeps events the controller applied for a day, for a controller restored
  from an older copy to catch up from, and never more than 50,000, whether or not the controller is
  in reach: a controller further behind gets a checkpoint. A queued command's wait is an event when
  its kind changes (memory, pressure, disk, its workspace preparing); its numbers go in heartbeats.
- **Heartbeat.** Live usage (CPU, memory, pressure, disk, each command's CPU and memory, a building
  base's progress) is lossy: a heartbeat every 5 s, the latest wins. It keeps the node online and
  names the sessions clients used on the worker since the last one delivered. Its reply is what the
  worker should host: the projects whose bases it keeps (with their repos, steps and scratch epoch,
  so a step change or a rebuild needs no call of its own), the workspaces of ended sessions to
  release, and the build it should run. It is desired state,
  not a stream of orders: idempotent, and complete in each reply. A workspace request carries its
  project too, which counts over the reply to any heartbeat sent before it.
- **No legacy reporting.** The pre-event-stream `Report` RPC and worker outbox are retired: every
  worker syncs state exclusively through `PushEvents` and `Heartbeat`, and serves clients only
  through the controller's relay.

## Talking to workers through the controller

Clients reach workers only through the controller (or, for a Mac's own worker, its Unix socket,
whose file mode says who may connect): every WorkspaceService call goes to the controller, which
relays it to the workspace's worker over the worker's own outbound tunnel (`/ws/worker`), unary,
server-streaming (`FollowLog`, `WatchWorkspace`) and client-streaming (`Sync`, in `rpc_send`
frames) alike. Byte streams (`hotbed shell`'s ssh, a dev server's port) go through
`/ws/pipe`, relayed in `pipe_*` frames to the worker's shell server or the port. Workers listen
on no network address and need no tailnet: a worker's node ID is made at join and bound to its
worker token.

- **Sessions.** A worker counts every call about a session's workspace or command as using the
  session and says so in its next heartbeat, so a session worked on only through its worker stays
  alive.
- **Without the controller.** Workers keep running, admitting, parking and building; their events
  wait. Clients wait for the controller (they ride out its restarts): nothing reaches a worker
  but through it.

## Projects

A **project** is what sessions work on and questions are about, as in T3 Code: one or more repos,
each named by its canonical git remote (`github.com/semistrict/hotbed`, whatever form the remote
was written in). Projects are their own table (`projects`, with `project_repos` naming the repos
each holds), and a repo may be in several. A project is also what a workspace is of: its repos
checked out side by side, built by its setup steps (below), so a session works on all of them at
once.

- **Every session belongs to one.** `session start -p NAME` names it. Otherwise the CLI sends its
  checkout's remote and the session joins the one project that holds it; a repo no project holds
  becomes a project of its own name, made then; a repo several projects hold, or no checkout at
  all, needs `-p`. A scheduled run joins its repo's project the same way.
- **One project per repo unless shared.** `project add` refuses a repo another project holds
  unless given `--shared`, because a repo in two projects makes every session starting in its
  checkouts name its project. `project rm-repo` takes a repo out. Every change (created, repo
  added, repo removed) is kept in `project_changes` with who made it: a session, a person, or
  the controller, which says why it made a project by itself.
- **The cockpit is organized around them.** Its home lists projects with their sessions, running
  commands and questions; choosing one scopes every page (sessions, questions, commands,
  history, workspaces, schedules) to it. The machines (Cluster, Nodes) are every project's.

## Session events: poll

Whatever happens later to what a session started reaches its agent the same way: as an event of
the session, which `Poll` returns. An event is one of a command's (admitted, parked, thawed,
paused, resumed, isolation lost, exited, cancelled), a workspace's (ready, failed), a question's
(answered or dismissed, with the question), or a review's (finished, failed, responded): a
`oneof` of messages, each with its own `What` enum, never a word to parse. Events are rows of
`session_events`, numbered by the controller; workers report command and workspace changes in
their event stream, and the question and review stores add theirs in the same transaction as the
change.

- **Long-poll.** `Poll` returns at once with the events after a cursor, or waits up to two minutes
  for some. It changes nothing, so a client makes it again when a restart cuts it off. The client
  keeps the cursor, a file per session on its machine that the CLI and its MCP server share,
  saved once a reply is in hand: a lost reply loses no events. `WatchSession` streams the same
  events, for clients that hold a connection (the MCP server's keep-alive).
- **One way to wait.** There is no per-kind wait (no `question wait`, `review wait`): an agent
  detaches long work and polls. Attached `run` is for short work.

## Questions

Agents ask the user questions the way AskUserQuestion asks them (the same JSON: a question, a
header, two to four options with descriptions and previews, multiSelect), without stopping for
the answer. Each is an entry on its project's list, which every session of the project shares
and may edit or delete.

- **Lifecycle.** *open* (the user's inbox, in an order the user sets) → *answered* (picks, words
  of the user's own, a note) or *dismissed* (no answer will come), which wait in the **outbox**
  until an agent acknowledges them → *handled*. Any session may delete a question (*deleted*).
- **Nothing is removed.** `questions` holds each question as it is; `question_changes` holds every
  change (asked, edited, moved, answered, dismissed, handled, deleted) with when, which session
  (empty for the user) on which machine, why, and the question as the change left it.
- **Where it was asked.** A question keeps its asker's directory, origin, branch, commit and
  changed files, and the project's repo it is about (the asker's checkout, when the project
  holds it).
- **Hearing back.** An answer or dismissal is an event of the asking session, carrying the
  question as answered: its agent's `hotbed poll` returns it.

## Reviews

A review is of an exact version: a repo's base and head commits (no base: the whole tree), in the
requesting session's project. A dirty worktree is reviewed as a snapshot commit on HEAD (the one
`sync` makes), and every head is pinned under `refs/hotbed/reviews/` in the requester's checkout,
so the reviewer can read it and git keeps it.

- **Lifecycle.** *requested* → *in progress* (a reviewer session claims it; only it reports
  findings and ends it) → *done*, with a summary, or *failed*, with why; *cancelled* by its
  project's sessions before it ends.
- **Findings** take ReportFindings' JSON (summary, failure scenario, category, severity, short
  summary, verdict, file and line) and any number of locations besides: path, lines and the
  excerpt the reviewer saw, so the cockpit shows them without the code. The requester decides each:
  accepted, dismissed, or open again.
- **Responses.** The user responds in the cockpit, per finding or to the review: a quick response
  (verify, fix if verified, won't fix), a comment, or both. Agents reply the same way. The
  requester reads them after a cursor; a response, and the review's end, are also events of its
  session, which its `poll` returns.
- **Nothing is removed.** `reviews` and `review_findings` hold each as it is; `review_events`
  holds every change (with the review or finding as it left it) and every response, with when,
  which session (empty for the user) and which machine.

## Storage

Every VM workspace and project base is a **CladeFS** Fxfs cell run inside a VM (Firecracker
microVMs managed by `machined.service` on Linux, or Hypervisor.framework VMs managed by `machined`
against `CladeFS.app`'s shared `cladefsd` on macOS). macOS workers also support a native `host`
runtime whose workspaces live directly on the host filesystem. Workers keep no local ZFS or btrfs
volumes: their state directory works on any host filesystem (`internal/storage.NewDir`).

## Bases and workspaces

A repo (`hotbed repo add NAME URL`) is where code comes from: a URL and the branch bases follow.
Each project's bases and workspaces check out every repo it holds at `/work/<repo>`, side by
side. **Setup steps** bring the checkouts up to date the way a person would after pulling:
install a toolchain, `pnpm install`, `cargo build --all-targets`. They are idempotent bash
scripts, committed in each repo's `.hotbed/steps` (one `<name>.sh` each, run in its checkout in
file name order, named `<repo>/<name>` in the project; `internal/reposteps`), so they follow the
code they set up: reviewed, branched and merged with it. Agents add them whenever they find
something missing (`hotbed step add`, which tries the script twice in the agent's own workspace
before writing it into the checkout, to commit). A project may also have steps of its own, from
before steps lived in repos, kept on the controller (the project's `setup`, with the hosts that
keep its bases and its scratch epoch); a base runs those first, in `/work`. Steps work like
database migrations. Each base records the hash of every step it ran or inherited. A generation
runs a step only when its script changed since the base it forks (or it is new), and every-pull
steps (`# hotbed: every-pull` in the file) also run whenever any repo moved.

A base reads its repos' steps at the commits it checks out, before it is planned: the node keeps
a bare cache repo per repo under its state directory, fetches just the head commit into it
(depth 1, no blobs but the step files'), and adds the steps it finds to the project's own, so
everything after (which steps to run, the recipe, whether a change needs a new base before
workspaces get one) treats them alike. A session's workspace follows its checkout instead: each
sync carries the steps of the tree it syncs, and once synced the workspace runs those it lacks,
preparing, before its next command (a script that failed in it is not run there again until it
changes). So a branch that adds or changes a step has it run in its own workspace.

The cluster's config repo (the organization's `controller.config_repo`, which the controller hands
workers in every `HostedProject` as repo `.hotbed`) holds what belongs to no project's repos: a
project's steps kept centrally (`projects/<project>/steps`, run in `/work` after the project's
own and before its repos'), and the base image every project's bases build from (`base/image`,
an OCI reference replacing hotbed's default, and `base/provision.sh`, root provisioning run after
hotbed's own: `baseimage.Spec.Extra`). A base build reads them at the config repo's head, as it
reads its repos' steps; a changed base image is a new base image key, so every project's next
base builds from nothing on it. A workspace's fast path, which reads no remote, goes by what its
node last read of the project (its config repo's and repos' steps, its base image; kept in the
state directory across restarts): it forks no base lacking a step it knows of or built from
another base image, and reads the project again in the background once what it knows is ten
minutes old, so what was pushed reaches the workspaces after.

A project's bases are kept only by its hosts (`hotbed project hosts`; none means every worker),
and only while every remote it holds is a repo of the cluster: a workspace of it could not be
made otherwise, so its bases go once unused.

Bases are shared and workspaces are not. A base is a version of a CladeFS cell in the shared
bucket, which any node of its arch and runtime can fork; a workspace is an ephemeral fork of one,
on its node's disk alone. So a project has one chain of bases per arch and runtime, not one per
node: the controller sends each new workspace's node the newest base of its project for the node's
arch and runtime (`CreateWorkspaceRequest.shared_base`), whichever node built it, newest being the
one the controller heard of last, by its own clock. The node takes that one as its newest warm base,
unless the base it holds is up to date with every repo's head, or is one it built since it last told
the controller what it holds. A node holds the base it last handed out, a project each, and says so
in every heartbeat (`held_bases`). The controller deletes no base while a worker holds it: a base
that a newer one of its chain replaced at least 15 minutes ago, and that no worker has held for 15
minutes, is retired by the node that first held it (`HeartbeatResponse.retire_bases`), or by any
node once that one is retired. A heartbeat that cannot say what its worker holds (its cladefs
runtime down, or an older build) leaves the holds it last reported. A base to build on that cannot
be forked any more is forgotten, and the node builds on the base it holds instead, or from the base
image.

Bases are brought up to date only when a workspace asks for one; nothing builds in the background.
When a workspace is created, its node compares each repo's branch head and the project's steps
with its newest warm base:

- If that base has every repo at its head and has run every step as it is now, the workspace is
  a clone of it, at once.
- If a base for the same commits and steps (the same *recipe*) is already freshening (another
  workspace asked first), the workspace waits for it.
- Otherwise the node makes the next generation. It clones the newest warm base (or clones the
  worker's shared base rootfs snapshot when there is none, and clones each repo blobless: the files
  of the commits it checks out, not every version of every file), fetches each repo, checks out its
  branch's head and updates submodules recursively, and removes the checkouts of repos the project
  no longer holds. It runs the steps that need to run, in one command like any other (so it gets
  limits, logs, history), and snapshots the result read-only. That snapshot is generation N, warm,
  and the waiting workspaces fork it.

A workspace is *preparing* while its base freshens; commands run in it wait for it, and so does
`hotbed run` (a detached run that syncs nothing is queued in it instead). A freshen that fails does not stop work. The
waiting workspaces fork the newest warm base instead, with a reason naming the step that failed.
The same recipe is not tried again until a commit or a step changes. A workspace *fails* only
when there is no warm base to fall back to. A freshen stopped part way through no fault of its
own (by hand, by the node, its caller gone, the worker restarting) has not failed: its base is
left stale and unbuilt, nothing is held against its steps, and the next run freshens again. One
stopped by its hard time limit has failed. Because each generation
starts from the previous one, a freshen is a pull and an incremental build. Only
`hotbed project rebuild NAME` makes the next generation start empty, for when incremental state has
gone bad. An older base is deleted once no workspace uses it.

Bases and workspaces were once of one repo each, with steps on the repo. Every project then held
one repo, named after it, and a base of one repo was laid out as its project's would be, so the
databases converted in place (worker migration 2, controller migrations 10 and 11): each repo's
steps moved to its project with `cd <repo>` in front, and nothing was rebuilt.

## Placement

The controller places every run, not every session: `hotbed run` asks it (`CreateWorkspace` with a
`Placement`) where to go, and gets the session's workspace on that node, or a new one there. A
session has at most one workspace per node, of its project, made the first time it runs there,
all released when it ends. `hotbed run --fork` is the exception: it gets a throwaway workspace
(`CreateWorkspaceRequest.throwaway`), always a new one, forked from the base and placed as any
new workspace is, which is never the session's workspace on its node; its worker releases it,
with whatever the command left in it, as that one command ends, or once it has sat ready 10
minutes with no command (its client gave up on it). A run names the project's repo it syncs and starts in; one of a repo
the project does not hold is refused. The agent's checkout is the truth: each run sends it to the workspace
it runs in, and whatever earlier commands wrote stays on their node.

`cf-controller/src/placement.ts` decides. It leaves out nodes the run cannot use: offline, on another build than
the controller's (it follows within minutes; until then a run waits for it, retryably), not
keeping the project's bases, not `--arch`, without measurement CPUs for `--bench`, without the
`--runtime` asked, or with fewer CPUs/RAM than `--vm-cpus`/`--vm-mem` ask (a
measurement's VM, no more vCPUs than measurement CPUs). A refusal names, for each node, the
requirement that excluded it (`ubu1 has no measurement CPUs (--bench)`). Each node left weighs its load (CPU busy, plus queued commands
per CPU, plus 1 when `--mem` does not fit now), plus 0.3 when the session has no workspace
there (a fresh fork rebuilds what the session had compiled), plus 0.5 more when neither the
node nor the cluster has a warm base of the project for its arch and runtime (its first build is from nothing), plus 10 when its newest base failed with none
warm; the least wins. So a session stays put until its node is clearly busier, and a saturated
warm node loses to an idle cold one, which then gets a base of its own: no node starves for want
of a first build.

A run that syncs no checkout changes only what its workspace holds, so it stays in the session's
workspace while one fits its restrictions, and fails retryably (`WORKER_UNREACHABLE`) when that
node is offline rather than start over; restrictions that rule out every node with one start it
afresh where they allow. Placements are serialized, so two runs at once never both make a session
a workspace on one node. A failed workspace is released when the next run is placed. A node that
cannot make a workspace when asked (out of the controller's reach, or unable to read the repo's
remote: a machine without a repo's credentials) is passed over for the next node placement picks;
with none left, the run fails as the last one did.

A Mac is a worker natively (`internal/macworker`): `hotbed daemon` runs the worker as the Mac's
user and `machined` beside it, sharing `CladeFS.app`'s single `cladefsd` service and cache under
`~/.cladefs/` (`~/.cladefs/cladefsd.sock`). VM workspaces boot under `machined` (Hypervisor.framework),
while `host`-runtime workspaces run directly on macOS (e.g. macOS CI jobs). An idle VM gives its
memory back through free page reporting, which `machined` frees on Hypervisor.framework, so nothing
powers a Mac's worker off when idle.

## What a command sees

On Linux, every workspace runs inside a **Firecracker microVM** on its CladeFS disk cell, managed
by `machined` and driven over vsock by `hotbed-guestd` — with no dependence on host-installed
toolchains or tracing packages. On macOS, `vm`-runtime workspaces run inside `machined` Linux VMs
while `host`-runtime workspaces run directly on macOS.

- **Firecracker microVMs with `hotbed-guestd` (Linux `vm` runtime).** Every command, setup step,
  sync apply, and interactive SSH shell runs inside the workspace's VM under `hotbed-guestd` (with
  each command isolated in `/sys/fs/cgroup/hotbed/<id>` inside the guest and backed by host
  systemd cgroups for the VMM). The base image configures passwordless `sudo`
  (`/etc/sudoers.d/hotbed-user`) for the build user so setup steps, commands, and interactive shells
  can run `sudo` inside the guest (e.g. `sudo apt-get install -y PKG`), and supports on-demand
  Docker / BuildKit daemons inside the VM. Treat workspaces as a build-environment isolation
  boundary for trusted code on machines one owner controls, not an adversarial sandbox against
  hostile code.
- **Warm VM reuse and boot/sync overlap.** A workspace's disk is an ephemeral CladeFS cell (local
  SSD only unless capturing or snapshotting). While host RAM headroom is plentiful, a workspace VM
  stays warm between consecutive commands (`warmVMIdleTTL = 10m`) so edit/compile/test loops avoid
  multi-second reboots; it retires immediately when host memory tightens, memory pressure rises,
  another command waits for RAM, or a different VM size, measurement (`--bench`), throwaway fork, or
  explicit `--capture-base` is needed. When a synced run targets a stopped VM, `Engine.Sync`
  overlaps Firecracker VM boot (`PrewarmVM`) with bundle streaming so the VM is ready as the bundle
  lands. A VM booted ahead of a command (to prepare, sync, or list files) waits `freshVMGrace`
  (30 s) before retiring if no command follows. Two commands still do not share a workspace VM
  concurrently: a second command waits until the first ends, or uses `--fork` for a throwaway
  workspace of its own forked from the base (see Placement). By default each VM gets all usable host
  CPUs (up to 64 on Firecracker, all CPUs on macOS) and usable host RAM; `--vm-cpus` and `--vm-mem`
  override a command's VM size, and admission goes by measured use.
- **Auto-capture, snapshots, and live migration.** Routine workspaces run on ephemeral local cells
  with zero R2 uploads. When a project's shared R2 base is missing or stale (or a workspace writes
  >= 64 MiB of build/cache output and passes its build), the worker copies what the disk
  changed onto a fork of the base it came from (in a short-lived VM, `internal/disksync`), so only
  that is uploaded, and publishes the copy as the project's new shared base in the background (or on demand via `hotbed workspace capture` /
  `--capture-base`). Workspaces also support durable CladeFS snapshots (`hotbed workspace snapshot`)
  and live VM migration across compatible nodes (`hotbed workspace migrate`, `hotbed node drain`).
- **Moving a workspace.** A workspace moves by cladefs's hand-over (`internal/cladefs/handover.go`):
  the target's `cladefsd` copies the disk's cell, and a running VM's memory cell, straight from the
  source's, at the peer address the source has (`cladefs_peer_addr`); without one its workspaces
  stay, as none goes through the bucket instead. cladefs hands cells over only within one
  `[peers].site`, which is therefore the same on every node (`hostunit.CladefsSite`); hotbed's own
  `cladefs_peer_site` only makes moves between nodes far apart cost more. The source worker makes
  the plans, whose secrets are never logged, and keeps them with the workspace until the move is
  settled. The controller leads (`cf-controller/src/services/workspace-move.ts`): prepare on the
  source; copy ahead while the VM runs on; freeze, which suspends the VM and offers the cells;
  import on the target; commit; finalize, which removes the source's old copies. When a step fails,
  the source is asked to abort, and its answer alone decides: either the workspace is the source's
  again, or a cell has already moved and the move only goes forward. While no answer comes, the move
  stays pending and the workspace takes no new work, so that it never runs on two nodes. A VM that
  cannot resume on the target is moved back.
- **Shared base rootfs image (`internal/baseimage`).** Each worker pulls a minimal Debian OCI
  rootfs (`public.ecr.aws/debian/debian:trixie-slim`) for its architecture, provisions it once with
  core build utilities (`git`, `gh`, `curl`, `build-essential`, `pkg-config`, `python3`), compiler
  caches (`ccache` in `/work/.hotbed/ccache`, `sccache` in `/work/.hotbed/sccache`), latest stable
  Rust (`rustup`/`cargo` in `/work/.hotbed`), and Linux tracing tools (`strace`, wrapper-free
  `linux-perf`, `bpftrace`, `elfutils`/`eu-stack`, `gdb`), and caches it as a read-only CladeFS
  base image cell. Cold project bases and `hotbed project rebuild` fork from this image;
  project-specific toolchains belong to each project's `.hotbed/steps`.
- **A fixed path.** Inside its root, every project's repos sit at `/work/<repo>` and commands start
  in their repo's checkout (or `/work`). Each command gets a private `/tmp`, `/var/tmp`, and `0700`
  `XDG_RUNTIME_DIR` at `/run/user/<uid>`, removed when it ends and before a base is captured, with
  `TMPDIR=/tmp`.
- **Its tools and caches inside the workspace.** Everything a build would put in the home directory
  goes under `/work/.hotbed` instead, so captured bases carry it and every fork starts with it:
  `RUSTUP_HOME` and `CARGO_HOME` (toolchains from `rust-toolchain.toml`, the registry), `CCACHE_DIR`
  and `SCCACHE_DIR`, `GOMODCACHE`, `GOCACHE` and Go toolchains (`GOTOOLCHAIN`), `XDG_CACHE_HOME`,
  `XDG_DATA_HOME` (pnpm's store), `COREPACK_HOME`, `npm_config_cache`, and `HOTBED_BIN`
  (`/work/.hotbed/bin`).
- **Deterministic environment and controller-delegated auth.** Commands run with a fixed `PATH` (no
  host login shell). GitHub (`hotbed auth login`) and Cloudflare (`hotbed auth cf login`) credentials
  live centrally on the controller: workers inject short-lived git/gh credential helpers and a local
  proxying Cloudflare API endpoint into commands so private repos, `gh`, and `cf`/`wrangler`
  deploys work across all nodes without baking long-lived secrets into base disks or VMs.
- **In-VM active tracing (`internal/inspect`) and always-on profiling (`internal/profiler`).**
  Inside Firecracker VM workspaces, `hotbed-guestd` runs `internal/inspect` (`strace`, `perf`,
  `bpftrace`, `eu-stack`, `gdb`) and the always-on OpenTelemetry eBPF profiler directly against
  `/sys/fs/cgroup/hotbed/<id>` (with `kernel.perf_event_paranoid=-1` and `kptr_restrict=0`),
  streams live diagnostics and profile queries back over vsock, and persists a snapshot to worker
  disk and `CommandDO` when each command exits.
- **A node's profile shows what its VMs run.** To its node, a VM is a vCPU thread in an `ioctl`.
  The worker's own samples say how much CPU each VM used, and the profiler inside each says on what;
  `profiler.MergeNode` scales the second to the first and adds up by program across all VMs, so
  every sample counts once. A guest's own counts can't be added as they are: its clock runs on
  while its vCPUs wait for a CPU. A VM stops as its command ends, or is killed, and one whose
  command takes all its CPU answers late, so the worker reads each VM's profile every two minutes
  and just before it stops (`vm.Manager.SetBeforeStop`), and keeps the last one as long as the
  node's 30-minute ring has its time.
- **Waits are sampled in guests, by time and not by count.** `profile --kind wait` says what threads
  waited in. A thread's wait is sampled as it ends, with a chance of its share of 0.1 s, and always
  when longer: long waits are exact, and a million short ones cost a few stacks. One sample is a
  millisecond, and a wait counts in each bucket it lasted through. The probe costs every switch of
  threads a little, so hosts, on which all VMs' vCPUs switch, and VMs booted for a measurement
  (`HOTBED_MEASURED`) go without. A finished command's waits are stored inside its CPU profile
  (`CommandProfile.waits`).
- **A command's waits are noted by the probe itself too.** ebpf-profiler drops the stacks of a process
  until it has looked it up, which the first one makes it do, and hands over the others four times a
  second: the only wait of a short process never came, nor did the last one before a command ends,
  whose profile is read right then. So the probe writes its own note of each sampled wait in a
  command's cgroup, with the kernel's part of the stack, and the note counts when ebpf-profiler's
  sample of the same wait does not come in time (`waitNotes`). Holding up the end of every command for
  that sample would cost more than the user's part of the last stack is worth.

## Getting code in

`hotbed run` from inside a checkout (and `hotbed sync`) snapshots the agent's worktree, dirty
and untracked files included, into the workspace's checkout of that repo, as a commit (`git commit-tree` on a temporary index, so nothing in
the agent's repo changes), bundles it against the workspace's base commit, and the worker checks
it out. Only files that differ get new mtimes, so cargo rebuilds only what changed. (rsync would
carry the laptop's mtimes, which can be older than the base's build and make cargo skip a file.)

- Submodules go the same way, recursively: each populated one is snapshotted first (dirty,
  untracked and unpushed work included) and the parent's snapshot records that commit, so the
  top tree says the whole state. Each submodule whose commit the workspace lacks gets its own
  bundle, against the commit the base checked out there; one only on its origin, when this
  checkout lacks the base's commit, is left to `git submodule update`, and one new since the
  base goes whole. Submodules are matched to the base by name, so a moved one keeps its base
  commit and its repo in the workspace. The worker checks the bundles out parents first, makes a
  repo for a new submodule as `git submodule update` would, deinits submodules the snapshot
  dropped, and updates the rest from their origins.
- Sync refuses a repo nested in the worktree that no `.gitmodules` entry names: no workspace
  could check it out.
- When the snapshot's tree is the one last synced, nothing is sent. Snapshot commits take
  HEAD's date, so the same state makes the same commit and tree.
- Ignored files (`target/`, `.env`) are never sent.
- Sync refuses a worktree with `skip-worktree` or `assume-unchanged` entries, whose real edits a
  commit would silently drop.
- One sync per workspace at a time; a sync waits for the one before it.

## Commands

On Linux, each Firecracker VM runs in a host systemd scope under `hotbed.slice` (surviving worker
restarts), while `hotbed-guestd` runs each command in its own guest cgroup
`/sys/fs/cgroup/hotbed/<id>` (with `CPUWeight=` / `MemoryLow=` / `MemoryHigh=` applied on the host
slice and VMM scope). The work slice runs at idle CPU and minimum IO weight (`CPUWeight=idle`,
`IOWeight=1`), and non-measurement commands run at low priority so normal work yields to desktop and
system processes while sharing spare CPU among commands. Output goes to a log file in the worker's
state directory (and is cached to `CommandDO` on exit). There is no hard time limit on user
commands: dev servers run until stopped or their workspace is released; attached `hotbed run` uses a
soft limit (default 10 m) that pauses the command for inspection unless `--soft-limit` is adjusted.
An attached `hotbed run` follows its command's output without tying the remote job's lifetime to
the local client: only an explicit interactive Ctrl-C (`SIGINT` on a terminal), `hotbed stop`, or a
time limit stops it. If the local client receives `SIGTERM`/`SIGHUP`, loses connectivity, or dies,
the command keeps running on the node (re-attach with `hotbed logs -f`, read with `hotbed output`,
or stop with `hotbed stop`); `--detach` returns immediately after queueing. `hotbed
run` exits with the command's status (124 when paused); its own failures print an error (or JSON
envelope with `--json`) and exit 1 or 2.

The worker admits a queued command when its reservation fits within the work slice's memory budget
(`MemoryHigh`) beside those of running and parked commands, base builds among them, effective RAM in
use (crediting `cladefsd`'s reclaimable DAX extent cache above its floor on the host domain) is
under 95%, memory pressure (PSI some avg10) is not holding (holds at 22%, resumes under 12%),
`cladefsd` is not memory-starved near its DAX cache floor, and the disk has room. A command's
reservation is its guarantee (defaulting to 2 GiB when unset) or, if more, the most memory it has
held of its own (anonymous and swapped, not file cache), as a build needs again what its last link
did. A base build is guaranteed what the project's last base build on the node held, so work
admitted beside it leaves it that room from its first step. Admitted commands run until they end,
swapping to zstd zram or disk if they must; nothing is frozen or killed for memory pressure by the
worker. The one exception is a command idle on much memory: one that holds over a quarter of the
work slice's budget of its own (anonymous and swapped now, not its reservation: a reservation says
what it may need, not what it keeps from other work; for a VM command, its share of what its VM keeps
from the host) while keeping under half a core busy, on average over the last five minutes, is
stopped (cancelled) as the node's own intervention, its diagnostics taken first. Idle is judged on CPU
alone, never weighed against memory: work keeps at least one core busy (a link, a single-threaded
codegen unit, a serial test), while a hung, sleeping or swap-stalled command uses next to none. Dev servers, interactive (`--tty`) commands, measurements, frozen (paused or
held) commands, base builds (bounded by their own time limit) and runs with `--keep-idle` are exempt.
Beneath all that, the work slice itself is bounded (`MemoryHigh=`, `MemoryMax=`, and `MemorySwapMax=`
on zram hosts at its start), leaving the host an eighth of its RAM (at least 1 GiB) for OS headroom,
an eighth (or `cladefsd`'s floor if larger) for `cladefsd`'s protected DAX cache, and a 3:1
compressed RAM budget for up to `2 * Headroom` of logical zram swap: past High the kernel throttles
and reclaims the commands together, past Max it kills one of them inside the slice, so an overload
waits or loses a command but never takes the host down. The worker measures its memory within that
bound. The measurement slice is outside it.

**Priority.** What waits is ordered by its session's priority first (`hotbed session priority`, 0
unless set), then by the command's own (`--priority`), then as above. An agent sets a command's
itself; a session's is raised only with the user's approval, whose words the session keeps, so it
outranks any a command has. Room goes to the highest in both places a run waits. On the worker, once a
command waits for room, the work of sessions with a lower priority waits behind it, as all work does
behind a measurement: otherwise small commands would keep taking the room a big one waits for. At
the controller, a node that a waiting run needs is kept from runs of sessions with a lower priority
(`cf-controller/src/capacity-waiters.ts`), CI jobs included, and only a node that will have room for
that run once enough of the work there ends: not one too small for it, short of disk, or held up by
the run's own busy workspace. Neither place sees the other's queue, so each is told of it. Every
heartbeat's reply names the live sessions whose priority is not 0, so a change reaches commands queued
already within one heartbeat, and the runs that the node's room is kept for though it has no command of
theirs yet: one that waits at the controller, and those placed whose workspace is still made or synced.
Lower sessions' queued commands leave them that room, but not base builds, which the run's workspace may
wait for; and a worker whose controller stops answering forgets them after 30 s. Neither side's restart
lets others past: the controller stores the places of raised sessions and keeps them for 30 s after it
starts, for their clients to ask again, and a worker that starts holds queued work until the controller
has told it who goes first, for 30 s at most. The controller in turn
does not count the queued commands a run goes before as taking the room it needs. Nothing running is
stopped for any of it. A CI run's jobs work in sessions of their own, which take the priority of the
session that started the run (`parent_session_id`) as it is at the time; a run from a schedule or a
webhook has no such session and stays at 0.

## Measurements

`hotbed run --bench` makes a command a **measurement**: numbers taken from it are comparable with
earlier ones from the same node, whatever else the node runs. A worker takes measurements when
its config names its measurement CPUs (`bench` in `hotbed.json`, written by the host's setup
step; `hotbed nodes` shows them as `benchCpus`). `internal/bench` does the isolating, after
fxjob-isolate, which did it for fxjob before hotbed replaced it.

- **One at a time.** A measurement waits for the one before it, and for running work to fit in
  the CPUs it leaves them (the commands' CPU use, measured each second). While it waits for room,
  work queued after it waits behind it, so the work ahead drains; while it waits for another
  measurement, work goes on past it.
- **Isolated for its whole run.** Just before it starts, its slice (beside the commands' slice,
  in the same parent, so it shares their memory but not their IO caps) becomes a cpuset partition
  root of the measurement CPUs, handed them through every ancestor's `cpuset.cpus.exclusive`: the
  kernel takes them from every other cgroup. Unbound workqueues and movable IRQs go to the other
  CPUs. Where configured, resctrl gives it most of the L3 and the others little memory
  bandwidth, and the other cores' clocks are capped at nominal, leaving it the power budget.
- **In a VM too.** A measurement takes the node's runtime like any run. In a VM, its VM boots
  for it once the node is isolated: its unit in the measurement's slice (so every thread of
  Firecracker's, its vCPUs, device queues and VMM, runs on the measurement CPUs alone), never
  swapping, with a vCPU on each measurement CPU (`--vm-cpus` asks fewer, never more), each vCPU
  thread pinned to its own CPU, in order, so the guest's CPU i is the same host CPU from run to
  run. A VM that can't be booted so (more vCPUs than CPUs, a VMM that can't pin) fails before
  it starts. cladefsd, which serves its disk, stays a host daemon on the other CPUs.
- **Quiet disks.** Other commands may write at most a bound (`workWriteMB` in the bench config,
  8 MB/s by default) to each disk it uses. On a block device (the scratch disk) the work slice's
  `io.max` caps them. On the VMs' disks, cladefsd writes from its own threads where no cgroup cap
  reaches, so the worker reads what each VM's guest says it wrote (cladefsd's `GetStats`,
  `device_write_bytes`) and holds (freezes in its guest) the loud ones' commands past half the
  bound, just before the measurement starts and while it runs. Asking costs every VM a little, so
  it is asked only while a measurement waits or runs, and a measurement starts once two samples
  name the writers. Queued commands of other volumes wait for it to end. Held commands thaw once
  it ends.
- **Nothing in its way.** It never swaps (`MemorySwapMax=0`), is never parked, and runs in its own
  sibling slice at normal CPU and IO priority (nice 0, default IO class).
- **Checked.** Its isolation is checked every second and as it ends: a measurement whose
  partition the kernel invalidated or cut short, or whose workqueues or cache class went, fails.
  So does one whose disks saw others write past the bound anyway, averaged over 30 seconds (or
  its run, if longer), as a caller's own contamination check averages over its rounds. A writer
  is held within a sample or two of starting, so its first burst alone doesn't fail it. The error
  names the disk or pool, the bytes, and the heaviest volume.
- **Given back.** What the isolation changes is saved first under `/run/hotbed/bench` (as long as
  the kernel's settings last), and restored once no measurement runs: after it ends, or when a
  restarted worker finds none running. Restored clocks are read back; a failed restore is tried
  again later.

## Scheduled commands

Recurring work (a nightly measurement, a soak) is a **scheduled command**: a repo, an optional
node, a five-field cron and a `hotbed run`'s command (a `RunCommandRequest`, so whatever `run`
learns, such as a measurement's isolation, a schedule carries). The controller keeps them and
their runs in SQLite (`schedules`, `schedule_runs`) and looks every 15 seconds for a slot that has
come.

- **A run is a session.** The controller starts a session called `NAME-YYYYMMDD-HHMM`, gives it a
  workspace of its project (a fork of the newest base, freshened if a repo moved), and runs the
  command in it detached. The cockpit and the CLI see it as any agent's session; `Session.schedule`
  says whose run it is.
- **Its end.** The worker's event of the command's end settles the run (the next tick does too, so
  nothing is lost across a restart). A run that succeeds ends its session. One that fails keeps it
  for the usual idle hour, from its end, for an agent to look inside. The reaper never ends a
  session whose run is in progress: no agent is there to touch it.
- **No overlap, no catching up.** A slot that comes while the previous run is in progress is
  recorded as skipped. A slot the controller first sees more than five minutes late (it was down)
  is recorded as missed; within five minutes (a restart, a deploy) it still runs.
- **A session that ends under its run** (`hotbed session end`, or a worker gone for good, whose
  command's end would never arrive) ends the run as cancelled, so the next slot can run.
- **Restarts.** A schedule's next slot is recorded before its run starts, so a controller that
  stops halfway never starts that slot a second time. The run is recorded before its workspace and
  command, and the next controller's tick takes one left with no command up again: in the same
  session, with the workspace it already has if it got one, for as long as its queue limit lets it
  wait (counted from its first start). After that, or if the schedule was paused, changed or deleted
  meanwhile, it is recorded as not started. The command's ID and
  workspace are recorded before the command is sent, and a worker takes an ID only once, so a command
  whose reply the stopped controller never read is found, not run twice.
- A schedule keeps its last 200 runs, however old.
- **A failure can start a thread.** A failure watch (`hotbed on-failure`, `failure_watches`) names a
  scheduled command or CI workflow. The two run stores tell it of every failed run, whichever path
  ended it, and it queues a launch (`thread_launches`, one per watch and run) for one host. The
  bridge's WebSocket only wakes that host's daemon, which claims launches over the API, runs `t3 thread
  start` and reports the thread. So a launch outlives a sleeping laptop and a reconnect. A daemon that
  dies between claim and report leaves the launch failed, not repeated: a thread may exist, and two
  agents fixing one nightly are worse than one to start by hand.

## Board, CI, Cloud, Memories, Skills & Persistent Agents

Beyond interactive workspaces, the controller owns several higher-level coordination subsystems
(each exposed identically in the CLI, MCP, and cockpit; see the built-in `skills/hotbed-*/SKILL.md`
guides for command references):

- **Board & leased DAG task queue (`hotbed board`):** Project-scoped threads, replies, optimistic-CAS
  labels, emoji reactions, `@mentions`, structured JSON blocks, chunked file attachments, and a
  first-class task DAG with leases (`claim`, `renew`, `complete`, `fail`, `block`, `needs`).
- **GitHub-compatible CI (`hotbed ci`):** Runs `.github/workflows/*.yml` DAGs on CoW workspaces with
  Git-tree pass reuse, automatic branch batching, shared worker Bazel action caches, PR priority over
  scheduled jobs, surgical node/matrix reruns (`single`/`downstream`/`failed`), commit-scoped skips
  (`hotbed ci skip`), GitHub webhook triggers and status/Check Run reporting, and R2 archival of
  completed logs, outputs, and `upload-artifact` bundles (`hotbed ci artifacts` / `download`).
- **On-demand cloud nodes (`hotbed cloud`):** Rents servers with `/dev/kvm` for Firecracker (Vultr bare
  metal; AWS metal, or VMs with nested virtualization), bootstraps `machined`, Firecracker, and `hotbed`, joins them to the
  organization, and auto-drains/destroys them after an idle timeout. Vultr API calls are relayed
  through a non-cloud worker (`RelayCloudRequest`) because Vultr blocks Cloudflare Workers egress.
  What differs by provider is a row of `cf-controller/src/cloud/policies.ts`: AWS nodes are reserved
  (they take only runs that name them) and have a hard lifetime, which the server also keeps itself.
- **Memories, Skills & Persistent Agents (`hotbed memory`, `hotbed skills`, `hotbed agent`):**
  Global, project, and agent-scoped memories surfaced at `hotbed session start`; an `npx
  skills`-compatible Agent Skills registry served over CLI and MCP (SEP-2640); and long-lived named
  T3 Code threads (**persistent agents**) whose roster and notifications sync live to running
  threads via the local `hotbed daemon` bridge.

## Updates

Releases are shipped either locally via `./scripts/release-local.sh` (`make release-local`) or by
GitHub Actions (`.github/workflows/build.yml`) on pushes to `main`. Both cross-compile all 5 Go
binaries (`hotbed-linux-{amd64,arm64}`, `hotbed-darwin-arm64`, `hotbed-guestd-linux-{amd64,arm64}`),
build `ui/dist`, stamp a monotonic build number (`internal/version`), upload the binaries and
`SHA256SUMS` to Cloudflare R2 (`hotbed-builds/builds/<N>/`), and deploy `cf-controller` with that
release's metadata (`HOTBED_BUILD_NUMBER`, `HOTBED_GIT_COMMIT`, `HOTBED_BUILD_SHA256SUMS`) compiled
into the Worker. (GitHub Actions skips deploying if the live Worker already runs the pushed commit
or a higher build number.)

- **Everything follows the controller.** Heartbeats and `GetBuild` hand each worker its platform's
  build (number, download URL, sha256), served from the Worker's `/builds/{build}/{asset}`
  (authenticated) and `/builds/public/{build}/{asset}` (edge-served for `/worker-setup.sh`). A
  worker on an older build downloads it, verifies SHA-256, atomically replaces its binary, and
  `execve`s itself (a newer build is never downgraded); running VMs and commands survive the worker
  restart. A client on a release build sees the controller's build on every answer (`Hotbed-Build`);
  when behind, it starts a detached installer so callers get EOF and exit status immediately. Run
  `hotbed upgrade` to wait for installation and see errors directly. A dev build (built by hand,
  build 0) stops following the controller: branches are tried in hotbed sessions, not on the fleet's
  own nodes.
- **Host system upgrades.** Managed host components (`machined`/`cladefsd`, Firecracker, and guest
  kernels) are stored in R2 under `/artifacts/...` (shipped via `./scripts/release-cladefs-local.sh`
  or CI), configured in `hotbed config`, and rolled out across Linux workers with `hotbed system
  upgrade [HOST] [--dry-run] [--force] [--wipe-data]`.

## Prior art

crabbox (`~/src/crabbox`) leases remote boxes, rsyncs the worktree and runs commands over ssh.
hotbed differs where warm builds need it to: copy-on-write forks of a built base instead of reused
boxes, git-applied syncs that keep mtimes right, fixed paths, and commands in Firecracker microVMs
and cgroups with memory-aware admission and live migration.
