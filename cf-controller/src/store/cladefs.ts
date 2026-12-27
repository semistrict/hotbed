import { clone, create } from "@bufbuild/protobuf";
import {
	CladefsCellSchema,
	SharedBaseSchema,
	type CladefsCell,
	type SharedBase,
} from "../gen/hotbed/v1/hotbed_pb.ts";
import { num, str } from "../sql-values.ts";
import { marshal, unmarshal, type SqlKernel } from "./kernel.ts";
import type { MetaStore } from "./meta.ts";

const ORPHAN_RETIRES_META_KEY = "cladefs_orphan_retires";

/** A cell as the keys of this store's sets name it. */
export function cellKey(c: { tenant: bigint; cell: bigint }): string {
	return `${c.tenant}\0${c.cell}`;
}

export interface RecordedSharedBaseKey {
	project: string;
	arch: string;
	runtime: string;
	tenant: string;
}

export interface SharedBaseWithMeta {
	base: SharedBase;
	seenAt: number;
}

interface RetireCandidate {
	nodeId: string;
	replacedAt: number;
	unheldSince: number;
	seenAt: number;
	cell: CladefsCell;
}

interface LatestSharedBaseEntry {
	project: string;
	arch: string;
	runtime: string;
	tenant: string;
	seenAt: number;
	base: SharedBase;
}

/** cladefs coordination: fencing tokens, the shared bucket's project bases and retired worker incarnations. */
export class CladefsStore {
	/**
	 * Per-node held `(tenant, cell)` keys as last synced to `shared_base_holders`.
	 * Heartbeats fire every 5s per worker; skipping no-op DELETE+INSERT cycles
	 * eliminates millions of redundant DO SQLite writes per day.
	 */
	private readonly heldByNode = new Map<string, Set<string>>();
	/** `(tenant, cell)` keys known to exist in `shared_bases`. */
	private readonly knownCells = new Set<string>();
	/** False until we have reassigned any `shared_bases` rows owned by retired nodes. */
	private retiredNodesReassigned = false;
	/** Cached queue of orphaned leaf cells awaiting worker `DeleteCell` retirement. */
	private orphanRetiresCache: Map<string, { tenant: string; cell: string }> | null = null;
	/**
	 * Cached retireable candidates in shared_bases (rows with both replaced_at
	 * and unheld_since non-null). Avoids full-scanning shared_bases on every 5s
	 * worker heartbeat.
	 */
	private retireCandidatesCache: RetireCandidate[] | null = null;
	/** Cached retired cladefsd incarnations to avoid per-heartbeat SQLite scans. */
	private retiredIncarnationsCache: Array<{ incarnation: bigint; retiredAt: number }> | null = null;
	/** Cached presence of legacy tenant 0 rows in `shared_bases`. */
	private legacyTenantZeroCache: boolean | null = null;
	/**
	 * Cached active shared_bases rows (replaced_at IS NULL), keyed by
	 * `"project\0arch\0runtime"` so placement (`hasSharedBase` per node × runtime),
	 * workspace creation, and worker heartbeat adoptBases checks avoid repeated
	 * SQLite queries and protobuf JSON unmarshaling.
	 */
	private latestBasesCache: Map<string, LatestSharedBaseEntry[]> | null = null;

	constructor(
		private readonly sql: SqlKernel,
		private readonly meta: MetaStore,
	) {
		this.sql.onRollback(() => {
			this.heldByNode.clear();
			this.knownCells.clear();
			this.retiredNodesReassigned = false;
			this.orphanRetiresCache = null;
			this.retireCandidatesCache = null;
			this.retiredIncarnationsCache = null;
			this.legacyTenantZeroCache = null;
			this.latestBasesCache = null;
		});
	}

	/** Clears cached holder state for a retired node so its bases are reassigned on the next heartbeat. */
	invalidateNode(nodeId: string): void {
		this.heldByNode.delete(nodeId);
		this.retiredNodesReassigned = false;
		this.retireCandidatesCache = null;
	}

	currentFencingToken(): bigint {
		const cur = this.meta.get("cladefs_fencing_token");
		return cur ? BigInt(cur) : 0n;
	}

	nextFencingToken(): bigint {
		let next = 1n;
		this.sql.tx(() => {
			const cur = this.meta.get("cladefs_fencing_token");
			if (cur) {
				next = BigInt(cur) + 1n;
			}
			this.meta.set("cladefs_fencing_token", next.toString());
		});
		return next;
	}

	/**
	 * Records the project bases a worker holds (HeartbeatRequest.held_bases)
	 * and the base cells it retired since its last heartbeat. A base heard of
	 * for the first time is the newest of its chain, replacing the one before
	 * it, and its holder's to delete once it goes; the bases of retired nodes
	 * pass to this one, which can delete them as well: the bucket is shared.
	 */
	recordHeldBases(
		nodeId: string,
		arch: string,
		held: SharedBase[],
		retired: CladefsCell[],
		nowMs: number,
		allowedTenant?: bigint | null,
	): RecordedSharedBaseKey[] {
		const nextHeld = new Map<
			string,
			{ b: SharedBase; tenant: string; cell: string; cellArch: string }
		>();
		for (const b of held) {
			const c = b.cell;
			if (!c?.project || c.cell === 0n || c.version === 0n) continue;
			if (c.runtime !== "vm" && c.runtime !== "cladefs") continue;
			if (allowedTenant !== undefined && allowedTenant !== null && c.tenant !== allowedTenant) {
				continue;
			}
			const cellArch = c.arch || arch;
			if (!cellArch) continue;
			const tenant = c.tenant.toString();
			const cell = c.cell.toString();
			const key = `${tenant}\0${cell}`;
			if (!nextHeld.has(key)) {
				nextHeld.set(key, { b, tenant, cell, cellArch });
			}
		}

		const prevKeys = this.heldByNode.get(nodeId);
		if (
			retired.length === 0 &&
			this.retiredNodesReassigned &&
			prevKeys !== undefined &&
			prevKeys.size === nextHeld.size
		) {
			let same = true;
			for (const key of nextHeld.keys()) {
				if (!prevKeys.has(key) || !this.knownCells.has(key)) {
					same = false;
					break;
				}
			}
			if (same) {
				return [];
			}
		}

		const recorded: RecordedSharedBaseKey[] = [];
		const nextKeys = new Set<string>(nextHeld.keys());
		let holdersChanged = false;
		let didReassignCheck = false;
		this.sql.tx(() => {
			for (const c of retired) {
				const tenant = c.tenant.toString();
				const cell = c.cell.toString();
				this.sql.exec(
					"DELETE FROM shared_bases WHERE tenant = ? AND cell = ? AND node_id = ?",
					tenant,
					cell,
					nodeId,
				);
				this.knownCells.delete(`${tenant}\0${cell}`);
			}

			// Diff against the node's currently stored holders so we only DELETE
			// removed rows and INSERT newly added ones instead of rewriting every row.
			let currentKeys: Set<string>;
			if (prevKeys !== undefined) {
				currentKeys = prevKeys;
			} else {
				currentKeys = new Set<string>();
				for (const r of this.sql.exec(
					"SELECT tenant, cell FROM shared_base_holders WHERE node_id = ?",
					nodeId,
				)) {
					currentKeys.add(`${str(r.tenant)}\0${str(r.cell)}`);
				}
			}

			for (const key of currentKeys) {
				if (!nextKeys.has(key)) {
					const sep = key.indexOf("\0");
					this.sql.exec(
						"DELETE FROM shared_base_holders WHERE node_id = ? AND tenant = ? AND cell = ?",
						nodeId,
						key.slice(0, sep),
						key.slice(sep + 1),
					);
					holdersChanged = true;
				}
			}

			for (const [key, { b, tenant, cell, cellArch }] of nextHeld) {
				const c = b.cell!;
				if (!this.knownCells.has(key)) {
					const known =
						this.sql.first(
							"SELECT 1 FROM shared_bases WHERE tenant = ? AND cell = ?",
							tenant,
							cell,
						) !== undefined;
					if (!known) {
						this.sql.exec(
							`UPDATE shared_bases SET replaced_at = ?
							 WHERE project = ? AND arch = ? AND runtime = ? AND tenant = ? AND replaced_at IS NULL`,
							nowMs,
							c.project,
							cellArch,
							c.runtime,
							tenant,
						);
						this.sql.exec(
							`INSERT INTO shared_bases (tenant, cell, project, arch, runtime, seen_at, base, node_id)
							 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
							tenant,
							cell,
							c.project,
							cellArch,
							c.runtime,
							nowMs,
							marshal(SharedBaseSchema, b),
							nodeId,
						);
						recorded.push({ project: c.project, arch: cellArch, runtime: c.runtime, tenant });
						holdersChanged = true;
					}
					this.knownCells.add(key);
				}
				if (!currentKeys.has(key)) {
					this.sql.exec(
						"INSERT OR IGNORE INTO shared_base_holders (node_id, tenant, cell) VALUES (?, ?, ?)",
						nodeId,
						tenant,
						cell,
					);
					holdersChanged = true;
				}
			}

			if (!this.retiredNodesReassigned) {
				this.sql.exec(
					"UPDATE shared_bases SET node_id = ? WHERE node_id IN (SELECT id FROM nodes WHERE retired_at IS NOT NULL)",
					nodeId,
				);
				this.retiredNodesReassigned = true;
				didReassignCheck = true;
			}
			if (holdersChanged || retired.length > 0 || didReassignCheck) {
				const isHeld = `EXISTS (SELECT 1 FROM shared_base_holders h
					WHERE h.tenant = shared_bases.tenant AND h.cell = shared_bases.cell)`;
				this.sql.exec(
					`UPDATE shared_bases SET unheld_since = NULL WHERE unheld_since IS NOT NULL AND ${isHeld}`,
				);
				this.sql.exec(
					`UPDATE shared_bases SET unheld_since = ? WHERE unheld_since IS NULL AND NOT ${isHeld}`,
					nowMs,
				);
			}
		});
		this.heldByNode.set(nodeId, nextKeys);
		if (holdersChanged || retired.length > 0 || didReassignCheck) {
			this.retireCandidatesCache = null;
		}
		if (retired.length > 0 || recorded.length > 0) {
			this.legacyTenantZeroCache = null;
			this.latestBasesCache = null;
		}
		return recorded;
	}

	/**
	 * Records a single newly captured SharedBase immediately (without replacing
	 * the node's other held base rows) so subsequent workspace placements see
	 * it without waiting for the worker's next heartbeat.
	 */
	recordCapturedBase(
		nodeId: string,
		arch: string,
		b: SharedBase,
		nowMs: number,
		allowedTenant?: bigint | null,
	): RecordedSharedBaseKey | undefined {
		const c = b.cell;
		if (!c?.project || c.cell === 0n || c.version === 0n) return undefined;
		if (c.runtime !== "vm" && c.runtime !== "cladefs") return undefined;
		if (allowedTenant !== undefined && allowedTenant !== null && c.tenant !== allowedTenant) {
			return undefined;
		}
		const cellArch = c.arch || arch;
		if (!cellArch) return undefined;
		const tenant = c.tenant.toString();
		const cell = c.cell.toString();
		let recorded: RecordedSharedBaseKey | undefined;
		this.sql.tx(() => {
			const known =
				this.sql.first("SELECT 1 FROM shared_bases WHERE tenant = ? AND cell = ?", tenant, cell) !==
				undefined;
			if (!known) {
				this.sql.exec(
					`UPDATE shared_bases SET replaced_at = ?
					 WHERE project = ? AND arch = ? AND runtime = ? AND tenant = ? AND replaced_at IS NULL`,
					nowMs,
					c.project,
					cellArch,
					c.runtime,
					tenant,
				);
				this.sql.exec(
					`INSERT INTO shared_bases (tenant, cell, project, arch, runtime, seen_at, base, node_id)
					 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
					tenant,
					cell,
					c.project,
					cellArch,
					c.runtime,
					nowMs,
					marshal(SharedBaseSchema, b),
					nodeId,
				);
				recorded = { project: c.project, arch: cellArch, runtime: c.runtime, tenant };
			}
			this.sql.exec(
				"INSERT OR IGNORE INTO shared_base_holders (node_id, tenant, cell) VALUES (?, ?, ?)",
				nodeId,
				tenant,
				cell,
			);
			this.sql.exec(
				"UPDATE shared_bases SET unheld_since = NULL WHERE tenant = ? AND cell = ? AND unheld_since IS NOT NULL",
				tenant,
				cell,
			);
		});
		const key = `${tenant}\0${cell}`;
		this.knownCells.add(key);
		this.heldByNode.get(nodeId)?.add(key);
		this.retireCandidatesCache = null;
		if (recorded !== undefined) {
			this.legacyTenantZeroCache = null;
			this.latestBasesCache = null;
		}
		return recorded;
	}

	/**
	 * The base cells for nodeId to delete from the shared bucket: a newer base
	 * of the same project, arch and runtime replaced each at least graceMs ago,
	 * and no worker has held it for graceMs. The newest base of each chain is
	 * kept, held or not.
	 */
	basesToRetire(nodeId: string, nowMs: number, graceMs: number): CladefsCell[] {
		if (this.retireCandidatesCache === null) {
			const out: RetireCandidate[] = [];
			for (const r of this.sql.exec(
				`SELECT node_id, replaced_at, unheld_since, seen_at, base FROM shared_bases
				 WHERE replaced_at IS NOT NULL AND unheld_since IS NOT NULL
				 ORDER BY seen_at`,
			)) {
				const cell = unmarshal(SharedBaseSchema, str(r.base)).cell;
				if (!cell) continue;
				out.push({
					nodeId: str(r.node_id),
					replacedAt: num(r.replaced_at),
					unheldSince: num(r.unheld_since),
					seenAt: num(r.seen_at),
					cell,
				});
			}
			this.retireCandidatesCache = out;
		}
		const before = nowMs - graceMs;
		const matched: CladefsCell[] = [];
		for (const c of this.retireCandidatesCache) {
			if (c.nodeId === nodeId && c.replacedAt <= before && c.unheldSince <= before) {
				matched.push(clone(CladefsCellSchema, c.cell));
			}
		}
		return matched;
	}

	private loadLatestBases(): Map<string, LatestSharedBaseEntry[]> {
		if (this.latestBasesCache !== null) return this.latestBasesCache;
		const byKey = new Map<string, LatestSharedBaseEntry[]>();
		for (const r of this.sql.exec(
			`SELECT project, arch, runtime, tenant, seen_at, base FROM shared_bases
			 WHERE replaced_at IS NULL`,
		)) {
			const entry: LatestSharedBaseEntry = {
				project: str(r.project),
				arch: str(r.arch),
				runtime: str(r.runtime),
				tenant: str(r.tenant),
				seenAt: num(r.seen_at),
				base: unmarshal(SharedBaseSchema, str(r.base)),
			};
			const key = `${entry.project}\0${entry.arch}\0${entry.runtime}`;
			const list = byKey.get(key);
			if (list) list.push(entry);
			else byKey.set(key, [entry]);
		}
		this.latestBasesCache = byKey;
		return byKey;
	}

	private findLatestBaseEntry(
		project: string,
		arch: string,
		allowedTenant: bigint | null | undefined,
		runtime: string,
	): LatestSharedBaseEntry | undefined {
		if (!project || !arch || !runtime) return undefined;
		const list = this.loadLatestBases().get(`${project}\0${arch}\0${runtime}`);
		if (!list || list.length === 0) return undefined;
		if (allowedTenant === undefined || allowedTenant === null) {
			return list[0];
		}
		const wantTenant = allowedTenant.toString();
		return list.find((e) => e.tenant === wantTenant);
	}

	/**
	 * The newest base of project for arch and runtime: the one a node forks
	 * its workspaces from, or builds the next base on.
	 */
	latestSharedBase(
		project: string,
		arch: string,
		allowedTenant: bigint | null | undefined,
		runtime: string,
	): SharedBase | undefined {
		const entry = this.findLatestBaseEntry(project, arch, allowedTenant, runtime);
		return entry ? clone(SharedBaseSchema, entry.base) : undefined;
	}

	latestSharedBaseWithMeta(
		project: string,
		arch: string,
		allowedTenant: bigint | null | undefined,
		runtime: string,
	): SharedBaseWithMeta | undefined {
		const entry = this.findLatestBaseEntry(project, arch, allowedTenant, runtime);
		if (!entry) return undefined;
		return {
			base: clone(SharedBaseSchema, entry.base),
			seenAt: entry.seenAt,
		};
	}

	hasSharedBase(
		project: string,
		arch: string,
		allowedTenant: bigint | null | undefined,
		runtime: string,
		minScratchEpoch = 0n,
	): boolean {
		const entry = this.findLatestBaseEntry(project, arch, allowedTenant, runtime);
		if (!entry) return false;
		return minScratchEpoch <= 0n || entry.base.scratchEpoch >= minScratchEpoch;
	}

	hasLegacyTenantZeroData(): boolean {
		if (this.legacyTenantZeroCache !== null) return this.legacyTenantZeroCache;
		const found =
			this.sql.first("SELECT 1 FROM shared_bases WHERE tenant = '0' LIMIT 1") !== undefined;
		this.legacyTenantZeroCache = found;
		return found;
	}

	recordRetiredIncarnation(
		incarnation: bigint,
		nodeId: string,
		hostname: string,
		nowMs: number,
	): void {
		if (incarnation <= 0n) return;
		try {
			this.sql.exec(
				`INSERT INTO cladefs_retired_incarnations (incarnation, node_id, hostname, retired_at)
				 VALUES (?, ?, ?, ?)
				 ON CONFLICT (incarnation) DO UPDATE SET retired_at = excluded.retired_at`,
				incarnation.toString(),
				nodeId,
				hostname,
				nowMs,
			);
		} finally {
			this.retiredIncarnationsCache = null;
		}
	}

	listPendingDecommissions(sinceMs: number): bigint[] {
		if (this.retiredIncarnationsCache === null) {
			this.retiredIncarnationsCache = this.sql
				.rows(
					`SELECT incarnation, retired_at FROM cladefs_retired_incarnations
					 ORDER BY retired_at ASC`,
				)
				.map((r) => ({
					incarnation: BigInt(str(r.incarnation)),
					retiredAt: num(r.retired_at),
				}));
		}
		const out: bigint[] = [];
		for (const r of this.retiredIncarnationsCache) {
			if (r.retiredAt >= sinceMs) out.push(r.incarnation);
		}
		return out;
	}

	prune(nowMs: number): void {
		const res = this.sql.exec(
			"DELETE FROM cladefs_retired_incarnations WHERE retired_at < ?",
			nowMs - 7 * 24 * 3600_000,
		);
		if (res.rowsWritten > 0) {
			this.retiredIncarnationsCache = null;
		}
	}

	private loadOrphanRetires(): Map<string, { tenant: string; cell: string }> {
		if (this.orphanRetiresCache !== null) return this.orphanRetiresCache;
		const map = new Map<string, { tenant: string; cell: string }>();
		const raw = this.meta.get(ORPHAN_RETIRES_META_KEY);
		if (raw) {
			try {
				const arr = JSON.parse(raw) as Array<{ tenant?: string; cell?: string }>;
				if (Array.isArray(arr)) {
					for (const item of arr) {
						if (item?.tenant && item?.cell) {
							map.set(`${item.tenant}\0${item.cell}`, { tenant: item.tenant, cell: item.cell });
						}
					}
				}
			} catch {
				// Ignore malformed legacy metadata.
			}
		}
		this.orphanRetiresCache = map;
		return map;
	}

	private saveOrphanRetires(map: Map<string, { tenant: string; cell: string }>): void {
		this.meta.set(ORPHAN_RETIRES_META_KEY, JSON.stringify([...map.values()]));
	}

	/** Enqueues verified orphaned leaf cells to be retired by online workers via `DeleteCell`. */
	enqueueOrphanRetires(cells: Array<{ tenant: bigint; cell: bigint }>): {
		queued: number;
		pendingTotal: number;
	} {
		const map = this.loadOrphanRetires();
		let queued = 0;
		for (const c of cells) {
			if (c.cell <= 0n) continue;
			const tenant = c.tenant.toString();
			const cell = c.cell.toString();
			const key = `${tenant}\0${cell}`;
			if (!map.has(key)) {
				map.set(key, { tenant, cell });
				queued++;
			}
		}
		if (queued > 0) {
			this.saveOrphanRetires(map);
		}
		return { queued, pendingTotal: map.size };
	}

	/** Returns up to `limit` queued orphaned leaf cells for an online worker to retire. */
	orphanRetiresToDrain(allowedTenant: bigint | null | undefined, limit = 50): CladefsCell[] {
		const map = this.loadOrphanRetires();
		if (map.size === 0) return [];
		const out: CladefsCell[] = [];
		const allowed =
			allowedTenant !== undefined && allowedTenant !== null ? allowedTenant.toString() : null;
		for (const item of map.values()) {
			if (allowed !== null && item.tenant !== allowed) continue;
			out.push(
				create(CladefsCellSchema, {
					tenant: BigInt(item.tenant),
					cell: BigInt(item.cell),
				}),
			);
			if (out.length >= limit) break;
		}
		return out;
	}

	/** Removes orphaned cells confirmed retired by a worker heartbeat. */
	confirmOrphanRetired(retired: CladefsCell[]): void {
		if (retired.length === 0) return;
		const map = this.loadOrphanRetires();
		if (map.size === 0) return;
		let removed = 0;
		for (const c of retired) {
			if (c.cell === 0n) continue;
			if (map.delete(`${c.tenant.toString()}\0${c.cell.toString()}`)) {
				removed++;
			}
		}
		if (removed > 0) {
			this.saveOrphanRetires(map);
		}
	}

	/** Drops every tracked shared base, holder, retired incarnation, and queued orphan retire. */
	wipeAll(): void {
		this.sql.exec("DELETE FROM shared_base_holders");
		this.sql.exec("DELETE FROM shared_bases");
		this.sql.exec("DELETE FROM cladefs_retired_incarnations");
		this.meta.delete(ORPHAN_RETIRES_META_KEY);
		this.heldByNode.clear();
		this.knownCells.clear();
		this.retiredNodesReassigned = false;
		this.orphanRetiresCache = new Map();
		this.retireCandidatesCache = [];
		this.retiredIncarnationsCache = [];
		this.legacyTenantZeroCache = false;
		this.latestBasesCache = new Map();
	}
}
