import { D7Dispatch } from "../src/d7-dispatch.ts";
import { QuestionBridgeHub, type QuestionBridgeDownMessage } from "../src/question-bridge.ts";
import {
	D7LinkSchema,
	PromptSchema,
	AnswerSchema,
	QuestionState,
	MemoryBridgeNoticeSchema,
	AgentBridgeNoticeSchema,
	AgentMessageBridgeNoticeSchema,
	CIFailureBridgeNoticeSchema,
	FailureWatchSchema,
	JobFailureSchema,
	ThreadLaunchState,
} from "../src/gen/hotbed/v1/hotbed_pb.ts";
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

function eventFixture(store: ControllerStore) {
	const { by } = setup(store);
	let now = Number(by.at);
	const link = create(D7LinkSchema, {
		status: "active",
		id: "l",
		organizationId: "dest",
		notifications: true,
		launches: true,
	});
	store.d7.save(link, "hb");
	const events = store.d7.events;
	const calls: Request[] = [];
	const legacy: QuestionBridgeDownMessage[] = [];
	const state = { ready: false, lose: false, run: "r", current: true, checks: 0, accepted: false };
	const api = new D7Api(
		async (org) => {
			if (org !== "hb") throw new Error("unexpected source");
			return crypto.randomUUID();
		},
		async (input, init) => {
			const req = new Request(input, init);
			calls.push(req);
			if (req.headers.get("D7-Link-Id") !== "l") return new Response(null, { status: 403 });
			const path = new URL(req.url).pathname;
			if (path.includes("/deliveries/")) {
				const id = decodeURIComponent(path.split("/deliveries/")[1]!.split("/")[0]!);
				if (req.method === "DELETE") return Response.json({ id, status: "cancelled" });
				if (state.accepted)
					return Response.json({ id, status: "accepted", threadId: "new", environmentId: "env" });
				return Response.json({
					id,
					status: "queued",
					validationRequired: state.ready && req.method === "GET",
				});
			}
			if (req.method === "POST") {
				if (state.lose) {
					state.lose = false;
					throw new Error("response lost");
				}
				return Response.json(
					{ id: req.headers.get("Idempotency-Key"), status: "queued" },
					{ status: 202 },
				);
			}
			const id = path.split("/").pop()!;
			if (id === "t3") return new Response(null, { status: 404 });
			return Response.json({
				id,
				environmentId: "env",
				url: "https://dest.d7.semistrict.com/env/" + id,
				activeRunId: state.run || null,
			});
		},
	);
	const dispatch = () =>
		new D7Dispatch(
			store,
			api,
			() => now,
			(f) => legacy.push(f),
			async (f) => {
				state.checks++;
				return (
					state.current && f.headSha === "a".repeat(40) && f.url === "https://github.com/a/b/pull/7"
				);
			},
		);
	function answer(thread = "th", silent = false, dismissed = false) {
		const [q] = store.questions.add(
			"p",
			"",
			[create(PromptSchema, { question: "Which option?" })],
			null,
			by,
			undefined,
			thread,
			silent,
		);
		return store.questions.change(q!.id, dismissed ? "dismissed" : "answered", by, (item) => {
			item.state = dismissed ? QuestionState.DISMISSED : QuestionState.ANSWERED;
			if (dismissed) item.dismissed = by;
			else {
				item.answer = create(AnswerSchema, { notes: "Use the desktop" });
				item.answered = by;
			}
		});
	}
	return {
		state,
		by,
		link,
		events,
		calls,
		legacy,
		answer,
		now: () => now,
		step: (ms = 0) => {
			now += ms;
			return dispatch().step(link);
		},
		posts: () => calls.filter((c) => c.headers.has("Idempotency-Key")),
		validations: () => calls.filter((c) => c.url.endsWith("/validate")),
		cancels: () => calls.filter((c) => c.method === "DELETE"),
	};
}
describe("D7 direct notifications", () => {
	it("queues without an asking session, waits for desktop readiness, renews and cancels on handling", () =>
		inside(async (store) => {
			const t = eventFixture(store);
			const q = t.answer();
			expect(await t.step(4999)).toBe(false);
			await t.step(1);
			expect(await t.posts()[0]!.json()).toEqual({
				kind: "notice",
				mode: "queue",
				event: "question",
				wake: "idle",
				text: expect.stringContaining("Use the desktop"),
			});
			await t.step(5000);
			expect(t.validations()).toHaveLength(0);
			t.state.ready = true;
			await t.step(5000);
			await t.step(31000);
			expect(t.validations()).toHaveLength(2);
			expect(t.validations()[0]!.body).toBeNull();
			store.questions.change(q.id, "handled", t.by, (x) => {
				x.state = QuestionState.HANDLED;
			});
			await t.step();
			expect(t.cancels()).toHaveLength(1);
			expect(t.events.hasWork()).toBe(false);
		}));
	it("recovers a lost POST before cancelling a reopened answer, without resubmitting new content", () =>
		inside(async (store) => {
			const t = eventFixture(store);
			const q = t.answer();
			t.state.lose = true;
			await t.step(5000);
			store.questions.reopen(q.id, t.by, (x) => {
				x.state = QuestionState.OPEN;
			});
			await t.step();
			const [a, b] = t.posts();
			expect(a!.headers.get("Idempotency-Key")).toBe(b!.headers.get("Idempotency-Key"));
			expect(await a!.text()).toBe(await b!.text());
			expect(t.cancels()).toHaveLength(1);
			expect(t.validations()).toHaveLength(0);
			expect(t.events.hasWork()).toBe(false);
		}));
	it("respects suppressed answers, still delivers dismissals and keeps T3 snapshots separate", () =>
		inside(async (store) => {
			const t = eventFixture(store);
			const silent = t.answer("th", true);
			const dismissed = t.answer("th", true, true);
			const old = t.answer("t3");
			await t.step(5000);
			await t.step();
			expect(t.posts()).toHaveLength(1);
			expect(await t.posts()[0]!.text()).toContain("dismissed");
			expect(t.legacy).toHaveLength(1);
			const hub = new QuestionBridgeHub({} as DurableObjectState, t.events, t.now);
			const frames: QuestionBridgeDownMessage[] = [];
			hub.sendSnapshot(
				{
					readyState: WebSocket.OPEN,
					send: (v: string) => frames.push(JSON.parse(v)),
				} as unknown as WebSocket,
				[old, dismissed, silent],
			);
			expect(frames).toMatchObject([{ type: "snapshot", questions: [{ id: old.id }] }]);
			store.questions.change(dismissed.id, "deleted", t.by, (x) => {
				x.state = QuestionState.DELETED;
			});
			await t.step();
			expect(t.cancels()).toHaveLength(1);
		}));
	it("preserves review-only grants and validates the workspace approval URL", () =>
		inside(async (store) => {
			const t = eventFixture(store);
			const path = "/api/v1/links/l/approve";
			const api = (host: string) =>
				new D7Api(
					async () => crypto.randomUUID(),
					async () =>
						Response.json({
							id: "l",
							status: "active",
							organizationId: "dest",
							managementUrl: "https://" + host + path,
						}),
				);
			const old = await api("org.d7.semistrict.com").status("hb", "l");
			expect(old.notifications).toBe(false);
			expect(old.launches).toBe(false);
			store.d7.save(create(D7LinkSchema, old), "hb");
			t.answer();
			expect(t.events.hasWork()).toBe(false);
			await expect(api("org.d7.semistrict.com.example").status("hb", "l")).rejects.toThrow();
		}));
	it("pins updates to the same active run, coalesces revisions and drops changes after a run switch", () =>
		inside(async (store) => {
			const t = eventFixture(store);
			for (const revision of [1n, 2n]) {
				t.events.memory(
					create(MemoryBridgeNoticeSchema, {
						memory: { id: 4, revision, summary: "summary" + revision },
						event: "created",
						targets: [{ ref: "p/4", t3codeThreadId: "th" }],
					}),
					t.now(),
				);
				await t.step();
			}
			await t.step();
			await t.step(5000);
			expect(t.posts()).toHaveLength(1);
			expect(await t.posts()[0]!.json()).toMatchObject({
				event: "memory",
				wake: "running",
				runId: "r",
				text: expect.stringContaining("summary2"),
			});
			t.events.agent(
				create(AgentBridgeNoticeSchema, {
					agent: { id: 1, revision: 1n, slug: "app" },
					event: "updated",
					targets: [{ isSelf: true, t3codeThreadId: "other" }],
				}),
				t.now(),
			);
			await t.step();
			t.state.run = "next";
			await t.step(5000);
			await t.step();
			expect(t.posts()).toHaveLength(1);
		}));
	it("deduplicates direct messages and preserves external intervention policy", () =>
		inside(async (store) => {
			const t = eventFixture(store);
			const m = create(AgentMessageBridgeNoticeSchema, {
				message: { id: 1, body: "hello", targetT3codeThreadId: "th" },
			});
			t.events.message(m);
			t.events.message(m);
			t.events.intervention({
				commandId: "c",
				seq: 1,
				kind: "pause",
				sessionId: "s",
				t3codeThreadId: "th",
				argv: "run",
				by: "user",
				comment: "hold",
				diagnosed: false,
				at: t.now(),
			});
			await t.step();
			await t.step(5000);
			await t.step();
			expect(t.posts()).toHaveLength(2);
			expect(await t.posts()[0]!.json()).toMatchObject({ event: "agent_message", wake: "always" });
			expect(await t.posts()[1]!.json()).toMatchObject({
				event: "intervention",
				wake: "idle",
				text: expect.stringContaining("hold"),
			});
		}));
	it.each(["head", "attempt", "expiry"])(
		"checks every grouped CI failure before validation and cancels on changed %s",
		(reason) =>
			inside(async (store) => {
				const t = eventFixture(store);
				const sha = "a".repeat(40);
				store.kernel.exec(
					"INSERT INTO ci_github_webhooks(id,project,github_repo,secret,created_at,updated_at) VALUES ('hook','p','a/b','',0,0)",
				);
				store.kernel.exec(
					"INSERT INTO ci_runs(id,project,workflow_name,workflow_yaml,status,created_at,github_repo,github_pr_number,sha,webhook_id) VALUES ('run','p','build','','completed',0,'a/b',7,?,'hook')",
					sha,
				);
				for (const jobId of ["one", "two"]) {
					store.kernel.exec(
						"INSERT INTO ci_jobs(id,run_id,job_key,name,status,conclusion) VALUES (?,'run',?,?,'completed','failure')",
						jobId,
						jobId,
						jobId,
					);
					t.events.ci(
						create(CIFailureBridgeNoticeSchema, {
							candidateThreadIds: ["th"],
							githubRepo: "a/b",
							githubPrNumber: 7,
							sha,
							runId: "run",
							jobId,
							jobName: jobId,
							attempt: 1,
						}),
						t.now(),
					);
				}
				expect(await t.step(29999)).toBe(false);
				await t.step(1);
				expect(t.posts()).toHaveLength(1);
				expect(await t.posts()[0]!.json()).toMatchObject({
					event: "ci_failure",
					text: expect.stringContaining("two"),
					pullRequest: { headSha: sha },
				});
				t.state.ready = true;
				await t.step(5000);
				expect(t.validations()).toHaveLength(1);
				if (reason === "head") t.state.current = false;
				if (reason === "attempt") store.kernel.exec("UPDATE ci_jobs SET attempt=2 WHERE id='two'");
				await t.step(reason === "expiry" ? 300000 : 31000);
				expect(t.cancels()).toHaveLength(1);
				expect(t.validations()).toHaveLength(1);
				expect(t.state.checks).toBe(reason === "head" ? 2 : 1);
			}),
	);
	it("keeps launches off the daemon, supersedes stale jobs and records the accepted thread", () =>
		inside(async (store) => {
			const t = eventFixture(store);
			const w = create(FailureWatchSchema, {
				name: "nightly",
				job: { case: "schedule", value: "night" },
				d7Thread: "th",
				d7Environment: "env",
				d7LinkId: "l",
				base: "origin/main",
			});
			const watches = store.failureWatches;
			watches.put(w);
			const queue = (runId: string) =>
				watches.queue(w, create(JobFailureSchema, { runId, at: BigInt(t.now()) }));
			queue("one");
			await t.step();
			expect(watches.claim("", t.now())).toBeUndefined();
			expect(t.posts()[0]!.url).toBe(resource + "/threads");
			expect(await t.posts()[0]!.json()).toMatchObject({
				threadId: "th",
				environmentId: "env",
				base: "origin/main",
			});
			const second = queue("two");
			t.state.lose = true;
			await t.step();
			await t.step();
			expect(t.cancels()).toHaveLength(1);
			await t.step(5000);
			expect(t.posts()).toHaveLength(3);
			expect(t.posts()[1]!.headers.get("Idempotency-Key")).toBe(
				t.posts()[2]!.headers.get("Idempotency-Key"),
			);
			expect(await t.posts()[1]!.text()).toBe(await t.posts()[2]!.text());
			t.state.ready = true;
			await t.step(5000);
			expect(t.validations()).toHaveLength(1);
			t.state.accepted = true;
			await t.step(5000);
			expect(watches.getLaunch(second.id)).toMatchObject({
				state: ThreadLaunchState.STARTED,
				threadId: "new",
				threadUrl: "https://dest.d7.semistrict.com/env/new",
			});
			const third = queue("three");
			store.d7.save(create(D7LinkSchema, { ...t.link, status: "revoked" }), "hb");
			expect(watches.getLaunch(third.id).state).toBe(ThreadLaunchState.FAILED);
			expect(t.events.hasWork()).toBe(false);
		}));
	it("recovers when a thread moved from legacy T3 Code to a new D7 environment", () =>
		inside(async (store) => {
			let now = 1_000_000;
			const calls: Request[] = [];
			const legacy: QuestionBridgeDownMessage[] = [];
			const legacyReviews: ReviewBridgeNotice[] = [];
			const link = create(D7LinkSchema, {
				id: "l",
				status: "active",
				organizationId: "dest",
				notifications: true,
				launches: true,
			});
			store.d7.save(link, "hb");
			const by = create(StampSchema, { actorKind: ActorKind.USER, at: BigInt(now) });
			store.projects.add("p", [], by);
			// Thread was previously seen with a legacy https://app.t3.codes URL carrying
			// the old T3 Code environment ID, before the host moved to D7 ("d7-env").
			store.sessions.start(
				"s-old",
				"hotbed-fixer",
				"p",
				{
					id: "th-migrated",
					url: "https://app.t3.codes/threads/legacy-t3-env/th-migrated",
				},
				now,
			);
			const api = new D7Api(
				async () => "tok",
				async (input, init) => {
					const req = new Request(input, init);
					calls.push(req);
					const u = new URL(req.url);
					if (req.method === "POST") {
						return Response.json(
							{ id: req.headers.get("Idempotency-Key"), status: "accepted" },
							{ status: 202 },
						);
					}
					if (u.pathname.endsWith("/threads/th-migrated")) {
						const envParam = u.searchParams.get("environmentId") ?? "";
						if (envParam === "legacy-t3-env") {
							return new Response(null, { status: 404 });
						}
						return Response.json({
							id: "th-migrated",
							environmentId: "d7-env",
							url: "https://dest.d7.semistrict.com/d7-env/th-migrated",
						});
					}
					return new Response(null, { status: 404 });
				},
			);
			const dispatch = new D7Dispatch(
				store,
				api,
				() => now,
				(f) => legacy.push(f),
				async () => true,
			);
			const d7 = new D7(
				store.d7,
				api,
				() => "hb",
				() => now,
				(n) => legacyReviews.push(n),
				dispatch,
			);

			// 1. Agent message enqueues with stale legacy env hint, gets 404 with
			//    environmentId=legacy-t3-env, retries without env hint, delivers via
			//    D7 (never falls back to legacy bridge), and saves d7-env in d7_bindings.
			const notice = create(AgentMessageBridgeNoticeSchema, {
				agentSlug: "hotbed-fixer",
				agentName: "Hotbed Fixer",
				message: {
					id: 270,
					agentId: 1,
					targetT3codeThreadId: "th-migrated",
					body: "New issue on board #20684",
					createdAt: BigInt(now),
				},
			});
			expect(store.d7.events.message(notice)).toBe(true);
			await dispatch.step(link);
			expect(legacy).toHaveLength(0);
			const posts = calls.filter((c) => c.method === "POST");
			expect(posts).toHaveLength(1);
			expect(posts[0]!.url).toBe(resource + "/threads/th-migrated/messages?environmentId=d7-env");
			expect(store.d7.target("th-migrated")).toEqual({ known: true, environment: "d7-env" });

			// 2. Subsequent D7.resolve without explicit env hits d7-env directly, while
			//    an explicit wrong --environment-id still returns unresolved.
			const resolved = await d7.resolve("th-migrated", "");
			expect(resolved.provider).toBe("d7");
			expect(resolved.environmentId).toBe("d7-env");
			const explicitWrong = await d7.resolve("th-migrated", "legacy-t3-env");
			expect(explicitWrong.provider).toBe("unresolved");

			// 3. Reviews (D7.process) also recover when an unclassified review row
			//    starts with a stale legacy environment hint.
			store.sessions.start(
				"s-rev",
				"reviewer",
				"p",
				{
					id: "th-migrated",
					url: "https://app.t3.codes/threads/legacy-t3-env/th-migrated",
				},
				now + 1,
			);
			store.kernel.exec("DELETE FROM d7_bindings WHERE thread='th-migrated'");
			const rev = store.reviews.add(
				"p",
				create(ReviewSchema, {
					title: "Migrated review",
					requested: { ...by, t3codeThreadId: "th-migrated" },
				}),
			);
			store.reviews.submitReviewBatch(
				rev.id,
				ReviewVerdict.APPROVE,
				"LGTM",
				[],
				by,
				"https://hotbed.example",
				() => by,
				{ key: "migrated-rev", request: "LGTM" },
			);
			await d7.drain();
			expect(legacyReviews).toHaveLength(0);
			expect(calls.filter((c) => c.method === "POST")).toHaveLength(2);
			expect(store.d7.target("th-migrated")).toEqual({ known: true, environment: "d7-env" });
		}));
});
