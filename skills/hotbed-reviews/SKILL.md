---
name: hotbed-reviews
description: Read, triage, and settle existing/historical hotbed reviews. Creating new hotbed reviews is disabled — use Dockyard 7 Cloud reviews (d7_review_request, d7_review_start, d7_review_findings, d7_review_finish, d7_review_triage) instead.
license: MIT
---

# Reviews (migrated to Dockyard 7 Cloud reviews)

> **Creating new hotbed reviews is disabled.** Do **not** call `hotbed review request` or `ReviewService.RequestReview`.
> For all new code reviews — including when asked to "do a review", when a change needs review, or when acting as a reviewer sub-agent — use **Dockyard 7 Cloud reviews** (`d7_review_request`, `d7_review_start`, `d7_review_findings`, `d7_review_finish`, `d7_review_triage`, etc.).

The commands below remain available **only for reading, finishing, triaging, and settling existing/historical hotbed reviews** (e.g. when given an existing Hotbed review number).

## Reading and settling a historical hotbed review

```sh
hotbed review ls                          # list historical reviews in this project
hotbed review show 7                      # implementer, reviewers, findings (locations, decisions, responses)
hotbed review accept 7 1 3 --reason "fixing"
hotbed review defer 7 2 --reason "pre-existing outside this diff; track separately"
hotbed review dismiss 7 5 --reason "not actionable"   # alias: reject
hotbed review wont-fix 7 4 --reason "intentional tradeoff; documented"
hotbed review fixed 7 1 --commit HEAD --where lease.go:80-95 --notes "renew holds the lock"
hotbed review invalid 7 3 --evidence "expiry checks the clock under the lock (lease.go:41)"
hotbed review close 7                     # reviews also auto-close once no finding is open or accepted
hotbed review reopen 7 [FINDING...]       # reopen a closed review or decided finding
hotbed review cancel 7 --reason "..."     # withdraw an open review
hotbed review link 7                      # Cockpit page URL (chat only; never put in PR descriptions)
hotbed review responses 7                 # responses since last read
hotbed review respond 7 --finding 1 --comment "verified and fixed"
```

- **PR descriptions:** do **not** include Hotbed review links or review numbers in PR descriptions
  (they are internal to Hotbed); describe reviews in general terms instead.

## Finishing an in-flight historical hotbed review pass

If an existing historical Hotbed review still needs a reviewer pass recorded:

```sh
hotbed review start 7 --model claude-opus-5-5 [--subagent round-one]
hotbed review findings 7 [--reviewer 1] <<'EOF'
{"findings": [{"short_summary": "Lease renewal races expiry", "summary": "...", "failure_scenario": "...",
  "category": "correctness", "severity": "important", "verdict": "CONFIRMED", "file": "lease.go", "line": 88,
  "locations": [{"path": "renew.go", "start_line": 12, "end_line": 20, "excerpt": "..."}]}]}
EOF
hotbed review finish 7 [--reviewer 1] --summary "One race, one nit."   # or: hotbed review fail 7 --reason WHY
```

- `short_summary` is capped at **60 characters**; severity is `important`, `pre_existing`, or `nit`;
  verdict is `CONFIRMED`, `PLAUSIBLE`, or omitted; pass `{"findings": []}` if none survive.
- A reviewer in a network-isolated sandbox can end its report with a fenced ```` ```json hotbed-findings ````
  block so the caller can record it with `hotbed review findings 7 --model MODEL --from-report report.md`.
- Historical walkthroughs remain viewable via `hotbed review walkthrough-show ID` and updatable via
  `hotbed review walkthrough ID --from-commits | --from-diff | --plan-file plan.json`.
