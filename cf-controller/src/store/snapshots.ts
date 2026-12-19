import {
	WorkspaceSnapshotSchema,
	type CladefsCell,
	type WorkspaceSnapshot,
} from "../gen/hotbed/v1/hotbed_pb.ts";
import { str } from "../sql-values.ts";
import { marshal, unmarshal, type SqlKernel } from "./kernel.ts";

/** Durable workspace-level CladeFS snapshots, independent of project shared bases. */
export class SnapshotStore {
	constructor(private readonly sql: SqlKernel) {}

	put(snap: WorkspaceSnapshot): void {
		const cell = snap.cell;
		if (!snap.id || !cell || cell.cell === 0n || cell.version === 0n) {
			throw new Error("snapshot must include an id and a versioned CladefsCell");
		}
		this.sql.exec(
			`INSERT INTO workspace_snapshots (
				id, name, project, workspace_id, session_id, node_id,
				tenant, cell, version, arch, runtime, created_at, deleted_at, doc
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULL, ?)
			ON CONFLICT (id) DO UPDATE SET
				name = excluded.name,
				project = excluded.project,
				workspace_id = excluded.workspace_id,
				session_id = excluded.session_id,
				node_id = excluded.node_id,
				tenant = excluded.tenant,
				cell = excluded.cell,
				version = excluded.version,
				arch = excluded.arch,
				runtime = excluded.runtime,
				created_at = excluded.created_at,
				deleted_at = NULL,
				doc = excluded.doc`,
			snap.id,
			snap.name ?? "",
			snap.project ?? "",
			snap.workspaceId ?? "",
			snap.sessionId ?? "",
			snap.nodeId ?? "",
			cell.tenant.toString(),
			cell.cell.toString(),
			cell.version.toString(),
			snap.arch || cell.arch || "",
			snap.runtime ?? "",
			Number(snap.createdAt),
			marshal(WorkspaceSnapshotSchema, snap),
		);
	}

	get(id: string): WorkspaceSnapshot | null {
		const rows = this.sql
			.exec("SELECT doc FROM workspace_snapshots WHERE id = ? AND deleted_at IS NULL LIMIT 1", id)
			.toArray();
		if (rows.length === 0) return null;
		return unmarshal(WorkspaceSnapshotSchema, str(rows[0].doc));
	}

	list(opts?: { project?: string; workspaceId?: string; sessionId?: string }): WorkspaceSnapshot[] {
		const conds = ["deleted_at IS NULL"];
		const params: SqlStorageValue[] = [];
		if (opts?.project) {
			conds.push("project = ?");
			params.push(opts.project);
		}
		if (opts?.workspaceId) {
			conds.push("workspace_id = ?");
			params.push(opts.workspaceId);
		}
		if (opts?.sessionId) {
			conds.push("session_id = ?");
			params.push(opts.sessionId);
		}
		return this.sql
			.exec(
				`SELECT doc FROM workspace_snapshots WHERE ${conds.join(" AND ")} ORDER BY created_at DESC, id DESC`,
				...params,
			)
			.toArray()
			.map((r) => unmarshal(WorkspaceSnapshotSchema, str(r.doc)));
	}

	markDeleted(id: string, nowMs: number): boolean {
		const cur = this.sql.exec(
			"UPDATE workspace_snapshots SET deleted_at = ? WHERE id = ? AND deleted_at IS NULL",
			nowMs,
			id,
		);
		return cur.rowsWritten > 0;
	}

	remove(id: string): boolean {
		const cur = this.sql.exec("DELETE FROM workspace_snapshots WHERE id = ?", id);
		return cur.rowsWritten > 0;
	}

	deletedCellsToRetire(allowedTenant: bigint | null | undefined): CladefsCell[] {
		const conds = ["deleted_at IS NOT NULL"];
		const params: SqlStorageValue[] = [];
		if (allowedTenant !== undefined && allowedTenant !== null) {
			conds.push("tenant = ?");
			params.push(allowedTenant.toString());
		}
		return this.sql
			.exec(
				`SELECT doc FROM workspace_snapshots INDEXED BY workspace_snapshots_deleted WHERE ${conds.join(" AND ")}`,
				...params,
			)
			.toArray()
			.map((r) => unmarshal(WorkspaceSnapshotSchema, str(r.doc)).cell)
			.filter((c): c is CladefsCell => c !== undefined);
	}

	confirmRetired(retired: CladefsCell[]): void {
		if (retired.length === 0) return;
		this.sql.tx(() => {
			for (const c of retired) {
				if (c.cell === 0n) continue;
				this.sql.exec(
					"DELETE FROM workspace_snapshots WHERE deleted_at IS NOT NULL AND tenant = ? AND cell = ?",
					c.tenant.toString(),
					c.cell.toString(),
				);
			}
		});
	}
}
