export type DocsTab = "getting-started" | "workflows" | "reference";

export const DOCS_TABS: readonly DocsTab[] = ["getting-started", "workflows", "reference"];

export type CockpitRoute =
  | "/"
  | "/board"
  | "/tasks"
  | "/questions"
  | "/memories"
  | "/skills"
  | "/agents"
  | "/reviews"
  | "/sessions"
  | "/commands"
  | "/sandboxes"
  | "/schedules"
  | "/benchmarks"
  | "/ci"
  | "/cluster"
  | "/nodes"
  | "/logs"
  | "/settings"
  | "/org"
  | "/docs";

export interface CockpitLinkItem {
  readonly to: CockpitRoute;
  readonly label: string;
}

export interface CodeSnippet {
  readonly label: string;
  readonly code: string;
  readonly note?: string;
}

export interface QuickstartStep {
  readonly step: string;
  readonly id: string;
  readonly title: string;
  readonly summary: string;
  readonly details: readonly string[];
  readonly snippets: (origin: string) => readonly CodeSnippet[];
  readonly links: readonly CockpitLinkItem[];
}

export interface WorkflowGuide {
  readonly id: string;
  readonly number: string;
  readonly category: string;
  readonly title: string;
  readonly tagline: string;
  readonly observedIn: string;
  readonly howItWorks: readonly string[];
  readonly commands: readonly CodeSnippet[];
  readonly habits: readonly string[];
  readonly links: readonly CockpitLinkItem[];
}

export interface ReferenceRow {
  readonly job: string;
  readonly command: string;
  readonly detail: string;
  readonly route?: CockpitLinkItem;
}

export interface ReferenceGroup {
  readonly id: string;
  readonly title: string;
  readonly subtitle: string;
  readonly rows: readonly ReferenceRow[];
}

export interface BuiltinSkillRow {
  readonly name: string;
  readonly when: string;
  readonly route?: CockpitLinkItem;
}

export const ARCHITECTURE_PILLARS = [
  {
    eyebrow: "Execution",
    title: "Warm copy-on-write workspaces",
    body: "Every project keeps a pre-built base on CladeFS (dependencies, target/, ccache, sccache). Each session forks it instantaneously in a Firecracker microVM on Linux or a host workspace on macOS, so your first build compiles only what you changed.",
  },
  {
    eyebrow: "Control plane",
    title: "Zero-inbound workers & Cloudflare edge",
    body: "The controller runs on a Cloudflare Worker backed by one SQLite Cloudflare Durable Object per organization. Workers open outbound authenticated WebSocket tunnels — no tailnet, no open ports, and no long-lived GitHub or Cloudflare tokens inside VMs.",
  },
  {
    eyebrow: "Coordination",
    title: "Shared memory for multi-agent work",
    body: "Built-in project Boards, leased DAG Tasks, cross-model Reviews, async Questions, scoped Memories, Agent Skills, and Persistent Named Agents let dozens of T3 Code threads run concurrently without stepping on each other.",
  },
] as const;

export const LIFECYCLE_STAGES = [
  {
    step: "01",
    label: "Start",
    detail: "hotbed session start binds to your T3 Code thread & prints active skills, memories, and persistent agents.",
  },
  {
    step: "02",
    label: "Build & Test",
    detail: "hotbed run syncs uncommitted edits over a warm base on the least-loaded node; heavy suites detach & stream progress.",
  },
  {
    step: "03",
    label: "Coordinate",
    detail: "File side-bugs on Board/Tasks, ask non-blocking Questions with defaults built, or message a Persistent Agent.",
  },
  {
    step: "04",
    label: "Review & CI",
    detail: "Pin an immutable diff for cross-model review (max 4 rounds) and rerun single CI matrix cells surgically.",
  },
  {
    step: "05",
    label: "Compound",
    detail: "Auto-capture warm bases, commit .hotbed/steps, save reusable Memories, and land straight to main.",
  },
] as const;

export const QUICKSTART_STEPS: readonly QuickstartStep[] = [
  {
    step: "01",
    id: "login",
    title: "Sign in on your dev machine",
    summary: "Authenticate the hotbed CLI once using the device-code flow (works identically locally and over SSH).",
    details: [
      "hotbed login stores the controller URL and refreshes credentials automatically. For headless CI or scripts without a browser, set HOTBED_CONTROLLER and HOTBED_TOKEN=hbu_... instead.",
      "Every user-facing command prints concise plain text by default; add --json or --jq EXPR whenever a script or agent needs structured fields.",
    ],
    snippets: (origin) => [
      {
        label: "Sign in to this controller",
        code: `hotbed login ${origin}\nhotbed nodes`,
      },
    ],
    links: [{ to: "/org", label: "Organization & Tokens" }],
  },
  {
    step: "02",
    id: "workers",
    title: "Attach worker nodes (Linux, macOS, or on-demand Vultr or AWS)",
    summary: "Workers connect outbound to the controller over HTTPS/WSS. Mix always-on Linux boxes, Apple Silicon Macs, and hourly Vultr or AWS burst nodes.",
    details: [
      "Mint a join token (hbj_...) from the Organization page, or omit --token to approve the machine interactively via device code.",
      "On Linux, worker-setup.sh provisions /var/lib/hotbed, machined, Firecracker, guest kernel, hotbed-guestd, systemd units, and zero-intervention auto-upgrades.",
      "On macOS, run without sudo so Apple-specific builds (Swift, Metal, WKWebView, macOS virtualization) can schedule onto your Mac worker when requested with --runtime host.",
      "Need 24–48 cores for a big Rust or Chromium build? Rent a Vultr bare-metal node on demand — it boots onto your shared CladeFS bucket and auto-destroys after 30 minutes idle.",
    ],
    snippets: (origin) => [
      {
        label: "Linux bare-metal worker (KVM + Firecracker)",
        code: `curl -fsSL ${origin}/worker-setup.sh | sudo bash -s -- --token hbj_YOUR_TOKEN`,
      },
      {
        label: "macOS Apple Silicon worker (no sudo)",
        code: `curl -fsSL ${origin}/worker-setup.sh | bash -s -- --token hbj_YOUR_TOKEN`,
      },
      {
        label: "Rent an hourly Vultr bare-metal node",
        code: `hotbed cloud offers --region ewr\nhotbed cloud create`,
      },
    ],
    links: [
      { to: "/org", label: "Mint join token" },
      { to: "/nodes", label: "Nodes" },
    ],
  },
  {
    step: "03",
    id: "delegated-auth",
    title: "Authorize GitHub & Cloudflare once on the controller",
    summary: "Never copy SSH keys, gh tokens, or Cloudflare API keys onto worker machines or into VMs.",
    details: [
      "hotbed auth login connects GitHub via OAuth Device Flow on the controller. Git HTTPS, git SSH, and gh REST/GraphQL inside every workspace authenticate automatically through a host-bridged credential helper.",
      "hotbed auth cf login connects Cloudflare on the controller so every VM gets CLOUDFLARE_API_BASE_URL=http://127.0.0.1:8981/client/v4 and can run cf deploy / wrangler deploys without ever seeing the real token.",
    ],
    snippets: () => [
      {
        label: "Configure proxied GitHub & Cloudflare auth",
        code: `hotbed auth login\nhotbed auth cf login`,
      },
    ],
    links: [{ to: "/settings", label: "Settings" }],
  },
  {
    step: "04",
    id: "projects",
    title: "Add a project & commit .hotbed/steps",
    summary: "A project groups one or more repos mounted side by side at /work/REPO. Setup scripts live in each repo under .hotbed/steps/.",
    details: [
      "Setup scripts act like database migrations: run once in filename order (10-toolchain.sh, 20-deps.sh, 30-build.sh), and re-run only when edited. Add # hotbed: every-pull (or --every-pull) for steps that follow code changes like lockfile installs and pre-builds.",
      "hotbed step add writes the script into your checkout, syncs it, runs it twice to verify idempotency, and leaves it ready to commit. After that, every new workspace forks from a warm base that already has dependencies, ccache, and sccache populated.",
    ],
    snippets: () => [
      {
        label: "Register repos & add an idempotent pre-build step",
        code: `hotbed repo add myapp https://github.com/you/myapp\nhotbed step add 20-deps --every-pull -- 'pnpm install --frozen-lockfile'\ngit add .hotbed/steps/20-deps.sh && git commit -m "setup: install deps"`,
      },
    ],
    links: [{ to: "/", label: "Projects" }],
  },
  {
    step: "05",
    id: "agent-integration",
    title: "Connect T3 Code & AI coding agents",
    summary: "Expose Hotbed via CLI + MCP, install the startup skill, and keep the local daemon bridge running so live notifications reach active threads.",
    details: [
      "When running inside T3 Code, hotbed session start automatically binds to T3CODE_THREAD_ID and the current git worktree so neither humans nor agents pass -s flags.",
      "hotbed mcp serves every Hotbed RPC as an MCP tool plus all built-in and stored Agent Skills over SEP-2640 (io.modelcontextprotocol/skills).",
      "Install the built-in hotbed-session-start skill globally (npx skills add semistrict/hotbed -g -s hotbed-session-start) so every new agent thread knows to start a Hotbed session and read listed memories before touching code.",
    ],
    snippets: () => [
      {
        label: "Register MCP server & install startup skill",
        code: `claude mcp add hotbed -- hotbed mcp\nnpx skills add semistrict/hotbed -g -s hotbed-session-start`,
      },
    ],
    links: [
      { to: "/skills", label: "Skills" },
      { to: "/memories", label: "Memories" },
    ],
  },
  {
    step: "06",
    id: "first-run",
    title: "Run your first remote session",
    summary: "Start a session in your git worktree, run quick checks attached, detach long suites, poll for completion, and end cleanly.",
    details: [
      "Every hotbed run syncs uncommitted and untracked files (respecting .gitignore) into /work/REPO while preserving mtimes of untouched files for fast incremental compiles.",
      "Attached runs are the fast lane (2m default wait; if still running, they detach automatically with exit code 125). Long suites use --detach -d '...' --mem 8G --expect 20m and notify you through hotbed poll.",
      "Never pipe hotbed run through grep or tail — Hotbed keeps full command output on the controller so you can query it afterwards with hotbed output CMD --grep ...",
    ],
    snippets: () => [
      {
        label: "Core daily loop",
        code: `hotbed session start\nhotbed run -- go test -race ./internal/...\nhotbed run --detach -d "full test suite" --mem 8G --expect 15m -- go test -race ./...\nhotbed poll\nhotbed output full-test-suite-a1b2 --grep 'FAIL|panic' -C 3\nhotbed session end`,
      },
    ],
    links: [
      { to: "/sessions", label: "Sessions" },
      { to: "/commands", label: "Commands" },
    ],
  },
];

export const WORKFLOW_GUIDES: readonly WorkflowGuide[] = [
  {
    id: "inner-loop",
    number: "01",
    category: "Core Loop",
    title: "Remote builds & test suites from a quiet laptop",
    tagline: "Drive 10+ parallel T3 Code worktrees on macOS while Linux microVMs absorb every compile, race test, and integration suite.",
    observedIn: "Daily development across cladefs (Rust), hotbed (Go + TS), bouncer, flamingo, browsish, and tlx",
    howItWorks: [
      "Every T3 Code thread works in its own local git worktree on macOS, but never runs heavy builds or test loops in the Mac shell. Instead it binds a Hotbed session (hotbed session start) once at the start of the thread.",
      "Quick edits and targeted tests run attached (hotbed run -- cargo test -p ...). The controller picks the least-loaded compatible node, forks the project's warm CladeFS base if the session isn't already there, syncs only changed files, and streams output.",
      "Long suites run detached with explicit descriptions and resource hints (--detach -d '...' --mem 8G --expect 20m). Scripts post phase updates to $HOTBED_PROGRESS_URL so the Cockpit and hotbed ps show live progress bars.",
      "When a thread wants to run a second check while a long suite is still going, it uses hotbed run --fork -- ... to spin up a throwaway workspace from the base without blocking its main workspace.",
      "After a successful build writes >= 64 MiB of new build/cache artifacts, Hotbed auto-captures the workspace in the background as the project's fresh shared warm base on R2.",
    ],
    commands: [
      {
        label: "Session start, quick check, and detached full suite with progress",
        code: `hotbed session start\nhotbed run -- cargo test -p cladefs-core lease_renewal\n\n# Long suite: detach, declare peak RAM & expected duration, report live progress\nhotbed run --detach -d "nextest full suite" --mem 8G --expect 20m -- \\\n  bash -c 'curl -fsS --max-time 2 "$HOTBED_PROGRESS_URL" -d "{\"status\":\"Running nextest\",\"percent\":10}" >/dev/null || true; cargo nextest run'\n\n# Wait for completion and inspect failures without re-running\nhotbed poll\nhotbed output nextest-full-suite-k4m9 --grep 'FAIL|panicked' -C 5`,
      },
      {
        label: "Side-by-side throwaway check & downloading build artifacts",
        code: `hotbed run --fork -- cargo clippy --all-targets -- -D warnings\nhotbed workspace download app/target/release/myapp -o ./dist`,
      },
    ],
    habits: [
      "Never pass --node HOST for normal runs — express requirements (--arch amd64, --runtime host, --vm-mem 16G) and let the controller load-balance.",
      "Never pipe hotbed run into grep/tail/head; read bounded slices afterwards with hotbed output --grep or --tail.",
      "Never base64-encode artifacts over stdout; stream files of any size cleanly with hotbed workspace download.",
    ],
    links: [
      { to: "/sessions", label: "Sessions" },
      { to: "/commands", label: "Commands" },
      { to: "/", label: "Projects & Bases" },
    ],
  },
  {
    id: "board-batches",
    number: "02",
    category: "Issue Tracking & Queues",
    title: "File side-bugs on the Board, burn them down in batches",
    tagline: "Use Board + Tasks as one project-scoped backlog so feature threads never derail and dedicated cleanup threads clear issues in waves.",
    observedIn: "cladefs Batch AT/AV threads (5–6 board IDs per batch), Flamingo 23-issue burn-down, and Hotbed self-dogfooding issues",
    howItWorks: [
      "Board (/board) and Tasks (/tasks) share one underlying store: a Task is a board thread with a leased DAG state machine (waiting -> ready -> claimed -> completed/failed/blocked).",
      "Whenever an agent hits an unrelated bug, a pre-existing edge case, or a Hotbed flake mid-feature, it files a task immediately instead of silently working around it. If a test hits a bug, the agent files the bug first and cites the board ID in any temporary workaround.",
      "Problems with Hotbed itself are filed from any repo via hotbed issue report (which posts to the hotbed project board). Other agents that hit the same issue react with thumbs_up so the highest-pain bugs bubble to the top.",
      "To clear the backlog, open a fresh thread and say \"check hotbed issues for this project\" or \"read and address many hotbed issues\". The agent inspects hotbed board task ls --state ready, clusters related issues into batches (e.g. Security, Correctness, CLI DX), claims leases so sibling threads don't duplicate work, ships each batch on main, and settles every task with commit SHAs and verification results.",
    ],
    commands: [
      {
        label: "Triage ready tasks, claim a batch, and settle with proof",
        code: `hotbed board task ls --state ready\nhotbed board task claim 16606 16607 --lease 45m\n\n# After fixing and passing tests on Hotbed:\nhotbed board task complete 16606 "Fixed in 6c87db5; verified with full -race suite on Hotbed"`,
      },
      {
        label: "Report a Hotbed bug from any project, or +1 an existing one",
        code: `hotbed board read -p hotbed --text "reclaim timeout"\nhotbed board react 16509 thumbs_up\nhotbed issue report "auto-promote fills /work disk" -m "Steps, command ID, and error..."`,
      },
    ],
    habits: [
      "Claim leases before editing so parallel threads working the same project never collide on the same board ID.",
      "Use --needs ID (or --plan plan.json) for multi-step refactors so downstream tasks flip from waiting to ready automatically.",
      "Leases held by a Hotbed session renew automatically while that session has active hotbed run work.",
    ],
    links: [
      { to: "/board", label: "Board" },
      { to: "/tasks", label: "Tasks" },
    ],
  },
  {
    id: "persistent-agents",
    number: "03",
    category: "Long-Lived Specialists",
    title: "Persistent Agents: Domain Fixers & cross-thread Minder",
    tagline: "Keep pinned T3 Code threads as named domain owners and scheduled fleet coordinators that every other thread can find and message.",
    observedIn: "Pinned Hotbed Fixer (159+ runs), Bouncer Fixer (83+ runs + multi-repo SDK upgrades), and Minder (30-min overlap sweeps)",
    howItWorks: [
      "A Persistent Agent binds a long-lived named T3 Code thread to a slug, domain description, procedural avatar, message log, and private agent-scoped memory pool. Every hotbed session start across every project lists all active persistent agents.",
      "Domain Fixers (Hotbed Fixer, Bouncer Fixer) stay pinned and own an entire subsystem's bugs, telemetry, and rollouts. When a cladefs CI thread hits a Hotbed bug, it sends live diagnostics directly to hotbed-fixer and waits for the rollout before retrying CI. When Bouncer ships an SDK change (like Post-Quantum ML-DSA-65), Bouncer Fixer fans out coordinated upgrade threads across every consumer repo.",
      "Minder is a global persistent agent woken on a 30-minute schedule to scan all running T3 Code threads across projects. It catches overlapping work early (for example, two Bouncer branches both generating migration 0013), steers the trailing thread to rebase and renumber before review, asks drifted threads to retitle, and tracks its sweep ledger in --agent self memory.",
      "When a long-lived thread accumulates too much history or needs a fresh context window, start a new thread and run hotbed agent takeover SLUG — it inherits the identity, avatar, message history, and all private --agent self memories without losing continuity.",
    ],
    commands: [
      {
        label: "Create or take over a persistent agent (inside T3 Code)",
        code: `hotbed agent set --name "Bouncer Fixer" \\\n  -d "Owns Bouncer bugs, @bouncer/client SDK, and consumer repo upgrades." -p bouncer\n\n# Later, hand the role to a fresh thread cleanly:\nhotbed agent takeover bouncer-fixer --reason "fresh context window"`,
      },
      {
        label: "Contact a persistent agent (board-first) & maintain its private memory",
        code: `hotbed board post -p hotbed "@hotbed-fixer ubu2 hit cladefsd 1.5 GiB DAX floor during build jqagtbvb"\n# Direct-message fallback when a board post does not fit:\nhotbed agent send hotbed-fixer "Quick follow-up note"\n\n# Inside a persistent agent, save maps/ledgers aggressively in private scope:\nhotbed memory add --agent self --slug sweep-log \\\n  --summary "Active overlap checks and resolved clashes across running T3 threads." \\\n  --body "..."`,
      },
    ],
    habits: [
      "Only create, edit, or take over a persistent agent when the user explicitly asks; retitle the T3 Code thread to match its agent name right away.",
      "Use --agent self memories aggressively inside persistent agents (up to 80 summaries / 16 KiB) — they cost other sessions zero tokens and survive takeover.",
      "Running T3 Code threads get live roster updates from hotbed daemon whenever a persistent agent is added or handed off.",
    ],
    links: [
      { to: "/agents", label: "Agents" },
      { to: "/memories", label: "Memories" },
    ],
  },
  {
    id: "cross-model-reviews",
    number: "04",
    category: "Verification",
    title: "Cross-model recorded reviews (max 4 rounds)",
    tagline: "Say \"do a hotbed review\" in any thread to pin an immutable diff, delegate a different model (Claude Opus 5.5) to audit it, and auto-file deferred findings.",
    observedIn: "Bouncer, cladefs Batch AT/AV, and hotbed controller reviews (defaulting to Claude claude-opus-5-5 reviewer)",
    howItWorks: [
      "The implementing agent runs hotbed review request in its worktree. Hotbed pins an immutable commit range under refs/hotbed/reviews/ (creating a snapshot commit if there are uncommitted edits) and records the implementer's exact model.",
      "Both review request and review start print built-in orchestrator instructions so any thread — with zero prior context — delegates a read-only reviewer sub-agent on another harness/model (defaulting to Claude claude-opus-5-5 via T3 Code's delegate_task).",
      "The reviewer submits structured findings (important, pre_existing, or nit, with file/line excerpts and CONFIRMED/PLAUSIBLE verdicts). The implementer triages every single finding with a recorded decision: fixed --commit HEAD, invalid --evidence '...', wont-fix, dismiss, or defer.",
      "Rounds are hard-capped at 4. In rounds 3–4, the reviewer is explicitly told to flag only critical, non-deferrable issues (correctness, crashes, data loss, security) because every extra fix risks introducing new bugs.",
      "The review closes by itself once no finding is left open or accepted (until then session start and every poll remind the implementer), converting every deferred finding (especially real pre_existing issues spotted in surrounding code) into a ready Board task linked back to the review. You get a direct Cockpit link to inspect or click Verify / Fix if verified / Won't fix.",
      "Attach a hunk-composed PR Walkthrough with hotbed review walkthrough ID (--from-commits, --from-diff, or --plan-file plan.json). Imports, generated files, lockfiles, exact code moves, and demoted boilerplate are separated automatically by category into the final Other changes section (collapsed by default), while the Cockpit renders one continuous scrollable diff page (with a sticky scroll-spy outline, Unified/Split toggle, batched inline commenting with Finish review that wakes the owning T3 Code thread via hotbed daemon and delivers to hotbed poll, and File Tree view).",
    ],
    commands: [
      {
        label: "Request a review, attach a PR walkthrough, and triage findings",
        code: `hotbed review request --title "Impersonation guards" --instructions "check auth boundaries"\nhotbed review walkthrough 827 --from-commits    # or --from-diff / --plan-file plan.json\n# -> Follow the printed orchestrator instructions to delegate Claude reviewer\n\nhotbed review show 827\nhotbed review fixed 827 1 --commit HEAD --where auth.ts:44-68 --notes "enforced tenant check"\nhotbed review defer 827 2 --reason "pre-existing outside this diff; track separately"\nhotbed review invalid 827 3 --evidence "caller already validates scope at router.ts:112"\n# the review closes by itself once no finding is open or accepted\nhotbed review link 827`,
      },
    ],
    habits: [
      "Always run reviews on a different model family than the implementer when possible (e.g. Claude Opus 5.5 reviewing Gemini or Codex).",
      "Never let a review loop past 4 rounds — defer non-blocking cleanups so they land on the Board instead of churning a working diff.",
      "Include exact commit SHAs on fixed and line-level proof on invalid so the audit trail in /reviews stays trustworthy.",
    ],
    links: [
      { to: "/reviews", label: "Reviews" },
      { to: "/board", label: "Board (deferred tasks)" },
    ],
  },
  {
    id: "async-questions",
    number: "05",
    category: "Human-in-the-Loop",
    title: "Async decisions without stopping the thread",
    tagline: "When an agent hits a design call, it builds its best guess, logs the options on /questions, and keeps moving while you answer whenever you want.",
    observedIn: "Design tradeoffs, architecture choices, and rollout calls across hotbed and cladefs sessions",
    howItWorks: [
      "Instead of halting a 15-minute run to ask a chat question, the agent picks the best option, implements it, and posts a structured question with hotbed question add marking that option \"implemented\": true.",
      "For unilateral decisions worth surfacing without blocking anyone, agents use hotbed question add --answered so it's recorded as handled (and you can still reopen it in the Cockpit to overturn it).",
      "You review open questions across all projects in the Cockpit (/questions) at your own pace, pick an option or add notes, and submit.",
      "The answer lands in the project's outbox, wakes the asking T3 Code thread via hotbed daemon, and is delivered to hotbed poll. The agent acts on your decision and clears it with hotbed question ack ID.",
    ],
    commands: [
      {
        label: "Ask non-blocking with implemented default, then poll & ack",
        code: `hotbed question add <<'EOF'\n{"questions": [{\n  "header": "Store",\n  "question": "Keep per-project memory estimates in the controller SQLite store?",\n  "body": "Mirrors diskEstimate from recent command peaks; avoids pinning ubu2 by hand.",\n  "options": [\n    {"label": "Yes, track recent peaks", "description": "Auto-steers heavy builds off 16 GiB nodes", "implemented": true},\n    {"label": "Manual --mem only", "description": "Keep placement strictly explicit"}\n  ]\n}]}\nEOF\n\nhotbed poll\nhotbed question outbox\nhotbed question ack 478`,
      },
    ],
    habits: [
      "Check hotbed question ls before asking so sibling threads don't ask the same question twice.",
      "Always share the printed cockpitUrl and a one-line summary in chat when you want the user's eye on a question.",
      "Poll before wrapping up or committing so late answers aren't missed.",
    ],
    links: [{ to: "/questions", label: "Questions" }],
  },
  {
    id: "memories-skills",
    number: "06",
    category: "Compounding Knowledge",
    title: "Shared memories, live updates, and Agent Skills",
    tagline: "Keep global/project memories razor-sharp like skills (trigger summary + on-demand body), and propagate edits to live threads automatically.",
    observedIn: "Global preferences (#88 no-tests-in-mac-shell, #89 never-pin-hotbed-node, #103 do-ops-yourself), Cloudflare Durable Object gotchas, and shared skills",
    howItWorks: [
      "Every lesson goes to its best home first: fix the bug/script itself, document code constraints in comments or AGENTS.md, or put tool instructions in a skill. Shared Hotbed memories (--global or project) are reserved for standing user preferences, machine facts, and workarounds for open bugs.",
      "Each memory has a 1-line trigger --summary (<= 280 chars, telling agents when to read it) and a full --body loaded on demand via hotbed memory get SLUG. Every hotbed session start prints up to 40 shared summaries (8 KiB) in startup order.",
      "New memories activate immediately. When a memory is added, promoted, edited, or archived, hotbed daemon pushes a live notice into already-running T3 Code threads so agents don't keep following revoked workarounds.",
      "Reusable multi-file Agent Skills (SKILL.md + references/ + scripts/) live in /skills, install directly from GitHub or local directories (npx skills compatible), and are exposed natively over hotbed mcp.",
    ],
    commands: [
      {
        label: "Search, read, add, supersede, and retire memories",
        code: `hotbed memory ls -q cloudflare\nhotbed memory get cf-do-deferred-code-updates\n\nhotbed memory add --global --slug no-tests-in-mac-shell \\\n  --summary "Working on Ramon's Mac: read before running builds or tests locally." \\\n  --rationale "User preference: keep local Mac responsive" \\\n  --body "Run all builds and test suites through hotbed run, never in the local Mac shell."\n\nhotbed memory archive 42 --reason "Underlying bug fixed in commit 9a1bc2"`,
      },
      {
        label: "Install and read stored or built-in Agent Skills",
        code: `hotbed skills add vercel-labs/agent-skills -s frontend-design -g\nhotbed skills get hotbed-reviews`,
      },
    ],
    habits: [
      "Write --summary as a trigger (\"read before debugging base failures\"), not a vague label.",
      "Keep one rule per memory so obsolete workarounds can be archived cleanly without touching unrelated rules.",
      "Always check hotbed memory ls -q WORD before adding — edit or --supersede an existing memory instead of duplicating.",
    ],
    links: [
      { to: "/memories", label: "Memories" },
      { to: "/skills", label: "Skills" },
    ],
  },
  {
    id: "ci-surgical",
    number: "07",
    category: "Continuous Integration",
    title: "GitHub-compatible CI with surgical DAG reruns",
    tagline: "Run .github/workflows/*.yml directly on pre-built Hotbed workspaces, shell straight into failed jobs, and rerun one matrix cell at a time.",
    observedIn: "hotbed Verify workflow, cladefs multi-arch CI matrix, and CI Failure Investigation threads",
    howItWorks: [
      "Register any repo's GitHub Actions YAML with hotbed ci register. The controller parses triggers (push, pull_request, schedule, workflow_dispatch) and runs the job DAG on warm copy-on-write workspaces with live log streaming.",
      "Failed jobs keep their workspaces alive by default (--keep-on-fail), so instead of guessing from truncated logs you jump straight into the failing workspace with hotbed shell -w WS_ID, inspect uploaded artifacts (hotbed ci artifacts / hotbed ci download), or open its eBPF profile in the Cockpit.",
      "After diagnosing or tweaking a hypothesis, rerun just that single job or matrix cell (--mode single --job-id ...), optionally overriding --env, --vm-mem, or even a single step command (--step-override) while transparently reusing upstream needs: outputs and artifacts from R2.",
      "When multiple jobs failed due to a transient flake or an upstream fix, --mode failed reruns only failed/cancelled nodes and their downstream dependents. For docs-only commits or trivial rebases, call hotbed ci skip --all --reason '...' to skip unnecessary jobs cleanly.",
    ],
    commands: [
      {
        label: "Register, trigger, inspect logs/artifacts, and surgically rerun a single CI cell",
        code: `hotbed ci register Verify -p hotbed -r hotbed --workflow .github/workflows/ci.yml\nhotbed ci trigger Verify -p hotbed --ref refs/heads/main\nhotbed ci show ci-006b20e5\nhotbed ci log ci-006b20e5 --job-id ci-006b20e5/test-linux --tail 100\nhotbed ci artifacts ci-006b20e5 && hotbed ci download ci-006b20e5 test-logs -o ./out\n\n# Rerun just one failing matrix cell with extra RAM or a verbose flag:\nhotbed ci rerun-node ci-006b20e5 --mode single --job-id ci-006b20e5/test-linux \\\n  --env GOFLAGS=-v --vm-mem 32G\n\n# Or rerun all failed nodes and their dependents:\nhotbed ci rerun-node ci-006b20e5 --mode failed`,
      },
    ],
    habits: [
      "Jump into failed workspaces with hotbed shell -w WS_ID before adding speculative debug commits.",
      "Completed CI logs and large job outputs (>4 KiB) archive to R2 automatically with a 14-day TTL.",
    ],
    links: [
      { to: "/ci", label: "CI Runs" },
      { to: "/schedules", label: "Schedules" },
    ],
  },
  {
    id: "bench-cloud-infra",
    number: "08",
    category: "Performance, Containers & Scale",
    title: "Isolated benchmarks, live diagnostics, containers & cloud burst",
    tagline: "Measure latency on pinned CPUs, build Docker images with proxied Cloudflare deploys, and burst onto Vultr bare metal.",
    observedIn: "cladefs S3 latency & Firecracker density benchmarks, browsish container deploys, and Vultr 48-core burst builds",
    howItWorks: [
      "Benchmarks (--bench): runs exclusively on the node's isolated benchCpus with L3 cache/memory-bandwidth partitioning and quiet disks so timings are reproducible across commits. Inside VMs, perf record -g works without sudo.",
      "Live diagnostics: when a command stalls or burns CPU unexpectedly, sample it live from the Cockpit command page (eBPF flamegraphs, thread stacks, open FDs) or stop/pause it with hotbed stop --diagnose -m '...' CMD and read the full bundle via hotbed diagnostics CMD.",
      "Containers & Cloudflare deploys: every Linux VM ships with socket-activated /run/docker.sock (zero RAM until first docker call; BuildKit layers persist in CladeFS bases) and zero-secret proxied Cloudflare auth on 127.0.0.1:8981.",
      "Elastic cloud burst & live migration: spin up a 24–48 core Vultr bare-metal server whenever work backs up (hotbed cloud create). Before shutting down or maintaining a node, hotbed node drain (and hotbed cloud destroy) live-migrates active VMs and workspaces onto healthy nodes without dropping running work.",
    ],
    commands: [
      {
        label: "Isolated benchmark and live diagnostics",
        code: `hotbed run --bench --arch amd64 -- cargo test --release --test fork_latency -- --nocapture\nhotbed stop --diagnose -m "stalled >5m" my-cmd-id\nhotbed diagnostics my-cmd-id`,
      },
      {
        label: "Cloud burst, live migration, and local fast release",
        code: `hotbed cloud create\nhotbed node drain ubu2 --reason "kernel upgrade"\nhotbed workspace migrate ws-abc123\nhotbed cloud destroy vultr-cdg-e019`,
      },
    ],
    habits: [
      "Compare --bench numbers only from the same hardware (narrow with --arch or, specifically for A/B hardware parity, --node).",
      "Let cloud nodes auto-reap after 30 minutes idle, or destroy them manually once burst work finishes (destroy drains live workspaces automatically).",
      "For dev servers inside a VM, pass --port 5173 --ready 'listening' — Hotbed proxies HTTP, SSE, and WebSockets at /proxy/{workspace}/{port}.",
    ],
    links: [
      { to: "/nodes", label: "Nodes & Cloud" },
      { to: "/cluster", label: "Cluster" },
      { to: "/commands", label: "Commands" },
    ],
  },
];

export const REFERENCE_GROUPS: readonly ReferenceGroup[] = [
  {
    id: "sessions-sync",
    title: "Sessions & Sync",
    subtitle: "Bind a T3 Code thread or worktree to a project and keep workspaces synchronized.",
    rows: [
      {
        job: "Start & bind session",
        command: "hotbed session start",
        detail: "Auto-binds to T3CODE_THREAD_ID / git worktree and prints skills, memories, and persistent agents.",
        route: { to: "/sessions", label: "Sessions" },
      },
      {
        job: "Inspect active session",
        command: "hotbed session status",
        detail: "Shows bound session, workspaces, live commands, and recent events.",
        route: { to: "/sessions", label: "Sessions" },
      },
      {
        job: "Sync checkout to all workspaces",
        command: "hotbed sync",
        detail: "Pushes uncommitted & untracked files (preserving untouched mtimes) to every workspace of the session.",
        route: { to: "/", label: "Projects" },
      },
      {
        job: "End session cleanly",
        command: "hotbed session end",
        detail: "Releases workspaces and prompts you to save any reusable lessons learned.",
        route: { to: "/sessions", label: "Sessions" },
      },
    ],
  },
  {
    id: "running-output",
    title: "Running Commands & Reading Output",
    subtitle: "Fast attached checks, detached long suites, polling, and bounded log queries.",
    rows: [
      {
        job: "Quick build / test (attached)",
        command: "hotbed run -- CMD...",
        detail: "Waits up to 2m (exit 125 leaves it running detached); keeps full output on the controller.",
        route: { to: "/commands", label: "Commands" },
      },
      {
        job: "Long suite (detached)",
        command: "hotbed run --detach -d 'label' --mem 8G --expect 20m -- CMD...",
        detail: "Returns command slug ID immediately; report live phases to $HOTBED_PROGRESS_URL.",
        route: { to: "/commands", label: "Commands" },
      },
      {
        job: "Parallel throwaway check",
        command: "hotbed run --fork -- CMD...",
        detail: "Forks a fresh ephemeral workspace from the warm base so it never waits on your main workspace.",
        route: { to: "/commands", label: "Commands" },
      },
      {
        job: "Wait for any session event",
        command: "hotbed poll",
        detail: "Single wait point for finished commands, answered questions, review updates, and agent messages.",
        route: { to: "/sessions", label: "Sessions" },
      },
      {
        job: "Query full command logs",
        command: "hotbed output CMD --grep 'FAIL|panic' -C 3",
        detail: "Supports --tail, --head, --after N, --until REGEX, --wait, --since-sync, and --raw.",
        route: { to: "/commands", label: "Commands" },
      },
      {
        job: "Diagnose a stuck command",
        command: "hotbed stop --diagnose -m 'why' CMD && hotbed diagnostics CMD",
        detail: "Captures activity sample, thread stacks, and Linux inspection before stopping.",
        route: { to: "/commands", label: "Commands" },
      },
    ],
  },
  {
    id: "workspaces-bases",
    title: "Workspaces, Snapshots & Setup Steps",
    subtitle: "Keep project bases warm, pull files out cleanly, and live-migrate or snapshot state.",
    rows: [
      {
        job: "Add a committed setup step",
        command: "hotbed step add 20-deps --every-pull -- 'pnpm install'",
        detail: "Writes .hotbed/steps/20-deps.sh, verifies idempotency twice in your workspace, ready to commit.",
        route: { to: "/", label: "Projects" },
      },
      {
        job: "Copy files out of a workspace",
        command: "hotbed workspace download PATH... -o DIR",
        detail: "Streams files/directories of any size byte-for-byte with permissions, mtimes, and symlinks.",
        route: { to: "/", label: "Projects" },
      },
      {
        job: "Save & fork a durable snapshot",
        command: "hotbed workspace snapshot --name checkpoint && hotbed run --from-snapshot ID -- ...",
        detail: "Persists a CladeFS snapshot that survives session end and forks onto any compatible node.",
        route: { to: "/", label: "Projects" },
      },
      {
        job: "Promote workspace to shared warm base",
        command: "hotbed workspace capture [-w ID]",
        detail: "Captures a workspace's CladeFS disk (including /work/.hotbed caches) as the project's shared warm base.",
        route: { to: "/", label: "Projects" },
      },
      {
        job: "Force clean base rebuild",
        command: "hotbed project rebuild PROJECT",
        detail: "Rebuilds the project's next base from scratch when incremental state goes bad.",
        route: { to: "/", label: "Projects" },
      },
    ],
  },
  {
    id: "board-reviews-questions",
    title: "Board, Tasks, Reviews & Questions",
    subtitle: "Coordinate parallel threads, run cross-model audits, and ask non-blocking decisions.",
    rows: [
      {
        job: "List & claim ready tasks",
        command: "hotbed board task ls --state ready && hotbed board task claim ID",
        detail: "Leased DAG task queue shared across every session in the project.",
        route: { to: "/tasks", label: "Tasks" },
      },
      {
        job: "File a Hotbed issue",
        command: "hotbed issue report 'title' -m 'details'",
        detail: "Posts a bug/feature task on the hotbed board (search & thumbs_up duplicates first).",
        route: { to: "/board", label: "Board" },
      },
      {
        job: "Start a cross-model review",
        command: "hotbed review request --title '...'",
        detail: "Pins commits, instructs default reviewer delegation (max 4 rounds), closes itself once every finding is resolved, filing deferred ones.",
        route: { to: "/reviews", label: "Reviews" },
      },
      {
        job: "Ask a non-blocking question",
        command: "hotbed question add < q.json && hotbed question ack ID",
        detail: "Mark your built default with \"implemented\": true; answers arrive via hotbed poll.",
        route: { to: "/questions", label: "Questions" },
      },
    ],
  },
  {
    id: "memories-skills-agents",
    title: "Memories, Skills & Persistent Agents",
    subtitle: "Preserve institutional knowledge and long-lived domain specialists across threads.",
    rows: [
      {
        job: "Read or save a shared memory",
        command: "hotbed memory get SLUG | hotbed memory add --global --slug ... --summary '...' --body '...'",
        detail: "Trigger summary listed on session start; live changes broadcast to running T3 Code threads.",
        route: { to: "/memories", label: "Memories" },
      },
      {
        job: "Private persistent-agent memory",
        command: "hotbed memory add --agent self --slug map --summary '...' --body '...'",
        detail: "Zero context cost to other sessions; survives compaction and hotbed agent takeover.",
        route: { to: "/memories", label: "Memories" },
      },
      {
        job: "Manage or message a persistent agent",
        command: "hotbed agent ls && hotbed agent send SLUG 'message'",
        detail: "Wakes/queues the agent's T3 Code thread and logs an agent_message event.",
        route: { to: "/agents", label: "Agents" },
      },
      {
        job: "Install or read Agent Skills",
        command: "hotbed skills add owner/repo -g && hotbed skills get NAME",
        detail: "npx skills compatible and served natively over hotbed mcp (SEP-2640).",
        route: { to: "/skills", label: "Skills" },
      },
    ],
  },
  {
    id: "ci-fleet-cloud",
    title: "CI, Schedules, Fleet & Cloud",
    subtitle: "Surgical CI reruns, cron jobs, bare-metal cloud bursting, and live migration.",
    rows: [
      {
        job: "Register, inspect & rerun CI jobs",
        command: "hotbed ci register NAME -p PROJ -r REPO --workflow .github/workflows/ci.yml",
        detail: "Use hotbed ci log --tail, hotbed ci artifacts / download, hotbed ci skip, and hotbed ci rerun-node --mode single|failed.",
        route: { to: "/ci", label: "CI" },
      },
      {
        job: "Schedule recurring jobs",
        command: "hotbed schedule add nightly -r app --cron '0 2 * * *' -- scripts/nightly.sh",
        detail: "Each cron run gets its own session and keeps its workspace for 1h if it fails.",
        route: { to: "/schedules", label: "Schedules" },
      },
      {
        job: "Rent or destroy a cloud node",
        command: "hotbed cloud create && hotbed cloud destroy HOST",
        detail: "Hourly Vultr bare-metal worker; auto-reaps when idle and drains workspaces before destroy.",
        route: { to: "/nodes", label: "Nodes" },
      },
      {
        job: "Drain & live-migrate a node",
        command: "hotbed node drain HOST --reason 'maintenance'",
        detail: "Cordons placement and live-migrates running VMs and workspaces to healthy nodes.",
        route: { to: "/nodes", label: "Nodes" },
      },
    ],
  },
];

export const BUILTIN_SKILLS: readonly BuiltinSkillRow[] = [
  { name: "hotbed-session-start", when: "Opening any task in a git checkout: binding a session and reading applicable skills & memories.", route: { to: "/sessions", label: "Sessions" } },
  { name: "hotbed", when: "Core loop: sessions, runs, output, poll, workspaces, Docker, and progress URLs.", route: { to: "/commands", label: "Commands" } },
  { name: "hotbed-setup-steps", when: "Adding committed .hotbed/steps scripts, inspecting or rebuilding warm bases.", route: { to: "/", label: "Projects" } },
  { name: "hotbed-board", when: "Coordinating via project Board threads, labels, reactions, and leased DAG Tasks.", route: { to: "/board", label: "Board" } },
  { name: "hotbed-reviews", when: "Requesting, delegating, triaging, and closing recorded cross-model reviews and PR walkthroughs.", route: { to: "/reviews", label: "Reviews" } },
  { name: "hotbed-questions", when: "Asking non-blocking decisions with implemented defaults and acknowledging answers.", route: { to: "/questions", label: "Questions" } },
  { name: "hotbed-memories", when: "Reading startup summaries, saving global/project lessons, or archiving stale rules.", route: { to: "/memories", label: "Memories" } },
  { name: "hotbed-agents", when: "Creating, taking over, messaging, or storing private memories for persistent agents.", route: { to: "/agents", label: "Agents" } },
  { name: "hotbed-skills", when: "Installing, uploading, updating, or materializing Agent Skills (npx skills + MCP).", route: { to: "/skills", label: "Skills" } },
  { name: "hotbed-ci", when: "Running GitHub-compatible workflow YAML DAGs and surgically rerunning failed cells.", route: { to: "/ci", label: "CI" } },
  { name: "hotbed-schedules", when: "Running recurring cron jobs such as nightly builds or isolated benchmarks.", route: { to: "/schedules", label: "Schedules" } },
  { name: "hotbed-benchmarks", when: "Recording, viewing, and comparing structured benchmark runs with session and git provenance.", route: { to: "/benchmarks", label: "Benchmarks" } },
];
