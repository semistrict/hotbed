import { clone, create } from "@bufbuild/protobuf";
import { ErrorCode, hotbedError } from "../errors.ts";
import {
	BaseSchema,
	CommandSchema,
	CommandState,
	FinishedCommandSchema,
	type Base,
	type Command,
	type FinishedCommand,
} from "../gen/hotbed/v1/hotbed_pb.ts";
import { num, str } from "../sql-values.ts";
import type { FreshenStore } from "./freshens.ts";
import { idChunks, marshal, truncateUtf8, unmarshal, type Row, type SqlKernel } from "./kernel.ts";
import type { NodeStateStore } from "./node-state.ts";

/** How long a finished command (and a finished freshen) is kept. */
export const KEEP_HISTORY_MS = 30 * 24 * 3600_000;

/**
 * Hard ceiling on rows returned by `historyMatching` (even when `limit === 0`)
 * so an unfiltered `hotbed ps -e --limit 0` cannot pull 35k rows / ~100 MiB of
 * JSON into ControllerDO's 128 MiB isolate.
 */
export const MAX_HISTORY_MATCH_ROWS = 1000;

/**
 * Hard ceiling on raw `history.doc` JSON bytes streamed by `historyMatching`
 * (always allows at least one matching row so oversized single scripts remain
 * discoverable).
 */
export const MAX_HISTORY_MATCH_BYTES = 4 * 1024 * 1024;

/** Max UTF-8 bytes of `argv`, and of `input`, kept in GetSnapshot's history list and 24h cache. */
export const SNAPSHOT_HISTORY_TEXT_MAX_BYTES = 512;

/**
 * Slims a FinishedCommand for GetSnapshot and CommandStore's 24h in-memory
 * snapshot cache: drops heavy `placement.candidates` and the names of kept
 * commands, and truncates scripts, in `argv` or piped in as `input`, to 512
 * UTF-8 bytes. Full untruncated records
 * stay in SQLite and are returned by `finished()` / `GetCommand`.
 */
export function slimFinishedCommandForSnapshot(f: FinishedCommand): FinishedCommand {
	const copy = clone(FinishedCommandSchema, f);
	if (copy.placement && copy.placement.candidates.length > 0) {
		copy.placement.candidates = [];
	}
	if (copy.kept) copy.kept.commands = [];
	copy.argv = truncateUtf8(copy.argv, SNAPSHOT_HISTORY_TEXT_MAX_BYTES);
	copy.input = truncateUtf8(copy.input, SNAPSHOT_HISTORY_TEXT_MAX_BYTES);
	return copy;
}

/** Which table CommandStore.lookup found the command in. */
export type CommandRouteSource = "commands" | "history" | "base" | "freshen";

/** Where a command lives: its session and node, and which table lookup found it in. */
export interface CommandRoute {
	session: string;
	node: string;
	source: CommandRouteSource;
	base?: Base;
}

const HISTORY_SELECT =
	"SELECT h.doc, COALESCE(p.name, '') AS project FROM history h LEFT JOIN projects p ON p.id = h.project_id";

function historyRow(r: Row): FinishedCommand {
	const f = unmarshal(FinishedCommandSchema, str(r.doc));
	f.project = str(r.project);
	return f;
}

function firstHistoryAtOrAfter(items: FinishedCommand[], sinceMs: number): number {
	let lo = 0;
	let hi = items.length;
	while (lo < hi) {
		const mid = (lo + hi) >>> 1;
		if (Number(items[mid].endedAt) < sinceMs) lo = mid + 1;
		else hi = mid;
	}
	return lo;
}

/** FinishedCommand.failure of a command its worker no longer has: how it ended is not known. */
const LOST_FAILURE = "lost";

/**
 * The history of ended command `c`, from its state alone: what history keeps
 * of a command whose worker's own account of its end (CommandChange.finished)
 * never came.
 */
export function historyOfCommand(c: Command, failure: string): FinishedCommand {
	const ended = c.endedAt ?? 0n;
	const started = c.startedAt ?? ended;
	return create(FinishedCommandSchema, {
		id: c.id,
		repoId: c.repo,
		nodeId: c.nodeId,
		workspaceId: c.workspaceId,
		argv: c.argv,
		kind: c.kind,
		state: c.state,
		exitCode: c.exitCode,
		failure,
		endedAt: ended,
		queuedSeconds: Math.max(0, Number(started - c.queuedAt)) / 1000,
		seconds: Math.max(0, Number(ended - started)) / 1000,
		coldSeconds: c.coldSeconds,
		peakMemoryBytes: c.memoryBytes,
		sessionId: c.sessionId,
		reason: c.reason,
		bench: c.bench,
		runtime: c.runtime,
		rebuilt: c.rebuilt?.units,
		of: c.rebuilt?.of,
		interventions: c.interventions,
		samples: c.samples,
		estimate: c.estimate,
		placement: c.placement,
		description: c.description,
		progress: c.progress,
		filter: c.filter,
		ssh: c.ssh,
		input: c.input,
		kept: c.kept,
	});
}

/** The history of live command `c`, which its worker no longer has as of `atMs`, for `why`. */
export function historyOfLostCommand(c: Command, atMs: number, why: string): FinishedCommand {
	const lost = clone(CommandSchema, c);
	lost.state = CommandState.CANCELLED;
	lost.endedAt = BigInt(atMs);
	lost.exitCode = undefined;
	lost.reason = why;
	return historyOfCommand(lost, LOST_FAILURE);
}

/** Everything known of a command: its routing row, its node_state view, the base it built, and its history once finished. */
export class CommandStore {
	/**
	 * Cached 24h window of slimmed FinishedCommands for GetSnapshot. Storing
	 * slimmed entries prevents 300+ KiB inline-script argvs and per-node
	 * placement candidate breakdowns from pinning DO isolate RAM, and avoids
	 * re-cloning/re-truncating up to 1,000 items on every 3s cockpit poll.
	 */
	private snapshotHistoryCache: { sinceMs: number; items: FinishedCommand[] } | null = null;
	private nodeState?: Pick<NodeStateStore, "commandById" | "baseBuiltBy">;

	constructor(
		private readonly sql: SqlKernel,
		private readonly freshens: FreshenStore,
	) {
		this.sql.onRollback(() => {
			this.snapshotHistoryCache = null;
		});
	}

	/** Connects NodeStateStore so view() and baseBuiltBy() reuse its in-memory node_state cache. */
	setNodeState(ns: Pick<NodeStateStore, "commandById" | "baseBuiltBy">): void {
		this.nodeState = ns;
	}

	add(id: string, sessionId: string, nodeId: string, workspaceId: string, atMs: number): void {
		this.sql.exec(
			"INSERT OR IGNORE INTO commands (id, session_id, node_id, workspace_id, created_at) VALUES (?, ?, ?, ?, ?)",
			id,
			sessionId,
			nodeId,
			workspaceId,
			atMs,
		);
	}

	/** Current owning node_id of command id, or null if absent. */
	ownerOf(id: string): string | null {
		const r = this.sql.first("SELECT node_id FROM commands WHERE id = ?", id);
		return r ? str(r.node_id) : null;
	}

	/**
	 * Owning node_id of command id across live commands, history, base builds,
	 * freshens, and node_state, or null if unknown. Used to authorize worker
	 * output/sample pushes (#20169).
	 */
	ownerNode(id: string): string | null {
		const live = this.ownerOf(id);
		if (live) return live;
		const hist = this.sql.first("SELECT node_id FROM history WHERE id = ?", id);
		if (hist) return str(hist.node_id);
		const b = this.baseBuiltBy(id);
		if (b) return b.nodeId;
		const bf = this.freshens.get(id);
		if (bf) return bf.nodeId;
		const v = this.view(id);
		if (v) return v.nodeId;
		return null;
	}

	/** Recent command IDs belonging to a session (live and finished, newest first). */
	idsForSession(sessionId: string, limit = 50): string[] {
		if (!sessionId) return [];
		const seen = new Set<string>();
		const out: string[] = [];
		const live = this.sql.rows(
			"SELECT id FROM commands WHERE session_id = ? ORDER BY created_at DESC LIMIT ?",
			sessionId,
			limit,
		);
		for (const r of live) {
			const id = str(r.id);
			if (id && !seen.has(id)) {
				seen.add(id);
				out.push(id);
			}
		}
		if (out.length < limit) {
			const finished = this.sql.rows(
				"SELECT id FROM history WHERE session_id = ? ORDER BY ended_at DESC LIMIT ?",
				sessionId,
				limit,
			);
			for (const r of finished) {
				const id = str(r.id);
				if (id && !seen.has(id)) {
					seen.add(id);
					out.push(id);
					if (out.length >= limit) break;
				}
			}
		}
		return out;
	}

	/** Reassigns command routing rows after their workspace migrates to newNodeId. */
	reassignNode(ids: string[], newNodeId: string): void {
		for (const c of idChunks(ids)) {
			this.sql.exec(`UPDATE commands SET node_id = ? WHERE id IN (${c.ph})`, newNodeId, ...c.ids);
		}
	}

	lookup(id: string): CommandRoute {
		const cmd = this.sql.first("SELECT session_id, node_id FROM commands WHERE id = ?", id);
		if (cmd) {
			return {
				session: str(cmd.session_id),
				node: str(cmd.node_id),
				source: "commands",
			};
		}
		const hist = this.sql.first("SELECT node_id, session_id FROM history WHERE id = ?", id);
		if (hist) {
			return {
				session: str(hist.session_id),
				node: str(hist.node_id),
				source: "history",
			};
		}
		const b = this.baseBuiltBy(id);
		if (b) {
			return { session: "", node: b.nodeId, source: "base", base: b.base };
		}
		const bf = this.freshens.get(id);
		if (bf) {
			return { session: "", node: bf.nodeId, source: "freshen" };
		}
		throw hotbedError(ErrorCode.NotFound, `no command ${id}`);
	}

	view(id: string): { nodeId: string; cmd: Command } | null {
		if (this.nodeState) return this.nodeState.commandById(id);
		const r = this.sql.first(
			"SELECT node_id, doc FROM node_state WHERE kind = 'command' AND id = ? ORDER BY node_id LIMIT 1",
			id,
		);
		if (!r) return null;
		return { nodeId: str(r.node_id), cmd: unmarshal(CommandSchema, str(r.doc)) };
	}

	/** The base the command built, on the first node holding it. */
	baseBuiltBy(commandId: string): { nodeId: string; base: Base } | null {
		if (this.nodeState) return this.nodeState.baseBuiltBy(commandId);
		const r = this.sql.first(
			"SELECT node_id, doc FROM node_state WHERE kind = 'base' AND json_extract(doc, '$.command') = ? ORDER BY node_id, id LIMIT 1",
			commandId,
		);
		if (!r) return null;
		return { nodeId: str(r.node_id), base: unmarshal(BaseSchema, str(r.doc)) };
	}

	/**
	 * Keeps how a command ended. The first account of it stands, but one that
	 * only says its worker lost it gives way to the worker's own. Returns
	 * whether this one is kept.
	 */
	addHistory(nodeId: string, f: FinishedCommand): boolean {
		if (f.failure !== LOST_FAILURE) {
			const gone = this.sql.exec(
				"DELETE FROM history WHERE id = ? AND json_extract(doc, '$.failure') = ?",
				f.id,
				LOST_FAILURE,
			);
			if (gone.rowsWritten > 0) this.snapshotHistoryCache = null;
		}
		let projectId: number | null = null;
		let projectName = "";
		if (f.sessionId) {
			const r = this.sql.first(
				"SELECT s.project_id, COALESCE(p.name, '') AS project FROM sessions s LEFT JOIN projects p ON p.id = s.project_id WHERE s.id = ?",
				f.sessionId,
			);
			if (r) {
				projectId = num(r.project_id);
				projectName = str(r.project);
			}
		}
		const stored = clone(FinishedCommandSchema, f);
		stored.project = "";
		const res = this.sql.exec(
			"INSERT OR IGNORE INTO history (id, node_id, repo_id, project_id, session_id, ended_at, doc) VALUES (?, ?, ?, ?, ?, ?, ?)",
			f.id,
			nodeId,
			f.repoId,
			projectId,
			f.sessionId,
			f.endedAt,
			marshal(FinishedCommandSchema, stored),
		);
		if (res.rowsWritten > 0 && this.snapshotHistoryCache !== null) {
			const endedMs = Number(f.endedAt);
			if (endedMs >= this.snapshotHistoryCache.sinceMs) {
				const cached = slimFinishedCommandForSnapshot(stored);
				cached.project = projectName;
				const items = this.snapshotHistoryCache.items;
				if (items.length === 0 || Number(items[items.length - 1].endedAt) <= endedMs) {
					items.push(cached);
				} else {
					items.splice(firstHistoryAtOrAfter(items, endedMs), 0, cached);
				}
			}
		}
		return res.rowsWritten > 0;
	}

	finished(id: string): FinishedCommand | null {
		const r = this.sql.first(`${HISTORY_SELECT} WHERE h.id = ?`, id);
		return r ? historyRow(r) : null;
	}

	finishedBatch(ids: string[]): Map<string, FinishedCommand> {
		const out = new Map<string, FinishedCommand>();
		if (ids.length === 0) return out;
		const unique = [...new Set(ids)];
		for (const c of idChunks(unique)) {
			for (const r of this.sql.exec(`${HISTORY_SELECT} WHERE h.id IN (${c.ph})`, ...c.ids)) {
				const f = historyRow(r);
				out.set(f.id, f);
			}
		}
		return out;
	}

	/**
	 * Cached, already-slimmed history rows since `sinceMs` (oldest first),
	 * intended for `GetSnapshot`. Callers MUST NOT mutate returned items.
	 */
	snapshotHistorySince(sinceMs: number): readonly FinishedCommand[] {
		if (sinceMs <= 0) {
			const items: FinishedCommand[] = [];
			for (const r of this.sql.exec(
				`${HISTORY_SELECT} WHERE h.ended_at >= ? ORDER BY h.ended_at`,
				sinceMs,
			)) {
				items.push(slimFinishedCommandForSnapshot(historyRow(r)));
			}
			return items;
		}
		if (this.snapshotHistoryCache !== null && sinceMs >= this.snapshotHistoryCache.sinceMs) {
			const drop = firstHistoryAtOrAfter(this.snapshotHistoryCache.items, sinceMs);
			if (drop > 0) this.snapshotHistoryCache.items.splice(0, drop);
			this.snapshotHistoryCache.sinceMs = sinceMs;
			return this.snapshotHistoryCache.items;
		}
		const items: FinishedCommand[] = [];
		for (const r of this.sql.exec(
			`${HISTORY_SELECT} WHERE h.ended_at >= ? ORDER BY h.ended_at`,
			sinceMs,
		)) {
			items.push(slimFinishedCommandForSnapshot(historyRow(r)));
		}
		this.snapshotHistoryCache = { sinceMs, items };
		return items;
	}

	historySince(sinceMs: number): FinishedCommand[] {
		const items: FinishedCommand[] = [];
		for (const r of this.sql.exec(
			`${HISTORY_SELECT} WHERE h.ended_at >= ? ORDER BY h.ended_at`,
			sinceMs,
		)) {
			items.push(historyRow(r));
		}
		return items;
	}

	historyMatching(
		filter: { project: string; session: string; match: string },
		limit: number,
		opts?: { maxRows?: number; maxBytes?: number },
	): { items: FinishedCommand[]; total: number } {
		const clauses: string[] = [];
		const args: unknown[] = [];
		if (filter.project) {
			clauses.push("h.project_id = (SELECT id FROM projects WHERE name = ?)");
			args.push(filter.project);
		}
		if (filter.session) {
			clauses.push("h.session_id = ?");
			args.push(filter.session);
		}
		if (filter.match) {
			clauses.push(
				`(${["argv", "description", "input"]
					.map((f) => `instr(COALESCE(json_extract(h.doc, '$.${f}'), ''), ?) > 0`)
					.join(" OR ")})`,
			);
			args.push(filter.match, filter.match, filter.match);
		}
		const where = clauses.length > 0 ? `WHERE ${clauses.join(" AND ")}` : "";
		const maxRows = opts?.maxRows && opts.maxRows > 0 ? opts.maxRows : MAX_HISTORY_MATCH_ROWS;
		const maxBytes = opts?.maxBytes && opts.maxBytes > 0 ? opts.maxBytes : MAX_HISTORY_MATCH_BYTES;
		const rowCap = limit > 0 ? Math.min(limit, maxRows) : maxRows;
		const items: FinishedCommand[] = [];
		let docBytes = 0;
		let truncated = false;
		// Stream via cursor (never .toArray()) and fetch rowCap + 1 so we can
		// detect truncation without running COUNT(*) when all matches fit.
		for (const r of this.sql.exec(
			`${HISTORY_SELECT} ${where} ORDER BY h.ended_at DESC LIMIT ?`,
			...args,
			rowCap + 1,
		)) {
			const rawDoc = str(r.doc);
			if (items.length >= rowCap || (items.length > 0 && docBytes + rawDoc.length > maxBytes)) {
				truncated = true;
				break;
			}
			docBytes += rawDoc.length;
			const f = unmarshal(FinishedCommandSchema, rawDoc);
			f.project = str(r.project);
			items.push(f);
		}
		const total = truncated
			? num(this.sql.exec(`SELECT COUNT(*) AS cnt FROM history h ${where}`, ...args).one().cnt)
			: items.length;
		return { items, total };
	}

	inHistory(ids: string[]): Set<string> {
		const out = new Set<string>();
		for (const c of idChunks(ids)) {
			for (const r of this.sql.exec(`SELECT id FROM history WHERE id IN (${c.ph})`, ...c.ids)) {
				out.add(str(r.id));
			}
		}
		return out;
	}

	/** Drops old history, then command rows nothing names any more. */
	prune(nowMs: number): void {
		const cutoff = nowMs - KEEP_HISTORY_MS;
		const histRes = this.sql.exec("DELETE FROM history WHERE ended_at < ?", cutoff);
		if (histRes.rowsWritten > 0) {
			this.snapshotHistoryCache = null;
		}
		this.sql.exec(
			`DELETE FROM commands WHERE created_at < ?
			 AND NOT EXISTS (SELECT 1 FROM node_state n WHERE n.kind = 'command' AND n.id = commands.id)
			 AND NOT EXISTS (SELECT 1 FROM history h WHERE h.id = commands.id)
			 AND NOT EXISTS (SELECT 1 FROM base_freshens f WHERE f.id = commands.id)`,
			cutoff,
		);
	}
}
