import { create } from "@bufbuild/protobuf";
import { describe, expect, it, vi } from "vite-plus/test";
import {
	unfitCpu,
	VULTR_STOCK_CONCURRENCY,
	VultrProvider,
	type CloudFetch,
	type CloudInstance,
	type CloudProvider,
} from "../src/cloud/vultr.ts";
import type { ControllerContext } from "../src/context.ts";
import { ErrorCode, hotbedError } from "../src/errors.ts";
import {
	CloudNodeSchema,
	CloudNodeState,
	CommandSchema,
	CommandState,
	RelayCloudRequestResponseSchema,
	StampSchema,
	type CloudNode,
} from "../src/gen/hotbed/v1/hotbed_pb.ts";
import { createCloudService, NO_RELAY_WORKER_MSG, workerRelay } from "../src/services/cloud.ts";

function makeCloudHarness() {
	let nowMs = 1_700_000_000_000;
	let online = true;
	let hasActiveCommand = true;
	const cloudNodes = new Map<string, CloudNode>();
	const servers = new Map<string, CloudInstance>();

	const listMock = vi.fn(async (_tag: string): Promise<CloudInstance[]> => [...servers.values()]);
	const destroyMock = vi.fn(async (id: string) => {
		servers.delete(id);
	});
	const provider: CloudProvider = {
		name: "vultr",
		offers: async () => [],
		regionNames: async () => ({}),
		create: async () => {
			throw new Error("unexpected create");
		},
		list: listMock,
		destroy: destroyMock,
	};

	const nodeId = "node-vultr-1";
	const hostname = "vultr-ord-test";
	const readyNode = create(CloudNodeSchema, {
		hostname,
		provider: "vultr",
		region: "ord",
		plan: "vbm-24c-256gb-amd",
		instanceId: "bm-1",
		nodeId,
		state: CloudNodeState.READY,
		idleDestroyAfter: "30m",
		created: create(StampSchema, { at: BigInt(nowMs - 60_000) }),
		readyAt: BigInt(nowMs),
		lastWorkAt: BigInt(nowMs),
	});
	cloudNodes.set(hostname, readyNode);
	servers.set("bm-1", {
		id: "bm-1",
		label: `hotbed ${hostname}`,
		mainIp: "198.51.100.10",
		status: "active",
		powerStatus: "running",
		tags: ["hotbed-cluster:test-cluster"],
	});

	const meta = new Map<string, string>();
	const daemonLogMock = vi.fn();
	const ctrl = {
		clusterId: "test-cluster",
		now: () => nowMs,
		withOnline: (n: { id: string }) => ({ ...n, online }),
		retireNode: vi.fn(async () => {}),
		store: {
			meta: {
				get: (k: string) => meta.get(k) ?? null,
				set: (k: string, v: string) => {
					meta.set(k, v);
				},
			},
			cloud: {
				pruneDestroyed: () => {},
				hasLive: () => [...cloudNodes.values()].some((n) => n.state !== CloudNodeState.DESTROYED),
				list: (states?: readonly CloudNodeState[]) =>
					[...cloudNodes.values()].filter((n) => !states || states.includes(n.state)),
				get: (h: string) => cloudNodes.get(h)!,
				save: (n: CloudNode) => {
					cloudNodes.set(n.hostname, n);
				},
				joinTokenOf: () => null,
				secret: (name: string) => (name === "vultr" ? { value: "vk-test" } : null),
			},
			tokens: {
				revokeJoinToken: () => {},
			},
			fleet: {
				list: () => [{ node: { id: nodeId, hostname }, hb: undefined }],
			},
			nodeState: {
				view: () => ({
					bases: [],
					workspaces: [],
					commands: hasActiveCommand
						? [create(CommandSchema, { id: "cmd-1", state: CommandState.RUNNING })]
						: [],
				}),
				hasActiveWork: () => hasActiveCommand,
			},
			workerConfigs: { delete: () => {} },
			daemonLogs: { log: daemonLogMock },
		},
	} as unknown as ControllerContext;

	const svc = createCloudService(ctrl, { provider: () => provider });
	return {
		svc,
		ctrl,
		provider,
		listMock,
		destroyMock,
		daemonLogMock,
		getNode: () => cloudNodes.get(hostname)!,
		setOnline: (v: boolean) => {
			online = v;
		},
		setBusy: (v: boolean) => {
			hasActiveCommand = v;
		},
		advanceMs: (ms: number) => {
			nowMs += ms;
		},
	};
}

describe("cloud reconcile polling", () => {
	it("skips external provider list polls between 10m sweeps while READY nodes are online and within idle TTL", async () => {
		const h = makeCloudHarness();

		// Cold-start first reconcile runs initial sweep once.
		await h.svc.reconcile();
		expect(h.listMock).toHaveBeenCalledTimes(1);

		// Subsequent 15s maintenance ticks while READY and busy make zero Vultr API calls
		// and still keep lastWorkAt fresh locally.
		const initialWorkAt = h.getNode().lastWorkAt ?? 0n;
		h.advanceMs(15_000);
		await h.svc.reconcile();
		h.advanceMs(60_000);
		await h.svc.reconcile();
		h.advanceMs(60_000);
		await h.svc.reconcile();
		expect(h.listMock).toHaveBeenCalledTimes(1);
		expect(h.getNode().lastWorkAt ?? 0n).toBeGreaterThan(initialWorkAt);

		// At the 10-minute sweep mark, provider.list runs once more.
		h.advanceMs(9 * 60_000);
		await h.svc.reconcile();
		expect(h.listMock).toHaveBeenCalledTimes(2);

		// Going idle for 29m stays within 30m TTL without polling every 15s (only 10m sweeps).
		h.setBusy(false);
		h.advanceMs(5 * 60_000);
		await h.svc.reconcile();
		expect(h.listMock).toHaveBeenCalledTimes(2);
		expect(h.destroyMock).not.toHaveBeenCalled();

		// Crossing idleDestroyAfter (30m) polls provider immediately even between sweeps and destroys.
		h.advanceMs(26 * 60_000);
		await h.svc.reconcile();
		expect(h.listMock).toHaveBeenCalledTimes(3);
		expect(h.destroyMock).toHaveBeenCalledWith("bm-1");
		expect(h.getNode().state).toBe(CloudNodeState.DESTROYING);
	});

	it("polls provider immediately when a READY node goes offline between sweeps", async () => {
		const h = makeCloudHarness();
		await h.svc.reconcile();
		expect(h.listMock).toHaveBeenCalledTimes(1);

		h.setOnline(false);
		h.advanceMs(15_000);
		await h.svc.reconcile();
		expect(h.listMock).toHaveBeenCalledTimes(2);
	});

	it("keeps lastWorkAt accurate for short idleDestroyAfter values without polling", async () => {
		const h = makeCloudHarness();
		h.getNode().idleDestroyAfter = "30s";
		await h.svc.reconcile();
		expect(h.listMock).toHaveBeenCalledTimes(1);

		// Busy for 45s across three 15s ticks: lastWorkAt must advance on every tick
		// so finishing work does not immediately look 45s idle.
		for (let i = 0; i < 3; i++) {
			h.advanceMs(15_000);
			await h.svc.reconcile();
		}
		expect(h.listMock).toHaveBeenCalledTimes(1);

		// Work ends; 15s later it is still within the 30s idle window.
		h.setBusy(false);
		h.advanceMs(15_000);
		await h.svc.reconcile();
		expect(h.listMock).toHaveBeenCalledTimes(1);
		expect(h.destroyMock).not.toHaveBeenCalled();

		// 15s after that (30s idle), it polls and destroys.
		h.advanceMs(15_000);
		await h.svc.reconcile();
		expect(h.listMock).toHaveBeenCalledTimes(2);
		expect(h.destroyMock).toHaveBeenCalledWith("bm-1");
	});

	it("silently defers initial Vultr poll during startup relay grace window until a worker connects or grace expires", async () => {
		const h = makeCloudHarness();
		h.listMock.mockRejectedValue(new Error(NO_RELAY_WORKER_MSG));

		// Immediately after DO startup (0s and 30s): deferred without throwing.
		await expect(h.svc.reconcile()).resolves.toBeUndefined();
		h.advanceMs(30_000);
		await expect(h.svc.reconcile()).resolves.toBeUndefined();

		// Past the 60s startup grace window with still no relay worker: surfaces error.
		h.advanceMs(35_000);
		await expect(h.svc.reconcile()).rejects.toThrow(NO_RELAY_WORKER_MSG);
	});

	it("silently defers initial Vultr poll on WorkerUnreachable during startup relay grace window", async () => {
		const h = makeCloudHarness();
		h.listMock.mockRejectedValue(
			hotbedError(ErrorCode.WorkerUnreachable, "ubu1 disconnected: upgrade restart", {
				retryable: true,
			}),
		);

		await expect(h.svc.reconcile()).resolves.toBeUndefined();
		h.advanceMs(30_000);
		await expect(h.svc.reconcile()).resolves.toBeUndefined();

		h.advanceMs(35_000);
		await expect(h.svc.reconcile()).rejects.toThrow("ubu1 disconnected");
	});

	it("persists cloud_last_sweep_at across DO restarts so deploys do not trigger redundant Vultr polls", async () => {
		const h = makeCloudHarness();
		await h.svc.reconcile();
		expect(h.listMock).toHaveBeenCalledTimes(1);

		// Simulate a controller deploy/hibernation restart 30s later sharing the same persisted meta store.
		h.advanceMs(30_000);
		const restarted = createCloudService(h.ctrl, { provider: () => h.provider });
		await restarted.reconcile();
		expect(h.listMock).toHaveBeenCalledTimes(1);

		// Once 10m have elapsed since the persisted sweep, the restarted service polls again.
		h.advanceMs(10 * 60_000);
		await restarted.reconcile();
		expect(h.listMock).toHaveBeenCalledTimes(2);
	});

	it("defers routine post-startup sweeps on brief relay outages with one WARN before escalating and rate-limiting ERRORs", async () => {
		const h = makeCloudHarness();
		// Establish baseline sweep so lastSweepAt > 0.
		await h.svc.reconcile();
		expect(h.listMock).toHaveBeenCalledTimes(1);

		// 10m later, routine sweep is due while home-LAN relays briefly drop.
		h.advanceMs(10 * 60_000);
		h.listMock.mockRejectedValue(new Error(NO_RELAY_WORKER_MSG));

		// Multiple 15s ticks during a 2m blip defer quietly with a single WARN.
		await expect(h.svc.reconcile()).resolves.toBeUndefined();
		h.advanceMs(60_000);
		await expect(h.svc.reconcile()).resolves.toBeUndefined();
		h.advanceMs(60_000);
		await expect(h.svc.reconcile()).resolves.toBeUndefined();
		expect(h.daemonLogMock).toHaveBeenCalledTimes(1);

		// Past the 5m routine grace window, it escalates to an error, then
		// rate-limits repeated throws to once per 60s.
		h.advanceMs(3 * 60_000);
		await expect(h.svc.reconcile()).rejects.toThrow(NO_RELAY_WORKER_MSG);
		h.advanceMs(15_000);
		await expect(h.svc.reconcile()).resolves.toBeUndefined();
		h.advanceMs(45_000);
		await expect(h.svc.reconcile()).rejects.toThrow(NO_RELAY_WORKER_MSG);

		// Once a relay comes back, the sweep succeeds and resets outage state.
		h.listMock.mockResolvedValue([]);
		h.advanceMs(15_000);
		await expect(h.svc.reconcile()).resolves.toBeUndefined();
	});

	it("escalates urgent post-startup polls faster (60s) when a cloud node is offline", async () => {
		const h = makeCloudHarness();
		await h.svc.reconcile();

		// Node goes offline -> urgent poll needed immediately.
		h.setOnline(false);
		h.listMock.mockRejectedValue(new Error(NO_RELAY_WORKER_MSG));

		await expect(h.svc.reconcile()).resolves.toBeUndefined();
		h.advanceMs(30_000);
		await expect(h.svc.reconcile()).resolves.toBeUndefined();
		h.advanceMs(30_000);
		await expect(h.svc.reconcile()).rejects.toThrow(NO_RELAY_WORKER_MSG);
	});
});

describe("workerRelay", () => {
	function makeRelayCtrl(opts: {
		nodes: Array<{ id: string; hostname: string; online: boolean; draining?: boolean }>;
		cloudNodeIds?: string[];
		callUnary: ReturnType<typeof vi.fn>;
	}) {
		return {
			withOnline: (n: { id: string; hostname: string; online: boolean; draining?: boolean }) => n,
			tunnel: {
				isConnected: (id: string) => opts.nodes.some((n) => n.id === id && n.online),
				callUnary: opts.callUnary,
			},
			store: {
				cloud: {
					list: () => (opts.cloudNodeIds ?? []).map((nodeId) => ({ nodeId })),
				},
				fleet: {
					list: () => opts.nodes.map((node) => ({ node })),
				},
			},
		} as unknown as ControllerContext;
	}

	it("prefers non-draining workers and fails over across online non-cloud relays on WorkerUnreachable for GET", async () => {
		const tried: string[] = [];
		const callUnary = vi.fn(async (_id: string, host: string) => {
			tried.push(host);
			if (host === "ubu1") {
				throw hotbedError(ErrorCode.WorkerUnreachable, "ubu1 disconnected", { retryable: true });
			}
			return create(RelayCloudRequestResponseSchema, {
				status: 200,
				body: new TextEncoder().encode(`ok-via-${host}`),
			});
		});
		const ctrl = makeRelayCtrl({
			nodes: [
				{ id: "n-drain", hostname: "aaa-draining", online: true, draining: true },
				{ id: "n-cloud", hostname: "bbb-cloud", online: true },
				{ id: "n-1", hostname: "ubu1", online: true },
				{ id: "n-2", hostname: "ubu2", online: true },
			],
			cloudNodeIds: ["n-cloud"],
			callUnary,
		});

		const fetchFn = workerRelay(ctrl);
		const res = await fetchFn("GET", "https://api.vultr.com/v2/bare-metals", {});
		expect(res).toEqual({ status: 200, text: "ok-via-ubu2" });
		expect(tried).toEqual(["ubu1", "ubu2"]);
	});

	it("does not retry non-idempotent POST requests across relays after mid-flight disconnect", async () => {
		const tried: string[] = [];
		const callUnary = vi.fn(async (_id: string, host: string) => {
			tried.push(host);
			throw hotbedError(ErrorCode.WorkerUnreachable, `${host} disconnected`, { retryable: true });
		});
		const ctrl = makeRelayCtrl({
			nodes: [
				{ id: "n-1", hostname: "ubu1", online: true },
				{ id: "n-2", hostname: "ubu2", online: true },
			],
			callUnary,
		});

		const fetchFn = workerRelay(ctrl);
		await expect(fetchFn("POST", "https://api.vultr.com/v2/bare-metals", {}, "{}")).rejects.toThrow(
			"ubu1 disconnected",
		);
		expect(tried).toEqual(["ubu1"]);
	});

	it("retries GET once on a freshly reconnected single relay and fails over on raw transport errors", async () => {
		let calls = 0;
		const callUnary = vi.fn(async (_id: string, host: string) => {
			calls++;
			if (calls === 1) {
				throw hotbedError(ErrorCode.WorkerUnreachable, `${host} reconnected`, { retryable: true });
			}
			return create(RelayCloudRequestResponseSchema, {
				status: 200,
				body: new TextEncoder().encode(`ok-attempt-${calls}`),
			});
		});
		const ctrl = makeRelayCtrl({
			nodes: [{ id: "n-2", hostname: "ubu2", online: true }],
			callUnary,
		});

		const fetchFn = workerRelay(ctrl);
		const res = await fetchFn("GET", "https://api.vultr.com/v2/bare-metals", {});
		expect(res).toEqual({ status: 200, text: "ok-attempt-2" });
		expect(calls).toBe(2);
	});
});

describe("VultrProvider offers concurrency and 429 retry", () => {
	it("bounds regional availability concurrency and retries transient 429 on GET", async () => {
		const regions = Array.from({ length: 20 }, (_, i) => `r${String(i).padStart(2, "0")}`);
		let inFlight = 0;
		let peakInFlight = 0;
		let r05Attempts = 0;
		const sleeps: number[] = [];

		const fetchVia: CloudFetch = async (_method, url) => {
			if (url.includes("/v2/plans-metal")) {
				return {
					status: 200,
					text: JSON.stringify({
						plans_metal: [
							{
								id: "vbm-6c-32gb-amd",
								cpu_model: "EPYC 4245P",
								cpu_cores: 6,
								cpu_threads: 12,
								ram: 32768,
								disk: 960,
								disk_count: 2,
								type: "NVMe",
								hourly_cost: 0.41,
								locations: regions,
								deploy_ondemand: true,
							},
							{
								id: "vbm-reserved-only",
								cpu_model: "EPYC 9254",
								cpu_cores: 24,
								cpu_threads: 48,
								ram: 393216,
								disk: 480,
								disk_count: 2,
								type: "SSD",
								hourly_cost: 1.0,
								locations: ["never-queried"],
								deploy_ondemand: false,
							},
						],
					}),
				};
			}
			expect(url).not.toContain("never-queried");
			inFlight++;
			peakInFlight = Math.max(peakInFlight, inFlight);
			try {
				await Promise.resolve();
				if (url.includes("/v2/regions/r05/availability")) {
					r05Attempts++;
					if (r05Attempts <= 2) {
						return { status: 429, text: JSON.stringify({ error: "rate limit exceeded" }) };
					}
				}
				return { status: 200, text: JSON.stringify({ available_plans: ["vbm-6c-32gb-amd"] }) };
			} finally {
				inFlight--;
			}
		};

		const provider = new VultrProvider("key", fetchVia, "https://api.vultr.com", async (ms) => {
			sleeps.push(ms);
		});
		const offers = await provider.offers("");
		expect(offers).toHaveLength(1);
		expect(offers[0]?.regions).toEqual(regions);
		expect(peakInFlight).toBeLessThanOrEqual(VULTR_STOCK_CONCURRENCY);
		expect(peakInFlight).toBeGreaterThan(1);
		expect(r05Attempts).toBe(3);
		expect(sleeps).toEqual([350, 700]);
	});

	it("does not retry non-idempotent POST requests on 429", async () => {
		let attempts = 0;
		const sleeps: number[] = [];
		const fetchVia: CloudFetch = async () => {
			attempts++;
			return { status: 429, text: JSON.stringify({ error: "rate limit exceeded" }) };
		};
		const provider = new VultrProvider("key", fetchVia, "https://api.vultr.com", async (ms) => {
			sleeps.push(ms);
		});
		await expect(
			provider.create({
				plan: "vbm-6c-32gb-amd",
				region: "ord",
				hostname: "vultr-ord-1",
				label: "hotbed vultr-ord-1",
				userData: "#!/bin/sh\n",
				tags: ["hotbed-cluster:test"],
			}),
		).rejects.toThrow("429 rate limit exceeded");
		expect(attempts).toBe(1);
		expect(sleeps).toEqual([]);
	});

	it("marks Intel Xeon E-2xxx and E3-1xxx client dies unfit and reports omitted plans (#19917)", async () => {
		expect(unfitCpu("E-2388G")).toMatch(/39 physical address bits/);
		expect(unfitCpu("Intel Xeon E-2288G")).toMatch(/39 physical address bits/);
		expect(unfitCpu("E3-1270")).toMatch(/<= 39 physical address bits/);
		expect(unfitCpu("Xeon E3-1270 v6")).toMatch(/<= 39 physical address bits/);
		expect(unfitCpu("Intel Xeon E3-1230")).toMatch(/<= 39 physical address bits/);
		expect(unfitCpu("EPYC 4245P")).toBe("");
		expect(unfitCpu("Xeon Gold 6442Y")).toBe("");

		const h = makeCloudHarness();
		h.provider.offers = async () => [
			{
				id: "vbm-4c-32gb",
				cpuModel: "E3-1270",
				cores: 4,
				threads: 8,
				ramMib: 32768,
				disks: "2x240GB SSD",
				hourlyUsd: 0.18,
				regions: ["sgp"],
				unfit: unfitCpu("E3-1270"),
			},
			{
				id: "vbm-6c-32gb-amd",
				cpuModel: "EPYC 4245P",
				cores: 6,
				threads: 12,
				ramMib: 32768,
				disks: "2x480GB NVMe",
				hourlyUsd: 0.25,
				regions: ["ewr", "sgp"],
				unfit: unfitCpu("EPYC 4245P"),
			},
		];
		const res = await h.svc.impl.listCloudOffers({ region: "" } as never, {} as never);
		expect(res.offers?.map((o) => o.plan)).toEqual(["vbm-6c-32gb-amd"]);
		expect(res.omitted).toHaveLength(1);
		expect(res.omitted?.[0]?.plan).toBe("vbm-4c-32gb");
		expect(res.omitted?.[0]?.cpuModel).toBe("E3-1270");
		expect(res.omitted?.[0]?.reason).toMatch(/<= 39 physical address bits/);
		expect(res.omitted?.[0]?.regions).toEqual(["sgp"]);
	});

	it("recovers an orphaned DRAINING cloud node after controller restart and destroys it once idle (#19928)", async () => {
		const h = makeCloudHarness();
		h.setBusy(false);

		// Simulate a cloud node left in DRAINING by an earlier ControllerDO instance
		// that restarted mid-drain, with its fleet node cordoned for shutdown.
		const setDrainingMock = vi.fn();
		const fleetRow = {
			node: {
				id: "node-vultr-1",
				hostname: "vultr-ord-test",
				draining: true,
				drainReason: "cloud node shutting down",
			},
			hb: undefined,
		};
		(
			h.ctrl.store.fleet as unknown as {
				list: () => unknown[];
				setDraining: typeof setDrainingMock;
			}
		).list = () => [fleetRow];
		(
			h.ctrl.store.fleet as unknown as {
				setDraining: typeof setDrainingMock;
			}
		).setDraining = setDrainingMock;

		const node = h.getNode();
		const originalWorkAt = node.lastWorkAt!;
		node.state = CloudNodeState.DRAINING;
		node.detail = "migrating 1 workspace off vultr-ord-test";
		h.ctrl.store.cloud.save(node);

		// Make a brand-new cloud service instance (simulating ControllerDO restart).
		const restarted = createCloudService(h.ctrl, { provider: () => h.provider });

		// First reconcile (10m after lastWorkAt): recovers orphaned DRAINING -> READY,
		// uncordons the node, and preserves original lastWorkAt (does NOT refresh it).
		h.advanceMs(10 * 60_000);
		await restarted.reconcile();
		expect(h.getNode().state).toBe(CloudNodeState.READY);
		expect(h.getNode().lastWorkAt).toBe(originalWorkAt);
		expect(setDrainingMock).toHaveBeenCalledWith("node-vultr-1", false, "");
		expect(h.destroyMock).not.toHaveBeenCalled();

		// Advance past the 30m idleDestroyAfter -> server is destroyed automatically.
		h.advanceMs(20 * 60_000);
		await restarted.reconcile();
		expect(h.destroyMock).toHaveBeenCalledWith("bm-1");
		expect(h.getNode().state).toBe(CloudNodeState.DESTROYING);
	});
});
