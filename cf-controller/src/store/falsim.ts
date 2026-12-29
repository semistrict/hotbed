import { and, desc, eq, isNull } from "drizzle-orm";
import { create, fromJsonString, toJsonString } from "@bufbuild/protobuf";
import {
	CladefsCellSchema,
	FalsimArtifactOverrideSchema,
	FalsimArtifactSchema,
	FalsimProgressSchema,
	FalsimRootfsSnapshotSchema,
	FalsimRunSchema,
	FalsimShardSchema,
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
	files: StoredRootfsEntry[];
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

	constructor(sql: SqlKernel) {
		this.sql = sql;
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
		try {
			files = JSON.parse(row.manifestJson) as StoredRootfsEntry[];
		} catch {
			files = [];
		}
		return {
			snapshot: rowToRootfsSnapshot(row),
			manifestSha256: row.manifestSha256,
			files,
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
		try {
			files = JSON.parse(row.manifestJson) as StoredRootfsEntry[];
		} catch {
			files = [];
		}
		return {
			snapshot: rowToRootfsSnapshot(row),
			manifestSha256: row.manifestSha256,
			files,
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
		tenant: number;
		cell: number;
		version: number;
		sizeBytes: number;
		rootHash: string;
		manifestSha256: string;
		files: StoredRootfsEntry[];
		baseSnapshotId: string;
		createdAt: number;
		createdBy: string;
	}): FalsimRootfsSnapshot {
		this.sql.db
			.insert(falsimRootfsSnapshots)
			.values({
				id: input.id,
				project: input.project,
				name: input.name,
				tenant: input.tenant,
				cell: input.cell,
				version: input.version,
				sizeBytes: input.sizeBytes,
				rootHash: input.rootHash,
				manifestSha256: input.manifestSha256,
				manifestJson: JSON.stringify(input.files),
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
						state: "running",
						startedAt: input.createdAt,
					})
					.run();
			}
		});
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
		const patch: Partial<typeof falsimRunShards.$inferInsert> = {
			state: input.state,
		};
		if (input.progress) {
			patch.progressJson = toJsonString(FalsimProgressSchema, input.progress);
		}
		if (input.artifacts && input.artifacts.length > 0) {
			patch.artifactsJson = serializeArtifacts(input.artifacts);
		}
		if (input.summaryJson) {
			patch.summaryJson = input.summaryJson;
		}
		if (input.error !== undefined) {
			patch.error = input.error;
		}
		if (input.startedAt) {
			patch.startedAt = input.startedAt;
		}
		if (input.finishedAt) {
			patch.finishedAt = input.finishedAt;
		}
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

	updateRun(
		id: string,
		patch: {
			state?: string;
			progress?: FalsimProgress;
			summaryJson?: string;
			artifacts?: readonly FalsimArtifact[];
			error?: string;
			finishedAt?: number;
		},
	): void {
		const values: Partial<typeof falsimRuns.$inferInsert> = {};
		if (patch.state !== undefined) values.state = patch.state;
		if (patch.progress !== undefined) {
			values.progressJson = toJsonString(FalsimProgressSchema, patch.progress);
		}
		if (patch.summaryJson !== undefined) values.summaryJson = patch.summaryJson;
		if (patch.artifacts !== undefined) values.artifactsJson = serializeArtifacts(patch.artifacts);
		if (patch.error !== undefined) values.error = patch.error;
		if (patch.finishedAt !== undefined) values.finishedAt = patch.finishedAt;
		this.sql.db.update(falsimRuns).set(values).where(eq(falsimRuns.id, id)).run();
	}
}

export function protoEntriesToStored(entries: readonly FalsimRootfsEntry[]): StoredRootfsEntry[] {
	return entries
		.map((e) => ({
			path: e.path.replace(/^\/+/, "").replace(/^\.\//, ""),
			sha256: e.sha256.toLowerCase(),
			mode: e.mode,
			size: Number(e.size),
			symlink: e.symlink,
			isDir: e.isDir,
		}))
		.filter((e) => e.path !== "" && e.path !== ".")
		.sort((a, b) => (a.path < b.path ? -1 : a.path > b.path ? 1 : 0));
}
