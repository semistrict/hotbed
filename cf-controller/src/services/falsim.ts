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
	WorkerMergeFalsimReportsRequestSchema,
	WorkerMergeFalsimReportsResponseSchema,
	WorkerStartFalsimShardRequestSchema,
	type FalsimProgress,
	type FalsimRun,
	type ResolvedFalsimRootfs,
} from "../gen/hotbed/v1/hotbed_pb.ts";
import { protoEntriesToStored, type StoredRootfsEntry } from "../store/falsim.ts";

const FALSIM_L0_CAPABILITY = "falsim-l0";
const ARTIFACT_TOKEN_TTL_MS = 24 * 60 * 60 * 1000;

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

	for (const [path, cur] of nextMap) {
		const old = prevMap.get(path);
		if (
			!old ||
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
	const selectL0Nodes = (arch: string, requestedNode: string, count: number) => {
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
			if (!res) return false;
			if (res.arch && res.arch !== targetArch) return false;
			const caps = res.capabilities ?? [];
			return caps.includes(FALSIM_L0_CAPABILITY);
		});
		if (eligible.length === 0) {
			throw hotbedError(
				ErrorCode.NotFound,
				requestedNode
					? `node "${requestedNode}" is not online or lacks L0 falsim capability (${FALSIM_L0_CAPABILITY})`
					: `no online bare-metal ${targetArch} nodes with ${FALSIM_L0_CAPABILITY} capability`,
			).withSuggestion(
				"configure system.falsim / system.falsim_kernel / system.falsim_initrd via `hotbed config set` and run `hotbed system upgrade`",
			);
		}
		// Prefer nodes with the lowest CPU/memory pressure and most free memory.
		eligible.sort((a, b) => {
			const aHold = a.hb?.admission?.holding ? 1 : 0;
			const bHold = b.hb?.admission?.holding ? 1 : 0;
			if (aHold !== bHold) return aHold - bHold;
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
			return (
				(res.runtimes ?? []).includes("vm") ||
				(res.capabilities ?? []).includes(FALSIM_L0_CAPABILITY)
			);
		});
		if (eligible.length === 0) {
			throw hotbedError(
				ErrorCode.NotFound,
				`no online Linux ${targetArch} VM/cladefs worker available to commit rootfs snapshot`,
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

	const maybeFinalizeOrMerge = async (runId: string) => {
		const meta = ctrl.store.falsim.getRun(runId);
		if (!meta) return;
		const { run } = meta;
		if (
			run.state === "completed" ||
			run.state === "failed" ||
			run.state === "cancelled" ||
			run.state === "merging"
		) {
			return;
		}
		const allTerminal = run.shards.every(
			(s) => s.state === "completed" || s.state === "failed" || s.state === "cancelled",
		);
		if (!allTerminal) {
			ctrl.store.falsim.updateRun(runId, {
				progress: aggregateProgress(run.shards, ctrl.now()),
			});
			return;
		}
		const now = ctrl.now();
		const progress = aggregateProgress(run.shards, now);
		const anyFailed = run.shards.find((s) => s.state === "failed");
		const allCancelled = run.shards.every((s) => s.state === "cancelled");

		if (allCancelled) {
			ctrl.store.falsim.updateRun(runId, {
				state: "cancelled",
				progress,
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

		// Multi-shard: collect shard report/coverage/repro artifact names and run
		// `falsim cluster merge-reports` on an L0 worker.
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
		if (reportNames.length === 0) {
			ctrl.store.falsim.updateRun(runId, {
				state: "failed",
				progress,
				error: anyFailed?.error || "no shards produced a report.json",
				finishedAt: now,
			});
			return;
		}

		ctrl.store.falsim.updateRun(runId, { state: "merging", progress });
		const origin = (
			ctrl.store.meta.get("public_origin") ?? "https://hotbed.semistrict.com"
		).replace(/\/+$/, "");
		const token = artifactSecret
			? await signFalsimArtifactToken(artifactSecret, runId, now + ARTIFACT_TOKEN_TTL_MS)
			: "";
		const artifactBase = `${origin}/falsim-artifacts/${runId}`;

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
			ctrl.store.falsim.updateRun(runId, {
				state: anyFailed ? "failed" : "completed",
				progress,
				artifacts: merged.artifacts,
				summaryJson: merged.summaryJson,
				error: anyFailed?.error || merged.error,
				finishedAt: ctrl.now(),
			});
		} catch (err) {
			ctrl.store.falsim.updateRun(runId, {
				state: "failed",
				progress,
				error: `merge shard reports: ${err instanceof Error ? err.message : String(err)}`,
				finishedAt: ctrl.now(),
			});
		}
	};

	return {
		async planFalsimRootfs(req, _ctx) {
			const project = req.project.trim();
			const name = req.name.trim();
			if (!project || !name) {
				throw hotbedError(ErrorCode.InvalidArgs, "project and name are required");
			}
			const sizeMib = req.sizeMib > 0 ? req.sizeMib : 512;
			const files = protoEntriesToStored(req.files);
			const manifestSha256 = await sha256Hex(canonicalManifestJson(files, sizeMib));
			const latest = ctrl.store.falsim.latestRootfs(project, name);
			if (latest && latest.manifestSha256 === manifestSha256) {
				return create(PlanFalsimRootfsResponseSchema, {
					upToDate: true,
					snapshot: latest.snapshot,
					manifestSha256,
				});
			}
			const { uploadPaths, deletePaths } = diffManifests(latest?.files ?? [], files);
			return create(PlanFalsimRootfsResponseSchema, {
				upToDate: false,
				baseSnapshotId: latest?.snapshot.id ?? "",
				baseCell: latest?.snapshot.cell,
				uploadPaths,
				deletePaths,
				manifestSha256,
			});
		},

		async commitFalsimRootfs(req, ctx) {
			const project = req.project.trim();
			const name = req.name.trim();
			if (!project || !name) {
				throw hotbedError(ErrorCode.InvalidArgs, "project and name are required");
			}
			const sizeMib = req.sizeMib > 0 ? req.sizeMib : 512;
			const files = protoEntriesToStored(req.files);
			const manifestSha256 =
				req.manifestSha256.trim().toLowerCase() ||
				(await sha256Hex(canonicalManifestJson(files, sizeMib)));

			let cell = req.cell;
			let sizeBytes = Number(req.sizeBytes);
			if (!cell || cell.cell === 0n || cell.version === 0n) {
				// Delegate building the CladeFS ext4 cell to an online Linux worker.
				const worker = selectCladefsWorker(req.arch, req.node);
				const base = req.baseSnapshotId ? ctrl.store.falsim.getRootfs(req.baseSnapshotId) : null;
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
						baseSnapshotId: req.baseSnapshotId,
						baseCell: base?.snapshot.cell,
						deletePaths: req.deletePaths,
						tarData: req.tarData,
						rawImageFormat: req.rawImageFormat,
						fencingToken,
					}),
					FalsimRootfsSnapshotSchema,
					10 * 60_000,
					ctx.signal,
				);
				cell = built.cell;
				sizeBytes = Number(built.sizeBytes);
			}
			if (!cell || cell.cell === 0n || cell.version === 0n) {
				throw hotbedError(ErrorCode.Internal, "rootfs commit produced no CladeFS cell version");
			}
			const id = randomId("fsnap");
			const rootHash = `cladefs:${cell.tenant}/${cell.cell}@${cell.version}:${manifestSha256.slice(0, 16)}`;
			return ctrl.store.falsim.insertRootfs({
				id,
				project,
				name,
				tenant: Number(cell.tenant),
				cell: Number(cell.cell),
				version: Number(cell.version),
				sizeBytes: sizeBytes || sizeMib * 1024 * 1024,
				rootHash,
				manifestSha256,
				files,
				baseSnapshotId: req.baseSnapshotId,
				createdAt: ctrl.now(),
				createdBy: getCaller(ctx.values)?.login ?? "",
			});
		},

		async getFalsimRootfs(req) {
			const rec = req.id.trim()
				? ctrl.store.falsim.getRootfs(req.id)
				: req.project.trim() && req.name.trim()
					? ctrl.store.falsim.latestRootfs(req.project.trim(), req.name.trim())
					: null;
			if (!rec) {
				throw hotbedError(
					ErrorCode.NotFound,
					req.id
						? `falsim rootfs snapshot "${req.id}" not found`
						: `no falsim rootfs snapshot for ${req.project}/${req.name}`,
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
			const deleted = ctrl.store.falsim.deleteRootfs(req.id, ctrl.now());
			return create(DeleteFalsimRootfsResponseSchema, {
				id: req.id.replace(/^cladefs-snap:\/\//, "").trim(),
				deleted,
			});
		},

		async startFalsimRun(req, ctx: HandlerContext) {
			if (!req.specJson.trim()) {
				throw hotbedError(ErrorCode.InvalidArgs, "spec_json is required");
			}
			const kind = req.kind.trim() || "explore";
			if (kind !== "explore" && kind !== "run") {
				throw hotbedError(ErrorCode.InvalidArgs, `invalid kind "${kind}" (want explore or run)`);
			}
			const shards = kind === "run" ? 1 : Math.max(1, Math.min(req.shards || 1, 32));
			const arch = req.arch.trim() || "amd64";

			// Resolve all cladefs-snap:// references up front (fail hard if missing).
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
			const origin = (
				ctrl.store.meta.get("public_origin") ?? "https://hotbed.semistrict.com"
			).replace(/\/+$/, "");
			const uploadBase = `${origin}/falsim-artifacts/${runId}`;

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
						const curShard = ctrl.store.falsim
							.getRun(runId)
							?.run.shards.find((s) => s.shardIndex === idx);
						if (
							curShard &&
							(curShard.state === "completed" ||
								curShard.state === "failed" ||
								curShard.state === "cancelled")
						) {
							return;
						}
						ctrl.store.falsim.updateShard({
							runId,
							shardIndex: idx,
							state: st.state || "running",
							progress: st.progress,
							startedAt: Number(st.startedAt) || now,
						});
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
			const meta = ctrl.store.falsim.getRun(req.id.trim());
			if (!meta) {
				throw hotbedError(ErrorCode.NotFound, `falsim run "${req.id}" not found`);
			}
			return withArtifactToken(meta.run);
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
			await Promise.all(
				meta.run.shards
					.filter((s) => s.state === "running" || s.state === "queued")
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
			return ctrl.store.falsim.getRun(meta.run.id)!.run;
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
			ctrl.store.falsim.updateShard({
				runId: st.runId,
				shardIndex: st.shardIndex,
				state: st.state,
				progress: st.progress,
				artifacts: st.artifacts,
				summaryJson: st.summaryJson,
				error: st.error,
				startedAt: Number(st.startedAt) || undefined,
				finishedAt: Number(st.finishedAt) || undefined,
			});
			// Promote single-shard completion synchronously (pure SQLite, zero network)
			// so immediate GetFalsimRun sees final state + artifacts; multi-shard merges
			// run in waitUntil since they invoke MergeWorkerFalsimReports over a tunnel.
			if (meta.run.shards.length <= 1) {
				if (st.summaryJson) {
					ctrl.store.falsim.updateRun(st.runId, { summaryJson: st.summaryJson });
				}
				await maybeFinalizeOrMerge(st.runId);
			} else {
				ctrl.waitUntil(maybeFinalizeOrMerge(st.runId));
			}
			return create(ReportFalsimShardStatusResponseSchema);
		},
	};
}
