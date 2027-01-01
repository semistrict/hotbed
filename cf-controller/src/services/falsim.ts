import { snapshotInputs } from "../falsim-spec.ts";
import { create } from "@bufbuild/protobuf";
import type { HandlerContext, ServiceImpl } from "@connectrpc/connect";
import { getCaller } from "../connect-adapter.ts";
import type { ControllerContext } from "../context.ts";
import { ErrorCode, HotbedError, hotbedError } from "../errors.ts";
import { falsimArtifactR2Key, signFalsimArtifactToken } from "../falsim-artifacts-route.ts";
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
	type FalsimRootfsSnapshot,
	type FalsimRun,
	type ResolvedFalsimRootfs,
	type WorkerFalsimShardStatus,
} from "../gen/hotbed/v1/hotbed_pb.ts";
import {
	isTerminalFalsimState,
	protoEntriesToStored,
	type StoredRootfsEntry,
	type StoredRootfsRecord,
} from "../store/falsim.ts";

const FALSIM_L0_CAPABILITY = "falsim-l0";
const FALSIM_L0_V3_CAPABILITY = "falsim-l0-v3";
const FALSIM_L0_V3_COMPAT_CAPABILITY = "falsim-l0-v3-compat";
const FALSIM_MOUNT_CAPABILITY = "falsim-mounts";
const FALSIM_EBPF_RUST_CAPABILITY = "falsim-ebpf-rust";
const FALSIM_SNAP_READ_CAPABILITY = "falsim-snap-read";
const FALSIM_ROOTFS_CAPABILITY = "falsim-rootfs";
const FALSIM_ROOTFS_INCR_CAPABILITY = "falsim-rootfs-incr";
const ARTIFACT_TOKEN_TTL_MS = 24 * 60 * 60 * 1000;
const ROOTFS_UPLOAD_TOKEN_TTL_MS = 60 * 60 * 1000;
const MAX_INLINE_TAR_BYTES = 4 * 1024 * 1024;
const MAX_INLINE_MANIFEST_BYTES = 512 * 1024;
const MAX_SQLITE_FALLBACK_MANIFEST_BYTES = 1_500_000;
const SHARD_RECONCILE_STALE_MS = 10_000;
const SHARD_DISPATCH_GRACE_MS = 90_000;
const SHARD_OFFLINE_FAIL_MS = 60_000;
const SHARD_MAX_RPC_FAILURES = 3;
const MERGE_STALE_RESUME_MS = 6 * 60_000;
// Mirror internal/worker/falsim.go defaultFalsimShardMemBytes (4 GiB) and
// falsimMergeMemReserveBytes (2 GiB), plus internal/worker/engine.go fullAt (95%).
const DEFAULT_FALSIM_SHARD_MEM_BYTES = 4n << 30n;
const FALSIM_MERGE_MEM_BYTES = 2n << 30n;
const FALSIM_FULL_RAM_PCT = 95n;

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

/**
 * Reports whether an L0 Falsim run requires a host CPU supporting Falsim's
 * full x86-64-v3 model (including ERMS leaf 7 EBX bit 9 and PREFETCHW).
 *
 * - Non-amd64 runs use the host CPU model and never require x86-64-v3.
 * - Explicit `"cpu": "v3"` or `"x86-64-v3"` in options or spec/repro requires full v3.
 * - Explicit `"v3-compat"`, `"host"`, or `"auto"` works on any falsim-l0 host.
 * - Legacy `replay-repro` artifacts without a `"cpu"` field default to full v3 in falsim.
 */
export function requiresFullV3Cpu(
	kind: string,
	arch: string,
	specJson: string,
	optionsJson = "",
): boolean {
	if ((arch.trim() || "amd64") !== "amd64") {
		return false;
	}
	const models: string[] = [];
	const collect = (v: unknown) => {
		if (typeof v === "string") {
			const s = v.trim().toLowerCase();
			if (s) models.push(s);
		}
	};
	if (optionsJson.trim()) {
		try {
			const opt = JSON.parse(optionsJson) as { cpu?: unknown };
			collect(opt?.cpu);
		} catch {
			// Ignore malformed options_json here; worker validates options_json on start.
		}
	}
	if (specJson.trim()) {
		try {
			const parsed = JSON.parse(specJson) as {
				cpu?: unknown;
				nodes?: Array<{ cpu?: unknown }>;
				spec?: { cpu?: unknown; nodes?: Array<{ cpu?: unknown }> };
			};
			collect(parsed?.cpu);
			if (Array.isArray(parsed?.nodes)) {
				for (const n of parsed.nodes) collect(n?.cpu);
			}
			collect(parsed?.spec?.cpu);
			if (Array.isArray(parsed?.spec?.nodes)) {
				for (const n of parsed.spec.nodes) collect(n?.cpu);
			}
		} catch {
			// specJson was already validated by snapshotInputs.
		}
	}
	for (const m of models) {
		if (m === "v3" || m === "x86-64-v3") return true;
	}
	if (models.length > 0) return false;
	return kind === "replay-repro";
}

/**
 * Reports whether specJson declares any EbpfSpec::RustSource ("kind": "rust_source")
 * entries at cluster or node level (including inside a minimized reproducer).
 */
export function requiresEbpfRust(specJson: string): boolean {
	if (!specJson.trim()) return false;
	type EbpfEntry = { kind?: unknown };
	type NodeEntry = { ebpf?: unknown };
	type ClusterEntry = { ebpf?: unknown; nodes?: unknown };
	let parsed: ClusterEntry & { spec?: ClusterEntry };
	try {
		parsed = JSON.parse(specJson) as typeof parsed;
	} catch {
		return false;
	}
	const hasRust = (entries: unknown): boolean => {
		if (!Array.isArray(entries)) return false;
		return entries.some(
			(e) =>
				typeof e === "object" &&
				e !== null &&
				typeof (e as EbpfEntry).kind === "string" &&
				((e as EbpfEntry).kind as string).trim().toLowerCase() === "rust_source",
		);
	};
	const checkCluster = (c?: ClusterEntry): boolean => {
		if (!c || typeof c !== "object") return false;
		if (hasRust(c.ebpf)) return true;
		if (Array.isArray(c.nodes)) {
			for (const n of c.nodes) {
				if (n && typeof n === "object" && hasRust((n as NodeEntry).ebpf)) {
					return true;
				}
			}
		}
		return false;
	};
	return checkCluster(parsed) || checkCluster(parsed?.spec);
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
		if (!isTerminalFalsimState(s.state)) active++;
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

function parseStagingKeyFromUrl(payloadUrl: string): string | null {
	try {
		const u = new URL(payloadUrl);
		const prefix = "/falsim-artifacts/";
		if (!u.pathname.startsWith(prefix)) return null;
		const parts = u.pathname.slice(prefix.length).split("/").filter(Boolean);
		if (parts.length !== 2 || !parts[0].startsWith("rootfs-")) return null;
		return falsimArtifactR2Key(parts[0], parts[1]);
	} catch {
		return null;
	}
}

export type FalsimServiceWithMaintenance = ServiceImpl<typeof FalsimService> & {
	reconcileActiveRuns(): Promise<void>;
};

export function createFalsimService(
	ctrl: ControllerContext,
	artifactSecret = "",
	bucket?: R2Bucket,
): FalsimServiceWithMaintenance {
	// Per-DO runtime liveness tracking (separate from progress timestamps so
	// quiet deterministic runs are never misclassified as disconnected).
	const shardLastContact = new Map<string, number>();
	const shardDisconnectedSince = new Map<string, number>();
	const shardRpcFailures = new Map<string, number>();
	const mergeInFlightStartedAt = new Map<string, number>();

	const sKey = (runId: string, idx: number) => `${runId}#${idx}`;

	const clearShardTracking = (runId: string, idx: number) => {
		const k = sKey(runId, idx);
		shardLastContact.delete(k);
		shardDisconnectedSince.delete(k);
		shardRpcFailures.delete(k);
	};

	const publicOrigin = (): string =>
		(ctrl.store.meta.get("public_origin") ?? "https://hotbed.semistrict.com").replace(/\/+$/, "");

	const loadRootfsFiles = async (rec: StoredRootfsRecord): Promise<StoredRootfsEntry[]> => {
		if (!rec.manifestR2Key) return rec.files;
		if (!bucket) {
			throw hotbedError(
				ErrorCode.Internal,
				`rootfs snapshot ${rec.snapshot.id} manifest is stored in R2 (${rec.manifestR2Key}) but GC_BUCKET is unavailable`,
			);
		}
		const obj = await bucket.get(rec.manifestR2Key);
		if (!obj) {
			throw hotbedError(
				ErrorCode.NotFound,
				`rootfs snapshot ${rec.snapshot.id} manifest object ${rec.manifestR2Key} missing from R2`,
			);
		}
		return (await obj.json()) as StoredRootfsEntry[];
	};

	type FleetRow = ReturnType<typeof ctrl.store.fleet.list>[number];

	/**
	 * Returns available memory budget on node n for L0 falsim admission,
	 * mirroring internal/worker/falsim.go checkFalsimAdmissionLocked:
	 *   - reservation headroom: resources.memoryBytes - reservedMemoryBytes
	 *   - physical headroom:    resources.memoryBytes - usage.memoryUsedBytes
	 *     (0 if memoryUsedBytes >= 95% of total, matching worker fullAt)
	 * Returns null when the node reports no memory capacity (0), e.g. synthetic
	 * test fixtures without resources.memoryBytes populated.
	 */
	const nodeFalsimAvailMemBytes = (n: FleetRow): bigint | null => {
		const total = n.hb?.resources?.memoryBytes ?? 0n;
		if (total <= 0n) return null;
		const byReserved = total - (n.hb?.reservedMemoryBytes ?? 0n);
		const used = n.hb?.usage?.memoryUsedBytes ?? 0n;
		if (used > 0n && used * 100n >= total * FALSIM_FULL_RAM_PCT) {
			return 0n;
		}
		const byUsed = used > 0n ? total - used : byReserved;
		const avail = byReserved < byUsed ? byReserved : byUsed;
		return avail > 0n ? avail : 0n;
	};

	const selectL0Nodes = (
		arch: string,
		requestedNode: string,
		count: number,
		requireSnapRead: boolean,
		memBytes: bigint = DEFAULT_FALSIM_SHARD_MEM_BYTES,
		allowShrink = false,
		requireFullV3 = false,
		requireMounts = false,
		requireEbpfRust = false,
	) => {
		const targetArch = arch.trim() || "amd64";
		const effectiveMem = memBytes > 0n ? memBytes : DEFAULT_FALSIM_SHARD_MEM_BYTES;
		const all = ctrl.store.fleet
			.list()
			.filter(
				(n) =>
					ctrl.withOnline(n.node).online && ctrl.tunnel.isConnected(n.node.id) && !n.node.draining,
			);
		let capable = all.filter((n) => {
			if (requestedNode && n.node.hostname !== requestedNode && n.node.id !== requestedNode) {
				return false;
			}
			if (!requestedNode && n.node.reserved) return false;
			const res = n.hb?.resources;
			if (!res) return false;
			if (res.arch && res.arch !== targetArch) return false;
			const caps = res.capabilities ?? [];
			if (!caps.includes(FALSIM_L0_CAPABILITY)) return false;
			if (requireMounts && !caps.includes(FALSIM_MOUNT_CAPABILITY)) return false;
			if (requireEbpfRust && !caps.includes(FALSIM_EBPF_RUST_CAPABILITY)) return false;
			if (requireSnapRead && !caps.includes(FALSIM_SNAP_READ_CAPABILITY)) return false;
			if (
				requireFullV3 &&
				caps.includes(FALSIM_L0_V3_COMPAT_CAPABILITY) &&
				!caps.includes(FALSIM_L0_V3_CAPABILITY)
			) {
				return false;
			}
			return true;
		});
		if (requireFullV3) {
			const confirmedV3 = capable.filter((n) =>
				(n.hb?.resources?.capabilities ?? []).includes(FALSIM_L0_V3_CAPABILITY),
			);
			if (confirmedV3.length > 0) {
				capable = confirmedV3;
			}
		}
		if (capable.length === 0) {
			const neededParts = [FALSIM_L0_CAPABILITY];
			if (requireMounts) neededParts.push(FALSIM_MOUNT_CAPABILITY);
			if (requireEbpfRust) neededParts.push(FALSIM_EBPF_RUST_CAPABILITY);
			if (requireSnapRead) neededParts.push(FALSIM_SNAP_READ_CAPABILITY);
			if (requireFullV3) neededParts.push(`${FALSIM_L0_V3_CAPABILITY} (full x86-64-v3 with ERMS)`);
			const needed = neededParts.join(" + ");
			throw hotbedError(
				ErrorCode.NotFound,
				requestedNode
					? `node "${requestedNode}" is not online or lacks required capabilities (${needed})`
					: `no online bare-metal ${targetArch} nodes with ${needed} capability`,
			).withSuggestion(
				requireFullV3
					? "this x86-64-v3 run/repro needs a host CPU with ERMS + PREFETCHW (e.g. ubu1); replay on a falsim-l0-v3 node or re-record with --cpu v3-compat"
					: requireEbpfRust
						? "configure system.falsim_bpf_toolchain via `hotbed config set` and run `hotbed system upgrade`"
						: requireSnapRead
							? "ensure managed falsim artifacts are staged and cladefsd supports Cladefsd.ReadVersion (`hotbed system upgrade`)"
							: "configure system.falsim / system.falsim_kernel / system.falsim_initrd via `hotbed config set` and run `hotbed system upgrade`",
			);
		}
		const eligible = capable.filter((n) => !n.hb?.admission?.holding);
		if (eligible.length === 0) {
			const reasons = capable
				.map((n) => `${n.node.hostname}: ${n.hb?.admission?.reason || "admission hold"}`)
				.join("; ");
			throw hotbedError(
				ErrorCode.NodesBusy,
				`all eligible ${targetArch} ${FALSIM_L0_CAPABILITY} nodes are currently holding new work (${reasons})`,
				{ retryable: true },
			);
		}
		const pool = eligible.map((node) => ({
			node,
			remaining: nodeFalsimAvailMemBytes(node),
			assigned: 0,
		}));
		const picked: FleetRow[] = [];
		for (let i = 0; i < count; i++) {
			let best: (typeof pool)[number] | null = null;
			for (const entry of pool) {
				if (entry.remaining !== null && entry.remaining < effectiveMem) continue;
				if (!best) {
					best = entry;
					continue;
				}
				// Spread across distinct nodes that have room first, then pick the
				// node with the most remaining memory headroom.
				if (entry.assigned !== best.assigned) {
					if (entry.assigned < best.assigned) best = entry;
					continue;
				}
				const eRem = entry.remaining ?? BigInt(Number.MAX_SAFE_INTEGER);
				const bRem = best.remaining ?? BigInt(Number.MAX_SAFE_INTEGER);
				if (eRem > bRem) best = entry;
			}
			if (!best) break;
			picked.push(best.node);
			best.assigned++;
			if (best.remaining !== null) {
				best.remaining -= effectiveMem;
			}
		}
		if (picked.length === 0 || (!allowShrink && picked.length < count)) {
			const reqMiB = Number(effectiveMem >> 20n);
			const summary = eligible
				.map((n) => {
					const avail = nodeFalsimAvailMemBytes(n);
					return `${n.node.hostname}: ${avail === null ? "unknown" : `${Number(avail >> 20n)} MiB available`}`;
				})
				.join("; ");
			throw hotbedError(
				ErrorCode.NodesBusy,
				`insufficient memory budget across eligible ${targetArch} ${FALSIM_L0_CAPABILITY} nodes for ${reqMiB} MiB L0 falsim shard (${summary})`,
				{
					retryable: true,
					suggestion:
						"retry once running workloads free memory, pass a smaller --mem, or omit --node to place on a larger host",
				},
			);
		}
		return { targets: picked, pool, effectiveMem };
	};

	const selectCladefsWorkers = (arch: string, requestedNode: string, needsHelperVM: boolean) => {
		const targetArch = arch.trim() || "amd64";
		const requiredCap = needsHelperVM ? FALSIM_ROOTFS_INCR_CAPABILITY : FALSIM_ROOTFS_CAPABILITY;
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
			if (!res || res.os === "darwin") return false;
			if (res.arch && res.arch !== targetArch) return false;
			return (res.capabilities ?? []).includes(requiredCap);
		});
		if (capable.length === 0) {
			throw hotbedError(
				ErrorCode.NotFound,
				`no online Linux ${targetArch} worker with ${requiredCap} capability available to commit rootfs snapshot`,
			).withSuggestion(
				needsHelperVM
					? "ensure an online Linux worker has a cached VM base image (provisioned on first workspace boot)"
					: "wait for Linux workers to upgrade to a build supporting falsim rootfs commits",
			);
		}
		const eligible = capable.filter((n) => !n.hb?.admission?.holding);
		if (eligible.length === 0) {
			const reasons = capable
				.map((n) => `${n.node.hostname}: ${n.hb?.admission?.reason || "admission hold"}`)
				.join("; ");
			throw hotbedError(
				ErrorCode.Conflict,
				`all eligible Linux ${targetArch} ${requiredCap} workers are holding new work (${reasons})`,
			);
		}
		const minHelperMemBytes = needsHelperVM ? 1536n << 20n : 512n << 20n;
		const availMem = (n: (typeof eligible)[number]): bigint => {
			const total = n.hb?.resources?.memoryBytes ?? 0n;
			if (total <= 0n) return 0n;
			const byReserved = total - (n.hb?.reservedMemoryBytes ?? 0n);
			const used = n.hb?.usage?.memoryUsedBytes ?? 0n;
			const byUsed = used > 0n ? total - used : byReserved;
			const avail = byReserved < byUsed ? byReserved : byUsed;
			return avail > 0n ? avail : 0n;
		};
		const isL0 = (n: (typeof eligible)[number]): boolean =>
			(n.hb?.resources?.capabilities ?? []).includes(FALSIM_L0_CAPABILITY);
		eligible.sort((a, b) => {
			const aAvail = availMem(a);
			const bAvail = availMem(b);
			// Prefer falsim-l0 workers with sufficient memory headroom over
			// non-L0 workspace hosts (e.g. 8 GiB ubu2) (#20845).
			const aPref = isL0(a) && aAvail >= minHelperMemBytes ? 1 : 0;
			const bPref = isL0(b) && bAvail >= minHelperMemBytes ? 1 : 0;
			if (aPref !== bPref) return bPref - aPref;
			return aAvail > bAvail ? -1 : aAvail < bAvail ? 1 : 0;
		});
		return eligible;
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
		const k = sKey(st.runId, st.shardIndex);
		// Persist first so a DB error never resets retry/contact tracking (#8093).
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
		if (isTerminalFalsimState(st.state)) {
			clearShardTracking(st.runId, st.shardIndex);
		} else {
			shardLastContact.set(k, ctrl.now());
			shardDisconnectedSince.delete(k);
			shardRpcFailures.delete(k);
		}
	};

	const maybeFinalizeOrMerge = async (runId: string, resumeAbandonedMerge = false) => {
		const meta = ctrl.store.falsim.getRun(runId);
		if (!meta) return;
		const { run } = meta;
		if (isTerminalFalsimState(run.state)) {
			mergeInFlightStartedAt.delete(runId);
			return;
		}
		if (run.state === "merging") {
			if (!resumeAbandonedMerge) return;
			const inFlightSince = mergeInFlightStartedAt.get(runId);
			if (inFlightSince !== undefined && ctrl.now() - inFlightSince < MERGE_STALE_RESUME_MS) {
				return;
			}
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
			mergeInFlightStartedAt.delete(runId);
			ctrl.store.falsim.updateRun(runId, {
				state: "cancelled",
				progress,
				error: badShard?.error || "cancelled",
				finishedAt: now,
			});
			return;
		}

		if (run.shards.length <= 1) {
			mergeInFlightStartedAt.delete(runId);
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
			mergeInFlightStartedAt.delete(runId);
			ctrl.store.falsim.updateRun(runId, {
				state: "failed",
				progress,
				error: partialError || "no shards produced a report.json",
				finishedAt: now,
			});
			return;
		}

		if (
			run.state !== "merging" &&
			!ctrl.store.falsim.updateRun(runId, { state: "merging", progress })
		) {
			return;
		}
		mergeInFlightStartedAt.set(runId, now);
		const token = artifactSecret
			? await signFalsimArtifactToken(artifactSecret, runId, now + ARTIFACT_TOKEN_TTL_MS)
			: "";
		const artifactBase = `${publicOrigin()}/falsim-artifacts/${runId}`;

		try {
			const { pool: mergePool } = selectL0Nodes(
				run.arch,
				"",
				1,
				false,
				FALSIM_MERGE_MEM_BYTES,
				false,
				false,
				!!meta.specJson && snapshotInputs(meta.specJson).mounts.size > 0,
			);
			const mergeCandidates = mergePool
				.filter(
					(e) => e.assigned > 0 || e.remaining === null || e.remaining >= FALSIM_MERGE_MEM_BYTES,
				)
				.sort((a, b) => {
					if (a.assigned !== b.assigned) return b.assigned - a.assigned;
					const aRem = a.remaining ?? BigInt(Number.MAX_SAFE_INTEGER);
					const bRem = b.remaining ?? BigInt(Number.MAX_SAFE_INTEGER);
					return aRem > bRem ? -1 : aRem < bRem ? 1 : 0;
				});
			let merged:
				| ReturnType<typeof create<typeof WorkerMergeFalsimReportsResponseSchema>>
				| undefined;
			let mergeErr: unknown;
			for (const entry of mergeCandidates) {
				try {
					merged = await ctrl.tunnel.callUnary(
						entry.node.node.id,
						entry.node.node.hostname,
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
					break;
				} catch (err) {
					mergeErr = err;
					if (!isCapacityStartRejection(err)) throw err;
				}
			}
			if (!merged) {
				throw mergeErr;
			}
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
		} finally {
			mergeInFlightStartedAt.delete(runId);
		}
	};

	const reconcileActiveShards = async (runId: string) => {
		const meta = ctrl.store.falsim.getRun(runId);
		if (!meta || isTerminalFalsimState(meta.run.state)) {
			return;
		}
		if (meta.run.state === "merging") {
			// If a controller restart interrupted an in-flight merge (so mergeInFlightStartedAt
			// has no entry) or the merge exceeded its lease, resume/retry merge idempotently.
			const inFlight = mergeInFlightStartedAt.get(runId);
			if (inFlight === undefined || ctrl.now() - inFlight >= MERGE_STALE_RESUME_MS) {
				ctrl.waitUntil(maybeFinalizeOrMerge(runId, true));
			}
			return;
		}
		const now = ctrl.now();
		let changed = false;
		for (const s of meta.run.shards) {
			if (isTerminalFalsimState(s.state)) continue;
			const k = sKey(runId, s.shardIndex);
			const lastContact =
				shardLastContact.get(k) ??
				Number(s.progress?.updatedAt || s.startedAt || meta.run.createdAt);
			if (now - lastContact < SHARD_RECONCILE_STALE_MS) continue;

			const connected = ctrl.tunnel.isConnected(s.nodeId);
			if (!connected) {
				const discSince = shardDisconnectedSince.get(k) ?? now;
				shardDisconnectedSince.set(k, discSince);
				if (now - discSince >= SHARD_OFFLINE_FAIL_MS) {
					ctrl.store.falsim.updateShard({
						runId,
						shardIndex: s.shardIndex,
						state: "failed",
						error: `worker ${s.hostname || s.nodeId} stayed disconnected for ${Math.round((now - discSince) / 1000)}s`,
						finishedAt: now,
					});
					clearShardTracking(runId, s.shardIndex);
					changed = true;
				}
				continue;
			}
			shardDisconnectedSince.delete(k);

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
					// Never fail a shard that is still in its initial dispatch window.
					if (
						s.state === "dispatching" &&
						now - Number(s.startedAt || meta.run.createdAt) < SHARD_DISPATCH_GRACE_MS
					) {
						continue;
					}
					ctrl.store.falsim.updateShard({
						runId,
						shardIndex: s.shardIndex,
						state: "failed",
						error: `worker ${s.hostname || s.nodeId} no longer tracks shard ${s.shardIndex} (worker restarted)`,
						finishedAt: now,
					});
					clearShardTracking(runId, s.shardIndex);
					changed = true;
				} else {
					const fails = (shardRpcFailures.get(k) ?? 0) + 1;
					shardRpcFailures.set(k, fails);
					if (fails >= SHARD_MAX_RPC_FAILURES) {
						ctrl.store.falsim.updateShard({
							runId,
							shardIndex: s.shardIndex,
							state: "failed",
							error: `worker ${s.hostname || s.nodeId} status probe failed ${fails} times: ${msg}`,
							finishedAt: now,
						});
						clearShardTracking(runId, s.shardIndex);
						changed = true;
					}
				}
			}
		}
		const refreshed = ctrl.store.falsim.getRun(runId);
		const allTerminal =
			refreshed !== null && refreshed.run.shards.every((s) => isTerminalFalsimState(s.state));
		if (changed || allTerminal) {
			await maybeFinalizeOrMerge(runId);
		}
	};

	const isCapacityStartRejection = (err: unknown): boolean => {
		if (!(err instanceof HotbedError)) return false;
		if (err.code === ErrorCode.NodesBusy) return true;
		if (err.code === ErrorCode.WorkerUnreachable) {
			return /draining or upgrading/i.test(err.message);
		}
		// Legacy workers (pre-NodesBusy) return Conflict for memory budget/headroom and node holds.
		if (err.code === ErrorCode.Conflict) {
			return /insufficient (?:memory budget|physical memory headroom)|holding new work/i.test(
				err.message,
			);
		}
		return false;
	};

	const isDefinitiveStartRejection = (err: unknown): boolean => {
		if (err instanceof HotbedError) {
			return (
				err.code === ErrorCode.InvalidArgs ||
				err.code === ErrorCode.NotFound ||
				err.code === ErrorCode.Conflict ||
				err.code === ErrorCode.NodesBusy ||
				err.code === ErrorCode.PlatformNotSupported ||
				err.code === ErrorCode.NotAuthorized
			);
		}
		return false;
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

			if (req.rawImageFormat.trim() === "mount-tar") {
				const latest = ctrl.store.falsim.latestRootfs(project, name);
				if (latest?.imageFormat === "mount-tar" && name === "mount-" + latest.snapshot.rootHash) {
					return create(PlanFalsimRootfsResponseSchema, {
						upToDate: true,
						snapshot: latest.snapshot,
					});
				}
			}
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
			const prevFiles = await loadRootfsFiles(latest);
			const { uploadPaths, deletePaths } = diffManifests(prevFiles, files);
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
			const manifestJsonStr = JSON.stringify(files);
			// Validate manifest storage before paying for an expensive worker import (#8068).
			if (!bucket && manifestJsonStr.length > MAX_SQLITE_FALLBACK_MANIFEST_BYTES) {
				throw hotbedError(
					ErrorCode.InvalidArgs,
					`rootfs manifest (${manifestJsonStr.length} bytes) exceeds SQLite inline row limit and GC_BUCKET is unavailable`,
				);
			}
			const manifestSha256 =
				req.manifestSha256.trim() ||
				(files.length > 0 ? await sha256Hex(canonicalManifestJson(files, sizeMib)) : "");

			const isMount = rawFmt === "mount-tar";
			if (
				isMount &&
				(!/^[a-f0-9]{64}$/.test(manifestSha256) ||
					name !== "mount-" + manifestSha256 ||
					req.sizeBytes < 1024n ||
					req.sizeBytes > 2147483648n ||
					req.sizeBytes % 512n !== 0n ||
					req.cell ||
					files.length)
			) {
				throw hotbedError(ErrorCode.InvalidArgs, "invalid mount archive digest, name or size");
			}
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

			const stagingKey = req.payloadUrl ? parseStagingKeyFromUrl(req.payloadUrl) : null;
			try {
				if (!cell || cell.cell === 0n) {
					if (req.tarData.byteLength > MAX_INLINE_TAR_BYTES) {
						throw hotbedError(
							ErrorCode.InvalidArgs,
							`inline tar_data (${req.tarData.byteLength} bytes) exceeds ${MAX_INLINE_TAR_BYTES}-byte limit; upload via PlanFalsimRootfs upload_url and pass payload_url/payload_token`,
						);
					}
					// Both cold and incremental ext4 tar builds run inside the helper VM
					// (requiring falsim-rootfs-incr); only raw image publishes use cladefsd directly.
					const needsHelperVM = !rawFmt;
					const workers = selectCladefsWorkers(req.arch, req.node.trim(), needsHelperVM);
					let built: FalsimRootfsSnapshot | undefined;
					let lastErr: unknown;
					for (const worker of workers) {
						const fencingToken = ctrl.store.cladefs.nextFencingToken();
						try {
							built = await ctrl.tunnel.callUnary(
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
							break;
						} catch (err) {
							lastErr = err;
							const retryNext =
								err instanceof HotbedError &&
								(err.code === ErrorCode.NodesBusy ||
									err.code === ErrorCode.Conflict ||
									err.code === ErrorCode.WorkerUnreachable);
							if (!retryNext) {
								throw err;
							}
						}
					}
					if (!built) {
						throw lastErr;
					}
					cell = built.cell;
					if (isMount && (built.rootHash !== manifestSha256 || built.sizeBytes !== req.sizeBytes)) {
						throw hotbedError(
							ErrorCode.Conflict,
							"worker did not verify the mount archive size and digest; upgrade Hotbed workers",
						);
					}
					sizeBytes = Number(built.sizeBytes);
				}
			} finally {
				// Clean up temporary staged rootfs upload object immediately after consumption (#8067).
				if (stagingKey && bucket) {
					ctrl.waitUntil(
						bucket.delete(stagingKey).catch(() => {
							// Scheduled sweepFalsimStagingObjects will clean up if this fails.
						}),
					);
				}
			}

			if (!cell || cell.cell === 0n) {
				throw hotbedError(ErrorCode.Internal, "rootfs commit produced an empty CladeFS cell");
			}

			const id = randomId("fsnap");
			let manifestR2Key = "";
			if (bucket && manifestJsonStr.length > MAX_INLINE_MANIFEST_BYTES) {
				manifestR2Key = `_falsim_manifests/${id}.json`;
				await bucket.put(manifestR2Key, manifestJsonStr, {
					httpMetadata: { contentType: "application/json" },
					customMetadata: { kind: "falsim-rootfs-manifest", snapshotId: id },
				});
			}

			const rootHash = isMount
				? manifestSha256
				: await sha256Hex(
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
				manifestR2Key,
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
			const existing = ctrl.store.falsim.getRootfs(id);
			const deleted = ctrl.store.falsim.deleteRootfs(id, ctrl.now());
			if (deleted && existing?.manifestR2Key && bucket) {
				ctrl.waitUntil(bucket.delete(existing.manifestR2Key).catch(() => {}));
			}
			return create(DeleteFalsimRootfsResponseSchema, { id, deleted });
		},

		async startFalsimRun(req, ctx: HandlerContext) {
			const kind = req.kind.trim() || "explore";
			if (kind !== "explore" && kind !== "run" && kind !== "replay-repro") {
				throw hotbedError(
					ErrorCode.InvalidArgs,
					`invalid kind "${kind}" (want "explore", "run", or "replay-repro")`,
				);
			}
			if (!req.specJson.trim()) {
				throw hotbedError(ErrorCode.InvalidArgs, "spec_json is required");
			}
			const requestedShards =
				kind === "run" || kind === "replay-repro" ? 1 : Math.max(1, Math.min(req.shards || 1, 32));
			const arch = req.arch.trim() || "amd64";

			const { refs: snapRefs, mounts, roots } = snapshotInputs(req.specJson);
			const resolvedRootfs: ResolvedFalsimRootfs[] = [];
			for (const ref of snapRefs) {
				const rec = ctrl.store.falsim.getRootfs(ref);
				if (!rec) {
					throw hotbedError(ErrorCode.NotFound, `rootfs snapshot "${ref}" not found`);
				}
				if (
					(mounts.has(ref) &&
						(rec.imageFormat !== "mount-tar" || rec.snapshot.project !== req.project.trim())) ||
					(roots.has(ref) && rec.imageFormat === "mount-tar")
				) {
					throw hotbedError(
						ErrorCode.InvalidArgs,
						`snapshot ${ref} has the wrong format or project for this input`,
					);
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

			const requireFullV3 = requiresFullV3Cpu(kind, arch, req.specJson, req.optionsJson);
			const requireEbpfRust = requiresEbpfRust(req.specJson);
			const {
				targets,
				pool: placementPool,
				effectiveMem,
			} = selectL0Nodes(
				arch,
				req.node.trim(),
				requestedShards,
				resolvedRootfs.length > 0,
				req.memBytes,
				kind === "explore" && requestedShards > 1,
				requireFullV3,
				mounts.size > 0,
				requireEbpfRust,
			);
			const shards = targets.length;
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

			const pickFailoverTarget = (tried: ReadonlySet<string>): FleetRow | null => {
				let best: (typeof placementPool)[number] | null = null;
				for (const entry of placementPool) {
					if (tried.has(entry.node.node.id)) continue;
					if (entry.remaining !== null && entry.remaining < effectiveMem) continue;
					if (!best) {
						best = entry;
						continue;
					}
					if (entry.assigned !== best.assigned) {
						if (entry.assigned < best.assigned) best = entry;
						continue;
					}
					const eRem = entry.remaining ?? BigInt(Number.MAX_SAFE_INTEGER);
					const bRem = best.remaining ?? BigInt(Number.MAX_SAFE_INTEGER);
					if (eRem > bRem) best = entry;
				}
				if (!best) return null;
				best.assigned++;
				if (best.remaining !== null) best.remaining -= effectiveMem;
				return best.node;
			};

			await Promise.all(
				targets.map(async (initialTarget, idx) => {
					const tried = new Set<string>();
					let target: FleetRow | null = initialTarget;
					while (target) {
						tried.add(target.node.id);
						shardLastContact.set(sKey(runId, idx), now);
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
							// If the run was cancelled while dispatch was in flight, immediately cancel on the worker!
							const curRun = ctrl.store.falsim.getRun(runId)?.run;
							if (curRun?.state === "cancelled") {
								ctrl.waitUntil(
									ctrl.tunnel
										.callUnary(
											target.node.id,
											target.node.hostname,
											"/hotbed.v1.WorkspaceService/CancelWorkerFalsimShard",
											WorkerCancelFalsimShardRequestSchema,
											create(WorkerCancelFalsimShardRequestSchema, {
												runId,
												shardIndex: idx,
												reason: "cancelled during dispatch",
											}),
											WorkerFalsimShardStatusSchema,
											15_000,
										)
										.catch(() => {}),
								);
								return;
							}
							applyShardStatus(st, now);
							return;
						} catch (err) {
							// If the worker rejected due to stale-heartbeat memory budget or hold,
							// zero its remaining budget and fail over to another eligible node
							// with room before giving up on the shard.
							if (isCapacityStartRejection(err)) {
								const rejectedEntry = placementPool.find((e) => e.node.node.id === target!.node.id);
								if (rejectedEntry) {
									rejectedEntry.remaining = 0n;
								}
								const fallback = pickFailoverTarget(tried);
								if (fallback) {
									ctrl.store.falsim.reassignShard(
										runId,
										idx,
										fallback.node.id,
										fallback.node.hostname,
									);
									target = fallback;
									continue;
								}
							}
							// Only mark terminal failed on definitive worker rejections; uncertain
							// transport/timeout/abort errors stay in "dispatching" so reconciliation
							// and CancelFalsimRun can resolve or cancel a shard that started (#8091).
							if (isDefinitiveStartRejection(err)) {
								ctrl.store.falsim.updateShard({
									runId,
									shardIndex: idx,
									state: "failed",
									error: err instanceof Error ? err.message : String(err),
									finishedAt: ctrl.now(),
								});
								clearShardTracking(runId, idx);
							}
							return;
						}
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
			if (!isTerminalFalsimState(meta.run.state)) {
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
			// Reconcile any active/merging runs lazily in the background so detached
			// runs never hold snapshot references forever after a controller restart.
			for (const r of runs) {
				if (!isTerminalFalsimState(r.state)) {
					ctrl.waitUntil(reconcileActiveShards(r.id).catch(() => {}));
				}
			}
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
							// Best-effort cancellation; startFalsimRun also checks cancelled state on dispatch completion.
						}
						ctrl.store.falsim.updateShard({
							runId: meta.run.id,
							shardIndex: s.shardIndex,
							state: "cancelled",
							error: "cancelled",
							finishedAt: ctrl.now(),
						});
						clearShardTracking(meta.run.id, s.shardIndex);
					}),
			);
			mergeInFlightStartedAt.delete(meta.run.id);
			ctrl.store.falsim.updateRun(meta.run.id, {
				state: "cancelled",
				error: "cancelled",
				finishedAt: ctrl.now(),
			});
			return withArtifactToken(ctrl.store.falsim.getRun(meta.run.id)!.run);
		},

		async reportFalsimShardStatus(req, ctx) {
			const st = req.status;
			if (!st || !st.runId) {
				throw hotbedError(ErrorCode.InvalidArgs, "status.run_id is required");
			}
			const meta = ctrl.store.falsim.getRun(st.runId);
			if (!meta) {
				return create(ReportFalsimShardStatusResponseSchema);
			}
			const caller = getCaller(ctx.values);
			if (caller.role === "worker" && caller.nodeId) {
				const shard = meta.run.shards.find((s) => s.shardIndex === st.shardIndex);
				if (!shard || shard.nodeId !== caller.nodeId) {
					throw hotbedError(
						ErrorCode.NotAuthorized,
						`worker ${caller.nodeId} is not assigned shard ${st.shardIndex} of run ${st.runId}`,
					);
				}
			}
			applyShardStatus(st);
			if (meta.run.shards.length <= 1) {
				await maybeFinalizeOrMerge(st.runId);
			} else {
				ctrl.waitUntil(maybeFinalizeOrMerge(st.runId));
			}
			return create(ReportFalsimShardStatusResponseSchema);
		},

		async reconcileActiveRuns() {
			const ids = ctrl.store.falsim.listActiveRunIds(50);
			for (const id of ids) {
				await reconcileActiveShards(id);
			}
		},
	};
}
