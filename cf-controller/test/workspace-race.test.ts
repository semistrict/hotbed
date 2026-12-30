import { create } from "@bufbuild/protobuf";
import { describe, expect, it, vi } from "vite-plus/test";
import { CapacityWaiters } from "../src/capacity-waiters.ts";
import { ControllerContext } from "../src/context.ts";
import { ErrorCode, hotbedError, type HotbedError } from "../src/errors.ts";
import { CIMemoryQueue } from "../src/placement.ts";
import {
	AbortWorkspaceMigrationResponseSchema,
	AllowWorkspacePreCopyResponseSchema,
	PreCopyWorkspaceResponseSchema,
	AdmissionSchema,
	AdmissionSignalSchema,
	CladefsCellSchema,
	CommandSchema,
	CommandState,
	FinalizeWorkspaceMigrationResponseSchema,
	FinishedCommandSchema,
	FreezeWorkspaceMigrationResponseSchema,
	GetCommandRequestSchema,
	GetSessionRequestSchema,
	ImportWorkspaceMigrationResponseSchema,
	ListCommandsRequestSchema,
	ListWorkspacesRequestSchema,
	MigratedCommandSchema,
	MigrationPayloadSchema,
	OpenShellRequestSchema,
	OpenShellResponseSchema,
	PrepareWorkspaceMigrationResponseSchema,
	RunCommandRequestSchema,
	CreateWorkspaceRequestSchema,
	HeartbeatRequestSchema,
	NodeSchema,
	PlacementSchema,
	ProjectSchema,
	RepoSchema,
	ResourcesSchema,
	SessionSchema,
	SessionWorkspaceSchema,
	SyncHeaderSchema,
	SyncRequestSchema,
	SyncResponseSchema,
	NodeUsageSchema,
	WorkspaceSchema,
	WorkspaceState,
	type PlacementDecision,
	type Workspace,
} from "../src/gen/hotbed/v1/hotbed_pb.ts";
import { createSessionService } from "../src/services/sessions.ts";
import { createWorkspaceService, discardRacedWorkspace } from "../src/services/workspaces.ts";
import { Wakeups } from "../src/wakeups.ts";
import { WorkerTunnelClient, type WorkerTunnelDO } from "../src/worker-tunnel-do.ts";

/** Waiters whose sessions all have priority 0 unless told, where none waits yet. */
function newWaiters(
	priorityOf: (session: string) => number = () => 0,
	onRoomFreed: () => void = () => {},
): CapacityWaiters {
	return new CapacityWaiters(() => 10_000, priorityOf, onRoomFreed);
}

/** The parts of ControllerContext that say no workspace is moving. */
const noMoves = {
	activeMigrationPromises: new Map<string, Promise<void>>(),
	awaitMigrationCutover: async () => {},
	beginWorkspaceCommand: () => () => {},
	noteRecentWorkspaceCommand: () => {},
};

/** The parts of ControllerContext discardRacedWorkspace uses, recording what it did. */
function fakeController(opts: { releaseFails?: unknown } = {}) {
	const background: Promise<unknown>[] = [];
	const released: string[] = [];
	const rowsReleased: string[] = [];
	const tunnelCalls: Array<{ node: string; method: string }> = [];
	const ctrl = {
		waitUntil: (p: Promise<unknown>) => background.push(p),
		now: () => 1_000,
		releaseWorkspace: async (id: string) => {
			if (opts.releaseFails) throw opts.releaseFails;
			released.push(id);
		},
		tunnel: {
			callUnary: async (node: string, _host: string, method: string) => {
				tunnelCalls.push({ node, method });
				throw hotbedError(ErrorCode.NotFound, "no workspace");
			},
		},
		store: {
			meta: emptyMeta,
			cloud: noReservedNode,
			workspaces: { release: (id: string) => rowsReleased.push(id) },
			daemonLogs: { log: () => {} },
		},
	} as unknown as ControllerContext;
	return { ctrl, background, released, rowsReleased, tunnelCalls };
}

const loser = { host: "slow-host", view: { node: { id: "node-slow" } } };

/** The meta of a controller with nothing under way, such as a migration. */
const emptyMeta = { get: () => null, set: () => {}, delete: () => {} };
const noReservedNode = { isReserved: (_nodeId: string) => false };

function deferred() {
	let resolve!: (v: { ws?: Workspace; err?: unknown }) => void;
	const promise = new Promise<{ ws?: Workspace; err?: unknown }>((r) => (resolve = r));
	return { promise, resolve };
}

/** What a worker's heartbeat says of its cladefsd, for cells to move from it and to it. */
const movable = {
	cladefsIncarnation: 7n,
	cladefsPeerAddr: "10.0.0.7:9185",
	cladefsPeerSite: "home",
};

describe("discardRacedWorkspace", () => {
	it("aborts the loser and releases what it made as background work the response does not wait for", async () => {
		const f = fakeController();
		const ac = new AbortController();
		const creating = deferred();

		discardRacedWorkspace(f.ctrl, loser, "ws-lost", ac, creating.promise);

		expect(ac.signal.aborted).toBe(true);
		expect(f.background).toHaveLength(1);
		// The winner's response goes out now; the loser has not settled yet.
		expect(f.released).toEqual([]);

		creating.resolve({ ws: create(WorkspaceSchema, { id: "ws-lost" }) });
		await Promise.all(f.background);
		expect(f.released).toEqual(["ws-lost"]);
		expect(f.tunnelCalls).toEqual([]);
	});

	it("releases by ID a workspace the worker may have made as its creation was aborted", async () => {
		const f = fakeController();
		const creating = deferred();
		discardRacedWorkspace(f.ctrl, loser, "ws-aborted", new AbortController(), creating.promise);
		creating.resolve({ err: new Error("aborted") });
		await Promise.all(f.background);
		expect(f.tunnelCalls).toEqual([
			{ node: "node-slow", method: "/hotbed.v1.WorkspaceService/ReleaseWorkspace" },
		]);
	});

	it("releases the row of a loser whose worker went away: its heartbeat releases the rest", async () => {
		const f = fakeController({
			releaseFails: hotbedError(ErrorCode.WorkerUnreachable, "slow-host is offline"),
		});
		const creating = deferred();
		discardRacedWorkspace(f.ctrl, loser, "ws-gone", new AbortController(), creating.promise);
		creating.resolve({ ws: create(WorkspaceSchema, { id: "ws-gone" }) });
		await Promise.all(f.background);
		expect(f.rowsReleased).toEqual(["ws-gone"]);
	});
});

describe("createWhenFree max queue wait", () => {
	it("cancels with an error once maxQueueWaitMs elapses while all nodes stay busy", async () => {
		const busyNode = (id: string, hostname: string) => ({
			node: create(NodeSchema, { id, hostname, online: true }),
			online: true,
			tunnelConnected: true,
			hb: create(HeartbeatRequestSchema, {
				resources: create(ResourcesSchema, {
					arch: "amd64",
					cpus: 16,
					memoryBytes: 32n * 1024n ** 3n,
					runtimes: ["vm"],
				}),
				admission: create(AdmissionSchema, {
					holding: true,
					reason: "CPU pressure 90%",
					signals: [create(AdmissionSignalSchema, { name: "cpu-pressure", holding: true })],
				}),
			}),
			commands: [],
			bases: [],
			workspaces: [],
		});
		const ctrl = {
			now: () => 10_000,
			placementWaitCapMs: 20,
			maxQueueWaitMs: 60,
			nodeChanges: new Wakeups(),
			capacityChanges: new Wakeups(),
			capacityWaiters: newWaiters(),
			sessionRaces: new Map(),
			creatingWS: new Map(),
			cladefsTenantId: null,
			follows: () => 0,
			noteSessionWork: () => {},
			beginActiveSessionWork: () => () => {},
			readonlyViews: () => [busyNode("n1", "ubu1"), busyNode("n2", "vm1")],
			withPlacementLock: async <T>(fn: () => T) => fn(),
			store: {
				meta: emptyMeta,
				cloud: noReservedNode,
				fleet: {
					addPlacement: () => {},
				},
				sessions: {
					live: (id: string) => create(SessionSchema, { id, project: "hotbed", agent: "agent" }),
				},
				projects: {
					get: (name: string) =>
						create(ProjectSchema, { name, repos: ["github.com/semistrict/hotbed"] }),
					listRepos: () => [
						create(RepoSchema, { id: "hotbed", url: "https://github.com/semistrict/hotbed.git" }),
					],
				},
				workspaces: {
					ofSession: () => [],
					diskEstimate: () => 0n,
				},
				cladefs: {
					hasSharedBase: () => false,
				},
				workerConfigs: {
					get: () => null,
				},
			},
		} as unknown as ControllerContext;

		const { helpers } = createWorkspaceService(ctrl);
		await expect(
			helpers.createWhenFree(
				create(CreateWorkspaceRequestSchema, {
					sessionId: "busy-owl",
					waitForCapacity: true,
				}),
			),
		).rejects.toThrow(/nothing can queue for more than 15m/);
	});

	it("returns NodesBusy immediately without looping when waitForCapacity is false (board #17013)", async () => {
		const GiB = 1024n ** 3n;
		const fullNode = {
			node: create(NodeSchema, { id: "n1", hostname: "ubu1", online: true }),
			online: true,
			tunnelConnected: true,
			hb: create(HeartbeatRequestSchema, {
				resources: create(ResourcesSchema, {
					arch: "amd64",
					cpus: 16,
					memoryBytes: 18n * GiB,
					runtimes: ["vm"],
				}),
				reservedMemoryBytes: 12n * GiB,
				admission: create(AdmissionSchema, {
					holding: true,
					reason: "memory reserved",
					signals: [create(AdmissionSignalSchema, { name: "memory-reserved", holding: true })],
				}),
			}),
			commands: [],
			bases: [],
			workspaces: [],
		};
		let clock = 10_000;
		const waiters = new CapacityWaiters(
			() => clock,
			() => 0,
			() => {},
		);
		const ctrl = {
			now: () => clock,
			placementWaitCapMs: 15,
			maxQueueWaitMs: 60_000,
			nodeChanges: new Wakeups(),
			capacityChanges: new Wakeups(),
			sessionRaces: new Map(),
			creatingWS: new Map(),
			cladefsTenantId: null,
			follows: () => 0,
			noteSessionWork: () => {},
			beginActiveSessionWork: () => () => {},
			capacityWaiters: waiters,
			readonlyViews: () => [fullNode],
			withPlacementLock: async <T>(fn: () => T) => fn(),
			store: {
				meta: emptyMeta,
				cloud: noReservedNode,
				fleet: { addPlacement: () => {} },
				sessions: {
					live: (id: string) => create(SessionSchema, { id, project: "cladefs", agent: "agent" }),
				},
				projects: {
					get: (name: string) =>
						create(ProjectSchema, { name, repos: ["github.com/semistrict/cladefs"] }),
					listRepos: () => [
						create(RepoSchema, { id: "cladefs", url: "https://github.com/semistrict/cladefs.git" }),
					],
				},
				workspaces: { ofSession: () => [], diskEstimate: () => 0n },
				cladefs: { hasSharedBase: () => false },
				workerConfigs: { get: () => null },
			},
		} as unknown as ControllerContext;

		const { helpers } = createWorkspaceService(ctrl);
		let caught: unknown;
		try {
			await helpers.createWhenFree(
				create(CreateWorkspaceRequestSchema, {
					sessionId: "detached-agent-sess",
					waitForCapacity: false,
					placement: create(PlacementSchema, { arch: "amd64", memoryEstimateBytes: 10n * GiB }),
				}),
				{ signal: AbortSignal.timeout(5_000) },
			);
		} catch (err) {
			caught = err;
		}
		expect(caught).toBeInstanceOf(Error);
		const msg = (caught as Error).message;
		expect(msg).toContain("all eligible nodes are currently full (not queued)");
		expect(msg).not.toContain("queued at controller");
		// Non-CI waitForCapacity:false (--detach) still registers a brief
		// interactive waiter so scheduled background CI yields the next slot.
		expect(waiters.waitingFor("amd64")).toBe(true);
		expect(waiters.waitingFor("arm64")).toBe(false);
		clock = 25_000;
		expect(waiters.waitingFor("amd64")).toBe(false);

		// CI calls (ciWait: true) must NOT mark an interactive waiter.
		await expect(
			helpers.createWhenFree(
				create(CreateWorkspaceRequestSchema, {
					sessionId: "ci-job-sess",
					waitForCapacity: false,
					placement: create(PlacementSchema, { arch: "amd64", memoryEstimateBytes: 10n * GiB }),
				}),
				{
					signal: AbortSignal.timeout(5_000),
					ciWait: { queue: new CIMemoryQueue(), jobId: "ci-1/job", now: 10_000, scheduled: true },
				},
			),
		).rejects.toThrow(/all eligible nodes are currently full \(not queued\)/);
		expect(waiters.waitingFor("amd64")).toBe(false);
	});

	/** Two 18 GiB nodes, each with 6 GiB free: room for a small run, not for a big one. */
	function twoNearlyFullNodes(priorities: Record<string, number>) {
		const GiB = 1024n ** 3n;
		const used = { n1: 12n * GiB, n2: 12n * GiB };
		const node = (id: "n1" | "n2") => ({
			node: create(NodeSchema, { id, hostname: id, online: true }),
			online: true,
			tunnelConnected: true,
			hb: create(HeartbeatRequestSchema, {
				resources: create(ResourcesSchema, {
					arch: "amd64",
					cpus: 16,
					memoryBytes: 18n * GiB,
					runtimes: ["vm"],
				}),
				usage: create(NodeUsageSchema, { memoryUsedBytes: used[id] }),
			}),
			commands: [create(CommandSchema, { id: `c-${id}`, state: CommandState.RUNNING })],
			bases: [],
			workspaces: [],
		});
		const capacityChanges = new Wakeups();
		const waiters = newWaiters(
			(id) => priorities[id] ?? 0,
			() => capacityChanges.wake("*"),
		);
		const waits = vi.spyOn(waiters, "set");
		const placed: string[] = [];
		const ctrl = {
			now: () => 10_000,
			placementWaitCapMs: 60_000,
			maxQueueWaitMs: 60_000,
			nodeChanges: new Wakeups(),
			capacityChanges,
			capacityWaiters: waiters,
			sessionRaces: new Map(),
			creatingWS: new Map(),
			cladefsTenantId: null,
			follows: () => 0,
			noteSessionWork: () => {},
			beginActiveSessionWork: () => () => {},
			readonlyViews: () => [node("n1"), node("n2")],
			withPlacementLock: async <T>(fn: () => T) => fn(),
			store: {
				meta: emptyMeta,
				cloud: noReservedNode,
				fleet: { addPlacement: (d: { sessionId: string }) => placed.push(d.sessionId) },
				sessions: {
					live: (id: string) =>
						create(SessionSchema, { id, project: "cladefs", priority: priorities[id] ?? 0 }),
				},
				projects: {
					get: (name: string) =>
						create(ProjectSchema, { name, repos: ["github.com/semistrict/cladefs"] }),
					listRepos: () => [
						create(RepoSchema, { id: "cladefs", url: "https://github.com/semistrict/cladefs.git" }),
					],
				},
				workspaces: { ofSession: () => [], diskEstimate: () => 0n },
				cladefs: { hasSharedBase: () => false },
				workerConfigs: { get: () => null },
			},
		} as unknown as ControllerContext;
		const { helpers } = createWorkspaceService(ctrl);
		const run = (session: string, gib: bigint, node = "", waitForCapacity = true) => {
			const stop = new AbortController();
			const ended = helpers
				.createWhenFree(
					create(CreateWorkspaceRequestSchema, {
						sessionId: session,
						waitForCapacity,
						placement: create(PlacementSchema, { memoryEstimateBytes: gib * GiB, node }),
					}),
					{ signal: stop.signal },
				)
				.catch((err: unknown) => err);
			return { ended, stop: () => stop.abort() };
		};
		/** Resolves once a run of session waits, however often it waited before. */
		const waiting = async (session: string) => {
			waits.mockClear();
			await vi.waitFor(() => expect(waits.mock.calls.map(([, w]) => w.session)).toContain(session));
		};
		return { capacityChanges, placed, run, used, waiters, waiting };
	}

	it("keeps a node's room for a waiting run of a session with a higher priority", async () => {
		const { placed, run, waiters, waiting } = twoNearlyFullNodes({ "raised-elk": 10 });
		const raised = run("raised-elk", 14n);
		await waiting("raised-elk");
		expect(waiters.next("n1")).toEqual({ session: "raised-elk", priority: 10 });

		// A detached run is told whose room it is, on every node.
		const refused = (await run("plain-owl", 1n, "", false).ended) as Error;
		expect(refused.message).toMatch(
			/n1: its next room is for session raised-elk, which has a higher priority \(10\)[^]*n2: its next room/,
		);
		// An attached one waits until the raised one waits no more, which alone
		// wakes it, then is placed.
		const plain = run("plain-owl", 1n, "n1");
		await waiting("plain-owl");
		expect(placed).toEqual([]);
		raised.stop();
		await raised.ended;
		await vi.waitFor(() => expect(placed).toEqual(["plain-owl"]));
		plain.stop();
		await plain.ended;
	});

	it("goes by the priority a session is given while its run waits", async () => {
		const priorities: Record<string, number> = {};
		const { capacityChanges, placed, run, used, waiters, waiting } = twoNearlyFullNodes(priorities);
		const bumped = run("bumped-elk", 12n, "n1");
		await waiting("bumped-elk");
		priorities["bumped-elk"] = 10;
		capacityChanges.wake("*");
		await waiting("bumped-elk");
		// It keeps the room from others, not from itself.
		expect(waiters.keptFor("n1", "plain-owl")?.session).toBe("bumped-elk");
		used.n1 = 0n;
		capacityChanges.wake("*");
		await vi.waitFor(() => expect(placed).toEqual(["bumped-elk"]));
		bumped.stop();
		await bumped.ended;
	});

	it("defers lazySession.ensure until placement picks a node (never on NodesBusy or mismatch)", async () => {
		const GiB = 1024n ** 3n;
		let isBusy = true;
		let ensureCalls = 0;
		let liveCalls = 0;
		const addedWorkspaces: Array<{ id: string; session: string }> = [];
		const makeNode = () => ({
			node: create(NodeSchema, { id: "n1", hostname: "ubu1", online: true }),
			online: true,
			tunnelConnected: true,
			hb: create(HeartbeatRequestSchema, {
				resources: create(ResourcesSchema, {
					arch: "amd64",
					cpus: 16,
					memoryBytes: 18n * GiB,
					runtimes: ["vm"],
				}),
				reservedMemoryBytes: isBusy ? 12n * GiB : 0n,
				admission: create(AdmissionSchema, {
					holding: isBusy,
					reason: isBusy ? "memory reserved" : "",
					signals: isBusy
						? [create(AdmissionSignalSchema, { name: "memory-reserved", holding: true })]
						: [],
				}),
			}),
			commands: [],
			bases: [],
			workspaces: [],
		});
		const ctrl = {
			now: () => 10_000,
			placementWaitCapMs: 15,
			maxQueueWaitMs: 60_000,
			nodeChanges: new Wakeups(),
			capacityChanges: new Wakeups(),
			capacityWaiters: newWaiters(),
			sessionRaces: new Map(),
			creatingWS: new Map(),
			cladefsTenantId: null,
			follows: () => 0,
			noteSessionWork: () => {},
			beginActiveSessionWork: () => () => {},
			markCreatingWS: () => {},
			unmarkCreatingWS: () => {},
			reserveNodeClaim: () => {},
			releaseNodeClaim: () => {},
			baseCaptureKey: () => "k",
			baseCaptureIntervalMs: () => 1_800_000,
			isBaseCaptureInFlight: () => false,
			markBaseCapture: () => {},
			clearBaseCaptureForWorkspace: () => {},
			withOnline: (n: ReturnType<typeof create<typeof NodeSchema>>) => ({ ...n, online: true }),
			readonlyViews: () => [makeNode()],
			withPlacementLock: async <T>(fn: () => T) => fn(),
			tunnel: {
				callUnary: async (
					_node: string,
					_host: string,
					_proc: string,
					_reqS: unknown,
					req: { id: string; sessionId: string },
				) =>
					create(WorkspaceSchema, {
						id: req.id,
						sessionId: req.sessionId,
						nodeId: "n1",
						state: WorkspaceState.IDLE,
					}),
			},
			store: {
				meta: emptyMeta,
				cloud: noReservedNode,
				fleet: {
					get: () => ({ node: create(NodeSchema, { id: "n1", hostname: "ubu1", online: true }) }),
					addPlacement: () => {},
					list: () => [],
				},
				sessions: {
					live: (id: string) => {
						liveCalls++;
						return create(SessionSchema, { id, project: "cladefs", agent: "agent" });
					},
					tryGet: (id: string) => create(SessionSchema, { id, project: "cladefs", agent: "ci" }),
				},
				projects: {
					get: (name: string) =>
						create(ProjectSchema, { name, repos: ["github.com/semistrict/cladefs"] }),
					listRepos: () => [
						create(RepoSchema, { id: "cladefs", url: "https://github.com/semistrict/cladefs.git" }),
					],
				},
				workspaces: {
					ofSession: () => [],
					diskEstimate: () => 0n,
					addLive: (id: string, session: string) => {
						addedWorkspaces.push({ id, session });
						return true;
					},
					noteCreated: () => {},
					get: (id: string) => ({
						id,
						session: "ci-lazy-1",
						node: "n1",
						agent: "ci",
						released: false,
						releasedReason: "",
						throwaway: false,
					}),
				},
				cladefs: {
					hasSharedBase: () => false,
					latestSharedBaseWithMeta: () => undefined,
					nextFencingToken: () => 1n,
				},
				workerConfigs: { get: () => null },
			},
		} as unknown as ControllerContext;

		const { helpers } = createWorkspaceService(ctrl);
		const lazySession = {
			project: "cladefs",
			ensure: () => {
				ensureCalls++;
				return create(SessionSchema, { id: "ci-lazy-1", project: "cladefs", agent: "ci" });
			},
		};

		// 1. All nodes busy -> NodesBusy without creating a session.
		await expect(
			helpers.createWhenFree(
				create(CreateWorkspaceRequestSchema, {
					sessionId: "ci-lazy-1",
					waitForCapacity: false,
					placement: create(PlacementSchema, { arch: "amd64", memoryEstimateBytes: 10n * GiB }),
				}),
				{ signal: AbortSignal.timeout(5_000), lazySession },
			),
		).rejects.toThrow(/all eligible nodes are currently full/);
		expect(ensureCalls).toBe(0);
		expect(liveCalls).toBe(0);

		// 2. Placement mismatch (arm64 on amd64-only fleet) -> error without creating a session.
		await expect(
			helpers.createWhenFree(
				create(CreateWorkspaceRequestSchema, {
					sessionId: "ci-lazy-1",
					waitForCapacity: false,
					placement: create(PlacementSchema, { arch: "arm64" }),
				}),
				{ signal: AbortSignal.timeout(5_000), lazySession },
			),
		).rejects.toThrow(/arm64/);
		expect(ensureCalls).toBe(0);

		// 3. Free node -> creates the lazy session once and allocates workspace under it.
		isBusy = false;
		const ws = await helpers.createWhenFree(
			create(CreateWorkspaceRequestSchema, {
				sessionId: "ci-lazy-1",
				waitForCapacity: false,
				placement: create(PlacementSchema, { arch: "amd64", runtime: "vm" }),
			}),
			{ signal: AbortSignal.timeout(5_000), lazySession },
		);
		expect(ensureCalls).toBe(1);
		expect(liveCalls).toBe(0);
		expect(ws.sessionId).toBe("ci-lazy-1");
		expect(addedWorkspaces).toHaveLength(1);
		expect(addedWorkspaces[0].session).toBe("ci-lazy-1");
	});
});

describe("a --fresh placement and a workspace its session is still making", () => {
	// ci-588d69f5/firecracker-forward: two CI jobs placed in one session; the
	// second's --fresh placement released the first's workspace as its worker
	// made it, and the first failed with "workspace yt2sqp6y was released".
	it("leaves the workspace another placement is making alone instead of replacing it", async () => {
		const GiB = 1024n ** 3n;
		const fullNode = {
			node: create(NodeSchema, { id: "n1", hostname: "ubu1", online: true }),
			online: true,
			tunnelConnected: true,
			hb: create(HeartbeatRequestSchema, {
				resources: create(ResourcesSchema, {
					arch: "amd64",
					cpus: 16,
					memoryBytes: 18n * GiB,
					runtimes: ["vm"],
				}),
				reservedMemoryBytes: 12n * GiB,
				admission: create(AdmissionSchema, {
					holding: true,
					reason: "memory reserved",
					signals: [create(AdmissionSignalSchema, { name: "memory-reserved", holding: true })],
				}),
			}),
			commands: [],
			bases: [],
			workspaces: [],
		};
		const sibling = {
			id: "yt2sqp6y",
			session: "ci-588d69f5",
			node: "n1",
			agent: "ci:CI",
			released: false,
			releasedReason: "",
			throwaway: false,
		};
		const released: Array<{ id: string; reason: string }> = [];
		const ctrl = {
			now: () => 10_000,
			placementWaitCapMs: 15,
			maxQueueWaitMs: 60_000,
			nodeChanges: new Wakeups(),
			capacityChanges: new Wakeups(),
			capacityWaiters: newWaiters(),
			sessionRaces: new Map(),
			creatingWS: new Map([[sibling.id, { runtime: "vm", sessionId: sibling.session }]]),
			cladefsTenantId: null,
			follows: () => 0,
			noteSessionWork: () => {},
			beginActiveSessionWork: () => () => {},
			readonlyViews: () => [fullNode],
			withPlacementLock: async <T>(fn: () => T) => fn(),
			releaseWorkspace: async (id: string, reason: string) => {
				released.push({ id, reason });
				sibling.released = true;
			},
			store: {
				meta: emptyMeta,
				cloud: noReservedNode,
				fleet: { addPlacement: () => {} },
				sessions: {
					live: (id: string) => create(SessionSchema, { id, project: "cladefs", agent: "agent" }),
				},
				projects: {
					get: (name: string) =>
						create(ProjectSchema, { name, repos: ["github.com/semistrict/cladefs"] }),
					listRepos: () => [
						create(RepoSchema, { id: "cladefs", url: "https://github.com/semistrict/cladefs.git" }),
					],
				},
				workspaces: {
					ofSession: () => (sibling.released ? [] : [sibling]),
					diskEstimate: () => 0n,
				},
				cladefs: { hasSharedBase: () => false },
				workerConfigs: { get: () => null },
			},
		} as unknown as ControllerContext;

		const { helpers } = createWorkspaceService(ctrl);
		await expect(
			helpers.createWhenFree(
				create(CreateWorkspaceRequestSchema, {
					sessionId: sibling.session,
					fresh: true,
					waitForCapacity: false,
					placement: create(PlacementSchema, { arch: "amd64", memoryEstimateBytes: 10n * GiB }),
				}),
				{ signal: AbortSignal.timeout(5_000) },
			),
		).rejects.toThrow(/all eligible nodes are currently full/);
		expect(released).toEqual([]);

		// Once ready it would normally be replaced. An impossible KVM
		// requirement must leave the session's existing workspace intact.
		ctrl.creatingWS.clear();
		const existing = create(WorkspaceSchema, {
			id: sibling.id,
			runtime: "vm",
			state: WorkspaceState.IDLE,
		});
		ctrl.readonlyViews = () => [{ ...fullNode, workspaces: [existing] }];
		await expect(
			helpers.createWhenFree(
				create(CreateWorkspaceRequestSchema, {
					sessionId: sibling.session,
					fresh: true,
					placement: create(PlacementSchema, { runtime: "vm", kvm: true }),
				}),
				{ signal: AbortSignal.timeout(5000) },
			),
		).rejects.toThrow(/--kvm/);
		expect(released).toEqual([]);
	});
});

describe("sync setupCommand registration", () => {
	it("registers a worker-started setupCommand immediately before PushEvents arrives", async () => {
		const added: Array<{
			id: string;
			session: string;
			node: string;
			workspace: string;
			at: number;
		}> = [];
		let setupCommand = "pwgehxoajv";
		const node = create(NodeSchema, { id: "node-1", hostname: "ubu1", online: true });
		const ctrl = {
			...noMoves,
			now: () => 42_000,
			withOnline: (n: typeof node) => n,
			noteSessionWork: () => {},
			beginActiveSessionWork: () => () => {},
			tunnel: {
				callClientStream: async (
					_node: string,
					_host: string,
					_proc: string,
					_reqSchema: unknown,
					reqs: AsyncIterable<unknown>,
				) => {
					for await (const _ of reqs) {
						// drain request stream
					}
					return create(SyncResponseSchema, { workspaceId: "ws-1", setupCommand });
				},
			},
			store: {
				meta: emptyMeta,
				cloud: noReservedNode,
				fleet: {
					get: () => ({ node }),
				},
				workspaces: {
					get: (id: string) => ({ id, session: "keen-elk", node: "node-1", released: false }),
				},
				sessions: {
					live: (id: string) => create(SessionSchema, { id, project: "app", agent: "agent" }),
				},
				commands: {
					add: (id: string, session: string, nodeId: string, workspace: string, at: number) => {
						added.push({ id, session, node: nodeId, workspace, at });
					},
				},
			},
		} as unknown as ControllerContext;

		const { impl } = createWorkspaceService(ctrl);
		const syncOnce = () =>
			impl.sync(
				(async function* () {
					yield create(SyncRequestSchema, {
						msg: {
							case: "header",
							value: create(SyncHeaderSchema, { workspaceId: "ws-1", repo: "app" }),
						},
					});
				})(),
				{ signal: new AbortController().signal } as never,
			);

		const res = await syncOnce();
		expect(res.setupCommand).toBe("pwgehxoajv");
		expect(added).toEqual([
			{ id: "pwgehxoajv", session: "keen-elk", node: "node-1", workspace: "ws-1", at: 42_000 },
		]);

		setupCommand = "";
		await syncOnce();
		expect(added).toHaveLength(1);
	});
});

describe("ControllerDO cold-start online grace and transient all-offline capacity wait (#17500)", () => {
	it("keeps tunnel-connected workers with throttled SQLite last_seen online across DO restart grace window", () => {
		let nowMs = 1_000_000;
		const connected = new Set(["n-live"]);
		const ctrl = new ControllerContext({
			store: { cloud: noReservedNode } as never,
			commands: {} as never,
			workers: {} as never,
			tunnel: { isConnected: (id: string) => connected.has(id) } as never,
			builds: {} as never,
			waitUntil: () => {},
			clusterId: "test",
			controllerName: "test",
			nowFn: () => nowMs,
		});

		// Node whose SQLite last_seen was persisted 45s before DO restart (within 60s
		// HEARTBEAT_PERSIST_INTERVAL_MS) and whose tunnel is still live in WorkerTunnelDO.
		const liveNode = create(NodeSchema, {
			id: "n-live",
			hostname: "ubu1",
			lastSeen: BigInt(nowMs - 45_000),
		});
		expect(ctrl.withOnline(liveNode).online).toBe(true);

		// A genuinely offline node whose tunnel is disconnected is NOT kept online.
		const offlineNode = create(NodeSchema, {
			id: "n-off",
			hostname: "mac",
			lastSeen: BigInt(nowMs - 45_000),
		});
		expect(ctrl.withOnline(offlineNode).online).toBe(false);

		// A node whose last_seen is older than HEARTBEAT_PERSIST_INTERVAL_MS + ONLINE_WINDOW_MS (75s)
		// is offline even if its tunnel wasn't reconciled yet.
		const staleNode = create(NodeSchema, {
			id: "n-live",
			hostname: "ubu1",
			lastSeen: BigInt(nowMs - 80_000),
		});
		expect(ctrl.withOnline(staleNode).online).toBe(false);

		// Once the 15s boot grace window elapses with no fresh heartbeat, the node goes offline.
		nowMs += 16_000;
		expect(ctrl.withOnline(liveNode).online).toBe(false);
	});

	it("keeps waiting on capacityChanges when all nodes transiently blink offline mid-wait", async () => {
		const GiB = 1024n ** 3n;
		const capacityChanges = new Wakeups();
		const nodeChanges = new Wakeups();
		let phase: "full" | "offline" | "free" = "full";
		const placements: string[] = [];

		const makeNode = (online: boolean, holding: boolean) => ({
			node: create(NodeSchema, { id: "n1", hostname: "ubu1", online }),
			online,
			tunnelConnected: online,
			hb: create(HeartbeatRequestSchema, {
				resources: create(ResourcesSchema, {
					arch: "amd64",
					cpus: 16,
					memoryBytes: 32n * GiB,
					runtimes: ["vm"],
				}),
				reservedMemoryBytes: holding ? 28n * GiB : 0n,
				admission: holding
					? create(AdmissionSchema, {
							holding: true,
							reason: "memory reserved",
							signals: [create(AdmissionSignalSchema, { name: "memory-reserved", holding: true })],
						})
					: undefined,
			}),
			commands: [],
			bases: [],
			workspaces: [],
		});

		const ctrl = {
			now: () => 50_000,
			placementWaitCapMs: 500,
			maxQueueWaitMs: 5_000,
			nodeChanges,
			capacityChanges,
			capacityWaiters: newWaiters(),
			sessionRaces: new Map(),
			creatingWS: new Map(),
			cladefsTenantId: null,
			follows: () => 0,
			noteSessionWork: () => {},
			beginActiveSessionWork: () => () => {},
			markCreatingWS: () => {},
			unmarkCreatingWS: () => {},
			reserveNodeClaim: () => {},
			releaseNodeClaim: () => {},
			clearBaseCaptureForWorkspace: () => {},
			baseCaptureKey: () => "k",
			baseCaptureIntervalMs: () => 1_800_000,
			isBaseCaptureInFlight: () => false,
			markBaseCapture: () => {},
			withOnline: (n: ReturnType<typeof create<typeof NodeSchema>>) => ({
				...n,
				online: phase !== "offline",
			}),
			readonlyViews: () => {
				if (phase === "full") return [makeNode(true, true)];
				if (phase === "offline") return [makeNode(false, false)];
				return [makeNode(true, false)];
			},
			withPlacementLock: async <T>(fn: () => T) => fn(),
			tunnel: {
				callUnary: async () =>
					create(WorkspaceSchema, {
						id: "ws-placed",
						sessionId: "lucky-rabbit",
						nodeId: "n1",
						node: "ubu1",
					}),
			},
			store: {
				meta: emptyMeta,
				cloud: noReservedNode,
				fleet: {
					get: () => ({ node: create(NodeSchema, { id: "n1", hostname: "ubu1", online: true }) }),
					list: () => [],
					addPlacement: (d: { reason: string }) => placements.push(d.reason),
				},
				sessions: {
					live: (id: string) => create(SessionSchema, { id, project: "cladefs", agent: "agent" }),
					tryGet: (id: string) => create(SessionSchema, { id, project: "cladefs", agent: "agent" }),
				},
				projects: {
					get: (name: string) =>
						create(ProjectSchema, { name, repos: ["github.com/semistrict/cladefs"] }),
					listRepos: () => [
						create(RepoSchema, { id: "cladefs", url: "https://github.com/semistrict/cladefs.git" }),
					],
				},
				workspaces: {
					ofSession: () => [],
					diskEstimate: () => 0n,
					addLive: () => true,
					noteCreated: () => {},
					get: (id: string) => ({
						id,
						session: "lucky-rabbit",
						node: "n1",
						released: false,
					}),
				},
				cladefs: {
					hasSharedBase: () => false,
					latestSharedBaseWithMeta: () => undefined,
					nextFencingToken: () => 1n,
				},
				workerConfigs: { get: () => null },
			},
		} as unknown as ControllerContext;

		const { helpers } = createWorkspaceService(ctrl);
		const pending = helpers.createWorkspaceInternal(
			create(CreateWorkspaceRequestSchema, {
				sessionId: "lucky-rabbit",
				waitForCapacity: true,
				placement: create(PlacementSchema, { arch: "amd64", memoryEstimateBytes: 8n * GiB }),
			}),
			"",
		);

		// Blink all nodes offline mid-wait, wake capacityChanges, then bring ubu1 back free.
		await new Promise((r) => setTimeout(r, 20));
		phase = "offline";
		capacityChanges.wake("*");
		await new Promise((r) => setTimeout(r, 20));
		phase = "free";
		capacityChanges.wake("*");

		const ws = await pending;
		expect(ws.id).toBe("ws-placed");
		expect(ws.node).toBe("ubu1");
		// Never recorded a premature "refused" placement during the offline blip.
		expect(placements.some((r) => r.includes("is offline"))).toBe(false);
	});
});

describe("command routing across a lost RunCommand reply (#17619)", () => {
	for (const eventFirst of [true, false]) {
		it(
			eventFirst
				? "preserves the route installed by a worker event before disconnect"
				: "recovers a queued command on conflict before events arrive",
			async () => {
				const node = create(NodeSchema, { id: "n", hostname: "ubu1", online: true });
				const req = create(RunCommandRequestSchema, {
					workspaceId: "ws",
					id: "cmd",
					args: ["echo", "hi"],
				});
				const queued = create(CommandSchema, {
					id: req.id,
					workspaceId: req.workspaceId,
					sessionId: "s",
					nodeId: node.id,
					args: req.args,
					state: CommandState.QUEUED,
				});
				let routed = false;
				let calls = 0;
				const commands = {
					add: () => {
						routed = true;
					},
					drop: () => {
						routed = false;
					},
					lookup: () => {
						if (!routed) throw hotbedError(ErrorCode.NotFound, "no route");
						return { session: "s", node: node.id, source: "commands" as const };
					},
					view: () => null,
					finished: () => null,
				};
				const ctrl = {
					...noMoves,
					now: () => 1000,
					withOnline: () => node,
					noteSessionWork: () => {},
					store: {
						meta: emptyMeta,
						cloud: noReservedNode,
						commands,
						fleet: { get: () => ({ node }) },
						sessions: {
							live: () => ({ project: "p" }),
							touch: () => {},
							tryGet: () => ({ project: "p" }),
						},
						workspaces: { get: () => ({ id: "ws", node: node.id, session: "s" }) },
					},
					tunnel: {
						callUnary: async (_node: string, _host: string, method: string) => {
							if (method.endsWith("/GetCommand")) return queued;
							if (++calls === 1) {
								if (eventFirst) commands.add();
								throw hotbedError(ErrorCode.WorkerUnreachable, "reconnected");
							}
							throw hotbedError(ErrorCode.Conflict, "command ID is taken");
						},
					},
				} as unknown as ControllerContext;
				const { helpers, impl } = createWorkspaceService(ctrl);
				await expect(helpers.runCommandInternal(req)).rejects.toMatchObject({
					code: ErrorCode.WorkerUnreachable,
				});
				expect(routed).toBe(eventFirst);
				if (!eventFirst)
					await expect(helpers.runCommandInternal(req)).rejects.toMatchObject({
						code: ErrorCode.Conflict,
					});
				expect(routed).toBe(true);
				const recovered = await impl.getCommand(
					create(GetCommandRequestSchema, { id: req.id }),
					{} as never,
				);
				expect(recovered).toMatchObject({
					id: req.id,
					workspaceId: "ws",
					state: CommandState.QUEUED,
				});
			},
		);
	}
});

describe("calls that meet their workspace moving to another node", () => {
	/**
	 * Workspace "ws" on node "src", whose move to "dst" starts as the first
	 * call is on its way: src refuses that, as refusal, and then the move ends.
	 */
	function movingWorkspace(refusal: HotbedError) {
		const row = { id: "ws", node: "src", session: "s", released: false };
		const calls: string[] = [];
		const routes: Array<{ id: string; node: string }> = [];
		const moves = new Map<string, Promise<void>>();
		const onNode = <T>(node: string, method: string, answer: () => T): T => {
			calls.push(`${node}:${method.split("/").pop()}`);
			if (node === "src") {
				const move = Promise.resolve().then(() => {
					row.node = "dst";
					moves.delete("ws");
				});
				moves.set("ws", move);
				throw refusal;
			}
			return answer();
		};
		const ctrl = {
			...noMoves,
			activeMigrationPromises: moves,
			clusterId: "test",
			now: () => 1000,
			withOnline: (n: unknown) => n,
			noteSessionWork: () => {},
			beginActiveSessionWork: () => () => {},
			store: {
				meta: emptyMeta,
				cloud: noReservedNode,
				commands: {
					add: (id: string, _session: string, node: string) => routes.push({ id, node }),
					lookup: () => {
						throw hotbedError(ErrorCode.NotFound, "no route");
					},
				},
				fleet: {
					get: (id: string) => ({ node: create(NodeSchema, { id, hostname: id, online: true }) }),
				},
				sessions: { live: () => ({ project: "p" }), touch: () => {} },
				workspaces: { get: () => ({ ...row }) },
			},
			tunnel: {
				callUnary: async (node: string, _host: string, method: string, _in: unknown, req: object) =>
					onNode(node, method, () =>
						method.endsWith("/RunCommand")
							? create(CommandSchema, { id: (req as { id: string }).id, nodeId: node })
							: create(OpenShellResponseSchema, { user: `ticket-of-${node}` }),
					),
				callClientStream: async (node: string, _host: string, method: string) =>
					onNode(node, method, () => create(SyncResponseSchema, { workspaceId: "ws" })),
			},
		} as unknown as ControllerContext;
		return { ctrl, calls, routes };
	}

	const moving = hotbedError(
		ErrorCode.Conflict,
		"workspace ws is migrating to another node; retry shortly",
		{ retryable: true },
	);
	const run = create(RunCommandRequestSchema, { workspaceId: "ws", args: ["make"] });

	it("sends a run the node it leaves refused to the node it moved to, and routes it there", async () => {
		const f = movingWorkspace(moving);
		const cmd = await createWorkspaceService(f.ctrl).helpers.runCommandInternal(run);
		expect(f.calls).toEqual(["src:RunCommand", "dst:RunCommand"]);
		expect(cmd.nodeId).toBe("dst");
		expect(f.routes).toEqual([{ id: cmd.id, node: "dst" }]);
	});

	it("opens a shell on the node it moved to", async () => {
		const f = movingWorkspace(moving);
		const { impl } = createWorkspaceService(f.ctrl);
		const res = await impl.openShell(
			create(OpenShellRequestSchema, { workspaceId: "ws" }),
			{} as never,
		);
		expect(f.calls).toEqual(["src:OpenShell", "dst:OpenShell"]);
		expect(res.user).toBe("ticket-of-dst");
	});

	it.each([
		["may have been taken", hotbedError(ErrorCode.WorkerUnreachable, "gone", { retryable: true })],
		["was refused for good", hotbedError(ErrorCode.Conflict, "workspace ws failed")],
	])("never sends a run again that %s", async (_, refusal) => {
		const f = movingWorkspace(refusal);
		await expect(
			createWorkspaceService(f.ctrl).helpers.runCommandInternal(run),
		).rejects.toMatchObject({ code: refusal.code });
		expect(f.calls).toEqual(["src:RunCommand"]);
	});

	it("has a refused sync sent again by its client, its staged bundle kept for it", async () => {
		const f = movingWorkspace(moving);
		const staged = new Map([["sync-staged12345678", "bundle"]]);
		const nameOf = (key: string) => key.split("/").pop() ?? "";
		const bucket = {
			get: async (key: string) =>
				staged.has(nameOf(key)) ? { body: new Response(staged.get(nameOf(key))).body } : null,
			delete: async (key: string) => void staged.delete(nameOf(key)),
		} as unknown as R2Bucket;
		const { impl } = createWorkspaceService(f.ctrl, bucket);
		const sync = () =>
			impl.sync(
				(async function* () {
					yield create(SyncRequestSchema, {
						msg: {
							case: "header",
							value: create(SyncHeaderSchema, {
								workspaceId: "ws",
								r2BundleId: "sync-staged12345678",
							}),
						},
					});
				})(),
				{ signal: new AbortController().signal } as never,
			);
		// What cmd/hotbed/sync.go sends again after.
		await expect(sync()).rejects.toMatchObject({
			code: ErrorCode.WorkerUnreachable,
			retryable: true,
		});
		expect(staged.size).toBe(1);
		await expect(sync()).resolves.toMatchObject({ workspaceId: "ws" });
		expect(f.calls).toEqual(["src:Sync", "dst:Sync"]);
		expect(staged.size).toBe(0);
	});
});

describe("getCommand history fallback", () => {
	const finishedCmd = create(FinishedCommandSchema, {
		id: "f-hist-only",
		nodeId: "n1",
		workspaceId: "ws1",
		sessionId: "s1",
		project: "hotbed",
		argv: "go test ./...",
		kind: "test",
		state: CommandState.SUCCEEDED,
		exitCode: 0,
		endedAt: 10_000n,
		seconds: 2.5,
		queuedSeconds: 0.5,
		peakMemoryBytes: 128n << 20n,
	});

	for (const scenario of ["worker-not-found", "worker-offline", "worker-retired"] as const) {
		it(`returns the recorded FinishedCommand when lookup matched history (${scenario})`, async () => {
			const node = create(NodeSchema, {
				id: "n1",
				hostname: "n1.host",
				online: scenario === "worker-not-found",
			});
			const callUnary = vi.fn(async () => {
				throw hotbedError(ErrorCode.NotFound, "no command f-hist-only");
			});
			const ctrl = {
				now: () => 20_000,
				withOnline: () => node,
				store: {
					meta: emptyMeta,
					cloud: noReservedNode,
					commands: {
						lookup: () => ({
							session: finishedCmd.sessionId,
							node: finishedCmd.nodeId,
							source: "history" as const,
						}),
						view: () => null,
						finished: (id: string) => (id === finishedCmd.id ? finishedCmd : null),
						baseBuiltBy: () => null,
					},
					fleet: {
						get: () => {
							if (scenario === "worker-retired") {
								throw hotbedError(ErrorCode.NotFound, "no node n1");
							}
							return { node };
						},
					},
					sessions: {
						touch: () => {},
						tryGet: () => ({ project: "hotbed" }),
					},
				},
				tunnel: { callUnary },
			} as unknown as ControllerContext;

			const { impl } = createWorkspaceService(ctrl);
			const cmd = await impl.getCommand(
				create(GetCommandRequestSchema, { id: finishedCmd.id }),
				{} as never,
			);
			expect(cmd.id).toBe(finishedCmd.id);
			expect(cmd.state).toBe(CommandState.SUCCEEDED);
			expect(cmd.exitCode).toBe(0);
			expect(cmd.argv).toBe("go test ./...");
			expect(cmd.memoryBytes).toBe(128n << 20n);
			expect(cmd.project).toBe("hotbed");
			expect(cmd.reason).toBe("");
			// Archived history commands absent from node_state are served directly without a worker tunnel RTT.
			expect(callUnary).not.toHaveBeenCalled();
		});
	}

	it("serves terminal node_state commands directly without hitting the worker tunnel, while still querying live commands", async () => {
		const node = create(NodeSchema, { id: "n1", hostname: "n1.host", online: true });
		const terminalView = create(CommandSchema, {
			id: "c-done",
			nodeId: "n1",
			sessionId: "s1",
			state: CommandState.SUCCEEDED,
			exitCode: 0,
			argv: "echo ok",
			endedAt: 15_000n,
		});
		const liveView = create(CommandSchema, {
			id: "c-live",
			nodeId: "n1",
			sessionId: "s1",
			state: CommandState.RUNNING,
			argv: "sleep 60",
		});
		const liveFresh = create(CommandSchema, {
			id: "c-live",
			nodeId: "n1",
			sessionId: "s1",
			state: CommandState.RUNNING,
			argv: "sleep 60",
			memoryBytes: 512n << 20n,
		});
		const callUnary = vi.fn(async () => liveFresh);
		const ctrl = {
			now: () => 20_000,
			withOnline: () => node,
			store: {
				meta: emptyMeta,
				cloud: noReservedNode,
				commands: {
					lookup: (id: string) => ({ session: "s1", node: "n1", source: "commands" as const, id }),
					view: (id: string) =>
						id === "c-done"
							? { nodeId: "n1", cmd: terminalView }
							: id === "c-live"
								? { nodeId: "n1", cmd: liveView }
								: null,
					finished: () => null,
					baseBuiltBy: () => null,
				},
				fleet: { get: () => ({ node }) },
				sessions: { touch: () => {}, tryGet: () => ({ project: "hotbed" }) },
			},
			tunnel: { callUnary },
		} as unknown as ControllerContext;

		const { impl } = createWorkspaceService(ctrl);
		const done = await impl.getCommand(
			create(GetCommandRequestSchema, { id: "c-done" }),
			{} as never,
		);
		expect(done.id).toBe("c-done");
		expect(done.project).toBe("hotbed");
		expect(callUnary).not.toHaveBeenCalled();

		const live = await impl.getCommand(
			create(GetCommandRequestSchema, { id: "c-live" }),
			{} as never,
		);
		expect(live.memoryBytes).toBe(512n << 20n);
		expect(live.project).toBe("hotbed");
		expect(callUnary).toHaveBeenCalledTimes(1);
	});

	it("returns cached node_state immediately on GetCommand when the worker tunnel is disconnected", async () => {
		const node = create(NodeSchema, {
			id: "n1",
			hostname: "vultr",
			online: true,
			lastSeen: 10_000n,
		});
		const liveView = create(CommandSchema, {
			id: "c-live",
			nodeId: "n1",
			sessionId: "s1",
			state: CommandState.RUNNING,
			argv: "sleep 60",
			memoryBytes: 256n << 20n,
		});
		const liveFresh = create(CommandSchema, {
			id: "c-live",
			nodeId: "n1",
			sessionId: "s1",
			state: CommandState.RUNNING,
			argv: "sleep 60",
			memoryBytes: 512n << 20n,
		});
		let connected = false;
		const callUnary = vi.fn(async () => liveFresh);
		const ctrl = {
			now: () => 20_000,
			withOnline: () => node,
			store: {
				meta: emptyMeta,
				cloud: noReservedNode,
				commands: {
					lookup: (id: string) => ({ session: "s1", node: "n1", source: "commands" as const, id }),
					view: (id: string) => (id === "c-live" ? { nodeId: "n1", cmd: liveView } : null),
					finished: () => null,
					baseBuiltBy: () => null,
				},
				fleet: { get: () => ({ node }) },
				sessions: { touch: () => {}, tryGet: () => ({ project: "hotbed" }) },
			},
			tunnel: { callUnary, isConnected: () => connected },
		} as unknown as ControllerContext;

		const { impl } = createWorkspaceService(ctrl);

		// While the worker's tunnel is down (e.g. during self-upgrade), GetCommand
		// serves the cached node_state view in 0ms instead of stalling 5s on callUnary.
		const cached = await impl.getCommand(
			create(GetCommandRequestSchema, { id: "c-live" }),
			{} as never,
		);
		expect(cached.id).toBe("c-live");
		expect(cached.memoryBytes).toBe(256n << 20n);
		expect(cached.project).toBe("hotbed");
		expect(callUnary).not.toHaveBeenCalled();

		// Once the tunnel reconnects, GetCommand queries the live worker again.
		connected = true;
		const fresh = await impl.getCommand(
			create(GetCommandRequestSchema, { id: "c-live" }),
			{} as never,
		);
		expect(fresh.memoryBytes).toBe(512n << 20n);
		expect(callUnary).toHaveBeenCalledTimes(1);
	});
});

describe("WorkerTunnelClient DO transport error mapping", () => {
	function makeClient(
		stub: Partial<
			Pick<WorkerTunnelDO, "rpcUnary" | "rpcServerStream" | "rpcClientStream" | "rpcCancel">
		>,
	) {
		const ns = {
			getByName: () => ({ rpcCancel: () => {}, ...stub }),
		} as unknown as DurableObjectNamespace<WorkerTunnelDO>;
		return new WorkerTunnelClient({
			ns,
			clusterId: "c1",
			presence: {
				isConnected: () => true,
				connectedNodeIds: () => new Set(["n1"]),
				markConnected: () => {},
				markDisconnected: () => {},
			},
			waitUntil: () => {},
		});
	}

	it("maps WorkerTunnelDO rpcUnary resets to retryable WorkerUnreachable", async () => {
		const client = makeClient({
			rpcUnary: async () => {
				throw new Error("Network connection lost.");
			},
		});
		await expect(
			client.callUnary(
				"n1",
				"ubu1",
				"/hotbed.v1.WorkspaceService/GetCommand",
				GetCommandRequestSchema,
				create(GetCommandRequestSchema, { id: "c1" }),
				CommandSchema,
			),
		).rejects.toMatchObject({
			code: ErrorCode.WorkerUnreachable,
			retryable: true,
		});
	});

	it("maps WorkerTunnelDO rpcServerStream resets and mid-stream errors to retryable WorkerUnreachable", async () => {
		const startResetClient = makeClient({
			rpcServerStream: async () => {
				throw new Error("Durable Object reset because its code was updated.");
			},
		});
		const drain = async (gen: AsyncGenerator<unknown>) => {
			for await (const _ of gen) {
				// drain
			}
		};
		await expect(
			drain(
				startResetClient.callServerStream(
					"n1",
					"ubu1",
					"/hotbed.v1.WorkspaceService/FollowLog",
					GetCommandRequestSchema,
					create(GetCommandRequestSchema, { id: "c1" }),
					CommandSchema,
				),
			),
		).rejects.toMatchObject({
			code: ErrorCode.WorkerUnreachable,
			retryable: true,
		});

		const midStreamClient = makeClient({
			rpcServerStream: async () => ({
				ok: true,
				stream: new ReadableStream<Uint8Array>({
					pull(controller) {
						controller.error(new Error("Network connection lost."));
					},
				}),
			}),
		});
		await expect(
			drain(
				midStreamClient.callServerStream(
					"n1",
					"ubu1",
					"/hotbed.v1.WorkspaceService/FollowLog",
					GetCommandRequestSchema,
					create(GetCommandRequestSchema, { id: "c1" }),
					CommandSchema,
				),
			),
		).rejects.toMatchObject({
			code: ErrorCode.WorkerUnreachable,
			retryable: true,
		});
	});

	it("maps WorkerTunnelDO rpcClientStream resets to retryable WorkerUnreachable while preserving caller stream errors", async () => {
		async function* emptyReqs() {
			yield create(SyncRequestSchema, {
				msg: { case: "header", value: create(SyncHeaderSchema, { workspaceId: "ws1" }) },
			});
		}
		const resetClient = makeClient({
			rpcClientStream: async () => {
				throw new Error("Network connection lost.");
			},
		});
		await expect(
			resetClient.callClientStream(
				"n1",
				"ubu1",
				"/hotbed.v1.WorkspaceService/Sync",
				SyncRequestSchema,
				emptyReqs(),
				SyncResponseSchema,
				30_000,
			),
		).rejects.toMatchObject({
			code: ErrorCode.WorkerUnreachable,
			retryable: true,
		});

		const failingReqs: AsyncIterable<ReturnType<typeof create<typeof SyncRequestSchema>>> = {
			[Symbol.asyncIterator]() {
				return {
					async next() {
						throw hotbedError(ErrorCode.InvalidArgs, "bad sync chunk");
					},
				};
			},
		};
		const callerErrClient = makeClient({
			rpcClientStream: async ({ stream }) => {
				const reader = stream.getReader();
				await reader.read();
				return { ok: true, body: new Uint8Array() };
			},
		});
		await expect(
			callerErrClient.callClientStream(
				"n1",
				"ubu1",
				"/hotbed.v1.WorkspaceService/Sync",
				SyncRequestSchema,
				failingReqs,
				SyncResponseSchema,
				30_000,
			),
		).rejects.toMatchObject({
			code: ErrorCode.InvalidArgs,
		});
	});

	it("preserves a newer connId on stale noActiveTunnel and self-heals presence on success or reconcile", async () => {
		const connected = new Map<string, string>();
		const presence = {
			isConnected: (id: string) => connected.has(id),
			connIdOf: (id: string) => connected.get(id),
			connectedNodeIds: () => new Set(connected.keys()),
			markConnected: (id: string, connId: string) => {
				connected.set(id, connId);
			},
			markDisconnected: (id: string, connId?: string) => {
				const cur = connected.get(id);
				if (cur === undefined) return;
				if (connId && cur !== connId) return;
				connected.delete(id);
			},
		};

		// 1. Stale noActiveTunnel arriving AFTER a newer connId connected must NOT erase it.
		connected.set("n1", "old-conn");
		let finishStale!: () => void;
		const staleClient = new WorkerTunnelClient({
			ns: {
				getByName: () => ({
					rpcCancel: () => {},
					rpcUnary: async () => {
						await new Promise<void>((r) => {
							finishStale = r;
						});
						return {
							ok: false as const,
							code: ErrorCode.WorkerUnreachable,
							message: "vultr: has no active controller WebSocket tunnel",
							retryable: true,
							noActiveTunnel: true,
						};
					},
				}),
			} as unknown as DurableObjectNamespace<WorkerTunnelDO>,
			clusterId: "c1",
			presence,
			waitUntil: () => {},
		});

		const inFlight = staleClient.callUnary(
			"n1",
			"vultr",
			"/hotbed.v1.WorkspaceService/GetCommand",
			GetCommandRequestSchema,
			create(GetCommandRequestSchema, { id: "c1" }),
			CommandSchema,
		);
		// Worker reconnects with a fresh connId while the stale RPC is still in flight.
		connected.set("n1", "new-conn");
		finishStale();
		await expect(inFlight).rejects.toMatchObject({ code: ErrorCode.WorkerUnreachable });
		expect(connected.get("n1")).toBe("new-conn");

		// 2. When the connId has NOT changed, noActiveTunnel DOES clear it.
		const unchangedClient = new WorkerTunnelClient({
			ns: {
				getByName: () => ({
					rpcCancel: () => {},
					rpcUnary: async () => ({
						ok: false as const,
						code: ErrorCode.WorkerUnreachable,
						message: "vultr: has no active controller WebSocket tunnel",
						retryable: true,
						noActiveTunnel: true,
					}),
				}),
			} as unknown as DurableObjectNamespace<WorkerTunnelDO>,
			clusterId: "c1",
			presence,
			waitUntil: () => {},
		});
		await expect(
			unchangedClient.callUnary(
				"n1",
				"vultr",
				"/hotbed.v1.WorkspaceService/GetCommand",
				GetCommandRequestSchema,
				create(GetCommandRequestSchema, { id: "c1" }),
				CommandSchema,
			),
		).rejects.toMatchObject({ code: ErrorCode.WorkerUnreachable });
		expect(connected.has("n1")).toBe(false);

		// 3. A successful RPC carrying connId immediately self-heals missing presence.
		const healClient = new WorkerTunnelClient({
			ns: {
				getByName: () => ({
					rpcCancel: () => {},
					rpcUnary: async () => ({
						ok: true as const,
						body: new Uint8Array(),
						connId: "healed-conn",
					}),
					getConnectionState: async () => ({ connected: true, connId: "probe-conn" }),
				}),
			} as unknown as DurableObjectNamespace<WorkerTunnelDO>,
			clusterId: "c1",
			presence,
			waitUntil: () => {},
		});
		await healClient.callUnary(
			"n1",
			"vultr",
			"/hotbed.v1.WorkspaceService/GetCommand",
			GetCommandRequestSchema,
			create(GetCommandRequestSchema, { id: "c1" }),
			CommandSchema,
		);
		expect(connected.get("n1")).toBe("healed-conn");

		// 4. reconcileConnected(extraNodeIds) heals online nodes missing from connectedNodeIds().
		connected.clear();
		await healClient.reconcileConnected(["n1"]);
		expect(connected.get("n1")).toBe("probe-conn");
	});
});

describe("session and command listing skip tunnel polls for released workspaces and terminal commands", () => {
	it("getSession and listCommands skip nodes with only released workspaces or ended commands", async () => {
		const liveNodeCommands = vi.fn(
			async (_nvs: unknown, _nodes: Set<string> | null, _sid: string) => new Map(),
		);
		const liveNodeWorkspaces = vi.fn(
			async (_nvs: unknown, _nodes: Set<string> | null) => new Map(),
		);
		const endedSession = create(SessionSchema, {
			id: "ended-fox",
			project: "hotbed",
			startedAt: 1000n,
			lastActiveAt: 2000n,
			endedAt: 3000n,
			workspaces: [
				create(SessionWorkspaceSchema, {
					id: "ws-old",
					nodeId: "node-old",
					createdAt: 1000n,
					releasedAt: 2500n,
				}),
			],
		});
		const liveSession = create(SessionSchema, {
			id: "live-fox",
			project: "hotbed",
			startedAt: 1000n,
			lastActiveAt: 4000n,
			workspaces: [
				create(SessionWorkspaceSchema, {
					id: "ws-old-2",
					nodeId: "node-old",
					createdAt: 1000n,
					releasedAt: 2000n,
				}),
				create(SessionWorkspaceSchema, {
					id: "ws-live",
					nodeId: "node-live",
					createdAt: 3000n,
				}),
			],
		});
		const sessionsById = new Map([
			[endedSession.id, endedSession],
			[liveSession.id, liveSession],
		]);
		const nvs = [
			{
				node: create(NodeSchema, { id: "node-old", hostname: "ubu-old" }),
				online: true,
				workspaces: [
					create(WorkspaceSchema, {
						id: "ws-old",
						sessionId: endedSession.id,
						state: WorkspaceState.RELEASED,
					}),
				],
				commands: [
					create(CommandSchema, {
						id: "cmd-ended",
						sessionId: endedSession.id,
						state: CommandState.SUCCEEDED,
						endedAt: 2400n,
					}),
				],
			},
			{
				node: create(NodeSchema, { id: "node-live", hostname: "ubu-live" }),
				online: true,
				workspaces: [
					create(WorkspaceSchema, {
						id: "ws-live",
						sessionId: liveSession.id,
						state: WorkspaceState.IDLE,
					}),
				],
				commands: [],
			},
		];
		const ctrl = {
			now: () => 5000,
			sessionIdleMs: () => 3_600_000,
			readonlyViews: () => nvs,
			creatingWorkspacesSet: () => new Set<string>(),
			creatingWS: new Map(),
			liveNodeCommands,
			liveNodeWorkspaces,
			store: {
				meta: emptyMeta,
				cloud: noReservedNode,
				sessions: {
					get: (id: string) => sessionsById.get(id)!,
					tryGet: (id: string) => sessionsById.get(id) ?? null,
					projectsFor: () => new Map<string, string>(),
					touch: () => {},
				},
				commands: {
					historyMatching: () => ({ items: [], total: 0 }),
					inHistory: () => new Set<string>(),
				},
			},
		} as unknown as ControllerContext;

		const sessSvc = createSessionService(ctrl);
		const wsSvc = createWorkspaceService(ctrl).impl;

		// 1. Ended session with only released workspaces & terminal commands: 0 tunnel RPCs.
		await sessSvc.getSession(create(GetSessionRequestSchema, { id: endedSession.id }), {} as never);
		expect(liveNodeCommands).not.toHaveBeenCalled();
		expect(liveNodeWorkspaces).not.toHaveBeenCalled();

		await wsSvc.listCommands(
			create(ListCommandsRequestSchema, { sessionId: endedSession.id, ended: true }),
			{} as never,
		);
		expect(liveNodeCommands).not.toHaveBeenCalled();

		// 2. Live session with 1 active workspace on node-live and 1 released workspace on node-old:
		//    polls ONLY node-live (never node-old).
		await sessSvc.getSession(create(GetSessionRequestSchema, { id: liveSession.id }), {} as never);
		expect(liveNodeCommands).toHaveBeenCalledTimes(1);
		expect(liveNodeWorkspaces).toHaveBeenCalledTimes(1);
		expect([...(liveNodeCommands.mock.calls[0][1] as Set<string>)]).toEqual(["node-live"]);
		expect([...(liveNodeWorkspaces.mock.calls[0][1] as Set<string>)]).toEqual(["node-live"]);

		liveNodeCommands.mockClear();
		await wsSvc.listCommands(
			create(ListCommandsRequestSchema, { sessionId: liveSession.id }),
			{} as never,
		);
		expect(liveNodeCommands).toHaveBeenCalledTimes(1);
		expect([...(liveNodeCommands.mock.calls[0][1] as Set<string>)]).toEqual(["node-live"]);
	});

	it("automatically cold-migrates an idle workspace on placement and -w without duplicating or pinning", async () => {
		const GiB = 1024n ** 3n;
		const wsRow = {
			id: "ws-mobile",
			session: "sess-1",
			node: "n-ubu2",
			agent: "agent",
			released: false,
			releasedReason: "",
			throwaway: false,
		};
		const wsProto = create(WorkspaceSchema, {
			id: "ws-mobile",
			sessionId: "sess-1",
			nodeId: "n-ubu2",
			runtime: "vm",
			state: WorkspaceState.IDLE,
			setupRevision: 0n,
			cladefsCell: create(CladefsCellSchema, { tenant: 1n, cell: 42n, arch: "amd64" }),
		});
		let ubu2Busy = 0.9;
		let vultrBusy = 0.02;
		let ubu2HasLiveCmd = false;
		let prepareReturnsLiveVm = false;
		const rpcLog: Array<{ node: string; proc: string }> = [];

		const makeView = (
			id: string,
			hostname: string,
			cpus: number,
			ramGiB: bigint,
			cpuBusy: number,
		) => ({
			node: create(NodeSchema, { id, hostname, online: true }),
			online: true,
			tunnelConnected: true,
			hb: create(HeartbeatRequestSchema, {
				...movable,
				resources: create(ResourcesSchema, {
					os: "linux",
					arch: "amd64",
					cpus,
					memoryBytes: ramGiB * GiB,
					runtimes: ["vm"],
					capabilities: ["move", "move-running"],
				}),
				usage: create(NodeUsageSchema, { cpuBusy }),
			}),
			bases: [],
			workspaces: wsRow.node === id ? [wsProto] : [],
			commands:
				id === "n-ubu2" && ubu2HasLiveCmd
					? [
							create(CommandSchema, {
								id: "cmd-running",
								workspaceId: "ws-mobile",
								state: CommandState.RUNNING,
							}),
						]
					: [],
		});

		const ctrl = {
			now: () => 50_000,
			placementWaitCapMs: 15,
			maxQueueWaitMs: 60_000,
			nodeChanges: new Wakeups(),
			capacityChanges: new Wakeups(),
			capacityWaiters: newWaiters(),
			sessionRaces: new Map(),
			creatingWS: new Map(),
			activeMigrations: new Set<string>(),
			activeMigrationPromises: new Map<string, Promise<void>>(),
			beginMigrationCutover: () => () => {},
			cladefsTenantId: null,
			follows: () => 0,
			noteSessionWork: () => {},
			beginActiveSessionWork: () => () => {},
			reserveNodeClaim: () => {},
			releaseNodeClaim: () => {},
			withOnline: (n: ReturnType<typeof create<typeof NodeSchema>>) => ({ ...n, online: true }),
			readonlyViews: () => [
				makeView("n-ubu2", "ubu2", 8, 8n, ubu2Busy),
				makeView("n-vultr", "vultr", 48, 168n, vultrBusy),
			],
			withPlacementLock: async <T>(fn: () => T) => fn(),
			workers: {
				appendEvents: async () => {},
			},
			tunnel: {
				isConnected: () => true,
				callUnary: async (node: string, _host: string, proc: string) => {
					rpcLog.push({ node, proc });
					if (proc.endsWith("/PrepareWorkspaceMigration")) {
						const live = prepareReturnsLiveVm;
						if (live) {
							prepareReturnsLiveVm = false;
							ubu2HasLiveCmd = true;
							ubu2Busy = 0.01;
						}
						return create(PrepareWorkspaceMigrationResponseSchema, {
							workspaceId: "ws-mobile",
							hasLiveVm: live,
						});
					}
					if (proc.endsWith("/AbortWorkspaceMigration")) {
						return create(AbortWorkspaceMigrationResponseSchema, {});
					}
					if (proc.endsWith("/AllowWorkspacePreCopy")) {
						return create(AllowWorkspacePreCopyResponseSchema);
					}
					if (proc.endsWith("/PreCopyWorkspace")) {
						return create(PreCopyWorkspaceResponseSchema);
					}
					if (proc.endsWith("/FreezeWorkspaceMigration")) {
						return create(FreezeWorkspaceMigrationResponseSchema, {
							payload: create(MigrationPayloadSchema, {
								workspace: wsProto,
							}),
						});
					}
					if (proc.endsWith("/ImportWorkspaceMigration")) {
						return create(ImportWorkspaceMigrationResponseSchema, {
							workspace: create(WorkspaceSchema, {
								...wsProto,
								nodeId: node,
							}),
							commands: [],
						});
					}
					if (proc.endsWith("/FinalizeWorkspaceMigration")) {
						return create(FinalizeWorkspaceMigrationResponseSchema, {});
					}
					if (proc.endsWith("/GetWorkspace")) {
						return create(WorkspaceSchema, {
							...wsProto,
							nodeId: wsRow.node,
							node: wsRow.node === "n-vultr" ? "vultr" : "ubu2",
						});
					}
					throw new Error(`unexpected RPC ${proc}`);
				},
			},
			store: {
				meta: emptyMeta,
				cloud: { ...noReservedNode },
				fleet: {
					addPlacement: () => {},
					get: (id: string) => ({
						node: create(NodeSchema, {
							id,
							hostname: id === "n-vultr" ? "vultr" : "ubu2",
							online: true,
						}),
					}),
					tryGetActive: (id: string) => ({
						node: create(NodeSchema, {
							id,
							hostname: id === "n-vultr" ? "vultr" : "ubu2",
							online: true,
						}),
						hb: create(HeartbeatRequestSchema, {
							...movable,
							resources: create(ResourcesSchema, {
								capabilities: ["move", "move-running"],
							}),
						}),
					}),
				},
				sessions: {
					live: (id: string) => create(SessionSchema, { id, project: "cladefs", agent: "agent" }),
					touch: () => {},
				},
				projects: {
					get: (name: string) =>
						create(ProjectSchema, { name, repos: ["github.com/semistrict/cladefs"] }),
					listRepos: () => [
						create(RepoSchema, { id: "cladefs", url: "https://github.com/semistrict/cladefs.git" }),
					],
				},
				workspaces: {
					get: (id: string) => {
						if (id !== wsRow.id) throw hotbedError(ErrorCode.NotFound, `no workspace ${id}`);
						return { ...wsRow };
					},
					ofSession: () => [{ ...wsRow }],
					diskEstimate: () => 0n,
				},
				nodeState: {
					migrateWorkspaceState: (_wsId: string, _from: string, to: string) => {
						wsRow.node = to;
						wsProto.nodeId = to;
					},
				},
				cladefs: {
					hasSharedBase: () => false,
					latestSharedBaseWithMeta: () => undefined,
					nextFencingToken: () => 100n,
				},
				workerConfigs: { get: () => null },
				daemonLogs: { log: () => {} },
			},
		} as unknown as ControllerContext;

		const { helpers } = createWorkspaceService(ctrl);

		// 1. Implicit run with busy ubu2 automatically cold-migrates ws-mobile -> vultr.
		const moved = await helpers.createWhenFree(
			create(CreateWorkspaceRequestSchema, {
				sessionId: "sess-1",
				repo: "cladefs",
				syncDir: "/repo",
				waitForCapacity: false,
			}),
		);
		expect(moved.id).toBe("ws-mobile");
		expect(moved.nodeId).toBe("n-vultr");
		expect(moved.placement?.reason).toContain("moved workspace ws-mobile from ubu2 to vultr");
		expect(rpcLog.map((r) => `${r.node}:${r.proc.split("/").pop()}`)).toEqual([
			"n-ubu2:PrepareWorkspaceMigration",
			"n-ubu2:AllowWorkspacePreCopy",
			"n-vultr:PreCopyWorkspace",
			"n-ubu2:FreezeWorkspaceMigration",
			"n-vultr:ImportWorkspaceMigration",
			"n-ubu2:FinalizeWorkspaceMigration",
			"n-vultr:GetWorkspace",
		]);

		// 2. Move back to ubu2 manually in state, then pass explicit -w ws-mobile with
		//    --vm-cpus 16 (too big for 8-CPU ubu2): -w moves ws-mobile to vultr cleanly!
		wsRow.node = "n-ubu2";
		wsProto.nodeId = "n-ubu2";
		ubu2Busy = 0.01;
		rpcLog.length = 0;
		const movedByFlag = await helpers.createWhenFree(
			create(CreateWorkspaceRequestSchema, {
				id: "ws-mobile",
				sessionId: "sess-1",
				repo: "cladefs",
				syncDir: "/repo",
				placement: create(PlacementSchema, { vmCpus: 16 }),
				waitForCapacity: false,
			}),
		);
		expect(movedByFlag.id).toBe("ws-mobile");
		expect(movedByFlag.nodeId).toBe("n-vultr");
		expect(movedByFlag.placement?.reason).toContain("moved workspace ws-mobile from ubu2 to vultr");

		// 3. TOCTOU race guard: if a command starts on source right before prepare,
		//    coldOnly aborts migration cleanly and -w reuses ws-mobile on ubu2.
		wsRow.node = "n-ubu2";
		wsProto.nodeId = "n-ubu2";
		ubu2Busy = 0.9;
		vultrBusy = 0.01;
		prepareReturnsLiveVm = true;
		rpcLog.length = 0;
		const stayed = await helpers.createWhenFree(
			create(CreateWorkspaceRequestSchema, {
				id: "ws-mobile",
				sessionId: "sess-1",
				repo: "cladefs",
				syncDir: "/repo",
				waitForCapacity: false,
			}),
		);
		expect(stayed.id).toBe("ws-mobile");
		expect(stayed.nodeId).toBe("n-ubu2");
		expect(rpcLog.some((r) => r.proc.endsWith("/AbortWorkspaceMigration"))).toBe(true);
		expect(rpcLog.some((r) => r.proc.endsWith("/FreezeWorkspaceMigration"))).toBe(false);

		// 4. Unknown -w ID fails clearly with NotFound.
		await expect(
			helpers.createWhenFree(
				create(CreateWorkspaceRequestSchema, {
					id: "nope",
					sessionId: "sess-1",
				}),
			),
		).rejects.toThrow(/session sess-1 has no workspace nope/);

		// 5. No tight retry loop: if PrepareWorkspaceMigration returns Conflict
		//    (e.g. workspace capturing on source), placement marks ws-mobile
		//    unmovable for this attempt and reuses it on source in 1 retry.
		wsRow.node = "n-ubu2";
		wsProto.nodeId = "n-ubu2";
		ubu2HasLiveCmd = false;
		ubu2Busy = 0.9;
		vultrBusy = 0.01;
		rpcLog.length = 0;
		const origCallUnary = ctrl.tunnel.callUnary.bind(ctrl.tunnel);
		let prepCalls = 0;
		ctrl.tunnel.callUnary = (async (
			node: string,
			host: string,
			proc: string,
			...rest: unknown[]
		) => {
			if (proc.endsWith("/PrepareWorkspaceMigration")) {
				prepCalls++;
				throw hotbedError(ErrorCode.Conflict, "workspace ws-mobile is busy (capturing)");
			}
			return (origCallUnary as (...args: unknown[]) => Promise<unknown>)(node, host, proc, ...rest);
		}) as typeof ctrl.tunnel.callUnary;
		const fallbackWs = await helpers.createWhenFree(
			create(CreateWorkspaceRequestSchema, {
				id: "ws-mobile",
				sessionId: "sess-1",
				repo: "cladefs",
				syncDir: "/repo",
				waitForCapacity: false,
			}),
		);
		expect(fallbackWs.id).toBe("ws-mobile");
		expect(fallbackWs.nodeId).toBe("n-ubu2");
		expect(prepCalls).toBe(1);

		// 6. A workspace that can't move (it captures a base) on a reserved node:
		//    -w alone does not name the node, so the run is refused there.
		wsRow.node = "n-vultr";
		wsProto.nodeId = "n-vultr";
		wsProto.captureBase = true;
		ctrl.store.cloud.isReserved = (id: string) => id === "n-vultr";
		ctrl.readonlyViews = (() => {
			const views = [
				makeView("n-ubu2", "ubu2", 8, 8n, 0.01),
				makeView("n-vultr", "vultr", 48, 168n, 0.01),
			];
			views[1].node.reserved = true;
			return views;
		}) as unknown as typeof ctrl.readonlyViews;
		const inPlace = (node: string) =>
			helpers.createWhenFree(
				create(CreateWorkspaceRequestSchema, {
					id: "ws-mobile",
					sessionId: "sess-1",
					repo: "cladefs",
					syncDir: "/repo",
					placement: create(PlacementSchema, { node }),
					waitForCapacity: false,
				}),
			);
		await expect(inPlace("")).rejects.toThrow(/vultr takes only the runs that name it/);
		expect((await inPlace("vultr")).nodeId).toBe("n-vultr");
	});

	it("concurrent -w RunCommand and auto-migration never lose commands (#19739)", async () => {
		let nowMs = 1_700_000_000_000;
		const wsRow = {
			id: "ws-burst",
			session: "sess-1",
			node: "n-ubu2",
			createdAt: nowMs - 60_000,
			released: false,
			releasedReason: "",
			throwaway: false,
		};
		const wsProto = create(WorkspaceSchema, {
			id: "ws-burst",
			sessionId: "sess-1",
			project: "hotbed",
			runtime: "vm",
			state: WorkspaceState.IDLE,
			nodeId: "n-ubu2",
			setupRevision: 0n,
			cladefsCell: create(CladefsCellSchema, { tenant: 1n, cell: 42n, arch: "amd64" }),
		});
		let ubu2ViewCmds: Array<ReturnType<typeof create<typeof CommandSchema>>> = [];
		const makeView = (id: string, hostname: string, cpus: number, cpuBusy: number) => ({
			node: create(NodeSchema, { id, hostname, online: true }),
			online: true,
			tunnelConnected: true,
			hb: create(HeartbeatRequestSchema, {
				...movable,
				resources: create(ResourcesSchema, {
					os: "linux",
					arch: "amd64",
					cpus,
					memoryBytes: 16n << 30n,
					runtimes: ["vm"],
					capabilities: ["move", "move-running"],
				}),
				usage: create(NodeUsageSchema, { cpuBusy }),
			}),
			workspaces: wsRow.node === id ? [wsProto] : [],
			commands: id === "n-ubu2" ? ubu2ViewCmds : [],
			bases: [],
		});

		const addedCommands: Array<{ id: string; node: string }> = [];
		let releaseFirstRunCmd!: () => void;
		let runCmdStarted!: () => void;
		const firstRunCmdStarted = new Promise<void>((r) => {
			runCmdStarted = r;
		});
		let holdRunCmdOnUbu2 = false;
		let holdMigrationFreeze = false;
		let releaseMigrationFreeze!: () => void;
		let freezeEntered!: () => void;
		const freezeEnteredPromise = new Promise<void>((r) => {
			freezeEntered = r;
		});
		let freezeReturnsLateCommand = false;
		const rpcLog: Array<{ node: string; proc: string }> = [];

		// Wire real ControllerContext workspace busy tracking onto the test ctrl.
		const ctrl = {
			now: () => nowMs,
			placementWaitCapMs: 15,
			maxQueueWaitMs: 60_000,
			clusterId: "test-cluster",
			nodeChanges: new Wakeups(),
			capacityChanges: new Wakeups(),
			capacityWaiters: newWaiters(),
			sessionRaces: new Map(),
			creatingWS: new Map(),
			syncingWS: new Map(),
			startingCmdWS: new Map(),
			recentCmdWS: new Map(),
			activeMigrations: new Set<string>(),
			activeMigrationPromises: new Map<string, Promise<void>>(),
			migrationCutovers: new Map(),
			beginMigrationCutover(wsId: string) {
				return ControllerContext.prototype.beginMigrationCutover.call(
					this as unknown as ControllerContext,
					wsId,
				);
			},
			awaitMigrationCutover(wsId: string, timeoutMs?: number) {
				return ControllerContext.prototype.awaitMigrationCutover.call(
					this as unknown as ControllerContext,
					wsId,
					timeoutMs,
				);
			},
			beginWorkspaceCommand(wsId: string, nodeId: string) {
				return ControllerContext.prototype.beginWorkspaceCommand.call(
					this as unknown as ControllerContext,
					wsId,
					nodeId,
				);
			},
			noteRecentWorkspaceCommand(wsId: string, cmdId: string, now?: number, ttlMs?: number) {
				return ControllerContext.prototype.noteRecentWorkspaceCommand.call(
					this as unknown as ControllerContext,
					wsId,
					cmdId,
					now,
					ttlMs,
				);
			},
			isWorkspaceBusyInController(
				wsId: string,
				sourceView?: Parameters<ControllerContext["isWorkspaceBusyInController"]>[1],
				now?: number,
			) {
				return ControllerContext.prototype.isWorkspaceBusyInController.call(
					this as unknown as ControllerContext,
					wsId,
					sourceView,
					now,
				);
			},
			cladefsTenantId: null,
			follows: () => 0,
			noteSessionWork: () => {},
			beginActiveSessionWork: () => () => {},
			reserveNodeClaim: () => {},
			releaseNodeClaim: () => {},
			withOnline: (n: ReturnType<typeof create<typeof NodeSchema>>) => ({ ...n, online: true }),
			readonlyViews: () => [
				makeView("n-ubu2", "ubu2", 8, 0.9),
				makeView("n-vultr", "vultr", 48, 0.01),
			],
			withPlacementLock: async <T>(fn: () => T) => fn(),
			workers: { appendEvents: async () => {} },
			tunnel: {
				isConnected: () => true,
				callUnary: async (
					node: string,
					_host: string,
					proc: string,
					_reqSchema: unknown,
					req: unknown,
				) => {
					rpcLog.push({ node, proc });
					if (proc.endsWith("/RunCommand")) {
						const r = req as { id: string; workspaceId: string };
						if (node === "n-ubu2" && holdRunCmdOnUbu2) {
							runCmdStarted();
							await new Promise<void>((resolve) => {
								releaseFirstRunCmd = resolve;
							});
						}
						if (node === "n-ubu2" && ctrl.activeMigrations.has("ws-burst")) {
							throw hotbedError(
								ErrorCode.Conflict,
								"workspace ws-burst is migrating to another node; retry shortly",
								{ retryable: true },
							);
						}
						return create(CommandSchema, {
							id: r.id,
							workspaceId: r.workspaceId,
							sessionId: "sess-1",
							nodeId: node,
							state: CommandState.QUEUED,
						});
					}
					if (proc.endsWith("/PrepareWorkspaceMigration")) {
						return create(PrepareWorkspaceMigrationResponseSchema, {
							workspaceId: "ws-burst",
							hasLiveVm: false,
						});
					}
					if (proc.endsWith("/AbortWorkspaceMigration")) {
						return create(AbortWorkspaceMigrationResponseSchema, {});
					}
					if (proc.endsWith("/AllowWorkspacePreCopy")) {
						return create(AllowWorkspacePreCopyResponseSchema);
					}
					if (proc.endsWith("/PreCopyWorkspace")) {
						return create(PreCopyWorkspaceResponseSchema);
					}
					if (proc.endsWith("/FreezeWorkspaceMigration")) {
						if (holdMigrationFreeze) {
							freezeEntered();
							await new Promise<void>((resolve) => {
								releaseMigrationFreeze = resolve;
							});
						}
						return create(FreezeWorkspaceMigrationResponseSchema, {
							payload: create(MigrationPayloadSchema, {
								workspace: wsProto,
								commands: freezeReturnsLateCommand
									? [
											create(MigratedCommandSchema, {
												command: create(CommandSchema, {
													id: "cmd-late",
													workspaceId: "ws-burst",
													state: CommandState.QUEUED,
												}),
											}),
										]
									: [],
							}),
						});
					}
					if (proc.endsWith("/ImportWorkspaceMigration")) {
						return create(ImportWorkspaceMigrationResponseSchema, {
							workspace: create(WorkspaceSchema, { ...wsProto, nodeId: node }),
							commands: [],
						});
					}
					if (proc.endsWith("/FinalizeWorkspaceMigration")) {
						return create(FinalizeWorkspaceMigrationResponseSchema, {});
					}
					if (proc.endsWith("/GetWorkspace")) {
						return create(WorkspaceSchema, {
							...wsProto,
							nodeId: wsRow.node,
							node: wsRow.node === "n-vultr" ? "vultr" : "ubu2",
						});
					}
					throw new Error(`unexpected RPC ${proc}`);
				},
			},
			store: {
				meta: emptyMeta,
				cloud: noReservedNode,
				fleet: {
					addPlacement: () => {},
					get: (id: string) => ({
						node: create(NodeSchema, {
							id,
							hostname: id === "n-vultr" ? "vultr" : "ubu2",
							online: true,
						}),
					}),
					tryGetActive: (id: string) => ({
						node: create(NodeSchema, {
							id,
							hostname: id === "n-vultr" ? "vultr" : "ubu2",
							online: true,
						}),
						hb: create(HeartbeatRequestSchema, {
							...movable,
							resources: create(ResourcesSchema, {
								capabilities: ["move", "move-running"],
							}),
						}),
					}),
				},
				sessions: {
					live: (id: string) => create(SessionSchema, { id, project: "hotbed", agent: "agent" }),
					tryGet: (id: string) => create(SessionSchema, { id, project: "hotbed", agent: "agent" }),
					touch: () => {},
				},
				projects: {
					get: (name: string) =>
						create(ProjectSchema, { name, repos: ["github.com/semistrict/hotbed"] }),
					listRepos: () => [
						create(RepoSchema, { id: "hotbed", url: "https://github.com/semistrict/hotbed.git" }),
					],
				},
				workspaces: {
					get: (id: string) => {
						if (id !== wsRow.id) throw hotbedError(ErrorCode.NotFound, `no workspace ${id}`);
						return { ...wsRow };
					},
					ofSession: () => [{ ...wsRow }],
					diskEstimate: () => 0n,
				},
				commands: {
					add: (id: string, _session: string, node: string) => {
						addedCommands.push({ id, node });
					},
					finished: () => null,
				},
				nodeState: {
					migrateWorkspaceState: (_wsId: string, _from: string, to: string) => {
						wsRow.node = to;
						wsProto.nodeId = to;
					},
				},
				cladefs: {
					hasSharedBase: () => false,
					latestSharedBaseWithMeta: () => undefined,
					nextFencingToken: () => 100n,
				},
				workerConfigs: { get: () => null },
				daemonLogs: { log: () => {} },
			},
		} as unknown as ControllerContext;

		const { impl, helpers } = createWorkspaceService(ctrl);

		// A. While RunCommand is in flight to ubu2, concurrent -w placement MUST
		//    NOT cold-migrate ws-burst to vultr.
		holdRunCmdOnUbu2 = true;
		const cmd1Promise = impl.runCommand(
			create(RunCommandRequestSchema, {
				id: "cmd-inflight",
				workspaceId: "ws-burst",
				args: ["echo", "1"],
			}),
			{} as never,
		);
		await firstRunCmdStarted;
		const placedDuringSend = await helpers.createWhenFree(
			create(CreateWorkspaceRequestSchema, {
				id: "ws-burst",
				sessionId: "sess-1",
				repo: "hotbed",
				syncDir: "/repo",
				waitForCapacity: false,
			}),
		);
		expect(placedDuringSend.nodeId).toBe("n-ubu2");
		expect(rpcLog.some((r) => r.proc.endsWith("/PrepareWorkspaceMigration"))).toBe(false);

		// B. Right after RunCommand finishes (before ubu2's heartbeat updates
		//    ubu2ViewCmds), concurrent -w placement STILL sees the recent command
		//    and keeps ws-burst on ubu2.
		releaseFirstRunCmd();
		const cmd1 = await cmd1Promise;
		expect(cmd1.nodeId).toBe("n-ubu2");
		const placedBeforeHeartbeat = await helpers.createWhenFree(
			create(CreateWorkspaceRequestSchema, {
				id: "ws-burst",
				sessionId: "sess-1",
				repo: "hotbed",
				syncDir: "/repo",
				waitForCapacity: false,
			}),
		);
		expect(placedBeforeHeartbeat.nodeId).toBe("n-ubu2");
		expect(rpcLog.some((r) => r.proc.endsWith("/PrepareWorkspaceMigration"))).toBe(false);

		// C. Once heartbeat catches up with cmd-inflight SUCCEEDED, ws-burst is
		//    eligible to move again. If a concurrent RunCommand arrives while
		//    FreezeWorkspaceMigration is in progress, it waits for the migration
		//    and runs cleanly on vultr instead of landing on ubu2 and vanishing.
		ubu2ViewCmds = [
			create(CommandSchema, {
				id: "cmd-inflight",
				workspaceId: "ws-burst",
				state: CommandState.SUCCEEDED,
			}),
		];
		holdRunCmdOnUbu2 = false;
		holdMigrationFreeze = true;
		rpcLog.length = 0;
		const migratePlacePromise = helpers.createWhenFree(
			create(CreateWorkspaceRequestSchema, {
				id: "ws-burst",
				sessionId: "sess-1",
				repo: "hotbed",
				syncDir: "/repo",
				waitForCapacity: false,
			}),
		);
		await freezeEnteredPromise;
		const cmd2Promise = impl.runCommand(
			create(RunCommandRequestSchema, {
				id: "cmd-during-mig",
				workspaceId: "ws-burst",
				args: ["echo", "2"],
			}),
			{} as never,
		);
		releaseMigrationFreeze();
		const [movedWs, cmd2] = await Promise.all([migratePlacePromise, cmd2Promise]);
		expect(movedWs.nodeId).toBe("n-vultr");
		expect(cmd2.nodeId).toBe("n-vultr");
		expect(addedCommands).toContainEqual({ id: "cmd-during-mig", node: "n-vultr" });
		expect(rpcLog.filter((r) => r.proc.endsWith("/RunCommand") && r.node === "n-ubu2")).toEqual([]);

		// D. Defense in depth: if an older source worker returns a late command
		//    in FreezeWorkspaceMigration during coldOnly auto-migration, abort
		//    the migration and keep ws-burst on ubu2.
		wsRow.node = "n-ubu2";
		wsProto.nodeId = "n-ubu2";
		nowMs += 60_000;
		holdMigrationFreeze = false;
		freezeReturnsLateCommand = true;
		rpcLog.length = 0;
		const abortedFallback = await helpers.createWhenFree(
			create(CreateWorkspaceRequestSchema, {
				id: "ws-burst",
				sessionId: "sess-1",
				repo: "hotbed",
				syncDir: "/repo",
				waitForCapacity: false,
			}),
		);
		expect(abortedFallback.nodeId).toBe("n-ubu2");
		expect(rpcLog.some((r) => r.proc.endsWith("/AbortWorkspaceMigration"))).toBe(true);
		expect(rpcLog.some((r) => r.proc.endsWith("/ImportWorkspaceMigration"))).toBe(false);
	});

	it("explicit -w with --mem larger than source waits through transient tunnel disconnects, offline targets, and busy source (#20288)", async () => {
		const GiB = 1024n * 1024n * 1024n;
		const nowMs = 1_700_000_000_000;
		const wsRow = {
			id: "ws-small",
			session: "sess-1",
			node: "n-ubu2",
			createdAt: nowMs - 60_000,
			released: false,
			releasedReason: "",
			throwaway: false,
		};
		const wsProto = create(WorkspaceSchema, {
			id: "ws-small",
			sessionId: "sess-1",
			project: "browsish",
			runtime: "vm",
			state: WorkspaceState.IDLE,
			nodeId: "n-ubu2",
			setupRevision: 0n,
			cladefsCell: create(CladefsCellSchema, { tenant: 1n, cell: 77n, arch: "amd64" }),
		});

		let ubu2Online = true;
		let ubu2Tunnel = true;
		let vultrOnline = true;
		let vultrTunnel = true;
		let importErr: unknown = null;

		const makeView = (
			id: string,
			hostname: string,
			cpus: number,
			ramGiB: bigint,
			online: boolean,
			tunnelConnected: boolean,
		) => ({
			node: create(NodeSchema, {
				id,
				hostname,
				online,
				resources: create(ResourcesSchema, {
					arch: "amd64",
					os: "linux",
					cpus,
					memoryBytes: ramGiB * GiB,
					runtimes: ["vm"],
					capabilities: ["move", "move-running"],
				}),
			}),
			online,
			tunnelConnected,
			hb: create(HeartbeatRequestSchema, {
				...movable,
				resources: create(ResourcesSchema, {
					arch: "amd64",
					os: "linux",
					cpus,
					memoryBytes: ramGiB * GiB,
					runtimes: ["vm"],
					capabilities: ["move", "move-running"],
				}),
				usage: create(NodeUsageSchema, { cpuBusy: 0.05, memoryUsedBytes: 1n * GiB }),
			}),
			bases: [],
			workspaces: wsRow.node === id ? [wsProto] : [],
			commands: [],
		});

		const capChanges = new Wakeups();
		const nodeChanges = new Wakeups();
		const ctrl = {
			now: () => nowMs,
			placementWaitCapMs: 500,
			maxQueueWaitMs: 60_000,
			cladefsTenantId: 1n,
			capacityChanges: capChanges,
			nodeChanges,
			capacityWaiters: newWaiters(),
			sessionRaces: new Map(),
			creatingWS: new Map(),
			activeMigrations: new Set<string>(),
			activeMigrationPromises: new Map<string, Promise<void>>(),
			beginMigrationCutover: () => () => {},
			follows: () => 0,
			noteSessionWork: () => {},
			beginActiveSessionWork: () => () => {},
			reserveNodeClaim: () => {},
			releaseNodeClaim: () => {},
			withOnline: (n: ReturnType<typeof create<typeof NodeSchema>>) => ({
				...n,
				online: n.id === "n-vultr" ? vultrOnline : ubu2Online,
			}),
			withPlacementLock: async <T>(fn: () => T) => fn(),
			workers: {
				appendEvents: async () => {},
			},
			readonlyViews: () => [
				makeView("n-ubu2", "ubu2", 8, 8n, ubu2Online, ubu2Tunnel),
				makeView("n-vultr", "vultr", 48, 168n, vultrOnline, vultrTunnel),
			],
			isWorkspaceBusyInController: () => false,
			wasWorkspaceMigratedRecently: () => false,
			recordWorkspaceMigrated: () => {},
			tunnel: {
				isConnected: (id: string) => (id === "n-vultr" ? vultrTunnel : ubu2Tunnel),
				callUnary: async (node: string, _host: string, proc: string) => {
					if (proc.endsWith("/PrepareWorkspaceMigration")) {
						return create(PrepareWorkspaceMigrationResponseSchema, {
							workspaceId: "ws-small",
							hasLiveVm: false,
						});
					}
					if (proc.endsWith("/AllowWorkspacePreCopy")) {
						return create(AllowWorkspacePreCopyResponseSchema);
					}
					if (proc.endsWith("/PreCopyWorkspace")) {
						return create(PreCopyWorkspaceResponseSchema);
					}
					if (proc.endsWith("/FreezeWorkspaceMigration")) {
						return create(FreezeWorkspaceMigrationResponseSchema, {
							payload: create(MigrationPayloadSchema, {
								workspace: wsProto,
							}),
						});
					}
					if (proc.endsWith("/ImportWorkspaceMigration")) {
						if (importErr) throw importErr;
						return create(ImportWorkspaceMigrationResponseSchema, {
							workspace: create(WorkspaceSchema, {
								...wsProto,
								nodeId: node,
							}),
							commands: [],
						});
					}
					if (proc.endsWith("/FinalizeWorkspaceMigration")) {
						return create(FinalizeWorkspaceMigrationResponseSchema, {});
					}
					if (proc.endsWith("/AbortWorkspaceMigration")) {
						return create(AbortWorkspaceMigrationResponseSchema, {});
					}
					if (proc.endsWith("/GetWorkspace")) {
						return create(WorkspaceSchema, {
							...wsProto,
							nodeId: wsRow.node,
							node: wsRow.node === "n-vultr" ? "vultr" : "ubu2",
						});
					}
					throw new Error(`unexpected RPC ${proc}`);
				},
			},
			store: {
				meta: emptyMeta,
				cloud: { ...noReservedNode },
				fleet: {
					addPlacement: () => {},
					get: (id: string) => ({
						node: create(NodeSchema, {
							id,
							hostname: id === "n-vultr" ? "vultr" : "ubu2",
							online: id === "n-vultr" ? vultrOnline : ubu2Online,
						}),
					}),
					tryGetActive: (id: string) => ({
						node: create(NodeSchema, {
							id,
							hostname: id === "n-vultr" ? "vultr" : "ubu2",
							online: id === "n-vultr" ? vultrOnline : ubu2Online,
						}),
						hb: create(HeartbeatRequestSchema, {
							...movable,
							resources: create(ResourcesSchema, {
								capabilities: ["move", "move-running"],
							}),
						}),
					}),
				},
				sessions: {
					live: (id: string) => create(SessionSchema, { id, project: "browsish", agent: "agent" }),
					touch: () => {},
				},
				projects: {
					get: (name: string) =>
						create(ProjectSchema, { name, repos: ["github.com/semistrict/browsish"] }),
					listRepos: () => [
						create(RepoSchema, {
							id: "browsish",
							url: "https://github.com/semistrict/browsish.git",
						}),
					],
				},
				workspaces: {
					get: (id: string) => {
						if (id !== wsRow.id) throw hotbedError(ErrorCode.NotFound, `no workspace ${id}`);
						return { ...wsRow };
					},
					ofSession: () => [{ ...wsRow }],
					diskEstimate: () => 0n,
				},
				nodeState: {
					migrateWorkspaceState: (_wsId: string, _from: string, to: string) => {
						wsRow.node = to;
						wsProto.nodeId = to;
					},
				},
				cladefs: {
					hasSharedBase: () => false,
					latestSharedBaseWithMeta: () => undefined,
					nextFencingToken: () => 200n,
				},
				workerConfigs: { get: () => null },
				daemonLogs: { log: () => {} },
			},
		} as unknown as ControllerContext;

		const { helpers } = createWorkspaceService(ctrl);
		const run10G = (waitForCapacity: boolean, memGiB = 10n) =>
			helpers.createWhenFree(
				create(CreateWorkspaceRequestSchema, {
					id: "ws-small",
					sessionId: "sess-1",
					repo: "browsish",
					syncDir: "/repo",
					placement: create(PlacementSchema, { memoryEstimateBytes: memGiB * GiB }),
					waitForCapacity,
				}),
			);

		// 1. Source tunnel disconnected (e.g. right after controller deploy): must return
		//    retryable NodesBusy ("ubu2: tunnel disconnected"), never "ubu2 has 8.0 GiB".
		ubu2Tunnel = false;
		await expect(run10G(false)).rejects.toMatchObject({
			code: ErrorCode.NodesBusy,
			retryable: true,
		});

		// 2. With waitForCapacity=true, waits for ubu2 tunnel reconnect then migrates to vultr.
		const waitingForSource = run10G(true);
		await new Promise((r) => setTimeout(r, 10));
		ubu2Tunnel = true;
		nodeChanges.wake("ubu2");
		const moved = await waitingForSource;
		expect(moved.nodeId).toBe("n-vultr");

		// Reset workspace back to ubu2.
		wsRow.node = "n-ubu2";
		wsProto.nodeId = "n-ubu2";

		// 3. Target (vultr) tunnel disconnected while source (ubu2) is connected:
		//    with waitForCapacity=true, vultr stays in scope and waits for reconnect
		//    instead of failing on ubu2's 8 GiB.
		vultrTunnel = false;
		const waitingForTarget = run10G(true);
		await new Promise((r) => setTimeout(r, 10));
		vultrTunnel = true;
		nodeChanges.wake("vultr");
		const movedAfterTargetReconn = await waitingForTarget;
		expect(movedAfterTargetReconn.nodeId).toBe("n-vultr");

		// Reset workspace back to ubu2.
		wsRow.node = "n-ubu2";
		wsProto.nodeId = "n-ubu2";

		// 4. Target (vultr) momentarily offline: returns retryable WorkerUnreachable,
		//    never non-retryable InvalidArgs blaming ubu2's 8 GiB.
		vultrOnline = false;
		await expect(run10G(false)).rejects.toMatchObject({
			code: ErrorCode.WorkerUnreachable,
			retryable: true,
		});
		vultrOnline = true;

		// 5. Source workspace momentarily busy on ubu2 while --mem 10G needs vultr:
		//    waits for workspace to become idle instead of failing against ubu2's 8 GiB.
		wsProto.state = WorkspaceState.ACTIVE;
		await expect(run10G(false)).rejects.toMatchObject({
			code: ErrorCode.NodesBusy,
			retryable: true,
		});

		// 6. Impossible request (--mem 500G exceeds both ubu2 and vultr) still fails
		//    fast with InvalidArgs even while source is busy or tunnel-disconnected.
		await expect(run10G(false, 500n)).rejects.toMatchObject({
			code: ErrorCode.InvalidArgs,
		});
		wsProto.state = WorkspaceState.IDLE;

		// 7. Non-capacity migration failure surfaces the migration error instead of
		//    looping back to ubu2 and blaming ubu2's 8 GiB RAM.
		importErr = hotbedError(ErrorCode.Internal, "simulated import fault");
		await expect(run10G(false)).rejects.toThrow(/simulated import fault/);
		importErr = null;
	});

	it("reports slow automatic migration progress instead of stalling and withholds premature placement (#20684)", async () => {
		const GiB = 1024n * 1024n * 1024n;
		const metaStore = new Map<string, string>();
		const placements: PlacementDecision[] = [];
		const waitUntilPromises: Promise<unknown>[] = [];
		const ubu1Node = create(NodeSchema, {
			id: "n-ubu1",
			hostname: "ubu1",
			resources: create(ResourcesSchema, {
				arch: "amd64",
				os: "linux",
				cpus: 16,
				memoryBytes: 24n * GiB,
				runtimes: ["vm"],
				capabilities: ["move", "move-running"],
			}),
		});
		const ubu2Node = create(NodeSchema, {
			id: "n-ubu2",
			hostname: "ubu2",
			resources: create(ResourcesSchema, {
				arch: "amd64",
				os: "linux",
				cpus: 8,
				memoryBytes: 10n * GiB,
				runtimes: ["vm"],
				capabilities: ["move", "move-running"],
			}),
		});
		const wsRow = {
			id: "ws-7mif",
			node: "n-ubu1",
			session: "good-fish",
			project: "cladefs",
			throwaway: false,
			released: false,
		};
		const wsProto = create(WorkspaceSchema, {
			id: "ws-7mif",
			nodeId: "n-ubu1",
			sessionId: "good-fish",
			project: "cladefs",
			runtime: "vm",
			state: WorkspaceState.IDLE,
			setupRevision: 0n,
			cladefsCell: create(CladefsCellSchema, { tenant: 0n, cell: 55n, arch: "amd64" }),
		});
		const mkView = (node: typeof ubu1Node, memUsed: bigint, inc: bigint, peer: string) => ({
			node,
			online: true,
			tunnelConnected: true,
			hb: create(HeartbeatRequestSchema, {
				resources: node.resources,
				cladefsIncarnation: inc,
				cladefsPeerAddr: peer,
				cladefsPeerSite: "home-lan",
				usage: create(NodeUsageSchema, {
					cpuBusy: 0.05,
					memoryUsedBytes: memUsed,
				}),
			}),
			workspaces: wsRow.node === node.id ? [wsProto] : [],
			commands: [],
			bases: [],
		});
		let releasePreCopy!: () => void;
		const preCopyGate = new Promise<void>((r) => {
			releasePreCopy = r;
		});
		let createCalls = 0;
		const activeMigrations = new Set<string>();
		const activeMigrationPromises = new Map<string, Promise<void>>();
		const ctrl = {
			now: () => 1_798_460_137_020,
			placementWaitCapMs: 500,
			maxQueueWaitMs: 60_000,
			migrationProgressWaitMs: 25,
			cladefsTenantId: 1n,
			creatingWS: new Map(),
			sessionRaces: new Map(),
			activeMigrations,
			activeMigrationPromises,
			capacityWaiters: newWaiters(),
			nodeChanges: new Wakeups(),
			capacityChanges: new Wakeups(),
			follows: () => 0,
			noteSessionWork: () => {},
			beginActiveSessionWork: () => () => {},
			withOnline: (n: ReturnType<typeof create<typeof NodeSchema>>) => ({ ...n, online: true }),
			withPlacementLock: async <T>(fn: () => T) => fn(),
			isWorkspaceBusyInController: () => false,
			wasWorkspaceMigratedRecently: () => false,
			noteWorkspaceMigrated: () => {},
			waitUntil: (p: Promise<unknown>) => {
				waitUntilPromises.push(p);
			},
			readonlyViews: () => [
				mkView(ubu1Node, 23n * GiB, 11n, "10.0.0.1:7000"),
				mkView(ubu2Node, 2n * GiB, 22n, "10.0.0.2:7000"),
			],
			beginMigrationCutover: () => () => {},
			reserveNodeClaim: () => {},
			releaseNodeClaim: () => {},
			pendingNodeClaimBytes: () => ({ memoryBytes: 0n, diskBytes: 0n }),
			workers: { appendEvents: async () => {} },
			tunnel: {
				isConnected: () => true,
				callUnary: async (_nodeId: string, _host: string, proc: string) => {
					if (proc.endsWith("/CreateWorkspace")) {
						createCalls++;
						throw new Error("should not fork a duplicate workspace while migrating");
					}
					if (proc.endsWith("/PrepareWorkspaceMigration")) {
						return create(PrepareWorkspaceMigrationResponseSchema, {
							workspaceId: wsProto.id,
							hasLiveVm: false,
						});
					}
					if (proc.endsWith("/AllowWorkspacePreCopy")) {
						return create(AllowWorkspacePreCopyResponseSchema, { cells: [] });
					}
					if (proc.endsWith("/PreCopyWorkspace")) {
						await preCopyGate;
						return create(PreCopyWorkspaceResponseSchema, { copiedBytes: 4n * GiB });
					}
					if (proc.endsWith("/FreezeWorkspaceMigration")) {
						return create(FreezeWorkspaceMigrationResponseSchema, {
							payload: create(MigrationPayloadSchema, { workspace: wsProto, cells: [] }),
						});
					}
					if (proc.endsWith("/ImportWorkspaceMigration")) {
						return create(ImportWorkspaceMigrationResponseSchema, {
							workspace: create(WorkspaceSchema, { ...wsProto, nodeId: "n-ubu2" }),
							commands: [],
						});
					}
					if (proc.endsWith("/FinalizeWorkspaceMigration")) {
						return create(FinalizeWorkspaceMigrationResponseSchema, {});
					}
					if (proc.endsWith("/GetWorkspace")) {
						return create(WorkspaceSchema, { ...wsProto });
					}
					throw new Error(`unexpected worker call: ${proc}`);
				},
			},
			store: {
				meta: {
					get: (k: string) => metaStore.get(k) ?? null,
					set: (k: string, v: string) => metaStore.set(k, v),
					delete: (k: string) => metaStore.delete(k),
				},
				fleet: {
					get: (id: string) => ({ node: id === "n-ubu1" ? ubu1Node : ubu2Node }),
					tryGetActive: (id: string) =>
						id === "n-ubu1"
							? mkView(ubu1Node, 23n * GiB, 11n, "10.0.0.1:7000")
							: mkView(ubu2Node, 2n * GiB, 22n, "10.0.0.2:7000"),
					addPlacement: (d: PlacementDecision) => placements.push(d),
				},
				sessions: {
					live: (id: string) =>
						create(SessionSchema, {
							id,
							project: "cladefs",
							agent: "agent",
							workspaceIds: [wsRow.id],
						}),
					projectsFor: () => new Map([["good-fish", "cladefs"]]),
					touch: () => {},
				},
				projects: {
					get: (name: string) =>
						create(ProjectSchema, { name, repos: ["github.com/semistrict/cladefs"] }),
					listRepos: () => [
						create(RepoSchema, {
							id: "cladefs",
							url: "https://github.com/semistrict/cladefs.git",
						}),
					],
				},
				workspaces: {
					get: (id: string) => {
						if (id !== wsRow.id) throw hotbedError(ErrorCode.NotFound, `no workspace ${id}`);
						return { ...wsRow };
					},
					ofSession: () => [{ ...wsRow }],
					released: () => new Set<string>(),
					diskEstimate: () => 0n,
				},
				nodeState: {
					migrateWorkspaceState: (_wsId: string, _from: string, to: string) => {
						wsRow.node = to;
						wsProto.nodeId = to;
					},
				},
				cladefs: {
					hasSharedBase: () => false,
					latestSharedBaseWithMeta: () => undefined,
					nextFencingToken: () => 300n,
				},
				workerConfigs: { get: () => null },
				daemonLogs: { log: () => {} },
			},
		} as unknown as ControllerContext;

		const { impl, helpers } = createWorkspaceService(ctrl);
		const req = create(CreateWorkspaceRequestSchema, {
			sessionId: "good-fish",
			repo: "cladefs",
			syncDir: "/repo",
			placement: create(PlacementSchema, { memoryEstimateBytes: 4n * GiB }),
			waitForCapacity: true,
		});

		// 1. Slow transfer exceeds migrationProgressWaitMs: returns retryable NodesBusy
		//    naming the migration instead of silently hanging, and does NOT record a
		//    premature "moved workspace" placement yet.
		await expect(helpers.createWorkspaceInternal(req, "mac")).rejects.toMatchObject({
			code: ErrorCode.NodesBusy,
			retryable: true,
			message: expect.stringContaining("moving workspace ws-7mif from ubu1 to ubu2"),
		});
		expect(placements).toHaveLength(0);

		// 2. While transferring, listWorkspaces annotates the workspace as migrating
		//    instead of looking plain idle on ubu1.
		const listed = await impl.listWorkspaces(
			create(ListWorkspacesRequestSchema, { sessionId: "good-fish" }),
			{} as never,
		);
		expect(listed.workspaces?.[0]?.reason).toContain("migrating from ubu1 to ubu2");

		// 3. A retry while transfer is still in flight waits on the migration rather
		//    than forking a duplicate workspace, and --detach (waitForCapacity: false)
		//    also returns retryable NodesBusy quickly instead of stalling silently (#20731).
		await expect(helpers.createWorkspaceInternal(req, "mac")).rejects.toMatchObject({
			code: ErrorCode.NodesBusy,
			retryable: true,
			message: expect.stringContaining("moving workspace ws-7mif from ubu1 to ubu2"),
		});
		const detachReq = create(CreateWorkspaceRequestSchema, {
			sessionId: "good-fish",
			repo: "cladefs",
			syncDir: "/repo",
			placement: create(PlacementSchema, { memoryEstimateBytes: 4n * GiB }),
			waitForCapacity: false,
		});
		await expect(helpers.createWorkspaceInternal(detachReq, "mac")).rejects.toMatchObject({
			code: ErrorCode.NodesBusy,
			retryable: true,
			message: expect.stringContaining("moving workspace ws-7mif from ubu1 to ubu2"),
		});
		expect(createCalls).toBe(0);

		// 4. Once PreCopy completes, the retry lands directly on ubu2 with ws-7mif
		//    and the "moved workspace" placement is recorded.
		releasePreCopy();
		await Promise.all(waitUntilPromises);
		expect(
			placements.some((p) => p.reason.includes("moved workspace ws-7mif from ubu1 to ubu2")),
		).toBe(true);
		const ready = await helpers.createWorkspaceInternal(req, "mac");
		expect(ready.id).toBe("ws-7mif");
		expect(ready.nodeId).toBe("n-ubu2");
	});

	it("keeps oversized explicit -w workspaces on a fit source node and cools down failed auto-migration targets (#20830)", async () => {
		const GiB = 1024n * 1024n * 1024n;
		const ubu1Node = create(NodeSchema, {
			id: "n-ubu1",
			hostname: "ubu1",
			online: true,
		});
		const ubu2Node = create(NodeSchema, {
			id: "n-ubu2",
			hostname: "ubu2",
			online: true,
		});
		const wsRow = {
			id: "ws-5nqq",
			session: "neat-gerbil",
			project: "falsim",
			node: "n-ubu1",
			released: false,
			throwaway: false,
		};
		const wsProto = create(WorkspaceSchema, {
			id: "ws-5nqq",
			sessionId: "neat-gerbil",
			project: "falsim",
			nodeId: "n-ubu1",
			runtime: "vm",
			state: WorkspaceState.IDLE,
			exclusiveBytes: 12n * GiB,
		});
		const metaStore = new Map<string, string>();
		const failedMigrations = new Map<string, number>();
		const waitUntilPromises: Promise<unknown>[] = [];
		let nowMs = 1_798_542_000_000;
		let ubu1CpuBusy = 0.7;
		let preCopyCalls = 0;
		let lastPreCopyTimeout = 0;

		const mkView = (
			node: ReturnType<typeof create<typeof NodeSchema>>,
			cpus: number,
			memGiB: bigint,
			cpuBusy: number,
			incarnation: bigint,
			peerAddr: string,
		) => ({
			node,
			online: true,
			tunnelConnected: true,
			hb: create(HeartbeatRequestSchema, {
				cladefsIncarnation: incarnation,
				cladefsPeerAddr: peerAddr,
				cladefsPeerSite: "home-lan",
				resources: create(ResourcesSchema, {
					arch: "amd64",
					os: "linux",
					cpus,
					memoryBytes: memGiB * GiB,
					runtimes: ["vm"],
					capabilities: ["move", "vm-kvm"],
				}),
				usage: create(NodeUsageSchema, {
					cpuBusy,
					memoryUsedBytes: 2n * GiB,
				}),
			}),
			workspaces: wsRow.node === node.id ? [wsProto] : [],
			commands: [],
			bases: [],
		});

		const activeMigrations = new Set<string>();
		const activeMigrationPromises = new Map<string, Promise<void>>();
		const ctrl = {
			now: () => nowMs,
			placementWaitCapMs: 500,
			maxQueueWaitMs: 60_000,
			migrationProgressWaitMs: 25,
			autoMigrationPreCopyTimeoutMs: 50,
			cladefsTenantId: 1n,
			creatingWS: new Map(),
			sessionRaces: new Map(),
			activeMigrations,
			activeMigrationPromises,
			capacityWaiters: newWaiters(),
			nodeChanges: new Wakeups(),
			capacityChanges: new Wakeups(),
			follows: () => 0,
			noteSessionWork: () => {},
			beginActiveSessionWork: () => () => {},
			withOnline: (n: ReturnType<typeof create<typeof NodeSchema>>) => ({ ...n, online: true }),
			withPlacementLock: async <T>(fn: () => T) => fn(),
			isWorkspaceBusyInController: () => false,
			wasWorkspaceMigratedRecently: () => false,
			noteWorkspaceMigrated: () => {},
			noteWorkspaceMigrationFailed: (wsId: string, targetId: string, at: number) => {
				failedMigrations.set(`${wsId}\0${targetId}`, at);
			},
			failedMigrationTargets: (wsId: string, at: number, windowMs: number) => {
				const out = new Set<string>();
				for (const [k, t] of failedMigrations) {
					if (at - t < windowMs && k.startsWith(`${wsId}\0`)) {
						out.add(k.slice(wsId.length + 1));
					}
				}
				return out;
			},
			waitUntil: (p: Promise<unknown>) => {
				waitUntilPromises.push(p);
			},
			readonlyViews: () => [
				mkView(ubu1Node, 16, 18n, ubu1CpuBusy, 11n, "10.0.0.1:7000"),
				mkView(ubu2Node, 8, 8n, 0.02, 22n, "10.0.0.2:7000"),
			],
			beginMigrationCutover: () => () => {},
			reserveNodeClaim: () => {},
			releaseNodeClaim: () => {},
			pendingNodeClaimBytes: () => ({ memoryBytes: 0n, diskBytes: 0n }),
			workers: { appendEvents: async () => {} },
			tunnel: {
				isConnected: () => true,
				callUnary: async (
					_nodeId: string,
					_host: string,
					proc: string,
					_in: unknown,
					_req: unknown,
					_out: unknown,
					timeoutMs: number,
				) => {
					if (proc.endsWith("/CreateWorkspace")) {
						return create(WorkspaceSchema, { ...wsProto, nodeId: _nodeId });
					}
					if (proc.endsWith("/PrepareWorkspaceMigration")) {
						return create(PrepareWorkspaceMigrationResponseSchema, {
							workspaceId: wsProto.id,
							hasLiveVm: false,
						});
					}
					if (proc.endsWith("/AllowWorkspacePreCopy")) {
						return create(AllowWorkspacePreCopyResponseSchema, { cells: [] });
					}
					if (proc.endsWith("/PreCopyWorkspace")) {
						preCopyCalls++;
						lastPreCopyTimeout = timeoutMs;
						await new Promise((r) => setTimeout(r, 40));
						throw hotbedError(ErrorCode.WorkerUnreachable, "ubu2 disconnected", {
							retryable: true,
						});
					}
					if (proc.endsWith("/AbortWorkspaceMigration")) {
						return create(AbortWorkspaceMigrationResponseSchema, { moved: false });
					}
					if (proc.endsWith("/GetWorkspace")) {
						return create(WorkspaceSchema, { ...wsProto });
					}
					throw new Error(`unexpected worker call: ${proc}`);
				},
			},
			store: {
				meta: {
					get: (k: string) => metaStore.get(k) ?? null,
					set: (k: string, v: string) => metaStore.set(k, v),
					delete: (k: string) => metaStore.delete(k),
				},
				fleet: {
					get: (id: string) => ({ node: id === "n-ubu1" ? ubu1Node : ubu2Node }),
					tryGetActive: (id: string) =>
						id === "n-ubu1"
							? mkView(ubu1Node, 16, 18n, ubu1CpuBusy, 11n, "10.0.0.1:7000")
							: mkView(ubu2Node, 8, 8n, 0.02, 22n, "10.0.0.2:7000"),
					addPlacement: () => {},
				},
				sessions: {
					live: (id: string) =>
						create(SessionSchema, {
							id,
							project: "falsim",
							agent: "agent",
							workspaceIds: [wsRow.id],
						}),
					projectsFor: () => new Map([["neat-gerbil", "falsim"]]),
					touch: () => {},
				},
				projects: {
					get: (name: string) =>
						create(ProjectSchema, { name, repos: ["github.com/semistrict/falsim"] }),
					listRepos: () => [
						create(RepoSchema, {
							id: "falsim",
							url: "https://github.com/semistrict/falsim.git",
						}),
					],
				},
				workspaces: {
					get: (id: string) => {
						if (id !== wsRow.id) throw hotbedError(ErrorCode.NotFound, `no workspace ${id}`);
						return { ...wsRow };
					},
					ofSession: () => [{ ...wsRow }],
					released: () => new Set<string>(),
					diskEstimate: () => 0n,
				},
				nodeState: {
					migrateWorkspaceState: (_wsId: string, _from: string, to: string) => {
						wsRow.node = to;
						wsProto.nodeId = to;
					},
				},
				cladefs: {
					hasSharedBase: () => false,
					latestSharedBaseWithMeta: () => undefined,
					nextFencingToken: () => 301n,
				},
				workerConfigs: { get: () => null },
				daemonLogs: { log: () => {} },
			},
		} as unknown as ControllerContext;

		const { helpers } = createWorkspaceService(ctrl);

		// 1. Explicit -w with 12 GiB exclusive data on a fit source node (ubu1)
		//    stays on ubu1 without attempting a slow transfer to ubu2.
		const explicitReq = create(CreateWorkspaceRequestSchema, {
			id: "ws-5nqq",
			sessionId: "neat-gerbil",
			repo: "falsim",
			syncDir: "/repo",
			placement: create(PlacementSchema, { memoryEstimateBytes: 4n * GiB }),
			waitForCapacity: true,
		});
		const kept = await helpers.createWorkspaceInternal(explicitReq, "mac");
		expect(kept.id).toBe("ws-5nqq");
		expect(kept.nodeId).toBe("n-ubu1");
		expect(preCopyCalls).toBe(0);

		// 2. A smaller workspace (1 GiB) on overloaded ubu1 attempts an opportunistic
		//    move using the bounded autoMigrationPreCopyTimeoutMs; when it fails in
		//    background, the failed target is cooled down so the next run stays on ubu1
		//    instead of repeatedly stalling on ubu1 -> ubu2.
		wsProto.exclusiveBytes = 1n * GiB;
		ubu1CpuBusy = 0.95;
		await expect(helpers.createWorkspaceInternal(explicitReq, "mac")).rejects.toMatchObject({
			code: ErrorCode.NodesBusy,
			retryable: true,
			message: expect.stringContaining("moving workspace ws-5nqq from ubu1 to ubu2"),
		});
		await Promise.all(waitUntilPromises);
		expect(preCopyCalls).toBe(1);
		expect(lastPreCopyTimeout).toBeLessThanOrEqual(50);

		// Immediately retrying -w ws-5nqq must NOT start another ubu1 -> ubu2 transfer.
		const afterFail = await helpers.createWorkspaceInternal(explicitReq, "mac");
		expect(afterFail.id).toBe("ws-5nqq");
		expect(afterFail.nodeId).toBe("n-ubu1");
		expect(preCopyCalls).toBe(1);
	});

	it("enforces auto-migration size cap from live heartbeat exclusiveBytes even when cached Workspace proto is 0, and surfaces live transfer stage/size/elapsed progress", async () => {
		const GiB = 1024n * 1024n * 1024n;
		const vultrNode = create(NodeSchema, {
			id: "n-vultr",
			hostname: "vultr-ord-b92f",
			resources: create(ResourcesSchema, {
				arch: "amd64",
				os: "linux",
				cpus: 48,
				memoryBytes: 180n * GiB,
				runtimes: ["vm"],
				capabilities: ["move", "vm-kvm"],
			}),
		});
		const ubu1Node = create(NodeSchema, {
			id: "n-ubu1",
			hostname: "ubu1",
			resources: create(ResourcesSchema, {
				arch: "amd64",
				os: "linux",
				cpus: 16,
				memoryBytes: 18n * GiB,
				runtimes: ["vm"],
				capabilities: ["move", "vm-kvm"],
			}),
		});
		const wsRow = {
			id: "xnhu5ncu",
			session: "modern-lizard",
			project: "falsim",
			node: "n-vultr",
			released: false,
			throwaway: false,
		};
		// Mirror real production state: cached Workspace proto has exclusiveBytes=0n
		// while live HeartbeatRequest.workspaces reports the actual 15 GiB size.
		const wsProto = create(WorkspaceSchema, {
			id: "xnhu5ncu",
			sessionId: "modern-lizard",
			project: "falsim",
			nodeId: "n-vultr",
			runtime: "vm",
			state: WorkspaceState.IDLE,
			exclusiveBytes: 0n,
		});
		let liveExclusiveBytes = 15n * GiB;
		const metaStore = new Map<string, string>();
		const waitUntilPromises: Promise<unknown>[] = [];
		let nowMs = 1_798_611_000_000;
		let preCopyCalls = 0;
		let releasePreCopy!: () => void;
		const preCopyBlocked = new Promise<void>((r) => {
			releasePreCopy = r;
		});

		const mkView = (
			node: ReturnType<typeof create<typeof NodeSchema>>,
			cpus: number,
			memGiB: bigint,
			cpuBusy: number,
			incarnation: bigint,
			peerAddr: string,
			peerSite: string,
			holding = false,
		) => ({
			node,
			online: true,
			tunnelConnected: true,
			hb: create(HeartbeatRequestSchema, {
				cladefsIncarnation: incarnation,
				cladefsPeerAddr: peerAddr,
				cladefsPeerSite: peerSite,
				admission: holding
					? create(AdmissionSchema, {
							holding: true,
							reason: "memory pressure 25%; new work starts again under 12%",
							signals: [
								create(AdmissionSignalSchema, {
									name: "memory-pressure",
									holding: true,
								}),
							],
						})
					: undefined,
				resources: create(ResourcesSchema, {
					arch: "amd64",
					os: "linux",
					cpus,
					memoryBytes: memGiB * GiB,
					runtimes: ["vm"],
					capabilities: ["move", "vm-kvm"],
				}),
				usage: create(NodeUsageSchema, {
					cpuBusy,
					memoryUsedBytes: holding ? 120n * GiB : 2n * GiB,
				}),
				workspaces:
					wsRow.node === node.id
						? [{ id: wsRow.id, exclusiveBytes: liveExclusiveBytes, sharedBytes: 0n }]
						: [],
			}),
			workspaces: wsRow.node === node.id ? [wsProto] : [],
			commands: [],
			bases: [],
		});

		const activeMigrations = new Set<string>();
		const activeMigrationPromises = new Map<string, Promise<void>>();
		const ctrl = {
			now: () => nowMs,
			placementWaitCapMs: 500,
			maxQueueWaitMs: 60_000,
			migrationProgressWaitMs: 25,
			autoMigrationPreCopyTimeoutMs: 5_000,
			cladefsTenantId: 1n,
			creatingWS: new Map(),
			sessionRaces: new Map(),
			activeMigrations,
			activeMigrationPromises,
			capacityWaiters: newWaiters(),
			nodeChanges: new Wakeups(),
			capacityChanges: new Wakeups(),
			follows: () => 0,
			noteSessionWork: () => {},
			beginActiveSessionWork: () => () => {},
			withOnline: (n: ReturnType<typeof create<typeof NodeSchema>>) => ({ ...n, online: true }),
			withPlacementLock: async <T>(fn: () => T) => fn(),
			isWorkspaceBusyInController: () => false,
			wasWorkspaceMigratedRecently: () => false,
			noteWorkspaceMigrated: () => {},
			noteWorkspaceMigrationFailed: () => {},
			failedMigrationTargets: () => new Set<string>(),
			beginMigrationCutover: () => () => {},
			reserveNodeClaim: () => {},
			releaseNodeClaim: () => {},
			pendingNodeClaimBytes: () => ({ memoryBytes: 0n, diskBytes: 0n }),
			workers: { appendEvents: async () => {} },
			waitUntil: (p: Promise<unknown>) => {
				waitUntilPromises.push(p.catch(() => {}));
			},
			readonlyViews: () => [
				mkView(vultrNode, 48, 180n, 0.96, 100n, "100.72.1.124:9185", "vultr-ord", true),
				mkView(ubu1Node, 16, 18n, 0.05, 200n, "100.73.156.10:9185", "home-lan", false),
			],
			tunnel: {
				isConnected: () => true,
				callUnary: async (_nodeId: string, _host: string, proc: string) => {
					if (proc === "/hotbed.v1.WorkspaceService/CreateWorkspace") {
						return create(WorkspaceSchema, { ...wsProto, nodeId: _nodeId });
					}
					if (proc === "/hotbed.v1.WorkspaceService/PrepareWorkspaceMigration") {
						return create(PrepareWorkspaceMigrationResponseSchema, {
							workspaceId: "xnhu5ncu",
							hasLiveVm: false,
							liveCommands: 0,
							diskBytes: liveExclusiveBytes,
						});
					}
					if (proc === "/hotbed.v1.WorkspaceService/AllowWorkspacePreCopy") {
						return create(AllowWorkspacePreCopyResponseSchema);
					}
					if (proc === "/hotbed.v1.WorkspaceService/PreCopyWorkspace") {
						preCopyCalls++;
						nowMs += 45_000;
						await preCopyBlocked;
						return create(PreCopyWorkspaceResponseSchema, { copiedBytes: 1n * GiB });
					}
					if (proc === "/hotbed.v1.WorkspaceService/AbortWorkspaceMigration") {
						return create(AbortWorkspaceMigrationResponseSchema, { moved: false });
					}
					if (proc === "/hotbed.v1.WorkspaceService/GetWorkspace") {
						return create(WorkspaceSchema, { ...wsProto });
					}
					throw new Error(`unexpected worker RPC ${proc}`);
				},
			},
			store: {
				meta: {
					get: (k: string) => metaStore.get(k) ?? null,
					set: (k: string, v: string) => metaStore.set(k, v),
					delete: (k: string) => metaStore.delete(k),
				},
				sessions: {
					live: (id: string) =>
						create(SessionSchema, {
							id,
							project: "falsim",
							agent: "agent",
							workspaceIds: [wsRow.id],
						}),
					tryGet: (id: string) =>
						create(SessionSchema, {
							id,
							project: "falsim",
							agent: "agent",
							workspaceIds: [wsRow.id],
						}),
					projectsFor: () => new Map([["modern-lizard", "falsim"]]),
					touch: () => {},
				},
				projects: {
					get: (name: string) =>
						create(ProjectSchema, { name, repos: ["github.com/semistrict/falsim"] }),
					listRepos: () => [
						create(RepoSchema, {
							id: "falsim",
							url: "https://github.com/semistrict/falsim.git",
						}),
					],
				},
				workspaces: {
					get: (id: string) => {
						if (id !== wsRow.id) throw hotbedError(ErrorCode.NotFound, `no workspace ${id}`);
						return { ...wsRow };
					},
					ofSession: () => [{ ...wsRow }],
					released: () => new Set<string>(),
					diskEstimate: () => 0n,
				},
				nodeState: {
					migrateWorkspaceState: (_wsId: string, _from: string, to: string) => {
						wsRow.node = to;
						wsProto.nodeId = to;
					},
				},
				fleet: {
					get: (id: string) => ({ node: id === "n-vultr" ? vultrNode : ubu1Node }),
					tryGetActive: (id: string) => ctrl.readonlyViews().find((v) => v.node.id === id),
					addPlacement: () => {},
				},
				cladefs: {
					hasSharedBase: () => false,
					latestSharedBaseWithMeta: () => undefined,
					nextFencingToken: () => 401n,
				},
				workerConfigs: { get: () => null },
				daemonLogs: { log: () => {} },
			},
		} as unknown as ControllerContext;

		const { impl, helpers } = createWorkspaceService(ctrl);

		// 1. Even with wsProto.exclusiveBytes === 0n, live heartbeat exclusiveBytes
		//    (15 GiB > 4 GiB cross-site cap) prevents auto-migrating vultr-ord -> home-lan.
		const req = create(CreateWorkspaceRequestSchema, {
			id: "xnhu5ncu",
			sessionId: "modern-lizard",
			repo: "falsim",
			syncDir: "/repo",
			placement: create(PlacementSchema, {
				runtime: "vm",
				kvm: true,
				memoryEstimateBytes: 4n * GiB,
			}),
			waitForCapacity: true,
		});
		const kept = await helpers.createWorkspaceInternal(req, "mac");
		expect(kept.id).toBe("xnhu5ncu");
		expect(kept.nodeId).toBe("n-vultr");
		expect(preCopyCalls).toBe(0);

		// 2. When the workspace is small enough to auto-migrate (2 GiB <= 4 GiB),
		//    both the retryable NodesBusy message and listWorkspaces report the
		//    live transfer stage, disk size, and elapsed time.
		liveExclusiveBytes = 2n * GiB;
		let movingErr: unknown;
		try {
			await helpers.createWorkspaceInternal(req, "mac");
		} catch (err) {
			movingErr = err;
		}
		expect(movingErr).toMatchObject({
			code: ErrorCode.NodesBusy,
			retryable: true,
			message: expect.stringMatching(
				/moving workspace xnhu5ncu from vultr-ord-b92f to ubu1 \(pre-copy pass 1, 2\.0 GiB, 45s elapsed\); waiting for transfer to finish/,
			),
		});

		const listed = await impl.listWorkspaces(
			create(ListWorkspacesRequestSchema, { sessionId: "modern-lizard" }),
			{} as never,
		);
		expect(listed.workspaces?.[0]?.reason).toMatch(
			/migrating from vultr-ord-b92f to ubu1 \(pre-copy pass 1, 2\.0 GiB, 45s elapsed\)/,
		);

		releasePreCopy();
		await Promise.all(waitUntilPromises);
	});
});
