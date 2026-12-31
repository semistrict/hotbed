import { create } from "@bufbuild/protobuf";
import { describe, expect, it } from "vitest";
import type { ControllerContext } from "../src/context.ts";
import type { ControllerEnv } from "../src/controller-do.ts";
import { SandboxScheduler, type SandboxRequest } from "../src/sandboxes.ts";
import { sandboxRoute } from "../src/sandbox-route.ts";
import {
	NodeSchema,
	HeartbeatRequestSchema,
	type SandboxControl,
	CellMoveSchema,
} from "../src/gen/hotbed/v1/hotbed_pb.ts";
import type { ReadonlyNodeView } from "../src/placement.ts";

function worker(id: string, busy: number): ReadonlyNodeView {
	return {
		node: create(NodeSchema, { id, hostname: id }),
		online: true,
		tunnelConnected: true,
		bases: [],
		workspaces: [],
		commands: [],
		hb: create(HeartbeatRequestSchema, {
			cladefsIncarnation: BigInt(id),
			cladefsPeerAddr: "peer-" + id,
			diskRoomBytes: 30n << 30n,
			resources: {
				cpus: 4,
				memoryBytes: 8n << 30n,
				os: "linux",
				arch: "amd64",
				runtimes: ["vm"],
				capabilities: ["move", "http-proxy", "sandbox-v1:image"],
			},
			usage: { cpuBusy: busy },
		}),
	};
}
const spec = {
	image: "image",
	memoryMiB: 4096,
	vcpus: 2,
	network: "public",
	ports: [4747],
	leaseSeconds: 300,
	env: { SECRET: "never-store" },
};
const caller = { owner: "app", org: "org", images: ["image"] };
const id = "f".repeat(32);
function setup() {
	let now = 1800000000000;
	const nodes = [worker("1", 0.8), worker("2", 0.1)];
	const meta = new Map<string, string>();
	const calls: Array<[string, SandboxControl]> = [];
	const fail = new Set<string>();
	const ctrl = {
		now: () => now,
		clusterId: "cluster",
		store: { meta },
		readonlyViews: () => nodes,
		tunnel: {
			isConnected: (node: string) => nodes.some((n) => n.node.id === node && n.tunnelConnected),
			callUnary: async (
				node: string,
				_host: string,
				method: string,
				_schema: unknown,
				r: SandboxControl,
			) => {
				expect(method).toBe("/internal/sandbox");
				calls.push([node, r]);
				if (fail.has(node)) return { status: 503 };
				if (r.operation === "offer")
					return {
						status: 200,
						move: create(CellMoveSchema, { secret: new Uint8Array([99]), cell: 1n }),
					};
				return { status: r.operation === "stop" ? 204 : 200 };
			},
		},
	};
	const s = new SandboxScheduler(ctrl as unknown as ControllerContext);
	const request = (op: string, body: object = {}, more: Partial<SandboxRequest> = {}) =>
		s.handle({ caller, id, op, body: JSON.stringify(body), port: 0, ...more });
	return {
		request,
		meta,
		nodes,
		calls,
		fail,
		advance: (ms: number) => {
			now += ms;
		},
		s,
	};
}
describe("sandbox leases", () => {
	it("places by load, isolates callers and ports, and renews without recording secrets", async () => {
		const { request, meta, calls, advance } = setup();
		const created = await request("create", spec);
		expect(created.status).toBe(200);
		expect(calls[0][0]).toBe("2");
		expect(calls[0][1].spec?.env.SECRET).toBe("never-store");
		expect(JSON.stringify([...meta])).not.toContain("never-store");
		expect((await request("create", spec)).status).toBe(409);
		expect((await request("inspect", {}, { caller: { ...caller, owner: "other" } })).status).toBe(
			410,
		);
		expect((await request("ports", {}, { port: 80 })).status).toBe(403);
		expect((await request("ports", {}, { port: 4747 })).route?.node).toBe("2");
		advance(200000);
		expect((await request("renew", { leaseSeconds: 300 })).expiresAt).toBe(1800000500000);
		advance(101000);
		expect((await request("inspect")).status).toBe(200);
		advance(200000);
		expect((await request("exec")).status).toBe(410);
		expect((await request("stop")).status).toBe(204);
	});
	it("rejects bad images and network policy, skips unsupported nodes and retries only refused capacity", async () => {
		const { request, nodes, fail, calls } = setup();
		for (const bad of [
			{ image: "elsewhere" },
			{ network: "lan" },
			{ ports: [80] },
			{ ports: [65536] },
			{ vcpus: 0 },
			{ leaseSeconds: 9000 },
		])
			expect((await request("create", { ...spec, ...bad })).status).toBe(422);
		fail.add("2");
		nodes[0].node.draining = true;
		expect((await request("create", spec)).status).toBe(503);
		nodes[0].node.draining = false;
		expect((await request("create", spec)).status).toBe(200);
		expect(calls.map((c) => c[0])).toEqual(["2", "2", "1"]);
	});
	it("reserves before source shutdown, forwards the disk offer once, and switches the same handle", async () => {
		const { request, nodes, calls } = setup();
		await request("create", spec);
		nodes[1].tunnelConnected = false;
		expect((await request("migrate")).status).toBe(503);
		expect((await request("exec")).status).toBe(503);
		nodes[1].tunnelConnected = true;
		nodes[0].hb!.resources!.arch = "arm64";
		expect((await request("migrate")).status).toBe(422);
		nodes[0].hb!.resources!.arch = "amd64";
		expect((await request("migrate", { env: { NEW: "boot" } })).status).toBe(200);
		expect(calls.map(([n, c]) => n + "/" + c.operation)).toEqual([
			"2/create",
			"1/reserve",
			"2/offer",
			"1/receive",
			"2/stop",
		]);
		expect(calls[3][1].move?.cell).toBe(1n);
		expect(calls[3][1].spec?.env).toEqual({ NEW: "boot" });
		expect((await request("exec")).route).toMatchObject({ node: "1", name: calls[0][1].name });
		expect((await request("stop")).status).toBe(204);
		expect((await request("inspect")).status).toBe(410);
	});
	it("authenticates before routing, preserves the query, and removes control headers in both directions", async () => {
		const { s } = setup();
		const key = "d".repeat(64);
		const digest = Array.from(
			new Uint8Array(await crypto.subtle.digest("SHA-256", new TextEncoder().encode(key))),
			(b) => b.toString(16).padStart(2, "0"),
		).join("");
		const forwarded: Request[] = [];
		const capture = (r: Request) => {
			forwarded.push(r);
			return new Response(null, {
				status: 410,
				headers: { "X-Sandbox-State": "gone", "Set-Cookie": "wrong=1" },
			});
		};
		const env = {
			SANDBOX_CLIENTS: JSON.stringify({ [digest]: caller }),
			CONTROLLER: { getByName: () => ({ sandbox: (r: SandboxRequest) => s.handle(r) }) },
			WORKER_TUNNEL: { getByName: () => ({ handleProxyHttpRequest: capture, fetch: capture }) },
		} as unknown as ControllerEnv;
		const call = (suffix: string, headers: Record<string, string> = {}, body?: string) => {
			const url = new URL("https://example.org/v1/sandboxes/" + id + "/" + suffix);
			return sandboxRoute(
				new Request(url, {
					headers: { "X-Sandbox-Key": key, ...headers },
					method: body ? "POST" : "GET",
					body,
				}),
				url,
				env,
			);
		};
		expect((await call("inspect", { "X-Sandbox-Key": "x" })).status).toBe(403);
		expect((await call("inspect")).headers.get("X-Sandbox-State")).toBe("gone");
		expect(await (await call("create", {}, JSON.stringify(spec))).json()).toMatchObject({
			id,
			state: "running",
		});
		const res = await call("ports/4747/a?q=b%2Fc", {
			"X-Browsish-Example": "ok",
			"X-Sandbox-State": "gone",
		});
		expect(res.status).toBe(410);
		expect(res.headers.has("X-Sandbox-State")).toBe(false);
		expect(res.headers.has("Set-Cookie")).toBe(false);
		expect(forwarded[0].url).toMatch(/\/4747\/a\?q=b%2Fc$/);
		expect(forwarded[0].headers.has("X-Sandbox-Key")).toBe(false);
		expect(forwarded[0].headers.get("X-Browsish-Example")).toBe("ok");
		expect(forwarded[0].redirect).toBe("manual");
		await call("ports/4747/upgrade", { Upgrade: "websocket" });
		expect(forwarded[1].headers.get("Upgrade")).toBe("websocket");
		await call("exec?ignored", {}, "{}");
		expect(forwarded[2].url.endsWith("/80/exec")).toBe(true);
	});
});
