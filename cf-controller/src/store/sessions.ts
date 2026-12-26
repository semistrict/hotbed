import {
	SessionEventSchema,
	SessionSchema,
	SessionWorkspaceSchema,
	type Session,
	type SessionEvent,
} from "../gen/hotbed/v1/hotbed_pb.ts";
import { big, num, str } from "../sql-values.ts";
import { ErrorCode, hotbedError } from "../errors.ts";
import { clone, create } from "@bufbuild/protobuf";
import { idChunks, marshal, unmarshal, optBig, type Row, type SqlKernel } from "./kernel.ts";
import { KEEP_HISTORY_MS } from "./commands.ts";
import type { MetaStore } from "./meta.ts";
import type { ProjectStore } from "./projects.ts";
import type { WorkspaceChangeEvent, WorkspaceRow, WorkspaceStore } from "./workspaces.ts";

/** The T3 Code thread a session works in: its id, and the link T3 Code gives it ("" when not known). */
export interface T3CodeThread {
	id: string;
	url: string;
}

const SESSION_SELECT = `SELECT s.id, s.agent, p.name AS project, s.t3code_thread_id, s.t3code_thread_url, s.model, s.started_at, s.last_active_at, s.ended_at, s.end_reason, s.priority, s.priority_approval
	FROM sessions s JOIN projects p ON p.id = s.project_id`;
/** Throttle `sessions.last_active_at` SQLite updates (idle reaping is 1h). */
const SESSION_TOUCH_THROTTLE_MS = 60_000;
/** Max hydrated sessions cached by id (positive hits only, bounded FIFO). */
const MAX_SESSION_BY_ID_CACHE = 256;
/** Max immutable session_id -> project_name mappings cached in memory (bounded FIFO). */
const MAX_SESSION_PROJECT_CACHE = 2048;
/** Retention window before reaping empty "CI job waiting for capacity" sessions. */
const CAPACITY_WAIT_SESSION_PRUNE_AFTER_MS = 3600_000;
/** Max empty CI capacity-wait sessions deleted per prune pass. */
const CAPACITY_WAIT_SESSION_PRUNE_BATCH = 5000;
/** kv_meta high-water mark for already-swept session_events cutoff timestamps. */
const SESSION_EVENTS_PRUNED_BEFORE_KEY = "session_events_pruned_before";
/** Safety overlap when seeking newly expired sessions in session_events prune. */
const SESSION_EVENTS_PRUNE_OVERLAP_MS = 3600_000;

/** Max rows returned by a single `searchByT3CodeThread` call even when `limit === 0`. */
export const MAX_SESSION_SEARCH_ROWS = 500;
/** Max session events returned per page by `eventsPageAfter` (Poll / WatchSession). */
export const MAX_SESSION_EVENTS_PAGE = 500;
/** Max raw `session_events.doc` JSON bytes streamed per page (always allows >=1 event). */
export const MAX_SESSION_EVENTS_BYTES = 2 * 1024 * 1024;

/** Agent sessions and the events each is told about. */
export class SessionStore {
	private readonly lastTouchedAt = new Map<string, number>();
	private liveByProjectCache: Map<string, number> | null = null;
	private hasLiveCache: boolean | null = null;
	private recentCache: {
		sinceMs: number;
		truncated: boolean;
		items: Session[];
		byId: Map<string, Session>;
	} | null = null;
	private readonly byIdCache = new Map<string, Session>();
	/** Immutable session_id -> project_name cache; eliminates repeated JOIN reads in snapshot/list hydration. */
	private readonly projectByIdCache = new Map<string, string>();
	private liveT3Cache: Array<{
		id: string;
		project: string;
		t3codeThreadId: string;
		startedAt: bigint;
		lastActiveAt: bigint;
	}> | null = null;
	/**
	 * Valid lower bound on `MIN(last_active_at)` among live sessions not currently
	 * executing a scheduled run (`null` = none, `undefined` = uncached). `touch()`
	 * only advances `last_active_at` via `MAX(last_active_at, ?)`, so this bound
	 * stays valid across heartbeats/touches until `cutoffMs >= bound` or session
	 * lifecycle / schedule-run state changes.
	 */
	private earliestLiveActiveAtCache: number | null | undefined = undefined;
	/** The live sessions whose priority is not 0: every heartbeat's reply names them. */
	private prioritiesCache: ReadonlyMap<string, number> | null = null;
	private onSessionLifecycleChanged?: () => void;

	constructor(
		private readonly sql: SqlKernel,
		private readonly projects: ProjectStore,
		private readonly workspaces: WorkspaceStore,
		private readonly meta?: Pick<MetaStore, "get" | "set">,
	) {
		this.sql.onRollback(() => {
			this.lastTouchedAt.clear();
			this.projectByIdCache.clear();
			this.invalidateLiveCache();
		});
	}

	private cacheProject(id: string, project: string): void {
		if (!id || !project) return;
		if (!this.projectByIdCache.has(id) && this.projectByIdCache.size >= MAX_SESSION_PROJECT_CACHE) {
			const oldest = this.projectByIdCache.keys().next().value;
			if (oldest !== undefined) this.projectByIdCache.delete(oldest);
		}
		this.projectByIdCache.set(id, project);
	}

	setOnSessionLifecycleChanged(fn: () => void): void {
		this.onSessionLifecycleChanged = fn;
	}

	private cacheById(s: Session): void {
		if (!this.byIdCache.has(s.id) && this.byIdCache.size >= MAX_SESSION_BY_ID_CACHE) {
			const oldest = this.byIdCache.keys().next().value;
			if (oldest !== undefined) this.byIdCache.delete(oldest);
		}
		this.byIdCache.set(s.id, clone(SessionSchema, s));
	}

	private cachedSession(id: string): Session | undefined {
		return this.byIdCache.get(id) ?? this.recentCache?.byId.get(id);
	}

	private patchCachedSession(id: string, fn: (s: Session) => void): void {
		const byId = this.byIdCache.get(id);
		const recent = this.recentCache?.byId.get(id);
		if (byId) fn(byId);
		if (recent && recent !== byId) fn(recent);
	}

	/** Patches warm session caches in place for a workspace mutation; falls back to invalidation if sessionId is unknown. */
	applyWorkspaceChange(ev: WorkspaceChangeEvent): void {
		if (ev.sessionId === null) {
			this.recentCache = null;
			this.byIdCache.clear();
			return;
		}
		this.patchCachedSession(ev.sessionId, (s) => {
			switch (ev.kind) {
				case "added": {
					if (s.workspaces.some((w) => w.id === ev.workspace.id)) return;
					const sw = create(SessionWorkspaceSchema, {
						id: ev.workspace.id,
						nodeId: ev.workspace.nodeId,
						createdAt: ev.workspace.createdAt,
					});
					const list = s.workspaces;
					let pos = list.length;
					while (
						pos > 0 &&
						(list[pos - 1].createdAt > sw.createdAt ||
							(list[pos - 1].createdAt === sw.createdAt && list[pos - 1].id > sw.id))
					) {
						pos--;
					}
					list.splice(pos, 0, sw);
					s.workspaceIds = list.filter((w) => w.releasedAt === undefined).map((w) => w.id);
					break;
				}
				case "released": {
					const found = s.workspaces.find((w) => w.id === ev.id);
					if (found && found.releasedAt === undefined) {
						found.releasedAt = ev.releasedAt;
						s.workspaceIds = s.workspaces
							.filter((w) => w.releasedAt === undefined)
							.map((w) => w.id);
					}
					break;
				}
				case "reassigned": {
					const found = s.workspaces.find((w) => w.id === ev.id);
					if (found) found.nodeId = ev.newNodeId;
					break;
				}
				case "dropped": {
					const idx = s.workspaces.findIndex((w) => w.id === ev.id);
					if (idx >= 0) {
						s.workspaces.splice(idx, 1);
						s.workspaceIds = s.workspaces
							.filter((w) => w.releasedAt === undefined)
							.map((w) => w.id);
					}
					break;
				}
			}
		});
	}

	private invalidateLiveCache(): void {
		this.liveByProjectCache = null;
		this.hasLiveCache = null;
		this.recentCache = null;
		this.byIdCache.clear();
		this.liveT3Cache = null;
		this.prioritiesCache = null;
		this.earliestLiveActiveAtCache = undefined;
		this.onSessionLifecycleChanged?.();
	}

	/** Invalidates cached recent() and idle-horizon results when workspaces or schedule runs change. */
	invalidateRecent(): void {
		this.recentCache = null;
		this.byIdCache.clear();
		this.earliestLiveActiveAtCache = undefined;
	}

	hasLive(): boolean {
		if (this.hasLiveCache === null) {
			if (this.liveByProjectCache !== null) {
				let any = false;
				for (const cnt of this.liveByProjectCache.values()) {
					if (cnt > 0) {
						any = true;
						break;
					}
				}
				this.hasLiveCache = any;
			} else {
				this.hasLiveCache =
					this.sql.first("SELECT 1 FROM sessions WHERE ended_at IS NULL LIMIT 1") !== undefined;
			}
		}
		return this.hasLiveCache;
	}

	liveByProject(): Map<string, number> {
		if (!this.liveByProjectCache) {
			const out = new Map<string, number>();
			for (const r of this.sql.exec(
				"SELECT p.name, COUNT(*) AS cnt FROM sessions s JOIN projects p ON p.id = s.project_id WHERE s.ended_at IS NULL GROUP BY p.name",
			)) {
				out.set(str(r.name), num(r.cnt));
			}
			this.liveByProjectCache = out;
		}
		return new Map(this.liveByProjectCache);
	}

	start(
		id: string,
		agent: string,
		project: string,
		t3codeThread: T3CodeThread,
		nowMs: number,
		model = "",
		parentSessionId = "",
	): Session {
		const pid = this.projects.idByName(project);
		try {
			this.sql.exec(
				"INSERT INTO sessions (id, agent, project_id, t3code_thread_id, t3code_thread_url, model, started_at, last_active_at, parent_session_id) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)",
				id,
				agent,
				pid,
				t3codeThread.id,
				t3codeThread.url,
				model,
				nowMs,
				nowMs,
				parentSessionId,
			);
		} catch (err) {
			if (this.tryGet(id)) {
				throw hotbedError(ErrorCode.Conflict, `a session called ${id} exists`).withSuggestion(
					"pick another name, or leave it out for a random one",
				);
			}
			throw err;
		}
		this.lastTouchedAt.set(id, nowMs);
		this.cacheProject(id, project);
		this.invalidateLiveCache();
		return this.get(id);
	}

	tryGet(id: string): Session | null {
		const cached = this.cachedSession(id);
		if (cached) return clone(SessionSchema, cached);
		const row = this.sql.first(`${SESSION_SELECT} WHERE s.id = ?`, id);
		if (!row) return null;
		const sess = this.hydrateAll([row])[0];
		this.cacheById(sess);
		return clone(SessionSchema, sess);
	}

	get(id: string): Session {
		const s = this.tryGet(id);
		if (!s) {
			throw hotbedError(ErrorCode.NotFound, `no session ${id}`).withSuggestion(
				"start one with hotbed session start",
			);
		}
		return s;
	}

	live(id: string, nowMs: number): Session {
		const s = this.get(id);
		if (s.endedAt !== undefined) {
			throw sessionEndedError(id, s.endReason);
		}
		this.touch(id, nowMs);
		s.lastActiveAt = BigInt(nowMs);
		return s;
	}

	/** Whether `touch(id, atMs)` would issue a SQLite write outside its throttle window. */
	needsTouch(id: string, atMs: number): boolean {
		if (!id) return false;
		const prev = this.lastTouchedAt.get(id);
		return prev === undefined || atMs < prev || atMs - prev >= SESSION_TOUCH_THROTTLE_MS;
	}

	touch(id: string, atMs: number): void {
		if (!this.needsTouch(id, atMs)) return;
		const res = this.sql.exec(
			"UPDATE sessions SET last_active_at = MAX(last_active_at, ?) WHERE id = ? AND ended_at IS NULL",
			atMs,
			id,
		);
		this.lastTouchedAt.set(id, atMs);
		if (res.rowsWritten > 0) {
			const atBig = BigInt(atMs);
			const cached = this.byIdCache.get(id);
			if (cached && cached.endedAt === undefined && atBig > cached.lastActiveAt) {
				cached.lastActiveAt = atBig;
			}
			if (this.recentCache !== null) {
				const recent = this.recentCache.byId.get(id);
				if (recent) {
					if (recent.endedAt === undefined && atBig > recent.lastActiveAt) {
						recent.lastActiveAt = atBig;
						const items = this.recentCache.items;
						const idx = items.indexOf(recent);
						if (idx > 0) {
							let pos = idx;
							while (pos > 0 && items[pos - 1].lastActiveAt < atBig) {
								items[pos] = items[pos - 1];
								pos--;
							}
							items[pos] = recent;
						}
					}
				} else {
					this.recentCache = null;
				}
			}
			if (this.liveT3Cache !== null) {
				const idx = this.liveT3Cache.findIndex((item) => item.id === id);
				if (idx >= 0 && atBig > this.liveT3Cache[idx].lastActiveAt) {
					const item = this.liveT3Cache[idx];
					item.lastActiveAt = atBig;
					let pos = idx;
					while (
						pos > 0 &&
						(this.liveT3Cache[pos - 1].lastActiveAt < atBig ||
							(this.liveT3Cache[pos - 1].lastActiveAt === atBig &&
								this.liveT3Cache[pos - 1].id > item.id))
					) {
						this.liveT3Cache[pos] = this.liveT3Cache[pos - 1];
						pos--;
					}
					this.liveT3Cache[pos] = item;
				}
			}
		}
	}

	/**
	 * Associates the session with thread if it has no thread yet, and takes
	 * the thread's link when given one (T3 Code's latest, should it have
	 * changed): a session never changes threads, nor takes a link to another
	 * thread.
	 */
	adoptT3CodeThread(id: string, thread: T3CodeThread): void {
		if (!thread.id) return;
		const res = this.sql.exec(
			`UPDATE sessions
			 SET t3code_thread_id = ?,
			     t3code_thread_url = CASE WHEN ? = '' THEN t3code_thread_url ELSE ? END
			 WHERE id = ? AND t3code_thread_id IN ('', ?)`,
			thread.id,
			thread.url,
			thread.url,
			id,
			thread.id,
		);
		if (res.rowsWritten > 0) {
			this.patchCachedSession(id, (s) => {
				s.t3codeThreadId = thread.id;
				if (thread.url) s.t3codeThreadUrl = thread.url;
			});
			this.liveT3Cache = null;
		}
	}

	setModelIfEmpty(id: string, model: string): void {
		const res = this.sql.exec(
			"UPDATE sessions SET model = ? WHERE id = ? AND model = ''",
			model,
			id,
		);
		if (res.rowsWritten > 0) {
			this.patchCachedSession(id, (s) => {
				if (!s.model) s.model = model;
			});
		}
	}

	/**
	 * The live sessions whose effective priority is not 0, by ID. Child sessions
	 * (e.g. CI job sessions) with priority 0 dynamically inherit their live
	 * parent session's current priority (#20245).
	 */
	priorities(): ReadonlyMap<string, number> {
		if (this.prioritiesCache === null) {
			const direct = new Map<string, number>();
			const children: Array<[string, string]> = [];
			for (const r of this.sql.exec(
				"SELECT id, priority, parent_session_id FROM sessions INDEXED BY sessions_ended WHERE ended_at IS NULL AND (priority != 0 OR parent_session_id != '')",
			)) {
				const id = str(r.id);
				const prio = num(r.priority);
				const parent = str(r.parent_session_id);
				if (prio !== 0) {
					direct.set(id, prio);
				} else if (parent) {
					children.push([id, parent]);
				}
			}
			const out = new Map(direct);
			for (const [id, parent] of children) {
				const p = direct.get(parent) ?? 0;
				if (p !== 0) out.set(id, p);
			}
			this.prioritiesCache = out;
		}
		return this.prioritiesCache;
	}

	setPriority(id: string, priority: number, approval: string): void {
		this.sql.exec(
			"UPDATE sessions SET priority = ?, priority_approval = ? WHERE id = ?",
			priority,
			approval,
			id,
		);
		this.patchCachedSession(id, (s) => {
			s.priority = priority;
			s.priorityApproval = approval;
		});
		this.prioritiesCache = null;
	}

	/** Makes an ended session live again, at priority 0: what the user approved was for the work it ended. */
	resume(id: string, nowMs: number): void {
		this.sql.exec(
			"UPDATE sessions SET ended_at = NULL, end_reason = '', last_active_at = ?, priority = 0, priority_approval = '' WHERE id = ?",
			nowMs,
			id,
		);
		this.lastTouchedAt.set(id, nowMs);
		this.invalidateLiveCache();
	}

	endAndWorkspaces(id: string, reason: string, nowMs: number): WorkspaceRow[] {
		this.lastTouchedAt.delete(id);
		return this.sql.tx(() => {
			const res = this.sql.exec(
				"UPDATE sessions SET ended_at = ?, end_reason = ? WHERE id = ? AND ended_at IS NULL",
				nowMs,
				reason,
				id,
			);
			if (res.rowsWritten > 0) this.invalidateLiveCache();
			return this.workspaces.ofSession(id);
		});
	}

	endIfIdleAndWorkspaces(
		id: string,
		reason: string,
		nowMs: number,
		cutoffMs: number,
	): { ended: boolean; workspaces: WorkspaceRow[] } {
		return this.sql.tx(() => {
			const res = this.sql.exec(
				"UPDATE sessions SET ended_at = ?, end_reason = ? WHERE id = ? AND ended_at IS NULL AND last_active_at <= ?",
				nowMs,
				reason,
				id,
				cutoffMs,
			);
			if (res.rowsWritten === 0) return { ended: false, workspaces: [] };
			this.lastTouchedAt.delete(id);
			this.invalidateLiveCache();
			return { ended: true, workspaces: this.workspaces.ofSession(id) };
		});
	}

	idle(cutoffMs: number): string[] {
		if (this.earliestLiveActiveAtCache === null) return [];
		if (this.earliestLiveActiveAtCache !== undefined && cutoffMs < this.earliestLiveActiveAtCache) {
			return [];
		}
		const ids: string[] = [];
		for (const r of this.sql.exec(
			`SELECT s.id FROM sessions s
			 WHERE s.ended_at IS NULL
			   AND s.last_active_at <= ?
			   AND NOT EXISTS (
			     SELECT 1 FROM schedule_runs sr WHERE sr.session_id = s.id AND sr.ended_at IS NULL
			   )`,
			cutoffMs,
		)) {
			ids.push(str(r.id));
		}
		if (ids.length === 0) {
			const row = this.sql
				.exec(
					`SELECT MIN(s.last_active_at) AS min_at FROM sessions s
					 WHERE s.ended_at IS NULL
					   AND NOT EXISTS (
					     SELECT 1 FROM schedule_runs sr WHERE sr.session_id = s.id AND sr.ended_at IS NULL
					   )`,
				)
				.one();
			this.earliestLiveActiveAtCache =
				row.min_at === null || row.min_at === undefined ? null : num(row.min_at);
		}
		return ids;
	}

	recent(sinceMs: number, project: string, t3codeThreadId: string): Session[] {
		if (sinceMs > 0 && this.recentCache && sinceMs >= this.recentCache.sinceMs) {
			if (!project && !t3codeThreadId) {
				if (sinceMs === this.recentCache.sinceMs) {
					return this.recentCache.items.map((s) => clone(SessionSchema, s));
				}
				const kept = this.recentCache.items.filter(
					(s) => s.endedAt === undefined || Number(s.endedAt) >= sinceMs,
				);
				// When the cached window was not capped at LIMIT 500, or no row
				// aged out of a capped window, filtering the cached window is exact.
				// Never narrow recentCache.sinceMs here so a live-only ListSessions
				// call (since = now + 1) does not evict 24h ended sessions needed by
				// the very next GetSnapshot().
				if (!this.recentCache.truncated || kept.length === this.recentCache.items.length) {
					return kept.map((s) => clone(SessionSchema, s));
				}
			} else if (!this.recentCache.truncated) {
				return this.recentCache.items
					.filter(
						(s) =>
							(s.endedAt === undefined || Number(s.endedAt) >= sinceMs) &&
							(!project || s.project === project) &&
							(!t3codeThreadId || s.t3codeThreadId === t3codeThreadId),
					)
					.map((s) => clone(SessionSchema, s));
			}
		}
		if (!project && !t3codeThreadId && sinceMs > 0) {
			// Split the two disjoint ended_at ranges into UNION ALL so both branches
			// range-seek on sessions_ended instead of scanning every historical ended
			// session via projects + sessions_project.
			const rows = this.sql.rows(
				`SELECT s.id, s.agent, p.name AS project, s.t3code_thread_id, s.t3code_thread_url, s.model, s.started_at, s.last_active_at, s.ended_at, s.end_reason, s.priority, s.priority_approval
				 FROM (
				   SELECT id, agent, project_id, t3code_thread_id, t3code_thread_url, model, started_at, last_active_at, ended_at, end_reason, priority, priority_approval
				   FROM sessions INDEXED BY sessions_ended
				   WHERE ended_at IS NULL
				   UNION ALL
				   SELECT id, agent, project_id, t3code_thread_id, t3code_thread_url, model, started_at, last_active_at, ended_at, end_reason, priority, priority_approval
				   FROM sessions INDEXED BY sessions_ended
				   WHERE ended_at >= ?
				 ) s
				 JOIN projects p ON p.id = s.project_id
				 ORDER BY s.last_active_at DESC
				 LIMIT 500`,
				sinceMs,
			);
			const hydrated = this.hydrateAll(rows);
			const byId = new Map<string, Session>();
			for (const s of hydrated) {
				byId.set(s.id, s);
			}
			this.recentCache = {
				sinceMs,
				truncated: rows.length >= 500,
				items: hydrated,
				byId,
			};
			return hydrated.map((s) => clone(SessionSchema, s));
		}
		if (project && !t3codeThreadId && sinceMs > 0) {
			const pid = this.projects.tryIdByName(project);
			if (pid === undefined) return [];
			// SQLite ignores sessions_project's ended_at column under
			// `project_id = ? AND (ended_at IS NULL OR ended_at >= ?)` and scans every
			// historical session in the project. Splitting the two disjoint ranges into
			// UNION ALL lets both branches range-seek on sessions_project(project_id, ended_at).
			const rows = this.sql.rows(
				`SELECT s.id, s.agent, ? AS project, s.t3code_thread_id, s.t3code_thread_url, s.model, s.started_at, s.last_active_at, s.ended_at, s.end_reason, s.priority, s.priority_approval
				 FROM (
				   SELECT id, agent, t3code_thread_id, t3code_thread_url, model, started_at, last_active_at, ended_at, end_reason, priority, priority_approval
				   FROM sessions INDEXED BY sessions_project
				   WHERE project_id = ? AND ended_at IS NULL
				   UNION ALL
				   SELECT id, agent, t3code_thread_id, t3code_thread_url, model, started_at, last_active_at, ended_at, end_reason, priority, priority_approval
				   FROM sessions INDEXED BY sessions_project
				   WHERE project_id = ? AND ended_at >= ?
				 ) s
				 ORDER BY s.last_active_at DESC
				 LIMIT 500`,
				project,
				pid,
				pid,
				sinceMs,
			);
			return this.hydrateAll(rows);
		}
		const clauses: string[] = ["(s.ended_at IS NULL OR s.ended_at >= ?)"];
		const args: unknown[] = [sinceMs];
		if (project) {
			clauses.push("s.project_id = (SELECT id FROM projects WHERE name = ?)");
			args.push(project);
		}
		if (t3codeThreadId) {
			clauses.push("s.t3code_thread_id = ? AND s.t3code_thread_id != ''");
			args.push(t3codeThreadId);
		}
		const rows = this.sql.rows(
			`${SESSION_SELECT}
			 WHERE ${clauses.join(" AND ")}
			 ORDER BY s.last_active_at DESC
			 LIMIT 500`,
			...args,
		);
		return this.hydrateAll(rows);
	}

	/**
	 * The sessions of a T3 Code thread, most recently active first, at most
	 * limit: their IDs alone, from the thread's index, for what follows the
	 * thread across its sessions (the reviews it has to finish).
	 */
	idsInThread(threadId: string, limit: number): string[] {
		if (!threadId) return [];
		const out: string[] = [];
		for (const r of this.sql.exec(
			`SELECT id FROM sessions INDEXED BY sessions_t3code_thread_id
			 WHERE t3code_thread_id = ? AND t3code_thread_id != ''
			 ORDER BY last_active_at DESC LIMIT ?`,
			threadId,
			limit,
		)) {
			out.push(str(r.id));
		}
		return out;
	}

	/** Live (unended) sessions bound to the same T3 Code thread, most recent first. */
	liveIdsInThread(threadId: string, limit: number): string[] {
		if (!threadId) return [];
		const out: string[] = [];
		for (const r of this.sql.exec(
			`SELECT id FROM sessions INDEXED BY sessions_t3code_thread_id
			 WHERE t3code_thread_id = ? AND t3code_thread_id != '' AND ended_at IS NULL
			 ORDER BY last_active_at DESC LIMIT ?`,
			threadId,
			limit,
		)) {
			out.push(str(r.id));
		}
		return out;
	}

	searchByT3CodeThread(
		threadId: string,
		project: string,
		liveOnly: boolean,
		limit: number,
	): { sessions: Session[]; total: number } {
		const clauses: string[] = ["s.t3code_thread_id = ? AND s.t3code_thread_id != ''"];
		const args: unknown[] = [threadId];
		if (liveOnly) {
			clauses.push("s.ended_at IS NULL");
		}
		if (project) {
			clauses.push("s.project_id = (SELECT id FROM projects WHERE name = ?)");
			args.push(project);
		}
		const where = clauses.join(" AND ");
		const cap = limit > 0 ? Math.min(limit, MAX_SESSION_SEARCH_ROWS) : MAX_SESSION_SEARCH_ROWS;
		const rows: Row[] = [];
		let truncated = false;
		for (const r of this.sql.exec(
			`${SESSION_SELECT}
			 WHERE ${where}
			 ORDER BY (s.ended_at IS NOT NULL) ASC, s.last_active_at DESC, s.started_at DESC, s.id ASC
			 LIMIT ?`,
			...args,
			cap + 1,
		)) {
			if (rows.length >= cap) {
				truncated = true;
				break;
			}
			rows.push(r);
		}
		const total = truncated
			? num(
					this.sql
						.exec(
							`SELECT COUNT(*) AS cnt FROM sessions s
							 WHERE ${where}`,
							...args,
						)
						.one().cnt,
				)
			: rows.length;
		return { sessions: this.hydrateAll(rows), total };
	}

	projectsFor(ids: string[]): Map<string, string> {
		const out = new Map<string, string>();
		const missing: string[] = [];
		for (const id of ids) {
			if (!id || out.has(id)) continue;
			const cachedProj = this.projectByIdCache.get(id) ?? this.cachedSession(id)?.project;
			if (cachedProj) {
				this.cacheProject(id, cachedProj);
				out.set(id, cachedProj);
			} else {
				missing.push(id);
			}
		}
		for (const c of idChunks(missing)) {
			for (const r of this.sql.rows(
				`SELECT s.id, p.name AS project FROM sessions s JOIN projects p ON p.id = s.project_id WHERE s.id IN (${c.ph})`,
				...c.ids,
			)) {
				const sid = str(r.id);
				const proj = str(r.project);
				this.cacheProject(sid, proj);
				out.set(sid, proj);
			}
		}
		return out;
	}

	/** Live sessions linked to a T3 Code thread (optionally filtered to one project). */
	liveT3Sessions(project = ""): Array<{
		id: string;
		project: string;
		t3codeThreadId: string;
		startedAt: bigint;
	}> {
		if (this.liveT3Cache === null) {
			// Pin sessions_ended so SQLite walks only currently live (ended_at IS NULL)
			// rows instead of scanning all historical T3 sessions via sessions_t3code_thread_id.
			const list: Array<{
				id: string;
				project: string;
				t3codeThreadId: string;
				startedAt: bigint;
				lastActiveAt: bigint;
			}> = [];
			for (const r of this.sql.exec(
				`SELECT s.id, p.name AS project, s.t3code_thread_id, s.started_at, s.last_active_at
				 FROM sessions s INDEXED BY sessions_ended
				 JOIN projects p ON p.id = s.project_id
				 WHERE s.ended_at IS NULL AND s.t3code_thread_id != ''
				 ORDER BY s.last_active_at DESC, s.id ASC`,
			)) {
				list.push({
					id: str(r.id),
					project: str(r.project),
					t3codeThreadId: str(r.t3code_thread_id),
					startedAt: big(r.started_at),
					lastActiveAt: big(r.last_active_at),
				});
			}
			this.liveT3Cache = list;
		}
		const out: Array<{
			id: string;
			project: string;
			t3codeThreadId: string;
			startedAt: bigint;
		}> = [];
		for (const item of this.liveT3Cache) {
			if (project && item.project !== project) continue;
			out.push({
				id: item.id,
				project: item.project,
				t3codeThreadId: item.t3codeThreadId,
				startedAt: item.startedAt,
			});
		}
		return out;
	}

	/**
	 * Sessions from their rows, with their schedules and workspaces read for
	 * all of them at once: per session, that was two statements each (a
	 * snapshot lists up to 500 sessions, every second the cockpit is open).
	 */
	private hydrateAll(rows: Row[]): Session[] {
		const byId = new Map<string, Session>();
		for (const r of rows) {
			const id = str(r.id);
			const project = str(r.project);
			this.cacheProject(id, project);
			byId.set(
				id,
				create(SessionSchema, {
					id,
					agent: str(r.agent),
					project,
					t3codeThreadId: str(r.t3code_thread_id),
					t3codeThreadUrl: str(r.t3code_thread_url),
					model: str(r.model),
					startedAt: big(r.started_at),
					lastActiveAt: big(r.last_active_at),
					endedAt: optBig(r.ended_at),
					endReason: str(r.end_reason),
					priority: num(r.priority),
					priorityApproval: str(r.priority_approval),
				}),
			);
		}
		for (const c of idChunks([...byId.keys()])) {
			for (const sr of this.sql.rows(
				`SELECT session_id, schedule, (ended_at IS NULL) AS running FROM schedule_runs WHERE session_id IN (${c.ph})`,
				...c.ids,
			)) {
				const sess = byId.get(str(sr.session_id));
				if (!sess || sess.schedule) continue;
				sess.schedule = str(sr.schedule);
				sess.scheduleRunning = num(sr.running) !== 0;
			}
			for (const wr of this.sql.rows(
				`SELECT session_id, id, node_id, created_at, released_at FROM workspaces
				 WHERE session_id IN (${c.ph}) ORDER BY session_id, created_at, id`,
				...c.ids,
			)) {
				const sess = byId.get(str(wr.session_id));
				if (!sess) continue;
				const sw = create(SessionWorkspaceSchema, {
					id: str(wr.id),
					nodeId: str(wr.node_id),
					createdAt: big(wr.created_at),
					releasedAt: optBig(wr.released_at),
				});
				if (sw.releasedAt === undefined) sess.workspaceIds.push(sw.id);
				sess.workspaces.push(sw);
			}
		}
		return [...byId.values()];
	}

	// ---- session_events -------------------------------------------------

	/**
	 * Streams one bounded page of events for `sessionId` after `afterSeq`
	 * (capped by row count and raw JSON bytes so a long-lived session with
	 * thousands of events cannot blow ControllerDO's isolate memory limit).
	 */
	eventsPageAfter(
		sessionId: string,
		afterSeq: bigint,
		opts?: { maxRows?: number; maxBytes?: number },
	): { events: SessionEvent[]; hasMore: boolean } {
		const maxRows = opts?.maxRows && opts.maxRows > 0 ? opts.maxRows : MAX_SESSION_EVENTS_PAGE;
		const maxBytes = opts?.maxBytes && opts.maxBytes > 0 ? opts.maxBytes : MAX_SESSION_EVENTS_BYTES;
		const events: SessionEvent[] = [];
		let docBytes = 0;
		let hasMore = false;
		for (const r of this.sql.exec(
			"SELECT seq, doc FROM session_events WHERE session_id = ? AND seq > ? ORDER BY seq LIMIT ?",
			sessionId,
			afterSeq,
			maxRows + 1,
		)) {
			const rawDoc = str(r.doc);
			if (events.length >= maxRows || (events.length > 0 && docBytes + rawDoc.length > maxBytes)) {
				hasMore = true;
				break;
			}
			docBytes += rawDoc.length;
			const ev = unmarshal(SessionEventSchema, rawDoc);
			ev.seq = big(r.seq);
			events.push(ev);
		}
		return { events, hasMore };
	}

	eventsAfter(sessionId: string, afterSeq: bigint): SessionEvent[] {
		const events: SessionEvent[] = [];
		for (const r of this.sql.exec(
			"SELECT seq, doc FROM session_events WHERE session_id = ? AND seq > ? ORDER BY seq",
			sessionId,
			afterSeq,
		)) {
			const ev = unmarshal(SessionEventSchema, str(r.doc));
			ev.seq = big(r.seq);
			events.push(ev);
		}
		return events;
	}

	recordEvent(sessionId: string, atMs: bigint, ev: SessionEvent): boolean {
		if (!sessionId) return false;
		ev.at = atMs;
		ev.sessionId = sessionId;
		this.sql.exec(
			"INSERT INTO session_events (session_id, doc) VALUES (?, ?)",
			sessionId,
			marshal(SessionEventSchema, ev),
		);
		return true;
	}

	tell(sessionId: string, atMs: bigint, ev: SessionEvent): boolean {
		if (!sessionId) return false;
		const cached = this.cachedSession(sessionId);
		if (cached) {
			if (cached.endedAt !== undefined) return false;
			return this.recordEvent(sessionId, atMs, ev);
		}
		if (!this.sql.first("SELECT 1 FROM sessions WHERE id = ? AND ended_at IS NULL", sessionId)) {
			return false;
		}
		return this.recordEvent(sessionId, atMs, ev);
	}

	/**
	 * Drops events of sessions that ended KEEP_HISTORY_MS ago, and reaps
	 * empty "CI job waiting for capacity" sessions in bounded batches.
	 */
	prune(nowMs: number): void {
		const cutoff = nowMs - KEEP_HISTORY_MS;
		const lastCutoff = this.meta
			? Number(this.meta.get(SESSION_EVENTS_PRUNED_BEFORE_KEY) ?? "0")
			: 0;
		const windowStart =
			Number.isFinite(lastCutoff) && lastCutoff > 0 && lastCutoff <= cutoff
				? Math.max(0, lastCutoff - SESSION_EVENTS_PRUNE_OVERLAP_MS)
				: 0;
		if (cutoff > windowStart) {
			this.sql.exec(
				`DELETE FROM session_events
				 WHERE session_id IN (
				   SELECT id FROM sessions INDEXED BY sessions_ended
				   WHERE ended_at IS NOT NULL AND ended_at >= ? AND ended_at < ?
				 )`,
				windowStart,
				cutoff,
			);
		}
		if (this.meta && cutoff > 0 && (!Number.isFinite(lastCutoff) || cutoff > lastCutoff)) {
			this.meta.set(SESSION_EVENTS_PRUNED_BEFORE_KEY, String(cutoff));
		}
		const deadCapWait = this.sql.exec(
			`DELETE FROM sessions
			 WHERE id IN (
				SELECT s.id FROM sessions s INDEXED BY sessions_cap_wait_ended
				WHERE s.ended_at IS NOT NULL
				  AND s.ended_at < ?
				  AND s.end_reason = 'CI job waiting for capacity'
				  AND NOT EXISTS (SELECT 1 FROM workspaces w WHERE w.session_id = s.id)
				  AND NOT EXISTS (SELECT 1 FROM commands c WHERE c.session_id = s.id)
				  AND NOT EXISTS (SELECT 1 FROM session_events e WHERE e.session_id = s.id)
				  AND NOT EXISTS (SELECT 1 FROM history h WHERE h.session_id = s.id)
				  AND NOT EXISTS (SELECT 1 FROM session_calls sc WHERE sc.session_id = s.id)
				LIMIT ?
			 )`,
			nowMs - CAPACITY_WAIT_SESSION_PRUNE_AFTER_MS,
			CAPACITY_WAIT_SESSION_PRUNE_BATCH,
		);
		if (deadCapWait.rowsWritten > 0) {
			this.projectByIdCache.clear();
			this.invalidateRecent();
		}
	}
}

export function sessionEndedError(id: string, reason: string): Error {
	const msg = reason ? `session ${id} ended (${reason})` : `session ${id} ended`;
	return hotbedError(ErrorCode.NotFound, msg).withSuggestion(
		`start a new session (hotbed session start), or resume this one (hotbed session start --resume ${id})`,
	);
}
