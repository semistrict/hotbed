import { create } from "@bufbuild/protobuf";
import { createContextValues } from "@connectrpc/connect";
import { describe, expect, it, vi } from "vite-plus/test";
import { AWS_CALL_BUDGET_MS, AwsProvider } from "../src/cloud/aws.ts";
import type { CloudProviderName } from "../src/cloud/policies.ts";
import type { CloudFetch, CloudInstance, CloudProvider } from "../src/cloud/provider.ts";
import { NO_RELAY_WORKER_MSG, workerRelay } from "../src/cloud/relay.ts";
import { unfitCpu, VULTR_STOCK_CONCURRENCY, VultrProvider } from "../src/cloud/vultr.ts";
import { CALLER_KEY } from "../src/connect-adapter.ts";
import type { ControllerContext } from "../src/context.ts";
import { MAINTENANCE_STEP_TIMEOUT_MS } from "../src/controller-do.ts";
import { ErrorCode, hotbedError } from "../src/errors.ts";
import {
	AuthorizeCloudSSHRequestSchema,
	CloudSSHKeyResultSchema,
	EnsureCloudSSHKeyRequestSchema,
	CloudNodeSchema,
	CloudNodeState,
	CommandSchema,
	CommandState,
	DestroyCloudNodeRequestSchema,
	ListCloudOffersRequestSchema,
	RelayCloudRequestResponseSchema,
	StampSchema,
	type CloudNode,
} from "../src/gen/hotbed/v1/hotbed_pb.ts";
import { cloudCostUsd, createCloudService } from "../src/services/cloud.ts";

/** A running EC2 instance. */
function awsServer(id: string, region: string, over: Partial<CloudInstance> = {}): CloudInstance {
	return {
		id,
		region,
		label: "",
		mainIp: "",
		status: "running",
		installed: true,
		gone: false,
		orderId: "",
		...over,
	};
}

function makeCloudHarness() {
	let nowMs = 1_700_000_000_000;
	let online = true;
	let hasActiveCommand = true;
	const cloudNodes = new Map<string, CloudNode>();
	const servers = new Map<string, CloudInstance>();

	const listMock = vi.fn(async (_tag: string, _region: string): Promise<CloudInstance[]> => [
		...servers.values(),
	]);
	const destroyMock = vi.fn(async ({ id }: { id: string; region: string }) => {
		return !servers.delete(id);
	});
	const provider: CloudProvider = {
		verify: async () => {},
		offers: async () => [],
		regionNames: async () => ({}),
		create: async () => {
			throw new Error("unexpected create");
		},
		regions: [],
		list: listMock,
		findOrder: async () => null,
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
		region: "ord",
		label: `hotbed ${hostname}`,
		mainIp: "198.51.100.10",
		status: "active",
		installed: true,
		gone: false,
		orderId: "",
	});

	// AWS's half, off until a test sets its secret.
	const awsServers = new Map<string, CloudInstance>();
	const awsListMock = vi.fn(async (_tag: string, region: string): Promise<CloudInstance[]> =>
		[...awsServers.values()].filter((s) => s.region === region),
	);
	const awsFindOrderMock = vi.fn(
		async (orderId: string, region: string): Promise<CloudInstance | null> =>
			[...awsServers.values()].find((s) => s.orderId === orderId && s.region === region) ?? null,
	);
	const awsDestroyMock = vi.fn(async ({ id }: { id: string; region: string }) => {
		const i = awsServers.get(id);
		if (i) awsServers.set(id, { ...i, status: "shutting-down" });
		return !i;
	});
	let awsSet = false;
	const aws: CloudProvider = {
		...provider,
		regions: ["us-east-1", "us-east-2", "us-west-2"],
		list: awsListMock,
		findOrder: awsFindOrderMock,
		destroy: awsDestroyMock,
	};

	const meta = new Map<string, string>();
	const daemonLogMock = vi.fn();
	const ctrl = {
		clusterId: "test-cluster",
		now: () => nowMs,
		withOnline: (n: { id: string }) => ({ ...n, online }),
		nodeChanges: { wake: () => {} },
		capacityChanges: { wake: () => {} },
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
				joinTokenOf: (h: string) => `jt_${h}`,
				secret: (name: string) =>
					name === "vultr" || (name === "aws" && awsSet) ? { value: "key-test" } : null,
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

	const deps = { provider: (name: CloudProviderName) => (name === "aws" ? aws : provider) };
	const svc = createCloudService(ctrl, deps);
	/** Has a fresh AWS node, its order given `ageMs` ago, beside the Vultr one. */
	const addAwsNode = (over: Partial<CloudNode>, server?: Partial<CloudInstance>) => {
		awsSet = true;
		const n = create(CloudNodeSchema, {
			hostname: "aws-us-east-2-test",
			provider: "aws",
			region: "us-east-2",
			plan: "r8id.2xlarge",
			instanceId: "i-1",
			state: CloudNodeState.CREATING,
			idleDestroyAfter: "30m",
			deleteAt: BigInt(nowMs + 4 * 3_600_000),
			reserved: true,
			created: create(StampSchema, { at: BigInt(nowMs) }),
		});
		Object.assign(n, over);
		cloudNodes.set(n.hostname, n);
		if (server) {
			awsServers.set("i-1", awsServer("i-1", n.region, { orderId: `jt_${n.hostname}`, ...server }));
		}
		return () => cloudNodes.get(n.hostname)!;
	};
	return {
		addAwsNode,
		awsServers,
		awsListMock,
		awsFindOrderMock,
		awsDestroyMock,
		restart: () => createCloudService(ctrl, deps),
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

describe("cloud SSH administration", () => {
	const key = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEB";
	const admin = (orgRole: string) =>
		({
			values: createContextValues().set(CALLER_KEY, {
				role: "owner",
				hostname: "pc",
				login: "me",
				orgRole,
			} as never),
		}) as never;

	it("checks admin status before touching the store or dispatching either operation", async () => {
		const h = makeCloudHarness();
		const read = vi.spyOn(h.ctrl.store.cloud, "secret");
		const ctx = admin("member");
		expect(() =>
			h.svc.impl.ensureCloudSSHKey(create(EnsureCloudSSHKeyRequestSchema, { publicKey: key }), ctx),
		).toThrow("only organization admins");
		await expect(
			h.svc.impl.authorizeCloudSSH(create(AuthorizeCloudSSHRequestSchema, { publicKey: key }), ctx),
		).rejects.toThrow("only organization admins");
		expect(read).not.toHaveBeenCalled();
	});

	it("only sends approved keys to the bound, ready worker in this organization", async () => {
		const h = makeCloudHarness();
		const node = h.getNode();
		const ctx = admin("admin");
		const result = create(CloudSSHKeyResultSchema, { added: true, hostKey: key });
		const callUnary = vi.fn().mockResolvedValue(result);
		Object.assign(h.ctrl, { tunnel: { callUnary } });
		const active = { id: node.nodeId, hostname: "different", draining: false };
		Object.assign(h.ctrl.store.fleet, {
			tryGetActive: (id: string) => (id === active.id ? { node: active } : undefined),
		});
		let saved = "";
		const putSecret = vi.fn(({ value }: { value: string }) => {
			saved = value;
		});
		Object.assign(h.ctrl.store.cloud, { secret: () => ({ value: saved }), putSecret });
		const authorize = () =>
			h.svc.impl.authorizeCloudSSH(
				create(AuthorizeCloudSSHRequestSchema, {
					hostname: node.hostname,
					publicKey: key + " comment",
				}),
				ctx,
			);
		await expect(authorize()).rejects.toThrow("not approved");
		const ensure = create(EnsureCloudSSHKeyRequestSchema, { publicKey: key });
		await h.svc.impl.ensureCloudSSHKey(ensure, ctx);
		await h.svc.impl.ensureCloudSSHKey(ensure, ctx);
		expect(putSecret).toHaveBeenCalledExactlyOnceWith({
			name: "ssh-authorized-keys",
			value: key,
			updatedAt: h.ctrl.now(),
			updatedBy: "me",
		});
		await expect(authorize()).rejects.toThrow("ready managed");
		active.hostname = node.hostname;
		node.state = CloudNodeState.DESTROYING;
		await expect(authorize()).rejects.toThrow("ready managed");
		expect(callUnary).not.toHaveBeenCalled();
		node.state = CloudNodeState.READY;
		expect(await authorize()).toEqual(result);
		expect(callUnary).toHaveBeenCalledExactlyOnceWith(
			node.nodeId,
			node.hostname,
			"/hotbed.v1.WorkspaceService/InstallCloudSSHKey",
			expect.anything(),
			expect.objectContaining({
				nodeId: node.nodeId,
				hostname: node.hostname,
				actor: "me",
				publicKey: key,
			}),
			CloudSSHKeyResultSchema,
			expect.any(Number),
		);
	});
});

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
		expect(h.destroyMock).toHaveBeenCalledWith({ id: "bm-1", region: "ord" });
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
		expect(h.destroyMock).toHaveBeenCalledWith({ id: "bm-1", region: "ord" });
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

describe("cloud reconcile of AWS nodes", () => {
	const HOUR = 3_600_000;
	const server = { id: "i-1", region: "us-east-2" };

	it("deletes a busy, online node at its deadline, between sweeps", async () => {
		const h = makeCloudHarness();
		const node = h.addAwsNode(
			{ state: CloudNodeState.READY, nodeId: "node-vultr-1", readyAt: 1n, lastWorkAt: 1n },
			{},
		);
		await h.svc.reconcile();
		h.advanceMs(4 * HOUR - 60_000);
		await h.svc.reconcile();
		expect(h.awsDestroyMock).not.toHaveBeenCalled();
		h.advanceMs(60_000);
		await h.svc.reconcile();
		expect(h.awsDestroyMock).toHaveBeenCalledWith(server);
		expect(node().state).toBe(CloudNodeState.DESTROYING);
		expect(node().destroyed?.reason).toContain("--max-lifetime");
	});

	it.each([
		CloudNodeState.CREATING,
		CloudNodeState.BOOTING,
		CloudNodeState.FAILED,
		CloudNodeState.READY,
		CloudNodeState.DRAINING,
	])("deletes at the deadline from state %s, after a controller restart", async (state) => {
		const h = makeCloudHarness();
		const node = h.addAwsNode({ state }, {});
		h.advanceMs(4 * HOUR);
		await h.restart().reconcile();
		expect(h.awsDestroyMock).toHaveBeenCalledWith(server);
		expect(node().state).toBe(CloudNodeState.DESTROYING);
	});

	it("never takes a server missing from EC2's list for gone, however old", async () => {
		const h = makeCloudHarness();
		const node = h.addAwsNode({}); // ordered, and never listed
		for (let i = 0; i < 6; i++) {
			await h.svc.reconcile();
			expect(node().state).toBe(CloudNodeState.CREATING);
			h.advanceMs(9 * 60_000);
		}
		// Its time limits hold all the same: failed at an hour, deleted 30m on.
		h.advanceMs(10 * 60_000);
		await h.svc.reconcile();
		expect(node().state).toBe(CloudNodeState.FAILED);
		h.advanceMs(31 * 60_000);
		await h.svc.reconcile();
		expect(h.awsDestroyMock).toHaveBeenCalledWith(server);
		// EC2 knows of none such, so long after its order: it is gone.
		expect(node().state).toBe(CloudNodeState.DESTROYED);
	});

	it("takes a server listed as terminated for gone, and deletes no stray that is", async () => {
		const h = makeCloudHarness();
		const node = h.addAwsNode({}, { status: "terminated", gone: true });
		h.awsServers.set("i-ended", { ...h.awsServers.get("i-1")!, id: "i-ended", label: "" });
		await h.svc.reconcile();
		expect(node().state).toBe(CloudNodeState.DESTROYED);
		expect(node().destroyed?.reason).toContain("deleted outside hotbed");
		expect(h.awsDestroyMock).not.toHaveBeenCalled();
	});

	/** Has one region's list answer as fn does; the others list what they hold. */
	const inRegion = (
		h: ReturnType<typeof makeCloudHarness>,
		region: string,
		fn: () => Promise<CloudInstance[]>,
	) =>
		h.awsListMock.mockImplementation(async (_tag, r) =>
			r === region ? fn() : [...h.awsServers.values()].filter((s) => s.region === r),
		);

	it("applies time limits and deletes strays while another region, or its own, can't be listed", async () => {
		const h = makeCloudHarness();
		const node = h.addAwsNode({ state: CloudNodeState.BOOTING }); // us-east-2
		h.awsServers.set("i-stray", awsServer("i-stray", "us-west-2"));
		inRegion(h, "us-east-2", async () => {
			throw new Error("us-east-2 is down");
		});
		await expect(h.svc.reconcile()).rejects.toThrow("us-east-2 is down");
		expect(h.awsDestroyMock.mock.calls.map(([s]) => s.id)).toEqual(["i-stray"]);
		h.advanceMs(4 * HOUR);
		await expect(h.svc.reconcile()).rejects.toThrow("us-east-2 is down");
		expect(h.awsDestroyMock).toHaveBeenCalledWith(server);
		expect(node().destroyed?.reason).toContain("--max-lifetime");
	});

	it("deletes in one region while another's list, or another deletion there, is still unanswered", async () => {
		const h = makeCloudHarness();
		const node = h.addAwsNode({ state: CloudNodeState.BOOTING }, {});
		h.awsServers.set("i-0", awsServer("i-0", "us-east-2")); // a stray beside it
		h.advanceMs(4 * HOUR);
		const never = new Promise<never>(() => {});
		inRegion(h, "us-west-2", () => never);
		const asked: string[] = [];
		h.awsDestroyMock.mockImplementation(async ({ id }) => {
			asked.push(id);
			return never;
		});
		void h.svc.reconcile();
		await vi.waitFor(() => expect(asked.sort()).toEqual(["i-0", "i-1"]));
		expect(node().state).toBe(CloudNodeState.DESTROYING);
	});

	it("knows the server of a lost order by its order, whatever it is called now", async () => {
		const h = makeCloudHarness();
		const node = h.addAwsNode({ instanceId: "" }, { label: "renamed by a tag policy" });
		h.awsDestroyMock.mockRejectedValue(new Error("TerminateInstances is down"));
		h.advanceMs(4 * HOUR);
		await expect(h.svc.reconcile()).rejects.toThrow("TerminateInstances is down");
		expect(node().instanceId).toBe("i-1");
		// Not over until it is deleted: its key may not be removed before.
		expect(node().state).toBe(CloudNodeState.DESTROYING);
	});

	it("keeps hold of a lost order's server that no list shows, its cluster tag gone", async () => {
		const h = makeCloudHarness();
		const node = h.addAwsNode({ instanceId: "" }, {});
		h.awsListMock.mockResolvedValue([]);
		h.advanceMs(HOUR + 1);
		// Not given up for want of an answer either.
		h.awsFindOrderMock.mockRejectedValueOnce(new Error("EC2 is down"));
		await expect(h.svc.reconcile()).rejects.toThrow("EC2 is down");
		expect(node().instanceId).toBe("");
		expect(node().state).not.toBe(CloudNodeState.DESTROYED);

		await h.svc.reconcile();
		expect(h.awsFindOrderMock).toHaveBeenLastCalledWith("jt_aws-us-east-2-test", "us-east-2");
		expect(node().instanceId).toBe("i-1");
		// The key may end no server without the tag: it says so on every pass,
		// and the node stays in cloud ls.
		h.awsDestroyMock.mockRejectedValue(new Error("UnauthorizedOperation"));
		h.advanceMs(4 * HOUR);
		await expect(h.svc.reconcile()).rejects.toThrow("UnauthorizedOperation");
		expect(node().state).toBe(CloudNodeState.DESTROYING);
	});

	it("takes no other order's server for its own, though it has its label", async () => {
		const h = makeCloudHarness();
		const node = h.addAwsNode(
			{ instanceId: "" },
			{ orderId: "jt_other", label: "hotbed aws-us-east-2-test" },
		);
		await h.svc.reconcile();
		expect(node().instanceId).toBe("");
		expect(h.awsDestroyMock).toHaveBeenCalledWith(server);
	});

	it("gives up an unconfirmed order only once its region could be asked", async () => {
		const h = makeCloudHarness();
		const node = h.addAwsNode({ instanceId: "" });
		inRegion(h, "us-east-2", async () => {
			throw new Error("us-east-2 is down");
		});
		h.advanceMs(2 * HOUR);
		await expect(h.svc.reconcile()).rejects.toThrow();
		expect(node().state).toBe(CloudNodeState.CREATING);
		inRegion(h, "us-east-2", async () => []);
		await h.svc.reconcile();
		expect(node().state).toBe(CloudNodeState.DESTROYED);
	});

	it.each([CloudNodeState.DESTROYING, CloudNodeState.DESTROYED])(
		"leaves a node its lifetime put in state %s as it is when its drain ends",
		async (ended) => {
			const h = makeCloudHarness();
			const node = h.addAwsNode({ state: CloudNodeState.READY, nodeId: "node-vultr-1" }, {});
			// What the drain moves, which fails here, as its source goes away.
			const liveOnNode = vi
				.fn()
				.mockReturnValueOnce([{ id: "ws-1", session: "s" }])
				.mockImplementation(() => {
					expect(node().state).toBe(CloudNodeState.DRAINING);
					node().state = ended;
					return [{ id: "ws-1", session: "s" }];
				});
			Object.assign(h.ctrl.store, { workspaces: { liveOnNode } });
			Object.assign(h.ctrl.store.fleet, { setDraining: () => {} });
			Object.assign(h.ctrl, {
				userStamp: () => ({ by: create(StampSchema) }),
			});
			const values = createContextValues().set(CALLER_KEY, {
				role: "owner",
				hostname: "mac",
				login: "me",
			} as never);
			const res = await h.svc.impl.destroyCloudNode(
				create(DestroyCloudNodeRequestSchema, { hostname: node().hostname }),
				{ values } as never,
			);
			expect(liveOnNode).toHaveBeenCalledTimes(2);
			expect(res.state).toBe(ended);
			expect(node().state).toBe(ended);
		},
	);

	it("counts what a server costs until it is gone, not until its deletion is asked for", async () => {
		const h = makeCloudHarness();
		const node = h.addAwsNode({ state: CloudNodeState.READY, hourlyUsd: 1 }, {});
		h.advanceMs(4 * HOUR);
		await h.svc.reconcile();
		h.advanceMs(HOUR);
		expect(cloudCostUsd(node(), h.ctrl.now())).toBeCloseTo(5);
		h.awsServers.set("i-1", { ...h.awsServers.get("i-1")!, status: "terminated", gone: true });
		await h.svc.reconcile();
		h.advanceMs(HOUR);
		expect(cloudCostUsd(node(), h.ctrl.now())).toBeCloseTo(5);
	});

	it("does not take a server ordered while the list was being made for gone", async () => {
		const h = makeCloudHarness();
		// Vultr's list has no lag, so only the order of events protects it.
		h.listMock.mockImplementationOnce(async () => {
			h.getNode().instanceId = "bm-late";
			return [];
		});
		h.getNode().instanceId = "";
		await h.svc.reconcile();
		expect(h.getNode().state).toBe(CloudNodeState.READY);
	});

	it("goes on asking for a young server's deletion though EC2 knows of none such yet", async () => {
		const h = makeCloudHarness();
		const node = h.addAwsNode({ state: CloudNodeState.DESTROYING });
		await h.svc.reconcile();
		h.advanceMs(14 * 60_000);
		await h.svc.reconcile();
		expect(h.awsDestroyMock).toHaveBeenCalledTimes(2);
		expect(node().state).toBe(CloudNodeState.DESTROYING);
		h.advanceMs(60_000);
		await h.svc.reconcile();
		expect(node().state).toBe(CloudNodeState.DESTROYED);
	});

	it("deletes the server of an order whose answer was lost, once destroyed", async () => {
		const h = makeCloudHarness();
		const node = h.addAwsNode({ instanceId: "", state: CloudNodeState.DESTROYING }, {});
		await h.svc.reconcile();
		expect(node().instanceId).toBe("i-1");
		expect(h.awsDestroyMock).toHaveBeenCalledWith(server);
	});

	it("deletes AWS servers while Vultr can't be reached, and the other way round", async () => {
		const h = makeCloudHarness();
		h.addAwsNode({}, {});
		await h.svc.reconcile();
		h.advanceMs(4 * HOUR);
		h.listMock.mockRejectedValue(new Error("vultr is down"));
		await expect(h.svc.reconcile()).rejects.toThrow("vultr is down");
		expect(h.awsDestroyMock).toHaveBeenCalledWith(server);

		h.listMock.mockReset();
		h.listMock.mockResolvedValue([awsServer("bm-stray", "ord")]);
		h.awsListMock.mockRejectedValue(new Error("aws is down"));
		h.advanceMs(HOUR);
		await expect(h.svc.reconcile()).rejects.toThrow("aws is down");
		expect(h.destroyMock).toHaveBeenCalledWith(expect.objectContaining({ id: "bm-stray" }));
	});

	it("deletes strays of every region, though it has no live node", async () => {
		const h = makeCloudHarness();
		h.addAwsNode({ state: CloudNodeState.DESTROYED, instanceId: "i-old" });
		for (const region of ["us-east-1", "us-west-2"]) {
			h.awsServers.set(`i-${region}`, awsServer(`i-${region}`, region));
		}
		await h.svc.reconcile();
		expect(h.awsDestroyMock.mock.calls.map(([s]) => [s.id, s.region])).toEqual([
			["i-us-east-1", "us-east-1"],
			["i-us-west-2", "us-west-2"],
		]);
	});
});

describe("AwsProvider calls", () => {
	it("gives up on an EC2 that does not answer in time to list and delete within one maintenance step", async () => {
		let nowMs = 0;
		const timeouts: number[] = [];
		const aws = new AwsProvider(
			{ accessKeyId: "AKIA", secretAccessKey: "s" },
			async (_method, _url, _headers, _body, timeoutMs) => {
				timeouts.push(timeoutMs!);
				nowMs += timeoutMs!;
				throw new Error("timed out");
			},
			undefined,
			{
				now: () => nowMs,
				sleep: async (ms) => {
					nowMs += ms;
				},
			},
		);
		await expect(aws.list("hotbed-c", "us-east-2")).rejects.toThrow("timed out");
		await expect(aws.destroy({ id: "i-1", region: "us-east-2" })).rejects.toThrow("timed out");
		expect(timeouts.length).toBeGreaterThan(2);
		expect(Math.min(...timeouts)).toBeGreaterThan(0);
		expect(nowMs).toBeLessThanOrEqual(2 * AWS_CALL_BUDGET_MS);
		expect(2 * AWS_CALL_BUDGET_MS).toBeLessThan(MAINTENANCE_STEP_TIMEOUT_MS);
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
				tag: "hotbed-test",
				orderId: "jt_test",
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
		const res = await h.svc.impl.listCloudOffers(create(ListCloudOffersRequestSchema), {} as never);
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
		expect(h.destroyMock).toHaveBeenCalledWith({ id: "bm-1", region: "ord" });
		expect(h.getNode().state).toBe(CloudNodeState.DESTROYING);
	});

	it("maps HTTP 400 UnrecognizedClientException from AWS JSON APIs to NOT_AUTHORIZED", async () => {
		const fetchVia: CloudFetch = async () => ({
			status: 400,
			text: JSON.stringify({
				__type: "UnrecognizedClientException",
				message: "The security token included in the request is invalid.",
			}),
		});
		const aws = new AwsProvider(
			{ accessKeyId: "AKIAINVALID", secretAccessKey: "bad-secret" },
			fetchVia,
		);
		await expect(aws.offers("")).rejects.toMatchObject({
			code: ErrorCode.NotAuthorized,
		});
	});
});
