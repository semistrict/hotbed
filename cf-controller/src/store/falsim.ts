import { and, desc, eq, isNotNull, isNull, notInArray } from "drizzle-orm";
import { clone, create, fromJsonString, toJsonString } from "@bufbuild/protobuf";
import {
	CladefsCellSchema,
	FalsimArtifactOverrideSchema,
	FalsimArtifactSchema,
	FalsimProgressSchema,
	FalsimRootfsSnapshotSchema,
	FalsimRunSchema,
	FalsimShardSchema,
	type CladefsCell,
	type FalsimArtifact,
	type FalsimArtifactOverride,
	type FalsimProgress,
	type FalsimRootfsEntry,
	type FalsimRootfsSnapshot,
	type FalsimRun,
	type FalsimShard,
} from "../gen/hotbed/v1/hotbed_pb.ts";
import { falsimRootfsSnapshots, falsimRuns, falsimRunShards } from "../db/schema.ts";
import type { SqlKernel } from "./kernel.ts";

export interface StoredRootfsEntry {
	path: string;
	sha256: string;
	mode: number;
	size: number;
	symlink: string;
	isDir: boolean;
}

export interface StoredRootfsRecord {
	snapshot: FalsimRootfsSnapshot;
	manifestSha256: string;
	imageFormat: string;
	sizeMib: number;
	files: StoredRootfsEntry[];
	manifestR2Key: string;
}

export interface StoredFalsimRunMeta {
	run: FalsimRun;
	specJson: string;
	optionsJson: string;
	knownProbes: string[];
	override?: FalsimArtifactOverride;
	wantReportHtml: boolean;
	wantRepro: boolean;
	memBytes: number;
}

const TERMINAL_STATES = new Set(["completed", "failed", "cancelled"]);

export function isTerminalFalsimState(state: string): boolean {
	return TERMINAL_STATES.has(state);
}

function rowToRootfsSnapshot(row: typeof falsimRootfsSnapshots.$inferSelect): FalsimRootfsSnapshot {
	return create(FalsimRootfsSnapshotSchema, {
		id: row.id,
		project: row.project,
		name: row.name,
		rootRef: `cladefs-snap://${row.id}`,
		rootHash: row.rootHash,
		cell: create(CladefsCellSchema, {
			tenant: BigInt(row.tenant),
			cell: BigInt(row.cell),
			version: BigInt(row.version),
		}),
		sizeBytes: BigInt(row.sizeBytes),
		baseSnapshotId: row.baseSnapshotId,
		fileCount: row.fileCount,
		createdAt: BigInt(row.createdAt),
		createdBy: row.createdBy,
		imageFormat: row.imageFormat || "ext4",
		sizeMib: row.sizeMib || 512,
	});
}

function parseArtifacts(raw: string): FalsimArtifact[] {
	if (!raw) return [];
	try {
		const arr = JSON.parse(raw) as unknown[];
		if (!Array.isArray(arr)) return [];
		return arr.map((item) =>
			fromJsonString(FalsimArtifactSchema, JSON.stringify(item), { ignoreUnknownFields: true }),
		);
	} catch {
		return [];
	}
}

function serializeArtifacts(arts: readonly FalsimArtifact[]): string {
	return JSON.stringify(arts.map((a) => JSON.parse(toJsonString(FalsimArtifactSchema, a))));
}

function parseProgress(raw: string): FalsimProgress | undefined {
	if (!raw) return undefined;
	try {
		return fromJsonString(FalsimProgressSchema, raw, { ignoreUnknownFields: true });
	} catch {
		return undefined;
	}
}

function rowToShard(row: typeof falsimRunShards.$inferSelect): FalsimShard {
	return create(FalsimShardSchema, {
		shardIndex: row.shardIndex,
		shardCount: row.shardCount,
		nodeId: row.nodeId,
		hostname: row.hostname,
		state: row.state,
		progress: parseProgress(row.progressJson),
		artifacts: parseArtifacts(row.artifactsJson),
		error: row.error,
		startedAt: BigInt(row.startedAt ?? 0),
		finishedAt: BigInt(row.finishedAt ?? 0),
	});
}

function rowToRun(row: typeof falsimRuns.$inferSelect, shards: FalsimShard[]): FalsimRun {
	return create(FalsimRunSchema, {
		id: row.id,
		project: row.project,
		sessionId: row.sessionId,
		kind: row.kind,
		state: row.state,
		shardsRequested: row.shardsRequested,
		arch: row.arch,
		progress: parseProgress(row.progressJson),
		summaryJson: row.summaryJson,
		artifacts: parseArtifacts(row.artifactsJson),
		shards,
		error: row.error,
		createdAt: BigInt(row.createdAt),
		startedAt: BigInt(row.startedAt ?? 0),
		finishedAt: BigInt(row.finishedAt ?? 0),
		createdBy: row.createdBy,
	});
}

export class FalsimStore {
	private readonly sql: SqlKernel;
	/** Cached non-terminal falsim run IDs for zero-read steady-state maintenance passes. */
	private activeRunIdsCache: string[] | null = null;

	constructor(sql: SqlKernel) {
		this.sql = sql;
		this.sql.onRollback(() => {
			this.activeRunIdsCache = null;
		});
	}

	getRootfs(id: string): StoredRootfsRecord | null {
		const cleanId = id.replace(/^cladefs-snap:\/\//, "").trim();
		if (!cleanId) return null;
		const row = this.sql.db
			.select()
			.from(falsimRootfsSnapshots)
			.where(and(eq(falsimRootfsSnapshots.id, cleanId), isNull(falsimRootfsSnapshots.deletedAt)))
			.get();
		if (!row) return null;
		let files: StoredRootfsEntry[] = [];
		let manifestR2Key = "";
		if (row.manifestJson.startsWith("r2:")) {
			manifestR2Key = row.manifestJson.slice(3);
		} else {
			try {
				files = JSON.parse(row.manifestJson) as StoredRootfsEntry[];
			} catch {
				files = [];
			}
		}
		return {
			snapshot: rowToRootfsSnapshot(row),
			manifestSha256: row.manifestSha256,
			imageFormat: row.imageFormat || "ext4",
			sizeMib: row.sizeMib || 512,
			files,
			manifestR2Key,
		};
	}

	latestRootfs(project: string, name: string): StoredRootfsRecord | null {
		const row = this.sql.db
			.select()
			.from(falsimRootfsSnapshots)
			.where(
				and(
					eq(falsimRootfsSnapshots.project, project),
					eq(falsimRootfsSnapshots.name, name),
					isNull(falsimRootfsSnapshots.deletedAt),
				),
			)
			.orderBy(desc(falsimRootfsSnapshots.createdAt))
			.limit(1)
			.get();
		if (!row) return null;
		let files: StoredRootfsEntry[] = [];
		let manifestR2Key = "";
		if (row.manifestJson.startsWith("r2:")) {
			manifestR2Key = row.manifestJson.slice(3);
		} else {
			try {
				files = JSON.parse(row.manifestJson) as StoredRootfsEntry[];
			} catch {
				files = [];
			}
		}
		return {
			snapshot: rowToRootfsSnapshot(row),
			manifestSha256: row.manifestSha256,
			imageFormat: row.imageFormat || "ext4",
			sizeMib: row.sizeMib || 512,
			files,
			manifestR2Key,
		};
	}

	listRootfs(project: string, name: string, limit = 50): FalsimRootfsSnapshot[] {
		const conds = [isNull(falsimRootfsSnapshots.deletedAt)];
		if (project) conds.push(eq(falsimRootfsSnapshots.project, project));
		if (name) conds.push(eq(falsimRootfsSnapshots.name, name));
		const rows = this.sql.db
			.select()
			.from(falsimRootfsSnapshots)
			.where(and(...conds))
			.orderBy(desc(falsimRootfsSnapshots.createdAt))
			.limit(Math.max(1, Math.min(limit || 50, 200)))
			.all();
		return rows.map(rowToRootfsSnapshot);
	}

	insertRootfs(input: {
		id: string;
		project: string;
		name: string;
		tenant: bigint;
		cell: bigint;
		version: bigint;
		sizeBytes: number;
		sizeMib: number;
		imageFormat: string;
		rootHash: string;
		manifestSha256: string;
		files: StoredRootfsEntry[];
		manifestR2Key?: string;
		baseSnapshotId: string;
		createdAt: number;
		createdBy: string;
	}): FalsimRootfsSnapshot {
		const manifestColumn = input.manifestR2Key
			? `r2:${input.manifestR2Key}`
			: JSON.stringify(input.files);
		this.sql.db
			.insert(falsimRootfsSnapshots)
			.values({
				id: input.id,
				project: input.project,
				name: input.name,
				tenant: input.tenant.toString(),
				cell: input.cell.toString(),
				version: input.version.toString(),
				sizeBytes: input.sizeBytes,
				sizeMib: input.sizeMib,
				imageFormat: input.imageFormat || "ext4",
				rootHash: input.rootHash,
				manifestSha256: input.manifestSha256,
				manifestJson: manifestColumn,
				baseSnapshotId: input.baseSnapshotId,
				fileCount: input.files.length,
				createdAt: input.createdAt,
				createdBy: input.createdBy,
				deletedAt: null,
			})
			.run();
		return this.getRootfs(input.id)!.snapshot;
	}

	deleteRootfs(id: string, now: number): boolean {
		const cleanId = id.replace(/^cladefs-snap:\/\//, "").trim();
		const existing = this.getRootfs(cleanId);
		if (!existing) return false;
		this.sql.db
			.update(falsimRootfsSnapshots)
			.set({ deletedAt: now })
			.where(eq(falsimRootfsSnapshots.id, cleanId))
			.run();
		return true;
	}

	/**
	 * Resolves all snapshot IDs referenced by `specJson` (including deleted ones
	 * still backing an active run) so GC and retirement keep their cells alive.
	 */
	referencedCellsForSpec(specJson: string): Array<{ tenant: string; cell: string }> {
		const out: Array<{ tenant: string; cell: string }> = [];
		let parsed: {
			nodes?: Array<{ root?: unknown }>;
			spec?: { nodes?: Array<{ root?: unknown }> };
		};
		try {
			parsed = JSON.parse(specJson) as typeof parsed;
		} catch {
			return out;
		}
		const seen = new Set<string>();
		for (const nodes of [parsed.nodes, parsed.spec?.nodes]) {
			if (!Array.isArray(nodes)) continue;
			for (const n of nodes) {
				if (typeof n?.root !== "string" || !n.root.startsWith("cladefs-snap://")) continue;
				const id = n.root.slice("cladefs-snap://".length).trim();
				if (!id || seen.has(id)) continue;
				seen.add(id);
				const row = this.sql.db
					.select({ tenant: falsimRootfsSnapshots.tenant, cell: falsimRootfsSnapshots.cell })
					.from(falsimRootfsSnapshots)
					.where(eq(falsimRootfsSnapshots.id, id))
					.get();
				if (row && row.cell !== "0") {
					out.push({ tenant: row.tenant, cell: row.cell });
				}
			}
		}
		return out;
	}

	/**
	 * Returns deleted Falsim rootfs CladeFS cells that are no longer referenced by
	 * any live snapshot or active Falsim run, ready for heartbeat retirement.
	 */
	deletedCellsToRetire(allowedTenant: bigint | null | undefined): CladefsCell[] {
		const deleted = this.sql.db
			.select({
				tenant: falsimRootfsSnapshots.tenant,
				cell: falsimRootfsSnapshots.cell,
				version: falsimRootfsSnapshots.version,
			})
			.from(falsimRootfsSnapshots)
			.where(isNotNull(falsimRootfsSnapshots.deletedAt))
			.all();
		if (deleted.length === 0) return [];

		const liveKeys = new Set<string>();
		for (const r of this.sql.db
			.select({ tenant: falsimRootfsSnapshots.tenant, cell: falsimRootfsSnapshots.cell })
			.from(falsimRootfsSnapshots)
			.where(isNull(falsimRootfsSnapshots.deletedAt))
			.all()) {
			liveKeys.add(`${r.tenant}/${r.cell}`);
		}
		for (const r of this.sql.db
			.select({ specJson: falsimRuns.specJson, state: falsimRuns.state })
			.from(falsimRuns)
			.all()) {
			if (isTerminalFalsimState(r.state)) continue;
			for (const ref of this.referencedCellsForSpec(r.specJson)) {
				liveKeys.add(`${ref.tenant}/${ref.cell}`);
			}
		}

		const seen = new Set<string>();
		const out: CladefsCell[] = [];
		for (const r of deleted) {
			const key = `${r.tenant}/${r.cell}`;
			if (r.cell === "0" || liveKeys.has(key) || seen.has(key)) continue;
			seen.add(key);
			const tenant = BigInt(r.tenant);
			const cell = BigInt(r.cell);
			if (allowedTenant !== undefined && allowedTenant !== null && tenant !== allowedTenant) {
				continue;
			}
			out.push(
				clone(
					CladefsCellSchema,
					create(CladefsCellSchema, {
						tenant,
						cell,
						version: BigInt(r.version),
					}),
				),
			);
		}
		return out;
	}

	confirmRetired(retired: CladefsCell[]): void {
		if (retired.length === 0) return;
		this.sql.tx(() => {
			for (const c of retired) {
				if (c.cell === 0n) continue;
				this.sql.db
					.delete(falsimRootfsSnapshots)
					.where(
						and(
							isNotNull(falsimRootfsSnapshots.deletedAt),
							eq(falsimRootfsSnapshots.tenant, c.tenant.toString()),
							eq(falsimRootfsSnapshots.cell, c.cell.toString()),
						),
					)
					.run();
			}
		});
	}

	wipeAllRootfs(): void {
		this.sql.db.delete(falsimRootfsSnapshots).run();
	}

	createRun(input: {
		id: string;
		project: string;
		sessionId: string;
		kind: string;
		specJson: string;
		optionsJson: string;
		knownProbes: string[];
		override?: FalsimArtifactOverride;
		shardsRequested: number;
		arch: string;
		requestedNode: string;
		memBytes: number;
		wantReportHtml: boolean;
		wantRepro: boolean;
		createdAt: number;
		createdBy: string;
		shards: Array<{ shardIndex: number; shardCount: number; nodeId: string; hostname: string }>;
	}): FalsimRun {
		this.sql.tx(() => {
			this.sql.db
				.insert(falsimRuns)
				.values({
					id: input.id,
					project: input.project,
					sessionId: input.sessionId,
					kind: input.kind,
					state: "running",
					specJson: input.specJson,
					optionsJson: input.optionsJson,
					knownProbesJson: JSON.stringify(input.knownProbes),
					overrideJson: input.override
						? toJsonString(FalsimArtifactOverrideSchema, input.override)
						: "",
					shardsRequested: input.shardsRequested,
					arch: input.arch,
					requestedNode: input.requestedNode,
					memBytes: input.memBytes,
					wantReportHtml: input.wantReportHtml ? 1 : 0,
					wantRepro: input.wantRepro ? 1 : 0,
					createdAt: input.createdAt,
					startedAt: input.createdAt,
					createdBy: input.createdBy,
				})
				.run();
			for (const s of input.shards) {
				this.sql.db
					.insert(falsimRunShards)
					.values({
						runId: input.id,
						shardIndex: s.shardIndex,
						shardCount: s.shardCount,
						nodeId: s.nodeId,
						hostname: s.hostname,
						state: "dispatching",
						startedAt: input.createdAt,
					})
					.run();
			}
		});
		this.activeRunIdsCache = null;
		return this.getRun(input.id)!.run;
	}

	getRun(id: string): StoredFalsimRunMeta | null {
		const row = this.sql.db.select().from(falsimRuns).where(eq(falsimRuns.id, id)).get();
		if (!row) return null;
		const shardRows = this.sql.db
			.select()
			.from(falsimRunShards)
			.where(eq(falsimRunShards.runId, id))
			.all()
			.sort((a, b) => a.shardIndex - b.shardIndex);
		let knownProbes: string[] = [];
		try {
			knownProbes = JSON.parse(row.knownProbesJson) as string[];
		} catch {
			knownProbes = [];
		}
		let override: FalsimArtifactOverride | undefined;
		if (row.overrideJson) {
			try {
				override = fromJsonString(FalsimArtifactOverrideSchema, row.overrideJson, {
					ignoreUnknownFields: true,
				});
			} catch {
				override = undefined;
			}
		}
		return {
			run: rowToRun(row, shardRows.map(rowToShard)),
			specJson: row.specJson,
			optionsJson: row.optionsJson,
			knownProbes,
			override,
			wantReportHtml: row.wantReportHtml !== 0,
			wantRepro: row.wantRepro !== 0,
			memBytes: row.memBytes,
		};
	}

	private ensureActiveRunIds(): string[] {
		if (this.activeRunIdsCache === null) {
			const rows = this.sql.db
				.select({ id: falsimRuns.id })
				.from(falsimRuns)
				.where(notInArray(falsimRuns.state, ["completed", "failed", "cancelled"]))
				.orderBy(desc(falsimRuns.createdAt))
				.limit(200)
				.all();
			this.activeRunIdsCache = rows.map((r) => r.id);
		}
		return this.activeRunIdsCache;
	}

	hasActiveRuns(): boolean {
		return this.ensureActiveRunIds().length > 0;
	}

	listActiveRunIds(limit = 50): string[] {
		return this.ensureActiveRunIds().slice(0, limit);
	}

	listRuns(project: string, sessionId: string, state: string, limit = 50): FalsimRun[] {
		const conds = [];
		if (project) conds.push(eq(falsimRuns.project, project));
		if (sessionId) conds.push(eq(falsimRuns.sessionId, sessionId));
		if (state) conds.push(eq(falsimRuns.state, state));
		const rows = this.sql.db
			.select()
			.from(falsimRuns)
			.where(conds.length > 0 ? and(...conds) : undefined)
			.orderBy(desc(falsimRuns.createdAt))
			.limit(Math.max(1, Math.min(limit || 50, 200)))
			.all();
		return rows.map((row) => {
			const shardRows = this.sql.db
				.select()
				.from(falsimRunShards)
				.where(eq(falsimRunShards.runId, row.id))
				.all()
				.sort((a, b) => a.shardIndex - b.shardIndex);
			return rowToRun(row, shardRows.map(rowToShard));
		});
	}

	/**
	 * Reassigns a non-terminal shard to another worker node during dispatch
	 * failover (e.g. when the initially selected node rejects due to stale
	 * heartbeat memory budget). Must be called before dispatching to the new node
	 * so worker status callbacks authorize cleanly.
	 */
	reassignShard(runId: string, shardIndex: number, nodeId: string, hostname: string): void {
		this.sql.db
			.update(falsimRunShards)
			.set({ nodeId, hostname })
			.where(
				and(
					eq(falsimRunShards.runId, runId),
					eq(falsimRunShards.shardIndex, shardIndex),
					notInArray(falsimRunShards.state, ["completed", "failed", "cancelled"]),
				),
			)
			.run();
	}

	/**
	 * Monotonically updates one shard. Once a shard reaches a terminal state
	 * (completed, failed, cancelled), non-terminal updates or conflicting terminal
	 * transitions are ignored so late progress or out-of-order RPC replies never
	 * clobber finished results.
	 */
	updateShard(input: {
		runId: string;
		shardIndex: number;
		state: string;
		progress?: FalsimProgress;
		artifacts?: readonly FalsimArtifact[];
		summaryJson?: string;
		error?: string;
		startedAt?: number;
		finishedAt?: number;
	}): void {
		const existing = this.sql.db
			.select()
			.from(falsimRunShards)
			.where(
				and(
					eq(falsimRunShards.runId, input.runId),
					eq(falsimRunShards.shardIndex, input.shardIndex),
				),
			)
			.get();
		if (!existing) return;

		const alreadyTerminal = isTerminalFalsimState(existing.state);
		if (alreadyTerminal && input.state !== existing.state) {
			return;
		}
		if (alreadyTerminal && !isTerminalFalsimState(input.state)) {
			return;
		}

		const patch: Partial<typeof falsimRunShards.$inferInsert> = {};
		if (!alreadyTerminal && input.state) {
			patch.state = input.state;
		}
		if (input.progress && !alreadyTerminal) {
			patch.progressJson = toJsonString(FalsimProgressSchema, input.progress);
		}
		if (input.artifacts && input.artifacts.length > 0) {
			patch.artifactsJson = serializeArtifacts(input.artifacts);
		}
		if (input.summaryJson) {
			patch.summaryJson = input.summaryJson;
		}
		if (input.error !== undefined && (input.error !== "" || !alreadyTerminal)) {
			patch.error =
				input.error.length > 16_384 ? `${input.error.slice(0, 16_384)}...[truncated]` : input.error;
		}
		if (input.startedAt && (!existing.startedAt || existing.startedAt === 0)) {
			patch.startedAt = input.startedAt;
		}
		if (input.finishedAt && (!existing.finishedAt || existing.finishedAt === 0)) {
			patch.finishedAt = input.finishedAt;
		}
		if (Object.keys(patch).length === 0) return;

		this.sql.db
			.update(falsimRunShards)
			.set(patch)
			.where(
				and(
					eq(falsimRunShards.runId, input.runId),
					eq(falsimRunShards.shardIndex, input.shardIndex),
				),
			)
			.run();
	}

	/**
	 * Monotonically updates a run. Terminal runs (completed, failed, cancelled)
	 * are immutable and never overwritten by late callbacks or in-flight merges.
	 */
	updateRun(
		id: string,
		input: {
			state?: string;
			progress?: FalsimProgress;
			summaryJson?: string;
			artifacts?: readonly FalsimArtifact[];
			error?: string;
			startedAt?: number;
			finishedAt?: number;
		},
	): boolean {
		const existing = this.sql.db
			.select({ state: falsimRuns.state })
			.from(falsimRuns)
			.where(eq(falsimRuns.id, id))
			.get();
		if (!existing || isTerminalFalsimState(existing.state)) {
			return false;
		}
		const patch: Partial<typeof falsimRuns.$inferInsert> = {};
		if (input.state !== undefined) patch.state = input.state;
		if (input.progress !== undefined) {
			patch.progressJson = toJsonString(FalsimProgressSchema, input.progress);
		}
		if (input.summaryJson !== undefined) patch.summaryJson = input.summaryJson;
		if (input.artifacts !== undefined) patch.artifactsJson = serializeArtifacts(input.artifacts);
		if (input.error !== undefined) {
			patch.error =
				input.error.length > 16_384 ? `${input.error.slice(0, 16_384)}...[truncated]` : input.error;
		}
		if (input.startedAt !== undefined) patch.startedAt = input.startedAt;
		if (input.finishedAt !== undefined) patch.finishedAt = input.finishedAt;
		if (Object.keys(patch).length === 0) return true;
		this.sql.db.update(falsimRuns).set(patch).where(eq(falsimRuns.id, id)).run();
		if (input.state !== undefined) {
			this.activeRunIdsCache = null;
		}
		return true;
	}
}

export function protoEntriesToStored(entries: readonly FalsimRootfsEntry[]): StoredRootfsEntry[] {
	return [...entries]
		.map((e) => ({
			path: e.path.replace(/^\/+/, ""),
			sha256: e.sha256.toLowerCase(),
			mode: e.mode,
			size: Number(e.size),
			symlink: e.symlink,
			isDir: e.isDir,
		}))
		.sort((a, b) => (a.path < b.path ? -1 : a.path > b.path ? 1 : 0));
}
