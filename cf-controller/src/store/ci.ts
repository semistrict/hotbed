import { desc, eq, lte, and } from "drizzle-orm";
import { ciBlobs, ciJobs, ciRuns } from "../db/schema.ts";
import { ErrorCode, hotbedError } from "../errors.ts";
import type { SqlKernel } from "./kernel.ts";

export type CIRunRow = typeof ciRuns.$inferSelect;
export type CIJobRow = typeof ciJobs.$inferSelect;
export type CIBlobRow = typeof ciBlobs.$inferSelect;

export interface CIJobOverrides {
	extraEnv?: Record<string, string>;
	stepOverrides?: Record<number, string>;
	vmCpus?: number;
	vmMemoryBytes?: number;
	arch?: string;
}

export class CIStore {
	constructor(private readonly sql: SqlKernel) {}

	insertRun(row: typeof ciRuns.$inferInsert): void {
		this.sql.db.insert(ciRuns).values(row).run();
	}

	updateRun(id: string, patch: Partial<typeof ciRuns.$inferInsert>): void {
		this.sql.db.update(ciRuns).set(patch).where(eq(ciRuns.id, id)).run();
	}

	getRun(id: string): CIRunRow {
		const row = this.sql.db.select().from(ciRuns).where(eq(ciRuns.id, id)).get();
		if (!row) throw hotbedError(ErrorCode.NotFound, `CI run "${id}" not found`);
		return row;
	}

	tryGetRun(id: string): CIRunRow | undefined {
		return this.sql.db.select().from(ciRuns).where(eq(ciRuns.id, id)).get();
	}

	listRuns(project: string, limit = 50): CIRunRow[] {
		const cap = Math.max(1, Math.min(200, limit || 50));
		if (project) {
			return this.sql.db
				.select()
				.from(ciRuns)
				.where(eq(ciRuns.project, project))
				.orderBy(desc(ciRuns.createdAt))
				.limit(cap)
				.all();
		}
		return this.sql.db.select().from(ciRuns).orderBy(desc(ciRuns.createdAt)).limit(cap).all();
	}

	activeRuns(): CIRunRow[] {
		return this.sql.db.select().from(ciRuns).where(eq(ciRuns.status, "running")).all();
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
					startedAt: row.startedAt,
					endedAt: row.endedAt,
					durationMs: row.durationMs,
					errorMsg: row.errorMsg,
				},
			})
			.run();
	}

	updateJob(id: string, patch: Partial<typeof ciJobs.$inferInsert>): void {
		this.sql.db.update(ciJobs).set(patch).where(eq(ciJobs.id, id)).run();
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
		return this.sql.db.select().from(ciJobs).where(eq(ciJobs.status, "running")).all();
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
		const expired = this.sql.db.select().from(ciBlobs).where(lte(ciBlobs.expiresAt, nowMs)).all();
		if (expired.length > 0) {
			this.sql.db.delete(ciBlobs).where(lte(ciBlobs.expiresAt, nowMs)).run();
		}
		return expired;
	}

	hasActiveWork(): boolean {
		const row = this.sql.db
			.select({ id: ciRuns.id })
			.from(ciRuns)
			.where(eq(ciRuns.status, "running"))
			.limit(1)
			.get();
		return row !== undefined;
	}
}
