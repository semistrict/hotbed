// Zero-dependency YAML parser and GitHub Actions workflow DAG / matrix planner
// for the Cloudflare Worker controller.

import { evalExprValue } from "./ci-expr.ts";

export interface WorkflowDispatchInputDef {
	description: string;
	type: "string" | "boolean" | "number" | "choice" | "environment";
	required: boolean;
	hasDefault: boolean;
	defaultValue: unknown;
	options: string[];
}

export interface ParsedWorkflowTriggers {
	pushBranches: string[];
	pushTags: string[];
	pullRequest: boolean;
	pullRequestBranches: string[];
	pullRequestTypes: string[];
	crons: string[];
	workflowDispatch: boolean;
	workflowDispatchInputs: Record<string, WorkflowDispatchInputDef>;
}

/** GitHub Actions default job timeout when `timeout-minutes` is omitted (6 hours). */
export const DEFAULT_CI_JOB_TIMEOUT_MINUTES = 360;

export interface ParsedWorkflowJob {
	key: string;
	name: string;
	needs: string[];
	runsOn: string[];
	ifExpr: string;
	hasDynamicMatrix: boolean;
	maxParallel?: number | string;
	timeoutMinutes: number;
	layer: number;
	matrixCombos: Array<Record<string, string>>;
	rawJob: Record<string, unknown>;
}

export interface ParsedWorkflowConcurrency {
	group: string;
	cancelInProgress: string | boolean;
}

export interface ParsedWorkflow {
	name: string;
	triggers: ParsedWorkflowTriggers;
	jobOrder: string[];
	jobs: Map<string, ParsedWorkflowJob>;
	workflowEnv: unknown;
	workflowDefaults: unknown;
	concurrency?: ParsedWorkflowConcurrency;
}

/** Deterministic canonical JSON serialization with sorted object keys. */
export function canonicalJson(val: unknown): string {
	if (val === null || typeof val !== "object") {
		return JSON.stringify(val);
	}
	if (Array.isArray(val)) {
		return `[${val.map((v) => canonicalJson(v)).join(",")}]`;
	}
	const obj = val as Record<string, unknown>;
	const keys = Object.keys(obj).sort();
	const parts: string[] = [];
	for (const k of keys) {
		if (obj[k] === undefined) continue;
		parts.push(`${JSON.stringify(k)}:${canonicalJson(obj[k])}`);
	}
	return `{${parts.join(",")}}`;
}

const specHashEncoder = new TextEncoder();

async function sha256Hex16(input: string): Promise<string> {
	const digest = new Uint8Array(
		await crypto.subtle.digest("SHA-256", specHashEncoder.encode(input)),
	);
	let hex = "";
	for (let i = 0; i < 16; i++) {
		hex += digest[i].toString(16).padStart(2, "0");
	}
	return hex;
}

/** A finished `needs:` dependency as a dependent job sees it. */
export type JobNeeds = Record<string, { result: string; outputs: Record<string, string> }>;

/**
 * Everything a job's result can depend on besides the source tree and its own
 * definition, resolved. Known only once every job it needs has completed.
 */
export interface JobInputs {
	runId: string;
	runsOn: string;
	matrix: Record<string, unknown>;
	/** Where the cell stands among its job's cells. */
	index: number;
	total: number;
	runInputs: Record<string, unknown>;
	needs: JobNeeds;
	/** Whether the controller itself decided that the job runs, and over which matrix. */
	decided: boolean;
}

// What a cell executes. Its name is cosmetic. Its matrix values, runner and
// condition count as resolved, so that a new sibling cell, or another way to
// reach the same decision to run, leaves the cell the same.
function execution(job: ParsedWorkflowJob): Record<string, unknown> {
	const { name: _name, strategy: _strategy, if: _if, "runs-on": _runsOn, ...rest } = job.rawJob;
	return rest;
}

/**
 * Every key and value in the YAML, one to a line. Serializing it instead would
 * hide a word behind an escape: a newline before `github` reads `\ngithub`.
 */
export function yamlText(value: unknown): string {
	if (value === null || value === undefined) return "";
	if (typeof value !== "object") return String(value as string | number | boolean);
	if (Array.isArray(value)) return value.map(yamlText).join("\n");
	return Object.entries(value)
		.map(([key, v]) => `${key}\n${yamlText(v)}`)
		.join("\n");
}

// What YAML evaluates: its `${{ }}` and bare `if:` conditions, one to a line,
// with string literals emptied and `x['y']` written `x.y`.
function expressions(yaml: unknown): string {
	const found = [...yamlText(yaml).matchAll(/\$\{\{((?:'[^']*'|[^'])*?)\}\}/g)].map((m) => m[1]!);
	const conditions = (value: unknown): void => {
		if (value === null || typeof value !== "object") return;
		for (const [key, v] of Object.entries(value)) {
			if (key === "if") found.push(yamlText(v));
			else conditions(v);
		}
	};
	conditions(yaml);
	return found
		.join("\n")
		.replace(/\[\s*'([\w-]+)'\s*\]/g, ".$1")
		.replace(/'[^']*'/g, "''");
}

// Whether expressions name a context: `needs`, but not `x.needs` or `my-needs`.
function readsContext(expressions: string, context: string, unless = ""): boolean {
	return new RegExp(`(?<![\\w.-])${context}(?![\\w-])${unless}`, "i").test(expressions);
}

/**
 * Whether YAML reads the commit, ref, event or another fact of the run it is
 * in. The runner asks the same of an action's own YAML (internal/ci/runcontext.go).
 */
export function usesRunContext(...yaml: unknown[]): boolean {
	const evaluated = expressions(yaml);
	return (
		// Our parser leaves an anchor or alias as text, so it may stand for any of it.
		/^[*&][\w-]+(?:\s|$)/m.test(yamlText(yaml)) ||
		readsContext(evaluated, "github") ||
		// All of `env` holds the run's variables too.
		readsContext(evaluated, "env", "(?!\\s*\\.\\s*[\\w-])") ||
		/\bgithub\s*(?:\[|\.(?!com\b))|\bGITHUB_(?:SHA|REF|EVENT|ACTOR|HEAD|BASE|PR|RUN|WORKFLOW|REPOSITORY)(?:_\w+)?\b|\bHOTBED_CI_(?:RUN|JOB)_ID\b/i.test(
			yamlText(yaml),
		)
	);
}

const NEED_VALUE =
	/(?<![\w.-])needs\s*\.\s*([\w-]+)\s*\.\s*(?:result(?![\w-])|outputs\s*\.\s*([\w-]+))/gi;

// The values of `needs` that expressions name, or all of `needs` if they read
// it any other way (toJSON(needs), needs.*.result, a computed name). An output
// that is missing is null, which an expression tells from an empty one.
function consumedNeeds(expressions: string, needs: JobNeeds): Record<string, unknown> {
	if (readsContext(expressions.replace(NEED_VALUE, ""), "needs")) return needs;
	// As the runner finds it: the exact name, else one that differs in case. Of
	// several such it takes any, so all of them count.
	const named = <T>(values: Record<string, T>, name: string): T | null | Record<string, T> => {
		if (Object.hasOwn(values, name)) return values[name]!;
		const alike = Object.entries(values).filter(
			([key]) => key.toLowerCase() === name.toLowerCase(),
		);
		return alike.length > 1 ? Object.fromEntries(alike) : (alike[0]?.[1] ?? null);
	};
	const consumed: Record<string, unknown> = {};
	for (const [, dep, output] of expressions.matchAll(NEED_VALUE)) {
		// Job keys that differ in case alone are too odd to tell apart.
		const need = named(needs, dep!) as JobNeeds[string] | null;
		if (need && !need.outputs) return needs;
		consumed[`${dep}.${output ?? ""}`] =
			need && (output ? named(need.outputs, output) : need.result);
	}
	return consumed;
}

// Actions that the runner knows or that set up a tool: they take nothing from
// the run but what the job's YAML gives them.
const PLAIN_ACTION =
	/^(?:actions\/(?:checkout|cache|setup-[\w-]+)(?:\/[\w-]+)*|pnpm\/action-setup)@/i;
const ARTIFACT_ACTION = /^actions\/(?:upload|download)-artifact@/i;

function runsAction(job: ParsedWorkflowJob, matches: (uses: string) => boolean): boolean {
	const { steps, uses } = job.rawJob;
	if (uses) return true;
	return Array.isArray(steps) && steps.some((step) => step?.uses && matches(String(step.uses)));
}

/**
 * Whether the job may upload or download artifacts. They stay with their run, so
 * a pass of the job elsewhere left or took others.
 */
function exchangesArtifacts(job: ParsedWorkflowJob): boolean {
	return runsAction(job, (uses) => ARTIFACT_ACTION.test(uses));
}

/**
 * Whether the job runs an action whose own YAML or code, which only the runner
 * sees, may read the run's context.
 */
export function runsOpaqueAction(job: ParsedWorkflowJob): boolean {
	return runsAction(job, (uses) => !PLAIN_ACTION.test(uses));
}

/**
 * Whether a pass of the job counts for its own run alone, as far as its YAML
 * tells: it reads the run's context, exchanges artifacts, or takes an output
 * from a job that does.
 */
export function boundToRun(plan: ParsedWorkflow, key: string): boolean {
	const job = plan.jobs.get(key);
	if (!job) return false;
	const yaml = [plan.workflowEnv, plan.workflowDefaults, execution(job), job.runsOn];
	if (usesRunContext(yaml) || exchangesArtifacts(job)) return true;
	return readsContext(expressions(yaml), "needs") && job.needs.some((dep) => boundToRun(plan, dep));
}

/**
 * Names what one cell of a job executes and all it consumes, so that two cells
 * of one hash on one source tree do the same work.
 *
 * It holds the values the cell takes from its `needs:`, never the identity of
 * the jobs that made them: a dependency that must run every time (it reads the
 * commit, say) leaves its dependents reusable while it tells them the same.
 * A cell that reads its run's context or is not resolved gets a hash of its
 * run's own. What its actions do shows only once it ran: the runner reports it,
 * and a pass that read its run or exchanged artifacts is not kept for others.
 */
export async function jobSpecHash(
	plan: ParsedWorkflow,
	job: ParsedWorkflowJob,
	inputs: JobInputs,
): Promise<string> {
	const { runId, runsOn, matrix, index, total, runInputs, needs } = inputs;
	const executed = execution(job);
	const yaml = [plan.workflowEnv, plan.workflowDefaults, executed, runsOn, matrix];
	const evaluated = expressions(yaml);
	const unresolved = !inputs.decided || yamlText([runsOn, matrix]).includes("${{");
	return sha256Hex16(
		canonicalJson({
			v: 3,
			workflowEnv: plan.workflowEnv ?? null,
			workflowDefaults: plan.workflowDefaults ?? null,
			jobKey: job.key,
			job: executed,
			runsOn,
			matrix,
			context: unresolved || usesRunContext(yaml) ? runId : "",
			needs: consumedNeeds(evaluated, needs),
			...(readsContext(evaluated, "strategy")
				? { strategy: { index, total, definition: job.rawJob.strategy } }
				: {}),
			...(Object.keys(runInputs).length > 0 ? { inputs: runInputs } : {}),
		}),
	);
}

/**
 * Resolves `${{ matrix.* }}`, `${{ strategy.job-total }}`, and `${{ strategy.job-index }}`
 * placeholders in job display names and `runs-on` expressions.
 */
export function interpolateMatrixExpr(
	template: string,
	matrix: Record<string, unknown>,
	jobTotal: number,
	jobIndex = 0,
): string {
	const hasMatrixValues = Object.keys(matrix).length > 0;
	return template.replace(/\$\{\{\s*([^}]+?)\s*\}\}/g, (whole, expr: string) => {
		const trimmed = expr.trim();
		if (trimmed === "strategy.job-total") return String(jobTotal);
		if (trimmed === "strategy.job-index") return String(jobIndex);
		if (!hasMatrixValues) return whole;
		if (trimmed.startsWith("matrix.")) {
			const path = trimmed.slice("matrix.".length).trim();
			if (Object.prototype.hasOwnProperty.call(matrix, path)) {
				return scalarString(matrix[path]);
			}
			// Nested property path like `matrix.cfg.name`.
			let cur: unknown = matrix;
			let ok = true;
			for (const seg of path.split(".")) {
				if (
					cur !== null &&
					typeof cur === "object" &&
					!Array.isArray(cur) &&
					Object.prototype.hasOwnProperty.call(cur, seg)
				) {
					cur = (cur as Record<string, unknown>)[seg];
				} else {
					ok = false;
					break;
				}
			}
			if (ok) return scalarString(cur);
		}
		if (/\bmatrix\b/.test(trimmed)) {
			const val = evalExprValue(trimmed, {
				github: {
					event_name: "",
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
			});
			if (val !== undefined) return scalarString(val);
		}
		return whole;
	});
}

/**
 * Parses a GitHub Actions workflow YAML document into its job DAG and expanded matrix cells.
 */
export function parseWorkflowPlan(rawYaml: string, fallbackName = "workflow"): ParsedWorkflow {
	const root = parseSimpleYaml(rawYaml);
	if (!root || typeof root !== "object" || Array.isArray(root)) {
		throw new Error("workflow YAML must be a top-level mapping");
	}
	const rootMap = root as Record<string, unknown>;
	const name =
		typeof rootMap.name === "string" && rootMap.name.trim() ? rootMap.name.trim() : fallbackName;
	const triggers = parseTriggers(rootMap.on);
	const rawJobs = rootMap.jobs;
	if (!rawJobs || typeof rawJobs !== "object" || Array.isArray(rawJobs)) {
		throw new Error("workflow YAML has no jobs mapping");
	}
	const jobsObj = rawJobs as Record<string, unknown>;
	const jobOrder = Object.keys(jobsObj);
	if (jobOrder.length === 0) {
		throw new Error("workflow YAML has no jobs");
	}

	const jobs = new Map<string, ParsedWorkflowJob>();
	for (const key of jobOrder) {
		const jRaw = jobsObj[key];
		const jMap = (jRaw && typeof jRaw === "object" && !Array.isArray(jRaw) ? jRaw : {}) as Record<
			string,
			unknown
		>;
		const jobName = typeof jMap.name === "string" && jMap.name.trim() ? jMap.name.trim() : key;
		const needs = toStringList(jMap.needs);
		const runsOn = toStringList(jMap["runs-on"]);
		const ifExpr =
			typeof jMap.if === "string"
				? jMap.if.trim()
				: typeof jMap.if === "boolean"
					? String(jMap.if)
					: "";
		const timeoutMinutes = parseTimeoutMinutes(jMap["timeout-minutes"]);
		const strategy =
			jMap.strategy && typeof jMap.strategy === "object" && !Array.isArray(jMap.strategy)
				? (jMap.strategy as Record<string, unknown>)
				: undefined;
		const hasDynamicMatrix = strategyHasDynamicMatrix(strategy);
		const matrixCombos = hasDynamicMatrix ? [{}] : expandMatrix(strategy);
		const maxParallel = parseMaxParallel(strategy?.["max-parallel"]);
		jobs.set(key, {
			key,
			name: jobName,
			needs,
			runsOn,
			ifExpr,
			hasDynamicMatrix,
			...(maxParallel !== undefined ? { maxParallel } : {}),
			timeoutMinutes,
			layer: 0,
			matrixCombos,
			rawJob: jMap,
		});
	}

	// Validate needs references and detect cycles.
	for (const [key, job] of jobs) {
		for (const dep of job.needs) {
			if (!jobs.has(dep)) {
				throw new Error(`job "${key}" needs unknown job "${dep}"`);
			}
		}
	}
	const color = new Map<string, number>();
	const dfs = (k: string): number => {
		const c = color.get(k) ?? 0;
		if (c === 1) throw new Error(`cyclic job dependency involving "${k}"`);
		if (c === 2) return jobs.get(k)!.layer;
		color.set(k, 1);
		let maxDep = -1;
		for (const dep of jobs.get(k)!.needs) {
			const dl = dfs(dep);
			if (dl > maxDep) maxDep = dl;
		}
		const layer = maxDep + 1;
		jobs.get(k)!.layer = layer;
		color.set(k, 2);
		return layer;
	};
	for (const k of jobOrder) dfs(k);

	return {
		name,
		triggers,
		jobOrder,
		jobs,
		workflowEnv: rootMap.env ?? null,
		workflowDefaults: rootMap.defaults ?? null,
		concurrency: parseConcurrency(rootMap.concurrency),
	};
}

function parseConcurrency(raw: unknown): ParsedWorkflowConcurrency | undefined {
	if (typeof raw === "string") {
		const group = raw.trim();
		return group ? { group, cancelInProgress: false } : undefined;
	}
	if (!raw || typeof raw !== "object" || Array.isArray(raw)) return undefined;
	const obj = raw as Record<string, unknown>;
	const group = typeof obj.group === "string" ? obj.group.trim() : "";
	if (!group) return undefined;
	const cipRaw = obj["cancel-in-progress"];
	const cancelInProgress =
		typeof cipRaw === "boolean" ? cipRaw : typeof cipRaw === "string" ? cipRaw.trim() : false;
	return { group, cancelInProgress };
}

function parseMaxParallel(raw: unknown): number | string | undefined {
	if (typeof raw === "number") {
		return Number.isFinite(raw) && raw >= 1 ? Math.floor(raw) : undefined;
	}
	if (typeof raw === "string") {
		const trimmed = raw.trim();
		if (!trimmed) return undefined;
		if (trimmed.includes("${{")) return trimmed;
		const n = Number(trimmed);
		return Number.isFinite(n) && n >= 1 ? Math.floor(n) : undefined;
	}
	return undefined;
}

function parseTimeoutMinutes(raw: unknown): number {
	const n =
		typeof raw === "number" ? raw : typeof raw === "string" ? Number(raw.trim()) : Number.NaN;
	if (Number.isFinite(n) && n > 0) {
		return n;
	}
	return DEFAULT_CI_JOB_TIMEOUT_MINUTES;
}

function parseTriggers(rawOn: unknown): ParsedWorkflowTriggers {
	const out: ParsedWorkflowTriggers = {
		pushBranches: [],
		pushTags: [],
		pullRequest: false,
		pullRequestBranches: [],
		// GitHub defaults. Leaving draft is opt-in even if the head is unchanged.
		pullRequestTypes: ["opened", "synchronize", "reopened"],
		crons: [],
		workflowDispatch: false,
		workflowDispatchInputs: {},
	};
	if (typeof rawOn === "string") {
		if (rawOn === "push") out.pushBranches = ["*"];
		else if (rawOn === "pull_request") out.pullRequest = true;
		else if (rawOn === "workflow_dispatch") out.workflowDispatch = true;
		return out;
	}
	if (Array.isArray(rawOn)) {
		for (const ev of rawOn) {
			const s = scalarString(ev).trim();
			if (s === "push") out.pushBranches = ["*"];
			else if (s === "pull_request") out.pullRequest = true;
			else if (s === "workflow_dispatch") out.workflowDispatch = true;
		}
		return out;
	}
	if (!rawOn || typeof rawOn !== "object") return out;
	const onMap = rawOn as Record<string, unknown>;
	if (Object.prototype.hasOwnProperty.call(onMap, "push")) {
		const pushVal = onMap.push;
		if (pushVal && typeof pushVal === "object" && !Array.isArray(pushVal)) {
			const pm = pushVal as Record<string, unknown>;
			out.pushBranches = toStringList(pm.branches);
			out.pushTags = toStringList(pm.tags);
			if (out.pushBranches.length === 0 && out.pushTags.length === 0) {
				out.pushBranches = ["*"];
			}
		} else {
			out.pushBranches = ["*"];
		}
	}
	if (Object.prototype.hasOwnProperty.call(onMap, "pull_request")) {
		out.pullRequest = true;
		const prVal = onMap.pull_request;
		if (prVal && typeof prVal === "object" && !Array.isArray(prVal)) {
			const pm = prVal as Record<string, unknown>;
			out.pullRequestBranches = toStringList(pm.branches);
			if ("types" in pm) out.pullRequestTypes = toStringList(pm.types);
		}
	}
	if (Object.prototype.hasOwnProperty.call(onMap, "workflow_dispatch")) {
		out.workflowDispatch = true;
		const wdVal = onMap.workflow_dispatch;
		if (wdVal && typeof wdVal === "object" && !Array.isArray(wdVal)) {
			const rawInputs = (wdVal as Record<string, unknown>).inputs;
			if (rawInputs && typeof rawInputs === "object" && !Array.isArray(rawInputs)) {
				for (const [key, rawDef] of Object.entries(rawInputs as Record<string, unknown>)) {
					const defMap =
						rawDef && typeof rawDef === "object" && !Array.isArray(rawDef)
							? (rawDef as Record<string, unknown>)
							: {};
					const rawType = typeof defMap.type === "string" ? defMap.type.trim().toLowerCase() : "";
					const type: WorkflowDispatchInputDef["type"] =
						rawType === "boolean" ||
						rawType === "number" ||
						rawType === "choice" ||
						rawType === "environment"
							? rawType
							: "string";
					const hasDefault =
						Object.prototype.hasOwnProperty.call(defMap, "default") &&
						defMap.default !== undefined &&
						defMap.default !== null;
					out.workflowDispatchInputs[key] = {
						description: typeof defMap.description === "string" ? defMap.description : "",
						type,
						required:
							defMap.required === true ||
							(typeof defMap.required === "string" &&
								defMap.required.trim().toLowerCase() === "true"),
						hasDefault,
						defaultValue: hasDefault ? defMap.default : undefined,
						options: toStringList(defMap.options),
					};
				}
			}
		}
	}
	if (Array.isArray(onMap.schedule)) {
		for (const item of onMap.schedule) {
			if (item && typeof item === "object" && !Array.isArray(item)) {
				const cron = scalarString((item as Record<string, unknown>).cron).trim();
				if (cron) out.crons.push(cron);
			}
		}
	}
	return out;
}

function coerceWorkflowDispatchInput(
	name: string,
	def: WorkflowDispatchInputDef,
	raw: unknown,
	fromCaller: boolean,
): unknown {
	switch (def.type) {
		case "boolean": {
			if (typeof raw === "boolean") return raw;
			const lower = scalarString(raw).trim().toLowerCase();
			if (lower === "true") return true;
			if (lower === "false") return false;
			if (fromCaller) {
				throw new Error(
					`invalid boolean value ${JSON.stringify(scalarString(raw))} for workflow_dispatch input "${name}" (expected "true" or "false")`,
				);
			}
			return false;
		}
		case "number": {
			if (typeof raw === "number" && Number.isFinite(raw)) return raw;
			const trimmed = scalarString(raw).trim();
			if (trimmed !== "") {
				const n = Number(trimmed);
				if (Number.isFinite(n)) return n;
			}
			if (fromCaller) {
				throw new Error(
					`invalid number value ${JSON.stringify(scalarString(raw))} for workflow_dispatch input "${name}"`,
				);
			}
			return scalarString(raw);
		}
		case "choice": {
			const val = scalarString(raw);
			if (fromCaller && def.options.length > 0 && !def.options.includes(val)) {
				throw new Error(
					`invalid choice ${JSON.stringify(val)} for workflow_dispatch input "${name}" (allowed: ${def.options.join(", ")})`,
				);
			}
			return val;
		}
		default:
			return scalarString(raw);
	}
}

/**
 * Returns the typed default `inputs` map declared under `on.workflow_dispatch.inputs`.
 * Matches GitHub Actions: booleans are real booleans (omitted defaults resolve to `false`),
 * numbers are numbers, and string/choice/environment values are strings (omitted -> `""`).
 */
export function defaultWorkflowDispatchInputs(plan: ParsedWorkflow): Record<string, unknown> {
	const out: Record<string, unknown> = {};
	for (const [name, def] of Object.entries(plan.triggers.workflowDispatchInputs)) {
		if (def.hasDefault) {
			out[name] = coerceWorkflowDispatchInput(name, def, def.defaultValue, false);
		} else {
			out[name] = def.type === "boolean" ? false : "";
		}
	}
	return out;
}

/**
 * Validates and resolves caller `--input KEY=VALUE` overrides against the workflow's
 * declared `on.workflow_dispatch.inputs` defaults (board #17510).
 */
export function resolveWorkflowDispatchInputs(
	plan: ParsedWorkflow,
	event: string,
	rawEntries: readonly string[],
): { inputs: Record<string, unknown>; hasCustomInputs: boolean } {
	const parsed: Array<[string, string]> = [];
	for (const entry of rawEntries) {
		const eq = entry.indexOf("=");
		if (eq <= 0) {
			throw new Error(`invalid --input ${JSON.stringify(entry)}: expected KEY=VALUE`);
		}
		const key = entry.slice(0, eq).trim();
		if (!key) {
			throw new Error(`invalid --input ${JSON.stringify(entry)}: key cannot be empty`);
		}
		parsed.push([key, entry.slice(eq + 1)]);
	}
	if (event !== "workflow_dispatch") {
		if (parsed.length > 0) {
			throw new Error(
				`--input is only supported for workflow_dispatch runs (got event ${JSON.stringify(event)})`,
			);
		}
		return { inputs: {}, hasCustomInputs: false };
	}

	const declared = plan.triggers.workflowDispatchInputs;
	const declaredNames = Object.keys(declared);
	const declaredByLower = new Map<string, string>();
	for (const name of declaredNames) {
		declaredByLower.set(name.toLowerCase(), name);
	}

	const provided = new Map<string, string>();
	for (const [key, val] of parsed) {
		const canon = declaredByLower.get(key.toLowerCase());
		if (!canon) {
			const hint =
				declaredNames.length > 0
					? `declared inputs: ${declaredNames.join(", ")}`
					: "workflow declares no on.workflow_dispatch.inputs";
			throw new Error(`unknown workflow_dispatch input "${key}" (${hint})`);
		}
		provided.set(canon, val);
	}

	const inputs: Record<string, unknown> = {};
	for (const [name, def] of Object.entries(declared)) {
		if (provided.has(name)) {
			inputs[name] = coerceWorkflowDispatchInput(name, def, provided.get(name)!, true);
		} else if (def.hasDefault) {
			inputs[name] = coerceWorkflowDispatchInput(name, def, def.defaultValue, false);
		} else if (def.required) {
			throw new Error(
				`missing required workflow_dispatch input "${name}" (pass --input ${name}=VALUE)`,
			);
		} else {
			inputs[name] = def.type === "boolean" ? false : "";
		}
	}
	return { inputs, hasCustomInputs: parsed.length > 0 };
}

/**
 * Formats typed workflow_dispatch inputs as strings for `github.event.inputs`.
 */
export function stringifyWorkflowInputs(inputs: Record<string, unknown>): Record<string, string> {
	const out: Record<string, string> = {};
	for (const [k, v] of Object.entries(inputs)) {
		out[k] = scalarString(v);
	}
	return out;
}

/**
 * Returns every job key reachable downstream from `roots` via `needs:` edges (inclusive).
 */
export function computeDownstreamSet(plan: ParsedWorkflow, roots: string[]): Set<string> {
	const children = new Map<string, string[]>();
	for (const [key, job] of plan.jobs) {
		for (const dep of job.needs) {
			const arr = children.get(dep) ?? [];
			arr.push(key);
			children.set(dep, arr);
		}
	}
	const out = new Set<string>();
	const queue = [...roots];
	while (queue.length > 0) {
		const cur = queue.shift()!;
		if (out.has(cur)) continue;
		out.add(cur);
		for (const ch of children.get(cur) ?? []) {
			if (!out.has(ch)) queue.push(ch);
		}
	}
	return out;
}

/**
 * Returns all upstream dependencies of `target` (inclusive) for single-job `--job` filtering.
 */
export function computeUpstreamSet(plan: ParsedWorkflow, target: string): Set<string> {
	const out = new Set<string>();
	const add = (k: string) => {
		if (out.has(k)) return;
		const j = plan.jobs.get(k);
		if (!j) return;
		out.add(k);
		for (const dep of j.needs) add(dep);
	};
	add(target);
	return out;
}

/**
 * Computes the critical path (longest dependency chain by wall duration) across jobs.
 */
export function computeCriticalPath(
	jobs: Array<{ jobKey: string; needs: string[]; durationMs: number }>,
): { path: string[]; ms: number } {
	const durByKey = new Map<string, number>();
	const needsByKey = new Map<string, string[]>();
	const order: string[] = [];
	for (const j of jobs) {
		if (!durByKey.has(j.jobKey)) {
			order.push(j.jobKey);
			needsByKey.set(j.jobKey, j.needs);
		}
		durByKey.set(j.jobKey, Math.max(durByKey.get(j.jobKey) ?? 0, j.durationMs));
	}
	const memo = new Map<string, { path: string[]; ms: number }>();
	const longest = (k: string, seen = new Set<string>()): { path: string[]; ms: number } => {
		const cached = memo.get(k);
		if (cached) return cached;
		if (seen.has(k)) return { path: [k], ms: durByKey.get(k) ?? 0 };
		seen.add(k);
		let best: { path: string[]; ms: number } = { path: [], ms: 0 };
		for (const dep of needsByKey.get(k) ?? []) {
			const cand = longest(dep, seen);
			if (cand.ms > best.ms) best = cand;
		}
		const res = { path: [...best.path, k], ms: best.ms + (durByKey.get(k) ?? 0) };
		memo.set(k, res);
		return res;
	};
	let best: { path: string[]; ms: number } = { path: [], ms: 0 };
	for (const k of order) {
		const cand = longest(k);
		if (cand.ms > best.ms) best = cand;
	}
	return best;
}

export function formatMatrixLabel(matrix: Record<string, unknown>): string {
	return Object.keys(matrix)
		.sort()
		.map((k) => `${k}=${scalarString(matrix[k])}`)
		.join(", ");
}

function isExprString(v: unknown): v is string {
	return typeof v === "string" && v.includes("${{");
}

function strategyHasDynamicMatrix(strategy?: Record<string, unknown>): boolean {
	if (!strategy || strategy.matrix === undefined) return false;
	if (isExprString(strategy.matrix)) return true;
	if (!strategy.matrix || typeof strategy.matrix !== "object" || Array.isArray(strategy.matrix)) {
		return false;
	}
	const mat = strategy.matrix as Record<string, unknown>;
	for (const v of Object.values(mat)) {
		if (isExprString(v)) return true;
	}
	return false;
}

/**
 * Expands a dynamic `strategy.matrix` using `evalExpr` once upstream `needs:`
 * outputs are available (board #17003). Preserves native JSON types (booleans,
 * numbers, strings, arrays, objects) in each returned combo so downstream
 * `if:` / `env:` expressions see true booleans rather than truthy `"false"`
 * strings. Returns `null` if any expression cannot be evaluated, or `[]` if
 * the evaluated matrix has zero combinations.
 */
export function expandDynamicMatrix(
	strategy: Record<string, unknown>,
	evalExpr: (expr: string) => unknown,
): Array<Record<string, unknown>> | null {
	let rawMatrix: unknown = strategy.matrix;
	if (isExprString(rawMatrix)) {
		rawMatrix = evalExpr(rawMatrix);
		if (rawMatrix === undefined) return null;
	}
	if (!rawMatrix || typeof rawMatrix !== "object" || Array.isArray(rawMatrix)) {
		return null;
	}
	const mat = rawMatrix as Record<string, unknown>;
	const resolveVal = (v: unknown): unknown => (isExprString(v) ? evalExpr(v) : v);

	const keys = Object.keys(mat)
		.filter((k) => k !== "include" && k !== "exclude")
		.sort();

	let combos: Array<Record<string, unknown>> = keys.length > 0 ? [{}] : [];
	for (const k of keys) {
		const resolved = resolveVal(mat[k]);
		if (resolved === undefined) return null;
		const vals = Array.isArray(resolved) ? resolved : [];
		if (vals.length === 0) {
			combos = [];
			break;
		}
		const next: Array<Record<string, unknown>> = [];
		for (const base of combos) {
			for (const v of vals) {
				next.push({ ...base, [k]: v });
			}
		}
		combos = next;
	}

	if (mat.exclude !== undefined) {
		const resolvedExclude = resolveVal(mat.exclude);
		if (resolvedExclude === undefined) return null;
		if (Array.isArray(resolvedExclude)) {
			combos = combos.filter((c) => {
				for (const ex of resolvedExclude) {
					if (!ex || typeof ex !== "object" || Array.isArray(ex)) continue;
					const exMap = ex as Record<string, unknown>;
					const matches = Object.entries(exMap).every(
						([k, v]) => scalarString(c[k]) === scalarString(v),
					);
					if (matches) return false;
				}
				return true;
			});
		}
	}

	if (mat.include !== undefined) {
		const resolvedInclude = resolveVal(mat.include);
		if (resolvedInclude === undefined) return null;
		if (Array.isArray(resolvedInclude)) {
			for (const inc of resolvedInclude) {
				if (!inc || typeof inc !== "object" || Array.isArray(inc)) continue;
				const incMap = inc as Record<string, unknown>;
				let matchedAny = false;
				for (const c of combos) {
					let shared = 0;
					let matches = true;
					for (const k of keys) {
						if (Object.prototype.hasOwnProperty.call(incMap, k)) {
							shared++;
							if (scalarString(c[k]) !== scalarString(incMap[k])) {
								matches = false;
								break;
							}
						}
					}
					if (shared > 0 && matches) {
						matchedAny = true;
						for (const [ik, iv] of Object.entries(incMap)) {
							c[ik] = iv;
						}
					}
				}
				if (!matchedAny) {
					combos.push({ ...incMap });
				}
			}
		}
	}

	return combos;
}

function expandMatrix(strategy?: Record<string, unknown>): Array<Record<string, string>> {
	if (
		!strategy ||
		!strategy.matrix ||
		typeof strategy.matrix !== "object" ||
		Array.isArray(strategy.matrix)
	) {
		return [{}];
	}
	const mat = strategy.matrix as Record<string, unknown>;
	const keys = Object.keys(mat)
		.filter((k) => k !== "include" && k !== "exclude")
		.sort();

	let combos: Array<Record<string, string>> = keys.length > 0 ? [{}] : [];
	for (const k of keys) {
		const vals = Array.isArray(mat[k]) ? mat[k] : [];
		if (vals.length === 0) continue;
		const next: Array<Record<string, string>> = [];
		for (const base of combos) {
			for (const v of vals) {
				next.push({ ...base, [k]: scalarString(v) });
			}
		}
		combos = next;
	}

	if (Array.isArray(mat.exclude)) {
		combos = combos.filter((c) => {
			for (const ex of mat.exclude as unknown[]) {
				if (!ex || typeof ex !== "object" || Array.isArray(ex)) continue;
				const exMap = ex as Record<string, unknown>;
				const matches = Object.entries(exMap).every(([k, v]) => c[k] === scalarString(v));
				if (matches) return false;
			}
			return true;
		});
	}

	if (Array.isArray(mat.include)) {
		for (const inc of mat.include as unknown[]) {
			if (!inc || typeof inc !== "object" || Array.isArray(inc)) continue;
			const incMap = inc as Record<string, unknown>;
			let matchedAny = false;
			for (const c of combos) {
				let shared = 0;
				let matches = true;
				for (const k of keys) {
					if (Object.prototype.hasOwnProperty.call(incMap, k)) {
						shared++;
						if (c[k] !== scalarString(incMap[k])) {
							matches = false;
							break;
						}
					}
				}
				if (shared > 0 && matches) {
					matchedAny = true;
					for (const [ik, iv] of Object.entries(incMap)) {
						c[ik] = scalarString(iv);
					}
				}
			}
			if (!matchedAny) {
				const added: Record<string, string> = {};
				for (const [ik, iv] of Object.entries(incMap)) {
					added[ik] = scalarString(iv);
				}
				combos.push(added);
			}
		}
	}

	return combos.length > 0 ? combos : [{}];
}

function toStringList(v: unknown): string[] {
	if (typeof v === "string" && v.trim()) return [v.trim()];
	if (Array.isArray(v)) {
		return v.map((x) => scalarString(x).trim()).filter(Boolean);
	}
	return [];
}

function scalarString(v: unknown): string {
	if (v === null || v === undefined) return "";
	if (typeof v === "string") return v;
	if (typeof v === "number" || typeof v === "boolean") return String(v);
	return JSON.stringify(v);
}

// ---- Minimal, standards-friendly YAML parser for GitHub workflow files ------

interface YamlLine {
	indent: number;
	text: string;
	raw: string;
	isEmptyOrComment: boolean;
}

export function parseSimpleYaml(src: string): unknown {
	const rawLines = src.replace(/\r\n/g, "\n").split("\n");
	const lines: YamlLine[] = [];
	for (const raw of rawLines) {
		const stripped = stripYamlComment(raw);
		const trimmed = stripped.trim();
		const isEmptyOrComment = trimmed === "" || trimmed === "---";
		const indent = raw.search(/\S/);
		lines.push({
			indent: indent < 0 ? 0 : indent,
			text: trimmed,
			raw,
			isEmptyOrComment,
		});
	}
	let idx = 0;

	const skipIgnored = (): void => {
		while (idx < lines.length && lines[idx].isEmptyOrComment) idx++;
	};

	const parseBlock = (minIndent: number): unknown => {
		skipIgnored();
		if (idx >= lines.length || lines[idx].indent < minIndent) return null;
		if (lines[idx].text.startsWith("- ") || lines[idx].text === "-") {
			return parseSequence(lines[idx].indent);
		}
		return parseMapping(lines[idx].indent);
	};

	const parseSequence = (seqIndent: number): unknown[] => {
		const arr: unknown[] = [];
		while (true) {
			skipIgnored();
			if (idx >= lines.length || lines[idx].indent !== seqIndent) break;
			const line = lines[idx];
			if (!line.text.startsWith("- ") && line.text !== "-") break;
			const rest = line.text === "-" ? "" : line.text.slice(2).trim();
			idx++;
			if (rest === "") {
				arr.push(parseBlock(seqIndent + 1));
				continue;
			}
			// Check for inline mapping item (`- key: val` followed by indented keys).
			const colon = findKeyColon(rest);
			if (colon > 0) {
				const k = unquote(rest.slice(0, colon).trim());
				const vStr = rest.slice(colon + 1).trim();
				const obj: Record<string, unknown> = {};
				if (isBlockScalarIndicator(vStr)) {
					obj[k] = consumeBlockScalar(seqIndent + 1);
				} else if (vStr === "") {
					obj[k] = parseBlock(seqIndent + 2);
				} else {
					obj[k] = parseScalarOrFlow(vStr);
				}
				while (true) {
					skipIgnored();
					if (idx >= lines.length || lines[idx].indent <= seqIndent) break;
					const subIndent = lines[idx].indent;
					const subLine = lines[idx];
					const sc = findKeyColon(subLine.text);
					if (sc <= 0) break;
					const sk = unquote(subLine.text.slice(0, sc).trim());
					const sv = subLine.text.slice(sc + 1).trim();
					idx++;
					if (isBlockScalarIndicator(sv)) {
						obj[sk] = consumeBlockScalar(subIndent + 1);
					} else if (sv === "") {
						obj[sk] = parseBlock(subIndent + 1);
					} else {
						obj[sk] = parseScalarOrFlow(sv);
					}
				}
				arr.push(obj);
			} else {
				arr.push(parseScalarOrFlow(rest));
			}
		}
		return arr;
	};

	const parseMapping = (mapIndent: number): Record<string, unknown> => {
		const obj: Record<string, unknown> = {};
		while (true) {
			skipIgnored();
			if (idx >= lines.length || lines[idx].indent !== mapIndent) break;
			const line = lines[idx];
			if (line.text.startsWith("- ")) break;
			const colon = findKeyColon(line.text);
			if (colon <= 0) {
				idx++;
				continue;
			}
			const key = unquote(line.text.slice(0, colon).trim());
			const valStr = line.text.slice(colon + 1).trim();
			idx++;
			if (isBlockScalarIndicator(valStr)) {
				obj[key] = consumeBlockScalar(mapIndent + 1);
			} else if (valStr === "") {
				skipIgnored();
				if (idx < lines.length && lines[idx].indent > mapIndent) {
					obj[key] = parseBlock(lines[idx].indent);
				} else if (
					idx < lines.length &&
					lines[idx].indent === mapIndent &&
					lines[idx].text.startsWith("- ")
				) {
					// YAML allows sequence items indented at the same level as their mapping key.
					obj[key] = parseSequence(mapIndent);
				} else {
					obj[key] = null;
				}
			} else {
				obj[key] = parseScalarOrFlow(valStr);
			}
		}
		return obj;
	};

	const consumeBlockScalar = (minIndent: number): string => {
		const out: string[] = [];
		let baseIndent = -1;
		while (idx < lines.length) {
			const line = lines[idx];
			if (line.raw.trim() === "") {
				out.push("");
				idx++;
				continue;
			}
			if (line.indent < minIndent) break;
			if (baseIndent < 0) baseIndent = line.indent;
			out.push(line.raw.slice(Math.min(baseIndent, line.raw.length)));
			idx++;
		}
		while (out.length > 0 && out[out.length - 1] === "") out.pop();
		return out.join("\n");
	};

	skipIgnored();
	if (idx >= lines.length) return {};
	return parseBlock(lines[idx].indent);
}

function isBlockScalarIndicator(s: string): boolean {
	return /^[|>][+-]?\d*$/.test(s);
}

function stripYamlComment(line: string): string {
	let inSingle = false;
	let inDouble = false;
	for (let i = 0; i < line.length; i++) {
		const ch = line[i];
		if (ch === "'" && !inDouble) inSingle = !inSingle;
		else if (ch === '"' && !inSingle && line[i - 1] !== "\\") inDouble = !inDouble;
		else if (ch === "#" && !inSingle && !inDouble && (i === 0 || /\s/.test(line[i - 1]))) {
			return line.slice(0, i);
		}
	}
	return line;
}

function findKeyColon(text: string): number {
	let inSingle = false;
	let inDouble = false;
	let depth = 0;
	for (let i = 0; i < text.length; i++) {
		const ch = text[i];
		if (ch === "'" && !inDouble) inSingle = !inSingle;
		else if (ch === '"' && !inSingle && text[i - 1] !== "\\") inDouble = !inDouble;
		else if (!inSingle && !inDouble) {
			if (ch === "[" || ch === "{") depth++;
			else if (ch === "]" || ch === "}") depth = Math.max(0, depth - 1);
			else if (ch === ":" && depth === 0 && (i + 1 === text.length || /\s/.test(text[i + 1]))) {
				return i;
			}
		}
	}
	return -1;
}

function parseScalarOrFlow(s: string): unknown {
	const t = s.trim();
	if (t === "null" || t === "~") return null;
	if (t === "true") return true;
	if (t === "false") return false;
	if (/^-?\d+(\.\d+)?$/.test(t)) return Number(t);
	if (t.startsWith("[") && t.endsWith("]")) {
		const inner = t.slice(1, -1).trim();
		if (!inner) return [];
		return splitFlow(inner).map((item) => parseScalarOrFlow(item));
	}
	if (t.startsWith("{") && t.endsWith("}")) {
		const inner = t.slice(1, -1).trim();
		const obj: Record<string, unknown> = {};
		if (!inner) return obj;
		for (const part of splitFlow(inner)) {
			const c = findKeyColon(part);
			if (c > 0) {
				obj[unquote(part.slice(0, c).trim())] = parseScalarOrFlow(part.slice(c + 1));
			}
		}
		return obj;
	}
	return unquote(t);
}

function splitFlow(s: string): string[] {
	const parts: string[] = [];
	let start = 0;
	let depth = 0;
	let inSingle = false;
	let inDouble = false;
	for (let i = 0; i < s.length; i++) {
		const ch = s[i];
		if (ch === "'" && !inDouble) inSingle = !inSingle;
		else if (ch === '"' && !inSingle && s[i - 1] !== "\\") inDouble = !inDouble;
		else if (!inSingle && !inDouble) {
			if (ch === "[" || ch === "{") depth++;
			else if (ch === "]" || ch === "}") depth--;
			else if (ch === "," && depth === 0) {
				parts.push(s.slice(start, i).trim());
				start = i + 1;
			}
		}
	}
	const tail = s.slice(start).trim();
	if (tail) parts.push(tail);
	return parts;
}

function unquote(s: string): string {
	if (s.length >= 2 && s.startsWith('"') && s.endsWith('"')) {
		return s.slice(1, -1).replace(/\\"/g, '"').replace(/\\n/g, "\n");
	}
	if (s.length >= 2 && s.startsWith("'") && s.endsWith("'")) {
		return s.slice(1, -1).replace(/''/g, "'");
	}
	return s;
}
