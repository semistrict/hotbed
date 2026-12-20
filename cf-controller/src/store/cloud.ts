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
	 * In-memory cache of live cloud nodes (ordered by created_at DESC).
	 * Avoids 6-state `IN (...)` index probes on every `ensureAlarm()` and
	 * maintenance `reconcile()` pass.
	 */
	private liveCache: CloudNode[] | null = null;

	constructor(private readonly sql: SqlKernel) {
		this.sql.onRollback(() => {
			this.secretsCache = null;
			this.liveCache = null;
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
			this.liveCache = null;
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
			this.liveCache = null;
		}
	}

	tryGet(hostname: string): CloudNode | null {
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

	private loadLive(): CloudNode[] {
		if (this.liveCache !== null) return this.liveCache;
		const names = LIVE_CLOUD_STATES.map(stateName);
		const rows = this.sql
			.exec(
				`SELECT doc FROM cloud_nodes WHERE state IN (${names.map(() => "?").join(", ")}) ORDER BY created_at DESC`,
				...names,
			)
			.toArray();
		const nodes = rows.map((r) => unmarshal(CloudNodeSchema, str(r.doc)));
		this.liveCache = nodes;
		return nodes;
	}

	/** Cloud nodes in these states (all, when none are named), newest first. */
	list(states: readonly CloudNodeState[] = []): CloudNode[] {
		if (states.length > 0 && states.every((s) => LIVE_CLOUD_STATE_SET.has(s))) {
			const live = this.loadLive();
			if (states === LIVE_CLOUD_STATES) {
				return live.map((n) => clone(CloudNodeSchema, n));
			}
			const wanted = new Set(states);
			return live.filter((n) => wanted.has(n.state)).map((n) => clone(CloudNodeSchema, n));
		}
		const names = states.map(stateName);
		const rows =
			names.length === 0
				? this.sql.exec("SELECT doc FROM cloud_nodes ORDER BY created_at DESC").toArray()
				: this.sql
						.exec(
							`SELECT doc FROM cloud_nodes WHERE state IN (${names.map(() => "?").join(", ")}) ORDER BY created_at DESC`,
							...names,
						)
						.toArray();
		return rows.map((r) => unmarshal(CloudNodeSchema, str(r.doc)));
	}

	hasLive(): boolean {
		return this.loadLive().length > 0;
	}

	/** Forgets destroyed cloud nodes deleted (not ordered) before cutoffMs. */
	pruneDestroyed(cutoffMs: number): void {
		for (const n of this.list([CloudNodeState.DESTROYED])) {
			if (Number(n.destroyed?.at ?? n.created?.at ?? 0n) < cutoffMs) {
				this.sql.exec("DELETE FROM cloud_nodes WHERE hostname = ?", n.hostname);
			}
		}
	}

	// ---- secrets ----------------------------------------------------------

	private loadSecrets(): Map<string, CloudSecretRow> {
		if (this.secretsCache !== null) return this.secretsCache;
		const map = new Map<string, CloudSecretRow>();
		for (const r of this.sql
			.exec("SELECT name, value, updated_at, updated_by FROM cloud_secrets")
			.toArray()) {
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
