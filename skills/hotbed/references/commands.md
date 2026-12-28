<!-- Code generated from proto/hotbed/v1/hotbed.proto via `go generate ./skills`. DO NOT EDIT. -->

# Proto-Generated CLI Commands

Every command below is generated directly from `proto/hotbed/v1/hotbed.proto` and also exposed as an MCP tool (`hotbed mcp`).
Pass `--json` for the JSON envelope, or `--jq EXPR` to filter the response JSON.

## `nodes`

### `hotbed nodes`

List the cluster's workers.

*MCP tool: `nodes`*

## `node`

List, inspect, drain, uncordon, or retire cluster worker nodes.

### `hotbed node ls`

List the cluster's workers.

*MCP tool: `node_ls`*

## `d7`

Manage D7 Cloud review delivery and resolve thread links.

### `hotbed d7 connect`

Start organization linking. An administrator must approve the link in D7.

*MCP tool: `d7_connect`*

### `hotbed d7 status`

Inspect the organization's D7 link and recent delivery problems.

*MCP tool: `d7_status`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `--check-workload` |  | Verify Bouncer can issue a proof for this organization without creating a link or returning credentials. |

### `hotbed d7 disconnect`

Stop forwarding events and revoke the organization's D7 link.

*MCP tool: `d7_disconnect`*

### `hotbed d7 thread THREAD-ID`

Resolve a thread under the organization's active D7 link.

*MCP tool: `d7_thread`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `THREAD-ID` |  |  |
| `--environment-id` |  |  |

## `repo`

Register, list, or remove cluster repositories.

### `hotbed repo ls`

List repos registered with the cluster.

*MCP tool: `repo_ls`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `-p`, `--project` |  | Only repos held by this project; empty for every repo. |

### `hotbed repo add ID URL`

Add or update a repo; its project's workspaces check it out at /work/<name>. Give it setup steps in its .hotbed/steps (hotbed step add).

*MCP tool: `repo_add`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `-p`, `--project` |  | Place the repo in this project (making it if needed; default: auto-create a single-repo project unless one holds its remote already). |
| `ID` |  | Short name, such as ratel; workspaces see the checkout at /work/<name>. |
| `URL` |  | Git URL to clone, in any form (https://github.com/o/r.git, git@github.com:o/r.git). |
| `--branch` |  | Branch bases follow (default: the remote's default branch). |

### `hotbed repo rm ID`

Remove a repo; workers delete its bases once no workspace uses them.

*MCP tool: `repo_rm`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `ID` |  | The repo's name. |

## `project`

Manage projects, their repos, warm bases, and host placement.

### `hotbed project rebuild NAME`

Build the project's next base from nothing on every worker. Bases are otherwise built incrementally: each generation forks the one before, pulls, and runs the steps that need to run.

*MCP tool: `project_rebuild`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `NAME` |  | The project. |

### `hotbed project hosts NAME [HOSTS...]`

Say which nodes keep the project's bases; none for every worker.

*MCP tool: `project_hosts`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `NAME` |  | The project. |
| `HOSTS` |  | Nodes (host names) that keep its bases; none for every worker. |

### `hotbed project add NAME`

Make a project, or add repos to one. Its workspaces check each repo out at /work/<repo>. A repo no project holds is a project of its own name, made when a session first starts in it. A repo another project holds needs --shared.

*MCP tool: `project_add` · uses `-s/--session`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `NAME` |  | Lowercase letters, digits and dashes. |
| `--repo` |  | A git remote it holds, in any form (git@github.com:o/r.git, https://github.com/o/r, github.com/o/r). Repeatable. |
| `--shared` |  | Add a repo another project holds too; sessions starting in its checkouts will then have to name their project (-p). |

### `hotbed project rm-repo NAME`

Take repos out of a project; sessions already in it stay.

*MCP tool: `project_rm-repo` · uses `-s/--session`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `NAME` |  | The project. |
| `--repo` |  | A git remote it holds, in any form (git@github.com:o/r.git, https://github.com/o/r, github.com/o/r). Repeatable. |

### `hotbed project rename NAME NEW-NAME`

Rename a project, carrying over its board, memories, skills, history, schedules, reviews, questions, sessions, CI runs, benchmarks, and warm bases. Optionally renames its repo and updates its git URL (--repo-url / --new-repo). The old project name and old remote URL remain aliases unless --no-alias is passed.

*MCP tool: `project_rename` · uses `-s/--session`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `NAME` |  | Current project name. |
| `NEW-NAME` |  | New project name (lowercase letters, digits and dashes). |
| `--repo-url` |  | New git remote URL for the project's renamed repo (e.g. https://github.com/semistrict/falsim.git). Also renames that repo's ID to --new-repo (or NEW_NAME by default). |
| `--repo` |  | Existing repo ID in this project to rename (default: the repo named after NAME, or the project's sole repo when --repo-url or --new-repo is set). |
| `--new-repo` |  | New repo ID (checkout directory under /work; defaults to NEW_NAME when --repo-url or --repo is set). |
| `--no-alias` |  | Do not keep the old project name or old remote URL as aliases resolving to the renamed project. |
| `--merge-empty` |  | Absorb an empty target project named NEW_NAME (e.g. an auto-created stub from a session started after a GitHub repo rename), moving any ended sessions/history into the renamed project. Refused if NEW_NAME holds live sessions, board threads, memories, skills, schedules, reviews, questions, warm bases, CI runs, or other repos. |

### `hotbed project ls`

List the projects, the repos each holds and their setup steps.

*MCP tool: `project_ls`*

### `hotbed project show NAME`

A project, with every change made to it: who made it, and who added or took out each repo, when.

*MCP tool: `project_show`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `NAME` |  | The project. |

### `hotbed project bases [PROJECT]`

List every node's bases for a project (or every project when none is named), newest generation first per node.

*MCP tool: `project_bases`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `PROJECT` |  | Project name (or a repo ID held by a project); empty lists every project's bases. |
| `--node` |  | Filter to bases on this node (host name or ID). |
| `--state` |  | Filter by base state (building, warm, stale, failed). |

## `freshen`

Inspect active and historical base freshens and phase/step timings.

### `hotbed freshen ls [PROJECT]`

List active and historical base freshens with phase/step timing summaries, cold-build reasons, queue waits, and waiting workspaces.

*MCP tool: `freshen_ls`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `PROJECT` |  | Project name (or a repo ID held by a project); empty lists every project's freshens. |
| `--node` |  | Filter to freshens on this node (host name or ID). |
| `--state` |  | Filter by freshen state (queued, running, parked, paused, finalizing, succeeded, failed, cancelled, dropped). |
| `--active` |  | Only currently active (in-flight) freshens. |
| `--runtime` |  | Filter by runtime ("vm" or "host"). |
| `--cold` |  | Only cold builds from nothing. |
| `--since` |  | Lookback window (e.g. "1h", "24h", "7d", or "all" for full retention; default "24h"). |
| `-n`, `--limit` |  | Maximum freshens to list (default 30; 0 for all). Summary covers all matched freshens in the window. |

### `hotbed freshen show ID`

Inspect one base freshen in detail: phase and step breakdown, cold reason, memory guarantee vs peak, waiting workspaces, timeline, and node admission.

*MCP tool: `freshen_show` · uses `-s/--session`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `ID` |  | Freshen command ID (e.g. f-cladefs-g75-831696) or base ID (e.g. cladefs-g75). |
| `--node` |  | Disambiguate when looking up by base ID across multiple nodes. |

## `snapshot`

### `hotbed snapshot`

Everything the cockpit shows: nodes, repos, bases, workspaces, commands, sessions, schedules, events and history.

*MCP tool: `snapshot`*

## `diagnostics`

### `hotbed diagnostics ID`

Show diagnostics captured when a command was stopped or paused.

*MCP tool: `diagnostics` · uses `-s/--session`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `ID` |  | The command's ID. |
| `--seq` |  | Return only the diagnostics for this intervention sequence number (0 for all, paginated). |
| `--after-seq` |  | Return diagnostics with sequence number strictly greater than this cursor. |

## `samples`

List and inspect saved command activity samples.

### `hotbed samples ls ID`

List saved activity samples for a command.

*MCP tool: `samples_ls` · uses `-s/--session`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `ID` |  | The command's ID. |

### `hotbed samples show ID SEQ`

Show a saved activity sample in full.

*MCP tool: `samples_show` · uses `-s/--session`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `ID` |  | The command's ID. |
| `SEQ` |  | Which of its samples: 1 for its first (hotbed samples ls). |

## `node`

List, inspect, drain, uncordon, or retire cluster worker nodes.

### `hotbed node show NODE`

A node with how it decides whether to start new work (its admission: whether it holds work, why, and every signal it weighs against its limit), the work it recently held or made wait, and the placements that weighed it.

*MCP tool: `node_show`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `NODE` |  | Its host name or ID. |
| `-n`, `--limit` |  | At most this many of its recent events and placements (default 30). |

### `hotbed node retire NODE`

Retire a node that is gone for good (its machine or VM deleted): it no longer shows in hotbed nodes or the cockpit and takes no runs, while its history (commands, events, placements) stays. Its sessions' runs go elsewhere. Refused while it is online. A worker joining again with the same node ID is a node again.

*MCP tool: `node_retire`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `NODE` |  | Its host name or ID. |

### `hotbed node drain NODE`

Cordon a node so no new work lands on it, and live-migrate every workspace, running job, and sandbox off it to compatible nodes in the cluster.

*MCP tool: `node_drain` · waits (no short deadline)*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `NODE` |  | Its host name or ID. |
| `--to` |  | Optional destination node hostname or ID to migrate all workspaces onto. When empty, the controller chooses the best compatible target per workspace. |
| `--reason` |  | Why the node is being drained (recorded in node drain_reason and events). |
| `--no-cordon` |  | Do not leave the node cordoned after draining finishes. |

### `hotbed node uncordon NODE`

Clear a node's draining/cordoned state so placement sends new work to it again.

*MCP tool: `node_uncordon`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `NODE` |  | Its host name or ID. |

## `placements`

### `hotbed placements`

Placement decisions, newest first: each candidate node with its cost in parts, or why it was ruled out, and the node chosen. Kept a day.

*MCP tool: `placements`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `--node` |  | Only placements that weighed this node (host name or ID). |
| `--session` |  | Only this session's. |
| `-n`, `--limit` |  | At most this many (default 50). |

## `events`

### `hotbed events`

The cluster's events, newest first: what workers did (admitted, held, made wait, resumed, parked, forked, ...), narrowed by node and kind.

*MCP tool: `events`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `--node` |  | Only this node's (host name or ID). |
| `--kind` |  | Only these kinds (repeatable): admit, wait, hold, unhold, park, thaw, fork, release, finish, fail, base, ... |
| `-n`, `--limit` |  | At most this many (default 100). |

## `config`

View or update cluster and per-node worker/VM configuration.

### `hotbed config show [NODE]`

Read organization-scoped default and per-node worker/VM/freshen configuration.

*MCP tool: `config_show`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `NODE` |  | Worker hostname to inspect (including its merged effective config); omit for all scopes. |

### `hotbed config set [NODE]`

Set (merge or replace) organization default or per-node configuration (org admins only). Pass WorkerConfig JSON on stdin or --file.

*MCP tool: `config_set` · reads JSON from stdin or `--file`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `NODE` |  | Worker hostname to configure; omit to configure organization defaults. |
| `--replace` |  | Replace the scope's entire configuration instead of merging fields. |
| `--if-revision` |  | Refuse with CONFLICT unless the scope is at this revision (0 skips the check). |

### `hotbed config rm [NODE]`

Remove organization-scoped configuration overrides for a node (or organization defaults with --defaults). Org admins only.

*MCP tool: `config_rm`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `NODE` |  | Worker hostname whose overrides to delete; omit with --defaults to clear organization defaults. |
| `--defaults` |  | Delete organization defaults instead of a per-node override. |

## `system`

Upgrade host runtime components (cladefsd, firecracker, guest kernel).

### `hotbed system upgrade [NODE]`

Explicitly upgrade host cladefs components (cladefsd, firecracker, guest kernel) on one node or rolling across all online nodes one at a time. Stages and SHA-256-verifies artifacts before draining the node, stopping active commands/shells, releasing active cladefs/VM workspaces, installing binaries atomically, restarting cladefsd, and verifying health.

*MCP tool: `system_upgrade` · waits (no short deadline)*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `NODE` |  | Target worker hostname or ID; omit to roll across all online workers one at a time. |
| `--force` |  | Restart cladefsd even when installed binaries already match the configured SHA-256. |
| `--dry-run` |  | Stage and verify artifacts and report active work without terminating commands or restarting cladefsd. |
| `--wipe-data` |  | Wipe all cladefs data for a breaking storage/protocol format upgrade: pre-stage artifacts on every online node, stop machined and wipe local cladefs disks on every online node simultaneously, wipe the shared R2 cladefs bucket and controller cladefs metadata, then install and start machined cleanly across the fleet. When a single node is named, only that node's local cladefs disks and caches are wiped. |
| `--stop-only` |  | Stop machined and wipe local cladefs disks after staging and installing configured binaries, leaving machined stopped and admission held without wiping the shared R2 bucket or controller cladefs metadata. Used for in-place bucket conversions (`cladefsctl sweep-storage`), followed by `hotbed system upgrade --force` to restart machined. |

## `poll`

### `hotbed poll`

Wait, two minutes at most, for what happens in the session: its commands admitted, parked, paused or ended, its workspaces ready or failed, the user's answers to its questions, its reviews' ends and responses, and decisions on its proposed memories. Returns the events after the cursor at once if there are any. The client keeps where this machine's last poll of the session left off, so each event comes once. Nothing after two minutes: nothing happened yet; poll again.

*MCP tool: `poll` · uses `-s/--session` · waits (no short deadline)*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `--after` |  | Return events after this cursor (default: after the last ones a poll of this session on this machine returned; 0 for all of them). |
| `--timeout` |  | Seconds to wait for an event: at most and by default 120. |

## `call`

See how sessions use hotbed itself: each hotbed command and MCP tool call, how long it took and how it ended.

### `hotbed call ls`

List the hotbed commands and MCP tool calls sessions made, newest first: which command, with which flags (never their values), when, for how long, and how it ended. What ran in a workspace is hotbed ps -e.

*MCP tool: `call_ls` · uses `-s/--session`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `-p`, `--project` | `HOTBED_PROJECT` | Only this project's sessions' (default: HOTBED_PROJECT, else the session's project, else the one holding this checkout's repo). |
| `--all-projects` |  | Every project's. |
| `--by-session` |  | Only this session's. |
| `--command` |  | Only this command's, such as "output" or "board task claim". |
| `--outcome` |  | Only those that ended so. |
| `--since` |  | How far back, such as 1h, 24h or 7d (default 24h); "all" for every one kept, 30 days. |
| `-n`, `--limit` |  | At most this many (default 50, at most 1000). |

### `hotbed call stats`

Count sessions' hotbed commands and MCP tool calls, by command or by who made them: how many, how each ended, and how long they took. The most called first.

*MCP tool: `call_stats` · uses `-s/--session`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `-p`, `--project` | `HOTBED_PROJECT` | Only this project's sessions' (default: HOTBED_PROJECT, else the session's project, else the one holding this checkout's repo). |
| `--all-projects` |  | Every project's. |
| `--by` |  | Count by command (the default), session, model, project, build or error. |
| `--by-session` |  | Only this session's. |
| `--command` |  | Only this command's, such as "output" or "board task claim". |
| `--since` |  | How far back, such as 1h, 24h or 7d (default 7d); "all" for every one kept, 30 days. |

## `ps`

### `hotbed ps`

List a session's commands, those of hotbed run and hotbed shell alike, live and just ended (-p for a project, --all for every session, -e for 30-day history).

*MCP tool: `ps` · uses `-s/--session`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `-p`, `--project` |  | Every session's commands in this project. |
| `-e`, `--ended` |  | Commands that ended long ago too, as history keeps them (30 days), not only live and just-ended ones. |
| `-m`, `--match` |  | Only commands whose command line, description or piped-in script holds this text, as written (case-sensitive). |
| `-n`, `--limit` |  | At most this many of the commands that ended, the newest to end (default 50); 0 for as many as one answer takes from history: 1000, fewer if they are long (about 4 MiB in all). Commands not yet ended are all listed. |
| `-a`, `--all` |  | Every session's commands. |

## `output`

### `hotbed output ID`

Read, search, or wait on a command's output (live or finished), settled or raw, filtered by its run's filter unless --unfiltered or --raw.

*MCP tool: `output` · uses `-s/--session` · waits (no short deadline)*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `ID` |  | The command's ID. |
| `-g`, `--grep` |  | Only lines matching one of these RE2 regular expressions, with --context lines around each. Repeatable. Grep, exclude, context, head and tail are a filter of the output (OutputFilter): giving any of them reads it filtered so instead of by the run's own filter. |
| `-i`, `--ignore-case` |  | Match grep, exclude and until ignoring case. |
| `-C`, `--context` |  | Lines of context around each grep match. |
| `--head` |  | Its first N lines (or, with grep, matches). |
| `-n`, `--tail` |  | Its last N lines (or, with grep, matches). |
| `--from` |  | Lines from this line number on (1 is the first). |
| `--to` |  | Lines up to and including this line number. |
| `--after` |  | Only lines after this line number: what came since an earlier answer's next line. |
| `--since-sync` |  | Only lines written since its workspace last synced: what a dev server logged since your last edit reached it. |
| `--until` |  | Wait, first, until a line (after --after) matches this RE2 regular expression or the command ends; then answer, the matching lines marked. |
| `--wait` |  | Wait, first, until the command ends. May be given how long, in place of --timeout: --wait 30m. |
| `--timeout` |  | How long --until or --wait waits at most, in seconds (default 60). One call of the API waits at most 600; the hotbed command line, and hotbed mcp, make as many as it takes. |
| `--raw` |  | Lines as written, escape sequences and redraws included, not settled: all of them, as unfiltered reads them, unless the query gives a filter of its own. |
| `--max` |  | At most this many lines in the answer (default 200, at most 5000). |
| `-t`, `--timestamps` |  | Prefix each line with the local time it was received (HH:MM:SS.mmm) in plain-text output. JSON output always includes received_at. |
| `--exclude` |  | Not lines matching one of these RE2 regular expressions, as grep -v: never shown, as matches or as context. Repeatable. |
| `--unfiltered` |  | Not by the run's own filter (hotbed run --grep and the like): all of its output, or filtered by grep, exclude, head or tail as given. |
| `--kept` |  | Read, instead of the run's own output, what hotbed-keep kept of the commands inside it: one's by its number (1 for the first), or "all", each line marked with its command's number (N$ starts one, N\| is a line it wrote, N= is how it ended). The run's own filter does not apply. |

## `detach`

### `hotbed detach ID`

Detach an attached command so it continues running in the background.

*MCP tool: `detach` · uses `-s/--session`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `ID` |  | The command's ID. |

## `send`

### `hotbed send ID TEXT`

Send text or keys to a command running in a TTY.

*MCP tool: `send` · uses `-s/--session`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `ID` |  | The command's ID. |
| `TEXT` |  | What to type. A newline follows it unless --no-newline. |
| `--no-newline` |  | Send the text as it is, without a newline after it. |

## `daemon-logs`

### `hotbed daemon-logs`

Show recent WARN and ERROR logs from the controller and workers.

*MCP tool: `daemon-logs`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `--source` |  | Which daemon to read: "controller", a worker hostname or node ID, or empty for the controller and every worker combined. |
| `--level` |  | Only entries of this level (info, warn, or error); omit for warn + error (or all levels when --include-info is set). |
| `-q`, `--query` |  | Case-insensitive substring filter over message, attributes, and source location. |
| `--from-ms` |  | Only entries at or after this unix ms timestamp (0 for no lower bound). |
| `--to-ms` |  | Only entries at or before this unix ms timestamp (0 for no upper bound). |
| `--since` |  | Only entries from the last duration (e.g. "15m", "1h", "24h", "7d"); sets from_ms relative to now on the server when from_ms is 0. |
| `-n`, `--limit` |  | Maximum entries to return, newest first (default 200, max 1000). |
| `--include-info` |  | Include INFO-level slog entries alongside WARN and ERROR when level is omitted. |

## `schedule`

Manage recurring cron-scheduled commands.

### `hotbed schedule add NAME [ARGS...]`

Schedule a command, or replace the scheduled command of that name. Each run gets a session of its own and a fresh workspace of the repo at its branch's head.

*MCP tool: `schedule_add`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `NAME` |  | Lowercase words joined by dashes, such as cladefs-nightly; each run's session is NAME-YYYYMMDD-HHMM. |
| `--cron` |  | When it runs: five-field cron (minute hour day-of-month month day-of-week) in the controller's time zone, such as '0 2 * * *'; CRON_TZ=ZONE in front for another zone. A slot that passes while the controller is down is missed, not run late (a run that was already starting is taken up again), and a slot that comes while the previous run is in progress is skipped. |
| `-r`, `--repo` | `HOTBED_REPO` | The repo its runs work in (default: HOTBED_REPO, or the one this git checkout is of). |
| `--node` |  | Pin every run to this node by host name (discouraged: prefer --arch, --bench, --vm-cpus, or --vm-mem so the controller can place runs across nodes and ride out outages). |
| `--arch` |  | Puts every run on nodes of this architecture (amd64, arm64); otherwise the controller places each like any run (Placement). |
| `ARGS` |  | The command, after --; it runs at /work/REPO, as with hotbed run. |
| `--env` |  | KEY=VALUE for the command. Repeatable. |
| `--kind` |  | What it is, for history and build metrics: build, test, check, server or shell. |
| `--soft-limit` |  | How long it runs before it is paused unless it has ended, such as 10m, counted from its start and again from each time an agent starts waiting on it (FollowLog with wait); 0 for no soft limit. |
| `--hard-limit` |  | How long after its start it is stopped, paused or not, such as 2h; 0 for none. |
| `--priority` |  | Scheduling priority: low (-10), normal (0), high (10), urgent (20), or an integer from -100 to 100. Higher is admitted first, among sessions of the same priority (Session.priority); nothing running is preempted for it. |
| `--keep-idle` |  | Keep it running while it holds over a quarter of the node's memory for work and keeps under half a core busy, which otherwise stops it as idle after five minutes: for a command that rightly holds much memory while idle. |
| `--queue-limit` |  | How long the command may stay queued waiting for capacity before it is cancelled, such as 90m; 0 uses the default (15m). |
| `--bench` |  | Run it as a measurement: alone among measurements on the node, once running work leaves it room, on CPUs no other command uses, isolated for its whole run, never swapped or parked. |
| `--vm-cpus` |  | vCPUs its VM's guest sees; 0 for all usable host CPUs (up to 64 on Firecracker). It sizes the VM only: admission goes by what commands are measured to use. vm runtime only. |
| `--vm-mem` |  | Memory its VM's guest sees, such as 16G; 0 for all usable host RAM. It sizes the VM only, as vm_cpus does. vm runtime only. |
| `--mem` |  | Memory it holds at its peak, such as 10G: reserved for it as it is admitted. |
| `--no-capture` |  | Opt this command out of triggering an auto-capture of its workspace as the project's shared base. |
| `-d`, `--description` |  | Short text description of what this command does (required for detached / long-running commands; also used to generate a readable command ID slug). |
| `--grep` |  | Only lines matching one of these RE2 regular expressions, with --context lines around each. Repeatable. |
| `--exclude` |  | Not lines matching one of these RE2 regular expressions, as grep -v: never shown, as matches or as context. Repeatable. |
| `--ignore-case` |  | Match grep and exclude ignoring case. |
| `--context` |  | Lines of context around each grep match. |
| `--head` |  | Only the first N lines (or, with grep, matches). |
| `--tail` |  | Only the last N lines (or, with grep, matches). |
| `--paused` |  | Add it paused. |
| `-p`, `--project` | `HOTBED_PROJECT` | The project its runs' sessions work on: the one named when it was added (default: HOTBED_PROJECT), or else the one that holds its repo. |
| `--allow-lossy-pipe` |  | Schedule it even though its script pipes a command's output, errors too, through a filter (2>&1 \| grep, rg, head, tail) that drops the rest for good, which is otherwise refused (PIPE_DROPS_OUTPUT). To keep all of it, put hotbed-keep before the command instead. |

### `hotbed schedule ls`

Scheduled commands, when each runs next, and their recent runs: the project's (default: HOTBED_PROJECT, the session's project, or the one that holds this checkout's repo), or every project's.

*MCP tool: `schedule_ls` · uses `-s/--session`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `-p`, `--project` | `HOTBED_PROJECT` | Only this project's (default: HOTBED_PROJECT, else the session's project, else the one holding this checkout's repo). |
| `--all-projects` |  | Every project's scheduled commands. |

### `hotbed schedule show NAME`

A scheduled command and its runs, each with its session (hotbed logs -s SESSION COMMAND).

*MCP tool: `schedule_show`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `NAME` |  | The scheduled command's name. |

### `hotbed schedule rm NAME`

Remove a scheduled command; a run in progress goes on.

*MCP tool: `schedule_rm`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `NAME` |  | The scheduled command's name. |

### `hotbed schedule run NAME`

Start a run now, outside the schedule, unless one is in progress; prints the run and its session.

*MCP tool: `schedule_run`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `NAME` |  | The scheduled command's name. |

### `hotbed schedule pause NAME`

Start no runs until resumed.

*MCP tool: `schedule_pause`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `NAME` |  | The scheduled command's name. |

### `hotbed schedule resume NAME`

Run again, from the next slot; the slots paused through are not made up.

*MCP tool: `schedule_resume`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `NAME` |  | The scheduled command's name. |

## `question`

Ask the user questions and read answers from the cockpit.

### `hotbed question add`

Ask the user: AskUserQuestion's JSON ({"questions": [...]}) on stdin or --file. Each question is an entry of its own, at the top of the user's order, on the list of the session's project, which its sessions share; carry on with your best guess and read the answer later. With --answered, record decisions already taken instead: each question is answered with its implemented options and handled at once, for the user to reopen if they disagree.

*MCP tool: `question_add` · uses `-s/--session` · reads JSON from stdin or `--file`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `--repo` |  | The repo of the session's project they are about, as a git remote in any form (default: the checkout's asked from, if the project holds it, or else the project as a whole). |
| `--answered` |  | The questions record decisions the asking agent already took: each marks what it decided as implemented, and is kept answered with those options, by the asking session, and handled, never waiting in the outbox. The user reopens one to overturn it. |
| `--no-answer-wake` |  | Skip the daemon's answer wake for these questions when using MCP Events. Dismissals and the asking session's poll are unchanged. |

### `hotbed question edit ID`

Rewrite an open question: one question's JSON on stdin or --file, bare or as add takes it.

*MCP tool: `question_edit` · uses `-s/--session` · reads JSON from stdin or `--file`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `ID` |  | The question's number. |
| `--if-revision` |  | Refuse with CONFLICT unless the question is at this revision. |

### `hotbed question rm ID`

Delete a question that is no longer needed, whichever session asked it; it stays in the history.

*MCP tool: `question_rm` · uses `-s/--session`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `ID` |  | The question's number. |
| `--reason` |  | Why it is no longer needed. |
| `--if-revision` |  | Refuse with CONFLICT unless the question is at this revision. |

### `hotbed question ls`

A project's questions, every session's (every state but deleted), newest first unless asked for another order.

*MCP tool: `question_ls` · uses `-s/--session`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `--state` |  | Only questions in this state (repeatable); none means every state but deleted. |
| `--sort` |  | newest or oldest asked first, the most recently changed (updated) first, or the user's order (rank). |
| `--asked-by` |  | Only the questions this session asked. |
| `-n`, `--limit` |  | At most this many; 0 for all. |
| `-p`, `--project` | `HOTBED_PROJECT` | Only this project's questions (default: HOTBED_PROJECT, else the session's project, else the one holding this checkout's repo). |
| `--all-projects` |  | Every project's questions. |
| `--t3code-thread-id` |  | Only questions associated with this T3 Code thread ID (across every session of that thread). When set without -p/--project, --all-projects, -s, or a checkout remote, lists across every project. |

### `hotbed question outbox`

A project's questions the user answered or dismissed that no agent has acknowledged yet, the newest answer first, along with the asking sessions and their T3 Code threads.

*MCP tool: `question_outbox` · uses `-s/--session`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `--asked-by` |  | Only the questions this session asked. |
| `-p`, `--project` | `HOTBED_PROJECT` | Only this project's questions (default: HOTBED_PROJECT, else the session's project, else the one holding this checkout's repo). |
| `--all-projects` |  | Every project's questions. |
| `--t3code-thread-id` |  | Only questions associated with this T3 Code thread ID (across every session of that thread). When set without -p/--project, --all-projects, -s, or a checkout remote, lists across every project. |

### `hotbed question projects`

Every project with questions: how many wait on the user, and on agents.

*MCP tool: `question_projects`*

### `hotbed question show ID`

A question with every change made to it: what, when, and by which session.

*MCP tool: `question_show`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `ID` |  | The question's number. |

### `hotbed question answer ID`

Answer a question for the user, which puts it in the outbox; or change the answer of one in the outbox. The user answers in the cockpit; an agent uses this only to pass on what the user said.

*MCP tool: `question_answer` · uses `-s/--session`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `ID` |  | The question's number. |
| `--pick` |  | The label of an option the user picked; one at most unless the question is multi_select. |
| `--other` |  | What the user wrote instead of picking, or besides: AskUserQuestion's "Other". |
| `--notes` |  | A note on the answer. |
| `--if-revision` |  | Refuse with CONFLICT unless the question is at this revision. |

### `hotbed question dismiss ID`

Dismiss a question for the user, open or answered in the outbox: it will get no answer. It goes to the outbox too, so its asker learns as much.

*MCP tool: `question_dismiss` · uses `-s/--session`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `ID` |  | The question's number. |
| `--reason` |  | Why it gets no answer. |
| `--if-revision` |  | Refuse with CONFLICT unless the question is at this revision. |

### `hotbed question revise ID`

Rewrite a question for the user, in any state but deleted: the user does this in the cockpit; an agent only to pass on the user's words. An answer it has must still pick among its options. One question's JSON on stdin or --file, as question edit takes it.

*MCP tool: `question_revise` · uses `-s/--session` · reads JSON from stdin or `--file`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `ID` |  | The question's number. |
| `--if-revision` |  | Refuse with CONFLICT unless the question is at this revision. |

### `hotbed question reopen ID`

Return an answered, dismissed or handled question to the user, open again at the top of their order, its answer cleared: the user does this in the cockpit; an agent only when the user asks.

*MCP tool: `question_reopen` · uses `-s/--session`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `ID` |  | The question's number. |

### `hotbed question move ID`

Move an open question in the user's order.

*MCP tool: `question_move` · uses `-s/--session`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `ID` |  | The question's number. |
| `--before` |  | Just before this open question. |
| `--first` |  | First. |
| `--last` |  | Last. |

### `hotbed question ack [ID...]`

Acknowledge answers you have read and acted on: they leave the outbox, handled; all of them or, if one is not in the outbox, none.

*MCP tool: `question_ack` · uses `-s/--session`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `ID` |  | The questions whose answers you read. |

## `review`

Reviews of an exact version by reviewer agents.

### `hotbed review request`

Ask for a review of this checkout's exact version: from --base (default: where it left the remote's default branch) to --head (default: HEAD, or a snapshot of uncommitted changes), pinned under refs/hotbed/reviews so git keeps it. Names the implementer's exact model (--model, or inherited from the session). Prints the review and instructions to conduct it using T3 Code's orchestrator sub-agent facility (default reviewer configured in OrgControllerConfig / Settings, built-in default: Claude claude-opus-5-5).

*MCP tool: `review_request` · uses `-s/--session`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `--title` |  | What it reviews, for people (default: the branch and commit). |
| `--instructions` |  | What the reviewer should look at, or for. |
| `--instructions-file` |  | Read `--instructions` from this file (`-` for stdin). |
| `--base` |  | The commit the changes are from: on the command line, a ref (default: where HEAD left the remote's default branch), which the client resolves. |
| `--head` |  | The commit to review: on the command line, a ref (default: HEAD, or, with uncommitted changes, a snapshot of them), which the client resolves and pins. |
| `--model` | `HOTBED_MODEL` | Exact model ID of the implementer (e.g. gemini-4-neon, claude-opus-4-6). Falls back to the implementer session's model if set; required if neither is set. |
| `--subagent` |  | Optional sub-agent label/role of the implementer when spawned inside a session. |
| `--implementer-session` |  | Optional implementer session ID if a different session requested the review on the implementer's behalf (defaults to session_id). |
| `--whole` |  | Review the whole tree at head, not its changes from a base. |

### `hotbed review ls`

A project's reviews (default: this session's project, or the one holding this checkout's repo), or every project's, newest first, with their findings counted.

*MCP tool: `review_ls` · uses `-s/--session`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `-p`, `--project` | `HOTBED_PROJECT` | Only this project's (default: HOTBED_PROJECT, else the session's project, else the one holding this checkout's repo). |
| `--all-projects` |  | Every project's reviews. |
| `--state` |  | Only reviews in this state (repeatable); none for all. |
| `-n`, `--limit` |  | At most this many, newest first; 0 for all. |

### `hotbed review show ID`

A review: its version, implementer, reviewers, findings (with locations, decisions and responses) and every event.

*MCP tool: `review_show`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `ID` |  | The review's number. |

### `hotbed review link ID`

The review's page in the cockpit, to share with the user in chat (never include Hotbed review links or review numbers in PR descriptions; describe reviews in general terms instead).

*MCP tool: `review_link`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `ID` |  | The review's number. |

### `hotbed review start ID`

Reviewer: claim or join a review with your exact model (--model); several reviewers (and sub-agents in the same session) may review the same review. Returns the review with instructions for conducting it via T3 Code's orchestrator sub-agent facility (default configured in OrgControllerConfig / Settings) or directly as a delegated reviewer sub-agent.

*MCP tool: `review_start` · uses `-s/--session`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `ID` |  | The review's number. |
| `--model` |  | The exact model doing the review, as its provider names it (claude-opus-5-5, gpt-6.2-astra), not its family. |
| `--subagent` |  | Optional sub-agent label/role when running as a sub-agent inside a session (e.g. verifying-reviewer, codex-exec). |
| `--new` |  | Start a new reviewer pass even if an identical (session, model, subagent) reviewer is already in progress. |

### `hotbed review findings ID`

Reviewer: report findings, as ReportFindings takes them ({"findings": [...]}, each with file, line, summary, failure_scenario, category, severity, short_summary, verdict), with "locations": [{path, start_line, end_line, excerpt}] besides; {"findings": []} says you found none. JSON on stdin or --file, or --from-report REPORT: a reviewer's whole report ending with that JSON in a fenced json hotbed-findings block, which the review keeps. Call it as often as you like.

*MCP tool: `review_findings` · uses `-s/--session` · reads JSON from stdin or `--file`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `ID` |  | The review's number. |
| `--report` |  | Instead of findings, the reviewer's whole report (Markdown), which the review keeps: its findings are the last fenced block opened with ```json hotbed-findings, holding {"findings": [...]} as findings here. For a reviewer that cannot call hotbed itself, such as one in a network-isolated sandbox, whose caller passes its report on. |
| `--from-report` |  | Read `--report` from this file (`-` for stdin). |
| `--reviewer` |  | Which reviewer pass (1-based Reviewer.id) is reporting; optional when unambiguous for this session. |
| `--model` |  | Optional model filter to disambiguate multiple active reviewers in one session. |
| `--subagent` |  | Optional sub-agent filter to disambiguate multiple active reviewers in one session. |

### `hotbed review finish ID`

Reviewer: finish your review pass, with a summary.

*MCP tool: `review_finish` · uses `-s/--session`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `ID` |  | The review's number. |
| `--summary` |  | What you found, in a few lines. |
| `--reviewer` |  | Which reviewer pass (1-based Reviewer.id) is ending; optional when unambiguous for this session. |
| `--model` |  | Optional model filter to disambiguate multiple active reviewers in one session. |
| `--subagent` |  | Optional sub-agent filter to disambiguate multiple active reviewers in one session. |

### `hotbed review fail ID`

Reviewer: end your review pass as failed, saying why.

*MCP tool: `review_fail` · uses `-s/--session`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `ID` |  | The review's number. |
| `--reason` |  | Why the review could not be done. |
| `--reviewer` |  | Which reviewer pass (1-based Reviewer.id) is ending; optional when unambiguous for this session. |
| `--model` |  | Optional model filter to disambiguate multiple active reviewers in one session. |
| `--subagent` |  | Optional sub-agent filter to disambiguate multiple active reviewers in one session. |

### `hotbed review cancel ID`

Withdraw a review that has not ended.

*MCP tool: `review_cancel` · uses `-s/--session`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `ID` |  | The review's number. |
| `--reason` |  | Why it is no longer wanted. |
| `--model` | `HOTBED_MODEL` | Exact model cancelling the review (defaults to the session's or implementer's model). |
| `--subagent` |  | Optional sub-agent label. |

### `hotbed review close ID`

Close a finished review after every finding has been resolved. A review closes by itself when it finishes with nothing to resolve or when its last open or accepted finding is resolved, so this is for closing by hand; on a review already closed it returns it as it is. Any deferred findings (such as pre-existing / out-of-diff issues acknowledged by the implementer) are submitted as normal board issues in the review's project and linked back to each finding.

*MCP tool: `review_close` · uses `-s/--session`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `ID` |  | The review's number. |
| `--reason` |  | Optional closing note. |
| `--model` | `HOTBED_MODEL` | Exact model ID of the closing agent (falls back to session/implementer model). |
| `--subagent` |  | Optional sub-agent label/role of the closing agent. |
| `--as-user` |  | Explicitly mark USER vs AGENT when closing from cockpit or CLI --as-user, which records the close as the human user's rather than an agent session's. |

### `hotbed review accept ID FINDING...`

Accept findings: you will act on them.

*MCP tool: `review_accept` · uses `-s/--session`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `ID` |  | The review's number. |
| `FINDING` |  | The findings' numbers (omit on `review reopen` to reopen a closed review). |
| `--reason` |  | What you will do. |
| `--model` | `HOTBED_MODEL` | Exact model ID of the deciding agent (falls back to session/implementer model). |
| `--subagent` |  | Optional sub-agent label/role of the deciding agent. |
| `--as-user` |  | Explicitly mark USER vs AGENT when deciding from cockpit or CLI --as-user, which records the decision as the human user's rather than an agent session's. |

### `hotbed review dismiss ID FINDING...`

Dismiss (reject) findings: you will not act on them, saying why.

*MCP tool: `review_dismiss` · uses `-s/--session` · also `reject`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `ID` |  | The review's number. |
| `FINDING` |  | The findings' numbers (omit on `review reopen` to reopen a closed review). |
| `--reason` |  | Why you will not act on them. |
| `--model` | `HOTBED_MODEL` | Exact model ID of the deciding agent (falls back to session/implementer model). |
| `--subagent` |  | Optional sub-agent label/role of the deciding agent. |
| `--as-user` |  | Explicitly mark USER vs AGENT when deciding from cockpit or CLI --as-user, which records the decision as the human user's rather than an agent session's. |

### `hotbed review wont-fix ID FINDING...`

Mark findings won't fix: intentionally left unfixed, saying why.

*MCP tool: `review_wont-fix` · uses `-s/--session`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `ID` |  | The review's number. |
| `FINDING` |  | The findings' numbers (omit on `review reopen` to reopen a closed review). |
| `--reason` |  | Why you will not fix them. |
| `--model` | `HOTBED_MODEL` | Exact model ID of the deciding agent (falls back to session/implementer model). |
| `--subagent` |  | Optional sub-agent label/role of the deciding agent. |
| `--as-user` |  | Explicitly mark USER vs AGENT when deciding from cockpit or CLI --as-user, which records the decision as the human user's rather than an agent session's. |

### `hotbed review fixed ID FINDING...`

Mark findings fixed, in a commit (default: HEAD), with the files it changed and notes if you like. A fixed finding is handled: the user can respond to it no more.

*MCP tool: `review_fixed` · uses `-s/--session`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `ID` |  | The review's number. |
| `FINDING` |  | The findings' numbers (omit on `review reopen` to reopen a closed review). |
| `--commit` |  | The full commit that fixed it: 40 or 64 hex digits. On the command line, a ref resolved in this checkout (default: HEAD; outside one, give it in full). |
| `--where` |  | Where, in that commit; optional. On the command line, PATH, PATH:LINE or PATH:LINE-END. Repeatable. |
| `--notes` |  | What the fixing agent says of the fix, Markdown; optional. |
| `--notes-file` |  | Read `--notes` from this file (`-` for stdin). |
| `--model` | `HOTBED_MODEL` | Exact model ID of the deciding agent (falls back to session/implementer model). |
| `--subagent` |  | Optional sub-agent label/role of the deciding agent. |
| `--as-user` |  | Explicitly mark USER vs AGENT when deciding from cockpit or CLI --as-user, which records the decision as the human user's rather than an agent session's. |

### `hotbed review invalid ID FINDING...`

Mark findings invalid: not real defects, with the evidence (Markdown, citing commits, files and lines as you like). The user may still dispute it.

*MCP tool: `review_invalid` · uses `-s/--session`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `ID` |  | The review's number. |
| `FINDING` |  | The findings' numbers (omit on `review reopen` to reopen a closed review). |
| `--evidence` |  | Invalid: why it is not a real defect (Markdown): what you checked, citing commits, files and lines; given only then. |
| `--evidence-file` |  | Read `--evidence` from this file (`-` for stdin). |
| `--model` | `HOTBED_MODEL` | Exact model ID of the deciding agent (falls back to session/implementer model). |
| `--subagent` |  | Optional sub-agent label/role of the deciding agent. |
| `--as-user` |  | Explicitly mark USER vs AGENT when deciding from cockpit or CLI --as-user, which records the decision as the human user's rather than an agent session's. |

### `hotbed review defer ID FINDING...`

Defer findings (e.g. pre-existing / out-of-diff issues) to be submitted as normal board issues when the review is closed.

*MCP tool: `review_defer` · uses `-s/--session`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `ID` |  | The review's number. |
| `FINDING` |  | The findings' numbers (omit on `review reopen` to reopen a closed review). |
| `--reason` |  | Optional context or note to include in the filed board issue. |
| `--model` | `HOTBED_MODEL` | Exact model ID of the deciding agent (falls back to session/implementer model). |
| `--subagent` |  | Optional sub-agent label/role of the deciding agent. |
| `--as-user` |  | Explicitly mark USER vs AGENT when deciding from cockpit or CLI --as-user, which records the decision as the human user's rather than an agent session's. |

### `hotbed review reopen ID [FINDING...]`

Reopen a closed review (with no finding IDs), or make decided findings (accepted, dismissed, won't fix, deferred, fixed or invalid) undecided again.

*MCP tool: `review_reopen` · uses `-s/--session`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `ID` |  | The review's number. |
| `FINDING` |  | The findings' numbers (omit on `review reopen` to reopen a closed review). |
| `--model` | `HOTBED_MODEL` | Exact model ID of the deciding agent (falls back to session/implementer model). |
| `--subagent` |  | Optional sub-agent label/role of the deciding agent. |
| `--as-user` |  | Explicitly mark USER vs AGENT when deciding from cockpit or CLI --as-user, which records the decision as the human user's rather than an agent session's. |

### `hotbed review respond ID`

Respond to a finding, or the review as a whole: a quick response, a comment, or both. Stamped as your bound agent session by default; pass --as-user to record a human user response.

*MCP tool: `review_respond` · uses `-s/--session`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `ID` |  | The review's number. |
| `--finding` |  | The finding it answers; 0 for the review as a whole. |
| `--quick` |  | A quick response to the finding. |
| `--comment` |  | What you say. |
| `--after` |  | When > 0, refuse with CONFLICT if the review already has events after this seq. |
| `--as-user` |  | Explicitly mark USER vs AGENT; if unspecified, inferred from session_id. --as-user records the response as the human user's, even with a session bound. |
| `--model` | `HOTBED_MODEL` | Exact model ID of the responding agent (falls back to session/implementer model). |
| `--subagent` |  | Optional sub-agent label/role of the responding agent. |
| `--step` |  | Optional 1-based walkthrough step index this response is anchored to. |
| `--hunk` |  | Optional DiffHunk.id this response is anchored to (e.g. H3). |
| `--path` |  | Optional file path in the reviewed diff this response is anchored to. |
| `--side` |  | Optional diff side ("additions" or "deletions") when line-anchored. |
| `--line` |  | Optional 1-based start line on line_side when line-anchored. |
| `--end-line` |  | Optional 1-based inclusive end line on line_side (defaults to start_line). |
| `--submission-id` |  | Reuse on retry of one submission. A different submission needs a new ID. |

### `hotbed review responses ID`

The responses to a review since you last asked (or --after N; --all for every one), the user's above all.

*MCP tool: `review_responses`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `ID` |  | The review's number. |
| `--after` |  | Events after this cursor, 0 for all (default: after the last ones this machine read). |
| `--all` |  | Every response, from the first. |

### `hotbed review walkthrough ID`

Attach or replace the narrative PR walkthrough for a review. Organizes the review's immutable base..head diff into ordered hunk-based narrative steps, with automatic noise filtering (imports, generated files, exact moves, and demoted boilerplate) gathered into the final "Other changes" step so 100% of the diff remains auditable.

*MCP tool: `review_walkthrough` · uses `-s/--session`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `ID` |  | The review's number. |
| `--model` | `HOTBED_MODEL` | Exact model ID authoring the walkthrough. |
| `--subagent` |  | Optional sub-agent label/role. |
| `--plan` |  | Local CLI/MCP: JSON narrative plan (steps with hunk_ids, notes, folds, and demoted hunks) compiled against the review's immutable base..head diff. |
| `--plan-file` |  | Read `--plan` from this file (`-` for stdin). |
| `--from-commits` |  | Local CLI/MCP: build steps from each commit in base..head, moving all filtered non-essential changes into the final "Other changes" step. |
| `--from-diff` |  | Local CLI/MCP: extract the immutable base..head diff with deterministic noise filtering (imports, generated files, exact moves -> final "Other changes" step) as an immediate walkthrough and indexed hunk manifest. |

### `hotbed review walkthrough-show ID`

Fetch the narrative PR walkthrough attached to a review.

*MCP tool: `review_walkthrough-show`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `ID` |  | The review's number. |

### `hotbed review submit ID`

Submit a batched PR review (optional verdict, optional overall comment, and any number of pending line/hunk/step/finding comments) atomically, notifying both the owning T3 Code thread (via hotbed daemon / t3bridge) and active sessions (via hotbed poll).

*MCP tool: `review_submit` · uses `-s/--session`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `ID` |  | The review's number. |
| `--verdict` |  | Overall review verdict (comment, request_changes, approve). |
| `--comment` |  | Overall review comment / summary (optional when inline comments or a verdict are given). |
| `--comments-json` |  | Local CLI/MCP: JSON array of ReviewCommentInput objects to submit in one batch. |
| `--comments-file` |  | Read `--comments-json` from this file (`-` for stdin). |
| `--as-user` |  | Explicitly mark USER vs AGENT; --as-user records the review as the human user's. |
| `--model` | `HOTBED_MODEL` |  |
| `--subagent` |  |  |
| `--submission-id` |  | Reuse on retry of one submission. A different submission needs a new ID. |

## `auth`

Manage centralized GitHub and Cloudflare credentials on the controller.

### `hotbed auth login-start`

Start a GitHub OAuth Device Flow on the controller and return the one-time user code and verification URL (use with `hotbed auth login --login-id`, or run `hotbed auth login` directly for the interactive flow).

*MCP tool: `auth_login-start`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `--name` |  | Credential name to save on completion (default "github"). |
| `--host` |  | GitHub host (default "github.com"). |
| `--repo` |  | Optional repo patterns ("owner/repo" or "owner/*") this credential covers. |
| `--scope` |  | Additional OAuth scopes beyond repo, read:org, gist. |
| `--client-id` |  | OAuth App client ID override (default: Hotbed's public OAuth App). |
| `--api-url` |  | Optional GitHub REST API base URL override. |
| `--oauth-url` |  | Optional GitHub OAuth base URL override (default https://<host>). |

### `hotbed auth login`

Log in to GitHub on the controller via OAuth Device Flow (like `gh auth login`) and store the resulting user token centrally for all workers, sessions, and commands.

*MCP tool: `auth_login` · waits (no short deadline)*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `--login-id` |  | Pending login handle from `auth login-start` (omit for interactive login). |
| `--name` |  | Credential name to save (local: used when starting interactive login). |
| `--host` |  | GitHub host (local: used when starting interactive login). |
| `--repo` |  | Optional repo patterns (local: used when starting interactive login). |
| `--scope` |  | Additional OAuth scopes (local: used when starting interactive login). |
| `--client-id` |  | OAuth App client ID override (local: used when starting interactive login). |
| `--api-url` |  | Optional API base URL override (local: used when starting interactive login). |
| `--oauth-url` |  | Optional OAuth base URL override (local: used when starting interactive login). |
| `-w`, `--web` |  | Open the verification URL in your browser automatically. |

### `hotbed auth set NAME`

Add or replace a centralized git token on the controller (for headless or CI setup; prefer `hotbed auth login` for interactive OAuth login). Secrets are stored write-only on the controller and never returned by list calls.

*MCP tool: `auth_set`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `NAME` |  | Unique credential name (lowercase letters, digits, dashes), e.g. github. |
| `--host` |  | Git host (default github.com). |
| `--repo` |  | Optional repo patterns ("owner/repo" or "owner/*") this credential covers; repeatable; omit for all repos on host. |
| `--token` |  | Access token (prefer --token-file - to read from stdin, which keeps it out of argv). |
| `--token-file` |  | Read `--token` from this file (`-` for stdin). |
| `--username` |  | Optional GitHub login name for display in `auth ls` and `gh auth status`. |
| `--api-url` |  | Optional GitHub REST/GraphQL API base URL override (default https://api.github.com). |

### `hotbed auth ls`

List centralized git credentials configured on the controller (metadata only; secrets are never returned).

*MCP tool: `auth_ls`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `--host` |  | Only credentials for this git host; empty for all. |

### `hotbed auth rm NAME`

Delete a centralized git credential from the controller.

*MCP tool: `auth_rm`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `NAME` |  | Name of the credential to delete. |

### `hotbed auth token REPO`

Mint a short-lived git access token for a repository URL or canonical remote (e.g. https://github.com/semistrict/hotbed.git), refreshing an expiring OAuth token automatically when needed.

*MCP tool: `auth_token`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `REPO` |  | Repository URL or canonical remote, e.g. https://github.com/semistrict/hotbed.git or github.com/semistrict/hotbed. |

### `hotbed auth api PATH`

Proxy a GitHub REST or GraphQL API request through the controller using its stored credentials so worker commands (`gh`) never need raw tokens.

*MCP tool: `auth_api`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `PATH` |  | API path starting with "/", e.g. /user, /repos/semistrict/hotbed/pulls, or /graphql. |
| `-X`, `--method` |  | HTTP method (default GET, or POST when body is set). |
| `--host` |  | GitHub host (default github.com). |
| `--repo` |  | Optional "owner/repo" hint for repo-scoped credential selection. |
| `--body` |  | Optional request body (e.g. JSON for POST/PATCH/GraphQL). |
| `-H`, `--header` |  | Additional request headers as "Key: Value" (Authorization/Cookie are ignored). |

### `hotbed auth cf login-start`

Start a Cloudflare OAuth2 Device Flow on the controller and return the one-time user code and verification URL (use with `hotbed auth cf login --login-id`, or run `hotbed auth cf login` directly for interactive login).

*MCP tool: `auth_cf_login-start`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `--name` |  | Credential name to save on completion (default "cloudflare"). |
| `--account-id` |  | Optional Cloudflare account ID to bind as default for workspaces. |
| `--scope` |  | Optional OAuth scopes override (defaults to Workers, Containers, D1, KV, R2, Pages, DNS, Account/User). |
| `--client-id` |  | OAuth client ID override (default: Cloudflare cf CLI public client ID). |
| `--api-url` |  | Optional Cloudflare API v4 base URL override. |
| `--oauth-url` |  | Optional Cloudflare OAuth base URL override (default https://dash.cloudflare.com). |

### `hotbed auth cf login`

Log in to Cloudflare on the controller via OAuth2 Device Flow and store the refreshable credential centrally for all workers and workspaces.

*MCP tool: `auth_cf_login` · waits (no short deadline)*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `--login-id` |  | Pending login handle from `auth cf login-start` (omit for interactive login). |
| `--name` |  | Credential name to save (local: used when starting interactive login). |
| `--account-id` |  | Optional default account ID (local: used when starting interactive login). |
| `--scope` |  | Optional OAuth scopes override (local: used when starting interactive login). |
| `--client-id` |  | OAuth client ID override (local: used when starting interactive login). |
| `--api-url` |  | Optional Cloudflare API base URL override (local: used when starting interactive login). |
| `--oauth-url` |  | Optional Cloudflare OAuth base URL override (local: used when starting interactive login). |
| `-w`, `--web` |  | Open the verification URL in your browser automatically. |

### `hotbed auth cf set NAME`

Add or replace a centralized Cloudflare API token on the controller. Secrets are stored write-only and never returned by list calls.

*MCP tool: `auth_cf_set`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `NAME` |  | Unique credential name (lowercase letters, digits, dashes), e.g. cloudflare. |
| `--token` |  | Cloudflare API token (prefer --token-file - to read from stdin). |
| `--token-file` |  | Read `--token` from this file (`-` for stdin). |
| `--account-id` |  | Default Cloudflare account ID (injected as CLOUDFLARE_ACCOUNT_ID in workspaces). |
| `--account-name` |  | Optional human-readable account name for display in `auth cf ls`. |
| `--email` |  | Optional email address for display in `auth cf ls`. |
| `--api-url` |  | Optional Cloudflare API v4 base URL override (default https://api.cloudflare.com/client/v4). |

### `hotbed auth cf ls`

List centralized Cloudflare credentials configured on the controller (metadata only; secrets are never returned).

*MCP tool: `auth_cf_ls`*

### `hotbed auth cf rm NAME`

Delete a centralized Cloudflare credential from the controller.

*MCP tool: `auth_cf_rm`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `NAME` |  | Name of the Cloudflare credential to delete. |

### `hotbed auth cf api PATH`

Proxy a Cloudflare v4 API request through the controller using its stored credentials so agents and scripts never need raw Cloudflare tokens.

*MCP tool: `auth_cf_api`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `PATH` |  | Cloudflare API v4 path starting with "/", e.g. /accounts or /user/tokens/verify. |
| `-X`, `--method` |  | HTTP method (default GET, or POST when body is set). |
| `--credential` |  | Optional credential name (defaults to "cloudflare" or the first configured credential). |
| `--body` |  | Optional request body (e.g. JSON for POST/PUT/PATCH). |
| `-H`, `--header` |  | Additional request headers as "Key: Value" (Authorization/Cookie are ignored). |

## `issue`

Report problems with hotbed itself.

### `hotbed issue report TITLE`

Report a problem with hotbed itself: what you did, what happened, what you expected, and the command or error. It becomes a task on the hotbed project's board. Search the board first (hotbed board read -p hotbed --text WORD): one already there is +1'd (hotbed board react ID thumbs_up), not reported again.

*MCP tool: `issue_report` · uses `-s/--session`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `TITLE` |  | One line: what is wrong. |
| `-m`, `--body` |  | What you did, what happened, what you expected; the command and error. |
| `--type` |  | Its kind, the task's type label: bug (when empty), or feature for a missing capability. |

## `memory`

Cross-agent memories shared across sessions and machines.

### `hotbed memory add`

Save a new memory, or supersede/consolidate existing ones (--supersede ID). Approved and active at once. Defaults to the active session's project; pass --global for cross-project learnings or --agent self (or --agent SLUG) for a persistent agent's private working memory. Give a --summary that says when it applies (session start lists it) and the --body/--body-file an agent reads with `hotbed memory get` once it does.

*MCP tool: `memory_add` · uses `-s/--session`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `--slug` |  | Lowercase kebab-case identifier, e.g. "subagent-model-neon" (max 64 chars). |
| `--title` |  | Short human title (optional; max 120 chars). |
| `--summary` |  | One line saying what the memory is about and when to read it, which every session start lists (required; <= 280 chars). |
| `--body` |  | The memory itself, in markdown, read with `hotbed memory get` once the summary applies (required; max 64 KiB). |
| `--body-file` |  | Read `--body` from this file (`-` for stdin). |
| `--tag` |  | Short lowercase tags for filtering and search (repeatable). |
| `--when-file` |  | Optional file/glob patterns that restrict delivery of this memory to projects whose repos match at least one pattern (repeatable, logical OR), e.g. "*.blood", "Cargo.toml", "wrangler.*", "fuzz/". Strongly recommended for cross-project language/toolchain --global memories so unrelated repos never receive or get woken by them. |
| `--global` |  | Propose as a global memory across all projects (default is project-local; avoid --global unless universal, and pair language/toolchain learnings with --when-file so unrelated repos are not notified). |
| `-p`, `--project` |  | Project to scope this memory to (default: the active session's project). |
| `--repo` |  | Optional repo within the project (default: this checkout's remote if held by the project). |
| `--supersede` |  | Existing approved memory IDs this proposal updates or consolidates (repeatable). |
| `--rationale` |  | Why this learning is being added and what triggered it (required for agents; stored as metadata only, not returned when reading memories in context). |
| `--model` |  | Exact model ID proposing this memory (optional). |
| `-a`, `--agent` |  | Scope this memory to a persistent agent (ID, slug, T3 thread ID, or `self` for this T3 thread's active persistent agent). |

### `hotbed memory propose`

Alias for `hotbed memory add`.

*MCP tool: `memory_propose` · uses `-s/--session`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `--slug` |  | Lowercase kebab-case identifier, e.g. "subagent-model-neon" (max 64 chars). |
| `--title` |  | Short human title (optional; max 120 chars). |
| `--summary` |  | One line saying what the memory is about and when to read it, which every session start lists (required; <= 280 chars). |
| `--body` |  | The memory itself, in markdown, read with `hotbed memory get` once the summary applies (required; max 64 KiB). |
| `--body-file` |  | Read `--body` from this file (`-` for stdin). |
| `--tag` |  | Short lowercase tags for filtering and search (repeatable). |
| `--when-file` |  | Optional file/glob patterns that restrict delivery of this memory to projects whose repos match at least one pattern (repeatable, logical OR), e.g. "*.blood", "Cargo.toml", "wrangler.*", "fuzz/". Strongly recommended for cross-project language/toolchain --global memories so unrelated repos never receive or get woken by them. |
| `--global` |  | Propose as a global memory across all projects (default is project-local; avoid --global unless universal, and pair language/toolchain learnings with --when-file so unrelated repos are not notified). |
| `-p`, `--project` |  | Project to scope this memory to (default: the active session's project). |
| `--repo` |  | Optional repo within the project (default: this checkout's remote if held by the project). |
| `--supersede` |  | Existing approved memory IDs this proposal updates or consolidates (repeatable). |
| `--rationale` |  | Why this learning is being added and what triggered it (required for agents; stored as metadata only, not returned when reading memories in context). |
| `--model` |  | Exact model ID proposing this memory (optional). |
| `-a`, `--agent` |  | Scope this memory to a persistent agent (ID, slug, T3 thread ID, or `self` for this T3 thread's active persistent agent). |

### `hotbed memory ls`

List memories (compact metadata without full body). Defaults to approved memories for global + active project (+ this persistent agent's own memories when run from a persistent agent session). Pass --agent self or --agent SLUG to list only one persistent agent's memories.

*MCP tool: `memory_ls` · uses `-s/--session`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `--state` |  | Filter by state (repeatable); default is approved. |
| `--scope` |  | Filter by scope: global, project, or agent; omit for global + active project (+ own agent memories when in a persistent agent session). |
| `-p`, `--project` | `HOTBED_PROJECT` | Only memories for this project (with global unless --scope project). |
| `--all-projects` |  | List memories across global and every project. |
| `--tag` |  | Filter by tag. |
| `-q`, `--query` |  | Case-insensitive substring search across slug, title, summary, tags, and body. |
| `--sort` |  | Sort order: rank, newest, oldest, updated, or slug. |
| `-n`, `--limit` |  | Maximum memories to return; 0 for all. |
| `-a`, `--agent` |  | List memories scoped to this persistent agent (ID, slug, T3 thread ID, or `self` for this T3 thread's active persistent agent). |

### `hotbed memory get REF...`

Fetch the full markdown body of one or more memories by slug or ID (e.g. `subagent-model-neon`, `global/subagent-model-neon`, `hotbed/slug`, `agent/slug`, `agent:storage-expert/slug`, or `12`).

*MCP tool: `memory_get` · uses `-s/--session`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `REF` |  | Memory IDs or slugs (e.g. 12, subagent-model-neon, global/slug, hotbed/slug, agent/slug, agent:storage-expert/slug). |
| `-p`, `--project` | `HOTBED_PROJECT` | Project to resolve bare slugs against (default: active session or checkout project). |

### `hotbed memory show REF`

Show one memory with its full body, provenance, supersession links, and complete revision history.

*MCP tool: `memory_show` · uses `-s/--session`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `REF` |  | Memory ID or slug (e.g. 12, subagent-model-neon, global/slug, hotbed/slug, agent/slug, agent:storage-expert/slug). |
| `-p`, `--project` | `HOTBED_PROJECT` | Project to resolve a bare slug against. |

### `hotbed memory edit ID`

Edit a memory in any way (slug, title, summary, body, tags, scope, repo, or rationale). Unspecified fields stay unchanged unless --replace-content or a clear flag is passed.

*MCP tool: `memory_edit` · uses `-s/--session`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `ID` |  | Memory ID to edit. |
| `--slug` |  | Lowercase kebab-case identifier, e.g. "subagent-model-neon" (max 64 chars). |
| `--title` |  | Short human title (optional; max 120 chars). |
| `--summary` |  | One line saying what the memory is about and when to read it, which every session start lists (required; <= 280 chars). |
| `--body` |  | The memory itself, in markdown, read with `hotbed memory get` once the summary applies (required; max 64 KiB). |
| `--body-file` |  | Read `--body` from this file (`-` for stdin). |
| `--tag` |  | Short lowercase tags for filtering and search (repeatable). |
| `--when-file` |  | Optional file/glob patterns that restrict delivery of this memory to projects whose repos match at least one pattern (repeatable, logical OR), e.g. "*.blood", "Cargo.toml", "wrangler.*", "fuzz/". Strongly recommended for cross-project language/toolchain --global memories so unrelated repos never receive or get woken by them. |
| `--global` |  | Change scope to global (shared across all projects). |
| `-p`, `--project` |  | Change scope to this project. |
| `--if-revision` |  | Refuse with CONFLICT unless the memory is at this revision. |
| `--replace-content` |  | Replace all content fields (slug, title, summary, body, tags) with the provided content instead of merging only non-empty fields. |
| `--clear-title` |  | Clear the optional title. |
| `--replace-tags` |  | Replace tags with the provided --tag list (omit --tag to clear all tags). |
| `--repo` |  | Set or clear ("") the optional repo within a project-scoped memory. |
| `--rationale` |  | Set or clear ("") the provenance rationale. |
| `-a`, `--agent` |  | Change scope to this persistent agent (ID, slug, T3 thread ID, or `self`). |
| `--replace-when-files` |  | Replace when_files with the provided --when-file list (omit --when-file to clear all filters). |

### `hotbed memory promote ID`

Promote a project-specific or agent-scoped memory to a global memory shared across all projects.

*MCP tool: `memory_promote` · uses `-s/--session`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `ID` |  | Memory ID to edit. |
| `--slug` |  | Lowercase kebab-case identifier, e.g. "subagent-model-neon" (max 64 chars). |
| `--title` |  | Short human title (optional; max 120 chars). |
| `--summary` |  | One line saying what the memory is about and when to read it, which every session start lists (required; <= 280 chars). |
| `--body` |  | The memory itself, in markdown, read with `hotbed memory get` once the summary applies (required; max 64 KiB). |
| `--body-file` |  | Read `--body` from this file (`-` for stdin). |
| `--tag` |  | Short lowercase tags for filtering and search (repeatable). |
| `--when-file` |  | Optional file/glob patterns that restrict delivery of this memory to projects whose repos match at least one pattern (repeatable, logical OR), e.g. "*.blood", "Cargo.toml", "wrangler.*", "fuzz/". Strongly recommended for cross-project language/toolchain --global memories so unrelated repos never receive or get woken by them. |
| `--if-revision` |  | Refuse with CONFLICT unless the memory is at this revision. |
| `--replace-content` |  | Replace all content fields (slug, title, summary, body, tags) with the provided content instead of merging only non-empty fields. |
| `--clear-title` |  | Clear the optional title. |
| `--replace-tags` |  | Replace tags with the provided --tag list (omit --tag to clear all tags). |
| `--repo` |  | Set or clear ("") the optional repo within a project-scoped memory. |
| `--rationale` |  | Set or clear ("") the provenance rationale. |
| `--replace-when-files` |  | Replace when_files with the provided --when-file list (omit --when-file to clear all filters). |

### `hotbed memory archive ID`

Archive an active memory so it is no longer returned on session start; history is preserved and it can be restored.

*MCP tool: `memory_archive` · uses `-s/--session`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `ID` |  | Active memory ID to archive. |
| `--reason` |  | Why it is being archived (required for agents on shared memories; optional for agent-scoped memories). |
| `--if-revision` |  |  |

### `hotbed memory restore ID`

Restore an archived, rejected, or withdrawn memory back to active.

*MCP tool: `memory_restore` · uses `-s/--session`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `ID` |  | Archived, rejected, or withdrawn memory ID to restore. |
| `--if-revision` |  |  |

### `hotbed memory rm ID`

Permanently remove a memory and its revision history.

*MCP tool: `memory_rm` · uses `-s/--session`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `ID` |  | Memory ID to permanently remove. |
| `--if-revision` |  | Refuse with CONFLICT unless the memory is at this revision. |

### `hotbed memory move ID`

Move an approved memory in the user's startup priority order.

*MCP tool: `memory_move` · uses `-s/--session`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `ID` |  | Approved memory ID to move. |
| `--before` |  | Just before this approved memory. |
| `--first` |  | First. |
| `--last` |  | Last. |

## `cloud`

Provision, list, update, or destroy rented cloud workers (Vultr, AWS).

### `hotbed cloud offers`

The plans that can be rented, by region, with their hourly prices: what Vultr has in stock, and what AWS offers (AWS says whether it has one free only as it is ordered).

*MCP tool: `cloud_offers`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `--region` |  | Only plans in this region, such as ewr (New Jersey); every region's when empty. |
| `--provider` |  | Only this provider's plans: vultr or aws. Empty for every provider whose secret is set. |

### `hotbed cloud create`

Rent a server and make it a worker. It takes some 10 to 20 minutes: the provider installs the server, then its first boot sets it up and joins it (hotbed cloud ls shows how far it got). It is deleted once it has had no work for --idle-destroy-after, once it has existed for --max-lifetime whatever runs on it, or by hotbed cloud destroy. An AWS node is reserved: it takes only the runs that name it (hotbed run --node HOST). Needs the cloud secrets (hotbed cloud secrets).

*MCP tool: `cloud_create` · uses `-s/--session`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `--plan` |  | A plan of hotbed cloud offers (default: Vultr's vbm-6c-32gb-amd, the EPYC 4245P; AWS's r8id.2xlarge). |
| `--region` |  | Its region (default: Vultr's ewr, New Jersey; AWS's us-east-2, Ohio). |
| `--idle-destroy-after` |  | How long it may have no work before it is deleted, such as 30m or 2h; 0 never (default 30m). Anything running on it counts as work, and its idle time starts only once all of it has ended: commands, dev servers, shells, base builds and freshens, forks and captures. |
| `--provider` |  | Who to rent from: vultr (the default) or aws. |
| `--max-lifetime` |  | Delete it this long after its order, whatever runs on it, such as 4h (default: 4h on AWS, at most 24h there; no limit on Vultr). It cannot be moved later: an AWS server also shuts itself down soon after, in case the controller cannot delete it. |

### `hotbed cloud ls`

Cloud nodes: those that exist (being made, up, or being deleted), and with all, the deleted and failed ones of the last days.

*MCP tool: `cloud_ls`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `--all` |  | Deleted and failed ones too. |

### `hotbed cloud update HOSTNAME`

Change a cloud node's settings after creation, such as how long it may sit idle before its server is deleted.

*MCP tool: `cloud_update`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `HOSTNAME` |  | Its host name. |
| `--idle-destroy-after` |  | How long it may have no work before its server is deleted, such as 30m or 2h; 0 never. Anything running on it counts as work, and its idle time starts only once all of it has ended: commands, dev servers, shells, base builds and freshens, forks and captures. |

### `hotbed cloud destroy HOSTNAME`

Live-migrate any active workspaces, running jobs, and sandboxes off a cloud node first (unless --force is passed), then delete its server to stop billing and retire the node.

*MCP tool: `cloud_destroy` · uses `-s/--session` · waits (no short deadline)*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `HOSTNAME` |  | Its host name. |
| `--force` |  | Skip live-migrating workspaces/sandboxes off the node and destroy the server immediately. |

### `hotbed cloud set-secret NAME`

Set a secret cloud nodes are made with: vultr (the Vultr API key), aws (AWS_ACCESS_KEY_ID= and AWS_SECRET_ACCESS_KEY= lines), cladefsd-env (cladefsd's environment file: CLADEFSD_BUCKET, CLADEFSD_TOKEN and the bucket's AWS_* credentials), cladefs-master-key (the cladefs master key file), or, optional, ssh-authorized-keys (public keys that may SSH in as root; without them no cloud node listens on port 22). Stored write-only on the controller: no call returns it.

*MCP tool: `cloud_set-secret`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `NAME` |  | vultr, aws, cladefsd-env, cladefs-master-key or ssh-authorized-keys. |
| `--value` |  | Its value (prefer --file - to read it from stdin, which keeps it out of the command line). |
| `--file` |  | Read `--value` from this file (`-` for stdin). |

### `hotbed cloud secrets`

The cloud secrets, and which are set (never their values).

*MCP tool: `cloud_secrets`*

### `hotbed cloud rm-secret NAME`

Remove a cloud secret.

*MCP tool: `cloud_rm-secret`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `NAME` |  |  |

## `ci`

Run and inspect GitHub-compatible CI workflows and surgical DAG reruns.

### `hotbed ci run`

Start a GitHub-compatible CI workflow run from a workflow YAML file.

*MCP tool: `ci_run` · uses `-s/--session`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `-p`, `--project` | `HOTBED_PROJECT` | Project owning the CI run (defaults to HOTBED_PROJECT or the current checkout's project). |
| `-r`, `--repo` | `HOTBED_REPO` | Repo ID to check out in workspaces (defaults to project's repo or checkout remote). |
| `--workflow-yaml` |  | Inline GitHub Actions workflow YAML (CLI: pass --workflow PATH to read from disk). |
| `--workflow` |  | Read `--workflow-yaml` from this file (`-` for stdin). |
| `--workflow-file` |  | Workflow file path label (e.g. .github/workflows/ci.yml). |
| `--ref` |  | Git ref to test (default: refs/heads/main). |
| `--sha` |  | Specific git commit SHA to check out (optional). |
| `--event` |  | GitHub event name (default: workflow_dispatch). |
| `--job` |  | Optional single job key to execute (plus its upstream needs: dependencies). |
| `--env` |  | Extra KEY=VALUE environment variables injected into every job. |
| `--keep-on-fail` |  | Preserve failed workspaces for live debugging via `hotbed shell` (default: true). |
| `--keep-workspace` |  | Keep job workspaces alive even after passing. |
| `--exclude-job` |  | Job keys to skip when materializing this run (repeatable, e.g. --exclude-job macos). |
| `--fresh` |  | Run independently, bypassing branch batching and reuse of prior passing results. |
| `--input` |  | Workflow dispatch inputs as KEY=VALUE (repeatable, e.g. --input cladefsd=false). |

### `hotbed ci ls`

List recent CI workflow runs for the project (or every project with --all).

*MCP tool: `ci_ls` · uses `-s/--session`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `-p`, `--project` | `HOTBED_PROJECT` | Project to scope runs to (omit with --all for every project). |
| `-a`, `--all` |  | List runs across all projects. |
| `-n`, `--limit` |  | Maximum runs to return (default: 50). |
| `--sha` |  | Optional git commit SHA (full or prefix) to filter runs by. |
| `-r`, `--repo` |  | Optional repo ID to filter runs by (resolves its project when --project is omitted). |

### `hotbed ci show RUN-ID`

Inspect a CI workflow run: DAG jobs, matrix cells, step timings, critical path, annotations, and archived R2 blob pointers.

*MCP tool: `ci_show`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `RUN-ID` |  | Workflow run ID. |

### `hotbed ci rerun-node RUN-ID`

Surgically rerun an individual DAG node, single matrix cell, downstream subgraph, or failed nodes of an existing run, reusing upstream outputs and artifacts from R2.

*MCP tool: `ci_rerun-node`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `RUN-ID` |  | Existing workflow run ID. |
| `--mode` |  | Rerun scope: single (default), downstream, or failed. |
| `--job` |  | Target job key in the DAG (e.g. "test"). |
| `--job-id` |  | Optional exact matrix cell job ID (e.g. "ci-abc123/test-1") to rerun only one cell. |
| `--env` |  | Extra KEY=VALUE environment variable overrides for this rerun. |
| `--step-override` |  | Override step commands as "<0-based-index>=<shell script>". |
| `--vm-cpus` |  | Override VM vCPU count for the rerun node(s) (0 = default). |
| `--vm-mem` |  | Override VM RAM (e.g. 32G; 0 = default). |
| `--arch` |  | Override target architecture (e.g. amd64, arm64). |
| `--keep-on-fail` |  | Keep workspace alive if this rerun fails (default: true). |
| `--keep-workspace` |  | Keep workspace alive even if this rerun succeeds. |

### `hotbed ci cancel RUN-ID`

Cancel an active CI workflow run and stop its running workspace commands.

*MCP tool: `ci_cancel`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `RUN-ID` |  | Workflow run ID to cancel. |

### `hotbed ci log RUN-ID`

Read logs for a CI job: streams live output while running or decompresses directly from R2 object storage once archived.

*MCP tool: `ci_log`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `RUN-ID` |  | Workflow run ID. |
| `--job-id` |  | Specific job ID within the run (defaults to the first job). |
| `--after-offset` |  | Byte offset to start reading from. |
| `--max-bytes` |  | Maximum uncompressed bytes to return (default: 262144). |
| `--source` |  | Pin the read source across pages ("live" or "r2"); pass the previous response's source so cursor offsets stay valid if the job archives mid-paging. Empty picks archived "r2" when available, else "live". |
| `-n`, `--tail` |  | Return only the last N lines of the log (bounded by max_bytes) instead of paging forward from after_offset. Mutually exclusive with after_offset > 0. |

### `hotbed ci output RUN-ID`

Read hydrated job outputs for a CI job (transparently fetching large outputs offloaded to R2 object storage).

*MCP tool: `ci_output`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `RUN-ID` |  | Workflow run ID. |
| `--job-id` |  | Job ID whose outputs to hydrate. |
| `--name` |  | Specific output key (omit to hydrate all outputs of the job). |

### `hotbed ci artifacts RUN-ID`

List artifacts uploaded by actions/upload-artifact for a CI run.

*MCP tool: `ci_artifacts`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `RUN-ID` |  | Workflow run ID. |

### `hotbed ci download RUN-ID NAME`

Download or inspect an artifact uploaded by actions/upload-artifact for a CI run. Extracts the archive to --output (default: ./<name>), lists archive entries with --list, prints a single file to stdout with --file, or saves the raw tar with --raw.

*MCP tool: `ci_download` · waits (no short deadline)*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `RUN-ID` |  | Workflow run ID. |
| `NAME` |  | Artifact name uploaded by actions/upload-artifact. |
| `-o`, `--output` |  | Local directory to extract into (default: ./<name>), or file path with --raw. |
| `--list` |  | List files inside the artifact archive without extracting. |
| `--file` |  | Print a single file from inside the artifact archive to stdout (e.g. --file torture.log). |
| `--raw` |  | Save the raw .tar archive instead of extracting it (default: ./<name>.tar). |

### `hotbed ci gc`

Sweep expired CI logs, large outputs, and artifacts from R2 object storage.

*MCP tool: `ci_gc`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `--dry-run` |  | Report what would be deleted without modifying R2. |
| `--max-age-days` |  | Delete CI objects older than this many days (0 = default 14d). |
| `--max-objects` |  | Maximum objects to scan in this pass (0 = default 5000). |

### `hotbed ci register NAME`

Register (or update) a named GitHub-compatible CI workflow for a project/repo, enabling manual triggers, cron schedule execution, and Cockpit visibility.

*MCP tool: `ci_register` · uses `-s/--session`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `NAME` |  | Short workflow slug within the project (e.g. "ci", "nightly", "hunt", "release"). |
| `-p`, `--project` | `HOTBED_PROJECT` | Project owning the registered workflow. |
| `-r`, `--repo` | `HOTBED_REPO` | Canonical repo ID (defaults to project's repo or checkout remote). |
| `--workflow-yaml` |  | Inline GitHub Actions workflow YAML (CLI: pass --workflow PATH to read from disk). |
| `--workflow` |  | Read `--workflow-yaml` from this file (`-` for stdin). |
| `--workflow-file` |  | Workflow file path label (e.g. .github/workflows/ci.yml). |
| `--ref` |  | Default git ref to run against when triggered (default: refs/heads/main). |
| `--paused` |  | Register paused so cron schedules do not auto-fire until unpaused. |
| `--keep-on-fail` |  | Preserve failed workspaces for live debugging (default: true). |
| `--exclude-job` |  | Job keys to exclude on every triggered or scheduled run of this workflow (repeatable, e.g. --exclude-job macos). |

### `hotbed ci workflows`

List registered CI workflows for the project (or every project with --all).

*MCP tool: `ci_workflows` · uses `-s/--session`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `-p`, `--project` | `HOTBED_PROJECT` | Project to scope workflows to (omit with --all for every project). |
| `-a`, `--all` |  | List registered workflows across all projects. |

### `hotbed ci trigger NAME`

Trigger a new CI run from a registered workflow definition.

*MCP tool: `ci_trigger` · uses `-s/--session`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `NAME` |  | Registered workflow name to trigger. |
| `-p`, `--project` | `HOTBED_PROJECT` | Project owning the registered workflow. |
| `--ref` |  | Override git ref for this run (defaults to workflow's default_ref). |
| `--sha` |  | Optional git commit SHA to test. |
| `--event` |  | GitHub event name (default: workflow_dispatch). |
| `--job` |  | Optional single job key to execute (plus its upstream needs: dependencies). |
| `--env` |  | Extra KEY=VALUE environment variables injected into every job. |
| `--keep-workspace` |  | Keep job workspaces alive even after passing. |
| `--exclude-job` |  | Additional job keys to exclude on this run (merged with the workflow's exclude_jobs). |
| `--fresh` |  | Run independently, bypassing branch batching and reuse of prior passing results. |
| `--input` |  | Workflow dispatch inputs as KEY=VALUE (repeatable, e.g. --input cladefsd=false). |

### `hotbed ci unregister NAME`

Unregister a previously registered CI workflow definition.

*MCP tool: `ci_unregister` · uses `-s/--session`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `NAME` |  | Registered workflow name to remove. |
| `-p`, `--project` | `HOTBED_PROJECT` | Project owning the registered workflow. |

### `hotbed ci webhook add`

Create a GitHub webhook for a project so GitHub push, pull_request, and check_run events trigger matching registered CI workflows and report status checkmarks (Commit Statuses or GitHub App Check Runs) back to GitHub.

*MCP tool: `ci_webhook_add` · uses `-s/--session`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `-p`, `--project` | `HOTBED_PROJECT` | Project owning the webhook (defaults to HOTBED_PROJECT or checkout project). |
| `-r`, `--repo` | `HOTBED_REPO` | Repo ID within the project (defaults to the project's primary repo). |
| `--github-repo` |  | GitHub "owner/repo" (inferred from the project's repo URL when omitted). |
| `--github-host` |  | GitHub hostname (default: github.com). |
| `--report-mode` |  | Check reporting mode: "auto" (Check Runs if App configured, else Commit Statuses), "status", "check_run", or "none". |
| `--secret` |  | Custom HMAC-SHA256 webhook signing secret (randomly generated when omitted). |
| `--app-id` |  | Optional GitHub App ID for Check Runs API reporting and inline annotations. |
| `--installation-id` |  | Optional GitHub App Installation ID (also auto-detected from webhook deliveries). |
| `--app-private-key` |  | Optional GitHub App RSA private key PEM (PKCS#1 or PKCS#8). |
| `--app-private-key-file` |  | Read `--app-private-key` from this file (`-` for stdin). |
| `--allow-fork-prs` |  | Allow pull_request webhooks from forks to trigger runs (default: false). |
| `--install` |  | Automatically install the webhook on GitHub via stored git credentials. |

### `hotbed ci webhook ls`

List configured GitHub CI webhooks for the project (or all projects with --all).

*MCP tool: `ci_webhook_ls` · uses `-s/--session`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `-p`, `--project` | `HOTBED_PROJECT` | Project to filter by (defaults to HOTBED_PROJECT or checkout project). |
| `--all` |  | List webhooks across all projects. |

### `hotbed ci webhook show ID`

Show a GitHub CI webhook's URL, status, and latest delivery diagnostics.

*MCP tool: `ci_webhook_show`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `ID` |  | Webhook ID. |

### `hotbed ci webhook update ID`

Update a GitHub CI webhook's active state, reporting mode, GitHub App credentials, fork PR policy, or rotate its signing secret.

*MCP tool: `ci_webhook_update`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `ID` |  | Webhook ID to update. |
| `--active` |  | Enable or pause webhook delivery handling. |
| `--allow-fork-prs` |  | Allow or block pull_request webhooks from forks. |
| `--report-mode` |  | Change reporting mode ("auto", "status", "check_run", or "none"). |
| `--app-id` |  | Set or replace the GitHub App ID. |
| `--installation-id` |  | Set or replace the GitHub App Installation ID. |
| `--app-private-key` |  | Set or replace the GitHub App RSA private key PEM (PKCS#1 or PKCS#8). |
| `--app-private-key-file` |  | Read `--app-private-key` from this file (`-` for stdin). |
| `--rotate-secret` |  | Rotate the webhook signing secret (returns the new secret in the response). |
| `--secret` |  | Set a specific custom webhook signing secret. |

### `hotbed ci webhook rm ID`

Remove a GitHub CI webhook (and optionally uninstall it from GitHub with --uninstall).

*MCP tool: `ci_webhook_rm`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `ID` |  | Webhook ID to remove. |
| `--uninstall` |  | Also delete the webhook from GitHub using stored git credentials (when github_hook_id is recorded). |

### `hotbed ci skip`

Mark CI jobs as unnecessary for a commit/tree (or active run) so Hotbed skips running them and reports them as skipped to GitHub immediately. Applies both to already-active runs (stopping running/queued matching jobs) and to future runs and dynamic matrix expansions for the same commit or Git tree.

*MCP tool: `ci_skip` · uses `-s/--session`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `-p`, `--project` | `HOTBED_PROJECT` | Project owning the CI run/commit (defaults to HOTBED_PROJECT or checkout project). |
| `-r`, `--repo` | `HOTBED_REPO` | Repo ID within the project (defaults to project's primary repo or checkout remote). |
| `--run` |  | Optional existing CI run ID to apply to (also binds to that run's commit/tree when present). |
| `--sha` |  | Commit SHA to bind this skip to (defaults to clean local git HEAD when omitted). |
| `--workflow` |  | Optional workflow slug or workflow name to restrict this skip to. |
| `--job` |  | Job key, display name, matrix job ID, or glob pattern (e.g. "test", "test (*linux*)") to skip (repeatable). |
| `--all` |  | Skip every job in matching workflows for this commit/tree/run. |
| `--reason` |  | Why these jobs are unnecessary (e.g. docs-only change, trivial rebase conflict, unaffected subsystem). |

### `hotbed ci skips`

List recorded CI job skip rules for the project (or all projects with --all).

*MCP tool: `ci_skips` · uses `-s/--session`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `-p`, `--project` | `HOTBED_PROJECT` | Project to scope skip rules to (omit with --all for every project). |
| `-a`, `--all` |  | List skip rules across all projects. |
| `--sha` |  | Optional commit or tree SHA (full or prefix) to filter skip rules by. |
| `-n`, `--limit` |  | Maximum skip rules to return (default: 50). |

### `hotbed ci unskip ID`

Remove a recorded CI job skip rule by ID.

*MCP tool: `ci_unskip`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `ID` |  | Skip rule ID to remove. |

### `hotbed ci covers [ARGS...]`

Name the CI jobs that run this command anyway before a change lands: the jobs of the repo's registered workflows (as the checkout has them) that its webhook runs on a pull request into any branch, or on a push to any branch, with one or more whole `run:` steps that are the command word for word (read as a shell reads them; in any order, each step once). Only what certainly runs counts: no job or step whose `if:` reads more than the event's name and the matrix, nothing downstream of a job that may be skipped, no dynamic matrix, deployment environment or non-Linux runner, no job the workflow excludes. A narrower command (one test, one target, an extra flag) matches no step. hotbed run refuses to queue a command this names, unless --allow-ci-step.

*MCP tool: `ci_covers` · uses `-s/--session`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `ARGS` |  | The command and its arguments, after --, as hotbed run would run them. |
| `-p`, `--project` | `HOTBED_PROJECT` | Project whose registered workflows to look in (defaults to the session's). |
| `-r`, `--repo` | `HOTBED_REPO` | Repo the command runs in (defaults to the checkout's). |

## `agent`

Manage persistent-identity agents across projects.

### `hotbed agent set`

Give this T3 Code session a persistent agent identity with a name and description, or update its existing active identity. Must be called from inside a T3 Code session. ONLY invoke when the user explicitly asks to create or update a persistent agent.

*MCP tool: `agent_set` · uses `-s/--session` · also `add`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `--name` |  | Display name of the persistent agent (required when creating; max 80 chars). |
| `-d`, `--description` |  | What this agent owns and when other agents should contact it (required when creating; max 1000 chars). |
| `--description-file` |  | Read `--description` from this file (`-` for stdin). |
| `--slug` |  | Lowercase kebab-case handle (optional; auto-derived from name when creating). |
| `--avatar-seed` |  | Optional seed for deterministic procedural avatar (max 128 chars). |
| `-p`, `--project` |  | Project this agent belongs to (default: active session or checkout project). |
| `--global` |  | Mark as cross-project (not tied to a single project). |
| `--rationale` |  | Why this agent identity is being set or updated (optional metadata). |

### `hotbed agent takeover REF`

Take over the role of an existing persistent agent (active or archived) from this T3 Code session. Rebinds the agent's T3 thread and session to this thread while keeping its slug, name, description, avatar, and message history. ONLY invoke when the user explicitly asks to take over a persistent agent.

*MCP tool: `agent_takeover` · uses `-s/--session`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `REF` |  | Existing persistent agent ID, slug, or previous T3 thread ID to take over. |
| `--reason` |  | Optional reason for taking over this role (e.g. fresh thread after compaction). |
| `--if-revision` |  | Refuse with CONFLICT unless the agent is at this revision. |

### `hotbed agent ls`

List persistent agents across all projects (active by default).

*MCP tool: `agent_ls` · uses `-s/--session`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `--state` |  | Filter by state (repeatable); default is active. |
| `-p`, `--project` |  | Filter to persistent agents associated with one project (default: all projects). |
| `-q`, `--query` |  | Case-insensitive substring search across slug, name, description, project, and thread ID. |
| `--sort` |  | Sort order: rank, name, newest, oldest, or updated. |
| `-n`, `--limit` |  | Maximum agents to return; 0 for all. |

### `hotbed agent show [REF]`

Show one persistent agent by ID, slug, or T3 thread ID (default: this T3 thread's agent), including provenance and revision history.

*MCP tool: `agent_show` · uses `-s/--session`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `REF` |  | Agent ID, slug, or T3 thread ID (omit for this T3 thread's persistent agent). |

### `hotbed agent edit [REF]`

Edit an existing persistent agent's name, description, slug, avatar seed, or project. Omit ref to edit this T3 thread's agent. To move an agent to a different T3 thread, run `hotbed agent takeover REF` from the new thread.

*MCP tool: `agent_edit` · uses `-s/--session`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `REF` |  | Agent ID, slug, or T3 thread ID (omit for this T3 thread's persistent agent). |
| `--name` |  |  |
| `-d`, `--description` |  |  |
| `--description-file` |  | Read `--description` from this file (`-` for stdin). |
| `--slug` |  |  |
| `--avatar-seed` |  |  |
| `--clear-avatar-seed` |  | Clear the custom avatar seed (reverts to default seed from thread ID / agent ID). |
| `-p`, `--project` |  | Move agent to this project. |
| `--global` |  | Clear the project association (cross-project). |
| `--if-revision` |  | Refuse with CONFLICT unless the agent is at this revision. |
| `--rationale` |  | Why this change was made (optional metadata). |

### `hotbed agent archive [REF]`

Archive (clear) an active persistent agent so it leaves the active roster; history is preserved and it can be restored. Omit ref for this T3 thread.

*MCP tool: `agent_archive` · uses `-s/--session` · also `clear`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `REF` |  | Agent ID, slug, or T3 thread ID (omit for this T3 thread's persistent agent). |
| `--reason` |  | Why it is being archived (optional). |
| `--if-revision` |  |  |

### `hotbed agent restore REF`

Restore an archived persistent agent back to active.

*MCP tool: `agent_restore` · uses `-s/--session`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `REF` |  | Archived agent ID, slug, or T3 thread ID to restore. |
| `--if-revision` |  |  |

### `hotbed agent rm REF`

Permanently remove a persistent agent, its messages, and its revision history.

*MCP tool: `agent_rm` · uses `-s/--session`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `REF` |  | Agent ID, slug, or T3 thread ID to permanently remove. |
| `--if-revision` |  |  |

### `hotbed agent move ID`

Move an active persistent agent in the startup roster order.

*MCP tool: `agent_move` · uses `-s/--session`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `ID` |  | Active persistent agent ID to move. |
| `--before` |  | Just before this active persistent agent. |
| `--first` |  | First. |
| `--last` |  | Last. |

### `hotbed agent send REF MESSAGE`

Send a message to an active persistent agent by ID, slug, or T3 thread ID. Delivers to the agent's T3 Code thread via the local hotbed daemon bridge (waking it if idle) and records a session event for its live session if any.

*MCP tool: `agent_send` · uses `-s/--session`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `REF` |  | Target persistent agent ID, slug, or T3 thread ID. |
| `MESSAGE` |  | Message text to deliver to the persistent agent. |

### `hotbed agent messages [REF]`

List recent messages sent to a persistent agent through Hotbed.

*MCP tool: `agent_messages` · uses `-s/--session`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `REF` |  | Persistent agent ID, slug, or T3 thread ID (omit for this T3 thread's agent). |
| `-n`, `--limit` |  | Maximum messages to return (default 50, max 200). |

## `bench`

Record, view, and compare structured benchmark and profiling results.

### `hotbed bench record`

Record a benchmark or profiling run, automatically capturing full session and git repository details. Pass structured JSON (Hotbed BenchmarkData or cladefs profiles/runs/*.json) on stdin or --file, or pass --metric flags directly. CLI flags (--title, --description, --expectations, --interpretation, --notes, --tag, --baseline, etc.) supplement or override the JSON.

*MCP tool: `bench_record` · uses `-s/--session` · reads JSON from stdin or `--file` · also `add`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `-p`, `--project` | `HOTBED_PROJECT` | Project to record into (default: HOTBED_PROJECT, else session's project, else checkout's project). |
| `--slug` |  | Optional unique kebab-case identifier (auto-generated from date and title if omitted). |
| `--kind` |  | Benchmark kind (e.g. benchmark, microbench, profile, e2e, simulation; default: benchmark). |
| `--title` |  | Short human-readable title (overrides JSON title if given). |
| `--tag` |  | Searchable tags (repeatable; merged with JSON tags). |
| `--description` |  | Freeform Markdown description of what was benchmarked and how. |
| `--description-file` |  | Read `--description` from this file (`-` for stdin). |
| `--expectations` |  | Freeform Markdown expectations, hypotheses, or target budgets. |
| `--expectations-file` |  | Read `--expectations` from this file (`-` for stdin). |
| `--interpretation` |  | Freeform Markdown interpretation of the benchmark results and takeaways. |
| `--interpretation-file` |  | Read `--interpretation` from this file (`-` for stdin). |
| `--notes` |  | Additional methodology notes or caveats. |
| `--notes-file` |  | Read `--notes` from this file (`-` for stdin). |
| `--command` |  | Exact command or script run to collect these numbers. |
| `--command-id` |  | Hotbed command ID if run through `hotbed run`. |
| `--ci-run` |  | CI run ID or URL associated with this measurement. |
| `--baseline` |  | Baseline run reference (numeric ID or slug) for A/B lineage. |
| `--pr` |  | Optional GitHub PR number (overrides JSON source.pr). |
| `--board-task` |  | Optional Hotbed board task ID (overrides JSON source.board_task). |
| `--model` |  | Exact model ID (default: inherited from session). |
| `--subagent` |  | Optional subagent label if recorded by a delegated subagent. |
| `--suite` |  | Suite name when recording quick inline metrics via --metric (default: "default"). |
| `--case` |  | Case name when recording quick inline metrics via --metric (default: "default"). |
| `--metric` |  | Quick inline metric flag (repeatable): "NAME=VALUE UNIT [lower\|higher\|info]", e.g. --metric "throughput=24617 ops/s higher". Allows recording without JSON. |
| `--host` |  | Environment host override (e.g. ubu1, vultr-ord-b92f). |
| `--isolated` |  | Mark run as executed under isolated benchmark mode (hotbed run --bench). |
| `--build-config` |  | Build configuration label (e.g. "bazel --config=release"). |

### `hotbed bench ls`

List recorded benchmark runs, newest first.

*MCP tool: `bench_ls` · uses `-s/--session` · also `list`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `-p`, `--project` | `HOTBED_PROJECT` | Only this project's benchmarks (default: HOTBED_PROJECT, else session's project, else checkout's). |
| `--all-projects` |  | Benchmarks across every project. |
| `--kind` |  | Filter by kind (e.g. benchmark, microbench, profile, e2e, simulation). |
| `--suite` |  | Filter to runs containing this suite. |
| `--tag` |  | Filter to runs containing all of these tags (repeatable). |
| `--branch` |  | Filter by git branch. |
| `--commit` |  | Filter by git commit prefix. |
| `--host` |  | Filter by environment host. |
| `--by-session` |  | Filter by recording session ID. |
| `--isolated` |  | Only show runs recorded with isolated_bench=true. |
| `-q`, `--query` |  | Free-text search across title, slug, prose, suites, cases, metrics, tags, git, and host. |
| `-n`, `--limit` |  | Maximum runs to return (default 50, max 200). |

### `hotbed bench show REF`

Show a recorded benchmark run in full by numeric ID or slug.

*MCP tool: `bench_show` · uses `-s/--session`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `REF` |  | Benchmark numeric ID (e.g. 42 or #42) or slug. |
| `-p`, `--project` | `HOTBED_PROJECT` | Optional project disambiguator when looking up by slug. |

### `hotbed bench compare BASELINE CANDIDATE`

Compare two recorded benchmark runs side by side by (suite, case, metric).

*MCP tool: `bench_compare` · uses `-s/--session` · also `cmp`, `diff`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `BASELINE` |  | Baseline benchmark run (numeric ID or slug). |
| `CANDIDATE` |  | Candidate benchmark run (numeric ID or slug). |
| `--suite` |  | Optional suite filter. |
| `--case` |  | Optional case name filter. |
| `-p`, `--project` | `HOTBED_PROJECT` | Optional project disambiguator when looking up by slug. |

### `hotbed bench edit REF`

Update a recorded benchmark run's freeform description, expectations, interpretation, notes, title, tags, or baseline reference.

*MCP tool: `bench_edit` · uses `-s/--session`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `REF` |  | Benchmark numeric ID (e.g. 42 or #42) or slug. |
| `--title` |  |  |
| `--description` |  |  |
| `--description-file` |  | Read `--description` from this file (`-` for stdin). |
| `--expectations` |  |  |
| `--expectations-file` |  | Read `--expectations` from this file (`-` for stdin). |
| `--interpretation` |  |  |
| `--interpretation-file` |  | Read `--interpretation` from this file (`-` for stdin). |
| `--notes` |  |  |
| `--notes-file` |  | Read `--notes` from this file (`-` for stdin). |
| `--baseline` |  |  |
| `--tag` |  | Replace tags when set (repeatable). |
| `--replace-tags` |  | Replace tags with the given --tag values (use alone to clear all tags). |
| `-p`, `--project` | `HOTBED_PROJECT` |  |

### `hotbed bench rm REF`

Permanently delete a recorded benchmark run by numeric ID or slug.

*MCP tool: `bench_rm` · uses `-s/--session` · also `delete`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `REF` |  | Benchmark numeric ID (e.g. 42 or #42) or slug. |
| `-p`, `--project` | `HOTBED_PROJECT` |  |

## `on-failure`

Start a T3 Code thread whenever a scheduled command or CI workflow fails.

### `hotbed on-failure add NAME`

Start a D7 or T3 Code thread whenever a job fails, or replace the watch of that name. Each failed run gets one thread, in a new git worktree of the T3 project; rerunning a CI run's jobs starts no other. A run cancelled, skipped or missed is no failure; one that could not start is.

*MCP tool: `on-failure_add` · uses `-s/--session`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `NAME` |  | Lowercase words joined by dashes, such as cladefs-nightly. |
| `--schedule` |  | A scheduled command (hotbed schedule ls). |
| `--workflow` |  | A registered CI workflow (hotbed ci workflows). |
| `-p`, `--project` | `HOTBED_PROJECT` | The CI workflow's project (default: HOTBED_PROJECT, else the session's project). A scheduled command has its own. |
| `--event` |  | Which triggers' runs count (repeatable; default: schedule): schedule, workflow_dispatch (started by hand), push or pull_request. |
| `--prompt` |  | What the thread is asked to do about the failure, after an account of it (default: find the cause and fix it). |
| `--prompt-file` |  | Read `--prompt` from this file (`-` for stdin). |
| `--host` |  | The machine whose T3 Code runs the threads (default: this one). Its hotbed daemon must be running. |
| `--dir` |  | The T3 Code project's folder on that machine (default: this checkout). |
| `--base` |  | What each thread's new worktree starts from (default: origin/ and the repo's branch). |
| `--provider` |  | T3 Code provider and model of the threads, given together (default: the T3 project's). |
| `--model` |  |  |
| `--option` |  | Model option as ID=VALUE, such as effort=high (repeatable; needs --model). |
| `--paused` |  | Record no failures until resumed. |
| `--d7-thread` |  | Start isolated D7 worktrees using this authorized source thread's project and settings. |
| `--d7-environment` |  | The D7 source thread's environment, when the ID alone is ambiguous. |

### `hotbed on-failure ls`

The failure watches, and each one's latest launch.

*MCP tool: `on-failure_ls`*

### `hotbed on-failure show NAME`

A failure watch and its launches: the failures, and the thread each got.

*MCP tool: `on-failure_show`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `NAME` |  | The failure watch's name. |

### `hotbed on-failure rm NAME`

Remove a failure watch and its launches; threads already started go on.

*MCP tool: `on-failure_rm`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `NAME` |  | The failure watch's name. |

### `hotbed on-failure pause NAME`

Record no failures until resumed, and start no thread for those waiting.

*MCP tool: `on-failure_pause`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `NAME` |  | The failure watch's name. |

### `hotbed on-failure resume NAME`

Watch again; failures while paused get no thread.

*MCP tool: `on-failure_resume`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `NAME` |  | The failure watch's name. |

### `hotbed on-failure launch NAME`

Start a thread now for the job's latest failed run, whatever triggered it: to try a watch out, or again after a launch failed. Refused when that run already has its thread.

*MCP tool: `on-failure_launch`*

| Argument / Flag | Env | Help |
| --- | --- | --- |
| `NAME` |  | The failure watch's name. |
