import {
	MemoryBriefingSchema,
	MemoryBudgetSchema,
	MemoryChangeSchema,
	MemoryIndexEntrySchema,
	MemoryOrder,
	MemorySchema,
	MemoryScope,
	MemoryState,
	MemoryStateSchema,
	StampSchema,
	type Memory,
	type MemoryBriefing,
	type MemoryBudget,
	type MemoryChange,
	type MemoryContent,
	type MemoryIndexEntry,
	type MemoryProvenance,
	type Stamp,
} from "../gen/hotbed/v1/hotbed_pb.ts";
import { enumName } from "../enums.ts";
import { big, num, str } from "../sql-values.ts";
import { ErrorCode, hotbedError } from "../errors.ts";
import { create, clone } from "@bufbuild/protobuf";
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
import { whenFilesMatchProject } from "../memory-filter.ts";
import type { ProjectStore } from "./projects.ts";

const stateName = (s: MemoryState): string => enumName(MemoryStateSchema, s);

const TRAIL = { table: "memory_changes", key: "memory_id" };

const MEMORY_SELECT = `SELECT m.id, m.rank, COALESCE(p.name, '') AS project, COALESCE(m.agent_id, 0) AS agent_id, COALESCE(a.slug, '') AS agent_slug, m.doc
	 FROM memories m
	 LEFT JOIN projects p ON p.id = m.project_id
	 LEFT JOIN persistent_agents a ON a.id = m.agent_id`;

export function agentScopeKey(agentId: number): string {
	return `agent:${agentId}`;
}

function scopeKeyOf(m: { scope: MemoryScope; project: string; agentId: number }): string {
	if (m.scope === MemoryScope.PROJECT) return m.project;
	if (m.scope === MemoryScope.AGENT && m.agentId > 0) return agentScopeKey(m.agentId);
	return "";
}

function scopeLabelOf(m: {
	scope: MemoryScope;
	project: string;
	agentId: number;
	agentSlug?: string;
}): string {
	if (m.scope === MemoryScope.AGENT) return `agent ${m.agentSlug || `#${m.agentId}`}`;
	if (m.scope === MemoryScope.PROJECT && m.project) return `project ${m.project}`;
	return "global";
}

function memorySearchText(c?: MemoryContent): string {
	if (!c) return "";
	return [c.slug, c.title, c.summary, ...c.tags, ...c.whenFiles, c.body]
		.filter(Boolean)
		.join("\n")
		.toLowerCase();
}

interface StartupIndexResult {
	entries: MemoryIndexEntry[];
	budget: MemoryBudget;
	totalApproved: number;
}

function cloneStartupIndex(src: StartupIndexResult): StartupIndexResult {
	return {
		entries: src.entries.map((e) => clone(MemoryIndexEntrySchema, e)),
		budget: clone(MemoryBudgetSchema, src.budget),
		totalApproved: src.totalApproved,
	};
}

/** Cross-agent memories: hand-ranked, slug-unique per scope, with an audit trail. */
export class MemoryStore {
	private readonly ranked: RankedList<Memory>;
	private pendingCountsCache: {
		total: number;
		global: number;
		byProject: Map<string, number>;
	} | null = null;
	private startupIndexCache = new Map<string, StartupIndexResult>();
	private agentStartupIndexCache = new Map<number, StartupIndexResult>();

	constructor(
		private readonly sql: SqlKernel,
		private readonly projects: ProjectStore,
	) {
		this.sql.onRollback(() => {
			this.invalidateCaches();
		});
		// One ranking across all approved memories, global and per project.
		this.ranked = {
			table: "memories",
			scope: "state = ?",
			scopeArgs: [stateName(MemoryState.APPROVED)],
			get: (id) => this.get(id),
			topOf: () => {
				const r = this.sql.first(
					"SELECT id FROM memories WHERE state = ? ORDER BY rank ASC, id ASC LIMIT 1",
					stateName(MemoryState.APPROVED),
				);
				return r ? num(r.id) : undefined;
			},
			change: (id, what, by, edit) => this.changeTx(id, what, by, edit),
		};
	}

	private projectIdOf(m: { scope: MemoryScope; project: string }): number | null {
		return m.scope === MemoryScope.PROJECT ? this.projects.idByName(m.project) : null;
	}

	private agentIdOf(m: { scope: MemoryScope; agentId: number }): number | null {
		return m.scope === MemoryScope.AGENT && m.agentId > 0 ? m.agentId : null;
	}

	// Every session start lists these summaries, so they bound what memory
	// costs each session's context.
	static readonly BRIEFING_MAX_COUNT = 40;
	static readonly BRIEFING_MAX_BYTES = 8192;
	// Agent-scoped memories are private to one persistent agent (costing other
	// sessions nothing), so each persistent agent gets its own generous budget.
	static readonly AGENT_BRIEFING_MAX_COUNT = 80;
	static readonly AGENT_BRIEFING_MAX_BYTES = 16384;

	propose(opts: {
		scope: MemoryScope;
		project: string;
		agentId?: number;
		agentSlug?: string;
		repo: string;
		content: MemoryContent;
		supersedesIds: number[];
		provenance?: MemoryProvenance;
		by: Stamp;
	}): Memory {
		return this.sql.tx(() => {
			const agentId = opts.scope === MemoryScope.AGENT ? (opts.agentId ?? 0) : 0;
			const agentSlug = opts.scope === MemoryScope.AGENT ? (opts.agentSlug ?? "") : "";
			const pid = this.projectIdOf(opts);
			const aid = this.agentIdOf({ scope: opts.scope, agentId });
			const scopeKey = scopeKeyOf({ scope: opts.scope, project: opts.project, agentId });
			const top = topRank(this.sql, this.ranked);
			const item = create(MemorySchema, {
				scope: opts.scope,
				project: opts.scope === MemoryScope.PROJECT ? opts.project : "",
				agentId,
				agentSlug,
				repo: opts.repo,
				content: opts.content,
				state: MemoryState.APPROVED,
				rank: BigInt(top - 1),
				supersedesIds: opts.supersedesIds,
				provenance: opts.provenance,
				proposed: opts.by,
				decided: opts.by,
				updatedAt: opts.by.at,
			});

			// Validate supersedes targets exist and are APPROVED.
			const supersededTargets: Memory[] = [];
			for (const tid of opts.supersedesIds) {
				const target = this.get(tid);
				if (target.state !== MemoryState.APPROVED) {
					throw hotbedError(
						ErrorCode.Conflict,
						`cannot supersede memory #${tid}: it is not approved`,
					).withSuggestion(`hotbed memory show ${tid}`);
				}
				supersededTargets.push(target);
			}

			// Guard against duplicate active slugs unless that memory is being superseded.
			const existingSlug = this.findApprovedByScopeSlug(scopeKey, opts.content.slug);
			if (existingSlug && !opts.supersedesIds.includes(existingSlug.id)) {
				const where = scopeLabelOf(item);
				throw hotbedError(
					ErrorCode.Conflict,
					`an approved memory #${existingSlug.id} already uses slug "${opts.content.slug}" in ${where}`,
				).withSuggestion(
					`pass --supersede ${existingSlug.id} to update it, or pick a different --slug`,
				);
			}

			// Insert initially in PROPOSED state so we obtain item.id before freeing
			// superseded targets' slugs in the unique approved-slug index.
			item.id = this.sql.insert(
				`INSERT INTO memories (project_id, agent_id, scope_key, repo, slug, state, rank, proposed_by, proposed_at, updated_at, search_text, doc)
				 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '')`,
				pid,
				aid,
				scopeKey,
				opts.repo,
				opts.content.slug,
				stateName(MemoryState.PROPOSED),
				item.rank,
				opts.by.session,
				opts.by.at,
				opts.by.at,
				memorySearchText(opts.content),
			);

			if (supersededTargets.length > 0) {
				let minRank = supersededTargets[0].rank;
				for (const t of supersededTargets) {
					if (t.rank < minRank) minRank = t.rank;
					t.state = MemoryState.SUPERSEDED;
					t.supersededBy = item.id;
					t.updatedAt = opts.by.at;
					const tpid = this.projectIdOf(t);
					const taid = this.agentIdOf(t);
					this.saveRow(t, tpid, taid, "superseded", opts.by);
				}
				item.rank = minRank;
			}
			this.saveRow(item, pid, aid, "created", opts.by);
			return item;
		});
	}

	/**
	 * Auto-approves any legacy MEMORY_STATE_PROPOSED rows left from before
	 * memories became automatically approved on creation. Idempotent and fast
	 * when no proposed rows exist.
	 */
	autoApproveLegacyProposed(): number {
		const rows = this.sql
			.exec(
				`${MEMORY_SELECT}
				 WHERE m.state = ?
				 ORDER BY m.id ASC`,
				stateName(MemoryState.PROPOSED),
			)
			.toArray();
		if (rows.length === 0) return 0;

		return this.sql.tx(() => {
			let approved = 0;
			for (const r of rows) {
				const item = this.decodeRow(r);
				const scopeKey = scopeKeyOf(item);
				const pid = this.projectIdOf(item);
				const aid = this.agentIdOf(item);
				const by =
					item.proposed ??
					create(StampSchema, {
						at: item.updatedAt || BigInt(Date.now()),
					});

				// Supersede any targets that are still active.
				let minRank: bigint | null = null;
				for (const tid of item.supersedesIds) {
					if (tid === item.id) continue;
					let target: Memory | null = null;
					try {
						target = this.get(tid);
					} catch {
						continue;
					}
					if (target.state !== MemoryState.APPROVED) continue;
					if (minRank === null || target.rank < minRank) minRank = target.rank;
					target.state = MemoryState.SUPERSEDED;
					target.supersededBy = item.id;
					target.updatedAt = by.at;
					const tpid = this.projectIdOf(target);
					const taid = this.agentIdOf(target);
					this.saveRow(target, tpid, taid, "superseded", by);
				}
				if (minRank !== null) {
					item.rank = minRank;
				}

				// Disambiguate slug if another active memory already holds it.
				if (item.content) {
					const conflict = this.findApprovedByScopeSlug(scopeKey, item.content.slug);
					if (conflict && conflict.id !== item.id) {
						const suffix = `-${item.id}`;
						const base = item.content.slug
							.slice(0, Math.max(1, 64 - suffix.length))
							.replace(/-+$/, "");
						item.content.slug = `${base}${suffix}`;
					}
				}

				item.state = MemoryState.APPROVED;
				item.decided = by;
				item.updatedAt = by.at;
				this.saveRow(item, pid, aid, "approved", by);
				approved++;
			}
			return approved;
		});
	}

	get(id: number): Memory {
		const rows = this.sql
			.exec(
				`${MEMORY_SELECT}
				 WHERE m.id = ?`,
				id,
			)
			.toArray();
		if (rows.length === 0) {
			throw hotbedError(ErrorCode.NotFound, `no memory #${id}`).withSuggestion("hotbed memory ls");
		}
		return this.decodeRow(rows[0]);
	}

	findApprovedByScopeSlug(scopeKey: string, slug: string): Memory | null {
		const rows = this.sql
			.exec(
				`${MEMORY_SELECT}
				 WHERE m.scope_key = ? AND m.slug = ? AND m.state = ?
				 LIMIT 1`,
				scopeKey,
				slug,
				stateName(MemoryState.APPROVED),
			)
			.toArray();
		if (rows.length === 0) return null;
		return this.decodeRow(rows[0]);
	}

	findApprovedBySlugAnyScope(slug: string): Memory[] {
		return this.sql
			.exec(
				`${MEMORY_SELECT}
				 WHERE m.slug = ? AND m.state = ?
				 ORDER BY m.scope_key, m.id`,
				slug,
				stateName(MemoryState.APPROVED),
			)
			.toArray()
			.map((r) => this.decodeRow(r));
	}

	history(id: number): MemoryChange[] {
		return auditChanges(this.sql, TRAIL, id).map((c) =>
			create(MemoryChangeSchema, {
				seq: c.seq,
				what: c.what,
				by: c.by,
				memory: unmarshal(MemorySchema, c.doc),
			}),
		);
	}

	list(filter: {
		states: MemoryState[];
		scope: MemoryScope;
		project: string;
		allProjects: boolean;
		agentId?: number;
		selfAgentId?: number;
		tag: string;
		query: string;
		order: MemoryOrder;
		limit: number;
		includeBody?: boolean;
	}): { memories: Memory[]; total: number } {
		if (filter.project) {
			this.projects.get(filter.project);
		}
		const states =
			filter.states.length > 0 ? filter.states.map(stateName) : [stateName(MemoryState.APPROVED)];
		const ph = states.map(() => "?").join(",");

		const clauses: string[] = [`m.state IN (${ph})`];
		const args: unknown[] = [...states];

		if (filter.agentId && filter.agentId > 0) {
			clauses.push("m.agent_id = ?");
			args.push(filter.agentId);
		} else if (filter.scope === MemoryScope.GLOBAL) {
			clauses.push("m.project_id IS NULL AND m.agent_id IS NULL");
		} else if (filter.scope === MemoryScope.PROJECT) {
			if (filter.allProjects) {
				clauses.push("m.project_id IS NOT NULL");
			} else {
				clauses.push("m.scope_key = ?");
				args.push(filter.project);
			}
		} else if (filter.scope === MemoryScope.AGENT) {
			clauses.push("m.agent_id IS NOT NULL");
		} else if (!filter.allProjects) {
			const scopeOr: string[] = ["m.scope_key = ''"];
			if (filter.project) {
				scopeOr.push("m.scope_key = ?");
				args.push(filter.project);
			}
			if (filter.selfAgentId && filter.selfAgentId > 0) {
				scopeOr.push("m.agent_id = ?");
				args.push(filter.selfAgentId);
			}
			clauses.push(`(${scopeOr.join(" OR ")})`);
		}

		const q = filter.query.trim().toLowerCase();
		if (q) {
			clauses.push("instr(m.search_text, ?) > 0");
			args.push(q);
		}

		const whereSql = clauses.join(" AND ");
		const isProposalOnly = filter.states.length === 1 && filter.states[0] === MemoryState.PROPOSED;
		const effectiveOrder =
			filter.order !== MemoryOrder.UNSPECIFIED
				? filter.order
				: isProposalOnly
					? MemoryOrder.NEWEST
					: MemoryOrder.RANK;

		const orderBy =
			effectiveOrder === MemoryOrder.NEWEST
				? "m.proposed_at DESC, m.id DESC"
				: effectiveOrder === MemoryOrder.OLDEST
					? "m.proposed_at ASC, m.id ASC"
					: effectiveOrder === MemoryOrder.UPDATED
						? "m.updated_at DESC, m.id DESC"
						: effectiveOrder === MemoryOrder.SLUG
							? "m.slug ASC, m.id ASC"
							: "m.rank ASC, m.updated_at DESC, m.id DESC";

		const rows = this.sql
			.exec(
				`${MEMORY_SELECT}
				 WHERE ${whereSql}
				 ORDER BY ${orderBy}`,
				...args,
			)
			.toArray();

		const tag = filter.tag.trim().toLowerCase();
		const matched: Memory[] = [];
		for (const r of rows) {
			const m = this.decodeRow(r);
			if (tag && !(m.content?.tags ?? []).includes(tag)) continue;
			if (!filter.includeBody && m.content) {
				m.content.body = "";
			}
			matched.push(m);
		}
		const total = matched.length;
		const memories = filter.limit > 0 ? matched.slice(0, filter.limit) : matched;
		return { memories, total };
	}

	private packStartupRows(
		approvedRows: Row[],
		maxCount: number,
		maxBytes: number,
		filter?: (m: Memory) => boolean,
	): {
		entries: MemoryIndexEntry[];
		budget: MemoryBudget;
		totalApproved: number;
	} {
		const entries: MemoryIndexEntry[] = [];
		const budget = create(MemoryBudgetSchema, {
			maxCount,
			maxBytes,
		});
		const enc = new TextEncoder();
		let totalApproved = 0;

		for (const r of approvedRows) {
			const m = this.decodeRow(r);
			const c = m.content;
			if (!c) continue;
			if (filter && !filter(m)) continue;
			totalApproved++;
			const entryBytes = enc.encode(`${c.slug}: ${c.summary}`).byteLength;
			if (
				budget.count >= budget.maxCount ||
				(budget.count > 0 && budget.bytes + entryBytes > budget.maxBytes)
			) {
				budget.omitted++;
				continue;
			}
			entries.push(
				create(MemoryIndexEntrySchema, {
					id: m.id,
					slug: c.slug,
					scope: m.scope,
					project: m.project,
					agentId: m.agentId,
					agentSlug: m.agentSlug,
					repo: m.repo,
					summary: c.summary,
					revision: m.revision,
					updatedAt: m.updatedAt,
				}),
			);
			budget.count++;
			budget.bytes += entryBytes;
		}

		return { entries, budget, totalApproved };
	}

	/**
	 * The startup index for `project` (global + that project): the summaries a
	 * session start lists under the count/byte caps, how many it omits, and
	 * the budget those add up to. The one place the caps are applied, so the
	 * briefing and the cockpit's budget bar cannot disagree.
	 */
	private startupIndex(project: string): StartupIndexResult {
		const cached = this.startupIndexCache.get(project);
		if (cached) return cloneStartupIndex(cached);
		const approvedRows = this.sql
			.exec(
				`${MEMORY_SELECT}
				 WHERE m.state = ? AND (m.scope_key = '' OR m.scope_key = ?)
				 ORDER BY m.rank ASC, m.updated_at DESC, m.id DESC`,
				stateName(MemoryState.APPROVED),
				project,
			)
			.toArray();
		// When evaluating a concrete project, filter memories that carry `when_files`
		// against the project's cached repo fingerprints (0 SQLite reads when warm).
		// When `project === ""` (global-only budget bar), keep all global memories.
		const fps = project ? this.projects.fingerprintsForProject(project) : null;
		const res = this.packStartupRows(
			approvedRows,
			MemoryStore.BRIEFING_MAX_COUNT,
			MemoryStore.BRIEFING_MAX_BYTES,
			fps !== null ? (m) => whenFilesMatchProject(m.content?.whenFiles, fps) : undefined,
		);
		this.startupIndexCache.set(project, res);
		return cloneStartupIndex(res);
	}

	private agentStartupIndex(agentId: number): StartupIndexResult {
		if (agentId <= 0) {
			return {
				entries: [],
				budget: create(MemoryBudgetSchema, {
					maxCount: MemoryStore.AGENT_BRIEFING_MAX_COUNT,
					maxBytes: MemoryStore.AGENT_BRIEFING_MAX_BYTES,
				}),
				totalApproved: 0,
			};
		}
		const cached = this.agentStartupIndexCache.get(agentId);
		if (cached) return cloneStartupIndex(cached);
		const approvedRows = this.sql
			.exec(
				`${MEMORY_SELECT}
				 WHERE m.state = ? AND m.agent_id = ?
				 ORDER BY m.rank ASC, m.updated_at DESC, m.id DESC`,
				stateName(MemoryState.APPROVED),
				agentId,
			)
			.toArray();
		const res = this.packStartupRows(
			approvedRows,
			MemoryStore.AGENT_BRIEFING_MAX_COUNT,
			MemoryStore.AGENT_BRIEFING_MAX_BYTES,
		);
		this.agentStartupIndexCache.set(agentId, res);
		return cloneStartupIndex(res);
	}

	/** What a session start for `project` recalls, within the startup caps. */
	startupBudget(project: string): MemoryBudget {
		return this.startupIndex(project).budget;
	}

	/** What a persistent agent's session start recalls of its own memories. */
	agentStartupBudget(agentId: number): MemoryBudget {
		return this.agentStartupIndex(agentId).budget;
	}

	/** Number of active memories scoped to `agentId`. */
	countApprovedForAgent(agentId: number): number {
		if (agentId <= 0) return 0;
		const cached = this.agentStartupIndexCache.get(agentId);
		if (cached) return cached.totalApproved;
		return num(
			this.sql
				.exec(
					`SELECT COUNT(*) AS cnt FROM memories WHERE state = ? AND agent_id = ?`,
					stateName(MemoryState.APPROVED),
					agentId,
				)
				.one().cnt,
		);
	}

	/**
	 * Returns the MemoryIndexEntry for memoryId if a new session in `project`
	 * would receive it in its startup briefing (within the count/byte caps),
	 * or null if it is not approved, out of scope, or omitted by the startup caps.
	 */
	startupEntryFor(project: string, memoryId: number): MemoryIndexEntry | null {
		const { entries } = this.startupIndex(project);
		return entries.find((e) => e.id === memoryId) ?? null;
	}

	/**
	 * Returns the MemoryIndexEntry for memoryId if persistent agent `agentId`
	 * would receive it in its startup briefing (within agent startup caps).
	 */
	agentStartupEntryFor(agentId: number, memoryId: number): MemoryIndexEntry | null {
		const { entries } = this.agentStartupIndex(agentId);
		return entries.find((e) => e.id === memoryId) ?? null;
	}

	briefing(project: string, agentId = 0): MemoryBriefing {
		const { entries, budget, totalApproved } = this.startupIndex(project);
		const agentIdx = this.agentStartupIndex(agentId);
		const pending = this.pendingCounts();
		const pendingProposals = pending.global + (project ? (pending.byProject.get(project) ?? 0) : 0);

		return create(MemoryBriefingSchema, {
			entries,
			omitted: budget.omitted,
			totalApproved,
			pendingProposals,
			agentEntries: agentIdx.entries,
			agentOmitted: agentIdx.budget.omitted,
			agentTotalApproved: agentIdx.totalApproved,
		});
	}

	/** Invalidates cached briefings and pending counts (e.g. after AgentStore edits/deletes). */
	invalidateCaches(): void {
		this.pendingCountsCache = null;
		this.startupIndexCache.clear();
		this.agentStartupIndexCache.clear();
	}

	/** Alias kept for compatibility with external invalidation callers. */
	invalidateCounts(): void {
		this.invalidateCaches();
	}

	pendingCounts(): { total: number; global: number; byProject: Map<string, number> } {
		if (!this.pendingCountsCache) {
			const rows = this.sql
				.exec(
					`SELECT scope_key, COUNT(*) AS cnt FROM memories WHERE state = ? GROUP BY scope_key`,
					stateName(MemoryState.PROPOSED),
				)
				.toArray();
			let total = 0;
			let global = 0;
			const byProject = new Map<string, number>();
			for (const r of rows) {
				const sk = str(r.scope_key);
				const cnt = num(r.cnt);
				total += cnt;
				if (sk === "") global += cnt;
				else byProject.set(sk, cnt);
			}
			this.pendingCountsCache = { total, global, byProject };
		}
		return {
			total: this.pendingCountsCache.total,
			global: this.pendingCountsCache.global,
			byProject: new Map(this.pendingCountsCache.byProject),
		};
	}

	change(id: number, what: string, by: Stamp, edit: (m: Memory) => string | void): Memory {
		return this.sql.tx(() => this.changeTx(id, what, by, edit));
	}

	delete(id: number, check: (m: Memory) => void): Memory {
		return this.sql.tx(() => {
			const item = this.get(id);
			check(item);
			this.sql.exec("DELETE FROM memory_changes WHERE memory_id = ?", id);
			this.sql.exec("DELETE FROM memories WHERE id = ?", id);
			this.invalidateCaches();
			return item;
		});
	}

	move(
		id: number,
		place: { before?: number; first?: boolean },
		by: Stamp,
		check: (m: Memory, before: Memory | null) => void,
	): Memory {
		return moveRankedItem(this.sql, this.ranked, id, place, by, check);
	}

	private changeTx(
		id: number,
		what: string,
		by: Stamp,
		edit: (m: Memory) => string | void,
	): Memory {
		const item = this.get(id);
		const label = edit(item) || what;
		const scopeKey = scopeKeyOf(item);
		const pid = this.projectIdOf(item);
		const aid = this.agentIdOf(item);
		if (item.state === MemoryState.APPROVED) {
			const slug = item.content?.slug ?? "";
			const conflict = this.findApprovedByScopeSlug(scopeKey, slug);
			if (conflict && conflict.id !== item.id) {
				const where = scopeLabelOf(item);
				throw hotbedError(
					ErrorCode.Conflict,
					`an approved memory #${conflict.id} already uses slug "${slug}" in ${where}`,
				).withSuggestion(`pick a different slug or remove/archive #${conflict.id} first`);
			}
		}
		if (label !== "moved") item.updatedAt = by.at;
		this.saveRow(item, pid, aid, label, by);
		return item;
	}

	private saveRow(
		item: Memory,
		pid: number | null,
		aid: number | null,
		what: string,
		by: Stamp,
	): void {
		item.revision += 1n;
		const scopeKey = scopeKeyOf(item);
		const stored = clone(MemorySchema, item);
		stored.rank = 0n;
		stored.history = [];
		stored.project = "";
		stored.agentSlug = "";
		stored.reminder = undefined;
		stored.cockpitUrl = "";
		this.sql.exec(
			`UPDATE memories
			 SET project_id = ?, agent_id = ?, scope_key = ?, repo = ?, slug = ?, state = ?, rank = ?, updated_at = ?, search_text = ?, doc = ?
			 WHERE id = ?`,
			pid,
			aid,
			scopeKey,
			item.repo,
			item.content?.slug ?? "",
			stateName(item.state),
			item.rank,
			item.updatedAt,
			memorySearchText(item.content),
			marshal(MemorySchema, stored),
			item.id,
		);
		this.invalidateCaches();
		stored.rank = item.rank;
		stored.project = item.project;
		stored.agentSlug = item.agentSlug;
		appendAuditChange(this.sql, TRAIL, item.id, what, by, marshal(MemorySchema, stored));
	}

	private decodeRow(r: Row): Memory {
		const m = unmarshal(MemorySchema, str(r.doc));
		m.id = num(r.id);
		m.rank = big(r.rank);
		m.project = str(r.project);
		m.agentId = num(r.agent_id);
		m.agentSlug = str(r.agent_slug);
		return m;
	}
}
