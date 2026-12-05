import { create } from "@bufbuild/protobuf";
import { describe, expect, it } from "vitest";
import type { ControllerContext } from "../src/context.ts";
import { ErrorCode, hotbedError } from "../src/errors.ts";
import {
	AdmissionSchema,
	HeartbeatRequestSchema,
	NodeActivitySchema,
	NodeSchema,
	NodeUsageSchema,
	ObjectStoreStatsSchema,
	REAPIMetricsSchema,
	REAPIWorkerStatusSchema,
	ResourcesSchema,
	RunREAPIActionRequestSchema,
	RunREAPIActionResponseSchema,
	WorkerConfigSchema,
	WorkerREAPIConfigSchema,
	type Node,
	type RunREAPIActionRequest,
	type RunREAPIActionResponse,
} from "../src/gen/hotbed/v1/hotbed_pb.ts";
import { sweepReapiCache } from "../src/reapi-gc.ts";
import { REAPIScheduler } from "../src/reapi-scheduler.ts";
import { hasWork } from "../src/services/cloud.ts";
import { mergeWorkerConfig, validateWorkerConfig } from "../src/worker-config.ts";

function fakeR2Bucket(entries: Array<{ key: string; size: number; uploadedMs: number }>) {
	const map = new Map(entries.map((e) => [e.key, e]));
	const deleted: string[] = [];
	const bucket = {
		async list(opts?: { prefix?: string; limit?: number; cursor?: string }) {
			const prefix = opts?.prefix ?? "";
			const limit = opts?.limit ?? 1000;
			const start = opts?.cursor ? Number(opts.cursor) : 0;
			const matching = [...map.values()]
				.filter((e) => e.key.startsWith(prefix))
				.sort((a, b) => a.key.localeCompare(b.key));
			const slice = matching.slice(start, start + limit);
			const next = start + slice.length;
			const truncated = next < matching.length;
			return {
				objects: slice.map((e) => ({
					key: e.key,
					size: e.size,
					uploaded: new Date(e.uploadedMs),
				})),
				truncated,
				cursor: truncated ? String(next) : undefined,
				delimitedPrefixes: [],
			};
		},
		async delete(keys: string | string[]) {
			const list = Array.isArray(keys) ? keys : [keys];
			for (const k of list) {
				deleted.push(k);
				map.delete(k);
			}
		},
	} as unknown as R2Bucket;
	return { bucket, map, deleted };
}

describe("sweepReapiCache", () => {
	const nowMs = Date.UTC(2026, 11, 4, 12, 0, 0);
	const dayMs = 86_400_000;

	it("sweeps expired objects under _reapi/v2/ and _cas/ and leaves CladeFS cells untouched", async () => {
		const { bucket, map, deleted } = fakeR2Bucket([
			{ key: "_reapi/v2/cas/sha256/aa/old-100", size: 100, uploadedMs: nowMs - 20 * dayMs },
			{ key: "_reapi/v2/ac/browsish/sha256/bb/old-50", size: 50, uploadedMs: nowMs - 15 * dayMs },
			{ key: "_reapi/v2/cas/sha256/cc/fresh-200", size: 200, uploadedMs: nowMs - 2 * dayMs },
			{ key: "_cas/packs/old-pack.casp", size: 400, uploadedMs: nowMs - 18 * dayMs },
			{ key: "_cas/ac/old-ac", size: 75, uploadedMs: nowMs - 16 * dayMs },
			{ key: "_cas/packs/fresh-pack.casp", size: 300, uploadedMs: nowMs - 1 * dayMs },
			{ key: "00000001/00000002/cell-meta", size: 999, uploadedMs: nowMs - 90 * dayMs },
		]);

		const dry = await sweepReapiCache(bucket, { dryRun: true, maxAgeDays: 14, nowMs });
		expect(dry.scannedObjects).toBe(6);
		expect(dry.deletedObjects).toBe(4);
		expect(dry.deletedBytes).toBe(625);
		expect(deleted).toEqual([]);

		const live = await sweepReapiCache(bucket, { dryRun: false, maxAgeDays: 14, nowMs });
		expect(live.deletedObjects).toBe(4);
		expect(live.deletedBytes).toBe(625);
		expect(deleted.sort()).toEqual([
			"_cas/ac/old-ac",
			"_cas/packs/old-pack.casp",
			"_reapi/v2/ac/browsish/sha256/bb/old-50",
			"_reapi/v2/cas/sha256/aa/old-100",
		]);
		expect(map.has("_reapi/v2/cas/sha256/cc/fresh-200")).toBe(true);
		expect(map.has("_cas/packs/fresh-pack.casp")).toBe(true);
		expect(map.has("00000001/00000002/cell-meta")).toBe(true);
	});

	it("respects maxObjects pagination cap", async () => {
		const { bucket } = fakeR2Bucket([
			{ key: "_reapi/v2/cas/sha256/01/a-10", size: 10, uploadedMs: nowMs - 30 * dayMs },
			{ key: "_reapi/v2/cas/sha256/02/b-10", size: 10, uploadedMs: nowMs - 30 * dayMs },
			{ key: "_reapi/v2/cas/sha256/03/c-10", size: 10, uploadedMs: nowMs - 30 * dayMs },
		]);
		const res = await sweepReapiCache(bucket, { maxObjects: 2, nowMs });
		expect(res.scannedObjects).toBe(2);
		expect(res.deletedObjects).toBe(2);
		expect(res.truncated).toBe(true);
	});
});

describe("REAPIScheduler", () => {
	function makeNode(
		id: string,
		hostname: string,
		opts: {
			online?: boolean;
			draining?: boolean;
			holding?: boolean;
			executeEnabled?: boolean;
			maxSlots?: number;
			activeSlots?: number;
			os?: string;
			isa?: string;
			cpuBusy?: number;
		} = {},
	): Node {
		return create(NodeSchema, {
			id,
			hostname,
			online: opts.online ?? true,
			draining: opts.draining ?? false,
			resources: create(ResourcesSchema, {
				os: opts.os ?? "linux",
				arch: opts.isa === "aarch64" ? "arm64" : "amd64",
				cpus: opts.maxSlots ?? 16,
			}),
			usage: create(NodeUsageSchema, { cpuBusy: opts.cpuBusy ?? 0.1 }),
			admission: create(AdmissionSchema, {
				holding: opts.holding ?? false,
				reason: opts.holding ? "CPU pressure 75%" : "",
			}),
			reapi: create(REAPIWorkerStatusSchema, {
				enabled: true,
				executeEnabled: opts.executeEnabled ?? true,
				maxSlots: opts.maxSlots ?? 16,
				activeSlots: opts.activeSlots ?? 0,
				osFamily: opts.os ?? "linux",
				isa: opts.isa ?? "x86_64",
				accepting: !(opts.holding ?? false) && (opts.executeEnabled ?? true),
				metrics: create(REAPIMetricsSchema, {
					acHits: 10n,
					acMisses: 2n,
					casBytesDown: 1024n,
					casBytesUp: 2048n,
				}),
			}),
		});
	}

	function fakeCtrl(
		nodes: Node[],
		onCall: (nodeId: string, req: RunREAPIActionRequest) => Promise<RunREAPIActionResponse>,
	): ControllerContext {
		return {
			store: {
				fleet: {
					list: () => nodes.map((node) => ({ node })),
				},
			},
			withOnline: (n: Node) => n,
			tunnel: {
				isConnected: (id: string) => nodes.some((n) => n.id === id && n.online),
				callUnary: async (
					nodeId: string,
					_host: string,
					_proc: string,
					_reqSchema: unknown,
					req: RunREAPIActionRequest,
				) => onCall(nodeId, req),
			},
		} as unknown as ControllerContext;
	}

	it("skips held/draining/macOS nodes, deduplicates in-flight actions, and retries on RESOURCE_EXHAUSTED", async () => {
		const scheduler = new REAPIScheduler();
		const nodes = [
			makeNode("n-mac", "mac", { os: "darwin", isa: "aarch64", executeEnabled: false }),
			makeNode("n-held", "ubu-held", { holding: true, maxSlots: 32 }),
			makeNode("n-drain", "ubu-drain", { draining: true, maxSlots: 32 }),
			makeNode("n-ubu1", "ubu1", { maxSlots: 16, cpuBusy: 0.2 }),
			makeNode("n-vultr", "vultr-cdg", { maxSlots: 48, cpuBusy: 0.05 }),
		];

		const calledOn: string[] = [];
		let releaseFirst!: () => void;
		const firstGate = new Promise<void>((r) => {
			releaseFirst = r;
		});

		const ctrl = fakeCtrl(nodes, async (nodeId) => {
			calledOn.push(nodeId);
			if (nodeId === "n-vultr" && calledOn.length === 1) {
				// Simulate mid-flight admission hold on first node -> should retry on ubu1!
				return create(RunREAPIActionResponseSchema, {
					workerNodeId: nodeId,
					workerHostname: "vultr-cdg",
					grpcCode: 8,
					grpcMessage: "node admission hold",
				});
			}
			await firstGate;
			return create(RunREAPIActionResponseSchema, {
				workerNodeId: nodeId,
				workerHostname: nodeId === "n-ubu1" ? "ubu1" : "vultr-cdg",
				exitCode: 0,
				actionResultProto: new Uint8Array([1, 2, 3]),
			});
		});

		const req = create(RunREAPIActionRequestSchema, {
			instanceName: "browsish",
			actionDigestHash: "a".repeat(64),
			actionDigestSize: 128n,
			osFamily: "linux",
			isa: "x86_64",
		});

		// Fire two identical requests concurrently -> must deduplicate into one fleet execution!
		const p1 = scheduler.dispatch(ctrl, req);
		const p2 = scheduler.dispatch(ctrl, req);
		releaseFirst();
		const [r1, r2] = await Promise.all([p1, p2]);

		expect(r1.workerHostname).toBe("ubu1");
		expect(r2.workerHostname).toBe("ubu1");
		expect(calledOn).toEqual(["n-vultr", "n-ubu1"]);

		const st = scheduler.status(ctrl, "hotbed-cladefs");
		expect(st.enabled).toBe(true);
		expect(st.totalSlots).toBe(16 + 48 + 32); // online non-draining linux executeEnabled nodes
		expect(st.dedupHits).toBe(1n);
		expect(st.totalAcHits).toBe(50n);
	});

	it("fails with NodesBusy when no compatible worker matches platform", async () => {
		const scheduler = new REAPIScheduler();
		const ctrl = fakeCtrl(
			[makeNode("n-ubu1", "ubu1", { os: "linux", isa: "x86_64" })],
			async () => {
				throw hotbedError(ErrorCode.Internal, "should not be called");
			},
		);
		const req = create(RunREAPIActionRequestSchema, {
			instanceName: "browsish",
			actionDigestHash: "b".repeat(64),
			actionDigestSize: 64n,
			osFamily: "linux",
			isa: "aarch64",
		});
		await expect(scheduler.dispatch(ctrl, req)).rejects.toThrow(/no online REAPI execution worker/);
	});

	it("isolates packed-CAS actions from legacy direct-R2 workers during rolling upgrades", async () => {
		const scheduler = new REAPIScheduler();
		const legacy = makeNode("n-legacy", "legacy", { maxSlots: 48, cpuBusy: 0.01 });
		const packed = makeNode("n-packed", "packed", { maxSlots: 16, cpuBusy: 0.2 });
		packed.reapi!.packedCas = true;

		const calledOn: string[] = [];
		const ctrl = fakeCtrl([legacy, packed], async (nodeId) => {
			calledOn.push(nodeId);
			return create(RunREAPIActionResponseSchema, {
				workerNodeId: nodeId,
				workerHostname: nodeId === "n-packed" ? "packed" : "legacy",
				exitCode: 0,
			});
		});

		const packedReq = create(RunREAPIActionRequestSchema, {
			instanceName: "browsish",
			actionDigestHash: "c".repeat(64),
			actionDigestSize: 64n,
			osFamily: "linux",
			isa: "x86_64",
			packedCas: true,
		});
		const legacyReq = create(RunREAPIActionRequestSchema, {
			instanceName: "browsish",
			actionDigestHash: "d".repeat(64),
			actionDigestSize: 64n,
			osFamily: "linux",
			isa: "x86_64",
			packedCas: false,
		});

		const r1 = await scheduler.dispatch(ctrl, packedReq);
		const r2 = await scheduler.dispatch(ctrl, legacyReq);
		expect(r1.workerHostname).toBe("packed");
		expect(r2.workerHostname).toBe("legacy");
		expect(calledOn).toEqual(["n-packed", "n-legacy"]);
	});

	it("keeps packed-CAS actions within the requester's cladefsd peer mesh", async () => {
		const scheduler = new REAPIScheduler();
		const vultr = makeNode("n-vultr", "vultr-cdg", { maxSlots: 48, cpuBusy: 0.5 });
		vultr.reapi!.packedCas = true;
		// Standalone cloud node (no peer mesh / zero public ingress).
		vultr.objectStore = create(ObjectStoreStatsSchema, { peerAddress: "", peers: [] });

		const ubu1 = makeNode("n-ubu1", "ubu1", { maxSlots: 16, cpuBusy: 0.01 });
		ubu1.reapi!.packedCas = true;
		ubu1.objectStore = create(ObjectStoreStatsSchema, {
			peerAddress: "100.73.156.10:9185",
			peers: ["100.73.156.10:9185", "100.73.156.20:9185"],
		});

		const ubu2 = makeNode("n-ubu2", "ubu2", { maxSlots: 8, cpuBusy: 0.01 });
		ubu2.reapi!.packedCas = true;
		ubu2.objectStore = create(ObjectStoreStatsSchema, {
			peerAddress: "100.73.156.20:9185",
			peers: ["100.73.156.10:9185", "100.73.156.20:9185"],
		});

		const calledOn: string[] = [];
		const ctrl = fakeCtrl([vultr, ubu1, ubu2], async (nodeId) => {
			calledOn.push(nodeId);
			return create(RunREAPIActionResponseSchema, {
				workerNodeId: nodeId,
				workerHostname: nodeId,
				exitCode: 0,
			});
		});

		// Standalone vultr action stays on vultr despite ubu1/ubu2 being less busy.
		const r1 = await scheduler.dispatch(
			ctrl,
			create(RunREAPIActionRequestSchema, {
				instanceName: "browsish",
				actionDigestHash: "e".repeat(64),
				actionDigestSize: 64n,
				osFamily: "linux",
				isa: "x86_64",
				packedCas: true,
				requesterNodeId: "n-vultr",
				requesterPeerAddr: "",
			}),
		);
		expect(r1.workerNodeId).toBe("n-vultr");

		// Home ubu1 (busy) can spill over to peered home ubu2, never to unpeered vultr.
		ubu1.reapi!.activeSlots = 16;
		const r2 = await scheduler.dispatch(
			ctrl,
			create(RunREAPIActionRequestSchema, {
				instanceName: "browsish",
				actionDigestHash: "f".repeat(64),
				actionDigestSize: 64n,
				osFamily: "linux",
				isa: "x86_64",
				packedCas: true,
				requesterNodeId: "n-ubu1",
				requesterPeerAddr: "100.73.156.10:9185",
			}),
		);
		expect(r2.workerNodeId).toBe("n-ubu2");
		expect(calledOn).toEqual(["n-vultr", "n-ubu2"]);
	});
});

describe("WorkerREAPIConfig validation & merge + cloud hasWork", () => {
	it("validates and merges WorkerREAPIConfig fields", () => {
		const base = create(WorkerConfigSchema, {
			reapi: create(WorkerREAPIConfigSchema, {
				enabled: true,
				maxConcurrency: 16,
				r2Prefix: "_reapi/v2",
				cacheTtlDays: 14,
			}),
		});
		const patch = create(WorkerConfigSchema, {
			reapi: create(WorkerREAPIConfigSchema, {
				maxConcurrency: 48,
				r2Endpoint: "https://acct.r2.cloudflarestorage.com",
			}),
		});
		validateWorkerConfig(patch);
		const merged = mergeWorkerConfig(base, patch);
		expect(merged.reapi?.enabled).toBe(true);
		expect(merged.reapi?.maxConcurrency).toBe(48);
		expect(merged.reapi?.r2Prefix).toBe("_reapi/v2");
		expect(merged.reapi?.r2Endpoint).toBe("https://acct.r2.cloudflarestorage.com");

		const bad = create(WorkerConfigSchema, {
			reapi: create(WorkerREAPIConfigSchema, { r2Endpoint: "ftp://invalid" }),
		});
		expect(() => validateWorkerConfig(bad)).toThrow(/must use http or https/);
	});

	it("counts in-flight REAPI actions as active work for cloud idle timers", () => {
		const ctrl = {
			store: {
				nodeState: {
					view: () => ({ commands: [], workspaces: [], bases: [] }),
				},
			},
		} as unknown as ControllerContext;
		const idleHb = create(HeartbeatRequestSchema, {
			activity: create(NodeActivitySchema, { reapiActions: 0 }),
		});
		const busyHb = create(HeartbeatRequestSchema, {
			activity: create(NodeActivitySchema, { reapiActions: 4 }),
		});
		expect(hasWork(ctrl, "node-1", idleHb)).toBe(false);
		expect(hasWork(ctrl, "node-1", busyHb)).toBe(true);
	});
});
