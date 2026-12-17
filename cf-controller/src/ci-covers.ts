// Which CI jobs run a command exactly as written: the check behind `hotbed ci
// covers` and `hotbed run`'s refusal to queue by hand what CI runs anyway on a
// change's pull request or branch push, before the change lands.
//
// A command covers a job's steps only when it is, word for word, one or more
// whole `run:` steps of one cell of the job (in any order, each step once).
// Both are read as a shell reads them: quotes, line continuations and comments
// are settled, commands are split at newlines, `;` and `&&`, and `set` lines of
// shell options are dropped. Each word keeps what the shell does with it: a
// quoted `$(cat x)` or `|` is a literal, an unquoted one an expansion or an
// operator, and the two never match. Nothing is guessed: a single test, a
// narrower target or an extra flag is a different command and matches no step.
// What CI does that the command does not show is left out of the comparison on
// purpose (the job's env, its runner image, its actions); a caller whose run
// differs from CI's there says so with --allow-ci-step.
//
// Only what certainly runs counts:
// - events: a pull request, when the workflow takes one into any branch; a
//   push, only when the workflow takes pushes to every branch (a push to main
//   alone runs after the change lands, so a check by hand before it is no
//   duplicate); in both, as the workflow's registration and the change's copy
//   of it both say;
// - jobs and steps: their `if:` may read only github.event_name, the matrix and
//   status functions, and a job counts only once every job it needs certainly
//   runs; jobs with a dynamic matrix (which may expand to nothing), deployment
//   environments or a non-Linux runner (a run by hand goes to a Linux VM) never
//   count, nor do steps another shell runs or that read strategy.*.
//
// A manual run is never recorded as a job's attempt either: it shares neither
// the job's checkout, env nor image, so a pass of it says nothing about the
// job's (dead-ends/manual-run-as-ci-attempt.md).

import { evalExprTemplate, evalJobIf, type JobIfContext } from "./ci-expr.ts";
import {
	computeUpstreamSet,
	interpolateMatrixExpr,
	type ParsedWorkflow,
	type ParsedWorkflowTriggers,
	usesRunContext,
} from "./ci-yaml.ts";

/** A GitHub event CI runs a workflow on before a change lands, as its expressions see it. */
export type CoverEvent = "pull_request" | "push";

export interface CoveredStep {
	/** The step's place among the job's steps, from 0, as `--step-override` counts. */
	index: number;
	name: string;
	/** The step's script as CI runs it, matrix values filled in. */
	run: string;
}

export interface CoveringJob {
	jobKey: string;
	/** Its display name, matrix values filled in: "test (clippy)". */
	jobName: string;
	matrix: Record<string, string>;
	steps: CoveredStep[];
	/** The events it runs on, in the order given. */
	events: CoverEvent[];
	/**
	 * Whether a pass of the job from `hotbed ci trigger --job` on a clean commit is
	 * reused by the run CI starts for the same tree: no job it needs, nor it, reads
	 * run context (github.sha and the like), which binds a pass to its own run.
	 */
	reusable: boolean;
}

/** The triggers the webhook reads from a workflow's registration, before it reads the workflow. */
export interface RegisteredTriggers {
	pullRequest: boolean;
	pushBranches: string[];
}

/**
 * The events on which CI runs a workflow before a change lands (see the top of
 * this file): what both its registration, which the webhook checks first, and
 * the change's own copy of it take.
 */
export function coverEvents(
	change: ParsedWorkflowTriggers,
	registered: RegisteredTriggers,
): CoverEvent[] {
	const events: CoverEvent[] = [];
	// A filter on the base branch is left out: which branch a pull request
	// targets (the repo's default one, which the controller does not keep) is
	// unknown here.
	if (
		registered.pullRequest &&
		change.pullRequest &&
		change.pullRequestBranches.length === 0 &&
		change.pullRequestTypes.includes("opened") &&
		change.pullRequestTypes.includes("synchronize")
	) {
		events.push("pull_request");
	}
	if (everyBranch(registered.pushBranches) && everyBranch(change.pushBranches)) {
		events.push("push");
	}
	return events;
}

/**
 * Whether push patterns take every branch: "*" is what an unfiltered `on: push`
 * parses to, and the webhook takes it (and "**") for every branch; any
 * negation may leave a branch out.
 */
function everyBranch(patterns: string[]): boolean {
	return patterns.every((p) => !p.startsWith("!")) && patterns.some((p) => p === "*" || p === "**");
}

/**
 * A command as words, each word encoded with what the shell does with it, so
 * that equal encodings run alike: literal characters other than plainly safe
 * ones are backslash-escaped; unquoted expansions and globs are kept raw;
 * expansions inside double quotes are kept raw between \u0001 marks; and
 * operators are \u0000 and the operator.
 */
type Command = string[];

const SAFE = /[A-Za-z0-9_\-.,/:=+@%^]/;
const lit = (ch: string) => (SAFE.test(ch) ? ch : `\\${ch}`);
const literal = (s: string) => {
	let out = "";
	for (const ch of s) out += lit(ch);
	return out;
};
const OP = "\u0000";
const DQ = "\u0001";

/** The end of the $(...), ${...} or `...` expansion starting at i, past it; -1 if unterminated. */
function expansionEnd(s: string, i: number): number {
	if (s[i] === "`") {
		const end = s.indexOf("`", i + 1);
		return end < 0 ? -1 : end + 1;
	}
	const open = s[i + 1]!;
	const close = open === "(" ? ")" : "}";
	let depth = 0;
	for (let j = i + 1; j < s.length; j++) {
		if (s[j] === open) depth++;
		else if (s[j] === close && --depth === 0) return j + 1;
	}
	return -1;
}

/** $NAME as ${NAME}: where the name ends, so $A'b' is ${A}b, not ${Ab}. */
const braced = (param: string) => `\${${param.slice(1)}}`;

/** The end of a $NAME, $1 or $@-style parameter at i, past it; i when there is none. */
function parameterEnd(s: string, i: number): number {
	const m = /^\$(?:[A-Za-z_]\w*|[0-9@*#?$!-])/.exec(s.slice(i));
	return m ? i + m[0].length : i;
}

/**
 * The commands a shell script runs, each as its encoded words, or null when
 * the script uses what this reader does not follow (a here-document, an
 * unterminated quote or expansion): such a script matches nothing.
 */
export function shellCommands(script: string): Command[] | null {
	const commands: Command[] = [];
	let words: string[] = [];
	let word = "";
	let inWord = false;
	const endWord = () => {
		if (inWord) words.push(word);
		word = "";
		inWord = false;
	};
	const endCommand = () => {
		endWord();
		if (words.length > 0) commands.push(words);
		words = [];
	};
	const s = script;
	let i = 0;
	while (i < s.length) {
		const c = s[i]!;
		if (c === "\\") {
			if (s[i + 1] === "\n") {
				i += 2;
				continue;
			}
			if (i + 1 >= s.length) return null;
			word += lit(s[i + 1]!);
			inWord = true;
			i += 2;
			continue;
		}
		if (c === "'") {
			const end = s.indexOf("'", i + 1);
			if (end < 0) return null;
			word += literal(s.slice(i + 1, end));
			inWord = true;
			i = end + 1;
			continue;
		}
		if (c === '"') {
			let j = i + 1;
			for (; j < s.length && s[j] !== '"';) {
				if (s[j] === "\\" && j + 1 < s.length && '"\\$`\n'.includes(s[j + 1]!)) {
					if (s[j + 1] !== "\n") word += lit(s[j + 1]!);
					j += 2;
					continue;
				}
				if (s[j] === "`" || (s[j] === "$" && (s[j + 1] === "(" || s[j + 1] === "{"))) {
					const end = expansionEnd(s, j);
					if (end < 0) return null;
					word += DQ + s.slice(j, end) + DQ;
					j = end;
					continue;
				}
				const p = s[j] === "$" ? parameterEnd(s, j) : j;
				if (p > j) {
					word += DQ + braced(s.slice(j, p)) + DQ;
					j = p;
					continue;
				}
				word += lit(s[j]!);
				j++;
			}
			if (j >= s.length) return null;
			inWord = true;
			i = j + 1;
			continue;
		}
		if (c === "`" || (c === "$" && (s[i + 1] === "(" || s[i + 1] === "{"))) {
			const end = expansionEnd(s, i);
			if (end < 0) return null;
			word += s.slice(i, end);
			inWord = true;
			i = end;
			continue;
		}
		if (c === "$" && parameterEnd(s, i) > i) {
			const end = parameterEnd(s, i);
			word += braced(s.slice(i, end));
			inWord = true;
			i = end;
			continue;
		}
		if (c === "#" && !inWord) {
			while (i < s.length && s[i] !== "\n") i++;
			continue;
		}
		if (c === "\n" || c === ";") {
			endCommand();
			i++;
			continue;
		}
		if (c === "&" && s[i + 1] === "&") {
			endCommand();
			i += 2;
			continue;
		}
		if (c === "<" && s[i + 1] === "<") {
			if (s[i + 2] !== "<") return null; // a here-document: its body is not words
			endWord();
			words.push(`${OP}<<<`);
			i += 3;
			continue;
		}
		if ("|&<>()".includes(c)) {
			let op = c;
			if ((c === "|" || c === ">") && s[i + 1] === c) op += c;
			i += op.length;
			// Digits right before a redirect name its file descriptor (2>log),
			// not a word of the command (2 >log).
			const fd = (c === "<" || c === ">") && inWord && /^[0-9]+$/.test(word) ? word : "";
			if (fd) {
				word = "";
				inWord = false;
			}
			endWord();
			words.push(OP + fd + op);
			continue;
		}
		if (c === " " || c === "\t" || c === "\r") {
			endWord();
			i++;
			continue;
		}
		// Unquoted, these expand (globs, braces, ~): kept raw. Anything else is
		// itself.
		word += "*?[]{}~".includes(c) ? c : lit(c);
		inWord = true;
		i++;
	}
	endCommand();
	// `set -n` (noexec): what follows is read, never run.
	if (commands.some((cmd) => isShellOptions(cmd) && noExec(cmd.slice(1)))) return null;
	return commands.filter((cmd) => !isShellOptions(cmd));
}

/** `set -euo pipefail` and the like: how a script runs, not what it checks. */
function isShellOptions(cmd: Command): boolean {
	if (cmd[0] !== "set" || cmd.length < 2) return false;
	for (let i = 1; i < cmd.length; i++) {
		const w = cmd[i]!;
		if (!/^[-+][A-Za-z]+$/.test(w)) return false;
		if (w.endsWith("o")) {
			// -o NAME, or a cluster ending in it (-euo pipefail).
			if (!/^[a-z]+$/.test(cmd[i + 1] ?? "")) return false;
			i++;
		}
	}
	return true;
}

/** Whether shell options turn on noexec (-n, -o noexec): the shell reads commands, runs none. */
function noExec(options: string[]): boolean {
	return options.some(
		(w, i) =>
			/^-[A-Za-z]*n[A-Za-z]*$/.test(w) ||
			(w === "noexec" && /^-[A-Za-z]*o$/.test(options[i - 1] ?? "")),
	);
}

const SHELLS = new Set(["bash", "sh", "dash", "zsh"]);

/**
 * The commands an argument vector runs: a shell's `-c` script read as one, or
 * else the vector itself as one command of literal words.
 */
export function argvCommands(args: string[]): Command[] | null {
	if (args.length === 0) return null;
	const shell = args[0]!.slice(args[0]!.lastIndexOf("/") + 1);
	if (SHELLS.has(shell)) {
		for (let i = 1; i < args.length; i++) {
			const a = args[i]!;
			if (a === "-o" || a === "+o") {
				i++;
				continue;
			}
			if (/^-[A-Za-z]*c[A-Za-z]*$/.test(a)) {
				// Words after the script are its $0, $1, ...: what it runs then
				// depends on them. Under noexec it runs nothing.
				if (i + 2 < args.length || noExec(args.slice(1, i + 1))) return null;
				const script = args[i + 1];
				return script === undefined ? null : shellCommands(script);
			}
			if (!a.startsWith("-") && !a.startsWith("+")) break;
		}
	}
	return [args.map(literal)];
}

// The names an expression may read and still be known before a run: the
// event's name, the matrix, literals, status functions and functions of them.
// Not strategy: the runner fills only some of it (internal/ci/exec.go).
const STATIC_ROOTS = new Set([
	"github",
	"matrix",
	"true",
	"false",
	"null",
	"success",
	"always",
	"contains",
	"startsWith",
	"endsWith",
	"format",
	"join",
	"toJSON",
	"fromJSON",
]);

/** Whether expr reads only what is known before a run (see STATIC_ROOTS). */
export function staticExpr(expr: string): boolean {
	const code = expr.replace(/'(?:[^']|'')*'/g, "''");
	for (const m of code.matchAll(/[A-Za-z_][\w-]*/g)) {
		const at = m.index;
		if (at > 0 && /[\w.-]/.test(code[at - 1]!)) continue; // a property name
		if (!STATIC_ROOTS.has(m[0])) return false;
		if (m[0] === "github" && !/^\.event_name(?![\w-])/.test(code.slice(at + m[0].length))) {
			return false;
		}
	}
	return true;
}

function ifContext(event: CoverEvent, matrix: Record<string, string>): JobIfContext {
	return {
		github: {
			event_name: event,
			ref: "",
			ref_name: "",
			sha: "",
			actor: "",
			repository: "",
			workflow: "",
		},
		needs: {},
		matrix,
		env: {},
		inputs: {},
		upstreamFailed: false,
		upstreamCancelled: false,
	};
}

/** Whether a job's or step's `if:` certainly holds in ctx. */
function certainlyHolds(raw: unknown, ctx: JobIfContext): boolean {
	if (raw === undefined || raw === null || raw === "") return true;
	if (typeof raw === "boolean") return raw;
	if (typeof raw !== "string") return false;
	const expr = raw.trim().replace(/^\$\{\{([\s\S]*)\}\}$/, "$1");
	if (expr.includes("${{") || !staticExpr(expr)) return false;
	return evalJobIf(expr, ctx) === true;
}

/** A template's `${{ }}` filled in when they read only what is static, else null. */
function fillTemplate(raw: string, ctx: JobIfContext): string | null {
	for (const m of raw.matchAll(/\$\{\{([\s\S]*?)\}\}/g)) {
		if (!staticExpr(m[1]!)) return null;
	}
	return evalExprTemplate(raw, ctx);
}

function record(v: unknown): Record<string, unknown> {
	return v && typeof v === "object" && !Array.isArray(v) ? (v as Record<string, unknown>) : {};
}

function runDefault(owner: unknown, key: string): string {
	const v = record(record(record(owner).defaults).run)[key];
	return typeof v === "string" ? v.trim() : "";
}

const NON_LINUX_RUNNER = /mac|windows/i;

interface CellStep {
	index: number;
	name: string;
	run: string;
	commands: Command[];
}

/** The steps of one cell of a job, in ctx, that certainly run and can match. */
function cellSteps(
	plan: ParsedWorkflow,
	rawJob: Record<string, unknown>,
	ctx: JobIfContext,
): CellStep[] {
	const steps = Array.isArray(rawJob.steps) ? rawJob.steps : [];
	const out: CellStep[] = [];
	const workflowRoot = { defaults: plan.workflowDefaults };
	steps.forEach((rawStep, index) => {
		const step = record(rawStep);
		if (typeof step.run !== "string" || !certainlyHolds(step.if, ctx)) return;
		const shell =
			(typeof step.shell === "string" ? step.shell.trim() : "") ||
			runDefault(rawJob, "shell") ||
			runDefault(workflowRoot, "shell") ||
			"bash";
		// bash or sh, as CI's template runs them (`bash -e {0}`), and not
		// under noexec (`bash -n {0}`), which runs nothing.
		const [program, ...options] = shell.split(/\s+/);
		if ((program !== "bash" && program !== "sh") || noExec(options)) return;
		const run = fillTemplate(step.run, ctx);
		if (run === null) return;
		const commands = shellCommands(run);
		if (!commands || commands.length === 0) return;
		const rawDir =
			(typeof step["working-directory"] === "string" ? step["working-directory"].trim() : "") ||
			runDefault(rawJob, "working-directory") ||
			runDefault(workflowRoot, "working-directory");
		if (rawDir && rawDir !== ".") {
			const dir = fillTemplate(rawDir, ctx);
			if (dir === null) return;
			commands.unshift(["cd", literal(dir)]);
		}
		const name = typeof step.name === "string" && step.name.trim() ? step.name.trim() : run;
		out.push({ index, name, run, commands });
	});
	return out;
}

const commandKey = (commands: Command[]) => JSON.stringify(commands);

/** How many states partition may visit before it gives up: no match. */
const PARTITION_BUDGET = 10_000;

/**
 * Steps whose commands, one whole step after another, are exactly want; null
 * when no such steps are. A step that changes directory must come last: in CI
 * each step starts at the checkout again, in one script the next would not.
 * Steps with the same commands are one choice taken up to as many times as
 * there are such steps, and a state found to fail is not visited again, so
 * repeated steps cannot blow the search up.
 */
function partition(want: Command[], steps: CellStep[]): CellStep[] | null {
	const groups = new Map<string, CellStep[]>();
	for (const step of steps) {
		const key = commandKey(step.commands);
		groups.set(key, [...(groups.get(key) ?? []), step]);
	}
	const kinds = [...groups.values()].map((same) => ({
		commands: same[0]!.commands,
		changesDir: same[0]!.commands.some((c) => c[0] === "cd"),
		steps: same,
	}));
	const used = kinds.map(() => 0);
	const chosen: number[] = [];
	const failed = new Set<string>();
	let budget = PARTITION_BUDGET;
	const from = (pos: number): boolean => {
		if (pos === want.length) return chosen.length > 0;
		const last = chosen.at(-1);
		if (last !== undefined && kinds[last]!.changesDir) return false;
		const state = `${pos}:${used.join(",")}:${last ?? ""}`;
		if (failed.has(state) || --budget < 0) return false;
		for (let k = 0; k < kinds.length; k++) {
			const kind = kinds[k]!;
			if (used[k] === kind.steps.length || pos + kind.commands.length > want.length) continue;
			if (!kind.commands.every((c, n) => sameCommand(c, want[pos + n]!))) continue;
			used[k]++;
			chosen.push(k);
			if (from(pos + kind.commands.length)) return true;
			chosen.pop();
			used[k]--;
		}
		failed.add(state);
		return false;
	};
	if (!from(0)) return null;
	const taken = kinds.map(() => 0);
	return chosen.map((k) => kinds[k]!.steps[taken[k]!++]!);
}

const sameCommand = (a: Command, b: Command) =>
	a.length === b.length && a.every((w, i) => w === b[i]);

/**
 * The cells of plan's jobs whose steps args runs exactly (see the top of this
 * file), on any of events. Jobs in exclude are left out: CI does not run them.
 */
export function coveringJobs(
	plan: ParsedWorkflow,
	events: CoverEvent[],
	args: string[],
	exclude: string[] = [],
): CoveringJob[] {
	const want = argvCommands(args);
	if (!want || want.length === 0 || events.length === 0) return [];
	const readsContext = new Map<string, boolean>();
	for (const [key, job] of plan.jobs) {
		readsContext.set(
			key,
			usesRunContext(JSON.stringify([plan.workflowEnv, plan.workflowDefaults, job.rawJob])),
		);
	}
	// A cell runs once every job its job needs certainly ran (and passed, which
	// a failing change reports anyway) and its `if:` holds for it; a job with a
	// dynamic matrix may expand to no cells and be skipped, and its dependents
	// with it.
	const memo = new Map<string, boolean>();
	const jobRuns = (key: string, event: CoverEvent): boolean => {
		const id = `${event}\0${key}`;
		const known = memo.get(id);
		if (known !== undefined) return known;
		const job = plan.jobs.get(key)!;
		const runs =
			!exclude.includes(key) &&
			!job.hasDynamicMatrix &&
			job.needs.every((dep) => jobRuns(dep, event)) &&
			job.matrixCombos.some((combo) => certainlyHolds(job.ifExpr, ifContext(event, combo)));
		memo.set(id, runs);
		return runs;
	};
	const out: CoveringJob[] = [];
	for (const key of plan.jobOrder) {
		const job = plan.jobs.get(key)!;
		if (job.hasDynamicMatrix || job.rawJob.environment !== undefined) continue;
		const total = job.matrixCombos.length;
		job.matrixCombos.forEach((combo, idx) => {
			const runsOn = job.runsOn.map((r) => interpolateMatrixExpr(r, combo, total, idx));
			if (runsOn.some((r) => NON_LINUX_RUNNER.test(r) || r.includes("${{"))) return;
			let found: { steps: CellStep[]; events: CoverEvent[] } | null = null;
			for (const event of events) {
				const ctx = ifContext(event, combo);
				if (!jobRuns(key, event) || !certainlyHolds(job.ifExpr, ctx)) continue;
				const steps = partition(want, cellSteps(plan, job.rawJob, ctx));
				if (!steps) continue;
				if (found) found.events.push(event);
				else found = { steps, events: [event] };
			}
			if (!found) return;
			out.push({
				jobKey: key,
				jobName: interpolateMatrixExpr(job.name, combo, total, idx),
				matrix: combo,
				steps: found.steps
					.map(({ index, name, run }) => ({ index, name, run }))
					.sort((a, b) => a.index - b.index),
				events: found.events,
				reusable: ![...computeUpstreamSet(plan, key)].some((k) => readsContext.get(k)),
			});
		});
	}
	return out;
}
