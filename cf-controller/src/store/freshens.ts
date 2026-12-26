import { clone } from "@bufbuild/protobuf";
import {
	BaseFreshenSchema,
	FreshenStateSchema,
	type Base,
	type BaseFreshen,
	type Command,
} from "../gen/hotbed/v1/hotbed_pb.ts";
import { enumName } from "../enums.ts";
import { str } from "../sql-values.ts";
import {
	freshenIdForBase,
	isNonFreshenBaseEvent,
	isSyntheticWarmBaseFreshen,
	mergeBaseIntoFreshen,
	mergeCommandIntoFreshen,
} from "../freshens.ts";
import { KEEP_HISTORY_MS } from "./commands.ts";
import { marshal, unmarshal, type SqlKernel } from "./kernel.ts";

const MAX_FRESHEN_ID_CACHE = 512;

/** base_freshens: each freshen of a project base, merged from the base and command events that report it. */
export class FreshenStore {
	private readonly byIdCache = new Map<string, { doc: string; freshen: BaseFreshen } | null>();
	private listCache: { sinceMs: number; items: BaseFreshen[] } | null = null;

	constructor(private readonly sql: SqlKernel) {
		this.sql.onRollback(() => {
			this.byIdCache.clear();
			this.listCache = null;
		});
	}

	private putByIdCache(id: string, entry: { doc: string; freshen: BaseFreshen } | null): void {
		if (!this.byIdCache.has(id) && this.byIdCache.size >= MAX_FRESHEN_ID_CACHE) {
			const oldest = this.byIdCache.keys().next().value;
			if (oldest !== undefined) this.byIdCache.delete(oldest);
		}
		this.byIdCache.set(id, entry);
	}

	private save(f: BaseFreshen): void {
		const doc = marshal(BaseFreshenSchema, f);
		const prev = this.byIdCache.get(f.id);
		if (prev && prev.doc === doc) {
			return;
		}
		this.sql.exec(
			`INSERT INTO base_freshens (id, node_id, base_id, project, runtime, state, cold, created_at, started_at, ended_at, doc)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			 ON CONFLICT (id) DO UPDATE SET
			   node_id = excluded.node_id,
			   base_id = excluded.base_id,
			   project = excluded.project,
			   runtime = excluded.runtime,
			   state = excluded.state,
			   cold = excluded.cold,
			   created_at = CASE WHEN base_freshens.created_at > 0 AND base_freshens.created_at < excluded.created_at THEN base_freshens.created_at ELSE excluded.created_at END,
			   started_at = COALESCE(excluded.started_at, base_freshens.started_at),
			   ended_at = COALESCE(excluded.ended_at, base_freshens.ended_at),
			   doc = excluded.doc`,
			f.id,
			f.nodeId,
			f.baseId,
			f.project,
			f.runtime || "",
			enumName(FreshenStateSchema, f.state),
			f.cold ? 1 : 0,
			f.createdAt,
			f.startedAt !== undefined ? Number(f.startedAt) : null,
			f.endedAt !== undefined ? Number(f.endedAt) : null,
			doc,
		);
		this.putByIdCache(f.id, { doc, freshen: clone(BaseFreshenSchema, f) });
		this.listCache = null;
	}

	upsertFromBase(
		nodeId: string,
		b: Base,
		what: string,
		detail: string,
		eventAtMs: number,
		nodeHost = "",
	): void {
		const id = freshenIdForBase(nodeId, b);
		const existing = this.get(id);
		if (!existing && isNonFreshenBaseEvent(b, what)) {
			return;
		}
		const merged = mergeBaseIntoFreshen(existing, nodeId, b, what, detail, eventAtMs, nodeHost);
		this.save(merged);
	}

	upsertFromCommand(
		nodeId: string,
		c: Command,
		what: string,
		detail: string,
		eventAtMs: number,
		nodeHost = "",
	): void {
		const existing = this.get(c.id);
		const merged = mergeCommandIntoFreshen(existing, nodeId, c, what, detail, eventAtMs, nodeHost);
		this.save(merged);
	}

	get(id: string): BaseFreshen | null {
		const cached = this.byIdCache.get(id);
		if (cached !== undefined) {
			return cached ? clone(BaseFreshenSchema, cached.freshen) : null;
		}
		const row = this.sql.first("SELECT doc FROM base_freshens WHERE id = ?", id);
		if (!row) {
			this.putByIdCache(id, null);
			return null;
		}
		const doc = str(row.doc);
		const freshen = unmarshal(BaseFreshenSchema, doc);
		this.putByIdCache(id, { doc, freshen });
		return clone(BaseFreshenSchema, freshen);
	}

	/** The freshens that built this base, on any node, newest first. */
	ofBase(baseId: string): BaseFreshen[] {
		const out: BaseFreshen[] = [];
		for (const r of this.sql.exec(
			"SELECT doc FROM base_freshens WHERE base_id = ? ORDER BY created_at DESC",
			baseId,
		)) {
			const f = unmarshal(BaseFreshenSchema, str(r.doc));
			if (!isSyntheticWarmBaseFreshen(f)) out.push(f);
		}
		return out;
	}

	/**
	 * Read-only view of cached freshens since `sinceMs`; callers MUST NOT mutate
	 * returned elements (used by `withLiveState`, which clones every output item).
	 */
	listReadonly(sinceMs: number): readonly BaseFreshen[] {
		const effectiveSince = sinceMs > 0 ? sinceMs : 0;
		if (this.listCache !== null && effectiveSince >= this.listCache.sinceMs) {
			if (effectiveSince === this.listCache.sinceMs) {
				return this.listCache.items;
			}
			return this.listCache.items.filter(
				(f) =>
					f.endedAt === undefined ||
					Number(f.createdAt) >= effectiveSince ||
					Number(f.endedAt) >= effectiveSince,
			);
		}
		const cursor =
			effectiveSince > 0
				? this.sql.exec(
						`SELECT doc FROM (
						   SELECT created_at, doc FROM base_freshens INDEXED BY base_freshens_ended
						   WHERE ended_at IS NULL
						   UNION ALL
						   SELECT created_at, doc FROM base_freshens INDEXED BY base_freshens_ended
						   WHERE ended_at >= ?
						   UNION ALL
						   SELECT created_at, doc FROM base_freshens INDEXED BY base_freshens_created
						   WHERE created_at >= ? AND ended_at IS NOT NULL AND ended_at < ?
						 )
						 ORDER BY created_at DESC`,
						effectiveSince,
						effectiveSince,
						effectiveSince,
					)
				: this.sql.exec("SELECT doc FROM base_freshens ORDER BY created_at DESC");
		const items: BaseFreshen[] = [];
		for (const r of cursor) {
			const f = unmarshal(BaseFreshenSchema, str(r.doc));
			if (!isSyntheticWarmBaseFreshen(f)) {
				items.push(f);
			}
		}
		// Only cache bounded time windows so an occasional `--since all` query
		// does not pin 30 days of freshen rows in ControllerDO isolate RAM.
		if (effectiveSince > 0) {
			this.listCache = { sinceMs: effectiveSince, items };
		}
		return items;
	}

	list(sinceMs: number): BaseFreshen[] {
		return this.listReadonly(sinceMs).map((f) => clone(BaseFreshenSchema, f));
	}

	prune(nowMs: number): void {
		const cutoff = nowMs - KEEP_HISTORY_MS;
		// Bounds both ended_at and created_at so SQLite seeks on base_freshens_ended
		// (or base_freshens_created) instead of scanning the table.
		const res = this.sql.exec(
			"DELETE FROM base_freshens WHERE created_at < ? AND ended_at IS NOT NULL AND ended_at < ?",
			cutoff,
			cutoff,
		);
		if (res.rowsWritten > 0) {
			this.byIdCache.clear();
			this.listCache = null;
		}
	}
}
