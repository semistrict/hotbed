import { create, fromJson, fromJsonString, toJsonString, type JsonValue } from "@bufbuild/protobuf";
import { CIMergeGroupSchema, type CIMergeGroup } from "./gen/hotbed/v1/hotbed_pb.ts";
import {
	usesRunContext,
	yamlText,
	type ParsedWorkflow,
	type ParsedWorkflowJob,
} from "./ci-yaml.ts";
import type { CIJobRow, CIRunRow, CIStore } from "./store/ci.ts";

const WINDOW_MS = 5_000;
const MAX_MEMBERS = 8;
const SHA = /^[0-9a-f]{40}$/;

export function mergeGroup(job: CIJobRow): CIMergeGroup | undefined {
	return job.mergeGroup ? fromJsonString(CIMergeGroupSchema, job.mergeGroup) : undefined;
}

function base(run: CIRunRow): string | undefined {
	if (
		!run.clean ||
		run.fresh ||
		run.keepWorkspace ||
		!SHA.test(run.sha) ||
		run.sha === "0".repeat(40)
	)
		return;
	if (run.event === "pull_request") {
		const env: Record<string, string> = JSON.parse(run.extraEnvJson);
		if (env.GITHUB_PR_IS_FORK === "false" && SHA.test(env.GITHUB_BASE_SHA ?? ""))
			return env.GITHUB_BASE_SHA;
	} else if (
		(run.event === "push" || run.event === "workflow_dispatch") &&
		run.ref.startsWith("refs/heads/") &&
		(!run.inputsJson || run.inputsJson === "{}")
	) {
		return "";
	}
}

// Only checks with self-contained inputs can share a workspace. A downstream
// job must never receive an artifact or output built from someone else's code.
function isCheck(def: ParsedWorkflowJob): boolean {
	const dynamic = def.hasDynamicMatrix;
	const { steps, outputs, environment, concurrency } = def.rawJob;
	if ((!dynamic && (def.needs.length || def.ifExpr)) || outputs || environment || concurrency)
		return false;
	if (!Array.isArray(steps) || !steps.length) return false;
	const checkout = steps[0];
	if (
		!/^actions\/checkout@/i.test(checkout?.uses ?? "") ||
		checkout.if ||
		checkout["continue-on-error"]
	)
		return false;
	if (
		checkout.with &&
		Object.keys(checkout.with).some(
			(key) => key !== "fetch-depth" && !(dynamic && key === "submodules"),
		)
	)
		return false;
	return steps
		.slice(1)
		.every(
			(step) =>
				!step?.uses ||
				(dynamic && typeof step.uses === "string" && step.uses.startsWith("./.github/actions/")) ||
				/^actions\/setup-|^pnpm\/action-setup@/i.test(step.uses),
		);
}

// Legs of different PRs are of different trees, and one that stamps its commit
// has a run-specific spec hash. Compare only their execution inputs. Never
// grant an individual pass, or feed shared outputs to a downstream job.
function mergeableLeg(plan: ParsedWorkflow, def: ParsedWorkflowJob): boolean {
	if ([...plan.jobs.values()].some((j) => j.needs.includes(def.key))) return false;
	const execution = { ...def.rawJob };
	delete execution.strategy;
	delete execution.if;
	delete execution.name;
	const inputs = yamlText([plan.workflowEnv, plan.workflowDefaults, execution]).replace(
		/\$\{\{\s*github\.sha\s*\}\}/gi,
		"",
	);
	return !usesRunContext(inputs) && !/\b(?:needs|strategy)\s*(?:\[|\.|\))/i.test(inputs);
}

function prerequisitesPassed(def: ParsedWorkflowJob, jobs: CIJobRow[]): boolean {
	return def.needs.every((key) => {
		const legs = jobs.filter((j) => j.jobKey === key);
		return (
			legs.length > 0 && legs.every((j) => j.status === "completed" && j.conclusion === "success")
		);
	});
}

function available(job: CIJobRow): boolean {
	return Boolean(
		job.status === "queued" &&
		job.reusable &&
		job.specHash &&
		job.attempt === 1 &&
		!job.keepWorkspace &&
		!job.mergeGroup &&
		job.overridesJson === "{}",
	);
}

// Reserve every member synchronously before the first await in launchJob.
// Only the leader owns a workspace. Followers stay queued across DO restarts.
export function reserveCheck(
	store: CIStore,
	run: CIRunRow,
	job: CIJobRow,
	plan: ParsedWorkflow | null,
	jobs: CIJobRow[],
	now: number,
	busy: (id: string) => boolean,
	candidates?: readonly CIRunRow[],
): boolean {
	const existing = mergeGroup(job);
	if (existing) {
		if (existing.members[0].jobId !== job.id) return false;
		const members = currentMembers(store, job);
		if (members.length === existing.members.length) return true;
		splitChecks(store, members, "merge group changed before launch");
		return false;
	}
	const def = plan?.jobs.get(job.jobKey);
	if (!available(job) || !plan || !def) return true;
	const dynamic = def.hasDynamicMatrix;
	if (!isCheck(def)) return true;
	if (
		dynamic &&
		(!run.webhookId ||
			run.event !== "pull_request" ||
			job.matrixJson === "{}" ||
			!mergeableLeg(plan, def) ||
			!prerequisitesPassed(def, jobs))
	)
		return true;
	let baseSha = base(run);
	if (baseSha === undefined) return true;
	if (now < run.createdAt + WINDOW_MS) return false;
	const members = [{ jobId: job.id, ref: run.ref, sha: run.sha }];
	const active = [...(candidates ?? store.activeRuns())].sort((a, b) => a.createdAt - b.createdAt);
	// For a stack, a parent head already in the checkout also covers the
	// child's pinned base. Grow in either direction, regardless of queue order.
	const checked = new Set<string>();
	while (members.length < MAX_MEMBERS) {
		const before = members.length;
		for (const other of active) {
			if (members.length >= MAX_MEMBERS) break;
			if (checked.has(other.id)) continue;
			if (
				other.project !== run.project ||
				other.repo !== run.repo ||
				other.workflowFile !== run.workflowFile ||
				other.workflowName !== run.workflowName ||
				other.workflowYaml !== run.workflowYaml ||
				other.event !== run.event ||
				other.webhookId !== run.webhookId ||
				other.githubRepo !== run.githubRepo ||
				members.some((m) => m.ref === other.ref)
			)
				continue;
			const pinned = base(other);
			if (pinned === undefined) continue;
			if (
				pinned !== baseSha &&
				!(dynamic && (other.sha === baseSha || members.some((m) => m.sha === pinned)))
			)
				continue;
			checked.add(other.id);
			const peers = store.listJobs(other.id);
			if (dynamic && !prerequisitesPassed(def, peers)) continue;
			const match = peers.find(
				(j) =>
					available(j) &&
					j.jobKey === job.jobKey &&
					!busy(j.id) &&
					(dynamic
						? j.runsOn === job.runsOn && j.matrixJson === job.matrixJson
						: j.specHash === job.specHash),
			);
			if (match) {
				if (other.sha === baseSha) baseSha = pinned;
				members.push({ jobId: match.id, ref: other.ref, sha: other.sha });
			}
		}
		if (members.length === before) break;
	}
	if (members.length === 1) return true;
	const group = toJsonString(CIMergeGroupSchema, create(CIMergeGroupSchema, { members, baseSha }));
	for (const member of members) store.updateJob(member.jobId, { mergeGroup: group, reusable: 0 });
	job.mergeGroup = group;
	return true;
}

export function currentMembers(store: CIStore, job: CIJobRow): CIJobRow[] {
	return mergeGroup(job)!
		.members.map((m) => store.getJob(m.jobId))
		.filter(
			(j) => j.mergeGroup === job.mergeGroup && (j.status === "queued" || j.status === "running"),
		);
}

// Re-form at most once, only for a verified checkout conflict. No
// workflow steps have run. Drop descendants whose pinned base would be
// absent after removing the conflicting head.
export function retryCompatibleChecks(
	store: CIStore,
	group: CIMergeGroup,
	conflict: JsonValue,
): void {
	if (!group.baseSha || group.members.length < 3) return;
	let excluded: CIMergeGroup;
	try {
		excluded = fromJson(CIMergeGroupSchema, conflict);
	} catch {
		return;
	}
	const remaining = group.members.filter(
		(m) => !excluded.members.some((e) => e.jobId === m.jobId && e.sha === m.sha),
	);
	if (
		!excluded.members.length ||
		remaining.length + excluded.members.length !== group.members.length
	)
		return;
	const pinned = remaining.map((m) => base(store.getRun(store.getJob(m.jobId).runId)));
	const covered = new Set([group.baseSha]);
	for (let i = 0; i < remaining.length; i++) {
		const before = covered.size;
		remaining.forEach((m, idx) => {
			if (covered.has(pinned[idx] ?? "")) covered.add(m.sha);
		});
		if (before === covered.size) break;
	}
	const members = remaining.filter((_, idx) => covered.has(pinned[idx] ?? ""));
	if (members.length < 2) return;
	const next = toJsonString(
		CIMergeGroupSchema,
		create(CIMergeGroupSchema, { members, baseSha: group.baseSha }),
	);
	for (const m of members)
		store.updateJob(m.jobId, {
			mergeGroup: next,
			reusable: 0,
			errorMsg: "Retrying without conflicting branch",
		});
}

// A failed trial says nothing about a particular branch. A cancelled or
// replaced member also invalidates its peers' trial. Attempt > 1 prevents
// repeatedly forming the same broken group.
export function splitChecks(store: CIStore, members: CIJobRow[], reason: string): void {
	for (const member of members) {
		store.updateJob(member.id, {
			status: "queued",
			mergeGroup: "",
			reusable: 1,
			attempt: member.attempt + 1,
			commandId: "",
			workspaceId: "",
			nodeId: "",
			startedAt: 0,
			errorMsg: `Testing separately: ${reason}`,
		});
	}
}
