import { ErrorCode, HotbedError, hotbedError } from "../errors.ts";
import { WorkspaceState, type Workspace } from "../gen/hotbed/v1/hotbed_pb.ts";
import { big, num, str } from "../sql-values.ts";
import { idChunks, type Row, type SqlKernel } from "./kernel.ts";

export interface WorkspaceRow {
	id: string;
	session: string;
	node: string;
	agent: string;
	released: boolean;
	/** Who released it and why ("" while it is live, or for a row released before reasons were kept). */
	releasedReason: string;
	// A throwaway workspace (hotbed run --fork): never the session's
	// workspace on its node.
	throwaway: boolean;
}

/** When a workspace was made, and how long its fork took (-1 if unknown). */
export interface ForkRow {
	at: number;
	millis: number;
}

/** How many of a project's newest released workspaces its disk estimate weighs. */
const DISK_ESTIMATE_WORKSPACES = 7;
/** Max released workspace rows cached by id (bounded FIFO). */
const MAX_RELEASED_CACHE = 512;

const WORKSPACE_COLUMNS = "id, session_id, node_id, agent, released_at, released_reason, throwaway";

interface LiveWorkspaceEntry {
	row: WorkspaceRow;
	forkMillis: bigint | null;
	diskPeakBytes: bigint;
	hasCreatedSeq: boolean;
}

function cloneWorkspaceRow(row: WorkspaceRow): WorkspaceRow {
	return { ...row };
}

function workspaceRow(r: Row): WorkspaceRow {
	return {
		id: str(r.id),
		session: str(r.session_id),
		node: str(r.node_id),
		agent: str(r.agent),
		released: r.released_at !== null && r.released_at !== undefined,
		releasedReason:
			r.released_reason === null || r.released_reason === undefined ? "" : str(r.released_reason),
		throwaway: Boolean(r.throwaway),
	};
}

/**
 * A call needed a workspace whose row is released. It names who released
 * it and why, so a caller (a CI job's launch) can tell a workspace taken
 * from under it apart from a failure of its own.
 */
export class WorkspaceReleasedError extends HotbedError {
	constructor(
		readonly workspaceId: string,
		readonly reason: string,
	) {
		super(
			ErrorCode.NotFound,
			`workspace ${workspaceId} was released${reason ? `: ${reason}` : ""}`,
		);
	}
}

/** The error for a call that needs row's workspace, which is released. */
export function workspaceReleasedError(
	row: Pick<WorkspaceRow, "id" | "releasedReason">,
): WorkspaceReleasedError {
	return new WorkspaceReleasedError(row.id, row.releasedReason);
}

function firstForkAtOrAfter(items: ForkRow[], sinceMs: number): number {
	let lo = 0;
	let hi = items.length;
	while (lo < hi) {
		const mid = (lo + hi) >>> 1;
		if (items[mid].at < sinceMs) lo = mid + 1;
		else hi = mid;
	}
	return lo;
}

/** The workspaces rows: which session holds which workspace on which node, and when it was released. */
export class WorkspaceStore {
	private forksCache: { sinceMs: number; items: ForkRow[] } | null = null;
	private readonly diskEstimateCache = new Map<string, bigint>();
	/**
	 * Cached live (unreleased) workspaces ordered by (created_at, id).
	 * WorkspaceStore is the sole writer of `workspaces` in ControllerDO; caching
	 * live rows turns hot-path get/ownerOf/ofSession/liveOnNode/released lookups
	 * into 0-SQLite-read hits and skips redundant INSERT/UPDATEs in `note()`.
	 */
	private liveCache: Map<string, LiveWorkspaceEntry> | null = null;
	private readonly releasedByIdCache = new Map<string, WorkspaceRow>();
	private onNodeStateWorkspaceDeleted?: (id: string) => void;
	private onWorkspaceChanged?: () => void;

	constructor(private readonly sql: SqlKernel) {
		this.sql.onRollback(() => {
			this.forksCache = null;
			this.diskEstimateCache.clear();
			this.liveCache = null;
			this.releasedByIdCache.clear();
		});
	}

	private cacheReleased(row: WorkspaceRow): void {
		if (!this.releasedByIdCache.has(row.id) && this.releasedByIdCache.size >= MAX_RELEASED_CACHE) {
			const oldest = this.releasedByIdCache.keys().next().value;
			if (oldest !== undefined) this.releasedByIdCache.delete(oldest);
		}
		this.releasedByIdCache.set(row.id, cloneWorkspaceRow(row));
	}

	private ensureLiveCache(): Map<string, LiveWorkspaceEntry> {
		if (this.liveCache !== null) return this.liveCache;
		const map = new Map<string, LiveWorkspaceEntry>();
		for (const r of this.sql.rows(
			`SELECT ${WORKSPACE_COLUMNS}, fork_millis, COALESCE(disk_peak_bytes, 0) AS disk_peak_bytes,
			        (created_seq IS NOT NULL) AS has_created_seq
			 FROM workspaces
			 WHERE released_at IS NULL
			 ORDER BY created_at, id`,
		)) {
			const row = workspaceRow(r);
			map.set(row.id, {
				row,
				forkMillis:
					r.fork_millis === null || r.fork_millis === undefined ? null : big(r.fork_millis),
				diskPeakBytes: big(r.disk_peak_bytes),
				hasCreatedSeq: num(r.has_created_seq) !== 0,
			});
		}
		this.liveCache = map;
		return map;
	}

	/** Registers a callback invoked when reconcileMissing removes a workspace row from node_state. */
	setOnNodeStateWorkspaceDeleted(fn: (id: string) => void): void {
		this.onNodeStateWorkspaceDeleted = fn;
	}

	/** Registers a callback invoked whenever a workspace row affecting session hydration changes. */
	setOnWorkspaceChanged(fn: () => void): void {
		this.onWorkspaceChanged = fn;
	}

	/** Adds the workspace if its session is live; false if the session has ended. */
	addLive(
		id: string,
		sessionId: string,
		nodeId: string,
		agent: string,
		nowMs: number,
		throwaway = false,
	): boolean {
		const res = this.sql.exec(
			`INSERT INTO workspaces (id, session_id, node_id, agent, created_at, throwaway)
			 SELECT ?, ?, ?, ?, ?, ?
			 WHERE EXISTS (SELECT 1 FROM sessions WHERE id = ? AND ended_at IS NULL)`,
			id,
			sessionId,
			nodeId,
			agent,
			nowMs,
			throwaway ? 1 : 0,
			sessionId,
		);
		if (res.rowsWritten > 0) {
			this.liveCache = null;
			this.releasedByIdCache.delete(id);
			this.forksCache = null;
			this.onWorkspaceChanged?.();
		}
		return res.rowsWritten > 0;
	}

	/** Records a workspace a node reports, if it belongs to a session and is not yet known. */
	note(nodeId: string, ws: Workspace): void {
		if (!ws.sessionId) return;
		const live = this.ensureLiveCache().get(ws.id);
		if (live) {
			if (ws.forkMillis > 0n && live.forkMillis === null) {
				const upd = this.sql.exec(
					"UPDATE workspaces SET fork_millis = ? WHERE id = ? AND fork_millis IS NULL",
					ws.forkMillis,
					ws.id,
				);
				if (upd.rowsWritten > 0) this.forksCache = null;
				live.forkMillis = ws.forkMillis;
			}
			if (ws.diskPeakBytes > live.diskPeakBytes) {
				const upd = this.sql.exec(
					"UPDATE workspaces SET disk_peak_bytes = ? WHERE id = ? AND COALESCE(disk_peak_bytes, 0) < ?",
					ws.diskPeakBytes,
					ws.id,
					ws.diskPeakBytes,
				);
				if (upd.rowsWritten > 0) this.diskEstimateCache.clear();
				live.diskPeakBytes = ws.diskPeakBytes;
			}
			if (ws.nodeEpoch && ws.createdSeq > 0n && !live.hasCreatedSeq) {
				this.noteCreated(ws.id, ws.nodeEpoch, ws.createdSeq);
			}
			if (ws.state === WorkspaceState.RELEASED) {
				this.release(ws.id, Number(ws.lastActiveAt), "its node reported it released");
			}
			return;
		}
		const ins = this.sql.exec(
			"INSERT OR IGNORE INTO workspaces (id, session_id, node_id, agent, created_at, throwaway) VALUES (?, ?, ?, ?, ?, ?)",
			ws.id,
			ws.sessionId,
			nodeId,
			ws.agent,
			ws.createdAt,
			ws.throwaway ? 1 : 0,
		);
		if (ins.rowsWritten > 0) {
			this.liveCache = null;
			this.releasedByIdCache.delete(ws.id);
			this.forksCache = null;
			this.onWorkspaceChanged?.();
		}
		if (ws.forkMillis > 0n) {
			const upd = this.sql.exec(
				"UPDATE workspaces SET fork_millis = ? WHERE id = ? AND fork_millis IS NULL",
				ws.forkMillis,
				ws.id,
			);
			if (upd.rowsWritten > 0) this.forksCache = null;
		}
		if (ws.diskPeakBytes > 0n) {
			const upd = this.sql.exec(
				"UPDATE workspaces SET disk_peak_bytes = ? WHERE id = ? AND COALESCE(disk_peak_bytes, 0) < ?",
				ws.diskPeakBytes,
				ws.id,
				ws.diskPeakBytes,
			);
			if (upd.rowsWritten > 0) this.diskEstimateCache.clear();
		}
		if (ws.nodeEpoch && ws.createdSeq > 0n) {
			this.noteCreated(ws.id, ws.nodeEpoch, ws.createdSeq);
		}
		if (ws.state === WorkspaceState.RELEASED) {
			this.release(ws.id, Number(ws.lastActiveAt), "its node reported it released");
		}
	}

	/**
	 * Records the worker event-stream (epoch, seq) that created this workspace
	 * so a stale checkpoint from before that seq in the same epoch will not
	 * treat it as missing and release/drop it (board #17430).
	 */
	noteCreated(id: string, nodeEpoch: string, createdSeq: bigint): void {
		if (!nodeEpoch || createdSeq <= 0n) return;
		const live = this.liveCache?.get(id);
		if (live?.hasCreatedSeq) return;
		this.sql.exec(
			"UPDATE workspaces SET node_epoch = ?, created_seq = ? WHERE id = ? AND created_seq IS NULL",
			nodeEpoch,
			createdSeq,
			id,
		);
		if (live) live.hasCreatedSeq = true;
	}

	/**
	 * The disk a new workspace of the project is expected to need: the
	 * second-highest peak among its newest released workspaces (or the max
	 * when fewer than 3 samples exist), 0 while none said. Taking the
	 * second-highest instead of raw MAX keeps a single outlier workspace
	 * (e.g. a storage stress test or transient governor charge spike) from
	 * locking out healthy nodes, while still tracking real build footprints
	 * even when most recent workspaces were small quick checks.
	 */
	diskEstimate(project: string): bigint {
		const cached = this.diskEstimateCache.get(project);
		if (cached !== undefined) return cached;
		const rows = this.sql.rows(
			`SELECT w.disk_peak_bytes AS peak
			FROM workspaces w INDEXED BY workspaces_released_disk
			CROSS JOIN sessions s ON s.id = w.session_id
			CROSS JOIN projects p ON p.id = s.project_id
			WHERE p.name = ? AND w.released_at IS NOT NULL AND w.disk_peak_bytes > 0
			ORDER BY w.released_at DESC LIMIT ?`,
			project,
			DISK_ESTIMATE_WORKSPACES,
		);
		let est = 0n;
		if (rows.length > 0) {
			const peaks = rows.map((r) => big(r.peak)).sort((a, b) => (a < b ? -1 : a > b ? 1 : 0));
			est = peaks.length >= 3 ? peaks[peaks.length - 2] : peaks[peaks.length - 1];
		}
		this.diskEstimateCache.set(project, est);
		return est;
	}

	drop(id: string): void {
		const res = this.sql.exec("DELETE FROM workspaces WHERE id = ?", id);
		if (res.rowsWritten > 0) {
			this.liveCache?.delete(id);
			this.releasedByIdCache.delete(id);
			this.forksCache = null;
			this.diskEstimateCache.clear();
			this.onWorkspaceChanged?.();
		}
	}

	get(id: string): WorkspaceRow {
		const live = this.ensureLiveCache().get(id);
		if (live) return cloneWorkspaceRow(live.row);
		const rel = this.releasedByIdCache.get(id);
		if (rel) return cloneWorkspaceRow(rel);
		const r = this.sql.first(`SELECT ${WORKSPACE_COLUMNS} FROM workspaces WHERE id = ?`, id);
		if (!r) throw hotbedError(ErrorCode.NotFound, `no workspace ${id}`);
		const row = workspaceRow(r);
		if (row.released) this.cacheReleased(row);
		return cloneWorkspaceRow(row);
	}

	/** Current owning node_id of workspace id, or null if absent. */
	ownerOf(id: string): string | null {
		const live = this.ensureLiveCache().get(id);
		if (live) return live.row.node;
		const rel = this.releasedByIdCache.get(id);
		if (rel) return rel.node;
		const r = this.sql.first(`SELECT ${WORKSPACE_COLUMNS} FROM workspaces WHERE id = ?`, id);
		if (!r) return null;
		const row = workspaceRow(r);
		if (row.released) this.cacheReleased(row);
		return row.node;
	}

	/** Updates workspace id's owning node after live/cold migration. */
	reassignNode(id: string, newNodeId: string): void {
		const res = this.sql.exec("UPDATE workspaces SET node_id = ? WHERE id = ?", newNodeId, id);
		if (res.rowsWritten > 0) {
			const live = this.liveCache?.get(id);
			if (live) live.row.node = newNodeId;
			const rel = this.releasedByIdCache.get(id);
			if (rel) rel.node = newNodeId;
			this.diskEstimateCache.clear();
			this.onWorkspaceChanged?.();
		}
	}

	/** All unreleased workspaces currently owned by nodeId. */
	liveOnNode(nodeId: string): WorkspaceRow[] {
		const out: WorkspaceRow[] = [];
		for (const entry of this.ensureLiveCache().values()) {
			if (entry.row.node === nodeId) {
				out.push(cloneWorkspaceRow(entry.row));
			}
		}
		return out;
	}

	/** The session's unreleased workspaces, oldest first. */
	ofSession(sessionId: string): WorkspaceRow[] {
		const out: WorkspaceRow[] = [];
		for (const entry of this.ensureLiveCache().values()) {
			if (entry.row.session === sessionId) {
				out.push(cloneWorkspaceRow(entry.row));
			}
		}
		return out;
	}

	/**
	 * Releases the workspace's row, recording who released it and why
	 * (reason): what a later call that needed it reports. The first release
	 * wins; a row already released keeps its reason.
	 */
	release(id: string, atMs: number, reason: string): void {
		const res = this.sql.exec(
			"UPDATE workspaces SET released_at = ?, released_reason = ? WHERE id = ? AND released_at IS NULL",
			atMs,
			reason,
			id,
		);
		if (res.rowsWritten > 0) {
			const live = this.liveCache?.get(id);
			if (live) {
				this.liveCache!.delete(id);
				this.cacheReleased({ ...live.row, released: true, releasedReason: reason });
			} else {
				this.releasedByIdCache.delete(id);
			}
			this.diskEstimateCache.clear();
			this.onWorkspaceChanged?.();
		}
	}

	/** Forgets a workspace its node no longer has, releasing its row (reason: what found it missing). */
	reconcileMissing(id: string, atMs: number, reason: string): void {
		this.sql.tx(() => {
			this.sql.exec("DELETE FROM node_state WHERE kind = 'workspace' AND id = ?", id);
			this.onNodeStateWorkspaceDeleted?.(id);
			this.release(id, atMs, reason);
		});
	}

	/** Which of ids are released. */
	released(ids: string[]): Set<string> {
		const out = new Set<string>();
		if (ids.length === 0) return out;
		const live = this.ensureLiveCache();
		const unknown: string[] = [];
		for (const id of ids) {
			if (live.has(id)) continue;
			if (this.releasedByIdCache.has(id)) {
				out.add(id);
				continue;
			}
			unknown.push(id);
		}
		for (const c of idChunks(unknown)) {
			for (const r of this.sql.rows(
				`SELECT id FROM workspaces WHERE id IN (${c.ph}) AND released_at IS NOT NULL`,
				...c.ids,
			)) {
				out.add(str(r.id));
			}
		}
		return out;
	}

	forksSince(sinceMs: number): ForkRow[] {
		if (sinceMs <= 0) {
			return this.sql
				.rows(
					"SELECT created_at, COALESCE(fork_millis, -1) AS fm FROM workspaces WHERE created_at >= ? ORDER BY created_at",
					sinceMs,
				)
				.map((r) => ({ at: num(r.created_at), millis: num(r.fm) }));
		}
		if (this.forksCache !== null && sinceMs >= this.forksCache.sinceMs) {
			const drop = firstForkAtOrAfter(this.forksCache.items, sinceMs);
			if (drop > 0) this.forksCache.items.splice(0, drop);
			this.forksCache.sinceMs = sinceMs;
			return this.forksCache.items.slice();
		}
		const items = this.sql
			.rows(
				"SELECT created_at, COALESCE(fork_millis, -1) AS fm FROM workspaces WHERE created_at >= ? ORDER BY created_at",
				sinceMs,
			)
			.map((r) => ({ at: num(r.created_at), millis: num(r.fm) }));
		this.forksCache = { sinceMs, items };
		return items.slice();
	}
}
