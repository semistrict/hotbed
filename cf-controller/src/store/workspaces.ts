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

const WORKSPACE_COLUMNS = "id, session_id, node_id, agent, released_at, released_reason, throwaway";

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
	private onNodeStateWorkspaceDeleted?: (id: string) => void;
	private onWorkspaceChanged?: () => void;

	constructor(private readonly sql: SqlKernel) {
		this.sql.onRollback(() => {
			this.forksCache = null;
			this.diskEstimateCache.clear();
		});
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
			this.forksCache = null;
			this.onWorkspaceChanged?.();
		}
		return res.rowsWritten > 0;
	}

	/** Records a workspace a node reports, if it belongs to a session and is not yet known. */
	note(nodeId: string, ws: Workspace): void {
		if (!ws.sessionId) return;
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
		this.sql.exec(
			"UPDATE workspaces SET node_epoch = ?, created_seq = ? WHERE id = ? AND created_seq IS NULL",
			nodeEpoch,
			createdSeq,
			id,
		);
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
			this.forksCache = null;
			this.diskEstimateCache.clear();
			this.onWorkspaceChanged?.();
		}
	}

	get(id: string): WorkspaceRow {
		const r = this.sql.first(`SELECT ${WORKSPACE_COLUMNS} FROM workspaces WHERE id = ?`, id);
		if (!r) throw hotbedError(ErrorCode.NotFound, `no workspace ${id}`);
		return workspaceRow(r);
	}

	/** Current owning node_id of workspace id, or null if absent. */
	ownerOf(id: string): string | null {
		const r = this.sql.first("SELECT node_id FROM workspaces WHERE id = ?", id);
		return r ? str(r.node_id) : null;
	}

	/** Updates workspace id's owning node after live/cold migration. */
	reassignNode(id: string, newNodeId: string): void {
		const res = this.sql.exec("UPDATE workspaces SET node_id = ? WHERE id = ?", newNodeId, id);
		if (res.rowsWritten > 0) {
			this.diskEstimateCache.clear();
			this.onWorkspaceChanged?.();
		}
	}

	/** All unreleased workspaces currently owned by nodeId. */
	liveOnNode(nodeId: string): WorkspaceRow[] {
		return this.sql
			.rows(
				`SELECT ${WORKSPACE_COLUMNS} FROM workspaces WHERE node_id = ? AND released_at IS NULL ORDER BY created_at, id`,
				nodeId,
			)
			.map(workspaceRow);
	}

	/** The session's unreleased workspaces, oldest first. */
	ofSession(sessionId: string): WorkspaceRow[] {
		return this.sql
			.rows(
				`SELECT ${WORKSPACE_COLUMNS} FROM workspaces WHERE session_id = ? AND released_at IS NULL ORDER BY created_at, id`,
				sessionId,
			)
			.map(workspaceRow);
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
		for (const c of idChunks(ids)) {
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
