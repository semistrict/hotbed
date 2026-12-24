import { clone } from "@bufbuild/protobuf";
import { ErrorCode, hotbedError } from "../errors.ts";
import {
	BaseSchema,
	CommandSchema,
	FinishedCommandSchema,
	type Base,
	type Command,
	type FinishedCommand,
} from "../gen/hotbed/v1/hotbed_pb.ts";
import { num, str } from "../sql-values.ts";
import type { FreshenStore } from "./freshens.ts";
import { idChunks, marshal, unmarshal, type Row, type SqlKernel } from "./kernel.ts";
import type { NodeStateStore } from "./node-state.ts";

/** How long a finished command (and a finished freshen) is kept. */
export const KEEP_HISTORY_MS = 30 * 24 * 3600_000;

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

/** Everything known of a command: its routing row, its node_state view, the base it built, and its history once finished. */
export class CommandStore {
	private historyCache: { sinceMs: number; items: FinishedCommand[] } | null = null;
	private nodeState?: Pick<NodeStateStore, "commandById" | "baseBuiltBy">;

	constructor(
		private readonly sql: SqlKernel,
		private readonly freshens: FreshenStore,
	) {
		this.sql.onRollback(() => {
			this.historyCache = null;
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

	addHistory(nodeId: string, f: FinishedCommand): void {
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
		if (res.rowsWritten > 0 && this.historyCache !== null) {
			const endedMs = Number(f.endedAt);
			if (endedMs >= this.historyCache.sinceMs) {
				const cached = clone(FinishedCommandSchema, stored);
				cached.project = projectName;
				const items = this.historyCache.items;
				if (items.length === 0 || Number(items[items.length - 1].endedAt) <= endedMs) {
					items.push(cached);
				} else {
					items.splice(firstHistoryAtOrAfter(items, endedMs), 0, cached);
				}
			}
		}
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
			for (const r of this.sql.rows(`${HISTORY_SELECT} WHERE h.id IN (${c.ph})`, ...c.ids)) {
				const f = historyRow(r);
				out.set(f.id, f);
			}
		}
		return out;
	}

	historySince(sinceMs: number): FinishedCommand[] {
		if (sinceMs <= 0) {
			return this.sql
				.rows(`${HISTORY_SELECT} WHERE h.ended_at >= ? ORDER BY h.ended_at`, sinceMs)
				.map(historyRow);
		}
		if (this.historyCache !== null && sinceMs >= this.historyCache.sinceMs) {
			const drop = firstHistoryAtOrAfter(this.historyCache.items, sinceMs);
			if (drop > 0) this.historyCache.items.splice(0, drop);
			this.historyCache.sinceMs = sinceMs;
			return this.historyCache.items.slice();
		}
		const items = this.sql
			.rows(`${HISTORY_SELECT} WHERE h.ended_at >= ? ORDER BY h.ended_at`, sinceMs)
			.map(historyRow);
		this.historyCache = { sinceMs, items };
		return items.slice();
	}

	historyMatching(
		filter: { project: string; session: string; match: string },
		limit: number,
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
				"(instr(COALESCE(json_extract(h.doc, '$.argv'), ''), ?) > 0 OR instr(COALESCE(json_extract(h.doc, '$.description'), ''), ?) > 0)",
			);
			args.push(filter.match, filter.match);
		}
		const where = clauses.length > 0 ? `WHERE ${clauses.join(" AND ")}` : "";
		const items = this.sql
			.rows(
				`${HISTORY_SELECT} ${where} ORDER BY h.ended_at DESC LIMIT ?`,
				...args,
				limit > 0 ? limit : -1,
			)
			.map(historyRow);
		const total =
			limit > 0 && items.length >= limit
				? num(this.sql.exec(`SELECT COUNT(*) AS cnt FROM history h ${where}`, ...args).one().cnt)
				: items.length;
		return { items, total };
	}

	inHistory(ids: string[]): Set<string> {
		const out = new Set<string>();
		for (const c of idChunks(ids)) {
			for (const r of this.sql.rows(`SELECT id FROM history WHERE id IN (${c.ph})`, ...c.ids)) {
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
			this.historyCache = null;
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
