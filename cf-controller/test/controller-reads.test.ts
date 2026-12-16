import { env, runInDurableObject } from "cloudflare:test";
import { describe, expect, it, vi } from "vitest";
import { INTERNAL_AUTH_HEADER, INTERNAL_ORG_HEADER, type CallerIdentity } from "../src/auth.ts";
import type { ControllerDO, ControllerEnv } from "../src/controller-do.ts";
import type { ControllerStore } from "../src/store/index.ts";
import { enumName } from "../src/enums.ts";
import { create } from "@bufbuild/protobuf";
import {
	CladefsCellSchema,
	FindingDecision,
	FindingDecisionSchema,
	HeartbeatRequestSchema,
	QuestionState,
	QuestionStateSchema,
	ReviewState,
	ReviewStateSchema,
	SharedBaseSchema,
	StampSchema,
} from "../src/gen/hotbed/v1/hotbed_pb.ts";

// SQLite rows read are billed, and the ControllerDO's hot reads run all
// day: what each reads must follow what it returns, never everything the
// controller keeps. The cockpit asks for a snapshot every second it is
// open: it shows the last day, what is live and what is still to decide.

const caller: CallerIdentity = {
	role: "owner",
	nodeId: "user:ramon@echophase.com",
	hostname: "ramon@echophase.com",
	login: "ramon@echophase.com",
	userId: "user_snapshot_cost",
	orgId: "org_snapshot_cost",
	orgRole: "admin",
	authMethod: "bouncer-token",
};

/** Asks the ControllerDO for a snapshot, counting the SQLite rows each statement reads. */
function snapshotRowsRead(stub: DurableObjectStub<ControllerDO>): Promise<Map<string, number>> {
	return runInDurableObject(stub, async (instance: ControllerDO, state) => {
		const cursors: Array<[string, SqlStorageCursor<Record<string, SqlStorageValue>>]> = [];
		const exec = state.storage.sql.exec.bind(state.storage.sql);
		const spy = vi
			.spyOn(state.storage.sql, "exec")
			.mockImplementation((query: string, ...bindings: unknown[]) => {
				const cursor = exec(query, ...bindings);
				cursors.push([query.replace(/\s+/g, " ").trim(), cursor]);
				return cursor;
			});
		try {
			const res = await instance.handleHttpRequest(
				new Request("https://controller.test/hotbed.v1.ClusterService/GetSnapshot", {
					method: "POST",
					headers: {
						"Content-Type": "application/json",
						[INTERNAL_AUTH_HEADER]: JSON.stringify(caller),
						[INTERNAL_ORG_HEADER]: caller.orgId,
					},
					body: "{}",
				}),
			);
			expect(res.status).toBe(200);
			await res.arrayBuffer();
			const byQuery = new Map<string, number>();
			for (const [q, c] of cursors) byQuery.set(q, (byQuery.get(q) ?? 0) + c.rowsRead);
			return byQuery;
		} finally {
			spy.mockRestore();
		}
	});
}

/** Runs fn in the ControllerDO, counting the SQLite rows its statements read. */
function rowsReadBy<T>(
	stub: DurableObjectStub<ControllerDO>,
	fn: (store: ControllerStore) => T,
): Promise<{ rowsRead: number; result: T }> {
	return runInDurableObject(stub, (instance: ControllerDO, state) => {
		const cursors: SqlStorageCursor<Record<string, SqlStorageValue>>[] = [];
		const exec = state.storage.sql.exec.bind(state.storage.sql);
		const spy = vi
			.spyOn(state.storage.sql, "exec")
			.mockImplementation((query: string, ...bindings: unknown[]) => {
				const cursor = exec(query, ...bindings);
				cursors.push(cursor);
				return cursor;
			});
		try {
			const result = fn((instance as unknown as { store: ControllerStore }).store);
			return { rowsRead: cursors.reduce((n, c) => n + c.rowsRead, 0), result };
		} finally {
			spy.mockRestore();
		}
	});
}

describe("ControllerDO SQLite reads", () => {
	it("seeks to the answer window and cursor even with a long audit trail", async () => {
		const stub = (env as unknown as ControllerEnv).CONTROLLER.getByName("answer-reads");
		await runInDurableObject(stub, (_instance, state) => {
			const sql = state.storage.sql;
			sql.exec("INSERT INTO projects (id, name, created_at) VALUES (1, 'app', 0)");
			sql.exec(`INSERT INTO questions (id, project_id, repo, state, rank, asked_by, asked_at, updated_at, doc)
				VALUES (1, 1, '', 'open', 1, 'agent', 0, 0, '{}')`);
			for (let i = 1; i <= 1000; i++) {
				sql.exec(
					`INSERT INTO question_changes (question_id, what, at, session, host, reason, doc)
					VALUES (1, ?, ?, '', '', '', '{}')`,
					i <= 500 || i === 1000 ? "answered" : "edited",
					i,
				);
			}
		});
		const { result, rowsRead } = await rowsReadBy(stub, ({ questions }) => {
			const after = questions.answerPosition(1, 501);
			return [
				questions.answerPosition(1),
				after,
				...questions.answersAfter(1, after, 21).map((row) => row.seq),
			];
		});
		expect(result).toEqual([1000, 500, 1000]);
		expect(rowsRead).toBeLessThan(12);
	});

	it("replays only recent failed PR attempts and looks up project threads without scanning history", async () => {
		const stub = (env as unknown as ControllerEnv).CONTROLLER.getByName("ci-bridge-reads");
		await runInDurableObject(stub, (instance: ControllerDO, state) => {
			const { ci, sessions } = (instance as unknown as { store: ControllerStore }).store;
			state.storage.sql.exec(
				"INSERT INTO projects (name, created_at) VALUES ('app', 0), ('other', 0)",
			);
			ci.insertWebhook({
				id: "hook",
				project: "app",
				githubRepo: "a/app",
				secret: "unused",
				createdAt: 1,
				updatedAt: 1,
			});
			ci.insertRun({
				id: "run",
				project: "app",
				workflowName: "CI",
				workflowYaml: "",
				status: "running",
				createdAt: 1_000_000,
				webhookId: "hook",
				githubRepo: "a/app",
				githubPrNumber: 12,
				sha: "abc",
			});
			for (let i = 0; i < 150; i++) {
				ci.upsertJob({
					id: String(i),
					runId: "run",
					jobKey: "job",
					name: "job",
					status: "completed",
					conclusion: "failure",
					endedAt: i,
				});
				state.storage.sql.exec(
					"INSERT INTO sessions (id, agent, project_id, started_at,last_active_at,ended_at,t3code_thread_id) SELECT ?, '', id, 0, 1, 1, 'old' FROM projects WHERE name='app'",
					String(i),
				);
			}
			for (const [id, conclusion] of [
				["failed", "failure"],
				["passed", "success"],
				["skipped", "skipped"],
				["cancelled", "cancelled"],
			]) {
				ci.upsertJob({
					id,
					runId: "run",
					jobKey: id,
					name: id,
					status: "completed",
					conclusion,
					endedAt: 1_001_000,
					attempt: 2,
				});
			}
			sessions.start("active", "", "app", { id: "thread", url: "" }, 1_000_000);
			sessions.start("other", "", "other", { id: "different", url: "" }, 1_000_000);
			sessions.start("ended", "", "app", { id: "recent", url: "" }, 999_000);
			sessions.endAndWorkspaces("ended", "done", 1_000_100);
		});
		for (const filter of [{ since: 1_000_000 }, { jobId: "failed" }]) {
			const { rowsRead, result } = await rowsReadBy(stub, (store) =>
				store.ci.failuresForBridge(filter),
			);
			expect(result).toMatchObject([
				{
					jobId: "failed",
					attempt: 2,
					githubHost: "github.com",
					githubRepo: "a/app",
					githubPrNumber: 12,
					candidateThreadIds: ["recent", "thread"],
				},
			]);
			expect(rowsRead).toBeLessThan(25);
		}
	});

	it("resumes only due GitHub status reports without scanning finished commits", async () => {
		const stub = (env as unknown as ControllerEnv).CONTROLLER.getByName("ci-report-reads");
		await runInDurableObject(stub, (instance: ControllerDO) => {
			const { ci } = (instance as unknown as { store: ControllerStore }).store;
			ci.insertWebhook({
				id: "hook",
				project: "app",
				githubRepo: "a/app",
				secret: "unused",
				createdAt: 1,
				updatedAt: 1,
			});
			for (const [index, id] of ["run", "newer", "other-sha"].entries()) {
				ci.insertRun({
					id,
					project: "app",
					workflowName: "CI",
					workflowYaml: "",
					status: "completed",
					createdAt: index + 1,
					webhookId: "hook",
					githubRepo: "a/app",
					sha: id === "other-sha" ? "def" : "abc",
				});
			}
			expect(ci.latestStatusRun(ci.getRun("run"), "github.com")).toBe("newer");
			for (let i = 0; i < 500; i++) {
				ci.saveStatusReport({
					scope: String(i),
					runId: "run",
					createdAt: 1,
					dueAt: i < 498 ? 0 : i,
					failures: 0,
					sent: "[]",
				});
			}
		});
		const { result, rowsRead } = await rowsReadBy(stub, ({ ci }) => ci.dueStatusReports(498));
		expect(result).toEqual(["498"]);
		expect(rowsRead).toBeLessThan(5);
	});

	it("seeks to the latest eligible CI attempt even after many reruns", async () => {
		const stub = (env as unknown as ControllerEnv).CONTROLLER.getByName("ci-attempt-reads");
		await runInDurableObject(stub, (instance: ControllerDO) => {
			const { ci } = (instance as unknown as { store: ControllerStore }).store;
			ci.insertRun({
				id: "run",
				project: "app",
				repo: "repo",
				workflowName: "CI",
				workflowYaml: "",
				treeSha: "tree",
				status: "running",
				createdAt: 1,
			});
			for (let attempt = 1; attempt <= 100; attempt++) {
				ci.upsertJob({
					id: "job",
					runId: "run",
					jobKey: "test",
					name: "test",
					specHash: "spec",
					status: "running",
					attempt,
					reusable: 1,
				});
				ci.updateJob("job", { status: "completed", conclusion: "success" });
			}
		});
		const { rowsRead, result } = await rowsReadBy(stub, (store) =>
			store.ci.findReusablePassingJob("app", "repo", "tree", "spec"),
		);
		expect(result?.attempt).toBe(100);
		expect(rowsRead).toBeLessThan(5);
	});

	it("look a command's view up by its id, whichever node holds it, without scanning node_state", async () => {
		const stub = (env as unknown as ControllerEnv).CONTROLLER.getByName("node-state-reads");
		await runInDurableObject(stub, (_instance: ControllerDO, state) => {
			for (let n = 0; n < 4; n++) {
				for (let i = 0; i < 500; i++) {
					state.storage.sql.exec(
						"INSERT INTO node_state (node_id, kind, id, doc) VALUES (?, 'workspace', ?, '{}')",
						`node-${n}`,
						`ws-${n}-${i}`,
					);
				}
			}
			state.storage.sql.exec(
				`INSERT INTO node_state (node_id, kind, id, doc) VALUES ('node-3', 'command', 'cmd-find-me', '{"id":"cmd-find-me"}')`,
			);
		});
		const { rowsRead, result } = await rowsReadBy(stub, (store) =>
			store.commands.view("cmd-find-me"),
		);
		expect(result?.nodeId).toBe("node-3");
		expect(rowsRead).toBeLessThan(4);
	});

	it("for the reviews a session has yet to finish read its done reviews and their unresolved findings only", async () => {
		const stub = (env as unknown as ControllerEnv).CONTROLLER.getByName("unresolved-reviews");
		await runInDurableObject(stub, (_instance: ControllerDO, state) => {
			const sql = state.storage.sql;
			sql.exec("INSERT INTO projects (name, created_at) VALUES ('rv', 0)");
			const pid = Number(sql.exec("SELECT id FROM projects WHERE name = 'rv'").one().id);
			const done = enumName(ReviewStateSchema, ReviewState.DONE);
			const closed = enumName(ReviewStateSchema, ReviewState.CLOSED);
			const decision = (d: FindingDecision) =>
				JSON.stringify({ decision: enumName(FindingDecisionSchema, d) });
			const review = (by: string, st: string) =>
				Number(
					sql
						.exec(
							`INSERT INTO reviews (project_id, state, requested_by, requested_at, updated_at, doc)
							 VALUES (?, ?, ?, 0, 0, '{"title":"t"}') RETURNING id`,
							pid,
							st,
							by,
						)
						.one().id,
				);
			// Other sessions' reviews, closed ones, and decided findings: none of it read.
			for (let i = 0; i < 300; i++) {
				const rid = review(`other-${i % 30}`, i % 2 ? done : closed);
				for (let f = 0; f < 5; f++) {
					sql.exec(
						"INSERT INTO review_findings (review_id, doc) VALUES (?, ?)",
						rid,
						decision(FindingDecision.ACCEPTED),
					);
				}
			}
			for (let i = 0; i < 50; i++) {
				const rid = review("me", closed);
				for (let f = 0; f < 5; f++) {
					sql.exec(
						"INSERT INTO review_findings (review_id, doc) VALUES (?, ?)",
						rid,
						decision(FindingDecision.FIXED),
					);
				}
			}
			const mine = review("me", done);
			sql.exec(
				"INSERT INTO review_findings (review_id, doc) VALUES (?, ?)",
				mine,
				decision(FindingDecision.FIXED),
			);
			sql.exec(
				"INSERT INTO review_findings (review_id, doc) VALUES (?, ?)",
				mine,
				decision(FindingDecision.ACCEPTED),
			);
			sql.exec(
				"INSERT INTO review_findings (review_id, doc) VALUES (?, ?)",
				mine,
				decision(FindingDecision.OPEN),
			);
		});
		const { rowsRead, result } = await rowsReadBy(stub, (store) =>
			store.reviews.unresolvedFor(["me", "nobody"], 5),
		);
		expect(result.map((u) => [u.open.length, u.accepted.length])).toEqual([[1, 1]]);
		expect(rowsRead).toBeLessThan(12);
	});

	it("for a snapshot do not grow with the history, decided findings, replies and old rows it does not show", async () => {
		const stub = (env as unknown as ControllerEnv).CONTROLLER.getByName("snapshot-cost");
		await snapshotRowsRead(stub);
		const before = await snapshotRowsRead(stub);

		await runInDurableObject(stub, (_instance: ControllerDO, state) => {
			const sql = state.storage.sql;
			const old = Date.now() - 3 * 86400_000;
			sql.exec("INSERT INTO projects (name, created_at) VALUES ('cost', ?)", old);
			const pid = Number(sql.exec("SELECT id FROM projects WHERE name = 'cost'").one().id);
			// Sessions that ended days ago, each with its released workspaces.
			for (let i = 0; i < 1500; i++) {
				sql.exec(
					`INSERT INTO sessions (id, agent, project_id, started_at, last_active_at, ended_at, end_reason)
					 VALUES (?, 'agent', ?, ?, ?, ?, 'ended')`,
					`old-${i}`,
					pid,
					old,
					old,
					old + 1,
				);
				for (let w = 0; w < 2; w++) {
					sql.exec(
						`INSERT INTO workspaces (id, session_id, node_id, agent, created_at, released_at)
						 VALUES (?, ?, 'node-gone', 'agent', ?, ?)`,
						`old-${i}-ws-${w}`,
						`old-${i}`,
						old,
						old + 1,
					);
				}
			}
			// Finished reviews whose findings were all decided.
			const done = enumName(ReviewStateSchema, ReviewState.DONE);
			const decided = JSON.stringify({
				decision: enumName(FindingDecisionSchema, FindingDecision.FIXED),
			});
			for (let i = 0; i < 300; i++) {
				const rid = Number(
					sql
						.exec(
							`INSERT INTO reviews (project_id, state, requested_by, requested_at, updated_at, doc)
							 VALUES (?, ?, 'agent', ?, ?, '{}') RETURNING id`,
							pid,
							done,
							old,
							old,
						)
						.one().id,
				);
				for (let f = 0; f < 5; f++) {
					sql.exec("INSERT INTO review_findings (review_id, doc) VALUES (?, ?)", rid, decided);
				}
			}
			// A thread's replies, and deleted threads.
			const root = Number(
				sql
					.exec(
						`INSERT INTO board_messages (project_id, by_actor, by_principal, created_at, doc)
						 VALUES (?, 'agent', 'agent', ?, '{}') RETURNING id`,
						pid,
						old,
					)
					.one().id,
			);
			for (let i = 0; i < 1500; i++) {
				sql.exec(
					`INSERT INTO board_messages (project_id, re, by_actor, by_principal, created_at, doc)
					 VALUES (?, ?, 'agent', 'agent', ?, '{}')`,
					pid,
					root,
					old,
				);
				sql.exec(
					`INSERT INTO board_messages (project_id, deleted, by_actor, by_principal, created_at, doc)
					 VALUES (?, 1, 'agent', 'agent', ?, '{}')`,
					pid,
					old,
				);
			}
			// Questions long handled.
			const handled = enumName(QuestionStateSchema, QuestionState.HANDLED);
			for (let i = 0; i < 500; i++) {
				sql.exec(
					`INSERT INTO questions (project_id, repo, state, rank, asked_by, asked_at, updated_at, doc)
					 VALUES (?, '', ?, ?, 'agent', ?, ?, '{}')`,
					pid,
					handled,
					i,
					old,
					old,
				);
			}
			// Placements and finished commands from days ago.
			for (let i = 0; i < 1500; i++) {
				sql.exec("INSERT INTO placements (at, session_id, doc) VALUES (?, '', '{}')", old);
				sql.exec(
					`INSERT INTO history (id, node_id, repo_id, ended_at, doc, project_id)
					 VALUES (?, 'node-gone', '', ?, '{}', ?)`,
					`old-cmd-${i}`,
					old,
					pid,
				);
			}
		});

		const after = await snapshotRowsRead(stub);
		const grown = [...after]
			.map(([q, n]) => [q, n - (before.get(q) ?? 0)] as const)
			.filter(([, n]) => n > 0)
			.sort((a, b) => b[1] - a[1]);
		// The one project and the one live thread it adds are all it shows of
		// that; the old code read some 10k rows more.
		expect(
			grown.reduce((sum, [, n]) => sum + n, 0),
			grown.map(([q, n]) => `${n}\t${q.slice(0, 160)}`).join("\n"),
		).toBeLessThan(50);
	});
});

function rowsWrittenBy<T>(
	stub: DurableObjectStub<ControllerDO>,
	fn: (store: ControllerStore) => T,
): Promise<{ rowsWritten: number; result: T }> {
	return runInDurableObject(stub, (instance: ControllerDO, state) => {
		const cursors: SqlStorageCursor<Record<string, SqlStorageValue>>[] = [];
		const exec = state.storage.sql.exec.bind(state.storage.sql);
		const spy = vi
			.spyOn(state.storage.sql, "exec")
			.mockImplementation((query: string, ...bindings: unknown[]) => {
				const cursor = exec(query, ...bindings);
				cursors.push(cursor);
				return cursor;
			});
		try {
			const result = fn((instance as unknown as { store: ControllerStore }).store);
			return { rowsWritten: cursors.reduce((n, c) => n + c.rowsWritten, 0), result };
		} finally {
			spy.mockRestore();
		}
	});
}

describe("ControllerDO SQLite writes", () => {
	it("skips no-op shared_base_holders, node heartbeat, and session touch writes on repeated 5s heartbeats", async () => {
		const stub = (env as unknown as ControllerEnv).CONTROLLER.getByName("heartbeat-write-cost");
		const base1 = create(SharedBaseSchema, {
			cell: create(CladefsCellSchema, {
				tenant: 0n,
				cell: 1001n,
				version: 1n,
				project: "hotbed",
				arch: "amd64",
				runtime: "vm",
			}),
		});
		const base2 = create(SharedBaseSchema, {
			cell: create(CladefsCellSchema, {
				tenant: 0n,
				cell: 1002n,
				version: 1n,
				project: "bouncer",
				arch: "amd64",
				runtime: "vm",
			}),
		});
		const hb = create(HeartbeatRequestSchema, {
			clusterId: "test",
			activeSessions: ["sess-1"],
		});

		await runInDurableObject(stub, (instance: ControllerDO) => {
			const store = (instance as unknown as { store: ControllerStore }).store;
			store.projects.add(
				"hotbed",
				[],
				create(StampSchema, { at: 1000n, session: "", host: "h", reason: "" }),
			);
			store.sessions.start("sess-1", "agent", "hotbed", { id: "", url: "" }, 1000);
			store.fleet.join("node-1", "host-1", "ramon", 1000);
			store.fleet.beat("node-1", hb, 2000);
			store.cladefs.recordHeldBases("node-1", "amd64", [base1, base2], [], 2000, 0n);
		});

		// Second heartbeat 5s later with unchanged held bases and active session:
		// zero SQLite writes to shared_base_holders, nodes, or sessions.
		const steady = await rowsWrittenBy(stub, (store) => {
			store.fleet.beat("node-1", hb, 7000);
			store.cladefs.recordHeldBases("node-1", "amd64", [base1, base2], [], 7000, 0n);
			return store.fleet.get("node-1").node.lastSeen;
		});
		expect(steady.rowsWritten).toBe(0);
		expect(steady.result).toBe(7000n);

		// Calling setDraining on another node invalidates FleetStore's cache;
		// node-1 must keep its fresh in-memory lastSeen (7000) rather than
		// regressing to SQLite's stale 2000 and appearing offline during drain.
		await runInDurableObject(stub, (instance: ControllerDO) => {
			const store = (instance as unknown as { store: ControllerStore }).store;
			store.fleet.join("node-2", "host-2", "ramon", 1000);
			store.fleet.setDraining("node-2", true, "cloud node shutting down");
			expect(store.fleet.get("node-1").node.lastSeen).toBe(7000n);
			expect(store.fleet.list().find((n) => n.node.id === "node-1")?.node.lastSeen).toBe(7000n);
		});

		// Dropping one base only deletes that holder row (not all holders).
		const dropped = await rowsWrittenBy(stub, (store) => {
			store.cladefs.recordHeldBases("node-1", "amd64", [base1], [], 12000, 0n);
		});
		expect(dropped.rowsWritten).toBeGreaterThan(0);
		expect(dropped.rowsWritten).toBeLessThanOrEqual(4);
	});

	it("does not overwrite a custom domain public_origin with workers.dev", async () => {
		const stub = (env as unknown as ControllerEnv).CONTROLLER.getByName("public-origin-sticky");
		await runInDurableObject(stub, async (instance: ControllerDO) => {
			const store = (instance as unknown as { store: ControllerStore }).store;
			const headers = {
				"Content-Type": "application/json",
				[INTERNAL_AUTH_HEADER]: JSON.stringify(caller),
				[INTERNAL_ORG_HEADER]: caller.orgId,
			};
			await instance.handleHttpRequest(
				new Request("https://hotbed.semistrict.com/hotbed.v1.ClusterService/ListNodes", {
					method: "POST",
					headers,
					body: "{}",
				}),
			);
			expect(store.meta.get("public_origin")).toBe("https://hotbed.semistrict.com");

			await instance.handleHttpRequest(
				new Request(
					"https://hotbed-controller.example.workers.dev/hotbed.v1.ClusterService/ListNodes",
					{
						method: "POST",
						headers,
						body: "{}",
					},
				),
			);
			expect(store.meta.get("public_origin")).toBe("https://hotbed.semistrict.com");
		});
	});
});
