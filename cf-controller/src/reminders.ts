// The reminders the controller appends to its answers to agents.
import type { MemoryBriefing, Project, Review, Reviewer } from "./gen/hotbed/v1/hotbed_pb.ts";
import type { UnresolvedReview } from "./store/reviews.ts";
import { HOTBED_FIXER_WORKSTREAM_ID, ISSUE_PROJECT } from "./services/issues.ts";

export interface ReviewDefaults {
	provider: string;
	model: string;
}

export const DEFAULT_REVIEW_PROVIDER = "claudeAgent";
export const DEFAULT_REVIEW_MODEL = "claude-opus-5-5";
export const MAX_REVIEW_ROUNDS = 4;

function reviewProviderLabel(provider: string): string {
	const p = provider.trim().toLowerCase();
	if (p === "claudeagent" || p.startsWith("claude")) return "Claude";
	if (p === "codex") return "Codex";
	if (p === "antigravity") return "Antigravity";
	return provider;
}

function reviewProviderSearchHint(provider: string): string {
	const p = provider.trim().toLowerCase();
	if (p === "claudeagent" || p.startsWith("claude")) return "claude";
	return provider;
}

export function setupStepsReminder(p?: Project | null): string {
	// A repo's steps live in its .hotbed/steps, which the controller never
	// reads, so the reminder is the same whatever the project has.
	const whose = p?.name ? `project ${p.name}'s repos have` : "each repo has";
	return `Reminder: make sure ${whose} setup steps in .hotbed/steps (\`hotbed step ls\`; \`hotbed step add NAME -- ...\` tries one in your workspace and writes it there, to commit; a \`# hotbed: every-pull\` line for dependency installs and builds; workspace-wide env vars go in \`$HOTBED_ENV_DIR/NAME.env\`) for common things like toolchain installs, dependencies, and pre-builds. By default, after all setup steps have run, common dev commands (build, test, check, lint, etc.) should run without downloading or compiling anything. Do not install repo dependencies locally (e.g. \`pnpm install\` / \`vp i\`) just to run formatters or codegen — run them on Hotbed with \`hotbed run --sync-back\` (or pull changes back with \`hotbed pull\`).`;
}

// Where a lesson goes. Every memory's summary costs every session's context,
// so the reminders below send a lesson to the place it will be found first
// (its fix, the repo, a skill) and to memory only when it has no such home.
const LESSON_HOMES =
	"fix its cause, or write it where it will be found (the repo's AGENTS.md, a comment by the code, the tool's skill); save a memory only for what has no such home (a preference, a machine fact, a workaround naming its open bug): `hotbed memory ls -q WORD` for one to update, else `hotbed memory add --slug SLUG --summary \"when it applies\" --body \"...\" --rationale \"...\"` (MCP: `memory_add`). Default to project-local scope (omit `--global`); for cross-project language/toolchain quirks use `--global --when-file PATTERN` (e.g. `--when-file '*.blood'`, `--when-file 'Cargo.toml'`); reserve unfiltered `--global` strictly for universal user preferences or fleet-wide machine facts.";

export const MEMORY_FAILURE_REMINDER = `Reminder: if this failure revealed a reusable fix or quirk, ${LESSON_HOMES}`;

export const MEMORY_FEEDBACK_REMINDER = `Reminder: if this user answer or review feedback reflects a standing preference or convention, ${LESSON_HOMES}`;

export const MEMORY_FIX_REMINDER = `Reminder: if this defect exposed a reusable pitfall or invariant, ${LESSON_HOMES}`;

export const REVIEW_PR_DESCRIPTION_REMINDER =
	"PR descriptions: do not include Hotbed review links or review numbers (they are internal to Hotbed); describe the reviews in general terms instead.";

export const MEMORY_SESSION_END_REMINDER = `Before wrapping up: if this session taught something reusable, ${LESSON_HOMES} Archive memories it made obsolete with \`hotbed memory archive ID --reason "..."\`.`;

export function persistentAgentMemoryReminder(agentSlug?: string): string {
	const who = agentSlug ? ` (\`${agentSlug}\`)` : "";
	return `Persistent agent memory${who} — USE AGGRESSIVELY: unlike shared global/project memories, your private agent-scoped memories (\`--agent self\`) cost other sessions nothing and survive context compaction, restarts, and \`hotbed agent takeover\`. Aggressively record domain knowledge, architecture maps, file/symbol pointers, debugging findings, ongoing investigations, decisions, user preferences for your domain, and open threads: \`hotbed memory add --agent self --slug SLUG --summary "when to read" --body "..."\` (MCP: \`memory_add\` with \`agent: "self"\`), update with \`hotbed memory edit ID\` / \`--supersede ID\`, and prune stale notes with \`hotbed memory archive ID\`.`;
}

export function persistentAgentSessionEndReminder(agentSlug?: string): string {
	const who = agentSlug ? ` (\`${agentSlug}\`)` : "";
	return `Before wrapping up as persistent agent${who}: AGGRESSIVELY save any new domain knowledge, architecture notes, debugging findings, decisions, or ongoing state to your private agent memory (\`hotbed memory add --agent self --slug SLUG --summary "when to read" --body "..."\` or \`hotbed memory edit ID\`) and archive stale ones (\`hotbed memory archive ID\`) so nothing is lost across compaction or takeover. For lessons shared across all sessions: ${LESSON_HOMES}`;
}

export function memorySavingReminder(): string {
	return `Lessons: ${LESSON_HOMES} Archive obsolete memories with \`hotbed memory archive ID --reason "..."\`.`;
}

/**
 * How an agent reports a problem with hotbed itself: the hotbed board is
 * closed to new issues; add tasks to the Hotbed Fixer workstream in Dockyard 7.
 */
export function issueReminder(): string {
	const p = ISSUE_PROJECT;
	return `Hotbed infra failing, wedging, stalling, or forcing a workaround (stuck draining, memory holds, timeouts, refused placements, setup-step failures, bugs, or misleading errors)? Report it AUTOMATICALLY without waiting for the user to ask — never silently work around it: the ${p} board is closed to new issues — add a task to the Hotbed Fixer workstream (${HOTBED_FIXER_WORKSTREAM_ID}) in Dockyard 7 instead (\`d7_add_workstream_item\` or \`d7_suggest_task\`). Existing ${p} board threads remain readable (\`hotbed board read -p ${p} --text WORD\`) and can still be +1'd (\`hotbed board react ID thumbs_up\`) or replied to (\`hotbed board reply ID "..."\`).`;
}

export function compilerCacheReminder(): string {
	return 'Compiler caches: `ccache` (`$CCACHE_DIR=/work/.hotbed/ccache`, `/usr/lib/ccache` on `PATH`) and `sccache` (`$SCCACHE_DIR=/work/.hotbed/sccache`, wired via Cargo config) are preconfigured and shared across nodes via CladeFS base capture. For custom/bundled toolchains (e.g. GN `cc_wrapper="ccache"`, CMake `-DCMAKE_*_COMPILER_LAUNCHER=ccache`), keep the default `$CCACHE_DIR`/`$SCCACHE_DIR`; disable per-command with `CCACHE_DISABLE=1` or `RUSTC_WRAPPER=""`, and run `hotbed workspace capture` to publish a warmed workspace immediately.';
}

export function commandProgressReminder(): string {
	return 'Live progress: for long-running commands (builds, large test suites, migrations, benchmarks), report live status and percent complete via `curl -fsS --max-time 2 "$HOTBED_PROGRESS_URL" -d \'{"status":"...","percent":50}\' >/dev/null 2>&1 || true` (or `?status=...&percent=50`, zero credentials, auto-scoped per command; displayed in the Cockpit UI, `hotbed ps`, `hotbed session status`, and `hotbed output`).';
}

export function benchmarksReminder(): string {
	return "Benchmarks: whenever you run a benchmark, A/B perf test, or profiling measurement, record it with `hotbed bench record` (including `--command-id CMD`, `--description`, `--expectations`, and `--interpretation`; `--file profiles/runs/<slug>.json` imports cladefs runs verbatim), and compare before/after runs with `hotbed bench compare` (see `hotbed skills get hotbed-benchmarks`).";
}

export function benchCommandCompletedReminder(commandIds: string[]): string | undefined {
	if (commandIds.length === 0) return undefined;
	const cmdFlag =
		commandIds.length === 1
			? ` --command-id ${commandIds[0]}`
			: ` --command-id <${commandIds.join("|")}>`;
	const noun =
		commandIds.length === 1 ? "this isolated measurement" : "these isolated measurements";
	return `Reminder: record ${noun} with \`hotbed bench record${cmdFlag} --description "..." --expectations "..." --interpretation "..."\` (or \`--file run.json\`; see \`hotbed skills get hotbed-benchmarks\`).`;
}

export function ciReminder(): string {
	return "CI (don't run its checks by hand, skip unnecessary jobs, source reuse & mid-run reruns): Never run by hand (`hotbed run`) the checks a repo's CI runs anyway on your push or PR (`hotbed ci workflows`): push and let CI run them, or, for CI's result before pushing, `hotbed ci trigger NAME --job KEY --event pull_request` from a clean commit; `hotbed run` is for what CI does not run (one failing test, a seed loop, a measurement), and refuses a command that is a CI job's step word for word (`hotbed ci covers -- CMD`; `--allow-ci-step` when your run must differ from CI's). Actively skip unnecessary CI jobs whenever submitting a PR, pushing updates, or rebasing — do NOT waste CI time running jobs that cannot be affected: (1) docs/comments/non-code changes, (2) a rebase/merge where CI already passed beforehand and conflict resolution was trivial, or (3) a code change that obviously cannot affect a job or test suite. After committing (before pushing, or right after while runs are active), run `hotbed ci skip --all --reason \"...\"` or `hotbed ci skip --job NAME --reason \"...\"` (repeatable; matches job keys, matrix display names, or `*` globs). It binds to the exact commit & Git tree (automatically stopping matching active jobs and reporting `skipped` to GitHub without booting VMs, and never carries over to later code edits). Also: Hotbed CI tracks passing jobs by Git tree and job spec hash across squash merges and rebases (`hotbed ci trigger NAME` before pushing bundles clean commits and reuses passes; `--fresh` bypasses reuse & skips). While a run is active, `hotbed ci rerun-node RUN_ID --mode failed|single|downstream` safely reruns failed/targeted jobs or matrix cells without disturbing sibling jobs still running.";
}

export function sessionStartReminder(
	p?: Project | null,
	persistentAgentSlug?: string,
	memories?: MemoryBriefing,
): string {
	const parts = [
		setupStepsReminder(p),
		compilerCacheReminder(),
		commandProgressReminder(),
		benchmarksReminder(),
		ciReminder(),
	];
	if (memories) {
		const omitted = memories.omitted + memories.agentOmitted;
		if (omitted > 0) {
			parts.unshift(
				`Hotbed omitted ${omitted} memory ${omitted === 1 ? "summary" : "summaries"} from this briefing (${memories.omitted} shared, ${memories.agentOmitted} private) for space. Tell the user how many were omitted and recommend memory cleanup by merging duplicates or archiving stale entries.`,
			);
		}
	}
	if (persistentAgentSlug) {
		parts.push(persistentAgentMemoryReminder(persistentAgentSlug));
	}
	parts.push(memorySavingReminder(), issueReminder());
	return parts.join("\n");
}

function reviewVersionCmd(r: Review): string {
	if (r.base) {
		return `git diff ${r.base} ${r.head}`;
	}
	return `git show ${r.head} (whole tree at ${r.head})`;
}

function reviewRoundsGuidance(round?: number): string {
	const core = `Limit reviews to at most ${MAX_REVIEW_ROUNDS} rounds. In later rounds (rounds 3–${MAX_REVIEW_ROUNDS}), explicitly instruct the reviewer sub-agent to focus only on extremely important issues that truly must be fixed now and cannot be deferred (skip nits, polish, and deferrable cleanups). Every fix can introduce new bugs—do not get trapped in an endless fix/re-review cycle; defer non-critical issues (\`hotbed review defer\`) so closing the review files them as board issues, or mark intentional tradeoffs \`wont-fix\`.`;
	if (!round || round <= 0) return `Review rounds: ${core}`;
	if (round >= MAX_REVIEW_ROUNDS) {
		return `Review round ${round} of ${MAX_REVIEW_ROUNDS} (final round on this base): explicitly instruct the reviewer sub-agent to focus ONLY on extremely important, non-deferrable blockers (critical correctness, crashes, data loss, security). Remember that every fix can introduce new bugs and we must not enter an endless cycle—defer anything non-critical with \`hotbed review defer\` and do not start further review rounds after this one.`;
	}
	if (round >= MAX_REVIEW_ROUNDS - 1) {
		return `Review round ${round} of ${MAX_REVIEW_ROUNDS} (late round on this base): explicitly instruct the reviewer sub-agent to focus ONLY on extremely important issues that truly must be fixed now and cannot be deferred. Remember that every fix can introduce new bugs—do not get trapped in an endless cycle; defer non-critical issues with \`hotbed review defer\` and stop at round ${MAX_REVIEW_ROUNDS} at most.`;
	}
	return `Review round ${round} of ${MAX_REVIEW_ROUNDS}: ${core}`;
}

export function reviewRequestReminder(
	r: Review,
	round?: number,
	defaults: ReviewDefaults = { provider: DEFAULT_REVIEW_PROVIDER, model: DEFAULT_REVIEW_MODEL },
): string {
	const version = reviewVersionCmd(r);
	const instructionsNote = r.instructions.trim() ? " and the review instructions" : "";
	const defProvider = defaults.provider.trim() || DEFAULT_REVIEW_PROVIDER;
	const defModel = defaults.model.trim() || DEFAULT_REVIEW_MODEL;
	const label = reviewProviderLabel(defProvider);
	const searchHint = reviewProviderSearchHint(defProvider);
	return [
		`Next: conduct review #${r.id} using the T3 Code orchestrator sub-agent facility (default reviewer: ${label} \`${defModel}\`, unless the user asked for a different provider/model).`,
		`1. Call \`orchestrator_capabilities\` (e.g. \`search: "${searchHint}"\`) to confirm available providers/models, then launch a reviewer sub-agent with \`delegate_task\` (via \`tool_search\` + \`tool_call\` if deferred, or \`acp-mcp-call delegate_task\` if T3 MCP tools are absent; never use native sub-agent tools for another provider/model): \`role: "review"\`, \`mode: "async"\`, \`target: { providerInstanceId: "${defProvider}", model: "${defModel}" }\` (keep default \`isolation: "shared"\` so the reviewer can read the pinned commits in this checkout).`,
		`2. In \`task\`, give the reviewer review #${r.id}, this checkout path, the exact version to inspect (\`${version}\`)${instructionsNote}, and tell it to: inspect read-only (never edit files), run \`hotbed review start ${r.id} --model ${defModel}\`, report findings with \`hotbed review findings ${r.id}\` (JSON \`{"findings": [...]}\` with \`short_summary\` <= 60 chars and \`locations: [{path, start_line, end_line, excerpt}]\`; flag real out-of-diff bugs with \`severity: "pre_existing"\`; \`{"findings": []}\` if clean — or if hotbed is unreachable, end its report with a \`\`\`json hotbed-findings fenced block so you can submit it via \`--from-report\`), and finish with \`hotbed review finish ${r.id} --summary "..."\` (or \`hotbed review fail ${r.id} --reason "..."\`).`,
		`3. When the delegated reviewer completes, inspect \`hotbed review show ${r.id}\`, verify and triage every finding (\`fixed\`, \`defer\`, \`invalid\`, \`wont-fix\`, \`dismiss\`; an \`accept\`ed one still waits on \`fixed\` or another of those), and share \`hotbed review link ${r.id}\` with the user in chat. The review closes by itself once no finding is left open or accepted, filing deferred ones as board issues.`,
		`4. Walkthrough (optional, recommended for human review): attach a hunk-based narrative PR walkthrough (with automatic noise filtering into the final "Other changes" step) via \`hotbed review walkthrough ${r.id} --from-commits\` (multi-commit PRs), \`--from-diff\` (auto-filtered baseline + hunk IDs), or \`--plan-file plan.json\` (custom hunk-level narrative).`,
		REVIEW_PR_DESCRIPTION_REMINDER,
		reviewRoundsGuidance(round),
	].join("\n");
}

export function reviewStartReminder(
	r: Review,
	rv?: Reviewer,
	round?: number,
	defaults: ReviewDefaults = { provider: DEFAULT_REVIEW_PROVIDER, model: DEFAULT_REVIEW_MODEL },
): string {
	const version = reviewVersionCmd(r);
	const reviewerFlag = rv && rv.id > 0 ? ` --reviewer ${rv.id}` : "";
	const defProvider = defaults.provider.trim() || DEFAULT_REVIEW_PROVIDER;
	const defModel = defaults.model.trim() || DEFAULT_REVIEW_MODEL;
	const label = reviewProviderLabel(defProvider);
	const searchHint = reviewProviderSearchHint(defProvider);
	const model = rv?.model?.trim() || defModel;
	const targetNote =
		model === defModel
			? `default reviewer: ${label} \`${defModel}\` (\`target: { providerInstanceId: "${defProvider}", model: "${defModel}" }\`)`
			: `default reviewer: ${label} \`${defModel}\` (\`target: { providerInstanceId: "${defProvider}", model: "${defModel}" }\`); this reviewer pass${rv?.id ? ` (#${rv.id})` : ""} is registered for \`${model}\``;
	return [
		`Review #${r.id} started (${targetNote}).`,
		`- Orchestrating from a parent thread: conduct this review using the T3 Code orchestrator sub-agent facility — call \`orchestrator_capabilities\` (e.g. \`search: "${searchHint}"\`), then \`delegate_task\` (via \`tool_search\` + \`tool_call\` if deferred, or \`acp-mcp-call delegate_task\` if T3 MCP tools are absent; never use native sub-agent tools for another provider/model) with \`role: "review"\`, \`mode: "async"\`, \`target: { providerInstanceId: "${defProvider}", model: "${defModel}" }\` (or the requested provider/model; keep default \`isolation: "shared"\` so the reviewer can read the pinned commits in this checkout). Give the child review #${r.id}, this checkout path, \`${version}\`, and any review instructions. If the child cannot reach hotbed directly, tell it to end its report with a \`\`\`json hotbed-findings fenced block and submit it from the parent via \`hotbed review findings ${r.id}${reviewerFlag} --from-report REPORT\` and \`hotbed review finish ${r.id}${reviewerFlag} --summary "..."\`.`,
		`- Already the delegated reviewer sub-agent: do the review yourself (do not spawn nested sub-agents). Inspect \`${version}\` and surrounding code read-only (never edit files), report findings with \`hotbed review findings ${r.id}${reviewerFlag}\` (\`{"findings": [...]}\` with \`short_summary\` <= 60 chars and \`locations: [{path, start_line, end_line, excerpt}]\`; flag real out-of-diff bugs with \`severity: "pre_existing"\`; \`{"findings": []}\` if clean), and end with \`hotbed review finish ${r.id}${reviewerFlag} --summary "..."\` (or \`hotbed review fail ${r.id}${reviewerFlag} --reason "..."\`).`,
		reviewRoundsGuidance(round),
	].join("\n");
}

/** At most this many reviews in the reminder of the reviews a session has yet to finish with. */
export const UNRESOLVED_REVIEWS_SHOWN = 5;

/**
 * The done reviews a session (or its T3 Code thread) requested and has yet to
 * finish with, as session start and every poll say them until it does:
 * findings left undecided, and findings it accepted but never marked fixed,
 * which keep a review open. Undefined when there are none.
 */
export function unresolvedReviewsReminder(items: readonly UnresolvedReview[]): string | undefined {
	if (items.length === 0) return undefined;
	const ids = (xs: number[]) => xs.map((x) => `#${x}`).join(", ");
	const lines = items.map(({ review: r, open, accepted }) => {
		const parts: string[] = [];
		if (accepted.length > 0) parts.push(`accepted, not yet resolved: ${ids(accepted)}`);
		if (open.length > 0) parts.push(`undecided: ${ids(open)}`);
		return `- review ${r.id} (${r.title}): ${parts.join("; ")}`;
	});
	return [
		"Reminder: reviews you requested are done but wait on you; each closes by itself once no finding is left open or accepted:",
		...lines,
		"Once a finding is fixed: `hotbed review fixed ID FINDING --commit SHA`; otherwise `hotbed review defer` (filed as a board issue when the review closes), `wont-fix`, `invalid` or `dismiss`. `hotbed review show ID` lists them.",
	].join("\n");
}
