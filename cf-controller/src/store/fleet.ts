import {
	HeartbeatRequestSchema,
	NodeSchema,
	PlacementDecisionSchema,
	type HeartbeatRequest,
	type Node,
	type PlacementDecision,
} from "../gen/hotbed/v1/hotbed_pb.ts";
import { big, num, str } from "../sql-values.ts";
import { ErrorCode, hotbedError } from "../errors.ts";
import { create, clone } from "@bufbuild/protobuf";
import type { NodeRow } from "../placement.ts";
import { marshal, unmarshal, optBig, type Row, type SqlKernel } from "./kernel.ts";
import type { CommandStateCounts } from "./node-state.ts";
import type { SessionStore } from "./sessions.ts";

export const KEEP_SAMPLES_MS = 25 * 3600_000;
export const KEEP_PLACEMENTS_MS = 24 * 3600_000;
/** Minimum interval between SQLite `nodes.heartbeat` flushes when structural fields are unchanged. */
export const HEARTBEAT_PERSIST_INTERVAL_MS = 60_000;

/** One node's heartbeat sample: its load and what its object store and peers moved. */
export interface SampleRow {
	node: string;
	t: number;
	cpu: number;
	memory: number;
	psi: number;
	cpuPsi: number;
	holding: boolean;
	running: number;
	queued: number;
	parked: number;
	oom: number;
	r2Up: number;
	r2Down: number;
	r2Puts: number;
	r2Gets: number;
	r2Fails: number;
	r2WaitNs: number;
	peerGiven: number;
	peerServed: number;
	peerGivenBytes: number;
	peerServedBytes: number;
}

function applyHeartbeatFields(node: Node, hb: HeartbeatRequest): void {
	node.resources = hb.resources;
	node.usage = hb.usage;
	node.diskBytes = hb.diskBytes;
	node.disk = hb.disk;
	node.reservedMemoryBytes = hb.reservedMemoryBytes;
	node.storage = hb.storage;
	node.profiler = hb.profiler;
	node.daemonLogs = hb.daemonLogs;
	node.admission = hb.admission;
	node.objectStore = hb.objectStore;
	node.cladefsStore = hb.cladefsStore;
}

function shallowCloneNodeRow(row: NodeRow): NodeRow {
	return { node: { ...row.node }, hb: row.hb };
}

/** The worker nodes: their rows and heartbeats, the samples those leave, cluster events and placement decisions. */
export class FleetStore {
	/**
	 * In-memory cache of active (non-retired) nodes and their parsed HeartbeatRequest.
	 * FleetStore is the sole writer of node heartbeat/status columns in ControllerDO,
	 * so caching avoids repeated SQLite reads and protobuf JSON deserialization on
	 * hot paths (heartbeats, proxy resolution, alarm checks).
	 */
	private activeListCache: NodeRow[] | null = null;
	private activeByIdCache: Map<string, NodeRow> | null = null;
	private readonly lastPersistedBeatAt = new Map<string, number>();
	// In-memory latest heartbeat per node so cache invalidations (e.g.
	// setDraining / join / retire) never regress nodes to a 60s-stale SQLite
	// last_seen and falsely mark online workers offline.
	private readonly liveBeats = new Map<string, { lastSeen: bigint; hb: HeartbeatRequest }>();
	private placementsCache: { sinceMs: number; limit: number; items: PlacementDecision[] } | null =
		null;

	constructor(
		private readonly sql: SqlKernel,
		private readonly sessions: SessionStore,
		private readonly nodeState: { commandStateCounts(nodeId: string): CommandStateCounts },
		private readonly onNodeRetired?: (nodeId: string) => void,
	) {
		this.sql.onRollback(() => {
			this.invalidateCache();
			this.placementsCache = null;
		});
	}

	private invalidateCache(): void {
		this.activeListCache = null;
		this.activeByIdCache = null;
	}

	private ensureActiveCache(): { list: NodeRow[]; byId: Map<string, NodeRow> } {
		if (this.activeListCache !== null && this.activeByIdCache !== null) {
			return { list: this.activeListCache, byId: this.activeByIdCache };
		}
		const rows = this.sql
			.exec(
				"SELECT id, hostname, login, joined_at, last_seen, heartbeat, draining, drain_reason FROM nodes WHERE retired_at IS NULL ORDER BY hostname, id",
			)
			.toArray();
		const list = rows.map((r) => {
			const row = this.toNodeRow(r);
			const live = this.liveBeats.get(row.node.id);
			if (live && live.lastSeen > (row.node.lastSeen ?? 0n)) {
				row.node.lastSeen = live.lastSeen;
				applyHeartbeatFields(row.node, live.hb);
				row.hb = live.hb;
			}
			return row;
		});
		const byId = new Map<string, NodeRow>();
		for (const row of list) {
			byId.set(row.node.id, row);
		}
		this.activeListCache = list;
		this.activeByIdCache = byId;
		return { list, byId };
	}

	join(id: string, hostname: string, login: string, nowMs: number): Node {
		this.sql.exec(
			`INSERT INTO nodes (id, hostname, login, joined_at)
			 VALUES (?, ?, ?, ?)
			 ON CONFLICT (id) DO UPDATE SET
			   hostname = excluded.hostname,
			   login = excluded.login,
			   retired_at = NULL`,
			id,
			hostname,
			login,
			nowMs,
		);
		this.invalidateCache();
		return this.get(id).node;
	}

	retire(id: string, atMs: number): void {
		this.sql.tx(() => {
			this.sql.exec("UPDATE nodes SET retired_at = ? WHERE id = ?", atMs, id);
			// A node gone for good holds no base any more.
			this.sql.exec("DELETE FROM shared_base_holders WHERE node_id = ?", id);
		});
		this.lastPersistedBeatAt.delete(id);
		this.liveBeats.delete(id);
		this.invalidateCache();
		this.onNodeRetired?.(id);
	}

	setDraining(id: string, draining: boolean, reason: string): void {
		this.sql.exec(
			"UPDATE nodes SET draining = ?, drain_reason = ? WHERE id = ?",
			draining ? 1 : 0,
			draining ? reason : "",
			id,
		);
		this.invalidateCache();
	}

	has(id: string): boolean {
		if (this.activeByIdCache?.has(id)) return true;
		return this.sql.exec("SELECT 1 FROM nodes WHERE id = ?", id).toArray().length > 0;
	}

	/** Whether id joined and was not retired since. */
	isMember(id: string): boolean {
		return this.ensureActiveCache().byId.has(id);
	}

	list(): NodeRow[] {
		return this.ensureActiveCache().list.map(shallowCloneNodeRow);
	}

	/** Returns the active (non-retired) NodeRow for `id`, or undefined with zero SQLite reads when warm. */
	tryGetActive(id: string): NodeRow | undefined {
		const cached = this.ensureActiveCache().byId.get(id);
		return cached ? shallowCloneNodeRow(cached) : undefined;
	}

	get(id: string): NodeRow {
		const cached = this.ensureActiveCache().byId.get(id);
		if (cached) {
			return shallowCloneNodeRow(cached);
		}
		const rows = this.sql
			.exec(
				"SELECT id, hostname, login, joined_at, last_seen, heartbeat, draining, drain_reason FROM nodes WHERE id = ?",
				id,
			)
			.toArray();
		if (rows.length === 0) {
			throw hotbedError(ErrorCode.NotFound, `no node ${id}`);
		}
		return this.toNodeRow(rows[0]);
	}

	private toNodeRow(r: Row): NodeRow {
		const node = create(NodeSchema, {
			id: str(r.id),
			hostname: str(r.hostname),
			login: str(r.login),
			joinedAt: big(r.joined_at),
			lastSeen: optBig(r.last_seen),
			draining: num(r.draining) !== 0,
			drainReason: str(r.drain_reason),
		});
		let hb: HeartbeatRequest | undefined;
		if (typeof r.heartbeat === "string" && r.heartbeat) {
			hb = unmarshal(HeartbeatRequestSchema, r.heartbeat);
			applyHeartbeatFields(node, hb);
		}
		return { node, hb };
	}

	beat(nodeId: string, h: HeartbeatRequest, nowMs: number): SampleRow {
		const { byId } = this.ensureActiveCache();
		const prev = byId.get(nodeId);
		const state = clone(HeartbeatRequestSchema, h);
		state.activeSessions = [];
		const lastPersisted = this.lastPersistedBeatAt.get(nodeId);
		const structuralChange =
			!prev?.hb ||
			prev.hb.resources?.version !== h.resources?.version ||
			prev.hb.cladefsStore?.mismatch !== h.cladefsStore?.mismatch ||
			Boolean(prev.hb.admission?.holding) !== Boolean(h.admission?.holding);
		const shouldPersist =
			lastPersisted === undefined ||
			nowMs - lastPersisted >= HEARTBEAT_PERSIST_INTERVAL_MS ||
			nowMs < lastPersisted ||
			structuralChange;

		const buildSample = (counts: CommandStateCounts): SampleRow => {
			const mb = Number(h.resources?.memoryBytes ?? 0n);
			const memFrac = mb > 0 ? Number(h.usage?.memoryUsedBytes ?? 0n) / mb : 0;
			const os = h.objectStore;
			return {
				node: nodeId,
				t: nowMs,
				cpu: h.usage?.cpuBusy ?? 0,
				memory: memFrac,
				psi: h.usage?.memoryPressure ?? 0,
				cpuPsi: h.usage?.cpuPressure ?? 0,
				holding: Boolean(h.admission?.holding),
				running: counts.running,
				queued: counts.queued,
				parked: counts.parked,
				oom: Number(h.oomKills),
				r2Up: Number(os?.uploadedBytes ?? 0n),
				r2Down: Number(os?.downloadedBytes ?? 0n),
				r2Puts: Number(os?.putRequests ?? 0n),
				r2Gets: Number(os?.getRequests ?? 0n),
				r2Fails: Number(os?.failedRequests ?? 0n),
				r2WaitNs: Number(os?.commitWaitNs ?? 0n),
				peerGiven: Number(os?.peerPartsGiven ?? 0n),
				peerServed: Number(os?.peerPartsServed ?? 0n),
				peerGivenBytes: Number(os?.peerGivenBytes ?? 0n),
				peerServedBytes: Number(os?.peerServedBytes ?? 0n),
			};
		};

		let counts: CommandStateCounts;
		const anySessionNeedsTouch = h.activeSessions.some((session) =>
			this.sessions.needsTouch(session, nowMs),
		);
		if (prev && !shouldPersist && !anySessionNeedsTouch) {
			counts = this.nodeState.commandStateCounts(nodeId);
		} else {
			counts = this.sql.tx(() => {
				if (!prev && !this.has(nodeId)) {
					throw hotbedError(ErrorCode.NotJoined, `node ${nodeId} has not joined this cluster`);
				}
				if (shouldPersist) {
					this.sql.exec(
						"UPDATE nodes SET last_seen = ?, heartbeat = ? WHERE id = ?",
						nowMs,
						marshal(HeartbeatRequestSchema, state),
						nodeId,
					);
					this.lastPersistedBeatAt.set(nodeId, nowMs);
				}
				for (const session of h.activeSessions) {
					this.sessions.touch(session, nowMs);
				}
				return this.nodeState.commandStateCounts(nodeId);
			});
		}
		const sample = buildSample(counts);
		this.liveBeats.set(nodeId, { lastSeen: BigInt(nowMs), hb: state });
		if (prev) {
			prev.node.lastSeen = BigInt(nowMs);
			applyHeartbeatFields(prev.node, state);
			prev.hb = state;
		}
		return sample;
	}

	addPlacement(d: PlacementDecision, nowMs: number): void {
		d.at = BigInt(nowMs);
		const stored = clone(PlacementDecisionSchema, d);
		stored.id = 0n;
		const id = this.sql.insert(
			"INSERT INTO placements (at, session_id, doc) VALUES (?, ?, ?)",
			nowMs,
			d.sessionId,
			marshal(PlacementDecisionSchema, stored),
		);
		d.id = BigInt(id);
		if (this.placementsCache !== null && nowMs >= this.placementsCache.sinceMs) {
			const entry = clone(PlacementDecisionSchema, d);
			const items = this.placementsCache.items;
			if (
				items.length === 0 ||
				items[0].at < entry.at ||
				(items[0].at === entry.at && items[0].id < entry.id)
			) {
				items.unshift(entry);
			} else {
				let pos = 0;
				while (
					pos < items.length &&
					(items[pos].at > entry.at || (items[pos].at === entry.at && items[pos].id > entry.id))
				) {
					pos++;
				}
				items.splice(pos, 0, entry);
			}
			if (items.length > this.placementsCache.limit) {
				items.length = this.placementsCache.limit;
			}
		}
	}

	/** Placement decisions since sinceMs, newest first: at most limit of them, if given. */
	placementsSince(sinceMs: number, limit = -1): PlacementDecision[] {
		if (
			limit > 0 &&
			this.placementsCache !== null &&
			this.placementsCache.limit === limit &&
			sinceMs >= this.placementsCache.sinceMs
		) {
			const filtered = this.placementsCache.items.filter((d) => Number(d.at) >= sinceMs);
			this.placementsCache = { sinceMs, limit, items: filtered };
			return filtered.slice();
		}
		const items: PlacementDecision[] = [];
		for (const r of this.sql.exec(
			"SELECT id, at, doc FROM placements WHERE at >= ? ORDER BY at DESC, id DESC LIMIT ?",
			sinceMs,
			limit,
		)) {
			const d = unmarshal(PlacementDecisionSchema, str(r.doc));
			d.id = big(r.id);
			d.at = big(r.at);
			items.push(d);
		}
		if (limit > 0) {
			this.placementsCache = { sinceMs, limit, items };
		}
		return items.slice();
	}

	prune(nowMs: number): void {
		const res = this.sql.exec("DELETE FROM placements WHERE at < ?", nowMs - KEEP_PLACEMENTS_MS);
		if (res.rowsWritten > 0) {
			this.placementsCache = null;
		}
	}
}
