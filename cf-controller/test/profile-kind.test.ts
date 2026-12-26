import { SELF } from "cloudflare:test";
import { create, fromBinary, toBinary } from "@bufbuild/protobuf";
import { createClient, type Interceptor } from "@connectrpc/connect";
import { createFetchClient } from "@connectrpc/connect/protocol";
import { createTransport } from "@connectrpc/connect/protocol-connect";
import { expect, it } from "vite-plus/test";
import {
	ClusterService,
	CommandProfileSchema,
	GetProfileRequestSchema,
	HeartbeatRequestSchema,
	ProfileKind,
	ResourcesSchema,
	WorkspaceService,
} from "../src/gen/hotbed/v1/hotbed_pb.ts";
import type { TunnelDownMessage, TunnelUpMessage } from "../src/tunnel.ts";

function client(token: string, headers: Record<string, string> = {}) {
	const auth: Interceptor = (next) => async (req) => {
		req.header.set("Authorization", `Bearer ${token}`);
		for (const [k, v] of Object.entries(headers)) req.header.set(k, v);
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

// A worker built before kinds ignores the one asked for and answers with its
// CPU profile, which must not be shown as what threads waited in.
it("refuses a worker's CPU profile as the answer to a query for waits", async () => {
	const host = `profile-kind-${Date.now()}`;
	const headers = { "X-Hotbed-Node-Id": `node-${host}`, "X-Hotbed-Host": host };
	const joined = await createClient(ClusterService, client("test-join-secret", headers)).join({});
	await createClient(ClusterService, client(joined.workerToken)).heartbeat(
		create(HeartbeatRequestSchema, {
			clusterId: joined.clusterId,
			resources: create(ResourcesSchema, { arch: "amd64", os: "linux", cpus: 8 }),
		}),
	);
	const res = await SELF.fetch("https://controller.test/ws/worker", {
		headers: { Upgrade: "websocket", Authorization: `Bearer ${joined.workerToken}`, ...headers },
	});
	expect(res.status).toBe(101);
	const ws = res.webSocket!;
	let knowsKinds = false;
	ws.accept();
	ws.addEventListener("message", (ev) => {
		if (typeof ev.data !== "string" || ev.data === "ping" || ev.data === "pong") return;
		const msg = JSON.parse(ev.data) as TunnelDownMessage;
		if (msg.type !== "rpc_req" || !msg.procedure.endsWith("/GetProfile")) return;
		const body = Uint8Array.from(atob(msg.body), (c) => c.charCodeAt(0));
		const { kind } = fromBinary(GetProfileRequestSchema, body);
		const reply = create(CommandProfileSchema, {
			kind: knowsKinds ? kind : ProfileKind.UNSPECIFIED,
			totalSamples: 7n,
		});
		const bytes = toBinary(CommandProfileSchema, reply);
		ws.send(
			JSON.stringify({
				type: "rpc_msg",
				id: msg.id,
				body: btoa(String.fromCharCode(...bytes)),
			} satisfies TunnelUpMessage),
		);
	});
	try {
		const { getProfile } = createClient(WorkspaceService, client("test-owner-secret"));
		const target = { case: "node", value: host } as const;
		await expect(getProfile({ target, kind: ProfileKind.WAIT })).rejects.toThrow(
			`${host}'s worker is too old to profile waits`,
		);
		for (const kind of [ProfileKind.UNSPECIFIED, ProfileKind.CPU]) {
			expect((await getProfile({ target, kind })).totalSamples).toBe(7n);
		}
		knowsKinds = true;
		expect((await getProfile({ target, kind: ProfileKind.WAIT })).kind).toBe(ProfileKind.WAIT);
	} finally {
		ws.close();
	}
});
