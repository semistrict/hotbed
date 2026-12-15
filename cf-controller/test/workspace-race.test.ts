import { create } from "@bufbuild/protobuf";
import { describe, expect, it } from "vite-plus/test";
import type { ControllerContext } from "../src/context.ts";
import { ErrorCode, hotbedError } from "../src/errors.ts";
import {
	AdmissionSchema,
	AdmissionSignalSchema,
	CreateWorkspaceRequestSchema,
	HeartbeatRequestSchema,
	NodeSchema,
	PlacementSchema,
	ProjectSchema,
	RepoSchema,
	ResourcesSchema,
	SessionSchema,
	SyncHeaderSchema,
	SyncRequestSchema,
	SyncResponseSchema,
	WorkspaceSchema,
	type Workspace,
} from "../src/gen/hotbed/v1/hotbed_pb.ts";
import { createWorkspaceService, discardRacedWorkspace } from "../src/services/workspaces.ts";
import { Wakeups } from "../src/wakeups.ts";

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
			workspaces: { release: (id: string) => rowsReleased.push(id) },
			daemonLogs: { log: () => {} },
		},
	} as unknown as ControllerContext;
	return { ctrl, background, released, rowsReleased, tunnelCalls };
}

const loser = { host: "slow-host", view: { node: { id: "node-slow" } } };

function deferred() {
	let resolve!: (v: { ws?: Workspace; err?: unknown }) => void;
	const promise = new Promise<{ ws?: Workspace; err?: unknown }>((r) => (resolve = r));
	return { promise, resolve };
}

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
			sessionRaces: new Map(),
			creatingWS: new Map(),
			cladefsTenantId: null,
			follows: () => 0,
			noteSessionWork: () => {},
			beginActiveSessionWork: () => () => {},
			views: () => [busyNode("n1", "ubu1"), busyNode("n2", "vm1")],
			withPlacementLock: async <T>(fn: () => T) => fn(),
			store: {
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
		const ctrl = {
			now: () => 10_000,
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
			views: () => [fullNode],
			withPlacementLock: async <T>(fn: () => T) => fn(),
			store: {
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
		await expect(
			helpers.createWhenFree(
				create(CreateWorkspaceRequestSchema, {
					sessionId: "ci-job-sess",
					waitForCapacity: false,
					placement: create(PlacementSchema, { arch: "amd64", memoryEstimateBytes: 10n * GiB }),
				}),
				AbortSignal.timeout(5_000),
			),
		).rejects.toThrow(/all eligible nodes are currently full/);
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
			sessionRaces: new Map(),
			creatingWS: new Map([[sibling.id, { runtime: "vm", sessionId: sibling.session }]]),
			cladefsTenantId: null,
			follows: () => 0,
			noteSessionWork: () => {},
			beginActiveSessionWork: () => () => {},
			views: () => [fullNode],
			withPlacementLock: async <T>(fn: () => T) => fn(),
			releaseWorkspace: async (id: string, reason: string) => {
				released.push({ id, reason });
				sibling.released = true;
			},
			store: {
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
				AbortSignal.timeout(5_000),
			),
		).rejects.toThrow(/all eligible nodes are currently full/);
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
