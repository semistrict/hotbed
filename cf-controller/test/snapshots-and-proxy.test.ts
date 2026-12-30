import { SELF } from "cloudflare:test";
import { create, fromBinary, toBinary } from "@bufbuild/protobuf";
import { createClient, type Interceptor } from "@connectrpc/connect";
import { createFetchClient } from "@connectrpc/connect/protocol";
import { createTransport } from "@connectrpc/connect/protocol-connect";
import { describe, expect, it } from "vite-plus/test";
import { getBearerToken } from "../src/auth.ts";
import {
	CaptureWorkspaceBaseRequestSchema,
	CheckpointSchema,
	CladefsCellSchema,
	ClusterService,
	CommandSchema,
	CommandState,
	CreateWorkspaceRequestSchema,
	DeleteFileResponseSchema,
	DeleteWorkspaceCaptureRequestSchema,
	DeleteWorkspaceCaptureResponseSchema,
	DeleteWorkspaceSnapshotRequestSchema,
	DeleteWorkspaceSnapshotResponseSchema,
	GetWorkspaceRequestSchema,
	HeartbeatRequestSchema,
	PushEventsRequestSchema,
	PutFileRequestSchema,
	PutFileResponseSchema,
	ReleaseWorkspaceRequestSchema,
	ReleaseWorkspaceResponseSchema,
	ResourcesSchema,
	RunCommandRequestSchema,
	SessionService,
	SharedBaseSchema,
	WorkspaceCaptureMetaSchema,
	WorkspaceSchema,
	WorkspaceService,
	WorkspaceSnapshotSchema,
	WorkspaceState,
} from "../src/gen/hotbed/v1/hotbed_pb.ts";
import { parseProxyPath, type TunnelDownMessage, type TunnelUpMessage } from "../src/tunnel.ts";

const OWNER_TOKEN = "test-owner-secret";
const JOIN_TOKEN = "test-join-secret";

function encodeBase64(bytes: Uint8Array): string {
	let bin = "";
	const chunk = 0x8000;
	for (let i = 0; i < bytes.length; i += chunk) {
		bin += String.fromCharCode(...bytes.subarray(i, i + chunk));
	}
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
		workspaces: createClient(WorkspaceService, transport),
	};
}

async function joinAndConnectWorker(
	hostname: string,
	opts: {
		arch?: string;
		runtimes?: string[];
		capabilities?: string[];
		onFrame: (msg: TunnelDownMessage, send: (up: TunnelUpMessage) => void) => void;
	},
) {
	const nodeId = `node-${hostname}`;
	const joinClient = createClient(
		ClusterService,
		makeTransport(JOIN_TOKEN, { "X-Hotbed-Node-Id": nodeId, "X-Hotbed-Host": hostname }),
	);
	const joined = await joinClient.join({});
	const workerToken = joined.workerToken;
	const workerCluster = createClient(ClusterService, makeTransport(workerToken));
	const hb = () =>
		workerCluster.heartbeat(
			create(HeartbeatRequestSchema, {
				clusterId: joined.clusterId,
				resources: create(ResourcesSchema, {
					arch: opts.arch ?? "amd64",
					os: "linux",
					cpus: 8,
					memoryBytes: 16n * 1024n * 1024n * 1024n,
					runtimes: opts.runtimes ?? ["vm"],
					capabilities: opts.capabilities ?? ["snapshots", "http-proxy", "capture-base"],
				}),
			}),
		);
	await hb();

	const res = await SELF.fetch("https://controller.test/ws/worker", {
		headers: {
			Upgrade: "websocket",
			Authorization: `Bearer ${workerToken}`,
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
		const msg = JSON.parse(ev.data) as TunnelDownMessage;
		opts.onFrame(msg, send);
	});
	return {
		nodeId,
		clusterId: joined.clusterId,
		token: workerToken,
		ws,
		workerCluster,
		heartbeat: hb,
	};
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

describe("proxy helpers and auth header separation", () => {
	it("parses /proxy/{workspace}/{port}[/...] paths cleanly", () => {
		expect(parseProxyPath("/proxy/ws-1/3773", "")).toEqual({
			workspace: "ws-1",
			port: 3773,
			upstreamPath: "/",
		});
		expect(parseProxyPath("/proxy/ws-1/3773/api/v1/threads", "?limit=10")).toEqual({
			workspace: "ws-1",
			port: 3773,
			upstreamPath: "/api/v1/threads?limit=10",
		});
		expect(parseProxyPath("/proxy/ws-1/0/foo", "")).toBeNull();
		expect(parseProxyPath("/proxy/ws-1/70000/foo", "")).toBeNull();
		expect(parseProxyPath("/proxy/../3773/foo", "")).toBeNull();
		expect(parseProxyPath("/proxy/ws-1", "")).toBeNull();
	});

	it("prefers X-Hotbed-Authorization over Authorization", () => {
		const req = new Request("https://controller.test/proxy/ws1/3773/api", {
			headers: {
				"X-Hotbed-Authorization": "Bearer hotbed-tok",
				Authorization: "Bearer t3-daemon-tok",
			},
		});
		expect(getBearerToken(req)).toBe("hotbed-tok");

		const plain = new Request("https://controller.test/proxy/ws1/3773/api", {
			headers: { Authorization: "Bearer only-hotbed" },
		});
		expect(getBearerToken(plain)).toBe("only-hotbed");
	});
});

describe("workspace snapshots, repo-less scratch projects, PutFile chunking, and /proxy/", () => {
	it("supports repo-less projects, snapshots, fromSnapshot placement, PutFile chunking, and HTTP/WS proxy", async () => {
		const clients = ownerClients();
		const project = `scratch-${Date.now()}`;
		await clients.cluster.addProject({ name: project, repos: [] });

		const putChunks: Array<{
			len: number;
			append: boolean;
			mkdir: boolean;
			offset?: bigint;
			renameTo: string;
		}> = [];
		const createReqs: Array<{ fromSnapshot: string; cell?: bigint; version?: bigint }> = [];
		const deletedSnapCells: Array<{ cell: bigint; fencingToken: bigint }> = [];
		const proxyReqHeaders: Array<[string, string][]> = [];

		const w1 = await joinAndConnectWorker(`worker-snap-${Date.now()}`, {
			arch: "amd64",
			runtimes: ["vm"],
			capabilities: ["snapshots", "http-proxy", "capture-base"],
			onFrame(msg, send) {
				if (msg.type === "rpc_req") {
					if (msg.procedure === "/hotbed.v1.WorkspaceService/CreateWorkspace") {
						const req = fromBinary(CreateWorkspaceRequestSchema, decodeBase64(msg.body));
						createReqs.push({
							fromSnapshot: req.fromSnapshot,
							cell: req.fromSnapshotCell?.cell,
							version: req.fromSnapshotCell?.version,
						});
						const ws = create(WorkspaceSchema, {
							id: req.id,
							project,
							nodeId: w1.nodeId,
							sessionId: req.sessionId,
							runtime: "vm",
							state: WorkspaceState.IDLE,
							baseId: req.fromSnapshot || "baseimage-1",
						});
						send({
							type: "rpc_msg",
							id: msg.id,
							body: encodeBase64(toBinary(WorkspaceSchema, ws)),
						});
						return;
					}
					if (msg.procedure === "/hotbed.v1.WorkspaceService/PutFile") {
						const req = fromBinary(PutFileRequestSchema, decodeBase64(msg.body));
						putChunks.push({
							len: req.data.byteLength,
							append: req.append,
							mkdir: req.mkdirParents,
							offset: req.offset,
							renameTo: req.renameTo,
						});
						const total =
							req.offset !== undefined
								? req.offset + BigInt(req.data.byteLength)
								: BigInt(putChunks.reduce((a, c) => a + c.len, 0));
						send({
							type: "rpc_msg",
							id: msg.id,
							body: encodeBase64(
								toBinary(
									PutFileResponseSchema,
									create(PutFileResponseSchema, {
										path: req.renameTo || req.path,
										sizeBytes: total,
										supportsStagedPut: true,
									}),
								),
							),
						});
						return;
					}
					if (msg.procedure === "/hotbed.v1.WorkspaceService/DeleteFile") {
						send({
							type: "rpc_msg",
							id: msg.id,
							body: encodeBase64(
								toBinary(
									DeleteFileResponseSchema,
									create(DeleteFileResponseSchema, { path: "/work/a", deleted: true }),
								),
							),
						});
						return;
					}
					if (msg.procedure === "/hotbed.v1.WorkspaceService/SnapshotWorkspace") {
						const snap = create(WorkspaceSnapshotSchema, {
							id: "",
							name: "before-sleep",
							project,
							workspaceId: "ws",
							nodeId: w1.nodeId,
							arch: "amd64",
							runtime: "vm",
							cell: create(CladefsCellSchema, {
								tenant: 1n,
								cell: 777n,
								version: 3n,
								arch: "amd64",
							}),
						});
						send({
							type: "rpc_msg",
							id: msg.id,
							body: encodeBase64(toBinary(WorkspaceSnapshotSchema, snap)),
						});
						return;
					}
					if (msg.procedure === "/hotbed.v1.WorkspaceService/CaptureWorkspaceBase") {
						const req = fromBinary(CaptureWorkspaceBaseRequestSchema, decodeBase64(msg.body ?? ""));
						const base = create(SharedBaseSchema, {
							cell: create(CladefsCellSchema, {
								tenant: 1n,
								cell: 888n,
								version: 2n,
								baseId: `${project}-vm-cap-${req.workspaceId}`,
								project,
								arch: "amd64",
								runtime: "vm",
								fencingToken: req.fencingToken,
							}),
							autoCaptured: true,
							capturedAt: BigInt(Date.now()),
						});
						send({
							type: "rpc_msg",
							id: msg.id,
							body: encodeBase64(toBinary(SharedBaseSchema, base)),
						});
						return;
					}
					if (msg.procedure === "/hotbed.v1.WorkspaceService/DeleteWorkspaceSnapshot") {
						const req = fromBinary(
							DeleteWorkspaceSnapshotRequestSchema,
							decodeBase64(msg.body ?? ""),
						);
						deletedSnapCells.push({
							cell: req.cell?.cell ?? 0n,
							fencingToken: req.cell?.fencingToken ?? 0n,
						});
						send({
							type: "rpc_msg",
							id: msg.id,
							body: encodeBase64(
								toBinary(
									DeleteWorkspaceSnapshotResponseSchema,
									create(DeleteWorkspaceSnapshotResponseSchema, { id: "x", deleted: true }),
								),
							),
						});
						return;
					}
				}
				if (msg.type === "http_req") {
					proxyReqHeaders.push(msg.headers ?? []);
					if (msg.path === "/stream") {
						send({
							type: "http_res",
							id: msg.id,
							status: 200,
							headerPairs: [["Content-Type", "text/event-stream"]],
							done: false,
						});
						send({
							type: "http_res_body",
							id: msg.id,
							body: encodeBase64(new TextEncoder().encode("data: hello\n\n")),
						});
						send({ type: "http_res_end", id: msg.id });
						return;
					}
					const authHeader =
						(msg.headers ?? []).find(([k]) => k.toLowerCase() === "authorization")?.[1] ?? "";
					const cookieHeader =
						(msg.headers ?? []).find(([k]) => k.toLowerCase() === "cookie")?.[1] ?? "";
					const reqBody = msg.body ? new TextDecoder().decode(decodeBase64(msg.body)) : "";
					send({
						type: "http_res",
						id: msg.id,
						status: 200,
						headerPairs: [
							["Content-Type", "application/json"],
							["X-Upstream-Path", msg.path],
						],
						body: encodeBase64(
							new TextEncoder().encode(
								JSON.stringify({
									auth: authHeader,
									cookie: cookieHeader,
									method: msg.method,
									body: reqBody,
								}),
							),
						),
						done: true,
					});
					return;
				}
				if (msg.type === "ws_open") {
					if (msg.path === "/reject") {
						send({
							type: "ws_err",
							id: msg.id,
							status: 401,
							headerPairs: [["X-Reason", "invalid-token"]],
							body: encodeBase64(new TextEncoder().encode("denied")),
							message: "unauthorized",
						});
						return;
					}
					send({
						type: "ws_opened",
						id: msg.id,
						protocol: msg.protocols?.[0] ?? "",
					});
					return;
				}
				if (msg.type === "ws_msg") {
					send({
						type: "ws_msg",
						id: msg.id,
						binary: msg.binary,
						body: msg.binary ? msg.body : `echo:${msg.body}`,
					});
				}
			},
		});

		try {
			// 1. Start session in repo-less project and create a workspace.
			const sess = await clients.sessions.startSession({
				project,
				agent: "dockyard",
			});
			const ws = await clients.workspaces.createWorkspace({
				sessionId: sess.id,
				placement: { runtime: "vm", arch: "amd64" },
			});
			expect(ws.state).toBe(WorkspaceState.IDLE);

			// 2. PutFile > 512 KiB chunks transparently into 2 worker RPCs; DeleteFile forwards cleanly.
			const big = new Uint8Array(700 * 1024);
			big.fill(0x5a);
			const putRes = await clients.workspaces.putFile({
				workspaceId: ws.id,
				path: "/work/attachment.bin",
				data: big,
				mkdirParents: true,
				mode: 0o644,
			});
			expect(putRes.sizeBytes).toBe(BigInt(big.byteLength));
			expect(putRes.supportsStagedPut).toBe(true);
			expect(putChunks).toEqual([
				{ len: 512 * 1024, append: false, mkdir: true, offset: undefined, renameTo: "" },
				{
					len: big.byteLength - 512 * 1024,
					append: true,
					mkdir: false,
					offset: undefined,
					renameTo: "",
				},
			]);
			// Offset-based staged PutFile > 512 KiB advances offset per sub-chunk and forwards renameTo only on the final chunk.
			putChunks.length = 0;
			const stagedRes = await clients.workspaces.putFile({
				workspaceId: ws.id,
				path: "/work/.stage.tmp",
				data: big,
				offset: 1024n,
				renameTo: "/work/attachment.bin",
				mode: 0o600,
			});
			expect(stagedRes.path).toBe("/work/attachment.bin");
			expect(stagedRes.sizeBytes).toBe(1024n + BigInt(big.byteLength));
			expect(putChunks).toEqual([
				{ len: 512 * 1024, append: false, mkdir: false, offset: 1024n, renameTo: "" },
				{
					len: big.byteLength - 512 * 1024,
					append: false,
					mkdir: false,
					offset: 1024n + BigInt(512 * 1024),
					renameTo: "/work/attachment.bin",
				},
			]);
			const delRes = await clients.workspaces.deleteFile({
				workspaceId: ws.id,
				path: "/work/attachment.bin",
			});
			expect(delRes.deleted).toBe(true);

			// 3. HTTP proxy: Authorization stripped when using Authorization; preserved when using X-Hotbed-Authorization.
			// Accept-Encoding is also stripped so Cloudflare edge never double-compresses upstream responses.
			const resStripped = await SELF.fetch(
				`https://controller.test/proxy/${ws.id}/3773/api/ping?a=1`,
				{
					headers: {
						Authorization: `Bearer ${OWNER_TOKEN}`,
						"Accept-Encoding": "gzip, br",
						Cookie:
							"hotbed_session=secret; __Host-bouncer_session=bws1.x; hotbed_wos_session=y; app_cookie=keepme",
					},
				},
			);
			expect(resStripped.status).toBe(200);
			expect(resStripped.headers.get("X-Upstream-Path")).toBe("/api/ping?a=1");
			expect(proxyReqHeaders[0]?.some(([k]) => k.toLowerCase() === "accept-encoding")).toBe(false);
			expect(await resStripped.json()).toEqual({
				auth: "",
				cookie: "app_cookie=keepme",
				method: "GET",
				body: "",
			});

			const postPayload = JSON.stringify({
				projectId: "prj_123",
				title: "workspace",
				workspaceRoot: "/workspace/repo",
			});
			const resPreserved = await SELF.fetch(`https://controller.test/proxy/${ws.id}/3773/api/t3`, {
				method: "POST",
				headers: {
					"Content-Type": "application/json",
					"X-Hotbed-Authorization": `Bearer ${OWNER_TOKEN}`,
					Authorization: "Bearer t3-daemon-token",
				},
				body: postPayload,
			});
			expect(resPreserved.status).toBe(200);
			expect(await resPreserved.json()).toEqual({
				auth: "Bearer t3-daemon-token",
				cookie: "",
				method: "POST",
				body: postPayload,
			});

			// Streaming HTTP response works.
			const resStream = await SELF.fetch(`https://controller.test/proxy/${ws.id}/3773/stream`, {
				headers: { Authorization: `Bearer ${OWNER_TOKEN}` },
			});
			expect(resStream.status).toBe(200);
			expect(await resStream.text()).toBe("data: hello\n\n");

			// 4. WebSocket proxy: 401 rejection returns HTTP 401 (not 101); accepted WS echoes messages.
			const wsReject = await SELF.fetch(`https://controller.test/proxy/${ws.id}/3773/reject`, {
				headers: {
					Upgrade: "websocket",
					"X-Hotbed-Authorization": `Bearer ${OWNER_TOKEN}`,
					Authorization: "Bearer bad-t3-token",
				},
			});
			expect(wsReject.status).toBe(401);
			expect(wsReject.headers.get("X-Reason")).toBe("invalid-token");
			expect(await wsReject.text()).toBe("denied");

			const wsOk = await SELF.fetch(`https://controller.test/proxy/${ws.id}/3773/ws`, {
				headers: {
					Upgrade: "websocket",
					"Sec-WebSocket-Protocol": "t3.v1",
					"X-Hotbed-Authorization": `Bearer ${OWNER_TOKEN}`,
					Authorization: "Bearer good-t3-token",
				},
			});
			expect(wsOk.status).toBe(101);
			expect(wsOk.headers.get("Sec-WebSocket-Protocol")).toBe("t3.v1");
			const clientWs = wsOk.webSocket!;
			clientWs.accept();
			const echoed = new Promise<string>((resolve) => {
				clientWs.addEventListener("message", (ev) => resolve(String(ev.data)), { once: true });
			});
			clientWs.send("ping-daemon");
			expect(await echoed).toBe("echo:ping-daemon");
			clientWs.close(1000, "done");

			// 4b. Explicit workspace base capture forwards fencing token and records SharedBase immediately.
			const captured = await clients.workspaces.captureWorkspaceBase({
				workspaceId: ws.id,
				stopCommands: true,
			});
			expect(captured.cell?.cell).toBe(888n);
			expect(captured.cell?.version).toBe(2n);
			expect((captured.cell?.fencingToken ?? 0n) > 0n).toBe(true);

			// 5. SnapshotWorkspace(release=true) + List/Get + CreateWorkspace(fromSnapshot).
			const snap = await clients.workspaces.snapshotWorkspace({
				workspaceId: ws.id,
				name: "before-sleep",
				stopCommands: true,
				release: true,
			});
			expect(snap.id.startsWith("snap-")).toBe(true);
			expect(snap.cell?.cell).toBe(777n);
			expect((snap.cell?.fencingToken ?? 0n) > 0n).toBe(true);

			const fetched = await clients.workspaces.getWorkspaceSnapshot({ id: snap.id });
			expect(fetched.name).toBe("before-sleep");
			const listed = await clients.workspaces.listWorkspaceSnapshots({ project });
			expect(listed.snapshots.map((s) => s.id)).toContain(snap.id);

			// Fork a new session workspace from the snapshot.
			const sess2 = await clients.sessions.startSession({
				project,
				agent: "dockyard-wake",
			});
			const ws2 = await clients.workspaces.createWorkspace({
				sessionId: sess2.id,
				fromSnapshot: snap.id,
			});
			expect(ws2.baseId).toBe(snap.id);
			const lastCreate = createReqs[createReqs.length - 1];
			expect(lastCreate).toEqual({ fromSnapshot: snap.id, cell: 777n, version: 3n });

			// Delete snapshot invokes worker DeleteWorkspaceSnapshot immediately with a fencing token
			// at least as high as the snapshot's promotion token so cladefsd TakeCell never returns ESTALE.
			const delSnap = await clients.workspaces.deleteWorkspaceSnapshot({ id: snap.id });
			expect(delSnap.deleted).toBe(true);
			expect(deletedSnapCells).toHaveLength(1);
			expect(deletedSnapCells[0].cell).toBe(777n);
			expect(deletedSnapCells[0].fencingToken >= (snap.cell?.fencingToken ?? 0n)).toBe(true);
			await expect(clients.workspaces.getWorkspaceSnapshot({ id: snap.id })).rejects.toThrow();
		} finally {
			await closeSocket(w1.ws);
		}
	});

	it("tracks persistent resumable captures across release, cross-session resume, completion, and deletion", async () => {
		const clients = ownerClients();
		const project = `cap-resume-${Date.now()}`;
		await clients.cluster.addProject({ name: project, repos: [] });

		const createReqs: Array<{
			id: string;
			captureBase: boolean;
			captureId: string;
			preserveCaptureCell: boolean;
			resumeCapture: string;
			resumeCell?: bigint;
			fencingToken: bigint;
		}> = [];
		const deletedCapCells: Array<{ id: string; cell: bigint; fencingToken: bigint }> = [];
		const releasedWS: string[] = [];
		let nextCell = 500n;

		const w1 = await joinAndConnectWorker(`worker-cap-${Date.now()}`, {
			arch: "amd64",
			runtimes: ["vm"],
			capabilities: ["snapshots", "http-proxy", "capture-base", "capture-resume"],
			onFrame(msg, send) {
				if (msg.type !== "rpc_req") return;
				if (msg.procedure === "/hotbed.v1.WorkspaceService/CreateWorkspace") {
					const req = fromBinary(CreateWorkspaceRequestSchema, decodeBase64(msg.body));
					createReqs.push({
						id: req.id,
						captureBase: req.captureBase,
						captureId: req.captureId,
						preserveCaptureCell: req.preserveCaptureCell,
						resumeCapture: req.resumeCapture,
						resumeCell: req.resumeCaptureTarget?.cell?.cell,
						fencingToken: req.fencingToken,
					});
					const cellId = req.resumeCaptureTarget?.cell?.cell ?? nextCell++;
					const ws = create(WorkspaceSchema, {
						id: req.id,
						project,
						nodeId: w1.nodeId,
						sessionId: req.sessionId,
						runtime: "vm",
						state: WorkspaceState.IDLE,
						captureBase: req.captureBase,
						captureId: req.captureId,
						cladefsCell: create(CladefsCellSchema, {
							tenant: 1n,
							cell: cellId,
							fencingToken: req.fencingToken,
							arch: "amd64",
						}),
						captureMeta: req.captureId
							? create(WorkspaceCaptureMetaSchema, {
									baseKey: "linux-amd64-v1",
									setupHash: "setup-hash-1",
									stepHashes: { deps: "h-deps" },
									scratchEpoch: 1n,
								})
							: undefined,
					});
					send({
						type: "rpc_msg",
						id: msg.id,
						body: encodeBase64(toBinary(WorkspaceSchema, ws)),
					});
					return;
				}
				if (msg.procedure === "/hotbed.v1.WorkspaceService/ReleaseWorkspace") {
					releasedWS.push(msg.id);
					send({
						type: "rpc_msg",
						id: msg.id,
						body: encodeBase64(
							toBinary(ReleaseWorkspaceResponseSchema, create(ReleaseWorkspaceResponseSchema)),
						),
					});
					return;
				}
				if (msg.procedure === "/hotbed.v1.WorkspaceService/CaptureWorkspaceBase") {
					const req = fromBinary(CaptureWorkspaceBaseRequestSchema, decodeBase64(msg.body ?? ""));
					const base = create(SharedBaseSchema, {
						cell: create(CladefsCellSchema, {
							tenant: 1n,
							cell: 500n,
							version: 2n,
							baseId: `${project}-vm-cap-${req.workspaceId}`,
							project,
							arch: "amd64",
							runtime: "vm",
							fencingToken: req.fencingToken,
						}),
						autoCaptured: true,
						capturedAt: BigInt(Date.now()),
					});
					send({
						type: "rpc_msg",
						id: msg.id,
						body: encodeBase64(toBinary(SharedBaseSchema, base)),
					});
					return;
				}
				if (msg.procedure === "/hotbed.v1.WorkspaceService/DeleteWorkspaceCapture") {
					const req = fromBinary(DeleteWorkspaceCaptureRequestSchema, decodeBase64(msg.body ?? ""));
					deletedCapCells.push({
						id: req.id,
						cell: req.cell?.cell ?? 0n,
						fencingToken: req.cell?.fencingToken ?? 0n,
					});
					send({
						type: "rpc_msg",
						id: msg.id,
						body: encodeBase64(
							toBinary(
								DeleteWorkspaceCaptureResponseSchema,
								create(DeleteWorkspaceCaptureResponseSchema, { id: req.id, deleted: true }),
							),
						),
					});
					return;
				}
			},
		});

		try {
			// 1. Start a persistent capture workspace with --capture-base.
			const sess1 = await clients.sessions.startSession({ project, agent: "cap-agent-1" });
			const ws1 = await clients.workspaces.createWorkspace({
				sessionId: sess1.id,
				captureBase: true,
			});
			expect(ws1.captureBase).toBe(true);
			expect(ws1.captureId.startsWith("cap-")).toBe(true);
			expect(createReqs[0].preserveCaptureCell).toBe(true);
			const capId = ws1.captureId;
			const token1 = createReqs[0].fencingToken;

			// Listed immediately as resumable.
			const listed1 = await clients.workspaces.listWorkspaceCaptures({ project });
			expect(listed1.captures.map((c) => c.id)).toContain(capId);
			expect(listed1.captures[0].cell?.cell).toBe(500n);
			expect(listed1.captures[0].meta?.stepHashes.deps).toBe("h-deps");

			// 2. Resume the capture from a different session (simulating crash/session end):
			// releases old workspace and forwards resumeCaptureTarget with strictly higher token.
			const sess2 = await clients.sessions.startSession({ project, agent: "cap-agent-2" });
			const ws2 = await clients.workspaces.createWorkspace({
				sessionId: sess2.id,
				resumeCapture: capId,
			});
			expect(ws2.captureId).toBe(capId);
			expect(ws2.cladefsCell?.cell).toBe(500n);
			expect(releasedWS.length).toBeGreaterThanOrEqual(1);
			expect(createReqs[1].resumeCapture).toBe(capId);
			expect(createReqs[1].resumeCell).toBe(500n);
			expect(createReqs[1].preserveCaptureCell).toBe(true);
			expect(createReqs[1].fencingToken > token1).toBe(true);

			// 3. Completing CaptureWorkspaceBase removes the pending capture row.
			await clients.workspaces.captureWorkspaceBase({
				workspaceId: ws2.id,
				stopCommands: true,
			});
			const listedAfterCap = await clients.workspaces.listWorkspaceCaptures({ project });
			expect(listedAfterCap.captures.map((c) => c.id)).not.toContain(capId);

			// 4. Create a second capture and explicitly discard it via deleteWorkspaceCapture.
			const sess3 = await clients.sessions.startSession({ project, agent: "cap-agent-3" });
			const ws3 = await clients.workspaces.createWorkspace({
				sessionId: sess3.id,
				captureBase: true,
			});
			const capId2 = ws3.captureId;
			const delRes = await clients.workspaces.deleteWorkspaceCapture({ id: capId2 });
			expect(delRes.deleted).toBe(true);
			expect(deletedCapCells).toHaveLength(1);
			expect(deletedCapCells[0].id).toBe(capId2);
			expect(deletedCapCells[0].cell).toBe(501n);
			const listedAfterDel = await clients.workspaces.listWorkspaceCaptures({ project });
			expect(listedAfterDel.captures.map((c) => c.id)).not.toContain(capId2);
		} finally {
			await closeSocket(w1.ws);
		}
	});

	it("keeps existing session workspaces on --from-snapshot, --fork, and busy --fresh placements", async () => {
		const clients = ownerClients();
		const project = `snap-coexist-${Date.now()}`;
		await clients.cluster.addProject({ name: project, repos: [] });

		const liveWorkspaces = new Map<string, ReturnType<typeof create<typeof WorkspaceSchema>>>();
		const liveCommands = new Map<string, ReturnType<typeof create<typeof CommandSchema>>>();
		const deletedSnapshots: string[] = [];
		const releasedWS: string[] = [];

		const w1 = await joinAndConnectWorker("snap-coexist-worker", {
			capabilities: ["snapshots", "capture-base"],
			onFrame(msg, send) {
				if (msg.type !== "rpc_req") return;
				const body = decodeBase64(msg.body ?? "");
				const ok = (bytes: Uint8Array) =>
					send({ type: "rpc_msg", id: msg.id, body: encodeBase64(bytes) });

				if (msg.procedure === "/hotbed.v1.WorkspaceService/CreateWorkspace") {
					const req = fromBinary(CreateWorkspaceRequestSchema, body);
					const ws = create(WorkspaceSchema, {
						id: req.id,
						sessionId: req.sessionId,
						project,
						nodeId: w1.nodeId,
						runtime: "vm",
						state: WorkspaceState.IDLE,
						baseId: req.fromSnapshot || "baseimage-1",
						throwaway: req.throwaway,
						cladefsCell: create(CladefsCellSchema, {
							tenant: 1n,
							cell: 900n,
							version: 0n,
							arch: "amd64",
							forkedFrom: req.fromSnapshotCell,
						}),
					});
					liveWorkspaces.set(ws.id, ws);
					ok(toBinary(WorkspaceSchema, ws));
					return;
				}
				if (msg.procedure === "/hotbed.v1.WorkspaceService/GetWorkspace") {
					const req = fromBinary(GetWorkspaceRequestSchema, body);
					const ws = liveWorkspaces.get(req.id);
					if (ws) {
						ok(toBinary(WorkspaceSchema, ws));
					} else {
						send({
							type: "rpc_err",
							id: msg.id,
							code: "not_found",
							message: `no workspace ${req.id}`,
						});
					}
					return;
				}
				if (msg.procedure === "/hotbed.v1.WorkspaceService/SnapshotWorkspace") {
					ok(
						toBinary(
							WorkspaceSnapshotSchema,
							create(WorkspaceSnapshotSchema, {
								id: "snap-keep-orig",
								project,
								name: "pair",
								cell: create(CladefsCellSchema, {
									cell: 901n,
									version: 1n,
									arch: "amd64",
								}),
							}),
						),
					);
					return;
				}
				if (msg.procedure === "/hotbed.v1.WorkspaceService/RunCommand") {
					const req = fromBinary(RunCommandRequestSchema, body);
					const ownerWs = liveWorkspaces.get(req.workspaceId);
					const cmd = create(CommandSchema, {
						id: req.id || "cmd-live-1",
						workspaceId: req.workspaceId,
						sessionId: ownerWs?.sessionId ?? "",
						state: CommandState.QUEUED,
					});
					liveCommands.set(cmd.id, cmd);
					ok(toBinary(CommandSchema, cmd));
					return;
				}
				if (msg.procedure === "/hotbed.v1.WorkspaceService/ReleaseWorkspace") {
					const req = fromBinary(ReleaseWorkspaceRequestSchema, body);
					releasedWS.push(req.id);
					liveWorkspaces.delete(req.id);
					ok(toBinary(ReleaseWorkspaceResponseSchema, create(ReleaseWorkspaceResponseSchema, {})));
					return;
				}
				if (msg.procedure === "/hotbed.v1.WorkspaceService/DeleteWorkspaceSnapshot") {
					deletedSnapshots.push(fromBinary(DeleteWorkspaceSnapshotRequestSchema, body).id);
				}
				ok(new Uint8Array(0));
			},
		});

		let cpSeq = 0n;
		const sendState = async () => {
			await w1.workerCluster.heartbeat(
				create(HeartbeatRequestSchema, {
					clusterId: w1.clusterId,
					resources: create(ResourcesSchema, {
						arch: "amd64",
						os: "linux",
						cpus: 16,
						memoryBytes: 64n * 1024n * 1024n * 1024n,
						runtimes: ["vm"],
						capabilities: ["snapshots", "capture-base"],
					}),
				}),
			);
			cpSeq += 1n;
			await w1.workerCluster.pushEvents(
				create(PushEventsRequestSchema, {
					clusterId: w1.clusterId,
					epoch: "snap-coexist-epoch",
					checkpoint: create(CheckpointSchema, {
						seq: cpSeq,
						workspaces: [...liveWorkspaces.values()],
						commands: [...liveCommands.values()],
					}),
				}),
			);
		};

		try {
			await sendState();
			const sess = await clients.sessions.startSession({ project, agent: "pair-runner" });

			// 1. Create ws1 and snapshot it without --release.
			const ws1 = await clients.workspaces.createWorkspace({ sessionId: sess.id });
			await sendState();
			const snap = await clients.workspaces.snapshotWorkspace({
				workspaceId: ws1.id,
				name: "pair",
				release: false,
			});

			// 2. --from-snapshot while ws1 is idle creates ws2 beside ws1 without releasing ws1.
			const ws2 = await clients.workspaces.createWorkspace({
				sessionId: sess.id,
				fromSnapshot: snap.id,
			});
			expect(ws2.id).not.toBe(ws1.id);
			expect(releasedWS).toEqual([]);
			await sendState();

			// 3. Queue a command on ws1 (WITHOUT pushing a checkpoint yet, exercising the
			// controller's pre-heartbeat busy window), then --from-snapshot creates ws3 beside ws1.
			await clients.workspaces.runCommand({
				id: "cmd-pair-a",
				workspaceId: ws1.id,
				args: ["sleep", "60"],
			});
			const ws3 = await clients.workspaces.createWorkspace({
				sessionId: sess.id,
				fromSnapshot: snap.id,
			});
			expect(ws3.id).not.toBe(ws1.id);
			expect(releasedWS).toEqual([]);

			// 4. --fork --fresh (throwaway=true, fresh=true) never releases existing workspaces.
			const wsFork = await clients.workspaces.createWorkspace({
				sessionId: sess.id,
				throwaway: true,
				fresh: true,
			});
			expect(wsFork.throwaway).toBe(true);
			expect(releasedWS).toEqual([]);

			// 5. --fresh while ws1 has a just-sent command (before checkpoint) replaces idle ws2/ws3
			// but leaves busy ws1 intact; same after checkpoint reports cmd-pair-a in view.commands.
			const wsFresh1 = await clients.workspaces.createWorkspace({
				sessionId: sess.id,
				fresh: true,
			});
			expect(wsFresh1.id).not.toBe(ws1.id);
			expect(releasedWS).not.toContain(ws1.id);
			expect(releasedWS).toContain(ws2.id);
			expect(releasedWS).toContain(ws3.id);

			await sendState();
			const wsFresh2 = await clients.workspaces.createWorkspace({
				sessionId: sess.id,
				fresh: true,
			});
			expect(wsFresh2.id).not.toBe(ws1.id);
			expect(releasedWS).not.toContain(ws1.id);
			expect(releasedWS).toContain(wsFresh1.id);

			// 6. A snapshot deleted while a workspace is forked from it is gone from the
			// list, but its cell goes only once the workspace has: the workspace's disk is
			// kept by copying onto a new fork of it.
			const ws4 = await clients.workspaces.createWorkspace({
				sessionId: sess.id,
				fromSnapshot: snap.id,
			});
			await sendState();
			await clients.workspaces.deleteWorkspaceSnapshot({ id: snap.id });
			await expect(clients.workspaces.getWorkspaceSnapshot({ id: snap.id })).rejects.toThrow();
			expect(deletedSnapshots).toEqual([]);
			const retires = async () => (await w1.heartbeat()).retireBases.map((c) => c.cell);
			expect(await retires()).not.toContain(901n);
			await clients.workspaces.releaseWorkspace({ id: ws4.id });
			await sendState();
			expect(await retires()).toContain(901n);
		} finally {
			await closeSocket(w1.ws);
		}
	});
});
