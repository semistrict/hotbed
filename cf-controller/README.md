# `cf-controller` — Hotbed Controller on Cloudflare Workers + Per-Organization SQLite Durable Objects

This directory is the `hotbed` controller running on **Cloudflare Workers** backed by **one SQLite-backed Durable Object (`ControllerDO`) per organization**.

## Architecture

- **One SQLite Durable Object (`ControllerDO`) per Organization + Drizzle ORM Auto-Migrations:**
  - With sign-in through Bouncer configured (`BOUNCER_ORIGIN_SEED`, `BOUNCER_ORIGIN`), each Bouncer organization (`org_...`) routes to its own isolated SQLite `ControllerDO` (`org:<org_id>`, or `"default"` when `DEFAULT_ORG_ID` matches so an existing single-DO cluster migrates in place). `ORG_ID_ALIASES` (`legacy=current,...`) keeps an organization that moved to a new ID (from WorkOS) on its old `ControllerDO`, with the tokens that name the old ID.
  - Multiple users per organization share that organization's nodes, projects, sessions, questions, memories, reviews, and schedules, while every organization's data, git credentials, and worker tokens stay physically isolated in its own DO SQLite database.
  - Schema is declared with Drizzle ORM in `src/db/schema.ts` and managed with Drizzle Kit (`drizzle.config.ts` with `driver: "durable-sqlite"`).
  - Generated SQL migrations in `drizzle/` are bundled as native Cloudflare Worker Text modules and **auto-run at Durable Object startup** via `await migrate(this.db, migrations)` inside `ctx.blockConcurrencyWhile(...)` before any request or alarm is handled.
  - All controller tables (including `kv_meta`, `worker_tokens`, `join_tokens`, `api_tokens`, `daemon_logs`) live in each org DO's embedded SQLite database.
- **Per-Command SQLite Durable Object (`CommandDO`):** Heavy per-command data (continuous eBPF profiles, intervention diagnostics, kept activity samples, and cached ended command output with per-line timestamps) is stored in its own per-command SQLite Durable Object (`COMMAND` / `cmd:<clusterId>:<commandId>`) rather than the main `ControllerDO`, accessed strictly via typed Cloudflare Workers RPC and self-pruned after 30 days via a DO alarm.
- **Per-Worker Telemetry & Tunnel Durable Objects (`WorkerDO`, `WorkerTunnelDO`):** Each worker's high-volume streamed daemon logs, 5-second heartbeat samples, and cluster feed events live in its own `WorkerDO` (`WORKER` / `worker:<clusterId>:<nodeId>`), while its persistent outbound WebSocket tunnel (`/ws/worker`), workspace HTTP/WS proxy (`/proxy/*`), SSH/port byte pipes (`/ws/pipe`), and client-stream `Sync` terminate on its own `WorkerTunnelDO` (`WORKER_TUNNEL`), keeping `ControllerDO` isolated from data-plane traffic and telemetry volume.
- **Typed Workers RPC across all DOs:** `CommandDO`, `WorkerDO`, and `TenantRegistryDO` have no HTTP `fetch()` handlers; `ControllerDO` serves all internal control calls, `/healthz`, ConnectRPC, admin, and build endpoints via typed Workers RPC methods (`getHealth`, `revokeUserApiTokens`, `checkApiToken`, `handleHttpRequest`), reserving `fetch()` strictly for WebSocket upgrades (`/ws/questions`) as required by the Cloudflare Workers runtime (with worker tunnels terminated on `WorkerTunnelDO`).
- **Global Cladefs Tenant Assignment (`TenantRegistryDO`):** A single global SQLite Durable Object (`TENANT_REGISTRY` / `"global"`) permanently assigns each organization a unique `uint64` cladefs tenant ID (`0` reserved for the existing/default organization so legacy R2 cells continue in place; `1, 2, ...` monotonically for every other org). Each `ControllerDO` caches its assigned tenant ID locally, enforces it on `WorkerConfig` (`vm.tenant_id`) and `shared_bases`, and rejects tenant override attempts via `SetWorkerConfig`.
- **Admin Explorer (SQL Explorer + `hotbed admin` CLI):** Org-scoped read-only SQL & schema inspection endpoints (`/api/admin-agent/*`, Cockpit `/admin-explorer`, CLI `hotbed admin`) for organization admins. Every organization (including the default organization) is strictly isolated to THAT organization's own `ControllerDO`, its own `WorkerDO`s and `CommandDO`s, and its own CladeFS tenant's R2 cells — `TenantRegistryDO` and cross-org objects are never accessible.
- **Full ConnectRPC API parity:** Serves all 17 services defined in `proto/hotbed/v1/hotbed.proto` (`ClusterService`, `SessionService`, `WorkspaceService`, `ScheduleService`, `QuestionService`, `ReviewService`, `GitAuthService`, `CloudflareAuthService`, `IssueService`, `MemoryService`, `SkillService`, `BoardService`, `CloudService`, `CIService`, `AgentService`, `BenchmarkService`, `FailureWatchService`) using `@connectrpc/connect` + `@bufbuild/protobuf` (`protoc-gen-es`), including `hotbed.v1.ErrorInfo` details, `Hotbed-Build` headers, and `(param) = { local: true }` refusal.
- **Persistent Worker WebSocket Tunnel (`/ws/worker` on `WorkerTunnelDO`):** Workers listen on no network address and open an outbound WebSocket to `/ws/worker` (using Cloudflare's WebSocket Hibernation API with `"ping"`/`"pong"` auto-response). `WorkerTunnelDO` multiplexes all unary, server-streaming (`FollowLog`, `WatchWorkspace`), and client-streaming (`Sync`) `WorkspaceService` RPCs as well as `/proxy/*` and `/ws/pipe` (SSH and forwarded ports) down that tunnel — no Tailscale or inbound worker ports are needed.
- **Background Maintenance via DO Alarms:** Replaces Go background goroutines with a Durable Object `alarm()` loop that reaps idle sessions, triggers due cron schedules, settles CI DAGs and scheduled runs, reconciles cloud nodes, refreshes builds, and prunes old telemetry.
- **Fail-Closed Authentication:**
  - **Sign-in with Bouncer (multi-org, multi-user, `src/bouncer.ts`):** the controller is a Bouncer web app. `@bouncer/client` serves `/.well-known/bouncer.json` and the sign-in routes (`/auth/login`, `/auth/callback`, `/auth/logout`, `/auth/session`, `/auth/refresh`, `/auth/switch-org`, `/auth/device/*`), keeps a browser's session in a sealed cookie and gives the CLI (`hotbed login`, device login) the same session as a `bws1.` bearer token. New users wait on Bouncer's waitlist until a `BOUNCER_ADMINS` admin approves them. Users are shown by their Hotbed username: Bouncer gives apps no email addresses. Hotbed's own routes (`src/auth-routes.ts`) are `/auth/me`, `/auth/check`, `/auth/orgs` and `/auth/org/*` (create an organization, list, invite and remove members through Bouncer's management API). Org-scoped tokens: worker join tokens (`hbj_<org_id>.<secret>`), node-bound worker tokens (`hbw_<org_id>.<secret>`, auto-minted on `ClusterService/Join`), and personal API tokens (`hbu_<org_id>.<secret>`).
  - `OWNER_TOKEN` / `JOIN_TOKEN` (single-tenant / dev): Bearer token for `hotbed` CLI (`HOTBED_TOKEN`), and without Bouncer the Cockpit's `/auth/login` (an `HttpOnly` HMAC cookie with same-origin CSRF checks).
  - Optional **Cloudflare Access** JWT verification (`Cf-Access-Jwt-Assertion`) when `CF_ACCESS_AUD` and `CF_ACCESS_TEAM_DOMAIN` are configured.
- **Self-Known Version & R2-Backed Worker Updates (`BUILDS_BUCKET`):** `scripts/release-local.sh` (or CI) stamps `HOTBED_BUILD_NUMBER`, `HOTBED_GIT_COMMIT`, and `HOTBED_BUILD_SHA256SUMS` into the Worker bundle at deploy time and uploads the 5 platform binaries to R2 (`hotbed-builds/builds/<N>/`) before deploying. Workers and CLIs running an older build fetch directly from the Worker's `/builds/{build}/{asset}` (authenticated) or `/builds/public/{build}/{asset}` (edge-served for `/worker-setup.sh`), verify SHA-256, atomically replace their binary, and `execve` themselves (newer workers are never downgraded). Managed system artifacts (such as `cladefs` binaries, Firecracker, and guest kernels) are stored in R2 under `artifacts/cladefs/<tag>/<asset>`, uploaded via `/artifacts/{key}` (single PUT or multipart), and served to workers and macOS daemons via authenticated `GET /artifacts/{key}`.

## HTTP MCP

The same endpoint serves tools, skills (including resources) and events. Tool definitions are
generated from the CLI command descriptors with `go generate ./skills`. Calls use the regular
Connect dispatcher and the caller's organization role. Use `?project=NAME` for project skills
and the default project for `session_start`. Pass the returned session ID to tools that take one.

### Answer events

`POST /mcp` serves the polling extension of MCP 2026-07-28. It uses normal organization
routing and the same read access as `GetQuestion`, including viewers. Worker and join tokens
cannot read questions. No new service or daemon is required. See the
[question guide](../skills/hotbed-questions/SKILL.md#answer-notifications-in-d7) for token
setup, D7 subscription examples and migration from the daemon.

Send JSON-RPC 2.0 as `application/json` with `Mcp-Method`, `Mcp-Protocol-Version: 2026-07-28`
and the matching `params._meta["io.modelcontextprotocol/protocolVersion"]`. Use
`server/discover` for capabilities or `events/list` for the catalog. For `events/poll`, set
`Mcp-Name: question.answered` and include the following parameters alongside `_meta`.

```json
{
	"name": "question.answered",
	"arguments": { "questionId": 123 },
	"maxAgeMs": 300000,
	"maxEvents": 20
}
```

Each recorded answer (including an already decided question) has a stable event ID and UTC
timestamp. The payload carries `questionId`, the decimal `revision` and `answer` with
`picked`, `other` and `notes`. If the encoded answer exceeds 48,000 bytes, `answerOmitted`
is true instead. Read that revision in the history from `hotbed question show 123 --json`.
Edits, dismissals, acknowledgments and reopening generate no answer events.

A null cursor without an age starts at the end. Save the returned cursor after processing
each page and send it in place of `maxAgeMs` on subsequent requests, including after restart.
Cursors are specific to the organization and question. Combining a cursor with a shorter
age window can skip older events and sets `truncated` when it does. Pages contain at most
20 events. Continue immediately while `hasMore`, otherwise wait `nextPollMs`. Deduplicate
retries by `eventId`. The event source is the durable question audit trail. Polling is
read-only and independent of the session event cursor.

## Local Development & Testing

```sh
cd cf-controller
cp .dev.vars.example .dev.vars   # set OWNER_TOKEN / JOIN_TOKEN for local dev
pnpm install
pnpm run db:generate             # regenerate drizzle/ migrations after schema.ts edits
pnpm test                        # runs real workerd integration tests via @cloudflare/vitest-plugin
pnpm run check                   # cf workers types + oxlint + typecheck + format check
pnpm run build                   # cf build
pnpm run dev                     # cf dev (local workerd)
```

## Deploy to Cloudflare

1. Deploy the Worker + SQLite Durable Object with `cf`:
   ```sh
   cd cf-controller
   cf deploy
   ```
2. Configure secrets:
   ```sh
   # Sign-in with Bouncer: the origin key seed is the app's only secret (no Bouncer registration;
   # set BOUNCER_ORIGIN and BOUNCER_ADMINS in cloudflare.config.ts). Generate it once with
   # @bouncer/client's generateOriginKeyPair() and keep it: rotating it signs everyone out.
   cf workers secrets update --worker hotbed-controller --name BOUNCER_ORIGIN_SEED --type secret_text
   # Optional: the organization whose ControllerDO is "default", and legacy=current org ID aliases:
   #   cf workers secrets update --worker hotbed-controller --name DEFAULT_ORG_ID --type secret_text
   #   cf workers secrets update --worker hotbed-controller --name ORG_ID_ALIASES --type secret_text
   # The HMAC key of CI artifact tokens:
   cf workers secrets update --worker hotbed-controller --name CI_ARTIFACT_SECRET --type secret_text
   # Optional legacy/single-tenant secrets:
   cf workers secrets update --worker hotbed-controller --name OWNER_TOKEN --type secret_text
   cf workers secrets update --worker hotbed-controller --name JOIN_TOKEN --type secret_text
   # Optional (for private GitHub release downloads):
   cf workers secrets update --worker hotbed-controller --name GITHUB_TOKEN --type secret_text
   ```
3. (Optional) Enable Cloudflare Access for the Cockpit UI by setting `CF_ACCESS_AUD` and `CF_ACCESS_TEAM_DOMAIN` in `cloudflare.config.ts` and protecting the Worker's custom domain with an Access Application (bypassing `/hotbed.v1.*`, `/ws/worker`, `/builds/*`, `/healthz` for Bearer-authenticated CLI/workers).

## Regenerating Protobuf Bindings

`buf.gen.yaml` at the repo root generates TypeScript bindings directly into `cf-controller/src/gen/hotbed/v1/hotbed_pb.ts` whenever `make proto` / `buf generate` runs.
