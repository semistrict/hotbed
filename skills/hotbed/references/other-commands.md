# Other commands

| Command | Does |
|---|---|
| `hotbed session status [--t3code-thread-id ID]` | Active session state, idle time, workspaces, and commands (`--t3code-thread-id`: look up the live or latest session for a T3 Code thread on the controller) |
| `hotbed session current` | Active session and where it came from (`flag`, `env`, `thread`, `worktree`) |
| `hotbed session ls [--ended] [--all-projects] [--t3code-thread-id ID]` | The project's live sessions (`--ended`, `--all-projects`, `--t3code-thread-id`) |
| `hotbed session search [THREAD_ID] [--t3code-thread-id ID] [--live] [-p PROJECT] [-n N]` | Search persistently across every project (and ended sessions of any age) for sessions associated with a T3 Code thread ID (default: `T3CODE_THREAD_ID`), live ones first then most recently active |
| `hotbed shell [--arch ARCH] [--runtime RT] [--node HOST] [--sync] [--env K=V] [-- CMD...]` | Open an interactive shell (over SSH) in the session's workspace (reuses an existing workspace when it has one; `--sync` pushes local checkout edits first; `--node` is discouraged except when targeting a specific host). Kept in the session's history (`hotbed ps -e`): its command line or the script piped into it (first 16 KiB), when it started and ended, and its exit code, but not its output; `hotbed stop ID` ends it |
| `hotbed project ls` | Projects, their repos, live sessions, schedules, reviews and questions |
| `hotbed project show NAME` | A project and every change to it |
| `hotbed project bases [PROJECT] [--node HOST] [--state STATE]` | Every node's bases for a project (or every project), newest generation first per node, with commits, freshen command ID, and failed step |
| `hotbed freshen ls [PROJECT] [--node HOST] [--state STATE] [--active] [--runtime RT] [--cold] [--since 24h] [-n N]` | Active and historical (30-day) base freshens across all runtimes (`vm`, `host`), with cluster-wide timing breakdowns (prep, queue, git, steps, parked, finalize/R2-sync), slowest steps ranking, per-node/project cold & failure streaks, and waiting workspaces |
| `hotbed freshen show ID [--node HOST]` | Deep autopsy of one base freshen (by freshen command ID or base ID): cold reason, phase & step timings, memory guarantee vs peak, waiting workspaces, command timeline, live node admission snapshot, and related events |
| `hotbed project rm-repo NAME --repo REMOTE` | Take a repo out of a project |
| `hotbed schedule add ... -p PROJECT` | A schedule's runs work on its project (default: the one holding its repo) |
| `hotbed schedule ls [-p PROJECT \| --all-projects]` | The project's schedules (`--all-projects`: every project's) |
| `hotbed ps [-p PROJECT \| --all] [-e] [-m TEXT] [-n N]` | The session's commands, live and just ended (`-p`: a project's, `--all`: every session's; `-e`: ended ones too, from 30 days of history; `-m`: only those whose command line holds TEXT; `-n`: the newest N ended ones, default 50, 0 for all; running ones always show) |
| `hotbed call ls [-p PROJECT \| --all-projects] [--by-session S] [--command 'board task claim'] [--outcome ok\|command-failed\|error\|interrupted\|killed] [--since 24h] [-n N]` | The `hotbed` commands and MCP tool calls sessions made: which, with which flags (never their values), when, for how long, and how each ended, usage errors and killed calls too. Kept 30 days. A call is sent with a later one from the same machine, so the latest may be missing until then |
| `hotbed call stats [--by command\|session\|model\|project\|build\|error] [--command C] [--by-session S] [--since 7d]` | Those calls counted: how many, in how many sessions, how they ended, and their p50, p95, longest and total time. Use it to see what agents get wrong or wait on, and `--by build` for whether a release helped |
| `hotbed output CMD [--unfiltered] [--grep P... --exclude P... -C N] [--head N \| --tail N] [--from N --to M] [--after N] [--until P \| --wait] [--timeout S] [--since-sync] [--raw] [--max N] [-t \| --timestamps]` | Read a command's output, kept whole, as its terminal shows it, by its run's filter unless `--unfiltered` or given a filter of its own: bounded answers that say what they left out (and what a filter matched none of); `--until` / `--wait` wait first; `-t`/`--timestamps` prefixes each line with its local received time (`HH:MM:SS.mmm`, always present as `receivedAt` in `--json`) (MCP tool `output`) |
| `hotbed detach CMD` | Let an attached command run on, detached (MCP tool `detach`) |
| `hotbed send CMD TEXT [--no-newline]` | Type into a command run with `--tty` (MCP tool `send`) |
| `hotbed issue report TITLE [-m DETAILS] [--type bug\|feature]` | Report a problem with hotbed itself as a task on the `hotbed` project's board; search it first (`hotbed board read -p hotbed --text WORD`) and +1 one already there (`hotbed board react ID thumbs_up`) (MCP tool `issue_report`) |
| `hotbed logs CMD [-f \| -n N] [-t \| --timestamps]` | A command's output, any session's by its ID; `-f` (the session's own command: it waits on it) follows until it ends, `-n N` its last N lines (at most 1 MiB of them; stderr says when it cut), `-t`/`--timestamps` prefixes each line with its local received time (`HH:MM:SS.mmm`). A log keeps its first 16 MiB and last 240 MiB, with a `[hotbed: … dropped here …]` line between; logs of ended commands are kept 7 days |
| `hotbed stop CMD [-m COMMENT] [--diagnose]` | Stops a command of the session (another session's: `-s SESSION`); with `--diagnose`, takes its diagnostics first |
| `hotbed pause CMD [-m COMMENT] [--diagnose]` | Pauses a command by hand: frozen until `hotbed resume`, waiting on it or not; with `--diagnose`, takes its diagnostics first |
| `hotbed resume CMD [-m COMMENT]` | Resumes a paused command |
| `hotbed start CMD [-m COMMENT]` | Starts a queued command now, past the node's memory, CPU and disk holds |
| `hotbed diagnostics CMD [--seq N \| --after-seq N]` | The diagnostics taken of a command as someone stopped or paused it (activity sample and inspection), live or ended; supports `--seq` / `--after-seq` pagination and the `diagnostics` MCP tool |
| `hotbed inspect [procs\|files\|cgroup\|kstack\|maps\|limits] CMD` | Opt-in Linux `/proc` & cgroup v2 inspection of a live command |
| `hotbed sample CMD [-d SEC] [--pid PID] [--text]` | Activity Monitor-style Linux activity sample of a live command (CPU/IO deltas, user & kernel stacks, syscalls, open files/sockets/locks, cgroup/PSI deltas & perf counters); each is kept with the command, and stderr names its number |
| `hotbed samples ls CMD` | The activity samples kept of a command (its newest 32, each trimmed to 1 MiB), live or ended: number, when, window, PID, who took it |
| `hotbed samples show CMD N` | One kept activity sample in full, as `hotbed sample --text` prints it (`--json` for the sample itself) |
| `hotbed trace [strace\|perf\|stat\|stacks\|bpf] CMD` | Opt-in active Linux tracing (`strace`, `perf`, thread stacks, `bpftrace`) of a live command |
| `hotbed profile CMD \| --node HOST [--last 5m] [--query Q] [--format json\|folded\|top]` | Query the always-on OpenTelemetry eBPF continuous profile of a command (live or finished) or host-wide across a node. Its JSON lists each frame once, in `frames`; stacks, functions and buckets name frames by index there (`folded` and `top` print them by name) |
| `hotbed workspace ls [-p PROJECT \| --all]` | The session's workspaces (`-p`: a project's, `--all`: every session's) |
| `hotbed workspace show` | The session's workspace, as its worker has it now (`--node` when it has several, `-w ID` for any by its ID) |
| `hotbed workspace files` | Every repo's files, below `/work` (`REPO/path`), each `added`/`modified` against the base or unchanged |
| `hotbed workspace file REPO/PATH` | A file's text and the lines it changed against the base |
| `hotbed workspace download PATH... [-o DIR] [-w ID]` | Copies files and directories out of the workspace into `DIR` (default `.`), any size, with modes and symlinks: `REPO/path` below `/work`, or absolute |
| `hotbed workspace put PATH [--text STR \| --file LOCAL \| --stdin] [--mode 0644] [--mkdir] [--append]` | Writes or appends text or binary bytes to a file in a live workspace (`REPO/path` below `/work`, or absolute) |
| `hotbed workspace rm PATH [-r] [-f]` | Removes a file or directory (`-r`) in a live workspace (`-f` succeeds when missing) |
| `hotbed workspace prepare-snapshot [-w ID]` | Pre-copies sealed extents of a live ephemeral workspace cell to object storage ahead of a snapshot |
| `hotbed workspace snapshot [--name NAME] [--stop-commands] [--release] [-w ID]` | Quiesces a workspace and creates a durable CladeFS snapshot (`--release` also releases the workspace) |
| `hotbed workspace snapshots [-p PROJECT] [-w ID] [--all]` | Lists durable workspace snapshots |
| `hotbed workspace snapshot-show ID` | Shows one durable workspace snapshot and its CladeFS cell metadata |
| `hotbed workspace snapshot-rm ID` | Deletes a durable workspace snapshot and its backing CladeFS bucket cell |
| `hotbed workspace capture [--stop-commands] [-w ID]` | Promotes and captures a workspace's CladeFS disk (including `/work/.hotbed` compiler caches and build outputs) as the project's new shared warm base |
| `hotbed workspace captures [-p PROJECT] [--all]` | Lists in-progress or interrupted persistent workspace captures (`--capture-base`) that can be resumed via `hotbed run --resume-capture ID` |
| `hotbed workspace capture-rm ID` | Discards a resumable workspace capture and deletes its backing CladeFS bucket cell |
| `hotbed workspace release` | Gives the workspace up; the session goes on, and its next run gets a new one |
| `hotbed repo add ID URL [-p PROJECT]` | Registers a repo, attaching it to `PROJECT` (or auto-creating a project for it) |
| `hotbed repo ls [-p PROJECT]` | Repos: where each project's code comes from (`-p`: only a project's repos) |
| `hotbed auth login [-w] [--name NAME] [--repo OWNER/REPO]` | Log in to GitHub on the controller via OAuth Device Flow (like `gh auth login`); delegates git HTTPS, git SSH, and `gh` to every worker, session, and command |
| `hotbed auth login-start [--name NAME] [--repo OWNER/REPO]` | Start a GitHub OAuth Device Flow and print the one-time code and URL for `auth login --login-id` |
| `hotbed auth set NAME [--token-file -] [--repo OWNER/REPO]` | Store a centralized git access token on the controller (headless/CI alternative to `auth login`) |
| `hotbed auth ls [--host HOST]` | List centralized git credentials configured on the controller (metadata only; secrets are never returned) |
| `hotbed auth rm NAME` | Remove a centralized git credential from the controller |
| `hotbed auth token REPO_URL` | Mint a short-lived git access token from the controller (auto-refreshing expiring OAuth tokens) |
| `hotbed auth api PATH [-X METHOD] [--body JSON]` | Proxy a GitHub REST or GraphQL API call through the controller's credentials |
| `hotbed auth cf login [-w] [--name NAME] [--account-id ID]` | Log in to Cloudflare on the controller via OAuth2 Device Flow; proxies `cf` and `wrangler` API requests from workspaces without exposing raw tokens inside VMs |
| `hotbed auth cf login-start [--name NAME] [--account-id ID]` | Start a Cloudflare OAuth2 Device Flow and print the one-time code and URL for `auth cf login --login-id` |
| `hotbed auth cf set [NAME] [--token-file -] [--account-id ID]` | Store a centralized Cloudflare API token write-only on the controller (headless/CI alternative to `auth cf login`) |
| `hotbed auth cf ls` | List centralized Cloudflare credentials configured on the controller (metadata only; secrets are never returned) |
| `hotbed auth cf rm NAME` | Remove a centralized Cloudflare credential from the controller |
| `hotbed auth cf api PATH [-X METHOD] [--body JSON]` | Proxy a Cloudflare v4 API call through the controller's credentials |
| `hotbed step add\|ls\|show [-p PROJECT]` | Setup steps: `add` tries one and writes it to this checkout's `.hotbed/steps`; `ls` lists the project's (default: the session's) and this checkout's, and which each node's newest base ran. `set`/`rm` edit the project's own steps |
| `hotbed project rebuild PROJECT` | Every node builds the project's next base from nothing |
| `hotbed project rename OLD NEW [--repo-url URL] [--repo ID] [--new-repo ID]` | Rename a project (and its single repo/remote URL when `--repo-url` is given), carrying over board tasks, memories, skills, history, sessions, and warm bases without forcing a rebuild while keeping old names and remotes resolving as aliases |
| `hotbed project hosts PROJECT [HOST...]` | The nodes that keep the project's bases (none: every worker) |
| `hotbed nodes` | The cluster's machines, and the build each runs |
| `hotbed node show HOST` | Whether the node starts new work or holds it, and why: each signal (CPU pressure, memory pressure, memory reserved, disk free) against its limit, the work it held or made wait, and the placements that weighed it |
| `hotbed node retire HOST` | Retire a node gone for good (its machine or VM deleted): it leaves `hotbed nodes`, the cockpit and placement; its history stays. Refused while it is online |
| `hotbed node drain HOST [--to TARGET] [--reason TEXT] [--no-cordon]` | Cordon a node so no new work lands on it and live-migrate all active workspaces, running jobs, and sandboxes off it to compatible nodes |
| `hotbed node uncordon HOST` | Clear a node's draining/cordoned state so placement sends new work to it again |
| `hotbed workspace migrate [WS_ID] [--to TARGET]` | Live-migrate a single workspace (including its running VM, jobs, and sandboxes) to another compatible node |
| `hotbed cloud offers [--provider vultr\|aws] [--region R]` | Plans to rent, by region, with their hourly prices (the default plan marked), and those that can't be cloud nodes with why: Vultr's bare metal in stock, and AWS's Intel Granite Rapids types. Every provider whose secret is set, unless one is named |
| `hotbed cloud create [--provider vultr\|aws] [--plan P] [--region R] [--idle-destroy-after 30m] [--max-lifetime 4h]` | Rent a server (Vultr's unless `--provider aws`) that sets itself up and joins as a worker in some 10-20 minutes (default region New Jersey, `ewr`; default plan the EPYC 4245P `vbm-6c-32gb-amd`; plans whose CPU has under 40 physical address bits, such as the E-2388G, are neither offered nor made, as Firecracker can't run there); deleted once it has had no work for `--idle-destroy-after` (`0` never), counted from when the last thing running on it (commands, dev servers, shells, base builds and freshens, forks, captures) ended. An AWS node (default plan `r8id.2xlarge`, region `us-east-2`) is reserved, so it takes only runs with `--node HOST`, and is deleted `--max-lifetime` after its order whatever runs on it (4h unless given, at most 24h). Needs `hotbed cloud secrets` set and `system.cladefsd`/`system.firecracker` for amd64 in `hotbed config show` |
| `hotbed cloud ls [--all]` | Cloud nodes, with their state (creating, booting, ready, draining, destroying, failed), how far their first boot got or why it failed, price and cost so far; `--all` adds the deleted ones |
| `hotbed cloud update HOST --idle-destroy-after DURATION` | Change a cloud node's idle delete timeout after creation (`30m`, `2h`, or `0` for never); allowed while creating, booting, ready, or failed |
| `hotbed cloud destroy HOST [--force]` | Live-migrate any active workspaces, running jobs, and sandboxes off a cloud node first, then delete its server (stopping billing) and retire its node; refuses deletion if migration fails unless `--force` is passed |
| `hotbed cloud set-secret NAME --file -` / `cloud secrets` / `cloud rm-secret NAME` | The secrets cloud nodes are made with, write-only on the controller: `vultr` (API key), `aws` (an access key; `scripts/setup-aws-cloud.sh` makes and sets it), `cladefsd-env` and `cladefs-master-key` (a host's `/etc/cladefs/cladefsd.env` and `master-key`) |
| `hotbed config show [HOST]` | Show controller-managed cluster default and per-node worker/VM configuration (plus merged effective config when `HOST` is given) |
| `hotbed config set [HOST] [--replace] [--if-revision N]` | Merge (or replace) controller-managed cluster defaults or per-node worker/VM configuration (VM tuning, managed guest kernels, `hotbed-guestd`, FUSE settings) from JSON on stdin or `--file` |
| `hotbed config rm HOST \| --defaults` | Remove controller-managed per-node overrides for `HOST`, or clear cluster-wide defaults with `--defaults` |
| `hotbed placements [--node HOST] [--session S]` | Where the controller put each workspace and why: what the run asked for (`--node`, `--arch`, `--runtime`, `--mem`, `--vm-cpus`, `--vm-mem`, `--fork`, `--no-sync`, or `any node`), every node's cost in parts, or why it was ruled out (kept a day; also recorded on each command in `ps --json` and the cockpit) |
| `hotbed events [--node HOST] [--kind KIND ...]` | The cluster's events, newest first; `--kind hold --kind wait --kind unhold` is every time a node held work and why |
| `hotbed daemon-logs [--source controller\|HOST] [--level info\|warn\|error] [--include-info] [--since 1h] [-q Q] [-n N]` | Rotating WARN/ERROR (and optional INFO) slog logs from the controller and every worker, newest first (with rotation disk stats) |
| `hotbed snapshot` | Everything the cockpit shows, as JSON |
| `hotbed upgrade` | Install the controller's build over this hotbed (a CI build does it by itself) |
| `hotbed system upgrade [HOST] [--force] [--dry-run] [--wipe-data]` | Explicitly upgrade host `machined`/`cladefsd`, `firecracker`, and managed guest kernel binaries from controller config (`system.cladefsd`, `system.firecracker`, `vm.kernels`); drains and terminates live commands, shells, and workspaces on each node before restarting `machined`. With `--wipe-data`, stops all online nodes simultaneously, wipes local cladefs disks, the shared R2 cladefs bucket, and controller cladefs metadata (for breaking format resets), then starts cleanly |
| `hotbed login [CONTROLLER] [--org ORG] [--no-open]` | Sign in to a controller with Bouncer via one-time device code (works identically locally and over SSH, no localhost callback); `--org` switches into an organization by ID or name |
| `hotbed logout [CONTROLLER]` | End the controller session and remove it from `~/.hotbed/auth.json` |
| `hotbed token [--jq .token]` | Print the bearer token hotbed sends the controller (renewing the session when due), for scripts calling its HTTP API |
| `hotbed whoami` | Show the signed-in user, active organization, role, and org memberships |
| `hotbed org ls\|switch\|create\|members\|invite` | List, switch, or create organizations (one isolated Controller DO per org), and view or invite org members (Bouncer emails invitations) |
| `hotbed org join-token create\|ls\|rm` | Mint (`hbj_<org>.*`), list, or revoke org-scoped worker join tokens |
| `hotbed org create NAME --domain DOMAIN [--admin EMAIL]` | Cluster admins (owner token or a Bouncer admin of the app): set up an organization that everyone signing in with an address at DOMAIN joins (repeatable `--domain`), optionally with EMAIL as its admin; your own session stays where it is |
| `hotbed org api-token create\|ls\|rm` | Mint (`hbu_<org>.*`), list, or revoke org-scoped personal API tokens for `HOTBED_TOKEN` |
| `hotbed admin discover\|schema\|sql\|health\|gc` | Org-admin Explorer tools (strictly scoped to the caller's own organization): discover org Durable Objects (`discover`), inspect SQLite schemas (`schema [-b CONTROLLER\|COMMAND\|WORKER] [--name N \| --id HEX \| --command CMD]`), run read-only SQL (`sql QUERY [-p PARAM ...] [--command CMD]`), check controller health (`health`), and inspect tenant-scoped CladeFS R2 usage/GC (`gc [--action status\|dry_run_cell\|live_cell] [--cell CELL]`) |
| `hotbed api ENDPOINT [-X METHOD] [-f k=v] [-F k=v] [-d DATA] [--input FILE] [-H K:V] [-i] [--jq EXPR]` | Make an authenticated HTTP or ConnectRPC request to the controller (e.g. `hotbed api /healthz`, `hotbed api ClusterService/GetSnapshot --jq '.nodes \| length'`) |
| `hotbed daemon [run\|install\|uninstall\|status]` | Unified local Hotbed host service: keeps an outbound `/ws/questions` stream open to wake idle local T3 Code threads when questions are answered or dismissed, runs a Mac's worker and machined (which runs its workspaces' VMs), and shows a native macOS menubar status app (`install` sets up one LaunchAgent on macOS or systemd user service on Linux, migrating away from legacy separate services) |
