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

/** Narrow workspace mutation event so SessionStore can patch warm session caches in place. */
export type WorkspaceChangeEvent =
	| {
			kind: "added";
			sessionId: string;
			workspace: { id: string; nodeId: string; createdAt: bigint };
	  }
	| { kind: "released"; sessionId: string | null; id: string; releasedAt: bigint }
	| { kind: "reassigned"; sessionId: string | null; id: string; newNodeId: string }
	| { kind: "dropped"; sessionId: string | null; id: string };

/** How many of a project's newest released workspaces its disk estimate weighs. */
const DISK_ESTIMATE_WORKSPACES = 7;
/** Max released workspace rows cached by id (bounded FIFO). */
const MAX_RELEASED_CACHE = 512;

const WORKSPACE_COLUMNS = "id, session_id, node_id, agent, released_at, released_reason, throwaway";

interface LiveWorkspaceEntry {
	row: WorkspaceRow;
	createdAt: number;
	forkMillis: bigint | null;
	diskPeakBytes: bigint;
	hasCreatedSeq: boolean;
}

interface CachedForkRow extends ForkRow {
	id: string;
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
	private forksCache: { sinceMs: number; items: CachedForkRow[] } | null = null;
	private readonly diskEstimateCache = new Map<string, bigint>();
	/**
	 * Cached live (unreleased) workspaces ordered by (created_at, id).
	 * WorkspaceStore is the sole writer of `workspaces` in ControllerDO; caching
	 * live rows turns hot-path get/ownerOf/ofSession/liveOnNode/released lookups
	 * into 0-SQLite-read hits and skips redundant INSERT/UPDATEs in `note()`.
	 */
	private liveCache: Map<string, LiveWorkspaceEntry> | null = null;
	private liveLastCreatedAt = -Infinity;
	private liveLastId = "";
	private readonly releasedByIdCache = new Map<string, WorkspaceRow>();
	private onNodeStateWorkspaceDeleted?: (id: string) => void;
	private onWorkspaceChanged?: (ev: WorkspaceChangeEvent) => void;

	constructor(private readonly sql: SqlKernel) {
		this.sql.onRollback(() => {
			this.forksCache = null;
			this.diskEstimateCache.clear();
			this.liveCache = null;
			this.liveLastCreatedAt = -Infinity;
			this.liveLastId = "";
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
		let lastCreatedAt = -Infinity;
		let lastId = "";
		for (const r of this.sql.exec(
			`SELECT ${WORKSPACE_COLUMNS}, created_at, fork_millis, COALESCE(disk_peak_bytes, 0) AS disk_peak_bytes,
			        (created_seq IS NOT NULL) AS has_created_seq
			 FROM workspaces
			 WHERE released_at IS NULL
			 ORDER BY created_at, id`,
		)) {
			const row = workspaceRow(r);
			const createdAt = num(r.created_at);
			map.set(row.id, {
				row,
				createdAt,
				forkMillis:
					r.fork_millis === null || r.fork_millis === undefined ? null : big(r.fork_millis),
				diskPeakBytes: big(r.disk_peak_bytes),
				hasCreatedSeq: num(r.has_created_seq) !== 0,
			});
			lastCreatedAt = createdAt;
			lastId = row.id;
		}
		this.liveCache = map;
		this.liveLastCreatedAt = lastCreatedAt;
		this.liveLastId = lastId;
		return map;
	}

	private insertLiveCache(entry: LiveWorkspaceEntry): void {
		if (this.liveCache === null) return;
		if (
			entry.createdAt > this.liveLastCreatedAt ||
			(entry.createdAt === this.liveLastCreatedAt && entry.row.id > this.liveLastId)
		) {
			this.liveCache.set(entry.row.id, entry);
			this.liveLastCreatedAt = entry.createdAt;
			this.liveLastId = entry.row.id;
			return;
		}
		this.liveCache.set(entry.row.id, entry);
		const sorted = [...this.liveCache.values()].sort(
			(a, b) =>
				a.createdAt - b.createdAt || (a.row.id < b.row.id ? -1 : a.row.id > b.row.id ? 1 : 0),
		);
		const next = new Map<string, LiveWorkspaceEntry>();
		for (const item of sorted) {
			next.set(item.row.id, item);
		}
		this.liveCache = next;
		const tail = sorted[sorted.length - 1];
		this.liveLastCreatedAt = tail ? tail.createdAt : -Infinity;
		this.liveLastId = tail ? tail.row.id : "";
	}

	private insertForkCache(id: string, at: number, millis: number): void {
		if (this.forksCache === null || at < this.forksCache.sinceMs) return;
		const items = this.forksCache.items;
		if (items.length === 0 || items[items.length - 1].at <= at) {
			items.push({ id, at, millis });
		} else {
			items.splice(firstForkAtOrAfter(items, at), 0, { id, at, millis });
		}
	}

	private updateForkMillisCache(id: string, millis: number): void {
		if (this.forksCache === null) return;
		const items = this.forksCache.items;
		for (let i = items.length - 1; i >= 0; i--) {
			if (items[i].id === id) {
				items[i].millis = millis;
				break;
			}
		}
	}

	private removeForkCache(id: string): void {
		if (this.forksCache === null) return;
		const items = this.forksCache.items;
		for (let i = items.length - 1; i >= 0; i--) {
			if (items[i].id === id) {
				items.splice(i, 1);
				break;
			}
		}
	}

	/** Registers a callback invoked when reconcileMissing removes a workspace row from node_state. */
	setOnNodeStateWorkspaceDeleted(fn: (id: string) => void): void {
		this.onNodeStateWorkspaceDeleted = fn;
	}

	/** Registers a callback invoked whenever a workspace row affecting session hydration changes. */
	setOnWorkspaceChanged(fn: (ev: WorkspaceChangeEvent) => void): void {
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
			this.releasedByIdCache.delete(id);
			this.insertLiveCache({
				row: {
					id,
					session: sessionId,
					node: nodeId,
					agent,
					released: false,
					releasedReason: "",
					throwaway,
				},
				createdAt: nowMs,
				forkMillis: null,
				diskPeakBytes: 0n,
				hasCreatedSeq: false,
			});
			this.insertForkCache(id, nowMs, -1);
			this.onWorkspaceChanged?.({
				kind: "added",
				sessionId,
				workspace: { id, nodeId, createdAt: BigInt(nowMs) },
			});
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
				if (upd.rowsWritten > 0) this.updateForkMillisCache(ws.id, Number(ws.forkMillis));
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
			const createdAt = Number(ws.createdAt);
			this.releasedByIdCache.delete(ws.id);
			this.insertLiveCache({
				row: {
					id: ws.id,
					session: ws.sessionId,
					node: nodeId,
					agent: ws.agent,
					released: false,
					releasedReason: "",
					throwaway: ws.throwaway,
				},
				createdAt,
				forkMillis: null,
				diskPeakBytes: 0n,
				hasCreatedSeq: false,
			});
			this.insertForkCache(ws.id, createdAt, -1);
			this.onWorkspaceChanged?.({
				kind: "added",
				sessionId: ws.sessionId,
				workspace: { id: ws.id, nodeId, createdAt: BigInt(createdAt) },
			});
		}
		if (ws.forkMillis > 0n) {
			const upd = this.sql.exec(
				"UPDATE workspaces SET fork_millis = ? WHERE id = ? AND fork_millis IS NULL",
				ws.forkMillis,
				ws.id,
			);
			if (upd.rowsWritten > 0) {
				this.updateForkMillisCache(ws.id, Number(ws.forkMillis));
				const liveEntry = this.liveCache?.get(ws.id);
				if (liveEntry) liveEntry.forkMillis = ws.forkMillis;
			}
		}
		if (ws.diskPeakBytes > 0n) {
			const upd = this.sql.exec(
				"UPDATE workspaces SET disk_peak_bytes = ? WHERE id = ? AND COALESCE(disk_peak_bytes, 0) < ?",
				ws.diskPeakBytes,
				ws.id,
				ws.diskPeakBytes,
			);
			if (upd.rowsWritten > 0) {
				this.diskEstimateCache.clear();
				const liveEntry = this.liveCache?.get(ws.id);
				if (liveEntry && ws.diskPeakBytes > liveEntry.diskPeakBytes) {
					liveEntry.diskPeakBytes = ws.diskPeakBytes;
				}
			}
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
		const sessionId =
			this.liveCache?.get(id)?.row.session ?? this.releasedByIdCache.get(id)?.session ?? null;
		const res = this.sql.exec("DELETE FROM workspaces WHERE id = ?", id);
		if (res.rowsWritten > 0) {
			this.liveCache?.delete(id);
			if (this.liveCache?.size === 0) {
				this.liveLastCreatedAt = -Infinity;
				this.liveLastId = "";
			}
			this.releasedByIdCache.delete(id);
			this.removeForkCache(id);
			this.diskEstimateCache.clear();
			this.onWorkspaceChanged?.({ kind: "dropped", sessionId, id });
		}
	}

	/** Reports whether workspace id currently exists and has not been released. */
	isLive(id: string): boolean {
		return this.ensureLiveCache().has(id);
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
			const sessionId = live?.row.session ?? rel?.session ?? null;
			this.diskEstimateCache.clear();
			this.onWorkspaceChanged?.({ kind: "reassigned", sessionId, id, newNodeId });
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
			let sessionId: string | null = null;
			if (live) {
				sessionId = live.row.session;
				this.liveCache!.delete(id);
				if (this.liveCache!.size === 0) {
					this.liveLastCreatedAt = -Infinity;
					this.liveLastId = "";
				}
				this.cacheReleased({ ...live.row, released: true, releasedReason: reason });
			} else {
				this.releasedByIdCache.delete(id);
			}
			this.diskEstimateCache.clear();
			this.onWorkspaceChanged?.({ kind: "released", sessionId, id, releasedAt: BigInt(atMs) });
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
			const out: ForkRow[] = [];
			for (const r of this.sql.exec(
				"SELECT created_at, COALESCE(fork_millis, -1) AS fm FROM workspaces WHERE created_at >= ? ORDER BY created_at",
				sinceMs,
			)) {
				out.push({ at: num(r.created_at), millis: num(r.fm) });
			}
			return out;
		}
		if (this.forksCache !== null && sinceMs >= this.forksCache.sinceMs) {
			const drop = firstForkAtOrAfter(this.forksCache.items, sinceMs);
			if (drop > 0) this.forksCache.items.splice(0, drop);
			this.forksCache.sinceMs = sinceMs;
			return this.forksCache.items.map(({ at, millis }) => ({ at, millis }));
		}
		const items: CachedForkRow[] = [];
		for (const r of this.sql.exec(
			"SELECT id, created_at, COALESCE(fork_millis, -1) AS fm FROM workspaces WHERE created_at >= ? ORDER BY created_at",
			sinceMs,
		)) {
			items.push({ id: str(r.id), at: num(r.created_at), millis: num(r.fm) });
		}
		this.forksCache = { sinceMs, items };
		return items.map(({ at, millis }) => ({ at, millis }));
	}
}
