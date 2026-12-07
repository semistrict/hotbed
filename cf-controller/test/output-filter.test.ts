import { SELF } from "cloudflare:test";
import { create, fromBinary, toBinary } from "@bufbuild/protobuf";
import { createClient, type Interceptor } from "@connectrpc/connect";
import { createFetchClient } from "@connectrpc/connect/protocol";
import { createTransport } from "@connectrpc/connect/protocol-connect";
import { describe, expect, it } from "vite-plus/test";
import {
	ClusterService,
	CommandSchema,
	CommandState,
	CreateWorkspaceRequestSchema,
	HeartbeatRequestSchema,
	OutputQuerySchema,
	QueryOutputRequestSchema,
	ResourcesSchema,
	RunCommandRequestSchema,
	SessionService,
	WorkspaceSchema,
	WorkspaceService,
	WorkspaceState,
	type QueryOutputRequest,
	type RunCommandRequest,
} from "../src/gen/hotbed/v1/hotbed_pb.ts";
import type { TunnelDownMessage, TunnelUpMessage } from "../src/tunnel.ts";

const OWNER_TOKEN = "test-owner-secret";
const JOIN_TOKEN = "test-join-secret";

function encodeBase64(bytes: Uint8Array): string {
	let bin = "";
	for (let i = 0; i < bytes.length; i++) bin += String.fromCharCode(bytes[i]);
	return btoa(bin);
}

function decodeBase64(b64: string): Uint8Array {
	const bin = atob(b64);
	const out = new Uint8Array(bin.length);
	for (let i = 0; i < bin.length; i++) out[i] = bin.charCodeAt(i);
	return out;
}

function makeTransport(token: string, extraHeaders?: Record<string, string>) {
	const auth: Interceptor = (next) => async (req) => {
		req.header.set("Authorization", `Bearer ${token}`);
		for (const [k, v] of Object.entries(extraHeaders ?? {})) req.header.set(k, v);
		return next(req);
	};
	return createTransport({
		httpClient: createFetchClient((input, init) => SELF.fetch(input, init)),
		baseUrl: "https://controller.test",
		useBinaryFormat: true,
		interceptors: [auth],
		sendCompression: null,
		acceptCompression: [],
		compressMinBytes: 0,
		readMaxBytes: 0xffffffff,
		writeMaxBytes: 0xffffffff,
	});
}

/**
 * A worker joined and connected, answering CreateWorkspace, RunCommand and
 * QueryOutput, and recording what reached it; `capabilities` is what its
 * next heartbeat advertises.
 */
async function fakeWorker(hostname: string, project: string, capabilities: string[]) {
	const nodeId = `node-${hostname}`;
	const join = createClient(
		ClusterService,
		makeTransport(JOIN_TOKEN, { "X-Hotbed-Node-Id": nodeId, "X-Hotbed-Host": hostname }),
	);
	const joined = await join.join({});
	const cluster = createClient(ClusterService, makeTransport(joined.workerToken));
	const worker = {
		capabilities,
		runs: [] as RunCommandRequest[],
		queries: [] as QueryOutputRequest[],
		heartbeat: () =>
			cluster.heartbeat(
				create(HeartbeatRequestSchema, {
					clusterId: joined.clusterId,
					resources: create(ResourcesSchema, {
						arch: "amd64",
						os: "linux",
						cpus: 8,
						memoryBytes: 16n << 30n,
						runtimes: ["vm"],
						capabilities: worker.capabilities,
					}),
				}),
			),
		ws: undefined as WebSocket | undefined,
	};
	await worker.heartbeat();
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
	worker.ws = ws;
	const reply = (id: number | string, body: Uint8Array) =>
		ws.send(JSON.stringify({ type: "rpc_msg", id, body: encodeBase64(body) } as TunnelUpMessage));
	ws.addEventListener("message", (ev) => {
		if (typeof ev.data !== "string" || ev.data === "ping" || ev.data === "pong") return;
		const msg = JSON.parse(ev.data) as TunnelDownMessage;
		if (msg.type !== "rpc_req") return;
		const body = decodeBase64(msg.body);
		switch (msg.procedure) {
			case "/hotbed.v1.WorkspaceService/CreateWorkspace": {
				const req = fromBinary(CreateWorkspaceRequestSchema, body);
				const w = create(WorkspaceSchema, {
					id: req.id,
					project,
					nodeId,
					sessionId: req.sessionId,
					runtime: "vm",
					state: WorkspaceState.IDLE,
					baseId: "baseimage-1",
				});
				reply(msg.id, toBinary(WorkspaceSchema, w));
				return;
			}
			case "/hotbed.v1.WorkspaceService/RunCommand": {
				const req = fromBinary(RunCommandRequestSchema, body);
				worker.runs.push(req);
				const cmd = create(CommandSchema, {
					id: req.id,
					workspaceId: req.workspaceId,
					nodeId,
					args: req.args,
					state: CommandState.QUEUED,
					filter: req.filter,
				});
				reply(msg.id, toBinary(CommandSchema, cmd));
				return;
			}
			case "/hotbed.v1.WorkspaceService/QueryOutput": {
				const req = fromBinary(QueryOutputRequestSchema, body);
				worker.queries.push(req);
				reply(
					msg.id,
					toBinary(OutputQuerySchema, create(OutputQuerySchema, { commandId: req.id })),
				);
				return;
			}
		}
	});
	return worker;
}

describe("output filters on a worker built before them", () => {
	it("refuses a run's filter, exclude and repeated grep there, and forwards them once it advertises output-filter", async () => {
		const owner = makeTransport(OWNER_TOKEN, { "X-Hotbed-Host": "macbook" });
		const clusterClient = createClient(ClusterService, owner);
		const sessions = createClient(SessionService, owner);
		const workspaces = createClient(WorkspaceService, owner);
		const project = `filters-${Date.now()}`;
		await clusterClient.addProject({ name: project, repos: [] });
		const worker = await fakeWorker(`worker-filter-${Date.now()}`, project, ["http-proxy"]);
		try {
			const sess = await sessions.startSession({ project, agent: "sifter" });
			const ws = await workspaces.createWorkspace({
				sessionId: sess.id,
				placement: { runtime: "vm", arch: "amd64" },
			});

			// An old worker would ignore the filter and show all of the output.
			await expect(
				workspaces.runCommand({ workspaceId: ws.id, args: ["true"], filter: { grep: ["FAIL"] } }),
			).rejects.toThrow(/does not support output filters/);
			expect(worker.runs).toHaveLength(0);
			const plain = await workspaces.runCommand({ workspaceId: ws.id, args: ["true"] });
			expect(worker.runs).toHaveLength(1);

			// So would it a query's exclude, or all its greps but the last.
			await expect(workspaces.queryOutput({ id: plain.id, exclude: ["noise"] })).rejects.toThrow(
				/does not support --exclude or more than one --grep/,
			);
			await expect(workspaces.queryOutput({ id: plain.id, grep: ["a", "b"] })).rejects.toThrow(
				/does not support/,
			);
			expect(worker.queries).toHaveLength(0);
			// One grep, and unfiltered (it has no run filter to drop), it always took.
			await workspaces.queryOutput({ id: plain.id, grep: ["a"], unfiltered: true });
			expect(worker.queries).toHaveLength(1);

			// Upgraded, it takes them all, as given.
			worker.capabilities = ["http-proxy", "output-filter"];
			await worker.heartbeat();
			const filtered = await workspaces.runCommand({
				workspaceId: ws.id,
				args: ["true"],
				filter: { grep: ["FAIL", "panicked"], exclude: ["noise"], tail: 40 },
			});
			expect(worker.runs.at(-1)?.filter?.grep).toEqual(["FAIL", "panicked"]);
			expect(worker.runs.at(-1)?.filter?.tail).toBe(40);
			expect(filtered.filter?.exclude).toEqual(["noise"]);
			await workspaces.queryOutput({ id: filtered.id, grep: ["a", "b"], exclude: ["c"] });
			expect(worker.queries.at(-1)?.grep).toEqual(["a", "b"]);
			expect(worker.queries.at(-1)?.exclude).toEqual(["c"]);
		} finally {
			worker.ws?.close(1000, "test done");
		}
	});
});
