import { create } from "@bufbuild/protobuf";
import { describe, expect, it, vi } from "vite-plus/test";
import type { CloudInstance, CloudProvider } from "../src/cloud/vultr.ts";
import type { ControllerContext } from "../src/context.ts";
import {
	CloudNodeSchema,
	CloudNodeState,
	CommandSchema,
	CommandState,
	StampSchema,
	type CloudNode,
} from "../src/gen/hotbed/v1/hotbed_pb.ts";
import { createCloudService, NO_RELAY_WORKER_MSG } from "../src/services/cloud.ts";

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

	const ctrl = {
		clusterId: "test-cluster",
		now: () => nowMs,
		withOnline: (n: { id: string }) => ({ ...n, online }),
		retireNode: vi.fn(async () => {}),
		store: {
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
			},
			workerConfigs: { delete: () => {} },
			daemonLogs: { log: () => {} },
		},
	} as unknown as ControllerContext;

	const svc = createCloudService(ctrl, { provider: () => provider });
	return {
		svc,
		listMock,
		destroyMock,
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
});
