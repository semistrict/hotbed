import { sandboxRoute } from "../src/sandbox-route.ts";
import { env, runInDurableObject, SELF } from "cloudflare:test";
import { create, fromBinary, toBinary } from "@bufbuild/protobuf";
import { createClient, type Interceptor } from "@connectrpc/connect";
import { createFetchClient } from "@connectrpc/connect/protocol";
import { createTransport } from "@connectrpc/connect/protocol-connect";
import { describe, expect, it } from "vite-plus/test";
import type { ControllerEnv } from "../src/controller-do.ts";
import {
	ClusterService,
	SandboxControlSchema,
	SandboxReplySchema,
	CreateWorkspaceRequestSchema,
	HeartbeatRequestSchema,
	ResourcesSchema,
	SessionService,
	SyncHeaderSchema,
	SyncRequestSchema,
	SyncResponseSchema,
	WorkspaceSchema,
	WorkspaceService,
	WorkspaceState,
} from "../src/gen/hotbed/v1/hotbed_pb.ts";
import { QuestionBridgeHub, QUESTION_BRIDGE_TAG } from "../src/question-bridge.ts";
import {
	encodeTunnelFrame,
	readTunnelFrames,
	TUNNEL_FRAME_ERROR,
	TUNNEL_FRAME_HEADERS,
	TUNNEL_FRAME_MSG,
	TunnelFrameDecoder,
	WorkerTunnelHub,
	type TunnelDownMessage,
	type TunnelUpMessage,
} from "../src/tunnel.ts";
import {
	INTERNAL_TUNNEL_AUTHORIZED_HEADER,
	INTERNAL_TUNNEL_HOST_HEADER,
	INTERNAL_TUNNEL_NODE_ID_HEADER,
	workerTunnelDoName,
} from "../src/worker-tunnel-do.ts";

const OWNER_TOKEN = "test-owner-secret";
const JOIN_TOKEN = "test-join-secret";

function encodeBase64(bytes: Uint8Array): string {
	let bin = "";
	for (let i = 0; i < bytes.length; i++) bin += String.fromCharCode(bytes[i]!);
	return btoa(bin);
}

function decodeBase64(b64: string): Uint8Array {
	if (!b64) return new Uint8Array(0);
	const bin = atob(b64);
	const out = new Uint8Array(bin.length);
	for (let i = 0; i < bin.length; i++) out[i] = bin.charCodeAt(i);
	return out;
}

function closeSocket(ws?: WebSocket): Promise<void> {
	if (!ws || ws.readyState === WebSocket.CLOSED) return Promise.resolve();
	return new Promise((resolve) => {
		const timer = setTimeout(resolve, 250);
		ws.addEventListener(
			"close",
			() => {
				clearTimeout(timer);
				resolve();
			},
			{ once: true },
		);
		ws.close(1000, "test done");
	});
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
		workspaces: createClient(WorkspaceService, transport),
	};
}

async function joinAndConnectWorker(
	hostname: string,
	onFrame: (msg: TunnelDownMessage, send: (up: TunnelUpMessage) => void) => void,
	sandbox = false,
) {
	const nodeId = `node-${hostname}`;
	const joinClient = createClient(
		ClusterService,
		makeTransport(JOIN_TOKEN, { "X-Hotbed-Node-Id": nodeId, "X-Hotbed-Host": hostname }),
	);
	const joined = await joinClient.join({});
	const workerCluster = createClient(ClusterService, makeTransport(joined.workerToken));
	await workerCluster.heartbeat(
		create(HeartbeatRequestSchema, {
			clusterId: joined.clusterId,
			...(sandbox ? { cladefsIncarnation: 12n, diskRoomBytes: 32n << 30n } : {}),
			resources: create(ResourcesSchema, {
				arch: "amd64",
				os: "linux",
				cpus: 8,
				memoryBytes: 16n * 1024n * 1024n * 1024n,
				runtimes: ["vm"],
				capabilities: sandbox ? ["http-proxy", "move", "sandbox-v1:test"] : ["http-proxy"],
			}),
		}),
	);

	const connect = async () => {
		const res = await SELF.fetch("https://controller.test/ws/worker", {
			headers: {
				Upgrade: "websocket",
				Authorization: `Bearer ${joined.workerToken}`,
				"X-Hotbed-Node-Id": nodeId,
				"X-Hotbed-Host": hostname,
			},
		});
		expect(res.status).toBe(101);
		const ws = res.webSocket!;
		ws.accept();
		const send = (up: TunnelUpMessage) => ws.send(JSON.stringify(up));
		ws.addEventListener("message", (ev) => {
			if (typeof ev.data !== "string" || ev.data === "ping" || ev.data === "pong") return;
			onFrame(JSON.parse(ev.data) as TunnelDownMessage, send);
		});
		return ws;
	};

	const ws = await connect();
	return { clusterId: joined.clusterId, nodeId, token: joined.workerToken, ws, connect };
}

describe("WorkerTunnelDO per-worker isolation, routing, and security", () => {
	it("terminates /ws/worker, /proxy/*, /ws/pipe, and client-stream Sync on WorkerTunnelDO rather than ControllerDO", async () => {
		const testEnv = env as unknown as ControllerEnv;
		const clients = ownerClients();
		const project = `tunnel-iso-${Date.now()}`;
		await clients.cluster.addProject({ name: project, repos: [] });

		const syncPayloads: string[] = [];
		const w1 = await joinAndConnectWorker(`w-iso-${Date.now()}`, (msg, send) => {
			if (msg.type === "rpc_req") {
				if (msg.procedure === "/hotbed.v1.WorkspaceService/CreateWorkspace") {
					const req = fromBinary(CreateWorkspaceRequestSchema, decodeBase64(msg.body));
					const ws = create(WorkspaceSchema, {
						id: req.id,
						project,
						nodeId: w1.nodeId,
						sessionId: req.sessionId,
						runtime: "vm",
						state: WorkspaceState.IDLE,
					});
					send({
						type: "rpc_msg",
						id: msg.id,
						body: encodeBase64(toBinary(WorkspaceSchema, ws)),
					});
					return;
				}
				if (msg.procedure === "/hotbed.v1.WorkspaceService/Sync" && msg.clientStream) {
					syncPayloads.push(`start:${msg.id}`);
					return;
				}
			}
			if (msg.type === "rpc_send") {
				const part = fromBinary(SyncRequestSchema, decodeBase64(msg.body));
				if (part.msg.case === "header") {
					syncPayloads.push(`header:${part.msg.value.workspaceId}`);
				} else if (part.msg.case === "chunk") {
					syncPayloads.push(`chunk:${new TextDecoder().decode(part.msg.value)}`);
				}
				return;
			}
			if (msg.type === "rpc_close_send") {
				send({
					type: "rpc_msg",
					id: msg.id,
					body: encodeBase64(toBinary(SyncResponseSchema, create(SyncResponseSchema, {}))),
				});
				return;
			}
			if (msg.type === "http_req") {
				send({
					type: "http_res",
					id: msg.id,
					status: 200,
					headerPairs: [["Content-Type", "text/plain"]],
					body: encodeBase64(new TextEncoder().encode(`ok:${msg.path}`)),
					done: true,
				});
				return;
			}
			if (msg.type === "ws_open") {
				send({ type: "ws_opened", id: msg.id });
				return;
			}
			if (msg.type === "ws_msg") {
				send({ type: "ws_msg", id: msg.id, binary: msg.binary, body: `tty:${msg.body}` });
				return;
			}
			if (msg.type === "pipe_open") {
				send({ type: "pipe_opened", id: msg.id });
				return;
			}
			if (msg.type === "pipe_data") {
				send({ type: "pipe_data", id: msg.id, body: msg.body });
			}
		});

		let w1Replacement: WebSocket | undefined;
		try {
			const ctrlStub = testEnv.CONTROLLER.getByName("default");
			const tunnelStub = testEnv.WORKER_TUNNEL.getByName(
				workerTunnelDoName(w1.clusterId, w1.nodeId),
			);

			// Worker WebSocket lives on WorkerTunnelDO, NOT ControllerDO.
			const ctrlSockets = await runInDurableObject(
				ctrlStub,
				(_inst, state) => state.getWebSockets().length,
			);
			const tunnelSockets = await runInDurableObject(
				tunnelStub,
				(_inst, state) => state.getWebSockets().length,
			);
			expect(ctrlSockets).toBe(0);
			expect(tunnelSockets).toBe(1);
			expect((await ctrlStub.getHealth()).connectedWorkers).toBe(1);

			// ControllerDO rejects /ws/worker directly (405) and WorkerTunnelDO fails closed without internal auth (403).
			const directCtrlWs = await ctrlStub.fetch(
				new Request("https://controller.test/ws/worker", { headers: { Upgrade: "websocket" } }),
			);
			expect(directCtrlWs.status).toBe(405);

			const directTunnelWs = await tunnelStub.fetch(
				new Request("https://controller.test/ws/worker", { headers: { Upgrade: "websocket" } }),
			);
			expect(directTunnelWs.status).toBe(403);

			const directTunnelHttp = await tunnelStub.handleProxyHttpRequest(
				new Request("https://controller.test/proxy/ws1/3773/ping"),
			);
			expect(directTunnelHttp.status).toBe(403);

			// Forged internal headers from an external caller are stripped at the edge.
			const forged = await SELF.fetch("https://controller.test/proxy/missing/3773/ping", {
				headers: {
					[INTERNAL_TUNNEL_AUTHORIZED_HEADER]: "1",
					[INTERNAL_TUNNEL_NODE_ID_HEADER]: w1.nodeId,
					[INTERNAL_TUNNEL_HOST_HEADER]: "forged",
				},
			});
			expect(forged.status).toBe(403);

			// Create workspace, run client-streaming Sync, HTTP proxy, WebSocket proxy, and /ws/pipe.
			const sess = await clients.sessions.startSession({ project, agent: "dockyard" });
			const ws = await clients.workspaces.createWorkspace({
				sessionId: sess.id,
				placement: { runtime: "vm", arch: "amd64" },
			});

			async function* syncStream() {
				yield create(SyncRequestSchema, {
					msg: {
						case: "header",
						value: create(SyncHeaderSchema, { workspaceId: ws.id }),
					},
				});
				yield create(SyncRequestSchema, {
					msg: {
						case: "chunk",
						value: new TextEncoder().encode("chunk-1"),
					},
				});
			}
			await clients.workspaces.sync(syncStream());
			expect(syncPayloads).toContain(`header:${ws.id}`);
			expect(syncPayloads).toContain("chunk:chunk-1");

			// HTTP proxy
			const httpRes = await SELF.fetch(`https://controller.test/proxy/${ws.id}/3773/hello`, {
				headers: { Authorization: `Bearer ${OWNER_TOKEN}` },
			});
			expect(httpRes.status).toBe(200);
			expect(await httpRes.text()).toBe("ok:/hello");

			// WebSocket proxy
			const wsRes = await SELF.fetch(`https://controller.test/proxy/${ws.id}/3773/ws`, {
				headers: { Upgrade: "websocket", Authorization: `Bearer ${OWNER_TOKEN}` },
			});
			expect(wsRes.status).toBe(101);
			const clientWs = wsRes.webSocket!;
			clientWs.accept();
			const wsReply = new Promise<string>((resolve) => {
				clientWs.addEventListener("message", (ev) => resolve(String(ev.data)), { once: true });
			});
			clientWs.send("ls -la");
			expect(await wsReply).toBe("tty:ls -la");
			await closeSocket(clientWs);

			// /ws/pipe relay
			const pipeRes = await SELF.fetch(
				`https://controller.test/ws/pipe?workspace=${ws.id}&kind=port&port=3773`,
				{ headers: { Upgrade: "websocket", Authorization: `Bearer ${OWNER_TOKEN}` } },
			);
			expect(pipeRes.status).toBe(101);
			const pipeWs = pipeRes.webSocket!;
			const openedMsg = new Promise<string>((resolve) => {
				pipeWs.addEventListener("message", (ev) => resolve(String(ev.data)), { once: true });
			});
			pipeWs.accept();
			expect(JSON.parse(await openedMsg)).toEqual({ type: "opened" });
			const pipeEcho = new Promise<Uint8Array>((resolve) => {
				pipeWs.addEventListener(
					"message",
					(ev) => {
						if (typeof ev.data === "string") {
							resolve(new TextEncoder().encode(ev.data));
						} else if (ev.data instanceof Blob) {
							void ev.data.arrayBuffer().then((ab) => resolve(new Uint8Array(ab)));
						} else if (ArrayBuffer.isView(ev.data)) {
							resolve(new Uint8Array(ev.data.buffer, ev.data.byteOffset, ev.data.byteLength));
						} else {
							resolve(new Uint8Array(ev.data as ArrayBuffer));
						}
					},
					{ once: true },
				);
			});
			pipeWs.send(new TextEncoder().encode("pipe-bytes"));
			expect(new TextDecoder().decode(await pipeEcho)).toBe("pipe-bytes");
			await closeSocket(pipeWs);

			// Superseding the worker socket must fence the old socket's close so connectedWorkers stays 1.
			const oldClosed = new Promise<number>((resolve) => {
				w1.ws.addEventListener("close", (ev) => resolve(ev.code), { once: true });
			});
			w1Replacement = await w1.connect();
			expect(await oldClosed).toBe(1012);
			expect((await ctrlStub.getHealth()).connectedWorkers).toBe(1);

			// Proxy still works over replacement socket without ControllerDO losing presence.
			const httpRes2 = await SELF.fetch(`https://controller.test/proxy/${ws.id}/3773/after-swap`, {
				headers: { Authorization: `Bearer ${OWNER_TOKEN}` },
			});
			expect(httpRes2.status).toBe(200);
			expect(await httpRes2.text()).toBe("ok:/after-swap");
		} finally {
			await Promise.all([closeSocket(w1.ws), closeSocket(w1Replacement)]);
		}
	});
});

describe("ControllerDO CPU bottleneck regression tests", () => {
	it("QuestionBridgeHub.isBridgeSocket returns false via tags without calling deserializeAttachment", () => {
		let deserialized = 0;
		const fakeCtx = {
			getTags: (ws: WebSocket) => (ws as unknown as { tags: string[] }).tags,
		} as unknown as DurableObjectState;
		const hub = new QuestionBridgeHub(fakeCtx);

		const workerWs = {
			tags: ["node-ubu1", "host:ubu1"],
			deserializeAttachment: () => {
				deserialized++;
				return { nodeId: "node-ubu1" };
			},
		} as unknown as WebSocket;

		const bridgeWs = {
			tags: [QUESTION_BRIDGE_TAG],
			deserializeAttachment: () => {
				deserialized++;
				return { kind: "question-bridge" };
			},
		} as unknown as WebSocket;

		expect(hub.isBridgeSocket(workerWs)).toBe(false);
		expect(hub.isBridgeSocket(bridgeWs)).toBe(true);
		expect(deserialized).toBe(0);
	});

	it("WorkerTunnelHub.callClientStreamRaw fails promptly when socket closes without webSocketClose", async () => {
		let readyState: number = WebSocket.OPEN;
		let sentFrames = 0;
		const fakeWs = {
			get readyState() {
				return readyState;
			},
			send() {
				sentFrames++;
			},
			deserializeAttachment() {
				return { nodeId: "node-ubu2", hostname: "ubu2", connectedAt: 1, connId: "c1" };
			},
		} as unknown as WebSocket;
		const fakeCtx = {
			setWebSocketAutoResponse() {},
			getWebSockets() {
				return [fakeWs];
			},
		} as unknown as DurableObjectState;

		const hub = new WorkerTunnelHub(fakeCtx);
		hub.socketLivenessPollMs = 20;

		let streamCanceled = false;
		const stream = new ReadableStream<Uint8Array>({
			start(controller) {
				controller.enqueue(encodeTunnelFrame(TUNNEL_FRAME_MSG, new Uint8Array([1, 2, 3])));
				// Keep the stream open without closing to verify cancellation on socket death too.
			},
			cancel() {
				streamCanceled = true;
			},
		});

		const callPromise = hub.callClientStreamRaw({
			nodeId: "node-ubu2",
			host: "ubu2",
			procedure: "/hotbed.v1.WorkspaceService/Sync",
			stream,
			timeoutMs: 15 * 60_000,
		});

		// Simulate Cloudflare tearing down the socket on a draining isolate without
		// delivering webSocketClose.
		setTimeout(() => {
			readyState = WebSocket.CLOSED;
		}, 30);

		const start = Date.now();
		await expect(callPromise).rejects.toThrow(/ubu2 disconnected/);
		const elapsedMs = Date.now() - start;
		expect(elapsedMs).toBeLessThan(2_000);
		expect(sentFrames).toBeGreaterThanOrEqual(2); // rpc_req + rpc_send
		expect(streamCanceled).toBe(true);
	});

	it("fails fast when socket leaves getWebSockets() even if readyState remains OPEN (#19082)", async () => {
		let activeSockets: WebSocket[] = [];
		const fakeWs = {
			get readyState() {
				return WebSocket.OPEN;
			},
			send() {},
			deserializeAttachment() {
				return { nodeId: "node-ubu1", hostname: "ubu1", connectedAt: 1, connId: "c1" };
			},
		} as unknown as WebSocket;
		activeSockets = [fakeWs];
		const fakeCtx = {
			setWebSocketAutoResponse() {},
			getWebSockets() {
				return activeSockets;
			},
		} as unknown as DurableObjectState;

		const hub = new WorkerTunnelHub(fakeCtx);
		hub.socketLivenessPollMs = 15;

		const stream = new ReadableStream<Uint8Array>({
			start(controller) {
				controller.enqueue(encodeTunnelFrame(TUNNEL_FRAME_MSG, new Uint8Array([1, 2, 3])));
				controller.close();
			},
		});
		const callPromise = hub.callClientStreamRaw({
			nodeId: "node-ubu1",
			host: "ubu1",
			procedure: "/hotbed.v1.WorkspaceService/Sync",
			stream,
			timeoutMs: 15 * 60_000,
		});

		setTimeout(() => {
			activeSockets = [];
		}, 25);

		const start = Date.now();
		await expect(callPromise).rejects.toThrow(/ubu1 disconnected/);
		expect(Date.now() - start).toBeLessThan(2_000);
	});

	it("detects blackholed draining sockets via tunnel_ping/tunnel_pong while keeping slow live Sync alive (#19082)", async () => {
		// 1. Dead/blackholed socket where readyState stays OPEN, getWebSockets keeps the socket,
		// and ws.send() does not throw (draining DO isolate across deploy): tunnel_ping gets no
		// tunnel_pong, so Sync fails fast instead of waiting 15 minutes.
		const sentPings: string[] = [];
		const blackholeWs = {
			get readyState() {
				return WebSocket.OPEN;
			},
			send(data: string) {
				try {
					const parsed = JSON.parse(data) as TunnelDownMessage;
					if (parsed.type === "tunnel_ping") sentPings.push(parsed.id);
				} catch {
					// ignore
				}
			},
			deserializeAttachment() {
				return {
					nodeId: "node-ubu1",
					hostname: "ubu1",
					connectedAt: 1,
					connId: "c1",
					tunnelPing: true,
				};
			},
		} as unknown as WebSocket;
		const blackholeCtx = {
			setWebSocketAutoResponse() {},
			getWebSockets() {
				return [blackholeWs];
			},
		} as unknown as DurableObjectState;
		const deadHub = new WorkerTunnelHub(blackholeCtx);
		deadHub.socketLivenessPollMs = 15;
		deadHub.socketLivenessPingAfterMs = 20;
		deadHub.socketLivenessPongTimeoutMs = 40;

		const deadStream = new ReadableStream<Uint8Array>({
			start(controller) {
				controller.enqueue(encodeTunnelFrame(TUNNEL_FRAME_MSG, new Uint8Array([1])));
				controller.close();
			},
		});
		const startDead = Date.now();
		await expect(
			deadHub.callClientStreamRaw({
				nodeId: "node-ubu1",
				host: "ubu1",
				procedure: "/hotbed.v1.WorkspaceService/Sync",
				stream: deadStream,
				timeoutMs: 15 * 60_000,
			}),
		).rejects.toThrow(/ubu1 tunnel unresponsive/);
		expect(Date.now() - startDead).toBeLessThan(2_000);
		expect(sentPings.length).toBeGreaterThanOrEqual(1);

		// 2. Live slow Sync that answers tunnel_ping with tunnel_pong survives past pingAfter+pongTimeout.
		let liveHub!: WorkerTunnelHub;
		let rpcId = "";
		let pongs = 0;
		const liveWs = {
			get readyState() {
				return WebSocket.OPEN;
			},
			send(data: string) {
				const parsed = JSON.parse(data) as TunnelDownMessage;
				if (parsed.type === "rpc_req") rpcId = parsed.id;
				if (parsed.type === "tunnel_ping") {
					pongs++;
					liveHub.handleMessage(
						liveWs,
						JSON.stringify({ type: "tunnel_pong", id: parsed.id } satisfies TunnelUpMessage),
					);
				}
			},
			deserializeAttachment() {
				return {
					nodeId: "node-ubu1",
					hostname: "ubu1",
					connectedAt: 1,
					connId: "c2",
					tunnelPing: true,
				};
			},
		} as unknown as WebSocket;
		liveHub = new WorkerTunnelHub({
			setWebSocketAutoResponse() {},
			getWebSockets() {
				return [liveWs];
			},
		} as unknown as DurableObjectState);
		liveHub.socketLivenessPollMs = 15;
		liveHub.socketLivenessPingAfterMs = 20;
		liveHub.socketLivenessPongTimeoutMs = 40;

		const liveStream = new ReadableStream<Uint8Array>({
			start(controller) {
				controller.enqueue(encodeTunnelFrame(TUNNEL_FRAME_MSG, new Uint8Array([9])));
				controller.close();
			},
		});
		const liveCall = liveHub.callClientStreamRaw({
			nodeId: "node-ubu1",
			host: "ubu1",
			procedure: "/hotbed.v1.WorkspaceService/Sync",
			stream: liveStream,
			timeoutMs: 15 * 60_000,
		});
		// Wait longer than pingAfter + pongTimeout before sending the RPC reply.
		await new Promise((r) => setTimeout(r, 120));
		liveHub.handleMessage(
			liveWs,
			JSON.stringify({
				type: "rpc_msg",
				id: rpcId,
				body: encodeBase64(new Uint8Array([42])),
			} satisfies TunnelUpMessage),
		);
		const body = await liveCall;
		expect(Array.from(body)).toEqual([42]);
		expect(pongs).toBeGreaterThanOrEqual(2);
	});
});

describe("TunnelFrameDecoder, ByteChunkQueue, and malformed base64 resilience", () => {
	it("decodes frames split across arbitrary 1-byte and multi-chunk boundaries, empty payloads, and coalesced buffers", () => {
		const f1 = encodeTunnelFrame(TUNNEL_FRAME_HEADERS, new TextEncoder().encode('{"x":"1"}'));
		const f2 = encodeTunnelFrame(TUNNEL_FRAME_MSG, new Uint8Array(0));
		const bigPayload = new Uint8Array(5000);
		for (let i = 0; i < bigPayload.length; i++) bigPayload[i] = i & 0xff;
		const f3 = encodeTunnelFrame(TUNNEL_FRAME_MSG, bigPayload);
		const f4 = encodeTunnelFrame(TUNNEL_FRAME_ERROR, new TextEncoder().encode("err"));

		// Combine all frames, then feed 1 byte at a time so every header/payload boundary is split.
		const combined = new Uint8Array(f1.length + f2.length + f3.length + f4.length);
		let off = 0;
		for (const f of [f1, f2, f3, f4]) {
			combined.set(f, off);
			off += f.length;
		}

		const dec = new TunnelFrameDecoder();
		const got: Array<{ tag: number; payload: Uint8Array }> = [];
		for (let i = 0; i < combined.length; i++) {
			dec.push(combined.subarray(i, i + 1));
			let frame = dec.nextFrame();
			while (frame !== null) {
				got.push(frame);
				frame = dec.nextFrame();
			}
		}
		expect(dec.pendingBytes).toBe(0);
		expect(got.map((g) => g.tag)).toEqual([
			TUNNEL_FRAME_HEADERS,
			TUNNEL_FRAME_MSG,
			TUNNEL_FRAME_MSG,
			TUNNEL_FRAME_ERROR,
		]);
		expect(new TextDecoder().decode(got[0]!.payload)).toBe('{"x":"1"}');
		expect(got[1]!.payload.byteLength).toBe(0);
		expect(got[2]!.payload).toEqual(bigPayload);
		expect(new TextDecoder().decode(got[3]!.payload)).toBe("err");

		// Single-chunk large frame uses zero-copy subarray; tiny frames inside a large (>4 KiB)
		// coalesced chunk are detached so they don't pin the backing ArrayBuffer.
		const dec2 = new TunnelFrameDecoder();
		dec2.push(f3);
		const single = dec2.nextFrame()!;
		expect(single.payload.buffer).toBe(f3.buffer);
		expect(single.payload).toEqual(bigPayload);

		const small = encodeTunnelFrame(TUNNEL_FRAME_MSG, new Uint8Array([7, 8, 9]));
		const coalesced = new Uint8Array(small.length + f3.length);
		coalesced.set(small, 0);
		coalesced.set(f3, small.length);
		dec2.push(coalesced);
		const first = dec2.nextFrame()!;
		const second = dec2.nextFrame()!;
		expect(Array.from(first.payload)).toEqual([7, 8, 9]);
		expect(first.payload.buffer).not.toBe(coalesced.buffer);
		expect(second.payload.buffer).toBe(coalesced.buffer);
		expect(second.payload).toEqual(bigPayload);
	});

	it("readTunnelFrames decodes fragmented multi-chunk streams cleanly", async () => {
		const frames = Array.from({ length: 80 }, (_, i) =>
			encodeTunnelFrame(TUNNEL_FRAME_MSG, new Uint8Array([i, (i * 3) & 0xff])),
		);
		const total = frames.reduce((s, f) => s + f.length, 0);
		const all = new Uint8Array(total);
		let off = 0;
		for (const f of frames) {
			all.set(f, off);
			off += f.length;
		}
		const stream = new ReadableStream<Uint8Array>({
			start(controller) {
				// Slice into odd 13-byte chunks so frames span boundaries repeatedly.
				for (let i = 0; i < all.length; i += 13) {
					controller.enqueue(all.subarray(i, Math.min(i + 13, all.length)));
				}
				controller.close();
			},
		});
		const out: number[][] = [];
		for await (const f of readTunnelFrames(stream)) {
			expect(f.tag).toBe(TUNNEL_FRAME_MSG);
			out.push(Array.from(f.payload));
		}
		expect(out.length).toBe(80);
		for (let i = 0; i < 80; i++) {
			expect(out[i]).toEqual([i, (i * 3) & 0xff]);
		}
	});

	it("drains >100 buffered server-stream frames in FIFO order and handles invalid base64 pipe_data safely", async () => {
		let rpcId = "";
		let pipeId = "";
		const fakeWs = {
			get readyState() {
				return WebSocket.OPEN;
			},
			send(data: string) {
				const parsed = JSON.parse(data) as TunnelDownMessage;
				if (parsed.type === "rpc_req") rpcId = parsed.id;
				if (parsed.type === "pipe_open") pipeId = parsed.id;
			},
			deserializeAttachment() {
				return { nodeId: "node-q", hostname: "qhost", connectedAt: 1, connId: "c1" };
			},
		} as unknown as WebSocket;
		const hub = new WorkerTunnelHub({
			setWebSocketAutoResponse() {},
			getWebSockets() {
				return [fakeWs];
			},
		} as unknown as DurableObjectState);

		const stream = await hub.openServerStreamRaw({
			nodeId: "node-q",
			host: "qhost",
			procedure: "/hotbed.v1.WorkspaceService/DownloadFiles",
			body: new Uint8Array(0),
		});
		const count = 150;
		for (let i = 0; i < count; i++) {
			hub.handleMessage(
				fakeWs,
				JSON.stringify({
					type: "rpc_msg",
					id: rpcId,
					body: encodeBase64(new Uint8Array([i & 0xff, (i >> 8) & 0xff])),
				} satisfies TunnelUpMessage),
			);
		}
		hub.handleMessage(
			fakeWs,
			JSON.stringify({ type: "rpc_end", id: rpcId } satisfies TunnelUpMessage),
		);

		const received: number[] = [];
		for await (const frame of readTunnelFrames(stream)) {
			expect(frame.tag).toBe(TUNNEL_FRAME_MSG);
			received.push(frame.payload[0]! | (frame.payload[1]! << 8));
		}
		expect(received).toEqual(Array.from({ length: count }, (_, i) => i));

		// Malformed base64 in pipe_data closes the pipe cleanly instead of throwing out of handleMessage.
		let closedReason = "";
		await hub.openPipe("node-q", "qhost", "ssh", "ws-1", 0, {
			onOpened() {},
			onData() {},
			onClose(msg) {
				closedReason = msg;
			},
		});
		expect(() =>
			hub.handleMessage(
				fakeWs,
				JSON.stringify({
					type: "pipe_data",
					id: pipeId,
					body: "!!!not-valid-base64!!!",
				} satisfies TunnelUpMessage),
			),
		).not.toThrow();
		expect(closedReason).toContain("invalid base64");
	});

	it("ControllerDO.cancelHttpRequest aborts an in-flight client-stream Sync and sends rpc_cancel to the worker", async () => {
		const testEnv = env as unknown as ControllerEnv;
		const clients = ownerClients();
		const project = `cancel-sync-${Date.now()}`;
		await clients.cluster.addProject({ name: project, repos: [] });

		let resolveSawReq!: () => void;
		let resolveSawCancel!: () => void;
		const sawReq = new Promise<void>((resolve) => {
			resolveSawReq = resolve;
		});
		const sawCancel = new Promise<void>((resolve) => {
			resolveSawCancel = resolve;
		});
		let cancelledId = "";
		let syncRpcId = "";

		const w1 = await joinAndConnectWorker(`cancel-sync-${Date.now()}`, (msg, send) => {
			if (msg.type === "rpc_req") {
				if (msg.procedure === "/hotbed.v1.WorkspaceService/CreateWorkspace") {
					const req = fromBinary(CreateWorkspaceRequestSchema, decodeBase64(msg.body));
					const ws = create(WorkspaceSchema, {
						id: req.id,
						project,
						nodeId: w1.nodeId,
						sessionId: req.sessionId,
						runtime: "vm",
						state: WorkspaceState.IDLE,
					});
					send({
						type: "rpc_msg",
						id: msg.id,
						body: encodeBase64(toBinary(WorkspaceSchema, ws)),
					});
					send({ type: "rpc_end", id: msg.id });
				} else if (msg.procedure === "/hotbed.v1.WorkspaceService/Sync") {
					// Hold the Sync RPC open on the worker until rpc_cancel arrives.
					syncRpcId = msg.id;
					resolveSawReq();
				}
			} else if (msg.type === "rpc_cancel") {
				cancelledId = msg.id;
				resolveSawCancel();
			}
		});
		try {
			const sess = await clients.sessions.startSession({ project, agent: "dockyard" });
			const ws = await clients.workspaces.createWorkspace({
				sessionId: sess.id,
				placement: { runtime: "vm", arch: "amd64" },
			});

			const headerBytes = toBinary(
				SyncRequestSchema,
				create(SyncRequestSchema, {
					msg: {
						case: "header",
						value: create(SyncHeaderSchema, { workspaceId: ws.id, repo: "app", tree: "t1" }),
					},
				}),
			);
			const framed = new Uint8Array(5 + headerBytes.byteLength);
			new DataView(framed.buffer).setUint32(1, headerBytes.byteLength, false);
			framed.set(headerBytes, 5);

			const ctrlStub = testEnv.CONTROLLER.getByName("default");
			const cancelId = `cancel-sync-${Date.now()}`;
			const req = new Request("https://controller.test/hotbed.v1.WorkspaceService/Sync", {
				method: "POST",
				headers: {
					Authorization: `Bearer ${OWNER_TOKEN}`,
					"Content-Type": "application/connect+proto",
					"Connect-Protocol-Version": "1",
				},
				body: framed,
			});
			const syncPromise = ctrlStub.handleHttpRequest(req, cancelId);
			await sawReq;
			expect(syncRpcId).not.toBe("");

			await ctrlStub.cancelHttpRequest(cancelId);
			await sawCancel;
			expect(cancelledId).toBe(syncRpcId);

			const res = await syncPromise;
			// Connect client-stream returns HTTP 200 with an error JSON frame or non-2xx on cancel.
			const bodyText = await res.text();
			expect(bodyText.includes("canceled") || !res.ok).toBe(true);
		} finally {
			await closeSocket(w1.ws);
		}
	});
});

it("routes sandbox control and binary upgrades through an authenticated worker tunnel without a session", async () => {
	const key = "c".repeat(64);
	const digest = Array.from(
		new Uint8Array(await crypto.subtle.digest("SHA-256", new TextEncoder().encode(key))),
		(b) => b.toString(16).padStart(2, "0"),
	).join("");
	const bindings = env as unknown as ControllerEnv;
	const testEnv = {
		...bindings,
		DEFAULT_ORG_ID: "fixture",
		SANDBOX_CLIENTS: JSON.stringify({
			[digest]: { org: "fixture", owner: "fixture", images: ["test"] },
		}),
	};
	const ops: string[] = [];
	const worker = await joinAndConnectWorker(
		"sbx-test",
		(msg, send) => {
			if (msg.type === "rpc_req" && msg.procedure === "/internal/sandbox") {
				const control = fromBinary(SandboxControlSchema, decodeBase64(msg.body));
				ops.push(control.operation);
				const reply = create(SandboxReplySchema, {
					status: control.operation === "stop" ? 204 : 200,
				});
				send({
					type: "rpc_msg",
					id: msg.id,
					body: encodeBase64(toBinary(SandboxReplySchema, reply)),
				});
			}
			if (msg.type === "ws_open") send({ type: "ws_opened", id: msg.id });
			if (msg.type === "ws_msg")
				send({ type: "ws_msg", id: msg.id, binary: msg.binary, body: msg.body });
			if (msg.type === "http_req")
				send({
					type: "http_res",
					id: msg.id,
					status: 200,
					done: true,
					body: encodeBase64(new TextEncoder().encode(msg.path)),
				});
		},
		true,
	);
	try {
		await runInDurableObject(bindings.CONTROLLER.getByName("default"), (instance) => {
			(instance as unknown as { bindOrg(org: string): void }).bindOrg("fixture");
		});
		const call = (path: string, init: RequestInit = {}) => {
			const url = new URL("https://controller.test/v1/sandboxes/" + "c".repeat(32) + "/" + path);
			const headers = new Headers(init.headers);
			headers.set("X-Sandbox-Key", key);
			return sandboxRoute(new Request(url, { ...init, headers }), url, testEnv);
		};
		expect(
			(
				await call("create", {
					method: "POST",
					body: JSON.stringify({
						image: "test",
						network: "none",
						vcpus: 1,
						memoryMiB: 1024,
						ports: [4747],
						leaseSeconds: 300,
					}),
				})
			).status,
		).toBe(200);
		expect(await (await call("ports/4747/hello?q=b")).text()).toBe("/hello?q=b");
		const upgrade = await call("ports/4747/echo", { headers: { Upgrade: "websocket" } });
		expect(upgrade.status).toBe(101);
		const ws = upgrade.webSocket!;
		ws.accept();
		const echo = new Promise<Uint8Array>((resolve) =>
			ws.addEventListener(
				"message",
				(ev) => {
					if (ev.data instanceof Blob)
						resolve(ev.data.arrayBuffer().then((b) => new Uint8Array(b)));
					else resolve(new Uint8Array(ev.data as ArrayBuffer));
				},
				{
					once: true,
				},
			),
		);
		const data = new Uint8Array([0, 255, 1]);
		ws.send(data);
		expect(await echo).toEqual(data);
		await closeSocket(ws);
		expect((await call("stop", { method: "POST" })).status).toBe(204);
		expect(ops).toEqual(["create", "stop"]);
	} finally {
		await closeSocket(worker.ws);
	}
});
