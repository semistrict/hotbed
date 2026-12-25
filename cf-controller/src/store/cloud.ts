import { clone } from "@bufbuild/protobuf";
import { CloudNodeSchema, CloudNodeState, type CloudNode } from "../gen/hotbed/v1/hotbed_pb.ts";
import { ErrorCode, hotbedError } from "../errors.ts";
import { num, str } from "../sql-values.ts";
import { marshal, unmarshal, type SqlKernel } from "./kernel.ts";

/** States whose server exists, or may: what is listed by default and reconciled. */
export const LIVE_CLOUD_STATES = [
	CloudNodeState.CREATING,
	CloudNodeState.BOOTING,
	CloudNodeState.READY,
	CloudNodeState.DRAINING,
	CloudNodeState.DESTROYING,
	CloudNodeState.FAILED,
] as const;

const LIVE_CLOUD_STATE_SET = new Set<CloudNodeState>(LIVE_CLOUD_STATES);

function stateName(st: CloudNodeState): string {
	return CloudNodeState[st].toLowerCase();
}

export interface CloudSecretRow {
	name: string;
	value: string;
	updatedAt: number;
	updatedBy: string;
}

/** Cloud nodes, by host name, and the secrets they are made with. */
export class CloudStore {
	/**
	 * In-memory cache of cloud_secrets by name. CloudStore is the sole writer
	 * in ControllerDO; caching avoids 2 SQLite reads per 5s worker heartbeat
	 * (clusterCladefsStore reading cladefsd-env and cladefs-master-key).
	 */
	private secretsCache: Map<string, CloudSecretRow> | null = null;
	/**
	 * In-memory cache of all cloud_nodes (ordered by created_at DESC).
	 * CloudStore is the sole writer in ControllerDO; caching avoids repeated
	 * queries on every `ensureAlarm()`, `reconcile()`, `pruneDestroyed()`, and
	 * `ListCloudNodes` call.
	 */
	private nodesCache: CloudNode[] | null = null;

	constructor(private readonly sql: SqlKernel) {
		this.sql.onRollback(() => {
			this.secretsCache = null;
			this.nodesCache = null;
		});
	}

	/** Adds a new cloud node; its host name is unique. */
	add(n: CloudNode, joinTokenId: string): void {
		try {
			this.sql.exec(
				"INSERT INTO cloud_nodes (hostname, state, join_token_id, node_id, created_at, doc) VALUES (?, ?, ?, ?, ?, ?)",
				n.hostname,
				stateName(n.state),
				joinTokenId,
				n.nodeId,
				Number(n.created?.at ?? 0n),
				marshal(CloudNodeSchema, n),
			);
		} finally {
			this.nodesCache = null;
		}
	}

	save(n: CloudNode): void {
		try {
			this.sql.exec(
				"UPDATE cloud_nodes SET state = ?, node_id = ?, doc = ? WHERE hostname = ?",
				stateName(n.state),
				n.nodeId,
				marshal(CloudNodeSchema, n),
				n.hostname,
			);
		} finally {
			this.nodesCache = null;
		}
	}

	tryGet(hostname: string): CloudNode | null {
		if (this.nodesCache !== null) {
			const hit = this.nodesCache.find((n) => n.hostname === hostname);
			return hit ? clone(CloudNodeSchema, hit) : null;
		}
		const rows = this.sql
			.exec("SELECT doc FROM cloud_nodes WHERE hostname = ?", hostname)
			.toArray();
		return rows.length > 0 ? unmarshal(CloudNodeSchema, str(rows[0].doc)) : null;
	}

	get(hostname: string): CloudNode {
		const n = this.tryGet(hostname);
		if (!n) {
			throw hotbedError(ErrorCode.NotFound, `no cloud node is called ${hostname}`).withSuggestion(
				"hotbed cloud ls lists them",
			);
		}
		return n;
	}

	/** The cloud node whose first boot authenticates with this join token. */
	byJoinToken(joinTokenId: string): CloudNode | null {
		const rows = this.sql
			.exec("SELECT doc FROM cloud_nodes WHERE join_token_id = ?", joinTokenId)
			.toArray();
		return rows.length > 0 ? unmarshal(CloudNodeSchema, str(rows[0].doc)) : null;
	}

	joinTokenOf(hostname: string): string {
		const rows = this.sql
			.exec("SELECT join_token_id FROM cloud_nodes WHERE hostname = ?", hostname)
			.toArray();
		return rows.length > 0 ? str(rows[0].join_token_id) : "";
	}

	private loadAll(): CloudNode[] {
		if (this.nodesCache !== null) return this.nodesCache;
		const nodes: CloudNode[] = [];
		for (const r of this.sql.exec("SELECT doc FROM cloud_nodes ORDER BY created_at DESC")) {
			nodes.push(unmarshal(CloudNodeSchema, str(r.doc)));
		}
		this.nodesCache = nodes;
		return nodes;
	}

	/** Cloud nodes in these states (all, when none are named), newest first. */
	list(states: readonly CloudNodeState[] = []): CloudNode[] {
		const all = this.loadAll();
		if (states.length === 0) {
			return all.map((n) => clone(CloudNodeSchema, n));
		}
		const wanted = new Set(states);
		return all.filter((n) => wanted.has(n.state)).map((n) => clone(CloudNodeSchema, n));
	}

	hasLive(): boolean {
		return this.loadAll().some((n) => LIVE_CLOUD_STATE_SET.has(n.state));
	}

	/** Whether the node joined as a reserved cloud node: one only runs that name it go to. */
	isReserved(nodeId: string): boolean {
		return this.loadAll().some((n) => n.reserved && n.nodeId === nodeId);
	}

	/** Forgets destroyed cloud nodes deleted (not ordered) before cutoffMs. */
	pruneDestroyed(cutoffMs: number): void {
		const toDelete = this.loadAll().filter(
			(n) =>
				n.state === CloudNodeState.DESTROYED &&
				Number(n.destroyed?.at ?? n.created?.at ?? 0n) < cutoffMs,
		);
		if (toDelete.length === 0) return;
		try {
			for (const n of toDelete) {
				this.sql.exec("DELETE FROM cloud_nodes WHERE hostname = ?", n.hostname);
			}
		} finally {
			this.nodesCache = null;
		}
	}

	// ---- secrets ----------------------------------------------------------

	private loadSecrets(): Map<string, CloudSecretRow> {
		if (this.secretsCache !== null) return this.secretsCache;
		const map = new Map<string, CloudSecretRow>();
		for (const r of this.sql.exec(
			"SELECT name, value, updated_at, updated_by FROM cloud_secrets",
		)) {
			const row: CloudSecretRow = {
				name: str(r.name),
				value: str(r.value),
				updatedAt: num(r.updated_at),
				updatedBy: str(r.updated_by),
			};
			map.set(row.name, row);
		}
		this.secretsCache = map;
		return map;
	}

	putSecret(row: CloudSecretRow): void {
		try {
			this.sql.exec(
				`INSERT INTO cloud_secrets (name, value, updated_at, updated_by) VALUES (?, ?, ?, ?)
				 ON CONFLICT (name) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at, updated_by = excluded.updated_by`,
				row.name,
				row.value,
				row.updatedAt,
				row.updatedBy,
			);
		} finally {
			this.secretsCache = null;
		}
	}

	deleteSecret(name: string): boolean {
		try {
			return this.sql.exec("DELETE FROM cloud_secrets WHERE name = ?", name).rowsWritten > 0;
		} finally {
			this.secretsCache = null;
		}
	}

	secret(name: string): CloudSecretRow | null {
		const found = this.loadSecrets().get(name);
		return found ? { ...found } : null;
	}
}
