import { create, fromJsonString, toJsonString } from "@bufbuild/protobuf";
import { CIMergeGroupSchema, type CIMergeGroup } from "./gen/hotbed/v1/hotbed_pb.ts";
import type { ParsedWorkflowJob } from "./ci-yaml.ts";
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
		run.ref.startsWith("refs/heads/")
	) {
		return "";
	}
}

// Only checks with self-contained inputs can share a workspace. A downstream
// job must never receive an artifact or output built from someone else's code.
function isCheck(def: ParsedWorkflowJob): boolean {
	const { steps, outputs, environment, concurrency } = def.rawJob;
	if (
		def.needs.length ||
		def.hasDynamicMatrix ||
		def.ifExpr ||
		outputs ||
		environment ||
		concurrency
	)
		return false;
	if (!Array.isArray(steps) || !steps.length) return false;
	const checkout = steps[0];
	if (
		!/^actions\/checkout@/i.test(checkout?.uses ?? "") ||
		checkout.if ||
		checkout["continue-on-error"]
	)
		return false;
	if (checkout.with && Object.keys(checkout.with).some((key) => key !== "fetch-depth"))
		return false;
	return steps
		.slice(1)
		.every((step) => !step?.uses || /^actions\/setup-|^pnpm\/action-setup@/i.test(step.uses));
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
	def: ParsedWorkflowJob | undefined,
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
	if (!available(job) || !def || !isCheck(def)) return true;
	const baseSha = base(run);
	if (baseSha === undefined) return true;
	if (now < run.createdAt + WINDOW_MS) return false;
	const members = [{ jobId: job.id, ref: run.ref, sha: run.sha }];
	const active = [...(candidates ?? store.activeRuns())].sort((a, b) => a.createdAt - b.createdAt);
	for (const other of active) {
		if (members.length >= MAX_MEMBERS) break;
		if (
			other.project !== run.project ||
			other.repo !== run.repo ||
			other.workflowFile !== run.workflowFile ||
			other.workflowName !== run.workflowName ||
			other.workflowYaml !== run.workflowYaml ||
			other.event !== run.event ||
			other.webhookId !== run.webhookId ||
			base(other) !== baseSha ||
			members.some((m) => m.ref === other.ref)
		)
			continue;
		const match = store
			.listJobs(other.id)
			.find(
				(j) =>
					available(j) && j.jobKey === job.jobKey && j.specHash === job.specHash && !busy(j.id),
			);
		if (match) members.push({ jobId: match.id, ref: other.ref, sha: other.sha });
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
