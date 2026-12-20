import * as dbSchema from "../db/schema.ts";
import { eq } from "drizzle-orm";
import type { SqlKernel } from "./kernel.ts";
import type { MetaStore } from "./meta.ts";

/** What admits callers: worker, join and API tokens (by hash), sign-up codes and the users they approved. */
export class TokenStore {
	/**
	 * Cached active worker tokens (positive hits only so bogus tokens cannot grow
	 * memory). TokenStore is the sole writer of worker_tokens in ControllerDO;
	 * caching avoids a SQLite lookup on every worker heartbeat and event push.
	 */
	private readonly workerTokenCache = new Map<string, { nodeId: string; hostname: string }>();
	/**
	 * Cached active API tokens (positive hits only so bogus tokens cannot grow
	 * memory). TokenStore is the sole writer of api_tokens in ControllerDO;
	 * caching avoids a SQLite lookup on every CLI/MCP/API-token RPC while still
	 * persisting throttled last_used_at updates every 60s.
	 */
	private readonly apiTokenCache = new Map<
		string,
		{
			id: string;
			name: string;
			userId: string;
			login: string;
			orgRole: string;
			expiresAt: number | null;
			lastUsedAt: number | null;
		}
	>();

	constructor(
		private readonly sql: SqlKernel,
		private readonly meta: MetaStore,
	) {
		this.sql.onRollback(() => {
			this.workerTokenCache.clear();
			this.apiTokenCache.clear();
		});
	}

	putWorkerToken(tokenHash: string, nodeId: string, hostname: string, nowMs: number): void {
		try {
			this.sql.db
				.insert(dbSchema.workerTokens)
				.values({ tokenHash, nodeId, hostname, createdAt: nowMs, revokedAt: null })
				.onConflictDoUpdate({
					target: dbSchema.workerTokens.tokenHash,
					set: { nodeId, hostname, revokedAt: null },
				})
				.run();
			this.workerTokenCache.set(tokenHash, { nodeId, hostname });
		} catch (err) {
			this.workerTokenCache.delete(tokenHash);
			throw err;
		}
	}

	findWorkerToken(tokenHash: string): { nodeId: string; hostname: string } | null {
		const cached = this.workerTokenCache.get(tokenHash);
		if (cached) return { ...cached };
		const row = this.sql.db
			.select({
				nodeId: dbSchema.workerTokens.nodeId,
				hostname: dbSchema.workerTokens.hostname,
				revokedAt: dbSchema.workerTokens.revokedAt,
			})
			.from(dbSchema.workerTokens)
			.where(eq(dbSchema.workerTokens.tokenHash, tokenHash))
			.get();
		if (!row || row.revokedAt !== null) return null;
		const hit = { nodeId: row.nodeId, hostname: row.hostname };
		this.workerTokenCache.set(tokenHash, hit);
		return { ...hit };
	}

	revokeWorkerTokensForNode(nodeId: string, nowMs: number): void {
		try {
			this.sql.db
				.update(dbSchema.workerTokens)
				.set({ revokedAt: nowMs })
				.where(eq(dbSchema.workerTokens.nodeId, nodeId))
				.run();
		} finally {
			for (const [hash, entry] of this.workerTokenCache) {
				if (entry.nodeId === nodeId) {
					this.workerTokenCache.delete(hash);
				}
			}
		}
	}

	putJoinToken(row: {
		id: string;
		tokenHash: string;
		label: string;
		createdBy: string;
		createdAt: number;
		expiresAt: number | null;
	}): void {
		this.sql.db
			.insert(dbSchema.joinTokens)
			.values({
				id: row.id,
				tokenHash: row.tokenHash,
				label: row.label,
				createdBy: row.createdBy,
				createdAt: row.createdAt,
				expiresAt: row.expiresAt,
				revokedAt: null,
			})
			.run();
	}

	findJoinToken(tokenHash: string, nowMs: number): { id: string; label: string } | null {
		const row = this.sql.db
			.select({
				id: dbSchema.joinTokens.id,
				label: dbSchema.joinTokens.label,
				expiresAt: dbSchema.joinTokens.expiresAt,
				revokedAt: dbSchema.joinTokens.revokedAt,
			})
			.from(dbSchema.joinTokens)
			.where(eq(dbSchema.joinTokens.tokenHash, tokenHash))
			.get();
		if (!row || row.revokedAt !== null) return null;
		if (row.expiresAt !== null && row.expiresAt <= nowMs) return null;
		return { id: row.id, label: row.label };
	}

	listJoinTokens(): Array<{
		id: string;
		label: string;
		createdBy: string;
		createdAt: number;
		expiresAt: number | null;
		revokedAt: number | null;
	}> {
		return this.sql.db
			.select({
				id: dbSchema.joinTokens.id,
				label: dbSchema.joinTokens.label,
				createdBy: dbSchema.joinTokens.createdBy,
				createdAt: dbSchema.joinTokens.createdAt,
				expiresAt: dbSchema.joinTokens.expiresAt,
				revokedAt: dbSchema.joinTokens.revokedAt,
			})
			.from(dbSchema.joinTokens)
			.all()
			.sort((a, b) => b.createdAt - a.createdAt);
	}

	revokeJoinToken(id: string, nowMs: number): boolean {
		const existing = this.sql.db
			.select({ id: dbSchema.joinTokens.id, revokedAt: dbSchema.joinTokens.revokedAt })
			.from(dbSchema.joinTokens)
			.where(eq(dbSchema.joinTokens.id, id))
			.get();
		if (!existing) return false;
		if (existing.revokedAt === null) {
			this.sql.db
				.update(dbSchema.joinTokens)
				.set({ revokedAt: nowMs })
				.where(eq(dbSchema.joinTokens.id, id))
				.run();
		}
		return true;
	}

	putApiToken(row: {
		id: string;
		tokenHash: string;
		name: string;
		userId: string;
		login: string;
		orgRole: string;
		createdAt: number;
		expiresAt: number | null;
	}): void {
		try {
			this.sql.db
				.insert(dbSchema.apiTokens)
				.values({
					id: row.id,
					tokenHash: row.tokenHash,
					name: row.name,
					userId: row.userId,
					login: row.login,
					orgRole: row.orgRole,
					createdAt: row.createdAt,
					lastUsedAt: null,
					expiresAt: row.expiresAt,
					revokedAt: null,
				})
				.run();
			this.apiTokenCache.set(row.tokenHash, {
				id: row.id,
				name: row.name,
				userId: row.userId,
				login: row.login,
				orgRole: row.orgRole,
				expiresAt: row.expiresAt,
				lastUsedAt: null,
			});
		} catch (err) {
			this.apiTokenCache.delete(row.tokenHash);
			throw err;
		}
	}

	findApiToken(
		tokenHash: string,
		nowMs: number,
	): { id: string; name: string; userId: string; login: string; orgRole: string } | null {
		let entry = this.apiTokenCache.get(tokenHash);
		if (entry) {
			if (entry.expiresAt !== null && entry.expiresAt <= nowMs) {
				this.apiTokenCache.delete(tokenHash);
				return null;
			}
		} else {
			const row = this.sql.db
				.select({
					id: dbSchema.apiTokens.id,
					name: dbSchema.apiTokens.name,
					userId: dbSchema.apiTokens.userId,
					login: dbSchema.apiTokens.login,
					orgRole: dbSchema.apiTokens.orgRole,
					expiresAt: dbSchema.apiTokens.expiresAt,
					revokedAt: dbSchema.apiTokens.revokedAt,
					lastUsedAt: dbSchema.apiTokens.lastUsedAt,
				})
				.from(dbSchema.apiTokens)
				.where(eq(dbSchema.apiTokens.tokenHash, tokenHash))
				.get();
			if (!row || row.revokedAt !== null) return null;
			if (row.expiresAt !== null && row.expiresAt <= nowMs) return null;
			entry = {
				id: row.id,
				name: row.name,
				userId: row.userId,
				login: row.login,
				orgRole: row.orgRole,
				expiresAt: row.expiresAt,
				lastUsedAt: row.lastUsedAt,
			};
			this.apiTokenCache.set(tokenHash, entry);
		}
		// Throttle last_used_at updates to once per minute to avoid write amplification.
		if (entry.lastUsedAt === null || nowMs - entry.lastUsedAt > 60_000) {
			this.sql.db
				.update(dbSchema.apiTokens)
				.set({ lastUsedAt: nowMs })
				.where(eq(dbSchema.apiTokens.id, entry.id))
				.run();
			entry.lastUsedAt = nowMs;
		}
		return {
			id: entry.id,
			name: entry.name,
			userId: entry.userId,
			login: entry.login,
			orgRole: entry.orgRole,
		};
	}

	listApiTokens(filterUserId?: string): Array<{
		id: string;
		name: string;
		userId: string;
		login: string;
		orgRole: string;
		createdAt: number;
		lastUsedAt: number | null;
		expiresAt: number | null;
		revokedAt: number | null;
	}> {
		const q = this.sql.db
			.select({
				id: dbSchema.apiTokens.id,
				name: dbSchema.apiTokens.name,
				userId: dbSchema.apiTokens.userId,
				login: dbSchema.apiTokens.login,
				orgRole: dbSchema.apiTokens.orgRole,
				createdAt: dbSchema.apiTokens.createdAt,
				lastUsedAt: dbSchema.apiTokens.lastUsedAt,
				expiresAt: dbSchema.apiTokens.expiresAt,
				revokedAt: dbSchema.apiTokens.revokedAt,
			})
			.from(dbSchema.apiTokens);
		const rows = filterUserId
			? q.where(eq(dbSchema.apiTokens.userId, filterUserId)).all()
			: q.all();
		return rows.sort((a, b) => b.createdAt - a.createdAt);
	}

	getApiToken(
		id: string,
	): { id: string; userId: string; login: string; revokedAt: number | null } | null {
		const row = this.sql.db
			.select({
				id: dbSchema.apiTokens.id,
				userId: dbSchema.apiTokens.userId,
				login: dbSchema.apiTokens.login,
				revokedAt: dbSchema.apiTokens.revokedAt,
			})
			.from(dbSchema.apiTokens)
			.where(eq(dbSchema.apiTokens.id, id))
			.get();
		return row ?? null;
	}

	revokeApiToken(id: string, nowMs: number): boolean {
		const existing = this.getApiToken(id);
		if (!existing) return false;
		try {
			if (existing.revokedAt === null) {
				this.sql.db
					.update(dbSchema.apiTokens)
					.set({ revokedAt: nowMs })
					.where(eq(dbSchema.apiTokens.id, id))
					.run();
			}
			return true;
		} finally {
			for (const [hash, entry] of this.apiTokenCache) {
				if (entry.id === id) this.apiTokenCache.delete(hash);
			}
		}
	}

	revokeApiTokensForUser(userId: string, nowMs: number): number {
		if (!userId) return 0;
		try {
			const res = this.sql.exec(
				"UPDATE api_tokens SET revoked_at = ? WHERE user_id = ? AND revoked_at IS NULL",
				nowMs,
				userId,
			);
			return res.rowsWritten;
		} finally {
			for (const [hash, entry] of this.apiTokenCache) {
				if (entry.userId === userId) this.apiTokenCache.delete(hash);
			}
		}
	}
}
