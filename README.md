# hotbed

> [!CAUTION]
> ## WARNING: ALPHA SOFTWARE — TRUSTED CODE ONLY
>
> 1. **This is ALPHA software.** Hotbed is under active development and makes breaking changes without notice.
> 2. **ONLY run it for your own trusted code on machines you exclusively control.**
>    - Linux workspaces run inside Firecracker microVMs, while macOS host-runtime workspaces run directly on the Mac with **no VM boundary** from the host. Treat neither as a hardened multi-tenant sandbox for untrusted code.
>    - Workers listen on no network address. They connect outbound over authenticated HTTPS/WSS tunnels to the Cloudflare Worker controller, which checks a Bouncer sign-in or an org-scoped token on every call.
>    - **Never** run it on shared networks, multi-user machines, or for untrusted code.

Run AI coding agents' builds, tests, CI workflows, and dev servers on a fleet of Linux and macOS machines in instant copy-on-write workspaces forked from already-built project bases.

## What it does

- **[Leased Linux sandboxes](docs/sandboxes.md)** let an authorized service request an isolated VM from an approved image, run commands, proxy HTTP and WebSockets, and move its ephemeral disk across compatible workers.

- **Copy-on-write workspaces & shared warm bases:** Workspaces run on CladeFS copy-on-write disks forked from warm project bases (repos checked out at `/work/<repo>`, built by `.hotbed/steps/*.sh`, with shared `ccache`/`sccache` caches). Bases auto-capture to R2 and replicate across nodes; workspaces also support durable snapshots (`hotbed workspace snapshot`), manual base promotion (`hotbed workspace capture`), and live VM migration (`hotbed workspace migrate`).
- **Load-aware placement & fleet management:** The controller places runs across self-hosted Linux (`amd64`/`arm64`, Firecracker microVMs), macOS workers (`hotbed daemon`), and on-demand bare-metal cloud workers (`hotbed cloud`). Local checkout edits sync incrementally (`hotbed run`, `hotbed sync`), with interactive SSH (`hotbed shell`), dev-server HTTP/WS proxying, live output streaming/filtering (`hotbed output`), and Linux debugging/profiling (`inspect`, `sample`, `trace`, continuous eBPF `profile`).
- **GitHub-compatible CI & schedules:** Run workflow DAGs on CoW workspaces with Git-tree pass reuse, surgical node/matrix reruns, artifact uploads/downloads (`hotbed ci`), and cron-scheduled commands (`hotbed schedule`).
- **Agent coordination & human-in-the-loop:** Project message board & leased DAG task queue (`hotbed board`), async user questions (`hotbed question`), exact-commit code reviews (`hotbed review`), cross-session memories (`hotbed memory`), Agent Skills registry (`hotbed skills`), persistent-identity agents (`hotbed agent`), and MCP server (`hotbed mcp` and controller `/mcp`).

## Quick usage

```sh
hotbed login                           # sign in via Bouncer device login
hotbed session start                   # start/bind a session and list relevant skills & memories
hotbed run -- go test ./...            # sync local edits, place on a node, stream output
hotbed run --emulate arm64 -- cargo test  # run Linux ARM64 tests under QEMU on an amd64 VM
hotbed run --detach -- cargo test      # detach long work and wait with `hotbed poll`
hotbed output CMD --grep FAIL -C 3     # inspect or search full command output
hotbed run -- bash -c 'hotbed-keep make 2>&1 | tail -3; hotbed-keep ./bench.sh 2>&1 | grep round'
                                       # a filter for each command, all of each one's output kept
hotbed output CMD --kept 2             # all the second one wrote
hotbed session end                     # end the session and release its workspaces
```

Run `hotbed --help` for all commands, or `hotbed skills get hotbed` for the agent workflow guide (`hotbed skills install` installs the built-in guides into `~/.claude/skills`).

## Repository layout

- [cmd/hotbed/](cmd/hotbed/) & [internal/](internal/) — Single Go binary for the CLI, Linux worker (`hotbed serve`), and macOS worker/daemon (`hotbed daemon`)
- [cmd/hotbed-guestd/](cmd/hotbed-guestd/) — Guest init and agent running inside Linux Firecracker microVMs
- [proto/hotbed/v1/](proto/hotbed/v1/) — Protobuf / ConnectRPC schema (source of truth for Go, TypeScript, CLI flags, and MCP tool definitions)
- [cf-controller/](cf-controller/) — Cloudflare Worker controller backed by SQLite Durable Objects (`ControllerDO`, `WorkerDO`, `WorkerTunnelDO`, `CommandDO`, `TenantRegistryDO`), R2 build/artifact storage, and CladeFS bucket GC — see [cf-controller/README.md](cf-controller/README.md)
- [ui/](ui/) — React + Vite web cockpit served by the controller
- [mobile/](mobile/) & [packages/core/](packages/core/) — Expo / React Native mobile app and shared `@hotbed/core` client/routing/view-model library — see [mobile/README.md](mobile/README.md)
- [skills/](skills/) — Built-in Agent Skills embedded in the CLI and served over MCP
- [docs/design.md](docs/design.md) — Architecture and design notes

## License

MIT — see [LICENSE](LICENSE).
