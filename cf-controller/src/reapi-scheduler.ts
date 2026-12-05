// In-memory fleet REAPI v2 action scheduler running inside ControllerDO.
//
// Zero per-action SQLite writes: tracks live worker slots, controller-side
// in-flight reservations, in-flight action deduplication, and rolling fleet
// metrics in memory while dispatching small ActionDigest payloads over the
// workers' existing /ws/worker WebSocket tunnels. Bulk CAS blobs flow directly
// between workers and Cloudflare R2.

import { create } from "@bufbuild/protobuf";
import type { ControllerContext } from "./context.ts";
import { ErrorCode, HotbedError, hotbedError } from "./errors.ts";
import {
	GetREAPIStatusResponseSchema,
	REAPIMetricsSchema,
	REAPIWorkerNodeStatusSchema,
	RunREAPIActionRequestSchema,
	RunREAPIActionResponseSchema,
	type GetREAPIStatusResponse,
	type Node,
	type RunREAPIActionRequest,
	type RunREAPIActionResponse,
} from "./gen/hotbed/v1/hotbed_pb.ts";
import type { NodeRow } from "./placement.ts";
import { DEFAULT_REAPI_R2_PREFIX, DEFAULT_REAPI_TTL_DAYS } from "./reapi-gc.ts";

const DEFAULT_GUEST_ENDPOINT = "127.0.0.1:8980";
const DEFAULT_ACTION_TIMEOUT_MS = 15 * 60_000;
const MAX_QUEUE_WAIT_MS = 120_000;
const GRPC_CODE_RESOURCE_EXHAUSTED = 8;

interface CandidateWorker {
	node: Node;
	freeSlots: number;
	maxSlots: number;
	score: number;
}

interface SlotWaiter {
	ctrl: ControllerContext;
	req: RunREAPIActionRequest;
	exclude: Set<string>;
	resolve: (node: Node) => void;
	reject: (err: Error) => void;
	timer: ReturnType<typeof setTimeout>;
	cleanup: () => void;
}

function noCompatibleWorkerError(req: RunREAPIActionRequest): HotbedError {
	const os = normalizeOS(req.osFamily);
	const isa = normalizeISA(req.isa) || "any";
	return hotbedError(
		ErrorCode.NodesBusy,
		`no online REAPI execution worker matches platform ${os}/${isa} without an admission hold`,
		{
			retryable: true,
			suggestion: "check `hotbed reapi status` or `hotbed nodes` for worker health and slots",
		},
	);
}

function peerSitesFromFleet(fleet: readonly NodeRow[]): Map<string, string> {
	const map = new Map<string, string>();
	for (const row of fleet) {
		const site = (row.hb?.cladefsPeerSite || row.node.objectStore?.peerSite || "").trim();
		if (site) map.set(row.node.id, site);
	}
	return map;
}

function normalizeOS(raw: string): string {
	const s = raw.trim().toLowerCase();
	return s || "linux";
}

function normalizeISA(raw: string): string {
	const s = raw.trim().toLowerCase();
	if (s === "amd64" || s === "x86_64" || s === "x86-64" || s === "x64") return "x86_64";
	if (s === "arm64" || s === "aarch64") return "aarch64";
	return s;
}

export class REAPIScheduler {
	private readonly inFlight = new Map<string, number>();
	private readonly dedup = new Map<string, Promise<RunREAPIActionResponse>>();
	private readonly waiters = new Set<SlotWaiter>();

	private totalDispatched = 0n;
	private totalFailed = 0n;
	private dedupHits = 0n;

	/**
	 * Assigns freed execution slots directly to waiting actions in FIFO order
	 * using a single fleet snapshot, stopping as soon as no free slots remain
	 * across the fleet. Avoids waking every waiter on a 1-slot completion
	 * (which previously caused an O(waiters * nodes) CPU spike in ControllerDO).
	 */
	onCapacityChange(): void {
		if (this.waiters.size === 0) return;
		const first = this.waiters.values().next().value as SlotWaiter | undefined;
		if (!first) return;
		const fleet = first.ctrl.store.fleet.list();
		const peerSites = peerSitesFromFleet(fleet);

		for (const waiter of this.waiters) {
			if (!this.waiters.has(waiter)) continue;
			const { best, anyCompatible, anyFreeSlot } = this.pickCandidateFromFleet(
				waiter.ctrl,
				fleet,
				peerSites,
				waiter.req,
				waiter.exclude,
			);
			if (best) {
				const nodeId = best.node.id;
				this.inFlight.set(nodeId, (this.inFlight.get(nodeId) ?? 0) + 1);
				this.waiters.delete(waiter);
				waiter.cleanup();
				waiter.resolve(best.node);
				continue;
			}
			if (!anyCompatible) {
				this.waiters.delete(waiter);
				waiter.cleanup();
				waiter.reject(noCompatibleWorkerError(waiter.req));
				continue;
			}
			if (!anyFreeSlot) {
				// No worker in the fleet has any free slot left; remaining waiters stay queued.
				break;
			}
		}
	}

	/** Dispatches one REAPI v2 action to the best eligible fleet worker. */
	async dispatch(
		ctrl: ControllerContext,
		req: RunREAPIActionRequest,
		signal?: AbortSignal,
	): Promise<RunREAPIActionResponse> {
		if (!req.actionDigestHash || req.actionDigestSize < 0n) {
			throw hotbedError(ErrorCode.InvalidArgs, "invalid REAPI action digest");
		}
		const canDedup = !req.skipCacheLookup && !req.doNotCache;
		const reqSite = this.requesterPeerSite(ctrl, req.requesterNodeId);
		const packedScope = req.packedCas
			? req.requesterPeerAddr.trim()
				? reqSite
					? `site:${reqSite}`
					: "mesh"
				: req.requesterNodeId
			: "";
		const dedupKey = canDedup
			? `${req.instanceName}\0${req.actionDigestHash}\0${req.actionDigestSize}\0${normalizeOS(req.osFamily)}\0${normalizeISA(req.isa)}\0${req.containerImage}\0${req.packedCas ? 1 : 0}\0${packedScope}`
			: "";

		if (dedupKey) {
			const existing = this.dedup.get(dedupKey);
			if (existing) {
				this.dedupHits++;
				return existing;
			}
		}

		const runPromise = this.dispatchInternal(ctrl, req, signal);
		if (dedupKey) {
			this.dedup.set(dedupKey, runPromise);
			const clearDedup = () => {
				if (this.dedup.get(dedupKey) === runPromise) {
					this.dedup.delete(dedupKey);
				}
			};
			void runPromise.then(clearDedup, clearDedup);
		}
		return runPromise;
	}

	private async dispatchInternal(
		ctrl: ControllerContext,
		req: RunREAPIActionRequest,
		signal?: AbortSignal,
	): Promise<RunREAPIActionResponse> {
		const exclude = new Set<string>();
		let lastErr: unknown;

		for (let attempt = 0; attempt < 2; attempt++) {
			const target = await this.acquireSlot(ctrl, req, exclude, signal);
			const nodeId = target.id;
			this.totalDispatched++;

			const timeoutMs =
				req.timeoutSeconds > 0
					? Math.min(DEFAULT_ACTION_TIMEOUT_MS, req.timeoutSeconds * 1000) + 30_000
					: DEFAULT_ACTION_TIMEOUT_MS + 30_000;

			try {
				if (signal?.aborted) {
					throw hotbedError(ErrorCode.Internal, "REAPI dispatch canceled");
				}
				const resp = await ctrl.tunnel.callUnary(
					nodeId,
					target.hostname,
					"/hotbed.v1.WorkspaceService/RunREAPIAction",
					RunREAPIActionRequestSchema,
					req,
					RunREAPIActionResponseSchema,
					timeoutMs,
					signal,
				);
				if (resp.grpcCode === GRPC_CODE_RESOURCE_EXHAUSTED && attempt === 0) {
					exclude.add(nodeId);
					lastErr = hotbedError(
						ErrorCode.NodesBusy,
						resp.grpcMessage || `${target.hostname} busy`,
						{
							retryable: true,
						},
					);
					continue;
				}
				if ((resp.grpcCode !== 0 && resp.missingBlobs.length === 0) || resp.exitCode !== 0) {
					this.totalFailed++;
				}
				return resp;
			} catch (err) {
				lastErr = err;
				const retryableWorkerDrop =
					err instanceof HotbedError &&
					(err.code === ErrorCode.WorkerUnreachable || err.code === ErrorCode.NodesBusy);
				if (retryableWorkerDrop && attempt === 0) {
					exclude.add(nodeId);
					continue;
				}
				this.totalFailed++;
				throw err;
			} finally {
				const left = (this.inFlight.get(nodeId) ?? 1) - 1;
				if (left <= 0) {
					this.inFlight.delete(nodeId);
				} else {
					this.inFlight.set(nodeId, left);
				}
				this.onCapacityChange();
			}
		}

		this.totalFailed++;
		throw lastErr instanceof Error
			? lastErr
			: hotbedError(ErrorCode.NodesBusy, "no REAPI execution worker available", {
					retryable: true,
				});
	}

	private async acquireSlot(
		ctrl: ControllerContext,
		req: RunREAPIActionRequest,
		exclude: Set<string>,
		signal?: AbortSignal,
	): Promise<Node> {
		if (signal?.aborted) {
			throw hotbedError(ErrorCode.Internal, "REAPI dispatch canceled");
		}
		const fleet = ctrl.store.fleet.list();
		const peerSites = peerSitesFromFleet(fleet);
		const { best, anyCompatible } = this.pickCandidateFromFleet(
			ctrl,
			fleet,
			peerSites,
			req,
			exclude,
		);
		if (best) {
			const nodeId = best.node.id;
			this.inFlight.set(nodeId, (this.inFlight.get(nodeId) ?? 0) + 1);
			return best.node;
		}
		if (!anyCompatible) {
			throw noCompatibleWorkerError(req);
		}
		return this.waitForSlot(ctrl, req, exclude, MAX_QUEUE_WAIT_MS, signal);
	}

	private waitForSlot(
		ctrl: ControllerContext,
		req: RunREAPIActionRequest,
		exclude: Set<string>,
		timeoutMs: number,
		signal?: AbortSignal,
	): Promise<Node> {
		return new Promise((resolve, reject) => {
			const onAbort = () => {
				cleanup();
				this.waiters.delete(waiter);
				reject(hotbedError(ErrorCode.Internal, "REAPI queue wait canceled"));
			};
			const timer = setTimeout(() => {
				cleanup();
				this.waiters.delete(waiter);
				reject(
					hotbedError(
						ErrorCode.NodesBusy,
						"all compatible REAPI execution slots are busy; retry shortly",
						{ retryable: true },
					),
				);
			}, timeoutMs);
			const cleanup = () => {
				clearTimeout(timer);
				signal?.removeEventListener("abort", onAbort);
			};
			const waiter: SlotWaiter = { ctrl, req, exclude, resolve, reject, timer, cleanup };
			signal?.addEventListener("abort", onAbort, { once: true });
			this.waiters.add(waiter);
		});
	}

	private requesterPeerSite(ctrl: ControllerContext, requesterNodeId: string): string {
		if (!requesterNodeId) return "";
		try {
			const row = ctrl.store.fleet.get(requesterNodeId);
			return (row.hb?.cladefsPeerSite || row.node.objectStore?.peerSite || "").trim();
		} catch {
			return "";
		}
	}

	private pickCandidateFromFleet(
		ctrl: ControllerContext,
		fleet: readonly NodeRow[],
		peerSites: ReadonlyMap<string, string>,
		req: RunREAPIActionRequest,
		exclude: Set<string>,
	): { best: CandidateWorker | null; anyCompatible: boolean; anyFreeSlot: boolean } {
		const wantOS = normalizeOS(req.osFamily);
		const wantISA = normalizeISA(req.isa);
		const reqSite = req.requesterNodeId ? (peerSites.get(req.requesterNodeId) ?? "") : "";
		let best: CandidateWorker | null = null;
		let anyCompatible = false;
		let anyFreeSlot = false;

		for (const row of fleet) {
			const node = ctrl.withOnline(row.node);
			if (!node.online || node.draining) continue;
			if (!ctrl.tunnel.isConnected(node.id)) continue;
			if (node.cladefsStore?.mismatch) continue;
			if (node.admission?.holding) continue;

			const st = node.reapi;
			if (!st || !st.enabled || !st.executeEnabled) continue;

			const maxSlots = Math.max(1, st.maxSlots || node.resources?.cpus || 1);
			const active = Math.max(st.activeSlots, this.inFlight.get(node.id) ?? 0);
			const freeSlots = Math.max(0, maxSlots - active);
			if (freeSlots > 0) {
				anyFreeSlot = true;
			}

			if (exclude.has(node.id)) continue;
			if (Boolean(st.packedCas) !== Boolean(req.packedCas)) continue;
			if (req.packedCas && req.requesterNodeId && node.id !== req.requesterNodeId) {
				// Packed CAS writes buffer locally until flush_ms (2s) and remote R2
				// index manifests refresh on manifest_secs (30s). Only dispatch
				// across workers when both sides share a live same-DC cladefsd peer
				// mesh (see cladefs topology-aware peering / cross-DC R2 visibility).
				const reqPeer = req.requesterPeerAddr.trim();
				const candPeer = node.objectStore?.peerAddress?.trim() ?? "";
				const candSite = peerSites.get(node.id) ?? "";
				const candPeers = node.objectStore?.peers ?? [];
				if (!reqPeer || !candPeer || candSite !== reqSite || !candPeers.includes(reqPeer)) {
					continue;
				}
			}

			const nodeOS = normalizeOS(st.osFamily || node.resources?.os || "");
			const nodeISA = normalizeISA(st.isa || node.resources?.arch || "");
			if (nodeOS !== wantOS) continue;
			if (wantISA && nodeISA && nodeISA !== wantISA) continue;

			if (!st.accepting && st.holdReason && !st.holdReason.includes("slots busy")) {
				continue;
			}
			anyCompatible = true;

			if (freeSlots <= 0) continue;

			const cpuBusy = Math.min(1, Math.max(0, node.usage?.cpuBusy ?? 0));
			const freeRatio = freeSlots / maxSlots;
			// Favor nodes with more idle slot fraction and lower CPU utilization,
			// with a small affinity nudge for the requesting node when it still
			// has ample local headroom (maximizing L1 NVMe CAS reuse).
			let score = freeRatio * (1 - cpuBusy * 0.4) + Math.min(freeSlots, 32) * 0.01;
			if (req.requesterNodeId && node.id === req.requesterNodeId && freeSlots >= 2) {
				score += 0.12;
			}
			if (
				!best ||
				score > best.score ||
				(score === best.score && node.hostname < best.node.hostname)
			) {
				best = { node, freeSlots, maxSlots, score };
			}
		}

		return { best, anyCompatible, anyFreeSlot };
	}

	/** Aggregates cluster-wide REAPI v2 fleet status, worker slots, and cache metrics. */
	status(
		ctrl: ControllerContext,
		r2Bucket: string,
		r2Prefix = DEFAULT_REAPI_R2_PREFIX,
		cacheTtlDays = DEFAULT_REAPI_TTL_DAYS,
	): GetREAPIStatusResponse {
		let totalSlots = 0;
		let activeSlots = 0;
		let totalAcHits = 0n;
		let totalAcMisses = 0n;
		let totalCasDown = 0n;
		let totalCasUp = 0n;
		let anyEnabled = false;
		const workers = [];

		for (const row of ctrl.store.fleet.list()) {
			const node = ctrl.withOnline(row.node);
			const st = node.reapi;
			const metrics = st?.metrics ?? create(REAPIMetricsSchema);
			const inflight = this.inFlight.get(node.id) ?? 0;
			const effectiveActive = Math.max(st?.activeSlots ?? 0, inflight);
			const os = st?.osFamily || node.resources?.os || "?";
			const isa = st?.isa || normalizeISA(node.resources?.arch || "") || "?";

			if (st?.enabled) {
				anyEnabled = true;
				totalAcHits += metrics.acHits;
				totalAcMisses += metrics.acMisses;
				totalCasDown += metrics.casBytesDown;
				totalCasUp += metrics.casBytesUp;
			}
			if (node.online && !node.draining && st?.enabled && st.executeEnabled) {
				totalSlots += st.maxSlots;
				activeSlots += effectiveActive;
			}

			workers.push(
				create(REAPIWorkerNodeStatusSchema, {
					nodeId: node.id,
					hostname: node.hostname,
					online: node.online,
					draining: node.draining,
					enabled: Boolean(st?.enabled),
					executeEnabled: Boolean(st?.executeEnabled),
					accepting: Boolean(
						node.online && !node.draining && st?.accepting && !node.admission?.holding,
					),
					holdReason: node.admission?.holding ? node.admission.reason : (st?.holdReason ?? ""),
					platform: `${os}/${isa}`,
					activeSlots: effectiveActive,
					maxSlots: st?.maxSlots ?? 0,
					controllerInflight: inflight,
					metrics,
					packedCas: Boolean(st?.packedCas),
				}),
			);
		}

		return create(GetREAPIStatusResponseSchema, {
			enabled: anyEnabled,
			guestEndpoint: DEFAULT_GUEST_ENDPOINT,
			r2Bucket,
			r2Prefix,
			cacheTtlDays,
			totalSlots,
			activeSlots,
			queuedActions: this.waiters.size,
			totalDispatched: this.totalDispatched,
			totalFailed: this.totalFailed,
			dedupHits: this.dedupHits,
			totalAcHits,
			totalAcMisses,
			totalCasBytesDown: totalCasDown,
			totalCasBytesUp: totalCasUp,
			workers,
		});
	}
}
