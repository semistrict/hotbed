---
name: hotbed-ci
description: Run GitHub-compatible CI workflow DAGs on hotbed copy-on-write workspaces, surgically rerun individual DAG nodes or matrix cells with live overrides, stream live/R2 logs, and sweep expired R2 CI outputs. Use when running or debugging CI workflows in hotbed.
license: MIT
---

# Hotbed CI Workflows

Run `.github/workflows/*.yml` DAGs directly on hotbed's pre-built copy-on-write workspaces, with fast live log streaming, R2 object-store archival (with TTL expiration) for completed logs and large job outputs, eBPF profiling, and surgical DAG node reruns without GitHub Actions' limitations.

```sh
hotbed ci register NAME -p PROJECT -r REPO --workflow .github/workflows/ci.yml [--exclude-job JOB_KEY ...]
hotbed ci workflows -p PROJECT
hotbed ci trigger NAME -p PROJECT [--job JOB_KEY] [--exclude-job JOB_KEY ...] [--ref refs/heads/main] [--sha SHA] [--fresh]
hotbed ci unregister NAME -p PROJECT
hotbed ci run -p PROJECT -r REPO --workflow .github/workflows/ci.yml [--exclude-job JOB_KEY ...] [--fresh]
hotbed ci ls -p PROJECT [--sha SHA]
hotbed ci show RUN_ID
hotbed ci log RUN_ID --job-id RUN_ID/test
hotbed ci output RUN_ID --job-id RUN_ID/build
hotbed ci rerun-node RUN_ID --mode single --job-id RUN_ID/test-1 --env GOFLAGS=-v --vm-mem 32G
hotbed ci rerun-node RUN_ID --mode downstream --job build --step-override "1=go test -v ./..."
hotbed ci rerun-node RUN_ID --mode failed
hotbed ci cancel RUN_ID
hotbed ci gc [--dry-run] [--max-age-days 14]
hotbed ci webhook add -p PROJECT [--github-repo OWNER/REPO] [--install] [--report-mode auto|status|check_run|none] [--app-id ID --installation-id ID --app-private-key-file app.pem] [--allow-fork-prs]
hotbed ci webhook ls -p PROJECT [--all]
hotbed ci webhook show WEBHOOK_ID
hotbed ci webhook update WEBHOOK_ID [--active=false] [--allow-fork-prs=true] [--report-mode status|check_run|auto|none] [--rotate-secret]
hotbed ci webhook rm WEBHOOK_ID [--uninstall]
```

- **Registered workflows**: `hotbed ci register` stores a project's GitHub Actions workflow YAML in the controller, extracts `push`/`pull_request`/`schedule`/`workflow_dispatch` triggers, automatically runs `on.schedule` cron entries on the controller alarm loop, and exposes one-click triggers in the Cockpit (`/ci`).
- **GitHub webhooks & PR checkmarks**: `hotbed ci webhook add --install` creates an HMAC-SHA256-authenticated `/webhooks/github/{org}/{id}` endpoint and installs it on GitHub via stored `hotbed auth` credentials. Incoming `push` (matching `pushBranches`/`pushTags` globs), `pull_request` (`opened`/`synchronize`/`reopened`/`ready_for_review`, cancelling superseded in-progress PR runs and blocking untrusted fork PRs unless `--allow-fork-prs` is set), and `check_run` (`rerequested`) events trigger matching registered workflows (fetching the workflow YAML at the commit SHA when present). Checkmarks and Cockpit deep links are reported back to GitHub automatically via Commit Statuses (using `hotbed auth` credentials) or via the Checks API with inline annotations when GitHub App credentials (`--app-id`, `--installation-id`, `--app-private-key-file`) are configured.

- **SHA-keyed CI reuse (pre-PR runs count!)**: Hotbed fingerprints every expanded job/matrix cell with a Merkle-DAG `spec_hash` (workflow `env`/`defaults` + job steps + matrix + upstream `needs:` hashes) and keys passing results by `(project, repo, git SHA, spec_hash)`. Running `hotbed ci trigger NAME` (or `--job KEY`) from a clean local git checkout automatically attaches your `HEAD` SHA—and for unpushed commits, uploads a minimal incremental git bundle so Hotbed can test the commit before you push. When you later push that commit or open a PR, GitHub webhooks automatically adopt an in-flight clean run or reuse every already-passed job (carrying over outputs and R2 artifacts and posting green GitHub checks immediately). Dirty working trees, custom `--env`/`--step-override`, and `schedule` (nightly) runs never pollute the reusable SHA cache; pass `--fresh` to bypass reuse.
- **Surgical & mid-run DAG reruns**: `--mode single` reruns only one job or one specific matrix cell (`--job-id`), transparently reusing upstream `needs:` outputs (including large R2-offloaded outputs) and artifacts. `--mode downstream` reruns a node and all transitive downstream dependents. `--mode failed` reruns only completed failed/cancelled nodes (and completed downstream dependents) without disturbing sibling jobs or matrix cells that are still running or queued; explicitly rerunning an in-flight job cleanly stops its previous command/workspace before re-queueing.
- **Live debugging**: `--keep-on-fail` (default `true`) keeps failed workspaces alive so you can jump straight into the workspace via `hotbed shell -w WS_ID` or inspect live eBPF flamegraphs on the job's command page in the Cockpit (`/ci/RUN_ID`).
- **Object store & expiration**: Ongoing jobs stream live through hotbed's fast command output pipeline; on completion, full logs and large job outputs (>4 KiB) are gzipped and archived to R2 (`_ci/`) with a 14-day TTL and swept automatically by the controller's cron trigger (or on demand with `hotbed ci gc`).
