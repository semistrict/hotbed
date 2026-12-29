import { create } from "@bufbuild/protobuf";
import type { HandlerContext, ServiceImpl } from "@connectrpc/connect";
import { getCaller } from "../connect-adapter.ts";
import type { ControllerContext } from "../context.ts";
import { ErrorCode, hotbedError } from "../errors.ts";
import { signFalsimArtifactToken } from "../falsim-artifacts-route.ts";
import {
	DeleteFalsimRootfsResponseSchema,
	FalsimProgressSchema,
	FalsimRootfsSnapshotSchema,
	type FalsimService,
	ListFalsimRootfsResponseSchema,
	ListFalsimRunsResponseSchema,
	PlanFalsimRootfsResponseSchema,
	ReportFalsimShardStatusResponseSchema,
	ResolvedFalsimRootfsSchema,
	WorkerCancelFalsimShardRequestSchema,
	WorkerCommitFalsimRootfsRequestSchema,
	WorkerFalsimShardStatusSchema,
	WorkerGetFalsimShardRequestSchema,
	WorkerMergeFalsimReportsRequestSchema,
	WorkerMergeFalsimReportsResponseSchema,
	WorkerStartFalsimShardRequestSchema,
	type FalsimProgress,
	type FalsimRun,
	type ResolvedFalsimRootfs,
	type WorkerFalsimShardStatus,
} from "../gen/hotbed/v1/hotbed_pb.ts";
import {
	isTerminalFalsimState,
	protoEntriesToStored,
	type StoredRootfsEntry,
} from "../store/falsim.ts";

const FALSIM_L0_CAPABILITY = "falsim-l0";
const FALSIM_ROOTFS_CAPABILITY = "falsim-rootfs";
const ARTIFACT_TOKEN_TTL_MS = 24 * 60 * 60 * 1000;
const ROOTFS_UPLOAD_TOKEN_TTL_MS = 60 * 60 * 1000;
const MAX_INLINE_TAR_BYTES = 4 * 1024 * 1024;
const SHARD_RECONCILE_STALE_MS = 10_000;
const SHARD_OFFLINE_FAIL_MS = 60_000;

function randomId(prefix: string): string {
	const bytes = new Uint8Array(8);
	crypto.getRandomValues(bytes);
	let hex = "";
	for (const b of bytes) hex += b.toString(16).padStart(2, "0");
	return `${prefix}-${hex}`;
}

async function sha256Hex(text: string): Promise<string> {
	const digest = await crypto.subtle.digest("SHA-256", new TextEncoder().encode(text));
	let hex = "";
	for (const b of new Uint8Array(digest)) hex += b.toString(16).padStart(2, "0");
	return hex;
}

function canonicalManifestJson(files: StoredRootfsEntry[], sizeMib: number): string {
	return JSON.stringify({ sizeMib, files });
}

export function diffManifests(
	prev: StoredRootfsEntry[],
	next: StoredRootfsEntry[],
): { uploadPaths: string[]; deletePaths: string[] } {
	const prevMap = new Map<string, StoredRootfsEntry>();
	for (const e of prev) prevMap.set(e.path, e);
	const nextMap = new Map<string, StoredRootfsEntry>();
	for (const e of next) nextMap.set(e.path, e);

	const uploadPaths: string[] = [];
	const deletePaths: string[] = [];

	const entryKind = (e: StoredRootfsEntry): "dir" | "symlink" | "file" =>
		e.isDir ? "dir" : e.symlink ? "symlink" : "file";

	for (const [path, cur] of nextMap) {
		const old = prevMap.get(path);
		if (!old) {
			uploadPaths.push(path);
			continue;
		}
		if (entryKind(old) !== entryKind(cur)) {
			// File/dir/symlink type changes must remove the old entry before extracting the new one.
			deletePaths.push(path);
			uploadPaths.push(path);
			continue;
		}
		if (
			old.sha256 !== cur.sha256 ||
			old.mode !== cur.mode ||
			old.symlink !== cur.symlink ||
			old.isDir !== cur.isDir
		) {
			uploadPaths.push(path);
		}
	}
	for (const path of prevMap.keys()) {
		if (!nextMap.has(path)) {
			deletePaths.push(path);
		}
	}
	uploadPaths.sort();
	deletePaths.sort();
	return { uploadPaths, deletePaths };
}

export function extractSnapshotRefs(specJson: string): string[] {
	const refs = new Set<string>();
	let parsed: { nodes?: Array<{ root?: unknown }> };
	try {
		parsed = JSON.parse(specJson) as { nodes?: Array<{ root?: unknown }> };
	} catch (err) {
		throw hotbedError(
			ErrorCode.InvalidArgs,
			`invalid spec_json: ${err instanceof Error ? err.message : String(err)}`,
		);
	}
	if (Array.isArray(parsed.nodes)) {
		for (const n of parsed.nodes) {
			if (typeof n?.root === "string" && n.root.startsWith("cladefs-snap://")) {
				refs.add(n.root);
			}
		}
	}
	return [...refs];
}

export function aggregateProgress(shards: FalsimRun["shards"], nowMs: number): FalsimProgress {
	let branches = 0n;
	let passed = 0n;
	let failed = 0n;
	let bps = 0;
	let features = 0n;
	let elapsedMs = 0n;
	let active = 0;
	for (const s of shards) {
		if (s.state === "running" || s.state === "queued") active++;
		if (!s.progress) continue;
		branches += s.progress.branches;
		passed += s.progress.passed;
		failed += s.progress.failed;
		bps += s.progress.branchesPerSec;
		if (s.progress.features > features) features = s.progress.features;
		if (s.progress.elapsedMs > elapsedMs) elapsedMs = s.progress.elapsedMs;
	}
	const status =
		shards.length > 1
			? `${branches} branches (${bps.toFixed(1)}/s) across ${shards.length} shards (${active} active)`
			: `${branches} branches (${bps.toFixed(1)}/s), ${features} features, ${failed} failed`;
	return create(FalsimProgressSchema, {
		branches,
		passed,
		failed,
		branchesPerSec: bps,
		features,
		elapsedMs,
		status,
		updatedAt: BigInt(nowMs),
	});
}

export function createFalsimService(
	ctrl: ControllerContext,
	artifactSecret = "",
): ServiceImpl<typeof FalsimService> {
	const publicOrigin = (): string =>
		(ctrl.store.meta.get("public_origin") ?? "https://hotbed.semistrict.com").replace(/\/+$/, "");

	const selectL0Nodes = (arch: string, requestedNode: string, count: number) => {
		const targetArch = arch.trim() || "amd64";
		const all = ctrl.store.fleet
			.list()
			.filter(
				(n) =>
					ctrl.withOnline(n.node).online && ctrl.tunnel.isConnected(n.node.id) && !n.node.draining,
			);
		const capable = all.filter((n) => {
			if (requestedNode && n.node.hostname !== requestedNode && n.node.id !== requestedNode) {
				return false;
			}
			if (!requestedNode && n.node.reserved) return false;
			const res = n.hb?.resources;
			if (!res) return false;
			if (res.arch && res.arch !== targetArch) return false;
			const caps = res.capabilities ?? [];
			return caps.includes(FALSIM_L0_CAPABILITY);
		});
		if (capable.length === 0) {
			throw hotbedError(
				ErrorCode.NotFound,
				requestedNode
					? `node "${requestedNode}" is not online or lacks L0 falsim capability (${FALSIM_L0_CAPABILITY})`
					: `no online bare-metal ${targetArch} nodes with ${FALSIM_L0_CAPABILITY} capability`,
			).withSuggestion(
				"configure system.falsim / system.falsim_kernel / system.falsim_initrd via `hotbed config set` and run `hotbed system upgrade`",
			);
		}
		// Never dispatch onto nodes whose admission controller is actively holding
		// for CPU/memory/disk/cladefs pressure.
		const eligible = capable.filter((n) => !n.hb?.admission?.holding);
		if (eligible.length === 0) {
			const reasons = capable
				.map((n) => `${n.node.hostname}: ${n.hb?.admission?.reason || "admission hold"}`)
				.join("; ");
			throw hotbedError(
				ErrorCode.Conflict,
				`all eligible ${targetArch} ${FALSIM_L0_CAPABILITY} nodes are currently holding new work (${reasons})`,
			);
		}
		// Prefer nodes with the most unreserved memory.
		eligible.sort((a, b) => {
			const aAvail = (a.hb?.resources?.memoryBytes ?? 0n) - (a.hb?.reservedMemoryBytes ?? 0n);
			const bAvail = (b.hb?.resources?.memoryBytes ?? 0n) - (b.hb?.reservedMemoryBytes ?? 0n);
			return aAvail > bAvail ? -1 : aAvail < bAvail ? 1 : 0;
		});
		// Spread shards across distinct nodes first, then round-robin if shards > nodes.
		const picked: typeof eligible = [];
		for (let i = 0; i < count; i++) {
			picked.push(eligible[i % eligible.length]);
		}
		return picked;
	};

	const selectCladefsWorker = (arch: string, requestedNode: string) => {
		const targetArch = arch.trim() || "amd64";
		const all = ctrl.store.fleet
			.list()
			.filter(
				(n) =>
					ctrl.withOnline(n.node).online && ctrl.tunnel.isConnected(n.node.id) && !n.node.draining,
			);
		const eligible = all.filter((n) => {
			if (requestedNode && n.node.hostname !== requestedNode && n.node.id !== requestedNode) {
				return false;
			}
			if (!requestedNode && n.node.reserved) return false;
			const res = n.hb?.resources;
			if (!res || res.os === "darwin") return false;
			if (res.arch && res.arch !== targetArch) return false;
			return (res.capabilities ?? []).includes(FALSIM_ROOTFS_CAPABILITY);
		});
		if (eligible.length === 0) {
			throw hotbedError(
				ErrorCode.NotFound,
				`no online Linux ${targetArch} worker with ${FALSIM_ROOTFS_CAPABILITY} capability available to commit rootfs snapshot`,
			).withSuggestion(
				"wait for Linux workers to upgrade to a build supporting falsim rootfs commits",
			);
		}
		return eligible[0];
	};

	const withArtifactToken = async (run: FalsimRun): Promise<FalsimRun> => {
		if (artifactSecret) {
			run.artifactToken = await signFalsimArtifactToken(
				artifactSecret,
				run.id,
				ctrl.now() + ARTIFACT_TOKEN_TTL_MS,
			);
		}
		return run;
	};

	const applyShardStatus = (st: WorkerFalsimShardStatus, fallbackStartedAt?: number) => {
		ctrl.store.falsim.updateShard({
			runId: st.runId,
			shardIndex: st.shardIndex,
			state: st.state || "running",
			progress: st.progress,
			artifacts: st.artifacts,
			summaryJson: st.summaryJson,
			error: st.error,
			startedAt: Number(st.startedAt) || fallbackStartedAt || undefined,
			finishedAt: Number(st.finishedAt) || undefined,
		});
		const meta = ctrl.store.falsim.getRun(st.runId);
		if (meta && meta.run.shards.length <= 1 && st.summaryJson) {
			ctrl.store.falsim.updateRun(st.runId, { summaryJson: st.summaryJson });
		}
	};

	const maybeFinalizeOrMerge = async (runId: string) => {
		const meta = ctrl.store.falsim.getRun(runId);
		if (!meta) return;
		const { run } = meta;
		if (isTerminalFalsimState(run.state) || run.state === "merging") {
			return;
		}
		const allTerminal = run.shards.every((s) => isTerminalFalsimState(s.state));
		if (!allTerminal) {
			ctrl.store.falsim.updateRun(runId, {
				progress: aggregateProgress(run.shards, ctrl.now()),
			});
			return;
		}
		const now = ctrl.now();
		const progress = aggregateProgress(run.shards, now);
		const allCancelled = run.shards.every((s) => s.state === "cancelled");
		const allCompleted = run.shards.every((s) => s.state === "completed");
		const badShard = run.shards.find((s) => s.state !== "completed");

		if (allCancelled) {
			ctrl.store.falsim.updateRun(runId, {
				state: "cancelled",
				progress,
				error: badShard?.error || "cancelled",
				finishedAt: now,
			});
			return;
		}

		// Single shard: promote shard artifacts directly.
		if (run.shards.length <= 1) {
			const only = run.shards[0];
			const shardState = only?.state === "completed" ? "completed" : "failed";
			ctrl.store.falsim.updateRun(runId, {
				state: shardState,
				progress,
				artifacts: only?.artifacts ?? [],
				error: only?.error ?? "",
				finishedAt: now,
			});
			return;
		}

		// Multi-shard: collect shard report/coverage/repro artifact names.
		const reportNames: string[] = [];
		const coverageNames: string[] = [];
		const reproNames: string[] = [];
		for (const s of run.shards) {
			for (const a of s.artifacts) {
				if (a.name.endsWith("report.json")) reportNames.push(a.name);
				else if (a.name.endsWith("coverage.json")) coverageNames.push(a.name);
				else if (a.name.endsWith("repro.json")) reproNames.push(a.name);
			}
		}

		const missingReports = !allCompleted || reportNames.length < run.shards.length;
		const partialError = badShard
			? `shard ${badShard.shardIndex} ${badShard.state}${badShard.error ? `: ${badShard.error}` : ""}`
			: reportNames.length < run.shards.length
				? `only ${reportNames.length}/${run.shards.length} shards produced report.json`
				: "";

		if (reportNames.length === 0) {
			ctrl.store.falsim.updateRun(runId, {
				state: "failed",
				progress,
				error: partialError || "no shards produced a report.json",
				finishedAt: now,
			});
			return;
		}

		if (!ctrl.store.falsim.updateRun(runId, { state: "merging", progress })) {
			return;
		}
		const token = artifactSecret
			? await signFalsimArtifactToken(artifactSecret, runId, now + ARTIFACT_TOKEN_TTL_MS)
			: "";
		const artifactBase = `${publicOrigin()}/falsim-artifacts/${runId}`;

		try {
			const [merger] = selectL0Nodes(run.arch, "", 1);
			const merged = await ctrl.tunnel.callUnary(
				merger.node.id,
				merger.node.hostname,
				"/hotbed.v1.WorkspaceService/MergeWorkerFalsimReports",
				WorkerMergeFalsimReportsRequestSchema,
				create(WorkerMergeFalsimReportsRequestSchema, {
					runId,
					artifactBaseUrl: artifactBase,
					artifactToken: token,
					shardReportNames: reportNames,
					shardCoverageNames: coverageNames,
					shardReproNames: reproNames,
					wantReportHtml: meta.wantReportHtml,
					wantRepro: meta.wantRepro,
					override: meta.override,
				}),
				WorkerMergeFalsimReportsResponseSchema,
				5 * 60_000,
			);
			// updateRun refuses to overwrite if the run was cancelled while merging.
			ctrl.store.falsim.updateRun(runId, {
				state: missingReports || merged.error ? "failed" : "completed",
				progress,
				artifacts: merged.artifacts,
				summaryJson: merged.summaryJson,
				error: partialError || merged.error,
				finishedAt: ctrl.now(),
			});
		} catch (err) {
			ctrl.store.falsim.updateRun(runId, {
				state: "failed",
				progress,
				error:
					partialError ||
					`merge shard reports: ${err instanceof Error ? err.message : String(err)}`,
				finishedAt: ctrl.now(),
			});
		}
	};

	const reconcileActiveShards = async (runId: string) => {
		const meta = ctrl.store.falsim.getRun(runId);
		if (!meta || isTerminalFalsimState(meta.run.state) || meta.run.state === "merging") {
			return;
		}
		const now = ctrl.now();
		let changed = false;
		for (const s of meta.run.shards) {
			if (isTerminalFalsimState(s.state)) continue;
			const lastSeen = Number(s.progress?.updatedAt || s.startedAt || meta.run.createdAt);
			if (now - lastSeen < SHARD_RECONCILE_STALE_MS) continue;
			const connected = ctrl.tunnel.isConnected(s.nodeId);
			if (!connected) {
				if (now - lastSeen >= SHARD_OFFLINE_FAIL_MS) {
					ctrl.store.falsim.updateShard({
						runId,
						shardIndex: s.shardIndex,
						state: "failed",
						error: `worker ${s.hostname || s.nodeId} disconnected before shard completed`,
						finishedAt: now,
					});
					changed = true;
				}
				continue;
			}
			try {
				const st = await ctrl.tunnel.callUnary(
					s.nodeId,
					s.hostname,
					"/hotbed.v1.WorkspaceService/GetWorkerFalsimShard",
					WorkerGetFalsimShardRequestSchema,
					create(WorkerGetFalsimShardRequestSchema, {
						runId,
						shardIndex: s.shardIndex,
					}),
					WorkerFalsimShardStatusSchema,
					10_000,
				);
				applyShardStatus(st);
				changed = true;
			} catch (err) {
				const msg = err instanceof Error ? err.message : String(err);
				if (msg.includes("not found") || msg.includes("NOT_FOUND")) {
					ctrl.store.falsim.updateShard({
						runId,
						shardIndex: s.shardIndex,
						state: "failed",
						error: `worker ${s.hostname || s.nodeId} no longer tracks shard ${s.shardIndex} (worker restarted)`,
						finishedAt: now,
					});
					changed = true;
				}
			}
		}
		if (changed) {
			await maybeFinalizeOrMerge(runId);
		}
	};

	return {
		async planFalsimRootfs(req, _ctx) {
			const project = req.project.trim();
			const name = req.name.trim();
			if (!project || !name) {
				throw hotbedError(ErrorCode.InvalidArgs, "project and name are required");
			}
			const mintUpload = async () => {
				if (!artifactSecret) return { uploadUrl: "", uploadToken: "" };
				const uploadId = randomId("rootfs");
				const tok = await signFalsimArtifactToken(
					artifactSecret,
					uploadId,
					ctrl.now() + ROOTFS_UPLOAD_TOKEN_TTL_MS,
				);
				return {
					uploadUrl: `${publicOrigin()}/falsim-artifacts/${uploadId}/payload`,
					uploadToken: tok,
				};
			};

			// Raw image publish requests only need a staged R2 upload URL + token.
			if (req.rawImageFormat.trim()) {
				const { uploadUrl, uploadToken } = await mintUpload();
				return create(PlanFalsimRootfsResponseSchema, {
					upToDate: false,
					uploadUrl,
					uploadToken,
				});
			}

			const sizeMib = req.sizeMib > 0 ? req.sizeMib : 512;
			const files = protoEntriesToStored(req.files);
			const manifestSha256 = await sha256Hex(canonicalManifestJson(files, sizeMib));
			const latest = ctrl.store.falsim.latestRootfs(project, name);
			const compatibleBase =
				latest !== null && latest.imageFormat === "ext4" && latest.sizeMib === sizeMib;
			if (compatibleBase && latest.manifestSha256 === manifestSha256) {
				return create(PlanFalsimRootfsResponseSchema, {
					upToDate: true,
					snapshot: latest.snapshot,
					manifestSha256,
				});
			}
			const { uploadUrl, uploadToken } = await mintUpload();
			if (!compatibleBase) {
				return create(PlanFalsimRootfsResponseSchema, {
					upToDate: false,
					uploadPaths: files.map((f) => f.path),
					deletePaths: [],
					manifestSha256,
					uploadUrl,
					uploadToken,
				});
			}
			const { uploadPaths, deletePaths } = diffManifests(latest.files, files);
			return create(PlanFalsimRootfsResponseSchema, {
				upToDate: false,
				baseSnapshotId: latest.snapshot.id,
				baseCell: latest.snapshot.cell,
				uploadPaths,
				deletePaths,
				manifestSha256,
				uploadUrl,
				uploadToken,
			});
		},

		async commitFalsimRootfs(req, ctx: HandlerContext) {
			const project = req.project.trim();
			const name = req.name.trim();
			if (!project || !name) {
				throw hotbedError(ErrorCode.InvalidArgs, "project and name are required");
			}
			const rawFmt = req.rawImageFormat.trim().toLowerCase();
			const imageFormat = rawFmt ? (rawFmt === "ext4" ? "raw-ext4" : rawFmt) : "ext4";
			const sizeMib = req.sizeMib > 0 ? req.sizeMib : 512;
			const files = protoEntriesToStored(req.files);
			const manifestSha256 =
				req.manifestSha256.trim() ||
				(files.length > 0 ? await sha256Hex(canonicalManifestJson(files, sizeMib)) : "");

			let cell = req.cell;
			let sizeBytes = Number(req.sizeBytes);
			let baseCell = undefined;
			const baseSnapshotId = req.baseSnapshotId.trim();

			if (baseSnapshotId) {
				if (rawFmt) {
					throw hotbedError(
						ErrorCode.InvalidArgs,
						"raw image publish cannot specify base_snapshot_id",
					);
				}
				const base = ctrl.store.falsim.getRootfs(baseSnapshotId);
				if (!base) {
					throw hotbedError(
						ErrorCode.Conflict,
						`base rootfs snapshot "${baseSnapshotId}" no longer exists; re-run plan`,
					);
				}
				if (base.imageFormat !== "ext4" || base.sizeMib !== sizeMib) {
					throw hotbedError(
						ErrorCode.Conflict,
						`base rootfs snapshot "${baseSnapshotId}" (${base.imageFormat}, ${base.sizeMib} MiB) is incompatible with target (ext4, ${sizeMib} MiB); re-run plan`,
					);
				}
				baseCell = base.snapshot.cell;
			}

			// If caller did not supply an already-committed CladeFS cell (e.g. direct CLI
			// commit), delegate the ext4/raw import to an online falsim-rootfs worker.
			if (!cell || cell.cell === 0n) {
				if (req.tarData.byteLength > MAX_INLINE_TAR_BYTES) {
					throw hotbedError(
						ErrorCode.InvalidArgs,
						`inline tar_data (${req.tarData.byteLength} bytes) exceeds ${MAX_INLINE_TAR_BYTES}-byte limit; upload via PlanFalsimRootfs upload_url and pass payload_url/payload_token`,
					);
				}
				const worker = selectCladefsWorker(req.arch, req.node.trim());
				const fencingToken = ctrl.store.cladefs.nextFencingToken();
				const built = await ctrl.tunnel.callUnary(
					worker.node.id,
					worker.node.hostname,
					"/hotbed.v1.WorkspaceService/CommitWorkerFalsimRootfs",
					WorkerCommitFalsimRootfsRequestSchema,
					create(WorkerCommitFalsimRootfsRequestSchema, {
						project,
						name,
						sizeMib,
						baseSnapshotId,
						baseCell,
						deletePaths: [...req.deletePaths],
						tarData: req.tarData,
						rawImageFormat: rawFmt,
						fencingToken,
						payloadUrl: req.payloadUrl,
						payloadToken: req.payloadToken,
					}),
					FalsimRootfsSnapshotSchema,
					10 * 60_000,
					ctx.signal,
				);
				cell = built.cell;
				sizeBytes = Number(built.sizeBytes);
			}
			if (!cell || cell.cell === 0n) {
				throw hotbedError(ErrorCode.Internal, "rootfs commit produced an empty CladeFS cell");
			}

			const id = randomId("fsnap");
			const rootHash = await sha256Hex(
				`cladefs-snap:${cell.tenant.toString()}:${cell.cell.toString()}:${cell.version.toString()}:${manifestSha256}`,
			);
			return ctrl.store.falsim.insertRootfs({
				id,
				project,
				name,
				tenant: cell.tenant,
				cell: cell.cell,
				version: cell.version,
				sizeBytes,
				sizeMib,
				imageFormat,
				rootHash,
				manifestSha256,
				files,
				baseSnapshotId,
				createdAt: ctrl.now(),
				createdBy: getCaller(ctx.values)?.login ?? "",
			});
		},

		async getFalsimRootfs(req) {
			const id = req.id.trim();
			if (id) {
				const rec = ctrl.store.falsim.getRootfs(id);
				if (!rec) {
					throw hotbedError(ErrorCode.NotFound, `falsim rootfs snapshot "${id}" not found`);
				}
				return rec.snapshot;
			}
			const project = req.project.trim();
			const name = req.name.trim();
			if (!project || !name) {
				throw hotbedError(ErrorCode.InvalidArgs, "id or (project, name) is required");
			}
			const rec = ctrl.store.falsim.latestRootfs(project, name);
			if (!rec) {
				throw hotbedError(
					ErrorCode.NotFound,
					`no falsim rootfs snapshot found for ${project}/${name}`,
				);
			}
			return rec.snapshot;
		},

		async listFalsimRootfs(req) {
			const snapshots = ctrl.store.falsim.listRootfs(
				req.project.trim(),
				req.name.trim(),
				req.limit,
			);
			return create(ListFalsimRootfsResponseSchema, { snapshots });
		},

		async deleteFalsimRootfs(req) {
			const id = req.id.trim();
			if (!id) {
				throw hotbedError(ErrorCode.InvalidArgs, "id is required");
			}
			const deleted = ctrl.store.falsim.deleteRootfs(id, ctrl.now());
			return create(DeleteFalsimRootfsResponseSchema, { id, deleted });
		},

		async startFalsimRun(req, ctx: HandlerContext) {
			const kind = req.kind.trim() || "explore";
			if (kind !== "explore" && kind !== "run") {
				throw hotbedError(
					ErrorCode.InvalidArgs,
					`invalid kind "${kind}" (want "explore" or "run")`,
				);
			}
			if (!req.specJson.trim()) {
				throw hotbedError(ErrorCode.InvalidArgs, "spec_json is required");
			}
			const shards = kind === "run" ? 1 : Math.max(1, Math.min(req.shards || 1, 32));
			const arch = req.arch.trim() || "amd64";

			// Resolve every cladefs-snap:// reference upfront; fail hard if any is missing.
			const snapRefs = extractSnapshotRefs(req.specJson);
			const resolvedRootfs: ResolvedFalsimRootfs[] = [];
			for (const ref of snapRefs) {
				const rec = ctrl.store.falsim.getRootfs(ref);
				if (!rec) {
					throw hotbedError(ErrorCode.NotFound, `rootfs snapshot "${ref}" not found`);
				}
				resolvedRootfs.push(
					create(ResolvedFalsimRootfsSchema, {
						rootRef: ref,
						rootHash: rec.snapshot.rootHash,
						cell: rec.snapshot.cell,
						sizeBytes: rec.snapshot.sizeBytes,
					}),
				);
			}

			const targets = selectL0Nodes(arch, req.node.trim(), shards);
			const runId = randomId("fsim");
			const now = ctrl.now();
			const artifactToken = artifactSecret
				? await signFalsimArtifactToken(artifactSecret, runId, now + ARTIFACT_TOKEN_TTL_MS)
				: "";
			const uploadBase = `${publicOrigin()}/falsim-artifacts/${runId}`;

			ctrl.store.falsim.createRun({
				id: runId,
				project: req.project.trim(),
				sessionId: req.sessionId.trim(),
				kind,
				specJson: req.specJson,
				optionsJson: req.optionsJson || "{}",
				knownProbes: [...req.knownProbes],
				override: req.override,
				shardsRequested: shards,
				arch,
				requestedNode: req.node.trim(),
				memBytes: Number(req.memBytes),
				wantReportHtml: req.wantReportHtml,
				wantRepro: req.wantRepro,
				createdAt: now,
				createdBy: getCaller(ctx.values)?.login ?? "",
				shards: targets.map((t, i) => ({
					shardIndex: i,
					shardCount: shards,
					nodeId: t.node.id,
					hostname: t.node.hostname,
				})),
			});

			// Dispatch all shards in parallel to their chosen bare-metal L0 workers.
			await Promise.all(
				targets.map(async (target, idx) => {
					try {
						const st = await ctrl.tunnel.callUnary(
							target.node.id,
							target.node.hostname,
							"/hotbed.v1.WorkspaceService/StartWorkerFalsimShard",
							WorkerStartFalsimShardRequestSchema,
							create(WorkerStartFalsimShardRequestSchema, {
								runId,
								shardIndex: idx,
								shardCount: shards,
								kind,
								specJson: req.specJson,
								optionsJson: req.optionsJson,
								knownProbes: [...req.knownProbes],
								memBytes: req.memBytes,
								cpus: req.cpus,
								timeoutSeconds: req.timeoutSeconds,
								override: req.override,
								wantReportHtml: req.wantReportHtml,
								wantRepro: req.wantRepro,
								resolvedRootfs,
								artifactUploadBaseUrl: uploadBase,
								artifactToken,
							}),
							WorkerFalsimShardStatusSchema,
							60_000,
							ctx.signal,
						);
						applyShardStatus(st, now);
					} catch (err) {
						ctrl.store.falsim.updateShard({
							runId,
							shardIndex: idx,
							state: "failed",
							error: err instanceof Error ? err.message : String(err),
							finishedAt: ctrl.now(),
						});
					}
				}),
			);

			await maybeFinalizeOrMerge(runId);
			const finalRun = ctrl.store.falsim.getRun(runId)!.run;
			return withArtifactToken(finalRun);
		},

		async getFalsimRun(req) {
			const id = req.id.trim();
			const meta = ctrl.store.falsim.getRun(id);
			if (!meta) {
				throw hotbedError(ErrorCode.NotFound, `falsim run "${req.id}" not found`);
			}
			if (!isTerminalFalsimState(meta.run.state) && meta.run.state !== "merging") {
				await reconcileActiveShards(id);
			}
			const latest = ctrl.store.falsim.getRun(id)!;
			return withArtifactToken(latest.run);
		},

		async listFalsimRuns(req) {
			const runs = ctrl.store.falsim.listRuns(
				req.project.trim(),
				req.sessionId.trim(),
				req.state.trim(),
				req.limit,
			);
			return create(ListFalsimRunsResponseSchema, { runs });
		},

		async cancelFalsimRun(req, ctx) {
			const meta = ctrl.store.falsim.getRun(req.id.trim());
			if (!meta) {
				throw hotbedError(ErrorCode.NotFound, `falsim run "${req.id}" not found`);
			}
			if (isTerminalFalsimState(meta.run.state)) {
				return withArtifactToken(meta.run);
			}
			await Promise.all(
				meta.run.shards
					.filter((s) => !isTerminalFalsimState(s.state))
					.map(async (s) => {
						try {
							await ctrl.tunnel.callUnary(
								s.nodeId,
								s.hostname,
								"/hotbed.v1.WorkspaceService/CancelWorkerFalsimShard",
								WorkerCancelFalsimShardRequestSchema,
								create(WorkerCancelFalsimShardRequestSchema, {
									runId: meta.run.id,
									shardIndex: s.shardIndex,
									reason: "cancelled by caller",
								}),
								WorkerFalsimShardStatusSchema,
								15_000,
								ctx.signal,
							);
						} catch {
							// Best-effort cancellation if worker is offline.
						}
						ctrl.store.falsim.updateShard({
							runId: meta.run.id,
							shardIndex: s.shardIndex,
							state: "cancelled",
							error: "cancelled",
							finishedAt: ctrl.now(),
						});
					}),
			);
			ctrl.store.falsim.updateRun(meta.run.id, {
				state: "cancelled",
				error: "cancelled",
				finishedAt: ctrl.now(),
			});
			return withArtifactToken(ctrl.store.falsim.getRun(meta.run.id)!.run);
		},

		async reportFalsimShardStatus(req) {
			const st = req.status;
			if (!st || !st.runId) {
				throw hotbedError(ErrorCode.InvalidArgs, "status.run_id is required");
			}
			const meta = ctrl.store.falsim.getRun(st.runId);
			if (!meta) {
				return create(ReportFalsimShardStatusResponseSchema);
			}
			applyShardStatus(st);
			// Promote single-shard completion synchronously (pure SQLite, zero network)
			// so immediate GetFalsimRun sees final state + artifacts; multi-shard merges
			// run in waitUntil since they invoke MergeWorkerFalsimReports over a tunnel.
			if (meta.run.shards.length <= 1) {
				await maybeFinalizeOrMerge(st.runId);
			} else {
				ctrl.waitUntil(maybeFinalizeOrMerge(st.runId));
			}
			return create(ReportFalsimShardStatusResponseSchema);
		},
	};
}
