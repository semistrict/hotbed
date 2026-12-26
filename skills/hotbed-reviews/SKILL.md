---
name: hotbed-reviews
description: Ask reviewer agents (and the user) to review an exact version of a change through hotbed, conduct a review via T3 Code's orchestrator sub-agent facility (cluster-configured default reviewer, max 4 rounds), review one as a reviewer, and record each finding's decision. Use when asked to do a hotbed review, when a change needs review, or when given a hotbed review number.
license: MIT
---

# Reviews: asking reviewer agents, and the user

A review is of an exact version: the commits it names never move. Both the implementer's exact model
and every reviewer's exact model are recorded; multiple reviewers (in separate sessions or as
sub-agents sharing one session) can review the same review.

## Doing a hotbed review (default workflow)

When asked to do a hotbed review, request the review in the checkout and conduct it using **T3
Code's orchestrator sub-agent facility**, using the **cluster's configured default reviewer** printed
in `hotbed review request`'s `reminder` (configurable without code changes in Cockpit Settings →
Controller or `hotbed config set`; built-in default: `claudeAgent` / `claude-opus-5-5`) unless the
user asked for a different provider or model:

1. **Request the review** in the checkout to review (pins `base..head` under `refs/hotbed/reviews/`):

   ```sh
   hotbed review request --model gemini-4-neon --title "Retry on lost leases" --instructions "look for races"
                                    # --model names the implementer's exact model (or inherited from `session start --model`)
                                    # base: where HEAD left origin's default branch (--base REF, --whole)
                                    # head: HEAD, or a snapshot commit of uncommitted changes, pinned
   ```

2. **Delegate the review via T3 Code's orchestrator sub-agent facility** (never use native sub-agent
   tools for another provider/model):
   - Follow the `providerInstanceId` and `model` printed in `hotbed review request`'s `reminder`
     (or the user-requested provider/model).
   - Call `orchestrator_capabilities` to verify available providers/models.
   - Call `delegate_task` (via `tool_search` + `tool_call` if deferred, or `acp-mcp-call delegate_task`
     if T3 MCP tools are absent) with:
     - `role: "review"`
     - `mode: "async"`
     - `target: { providerInstanceId: "<from reminder>", model: "<from reminder>" }` (keep default
       `isolation: "shared"` so the reviewer can read the pinned commits in this checkout)
     - `task`: give the reviewer sub-agent the review `#ID`, the checkout path, the exact version
       (`git diff BASE HEAD`, or tree at `HEAD` for `--whole`), any review `--instructions`, and
       instructions to run `hotbed review start ID --model <model>`, inspect read-only without
       editing files, report findings with `hotbed review findings ID`, and finish with
       `hotbed review finish ID --summary "..."` (or end its report with a ` ```json hotbed-findings `
       fenced block if hotbed is unreachable from the sub-agent).
   - Both `hotbed review request` and `hotbed review start` return these instructions in `reminder`
     with the review's exact ID, commit range, and round number.
   - **Codex cyber-risk filter on browser/C++ reviews:** `gpt-6.2-astra` delegations can be refused
     immediately by OpenAI's cyber-risk filter when the brief stresses security, path traversal, or
     use-after-free in browser C++ (e.g. Chromium). Phrase the brief around correctness and object
     lifetimes instead, or fall back to a Claude code-reviewer.

3. **Limit review rounds (max 4) and converge**:
   - Run **at most 4 review rounds** for a change.
   - In **later rounds (rounds 3–4)**, explicitly instruct the reviewer sub-agent to focus **only on
     extremely important issues that truly must be fixed now and cannot be deferred** (critical
     correctness, crashes, data loss, security — skip nits, polish, and deferrable cleanups).
   - Remember that **every fix can introduce new bugs** — do not get pulled into an endless
     fix-and-re-review cycle. Defer non-critical or out-of-scope issues with `hotbed review defer`
     (filed as board issues when the review closes) or mark intentional tradeoffs `wont-fix`, and
     stop after at most 4 rounds.

4. **Triage findings and share the link** (the review closes by itself):

   ```sh
   hotbed poll                      # each reviewer's end arrives as an event; keep working meanwhile
   hotbed review show 7             # implementer, reviewers, findings (with locations, decisions, quick_by and responses)
   hotbed review accept 7 1 3 --reason "fixing"
   hotbed review defer 7 2 --reason "pre-existing outside this diff; track separately"
                                    # real pre-existing / out-of-diff issue: queued to be submitted as a
                                    # normal board issue when the review is closed
   hotbed review dismiss 7 5 --reason "not actionable"                # alias: reject
   hotbed review wont-fix 7 4 --reason "intentional tradeoff; documented"
   hotbed review fixed 7 1 --commit HEAD --where lease.go:80-95 --notes "renew holds the lock"
                                    # handled: the commit in full, the files and notes optional;
                                    # the user can respond to it no more (reopen if the fix fails)
   hotbed review invalid 7 3 --evidence "expiry checks the clock under the lock (lease.go:41)"
                                    # not a real defect, with Markdown evidence; the user may dispute it
                                    # once no finding is left open or accepted, the review closes by
                                    # itself (an accepted one waits on fixed, defer, wont-fix...) and
                                    # submits every deferred finding as a normal board issue; one that
                                    # finishes with no findings closes at once. Until then session start
                                    # and every poll remind you of its open and accepted findings.
                                    # (hotbed review close 7 still closes by hand, and on a closed review
                                    # returns it as it is; hotbed review reopen 7 with no finding IDs
                                    # reopens a closed review so findings can be reopened or a report attached.)
   hotbed review link 7             # the review's page in the cockpit: share with the user in chat only
   hotbed review responses 7        # the responses since you last read them (poll says when one comes)
   ```

   - **PR descriptions:** do **not** include Hotbed review links or review numbers in PR descriptions
     (they are internal to Hotbed); describe the reviews and what they covered in general terms instead.

## Conducting a review as the delegated reviewer

Each reviewer (in its own session, or as a sub-agent sharing the parent session) does the review
itself without spawning nested sub-agents:

```sh
hotbed review start 7 --model claude-opus-5-5 [--subagent round-one]
                                 # claim/join the review, naming your exact model ID (required);
                                 # multiple models or sub-agents may start on the same review
git diff BASE HEAD               # the commits are in the requester's checkout (refs/hotbed/reviews/HEAD)
hotbed review findings 7 [--reviewer 1] <<'EOF'
{"findings": [{"short_summary": "Lease renewal races expiry", "summary": "...", "failure_scenario": "...",
  "category": "correctness", "severity": "important", "verdict": "CONFIRMED", "file": "lease.go", "line": 88,
  "locations": [{"path": "renew.go", "start_line": 12, "end_line": 20, "excerpt": "..."}]}]}
EOF
hotbed review finish 7 [--reviewer 1] --summary "One race, one nit."   # or: hotbed review fail 7 --reason WHY
```

- When multiple reviewers are active in the same session (e.g. concurrent sub-agents sharing
  `T3CODE_THREAD_ID` / `HOTBED_SESSION`), pass `--reviewer ID` (or `--model` / `--subagent`) to
  `findings`, `finish` and `fail` so each finding and report is attributed to the right reviewer.
- A finding is ReportFindings' JSON (`short_summary` at most **60 characters**; severity `important`,
  `pre_existing` or `nit`; verdict `CONFIRMED`, `PLAUSIBLE` or none), with any number of `locations`
  besides, or none. Put the lines in `excerpt`: the cockpit shows them without the code. Flag real **pre-existing**
  (out-of-diff) issues noticed in surrounding code with `severity: "pre_existing"` — after the
  implementer triages them (marking real out-of-scope ones `hotbed review defer`, false positives
  `invalid`, etc.), the review, closing by itself once none is left open or accepted, submits every
  deferred finding as a normal board issue (ready task) in the project and links it back to the
  finding. Found nothing? Report `{"findings": []}`: the review's events say so.
- A reviewer that cannot reach hotbed (e.g. in a network-isolated sandbox) ends its report with its
  findings in a fenced block whose info string is `json hotbed-findings`, holding that same
  `{"findings": [...]}` (`[]` when none survive). Its caller records it with `--model` (and
  `--subagent` / `--reviewer` if sharing a session), and the review keeps the whole report for the
  cockpit:

  ```sh
  hotbed review start 7 --model claude-opus-5-5 --subagent claude-review
  hotbed review findings 7 --model claude-opus-5-5 --from-report report.md
  hotbed review finish 7 --model claude-opus-5-5 --summary "$(head -1 report.md)"
  ```
- Every decision and response explicitly records `actor_kind` (`USER` vs `AGENT`) plus the agent's
  exact `model`, `session`, optional `subagent`, and `t3code_thread_id`. `hotbed review respond`
  uses your bound agent session by default; pass `--as-user` only when recording the human user's
  explicit word. On findings, `quick_by` shows whether the user clicked `Verify` / `Fix if verified`
  / `Won't fix` or an agent set it.
- `hotbed review ls` lists the project's reviews (the session's, or the one holding this checkout's
  repo); `review cancel` withdraws one; `review reopen`
  makes a decided finding open again. Nothing is removed: `review show` has every event.

## PR Walkthroughs

Attach a hunk-composed narrative PR walkthrough to any review so humans can read the change as a
guided story in the Cockpit (`/reviews/ID`), with non-essential noise (imports, generated files,
lockfiles, exact code moves, and demoted boilerplate) automatically separated into the final
**"Other changes (non-essential)"** step while keeping 100% of the diff auditable:

1. **Multi-commit PRs** — turn each commit in `base..head` into a narrative step and sweep all
   non-essential changes into the final "Other changes" step:

   ```sh
   hotbed review walkthrough 7 --from-commits
   ```

2. **Auto-filtered diff baseline & hunk manifest** — extract the immutable `base..head` diff with
   deterministic noise filtering (imports, generated files, exact cross-hunk moves) and inspect
   its addressable hunk IDs (`H1`, `H2`, ...):

   ```sh
   hotbed review walkthrough 7 --from-diff
   hotbed review walkthrough-show 7 --json   # inspect hunk IDs, line counts, and move links
   ```

3. **Custom hunk-level narrative plan** — compose ordered story steps out of hunks (splitting
   different hunks or line slices of the same file across different steps, adding per-hunk
   commentary and interior line folds, and demoting boilerplate into "Other changes"):

   ```sh
   hotbed review walkthrough 7 --plan-file - <<'EOF'
   {
     "overview": "Adds PR walkthroughs with automatic noise filtering.",
     "other_summary": "Protobuf codegen, Drizzle snapshots, and import churn.",
     "steps": [
       {
         "title": "Define walkthrough schema and storage",
         "kind": "core",
         "narrative": "Stores walkthroughs in a dedicated table so the 2s poll stays cheap.",
         "hunks": [
           {"hunk_id": "H1", "note": "Protobuf messages and RPCs"},
           {"hunk_id": "H3", "line_start": 1, "line_end": 24, "folds": [{"start_line": 10, "end_line": 18, "reason": "repetitive field comments"}]}
         ]
       },
       {
         "title": "Wire Cockpit walkthrough and file tree views",
         "kind": "supporting",
         "narrative": "Renders Guide View and File Tree View with inline findings.",
         "hunks": [
           {"hunk_id": "H3", "line_start": 25, "line_end": 48},
           {"hunk_id": "H7"}
         ]
       }
     ],
     "demoted": [
       {"hunk_id": "H9", "reason": "mechanical test fixture plumbing"}
     ]
   }
   EOF
   ```

- Any hunk (or unclaimed changed lines of a split hunk) not placed in steps 1..N is automatically
  swept into the final **"Other changes (non-essential)"** step, so nothing in the diff is ever
  silently dropped and the model never rewrites diff lines wholesale.
- **Batched PR review comments & T3 thread wakeup:** Reviewers in the Cockpit stage multiple inline
  line/range, hunk, or step comments and finish with an overall comment and verdict (`Comment`,
  `Request changes`, or `Approve`), or run `hotbed review submit ID --verdict request_changes --comment "..." --comments-file comments.json`.
  Submitting a review (or posting a standalone user comment) both wakes/notifies the owning T3 Code
  thread directly via the local `hotbed daemon` bridge AND delivers the same `ReviewUpdate` (`batch`)
  to `hotbed poll` so polling agents and live T3 threads stay unified.
- Standalone comments left on a walkthrough step, hunk, or line (`hotbed review respond 7 --step 2 --hunk H3 --comment "..."`,
  or via "Post single comment" in the Cockpit) arrive in `hotbed poll`, `hotbed review responses 7`,
  and the owning T3 Code thread just like batched reviews.
