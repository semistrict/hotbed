import {
	parseGitHubOwnerRepo,
	reportGitHubCommitStatus,
	type GitHubCommitStatusInput,
} from "./ci-github.ts";
import type { ControllerContext } from "./context.ts";
import { fromUnknownError } from "./errors.ts";
import { DaemonLogLevel } from "./gen/hotbed/v1/hotbed_pb.ts";
import type { CIGithubWebhookRow, CIRunRow } from "./store/ci.ts";

const RETRY_DELAYS_MS = [15_000, 60_000, 300_000];

// Match GitHub's case-insensitive key after the transport's length limit.
export function statusKey(context: string): string {
	return context.slice(0, 255).toLowerCase();
}

export type CommitStatus = Pick<GitHubCommitStatusInput, "context" | "state" | "description"> & {
	matrixKey?: string;
};
export type Published = CommitStatus & { runId: string; uncertain?: boolean };

const priority = { success: 0, pending: 1, error: 2, failure: 3 };

// Two matrix cells may have the same display name. A passing cell must never
// turn their shared context green while a sibling is failing or still queued.
export function combineStatuses(statuses: CommitStatus[]): CommitStatus[] {
	const byKey = new Map<string, CommitStatus>();
	for (const status of statuses) {
		const key = statusKey(status.context);
		const old = byKey.get(key);
		if (!old || priority[status.state] > priority[old.state]) byKey.set(key, status);
	}
	return [...byKey.values()];
}

// GitHub keeps the last POST for each context, regardless of the run or attempt
// it came from. Persist ownership before any I/O. A single writer re-reads the
// current DAG after a change, without awaiting another DO request's promise.
export function createStatusReporter(
	ctrl: ControllerContext,
	authFor: (
		webhook: CIGithubWebhookRow,
	) => Promise<{ mode: string; token: string; apiBase: string } | null>,
	statusesFor: (run: CIRunRow, published: ReadonlyMap<string, Published>) => CommitStatus[],
) {
	const store = ctrl.store.ci;
	const writers = new Map<string, { dirty: boolean }>();

	function enqueue(run: CIRunRow, webhook: CIGithubWebhookRow) {
		const parsed = parseGitHubOwnerRepo(run.githubRepo, webhook.githubHost);
		if (!parsed) return;
		const scope = JSON.stringify([
			parsed.host,
			parsed.fullName,
			run.sha,
			run.workflowName,
		]).toLowerCase();
		const prior = store.statusReport(scope);
		if (!prior) {
			const latest = store.latestStatusRun(run, parsed.host);
			if (latest && latest !== run.id) return;
		}
		if (
			prior &&
			(prior.createdAt > run.createdAt ||
				(prior.createdAt === run.createdAt && prior.runId.localeCompare(run.id) > 0))
		)
			return;
		store.saveStatusReport({
			scope,
			runId: run.id,
			createdAt: run.createdAt,
			sent: prior?.sent ?? "[]",
			failures: 0,
			dueAt: ctrl.now(),
		});
		const writer = writers.get(scope);
		if (writer) writer.dirty = true;
		else start(scope);
	}

	function start(scope: string) {
		const writer = { dirty: false };
		writers.set(scope, writer);
		ctrl.waitUntil(drain(scope, writer));
	}

	async function drain(scope: string, writer: { dirty: boolean }) {
		try {
			do {
				writer.dirty = false;
				const row = store.statusReport(scope);
				if (!row) return;
				const run = store.getRun(row.runId);
				const webhook = store.tryGetWebhook(run.webhookId);
				const repo = webhook && parseGitHubOwnerRepo(run.githubRepo, webhook.githubHost);
				const sent = new Map<string, Published>(JSON.parse(row.sent));
				let failed = false;
				const recordError = (err: unknown) => {
					failed = true;
					const msg = fromUnknownError(err).message;
					store.updateWebhook(run.webhookId, { lastError: msg, updatedAt: ctrl.now() });
					ctrl.store.daemonLogs.log(
						DaemonLogLevel.WARN,
						"ci github status report failed",
						{ runId: run.id, err: msg },
						ctrl.now(),
					);
				};
				try {
					const auth = webhook && repo && (await authFor(webhook));
					if (repo && auth?.mode === "status" && !writer.dirty) {
						const origin = (ctrl.store.meta.get("public_origin") ?? "").replace(/\/+$/, "");
						const targetUrl = origin ? origin + "/ci/" + encodeURIComponent(run.id) : undefined;
						const changes = combineStatuses(statusesFor(run, sent)).filter((status) => {
							const old = sent.get(statusKey(status.context));
							return (
								!old ||
								old.uncertain ||
								old.runId !== run.id ||
								old.state !== status.state ||
								old.description !== status.description
							);
						});
						// A restart can happen after GitHub applies a POST but before its
						// acknowledgement. Treat interrupted contexts as known and dirty.
						if (changes.length) {
							for (const status of changes)
								sent.set(statusKey(status.context), { ...status, runId: run.id, uncertain: true });
							store.saveStatusReport({ ...row, sent: JSON.stringify([...sent]) });
						}
						for (const status of changes) {
							if (writer.dirty) break;
							try {
								await reportGitHubCommitStatus({
									...status,
									apiBase: auth.apiBase,
									token: auth.token,
									owner: repo.owner,
									repo: repo.repo,
									sha: run.sha,
									targetUrl,
								});
								sent.set(statusKey(status.context), { ...status, runId: run.id });
							} catch (err) {
								// A timeout may mean GitHub applied the write but lost the reply.
								recordError(err);
							}
						}
					}
				} catch (err) {
					recordError(err);
				}
				// Preserve the new owner if a replacement arrived during a POST.
				const current = writer.dirty ? store.statusReport(scope) : row;
				if (!current) return;
				const retry = failed ? RETRY_DELAYS_MS[row.failures] : undefined;
				store.saveStatusReport({
					...current,
					sent: JSON.stringify([...sent]),
					failures: !writer.dirty && failed ? row.failures + 1 : 0,
					dueAt: writer.dirty ? ctrl.now() : retry ? ctrl.now() + retry : 0,
				});
			} while (writer.dirty);
		} finally {
			writers.delete(scope);
		}
	}

	return {
		enqueue,
		resume() {
			for (const scope of store.dueStatusReports(ctrl.now())) if (!writers.has(scope)) start(scope);
		},
	};
}
