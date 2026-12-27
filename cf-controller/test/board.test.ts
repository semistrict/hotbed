import { env, runInDurableObject } from "cloudflare:test";
import { create } from "@bufbuild/protobuf";
import { describe, expect, it } from "vitest";
import { INTERNAL_AUTH_HEADER, INTERNAL_ORG_HEADER, type CallerIdentity } from "../src/auth.ts";
import type { ControllerDO, ControllerEnv } from "../src/controller-do.ts";
import {
	CheckpointSchema,
	CommandSchema,
	CommandState,
	PushEventsRequestSchema,
} from "../src/gen/hotbed/v1/hotbed_pb.ts";
import type { ControllerContext } from "../src/context.ts";
import type { TestOverrides } from "../src/test-harness.ts";

function ownerCaller(login = "ramon@echophase.com", orgId = "org_board_test"): CallerIdentity {
	return {
		role: "owner",
		nodeId: `user:${login}`,
		hostname: login,
		login,
		userId: `user_${login}`,
		orgId,
		orgRole: "admin",
		authMethod: "bouncer-token",
	};
}

function memberCaller(login = "alice@echophase.com", orgId = "org_board_test"): CallerIdentity {
	return {
		role: "owner",
		nodeId: `user:${login}`,
		hostname: login,
		login,
		userId: `user_${login}`,
		orgId,
		orgRole: "member",
		authMethod: "bouncer-token",
	};
}

async function rpc<T = Record<string, unknown>>(
	doName: string,
	proc: string,
	body: Record<string, unknown>,
	caller: CallerIdentity = ownerCaller(),
): Promise<{ status: number; data: T }> {
	const testEnv = env as unknown as ControllerEnv;
	const stub = testEnv.CONTROLLER.getByName(doName);
	const res = await stub.handleHttpRequest(
		new Request(`https://controller.test${proc}`, {
			method: "POST",
			headers: {
				"Content-Type": "application/json",
				[INTERNAL_AUTH_HEADER]: JSON.stringify(caller),
				[INTERNAL_ORG_HEADER]: caller.orgId,
			},
			body: JSON.stringify(body),
		}),
	);
	const data = (await res.json()) as T;
	return { status: res.status, data };
}

async function doHttp(
	doName: string,
	path: string,
	init: RequestInit = {},
	caller?: CallerIdentity,
): Promise<Response> {
	const testEnv = env as unknown as ControllerEnv;
	const stub = testEnv.CONTROLLER.getByName(doName);
	const headers = new Headers(init.headers);
	if (caller) {
		headers.set(INTERNAL_AUTH_HEADER, JSON.stringify(caller));
		headers.set(INTERNAL_ORG_HEADER, caller.orgId);
	}
	return stub.handleHttpRequest(
		new Request(`https://controller.test${path}`, { ...init, headers }),
	);
}

async function seedProject(doName: string, name: string): Promise<void> {
	const res = await rpc(doName, "/hotbed.v1.ClusterService/AddProject", {
		name,
		repos: [`https://github.com/org/${name}.git`],
	});
	expect(res.status).toBe(200);
}

async function advanceClock(doName: string, ms: number): Promise<void> {
	const testEnv = env as unknown as ControllerEnv;
	const stub = testEnv.CONTROLLER.getByName(doName);
	await runInDurableObject(stub, (instance: ControllerDO) => {
		(instance as unknown as { test: TestOverrides }).test.nowOffsetMs += ms;
	});
}

async function tickBoard(doName: string): Promise<void> {
	const testEnv = env as unknown as ControllerEnv;
	const stub = testEnv.CONTROLLER.getByName(doName);
	await runInDurableObject(stub, async (instance: ControllerDO) => {
		await instance.runMaintenance();
	});
}

describe("BoardService", () => {
	it("supports threads, replies, after precondition, edits, revisions, labels CAS, reactions, mentions, and schemas", async () => {
		const doName = "board-core-test";
		await seedProject(doName, "hotbed");
		const ramon = ownerCaller("ramon@echophase.com");
		const alice = memberCaller("alice@echophase.com");

		// Post a root message with a built-in git-commit@1 block and labels
		const sha = "0123456789abcdef0123456789abcdef01234567";
		const postText = [
			"Shipped native board!",
			"",
			"```json#git-commit@1",
			`{"sha":"${sha}","title":"feat: native board"}`,
			"```",
		].join("\n");
		const p1 = await rpc<{ message: { id: string; revision: string; blocks: unknown[] } }>(
			doName,
			"/hotbed.v1.BoardService/PostBoardMessage",
			{
				project: "hotbed",
				text: postText,
				labels: { status: "open", area: "controller" },
				idempotencyKey: "k-post-1",
			},
			ramon,
		);
		expect(p1.status).toBe(200);
		expect(p1.data.message.id).toBe("1");
		expect(p1.data.message.revision).toBe("1");
		expect(p1.data.message.blocks).toHaveLength(1);

		// Idempotent replay returns same message
		const p1Dup = await rpc<{ message: { id: string } }>(
			doName,
			"/hotbed.v1.BoardService/PostBoardMessage",
			{
				project: "hotbed",
				text: postText,
				idempotencyKey: "k-post-1",
			},
			ramon,
		);
		expect(p1Dup.status).toBe(200);
		expect(p1Dup.data.message.id).toBe("1");

		// Reply mentioning @ramon with afterId precondition
		const r1 = await rpc<{
			message: { id: string };
			mentions: Array<{ actor?: { handle: string } }>;
		}>(
			doName,
			"/hotbed.v1.BoardService/PostBoardMessage",
			{
				re: "1",
				text: "Looks great @ramon!",
				afterId: "1",
			},
			alice,
		);
		expect(r1.status).toBe(200);
		expect(r1.data.message.id).toBe("2");
		expect(r1.data.mentions[0]?.actor?.handle).toBe("ramon");

		// Stale afterId precondition fails with conflict
		const staleReply = await rpc(
			doName,
			"/hotbed.v1.BoardService/PostBoardMessage",
			{ re: "1", text: "stale", afterId: "1" },
			alice,
		);
		expect(staleReply.status).not.toBe(200);

		// Conditional label CAS
		const badCas = await rpc(
			doName,
			"/hotbed.v1.BoardService/LabelBoardMessage",
			{
				id: "1",
				set: { status: "shipped" },
				ifEquals: { status: "closed" },
			},
			ramon,
		);
		expect(badCas.status).not.toBe(200);

		const okCas = await rpc<{ labels: Record<string, string> }>(
			doName,
			"/hotbed.v1.BoardService/LabelBoardMessage",
			{
				id: "1",
				set: { status: "shipped" },
				ifEquals: { status: "open" },
			},
			ramon,
		);
		expect(okCas.status).toBe(200);
		expect(okCas.data.labels.status).toBe("shipped");

		// Emoji reaction normalization (thumbsup and 👍 both canonicalize to thumbs_up)
		const react1 = await rpc<{
			reactions: Array<{ emoji: string; actors: string[] }>;
		}>(doName, "/hotbed.v1.BoardService/ReactBoardMessage", { id: "1", emoji: "thumbsup" }, alice);
		expect(react1.status).toBe(200);
		expect(react1.data.reactions[0]?.emoji).toBe("thumbs_up");
		expect(react1.data.reactions[0]?.actors).toHaveLength(1);

		const react2 = await rpc<{
			reactions: Array<{ emoji: string; actors: string[] }>;
		}>(doName, "/hotbed.v1.BoardService/ReactBoardMessage", { id: "1", emoji: "👍" }, ramon);
		expect(react2.status).toBe(200);
		expect(react2.data.reactions[0]?.emoji).toBe("thumbs_up");
		expect(react2.data.reactions[0]?.actors).toHaveLength(2);

		// Edit with revision check
		const badEdit = await rpc(
			doName,
			"/hotbed.v1.BoardService/EditBoardMessage",
			{ id: "1", text: "updated", ifRevision: 99 },
			ramon,
		);
		expect(badEdit.status).not.toBe(200);

		const okEdit = await rpc<{ message: { revision: string } }>(
			doName,
			"/hotbed.v1.BoardService/EditBoardMessage",
			{ id: "1", text: "Shipped native board v2!", ifRevision: 1 },
			ramon,
		);
		expect(okEdit.status).toBe(200);
		expect(Number(okEdit.data.message.revision)).toBeGreaterThan(1);

		// Custom schema registration & validation
		const schemaRes = await rpc<{ schema: { id: string } }>(
			doName,
			"/hotbed.v1.BoardService/CreateBoardSchema",
			{
				name: "bench-result",
				version: 1,
				description: "Benchmark timing",
				schemaJson: JSON.stringify({
					type: "object",
					properties: { p95Ms: { type: "number", minimum: 0 } },
					required: ["p95Ms"],
				}),
			},
			ramon,
		);
		expect(schemaRes.status).toBe(200);
		expect(schemaRes.data.schema.id).toBe("bench-result@1");

		const badBlock = await rpc(
			doName,
			"/hotbed.v1.BoardService/PostBoardMessage",
			{
				project: "hotbed",
				text: '```json#bench-result@1\n{"p95Ms": -5}\n```',
			},
			ramon,
		);
		expect(badBlock.status).not.toBe(200);

		const goodBlock = await rpc<{
			message: { id: string; blocks: Array<{ schema: string; version: number }> };
		}>(
			doName,
			"/hotbed.v1.BoardService/PostBoardMessage",
			{
				project: "hotbed",
				text: '```json#bench-result@1\n{"p95Ms": 12.5}\n```',
			},
			ramon,
		);
		expect(goodBlock.status).toBe(200);
		expect(goodBlock.data.message.blocks[0]?.schema).toBe("bench-result");
		expect(goodBlock.data.message.blocks[0]?.version).toBe(1);

		// Delete message with reply leaves tombstone
		const delRes = await rpc<{ deleted: boolean }>(
			doName,
			"/hotbed.v1.BoardService/DeleteBoardMessage",
			{ id: "1" },
			ramon,
		);
		expect(delRes.status).toBe(200);
		expect(delRes.data.deleted).toBe(true);

		// List threads & check project counts in Snapshot
		const snap = await rpc<{
			projects: Array<{ name: string; boardThreads?: number }>;
		}>(doName, "/hotbed.v1.ClusterService/GetSnapshot", {}, ramon);
		expect(snap.status).toBe(200);
		const hp = snap.data.projects.find((p) => p.name === "hotbed");
		expect(hp?.boardThreads).toBe(1);
	});

	it("supports task DAG, claims held by identity, renew preserving original lease, expiry, auto-hold on non-owner edit, and cycle rejection", async () => {
		const doName = "board-tasks-test";
		await seedProject(doName, "cladefs");
		const ramon = ownerCaller("ramon@echophase.com");
		const alice = memberCaller("alice@echophase.com");

		// Batch create 2 tasks: b needs a
		const batch = await rpc<{
			tasks: Array<{ id: string; task: { state: string; needs: string[] } }>;
		}>(
			doName,
			"/hotbed.v1.BoardService/BatchCreateBoardTasks",
			{
				project: "cladefs",
				idempotencyKey: "plan-1",
				tasks: [
					{ key: "a", text: "Task A: build index" },
					{ key: "b", text: "Task B: run query", needs: [{ key: "a" }] },
				],
			},
			ramon,
		);
		expect(batch.status).toBe(200);
		expect(batch.data.tasks).toHaveLength(2);
		const taskAId = batch.data.tasks[0].id;
		const taskBId = batch.data.tasks[1].id;
		expect(batch.data.tasks[0].task.state).toBe("BOARD_TASK_STATE_READY");
		expect(batch.data.tasks[1].task.state).toBe("BOARD_TASK_STATE_WAITING");

		// Regression test for issue #19: BatchCreateBoardTasks with an existing task
		// ID (int64 -> BigInt) alongside an internal plan key in `needs` must not
		// fail JSON.stringify digesting with "Do not know how to serialize a BigInt".
		const mixedBatch = await rpc<{
			tasks: Array<{ id: string; task: { state: string; needs: string[] } }>;
		}>(
			doName,
			"/hotbed.v1.BoardService/BatchCreateBoardTasks",
			{
				project: "cladefs",
				idempotencyKey: "plan-mixed-needs",
				tasks: [
					{ key: "c", text: "Task C: depends on existing A", needs: [{ id: taskAId }] },
					{
						key: "d",
						text: "Task D: depends on existing A and plan key c",
						needs: [{ id: taskAId }, { key: "c" }],
					},
				],
			},
			ramon,
		);
		expect(mixedBatch.status).toBe(200);
		expect(mixedBatch.data.tasks).toHaveLength(2);
		expect(mixedBatch.data.tasks[0].task.state).toBe("BOARD_TASK_STATE_WAITING");
		expect(mixedBatch.data.tasks[0].task.needs).toEqual([taskAId]);
		expect(mixedBatch.data.tasks[1].task.state).toBe("BOARD_TASK_STATE_WAITING");
		expect(mixedBatch.data.tasks[1].task.needs).toEqual([taskAId, mixedBatch.data.tasks[0].id]);

		// Cycle rejection: A cannot need B
		const cycle = await rpc(
			doName,
			"/hotbed.v1.BoardService/SetBoardTaskNeeds",
			{ id: taskAId, needs: [taskBId] },
			ramon,
		);
		expect(cycle.status).not.toBe(200);

		// Claim Task A with custom 120s lease
		const claim = await rpc<{
			task: { task: { state: string } };
			claim: { epoch: number; until: string };
		}>(doName, "/hotbed.v1.BoardService/ClaimBoardTask", { id: taskAId, leaseSeconds: 120 }, alice);
		expect(claim.status).toBe(200);
		expect(claim.data.claim).toEqual({ epoch: 1, until: claim.data.claim.until });
		const until1 = Number(claim.data.claim.until);

		// Advance clock 60s and renew with leaseSeconds=0 -> preserves original 120s lease (+60s over until1)
		await advanceClock(doName, 60_000);
		const renewed = await rpc<{
			claim: { until: string };
		}>(doName, "/hotbed.v1.BoardService/RenewBoardTask", { id: taskAId, leaseSeconds: 0 }, alice);
		expect(renewed.status).toBe(200);
		const deltaMs = Number(renewed.data.claim.until) - until1;
		expect(deltaMs).toBeGreaterThanOrEqual(55_000);
		expect(deltaMs).toBeLessThanOrEqual(65_000);

		// Only the holder (principal + profile) settles a claim: not another principal,
		// nor the same principal under another profile.
		for (const [who, asProfile] of [
			[ramon, ""],
			[alice, "other-profile"],
		] as const) {
			const notHolder = await rpc<{ message: string }>(
				doName,
				"/hotbed.v1.BoardService/CompleteBoardTask",
				{ id: taskAId, asProfile },
				who,
			);
			expect(notHolder.status).toBe(409);
			expect(notHolder.data.message).toContain(
				`does not hold #${taskAId}: it is claimed by user:alice@echophase.com`,
			);
		}

		// Complete Task A -> Task B automatically becomes READY
		const done = await rpc<{ task: { state: string } }>(
			doName,
			"/hotbed.v1.BoardService/CompleteBoardTask",
			{ id: taskAId, result: "index built" },
			alice,
		);
		expect(done.status).toBe(200);
		expect(done.data.task.state).toBe("BOARD_TASK_STATE_COMPLETED");

		const bThread = await rpc<{ message: { task: { state: string } } }>(
			doName,
			"/hotbed.v1.BoardService/GetBoardThread",
			{ id: taskBId },
			ramon,
		);
		expect(bThread.status).toBe(200);
		expect(bThread.data.message.task.state).toBe("BOARD_TASK_STATE_READY");

		// Adopted thread: Alice posts a thread, Ramon adopts it as a task (Ramon = owner);
		// when Alice (non-owner author) edits the root text, the task is auto-held with kind=edited.
		const alicePost = await rpc<{ message: { id: string } }>(
			doName,
			"/hotbed.v1.BoardService/PostBoardMessage",
			{ project: "cladefs", text: "Investigate cache miss" },
			alice,
		);
		expect(alicePost.status).toBe(200);
		const adopted = await rpc<{ task: { id: string; task: { state: string } } }>(
			doName,
			"/hotbed.v1.BoardService/CreateBoardTask",
			{ re: alicePost.data.message.id },
			ramon,
		);
		expect(adopted.status).toBe(200);
		expect(adopted.data.task.task.state).toBe("BOARD_TASK_STATE_READY");

		const editHeld = await rpc<{
			message: { task: { state: string; blocked?: { kind: string } } };
		}>(
			doName,
			"/hotbed.v1.BoardService/EditBoardMessage",
			{ id: alicePost.data.message.id, text: "Investigate cache miss (edited spec)" },
			alice,
		);
		expect(editHeld.status).toBe(200);
		expect(editHeld.data.message.task.state).toBe("BOARD_TASK_STATE_BLOCKED");
		expect(editHeld.data.message.task.blocked?.kind).toBe("edited");

		// Owner unblocks it -> returns to READY
		const unblocked = await rpc<{ task: { state: string } }>(
			doName,
			"/hotbed.v1.BoardService/UnblockBoardTask",
			{ id: alicePost.data.message.id },
			ramon,
		);
		expect(unblocked.status).toBe(200);
		expect(unblocked.data.task.state).toBe("BOARD_TASK_STATE_READY");
	});

	it("handles chunked attachments, sandboxed HTTP download, schedules, and idempotent import", async () => {
		const doName = "board-attach-import-test";
		await seedProject(doName, "hotbed");
		const ramon = ownerCaller("ramon@echophase.com");

		// Upload a 600 KiB attachment (spans 2 chunks at 512 KiB)
		const payload = new Uint8Array(600 * 1024);
		for (let i = 0; i < payload.length; i++) payload[i] = i & 0xff;
		let bin = "";
		for (let i = 0; i < payload.length; i += 0x8000) {
			bin += String.fromCharCode(...payload.subarray(i, i + 0x8000));
		}
		const uploadRes = await rpc<{ id: string; size: string }>(
			doName,
			"/hotbed.v1.BoardService/UploadBoardAttachment",
			{
				name: "trace.bin",
				contentType: "application/octet-stream",
				data: btoa(bin),
			},
			ramon,
		);
		expect(uploadRes.status).toBe(200);
		const attId = uploadRes.data.id;
		// An ID the CLI takes as an argument: never one beginning with "-".
		expect(attId).toMatch(/^[0-9a-f]{32}$/);
		expect(uploadRes.data.size).toBe(String(payload.length));

		// HTTP download returns exact bytes with sandbox CSP + nosniff
		const dlRes = await doHttp(doName, `/board/attachments/${attId}`, { method: "GET" }, ramon);
		expect(dlRes.status).toBe(200);
		expect(dlRes.headers.get("Content-Security-Policy")).toBe("sandbox");
		expect(dlRes.headers.get("X-Content-Type-Options")).toBe("nosniff");
		const dlBytes = new Uint8Array(await dlRes.arrayBuffer());
		expect(dlBytes.byteLength).toBe(payload.byteLength);
		expect(dlBytes[0]).toBe(0);
		expect(dlBytes[600 * 1024 - 1]).toBe((600 * 1024 - 1) & 0xff);

		// Scheduled board message fires when clock advances + tick-board runs
		const sched = await rpc<{ schedule: { id: string; state: string } }>(
			doName,
			"/hotbed.v1.BoardService/ScheduleBoardMessage",
			{
				project: "hotbed",
				text: "Reminder: check deploy",
				inSeconds: 60,
			},
			ramon,
		);
		expect(sched.status).toBe(200);
		expect(sched.data.schedule.state).toBe("BOARD_SCHEDULE_STATE_PENDING");

		await advanceClock(doName, 65_000);
		await tickBoard(doName);

		const listAfterTick = await rpc<{ threads: Array<{ message: { text: string } }> }>(
			doName,
			"/hotbed.v1.BoardService/ListBoardThreads",
			{ project: "hotbed" },
			ramon,
		);
		expect(
			listAfterTick.data.threads.some((t) => t.message.text === "Reminder: check deploy"),
		).toBe(true);

		// Import from external board preserving original IDs & resolving cross-message task needs
		const imp = await rpc<{
			messagesImported: number;
			tasksImported: number;
			idMap: Record<string, string>;
		}>(
			doName,
			"/hotbed.v1.BoardService/ImportBoard",
			{
				sourceUrl: "https://old-board.test/api/board",
				createProjects: true,
				finalizeNeeds: true,
				actors: [
					{
						id: "tailscale:user:ramon@echophase.com",
						kind: "BOARD_ACTOR_KIND_PERSON",
						handle: "ramon",
						name: "Ramon",
					},
				],
				messages: [
					{
						externalId: "14300",
						preferredId: "14300",
						project: "cladefs",
						text: "Imported task 1",
						by: {
							actor: "tailscale:user:ramon@echophase.com",
							principal: "tailscale:user:ramon@echophase.com",
						},
						createdAt: String(Date.now() - 10_000),
						task: { state: "BOARD_TASK_STATE_COMPLETED" },
					},
					{
						externalId: "14301",
						preferredId: "14301",
						project: "cladefs",
						text: "Imported task 2",
						by: {
							actor: "tailscale:user:ramon@echophase.com",
							principal: "tailscale:user:ramon@echophase.com",
						},
						createdAt: String(Date.now() - 5_000),
						task: {
							state: "BOARD_TASK_STATE_READY",
							needsExternalIds: ["14300"],
						},
					},
				],
			},
			ramon,
		);
		expect(imp.status).toBe(200);
		expect(imp.data.messagesImported).toBe(2);
		expect(imp.data.tasksImported).toBe(2);
		expect(imp.data.idMap["14300"]).toBe("14300");
		expect(imp.data.idMap["14301"]).toBe("14301");

		// Re-importing the same batch is idempotent
		const imp2 = await rpc<{ messagesImported: number; messagesSkipped: number }>(
			doName,
			"/hotbed.v1.BoardService/ImportBoard",
			{
				sourceUrl: "https://old-board.test/api/board",
				messages: [
					{
						externalId: "14300",
						preferredId: "14300",
						project: "cladefs",
						text: "Imported task 1",
						by: {
							actor: "tailscale:user:ramon@echophase.com",
							principal: "tailscale:user:ramon@echophase.com",
						},
					},
				],
			},
			ramon,
		);
		expect(imp2.status).toBe(200);
		expect(imp2.data.messagesImported ?? 0).toBe(0);
		expect(imp2.data.messagesSkipped).toBe(1);
	});

	it("lets a claim's holder re-claim, renew and settle it with no token, including an imported claim", async () => {
		const doName = "board-claim-identity-test";
		await seedProject(doName, "cladefs");
		const ramon = ownerCaller("ramon@echophase.com");
		const holder = "user:ramon@echophase.com+definite-bison";
		const until = Date.now() + 600_000;
		const imp = await rpc(
			doName,
			"/hotbed.v1.BoardService/ImportBoard",
			{
				messages: [
					{
						externalId: "14433",
						preferredId: "14433",
						project: "cladefs",
						text: "Imported claimed task",
						by: { actor: holder, principal: "user:ramon@echophase.com", profile: "definite-bison" },
						createdAt: String(Date.now() - 10_000),
						task: {
							state: "BOARD_TASK_STATE_CLAIMED",
							epoch: 1,
							claimActor: holder,
							claimUntil: String(until),
						},
					},
				],
			},
			ramon,
		);
		expect(imp.status).toBe(200);

		// Another profile of the same principal neither re-claims nor completes it.
		const otherClaim = await rpc<{ message: string }>(
			doName,
			"/hotbed.v1.BoardService/ClaimBoardTask",
			{ id: "14433", asProfile: "shining-shad" },
			ramon,
		);
		expect(otherClaim.status).toBe(409);
		expect(otherClaim.data.message).toBe(`task_claimed: #14433 is claimed by ${holder}`);

		// The holder re-claims it: same epoch, a fresh lease of the length asked for.
		await advanceClock(doName, 60_000);
		const reclaim = await rpc<{
			claim: { epoch: number; until: string };
			task: { task: { claim: { actor: string; leaseSeconds: number } } };
		}>(
			doName,
			"/hotbed.v1.BoardService/ClaimBoardTask",
			{ id: "14433", asProfile: "definite-bison", leaseSeconds: 1800 },
			ramon,
		);
		expect(reclaim.status).toBe(200);
		expect(reclaim.data.claim.epoch).toBe(1);
		expect(reclaim.data.task.task.claim).toEqual({
			actor: holder,
			until: reclaim.data.claim.until,
			leaseSeconds: 1800,
		});
		expect(Number(reclaim.data.claim.until)).toBeGreaterThan(until + 1_200_000);

		// Renew with no lease keeps the claim's own length.
		const renewed = await rpc<{ claim: { epoch: number; until: string } }>(
			doName,
			"/hotbed.v1.BoardService/RenewBoardTask",
			{ id: "14433", asProfile: "definite-bison" },
			ramon,
		);
		expect(renewed.status).toBe(200);
		expect(renewed.data.claim.epoch).toBe(1);

		// A worker naming a claim other than the current one (a stale run under the same
		// identity) is refused.
		const stale = await rpc<{ message: string }>(
			doName,
			"/hotbed.v1.BoardService/CompleteBoardTask",
			{ id: "14433", asProfile: "definite-bison", epoch: 2 },
			ramon,
		);
		expect(stale.status).toBe(409);
		expect(stale.data.message).toBe(
			"claim_lost: claim 2 on #14433 is over: #14433 was claimed again (claim 1)",
		);

		const done = await rpc<{ task: { state: string; result: string } }>(
			doName,
			"/hotbed.v1.BoardService/CompleteBoardTask",
			{ id: "14433", asProfile: "definite-bison", epoch: 1, result: "simulated" },
			ramon,
		);
		expect(done.status).toBe(200);
		expect(done.data.task).toMatchObject({
			state: "BOARD_TASK_STATE_COMPLETED",
			result: "simulated",
		});

		// Once settled, it is no longer held.
		const again = await rpc<{ message: string }>(
			doName,
			"/hotbed.v1.BoardService/ReleaseBoardTask",
			{ id: "14433", asProfile: "definite-bison" },
			ramon,
		);
		expect(again.status).toBe(409);
		expect(again.data.message).toBe(`claim_lost: ${holder} does not hold #14433: it is completed`);
	});

	it("names the session at work on a claim: the claimant's, then the last renewer's", async () => {
		const doName = "board-claim-session-test";
		await seedProject(doName, "cladefs");
		const ramon = ownerCaller("ramon@echophase.com");
		const startSession = async () => {
			const res = await rpc<{ id: string }>(
				doName,
				"/hotbed.v1.SessionService/StartSession",
				{ project: "cladefs" },
				ramon,
			);
			expect(res.status).toBe(200);
			return res.data.id;
		};
		const first = await startSession();
		const second = await startSession();
		type Claimed = { task: { id: string; task: { claim: { sessionId?: string } } } };
		const readClaim = async (id: string) => {
			const res = await rpc<{
				message: { task: { claim: { actor: string; sessionId?: string } } };
			}>(doName, "/hotbed.v1.BoardService/GetBoardThread", { id }, ramon);
			expect(res.status).toBe(200);
			return res.data.message.task.claim;
		};

		// Both sessions act as one profile, so either may hold and renew the claim.
		const created = await rpc<Claimed>(
			doName,
			"/hotbed.v1.BoardService/CreateBoardTask",
			{
				project: "cladefs",
				text: "Serve the extent device",
				claim: true,
				sessionId: first,
				asProfile: "phoenix",
			},
			ramon,
		);
		expect(created.status).toBe(200);
		const id = created.data.task.id;
		expect(created.data.task.task.claim.sessionId).toBe(first);

		const renewedElsewhere = await rpc(
			doName,
			"/hotbed.v1.BoardService/RenewBoardTask",
			{ id, sessionId: second, asProfile: "phoenix" },
			ramon,
		);
		expect(renewedElsewhere.status).toBe(200);
		expect(await readClaim(id)).toMatchObject({
			actor: "user:ramon@echophase.com+phoenix",
			sessionId: second,
		});

		// A renewal from outside any session keeps the last session named.
		const renewedBare = await rpc(
			doName,
			"/hotbed.v1.BoardService/RenewBoardTask",
			{ id, asProfile: "phoenix" },
			ramon,
		);
		expect(renewedBare.status).toBe(200);
		expect(await readClaim(id)).toMatchObject({ sessionId: second });
	});

	it("auto-renews board task claim leases while the claiming session has live hotbed runs", async () => {
		const doName = "board-auto-renew-session-leases";
		await seedProject(doName, "cladefs");
		const ramon = ownerCaller("ramon@echophase.com");
		const alice = memberCaller("alice@echophase.com");

		const sActive = (
			await rpc<{ id: string }>(
				doName,
				"/hotbed.v1.SessionService/StartSession",
				{ project: "cladefs" },
				ramon,
			)
		).data.id;
		const sIdle = (
			await rpc<{ id: string }>(
				doName,
				"/hotbed.v1.SessionService/StartSession",
				{ project: "cladefs" },
				ramon,
			)
		).data.id;

		// Claim two tasks with a 60s lease: one under sActive, one under sIdle.
		const activeTask = await rpc<{
			task: { id: string; task: { epoch: number; claim: { until: string } } };
		}>(
			doName,
			"/hotbed.v1.BoardService/CreateBoardTask",
			{
				project: "cladefs",
				text: "Long madsim fix",
				claim: true,
				leaseSeconds: 60,
				sessionId: sActive,
			},
			ramon,
		);
		expect(activeTask.status).toBe(200);
		const activeId = activeTask.data.task.id;
		const initialUntil = Number(activeTask.data.task.task.claim.until);

		const idleTask = await rpc<{ task: { id: string } }>(
			doName,
			"/hotbed.v1.BoardService/CreateBoardTask",
			{
				project: "cladefs",
				text: "Idle session task",
				claim: true,
				leaseSeconds: 60,
				sessionId: sIdle,
			},
			ramon,
		);
		expect(idleTask.status).toBe(200);
		const idleId = idleTask.data.task.id;

		const testEnv = env as unknown as ControllerEnv;
		const stub = testEnv.CONTROLLER.getByName(doName);

		await runInDurableObject(stub, (instance: ControllerDO) => {
			const ctrl = (instance as unknown as { ctrl: ControllerContext }).ctrl;
			ctrl.store.fleet.join("n-worker-1", "ubu1", "ramon@echophase.com", ctrl.now());
		});

		let seq = 0n;
		const pushCmdState = async (state: CommandState) => {
			seq += 1n;
			await runInDurableObject(stub, (instance: ControllerDO) => {
				const ctrl = (instance as unknown as { ctrl: ControllerContext }).ctrl;
				const now = ctrl.now();
				const res = ctrl.store.nodeState.push(
					"n-worker-1",
					create(PushEventsRequestSchema, {
						epoch: "e-board-test",
						checkpoint: create(CheckpointSchema, {
							seq,
							commands: [
								create(CommandSchema, {
									id: "cmd-long-run",
									workspaceId: "ws-1",
									sessionId: sActive,
									project: "cladefs",
									kind: "shell",
									state,
									queuedAt: BigInt(now),
									startedAt: BigInt(now),
									endedAt: state === CommandState.SUCCEEDED ? BigInt(now) : undefined,
								}),
							],
						}),
					}),
					now,
					new Set(),
				);
				expect(res.checkpointNeeded).toBe(false);
			});
		};

		// Mark a live command running in sActive.
		await pushCmdState(CommandState.RUNNING);

		// Advance 45s (> half of 60s lease) and tick board: sActive's lease renews, sIdle's does not.
		await advanceClock(doName, 45_000);
		await tickBoard(doName);

		const afterTick = await rpc<{
			message: { task: { state: string; epoch: number; claim?: { until: string } } };
		}>(doName, "/hotbed.v1.BoardService/GetBoardThread", { id: activeId }, ramon);
		expect(afterTick.data.message.task.state).toBe("BOARD_TASK_STATE_CLAIMED");
		expect(afterTick.data.message.task.epoch).toBe(1);
		expect(Number(afterTick.data.message.task.claim?.until)).toBeGreaterThan(initialUntil);

		// Jump another 90s (past BOTH leases even without tickBoard):
		// Another actor calling claim --ready steals sIdle's expired task, NOT sActive's!
		await advanceClock(doName, 90_000);
		const stolen = await rpc<{ outcome: string; task?: { id: string } }>(
			doName,
			"/hotbed.v1.BoardService/ClaimBoardTask",
			{ project: "cladefs", ready: true, asProfile: "other-agent" },
			alice,
		);
		expect(stolen.status).toBe(200);
		expect(stolen.data.outcome).toBe("claimed");
		expect(stolen.data.task?.id).toBe(idleId);

		// A second claim --ready finds nothing_ready because sActive's task is still held.
		const noneLeft = await rpc<{ outcome: string }>(
			doName,
			"/hotbed.v1.BoardService/ClaimBoardTask",
			{ project: "cladefs", ready: true, asProfile: "other-agent" },
			alice,
		);
		expect(noneLeft.data.outcome).toBe("nothing_ready");

		// Finish the long command and let sActive complete the task with its original epoch=1.
		await pushCmdState(CommandState.SUCCEEDED);
		const completed = await rpc<{ task: { state: string; epoch: number } }>(
			doName,
			"/hotbed.v1.BoardService/CompleteBoardTask",
			{ id: activeId, epoch: 1, result: "done after long run", sessionId: sActive },
			ramon,
		);
		expect(completed.status).toBe(200);
		expect(completed.data.task.state).toBe("BOARD_TASK_STATE_COMPLETED");

		// Once sActive has NO live commands, a newly claimed task DOES expire after its lease.
		const idleAgain = await rpc<{ task: { id: string } }>(
			doName,
			"/hotbed.v1.BoardService/CreateBoardTask",
			{
				project: "cladefs",
				text: "Expires once idle",
				claim: true,
				leaseSeconds: 60,
				sessionId: sActive,
			},
			ramon,
		);
		expect(idleAgain.status).toBe(200);
		await advanceClock(doName, 61_000);
		await tickBoard(doName);
		const expiredView = await rpc<{ message: { task: { state: string } } }>(
			doName,
			"/hotbed.v1.BoardService/GetBoardThread",
			{ id: idleAgain.data.task.id },
			ramon,
		);
		expect(expiredView.data.message.task.state).toBe("BOARD_TASK_STATE_READY");
	});

	it("keeps a task's fixed-by mark past its claim, and claims the next ready task past marked ones", async () => {
		const doName = "board-fixed-by-test";
		await seedProject(doName, "cladefs");
		const ramon = ownerCaller("ramon@echophase.com");
		const fix = "https://github.com/semistrict/cladefs/pull/457";
		const board = <T>(method: string, body: Record<string, unknown>) =>
			rpc<T>(doName, `/hotbed.v1.BoardService/${method}`, body, ramon);
		const claimReady = async (labels: { key: string; values?: string[] }[] = []) => {
			const res = await board<{ outcome: string; task?: { id: string } }>("ClaimBoardTask", {
				project: "cladefs",
				ready: true,
				leaseSeconds: 60,
				labels,
			});
			expect(res.status).toBe(200);
			return res.data.task?.id ?? res.data.outcome;
		};
		const create = async (text: string, claim: boolean) => {
			const res = await board<{ task: { id: string } }>("CreateBoardTask", {
				project: "cladefs",
				text,
				claim,
				leaseSeconds: claim ? 60 : 0,
			});
			expect(res.status).toBe(200);
			return res.data.task.id;
		};

		const fixed = await create("Fixed in a pull request", true);
		const next = await create("Still to do", false);
		expect((await board("LabelBoardMessage", { id: fixed, set: { "fixed-by": fix } })).status).toBe(
			200,
		);

		// The lease runs out, first only in effect (its row still says claimed), then swept.
		await advanceClock(doName, 61_000);
		expect(await claimReady()).toBe(next);
		await tickBoard(doName);
		expect(await claimReady()).toBe("nothing_ready");
		const lapsed = await board<{
			message: { task: { state: string }; labels: Record<string, string> };
		}>("GetBoardThread", { id: fixed });
		expect(lapsed.data.message.task.state).toBe("BOARD_TASK_STATE_READY");
		expect(lapsed.data.message.labels["fixed-by"]).toBe(fix);

		// Passing over marked tasks takes none of the 100 parameters a statement may bind: with the
		// project, key, lease cutoff and actor, 96 label values use them all.
		const values = Array.from({ length: 96 }, (_, i) => `v${i}`);
		expect(await claimReady([{ key: "area", values }])).toBe("nothing_ready");

		// Asked for by its label, it is claimed, and a release keeps the mark.
		expect(await claimReady([{ key: "fixed-by" }])).toBe(fixed);
		const released = await board<{ labels: Record<string, string> }>("ReleaseBoardTask", {
			id: fixed,
		});
		expect(released.data.labels["fixed-by"]).toBe(fix);

		// Cleared, it is handed out like any other.
		expect((await board("LabelBoardMessage", { id: fixed, unset: ["fixed-by"] })).status).toBe(200);
		expect(await claimReady()).toBe(fixed);
	});

	it("wakes active persistent agents mentioned by @slug on board posts, tasks, and issues (skipping self-mentions and replays)", async () => {
		const doName = "board-agent-mentions-test";
		await seedProject(doName, "hotbed");
		const ramon = ownerCaller("ramon@echophase.com");

		const agentSess = await rpc<{ id: string }>(
			doName,
			"/hotbed.v1.SessionService/StartSession",
			{ project: "hotbed", t3codeThreadId: "thread-fixer" },
			ramon,
		);
		expect(agentSess.status).toBe(200);
		const callerSess = await rpc<{ id: string }>(
			doName,
			"/hotbed.v1.SessionService/StartSession",
			{ project: "hotbed", t3codeThreadId: "thread-caller" },
			ramon,
		);
		expect(callerSess.status).toBe(200);

		const setRes = await rpc(
			doName,
			"/hotbed.v1.AgentService/SetAgent",
			{
				sessionId: agentSess.data.id,
				name: "Hotbed Fixer",
				slug: "hotbed-fixer",
				description: "Owns Hotbed bugs.",
				project: "hotbed",
				t3codeThreadId: "thread-fixer",
			},
			ramon,
		);
		expect(setRes.status).toBe(200);

		// 1. Board post mentioning @hotbed-fixer from another session delivers an agent message.
		const postRes = await rpc<{ message: { id: string } }>(
			doName,
			"/hotbed.v1.BoardService/PostBoardMessage",
			{
				project: "hotbed",
				text: "Hey @hotbed-fixer please check placement latency on ubu1",
				sessionId: callerSess.data.id,
				idempotencyKey: "k-post-1",
			},
			ramon,
		);
		expect(postRes.status).toBe(200);

		// Replaying the same idempotent post must not double-notify.
		const postReplay = await rpc<{ outcome: string }>(
			doName,
			"/hotbed.v1.BoardService/PostBoardMessage",
			{
				project: "hotbed",
				text: "Hey @hotbed-fixer please check placement latency on ubu1",
				sessionId: callerSess.data.id,
				idempotencyKey: "k-post-1",
			},
			ramon,
		);
		expect(postReplay.status).toBe(200);
		expect(postReplay.data.outcome).toBe("posted");

		// 2. Self-mention from the persistent agent's own session/thread must be skipped.
		const selfPost = await rpc(
			doName,
			"/hotbed.v1.BoardService/PostBoardMessage",
			{
				project: "hotbed",
				text: "Self note for @hotbed-fixer",
				sessionId: agentSess.data.id,
			},
			ramon,
		);
		expect(selfPost.status).toBe(200);

		// 3. Task targeted with forActor: "hotbed-fixer" delivers an agent message.
		const taskRes = await rpc<{ task: { id: string } }>(
			doName,
			"/hotbed.v1.BoardService/CreateBoardTask",
			{
				project: "hotbed",
				text: "Investigate freshen timeout",
				forActor: "hotbed-fixer",
				sessionId: callerSess.data.id,
			},
			ramon,
		);
		expect(taskRes.status).toBe(200);

		// 4. Issue report WITHOUT @mention still notifies project-scoped hotbed-fixer (and not global agents).
		const globalSess = await rpc<{ id: string }>(
			doName,
			"/hotbed.v1.SessionService/StartSession",
			{ project: "hotbed", t3codeThreadId: "thread-global" },
			ramon,
		);
		expect(globalSess.status).toBe(200);
		const setGlobalRes = await rpc(
			doName,
			"/hotbed.v1.AgentService/SetAgent",
			{
				sessionId: globalSess.data.id,
				name: "Minder",
				slug: "minder",
				description: "Global watchdog.",
				global: true,
				t3codeThreadId: "thread-global",
			},
			ramon,
		);
		expect(setGlobalRes.status).toBe(200);

		const issueRes = await rpc<{ task: { id: string } }>(
			doName,
			"/hotbed.v1.IssueService/ReportIssue",
			{
				title: "Worker reconnect stall",
				body: "ubu2 timed out reconnecting",
				sessionId: callerSess.data.id,
			},
			ramon,
		);
		expect(issueRes.status).toBe(200);

		// 5. Unmentioned board task in hotbed also notifies project-scoped hotbed-fixer once.
		const unmentionedTask = await rpc<{ task: { id: string } }>(
			doName,
			"/hotbed.v1.BoardService/CreateBoardTask",
			{
				project: "hotbed",
				text: "Sticky DiskReserveBytes on mac",
				sessionId: callerSess.data.id,
			},
			ramon,
		);
		expect(unmentionedTask.status).toBe(200);

		const msgs = await rpc<{ messages: { body: string; senderSession: string }[] }>(
			doName,
			"/hotbed.v1.AgentService/ListAgentMessages",
			{ ref: "hotbed-fixer", limit: 10 },
			ramon,
		);
		expect(msgs.status).toBe(200);
		expect(msgs.data.messages).toHaveLength(4);
		const bodies = msgs.data.messages.map((m) => m.body).join("\n===\n");
		expect(bodies).toContain(`message #${postRes.data.message.id}`);
		expect(bodies).toContain(`hotbed board read ${postRes.data.message.id}`);
		expect(bodies).toContain(`hotbed board reply ${postRes.data.message.id}`);
		expect(bodies).toContain(`task #${taskRes.data.task.id}`);
		expect(bodies).toContain(
			`New issue on board (project hotbed, issue #${issueRes.data.task.id})`,
		);
		expect(bodies).toContain(
			`New task on board (project hotbed, task #${unmentionedTask.data.task.id})`,
		);
		expect(bodies).not.toContain("Self note");

		// Global agent (minder) was not mentioned, so it must receive 0 messages.
		const globalMsgs = await rpc<{ messages: { body: string }[] }>(
			doName,
			"/hotbed.v1.AgentService/ListAgentMessages",
			{ ref: "minder", limit: 10 },
			ramon,
		);
		expect(globalMsgs.status).toBe(200);
		expect(globalMsgs.data.messages ?? []).toHaveLength(0);
	});

	it("handles long --text queries with underscores/wildcards without SQLITE_ERROR (#17114)", async () => {
		const doName = "board-long-text-query-test";
		await seedProject(doName, "cladefs");
		const owner = ownerCaller("ramon@echophase.com");
		const longSymbol = "a_boots_control_rpcs_meet_their_budgets_at_ordered";
		const veryLongQuery = `${longSymbol}_with_extra_100_percent_%_wildcard_padding_beyond_sqlite_50_byte_like_limit`;

		const posted = await rpc<{ message: { id: string } }>(
			doName,
			"/hotbed.v1.BoardService/PostBoardMessage",
			{
				project: "cladefs",
				text: `Test failure in ${veryLongQuery.toUpperCase()} during CI`,
			},
			owner,
		);
		expect(posted.status).toBe(200);

		const hit = await rpc<{ threads?: { message: { id: string } }[] }>(
			doName,
			"/hotbed.v1.BoardService/ListBoardThreads",
			{ project: "cladefs", text: longSymbol },
			owner,
		);
		expect(hit.status).toBe(200);
		expect(hit.data.threads?.map((t) => t.message.id)).toEqual([posted.data.message.id]);

		const veryLongHit = await rpc<{ threads?: { message: { id: string } }[] }>(
			doName,
			"/hotbed.v1.BoardService/ListBoardThreads",
			{ project: "cladefs", text: veryLongQuery },
			owner,
		);
		expect(veryLongHit.status).toBe(200);
		expect(veryLongHit.data.threads?.map((t) => t.message.id)).toEqual([posted.data.message.id]);

		const miss = await rpc<{ threads?: { message: { id: string } }[] }>(
			doName,
			"/hotbed.v1.BoardService/ListBoardThreads",
			{ project: "cladefs", text: `${veryLongQuery}_nonexistent` },
			owner,
		);
		expect(miss.status).toBe(200);
		expect(miss.data.threads ?? []).toHaveLength(0);

		// Same class of bug on ListAgents search query.
		const agentSearch = await rpc<{ agents?: unknown[] }>(
			doName,
			"/hotbed.v1.AgentService/ListAgents",
			{ query: veryLongQuery },
			owner,
		);
		expect(agentSearch.status).toBe(200);
		expect(agentSearch.data.agents ?? []).toHaveLength(0);
	});

	it("batches board_terms inserts, DAG needs validation/cycle checks, completion wakeups, and filtered event root lookups", async () => {
		const doName = "board-batched-sql-test";
		await seedProject(doName, "cladefs");
		const owner = ownerCaller("ramon@echophase.com");

		// 1. Create a 4-task diamond DAG (a -> b, a -> c, b+c -> d) plus a canceled task & plain post.
		const plain = await rpc<{ message: { id: string } }>(
			doName,
			"/hotbed.v1.BoardService/PostBoardMessage",
			{ project: "cladefs", text: "not a task" },
			owner,
		);
		expect(plain.status).toBe(200);

		const makeTask = async (
			text: string,
			needs: string[] = [],
			labels: Record<string, string> = {},
		) => {
			const res = await rpc<{ task: { id: string; task: { state: string } } }>(
				doName,
				"/hotbed.v1.BoardService/CreateBoardTask",
				{ project: "cladefs", text, needs, labels },
				owner,
			);
			return res;
		};

		const tA = await makeTask("root A");
		expect(tA.status).toBe(200);
		const idA = tA.data.task.id;

		const tCanceled = await makeTask("canceled dep");
		expect(tCanceled.status).toBe(200);
		const cancelRes = await rpc(
			doName,
			"/hotbed.v1.BoardService/CancelBoardTask",
			{ id: tCanceled.data.task.id, reason: "no longer needed" },
			owner,
		);
		expect(cancelRes.status).toBe(200);

		// validateNeeds rejects non-task and canceled needs cleanly.
		const badNonTask = await makeTask("bad non-task", [idA, plain.data.message.id]);
		expect(badNonTask.status).toBe(400);
		const badCanceled = await makeTask("bad canceled", [idA, tCanceled.data.task.id]);
		expect(badCanceled.status).toBe(400);

		const tB = await makeTask("mid B", [idA]);
		const tC = await makeTask("mid C", [idA]);
		expect(tB.status).toBe(200);
		expect(tC.status).toBe(200);
		const idB = tB.data.task.id;
		const idC = tC.data.task.id;

		// 35 labels + 2 needs = 37+ board_terms rows (> BOARD_TERM_INSERT_BATCH of 30).
		const manyLabels: Record<string, string> = {};
		for (let i = 0; i < 35; i++) {
			manyLabels[`k${i}`] = `v${i}`;
		}
		const tD = await makeTask("sink D @alpha @beta", [idB, idC], manyLabels);
		expect(tD.status).toBe(200);
		const idD = tD.data.task.id;
		expect(tD.data.task.task.state).toBe("BOARD_TASK_STATE_WAITING");

		// Label indexed in the second batch (k34=v34) is searchable.
		const byLastLabel = await rpc<{ threads?: { message: { id: string } }[] }>(
			doName,
			"/hotbed.v1.BoardService/ListBoardThreads",
			{ project: "cladefs", labels: [{ key: "k34", values: ["v34"] }] },
			owner,
		);
		expect(byLastLabel.status).toBe(200);
		expect(byLastLabel.data.threads?.map((t) => t.message.id)).toEqual([idD]);

		// Multi-hop cycle (A -> D -> B/C -> A) is rejected by batched BFS checkNoCycle.
		const cycle = await rpc<{ message: string }>(
			doName,
			"/hotbed.v1.BoardService/SetBoardTaskNeeds",
			{ id: idA, needs: [idD] },
			owner,
		);
		expect(cycle.status).toBe(400);
		expect(cycle.data.message).toContain("cycle");

		// Completing A wakes B and C; completing only B keeps D waiting; completing C wakes D.
		const complete = async (id: string) => {
			const c = await rpc<{ task: { id: string } }>(
				doName,
				"/hotbed.v1.BoardService/ClaimBoardTask",
				{ id },
				owner,
			);
			expect(c.status).toBe(200);
			const d = await rpc<{ task: { state: string } }>(
				doName,
				"/hotbed.v1.BoardService/CompleteBoardTask",
				{ id, result: "done" },
				owner,
			);
			expect(d.status).toBe(200);
		};
		await complete(idA);
		await complete(idB);
		const dAfterB = await rpc<{ message: { task: { state: string } } }>(
			doName,
			"/hotbed.v1.BoardService/GetBoardThread",
			{ id: idD },
			owner,
		);
		expect(dAfterB.data.message.task.state).toBe("BOARD_TASK_STATE_WAITING");
		await complete(idC);
		const dAfterC = await rpc<{ message: { task: { state: string } } }>(
			doName,
			"/hotbed.v1.BoardService/GetBoardThread",
			{ id: idD },
			owner,
		);
		expect(dAfterC.data.message.task.state).toBe("BOARD_TASK_STATE_READY");

		// 2. Filtered ListBoardEvents across replies on multiple threads resolves roots in batch.
		const replyB = await rpc<{ message: { id: string } }>(
			doName,
			"/hotbed.v1.BoardService/PostBoardMessage",
			{ project: "cladefs", re: idB, text: "reply on B" },
			owner,
		);
		const replyD = await rpc<{ message: { id: string } }>(
			doName,
			"/hotbed.v1.BoardService/PostBoardMessage",
			{ project: "cladefs", re: idD, text: "reply on D" },
			owner,
		);
		expect(replyB.status).toBe(200);
		expect(replyD.status).toBe(200);

		const evs = await rpc<{ events?: { type: string; messageId: string }[] }>(
			doName,
			"/hotbed.v1.BoardService/ListBoardEvents",
			{ project: "cladefs", last: 50, labels: [{ key: "k34", values: ["v34"] }] },
			owner,
		);
		expect(evs.status).toBe(200);
		const msgIds = (evs.data.events ?? []).map((e) => e.messageId);
		expect(msgIds).toContain(replyD.data.message.id);
		expect(msgIds).not.toContain(replyB.data.message.id);
	});

	it("handles --by, --mentions, --owner, --for, and schedule filters past DO SQLite's 100-variable limit", async () => {
		const doName = "board-many-actors-sql-vars";
		await seedProject(doName, "alpha");
		const owner = ownerCaller("ramon@echophase.com");
		const bob = memberCaller("bob@echophase.com");

		// Register 140 distinct agent profiles under owner's handle ("ramon/prof-000".."ramon/prof-139")
		// directly in board_actors, plus one real post/task/schedule and a mention from bob.
		await runInDurableObject(
			(env as unknown as ControllerEnv).CONTROLLER.getByName(doName),
			(_instance, state) => {
				const now = Date.now();
				state.storage.sql.exec(
					`INSERT OR IGNORE INTO board_actors (id, kind, handle, handle_lower, name, session_id, updated_at, doc)
					 VALUES ('user:ramon@echophase.com', 'person', 'ramon', 'ramon', 'ramon', '', ?, '{"id":"user:ramon@echophase.com","kind":"BOARD_ACTOR_KIND_PERSON","handle":"ramon","name":"ramon","verified":true}')`,
					now,
				);
				for (let i = 0; i < 140; i++) {
					const prof = `prof-${String(i).padStart(3, "0")}`;
					const id = `user:ramon@echophase.com+${prof}`;
					const handle = `ramon/${prof}`;
					const doc = JSON.stringify({
						id,
						kind: "BOARD_ACTOR_KIND_AGENT",
						handle,
						name: prof,
						viaName: "ramon",
						verified: true,
					});
					state.storage.sql.exec(
						`INSERT OR IGNORE INTO board_actors (id, kind, handle, handle_lower, name, session_id, updated_at, doc)
						 VALUES (?, 'agent', ?, ?, ?, '', ?, ?)`,
						id,
						handle,
						handle.toLowerCase(),
						prof,
						now,
						doc,
					);
				}
			},
		);

		const authored = await rpc<{ task: { id: string } }>(
			doName,
			"/hotbed.v1.BoardService/CreateBoardTask",
			{
				project: "alpha",
				text: "task from ramon",
				asProfile: "prof-001",
				forActor: "prof-002",
			},
			owner,
		);
		expect(authored.status).toBe(200);
		const authoredId = authored.data.task.id;
		const mentioned = await rpc<{ message: { id: string } }>(
			doName,
			"/hotbed.v1.BoardService/PostBoardMessage",
			{ project: "alpha", text: "ping @ramon/prof-001 please look" },
			bob,
		);
		expect(mentioned.status).toBe(200);
		const sched = await rpc<{ schedule: { id: string } }>(
			doName,
			"/hotbed.v1.BoardService/ScheduleBoardMessage",
			{
				project: "alpha",
				text: "daily check",
				inSeconds: 3600,
				asProfile: "prof-001",
			},
			owner,
		);
		expect(sched.status).toBe(200);

		// Every filter below previously expanded all 140+ profiles into `IN (?, ?, ...)` and
		// crashed with `SQLITE_ERROR: too many SQL variables`.
		const byThreads = await rpc<{ threads?: { message: { id: string } }[] }>(
			doName,
			"/hotbed.v1.BoardService/ListBoardThreads",
			{ project: "alpha", by: "ramon" },
			owner,
		);
		expect(byThreads.status).toBe(200);
		expect((byThreads.data.threads ?? []).map((t) => t.message.id)).toEqual([authoredId]);

		const mentionThreads = await rpc<{ threads?: { message: { id: string } }[] }>(
			doName,
			"/hotbed.v1.BoardService/ListBoardThreads",
			{ project: "alpha", mentions: "ramon" },
			owner,
		);
		expect(mentionThreads.status).toBe(200);
		expect((mentionThreads.data.threads ?? []).map((t) => t.message.id)).toEqual([
			mentioned.data.message.id,
		]);

		const tasksBy = await rpc<{ tasks?: { message: { id: string } }[] }>(
			doName,
			"/hotbed.v1.BoardService/ListBoardTasks",
			{ project: "alpha", by: "ramon" },
			owner,
		);
		expect(tasksBy.status).toBe(200);
		expect((tasksBy.data.tasks ?? []).map((t) => t.message.id)).toEqual([authoredId]);

		const tasksOwner = await rpc<{ tasks?: { message: { id: string } }[] }>(
			doName,
			"/hotbed.v1.BoardService/ListBoardTasks",
			{ project: "alpha", owner: "ramon" },
			owner,
		);
		expect(tasksOwner.status).toBe(200);
		expect((tasksOwner.data.tasks ?? []).map((t) => t.message.id)).toEqual([authoredId]);

		const tasksFor = await rpc<{ tasks?: { message: { id: string } }[] }>(
			doName,
			"/hotbed.v1.BoardService/ListBoardTasks",
			{ project: "alpha", forActor: "ramon" },
			owner,
		);
		expect(tasksFor.status).toBe(200);
		expect((tasksFor.data.tasks ?? []).map((t) => t.message.id)).toEqual([authoredId]);

		const schedsBy = await rpc<{ schedules?: { id: string }[] }>(
			doName,
			"/hotbed.v1.BoardService/ListBoardSchedules",
			{ project: "alpha", by: "ramon" },
			owner,
		);
		expect(schedsBy.status).toBe(200);
		expect((schedsBy.data.schedules ?? []).map((s) => s.id)).toEqual([sched.data.schedule.id]);

		const evsBy = await rpc<{ events?: { messageId: string }[] }>(
			doName,
			"/hotbed.v1.BoardService/ListBoardEvents",
			{ project: "alpha", last: 20, by: "ramon" },
			owner,
		);
		expect(evsBy.status).toBe(200);
		expect((evsBy.data.events ?? []).map((e) => e.messageId)).toContain(authoredId);

		const evsMentions = await rpc<{ events?: { messageId: string }[] }>(
			doName,
			"/hotbed.v1.BoardService/ListBoardEvents",
			{ project: "alpha", last: 20, mentions: "ramon" },
			owner,
		);
		expect(evsMentions.status).toBe(200);
		expect((evsMentions.data.events ?? []).map((e) => e.messageId)).toContain(
			mentioned.data.message.id,
		);
	});
});
