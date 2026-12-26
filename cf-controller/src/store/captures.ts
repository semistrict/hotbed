import { clone, create } from "@bufbuild/protobuf";
import {
	CladefsCellSchema,
	WorkspaceCaptureMetaSchema,
	WorkspaceCaptureSchema,
	type CladefsCell,
	type Workspace,
	type WorkspaceCapture,
} from "../gen/hotbed/v1/hotbed_pb.ts";
import { str } from "../sql-values.ts";
import { marshal, unmarshal, type SqlKernel } from "./kernel.ts";

/** How long an uncompleted `--capture-base` row is kept before auto-retiring its R2 cell. */
export const ABANDONED_CAPTURE_TTL_MS = 48 * 3600_000;

/**
 * Durable in-progress resumable workspace captures (--capture-base).
 * Each row tracks a bucket-backed CladeFS cell that uploads incrementally
 * while commands run, surviving workspace release, VM/node crashes, and
 * session end until either captured into shared_bases or explicitly deleted.
 */
export class CaptureStore {
	/** Cached presence of active (non-deleted) capture rows to avoid per-heartbeat DELETE scans. */
	private hasActive: boolean | null = null;
	/** Cached active `"tenant\0cell"` keys so per-heartbeat held-base checks stay O(1) even while captures are active. */
	private activeCellsCache: Set<string> | null = null;
	/** Cached deleted capture cells awaiting worker retirement to avoid per-heartbeat SQLite probes. */
	private deletedCellsCache: CladefsCell[] | null = null;

	constructor(private readonly sql: SqlKernel) {
		this.sql.onRollback(() => {
			this.hasActive = null;
			this.activeCellsCache = null;
			this.deletedCellsCache = null;
		});
	}

	put(cap: WorkspaceCapture): void {
		if (!cap.id) {
			throw new Error("workspace capture must include an id");
		}
		const cell = cap.cell;
		const tenant = (cell?.tenant ?? 0n).toString();
		const cellId = (cell?.cell ?? 0n).toString();
		const createdAt = Number(cap.createdAt);
		const updatedAt = Number(cap.updatedAt || cap.createdAt);
		try {
			this.sql.exec(
				`INSERT INTO workspace_captures (
				id, project, workspace_id, session_id, node_id,
				tenant, cell, arch, runtime, created_at, updated_at, deleted_at, doc
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULL, ?)
			ON CONFLICT (id) DO UPDATE SET
				project = excluded.project,
				workspace_id = excluded.workspace_id,
				session_id = excluded.session_id,
				node_id = excluded.node_id,
				tenant = excluded.tenant,
				cell = excluded.cell,
				arch = excluded.arch,
				runtime = excluded.runtime,
				updated_at = excluded.updated_at,
				deleted_at = NULL,
				doc = excluded.doc`,
				cap.id,
				cap.project ?? "",
				cap.workspaceId ?? "",
				cap.sessionId ?? "",
				cap.nodeId ?? "",
				tenant,
				cellId,
				cap.arch || cell?.arch || "",
				cap.runtime ?? "",
				createdAt,
				updatedAt,
				marshal(WorkspaceCaptureSchema, cap),
			);
			this.hasActive = true;
		} finally {
			this.activeCellsCache = null;
			this.deletedCellsCache = null;
		}
	}

	get(id: string): WorkspaceCapture | null {
		const row = this.sql.first(
			"SELECT doc FROM workspace_captures WHERE id = ? AND deleted_at IS NULL LIMIT 1",
			id,
		);
		return row ? unmarshal(WorkspaceCaptureSchema, str(row.doc)) : null;
	}

	private ensureHasActive(): boolean {
		if (this.hasActive === null) {
			this.hasActive =
				this.sql.first("SELECT 1 FROM workspace_captures WHERE deleted_at IS NULL LIMIT 1") !==
				undefined;
		}
		return this.hasActive;
	}

	/**
	 * Lists active (non-deleted) resumable captures that have an allocated
	 * bucket-backed cell, newest updated first.
	 */
	list(opts?: { project?: string; sessionId?: string }): WorkspaceCapture[] {
		if (!this.ensureHasActive()) return [];
		const conds = ["deleted_at IS NULL", "cell != '0'"];
		const params: SqlStorageValue[] = [];
		if (opts?.project) {
			conds.push("project = ?");
			params.push(opts.project);
		}
		if (opts?.sessionId) {
			conds.push("session_id = ?");
			params.push(opts.sessionId);
		}
		const out: WorkspaceCapture[] = [];
		for (const r of this.sql.exec(
			`SELECT doc FROM workspace_captures WHERE ${conds.join(" AND ")} ORDER BY updated_at DESC, id DESC`,
			...params,
		)) {
			out.push(unmarshal(WorkspaceCaptureSchema, str(r.doc)));
		}
		return out;
	}

	/**
	 * Updates a tracked capture row from a live Workspace report (CreateWorkspace,
	 * WatchWorkspace, GetWorkspace, PushEvents, or Snapshot) so the controller
	 * records the allocated CladeFS cell and base metadata before any crash can
	 * happen.
	 */
	syncFromWorkspace(ws: Workspace, nodeId: string, arch: string, nowMs: number): void {
		if (!ws.captureId || !ws.captureBase) return;
		const wsCell = ws.cladefsCell;
		if (!wsCell || wsCell.cell === 0n) return;
		const existing = this.get(ws.captureId);
		const prevCell = existing?.cell;
		// Never overwrite a capture with a different workspace if a newer resume
		// already reassigned it elsewhere.
		if (existing?.workspaceId && existing.workspaceId !== ws.id) return;

		const mergedCell = clone(CladefsCellSchema, wsCell);
		if (prevCell && prevCell.fencingToken > mergedCell.fencingToken) {
			mergedCell.fencingToken = prevCell.fencingToken;
		}
		const cellArch = mergedCell.arch || arch || existing?.arch || "";
		if (!mergedCell.arch && cellArch) {
			mergedCell.arch = cellArch;
		}

		const meta = existing?.meta
			? clone(WorkspaceCaptureMetaSchema, existing.meta)
			: create(WorkspaceCaptureMetaSchema);
		if (ws.captureMeta) {
			if (ws.captureMeta.baseKey) meta.baseKey = ws.captureMeta.baseKey;
			if (ws.captureMeta.setupHash) meta.setupHash = ws.captureMeta.setupHash;
			if (Object.keys(ws.captureMeta.stepHashes).length > 0) {
				meta.stepHashes = { ...ws.captureMeta.stepHashes };
			}
			if (ws.captureMeta.scratchEpoch > 0n) meta.scratchEpoch = ws.captureMeta.scratchEpoch;
			if (Object.keys(ws.captureMeta.repos).length > 0) {
				meta.repos = { ...ws.captureMeta.repos };
			}
			if (Object.keys(ws.captureMeta.repoTrees).length > 0) {
				meta.repoTrees = { ...ws.captureMeta.repoTrees };
			}
			if (ws.captureMeta.baseCommitTime > 0n) {
				meta.baseCommitTime = ws.captureMeta.baseCommitTime;
			}
			if (ws.captureMeta.setupRevision !== undefined) {
				meta.setupRevision = ws.captureMeta.setupRevision;
			}
		}
		if (ws.setupRevision !== undefined) {
			meta.setupRevision = ws.setupRevision;
		}
		let maxCommitTime = meta.baseCommitTime;
		for (const r of ws.repos) {
			const commit = r.anchorCommit || r.head || r.baseCommit;
			if (r.repo && commit) {
				meta.repos[r.repo] = commit;
			}
			if (r.repo && r.tree) {
				meta.repoTrees[r.repo] = r.tree;
			}
			if (r.baseCommitTime > maxCommitTime) {
				maxCommitTime = r.baseCommitTime;
			}
		}
		meta.baseCommitTime = maxCommitTime;

		const updated = create(WorkspaceCaptureSchema, {
			id: ws.captureId,
			project: ws.project || existing?.project || "",
			workspaceId: ws.id,
			sessionId: ws.sessionId || existing?.sessionId || "",
			nodeId: nodeId || ws.nodeId || existing?.nodeId || "",
			arch: cellArch,
			runtime: ws.runtime || existing?.runtime || "",
			cell: mergedCell,
			meta,
			createdAt:
				existing?.createdAt && existing.createdAt > 0n ? existing.createdAt : BigInt(nowMs),
			updatedAt: BigInt(nowMs),
		});
		this.put(updated);
	}

	/** Removes a pending capture row once its cell has been published as a SharedBase. */
	completeByCell(tenant: bigint, cell: bigint): boolean {
		if (cell === 0n) return false;
		if (!this.ensureHasActive()) return false;
		if (this.activeCellsCache === null) {
			const keys = new Set<string>();
			for (const r of this.sql.exec(
				"SELECT tenant, cell FROM workspace_captures WHERE deleted_at IS NULL AND cell != '0'",
			)) {
				keys.add(`${str(r.tenant)}\0${str(r.cell)}`);
			}
			this.activeCellsCache = keys;
		}
		const key = `${tenant.toString()}\0${cell.toString()}`;
		if (!this.activeCellsCache.has(key)) return false;
		const cur = this.sql.exec(
			"DELETE FROM workspace_captures WHERE deleted_at IS NULL AND tenant = ? AND cell = ?",
			tenant.toString(),
			cell.toString(),
		);
		if (cur.rowsWritten > 0) {
			this.hasActive = null;
			this.activeCellsCache.delete(key);
		}
		return cur.rowsWritten > 0;
	}

	/** Removes a pending capture row once its workspace reports capture completion. */
	completeByWorkspace(workspaceId: string): boolean {
		if (!workspaceId) return false;
		if (!this.ensureHasActive()) return false;
		const cur = this.sql.exec(
			"DELETE FROM workspace_captures WHERE deleted_at IS NULL AND workspace_id = ?",
			workspaceId,
		);
		if (cur.rowsWritten > 0) {
			this.hasActive = null;
			this.activeCellsCache = null;
		}
		return cur.rowsWritten > 0;
	}

	/** Drops an initial stub row if workspace creation failed before allocating a cell. */
	removeUnallocated(id: string): boolean {
		if (!id) return false;
		if (!this.ensureHasActive()) return false;
		const cur = this.sql.exec(
			"DELETE FROM workspace_captures WHERE id = ? AND cell = '0' AND deleted_at IS NULL",
			id,
		);
		if (cur.rowsWritten > 0) this.hasActive = null;
		return cur.rowsWritten > 0;
	}

	markDeleted(id: string, nowMs: number): boolean {
		const cur = this.sql.exec(
			"UPDATE workspace_captures SET deleted_at = ? WHERE id = ? AND deleted_at IS NULL",
			nowMs,
			id,
		);
		if (cur.rowsWritten > 0) {
			this.hasActive = null;
			this.activeCellsCache = null;
			this.deletedCellsCache = null;
		}
		return cur.rowsWritten > 0;
	}

	remove(id: string): boolean {
		const cur = this.sql.exec("DELETE FROM workspace_captures WHERE id = ?", id);
		if (cur.rowsWritten > 0) {
			this.hasActive = null;
			this.activeCellsCache = null;
			this.deletedCellsCache = null;
		}
		return cur.rowsWritten > 0;
	}

	deletedCellsToRetire(allowedTenant: bigint | null | undefined): CladefsCell[] {
		if (this.deletedCellsCache === null) {
			const cells: CladefsCell[] = [];
			for (const r of this.sql.exec(
				"SELECT doc FROM workspace_captures INDEXED BY workspace_captures_deleted WHERE deleted_at IS NOT NULL AND cell != '0'",
			)) {
				const cell = unmarshal(WorkspaceCaptureSchema, str(r.doc)).cell;
				if (cell !== undefined && cell.cell !== 0n) cells.push(cell);
			}
			this.deletedCellsCache = cells;
		}
		const matched: CladefsCell[] = [];
		for (const c of this.deletedCellsCache) {
			if (allowedTenant !== undefined && allowedTenant !== null && c.tenant !== allowedTenant) {
				continue;
			}
			matched.push(clone(CladefsCellSchema, c));
		}
		return matched;
	}

	confirmRetired(retired: CladefsCell[]): void {
		if (retired.length === 0) return;
		try {
			this.sql.tx(() => {
				for (const c of retired) {
					if (c.cell === 0n) continue;
					this.sql.exec(
						"DELETE FROM workspace_captures WHERE deleted_at IS NOT NULL AND tenant = ? AND cell = ?",
						c.tenant.toString(),
						c.cell.toString(),
					);
				}
			});
		} finally {
			this.deletedCellsCache = null;
		}
	}

	/**
	 * Auto-expires abandoned captures older than `ttlMs`: unallocated stubs are
	 * deleted immediately, while bucket-backed cells get `deleted_at` set so
	 * `deletedCellsToRetire` drains them on the next online worker heartbeat.
	 */
	pruneAbandoned(nowMs: number, ttlMs = ABANDONED_CAPTURE_TTL_MS): number {
		if (!this.ensureHasActive()) return 0;
		const cutoff = nowMs - ttlMs;
		let expired = 0;
		this.sql.tx(() => {
			expired += this.sql.exec(
				"DELETE FROM workspace_captures WHERE deleted_at IS NULL AND cell = '0' AND updated_at < ?",
				cutoff,
			).rowsWritten;
			expired += this.sql.exec(
				"UPDATE workspace_captures SET deleted_at = ? WHERE deleted_at IS NULL AND cell != '0' AND updated_at < ?",
				nowMs,
				cutoff,
			).rowsWritten;
		});
		if (expired > 0) {
			this.hasActive = null;
			this.activeCellsCache = null;
			this.deletedCellsCache = null;
		}
		return expired;
	}

	/** Deletes every workspace capture row and clears all capture caches. */
	wipeAll(): void {
		this.sql.exec("DELETE FROM workspace_captures");
		this.hasActive = false;
		this.activeCellsCache = new Set();
		this.deletedCellsCache = [];
	}
}
