import { env, runInDurableObject, SELF } from "cloudflare:test";
import { create, fromBinary, toBinary } from "@bufbuild/protobuf";
import { createClient, type Interceptor } from "@connectrpc/connect";
import { createFetchClient } from "@connectrpc/connect/protocol";
import { createTransport } from "@connectrpc/connect/protocol-connect";
import { describe, expect, it } from "vite-plus/test";
import { effectiveSessionIdleMs, SESSION_IDLE_MS } from "../src/context.ts";
import {
	ClusterService,
	CommandChangeSchema,
	CommandSchema,
	CommandState,
	EventSchema,
	HeartbeatRequestSchema,
	ListCommandsResponseSchema,
	ListWorkspacesResponseSchema,
	PushEventsRequestSchema,
	ReleaseWorkspaceRequestSchema,
	ReleaseWorkspaceResponseSchema,
	ResourcesSchema,
	SessionService,
	WorkspaceChangeSchema,
	WorkspaceSchema,
	WorkspaceState,
	type Command,
	type Workspace,
} from "../src/gen/hotbed/v1/hotbed_pb.ts";
import type { TunnelDownMessage, TunnelUpMessage } from "../src/tunnel.ts";

const OWNER_TOKEN = "test-owner-secret";
const JOIN_TOKEN = "test-join-secret";
const HOUR = 60 * 60_000;
const MIN = 60_000;

function encodeBase64(bytes: Uint8Array): string {
	let bin = "";
	for (let i = 0; i < bytes.length; i++) bin += String.fromCharCode(bytes[i]);
	return btoa(bin);
}

function decodeBase64(b64: string): Uint8Array {
	if (!b64) return new Uint8Array(0);
	const bin = atob(b64);
	const out = new Uint8Array(bin.length);
	for (let i = 0; i < bin.length; i++) out[i] = bin.charCodeAt(i);
	return out;
}

function makeTransport(token: string, extraHeaders?: Record<string, string>) {
	const authInterceptor: Interceptor = (next) => async (req) => {
		req.header.set("Authorization", `Bearer ${token}`);
		for (const [k, v] of Object.entries(extraHeaders ?? {})) {
			req.header.set(k, v);
		}
		return next(req);
	};
	return createTransport({
		httpClient: createFetchClient((input, init) => SELF.fetch(input, init)),
		baseUrl: "https://controller.test",
		useBinaryFormat: true,
		interceptors: [authInterceptor],
		sendCompression: null,
		acceptCompression: [],
		compressMinBytes: 0,
		readMaxBytes: 0xffffffff,
		writeMaxBytes: 0xffffffff,
	});
}

function ownerClients() {
	const transport = makeTransport(OWNER_TOKEN, { "X-Hotbed-Host": "macbook" });
	return {
		cluster: createClient(ClusterService, transport),
		sessions: createClient(SessionService, transport),
	};
}

async function connectWorker(
	nodeId: string,
	hostname: string,
	state: { workspaces: Workspace[]; commands: Command[]; released: string[] },
) {
	const joinClient = createClient(
		ClusterService,
		makeTransport(JOIN_TOKEN, { "X-Hotbed-Node-Id": nodeId, "X-Hotbed-Host": hostname }),
	);
	const joined = await joinClient.join({});
	const workerCluster = createClient(ClusterService, makeTransport(joined.workerToken));
	const beat = () =>
		workerCluster.heartbeat(
			create(HeartbeatRequestSchema, {
				clusterId: joined.clusterId,
				resources: create(ResourcesSchema, {
					cpus: 16,
					memoryBytes: BigInt(64 * 1024 ** 3),
					arch: "amd64",
					runtimes: ["vm"],
					capabilities: ["capture-base", "snapshots"],
				}),
			}),
		);
	await beat();

	const resp = await SELF.fetch("https://controller.test/ws/worker", {
		headers: {
			Upgrade: "websocket",
			Authorization: `Bearer ${joined.workerToken}`,
			"X-Hotbed-Node-Id": nodeId,
			"X-Hotbed-Host": hostname,
		},
	});
	expect(resp.status).toBe(101);
	const wsSock = resp.webSocket!;
	wsSock.accept();
	const send = (up: TunnelUpMessage) => wsSock.send(JSON.stringify(up));
	wsSock.addEventListener("message", (ev) => {
		if (typeof ev.data !== "string" || ev.data === "ping" || ev.data === "pong") return;
		const msg = JSON.parse(ev.data) as TunnelDownMessage;
		if (msg.type !== "rpc_req") return;
		if (msg.procedure === "/hotbed.v1.WorkspaceService/ReleaseWorkspace") {
			const req = fromBinary(ReleaseWorkspaceRequestSchema, decodeBase64(msg.body));
			state.released.push(req.id);
			state.workspaces = state.workspaces.filter((w) => w.id !== req.id);
			send({
				type: "rpc_msg",
				id: msg.id,
				body: encodeBase64(
					toBinary(ReleaseWorkspaceResponseSchema, create(ReleaseWorkspaceResponseSchema)),
				),
			});
			send({ type: "rpc_end", id: msg.id });
			return;
		}
		if (msg.procedure === "/hotbed.v1.WorkspaceService/ListWorkspaces") {
			send({
				type: "rpc_msg",
				id: msg.id,
				body: encodeBase64(
					toBinary(
						ListWorkspacesResponseSchema,
						create(ListWorkspacesResponseSchema, { workspaces: state.workspaces }),
					),
				),
			});
			send({ type: "rpc_end", id: msg.id });
			return;
		}
		if (msg.procedure === "/hotbed.v1.WorkspaceService/ListCommands") {
			send({
				type: "rpc_msg",
				id: msg.id,
				body: encodeBase64(
					toBinary(
						ListCommandsResponseSchema,
						create(ListCommandsResponseSchema, { commands: state.commands }),
					),
				),
			});
			send({ type: "rpc_end", id: msg.id });
		}
	});
	return { joined, workerCluster, beat, wsSock };
}

describe("effectiveSessionIdleMs", () => {
	const t0 = 1_800_000_000_000;
	const wsCapture = (id = "ws-cap") =>
		create(WorkspaceSchema, {
			id,
			sessionId: "sess-1",
			state: WorkspaceState.ACTIVE,
			captureBase: true,
		});
	const wsPlain = (id = "ws-plain") =>
		create(WorkspaceSchema, {
			id,
			sessionId: "sess-1",
			state: WorkspaceState.ACTIVE,
			captureBase: false,
		});
	const makeCmd = (opts: {
		id?: string;
		wsId?: string;
		state?: CommandState;
		kind?: string;
		bench?: boolean;
		startedAt?: number;
		queuedAt?: number;
	}) =>
		create(CommandSchema, {
			id: opts.id ?? "cmd-1",
			workspaceId: opts.wsId ?? "ws-cap",
			sessionId: "sess-1",
			state: opts.state ?? CommandState.RUNNING,
			kind: opts.kind ?? "build",
			bench: opts.bench ?? false,
			startedAt: opts.startedAt !== undefined ? BigInt(opts.startedAt) : undefined,
			queuedAt: BigInt(opts.queuedAt ?? opts.startedAt ?? t0),
		});

	it("returns baseIdleMs for sessions without capture-enabled workspaces", () => {
		expect(
			effectiveSessionIdleMs({
				baseIdleMs: HOUR,
				lastActiveAtMs: t0 + HOUR,
				workspaces: [wsPlain()],
				commands: [makeCmd({ wsId: "ws-plain", startedAt: t0 })],
			}),
		).toBe(HOUR);
	});

	it("returns baseIdleMs when capture workspace has no active non-paused non-server command", () => {
		for (const cmd of [
			makeCmd({ state: CommandState.SUCCEEDED, startedAt: t0 }),
			makeCmd({ state: CommandState.FAILED, startedAt: t0 }),
			makeCmd({ state: CommandState.CANCELLED, startedAt: t0 }),
			makeCmd({ state: CommandState.PAUSED, startedAt: t0 }),
			makeCmd({ kind: "server", startedAt: t0 }),
			makeCmd({ bench: true, startedAt: t0 }),
		]) {
			expect(
				effectiveSessionIdleMs({
					baseIdleMs: HOUR,
					lastActiveAtMs: t0 + HOUR,
					workspaces: [wsCapture()],
					commands: [cmd],
				}),
			).toBe(HOUR);
		}
	});

	it("gives at least 2x baseIdleMs when detached immediately and at least 2x elapsed runtime overall", () => {
		// Detached immediately (ran 0m before going idle): 2h grace (2x normal 1h TTL).
		expect(
			effectiveSessionIdleMs({
				baseIdleMs: HOUR,
				lastActiveAtMs: t0,
				workspaces: [wsCapture()],
				commands: [makeCmd({ startedAt: t0 })],
			}),
		).toBe(2 * HOUR);

		// Ran 30m before going idle: 2h more runway (2h30m total).
		expect(
			effectiveSessionIdleMs({
				baseIdleMs: HOUR,
				lastActiveAtMs: t0 + 30 * MIN,
				workspaces: [wsCapture()],
				commands: [makeCmd({ startedAt: t0 })],
			}),
		).toBe(2 * HOUR);

		// Ran 1h before going idle: 2h more runway (3h total).
		expect(
			effectiveSessionIdleMs({
				baseIdleMs: HOUR,
				lastActiveAtMs: t0 + HOUR,
				workspaces: [wsCapture()],
				commands: [makeCmd({ startedAt: t0 })],
			}),
		).toBe(2 * HOUR);

		// Ran 1h12m before going idle (Chromium incident): 2h12m more runway (3h24m total).
		expect(
			effectiveSessionIdleMs({
				baseIdleMs: HOUR,
				lastActiveAtMs: t0 + 72 * MIN,
				workspaces: [wsCapture()],
				commands: [makeCmd({ startedAt: t0 })],
			}),
		).toBe(132 * MIN);

		// Ran 2h before going idle: 3h more runway (5h total).
		expect(
			effectiveSessionIdleMs({
				baseIdleMs: HOUR,
				lastActiveAtMs: t0 + 2 * HOUR,
				workspaces: [wsCapture()],
				commands: [makeCmd({ startedAt: t0 })],
			}),
		).toBe(3 * HOUR);
	});
});

describe("ControllerDO reapIdle capture/save grace window", () => {
	it("extends idle TTL for a captureBase workspace with a running command and protects active saves", async () => {
		const owner = ownerClients();
		const stub = env.CONTROLLER.getByName("default");
		let clock = 1_800_000_000_000;

		await runInDurableObject(stub, async (instance) => {
			// eslint-disable-next-line @typescript-eslint/no-explicit-any
			(instance as any).ctrl.nowFn = () => clock;
		});

		const workerState = {
			workspaces: [] as Workspace[],
			commands: [] as Command[],
			released: [] as string[],
		};
		const { joined, workerCluster, beat, wsSock } = await connectWorker(
			"node-cap-ttl",
			"ubu-cap-ttl",
			workerState,
		);

		let seq = 0n;
		const reapIdle = () =>
			runInDurableObject(stub, async (instance) => {
				// eslint-disable-next-line @typescript-eslint/no-explicit-any
				await (instance as any).ctrl.reapIdle();
			});

		try {
			await owner.cluster.addProject({ name: "capttl", repos: [] });

			const capSess = await owner.sessions.startSession({
				project: "capttl",
				id: "cap-build-otter",
				agent: "macbook",
			});
			const plainSess = await owner.sessions.startSession({
				project: "capttl",
				id: "plain-build-fox",
				agent: "macbook",
			});

			const buildStart = clock;
			const capWS = create(WorkspaceSchema, {
				id: "ws-cap-ttl",
				sessionId: capSess.id,
				project: "capttl",
				agent: "macbook",
				state: WorkspaceState.ACTIVE,
				createdAt: BigInt(clock),
				lastActiveAt: BigInt(clock),
				captureBase: true,
			});
			const capCmd = create(CommandSchema, {
				id: "cmd-chromium",
				workspaceId: capWS.id,
				sessionId: capSess.id,
				kind: "build",
				state: CommandState.RUNNING,
				queuedAt: BigInt(buildStart),
				startedAt: BigInt(buildStart),
			});
			const plainWS = create(WorkspaceSchema, {
				id: "ws-plain-ttl",
				sessionId: plainSess.id,
				project: "capttl",
				agent: "macbook",
				state: WorkspaceState.ACTIVE,
				createdAt: BigInt(clock),
				lastActiveAt: BigInt(clock),
				captureBase: false,
			});
			const plainCmd = create(CommandSchema, {
				id: "cmd-plain",
				workspaceId: plainWS.id,
				sessionId: plainSess.id,
				kind: "build",
				state: CommandState.RUNNING,
				queuedAt: BigInt(buildStart),
				startedAt: BigInt(buildStart),
			});
			workerState.workspaces.push(capWS, plainWS);
			workerState.commands.push(capCmd, plainCmd);

			await workerCluster.pushEvents(
				create(PushEventsRequestSchema, {
					clusterId: joined.clusterId,
					events: [
						create(EventSchema, {
							seq: ++seq,
							at: BigInt(clock),
							change: {
								case: "workspace",
								value: create(WorkspaceChangeSchema, { what: "ready", workspace: capWS }),
							},
						}),
						create(EventSchema, {
							seq: ++seq,
							at: BigInt(clock),
							change: {
								case: "command",
								value: create(CommandChangeSchema, { what: "admitted", command: capCmd }),
							},
						}),
						create(EventSchema, {
							seq: ++seq,
							at: BigInt(clock),
							change: {
								case: "workspace",
								value: create(WorkspaceChangeSchema, { what: "ready", workspace: plainWS }),
							},
						}),
						create(EventSchema, {
							seq: ++seq,
							at: BigInt(clock),
							change: {
								case: "command",
								value: create(CommandChangeSchema, { what: "admitted", command: plainCmd }),
							},
						}),
					],
				}),
			);

			// Advance 1h12m while both sessions are kept alive (simulating MCP keepAlive before restart).
			clock += 72 * MIN;
			await beat();
			await runInDurableObject(stub, async (instance) => {
				// eslint-disable-next-line @typescript-eslint/no-explicit-any
				const store = (instance as any).store;
				store.sessions.touch(capSess.id, clock);
				store.sessions.touch(plainSess.id, clock);
			});

			// GetSession reports the extended idle timeout (1h + 1h12m = 2h12m = 7920s) for capSess,
			// and standard 1h (3600s) for plainSess.
			const capStatus = await owner.sessions.getSession({ id: capSess.id });
			expect(capStatus.idleTimeoutSeconds).toBe(BigInt(Math.round((132 * MIN) / 1000)));
			const plainStatus = await owner.sessions.getSession({ id: plainSess.id });
			expect(plainStatus.idleTimeoutSeconds).toBe(BigInt(SESSION_IDLE_MS / 1000));

			// Advance 1h05m idle: plainSess is abandoned, but capSess survives!
			clock += 65 * MIN;
			await beat();
			await reapIdle();

			const plainAfter1h = await owner.sessions.getSession({ id: plainSess.id });
			expect(plainAfter1h.session?.endedAt).toBeDefined();
			expect(workerState.released).toContain(plainWS.id);
			const capAfter1h = await owner.sessions.getSession({ id: capSess.id });
			expect(capAfter1h.session?.endedAt).toBeUndefined();

			// Advance to 2h10m idle (still under 2h12m extended TTL): capSess STILL survives!
			clock += 65 * MIN;
			await beat();
			await reapIdle();
			const capAfter2h10 = await owner.sessions.getSession({ id: capSess.id });
			expect(capAfter2h10.session?.endedAt).toBeUndefined();

			// Even past 2h12m idle, if an explicit workspace save/capture RPC is in flight,
			// reapIdle must NOT abandon the session.
			clock += 5 * MIN; // now 2h15m idle (> 2h12m)
			await beat();
			await runInDurableObject(stub, async (instance) => {
				// eslint-disable-next-line @typescript-eslint/no-explicit-any
				const ctrl = (instance as any).ctrl;
				const endSave = ctrl.beginWorkspaceSave(capWS.id);
				try {
					await ctrl.reapIdle();
				} finally {
					endSave();
				}
			});
			const capDuringSave = await owner.sessions.getSession({ id: capSess.id });
			expect(capDuringSave.session?.endedAt).toBeUndefined();

			// Once the save finishes (and still past the 2h12m extended window), reapIdle can abandon it.
			await reapIdle();
			const capAfterWindow = await owner.sessions.getSession({ id: capSess.id });
			expect(capAfterWindow.session?.endedAt).toBeDefined();
			expect(capAfterWindow.session?.endReason).toContain("2h12m0s");
			expect(workerState.released).toContain(capWS.id);
		} finally {
			wsSock.close(1000, "test done");
			await runInDurableObject(stub, async (instance) => {
				// eslint-disable-next-line @typescript-eslint/no-explicit-any
				(instance as any).ctrl.nowFn = () => Date.now();
			});
		}
	});

	it("reverts to standard 1h idle TTL once the capturing command is paused", async () => {
		const owner = ownerClients();
		const stub = env.CONTROLLER.getByName("default");
		let clock = 1_800_100_000_000;

		await runInDurableObject(stub, async (instance) => {
			// eslint-disable-next-line @typescript-eslint/no-explicit-any
			(instance as any).ctrl.nowFn = () => clock;
		});

		const workerState = {
			workspaces: [] as Workspace[],
			commands: [] as Command[],
			released: [] as string[],
		};
		const { joined, workerCluster, beat, wsSock } = await connectWorker(
			"node-cap-done",
			"ubu-cap-done",
			workerState,
		);

		let seq = 0n;
		try {
			await owner.cluster.addProject({ name: "capdone", repos: [] });
			const sess = await owner.sessions.startSession({
				project: "capdone",
				id: "cap-paused-elk",
				agent: "macbook",
			});

			const ws = create(WorkspaceSchema, {
				id: "ws-cap-paused",
				sessionId: sess.id,
				project: "capdone",
				agent: "macbook",
				state: WorkspaceState.ACTIVE,
				createdAt: BigInt(clock),
				lastActiveAt: BigInt(clock),
				captureBase: true,
			});
			const cmd = create(CommandSchema, {
				id: "cmd-paused",
				workspaceId: ws.id,
				sessionId: sess.id,
				kind: "build",
				state: CommandState.PAUSED,
				queuedAt: BigInt(clock),
				startedAt: BigInt(clock),
			});
			workerState.workspaces.push(ws);
			workerState.commands.push(cmd);

			await workerCluster.pushEvents(
				create(PushEventsRequestSchema, {
					clusterId: joined.clusterId,
					events: [
						create(EventSchema, {
							seq: ++seq,
							at: BigInt(clock),
							change: {
								case: "workspace",
								value: create(WorkspaceChangeSchema, { what: "ready", workspace: ws }),
							},
						}),
						create(EventSchema, {
							seq: ++seq,
							at: BigInt(clock),
							change: {
								case: "command",
								value: create(CommandChangeSchema, { what: "paused", command: cmd }),
							},
						}),
					],
				}),
			);

			clock += 65 * MIN;
			await beat();
			await runInDurableObject(stub, async (instance) => {
				// eslint-disable-next-line @typescript-eslint/no-explicit-any
				await (instance as any).ctrl.reapIdle();
			});

			const after = await owner.sessions.getSession({ id: sess.id });
			expect(after.session?.endedAt).toBeDefined();
			expect(after.session?.endReason).toContain("1h0m0s");
		} finally {
			wsSock.close(1000, "test done");
			await runInDurableObject(stub, async (instance) => {
				// eslint-disable-next-line @typescript-eslint/no-explicit-any
				(instance as any).ctrl.nowFn = () => Date.now();
			});
		}
	});
});
