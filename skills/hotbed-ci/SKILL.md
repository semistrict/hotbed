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
hotbed ci trigger NAME -p PROJECT [--job JOB_KEY] [--exclude-job JOB_KEY ...] [--ref refs/heads/main]
hotbed ci unregister NAME -p PROJECT
hotbed ci run -p PROJECT -r REPO --workflow .github/workflows/ci.yml [--exclude-job JOB_KEY ...]
hotbed ci ls -p PROJECT
hotbed ci show RUN_ID
hotbed ci log RUN_ID --job-id RUN_ID/test
hotbed ci output RUN_ID --job-id RUN_ID/build
hotbed ci rerun-node RUN_ID --mode single --job-id RUN_ID/test-1 --env GOFLAGS=-v --vm-mem 32G
hotbed ci rerun-node RUN_ID --mode downstream --job build --step-override "1=go test -v ./..."
hotbed ci rerun-node RUN_ID --mode failed
hotbed ci cancel RUN_ID
hotbed ci gc [--dry-run] [--max-age-days 14]
```

- **Registered workflows**: `hotbed ci register` stores a project's GitHub Actions workflow YAML in the controller, extracts `push`/`pull_request`/`schedule`/`workflow_dispatch` triggers, automatically runs `on.schedule` cron entries on the controller alarm loop, and exposes one-click triggers in the Cockpit (`/ci`).

- **Surgical DAG reruns**: `--mode single` reruns only one job or one specific matrix cell (`--job-id`), transparently reusing upstream `needs:` outputs (including large R2-offloaded outputs) and artifacts. `--mode downstream` reruns a node and all transitive downstream dependents. `--mode failed` reruns failed/cancelled nodes and their dependents.
- **Live debugging**: `--keep-on-fail` (default `true`) keeps failed workspaces alive so you can jump straight into the workspace via `hotbed shell -w WS_ID` or inspect live eBPF flamegraphs on the job's command page in the Cockpit (`/ci/RUN_ID`).
- **Object store & expiration**: Ongoing jobs stream live through hotbed's fast command output pipeline; on completion, full logs and large job outputs (>4 KiB) are gzipped and archived to R2 (`_ci/`) with a 14-day TTL and swept automatically by the controller's cron trigger (or on demand with `hotbed ci gc`).
