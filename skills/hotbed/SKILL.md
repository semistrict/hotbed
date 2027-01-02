---
name: hotbed
description: Run builds, tests and dev servers on a hotbed cluster instead of this machine, in workspaces forked from a repo's already-built main, so a change compiles incrementally. Use when the hotbed CLI is installed and work needs compiling, testing or serving, especially Rust.
license: MIT
---

# hotbed

hotbed runs your commands on a cluster of Linux machines. For each repo it keeps a **warm base**:
the default branch, checked out and already built (dependencies, `target/`, toolchains, caches).
Your workspace is an instant copy-on-write fork of it, so the first build in it compiles only what
you changed.

This skill is the core: sessions, runs, output and waiting. hotbed's other built-in skills cover
the rest; a session start lists them, and `hotbed skills get NAME` reads one:

| Skill | When |
|---|---|
| `hotbed-setup-steps` | A workspace lacks a tool, dependency or pre-build; a base fails a step |
| `hotbed-questions` | Reading or acknowledging existing hotbed questions (new questions use D7 questions) |
| `hotbed-reviews` | Reading or settling existing/historical hotbed reviews (new reviews use Dockyard 7 Cloud reviews `d7_review_*`) |
| `hotbed-memories` | A listed memory's summary applies, or a lesson has no better home |
| `hotbed-agents` | Reading historical Hotbed persistent-agent records (new persistent agents use Dockyard 7 workstreams) |
| `hotbed-skills` | Adding, installing or reading Agent Skills stored in hotbed |
| `hotbed-board` | Coordinating with other agents through threads or a task queue |
| `hotbed-schedules` | Work should recur on a cron schedule, or a failed nightly should start a T3 Code thread |
| `hotbed-benchmarks` | Recording, inspecting, or comparing benchmark and profiling measurements |
| `hotbed-ci` | Running or debugging CI, and before a PR or push: what CI runs, let it run |

## D7 Cloud delivery

An organization admin can run `hotbed d7 status --check-workload` to verify D7 accepts the Bouncer workload identity without creating a link. Start pairing with `hotbed d7 connect` or **Organization → D7 Cloud → Connect D7**. Open the private, one-use approval URL in D7 as a destination admin. Never share or log the URL. Check `hotbed d7 status` for activation and delivery errors. Use `hotbed d7 thread THREAD-ID [--environment-id ID]` for the authorized conversation URL.

Review submissions and standalone user comments can wake the linked owner's agent. Offline messages wait in D7. Desktop acceptance does not indicate completion. Retry a submission with the same `--submission-id` and unchanged inputs. `hotbed d7 disconnect` stops new submissions and requests cancellation of unaccepted deliveries. If status says revoking, Hotbed is still waiting for confirmation from D7. Existing review links require explicit approval for additional events. In **Organization → D7 Cloud → Review permissions in D7**, enable notifications for answers and dismissals, interventions, agent messages, memory and agent updates and PR failures. Failure watches need separate launch permission and an explicit source thread. Refresh status after approval. New events for linked threads go directly to D7. Legacy T3 Code threads continue to use the daemon.

## Service sandboxes

Default fleet admins can install an approved tar live on a Linux machined worker.
Upload once with `./scripts/upload-artifact.sh "sandboxes/$sha256/$alias.tar" "$file"` from the Hotbed checkout.
Run `hotbed system install-sandbox-image NODE ALIAS --sha256 SHA256` for each selected node.
The first dispatch permanently pins the alias to the full digest.
Check `hotbed nodes --json` for `sandbox-install-v1` before install and `sandbox-v1:ALIAS` afterward.

Use `hotbed sandbox create|inspect|renew|exec|migrate|stop ID` with an operator-issued
`HOTBED_SANDBOX_KEY` and HTTPS `HOTBED_CONTROLLER`. Create, renew, exec and migrate read
JSON on stdin. Generate and retain a fresh 32-hex boot ID before create. Use
`hotbed sandbox proxy ID --port PORT --socket PATH` for HTTP/WebSocket access through
a Unix socket in a private directory. No session or checkout is involved. Migration
cold-boots the same disk and needs fresh boot input. See `docs/sandboxes.md` in Hotbed
for the guest protocol, lease limits, image registration and fencing requirements.

## The loop

```sh
hotbed session start                             # lists skills and memories (one line each) & binds to T3CODE_THREAD_ID / worktree (skip if a hook already bound this thread)
hotbed run -- go vet ./...                       # quick work: placed on a node, syncs your edits there, runs, prints output, exits with its status
                                                 # (125 if still running after 5 min: left running, detached; see run)
hotbed run --sync-back -- vp fmt --write         # mutating commands (formatters, codegen): run on Hotbed's warm deps and pull edited repo files back safely
hotbed pull [PATHS...]                           # pull modified, added, and deleted repo files from the workspace back into your local checkout
hotbed run --detach -d "cargo nextest suite" --mem 8G -- cargo nextest run  # long work: describe it, say what it needs, and report live progress via $HOTBED_PROGRESS_URL
hotbed poll                                      # what happened since the last poll: commands ended, answers, reviews (up to 2 min)
hotbed run --grep 'FAIL|panicked|test result' --tail 40 -- cargo test   # want a summary back? give hotbed the filter
hotbed run -d "build and bench" -c 'hotbed-keep make 2>&1 | tail -3; hotbed-keep ./bench.sh 2>&1 | grep round'   # several commands, a filter each? hotbed-keep before each keeps all it wrote
hotbed output CMD --grep 'FAIL|panicked' -C 3    # read its output, kept whole: --unfiltered for all of a filtered run's, --kept 2 for all its second hotbed-keep kept
hotbed session priority high --approved 'yes, bump it'   # nodes full and this can't wait? ask the user first: ahead of every other session's work
hotbed session end                               # ends session and reminds you to save any lessons learned
```

Do not pipe `hotbed session start` into `jq` or swallow its stdout: it lists every skill (hotbed's
built-in ones first, then the project's and global ones) and every memory, each as one line saying
when it applies, and auto-binds the session so `-s` is not needed. If a session-start hook already
bound this thread and printed the session name, you do not need to run `hotbed session start` again.
Read a skill with `hotbed skills get NAME` and a memory with `hotbed memory get SLUG` once its line
applies.

**Never install repo dependencies locally (`pnpm install`, `vp i`, `npm install`) in a fresh worktree**
just to run formatters, codegen, typechecks, or tests: Hotbed's warm base already has them installed
via `.hotbed/steps`. Run mutating tools directly on Hotbed with `hotbed run --sync-back` (or pull
changes afterward with `hotbed pull`) so edited/generated repo files land cleanly in your local
checkout without touching local `node_modules/` or `target/`.

- **A session works on a project.** A project is one or more repos, named by their canonical git
  remotes (`github.com/semistrict/hotbed`). `session start` picks the one project that holds this
  checkout's repo; a repo no project holds gets a project of its own name. When several projects
  hold it, or outside a checkout, name one: `-p PROJECT` or `HOTBED_PROJECT`. `hotbed project ls`
  lists them; `hotbed project add NAME --repo REMOTE...` makes one or adds repos to it (a repo
  another project holds needs `--shared`, since its checkouts' sessions would then need `-p`);
  `hotbed project rm-repo NAME --repo REMOTE` takes one out; `hotbed project show NAME` has every
  change, with who made it.
- **Everything happens in a session.** Session and repo are never positional arguments: override them with `-s`/`HOTBED_SESSION` and `-r`/`HOTBED_REPO`, or let hotbed default the session from `T3CODE_THREAD_ID` → current git worktree (stored in `~/.hotbed/sessions.json`) and infer the repo from the current git checkout. `hotbed session current` prints the active session.
  `session start` picks a free adjective-noun name, or takes one you give it. When `T3CODE_THREAD_ID`
  is set (or `--t3code-thread-id ID` is passed), the controller also persists that T3 Code thread ID
  on the session so `hotbed session search [THREAD_ID]`, `hotbed session ls --t3code-thread-id ID`,
  and `hotbed session status --t3code-thread-id ID` can find live and ended sessions by thread from
  any machine. It also keeps the thread's link, read from `$T3CODE_CLI_PATH thread show` (a warning,
  not a failure, when T3 Code cannot give it), so the cockpit's session pages open the thread. In a thread or
  worktree already bound to a live session it fails with `CONFLICT` naming that session: keep
  using it, end it first, or pass `--replace` to end it and bind the new one.
  `session start NAME --resume` takes up session NAME again: live again if it ended (with no
  workspaces), as it is if not. It keeps its project (and associates `T3CODE_THREAD_ID` if none was
  set yet).
- **The controller places every run (with automatic workspace mobility).** Each `hotbed run` goes to
  the node it picks by load: an idle CladeFS VM workspace has soft locality to its current host, and
  if another same-arch node is clearly a better fit (or required by `--vm-cpus`, `--vm-mem`, or
  `--kvm`), the controller automatically cold-migrates that same workspace across nodes — keeping
  its incremental build caches and files intact. Leave placement to the controller so work spreads
  over the cluster. Narrow it with requirements only when the run needs something:
  `--arch amd64|arm64` for an architecture, `--runtime vm|host` for a runtime (`host` runs natively on a worker host OS such as macOS), or `--bench`, `--mem`,
  `--vm-cpus`, and `--vm-mem` for resource requirements. **Never pass `--node HOST`** for builds, tests, or to work around a failing node — express requirements and let the controller place work and balance load (reserve `--node` strictly for apples-to-apples `--bench` comparisons on identical hardware). stderr says where it ran.
  Runs that must share one specific workspace's files (e.g. alongside concurrent runs) pass `-w ID`:
  `-w` selects the workspace without pinning it to its old node, so idle VM workspaces can still
  move to a better compatible node automatically.
- **Workspaces hold the whole project (auto-captured bases).** A workspace
  holds every repo of the session's project, each checked out at `/work/REPO`, side by side. The
  first run of a session on a node forks the project's newest warm base immediately without waiting
  for a background freshen, and `hotbed sync` fixes up tracked files (preserving mtimes of unchanged
  files for incremental builds, even when starting from a bare OS base image or another worktree's
  captured commit). Routine runs stay strictly local-only on the worker's SSD (zero R2 uploads).
  When a project's shared R2 base is missing or stale (default 30m with a newer upstream merge-base,
  or after `hotbed project rebuild`), the controller designates one session's workspace to
  auto-capture: it starts on a persistent bucket-backed cell that uploads writes incrementally (every
  15s), and once its next successful command exits and its VM stops, the worker versions and
  publishes that disk as the project's new shared base in the background, then swaps the workspace to
  a local-only ephemeral fork for all subsequent commands. Even routine ephemeral workspaces that
  write substantial build/cache data (>= 64 MiB) are captured automatically after a
  successful build (respecting a 15m per-project cooldown), and `hotbed workspace capture`
  captures any existing workspace right away. Both `ccache` (C/C++,
  `/work/.hotbed/ccache`, `/usr/lib/ccache` on `PATH`; override with `CCACHE_DISABLE=1`) and
  `sccache` (Rust, `/work/.hotbed/sccache`, configured in `/work/.hotbed/cargo/config.toml`;
  override with `RUSTC_WRAPPER=""`) are pre-installed in the base image so captured bases share
  warm compiler caches across all nodes via CladeFS's local SSD part cache and DAX RAM. Pass
  `--no-capture` on `hotbed run` to opt out, `--capture-base` to start a persistent resumable
  capture workspace from the beginning (with incremental R2 uploads and a printed
  `--resume-capture ID` command if it crashes or fails partway through), or `--fresh` to ignore the
  cached project base and start from the bare OS base image. A run starts in `/work/REPO` of the repo
  it is for, or in `/work` when it is for none (outside any checkout, no `-r`). Each workspace keeps
  its state between the commands run in it.
  On the vm runtime, each workspace runs its commands inside a VM on its disk. While host RAM
  headroom is plentiful, the VM stays warm between consecutive commands (up to 10 minutes idle) to
  avoid reboots across edit/compile/test loops, and retires immediately when host memory tightens,
  pressure rises, a different VM size or measurement is needed, or an explicit `--capture-base`
  finishes. Only one command runs in a workspace's VM at a time (a second command of the session on
  that node waits until the first ends; pass `--fork` to run concurrently in a throwaway workspace).
- **Your checkout is the truth.** Run from a checkout of the repo and each run first sends its
  state to the workspace it runs in, uncommitted and untracked files included, ignored files not.
  Only files that differ are rewritten, so builds stay incremental. Anything a command writes
  stays on its node: a run on another node sees the base plus your checkout, not it. `hotbed
  sync` sends the checkout to every workspace the session has. A run of a repo the session's
  project does not hold is refused: add its remote with `hotbed project add PROJECT --repo REMOTE`.
  In the workspace your checkout's state is a `hotbed sync` commit at `HEAD`, over the base's
  commit: to compare with the base, use `git show HEAD~1:PATH` or a SHA, never `HEAD:PATH`.
  Before launching any synced command, the worker/guest verifies `/work/REPO`'s on-disk `HEAD`
  matches the synced commit (`#12637`), automatically re-syncing on drift and refusing to execute
  if the checkout does not match — no manual `grep` guard is needed.
- **Syncing changes back (`--sync-back` and `hotbed pull`).** Use `hotbed run --sync-back -- CMD`
  (or `hotbed pull [PATHS...]`) when a remote command formats, generates, or updates repo files
  (`vp fmt --write`, `i18n:generate`, `make proto`, `go tool buf generate`). It diffs `/work/REPO`
  against the synced `HEAD`, streams modified/added files (preserving modes and symlinks) and
  deletions back into your local checkout, excludes gitignored build directories (`node_modules/`,
  `target/`), and refuses to overwrite conflicting local edits made since sync (pass `--force` on
  `hotbed pull` to override, or `--dry-run` to preview). Explicit `PATHS...` on `hotbed pull` can
  also pull explicitly named gitignored files.
- **Without a checkout** (`-r REPO` elsewhere, or `--no-sync`) a run changes only what its
  workspace holds, so it stays in the session's workspace, as over ssh: `hotbed run -r ratel --
  git checkout -b fix`, `hotbed run -r ratel -- sed -i ...`, `git commit`, `git push`. If that
  node is offline it fails retryably rather than start over; `--arch` (or `--node` when you
  genuinely need one host) naming another node starts a fresh workspace there.

## Problems with hotbed itself: Hotbed Fixer workstream

The `hotbed` board is closed to new issues (and `hotbed issue report` is disabled). When hotbed itself fails you (a bug, a missing capability, an error that misleads you), add a task to the **Hotbed Fixer** workstream (`ws_AT5apX6ZJq0C2Su1`) in Dockyard 7 instead (`d7_add_workstream_item` or `d7_suggest_task`).

Existing `hotbed` board threads remain readable and can still be reacted to, replied to, and settled:

```sh
hotbed board search -p hotbed "counts time"         # search existing threads on the hotbed board
hotbed board react 14526 thumbs_up                 # +1 an existing thread
hotbed board reply 14526 "same, on vm1: ..."        # add details to an existing thread
```

## Keeping a session alive

A session nothing touches for **an hour** is abandoned: its commands stop and its workspaces are
deleted. Every hotbed call that names the session counts, and so does an attached `hotbed run` or
`hotbed logs -f` for as long as it waits on its command. Active workspace captures/snapshots keep
the session alive while saving, and a workspace with an ongoing capture command (`--capture-base` or
auto-capture) extends the session's idle grace window to let it run for at least 2x what it has
already run (at least 2x the normal idle TTL).

So never write a keep-alive loop. `hotbed poll` counts too: an agent polling for its work keeps its
session. A detached command nothing polls or waits on is what the hour is for: an agent that went
away leaves no dev server behind.

## hotbed as MCP tools, skills and events

Use either `hotbed mcp` over stdio or the controller's HTTPS `/mcp` endpoint for tools,
skills and [answer events](../hotbed-questions/SKILL.md#answer-notifications-in-d7).
With HTTP, use a personal API token as a bearer token. Set `?project=NAME` for project
skills and the default project for `session_start`. Without a URL default, specify `project`
when starting a session. Pass its ID as `session` where requested.
Hosted tools have no local checkout. Supply their file contents or project inputs directly.
Use `session_end` to release the session when done.

`hotbed mcp` serves hotbed's commands as MCP tools over stdin and stdout (`memory ls` is the tool
`memory_ls`, its flags and arguments the tool's parameters), for an agent to start as a local
MCP server, e.g. `claude mcp add hotbed -- hotbed mcp`. The server is a session: it takes the one
`HOTBED_SESSION` or this T3 thread or git worktree names (reattached if live, resumed if it expired
or ended while still bound), or starts one bound here, so `hotbed` commands run here use it too. It
keeps the session alive while it runs and leaves it live under the standard session idle TTL when
the server exits, so restarting the MCP client seamlessly reattaches to the still-live session and
its running workspaces/commands. Its tools never take a session.

It also advertises the **MCP Skills Extension (`io.modelcontextprotocol/skills`, SEP-2640)** with
`directoryRead: true`, implementing `skills/list`, `skills/get`, `resources/directory/read`, and
`resources/read` (plus standard `resources/list` for every skill's `SKILL.md`), and puts what
`session start` lists (skills, hotbed's built-in ones first, and memories) in
`InitializeResult.instructions`. A built-in skill is `skill://builtin/NAME/SKILL.md`.

For HTTP MCP Events, configure the controller's `/mcp` endpoint separately. See
`hotbed skills get hotbed-questions` for watching answers by question ID in D7, including
replay and migration from automatic daemon notifications.

## Waiting: poll

Everything that happens in your session later reaches you through **one call, `hotbed poll`**:
your commands admitted, parked, paused or ended, your workspaces ready or failed, the user's
answers to your questions, your reviews finished or failed, and responses to them. Attached
`hotbed run` is for short work only (a build, a quick test); anything long, `--detach` it and poll.
An attached `run` only stops its remote command on an interactive Ctrl-C at a terminal; if the local client is killed (`SIGTERM`, `SIGHUP`, a shell timeout, or a server restart) or disconnects, the remote job keeps running on the node (re-attach with `hotbed logs -f CMD`, wait with `hotbed output CMD --wait`, or stop with `hotbed stop CMD`).

- `poll` returns at once with what happened since the session's last poll, or waits up to two
  minutes for something to happen. Nothing after two minutes means nothing happened yet: carry
  on, and poll again when you next want news. This machine keeps where its polls of each session
  left off (saved once a reply is in hand, so a reply lost to a restart loses nothing), so each
  event comes once, from the CLI or the MCP tool `poll` alike; `--after N` reads from cursor N
  instead (0: from the start).
- `hotbed logs -f CMD` still follows one command's output until it ends (redirect it to a file to
  keep its output out of your context); it exits with the command's status, or 124 when its soft
  time limit or someone paused it (see Time limits and Stopped, paused or started by hand).
- Calls ride out restarts, `poll` too.

Never write shell loops around `poll`, `ps` and `jq` that retry on any failure: when hotbed's
arguments or output change under them (`hotbed upgrade` replaces the CLI after every push), such
loops spin for hours on an error. Exit status 2 (`INVALID_ARGS`) means the call is wrong and will
never succeed; fix it.

## When the controller or a worker restarts

Deploys restart the controller and workers often. Every hotbed call waits up to three minutes for
one it cannot reach, saying so on stderr, so you need not retry. Every call, `run`, `sync`, `logs`
and `stop` included, goes through the controller (the Cloudflare Worker), which relays it to the
workspace's worker over that worker's outbound WebSocket tunnel; only a Mac's own worker is also
reachable over its local Unix socket. Workers listen on no network address, so with the controller
down nothing reaches them: calls wait for it. Only after the three minutes does a call fail with
`CONTROLLER_UNREACHABLE`: the controller is down, not restarting. Commands already running on
workers keep running meanwhile, and what happened reaches `poll` once the controller is back.

## run

`hotbed run [flags] -- CMD...` (session defaults from `HOTBED_SESSION` / `T3CODE_THREAD_ID` / git worktree; repo defaults from `HOTBED_REPO` / current git checkout; override with `-s` / `-r`)

- Attached (the default) is for **quick** work: it prints the command's output as it runs and exits
  with its status. Interactive Ctrl-C at a terminal stops the command; `SIGTERM`, `SIGHUP`, a tool timeout, or losing the local client leaves it running on the node (re-attach with `hotbed logs -f CMD` or stop with `hotbed stop CMD`). It waits at most `--wait`
  (default **5m**; `0` for until it ends; with `--soft-limit` alone, until that pauses it, exiting 124): a command
  still running then is **left running, detached**, and `run` exits **125**, saying how to read
  it. Past `--max-output` (default **32K** to a terminal; all of it when stdout is a pipe or file;
  `0` for all) its output stops printing as it runs;
  its last lines print as it ends. Either way **all of it is kept**: read it with `hotbed output`.
  **Write test results to stdout, not `/tmp` files**: once an attached run detaches
  after 5 min (exit 125), a follow-up `hotbed run` may land in another VM or workspace whose `/tmp`
  is gone — read the detached run with `hotbed output CMD --wait` instead (for long suites, start
  with `--detach -d '...' --mem 8G` and wait with `hotbed output CMD --wait 30m`). An
  attached run is admitted ahead of detached work and charged little memory (512 MiB, or what it
  holds): the fast lane.
- **Direct execution vs shell scripts (`-c` / `--sh`).** `hotbed run -- CMD ARGS...` executes
  `argv[0]` directly without a shell; never wrap a command in a single quoted string (`hotbed run -- "cargo test"`).
  For shell pipelines, redirects, or multi-step scripts, pass `-c 'SCRIPT'` (shorthand for `-- bash -c 'SCRIPT'`).
- **Filters: give hotbed the filter, never put it in the command.** `hotbed run --grep 'FAIL|panicked'
  --tail 40 -- bazel test //...` runs the command as written, keeps **all** of its output, and shows
  it filtered: an attached run prints what the filter shows as it ends, pauses or detaches (nothing
  as it runs), then `filter … · N of its M lines matched`; `hotbed output CMD`, the `output` MCP
  tool and the cockpit read it filtered by default. The filter never changes the exit status, and
  one that matches nothing says `the filter … matched none of its M lines` rather than look empty.
  Flags: `--grep RE` (RE2, repeatable: any of them), `--exclude RE` (repeatable, as `grep -v`:
  never shown, as matches or context), `-i`, `--context N` (`-C`), and `--head N` or `--tail N`
  (`-n`; with `--grep`, the first or last N matches). A filter that missed costs a re-read, never a
  rerun: `hotbed output CMD --unfiltered`, or `hotbed output CMD --grep OTHER`. When the run failed
  and its filter did not show its last lines, they print too. Scheduled commands take the same
  flags (`hotbed schedule add … --grep …`).
- **A filter for each command of a run: put `hotbed-keep` before the command.** It is on `PATH` in
  every workspace, and changes nothing the script sees: the command's output and exit status are
  its own, and pipe on as before.

  ```sh
  hotbed run -d "build, bench, and report" -- bash -c '
    set -o pipefail
    hotbed-keep make 2>&1 | tail -3
    hotbed-keep perf record -a -- ./bench.sh 2>&1 | grep -E "round|host:"
    ./report.sh 2>&1 | hotbed-keep | head -5      # or in the pipe, before the first filter'
  ```

  **All** each command wrote is kept, whatever its pipe let through, numbered in the order they
  started: `hotbed output CMD --kept 2` reads the second one's (with `--grep`, `--tail`, `--until`
  as any output), `--kept all` everything, each line marked with its command's number. When a kept
  command fails, the run says so as it ends and prints its last 20 lines on stderr. If its output
  could not all be kept, since its worker took none of it for 5 minutes, the run says `not whole`.
  One killed with its `hotbed-keep` has `no word of its end`: its last words may be missing.
  **Never** write `cmd 2>&1 | grep FAIL` without it: what the pipe drops is gone, and with it why
  a rare failure failed. `hotbed run` and `hotbed schedule add` refuse (`PIPE_DROPS_OUTPUT`) a script
  that pipes a command's errors and output through `grep`, `rg`, `head` or `tail` without it, and give
  the script's line as it should be, to keep all of it: run that. `--allow-lossy-pipe` runs it as it is, for output no one
  will want. `hotbed-keep` runs a program, not shell syntax: `hotbed-keep sh -c 'a && b'`, and
  `X=1 hotbed-keep cmd`, not `hotbed-keep X=1 cmd`.
- `--detach` is for **long** work and dev servers: it prints the command (with its ID) as an
  envelope and returns at once. It requires `--description` (`-d`, a short single-line description
  of what it does, displayed in `ps`, `poll`, and the cockpit and used to generate the command's
  slug ID such as `cargo-nextest-k4m9`; also required on attached shell scripts (`-c` / `sh -c` /
  `bash -c`) over 20 characters and direct single commands over 60 characters, and optional on
  shorter attached runs). Say what it needs: `--mem 8G` (the memory it holds at its peak,
  reserved for it) and `--expect 20m` (how long it should take); its end sets both beside what it
  took. Without `--mem`, the newest earlier run of the same command line in the project gives it;
  with neither, the run is refused. In a VM its output goes **to a terminal**: tools draw progress
  and color as for a person, and `hotbed output` settles what they redraw; its input stays
  `/dev/null`, so a prompt fails at once. `--tty` gives it the terminal for input too (it reads
  what `hotbed send CMD TEXT` types, and a prompt waits); `--no-tty` none. Its end arrives in
  `hotbed poll`.
- Dev servers: `--port 5173` puts its URL in the cockpit; `--ready 'listening'` (a regular
  expression its output will match) or `--ready-port` makes `run --detach` return once it is ready
  (at most `--ready-timeout`, default 2m), failing (NOT_READY) if it ends first. After an edit,
  `hotbed output CMD --since-sync` is what it logged since the edit reached it.
- **Not what CI runs anyway.** Before a PR or a push, don't run the checks the repo's CI runs on
  that commit (`hotbed ci workflows`): push and let CI run them (see `hotbed-ci`). `run` refuses
  (`CI_RUNS_THIS`) a command that is word for word a step of a CI job a webhook runs on the change's
  pull request or branch push, before queueing it, and says what to do instead; `--allow-ci-step` runs it
  anyway, for a run that must differ from CI's. Use `run` for what CI does not run: one failing
  test, a seed loop, a measurement.
- `--kind build|test|check|server|shell`: classifies the run for history and cold-build metrics.
  Defaults to `server` when `--port` is set, otherwise `shell`; pass `--kind` explicitly when you
  want a run recorded as `build`, `test`, `check`, or `server`.
- `--priority low|normal|high|urgent|N`: sets scheduling priority (default `normal` / `0`; `low` =
  `-10`, `high` = `10`, `urgent` = `20`, or any integer in `-100..100`). Higher-priority queued
  commands admit ahead of lower-priority ones of sessions with the same priority (below); nothing
  running is preempted for them.
- **When the nodes are full and the session's work can't wait**, `hotbed session priority high`
  (or `urgent`, or a number, as `--priority` takes) puts every command of the session, those queued
  already too, ahead of all work of sessions with a lower priority, whatever `--priority` that has:
  full nodes keep their next room for it, and nothing running is stopped. It pushes everyone else's
  work back, so it is the user's call and never yours: ask them, saying what waits and why it is
  urgent, and wait for their yes. This is no question to go ahead on with a best guess. Then pass
  what they said: `--approved 'THEIR WORDS'`; it shows on the session. Set it back with
  `hotbed session priority normal` once the urgent part is done (lowering takes no approval). It
  ends with the session: one resumed, or the next one, starts at `normal`. The jobs of the CI runs
  the session starts (`hotbed ci run`, `hotbed ci trigger`) have the session's priority as it is at
  the time, so they too lose it when the session ends; those of a schedule or a webhook have none.
- No per-command CPU or memory cgroup limits are imposed: commands use the full machine, and
  admission accounts for a command's expected peak (`--mem` or default reservation, growing to what
  it actually holds) while the host-level slice backstop and pressure holds protect the node.
  Nothing is frozen or killed for memory: what is admitted runs, swapping if it must, and a full
  node holds new work until it has room. Stop a command by hand (`hotbed stop CMD`) if a node is
  truly overloaded.
- On the vm runtime a workspace's commands run in its microVM, which defaults to **all usable host
  CPUs** (up to 64 on Firecracker, all CPUs on macOS) and **up to 32 GiB of usable host RAM**
  (automatically scaling up to usable host RAM when `--mem` or historical memory estimates exceed
  the default). When a
  `kind="server"` command is running in a non-measurement VM, short helper commands (whose VM size
  matches or is unspecified) run concurrently inside the same live VM without tearing it down when
  they exit. `--vm-cpus N` and `--vm-mem 16G` optionally override the VM's size (and filter
  placement to nodes that have at least that much). Automatic setup steps triggered by that run
  inherit its explicit VM size. These flags size the VM only, and the node reserves
  nothing for them. These flags send the run to a vm-runtime node. **Don't cap build parallelism**
  (`CARGO_BUILD_JOBS`, `make -j`, `CLADEFS_GUEST_KERNEL_JOBS`): the workspace VM already bounds
  parallelism to its vCPUs, and manual caps leave multi-vCPU VMs underutilized.
- `hotbed run --fork` runs in a throwaway workspace of its own: a new one, forked from the
  project's base with your checkout synced in, deleted with whatever the command left in it once
  the command ends. It neither waits for your session's workspace nor changes it, so use it to run
  something beside a command already running there; what it builds is not kept for later runs.
- `--no-capture` opts a run out of auto-capturing its workspace as the project's shared warm base.
  `--capture-base` starts a persistent bucket-backed capture workspace from the beginning, uploading
  writes incrementally to R2 (every 15s) and publishing its disk as the project's shared warm base
  once the run exits 0. If a `--capture-base` run fails, crashes, or is interrupted partway through,
  its persistent cell is preserved in R2 and `hotbed run` prints a `--resume-capture ID` command to
  resume on any compatible node and pick up where it left off (`hotbed workspace captures` lists
  resumable captures; `hotbed workspace capture-rm ID` discards one). `--fresh` starts from the bare
  OS base image instead of the project's cached warm base. `--from-snapshot ID` forks a new
  ephemeral workspace from a durable workspace snapshot (`hotbed workspace snapshots` lists them) on
  any fit node of matching arch and runtime, alongside any existing workspace(s) in the session
  without releasing them (use `-w ID` to target a specific workspace when a session holds more than
  one).
- **Port proxy (HTTP + WebSocket)**: any declared server port (`--port N`) is also reachable over
  the controller at `ALL /proxy/{workspace}/{port}[/...]` for both HTTP requests (including
  streaming/SSE) and WebSocket upgrades, authenticated with Hotbed's normal auth (or
  `X-Hotbed-Authorization: Bearer TOKEN` when forwarding an upstream `Authorization` header to the
  guest).
- A saturated node holds new work: once its CPU pressure reaches 60%, commands queue until it is
  under 30% and has not reached 60% for 30 seconds (measurements, on CPUs of their own, are not
  held). The controller sends new workspaces to less loaded nodes. A node whose cladefsd has not
  reached its bucket or not answered for 3 minutes holds too (signal `cladefsd`), until it does
  again; a workspace forked while cladefsd restarts waits for the next one. `hotbed ps` says why
  a command waits; `hotbed node show HOST` shows every signal against its limit.
- A new workspace (a `--fork`, or a session's first on a node) goes only to a node with the disk
  for it: as much as the project's recent workspaces held, learned as they are released (`disk ~`
  in `hotbed placements`), beside what the node keeps free (5%) and keeps for its other workspaces
  to grow into. A run no node has the disk for waits at the controller until one has.
- A VM's disk is a cladefs cell: cladefsd refuses its writes (ENOSPC in the guest) once the cells
  commit what its disk governor allows them, counting three times what they hold unframed or in
  open extents, so a build can run out of disk with tens of GiB free. `hotbed node show HOST`
  shows it as the `cladefs-disk` signal; at its limit the node holds new work.
- **No guest page cache on `/` (CladeFS DAX):** a `vm`-runtime workspace's `/` is CladeFS mounted
  with DAX (mapped directly from host memory with no guest page cache), so page-cache experiments
  (`mincore`, `Shared_Clean` in `smaps`, nested-VM page sharing) on `/` or `/work` are meaningless.
  Put experiment files on XFS over a loop device instead (sparse file on `/work`,
  `losetup --direct-io=on`, `mkfs.xfs`, `mount`; `sudo`, `loop`, and XFS are built in;
  see `writeable-pmem-test` `scripts/hostfs.sh`). Memory-heavy, low-CPU runs (e.g. idle nested VMs)
  need `--keep-idle` or hotbed stops them after 5 minutes.
- Time limits: see below. Otherwise commands run until they end or `hotbed stop CMD`.
- Use `hotbed run --kvm -- …` for nested guests. Placement requires a worker that
  exposes KVM in the workspace VM. On Linux amd64 this requires a worker configured
  with `vm.nestedKvm` and a compatible machined enforcing the 512 GiB DAX limit. Keep `--arch amd64` if the guest requires x86.
  On amd64 the workspace VM of a `--kvm` run also boots with the host's exits at `PAUSE` turned off, so
  that a guest of yours that asks to exit at every `PAUSE` (a deterministic simulator counting them) gets
  every one: on AMD, a host kernel before Linux 7.1 loses some otherwise. Runs without `--kvm` keep those
  exits, so they reach the nested guest unreliably, and going from one kind of run to the other in a
  workspace reboots its VM.
- `--bench` runs it as a **measurement**, for numbers you will compare (benchmarks, timings).
  Inside the command, including in a VM, `HOTBED_BENCH=1` marks a measurement. Ordinary commands leave it unset.
  A measurement waits for any other measurement on the node to end and for running work to fit beside it, then
  runs alone on the node's measurement CPUs (`hotbed nodes`: `benchCpus`), which no other command
  uses meanwhile, with IRQs and kernel work moved off them and, where the node can, its own cache
  and memory bandwidth, the other cores' clocks capped and other work's disk IO capped. It never
  swaps and is never parked. In a VM (the vm runtime), its VM boots on the measurement CPUs, a
  vCPU pinned to each (`--vm-cpus` asks fewer). If that isolation is lost mid-run it fails,
  saying so, whatever its status: rerun it. It goes only to nodes with `benchCpus`; compare only
  numbers from the same node, so narrow it to that node's architecture (`--arch amd64`), or use
  `--node HOST` (discouraged for general runs) only when multiple nodes share that architecture and
  you need apples-to-apples numbers from one machine.
  Where the node keeps the VMs' disks quiet for it, other workspaces' commands wait for it to end.
  Measurements take turns with that work: what one held back runs, and ends, before the next
  starts, and time queued waiting on a measurement does not count against the 15-minute queue
  limit, so work queued behind a series of measurements waits its turn instead of being cancelled.
  After a measurement finishes, record its metrics, description, expectations, and result
  interpretation with `hotbed bench record --command-id CMD` (or `--file run.json`; see
  `hotbed skills get hotbed-benchmarks`), and compare before/after runs with `hotbed bench compare`.
- Toolchains and caches (`RUSTUP_HOME`, `CARGO_HOME`, `GOMODCACHE`, `GOCACHE`, `XDG_*`) live
  inside the workspace, so the base's downloads and builds are already there. Setup steps can also
  export workspace-wide environment variables by writing `KEY=VALUE` files into `$HOTBED_ENV_DIR`
  (`/work/.hotbed/env.d/*.env`) or `/work/.hotbed/env`, which every `hotbed run` and `hotbed shell`
  loads automatically (explicit `--env` flags override them). `hotbed shell -w ID` targets a specific
  workspace by ID.

## Linux ARM64 on x86

`hotbed run --emulate arm64 -- cargo test` runs an ARM64 Linux build and its tests under QEMU inside an amd64 workspace VM.
The same flag works with `go test ./...`, `pnpm test` and arbitrary commands.
Use `--arch arm64` when you need native hardware, including for measurements, kernel tests and memory ordering.
Emulation uses an x86 Linux kernel and can be substantially slower.
There is no automatic switch between native and emulated execution.

The first run needs network access to install QEMU, unpack a pinned Debian ARM64 image using Docker and install toolchains.
The target has GCC, Python, Go, Rust, Node and Corepack with pnpm.
A normal run copies the current repository's synced Git snapshot into a separate shallow checkout and runs its `.hotbed/steps` there.
The sync sends the step files without scheduling them on x86.
Use `--fresh` to start from the OS image and skip project setup.
Only the selected repository is copied into the ARM environment.

Reuse the same workspace with `-w ID` to keep the ARM64 root, tool caches and ignored build outputs.
Add `--no-sync` to use the existing ARM checkout as-is.
To retrieve a build, use `hotbed workspace download -w ID /work/.hotbed/arm64/REPO/PATH -o DEST`.
Emulated runs disable auto-capture and reject `--sync-back`, explicit base captures, `--bench`, `--kvm` and host execution.
For CI, use `runs-on: hotbed-emulated-arm64` and an explicit checkout step.

## Reading output: output

`hotbed output CMD` (also the `output` MCP tool) reads a command's output, live or ended, as its
terminal shows it: progress bars and redraws collapsed to their last state, colors gone (`--raw`
for it as written). Every answer is bounded (`--max`, default 200 lines), numbers its lines, and
says what it left out and how to get it; it ends with the command's state and the line to read on
`--after`:

- A run given a filter (`hotbed run --grep …`) reads filtered by it, its footer naming it
  (`[filter: … (the run's; --unfiltered for all)]`); `--unfiltered` (or `--raw`, as written) reads
  all of it, and any of
  `--grep`, `--exclude`, `-C`, `--head`, `--tail` filters it your way instead of the run's.
- `--kept N` / `--kept all`: what `hotbed-keep` kept of the commands inside the run, whole, instead
  of the run's own output; the footer of a run that kept any names those that failed.
- `--grep PATTERN -C 3` (RE2, repeatable: any of them; `-i` to ignore case): the matching lines with
  context; `--exclude PATTERN` (repeatable) drops lines; `--head N` / `--tail N` take the first or
  last N matches.
- `--tail N`, `--head N`, `--from N --to M`: lines by place (the default is its last lines).
- `--after N`: only what came after line N (each answer's `next --after N`).
- `--until PATTERN --timeout 600`: first wait for a line matching it (or the command's end), then
  answer, the matching lines marked: a test's result, a server's "listening".
- `--wait 30m`: first wait for it to end, that long at most (`--wait` alone: 60s). One call waits
  it all out: never loop over short ones.
- `--since-sync`: what it wrote since its workspace last synced (a dev server after your edit).

`hotbed detach CMD` lets an attached command run on with no one waiting (as `run` does after
`--wait`); `hotbed send CMD TEXT` types into one run with `--tty` (a newline follows unless
`--no-newline`). The cockpit's command page shows the output as lines and, for one in a
terminal, the terminal itself; for a run given a filter it opens on **Filtered** (what the filter
shows, the filter named), beside **All lines**.

## Getting files out: pull & workspace download

For repo edits and generated files, prefer `hotbed run --sync-back -- CMD` or `hotbed pull [PATHS...]`
(which diff against the synced `HEAD`, preserve relative paths, apply deletions, skip gitignored
artifacts, and protect local edits).

`hotbed workspace download PATH... [-o DIR|FILE]` copies arbitrary files and directories out of the
session's workspace (`-w ID` for another, `--node` when it has several; defaults to the most recently
active workspace when a session has more than one) into `DIR` (default `.`, made if missing) — or
directly to `-o FILE` when downloading a single file. Inside a checkout, repo-relative paths
(`src/foo.ts`) resolve automatically under `/work/<repo>/`, or pass `<repo>/...` or an absolute path
(`/var/log/app.log`). It streams with zstd compression and verified resume, so any size works
(gigabytes), byte for byte, with permission bits, modification times and symlinks (copied as links,
never followed); special files (sockets, devices, FIFOs) are left out and named. It prints what it
wrote (`--json`: files, dirs, symlinks, bytes). A command's `/tmp` is its own and gone once it ends:
write what you want to keep below `/work`.

**Never** fetch files by printing them from a run (`hotbed run -- bash -c 'tar c DIR | base64' |
base64 -d | tar x`): a run's output is for reading, and is cut at `--max-output`.

## Writing files & workspace snapshots

- `hotbed workspace put PATH [--text STR | --file LOCAL | --stdin] [--mode 0644] [--mkdir] [--append]`
  writes or appends text or binary bytes directly into a live workspace (relative paths resolve
  under `/work`, or give an absolute path). Large files stream in chunks. An interruption can
  leave a partial file. Repeat a replacement from the start. Check the destination size before
  retrying an append to avoid duplicating bytes.
- `hotbed workspace rm PATH [-r] [-f]` deletes a file or directory (`-r`) in a live workspace (`-f`
  succeeds if missing).
- `hotbed workspace snapshot [--name LABEL] [--stop-commands] [--release]` quiesces the workspace,
  copies what its disk changed into a durable CladeFS snapshot that survives `workspace release` and
  `session end`, and either releases the workspace (`--release`) or swaps it
  onto a fresh ephemeral child cell. Fork a new workspace from any snapshot with
  `hotbed run --from-snapshot SNAP_ID`.
- `hotbed workspace snapshots [-p PROJECT] [-w ID] [--all]`, `hotbed workspace snapshot-show ID`,
  and `hotbed workspace snapshot-rm ID` list, inspect, and delete durable workspace snapshots.
- `hotbed workspace migrate [WS_ID] [--to NODE]` live-migrates a workspace — including its running
  VM, live jobs, and sandboxes — from its current node to another compatible node (or lets the
  controller pick when `--to` is omitted). The target copies it straight from its node, which needs
  a peer address (`cladefs_peer_addr`) for that.
- `hotbed node drain NODE [--to TARGET] [--reason TEXT] [--no-cordon]` cordons any node (bare-metal
  or cloud) so no new work is placed on it and live-migrates all active workspaces off it;
  `hotbed node uncordon NODE` re-enables placement on it; `hotbed node stop-work NODE [--comment TEXT] [--cordon]`
  cancels all active commands on a node immediately (and optionally cordons it). `hotbed cloud destroy HOST` automatically
  drains and live-migrates active workspaces before deleting the server (pass `--force` to destroy
  immediately without migrating).

## Time limits

A command that hangs (a deadlocked test) must not hold you, or the node, for hours:

- **Soft limit** (`--soft-limit`, default **10m** for attached `run`): once the command has run
  that long without ending, it is **paused**: frozen, its memory pushed to swap. `run` returns,
  exiting 124, and says on stderr how to go on. The limit counts from its start and again from
  each time you start waiting on it: `hotbed logs -f CMD` resumes it and gives it another soft
  limit, exiting with its status if it ends meanwhile. Look at its output first
  (`hotbed logs -n 50 CMD`): if it is stuck, `hotbed stop CMD`.
- **Hard limit** (`--hard-limit`, default **2h** for attached `run`): that long after it started,
  paused or not, it is stopped (cancelled).
- `0` turns either off, but a soft limit always comes with a hard one (default 2h): a paused command
  no one comes back for must end. `--detach`ed and scheduled commands have no limits unless given;
  a measurement (`--bench`) is never paused, so takes only `--hard-limit`.
- A paused command releases its admission reservation; resumed, it runs at once,
  swapping back in what it must.
- **Idle on much memory**: a running command that holds over a quarter of the node's memory
  (what it holds now, not its `--mem`) while keeping under half a core busy, averaged over 5
  minutes, is stopped (cancelled), whatever its time limits, its diagnostics taken first (`hotbed
  diagnostics CMD`); its reason says so. Steady single-threaded work (a link, a serial test) is
  never idle. Dev servers (`--port`), interactive (`--tty`) commands, measurements and base builds
  are exempt; `--keep-idle` keeps one that rightly holds much memory while idle.
- An attached run waits only `--wait` (5m) before leaving its command running, detached, which
  drops its soft limit: a soft limit pauses a command only while you wait on it. A long build or
  test suite you expect to take 25 minutes: `--detach -d "full test suite" --mem 8G --expect 25m`, then
  `hotbed output CMD --wait 30m` or `hotbed poll`; or wait on it attached with
  `--wait 30m`.

## Stopped, paused or started by hand

The user (from the command's cockpit page) or an agent (from the CLI) can stop or pause a command
with a comment and optional diagnostics (an activity sample and a full Linux inspection). Your
attached `run` or `logs -f` then ends with who did it, their comment, and how to read the
diagnostics:

- **Stopped**: fails with `COMMAND_STOPPED`; if diagnostics were taken, the message names
  `hotbed diagnostics CMD`.
- **Paused**: exits 124 saying `CMD was paused by …`. Unlike a soft-limit pause, waiting on it
  (`hotbed logs -f`) does **not** resume it: it stays paused until resumed (`hotbed resume CMD`, or
  the cockpit). Read the comment and the diagnostics, and answer the user (or use D7 questions)
  before resuming it yourself.

`hotbed diagnostics CMD [--seq N | --after-seq N]` (also available as the `diagnostics` MCP tool)
prints the saved diagnostics from the controller (oldest first: intervention metadata, activity
sample text report, and inspection summary; `--json` for the full structured payload including
`hasMore` and `nextAfterSeq`, and `--seq N` / `--after-seq N` to fetch a specific sequence number
or paginate through large diagnostic sets), live or long after the command ended. You can do the
same from the CLI: `hotbed stop|pause -m COMMENT --diagnose CMD`, and `hotbed resume [-m COMMENT]
CMD` (comments are capped at 2048 bytes).

**Started by hand**: `hotbed start [-m COMMENT] CMD` (or **Start now** on its cockpit page) starts a
queued command at once, past what holds work on its node: memory, CPU and memory pressure, a full
disk. It still waits for its workspace and VM, and for a measurement keeping its volume quiet; a
measurement cannot be started so. It overcommits the node, so start one only when you know it is
small or urgent, never to jump the queue as a habit.

## Container builds (Docker + BuildKit) and Cloudflare deploys

Every Linux VM workspace ships with `docker`, `docker-buildx` (BuildKit), `containerd`, `runc`, `iptables-legacy`, and `uidmap` (`newuidmap`/`newgidmap`). `hotbed-guestd` exposes `/run/docker.sock` (`/var/run/docker.sock`) with **on-demand socket activation**: `containerd` and `dockerd` consume zero RAM or boot time until the first `docker` call, use `overlay2` backed by `/var/lib/docker` on the workspace's CladeFS XFS rootfs (so BuildKit layer caches persist across runs and captured bases), and shut down cleanly before VM poweroff/capture.

Centralized Cloudflare credentials are managed on the controller via `hotbed auth cf login` (OAuth2 Device Flow, auto-refreshing) or `hotbed auth cf set NAME --token-file - --account-id ID` (write-only API token), and listed with `hotbed auth cf ls`. When configured, every workspace VM automatically receives `CLOUDFLARE_API_BASE_URL=http://127.0.0.1:8981/client/v4`, `CLOUDFLARE_API_TOKEN=hotbed-proxied`, and `CLOUDFLARE_ACCOUNT_ID`: requests to `127.0.0.1:8981` stream over virtio-vsock through the worker to the controller's `/cf-api/` proxy (where the real token is injected, so no long-lived Cloudflare credential ever enters the VM), while `cf deploy` container image pushes upload layers directly from the VM to `registry.cloudflare.com` using short-lived registry credentials. Explicit `--env CLOUDFLARE_API_TOKEN=...` overrides bypass the proxy.

## Reporting live progress (`HOTBED_PROGRESS_URL`)

Every command running in Hotbed automatically receives `HOTBED_PROGRESS_URL` in its environment — a zero-credential local loopback HTTP endpoint (`127.0.0.1:8982` inside VMs, bridged over virtio-vsock to the host worker; ephemeral `127.0.0.1:<port>` on host runtime) uniquely scoped to that command so concurrent commands never collide.

**Recommended for long-running commands** (builds, large test suites, data migrations, benchmarks, multi-step scripts): periodically post your current phase and completion percentage (`0`–`100`) so the user and monitoring agents can see live progress in the Cockpit UI (command page, active commands list, session view) as well as in `hotbed ps`, `hotbed session status`, and the `hotbed output` footer.

```sh
# JSON body (Content-Type header optional; best-effort so progress never fails a build)
curl -fsS --max-time 2 "$HOTBED_PROGRESS_URL" \
  -d '{"status":"Linking chrome","percent":92}' >/dev/null 2>&1 || true

# Query or form params for shell loops (done/total automatically computes percent)
curl -fsS --max-time 2 "$HOTBED_PROGRESS_URL" \
  --data-urlencode "status=Running test shard $i/$total" \
  -d "done=$i" -d "total=$total" >/dev/null 2>&1 || true

# One-liner with query parameters
curl -fsS --max-time 2 -X POST "$HOTBED_PROGRESS_URL?status=Warming+cache&percent=15" >/dev/null 2>&1 || true
```

- **Fields:** `status` (string, single-line, capped at 256 chars), `percent` (number `0`–`100`, clamped; optional when updating only `status`), `done` & `total` (optional counts; derives `percent` automatically when `percent` is omitted), and `eta_seconds` (optional integer seconds remaining).
- **Partial updates:** omitting `status` or `percent` preserves the previously reported value; `DELETE "$HOTBED_PROGRESS_URL"` clears progress; `GET "$HOTBED_PROGRESS_URL"` returns the current progress JSON.

## poll

`hotbed poll` (`--json`) returns the session's events, each with its kind's own fields:

```json
{"version":"1","ok":true,"command":"poll","data":{
  "events":[
    {"seq":"12","at":"1795300000000","sessionId":"brave-otter","detail":"",
     "command":{"what":"WHAT_EXITED","commandId":"k3m9x2qa","argv":"cargo nextest run",
                "workspaceId":"q7n2c4ze","state":"COMMAND_STATE_FAILED","exitCode":100}},
    {"seq":"13","at":"1795300004000","sessionId":"brave-otter","detail":"question 4 (Store) answered: SQLite",
     "question":{"what":"WHAT_ANSWERED","question":{"id":4,"state":"QUESTION_STATE_ANSWERED","answer":{"picked":["SQLite"]}}}},
    {"seq":"14","at":"1795300009000","sessionId":"brave-otter","detail":"review 7 (Retry on lost leases) is done: One race.",
     "review":{"what":"WHAT_FINISHED","reviewId":7}}],
  "cursor":"14","live":1,"ended":false}}
```

Each event is one of:

- `command`: `what` is `ADMITTED`, `PARKED`, `THAWED`, `PAUSED`, `RESUMED`, `ISOLATION_LOST`,
  `EXITED` (with `exitCode`) or `CANCELLED`.
- `workspace`: `READY` or `FAILED`.
- `question`: `ANSWERED` or `DISMISSED`, with the question as it is now; act on it, then
  `hotbed question ack ID`.
- `review`: `FINISHED`, `FAILED` or `RESPONDED`; `hotbed review show ID` has the rest.

`detail` says what happened in a line. `live` counts commands not yet ended. An empty `events`
after two minutes means nothing happened yet. `ended: true` means the session is over
(`endReason` says why).

## Output

Commands print concise plain text by default (formatted via Go templates declared on each RPC).
Pass `--json` for one JSON envelope on stdout, or `--jq EXPR` to filter the response JSON directly:

```json
{"version":"1","ok":false,"command":"run","error":{"code":"REPO_UNREACHABLE","message":"...","suggestion":"check the repo's URL (hotbed repo ls) and that this node can reach it; retry once it can","retryable":true}}
```

Act on `error.code`, never the message. `retryable: true` means the same command can succeed later
unchanged; otherwise `suggestion` says what to change. Exit status: 0 ok, 1 error, 2 bad arguments,
130 interrupted (Ctrl-C). `run` and `logs -f` exit with the command's status (124 when its soft
time limit or someone paused it), and hotbed's own failures go to stderr.

Every session, workspace, command and node in the JSON output carries `cockpitUrl`, its page in the
cockpit (the controller's UI): give it to the user when they want to watch or look into it. A
command's `url` is something else, the dev server it serves.

Generated proto CLI reference: [references/commands.md](references/commands.md) (`hotbed skills get hotbed/references/commands.md`).
Codes and what to do: [references/errors.md](references/errors.md) (`hotbed skills get hotbed/references/errors.md`).
Setting up a cluster: [references/setup.md](references/setup.md) (`hotbed skills get hotbed/references/setup.md`).
Every other command (sessions, projects, nodes, diagnostics, auth, config): [references/other-commands.md](references/other-commands.md) (`hotbed skills get hotbed/references/other-commands.md`).
