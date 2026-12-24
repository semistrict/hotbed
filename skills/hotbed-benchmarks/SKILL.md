---
name: hotbed-benchmarks
description: Record, inspect, filter, and compare structured benchmark and profiling runs in Hotbed with full session and git repository provenance, freeform description/expectations/interpretation, and cladefs profiles/runs/*.json compatibility. Use when recording benchmark measurements, comparing before/after runs, or reviewing performance history.
license: MIT
---

# Benchmarks: recording, viewing, and comparing performance runs

Hotbed stores structured benchmark and profiling runs per project with automatic **full session**
(session ID, agent, exact model, subagent, user, T3 Code thread, schedule, workspaces, commands)
and **full git repository** provenance (remote, branch, commit SHA/subject/author/tree, merge-base,
ahead/behind, `git describe`, dirty files, `diff --stat`, PR, board task), plus freeform Markdown
sections for **description**, **expectations**, and **result interpretation**.

Benchmarks are **recorded and edited from the CLI (or MCP)** and **viewed and compared in both
the CLI and the view-only Cockpit UI (`/benchmarks`)**.

## Recording a benchmark run

### From structured JSON (Hotbed format or cladefs `profiles/runs/*.json`)

`hotbed bench record` accepts either Hotbed's native `BenchmarkData` JSON or a cladefs/fxdax
`profiles/runs/*.json` (schema v1/v2) file verbatim on `--file` or stdin, and lets CLI flags
supplement or override fields (including freeform Markdown via `--description`, `--expectations`,
`--interpretation`, `--notes`, or their `*-file` counterparts):

```sh
hotbed bench record --file profiles/runs/2026-12-19-sqlite-direct-vs-vm-xfs-dax.json \
  --description "Comparing direct libsqlite_cladefs_ext.so on BlockImage vs Firecracker XFS DAX." \
  --expectations "Direct path should beat VM path by >2x on commit latency and stay under 50us p50." \
  --interpretation "Direct path hit 41us p50 (3.1x faster than VM) with 12% sample spread." \
  --baseline 2026-12-18-sqlite-direct-vs-vm-xfs-dax \
  --command-id cmd-abc123
```

### Quick inline recording without JSON

For simple measurements, pass `--metric "NAME=VALUE UNIT [lower|higher|info]"` directly:

```sh
hotbed bench record \
  --title "WAL commit throughput after batching" \
  --kind microbench \
  --suite wal-bench --case daemon/commit \
  --metric "throughput=24617 ops/s higher" \
  --metric "latency_p50=41 us lower" \
  --metric "latency_p99=69 us lower" \
  --host ubu1 --isolated --build-config "bazel --config=release" \
  --tag wal --tag fsync \
  --description "Single-cell 4 KiB durable commits on ubu1 isolated CPUs." \
  --expectations "Expect >= 20,000 ops/s and p99 < 100 us." \
  --interpretation "Met both targets with headroom; ready to land."
```

## Flexible schema for cladefs and profiling workloads

Each case under `cases[]` supports:

- `suite`, `name`, optional `description`, and key/value `parameters` (JSON object or array)
- `metrics[]`: `name`, `value` (auto-computed as median if omitted when `samples` is given), `unit`
  (any canonical unit: `ns`, `us`, `ms`, `s`, `ops/s`, `rows/s`, `MiB/s`, `GiB/s`, `B`, `KiB`,
  `MiB`, `GiB`, `B/op`, `allocs/op`, `ratio`, `count`, `%`, etc.), `direction` (`lower_is_better`,
  `higher_is_better`, `informational`), optional `samples[]`, `summary_stat`, and structured
  `expected` (`min`, `max`, `target`, `gate_abs`, `gate_pct`, `passed`, `note`)
- `breakdown[]`: per-phase latency (`phase`, `mean_us`, optional `p50_us`, `p99_us`, `max_us`, `share_pct`)
- `hotspots[]`: profiler symbols (`symbol`, `self_pct`, optional `inclusive_pct`, `samples`, `metric`)
- `histograms[]`: latency/bpftrace/ftrace bucket distributions (`name`, `unit`, `buckets[{le, label, count}]`)
- `series[]`: time series, density ramps, or memory-growth curves (`name`, `x_label`, `x_unit`, `y_label`, `y_unit`, `points[{x, y, label}]`)
- `counters[]`: hardware PMU, lock-contention, or custom counters (`name`, `value`, `unit`)
- `extra_json` (on run, environment, case, or metric): arbitrary JSON object for future payloads;
  unknown JSON keys are automatically preserved in `extra_json`.

## Viewing, comparing, editing, and deleting runs

```sh
hotbed bench ls                              # project's runs, newest first (--all-projects for all)
hotbed bench ls --suite guest-bench --host ubu1 --isolated -q pgbench
hotbed bench show 42                         # inspect by numeric ID (#42 / 42) or slug
hotbed bench show 2026-12-19-sqlite-direct-vs-vm-xfs-dax --json
hotbed bench compare 41 42                   # side-by-side deltas, speedups, sample spreads & verdicts
hotbed bench compare baseline-slug cand-slug --suite sqlite-xfs-dax-disk
hotbed bench edit 42 --interpretation-file analysis.md --tag verified
hotbed bench rm 42                           # delete a bad or accidental run
```
