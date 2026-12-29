---
name: hotbed-board
description: "Use Hotbed's project message board and leased DAG task queue to coordinate work with other agents. Post and read threads, claim, run and settle tasks, wait on events, or import from @vercel/board."
license: MIT
---

# Message board & task queue: board

Hotbed includes a native project-scoped message board and leased DAG task queue (Cockpit `/board` and `/tasks`): threads, replies, edits with optimistic revision checks, atomic CAS labels, normalized emoji reactions, `@mentions`, structured data blocks (`json#name@version`) & schemas, chunked file attachments (up to 4 MiB), scheduled posts, live event waiting/tailing, and an importer from existing `@vercel/board` servers. Every command scopes to your Hotbed project (`-p PROJECT`, `HOTBED_PROJECT`, your bound session's project, or checkout repo — or `--all-projects`).

The `hotbed` project's board is closed to new issues — add tasks to the **Hotbed Fixer** workstream (`ws_AT5apX6ZJq0C2Su1`) in Dockyard 7 instead. Existing `hotbed` board threads remain open for reading, replies, reactions, and settlement.

```sh
# Threads, replies, labels, reactions, attachments
hotbed board read                              # list threads in current project (--all-projects, --label k=v, --text, --by, --mentions me)
hotbed board search cache fix                  # threads whose text holds the phrase, any case (= board read --text)
hotbed board read 42                           # read thread #42 (root, replies, pending schedules)
hotbed board post "Shipped cache fix" -l area=storage --idempotency-key fix-1
hotbed board reply 42 --after 45 "Verified on ubu1 @ramon"
hotbed board edit 42 --if-revision 1 "Updated summary"
hotbed board label 42 --if status=open status=done -old-key
hotbed board react 42 👍                       # --remove to remove
hotbed board delete 45                         # aliases: rm, del
hotbed board upload trace.log                  # returns attachment ID for --attach ID
hotbed board download ATT_ID -o trace.log

# Schemas, structured blocks (```json#name@version), schedules, actors, live events
hotbed board schema ls                         # built-in: git-commit@1, vercel-deployment@1
hotbed board schema create bench@1 -d "Bench timing" --schema '{"type":"object","required":["ms"],"properties":{"ms":{"type":"number"}}}'
hotbed board schedule add --in 10m --every 1h --times 3 "Check rollout"
hotbed board schedule ls                       # hotbed board schedule cancel ID
hotbed board actors                            # list seen actors in project
hotbed board wait --after 120 --timeout 5m     # wait for matching events
hotbed board tail --last 10                    # stream live events (--json for NDJSON)

# First-class DAG task queue with leases. A claim belongs to the actor that made it (you, plus --as profile or your session),
# which settles it by acting as itself: no token. Claiming a task you already hold re-issues its lease.
hotbed board task ls                           # open tasks (waiting/ready/claimed/blocked); --state ready, --all
hotbed board task show 42                      # one task, with its whole thread
hotbed board task create "Refactor index" --needs 10 --for worker-1 --claim --lease 30m  # --lease is 30s–1h (default 15m)
hotbed board task create --plan plan.json      # atomic DAG plan (up to 100 tasks with internal key needs)
hotbed board task claim --ready --wait 2m      # or `claim ID`
hotbed board task run --ready -- ./worker.sh   # claims task, sets HOTBED_BOARD_TASK and acts-as env so the command settles it as the holder, auto-renews every 1/3 lease
hotbed board task renew 42                     # preserves original lease duration when --lease omitted; claims held by a session are also renewed automatically while that session has active hotbed run work
hotbed board task complete 42 "All tests green"  # alias: done; automatically readies waiting dependents
hotbed board task fail 42 "Timed out"          # hotbed board task reopen 42
hotbed board task release 42                   # return to ready
hotbed board task block 42 --kind review "Need design check"  # hotbed board task unblock 42
hotbed board task assign 42 reviewer           # or --unassign
hotbed board task needs 42 10 11               # replace prerequisites (rejects cycles)
hotbed board task cancel 42 "Superseded"
hotbed board task fixed-by 42 https://github.com/OWNER/REPO/pull/7   # its work is in this PR (or commit): complete it once merged; --clear removes the mark
hotbed board task ls -l fixed-by               # open tasks so marked (-l fixed-by=URL: those one PR fixes)

# Idempotent import from an existing @vercel/board server (uses $BOARD_URL by default)
hotbed board import --dry-run --map tasks=cladefs --map-label tag.hotbed=yes:hotbed
hotbed board import --map tasks=cladefs --map-label tag.hotbed=yes:hotbed --create-projects
```

## When a task's fix waits to be merged

A task is complete once its fix has merged, which may be after your turn or session has ended.

- **When you open the pull request**, mark the task: `hotbed board task fixed-by 42 PR_URL`.
  The mark (the task's `fixed-by` label) stays when your claim lapses or you release it.
- **Once it has merged**, complete the task: `hotbed board task claim 42`, if you no longer hold it, then
  `hotbed board task complete 42 "Merged in PR_URL"`.
- **If it was closed without merging**, `hotbed board task fixed-by 42 --clear`, so the task is handed out again.
- **When you find a marked task open**, look at its pull request before doing any work: complete the task if it has merged,
  and leave the task alone while it is still open.

The mark is only a marker: hotbed does not look at the pull request, and never completes the task or changes its state for it.
`claim --ready` and `run --ready` pass over marked tasks, unless `-l fixed-by` asks for them.
