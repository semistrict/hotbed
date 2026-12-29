---
name: hotbed-setup-steps
description: Make a tool, dependency or pre-build part of every hotbed workspace with a setup step committed in the repo's .hotbed/steps, instead of installing it ad hoc, and inspect or rebuild a project's bases. Use when a command in a workspace lacks something, or a base fails a step.
license: MIT
---

# Missing a tool or dependency? Add a step

Never install things ad hoc in a workspace: the next workspace, and every other agent, would
lack them again. Make it a **setup step** of the repo instead, committed beside its code. By
default, after all setup steps have run, common dev commands (builds, tests, checks, linters,
etc.) should run without downloading or compiling anything:

```sh
hotbed step add 20-playwright -- 'pnpm exec playwright install chromium'
git add .hotbed/steps/20-playwright.sh && git commit -m 'setup: playwright browsers'
```

A repo's steps are the files in its `.hotbed/steps`: one bash script each, `NAME.sh`, run with
`-eo pipefail` in the repo's checkout (`/work/REPO`), in file name order, so a number in front
orders them (`10-toolchain`, `20-deps`, `30-build`). A step is like a database migration: a
base runs it once, and again only when its script changes. A line `# hotbed: every-pull` in it
(`step add --every-pull` writes it) makes a step that must follow the code, such as a build or
an install from a lockfile: it runs again whenever any repo moved. In the project, a step is
named `REPO/NAME`; files in `.hotbed/steps` that are not `NAME.sh` (lowercase letters, digits
and dashes) fail the base, so keep helpers elsewhere in `.hotbed`.

`step add` writes the step to `.hotbed/steps` of the checkout you run it in and syncs the
checkout to your session's workspace, which runs it there, against your code, so you have what
it installs at once. It runs it a second time to check that it is idempotent; a step that fails
either run is taken out of the checkout again. Commit it: every base built from the default
branch after that runs it, so every new workspace starts with it. Writing a step file yourself
works too: your next run syncs it and runs it.

Steps follow the code they set up. Bases read each repo's steps at the commit they check out.
Each sync (every `hotbed run` in a checkout, `hotbed sync`) carries the steps the checkout has,
uncommitted edits included, and the workspace runs those it lacks (new, or whose script changed)
before the run's command: `hotbed run` shows it preparing, and `hotbed ps -e` lists the `setup`
command. So a branch that adds or changes a step has it run in its own workspace, and a run's
command waits for it however long it takes (the setup has a base build's time limit; the
15-minute queue limit does not count that wait). Your work in it stays. If a step fails there,
the workspace stays usable with a note saying so, and neither that script nor the steps after it
run there again until it changes. Steps wait while a command or shell runs in the workspace (the
run says so); the next sync once it is idle runs them. Every-pull steps run again only in bases:
in your workspace, your own commands install and build from what you changed.

## The cluster's config repo

The cluster has a config repo (`hotbed config show`: the organization's `controller.configRepo`,
such as `https://github.com/semistrict/.hotbed`), read at its default branch's head by every base
build:

- `projects/PROJECT/steps/NAME.sh`: steps of a project whose repos cannot hold them (a repo you
  cannot commit to). They run like a repo's, in file name order, but in `/work`, beside every
  checkout of the project (so `cd REPO` first), before the repos' own, named `.hotbed/NAME`.
  Commit and push them there; the next base runs them. Workspaces get them from their base, not
  from syncs.
- `base/image` (one OCI reference, Debian-based, pinned by digest) and `base/provision.sh` (run as
  root after hotbed's own provisioning): the base image every project's bases build from, for what
  every workspace of every project should have. Changing either builds a new base image, and every
  project's next base from nothing on it.

Projects may still have steps of their own from before steps lived in repos (`hotbed step ls`
lists them first; `hotbed step set -p PROJECT` / `step rm` edit them): bases run those first, in
`/work`.

- Install into the workspace, never into `$HOME` or the system, or forks won't have it. Programs go
  in `$HOTBED_BIN` (on PATH). Workspace-wide environment variables (e.g. `FALSIM_KERNEL=/work/kernel`,
  `PATH=/nix/var/nix/profiles/default/bin:$PATH`) go in `$HOTBED_ENV_DIR/NAME.env`
  (`/work/.hotbed/env.d/*.env`, loaded in lexical order, or `/work/.hotbed/env`): write simple
  `KEY=VALUE` lines there (`mkdir -p "$HOTBED_ENV_DIR"`) and every `hotbed run` and `hotbed shell`
  inherits them automatically without repeating `export ...` on every command (caller `--env` flags
  override them). Caches and data go in `$XDG_CACHE_HOME` and `$XDG_DATA_HOME`.
  `CARGO_HOME`, `RUSTUP_HOME`, `GOPATH` and npm's cache already point into the workspace.
  `$HOTBED_MEMORY_BYTES` carries the command's effective memory ceiling in bytes (the VM's RAM or the
  host work slice's limit), so memory-heavy build steps (e.g. `CARGO_BUILD_JOBS`) can scale parallelism
  to fit without OOM-killing on smaller nodes.
- Make steps safe to repeat: check before installing, use `mkdir -p` and `--force`. A step that fails
  its second run is refused (`STEP_NOT_IDEMPOTENT`).
- To fix a step, edit its file (or add it again under the same name) and commit. `hotbed step ls`
  (`-p PROJECT` for another project than the session's) shows the project's steps — its own, config
  repo, and repos' `.hotbed/steps` as workers last read them, overlaid with this checkout's when
  inside one — and whether each node's newest base ran each. `hotbed step show NAME` prints its
  script (matching either the short name or `REPO/NAME`). `hotbed project bases [PROJECT] [--node HOST] [--state
  building|warm|stale|failed]` lists every node's bases (newest generation first per node), their
  repo commits, freshen command IDs (for `hotbed logs CMD`), and any failed step. The cockpit's
  Projects page shows them too.
- `hotbed project rebuild PROJECT` has every node build its next base from nothing, for when
  incremental state has gone bad; `hotbed project hosts PROJECT HOST...` limits which nodes keep
  its bases.
- If a step breaks a later base, new workspaces still get the last good base, with a warning
  (`reason`) that names the failed step. Fix the step and the next run retries. A base build
  stopped part way (by hand, by the node, its run gone) is no failed step: the base is left stale
  and unbuilt, and the next run builds it again.
- On Linux VMs, steps run inside the workspace VM as the build user with passwordless `sudo` to root: a step installs OS
  packages with `sudo apt-get install -y PKG`, and they are in every base after it. Commands and
  shells have the same `sudo`. (On macOS `host` runtime workspaces, steps run directly as the host user.)
- In a vm workspace, a command profiles itself without `sudo`: `perf record -g -- CMD` (kernel
  stacks included) and `perf report` work as the workspace user, since the guest boots with
  `kernel.perf_event_paranoid=-1` and `kptr_restrict=0`.
