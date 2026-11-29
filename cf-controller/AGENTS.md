# The controller (Cloudflare Worker)

- Never share or cache an in-flight Durable Object RPC Promise across requests (module or instance state): workerd throws when one request awaits I/O another request started. Cache resolved values, or call per request, or serialize inside the Durable Object.
- Always call Durable Objects via typed Workers RPC methods rather than `.fetch()` (except WebSocket upgrades, which the Cloudflare Workers runtime requires to return `status: 101` from `fetch()`).
- Store per-command data (profiles, diagnostics, samples, cached output) in each command's own SQLite Durable Object (`CommandDO`, `env.COMMAND`), never in `ControllerDO`.
- Store per-worker high-volume data (streamed worker slog logs, 5s telemetry samples, per-worker feed events) in each worker's own org-scoped SQLite Durable Object (`WorkerDO`, `env.WORKER`, named `worker:<clusterId>:<nodeId>`), never in `ControllerDO`.
- The controller runs cladefs's bucket collector itself (`src/collector.ts`), from a cladefs release vendored in `vendor/cladefs-gc` (`scripts/update-cladefs-gc.sh TAG`; never edit it by hand). The collector must read the newest bucket layout any node writes: when the fleet moves to a newer cladefs (the Macs' machined, `internal/macworker/pinned.go`; Linux nodes' cladefsd, the controller config's `cladefsd`), vendor that release's collector in the same change.
