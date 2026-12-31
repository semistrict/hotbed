---
name: hotbed-ci
description: Run GitHub-compatible CI workflow DAGs on hotbed copy-on-write workspaces, surgically rerun individual DAG nodes or matrix cells with live overrides, stream live/R2 logs, and sweep expired R2 CI outputs. Use when running or debugging CI workflows in hotbed.
license: MIT
---

# Hotbed CI Workflows

Run `.github/workflows/*.yml` DAGs directly on hotbed's pre-built copy-on-write workspaces, with fast live log streaming, R2 object-store archival (with TTL expiration) for completed logs and large job outputs, eBPF profiling, and surgical DAG node reruns without GitHub Actions' limitations.

Use `runs-on: hotbed-emulated-arm64` for Linux ARM64 builds and functional tests on amd64 VMs.
The job starts in a clean Debian ARM64 userspace under QEMU with a separate Actions cache, so include `actions/checkout` and the setup steps your project needs.
Both `runner.arch` and `RUNNER_ARCH` report `ARM64`.
Use a native label such as `ubuntu-24.04-arm` for hardware or kernel tests and benchmarks.
Native labels never opt into emulation.

```yaml
jobs:
  arm-test:
    runs-on: hotbed-emulated-arm64
    steps:
      - uses: actions/checkout@v4
      - run: go test ./...
```

After placement, a CI command can wait up to one hour for worker capacity. The job’s `timeout-minutes` applies to execution.

To request a specific VM size, set `env: { HOTBED_VM_MEMORY: "56G", HOTBED_VM_CPUS: "16" }` (either or both) directly on a Linux job alongside `runs-on: ubuntu-24.04`. Use literal positive whole MiB (`512M`) or GiB (`56G`) for memory, and a positive integer (`1`–`256`) for vCPUs. Workflow-wide and step env do not control placement. A rerun's `--vm-mem` / `--vm-cpus` takes precedence. When `HOTBED_VM_CPUS` is omitted, scheduled workflows and multi-job/matrix fan-outs default to at most 16 vCPUs on larger hosts so parallel shards do not oversubscribe a node.

```sh
hotbed ci register NAME -p PROJECT -r REPO --workflow .github/workflows/ci.yml [--exclude-job JOB_KEY ...]
hotbed ci workflows -p PROJECT
hotbed ci trigger NAME -p PROJECT [--job JOB_KEY] [--exclude-job JOB_KEY ...] [--input KEY=VALUE ...] [--ref refs/heads/main] [--sha SHA] [--fresh]
hotbed ci unregister NAME -p PROJECT
hotbed ci run -p PROJECT -r REPO --workflow .github/workflows/ci.yml [--exclude-job JOB_KEY ...] [--input KEY=VALUE ...] [--fresh]
hotbed ci ls -p PROJECT [--sha SHA]
hotbed ci show RUN_ID
hotbed ci log RUN_ID --job-id RUN_ID/test [--tail 100]
hotbed ci output RUN_ID --job-id RUN_ID/build
hotbed ci artifacts RUN_ID
hotbed ci download RUN_ID NAME [-o DIR] [--list] [--file PATH] [--raw]
hotbed ci rerun-node RUN_ID --mode single --job-id RUN_ID/test-1 --env GOFLAGS=-v --vm-mem 32G
hotbed ci rerun-node RUN_ID --mode downstream --job build --step-override "1=go test -v ./..."
hotbed ci rerun-node RUN_ID --mode failed
hotbed ci covers -- CMD...    # the CI jobs that run CMD anyway, step for step
hotbed ci skip [--all | --job SELECTOR ...] --reason "why unnecessary" [--workflow NAME] [--sha SHA] [--run RUN_ID]
hotbed ci skips -p PROJECT [--sha SHA]
hotbed ci unskip SKIP_ID
hotbed ci cancel RUN_ID
hotbed ci gc [--dry-run] [--max-age-days 14]
hotbed ci webhook add -p PROJECT [--github-repo OWNER/REPO] [--install] [--report-mode auto|status|check_run|none] [--app-id ID --installation-id ID --app-private-key-file app.pem] [--allow-fork-prs]
hotbed ci webhook ls -p PROJECT [--all]
hotbed ci webhook show WEBHOOK_ID
hotbed ci webhook update WEBHOOK_ID [--active=false] [--allow-fork-prs=true] [--report-mode status|check_run|auto|none] [--rotate-secret]
hotbed ci webhook rm WEBHOOK_ID [--uninstall]
```

- **Let CI run its own checks.** Before a PR or a push, never run by hand (`hotbed run`) what the repo's CI runs anyway on that commit (`hotbed ci workflows`; read the workflow's steps and the scripts they call): push and let CI run it, where it gets PR priority and its results are kept and reused. A run by hand queues behind CI's jobs for the same room, then repeats them. For CI's result before pushing, `hotbed ci trigger NAME --job KEY --event pull_request` from a clean commit runs CI's own job; its pass is reused when the push's run reaches the same tree, unless the job reads run context such as `github.sha`. Keep `hotbed run` for what CI does not run: one failing test, a seed loop, a measurement, a step under a debugger.
  - `hotbed run` refuses (`CI_RUNS_THIS`) a command that is, word for word, one or more whole `run:` steps of a job a webhook runs before the change lands (on any pull request, or a push to any branch, as both its registration and the checkout's copy say; a push to main alone, or a pull request filtered by base branch, does not count), as the checkout's workflow files have it, naming the job; `hotbed ci covers -- CMD` asks the same. It matches only what certainly runs (workflows in `.github/workflows`, no `if:` reading needs outputs or refs, nothing downstream of a job that may be skipped, no dynamic matrix, no noexec shell) and nothing narrower than a step, so a check that a step's script runs inside (`scripts/test.sh` running clippy) is yours to recognise. Pass `--allow-ci-step` when your run must differ from CI's.
  - A run by hand never counts as a job's attempt: it shares neither the job's checkout, env nor image (`dead-ends/manual-run-as-ci-attempt.md`).
- **PR priority**. Ready pull request checks get the next slot ahead of scheduled jobs targeting the same CPU architecture, even while retrying placement. An unspecified architecture competes with any architecture. Jobs already running keep their workers. Scheduled jobs can start once the competing checks have workers or no longer need them.
- **Registered workflows**: `hotbed ci register` stores a project's GitHub Actions workflow YAML in the controller, extracts `push`/`pull_request`/`schedule`/`workflow_dispatch` triggers, automatically runs `on.schedule` cron entries on the controller alarm loop, and exposes one-click triggers in the Cockpit (`/ci`).
- **GitHub webhooks & PR checkmarks**: `hotbed ci webhook add --install` creates an HMAC-SHA256-authenticated `/webhooks/github/{org}/{id}` endpoint and installs it on GitHub via stored `hotbed auth` credentials. Incoming `push` (matching `pushBranches`/`pushTags` globs), `pull_request` (`opened`/`synchronize`/`reopened` by default, with `types` selecting a subset or explicitly including `ready_for_review`, cancelling superseded in-progress PR runs and blocking untrusted fork PRs unless `--allow-fork-prs` is set), and `check_run` (`rerequested`) events trigger matching registered workflows (fetching the workflow YAML at the commit SHA when present). Checkmarks and Cockpit deep links are reported back to GitHub automatically via Commit Statuses (using `hotbed auth` credentials) or via the Checks API with inline annotations when GitHub App credentials (`--app-id`, `--installation-id`, `--app-private-key-file`) are configured.

- **A thread per failure**: `hotbed on-failure add NAME --workflow WORKFLOW -p PROJECT` starts a T3 Code thread whenever a registered workflow's scheduled run fails (`hotbed skills get hotbed-schedules`).
- **PR failure alerts**: Keep `hotbed daemon` running and link the PR to your T3 Code thread. The daemon checks the exact host, repository and PR number for threads with a Hotbed session in the project, including sessions that ended during CI or within five minutes before the run. No PR watch is required. The first failed job opens a 30-second window per thread. Further failures join the same message without extending it. The message links to the failed jobs and includes up to 16 KiB total with errors and log tails when available. Check the reported commit against the current PR head before acting. Alerts skip settled or archived threads and wait while a human answer is pending.

- **Automatic branch batching**. Matching checks on clean commits wait at least five seconds for the next dispatch. Hotbed can test up to eight queued branches in one detached Git checkout. It merges pinned heads in the workspace only. Same-repository PRs share a pinned base commit. For generated test matrices, stacked PRs can join when their pinned base is another member’s head. The checkout includes every pinned base and head. Pushes, PRs and manual runs form separate groups. Unpushed commits use their uploaded bundles.
- Each branch keeps its run ID and GitHub checks. Inspect `jobs[].mergeGroup` in `hotbed ci show RUN_ID --json` for the members and tested SHA. Each job can read the shared log. A checkout conflict can retry the compatible PRs together once. The conflicting branch and any branches missing their pinned base run separately. A failed check, missing result or changed membership sends the remaining checks through individually. A group pass covers the combination and never seeds a cache entry for a branch alone.
- Batching applies to matching, independent jobs and static matrix cells that start with a default `actions/checkout` and use shell steps or supported setup actions. A same-repository webhook PR can also batch a generated matrix cell after its prerequisites pass, if it has no downstream jobs, its runner and matrix values match, and its steps do not consume upstream outputs. Local setup actions and submodules are supported there. A `${{ github.sha }}` build stamp resolves to the merged commit. Outputs, deployment environments, custom checkout refs and other explicit GitHub context keep jobs separate. Use `--fresh` for an exact single-branch test or commands with side effects. Scheduled runs, forks, retries and `--keep-workspace` runs also skip batching.

- **Bazel build cache**. Clean same-repository PR checks in disposable Ubuntu VMs share Bazel actions across branches on the same worker. Bazel keys each action by its own inputs, so unrelated edits can reuse compiled dependencies. Each worker stores up to 48 GiB or 10% of its disk, whichever is smaller, and evicts old entries under disk pressure. Existing user `.bazelrc` files take precedence. Look for `worker Bazel action cache enabled` and Bazel’s remote cache hit count in the job log. Forks, retries, kept workspaces, pushes and `--fresh` skip the worker cache. Workflow `actions/cache` archives are separate.
- **Skipping unnecessary CI jobs (actively use on PR submit & rebase)**: Do not waste CI capacity running jobs that obviously do not need to run — e.g. docs/comments/non-code-only edits, a rebase or merge whose conflict resolution was trivial after CI already passed on the pre-rebase commit, or code changes that clearly cannot affect a job or test suite. After committing (ideally before `git push` / opening the PR, or mid-run), call `hotbed ci skip --all --reason "..."` or `hotbed ci skip --job SELECTOR --reason "..."` (repeatable; matches job keys, exact job IDs, matrix display names, or `*`/`?` globs such as `"test (*linux*)"`).
  - From a clean checkout, `hotbed ci skip` automatically binds to both `HEAD` commit SHA and `HEAD^{tree}` (refusing a dirty tree so a skip never binds to the wrong commit). Matching jobs in already-running workflows are stopped and marked `skipped` immediately, and future runs or dynamic matrix expansions for that commit/tree skip them in 0ms and report `skipped` (with the reason) to GitHub — satisfying required checks without booting a VM.
  - Safety: skips are scoped to that exact commit/tree, never carry over once tracked files change, never seed source-based reuse (`ci_attempts`), and are bypassed by `--fresh`, `hotbed ci rerun-node`, GitHub's Check Run Re-run button, or `hotbed ci unskip ID`. Inspect active rules with `hotbed ci skips`.
- **Source-based reuse**: Each job or matrix cell has an execution history scoped to its project, repository, Git tree and what the job executes and consumes: its YAML, matrix values and runner, and the `needs:` results and outputs it takes. It is looked up once the jobs it needs have completed, so a job behind one that must run every time (a `changes` job that reads the PR base) is still reused when that one says the same. A squash merge, amend or rebase with identical tracked files can reuse the latest eligible pass. A pull request behind its base tests head merged into base, a tree of its own, and shares passes only with runs of that same pair. Changing any tracked file, including tests or configuration, changes the tree. `hotbed ci show RUN_ID --json` shows the commit and `treeSha`. GitHub checks still target the requested commit. Without a known tree, reuse is limited to the exact commit.
- Run `hotbed ci trigger NAME` from a clean checkout before pushing. The CLI bundles unpushed commits. Dirty runs, custom environments, step overrides and schedules do not seed reusable results. A job that reads GitHub context (`github.*`, `$GITHUB_SHA`, `$GITHUB_RUN_ID`) runs every time, as does one that takes an output that changed, or uploads or downloads an artifact; workflow-level `env:` counts as read by every job, so set `${{ github.sha }}` on the jobs that need it alone. An action's own YAML counts too: the runner reads it as the job runs, and an action that is a program rather than steps is taken to read the run. A script that reads such a variable by itself is invisible: name it in the job's YAML. A job with random seeds is reused like any other: derive the seed from `${{ github.run_id }}` to run it every time. Use `--fresh` for commands that inspect history indirectly, depend on external state or have side effects.
- **Surgical & mid-run DAG reruns**: `--mode single` reruns only one job or one specific matrix cell (`--job-id`), transparently reusing upstream `needs:` outputs (including large R2-offloaded outputs) and artifacts. `--mode downstream` reruns a node and all transitive downstream dependents. `--mode failed` reruns only completed failed/cancelled nodes (and completed downstream dependents) without disturbing sibling jobs or matrix cells that are still running or queued; explicitly rerunning an in-flight job cleanly stops its previous command/workspace before re-queueing.
- **Live debugging**: `--keep-on-fail` (default `true`) keeps failed workspaces alive so you can jump straight into the workspace via `hotbed shell -w WS_ID` or inspect live eBPF flamegraphs on the job's command page in the Cockpit (`/ci/RUN_ID`).
- **Object store & expiration**: Ongoing jobs stream live through hotbed's fast command output pipeline; on completion, full logs and large job outputs (>4 KiB) are gzipped and archived to R2 (`_ci/`) with a 14-day TTL and swept automatically by the controller's cron trigger (or on demand with `hotbed ci gc`).
