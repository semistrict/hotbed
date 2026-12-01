// The reminders the controller appends to its answers to agents.
import type { Project } from "./gen/hotbed/v1/hotbed_pb.ts";
import { ISSUE_PROJECT } from "./services/issues.ts";

export function setupStepsReminder(p?: Project | null): string {
	// A repo's steps live in its .hotbed/steps, which the controller never
	// reads, so the reminder is the same whatever the project has.
	const whose = p?.name ? `project ${p.name}'s repos have` : "each repo has";
	return `Reminder: make sure ${whose} setup steps in .hotbed/steps (\`hotbed step ls\`; \`hotbed step add NAME -- ...\` tries one in your workspace and writes it there, to commit; a \`# hotbed: every-pull\` line for dependency installs and builds) for common things like toolchain installs, dependencies, and pre-builds. By default, after all setup steps have run, common dev commands (build, test, check, lint, etc.) should run without downloading or compiling anything.`;
}

// Where a lesson goes. Every memory's summary costs every session's context,
// so the reminders below send a lesson to the place it will be found first
// (its fix, the repo, a skill) and to memory only when it has no such home.
const LESSON_HOMES =
	'fix its cause, or write it where it will be found (the repo\'s AGENTS.md, a comment by the code, the tool\'s skill); save a memory only for what has no such home (a preference, a machine fact, a workaround naming its open bug): `hotbed memory ls -q WORD` for one to update, else `hotbed memory add --slug SLUG --summary "when it applies" --body "..." --rationale "..."` (MCP: `memory_add`).';

export const MEMORY_FAILURE_REMINDER = `Reminder: if this failure revealed a reusable fix or quirk, ${LESSON_HOMES}`;

export const MEMORY_FEEDBACK_REMINDER = `Reminder: if this user answer or review feedback reflects a standing preference or convention, ${LESSON_HOMES}`;

export const MEMORY_FIX_REMINDER = `Reminder: if this defect exposed a reusable pitfall or invariant, ${LESSON_HOMES}`;

export const MEMORY_SESSION_END_REMINDER = `Before wrapping up: if this session taught something reusable, ${LESSON_HOMES} Archive memories it made obsolete with \`hotbed memory archive ID --reason "..."\`.`;

export function memorySavingReminder(): string {
	return `Lessons: ${LESSON_HOMES} Archive obsolete memories with \`hotbed memory archive ID --reason "..."\`.`;
}

/**
 * How an agent reports a problem with hotbed itself, once, and counts its
 * own hitting of one already reported: all on ISSUE_PROJECT's board.
 */
export function issueReminder(): string {
	const p = ISSUE_PROJECT;
	return `Hotbed itself failing you (a bug, a missing capability, a misleading error)? Search its board first: \`hotbed board read -p ${p} --text WORD\`. Hit one already there: +1 it (\`hotbed board react ID thumbs_up\`) and reply what you saw if it adds anything (\`hotbed board reply ID "..."\`). Else \`hotbed issue report TITLE -m DETAILS\` (a task on the ${p} board).`;
}

export function compilerCacheReminder(): string {
	return 'Compiler caches: `ccache` (`$CCACHE_DIR=/work/.hotbed/ccache`, `/usr/lib/ccache` on `PATH`) and `sccache` (`$SCCACHE_DIR=/work/.hotbed/sccache`, wired via Cargo config) are preconfigured and shared across nodes via CladeFS base capture. For custom/bundled toolchains (e.g. GN `cc_wrapper="ccache"`, CMake `-DCMAKE_*_COMPILER_LAUNCHER=ccache`), keep the default `$CCACHE_DIR`/`$SCCACHE_DIR`; disable per-command with `CCACHE_DISABLE=1` or `RUSTC_WRAPPER=""`, and run `hotbed workspace capture` to publish a warmed workspace immediately.';
}

export function sessionStartReminder(p?: Project | null): string {
	return `${setupStepsReminder(p)}\n${compilerCacheReminder()}\n${memorySavingReminder()}\n${issueReminder()}`;
}
