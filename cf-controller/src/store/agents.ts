import { create, clone } from "@bufbuild/protobuf";
import {
	AgentBriefingSchema,
	AgentChangeSchema,
	AgentIndexEntrySchema,
	AgentMessageBridgeNoticeSchema,
	PersistentAgentMessageSchema,
	PersistentAgentOrder,
	PersistentAgentSchema,
	PersistentAgentState,
	PersistentAgentStateSchema,
	type AgentBriefing,
	type AgentChange,
	type AgentIndexEntry,
	type AgentMessageBridgeNotice,
	type PersistentAgent,
	type PersistentAgentMessage,
	type Stamp,
} from "../gen/hotbed/v1/hotbed_pb.ts";
import { enumName } from "../enums.ts";
import { ErrorCode, hotbedError } from "../errors.ts";
import { big, num, str } from "../sql-values.ts";
import {
	appendAuditChange,
	auditChanges,
	marshal,
	moveRankedItem,
	topRank,
	unmarshal,
	type RankedList,
	type Row,
	type SqlKernel,
} from "./kernel.ts";
import type { ProjectStore } from "./projects.ts";

const stateName = (s: PersistentAgentState): string => enumName(PersistentAgentStateSchema, s);

const TRAIL = { table: "agent_changes", key: "agent_id" };

const AGENT_SELECT = `SELECT a.id, a.rank, COALESCE(p.name, '') AS project, a.doc
	 FROM persistent_agents a LEFT JOIN projects p ON p.id = a.project_id`;

const MAX_MESSAGES_PER_AGENT = 200;

function agentSearchText(a: {
	slug: string;
	name: string;
	description: string;
	project: string;
	t3codeThreadId: string;
}): string {
	return [a.slug, a.name, a.description, a.project, a.t3codeThreadId]
		.filter(Boolean)
		.join("\n")
		.toLowerCase();
}

export function toAgentIndexEntry(a: PersistentAgent): AgentIndexEntry {
	return create(AgentIndexEntrySchema, {
		id: a.id,
		slug: a.slug,
		name: a.name,
		description: a.description,
		avatarSeed: a.avatarSeed,
		project: a.project,
		t3codeThreadId: a.t3codeThreadId,
		t3codeThreadUrl: a.t3codeThreadUrl,
		revision: a.revision,
		updatedAt: a.updatedAt,
	});
}

const TEXT_ENCODER = new TextEncoder();

function entryByteSize(e: AgentIndexEntry): number {
	const text = `${e.slug} ${e.name} ${e.project} ${e.t3codeThreadId} ${e.description}`;
	return TEXT_ENCODER.encode(text).byteLength + 32;
}

interface ActiveAgentEntry {
	agent: PersistentAgent;
	entry: AgentIndexEntry;
	bytes: number;
}

interface ActiveAgentCache {
	entries: ActiveAgentEntry[];
	byId: Map<number, PersistentAgent>;
	bySlug: Map<string, PersistentAgent>;
	byThread: Map<string, PersistentAgent>;
}

/** Persistent-identity agents: cross-project, ranked, slug- and thread-unique when active. */
export class AgentStore {
	private readonly ranked: RankedList<PersistentAgent>;
	private activeCache: ActiveAgentCache | null = null;

	// Bounded to match Dockyard 7's startup roster limits so briefings stay small.
	static readonly BRIEFING_MAX_COUNT = 40;
	static readonly BRIEFING_MAX_BYTES = 12_000;

	constructor(
		private readonly sql: SqlKernel,
		private readonly projects: ProjectStore,
		private readonly onAgentChanged?: () => void,
	) {
		this.sql.onRollback(() => {
			this.activeCache = null;
		});
		this.ranked = {
			table: "persistent_agents",
			scope: "state = ?",
			scopeArgs: [stateName(PersistentAgentState.ACTIVE)],
			get: (id) => this.get(id),
			topOf: () => {
				const r = this.sql.first(
					"SELECT id FROM persistent_agents WHERE state = ? ORDER BY rank ASC, id ASC LIMIT 1",
					stateName(PersistentAgentState.ACTIVE),
				);
				return r ? num(r.id) : undefined;
			},
			change: (id, what, by, edit) => this.changeTx(id, what, by, edit),
		};
	}

	private loadActive(): ActiveAgentCache {
		if (this.activeCache !== null) return this.activeCache;
		const rows = this.sql.rows(
			`${AGENT_SELECT} WHERE a.state = ? ORDER BY a.rank ASC, a.id ASC`,
			stateName(PersistentAgentState.ACTIVE),
		);
		const entries: ActiveAgentEntry[] = [];
		const byId = new Map<number, PersistentAgent>();
		const bySlug = new Map<string, PersistentAgent>();
		const byThread = new Map<string, PersistentAgent>();
		for (const r of rows) {
			const agent = this.fromRow(r);
			const entry = toAgentIndexEntry(agent);
			entries.push({ agent, entry, bytes: entryByteSize(entry) });
			byId.set(agent.id, agent);
			bySlug.set(agent.slug, agent);
			if (agent.t3codeThreadId) {
				byThread.set(agent.t3codeThreadId, agent);
			}
		}
		this.activeCache = { entries, byId, bySlug, byThread };
		return this.activeCache;
	}

	private projectIdOf(project: string): number | null {
		return project ? this.projects.idByName(project) : null;
	}

	private fromRow(r: Row): PersistentAgent {
		const a = unmarshal(PersistentAgentSchema, str(r.doc));
		a.id = num(r.id);
		a.rank = big(r.rank);
		a.project = str(r.project);
		return a;
	}

	tryGet(id: number): PersistentAgent | null {
		const hit = this.loadActive().byId.get(id);
		if (hit) return clone(PersistentAgentSchema, hit);
		const r = this.sql.first(`${AGENT_SELECT} WHERE a.id = ?`, id);
		return r ? this.fromRow(r) : null;
	}

	get(id: number): PersistentAgent {
		const found = this.tryGet(id);
		if (!found) {
			throw hotbedError(ErrorCode.NotFound, `no persistent agent #${id}`).withSuggestion(
				"hotbed agent ls",
			);
		}
		return found;
	}

	findActiveBySlug(slug: string): PersistentAgent | null {
		const hit = this.loadActive().bySlug.get(slug);
		return hit ? clone(PersistentAgentSchema, hit) : null;
	}

	findAnyBySlug(slug: string): PersistentAgent | null {
		const active = this.findActiveBySlug(slug);
		if (active) return active;
		const r = this.sql.first(
			`${AGENT_SELECT} WHERE a.slug = ? ORDER BY CASE WHEN a.state = ? THEN 0 ELSE 1 END, a.updated_at DESC, a.id DESC LIMIT 1`,
			slug,
			stateName(PersistentAgentState.ACTIVE),
		);
		return r ? this.fromRow(r) : null;
	}

	findActiveByT3CodeThread(threadId: string): PersistentAgent | null {
		if (!threadId) return null;
		const hit = this.loadActive().byThread.get(threadId);
		return hit ? clone(PersistentAgentSchema, hit) : null;
	}

	findAnyByT3CodeThread(threadId: string): PersistentAgent | null {
		if (!threadId) return null;
		const active = this.findActiveByT3CodeThread(threadId);
		if (active) return active;
		const r = this.sql.first(
			`${AGENT_SELECT} WHERE a.t3code_thread_id = ? ORDER BY CASE WHEN a.state = ? THEN 0 ELSE 1 END, a.updated_at DESC, a.id DESC LIMIT 1`,
			threadId,
			stateName(PersistentAgentState.ACTIVE),
		);
		return r ? this.fromRow(r) : null;
	}

	create(opts: {
		slug: string;
		name: string;
		description: string;
		avatarSeed: string;
		project: string;
		t3codeThreadId: string;
		t3codeThreadUrl: string;
		sessionId: string;
		by: Stamp;
	}): PersistentAgent {
		return this.sql.tx(() => {
			const pid = this.projectIdOf(opts.project);
			const top = topRank(this.sql, this.ranked);
			const item = create(PersistentAgentSchema, {
				slug: opts.slug,
				name: opts.name,
				description: opts.description,
				avatarSeed: opts.avatarSeed,
				project: opts.project,
				t3codeThreadId: opts.t3codeThreadId,
				t3codeThreadUrl: opts.t3codeThreadUrl,
				sessionId: opts.sessionId,
				state: PersistentAgentState.ACTIVE,
				rank: BigInt(top - 1),
				revision: 1n,
				created: opts.by,
				updatedAt: opts.by.at,
			});

			const existingSlug = this.findActiveBySlug(opts.slug);
			if (existingSlug) {
				throw hotbedError(
					ErrorCode.Conflict,
					`active persistent agent #${existingSlug.id} already uses slug "${opts.slug}"`,
				).withSuggestion(
					`pick a different --slug, or edit it with: hotbed agent edit ${existingSlug.slug}`,
				);
			}
			if (opts.t3codeThreadId) {
				const existingThread = this.findActiveByT3CodeThread(opts.t3codeThreadId);
				if (existingThread) {
					throw hotbedError(
						ErrorCode.Conflict,
						`T3 Code thread ${opts.t3codeThreadId} is already persistent agent #${existingThread.id} (${existingThread.slug})`,
					).withSuggestion(`edit it with: hotbed agent edit ${existingThread.slug}`);
				}
			}

			item.id = this.sql.insert(
				`INSERT INTO persistent_agents
				 (project_id, slug, name, description, avatar_seed, t3code_thread_id, t3code_thread_url, session_id, state, rank, created_at, updated_at, search_text, doc)
				 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '')`,
				pid,
				item.slug,
				item.name,
				item.description,
				item.avatarSeed,
				item.t3codeThreadId,
				item.t3codeThreadUrl,
				item.sessionId,
				stateName(item.state),
				item.rank,
				opts.by.at,
				opts.by.at,
				agentSearchText(item),
			);

			const doc = marshal(PersistentAgentSchema, item);
			this.sql.exec("UPDATE persistent_agents SET doc = ? WHERE id = ?", doc, item.id);
			appendAuditChange(this.sql, TRAIL, item.id, "created", opts.by, doc);
			this.activeCache = null;
			return item;
		});
	}

	private changeTx(
		id: number,
		what: string,
		by: Stamp,
		edit: (a: PersistentAgent) => void,
	): PersistentAgent {
		const a = this.get(id);
		edit(a);
		a.revision += 1n;
		a.updatedAt = by.at;
		const pid = this.projectIdOf(a.project);

		if (a.state === PersistentAgentState.ACTIVE) {
			const conflictSlug = this.findActiveBySlug(a.slug);
			if (conflictSlug && conflictSlug.id !== a.id) {
				throw hotbedError(
					ErrorCode.Conflict,
					`active persistent agent #${conflictSlug.id} already uses slug "${a.slug}"`,
				).withSuggestion("pick a different --slug");
			}
			if (a.t3codeThreadId) {
				const conflictThread = this.findActiveByT3CodeThread(a.t3codeThreadId);
				if (conflictThread && conflictThread.id !== a.id) {
					throw hotbedError(
						ErrorCode.Conflict,
						`T3 Code thread ${a.t3codeThreadId} is already bound to active persistent agent #${conflictThread.id} (${conflictThread.slug})`,
					).withSuggestion(`archive #${conflictThread.id} first or choose a different thread`);
				}
			}
		}

		const stored = clone(PersistentAgentSchema, a);
		stored.history = [];
		stored.reminder = undefined;
		const doc = marshal(PersistentAgentSchema, stored);
		this.sql.exec(
			`UPDATE persistent_agents
			 SET project_id = ?, slug = ?, name = ?, description = ?, avatar_seed = ?,
			     t3code_thread_id = ?, t3code_thread_url = ?, session_id = ?, state = ?,
			     rank = ?, updated_at = ?, search_text = ?, doc = ?
			 WHERE id = ?`,
			pid,
			stored.slug,
			stored.name,
			stored.description,
			stored.avatarSeed,
			stored.t3codeThreadId,
			stored.t3codeThreadUrl,
			stored.sessionId,
			stateName(stored.state),
			stored.rank,
			stored.updatedAt,
			agentSearchText(stored),
			doc,
			a.id,
		);
		appendAuditChange(this.sql, TRAIL, a.id, what, by, doc);
		this.activeCache = null;
		this.onAgentChanged?.();
		return stored;
	}

	change(id: number, what: string, by: Stamp, edit: (a: PersistentAgent) => void): PersistentAgent {
		return this.sql.tx(() => this.changeTx(id, what, by, edit));
	}

	topActiveRank(): bigint {
		return BigInt(topRank(this.sql, this.ranked) - 1);
	}

	move(
		id: number,
		place: { before?: number; first?: boolean },
		by: Stamp,
		check: (a: PersistentAgent, before: PersistentAgent | null) => void,
	): PersistentAgent {
		return moveRankedItem(this.sql, this.ranked, id, place, by, check);
	}

	delete(id: number, check: (a: PersistentAgent) => void): PersistentAgent {
		return this.sql.tx(() => {
			const a = this.get(id);
			check(a);
			// Clean up agent-scoped memories and their audit trail before deleting the agent.
			this.sql.exec(
				"DELETE FROM memory_changes WHERE memory_id IN (SELECT id FROM memories WHERE agent_id = ?)",
				id,
			);
			this.sql.exec("DELETE FROM memories WHERE agent_id = ?", id);
			this.onAgentChanged?.();
			this.sql.exec("DELETE FROM persistent_agents WHERE id = ?", id);
			this.activeCache = null;
			return a;
		});
	}

	history(id: number): AgentChange[] {
		return auditChanges(this.sql, TRAIL, id).map((c) =>
			create(AgentChangeSchema, {
				seq: c.seq,
				what: c.what,
				by: c.by,
				agent: unmarshal(PersistentAgentSchema, c.doc),
			}),
		);
	}

	list(opts: {
		states?: PersistentAgentState[];
		project?: string;
		query?: string;
		order?: PersistentAgentOrder;
		limit?: number;
	}): { agents: PersistentAgent[]; total: number } {
		const states =
			opts.states && opts.states.length > 0 ? opts.states : [PersistentAgentState.ACTIVE];
		const where: string[] = [];
		const bindings: unknown[] = [];

		const ph = states.map(() => "?").join(",");
		where.push(`a.state IN (${ph})`);
		for (const s of states) bindings.push(stateName(s));

		if (opts.project) {
			const pid = this.projects.idByName(opts.project);
			where.push("a.project_id = ?");
			bindings.push(pid);
		}
		if (opts.query?.trim()) {
			// Use instr() rather than LIKE to avoid SQLite's 50-byte
			// SQLITE_MAX_LIKE_PATTERN_LENGTH limit on long queries (#17114).
			where.push("instr(a.search_text, ?) > 0");
			bindings.push(opts.query.trim().toLowerCase());
		}

		const orderBy = (() => {
			switch (opts.order) {
				case PersistentAgentOrder.NAME:
					return "LOWER(a.name) ASC, a.id ASC";
				case PersistentAgentOrder.NEWEST:
					return "a.created_at DESC, a.id DESC";
				case PersistentAgentOrder.OLDEST:
					return "a.created_at ASC, a.id ASC";
				case PersistentAgentOrder.UPDATED:
					return "a.updated_at DESC, a.id DESC";
				case PersistentAgentOrder.RANK:
				default:
					return "CASE WHEN a.state = 'PERSISTENT_AGENT_STATE_ACTIVE' THEN 0 ELSE 1 END, a.rank ASC, a.id ASC";
			}
		})();

		const whereSql = where.length > 0 ? `WHERE ${where.join(" AND ")}` : "";
		const cap = opts.limit && opts.limit > 0 ? Math.floor(opts.limit) : 0;
		const limitSql = cap > 0 ? `LIMIT ${cap}` : "";
		const rows = this.sql.rows(
			`${AGENT_SELECT} ${whereSql} ORDER BY ${orderBy} ${limitSql}`,
			...bindings,
		);
		const total =
			cap > 0 && rows.length >= cap
				? num(
						this.sql.first(`SELECT COUNT(*) AS n FROM persistent_agents a ${whereSql}`, ...bindings)
							?.n ?? 0,
					)
				: rows.length;
		return { agents: rows.map((r) => this.fromRow(r)), total };
	}

	briefing(currentT3CodeThreadId = ""): AgentBriefing {
		const { entries: activeEntries } = this.loadActive();
		let self: AgentIndexEntry | undefined;
		const others: AgentIndexEntry[] = [];
		let bytes = 0;
		let omitted = 0;

		for (const item of activeEntries) {
			if (currentT3CodeThreadId && item.agent.t3codeThreadId === currentT3CodeThreadId) {
				self = clone(AgentIndexEntrySchema, item.entry);
				continue;
			}
			if (others.length >= AgentStore.BRIEFING_MAX_COUNT) {
				omitted++;
				continue;
			}
			if (others.length > 0 && bytes + item.bytes > AgentStore.BRIEFING_MAX_BYTES) {
				omitted++;
				continue;
			}
			others.push(clone(AgentIndexEntrySchema, item.entry));
			bytes += item.bytes;
		}

		return create(AgentBriefingSchema, {
			self,
			entries: others,
			omitted,
			totalActive: activeEntries.length,
		});
	}

	addMessage(opts: {
		agentId: number;
		targetT3codeThreadId: string;
		senderSession: string;
		senderT3codeThreadId: string;
		senderLogin: string;
		senderProject: string;
		body: string;
		createdAt: bigint;
	}): PersistentAgentMessage {
		return this.sql.tx(() => {
			const msg = create(PersistentAgentMessageSchema, {
				agentId: opts.agentId,
				targetT3codeThreadId: opts.targetT3codeThreadId,
				senderSession: opts.senderSession,
				senderT3codeThreadId: opts.senderT3codeThreadId,
				senderLogin: opts.senderLogin,
				senderProject: opts.senderProject,
				body: opts.body,
				createdAt: opts.createdAt,
			});
			msg.id = this.sql.insert(
				`INSERT INTO agent_messages
				 (agent_id, target_t3code_thread_id, sender_session, sender_t3code_thread_id, sender_login, body, created_at, doc)
				 VALUES (?, ?, ?, ?, ?, ?, ?, '')`,
				opts.agentId,
				opts.targetT3codeThreadId,
				opts.senderSession,
				opts.senderT3codeThreadId,
				opts.senderLogin,
				opts.body,
				opts.createdAt,
			);
			const doc = marshal(PersistentAgentMessageSchema, msg);
			this.sql.exec("UPDATE agent_messages SET doc = ? WHERE id = ?", doc, msg.id);

			// Keep only the newest MAX_MESSAGES_PER_AGENT rows per agent.
			this.sql.exec(
				`DELETE FROM agent_messages
				 WHERE agent_id = ? AND id NOT IN (
				   SELECT id FROM agent_messages WHERE agent_id = ? ORDER BY id DESC LIMIT ?
				 )`,
				opts.agentId,
				opts.agentId,
				MAX_MESSAGES_PER_AGENT,
			);
			return msg;
		});
	}

	listMessages(agentId: number, limit = 50): PersistentAgentMessage[] {
		const capped = Math.max(1, Math.min(MAX_MESSAGES_PER_AGENT, Math.floor(limit) || 50));
		const rows = this.sql.rows(
			"SELECT id, doc FROM agent_messages WHERE agent_id = ? ORDER BY id DESC LIMIT ?",
			agentId,
			capped,
		);
		return rows.map((r) => {
			const m = unmarshal(PersistentAgentMessageSchema, str(r.doc));
			m.id = num(r.id);
			return m;
		});
	}

	/** Recent messages targeting active T3-linked persistent agents for bridge reconnect snapshot. */
	recentMessagesForBridge(sinceMs: number, limit = 50): AgentMessageBridgeNotice[] {
		const rows = this.sql.rows(
			`SELECT m.id, m.doc, a.slug, a.name
			 FROM agent_messages m
			 INNER JOIN persistent_agents a ON a.id = m.agent_id
			 WHERE a.state = ?
			   AND m.target_t3code_thread_id != ''
			   AND m.created_at >= ?
			 ORDER BY m.id ASC
			 LIMIT ?`,
			stateName(PersistentAgentState.ACTIVE),
			sinceMs,
			limit,
		);
		return rows.map((r) => {
			const msg = unmarshal(PersistentAgentMessageSchema, str(r.doc));
			msg.id = num(r.id);
			return create(AgentMessageBridgeNoticeSchema, {
				message: msg,
				agentSlug: str(r.slug),
				agentName: str(r.name),
			});
		});
	}
}
