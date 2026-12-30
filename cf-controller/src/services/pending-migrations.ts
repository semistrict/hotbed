import type { MetaStore } from "../store/meta.ts";

/**
 * The journal of the moves under way (workspace-move.ts), from before a move's
 * first step until its last, for a controller that restarts to end them.
 */
export const PENDING_MIGRATIONS_META_KEY = "pending_migrations";

export interface PendingMigrationRecord {
	workspaceId: string;
	sourceId: string;
	sourceHost: string;
	/** "" until a target is chosen. */
	targetId: string;
	targetHost: string;
	/**
	 * "moving" as long as the workspace is the source's here, whichever node has
	 * its cells; "finalizing" once it is the target's and only what the source
	 * still has of it is to be removed.
	 */
	phase: "moving" | "finalizing";
	sessionId: string;
	startedAt: number;
	/** Current transfer stage for live diagnostics (e.g. "preparing", "pre-copy pass 1", "freezing", "transferring cells", "finalizing"). */
	stage?: string;
	/** Timestamp (ms) when stage last changed. */
	stageAt?: number;
	/** Total workspace disk size in bytes, when known. */
	diskBytes?: number;
	/** Cumulative bytes transferred across completed pre-copy passes. */
	copiedBytes?: number;
}

export function pendingMigrations(meta: MetaStore): Record<string, PendingMigrationRecord> {
	const raw = meta.get(PENDING_MIGRATIONS_META_KEY);
	return raw ? (JSON.parse(raw) as Record<string, PendingMigrationRecord>) : {};
}

function write(meta: MetaStore, map: Record<string, PendingMigrationRecord>): void {
	if (Object.keys(map).length === 0) {
		meta.delete(PENDING_MIGRATIONS_META_KEY);
	} else {
		meta.set(PENDING_MIGRATIONS_META_KEY, JSON.stringify(map));
	}
}

export function hasPendingMigrations(meta: MetaStore): boolean {
	return meta.get(PENDING_MIGRATIONS_META_KEY) !== null;
}

export function hasPendingMigration(meta: MetaStore, workspaceId: string): boolean {
	return workspaceId in pendingMigrations(meta);
}

export function savePendingMigration(meta: MetaStore, rec: PendingMigrationRecord): void {
	write(meta, { ...pendingMigrations(meta), [rec.workspaceId]: rec });
}

export function clearPendingMigration(meta: MetaStore, workspaceId: string): void {
	const map = pendingMigrations(meta);
	if (!(workspaceId in map)) return;
	delete map[workspaceId];
	write(meta, map);
}
