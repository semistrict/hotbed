import { create } from "@bufbuild/protobuf";
import {
	CIFailureBridgeNoticeSchema,
	type CIFailureBridgeNotice,
} from "../gen/hotbed/v1/hotbed_pb.ts";
import { num, str } from "../sql-values.ts";
import { desc, eq, gte, lt, lte, gt, and, asc, inArray, or, sql } from "drizzle-orm";
import {
	ciAttempts,
	ciBlobs,
	ciGithubWebhooks,
	ciJobSkips,
	ciJobs,
	ciRuns,
	ciStatusReports,
	ciWorkflows,
} from "../db/schema.ts";
import { ErrorCode, hotbedError } from "../errors.ts";
import { KEEP_HISTORY_MS } from "./commands.ts";
import { idChunks, prefixUpperBound, type SqlKernel } from "./kernel.ts";

export type CIRunRow = typeof ciRuns.$inferSelect;
export type CIStatusReport = typeof ciStatusReports.$inferSelect;
export type CIJobRow = typeof ciJobs.$inferSelect;
export type CIBlobRow = typeof ciBlobs.$inferSelect;
export type CIWorkflowRow = typeof ciWorkflows.$inferSelect;
export type CIGithubWebhookRow = typeof ciGithubWebhooks.$inferSelect;
export type CIJobSkipRow = typeof ciJobSkips.$inferSelect;

export interface CIJobOverrides {
	extraEnv?: Record<string, string>;
	stepOverrides?: Record<number, string>;
	vmCpus?: number;
	vmMemoryBytes?: number;
	arch?: string;
}

export class CIStore {
	currentFailure(f: import("./d7-events.ts").FailureRef) {
		const row = this.sql.first(
			`SELECT w.github_host,r.github_repo,r.github_pr_number FROM ci_jobs j
 JOIN ci_runs r ON r.id=j.run_id JOIN ci_github_webhooks w ON w.id=r.webhook_id
 WHERE j.id=? AND j.run_id=? AND j.attempt=? AND j.status='completed' AND j.conclusion='failure'
 AND r.sha=? AND r.conclusion!='cancelled' AND r.github_pr_number>0`,
			f.jobId,
			f.runId,
			f.attempt,
			f.headSha,
		);
		return (
			!!row &&
			f.url ===
				`https://${str(row.github_host) || "github.com"}/${str(row.github_repo)}/pull/${num(row.github_pr_number)}`
		);
	}
	/**
	 * Cached active-work indicators so `ensureAlarm()`, `tickCI()`, and
	 * `resumeStatusReports()` execute zero SQLite reads when idle or between
	 * scheduled due timestamps.
	 */
	private hasRunningRunCache: boolean | null = null;
	private earliestWorkflowNextAtCache: number | null | undefined = undefined;
	private earliestDueReportCache: number | null | undefined = undefined;
	private workflowsCache: CIWorkflowRow[] | null = null;
	private webhooksCache: CIGithubWebhookRow[] | null = null;
	private readonly runDurationsCache = new Map<
		string,
		{ limit: number; rows: Array<{ id: string; conclusion: string; durationMs: number }> }
	>();
	private readonly jobDurationsCache = new Map<
		string,
		{
			runLimit: number;
			runs: Array<{
				runId: string;
				jobs: Array<{ jobKey: string; name: string; conclusion: string; durationMs: number }>;
			}>;
		}
	>();

	/** Told of a run whenever it completes as failed, whichever caller completed it. */
	private onRunFailed?: (run: CIRunRow) => void;

	setOnRunFailed(fn: (run: CIRunRow) => void): void {
		this.onRunFailed = fn;
	}

	constructor(private readonly sql: SqlKernel) {
		this.sql.onRollback(() => {
			this.hasRunningRunCache = null;
			this.earliestWorkflowNextAtCache = undefined;
			this.earliestDueReportCache = undefined;
			this.workflowsCache = null;
			this.webhooksCache = null;
			this.runDurationsCache.clear();
			this.jobDurationsCache.clear();
		});
	}

	private clearDurationCaches(): void {
		this.runDurationsCache.clear();
		this.jobDurationsCache.clear();
	}

	// Live completions, a run just adopted by a PR, or a bounded replay on reconnect.
	// Only T3 knows which of these project threads actually owns the PR.
	failuresForBridge(
		filter: { jobId: string } | { runId: string } | { since: number },
	): CIFailureBridgeNotice[] {
		const replay = "since" in filter;
		const rows = this.sql.rows(
			`SELECT j.id, j.name, j.attempt, r.id AS run_id, r.workflow_name, r.sha,
			        r.github_repo, r.github_pr_number, w.github_host, p.id AS project_id, r.created_at
			   FROM ci_jobs j ${replay ? "INDEXED BY ci_jobs_failed_ended" : ""}
			   JOIN ci_runs r ON r.id = j.run_id
			   JOIN ci_github_webhooks w ON w.id = r.webhook_id
			   JOIN projects p ON p.name = r.project
			  WHERE j.conclusion = 'failure' AND j.status = 'completed'
			    AND r.github_pr_number > 0 AND r.conclusion != 'cancelled'
			    AND ${replay ? "j.ended_at >= ? ORDER BY j.ended_at DESC LIMIT 500" : "jobId" in filter ? "j.id = ?" : "j.run_id = ?"}`,
			replay ? filter.since : "jobId" in filter ? filter.jobId : filter.runId,
		);
		const threads = new Map<string, string[]>();
		const notices: CIFailureBridgeNotice[] = [];
		for (const row of rows) {
			const runId = str(row.run_id);
			let ids = threads.get(runId);
			if (!ids) {
				// The agent may end its Hotbed session just after pushing, before
				// the webhook arrives, or while the jobs are running.
				const pid = num(row.project_id);
				ids = this.sql
					.rows(
						`SELECT t3code_thread_id FROM sessions INDEXED BY sessions_project
					   WHERE project_id = ? AND ended_at IS NULL AND t3code_thread_id != ''
					 UNION SELECT t3code_thread_id FROM sessions INDEXED BY sessions_project
					   WHERE project_id = ? AND ended_at >= ? AND t3code_thread_id != ''`,
						pid,
						pid,
						num(row.created_at) - 5 * 60_000,
					)
					.map((r) => str(r.t3code_thread_id));
				threads.set(runId, ids);
			}
			if (ids.length)
				notices.push(
					create(CIFailureBridgeNoticeSchema, {
						candidateThreadIds: ids,
						githubHost: str(row.github_host),
						githubRepo: str(row.github_repo),
						githubPrNumber: num(row.github_pr_number),
						sha: str(row.sha),
						runId,
						workflowName: str(row.workflow_name),
						jobId: str(row.id),
						jobName: str(row.name),
						attempt: num(row.attempt),
					}),
				);
		}
		return notices;
	}

	// On first use the commit may have runs created before status ownership
	// was persisted. Include completed runs, which can still be rerun in place.
	latestStatusRun(run: CIRunRow, host: string): string | undefined {
		const row = this.sql.first(
			`SELECT r.id FROM ci_runs r INDEXED BY ci_runs_project_sha
			 JOIN ci_github_webhooks w ON w.id = r.webhook_id
			 WHERE r.project = ? AND r.sha != '' AND r.sha = ?
			   AND r.github_repo = ? COLLATE NOCASE AND r.workflow_name = ? COLLATE NOCASE
			   AND w.github_host = ? COLLATE NOCASE AND w.report_mode != 'none'
			 ORDER BY r.created_at DESC, r.id DESC LIMIT 1`,
			run.project,
			run.sha,
			run.githubRepo,
			run.workflowName,
			host,
		);
		return row && str(row.id);
	}

	statusReport(scope: string): CIStatusReport | undefined {
		return this.sql.db.select().from(ciStatusReports).where(eq(ciStatusReports.scope, scope)).get();
	}

	saveStatusReport(report: CIStatusReport): void {
		try {
			this.sql.db
				.insert(ciStatusReports)
				.values(report)
				.onConflictDoUpdate({
					target: ciStatusReports.scope,
					set: report,
				})
				.run();
		} finally {
			this.earliestDueReportCache = undefined;
		}
	}

	private earliestDueStatusReportMs(): number | null {
		if (this.earliestDueReportCache !== undefined) return this.earliestDueReportCache;
		const row = this.sql.first(
			"SELECT due_at FROM ci_status_reports INDEXED BY ci_status_reports_due WHERE due_at > 0 ORDER BY due_at ASC LIMIT 1",
		);
		const dueAt = row !== undefined ? num(row.due_at) : null;
		this.earliestDueReportCache = dueAt;
		return dueAt;
	}

	dueStatusReports(now: number): string[] {
		const earliest = this.earliestDueStatusReportMs();
		if (earliest === null || now < earliest) return [];
		return this.sql
			.rows(
				"SELECT scope FROM ci_status_reports INDEXED BY ci_status_reports_due WHERE due_at > 0 AND due_at <= ? ORDER BY due_at LIMIT 16",
				now,
			)
			.map((row) => str(row.scope));
	}

	insertRun(row: typeof ciRuns.$inferInsert): void {
		try {
			this.sql.db.insert(ciRuns).values(row).run();
		} finally {
			this.hasRunningRunCache = null;
			if (row.status === "completed") this.clearDurationCaches();
		}
	}

	updateRun(id: string, patch: Partial<typeof ciRuns.$inferInsert>): void {
		try {
			this.sql.db.update(ciRuns).set(patch).where(eq(ciRuns.id, id)).run();
		} finally {
			if ("status" in patch) {
				this.hasRunningRunCache = null;
			}
			if (
				patch.status === "completed" ||
				patch.durationMs !== undefined ||
				patch.conclusion !== undefined
			) {
				this.clearDurationCaches();
			}
		}
		if (patch.status === "completed" && patch.conclusion === "failure") {
			this.onRunFailed?.(this.getRun(id));
		}
	}

	getRun(id: string): CIRunRow {
		const row = this.sql.db.select().from(ciRuns).where(eq(ciRuns.id, id)).get();
		if (!row) throw hotbedError(ErrorCode.NotFound, `CI run "${id}" not found`);
		return row;
	}

	tryGetRun(id: string): CIRunRow | undefined {
		return this.sql.db.select().from(ciRuns).where(eq(ciRuns.id, id)).get();
	}

	latestFailedRun(project: string, workflowName: string): CIRunRow | undefined {
		return this.sql.db
			.select()
			.from(ciRuns)
			.where(
				and(
					eq(ciRuns.project, project),
					eq(ciRuns.workflowName, workflowName),
					eq(ciRuns.status, "completed"),
					eq(ciRuns.conclusion, "failure"),
				),
			)
			.orderBy(desc(ciRuns.createdAt))
			.limit(1)
			.get();
	}

	getRunsBatch(ids: string[]): Map<string, CIRunRow> {
		const out = new Map<string, CIRunRow>();
		if (ids.length === 0) return out;
		const unique = [...new Set(ids.filter(Boolean))];
		for (const chunk of idChunks(unique)) {
			for (const row of this.sql.db
				.select()
				.from(ciRuns)
				.where(inArray(ciRuns.id, chunk.ids))
				.all()) {
				out.set(row.id, row);
			}
		}
		return out;
	}

	listRuns(project: string, limit = 50, shaFilter = "", repoFilter = ""): CIRunRow[] {
		const cap = Math.max(1, Math.min(200, limit || 50));
		const conds = [];
		if (project) conds.push(eq(ciRuns.project, project));
		const repo = repoFilter.trim();
		if (repo) conds.push(eq(ciRuns.repo, repo));
		const sha = shaFilter.trim().toLowerCase();
		if (sha) {
			// Include sha != '' so SQLite can use the partial index ci_runs_project_sha,
			// and use BINARY range bounds so SQL LIKE wildcards ('%', '_') are matched literally.
			conds.push(sql`${ciRuns.sha} != ''`);
			if (sha.length === 40) {
				conds.push(eq(ciRuns.sha, sha));
			} else {
				conds.push(gte(ciRuns.sha, sha));
				const upper = prefixUpperBound(sha);
				if (upper !== null) conds.push(lt(ciRuns.sha, upper));
			}
		}
		if (conds.length > 0) {
			return this.sql.db
				.select()
				.from(ciRuns)
				.where(and(...conds))
				.orderBy(desc(ciRuns.createdAt))
				.limit(cap)
				.all();
		}
		return this.sql.db.select().from(ciRuns).orderBy(desc(ciRuns.createdAt)).limit(cap).all();
	}

	private hasRunningRun(): boolean {
		if (this.hasRunningRunCache !== null) return this.hasRunningRunCache;
		const running = this.sql.db
			.select({ id: ciRuns.id })
			.from(ciRuns)
			.where(eq(ciRuns.status, "running"))
			.limit(1)
			.get();
		const hasRunning = running !== undefined;
		this.hasRunningRunCache = hasRunning;
		return hasRunning;
	}

	activeRuns(): CIRunRow[] {
		if (this.hasRunningRunCache === false) return [];
		const rows = this.sql.db.select().from(ciRuns).where(eq(ciRuns.status, "running")).all();
		this.hasRunningRunCache = rows.length > 0;
		return rows;
	}

	upsertJob(row: typeof ciJobs.$inferInsert): void {
		this.sql.db
			.insert(ciJobs)
			.values(row)
			.onConflictDoUpdate({
				target: ciJobs.id,
				set: {
					attempt: row.attempt,
					layer: row.layer,
					status: row.status,
					conclusion: row.conclusion,
					runsOn: row.runsOn,
					needsJson: row.needsJson,
					matrixJson: row.matrixJson,
					workspaceId: row.workspaceId,
					commandId: row.commandId,
					nodeId: row.nodeId,
					outputsJson: row.outputsJson,
					stepsJson: row.stepsJson,
					annotationsJson: row.annotationsJson,
					summary: row.summary,
					logObjectKey: row.logObjectKey,
					logBytesRaw: row.logBytesRaw,
					logExpiresAt: row.logExpiresAt,
					keepWorkspace: row.keepWorkspace,
					overridesJson: row.overridesJson,
					githubCheckRunId: row.githubCheckRunId,
					specHash: row.specHash,
					sha: row.sha,
					reusable: row.reusable,
					mergeGroup: row.mergeGroup,
					reusedFromJobId: row.reusedFromJobId,
					reusedFromRunId: row.reusedFromRunId,
					skipReason: row.skipReason,
					skippedBy: row.skippedBy,
					skipId: row.skipId,
					startedAt: row.startedAt,
					endedAt: row.endedAt,
					durationMs: row.durationMs,
					errorMsg: row.errorMsg,
				},
			})
			.run();
		if (row.status === "completed" || (row.durationMs ?? 0) > 0) {
			this.jobDurationsCache.clear();
		}
	}

	updateJob(id: string, patch: Partial<typeof ciJobs.$inferInsert>): void {
		this.sql.db.update(ciJobs).set(patch).where(eq(ciJobs.id, id)).run();
		if (
			patch.status === "completed" ||
			patch.durationMs !== undefined ||
			patch.conclusion !== undefined
		) {
			this.jobDurationsCache.clear();
		}
		if (patch.status !== "completed") return;
		const job = this.getJob(id);
		if (job.mergeGroup || job.reusedFromJobId || job.conclusion === "skipped") return;
		const run = this.getRun(job.runId);
		this.recordAttempt(run, job, run.source);
	}

	// Record only the command owner's trial. The temporary commit may have
	// failed before checkout, in which case it has no source SHA at all.
	recordMergeAttempt(run: CIRunRow, job: CIJobRow, testedSha: string): void {
		this.recordAttempt(run, { ...job, reusable: 0 }, testedSha);
	}

	private recordAttempt(run: CIRunRow, job: CIJobRow, source: string): void {
		this.sql.db
			.insert(ciAttempts)
			.values({
				project: run.project,
				repo: run.repo,
				source,
				specHash: job.specHash,
				jobId: job.id,
				attempt: job.attempt,
				conclusion: job.conclusion,
				reusable: run.clean && job.reusable ? 1 : 0,
				endedAt: job.endedAt,
				durationMs: job.durationMs,
				commandId: job.commandId,
			})
			.onConflictDoNothing()
			.run();
	}

	deleteJob(id: string): void {
		this.sql.db.delete(ciJobs).where(eq(ciJobs.id, id)).run();
		this.jobDurationsCache.clear();
	}

	getJob(id: string): CIJobRow {
		const row = this.sql.db.select().from(ciJobs).where(eq(ciJobs.id, id)).get();
		if (!row) throw hotbedError(ErrorCode.NotFound, `CI job "${id}" not found`);
		return row;
	}

	listJobs(runId: string): CIJobRow[] {
		return this.sql.db.select().from(ciJobs).where(eq(ciJobs.runId, runId)).all();
	}

	runningJobs(): CIJobRow[] {
		if (this.hasRunningRunCache === false) return [];
		return this.sql.db
			.select({ job: ciJobs })
			.from(ciJobs)
			.innerJoin(ciRuns, eq(ciJobs.runId, ciRuns.id))
			.where(and(eq(ciJobs.status, "running"), eq(ciRuns.status, "running")))
			.all()
			.map((r) => r.job);
	}

	/**
	 * Finalizes any historical `ci_jobs` rows left in `queued`/`running` after
	 * their parent `ci_runs` row already reached `completed` (e.g. from past
	 * cancel/launch races). Prevents stale jobs from permanently occupying
	 * global CI concurrency slots or keeping orphaned job sessions alive in
	 * `reapIdle()`.
	 */
	reconcileOrphanedJobs(nowMs: number): number {
		let updated = 0;
		for (const _ of this.sql.exec(
			`UPDATE ci_jobs
			 SET status = 'completed',
			     conclusion = CASE WHEN conclusion != '' THEN conclusion ELSE 'cancelled' END,
			     ended_at = CASE WHEN ended_at > 0 THEN ended_at ELSE ? END
			 WHERE status IN ('queued', 'running')
			   AND EXISTS (
			     SELECT 1 FROM ci_runs r WHERE r.id = ci_jobs.run_id AND r.status = 'completed'
			   )
			 RETURNING id`,
			nowMs,
		)) {
			updated++;
		}
		if (updated > 0) {
			this.hasRunningRunCache = null;
			this.clearDurationCaches();
		}
		return updated;
	}

	listRunJobCounts(runIds: string[]): Map<
		string,
		{
			total: number;
			completed: number;
			running: number;
			failed: number;
			reused: number;
			skipped: number;
		}
	> {
		const out = new Map<
			string,
			{
				total: number;
				completed: number;
				running: number;
				failed: number;
				reused: number;
				skipped: number;
			}
		>();
		if (runIds.length === 0) return out;
		for (const chunk of idChunks(runIds)) {
			const rows = this.sql.rows(
				`SELECT run_id,
				        COUNT(*) AS total,
				        SUM(CASE WHEN status = 'completed' THEN 1 ELSE 0 END) AS completed,
				        SUM(CASE WHEN status = 'running' THEN 1 ELSE 0 END) AS running,
				        SUM(CASE WHEN conclusion = 'failure' THEN 1 ELSE 0 END) AS failed,
				        SUM(CASE WHEN reused_from_job_id != '' THEN 1 ELSE 0 END) AS reused,
				        SUM(CASE WHEN conclusion = 'skipped' THEN 1 ELSE 0 END) AS skipped
				 FROM ci_jobs
				 WHERE run_id IN (${chunk.ph})
				 GROUP BY run_id`,
				...chunk.ids,
			);
			for (const r of rows) {
				out.set(str(r.run_id), {
					total: num(r.total),
					completed: num(r.completed),
					running: num(r.running),
					failed: num(r.failed),
					reused: num(r.reused),
					skipped: num(r.skipped),
				});
			}
		}
		return out;
	}

	// Read one execution, never a chain of copied results. A newer failure
	// supersedes a pass. An in-place retry may have replaced its outputs.
	findReusablePassingJob(
		project: string,
		repo: string,
		source: string,
		specHash: string,
	): CIJobRow | undefined {
		if (!source || !specHash) return undefined;
		const last = this.sql.db
			.select()
			.from(ciAttempts)
			.where(
				and(
					eq(ciAttempts.project, project),
					eq(ciAttempts.repo, repo),
					eq(ciAttempts.source, source),
					eq(ciAttempts.specHash, specHash),
					eq(ciAttempts.reusable, 1),
				),
			)
			.orderBy(desc(ciAttempts.id))
			.limit(1)
			.get();
		if (last?.conclusion !== "success") return undefined;
		const job = this.sql.db.select().from(ciJobs).where(eq(ciJobs.id, last.jobId)).get();
		if (
			job?.attempt === last.attempt &&
			job.status === "completed" &&
			job.conclusion === "success" &&
			job.reusable &&
			!job.reusedFromJobId
		)
			return job;
		return undefined;
	}

	/**
	 * Finds an active clean run for the same `(project, repo, workflowName, sha)`
	 * so a newly arrived PR/push webhook can adopt an in-flight pre-PR run instead of duplicating it.
	 */
	findActiveCleanRunForSHA(
		project: string,
		repo: string,
		workflowName: string,
		sha: string,
	): CIRunRow | undefined {
		const normSha = sha.trim().toLowerCase();
		if (!project || !normSha) return undefined;
		const rows = this.sql.db
			.select()
			.from(ciRuns)
			.where(
				and(
					eq(ciRuns.project, project),
					sql`${ciRuns.sha} != ''`,
					eq(ciRuns.sha, normSha),
					eq(ciRuns.status, "running"),
					eq(ciRuns.clean, 1),
				),
			)
			.orderBy(desc(ciRuns.createdAt))
			.limit(10)
			.all();
		return rows.find(
			(r) => r.workflowName === workflowName && (!repo || !r.repo || r.repo === repo),
		);
	}

	recentCompletedRunDurations(
		project: string,
		workflowName: string,
		excludeRunId = "",
		limit = 20,
	): Array<{ conclusion: string; durationMs: number }> {
		const key = `${project}\0${workflowName}`;
		const want = Math.max(1, limit);
		let entry = this.runDurationsCache.get(key);
		if (!entry || entry.limit < want) {
			const fetchLimit = Math.max(want, 20) + 1;
			const rows = this.sql.db
				.select({ id: ciRuns.id, conclusion: ciRuns.conclusion, durationMs: ciRuns.durationMs })
				.from(ciRuns)
				.where(
					and(
						eq(ciRuns.project, project),
						eq(ciRuns.workflowName, workflowName),
						eq(ciRuns.status, "completed"),
						gt(ciRuns.durationMs, 0),
					),
				)
				.orderBy(desc(ciRuns.createdAt))
				.limit(fetchLimit)
				.all();
			entry = { limit: Math.max(want, 20), rows };
			this.runDurationsCache.set(key, entry);
		}
		const out: Array<{ conclusion: string; durationMs: number }> = [];
		for (const r of entry.rows) {
			if (excludeRunId && r.id === excludeRunId) continue;
			out.push({ conclusion: r.conclusion, durationMs: r.durationMs });
			if (out.length >= want) break;
		}
		return out;
	}

	recentCompletedJobDurations(
		project: string,
		workflowName: string,
		excludeRunId = "",
		runLimit = 10,
	): Array<{ jobKey: string; name: string; conclusion: string; durationMs: number }> {
		const key = `${project}\0${workflowName}`;
		const wantRuns = Math.max(1, runLimit);
		let entry = this.jobDurationsCache.get(key);
		if (!entry || entry.runLimit < wantRuns) {
			const fetchRuns = Math.max(wantRuns, 10) + 1;
			const recentRuns = this.sql.db
				.select({ id: ciRuns.id })
				.from(ciRuns)
				.where(
					and(
						eq(ciRuns.project, project),
						eq(ciRuns.workflowName, workflowName),
						eq(ciRuns.status, "completed"),
					),
				)
				.orderBy(desc(ciRuns.createdAt))
				.limit(fetchRuns)
				.all();
			const jobsByRun = new Map<
				string,
				Array<{ jobKey: string; name: string; conclusion: string; durationMs: number }>
			>();
			for (const chunk of idChunks(recentRuns.map((r) => r.id))) {
				const rows = this.sql.db
					.select({
						runId: ciJobs.runId,
						jobKey: ciJobs.jobKey,
						name: ciJobs.name,
						conclusion: ciJobs.conclusion,
						durationMs: ciJobs.durationMs,
					})
					.from(ciJobs)
					.where(
						and(
							inArray(ciJobs.runId, chunk.ids),
							eq(ciJobs.status, "completed"),
							gt(ciJobs.durationMs, 0),
						),
					)
					.all();
				for (const r of rows) {
					let arr = jobsByRun.get(r.runId);
					if (!arr) {
						arr = [];
						jobsByRun.set(r.runId, arr);
					}
					arr.push({
						jobKey: r.jobKey,
						name: r.name,
						conclusion: r.conclusion,
						durationMs: r.durationMs,
					});
				}
			}
			entry = {
				runLimit: Math.max(wantRuns, 10),
				runs: recentRuns.map((r) => ({ runId: r.id, jobs: jobsByRun.get(r.id) ?? [] })),
			};
			this.jobDurationsCache.set(key, entry);
		}
		const out: Array<{ jobKey: string; name: string; conclusion: string; durationMs: number }> = [];
		let taken = 0;
		for (const r of entry.runs) {
			if (excludeRunId && r.runId === excludeRunId) continue;
			out.push(...r.jobs);
			taken++;
			if (taken >= wantRuns) break;
		}
		return out;
	}

	recentCompletedJobCommandIds(
		project: string,
		workflowName: string,
		jobKey: string,
		limit = 10,
		jobName?: string,
	): Array<{ name: string; commandId: string; nodeId: string; errorMsg: string }> {
		const nameClause = jobName ? " AND j.name = ?" : "";
		const args: unknown[] = [jobKey, project, workflowName];
		if (jobName) args.push(jobName);
		args.push(limit);
		return this.sql
			.rows(
				`SELECT j.name, j.command_id, j.node_id, j.error_msg
				 FROM ci_jobs j INDEXED BY ci_jobs_key_completed_ended
				 CROSS JOIN ci_runs r ON r.id = j.run_id
				 WHERE j.job_key = ? AND j.status = 'completed' AND j.command_id != ''
				   AND r.project = ? AND r.workflow_name = ?${nameClause}
				 ORDER BY j.ended_at DESC
				 LIMIT ?`,
				...args,
			)
			.map((row) => ({
				name: str(row.name),
				commandId: str(row.command_id),
				nodeId: str(row.node_id),
				errorMsg: str(row.error_msg),
			}));
	}

	upsertBlob(row: typeof ciBlobs.$inferInsert): void {
		this.sql.db
			.insert(ciBlobs)
			.values(row)
			.onConflictDoUpdate({
				target: ciBlobs.objectKey,
				set: {
					bytesRaw: row.bytesRaw,
					bytesStored: row.bytesStored,
					expiresAt: row.expiresAt,
				},
			})
			.run();
	}

	listRunBlobs(runId: string): CIBlobRow[] {
		return this.sql.db.select().from(ciBlobs).where(eq(ciBlobs.runId, runId)).all();
	}

	findBlob(kind: string, runId: string, name: string): CIBlobRow | undefined {
		return this.sql.db
			.select()
			.from(ciBlobs)
			.where(and(eq(ciBlobs.kind, kind), eq(ciBlobs.runId, runId), eq(ciBlobs.name, name)))
			.get();
	}

	getBlobByKey(objectKey: string): CIBlobRow | undefined {
		return this.sql.db.select().from(ciBlobs).where(eq(ciBlobs.objectKey, objectKey)).get();
	}

	pruneExpiredBlobs(nowMs: number): CIBlobRow[] {
		const cond = and(gt(ciBlobs.expiresAt, 0), lte(ciBlobs.expiresAt, nowMs));
		const expired = this.sql.db.select().from(ciBlobs).where(cond).all();
		if (expired.length > 0) {
			this.sql.db.delete(ciBlobs).where(cond).run();
		}
		return expired;
	}

	private ensureWorkflowsCache(): CIWorkflowRow[] {
		if (this.workflowsCache === null) {
			this.workflowsCache = this.sql.db
				.select()
				.from(ciWorkflows)
				.orderBy(asc(ciWorkflows.project), asc(ciWorkflows.name))
				.all();
		}
		return this.workflowsCache;
	}

	private ensureWebhooksCache(): CIGithubWebhookRow[] {
		if (this.webhooksCache === null) {
			this.webhooksCache = this.sql.db
				.select()
				.from(ciGithubWebhooks)
				.orderBy(asc(ciGithubWebhooks.project), desc(ciGithubWebhooks.createdAt))
				.all();
		}
		return this.webhooksCache;
	}

	upsertWorkflow(row: typeof ciWorkflows.$inferInsert): void {
		try {
			this.sql.db
				.insert(ciWorkflows)
				.values(row)
				.onConflictDoUpdate({
					target: ciWorkflows.id,
					set: {
						repo: row.repo,
						workflowName: row.workflowName,
						workflowFile: row.workflowFile,
						workflowYaml: row.workflowYaml,
						defaultRef: row.defaultRef,
						pushBranchesJson: row.pushBranchesJson,
						pushTagsJson: row.pushTagsJson,
						pullRequest: row.pullRequest,
						cronsJson: row.cronsJson,
						workflowDispatch: row.workflowDispatch,
						paused: row.paused,
						keepOnFail: row.keepOnFail,
						jobCount: row.jobCount,
						matrixJobCount: row.matrixJobCount,
						jobKeysJson: row.jobKeysJson,
						excludeJobsJson: row.excludeJobsJson,
						nextAt: row.nextAt,
						updatedAt: row.updatedAt,
					},
				})
				.run();
		} finally {
			this.earliestWorkflowNextAtCache = undefined;
			this.workflowsCache = null;
		}
	}

	getWorkflow(project: string, name: string): CIWorkflowRow {
		const row = this.tryGetWorkflow(project, name);
		if (!row) {
			throw hotbedError(
				ErrorCode.NotFound,
				`registered CI workflow "${project}/${name}" not found`,
			);
		}
		return row;
	}

	tryGetWorkflow(project: string, name: string): CIWorkflowRow | undefined {
		const row = this.ensureWorkflowsCache().find((w) => w.project === project && w.name === name);
		return row ? { ...row } : undefined;
	}

	listWorkflows(project: string): CIWorkflowRow[] {
		const all = this.ensureWorkflowsCache();
		if (project) {
			return all.filter((w) => w.project === project).map((w) => ({ ...w }));
		}
		return all.map((w) => ({ ...w }));
	}

	deleteWorkflow(project: string, name: string): boolean {
		const existing = this.tryGetWorkflow(project, name);
		if (!existing) return false;
		try {
			this.sql.db
				.delete(ciWorkflows)
				.where(and(eq(ciWorkflows.project, project), eq(ciWorkflows.name, name)))
				.run();
		} finally {
			this.earliestWorkflowNextAtCache = undefined;
			this.workflowsCache = null;
		}
		return true;
	}

	private earliestDueWorkflowMs(): number | null {
		if (this.earliestWorkflowNextAtCache !== undefined) return this.earliestWorkflowNextAtCache;
		const row = this.sql.first(
			"SELECT next_at FROM ci_workflows INDEXED BY ci_workflows_next WHERE paused = 0 AND next_at > 0 ORDER BY next_at ASC LIMIT 1",
		);
		const nextAt = row !== undefined ? num(row.next_at) : null;
		this.earliestWorkflowNextAtCache = nextAt;
		return nextAt;
	}

	dueWorkflows(nowMs: number): CIWorkflowRow[] {
		const earliest = this.earliestDueWorkflowMs();
		if (earliest === null || nowMs < earliest) return [];
		return this.sql.db
			.select()
			.from(ciWorkflows)
			.where(
				and(eq(ciWorkflows.paused, 0), gt(ciWorkflows.nextAt, 0), lte(ciWorkflows.nextAt, nowMs)),
			)
			.all();
	}

	updateWorkflow(id: string, patch: Partial<typeof ciWorkflows.$inferInsert>): void {
		try {
			this.sql.db.update(ciWorkflows).set(patch).where(eq(ciWorkflows.id, id)).run();
		} finally {
			if ("paused" in patch || "nextAt" in patch) {
				this.earliestWorkflowNextAtCache = undefined;
			}
			this.workflowsCache = null;
		}
	}

	findRunByDeliveryId(deliveryId: string): CIRunRow | undefined {
		if (!deliveryId) return undefined;
		return this.sql.db
			.select()
			.from(ciRuns)
			.where(and(eq(ciRuns.githubDeliveryId, deliveryId), sql`${ciRuns.githubDeliveryId} != ''`))
			.limit(1)
			.get();
	}

	activeRunsForPR(project: string, workflowName: string, prNumber: number): CIRunRow[] {
		if (prNumber <= 0) return [];
		const conditions = [
			eq(ciRuns.project, project),
			eq(ciRuns.githubPrNumber, prNumber),
			inArray(ciRuns.status, ["queued", "running"]),
		];
		if (workflowName) {
			conditions.push(eq(ciRuns.workflowName, workflowName));
		}
		return this.sql.db
			.select()
			.from(ciRuns)
			.where(and(...conditions))
			.all();
	}

	findJobByCheckRunId(checkRunId: string): CIJobRow | undefined {
		if (!checkRunId) return undefined;
		return this.sql.db
			.select()
			.from(ciJobs)
			.where(and(eq(ciJobs.githubCheckRunId, checkRunId), sql`${ciJobs.githubCheckRunId} != ''`))
			.limit(1)
			.get();
	}

	insertWebhook(row: typeof ciGithubWebhooks.$inferInsert): void {
		try {
			this.sql.db.insert(ciGithubWebhooks).values(row).run();
		} finally {
			this.webhooksCache = null;
		}
	}

	updateWebhook(id: string, patch: Partial<typeof ciGithubWebhooks.$inferInsert>): void {
		try {
			this.sql.db.update(ciGithubWebhooks).set(patch).where(eq(ciGithubWebhooks.id, id)).run();
		} finally {
			this.webhooksCache = null;
		}
	}

	getWebhook(id: string): CIGithubWebhookRow {
		const row = this.tryGetWebhook(id);
		if (!row) {
			throw hotbedError(ErrorCode.NotFound, `CI webhook "${id}" not found`);
		}
		return row;
	}

	tryGetWebhook(id: string): CIGithubWebhookRow | undefined {
		const row = this.ensureWebhooksCache().find((h) => h.id === id);
		return row ? { ...row } : undefined;
	}

	listWebhooks(project: string): CIGithubWebhookRow[] {
		const all = this.ensureWebhooksCache();
		if (project) {
			return all.filter((h) => h.project === project).map((h) => ({ ...h }));
		}
		return all.map((h) => ({ ...h }));
	}

	deleteWebhook(id: string): boolean {
		const existing = this.tryGetWebhook(id);
		if (!existing) return false;
		try {
			this.sql.db.delete(ciGithubWebhooks).where(eq(ciGithubWebhooks.id, id)).run();
		} finally {
			this.webhooksCache = null;
		}
		return true;
	}

	insertSkip(row: typeof ciJobSkips.$inferInsert): void {
		this.sql.db.insert(ciJobSkips).values(row).run();
	}

	tryGetSkip(id: string): CIJobSkipRow | undefined {
		return this.sql.db.select().from(ciJobSkips).where(eq(ciJobSkips.id, id)).get();
	}

	listSkips(project: string, limit = 50, shaFilter = ""): CIJobSkipRow[] {
		const cap = Math.max(1, Math.min(200, limit || 50));
		const conds = [];
		if (project) conds.push(eq(ciJobSkips.project, project));
		const sha = shaFilter.trim().toLowerCase();
		if (sha) {
			let match;
			if (sha.length === 40) {
				match = or(eq(ciJobSkips.sha, sha), eq(ciJobSkips.treeSha, sha));
			} else {
				const upper = prefixUpperBound(sha);
				const shaMatch =
					upper !== null
						? and(gte(ciJobSkips.sha, sha), lt(ciJobSkips.sha, upper))
						: gte(ciJobSkips.sha, sha);
				const treeMatch =
					upper !== null
						? and(gte(ciJobSkips.treeSha, sha), lt(ciJobSkips.treeSha, upper))
						: gte(ciJobSkips.treeSha, sha);
				match = or(shaMatch, treeMatch);
			}
			if (match) conds.push(match);
		}
		if (conds.length > 0) {
			return this.sql.db
				.select()
				.from(ciJobSkips)
				.where(and(...conds))
				.orderBy(desc(ciJobSkips.createdAt))
				.limit(cap)
				.all();
		}
		return this.sql.db
			.select()
			.from(ciJobSkips)
			.orderBy(desc(ciJobSkips.createdAt))
			.limit(cap)
			.all();
	}

	findMatchingSkips(project: string, repo: string, sha: string, treeSha: string): CIJobSkipRow[] {
		if (!project) return [];
		const normSha = sha.trim().toLowerCase();
		const normTree = treeSha.trim().toLowerCase();
		if (!normSha && !normTree) return [];
		const sourceConds = [];
		if (normSha) sourceConds.push(eq(ciJobSkips.sha, normSha));
		if (normTree) sourceConds.push(eq(ciJobSkips.treeSha, normTree));
		const sourceMatch = sourceConds.length === 1 ? sourceConds[0] : or(...sourceConds);
		if (!sourceMatch) return [];
		const rows = this.sql.db
			.select()
			.from(ciJobSkips)
			.where(and(eq(ciJobSkips.project, project), sourceMatch))
			.orderBy(desc(ciJobSkips.createdAt))
			.all();
		return rows.filter((r) => !repo || !r.repo || r.repo === repo);
	}

	deleteSkip(id: string): boolean {
		const existing = this.tryGetSkip(id);
		if (!existing) return false;
		this.sql.db.delete(ciJobSkips).where(eq(ciJobSkips.id, id)).run();
		return true;
	}

	hasActiveWork(): boolean {
		return (
			this.hasRunningRun() ||
			this.earliestDueWorkflowMs() !== null ||
			this.earliestDueStatusReportMs() !== null
		);
	}

	/**
	 * Drops expired CI blob metadata and completed CI runs/jobs/attempts/skips
	 * older than KEEP_HISTORY_MS in bounded, index-backed batches so ControllerDO
	 * SQLite stays bounded without stalling maintenance ticks.
	 */
	prune(nowMs: number): void {
		const cutoff = nowMs - KEEP_HISTORY_MS;

		// 1. Expired R2 blob rows (R2 objects expire on TTL; drop stale DB pointers).
		this.sql.exec(
			`DELETE FROM ci_blobs
			 WHERE object_key IN (
			   SELECT object_key FROM ci_blobs INDEXED BY ci_blobs_expiry
			   WHERE expires_at > 0 AND expires_at <= ?
			   ORDER BY expires_at ASC
			   LIMIT 500
			 )`,
			nowMs,
		);

		// 2. Old completed runs (plus cascading jobs, attempts, blobs, status reports),
		//    preserving any run referenced by a registered workflow's lastRunId.
		const protectedRuns = new Set<string>();
		for (const wf of this.ensureWorkflowsCache()) {
			if (wf.lastRunId) protectedRuns.add(wf.lastRunId);
		}
		const candidateRows = this.sql.rows(
			`SELECT id, status FROM ci_runs INDEXED BY ci_runs_created
			 WHERE created_at < ?
			 ORDER BY created_at ASC
			 LIMIT 200`,
			cutoff,
		);
		const oldRunIds: string[] = [];
		for (const r of candidateRows) {
			const id = str(r.id);
			if (str(r.status) !== "completed") continue;
			if (protectedRuns.has(id)) continue;
			oldRunIds.push(id);
		}
		if (oldRunIds.length > 0) {
			for (const chunk of idChunks(oldRunIds)) {
				this.sql.exec(
					`DELETE FROM ci_attempts
					 WHERE job_id IN (SELECT id FROM ci_jobs WHERE run_id IN (${chunk.ph}))`,
					...chunk.ids,
				);
				this.sql.exec(`DELETE FROM ci_blobs WHERE run_id IN (${chunk.ph})`, ...chunk.ids);
				this.sql.exec(`DELETE FROM ci_status_reports WHERE run_id IN (${chunk.ph})`, ...chunk.ids);
				this.sql.exec(`DELETE FROM ci_jobs WHERE run_id IN (${chunk.ph})`, ...chunk.ids);
				this.sql.exec(`DELETE FROM ci_runs WHERE id IN (${chunk.ph})`, ...chunk.ids);
			}
			this.earliestDueReportCache = undefined;
			this.clearDurationCaches();
		}

		// 3. Old CI job skips (indexed per project by ci_job_skips_project_created).
		const projectRows = this.sql.rows("SELECT name FROM projects");
		for (const pr of projectRows) {
			const project = str(pr.name);
			if (!project) continue;
			this.sql.exec(
				`DELETE FROM ci_job_skips
				 WHERE id IN (
				   SELECT id FROM ci_job_skips INDEXED BY ci_job_skips_project_created
				   WHERE project = ? AND created_at < ?
				   ORDER BY created_at ASC
				   LIMIT 200
				 )`,
				project,
				cutoff,
			);
		}
	}
}
