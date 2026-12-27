import { env, runInDurableObject } from "cloudflare:test";
import { create } from "@bufbuild/protobuf";
import { describe, it, expect } from "vite-plus/test";
import type { ControllerEnv } from "../src/controller-do.ts";
import type { ControllerStore } from "../src/store/index.ts";
import { address } from "../src/store/d7.ts";
import { D7 } from "../src/d7.ts";
import { D7Api, resource } from "../src/d7-api.ts";
import {
	ActorKind,
	ReviewEventSchema,
	ReviewSchema,
	ReviewVerdict,
	StampSchema,
	type ReviewBridgeNotice,
} from "../src/gen/hotbed/v1/hotbed_pb.ts";
import type { CallerIdentity } from "../src/auth.ts";

const admin: CallerIdentity = {
	role: "owner",
	orgId: "hb",
	orgRole: "admin",
	nodeId: "n",
	login: "a",
	userId: "a",
	hostname: "test",
	authMethod: "bouncer-cookie",
};
const inside = (fn: (store: ControllerStore) => Promise<void>) =>
	runInDurableObject(
		(env as unknown as ControllerEnv).CONTROLLER.getByName("d7-" + crypto.randomUUID()),
		(instance) => fn((instance as unknown as { store: ControllerStore }).store),
	);

function setup(store: ControllerStore) {
	let now = 1000000,
		org = "hb",
		status = "pending",
		proof = 0;
	const calls: Request[] = [];
	const legacy: ReviewBridgeNotice[] = [];
	const approvalUrl = resource + "/links/l/approve?code=" + crypto.randomUUID();
	let send = (req: Request) =>
		Response.json({ id: req.headers.get("Idempotency-Key"), status: "queued" }, { status: 202 });
	const api = new D7Api(
		async (tenant) => {
			if (tenant !== "hb") throw new Error("wrong source");
			return String(++proof);
		},
		async (input, init) => {
			const req = new Request(input, init);
			calls.push(req);
			if (req.url === resource + "/workload")
				return Response.json({ clientId: "https://hotbed.semistrict.com", organizationId: "hb" });
			if (req.url === resource + "/links") return Response.json({ id: "l", status, approvalUrl });
			if (req.url === resource + "/links/l") {
				if (req.method === "DELETE") status = "revoked";
				return Response.json({
					id: "l",
					status,
					organizationId: status === "active" ? "dest" : undefined,
				});
			}
			if (req.headers.get("D7-Link-Id") !== "l") return new Response(null, { status: 403 });
			if (req.method === "POST") return send(req);
			if (req.url.includes("/deliveries/"))
				return Response.json({
					id: decodeURIComponent(new URL(req.url).pathname.split("/").pop()!),
					status: "accepted",
				});
			const tid = decodeURIComponent(new URL(req.url).pathname.split("/").pop()!);
			if (tid === "t3") return new Response(null, { status: 404 });
			if (tid === "ambiguous") return new Response(null, { status: 409 });
			return Response.json({
				id: "moved-" + tid,
				environmentId: "new",
				url: "https://dest.d7.semistrict.com/new/moved-" + encodeURIComponent(tid),
			});
		},
	);
	const restart = () =>
		new D7(
			store.d7,
			api,
			() => org,
			() => now,
			(n) => legacy.push(n),
		);
	const d7 = restart();
	const by = create(StampSchema, { actorKind: ActorKind.USER, at: BigInt(now) });
	store.projects.add("p", [], by);
	const review = store.reviews.add(
		"p",
		create(ReviewSchema, {
			title: "Example",
			requested: { ...by, t3codeThreadId: "mcp:one" },
			implementer: { ...by, t3codeThreadId: "t3" },
		}),
	);
	const submit = (key: string, body = "check") =>
		store.reviews.submitReviewBatch(
			review.id,
			ReviewVerdict.REQUEST_CHANGES,
			body,
			[create(ReviewEventSchema, { path: "file.go", startLine: 20, text: "missing check" })],
			by,
			"https://hotbed.example",
			() => by,
			{ key, request: body },
		);
	return {
		d7,
		calls,
		legacy,
		approvalUrl,
		review,
		by,
		submit,
		restart,
		activate: async () => {
			await d7.connect(admin);
			status = "active";
			await d7.drain();
		},
		posts: () => calls.filter((c) => c.url.includes("/messages")),
		advance: () => {
			now += 90000;
		},
		setSend: (fn: typeof send) => {
			send = fn;
		},
		changeOrg: () => {
			org = "another";
		},
	};
}

describe("D7 Cloud", () => {
	it("recognizes hosted and organization links without trusting lookalike origins", () => {
		for (const url of [
			"https://d7.semistrict.com/threads/env/mcp%3Aone",
			"https://team.d7.semistrict.com/env/mcp%3Aone",
		]) {
			expect(address(url, "mcp:one")).toEqual({ d7: true, environment: "env" });
		}
		for (const origin of ["https://faked7.semistrict.com", "http://d7.semistrict.com"]) {
			expect(address(origin + "/threads/env/thread", "thread").d7).toBe(false);
		}
	});
	it("requires admin consent, keeps the one-use URL private and checks the bound organization", () =>
		inside(async (store) => {
			const f = setup(store);
			await expect(f.d7.connect({ ...admin, orgRole: "member" })).rejects.toThrow(/admin/);
			await expect(f.d7.connect({ ...admin, orgId: "other" })).rejects.toThrow(/organization/i);
			expect(f.calls).toHaveLength(0);
			const check = await f.d7.status(admin, true);
			expect(check.workloadVerified).toBe(true);
			expect(check.status).toBe("disconnected");
			expect(f.calls.map((r) => r.url)).toEqual([resource + "/workload"]);
			expect((await f.d7.connect(admin)).approvalUrl).toBe(f.approvalUrl);
			expect((await f.d7.status(admin)).approvalUrl).toBe("");
			expect(store.meta.get("d7_link")).not.toContain("code=");
			await expect(f.d7.connect(admin)).rejects.toThrow(/Disconnect/);
			expect((await f.d7.disconnect(admin)).status).toBe("revoked");
		}));
	it("pins mixed routing, retries the same notice in FIFO order and polls receipts after restart", () =>
		inside(async (store) => {
			const f = setup(store);
			await f.activate();
			expect((await f.d7.resolve("mcp:one", "old")).url).toBe(
				"https://dest.d7.semistrict.com/new/moved-mcp%3Aone",
			);
			expect(f.calls.at(-1)?.url).toContain("environmentId=old");
			expect((await f.d7.resolve("ambiguous", "")).provider).toBe("unresolved");
			const a = f.submit("first");
			expect(a.notice?.targetT3codeThreadIds).toEqual([]);
			expect(f.submit("first").batch.id).toBe(a.batch.id);
			expect(() => f.submit("first", "changed")).toThrow(/different content/);
			f.submit("second", "next");
			expect(store.reviews.recentBatchesForBridge(0)).toHaveLength(0);
			f.setSend((req) => {
				if (f.posts().length === 1) throw new Error("response lost");
				return Response.json(
					{ id: req.headers.get("Idempotency-Key"), status: "queued" },
					{ status: 202 },
				);
			});
			await f.d7.drain();
			expect(f.posts()).toHaveLength(1);
			expect(f.legacy.map((n) => n.targetT3codeThreadIds)).toEqual([["t3"], ["t3"]]);
			expect(store.reviews.recentBatchesForBridge(0).map((n) => n.targetT3codeThreadIds)).toEqual([
				["t3"],
				["t3"],
			]);
			f.advance();
			await f.restart().drain();
			const posts = f.posts();
			expect(posts).toHaveLength(3);
			const keys = posts.map((p) => p.headers.get("Idempotency-Key"));
			expect(keys[0]).toBeTruthy();
			expect(keys[1]).toBe(keys[0]);
			expect(keys[2]).not.toBe(keys[1]);
			expect(posts[1]!.url).toBe(posts[0]!.url);
			expect(posts[0]!.url).toBe(resource + "/threads/moved-mcp%3Aone/messages?environmentId=new");
			const payload = await posts[0]!.json();
			expect(await posts[1]!.json()).toEqual(payload);
			expect(payload).toMatchObject({
				kind: "notice",
				mode: "queue",
				wake: "always",
				text: expect.stringContaining("file.go 20 — missing check"),
			});
			f.advance();
			await f.restart().drain();
			expect(f.posts()).toHaveLength(3);
			expect(store.d7.hasWork()).toBe(false);
			expect(store.kernel.rows("SELECT status FROM d7_deliveries WHERE thread='mcp:one'")).toEqual([
				{ status: "accepted" },
				{ status: "accepted" },
			]);
		}));
	it("keeps standalone comments off the bridge and cancels pending work before unlink", () =>
		inside(async (store) => {
			const f = setup(store);
			await f.activate();
			const comment = () =>
				store.reviews.addResponse(
					create(ReviewEventSchema, { reviewId: f.review.id, by: f.by, text: "hello" }),
					0n,
					"",
					() => {},
					{ key: "comment", request: "hello" },
				);
			expect(comment().bridgeNotice?.targetT3codeThreadIds).toEqual([]);
			expect(comment().bridgeNotice).toBeUndefined();
			expect(store.d7.hasWork()).toBe(true);
			await f.d7.disconnect(admin);
			await f.restart().drain();
			expect(f.posts()).toHaveLength(0);
			expect(store.d7.hasWork()).toBe(false);
			expect(store.reviews.recentBatchesForBridge(0)).toHaveLength(0);
		}));
	it("never mints for a different tenant or reroutes denied sends", () =>
		inside(async (store) => {
			const f = setup(store);
			await f.activate();
			f.submit("first");
			f.setSend(() => new Response(null, { status: 403 }));
			await f.d7.drain();
			expect(store.d7.lastError()).toContain("403");
			f.submit("second");
			f.changeOrg();
			const count = f.calls.length;
			await f.restart().drain();
			expect(f.calls.length).toBe(count);
			expect(f.legacy.flatMap((n) => n.targetT3codeThreadIds)).toEqual(["t3"]);
		}));
});

it("uses a fresh workload proof on 401, without following redirects", async () => {
	const sent: Request[] = [];
	const api = new D7Api(
		async () => crypto.randomUUID(),
		async (input, init) => {
			const req = new Request(input, init);
			sent.push(req);
			if (sent.length === 1) return new Response(null, { status: 401 });
			return Response.json({
				id: "l",
				status: "pending",
				approvalUrl: resource + "/links/l/approve?code=" + crypto.randomUUID(),
			});
		},
	);
	expect((await api.connect("hb")).id).toBe("l");
	expect(sent.map((r) => r.redirect)).toEqual(["manual", "manual"]);
	expect(sent[0]!.headers.get("Authorization")).not.toBe(sent[1]!.headers.get("Authorization"));
});
