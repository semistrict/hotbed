import { env, runInDurableObject } from "cloudflare:test";
import { describe, expect, it, vi } from "vitest";
import { INTERNAL_AUTH_HEADER, INTERNAL_ORG_HEADER, type CallerIdentity } from "../src/auth.ts";
import { hydrateBaseView } from "../src/context.ts";
import type { ControllerDO, ControllerEnv } from "../src/controller-do.ts";
import type { BoardIdentity, BoardStore } from "../src/board/store.ts";
import { LIVE_CLOUD_STATES } from "../src/store/cloud.ts";
import type { ControllerStore } from "../src/store/index.ts";
import { enumName } from "../src/enums.ts";
import { create } from "@bufbuild/protobuf";
import {
	BaseSchema,
	BaseState,
	BoardActorKind,
	BoardActorSchema,
	BoardAuthorSchema,
	CheckpointSchema,
	CladefsCellSchema,
	CloudNodeSchema,
	CloudNodeState,
	CloudflareCredentialSchema,
	CommandSchema,
	CommandState,
	DaemonLogLevel,
	EventSchema,
	FindingDecision,
	FindingDecisionSchema,
	FinishedCommandSchema,
	HeartbeatRequestSchema,
	MemoryContentSchema,
	MemoryScope,
	MemoryState,
	PlacementDecisionSchema,
	PromptSchema,
	PushEventsRequestSchema,
	QuestionState,
	QuestionStateSchema,
	RepoSchema,
	ReviewSchema,
	ReviewState,
	ReviewStateSchema,
	ScheduledCommandSchema,
	ScheduledRunSchema,
	SessionEventSchema,
	SharedBaseSchema,
	StampSchema,
	WorkerConfigSchema,
	WorkspaceCaptureSchema,
	WorkspaceSchema,
	WorkspaceSnapshotSchema,
	WorkspaceState,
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

	it("records no pass for a run that does not say which source it tests", async () => {
		const stub = (env as unknown as ControllerEnv).CONTROLLER.getByName("ci-attempt-source");
		await runInDurableObject(stub, (instance: ControllerDO) => {
			const { ci } = (instance as unknown as { store: ControllerStore }).store;
			for (const source of ["", "tree"]) {
				const runId = `run-${source}`;
				ci.insertRun({
					id: runId,
					project: "app",
					repo: "repo",
					workflowName: "CI",
					workflowYaml: "",
					sha: "sha",
					treeSha: "tree",
					source,
					status: "running",
					createdAt: 1,
				});
				ci.upsertJob({
					id: `${runId}/job`,
					runId,
					jobKey: "job",
					name: "job",
					sha: "sha",
					specHash: "spec",
					status: "running",
					attempt: 1,
					reusable: 1,
				});
				ci.updateJob(`${runId}/job`, { status: "completed", conclusion: "success" });
				expect(ci.findReusablePassingJob("app", "repo", "sha", "spec")).toBeUndefined();
				expect(ci.findReusablePassingJob("app", "repo", "tree", "spec")?.runId).toBe(
					source ? runId : undefined,
				);
			}
		});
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
				source: "tree",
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

		await runInDurableObject(stub, (instance: ControllerDO, state) => {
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
			// A thread's replies, deleted threads, and live completed task roots (#16598).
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
				sql.exec(
					`INSERT INTO board_messages (project_id, has_task, task_state, by_actor, by_principal, created_at, doc)
					 VALUES (?, 1, 'completed', 'agent', 'agent', ?, '{}')`,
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
			// Clear in-memory caches after raw-SQL seeding so the post-seed snapshot
			// exercises the real SQLite queries against the 1,501 threads.
			(
				instance as unknown as { boardSvc: { store: BoardStore } }
			).boardSvc.store.invalidateCaches();
		});

		const after = await snapshotRowsRead(stub);
		const grown = [...after]
			.map(([q, n]) => [q, n - (before.get(q) ?? 0)] as const)
			.filter(([, n]) => n > 0)
			.sort((a, b) => b[1] - a[1]);
		// The one project and its 1501 live threads add only O(#projects) reads;
		// the old code scanned every undeleted root and read thousands of rows.
		expect(
			grown.reduce((sum, [, n]) => sum + n, 0),
			grown.map(([q, n]) => `${n}\t${q.slice(0, 160)}`).join("\n"),
		).toBeLessThan(50);

		const counts = await runInDurableObject(stub, (instance: ControllerDO) => {
			const board = (
				instance as unknown as {
					boardSvc: {
						store: {
							projectBoardCounts: (
								nowMs: number,
							) => Map<string, { threads: number; openTasks: number }>;
						};
					};
				}
			).boardSvc.store;
			return board.projectBoardCounts(Date.now()).get("cost");
		});
		expect(counts).toMatchObject({ threads: 1501, openTasks: 0 });
	});

	it("keeps projects.board_threads_count exact across board thread mutations (#16598)", async () => {
		const stub = (env as unknown as ControllerEnv).CONTROLLER.getByName(
			"board-thread-count-triggers",
		);
		await runInDurableObject(stub, (instance: ControllerDO, state) => {
			const sql = state.storage.sql;
			const board = (instance as unknown as { boardSvc: { store: BoardStore } }).boardSvc.store;
			const now = Date.now();
			const pidA = Number(
				sql
					.exec("INSERT INTO projects (name, created_at) VALUES ('proj-a', ?) RETURNING id", now)
					.one().id,
			);
			const pidB = Number(
				sql
					.exec("INSERT INTO projects (name, created_at) VALUES ('proj-b', ?) RETURNING id", now)
					.one().id,
			);

			const assertExact = (wantA: number, wantB: number) => {
				board.invalidateCaches();
				const counts = board.projectBoardCounts(now);
				expect(counts.get("proj-a")?.threads ?? 0).toBe(wantA);
				expect(counts.get("proj-b")?.threads ?? 0).toBe(wantB);
				const actualA = Number(
					sql
						.exec(
							"SELECT COUNT(*) AS n FROM board_messages WHERE project_id = ? AND re IS NULL AND deleted = 0",
							pidA,
						)
						.one().n,
				);
				const actualB = Number(
					sql
						.exec(
							"SELECT COUNT(*) AS n FROM board_messages WHERE project_id = ? AND re IS NULL AND deleted = 0",
							pidB,
						)
						.one().n,
				);
				expect(actualA).toBe(wantA);
				expect(actualB).toBe(wantB);
			};

			assertExact(0, 0);

			// Insert two live roots, one reply, and one initially-deleted root in proj-a.
			const root1 = Number(
				sql
					.exec(
						"INSERT INTO board_messages (project_id, by_actor, by_principal, created_at, doc) VALUES (?, 'a', 'a', ?, '{}') RETURNING id",
						pidA,
						now,
					)
					.one().id,
			);
			const root2 = Number(
				sql
					.exec(
						"INSERT INTO board_messages (project_id, by_actor, by_principal, created_at, doc) VALUES (?, 'a', 'a', ?, '{}') RETURNING id",
						pidA,
						now,
					)
					.one().id,
			);
			const reply1 = Number(
				sql
					.exec(
						"INSERT INTO board_messages (project_id, re, by_actor, by_principal, created_at, doc) VALUES (?, ?, 'a', 'a', ?, '{}') RETURNING id",
						pidA,
						root1,
						now,
					)
					.one().id,
			);
			const deletedRoot = Number(
				sql
					.exec(
						"INSERT INTO board_messages (project_id, deleted, by_actor, by_principal, created_at, doc) VALUES (?, 1, 'a', 'a', ?, '{}') RETURNING id",
						pidA,
						now,
					)
					.one().id,
			);
			assertExact(2, 0);

			// Non-trigger columns (doc, task_state) leave count unchanged.
			sql.exec(
				"UPDATE board_messages SET doc = '{\"edited\":true}', task_state = 'completed' WHERE id = ?",
				root1,
			);
			assertExact(2, 0);

			// Soft-delete root1 (-1), soft-delete reply1 (no-op), restore root1 (+1).
			sql.exec("UPDATE board_messages SET deleted = 1 WHERE id = ?", root1);
			assertExact(1, 0);
			sql.exec("UPDATE board_messages SET deleted = 1 WHERE id = ?", reply1);
			assertExact(1, 0);
			sql.exec("UPDATE board_messages SET deleted = 0 WHERE id = ?", root1);
			assertExact(2, 0);

			// Move live root2 from proj-a to proj-b (-1 A, +1 B).
			sql.exec("UPDATE board_messages SET project_id = ? WHERE id = ?", pidB, root2);
			assertExact(1, 1);

			// Move deletedRoot and reply1 to proj-b (no count change).
			sql.exec(
				"UPDATE board_messages SET project_id = ? WHERE id IN (?, ?)",
				pidB,
				deletedRoot,
				reply1,
			);
			assertExact(1, 1);

			// Restore deletedRoot in proj-b (+1 B).
			sql.exec("UPDATE board_messages SET deleted = 0 WHERE id = ?", deletedRoot);
			assertExact(1, 2);

			// Hard-delete live root1 in proj-a (-1 A) and deleted reply1 (no-op).
			sql.exec("DELETE FROM board_messages WHERE id = ?", root1);
			assertExact(0, 2);
			sql.exec("DELETE FROM board_messages WHERE id = ?", reply1);
			assertExact(0, 2);
		});
	});

	it("keeps heartbeat building-base and deleted-cell checks independent of live workspaces, commands, snapshots, and captures", async () => {
		const stub = (env as unknown as ControllerEnv).CONTROLLER.getByName("heartbeat-read-cost");
		await runInDurableObject(stub, (_instance, state) => {
			const sql = state.storage.sql;
			for (let i = 0; i < 200; i++) {
				sql.exec(
					"INSERT INTO node_state (node_id, kind, id, doc) VALUES ('node-hb', 'workspace', ?, '{}')",
					`ws-${i}`,
				);
				sql.exec(
					"INSERT INTO node_state (node_id, kind, id, doc) VALUES ('node-hb', 'command', ?, '{}')",
					`cmd-${i}`,
				);
			}
			sql.exec(
				`INSERT INTO node_state (node_id, kind, id, doc) VALUES
				 ('node-hb', 'base', 'b-warm', '{"id":"b-warm","project":"hotbed","runtime":"vm","state":"BASE_STATE_WARM"}'),
				 ('node-hb', 'base', 'b-build', '{"id":"b-build","project":"cladefs","runtime":"vm","state":"BASE_STATE_BUILDING"}')`,
			);
			for (let i = 0; i < 100; i++) {
				sql.exec(
					`INSERT INTO workspace_snapshots (
						id, name, project, workspace_id, session_id, node_id,
						tenant, cell, version, arch, runtime, created_at, deleted_at, doc
					) VALUES (?, '', 'hotbed', 'ws-1', 'sess-1', 'node-hb', '0', ?, '1', 'amd64', 'vm', 1000, NULL, '{}')`,
					`snap-${i}`,
					String(1000 + i),
				);
				sql.exec(
					`INSERT INTO workspace_captures (
						id, project, workspace_id, session_id, node_id,
						tenant, cell, arch, runtime, created_at, updated_at, deleted_at, doc
					) VALUES (?, 'hotbed', 'ws-1', 'sess-1', 'node-hb', '0', ?, 'amd64', 'vm', 1000, 1000, NULL, '{}')`,
					`cap-${i}`,
					String(2000 + i),
				);
			}
		});

		const building = await rowsReadBy(stub, ({ nodeState }) => nodeState.buildingBases("node-hb"));
		expect(building.result.map((b) => b.id)).toEqual(["b-build"]);
		expect(building.rowsRead).toBeLessThan(10);

		const snapRetires = await rowsReadBy(stub, ({ snapshots }) =>
			snapshots.deletedCellsToRetire(0n),
		);
		expect(snapRetires.result).toEqual([]);
		expect(snapRetires.rowsRead).toBeLessThanOrEqual(2);

		const capRetires = await rowsReadBy(stub, ({ captures }) => captures.deletedCellsToRetire(0n));
		expect(capRetires.result).toEqual([]);
		expect(capRetires.rowsRead).toBeLessThanOrEqual(2);
	});

	it("caches projects, repos, worker configs, and cloudflare credentials with clone isolation and write invalidation", async () => {
		const stub = (env as unknown as ControllerEnv).CONTROLLER.getByName("heartbeat-store-caches");
		const stamp = create(StampSchema, { at: 1000n, session: "", host: "h", reason: "" });

		await runInDurableObject(stub, (instance: ControllerDO) => {
			const store = (instance as unknown as { store: ControllerStore }).store;
			store.projects.add("hotbed", ["github.com/semistrict/hotbed"], stamp);
			store.projects.putRepo(
				create(RepoSchema, { id: "hotbed", url: "https://github.com/semistrict/hotbed.git" }),
			);
			store.workerConfigs.set("", create(WorkerConfigSchema, { slice: "hotbed.slice" }), {
				replace: false,
				ifRevision: 0n,
				updatedBy: "ramon",
				nowMs: 1000,
			});
			store.cloudflareCredentials.put(
				create(CloudflareCredentialSchema, {
					name: "cloudflare",
					accountId: "acc-1",
					accountName: "Test",
				}),
				{ token: "tok-1", scopes: ["workers:write"] },
			);
			// Warm caches once.
			store.projects.list();
			store.projects.listRepos();
			store.workerConfigs.effective("ubu1", "node-1");
			store.cloudflareCredentials.resolve();
		});

		// Steady-state reads hit memory with zero SQLite rows read.
		const cached = await rowsReadBy(stub, (store) => {
			const ps = store.projects.list();
			const rs = store.projects.listRepos();
			const p = store.projects.get("hotbed");
			const holding = store.projects.holding("github.com/semistrict/hotbed");
			const wc = store.workerConfigs.effective("ubu1", "node-1");
			const cf = store.cloudflareCredentials.resolve();
			// Mutate returned copies to verify clone isolation.
			p.repos.push("mutated");
			rs[0].url = "mutated";
			if (wc) wc.slice = "mutated";
			if (cf) {
				cf.cred.accountName = "mutated";
				cf.secret.scopes?.push("mutated");
			}
			return {
				projects: ps.length,
				repos: rs.length,
				holding: holding.length,
				slice: store.workerConfigs.effective("ubu1", "node-1")?.slice,
				repoUrl: store.projects.listRepos()[0]?.url,
				accountName: store.cloudflareCredentials.resolve()?.cred.accountName,
				scopes: store.cloudflareCredentials.resolve()?.secret.scopes,
				projRepos: store.projects.get("hotbed").repos,
			};
		});
		expect(cached.rowsRead).toBe(0);
		expect(cached.result).toEqual({
			projects: 1,
			repos: 1,
			holding: 1,
			slice: "hotbed.slice",
			repoUrl: "https://github.com/semistrict/hotbed.git",
			accountName: "Test",
			scopes: ["workers:write"],
			projRepos: ["github.com/semistrict/hotbed"],
		});

		// Writes invalidate caches immediately.
		await runInDurableObject(stub, (instance: ControllerDO) => {
			const store = (instance as unknown as { store: ControllerStore }).store;
			store.projects.add("cladefs", ["github.com/semistrict/cladefs"], stamp);
			expect(store.projects.has("cladefs")).toBe(true);
			store.projects.deleteRepo("hotbed");
			expect(store.projects.listRepos()).toEqual([]);
			store.workerConfigs.set("ubu1", create(WorkerConfigSchema, { slice: "custom.slice" }), {
				replace: false,
				ifRevision: 0n,
				updatedBy: "ramon",
				nowMs: 2000,
			});
			expect(store.workerConfigs.effective("ubu1", "node-1")?.slice).toBe("custom.slice");
			store.cloudflareCredentials.delete("cloudflare");
			expect(store.cloudflareCredentials.resolve()).toBeNull();
		});
	});

	it("caches cloud secrets, shared_bases retirement candidates, and retired incarnations on heartbeats", async () => {
		const stub = (env as unknown as ControllerEnv).CONTROLLER.getByName("heartbeat-cladefs-caches");
		const base1 = create(SharedBaseSchema, {
			cell: create(CladefsCellSchema, {
				tenant: 0n,
				cell: 3001n,
				version: 1n,
				project: "hotbed",
				arch: "amd64",
				runtime: "vm",
			}),
		});
		const base2 = create(SharedBaseSchema, {
			cell: create(CladefsCellSchema, {
				tenant: 0n,
				cell: 3002n,
				version: 2n,
				project: "hotbed",
				arch: "amd64",
				runtime: "vm",
			}),
		});

		await runInDurableObject(stub, (instance: ControllerDO) => {
			const store = (instance as unknown as { store: ControllerStore }).store;
			store.cloud.putSecret({
				name: "cladefsd-env",
				value: "BUCKET=hotbed",
				updatedAt: 1000,
				updatedBy: "ramon",
			});
			store.cladefs.recordHeldBases("node-1", "amd64", [base1], [], 1000, 0n);
			// Replace base1 with base2 and stop holding base1 so base1 becomes retireable after grace.
			store.cladefs.recordHeldBases("node-1", "amd64", [base2], [], 2000, 0n);
			store.cladefs.recordRetiredIncarnation(777n, "node-old", "old-host", 5000);
			// Warm caches once.
			store.cloud.secret("cladefsd-env");
			store.cladefs.basesToRetire("node-1", 2000, 1000);
			store.cladefs.listPendingDecommissions(0);
		});

		// Steady-state reads hit memory with zero SQLite rows read.
		const cached = await rowsReadBy(stub, (store) => {
			const sec = store.cloud.secret("cladefsd-env");
			if (sec) sec.value = "mutated";
			const toRetire = store.cladefs.basesToRetire("node-1", 5000, 1000);
			if (toRetire[0]) toRetire[0].fencingToken = 999n;
			const decom = store.cladefs.listPendingDecommissions(4000);
			return {
				secretVal: store.cloud.secret("cladefsd-env")?.value,
				retireCells: toRetire.map((c) => c.cell),
				retireTokenUnmutated: store.cladefs.basesToRetire("node-1", 5000, 1000)[0]?.fencingToken,
				decom,
			};
		});
		expect(cached.rowsRead).toBe(0);
		expect(cached.result).toEqual({
			secretVal: "BUCKET=hotbed",
			retireCells: [3001n],
			retireTokenUnmutated: 0n,
			decom: [777n],
		});

		// Writes invalidate caches immediately.
		await runInDurableObject(stub, (instance: ControllerDO) => {
			const store = (instance as unknown as { store: ControllerStore }).store;
			store.cloud.deleteSecret("cladefsd-env");
			expect(store.cloud.secret("cladefsd-env")).toBeNull();
			store.cladefs.recordHeldBases("node-1", "amd64", [base2], [base1.cell!], 6000, 0n);
			expect(store.cladefs.basesToRetire("node-1", 9000, 1000)).toEqual([]);
			store.cladefs.prune(5000 + 8 * 24 * 3600_000);
			expect(store.cladefs.listPendingDecommissions(0)).toEqual([]);
		});
	});

	it("caches worker tokens, node_state heartbeat aggregates, snapshot/capture retires, and active capture cells", async () => {
		const stub = (env as unknown as ControllerEnv).CONTROLLER.getByName(
			"heartbeat-zero-read-caches",
		);
		const hb = create(HeartbeatRequestSchema, { clusterId: "test" });

		await runInDurableObject(stub, (instance: ControllerDO) => {
			const store = (instance as unknown as { store: ControllerStore }).store;
			store.fleet.join("node-1", "host-1", "ramon", 1000);
			store.tokens.putWorkerToken("hash-w1", "node-1", "host-1", 1000);
			store.nodeState.push(
				"node-1",
				create(PushEventsRequestSchema, {
					clusterId: "test",
					epoch: "ep-1",
					checkpoint: create(CheckpointSchema, {
						seq: 1n,
						bases: [
							create(BaseSchema, {
								id: "b-1",
								project: "hotbed",
								runtime: "vm",
								state: BaseState.BUILDING,
							}),
						],
						commands: [
							create(CommandSchema, {
								id: "c-run",
								sessionId: "",
								workspaceId: "ws-1",
								state: CommandState.RUNNING,
							}),
							create(CommandSchema, {
								id: "c-park",
								sessionId: "",
								workspaceId: "ws-1",
								state: CommandState.PAUSED,
							}),
						],
					}),
				}),
				1000,
				new Set(),
			);
			store.snapshots.put(
				create(WorkspaceSnapshotSchema, {
					id: "snap-1",
					project: "hotbed",
					createdAt: 1000n,
					cell: create(CladefsCellSchema, { tenant: 0n, cell: 5001n, version: 1n }),
				}),
			);
			store.snapshots.markDeleted("snap-1", 1500);

			store.captures.put(
				create(WorkspaceCaptureSchema, {
					id: "cap-active",
					project: "hotbed",
					createdAt: 1000n,
					updatedAt: 1000n,
					cell: create(CladefsCellSchema, { tenant: 0n, cell: 6001n, version: 1n }),
				}),
			);
			store.captures.put(
				create(WorkspaceCaptureSchema, {
					id: "cap-del",
					project: "hotbed",
					createdAt: 1000n,
					updatedAt: 1000n,
					cell: create(CladefsCellSchema, { tenant: 0n, cell: 6002n, version: 1n }),
				}),
			);
			store.captures.markDeleted("cap-del", 1500);

			// Warm caches once.
			store.fleet.beat("node-1", hb, 2000);
			store.nodeState.buildingBases("node-1");
			store.snapshots.deletedCellsToRetire(0n);
			store.captures.deletedCellsToRetire(0n);
			store.captures.completeByCell(0n, 9999n);
		});

		// Steady-state heartbeat reads hit memory with zero SQLite rows read.
		const cached = await rowsReadBy(stub, (store) => {
			const wt = store.tokens.findWorkerToken("hash-w1");
			if (wt) wt.hostname = "mutated";
			const sample = store.fleet.beat("node-1", hb, 7000);
			const building = store.nodeState.buildingBases("node-1");
			if (building[0]) building[0].project = "mutated";
			const snapRetire = store.snapshots.deletedCellsToRetire(0n);
			if (snapRetire[0]) snapRetire[0].fencingToken = 999n;
			const capRetire = store.captures.deletedCellsToRetire(0n);
			if (capRetire[0]) capRetire[0].fencingToken = 888n;
			// Checking 25 unrelated held bases while cap-active exists must not hit SQLite.
			let completedAny = false;
			for (let i = 0; i < 25; i++) {
				if (store.captures.completeByCell(0n, BigInt(7000 + i))) completedAny = true;
			}
			return {
				workerHost: store.tokens.findWorkerToken("hash-w1")?.hostname,
				counts: { running: sample.running, queued: sample.queued, parked: sample.parked },
				buildingProject: store.nodeState.buildingBases("node-1")[0]?.project,
				snapCell: snapRetire.map((c) => c.cell),
				snapTokenUnmutated: store.snapshots.deletedCellsToRetire(0n)[0]?.fencingToken,
				capCell: capRetire.map((c) => c.cell),
				capTokenUnmutated: store.captures.deletedCellsToRetire(0n)[0]?.fencingToken,
				completedAny,
			};
		});
		expect(cached.rowsRead).toBe(0);
		expect(cached.result).toEqual({
			workerHost: "host-1",
			counts: { running: 1, queued: 0, parked: 1 },
			buildingProject: "hotbed",
			snapCell: [5001n],
			snapTokenUnmutated: 0n,
			capCell: [6002n],
			capTokenUnmutated: 0n,
			completedAny: false,
		});

		// Mutations invalidate every cache immediately.
		await runInDurableObject(stub, (instance: ControllerDO) => {
			const store = (instance as unknown as { store: ControllerStore }).store;
			store.tokens.revokeWorkerTokensForNode("node-1", 8000);
			expect(store.tokens.findWorkerToken("hash-w1")).toBeNull();

			store.nodeState.push(
				"node-1",
				create(PushEventsRequestSchema, {
					clusterId: "test",
					epoch: "ep-1",
					events: [
						create(EventSchema, {
							seq: 2n,
							at: 8000n,
							change: {
								case: "base",
								value: {
									what: "ready",
									base: create(BaseSchema, {
										id: "b-1",
										project: "hotbed",
										runtime: "vm",
										state: BaseState.WARM,
									}),
								},
							},
						}),
						create(EventSchema, {
							seq: 3n,
							at: 8001n,
							change: {
								case: "command",
								value: {
									what: "exited",
									command: create(CommandSchema, {
										id: "c-run",
										sessionId: "",
										workspaceId: "ws-1",
										state: CommandState.SUCCEEDED,
									}),
								},
							},
						}),
					],
				}),
				8001,
				new Set(),
			);
			expect(store.nodeState.buildingBases("node-1")).toEqual([]);
			const afterBeat = store.fleet.beat("node-1", hb, 9000);
			expect({
				running: afterBeat.running,
				queued: afterBeat.queued,
				parked: afterBeat.parked,
			}).toEqual({
				running: 0,
				queued: 0,
				parked: 1,
			});

			store.snapshots.confirmRetired([create(CladefsCellSchema, { tenant: 0n, cell: 5001n })]);
			expect(store.snapshots.deletedCellsToRetire(0n)).toEqual([]);

			store.captures.confirmRetired([create(CladefsCellSchema, { tenant: 0n, cell: 6002n })]);
			expect(store.captures.deletedCellsToRetire(0n)).toEqual([]);

			expect(store.captures.completeByCell(0n, 6001n)).toBe(true);
			expect(store.captures.completeByCell(0n, 6001n)).toBe(false);
		});
	});

	it("uses partial indexes for CI GitHub delivery and check_run lookups without scanning history", async () => {
		const stub = (env as unknown as ControllerEnv).CONTROLLER.getByName("ci-partial-index-reads");
		await runInDurableObject(stub, (instance: ControllerDO) => {
			const { ci } = (instance as unknown as { store: ControllerStore }).store;
			for (let i = 0; i < 200; i++) {
				ci.insertRun({
					id: `run-${i}`,
					project: "app",
					workflowName: "CI",
					workflowYaml: "",
					status: "completed",
					createdAt: 1000 + i,
					githubDeliveryId: i === 150 ? "delivery-target" : "",
				});
				ci.upsertJob({
					id: `run-${i}/job`,
					runId: `run-${i}`,
					jobKey: "job",
					name: "job",
					status: "completed",
					conclusion: "success",
					githubCheckRunId: i === 150 ? "check-target" : "",
				});
			}
		});

		const delivery = await rowsReadBy(stub, ({ ci }) => ci.findRunByDeliveryId("delivery-target"));
		expect(delivery.result?.id).toBe("run-150");
		expect(delivery.rowsRead).toBeLessThan(5);

		const checkRun = await rowsReadBy(stub, ({ ci }) => ci.findJobByCheckRunId("check-target"));
		expect(checkRun.result?.id).toBe("run-150/job");
		expect(checkRun.rowsRead).toBeLessThan(5);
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

	it("serves repeated snapshot history, forks, placements, and daemonLog summary reads from memory", async () => {
		const stub = (env as unknown as ControllerEnv).CONTROLLER.getByName("snapshot-hot-caches");
		const now = 1_800_000_000_000;
		const dayMs = now - 24 * 3600_000;
		await runInDurableObject(stub, (instance: ControllerDO) => {
			const store = (instance as unknown as { store: ControllerStore }).store;
			store.projects.add("proj-a", [], create(StampSchema, { at: BigInt(now - 10_000) }));
			store.sessions.start("sess-1", "agent", "proj-a", { id: "", url: "" }, now - 9000);
			store.workspaces.addLive("ws-1", "sess-1", "node-1", "agent", now - 8000);
			store.commands.addHistory(
				"node-1",
				create(FinishedCommandSchema, {
					id: "cmd-1",
					sessionId: "sess-1",
					repoId: "repo-1",
					state: CommandState.SUCCEEDED,
					endedAt: BigInt(now - 5000),
				}),
			);
			store.fleet.addPlacement(
				create(PlacementDecisionSchema, { sessionId: "sess-1" }),
				now - 4000,
			);
			store.daemonLogs.log(DaemonLogLevel.WARN, "controller warning", undefined, now - 3000);
		});

		// Warm all 4 snapshot hot caches once.
		const warm = await rowsReadBy(stub, (store) => ({
			history: store.commands.snapshotHistorySince(dayMs),
			forks: store.workspaces.forksSince(dayMs),
			placements: store.fleet.placementsSince(dayMs, 50),
			logs: store.daemonLogs.summary("ctrl", now),
		}));
		expect(warm.rowsRead).toBeGreaterThan(0);
		expect(warm.result.history.map((h) => [h.id, h.project])).toEqual([["cmd-1", "proj-a"]]);
		expect(warm.result.forks).toHaveLength(1);
		expect(warm.result.placements).toHaveLength(1);
		expect(warm.result.logs.warns24h).toBe(1);

		// Subsequent 1s snapshot poll reads ZERO SQLite rows from all 4 stores.
		const steady = await rowsReadBy(stub, (store) => ({
			history: store.commands.snapshotHistorySince(dayMs + 1000),
			forks: store.workspaces.forksSince(dayMs + 1000),
			placements: store.fleet.placementsSince(dayMs + 1000, 50),
			logs: store.daemonLogs.summary("ctrl", now + 1000),
		}));
		expect(steady.rowsRead).toBe(0);
		expect(steady.result.history.map((h) => h.id)).toEqual(["cmd-1"]);
		expect(steady.result.forks).toHaveLength(1);
		expect(steady.result.placements).toHaveLength(1);
		expect(steady.result.logs.warns24h).toBe(1);

		// Adding a finished command updates snapshotHistoryCache incrementally (still 0 SQLite reads!).
		await runInDurableObject(stub, (instance: ControllerDO) => {
			const store = (instance as unknown as { store: ControllerStore }).store;
			store.commands.addHistory(
				"node-1",
				create(FinishedCommandSchema, {
					id: "cmd-2",
					sessionId: "sess-1",
					repoId: "repo-1",
					state: CommandState.SUCCEEDED,
					endedAt: BigInt(now - 2000),
				}),
			);
		});
		const afterAdd = await rowsReadBy(stub, (store) =>
			store.commands.snapshotHistorySince(dayMs + 2000),
		);
		expect(afterAdd.rowsRead).toBe(0);
		expect(afterAdd.result.map((h) => [h.id, h.project])).toEqual([
			["cmd-1", "proj-a"],
			["cmd-2", "proj-a"],
		]);

		// Sliding sinceMs past cmd-1 drops it without hitting SQLite.
		const slid = await rowsReadBy(stub, (store) => store.commands.snapshotHistorySince(now - 3000));
		expect(slid.rowsRead).toBe(0);
		expect(slid.result.map((h) => h.id)).toEqual(["cmd-2"]);
	});

	it("caches NodeStateStore views across nodes with clone isolation, partial dirty reloads, and reconcileMissing invalidation", async () => {
		const stub = (env as unknown as ControllerEnv).CONTROLLER.getByName("node-state-view-cache");
		const now = 1_800_000_000_000;
		const stamp = create(StampSchema, { at: BigInt(now), host: "h" });

		await runInDurableObject(stub, (instance: ControllerDO) => {
			const store = (instance as unknown as { store: ControllerStore }).store;
			store.projects.add("proj-a", [], stamp);
			store.sessions.start("sess-1", "agent", "proj-a", { id: "", url: "" }, now);
			store.fleet.join("node-a", "host-a", "ramon", now);
			store.fleet.join("node-b", "host-b", "ramon", now);
			store.workspaces.addLive("ws-a1", "sess-1", "node-a", "agent", now);

			store.nodeState.push(
				"node-a",
				create(PushEventsRequestSchema, {
					clusterId: "test",
					epoch: "ep-a",
					checkpoint: create(CheckpointSchema, {
						seq: 1n,
						bases: [
							create(BaseSchema, {
								id: "base-a1",
								project: "proj-a",
								runtime: "vm",
								command: "cmd-freshen-a1",
								state: BaseState.BUILDING,
							}),
						],
						workspaces: [
							create(WorkspaceSchema, {
								id: "ws-a1",
								sessionId: "sess-1",
								state: WorkspaceState.ACTIVE,
							}),
						],
						commands: [
							create(CommandSchema, {
								id: "cmd-a1",
								sessionId: "sess-1",
								workspaceId: "ws-a1",
								state: CommandState.RUNNING,
							}),
						],
					}),
				}),
				now,
				new Set(),
			);

			const bBases = Array.from({ length: 10 }, (_, i) =>
				create(BaseSchema, {
					id: `base-b-${i}`,
					project: "proj-a",
					runtime: "vm",
					state: BaseState.WARM,
				}),
			);
			store.nodeState.push(
				"node-b",
				create(PushEventsRequestSchema, {
					clusterId: "test",
					epoch: "ep-b",
					checkpoint: create(CheckpointSchema, {
						seq: 1n,
						bases: bBases,
					}),
				}),
				now,
				new Set(),
			);
		});

		// Warm allViews once.
		const warm = await rowsReadBy(stub, (store) => store.nodeState.allViews());
		expect(warm.rowsRead).toBeGreaterThan(10);
		expect([...warm.result.keys()].sort()).toEqual(["node-a", "node-b"]);

		// Steady-state reads hit memory with zero SQLite reads, including derived heartbeat helpers,
		// CommandStore.view / baseBuiltBy, and empty toRelease.
		const steady = await rowsReadBy(stub, (store) => {
			const all = store.nodeState.allViews();
			const va = store.nodeState.view("node-a");
			const bb = store.nodeState.buildingBases("node-a");
			const cc = store.nodeState.commandStateCounts("node-a");
			const relB = store.nodeState.toRelease("node-b");
			const cmdView = store.commands.view("cmd-a1");
			const builtBase = store.commands.baseBuiltBy("cmd-freshen-a1");
			const missingBase = store.commands.baseBuiltBy("cmd-does-not-exist");
			// Mutate returned copies to verify clone isolation.
			va.bases[0].project = "mutated";
			all.get("node-a")?.workspaces.push(create(WorkspaceSchema, { id: "mutated" }));
			if (cmdView) cmdView.cmd.workspaceId = "mutated";
			if (builtBase) builtBase.base.project = "mutated";
			return {
				nodeCount: all.size,
				baseProject: store.nodeState.view("node-a").bases[0]?.project,
				wsIds: store.nodeState.view("node-a").workspaces.map((w) => w.id),
				buildingIds: bb.map((b) => b.id),
				counts: cc,
				relB,
				cmdNode: cmdView?.nodeId,
				cmdWsAfterMutation: store.commands.view("cmd-a1")?.cmd.workspaceId,
				builtBaseId: builtBase?.base.id,
				builtBaseProjectAfterMutation: store.commands.baseBuiltBy("cmd-freshen-a1")?.base.project,
				missingBase,
			};
		});
		expect(steady.rowsRead).toBe(0);
		expect(steady.result).toEqual({
			nodeCount: 2,
			baseProject: "proj-a",
			wsIds: ["ws-a1"],
			buildingIds: ["base-a1"],
			counts: { running: 1, queued: 0, parked: 0 },
			relB: [],
			cmdNode: "node-a",
			cmdWsAfterMutation: "ws-a1",
			builtBaseId: "base-a1",
			builtBaseProjectAfterMutation: "proj-a",
			missingBase: null,
		});

		// Mutating only node-a reloads only node-a's rows on the next allViews() (leaving node-b's 10 bases untouched).
		await runInDurableObject(stub, (instance: ControllerDO) => {
			const store = (instance as unknown as { store: ControllerStore }).store;
			store.nodeState.push(
				"node-a",
				create(PushEventsRequestSchema, {
					clusterId: "test",
					epoch: "ep-a",
					events: [
						create(EventSchema, {
							seq: 2n,
							at: BigInt(now + 1000),
							change: {
								case: "base",
								value: {
									what: "ready",
									base: create(BaseSchema, {
										id: "base-a1",
										project: "proj-a",
										runtime: "vm",
										state: BaseState.WARM,
									}),
								},
							},
						}),
					],
				}),
				now + 1000,
				new Set(),
			);
		});
		const partialReload = await rowsReadBy(stub, (store) => store.nodeState.allViews());
		expect(partialReload.rowsRead).toBeLessThan(8);
		expect(partialReload.result.get("node-a")?.bases[0]?.state).toBe(BaseState.WARM);
		expect(partialReload.result.get("node-b")?.bases).toHaveLength(10);

		// reconcileMissing invalidates node-a's cached workspace immediately.
		await runInDurableObject(stub, (instance: ControllerDO) => {
			const store = (instance as unknown as { store: ControllerStore }).store;
			store.workspaces.reconcileMissing("ws-a1", now + 2000, "missing on worker");
			expect(store.nodeState.view("node-a").workspaces).toEqual([]);
			expect(store.nodeState.allViews().get("node-a")?.workspaces).toEqual([]);
			store.fleet.retire("node-b", now + 2000);
			expect([...store.nodeState.allViews().keys()]).toEqual(["node-a"]);
		});
	});

	it("caches project-level snapshot counts with clone isolation, write invalidation, and rollback safety", async () => {
		const stub = (env as unknown as ControllerEnv).CONTROLLER.getByName("project-counts-caches");
		const now = 1_800_000_000_000;
		const stamp = create(StampSchema, { at: BigInt(now), session: "sess-1", host: "h" });

		await runInDurableObject(stub, (instance: ControllerDO) => {
			const store = (instance as unknown as { store: ControllerStore }).store;
			store.projects.add("proj-a", [], stamp);
			store.sessions.start("sess-1", "agent", "proj-a", { id: "", url: "" }, now);
			store.schedules.put(
				create(ScheduledCommandSchema, {
					name: "nightly",
					project: "proj-a",
					cron: "0 4 * * *",
					nextAt: BigInt(now + 60_000),
				}),
			);
			store.questions.add(
				"proj-a",
				"",
				[create(PromptSchema, { header: "H", question: "Q?" })],
				null,
				stamp,
			);
			store.reviews.add(
				"proj-a",
				create(ReviewSchema, {
					state: ReviewState.REQUESTED,
					requested: stamp,
					title: "R1",
				}),
			);
			const mem = store.memories.propose({
				scope: MemoryScope.PROJECT,
				project: "proj-a",
				repo: "",
				content: create(MemoryContentSchema, {
					slug: "mem-1",
					summary: "s",
					body: "b",
				}),
				supersedesIds: [],
				by: stamp,
			});
			store.memories.change(mem.id, "proposed", stamp, (m) => {
				m.state = MemoryState.PROPOSED;
			});
			// Warm all 5 project-count caches once.
			store.sessions.liveByProject();
			store.schedules.countByProject();
			store.schedules.hasActive();
			store.questions.pendingByProject();
			store.reviews.counts();
			store.memories.pendingCounts();
		});

		// Steady-state 1s snapshot poll reads ZERO SQLite rows across all 5 count caches.
		const steady = await rowsReadBy(stub, (store) => {
			const live = store.sessions.liveByProject();
			const hasLive = store.sessions.hasLive();
			const scheds = store.schedules.countByProject();
			const hasActive = store.schedules.hasActive();
			const questions = store.questions.pendingByProject();
			const reviews = store.reviews.counts();
			const mems = store.memories.pendingCounts();
			// Mutate returned values to verify clone isolation.
			live.set("proj-a", 99);
			scheds.set("proj-a", 99);
			const q = questions.get("proj-a");
			if (q) q.open = 99;
			reviews.active.set("proj-a", 99);
			mems.byProject.set("proj-a", 99);
			return {
				live: store.sessions.liveByProject().get("proj-a"),
				hasLive,
				scheds: store.schedules.countByProject().get("proj-a"),
				hasActive,
				qOpen: store.questions.pendingByProject().get("proj-a")?.open,
				revActive: store.reviews.counts().active.get("proj-a"),
				memPending: store.memories.pendingCounts().byProject.get("proj-a"),
			};
		});
		expect(steady.rowsRead).toBe(0);
		expect(steady.result).toEqual({
			live: 1,
			hasLive: true,
			scheds: 1,
			hasActive: true,
			qOpen: 1,
			revActive: 1,
			memPending: 1,
		});

		// Writes and rollbacks keep every cache exact.
		await runInDurableObject(stub, (instance: ControllerDO) => {
			const store = (instance as unknown as { store: ControllerStore }).store;
			// Rolled-back transaction must not leave stale cache state.
			expect(() =>
				store.kernel.tx(() => {
					store.sessions.endAndWorkspaces("sess-1", "done", now + 1000);
					throw new Error("boom");
				}),
			).toThrow("boom");
			expect(store.sessions.liveByProject().get("proj-a")).toBe(1);
			expect(store.sessions.hasLive()).toBe(true);

			// Committed writes invalidate immediately.
			store.sessions.endAndWorkspaces("sess-1", "done", now + 2000);
			expect(store.sessions.liveByProject().get("proj-a") ?? 0).toBe(0);
			expect(store.sessions.hasLive()).toBe(false);

			store.schedules.delete("nightly");
			expect(store.schedules.countByProject().get("proj-a") ?? 0).toBe(0);
			expect(store.schedules.hasActive()).toBe(false);

			store.memories.change(1, "approved", stamp, (m) => {
				m.state = MemoryState.APPROVED;
			});
			expect(store.memories.pendingCounts().total).toBe(0);
		});
	});

	it("caches SessionStore.recent and ScheduleStore list/recentRuns/allLiveRuns with cross-store invalidation", async () => {
		const stub = (env as unknown as ControllerEnv).CONTROLLER.getByName("snapshot-sessions-scheds");
		const now = 1_800_000_000_000;
		const dayMs = now - 24 * 3600_000;
		const stamp = create(StampSchema, { at: BigInt(now), host: "h" });

		await runInDurableObject(stub, (instance: ControllerDO) => {
			const store = (instance as unknown as { store: ControllerStore }).store;
			store.projects.add("proj-a", [], stamp);
			store.sessions.start("sess-live", "agent", "proj-a", { id: "", url: "" }, now - 5000);
			store.sessions.start("sess-ended", "agent", "proj-a", { id: "", url: "" }, now - 8000);
			store.sessions.endAndWorkspaces("sess-ended", "done", now - 4000);
			store.workspaces.addLive("ws-1", "sess-live", "node-1", "agent", now - 4500);
			store.schedules.put(
				create(ScheduledCommandSchema, {
					name: "nightly",
					project: "proj-a",
					cron: "0 4 * * *",
					nextAt: BigInt(now + 60_000),
				}),
			);
			store.schedules.addRun(
				create(ScheduledRunSchema, {
					schedule: "nightly",
					sessionId: "sess-live",
					commandId: "cmd-1",
				}),
			);
			// Warm caches once.
			store.sessions.recent(dayMs, "", "");
			store.schedules.list("");
			store.schedules.recentRuns("", 10);
			store.schedules.allLiveRuns();
		});

		// Steady-state 1s snapshot poll reads ZERO SQLite rows, even as dayMs slides forward.
		const steady = await rowsReadBy(stub, (store) => {
			const sessions = store.sessions.recent(dayMs + 1000, "", "");
			const scheds = store.schedules.list("");
			const runs = store.schedules.recentRuns("", 10);
			const liveRuns = store.schedules.allLiveRuns();
			// Mutate returned copies to verify clone isolation.
			sessions[0].workspaceIds.push("mutated");
			scheds[0].cron = "mutated";
			const nightlyRun = runs.get("nightly")?.[0];
			if (nightlyRun) nightlyRun.commandId = "mutated";
			liveRuns[0].commandId = "mutated";
			const fresh = store.sessions.recent(dayMs + 2000, "", "");
			const liveSess = fresh.find((s) => s.id === "sess-live");
			return {
				sessionIds: fresh.map((s) => s.id).sort(),
				wsIds: liveSess?.workspaceIds,
				schedName: liveSess?.schedule,
				schedRunning: liveSess?.scheduleRunning,
				cron: store.schedules.list("")[0]?.cron,
				runCmd: store.schedules.recentRuns("", 10).get("nightly")?.[0]?.commandId,
				liveRunCmd: store.schedules.allLiveRuns()[0]?.commandId,
			};
		});
		expect(steady.rowsRead).toBe(0);
		expect(steady.result).toEqual({
			sessionIds: ["sess-ended", "sess-live"],
			wsIds: ["ws-1"],
			schedName: "nightly",
			schedRunning: true,
			cron: "0 4 * * *",
			runCmd: "cmd-1",
			liveRunCmd: "cmd-1",
		});

		// Sliding sinceMs past sess-ended drops it in memory with ZERO SQLite reads.
		const slid = await rowsReadBy(stub, (store) => store.sessions.recent(now - 3000, "", ""));
		expect(slid.rowsRead).toBe(0);
		expect(slid.result.map((s) => s.id)).toEqual(["sess-live"]);

		// Cross-store mutations (workspace release + schedule run finish) invalidate sessions.recent immediately.
		await runInDurableObject(stub, (instance: ControllerDO) => {
			const store = (instance as unknown as { store: ControllerStore }).store;
			store.workspaces.release("ws-1", now, "released");
			const liveRun = store.schedules.allLiveRuns()[0];
			liveRun.endedAt = BigInt(now);
			store.schedules.updateLiveRun(liveRun);

			const after = store.sessions.recent(dayMs, "", "");
			const liveSess = after.find((s) => s.id === "sess-live");
			expect(liveSess?.workspaceIds).toEqual([]);
			expect(liveSess?.scheduleRunning).toBe(false);
			expect(store.schedules.allLiveRuns()).toEqual([]);
		});
	});

	it("BoardStore caches projectBoardCounts, claim lease horizon, and board schedules with zero steady-state reads", async () => {
		const stub = (env as unknown as ControllerEnv).CONTROLLER.getByName(
			`board-cache-${crypto.randomUUID()}`,
		);
		const now = Date.now();
		const stamp = create(StampSchema, { at: BigInt(now), host: "h" });
		const identity: BoardIdentity = {
			author: create(BoardAuthorSchema, {
				actor: "agent:test",
				principal: "ramon@echophase.com",
				sessionId: "sess-1",
			}),
			actor: create(BoardActorSchema, {
				id: "agent:test",
				kind: BoardActorKind.AGENT,
				handle: "tester",
				name: "Tester",
				sessionId: "sess-1",
			}),
			isAdmin: true,
		};

		let schedId = 0;
		const leaseSec = 60;
		await runInDurableObject(stub, (instance: ControllerDO) => {
			const store = (instance as unknown as { store: ControllerStore }).store;
			const board = (instance as unknown as { boardSvc: { store: BoardStore } }).boardSvc.store;
			store.projects.add("proj-b", [], stamp);
			board.postMessage({
				project: "proj-b",
				re: 0,
				text: "plain thread",
				labels: {},
				attachmentIds: [],
				idempotencyKey: "",
				afterId: 0,
				identity,
				nowMs: now,
			});
			board.createTask({
				project: "proj-b",
				re: 0,
				text: "claimed task",
				labels: {},
				attachmentIds: [],
				needs: [],
				forActor: "",
				claim: true,
				leaseSeconds: leaseSec,
				idempotencyKey: "",
				identity,
				nowMs: now,
			});
			const sched = board.createSchedule({
				project: "proj-b",
				re: 0,
				text: "scheduled reminder",
				labels: {},
				attachmentIds: [],
				inSeconds: 300,
				atMs: 0,
				everySeconds: 0,
				untilMs: 0,
				forSeconds: 0,
				times: 0,
				identity,
				nowMs: now,
			});
			schedId = Number(sched.schedule.id);

			// Warm all BoardStore caches once.
			const counts = board.projectBoardCounts(now);
			expect(counts.get("proj-b")).toEqual({
				threads: 2,
				openTasks: 1,
				readyTasks: 0,
				blockedTasks: 0,
			});
			expect(board.hasPendingWork(now)).toBe(true);
			expect(board.expireDueLeases(now)).toEqual([]);
			expect(board.tickDueSchedules(now)).toEqual([]);
		});

		// Steady-state calls before lease expiry and before schedule due time read ZERO SQLite rows.
		const steady = await runInDurableObject(stub, (instance: ControllerDO, state) => {
			const board = (instance as unknown as { boardSvc: { store: BoardStore } }).boardSvc.store;
			const cursors: SqlStorageCursor<Record<string, SqlStorageValue>>[] = [];
			const exec = state.storage.sql.exec.bind(state.storage.sql);
			const spy = vi
				.spyOn(state.storage.sql, "exec")
				.mockImplementation((q: string, ...args: unknown[]) => {
					const c = exec(q, ...args);
					cursors.push(c);
					return c;
				});
			try {
				const c1 = board.projectBoardCounts(now + 10_000);
				// Mutate returned copy to verify isolation.
				const pb = c1.get("proj-b");
				if (pb) pb.openTasks = 999;
				const c2 = board.projectBoardCounts(now + 20_000);
				const pending = board.hasPendingWork(now + 20_000);
				const expired = board.expireDueLeases(now + 20_000);
				const due = board.tickDueSchedules(now + 20_000);
				return {
					rowsRead: cursors.reduce((sum, c) => sum + c.rowsRead, 0),
					counts: c2.get("proj-b"),
					pending,
					expired,
					due,
				};
			} finally {
				spy.mockRestore();
			}
		});
		expect(steady.rowsRead).toBe(0);
		expect(steady.counts).toEqual({
			threads: 2,
			openTasks: 1,
			readyTasks: 0,
			blockedTasks: 0,
		});
		expect(steady.pending).toBe(true);
		expect(steady.expired).toEqual([]);
		expect(steady.due).toEqual([]);

		// Crossing the claimed task's lease expiry invalidates projectBoardCounts and triggers expireDueLeases.
		await runInDurableObject(stub, (instance: ControllerDO) => {
			const board = (instance as unknown as { boardSvc: { store: BoardStore } }).boardSvc.store;
			const atExpiry = now + leaseSec * 1000;
			expect(board.projectBoardCounts(atExpiry).get("proj-b")).toEqual({
				threads: 2,
				openTasks: 1,
				readyTasks: 1,
				blockedTasks: 0,
			});
			expect(board.expireDueLeases(atExpiry)).toEqual(["proj-b"]);
			board.cancelSchedule(schedId, identity, "done");
			expect(board.hasPendingWork(atExpiry)).toBe(false);
		});

		// With no claimed tasks and no pending schedules, renewSessionLeases/expireDueLeases/tickDueSchedules/hasPendingWork all read ZERO SQLite rows.
		const idle = await runInDurableObject(stub, (instance: ControllerDO, state) => {
			const board = (instance as unknown as { boardSvc: { store: BoardStore } }).boardSvc.store;
			const cursors: SqlStorageCursor<Record<string, SqlStorageValue>>[] = [];
			const exec = state.storage.sql.exec.bind(state.storage.sql);
			const spy = vi
				.spyOn(state.storage.sql, "exec")
				.mockImplementation((q: string, ...args: unknown[]) => {
					const c = exec(q, ...args);
					cursors.push(c);
					return c;
				});
			try {
				const atLater = now + leaseSec * 1000 + 5000;
				const renewed = board.renewSessionLeases(new Set(["sess-1"]), atLater);
				const expired = board.expireDueLeases(atLater);
				const due = board.tickDueSchedules(atLater);
				const pending = board.hasPendingWork(atLater);
				return {
					rowsRead: cursors.reduce((sum, c) => sum + c.rowsRead, 0),
					renewed,
					expired,
					due,
					pending,
				};
			} finally {
				spy.mockRestore();
			}
		});
		expect(idle.rowsRead).toBe(0);
		expect(idle.renewed).toBe(0);
		expect(idle.expired).toEqual([]);
		expect(idle.due).toEqual([]);
		expect(idle.pending).toBe(false);

		// End-to-end steady-state GetSnapshot executes literally ZERO SQLite reads
		// across the entire ControllerDO (auth/tenant checks, snapshot data tables,
		// and maintenance alarm checks included).
		await snapshotRowsRead(stub); // warm snapshot + alarm + tenant caches
		const secondSnapshot = await snapshotRowsRead(stub);
		const allSnapshotReads = [...secondSnapshot.entries()].filter(([, n]) => n > 0);
		expect(allSnapshotReads).toEqual([]);
	});

	it("caches MetaStore, CloudStore live nodes, CladefsStore legacy tenant check, and CIStore active-work probes with rollback safety", async () => {
		const stub = (env as unknown as ControllerEnv).CONTROLLER.getByName(
			`infra-store-caches-${crypto.randomUUID()}`,
		);
		const now = 1_800_000_000_000;
		const stamp = create(StampSchema, { at: BigInt(now), host: "h" });

		await runInDurableObject(stub, (instance: ControllerDO) => {
			const store = (instance as unknown as { store: ControllerStore }).store;
			store.meta.set("custom_key", "v1");
			store.cloud.add(
				create(CloudNodeSchema, {
					hostname: "cloud-1",
					state: CloudNodeState.READY,
					nodeId: "node-cloud-1",
					created: stamp,
				}),
				"join-1",
			);
			store.ci.insertRun({
				id: "run-done",
				project: "proj-ci",
				workflowName: "CI",
				workflowYaml: "",
				status: "completed",
				createdAt: now,
			});
			store.ci.upsertWorkflow({
				id: "wf-1",
				project: "proj-ci",
				name: "nightly",
				workflowName: "Nightly",
				workflowYaml: "",
				paused: 0,
				nextAt: now + 60_000,
				createdAt: now,
				updatedAt: now,
			});
			store.ci.saveStatusReport({
				scope: "scope-1",
				runId: "run-done",
				createdAt: now,
				dueAt: now + 30_000,
				sent: "[]",
				failures: 0,
			});
			// Warm caches once.
			expect(store.meta.get("custom_key")).toBe("v1");
			expect(store.meta.get("missing_key")).toBeNull();
			expect(store.cloud.hasLive()).toBe(true);
			expect(store.cloud.list(LIVE_CLOUD_STATES)).toHaveLength(1);
			expect(store.cladefs.hasLegacyTenantZeroData()).toBe(false);
			expect(store.ci.hasActiveWork()).toBe(true);
			expect(store.ci.activeRuns()).toEqual([]);
			expect(store.ci.dueWorkflows(now)).toEqual([]);
			expect(store.ci.dueStatusReports(now)).toEqual([]);
		});

		// Steady-state calls read ZERO SQLite rows and preserve clone isolation.
		const steady = await rowsReadBy(stub, (store) => {
			const val = store.meta.get("custom_key");
			const missing = store.meta.get("missing_key");
			const hasLive = store.cloud.hasLive();
			const liveNodes = store.cloud.list(LIVE_CLOUD_STATES);
			liveNodes[0].nodeId = "mutated";
			const readyNodes = store.cloud.list([CloudNodeState.READY]);
			const legacyTenant = store.cladefs.hasLegacyTenantZeroData();
			const hasActiveCI = store.ci.hasActiveWork();
			const activeRuns = store.ci.activeRuns();
			const dueWfs = store.ci.dueWorkflows(now + 10_000);
			const dueReports = store.ci.dueStatusReports(now + 10_000);
			return {
				val,
				missing,
				hasLive,
				readyNodeId: readyNodes[0]?.nodeId,
				legacyTenant,
				hasActiveCI,
				activeRuns: activeRuns.length,
				dueWfs: dueWfs.length,
				dueReports: dueReports.length,
			};
		});
		expect(steady.rowsRead).toBe(0);
		expect(steady.result).toEqual({
			val: "v1",
			missing: null,
			hasLive: true,
			readyNodeId: "node-cloud-1",
			legacyTenant: false,
			hasActiveCI: true,
			activeRuns: 0,
			dueWfs: 0,
			dueReports: 0,
		});

		// Rolled-back writes must not poison caches; committed writes invalidate immediately.
		await runInDurableObject(stub, (instance: ControllerDO) => {
			const store = (instance as unknown as { store: ControllerStore }).store;
			expect(() =>
				store.kernel.tx(() => {
					store.meta.set("custom_key", "rolled-back");
					store.cloud.save(
						create(CloudNodeSchema, {
							hostname: "cloud-1",
							state: CloudNodeState.DESTROYED,
							nodeId: "node-cloud-1",
							created: stamp,
						}),
					);
					store.ci.updateWorkflow("wf-1", { paused: 1 });
					throw new Error("rollback");
				}),
			).toThrow("rollback");
			expect(store.meta.get("custom_key")).toBe("v1");
			expect(store.cloud.hasLive()).toBe(true);
			expect(store.ci.dueWorkflows(now + 60_000)).toHaveLength(1);
			expect(store.ci.dueStatusReports(now + 30_000)).toEqual(["scope-1"]);

			// Committed mutations clear active state and update legacy tenant flag.
			store.meta.delete("custom_key");
			expect(store.meta.get("custom_key")).toBeNull();
			store.cloud.save(
				create(CloudNodeSchema, {
					hostname: "cloud-1",
					state: CloudNodeState.DESTROYED,
					nodeId: "node-cloud-1",
					created: stamp,
				}),
			);
			expect(store.cloud.hasLive()).toBe(false);
			expect(store.cloud.list(LIVE_CLOUD_STATES)).toEqual([]);

			store.ci.updateWorkflow("wf-1", { paused: 1 });
			store.ci.saveStatusReport({
				scope: "scope-1",
				runId: "run-done",
				createdAt: now,
				dueAt: 0,
				sent: "[]",
				failures: 0,
			});
			expect(store.ci.hasActiveWork()).toBe(false);

			store.cladefs.recordCapturedBase(
				"node-1",
				"amd64",
				create(SharedBaseSchema, {
					cell: create(CladefsCellSchema, {
						tenant: 0n,
						cell: 42n,
						version: 1n,
						project: "proj-ci",
						arch: "amd64",
						runtime: "vm",
					}),
				}),
				now,
			);
			expect(store.cladefs.hasLegacyTenantZeroData()).toBe(true);
		});
	});

	it("heals orphaned running CI jobs under completed runs and reaps their retired-node sessions", async () => {
		const stub = (env as unknown as ControllerEnv).CONTROLLER.getByName(
			`ci-orphan-job-reconcile-${crypto.randomUUID()}`,
		);
		const oldMs = Date.now() - 24 * 3600_000;
		const nowMs = Date.now();
		const stamp = create(StampSchema, { at: BigInt(oldMs), host: "h" });

		await runInDurableObject(stub, (instance: ControllerDO) => {
			const store = (instance as unknown as { store: ControllerStore }).store;
			store.projects.add("cladefs", [], stamp);
			store.fleet.join("node-retired", "old-cloud-node", "ramon", oldMs);
			store.fleet.retire("node-retired", oldMs + 1000);
			store.sessions.start(
				"ci-orphan-sess",
				"ci:CI/changes",
				"cladefs",
				{ id: "", url: "" },
				oldMs,
			);
			store.workspaces.addLive("ws-orphan", "ci-orphan-sess", "node-retired", "ci", oldMs);

			// Completed run with an orphaned job still marked status="running" (and one still "queued").
			store.ci.insertRun({
				id: "ci-done",
				project: "cladefs",
				workflowName: "CI",
				workflowYaml: "",
				status: "completed",
				conclusion: "cancelled",
				createdAt: oldMs,
				endedAt: oldMs + 5,
			});
			store.ci.upsertJob({
				id: "ci-done/changes",
				runId: "ci-done",
				jobKey: "changes",
				name: "changes",
				status: "running",
				conclusion: "cancelled",
				workspaceId: "ws-orphan",
				commandId: "cmd-orphan",
				nodeId: "node-retired",
				startedAt: oldMs,
				endedAt: 0,
			});
			store.ci.upsertJob({
				id: "ci-done/test",
				runId: "ci-done",
				jobKey: "test",
				name: "test",
				status: "queued",
				conclusion: "",
			});

			// Active run whose running job must NOT be touched.
			store.ci.insertRun({
				id: "ci-live",
				project: "cladefs",
				workflowName: "CI",
				workflowYaml: "",
				status: "running",
				createdAt: nowMs,
			});
			store.ci.upsertJob({
				id: "ci-live/test",
				runId: "ci-live",
				jobKey: "test",
				name: "test",
				status: "running",
				conclusion: "",
				startedAt: nowMs,
			});

			// Even before reconciliation, runningJobs() excludes jobs of completed runs.
			expect(store.ci.runningJobs().map((j) => j.id)).toEqual(["ci-live/test"]);

			// Startup reconciliation heals orphaned rows without touching active runs.
			expect(store.ci.reconcileOrphanedJobs(nowMs)).toBe(2);
			const healed = store.ci.getJob("ci-done/changes");
			expect(healed.status).toBe("completed");
			expect(healed.conclusion).toBe("cancelled");
			expect(healed.endedAt).toBe(nowMs);
			expect(store.ci.getJob("ci-done/test").status).toBe("completed");
			expect(store.ci.getJob("ci-done/test").conclusion).toBe("cancelled");
			expect(store.ci.getJob("ci-live/test").status).toBe("running");
		});

		// reapIdle() now reaps the orphaned session AND releases its retired-node workspace in SQLite.
		await runInDurableObject(stub, async (instance: ControllerDO) => {
			const ctrl = (instance as unknown as { ctrl: { reapIdle(): Promise<void> } }).ctrl;
			const store = (instance as unknown as { store: ControllerStore }).store;
			await ctrl.reapIdle();
			const sess = store.sessions.get("ci-orphan-sess");
			expect(sess.endedAt).toBeDefined();
			expect(sess.workspaces[0]?.releasedAt).toBeDefined();
		});
	});

	it("caches NodeStateStore.toRelease, SessionStore.idle, and ScheduleStore.listDue for zero-read steady-state heartbeats and maintenance passes", async () => {
		const stub = (env as unknown as ControllerEnv).CONTROLLER.getByName(
			`hb-maint-zero-reads-${crypto.randomUUID()}`,
		);
		const now = Date.now();
		const stamp = create(StampSchema, { at: BigInt(now), host: "h" });

		await runInDurableObject(stub, async (instance: ControllerDO) => {
			const store = (instance as unknown as { store: ControllerStore }).store;
			store.projects.add("proj-m", [], stamp);
			store.fleet.join("node-m", "host-m", "ramon", now);
			store.sessions.start("sess-m", "agent", "proj-m", { id: "", url: "" }, now);
			store.workspaces.addLive("ws-m", "sess-m", "node-m", "agent", now);
			store.nodeState.push(
				"node-m",
				create(PushEventsRequestSchema, {
					clusterId: "test",
					epoch: "ep-m",
					checkpoint: create(CheckpointSchema, {
						seq: 1n,
						workspaces: [
							create(WorkspaceSchema, {
								id: "ws-m",
								sessionId: "sess-m",
								project: "proj-m",
								state: WorkspaceState.IDLE,
							}),
						],
					}),
				}),
				now,
				new Set(),
			);
			store.schedules.put(
				create(ScheduledCommandSchema, {
					name: "future-sched",
					project: "proj-m",
					cron: "0 4 * * *",
					nextAt: BigInt(now + 3600_000),
				}),
			);
			// A renewal must survive the previous expiry entry, and the next
			// maintenance pass with no due leases must perform zero reads.
			const lease = "sandbox:owner:nonce";
			store.meta.set(lease, JSON.stringify({ expiresAt: now + 60000 }));
			store.meta.set("sandbox-exp:" + now + ":" + lease, lease);
			store.meta.set("sandbox-exp:" + (now + 60000) + ":" + lease, lease);
			store.meta.pruneSandboxes(now);
			expect(store.meta.get(lease)).not.toBeNull();
			// Warm caches + maintenance pass once.
			expect(store.nodeState.toRelease("node-m")).toEqual([]);
			expect(store.sessions.idle(now - 3600_000)).toEqual([]);
			expect(store.schedules.listDue(now)).toEqual([]);
			await instance.runMaintenance();
		});

		// Steady-state heartbeat toRelease(), idle(), listDue(), and a full runMaintenance()
		// pass all execute ZERO SQLite reads.
		const steady = await runInDurableObject(stub, async (instance: ControllerDO, state) => {
			const store = (instance as unknown as { store: ControllerStore }).store;
			const cursors: Array<[string, SqlStorageCursor<Record<string, SqlStorageValue>>]> = [];
			const exec = state.storage.sql.exec.bind(state.storage.sql);
			const spy = vi
				.spyOn(state.storage.sql, "exec")
				.mockImplementation((q: string, ...args: unknown[]) => {
					const c = exec(q, ...args);
					cursors.push([q.replace(/\s+/g, " ").trim(), c]);
					return c;
				});
			try {
				const rel = store.nodeState.toRelease("node-m");
				rel.push("mutated");
				const rel2 = store.nodeState.toRelease("node-m");
				const idle = store.sessions.idle(now - 1000);
				const due = store.schedules.listDue(now + 1000);
				await instance.runMaintenance();
				const reads = cursors.filter(([, c]) => c.rowsRead > 0).map(([q, c]) => [q, c.rowsRead]);
				return { reads, rel2, idle, dueCount: due.length };
			} finally {
				spy.mockRestore();
			}
		});
		expect(steady.reads).toEqual([]);
		expect(steady.rel2).toEqual([]);
		expect(steady.idle).toEqual([]);
		expect(steady.dueCount).toBe(0);

		// Ending the session invalidates toRelease immediately (and rollback preserves cache).
		await runInDurableObject(stub, (instance: ControllerDO) => {
			const store = (instance as unknown as { store: ControllerStore }).store;
			expect(() =>
				store.kernel.tx(() => {
					store.sessions.endAndWorkspaces("sess-m", "rollback-test", now + 1000);
					throw new Error("rollback");
				}),
			).toThrow("rollback");
			expect(store.nodeState.toRelease("node-m")).toEqual([]);
			expect(store.sessions.idle(now + 1)).toEqual(["sess-m"]);
			expect(store.schedules.listDue(now + 3600_000).map((s) => s.name)).toEqual(["future-sched"]);

			store.sessions.endAndWorkspaces("sess-m", "done", now + 2000);
			expect(store.nodeState.toRelease("node-m")).toEqual(["ws-m"]);
		});
	});

	it("invalidates TokenStore, CaptureStore, SnapshotStore, ProjectStore, WorkerConfigStore, CloudflareCredentialStore, and FleetStore caches on SQLite transaction rollback", async () => {
		const stub = (env as unknown as ControllerEnv).CONTROLLER.getByName(
			`all-stores-rollback-${crypto.randomUUID()}`,
		);
		const now = 1_800_000_000_000;
		const stamp = create(StampSchema, { at: BigInt(now), host: "h" });

		await runInDurableObject(stub, (instance: ControllerDO) => {
			const store = (instance as unknown as { store: ControllerStore }).store;
			store.projects.add("base-proj", [], stamp);
			store.fleet.join("node-1", "host-1", "ramon", now);
			store.tokens.putWorkerToken("good-hash", "node-1", "host-1", now);
			store.workerConfigs.set("", create(WorkerConfigSchema, { slice: "base.slice" }), {
				replace: false,
				ifRevision: 0n,
				updatedBy: "ramon",
				nowMs: now,
			});
			store.cloudflareCredentials.put(
				create(CloudflareCredentialSchema, {
					name: "cf",
					accountId: "acc-1",
					accountName: "Base",
				}),
				{ token: "tok-1" },
			);
			// Warm all caches before testing rollback.
			expect(store.projects.list().map((p) => p.name)).toEqual(["base-proj"]);
			expect(store.fleet.isMember("node-1")).toBe(true);
			expect(store.tokens.findWorkerToken("good-hash")?.nodeId).toBe("node-1");
			expect(store.workerConfigs.effective("host-1", "node-1")?.slice).toBe("base.slice");
			expect(store.cloudflareCredentials.resolve()?.cred.accountName).toBe("Base");
			expect(store.captures.deletedCellsToRetire(0n)).toEqual([]);
			expect(store.snapshots.deletedCellsToRetire(0n)).toEqual([]);

			expect(() =>
				store.kernel.tx(() => {
					store.tokens.putWorkerToken("ghost-hash", "node-ghost", "host-ghost", now);
					store.projects.add("ghost-proj", [], stamp);
					store.fleet.join("node-ghost", "host-ghost", "ramon", now);
					store.fleet.setDraining("node-1", true, "rollback-drain");
					store.workerConfigs.set("", create(WorkerConfigSchema, { slice: "ghost.slice" }), {
						replace: false,
						ifRevision: 0n,
						updatedBy: "ramon",
						nowMs: now + 1,
					});
					store.cloudflareCredentials.put(
						create(CloudflareCredentialSchema, {
							name: "cf",
							accountId: "acc-1",
							accountName: "Ghost",
						}),
						{ token: "tok-ghost" },
					);
					store.captures.put(
						create(WorkspaceCaptureSchema, {
							id: "cap-ghost",
							project: "base-proj",
							workspaceId: "ws-ghost",
							sessionId: "sess-ghost",
							nodeId: "node-1",
							arch: "amd64",
							runtime: "vm",
							createdAt: BigInt(now),
							updatedAt: BigInt(now),
							cell: create(CladefsCellSchema, { tenant: 0n, cell: 999n }),
						}),
					);
					store.snapshots.put(
						create(WorkspaceSnapshotSchema, {
							id: "snap-ghost",
							project: "base-proj",
							workspaceId: "ws-ghost",
							sessionId: "sess-ghost",
							nodeId: "node-1",
							arch: "amd64",
							runtime: "vm",
							createdAt: BigInt(now),
							cell: create(CladefsCellSchema, { tenant: 0n, cell: 998n, version: 1n }),
						}),
					);
					throw new Error("rollback");
				}),
			).toThrow("rollback");

			// Every store's cache must match SQLite after rollback (no ghost tokens/nodes/projects/configs).
			expect(store.tokens.findWorkerToken("ghost-hash")).toBeNull();
			expect(store.tokens.findWorkerToken("good-hash")?.nodeId).toBe("node-1");
			expect(store.projects.list().map((p) => p.name)).toEqual(["base-proj"]);
			expect(store.fleet.isMember("node-ghost")).toBe(false);
			expect(store.fleet.get("node-1").node.draining).toBe(false);
			expect(store.workerConfigs.effective("host-1", "node-1")?.slice).toBe("base.slice");
			expect(store.cloudflareCredentials.resolve()?.cred.accountName).toBe("Base");
			expect(store.captures.get("cap-ghost")).toBeNull();
			expect(store.snapshots.get("snap-ghost")).toBeNull();
		});
	});

	it("caches FreshenStore get/list, skips no-op checkpoint upserts, and invalidates on write/prune/rollback", async () => {
		const stub = (env as unknown as ControllerEnv).CONTROLLER.getByName("freshen-store-cache");
		const now = 1_850_000_000_000;
		const warmBase = create(BaseSchema, {
			id: "proj-vm-done",
			project: "proj",
			runtime: "vm",
			command: "f-proj-done",
			state: BaseState.WARM,
			createdAt: BigInt(now - 60_000),
			buildSeconds: 12.5,
			prepSeconds: 2.0,
		});
		const activeBase = create(BaseSchema, {
			id: "proj-vm-active",
			project: "proj",
			runtime: "vm",
			command: "f-proj-active",
			state: BaseState.BUILDING,
			createdAt: BigInt(now - 120_000),
		});
		const nonFreshenBase = create(BaseSchema, {
			id: "proj-vm-adopted",
			project: "proj",
			runtime: "vm",
			state: BaseState.WARM,
			createdAt: BigInt(now - 30_000),
		});

		await runInDurableObject(stub, (instance: ControllerDO) => {
			const store = (instance as unknown as { store: ControllerStore }).store;
			store.freshens.upsertFromBase("node-1", warmBase, "warm", "", now - 50_000);
			store.freshens.upsertFromBase("node-1", activeBase, "building", "", now - 120_000);
			store.freshens.upsertFromBase("node-1", nonFreshenBase, "", "", now - 30_000);
		});

		// First list() warms listCache; subsequent list() with same or narrower window reads 0 SQLite rows.
		const firstList = await rowsReadBy(stub, (store) => store.freshens.list(now - 200_000));
		expect(firstList.result.map((f) => f.id)).toEqual(["f-proj-done", "f-proj-active"]);
		expect(firstList.rowsRead).toBeGreaterThan(0);

		const steadyReads = await rowsReadBy(stub, (store) => {
			const same = store.freshens.list(now - 200_000);
			// Narrower window drops the completed freshen (ended at now - 50_000) but keeps the active one (ended_at IS NULL).
			const narrower = store.freshens.list(now - 10_000);
			const hit = store.freshens.get("f-proj-done");
			const miss = store.freshens.get("base:node-1:proj-vm-adopted");
			// Mutate returned copies to verify clone isolation.
			same[0].project = "mutated";
			if (hit) hit.project = "mutated";
			return {
				sameIds: same.map((f) => f.id),
				narrowerIds: narrower.map((f) => f.id),
				cleanProject: store.freshens.get("f-proj-done")?.project,
				miss,
			};
		});
		expect(steadyReads.rowsRead).toBe(0);
		expect(steadyReads.result).toEqual({
			sameIds: ["f-proj-done", "f-proj-active"],
			narrowerIds: ["f-proj-active"],
			cleanProject: "proj",
			miss: null,
		});

		// Re-reporting the identical warm base and non-freshen base (as on worker checkpoints)
		// must perform zero SQLite statements and preserve listCache.
		const noopUpsert = await runInDurableObject(stub, (instance: ControllerDO, state) => {
			const store = (instance as unknown as { store: ControllerStore }).store;
			let sqlCalls = 0;
			const exec = state.storage.sql.exec.bind(state.storage.sql);
			const spy = vi
				.spyOn(state.storage.sql, "exec")
				.mockImplementation((query: string, ...bindings: unknown[]) => {
					sqlCalls++;
					return exec(query, ...bindings);
				});
			try {
				store.freshens.upsertFromBase("node-1", warmBase, "", "", now);
				store.freshens.upsertFromBase("node-1", nonFreshenBase, "", "", now);
				const stillCached = store.freshens.list(now - 200_000);
				return { sqlCalls, count: stillCached.length };
			} finally {
				spy.mockRestore();
			}
		});
		expect(noopUpsert).toEqual({ sqlCalls: 0, count: 2 });

		// No-op prune (nothing older than retention) keeps listCache warm.
		await runInDurableObject(stub, (instance: ControllerDO) => {
			const store = (instance as unknown as { store: ControllerStore }).store;
			store.freshens.prune(now);
		});
		const afterNoopPrune = await rowsReadBy(stub, (store) => store.freshens.list(now - 200_000));
		expect(afterNoopPrune.rowsRead).toBe(0);

		// Rolled-back upsert must not poison byIdCache or listCache.
		await runInDurableObject(stub, (instance: ControllerDO) => {
			const store = (instance as unknown as { store: ControllerStore }).store;
			expect(() =>
				store.kernel.tx(() => {
					store.freshens.upsertFromBase(
						"node-1",
						create(BaseSchema, {
							id: "proj-vm-ghost",
							project: "proj",
							runtime: "vm",
							command: "f-proj-ghost",
							state: BaseState.BUILDING,
							createdAt: BigInt(now),
						}),
						"building",
						"",
						now,
					);
					throw new Error("rollback");
				}),
			).toThrow("rollback");
			expect(store.freshens.get("f-proj-ghost")).toBeNull();
			expect(store.freshens.list(now - 200_000).map((f) => f.id)).toEqual([
				"f-proj-done",
				"f-proj-active",
			]);
		});

		// Pruning past retention invalidates caches so pruned rows disappear from get() and list().
		await runInDurableObject(stub, (instance: ControllerDO) => {
			const store = (instance as unknown as { store: ControllerStore }).store;
			store.freshens.prune(now + 40 * 24 * 3600_000);
			expect(store.freshens.get("f-proj-done")).toBeNull();
			expect(store.freshens.list(0).map((f) => f.id)).toEqual(["f-proj-active"]);
		});
	});

	it("caches CIStore workflows and webhooks with clone isolation, write invalidation, and rollback safety", async () => {
		const stub = (env as unknown as ControllerEnv).CONTROLLER.getByName("ci-config-cache");
		const now = 1_860_000_000_000;
		await runInDurableObject(stub, (instance: ControllerDO) => {
			const store = (instance as unknown as { store: ControllerStore }).store;
			store.ci.upsertWorkflow({
				id: "wf-1",
				project: "alpha",
				repo: "alpha",
				name: "ci",
				workflowName: "CI",
				workflowFile: ".github/workflows/ci.yml",
				workflowYaml: "name: CI\n",
				defaultRef: "main",
				pushBranchesJson: "[]",
				pushTagsJson: "[]",
				pullRequest: 1,
				cronsJson: "[]",
				workflowDispatch: 1,
				paused: 0,
				keepOnFail: 0,
				jobCount: 1,
				matrixJobCount: 1,
				jobKeysJson: '["test"]',
				excludeJobsJson: "[]",
				nextAt: 0,
				createdAt: now,
				updatedAt: now,
			});
			store.ci.insertWebhook({
				id: "wh-1",
				project: "alpha",
				repo: "alpha",
				githubHost: "github.com",
				githubRepo: "org/alpha",
				secret: "secret-1",
				reportMode: "check_runs",
				active: 1,
				createdAt: now,
				updatedAt: now,
			});
		});

		// Warm both caches once.
		const warm = await rowsReadBy(stub, (store) => ({
			wfs: store.ci.listWorkflows("alpha"),
			whs: store.ci.listWebhooks("alpha"),
		}));
		expect(warm.rowsRead).toBeGreaterThan(0);
		expect(warm.result.wfs.map((w) => w.id)).toEqual(["wf-1"]);
		expect(warm.result.whs.map((h) => h.id)).toEqual(["wh-1"]);

		// Steady-state reads hit memory with 0 SQLite reads and isolate caller mutations.
		const steady = await rowsReadBy(stub, (store) => {
			const wf = store.ci.tryGetWorkflow("alpha", "ci");
			const wh = store.ci.tryGetWebhook("wh-1");
			const allWfs = store.ci.listWorkflows("");
			const allWhs = store.ci.listWebhooks("");
			if (wf) wf.workflowName = "MUTATED";
			if (wh) wh.githubRepo = "MUTATED";
			return {
				wfCount: allWfs.length,
				whCount: allWhs.length,
				cleanWfName: store.ci.tryGetWorkflow("alpha", "ci")?.workflowName,
				cleanWhRepo: store.ci.tryGetWebhook("wh-1")?.githubRepo,
			};
		});
		expect(steady.rowsRead).toBe(0);
		expect(steady.result).toEqual({
			wfCount: 1,
			whCount: 1,
			cleanWfName: "CI",
			cleanWhRepo: "org/alpha",
		});

		// Rollback invalidates caches so rolled-back workflow/webhook mutations never leak.
		await runInDurableObject(stub, (instance: ControllerDO) => {
			const store = (instance as unknown as { store: ControllerStore }).store;
			expect(() =>
				store.kernel.tx(() => {
					store.ci.updateWorkflow("wf-1", { workflowName: "GHOST" });
					store.ci.updateWebhook("wh-1", { active: 0 });
					throw new Error("rollback");
				}),
			).toThrow("rollback");
			expect(store.ci.tryGetWorkflow("alpha", "ci")?.workflowName).toBe("CI");
			expect(store.ci.tryGetWebhook("wh-1")?.active).toBe(1);
		});
	});

	it("caches WorkspaceStore, SessionStore, and ScheduleStore hot lookups with zero-read steady state and rollback safety", async () => {
		const stub = (env as unknown as ControllerEnv).CONTROLLER.getByName("hot-stores-cache");
		const now = Date.now();
		await runInDurableObject(stub, (instance: ControllerDO) => {
			const store = (instance as unknown as { store: ControllerStore }).store;
			store.projects.add(
				"alpha",
				["github.com/org/alpha"],
				create(StampSchema, { at: BigInt(now), session: "seed", host: "test" }),
			);
			store.sessions.start("sess-live", "agent-a", "alpha", { id: "t3-1", url: "" }, now);
			store.sessions.start("sess-ended", "agent-b", "alpha", { id: "t3-2", url: "" }, now);
			store.sessions.endAndWorkspaces("sess-ended", "done", now + 1);

			expect(store.workspaces.addLive("ws-live", "sess-live", "node-a", "agent-a", now)).toBe(true);
			store.workspaces.note(
				"node-a",
				create(WorkspaceSchema, {
					id: "ws-live",
					sessionId: "sess-live",
					agent: "agent-a",
					createdAt: BigInt(now),
					forkMillis: 250n,
					diskPeakBytes: 4096n,
					nodeEpoch: "epoch-1",
					createdSeq: 7n,
					state: WorkspaceState.ACTIVE,
				}),
			);
			expect(store.workspaces.addLive("ws-rel", "sess-live", "node-a", "agent-a", now + 1)).toBe(
				true,
			);
			store.workspaces.release("ws-rel", now + 2, "cleanup");

			store.schedules.put(
				create(ScheduledCommandSchema, {
					name: "nightly",
					project: "alpha",
					cron: "0 4 * * *",
					nextAt: BigInt(now + 60_000),
				}),
			);
			store.schedules.addRun(
				create(ScheduledRunSchema, {
					schedule: "nightly",
					sessionId: "sess-live",
					commandId: "cmd-1",
				}),
			);
		});

		// Warm WorkspaceStore, SessionStore, and ScheduleStore caches.
		const warm = await rowsReadBy(stub, (store) => ({
			ws: store.workspaces.get("ws-live"),
			wsRel: store.workspaces.get("ws-rel"),
			sessLive: store.sessions.get("sess-live"),
			sessEnded: store.sessions.get("sess-ended"),
			t3: store.sessions.liveT3Sessions("alpha"),
			scheds: store.schedules.list(""),
			liveRuns: store.schedules.allLiveRuns(),
		}));
		expect(warm.rowsRead).toBeGreaterThan(0);
		expect(warm.result.ws.node).toBe("node-a");
		expect(warm.result.wsRel.released).toBe(true);
		expect(warm.result.sessLive.workspaceIds).toEqual(["ws-live"]);
		expect(warm.result.t3.map((s) => s.id)).toEqual(["sess-live"]);

		// Steady-state hot reads + unchanged WorkspaceStore.note() hit memory with 0 SQLite reads/writes.
		const steady = await runInDurableObject(stub, (instance: ControllerDO, state) => {
			const store = (instance as unknown as { store: ControllerStore }).store;
			let readTotal = 0;
			let writtenTotal = 0;
			const origExec = state.storage.sql.exec.bind(state.storage.sql);
			state.storage.sql.exec = ((query: string, ...bindings: unknown[]) => {
				const cur = origExec(query, ...bindings);
				const prevRead = cur.rowsRead;
				const prevWritten = cur.rowsWritten;
				readTotal += prevRead;
				writtenTotal += prevWritten;
				return cur;
			}) as typeof state.storage.sql.exec;
			try {
				const ws = store.workspaces.get("ws-live");
				ws.node = "MUTATED";
				const owner = store.workspaces.ownerOf("ws-live");
				const relOwner = store.workspaces.ownerOf("ws-rel");
				const onNode = store.workspaces.liveOnNode("node-a");
				const ofSess = store.workspaces.ofSession("sess-live");
				const relSet = store.workspaces.released(["ws-live", "ws-rel"]);
				store.workspaces.note(
					"node-a",
					create(WorkspaceSchema, {
						id: "ws-live",
						sessionId: "sess-live",
						agent: "agent-a",
						createdAt: BigInt(now),
						forkMillis: 250n,
						diskPeakBytes: 4096n,
						nodeEpoch: "epoch-1",
						createdSeq: 7n,
						state: WorkspaceState.ACTIVE,
					}),
				);

				const sess = store.sessions.live("sess-live", now + 100);
				sess.agent = "MUTATED";
				const endedTell = store.sessions.tell(
					"sess-ended",
					BigInt(now),
					create(SessionEventSchema),
				);
				const t3 = store.sessions.liveT3Sessions("alpha");
				t3[0].project = "MUTATED";

				const sc = store.schedules.get("nightly");
				sc.project = "MUTATED";
				const lr = store.schedules.liveRun("nightly");
				const lrs = store.schedules.liveRunsOfSession("sess-live");

				return {
					readTotal,
					writtenTotal,
					owner,
					relOwner,
					onNode: onNode.map((w) => w.id),
					ofSess: ofSess.map((w) => w.id),
					relSet: [...relSet],
					cleanAgent: store.sessions.get("sess-live").agent,
					endedTell,
					cleanT3Project: store.sessions.liveT3Sessions("alpha")[0]?.project,
					cleanSchedProject: store.schedules.get("nightly").project,
					liveRunCmd: lr?.commandId,
					sessionLiveRunCount: lrs.length,
				};
			} finally {
				state.storage.sql.exec = origExec;
			}
		});
		expect(steady.readTotal).toBe(0);
		expect(steady.writtenTotal).toBe(0);
		expect(steady).toMatchObject({
			owner: "node-a",
			relOwner: "node-a",
			onNode: ["ws-live"],
			ofSess: ["ws-live"],
			relSet: ["ws-rel"],
			cleanAgent: "agent-a",
			endedTell: false,
			cleanT3Project: "alpha",
			cleanSchedProject: "alpha",
			liveRunCmd: "cmd-1",
			sessionLiveRunCount: 1,
		});

		// Rollback invalidates WorkspaceStore, SessionStore, and ScheduleStore caches cleanly.
		await runInDurableObject(stub, (instance: ControllerDO) => {
			const store = (instance as unknown as { store: ControllerStore }).store;
			expect(() =>
				store.kernel.tx(() => {
					store.workspaces.reassignNode("ws-live", "node-b");
					store.workspaces.release("ws-live", now + 500, "rolled-back");
					store.sessions.setModelIfEmpty("sess-live", "ghost-model");
					store.schedules.delete("nightly");
					throw new Error("rollback");
				}),
			).toThrow("rollback");
			expect(store.workspaces.ownerOf("ws-live")).toBe("node-a");
			expect(store.workspaces.get("ws-live").released).toBe(false);
			expect(store.sessions.get("sess-live").model).toBe("");
			expect(store.schedules.get("nightly").project).toBe("alpha");
			expect(store.schedules.liveRun("nightly")?.commandId).toBe("cmd-1");
		});

		// Steady-state FleetStore.beat with active sessions inside the 60s touch throttle
		// skips SQLite transactions completely, then persists once past 60s.
		const beatCheck = await runInDurableObject(stub, (instance: ControllerDO, state) => {
			const store = (instance as unknown as { store: ControllerStore }).store;
			store.fleet.join("node-beat", "host-beat", "ramon", now);
			const hb = create(HeartbeatRequestSchema, {
				clusterId: "test",
				activeSessions: ["sess-live"],
			});
			// Warm initial beat (persists node + touches session).
			store.fleet.beat("node-beat", hb, now + 1000);
			let txCalls = 0;
			const origTx = state.storage.transactionSync.bind(state.storage);
			state.storage.transactionSync = (<T>(fn: () => T): T => {
				txCalls++;
				return origTx(fn);
			}) as typeof state.storage.transactionSync;
			try {
				// 5s later: within both heartbeat persist and session touch throttle windows.
				store.fleet.beat("node-beat", hb, now + 6000);
				const steadyTx = txCalls;
				// 65s later: past both throttle windows -> persists in a transaction.
				store.fleet.beat("node-beat", hb, now + 66_000);
				return { steadyTx, afterWindowTx: txCalls };
			} finally {
				state.storage.transactionSync = origTx;
			}
		});
		expect(beatCheck.steadyTx).toBe(0);
		expect(beatCheck.afterWindowTx).toBe(1);
	});

	it("keeps NodeStateStore viewCache warm across push events, checkpoints, migrations, and workspace removals with zero node_state reads", async () => {
		const stub = (env as unknown as ControllerEnv).CONTROLLER.getByName("node-state-write-through");
		const now = Date.now();
		await runInDurableObject(stub, (instance: ControllerDO) => {
			const store = (instance as unknown as { store: ControllerStore }).store;
			store.fleet.join("node-a", "host-a", "ramon", now);
			store.fleet.join("node-b", "host-b", "ramon", now);
			store.projects.add(
				"alpha",
				["github.com/org/alpha"],
				create(StampSchema, { at: BigInt(now), session: "seed", host: "test" }),
			);
			store.sessions.start("sess-1", "agent", "alpha", { id: "", url: "" }, now);
			// Seed node-a via checkpoint with out-of-order IDs to verify sorted order.
			store.nodeState.push(
				"node-a",
				create(PushEventsRequestSchema, {
					epoch: "ep-1",
					checkpoint: create(CheckpointSchema, {
						seq: 1n,
						bases: [
							create(BaseSchema, {
								id: "base-z",
								project: "alpha",
								state: BaseState.WARM,
								command: "cmd-base-z",
							}),
							create(BaseSchema, {
								id: "base-a",
								project: "alpha",
								state: BaseState.BUILDING,
								command: "cmd-base-a",
							}),
						],
						workspaces: [
							create(WorkspaceSchema, {
								id: "ws-b",
								sessionId: "sess-1",
								state: WorkspaceState.ACTIVE,
							}),
							create(WorkspaceSchema, {
								id: "ws-a",
								sessionId: "sess-1",
								state: WorkspaceState.IDLE,
							}),
						],
						commands: [
							create(CommandSchema, {
								id: "cmd-2",
								sessionId: "sess-1",
								workspaceId: "ws-b",
								state: CommandState.RUNNING,
							}),
							create(CommandSchema, {
								id: "cmd-1",
								sessionId: "sess-1",
								workspaceId: "ws-a",
								state: CommandState.QUEUED,
							}),
						],
					}),
				}),
				now,
				new Set(),
			);
		});

		// Warm allViews() once.
		const initial = await rowsReadBy(stub, (store) => ({
			views: store.nodeState.allViews(),
			building: store.nodeState.buildingBases("node-a"),
			counts: store.nodeState.commandStateCounts("node-a"),
		}));
		expect(initial.result.views.get("node-a")?.bases.map((b) => b.id)).toEqual([
			"base-a",
			"base-z",
		]);
		expect(initial.result.views.get("node-a")?.workspaces.map((w) => w.id)).toEqual([
			"ws-a",
			"ws-b",
		]);
		expect(initial.result.views.get("node-a")?.commands.map((c) => c.id)).toEqual([
			"cmd-1",
			"cmd-2",
		]);
		expect(initial.result.building.map((b) => b.id)).toEqual(["base-a"]);
		expect(initial.result.counts).toEqual({ running: 1, queued: 1, parked: 0 });

		// Apply incremental push events (command update, base collected, workspace forgotten)
		// and verify subsequent allViews/view/commandById/baseBuiltBy/buildingBases/commandStateCounts
		// execute ZERO SQLite reads against node_state.
		const afterPush = await runInDurableObject(stub, (instance: ControllerDO, state) => {
			const store = (instance as unknown as { store: ControllerStore }).store;
			store.nodeState.push(
				"node-a",
				create(PushEventsRequestSchema, {
					epoch: "ep-1",
					afterAt: 0n,
					events: [
						create(EventSchema, {
							seq: 2n,
							at: BigInt(now + 10),
							change: {
								case: "command",
								value: {
									what: "running",
									command: create(CommandSchema, {
										id: "cmd-1",
										sessionId: "sess-1",
										workspaceId: "ws-a",
										state: CommandState.RUNNING,
									}),
								},
							},
						}),
						create(EventSchema, {
							seq: 3n,
							at: BigInt(now + 20),
							change: {
								case: "base",
								value: {
									what: "collected",
									base: create(BaseSchema, { id: "base-a" }),
								},
							},
						}),
						create(EventSchema, {
							seq: 4n,
							at: BigInt(now + 30),
							change: {
								case: "workspace",
								value: {
									what: "forgotten",
									workspace: create(WorkspaceSchema, { id: "ws-a" }),
								},
							},
						}),
					],
				}),
				now + 30,
				new Set(),
			);

			let nodeStateReads = 0;
			const origExec = state.storage.sql.exec.bind(state.storage.sql);
			state.storage.sql.exec = ((query: string, ...bindings: unknown[]) => {
				const cur = origExec(query, ...bindings);
				if (query.includes("node_state")) nodeStateReads += cur.rowsRead;
				return cur;
			}) as typeof state.storage.sql.exec;
			try {
				const views = store.nodeState.allViews();
				const viewA = store.nodeState.view("node-a");
				const cmd1 = store.nodeState.commandById("cmd-1");
				const baseZ = store.nodeState.baseBuiltBy("cmd-base-z");
				const building = store.nodeState.buildingBases("node-a");
				const counts = store.nodeState.commandStateCounts("node-a");
				return {
					nodeStateReads,
					baseIds: views.get("node-a")?.bases.map((b) => b.id),
					wsIds: viewA.workspaces.map((w) => w.id),
					cmd1State: cmd1?.cmd.state,
					baseZId: baseZ?.base.id,
					buildingIds: building.map((b) => b.id),
					counts,
				};
			} finally {
				state.storage.sql.exec = origExec;
			}
		});
		expect(afterPush.nodeStateReads).toBe(0);
		expect(afterPush).toMatchObject({
			baseIds: ["base-z"],
			wsIds: ["ws-b"],
			cmd1State: CommandState.RUNNING,
			baseZId: "base-z",
			buildingIds: [],
			counts: { running: 2, queued: 0, parked: 0 },
		});

		// Migrate ws-b + cmd-2 to node-b, then test rollback safety.
		const afterMigrate = await runInDurableObject(stub, (instance: ControllerDO, state) => {
			const store = (instance as unknown as { store: ControllerStore }).store;
			store.nodeState.view("node-b"); // warm node-b cache (empty)
			store.nodeState.migrateWorkspaceState(
				"ws-b",
				"node-a",
				"node-b",
				create(WorkspaceSchema, { id: "ws-b", sessionId: "sess-1", state: WorkspaceState.ACTIVE }),
				[
					create(CommandSchema, {
						id: "cmd-2",
						sessionId: "sess-1",
						workspaceId: "ws-b",
						state: CommandState.RUNNING,
					}),
				],
				now + 40,
			);
			let nodeStateReads = 0;
			const origExec = state.storage.sql.exec.bind(state.storage.sql);
			state.storage.sql.exec = ((query: string, ...bindings: unknown[]) => {
				const cur = origExec(query, ...bindings);
				if (query.includes("node_state")) nodeStateReads += cur.rowsRead;
				return cur;
			}) as typeof state.storage.sql.exec;
			try {
				const views = store.nodeState.allViews();
				return {
					nodeStateReads,
					aWs: views.get("node-a")?.workspaces.map((w) => w.id) ?? [],
					bWs: views.get("node-b")?.workspaces.map((w) => w.id) ?? [],
					cmd2Node: store.nodeState.commandById("cmd-2")?.nodeId,
				};
			} finally {
				state.storage.sql.exec = origExec;
			}
		});
		expect(afterMigrate.nodeStateReads).toBe(0);
		expect(afterMigrate).toMatchObject({
			aWs: [],
			bWs: ["ws-b"],
			cmd2Node: "node-b",
		});

		// Rollback invalidates in-place patched views cleanly.
		await runInDurableObject(stub, (instance: ControllerDO) => {
			const store = (instance as unknown as { store: ControllerStore }).store;
			expect(() =>
				store.kernel.tx(() => {
					store.nodeState.migrateWorkspaceState(
						"ws-b",
						"node-b",
						"node-a",
						create(WorkspaceSchema, {
							id: "ws-b",
							sessionId: "sess-1",
							state: WorkspaceState.ACTIVE,
						}),
						[],
						now + 50,
					);
					throw new Error("rollback-node-state");
				}),
			).toThrow("rollback-node-state");
			expect(store.nodeState.view("node-b").workspaces.map((w) => w.id)).toEqual(["ws-b"]);
			expect(store.nodeState.view("node-a").workspaces).toEqual([]);
		});
	});

	it("patches warm session, workspace, fork, and placement caches in place with zero SQLite re-reads", async () => {
		const stub = (env as unknown as ControllerEnv).CONTROLLER.getByName("in-place-snapshot-caches");
		const now = 2_000_000_000_000;
		const dayMs = now - 24 * 3600_000;

		await runInDurableObject(stub, (instance: ControllerDO) => {
			const store = (instance as unknown as { store: ControllerStore }).store;
			store.projects.add(
				"app",
				[],
				create(StampSchema, { at: BigInt(now), host: "test", reason: "init" }),
			);
			store.fleet.join("node-a", "host-a", "root", now);
			store.fleet.join("node-b", "host-b", "root", now);
			store.sessions.start("sess-a", "agent", "app", { id: "thread-a", url: "" }, now - 10_000);
			store.sessions.start("sess-b", "agent", "app", { id: "thread-b", url: "" }, now - 5_000);
			store.fleet.addPlacement(
				create(PlacementDecisionSchema, { sessionId: "sess-a", nodeId: "node-a" }),
				now - 9_000,
			);
			store.fleet.addPlacement(
				create(PlacementDecisionSchema, { sessionId: "sess-b", nodeId: "node-b" }),
				now - 4_000,
			);
		});

		const result = await runInDurableObject(stub, (instance: ControllerDO, state) => {
			const store = (instance as unknown as { store: ControllerStore }).store;
			// Warm all snapshot caches.
			expect(store.sessions.recent(dayMs, "", "").map((s) => s.id)).toEqual(["sess-b", "sess-a"]);
			expect(store.sessions.liveT3Sessions().map((s) => s.id)).toEqual(["sess-b", "sess-a"]);
			expect(store.sessions.get("sess-a").id).toBe("sess-a");
			expect(store.workspaces.ofSession("sess-a")).toEqual([]);
			expect(store.workspaces.forksSince(dayMs)).toEqual([]);
			expect(store.fleet.placementsSince(dayMs, 2).map((p) => p.sessionId)).toEqual([
				"sess-b",
				"sess-a",
			]);

			// Apply live mutations that previously wiped recentCache, liveT3Cache,
			// liveCache, forksCache, and placementsCache.
			store.sessions.touch("sess-a", now + 120_000);
			store.sessions.setModelIfEmpty("sess-a", "gpt-test");
			store.sessions.adoptT3CodeThread("sess-a", { id: "thread-a", url: "https://t3.test/a" });

			expect(store.workspaces.addLive("ws-1", "sess-a", "node-a", "agent", now + 1_000)).toBe(true);
			store.workspaces.note(
				"node-a",
				create(WorkspaceSchema, {
					id: "ws-1",
					sessionId: "sess-a",
					agent: "agent",
					createdAt: BigInt(now + 1_000),
					forkMillis: 345n,
					state: WorkspaceState.ACTIVE,
				}),
			);
			store.workspaces.reassignNode("ws-1", "node-b");
			expect(store.workspaces.addLive("ws-2", "sess-a", "node-a", "agent", now + 2_000)).toBe(true);
			store.workspaces.release("ws-1", now + 3_000, "done");
			store.fleet.addPlacement(
				create(PlacementDecisionSchema, { sessionId: "sess-a", nodeId: "node-b" }),
				now + 4_000,
			);

			// Re-read everything while counting SQLite row reads.
			let reads = 0;
			const origExec = state.storage.sql.exec.bind(state.storage.sql);
			state.storage.sql.exec = ((query: string, ...bindings: unknown[]) => {
				const cur = origExec(query, ...bindings);
				reads += cur.rowsRead;
				return cur;
			}) as typeof state.storage.sql.exec;
			try {
				const recent = store.sessions.recent(dayMs, "", "");
				const sessA = store.sessions.get("sess-a");
				const ofSessA = store.workspaces.ofSession("sess-a");
				const forks = store.workspaces.forksSince(dayMs);
				const placements = store.fleet.placementsSince(dayMs, 2);
				// liveT3Cache is only refreshed after adoptT3CodeThread; re-warm once
				// then verify touch() keeps it at 0 reads.
				return {
					reads,
					recentIds: recent.map((s) => s.id),
					sessAModel: sessA.model,
					sessAUrl: sessA.t3codeThreadUrl,
					sessAWorkspaceIds: sessA.workspaceIds,
					sessAWorkspaces: sessA.workspaces.map((w) => ({
						id: w.id,
						nodeId: w.nodeId,
						releasedAt: w.releasedAt,
					})),
					ofSessAIds: ofSessA.map((w) => w.id),
					forks,
					placementSessions: placements.map((p) => p.sessionId),
					placementNodes: placements.map((p) => p.nodeId),
				};
			} finally {
				state.storage.sql.exec = origExec;
			}
		});

		expect(result.reads).toBe(0);
		expect(result.recentIds).toEqual(["sess-a", "sess-b"]);
		expect(result.sessAModel).toBe("gpt-test");
		expect(result.sessAUrl).toBe("https://t3.test/a");
		expect(result.sessAWorkspaceIds).toEqual(["ws-2"]);
		expect(result.sessAWorkspaces).toEqual([
			{ id: "ws-1", nodeId: "node-b", releasedAt: BigInt(now + 3_000) },
			{ id: "ws-2", nodeId: "node-a", releasedAt: undefined },
		]);
		expect(result.ofSessAIds).toEqual(["ws-2"]);
		expect(result.forks).toEqual([
			{ at: now + 1_000, millis: 345 },
			{ at: now + 2_000, millis: -1 },
		]);
		expect(result.placementSessions).toEqual(["sess-a", "sess-b"]);
		expect(result.placementNodes).toEqual(["node-b", "node-b"]);

		// Verify liveT3Sessions stays 0-read and re-orders across touch(), and rollback resets caches.
		const t3Result = await runInDurableObject(stub, (instance: ControllerDO, state) => {
			const store = (instance as unknown as { store: ControllerStore }).store;
			expect(store.sessions.liveT3Sessions().map((s) => s.id)).toEqual(["sess-a", "sess-b"]);
			store.sessions.touch("sess-b", now + 240_000);
			let reads = 0;
			const origExec = state.storage.sql.exec.bind(state.storage.sql);
			state.storage.sql.exec = ((query: string, ...bindings: unknown[]) => {
				const cur = origExec(query, ...bindings);
				reads += cur.rowsRead;
				return cur;
			}) as typeof state.storage.sql.exec;
			try {
				return {
					reads,
					liveT3Ids: store.sessions.liveT3Sessions().map((s) => s.id),
				};
			} finally {
				state.storage.sql.exec = origExec;
			}
		});
		expect(t3Result.reads).toBe(0);
		expect(t3Result.liveT3Ids).toEqual(["sess-b", "sess-a"]);

		// Rollback invalidates all in-place patched caches cleanly.
		await runInDurableObject(stub, (instance: ControllerDO) => {
			const store = (instance as unknown as { store: ControllerStore }).store;
			expect(() =>
				store.kernel.tx(() => {
					store.workspaces.addLive("ws-rolled-back", "sess-a", "node-a", "agent", now + 9_000);
					store.fleet.addPlacement(
						create(PlacementDecisionSchema, { sessionId: "sess-rolled-back" }),
						now + 9_000,
					);
					throw new Error("rollback-snapshot-caches");
				}),
			).toThrow("rollback-snapshot-caches");
			expect(store.sessions.get("sess-a").workspaceIds).toEqual(["ws-2"]);
			expect(store.workspaces.forksSince(dayMs)).toHaveLength(2);
			expect(store.fleet.placementsSince(dayMs, 2).map((p) => p.sessionId)).toEqual([
				"sess-a",
				"sess-b",
			]);
		});
	});

	it("NodeStateStore read-only helpers answer from warm cache with zero SQL reads and stay current across updates", async () => {
		const stub = env.CONTROLLER.get(env.CONTROLLER.idFromName("node-state-readonly-helpers"));
		const now = 1_790_000_000_000;

		const result = await runInDurableObject(stub, (instance: ControllerDO, state) => {
			const store = (instance as unknown as { store: ControllerStore }).store;
			store.fleet.join("node-1", "w1", "owner", now);
			store.fleet.join("node-2", "w2", "owner", now);
			store.projects.add("proj", [], create(StampSchema, { at: BigInt(now) }));
			store.sessions.start("sess-live", "agent", "proj", { id: "", url: "" }, now);
			store.sessions.start("sess-idle", "agent", "proj", { id: "", url: "" }, now);

			store.nodeState.push(
				"node-1",
				create(PushEventsRequestSchema, {
					epoch: "ep-1",
					checkpoint: create(CheckpointSchema, {
						seq: 1n,
						bases: [
							create(BaseSchema, { id: "base-warm", project: "proj", state: BaseState.WARM }),
						],
						workspaces: [
							create(WorkspaceSchema, {
								id: "ws-idle",
								sessionId: "sess-idle",
								state: WorkspaceState.IDLE,
							}),
						],
						commands: [
							create(CommandSchema, {
								id: "cmd-run",
								sessionId: "sess-live",
								workspaceId: "ws-idle",
								kind: "run",
								state: CommandState.RUNNING,
							}),
							create(CommandSchema, {
								id: "cmd-freshen",
								sessionId: "sess-idle",
								workspaceId: "",
								kind: "freshen",
								state: CommandState.RUNNING,
							}),
							create(CommandSchema, {
								id: "cmd-done",
								sessionId: "sess-live",
								workspaceId: "ws-idle",
								kind: "run",
								state: CommandState.SUCCEEDED,
							}),
						],
					}),
				}),
				now,
				new Set(),
			);

			store.nodeState.push(
				"node-2",
				create(PushEventsRequestSchema, {
					epoch: "ep-2",
					checkpoint: create(CheckpointSchema, {
						seq: 1n,
						bases: [
							create(BaseSchema, { id: "base-build", project: "proj", state: BaseState.BUILDING }),
						],
						workspaces: [],
						commands: [],
					}),
				}),
				now,
				new Set(),
			);

			// Prime allViewsReadonly once so subsequent read-only queries take 0 SQL reads.
			expect(store.nodeState.allViewsReadonly().size).toBe(2);

			let reads = 0;
			const origExec = state.storage.sql.exec.bind(state.storage.sql);
			state.storage.sql.exec = ((query: string, ...bindings: unknown[]) => {
				const cur = origExec(query, ...bindings);
				reads += cur.rowsRead;
				return cur;
			}) as typeof state.storage.sql.exec;
			try {
				const liveCountLive = store.nodeState.liveCommandCountForSession("sess-live");
				const liveCountIdle = store.nodeState.liveCommandCountForSession("sess-idle");
				const workSessions = new Set<string>();
				store.nodeState.addLiveWorkSessionIds(workSessions);
				const node1Work = store.nodeState.hasActiveWork("node-1");
				const node2Work = store.nodeState.hasActiveWork("node-2");
				const ro1 = store.nodeState.allViewsReadonly();
				const ro2 = store.nodeState.allViewsReadonly();
				return {
					reads,
					liveCountLive,
					liveCountIdle,
					workSessions: [...workSessions],
					node1Work,
					node2Work,
					sameBackingView: ro1.get("node-1") === ro2.get("node-1"),
				};
			} finally {
				state.storage.sql.exec = origExec;
			}
		});

		expect(result.reads).toBe(0);
		expect(result.liveCountLive).toBe(1);
		expect(result.liveCountIdle).toBe(1); // freshen is still a live command for sessionState
		expect(result.workSessions).toEqual(["sess-live"]); // freshen excluded from activeWorkSessionIds
		expect(result.node1Work).toBe(true);
		expect(result.node2Work).toBe(true); // building base counts as active work
		expect(result.sameBackingView).toBe(true);

		// Incremental updates keep read-only helpers accurate.
		const afterUpdate = await runInDurableObject(stub, (instance: ControllerDO) => {
			const store = (instance as unknown as { store: ControllerStore }).store;
			store.nodeState.push(
				"node-2",
				create(PushEventsRequestSchema, {
					epoch: "ep-2",
					events: [
						create(EventSchema, {
							seq: 2n,
							at: BigInt(now + 1_000),
							change: {
								case: "base",
								value: {
									base: create(BaseSchema, {
										id: "base-build",
										project: "proj",
										state: BaseState.WARM,
									}),
									what: "warm",
									detail: "",
								},
							},
						}),
					],
				}),
				now + 1_000,
				new Set(),
			);
			return {
				node2WorkAfterWarm: store.nodeState.hasActiveWork("node-2"),
			};
		});
		expect(afterUpdate.node2WorkAfterWarm).toBe(false);
	});

	it("serves warm SessionStore.projectsFor lookups with zero SQLite reads", async () => {
		const stub = (env as unknown as ControllerEnv).CONTROLLER.getByName("session-projects-cache");
		const res = await runInDurableObject(stub, (instance: ControllerDO, state) => {
			const store = (instance as unknown as { store: ControllerStore }).store;
			const now = 1_700_000_000_000;
			const stamp = create(StampSchema, { at: BigInt(now) });
			store.projects.add("alpha", [], stamp);
			store.projects.add("beta", [], stamp);
			store.sessions.start("s-1", "claude", "alpha", { id: "", url: "" }, now);
			store.sessions.start("s-2", "claude", "beta", { id: "", url: "" }, now);

			let reads = 0;
			const origExec = state.storage.sql.exec.bind(state.storage.sql);
			state.storage.sql.exec = ((query: string, ...bindings: unknown[]) => {
				const cur = origExec(query, ...bindings);
				reads += cur.rowsRead;
				return cur;
			}) as typeof state.storage.sql.exec;
			try {
				const mapped = store.sessions.projectsFor(["s-1", "s-2", "s-1"]);
				return {
					reads,
					s1: mapped.get("s-1"),
					s2: mapped.get("s-2"),
				};
			} finally {
				state.storage.sql.exec = origExec;
			}
		});

		expect(res.reads).toBe(0);
		expect(res.s1).toBe("alpha");
		expect(res.s2).toBe("beta");
	});

	it("caches NodeStateStore stream cursor for zero-IO duplicate pushes and hydrates bases without mutating cache", async () => {
		const stub = (env as unknown as ControllerEnv).CONTROLLER.getByName("nodestate-cursor-cache");
		const res = await runInDurableObject(stub, (instance: ControllerDO, state) => {
			const store = (instance as unknown as { store: ControllerStore }).store;
			const now = 1_750_000_000_000;
			store.fleet.join("node-c", "host-c", "user", now);
			store.nodeState.push(
				"node-c",
				create(PushEventsRequestSchema, {
					epoch: "ep-1",
					checkpoint: create(CheckpointSchema, {
						seq: 5n,
						bases: [
							create(BaseSchema, {
								id: "base-1",
								project: "proj",
								state: BaseState.WARM,
								sizeBytes: 100n,
							}),
							create(BaseSchema, {
								id: "base-2",
								project: "proj",
								state: BaseState.WARM,
								sizeBytes: 200n,
							}),
						],
					}),
				}),
				now,
				new Set(),
			);

			const measure = <T>(fn: () => T): { value: T; reads: number; writes: number } => {
				let reads = 0;
				let writes = 0;
				const origExec = state.storage.sql.exec.bind(state.storage.sql);
				state.storage.sql.exec = ((query: string, ...bindings: unknown[]) => {
					const cur = origExec(query, ...bindings);
					reads += cur.rowsRead;
					writes += cur.rowsWritten;
					return cur;
				}) as typeof state.storage.sql.exec;
				try {
					return { value: fn(), reads, writes };
				} finally {
					state.storage.sql.exec = origExec;
				}
			};

			// Duplicate/empty event push with unchanged epoch/seq does 0 SQLite reads and 0 writes.
			const dupPush = measure(() =>
				store.nodeState.push(
					"node-c",
					create(PushEventsRequestSchema, { epoch: "ep-1", events: [] }),
					now + 1000,
					new Set(),
				),
			);
			const cpRead = measure(() => store.nodeState.checkpoint("node-c"));

			// hydrateBaseView reuses cached Base when no heartbeat overlay matches, and clones on overlay.
			const cached = store.nodeState.allViewsReadonly().get("node-c")!;
			const b1 = cached.bases[0]!;
			const b2 = cached.bases[1]!;
			const hb = create(HeartbeatRequestSchema, {
				bases: [{ id: "base-1", sizeBytes: 999n }],
			});
			const nv = {
				node: store.fleet.get("node-c").node,
				hb,
				online: true,
				tunnelConnected: true,
				bases: cached.bases,
				workspaces: cached.workspaces,
				commands: cached.commands,
				projectSteps: cached.projectSteps,
			};
			const baseUsage = new Map(hb.bases.map((u) => [u.id, u]));
			const hydrated1 = hydrateBaseView(b1, nv, baseUsage);
			const hydrated2 = hydrateBaseView(b2, nv, baseUsage);

			return {
				dupReads: dupPush.reads,
				dupWrites: dupPush.writes,
				dupApplied: dupPush.value.applied,
				cpReads: cpRead.reads,
				cpSeq: cpRead.value.seq,
				hydrated1Size: hydrated1.sizeBytes,
				cached1SizeAfter: b1.sizeBytes,
				hydrated2Reused: hydrated2 === b2,
			};
		});

		expect(res.dupReads).toBe(0);
		expect(res.dupWrites).toBe(0);
		expect(res.dupApplied).toBe(5n);
		expect(res.cpReads).toBe(0);
		expect(res.cpSeq).toBe(5n);
		expect(res.hydrated1Size).toBe(999n);
		expect(res.cached1SizeAfter).toBe(100n);
		expect(res.hydrated2Reused).toBe(true);
	});

	it("bounds CommandStore.historyMatching by row and byte caps without .toArray() and reports accurate totals", async () => {
		const stub = (env as unknown as ControllerEnv).CONTROLLER.getByName("history-matching-caps");
		const res = await runInDurableObject(stub, (instance: ControllerDO, state) => {
			const store = (instance as unknown as { store: ControllerStore }).store;
			const now = 1_760_000_000_000;
			const stamp = create(StampSchema, { at: BigInt(now) });
			store.projects.add("app", [], stamp);
			store.sessions.start("s-hist", "agent", "app", { id: "", url: "" }, now);
			for (let i = 0; i < 12; i++) {
				store.commands.addHistory(
					"node-1",
					create(FinishedCommandSchema, {
						id: `cmd-${String(i).padStart(2, "0")}`,
						nodeId: "node-1",
						workspaceId: "ws-1",
						sessionId: "s-hist",
						argv: `sh -c '${"x".repeat(4000)}' # ${i}`,
						kind: "shell",
						state: CommandState.SUCCEEDED,
						endedAt: BigInt(now + i * 1000),
						seconds: 1,
					}),
				);
			}

			// Verify streaming cursor is used (never .toArray()) and caps apply even when limit=0.
			let toArrayCalls = 0;
			const origExec = state.storage.sql.exec.bind(state.storage.sql);
			state.storage.sql.exec = ((query: string, ...bindings: unknown[]) => {
				const cur = origExec(query, ...bindings);
				const origToArray = cur.toArray.bind(cur);
				cur.toArray = () => {
					toArrayCalls++;
					return origToArray();
				};
				return cur;
			}) as typeof state.storage.sql.exec;
			try {
				const byRowCap = store.commands.historyMatching(
					{ project: "app", session: "", match: "" },
					0,
					{ maxRows: 5 },
				);
				const byByteCap = store.commands.historyMatching(
					{ project: "app", session: "", match: "" },
					0,
					{ maxRows: 100, maxBytes: 10_000 },
				);
				// Always returns at least one row even if a single row exceeds maxBytes.
				const oversizedSingle = store.commands.historyMatching(
					{ project: "app", session: "", match: "" },
					0,
					{ maxRows: 100, maxBytes: 100 },
				);
				const exactFit = store.commands.historyMatching(
					{ project: "app", session: "", match: "" },
					12,
					{ maxRows: 100 },
				);
				return {
					toArrayCalls,
					rowCapLen: byRowCap.items.length,
					rowCapTotal: byRowCap.total,
					rowCapFirst: byRowCap.items[0]?.id,
					byteCapLen: byByteCap.items.length,
					byteCapTotal: byByteCap.total,
					oversizedLen: oversizedSingle.items.length,
					oversizedTotal: oversizedSingle.total,
					exactLen: exactFit.items.length,
					exactTotal: exactFit.total,
				};
			} finally {
				state.storage.sql.exec = origExec;
			}
		});

		expect(res.toArrayCalls).toBe(0);
		expect(res.rowCapLen).toBe(5);
		expect(res.rowCapTotal).toBe(12);
		expect(res.rowCapFirst).toBe("cmd-11");
		expect(res.byteCapLen).toBe(2);
		expect(res.byteCapTotal).toBe(12);
		expect(res.oversizedLen).toBe(1);
		expect(res.oversizedTotal).toBe(12);
		expect(res.exactLen).toBe(12);
		expect(res.exactTotal).toBe(12);
	});

	it("pages SessionStore.eventsPageAfter without .toArray() and truncates huge CommandUpdate argvs", async () => {
		const stub = (env as unknown as ControllerEnv).CONTROLLER.getByName("session-events-paging");
		const res = await runInDurableObject(stub, (instance: ControllerDO, state) => {
			const store = (instance as unknown as { store: ControllerStore }).store;
			const now = 1_760_000_000_000;
			const stamp = create(StampSchema, { at: BigInt(now) });
			store.projects.add("app", [], stamp);
			store.fleet.join("node-1", "host-1", "user", now);
			store.sessions.start("s-ev", "agent", "app", { id: "", url: "" }, now);

			// Establish node epoch with an empty checkpoint, then push a command exit event carrying a 50 KiB inline script argv.
			const hugeArgv = `sh -c '${"z".repeat(50_000)}'`;
			store.nodeState.push(
				"node-1",
				create(PushEventsRequestSchema, {
					epoch: "ep-ev",
					checkpoint: create(CheckpointSchema, { seq: 0n }),
				}),
				now,
				new Set(),
			);
			store.nodeState.push(
				"node-1",
				create(PushEventsRequestSchema, {
					epoch: "ep-ev",
					events: [
						create(EventSchema, {
							seq: 1n,
							at: BigInt(now + 1000),
							change: {
								case: "command",
								value: {
									what: "started",
									command: create(CommandSchema, {
										id: "cmd-huge",
										sessionId: "s-ev",
										workspaceId: "ws-1",
										argv: hugeArgv,
										state: CommandState.RUNNING,
										queuedAt: BigInt(now),
										startedAt: BigInt(now + 1000),
									}),
								},
							},
						}),
						create(EventSchema, {
							seq: 2n,
							at: BigInt(now + 2000),
							change: {
								case: "command",
								value: {
									what: "exited",
									command: create(CommandSchema, {
										id: "cmd-huge",
										sessionId: "s-ev",
										workspaceId: "ws-1",
										argv: hugeArgv,
										state: CommandState.SUCCEEDED,
										exitCode: 0,
										queuedAt: BigInt(now),
										startedAt: BigInt(now + 1000),
										endedAt: BigInt(now + 2000),
									}),
								},
							},
						}),
					],
				}),
				now + 2000,
				new Set(),
			);

			for (let i = 0; i < 6; i++) {
				store.sessions.recordEvent(
					"s-ev",
					BigInt(now + 3000 + i),
					create(SessionEventSchema, { detail: `ev-${i}-${"p".repeat(1200)}` }),
				);
			}

			let toArrayCalls = 0;
			const origExec = state.storage.sql.exec.bind(state.storage.sql);
			state.storage.sql.exec = ((query: string, ...bindings: unknown[]) => {
				const cur = origExec(query, ...bindings);
				const origToArray = cur.toArray.bind(cur);
				cur.toArray = () => {
					toArrayCalls++;
					return origToArray();
				};
				return cur;
			}) as typeof state.storage.sql.exec;
			try {
				const page1 = store.sessions.eventsPageAfter("s-ev", 0n, { maxRows: 3 });
				const lastSeq1 = page1.events[page1.events.length - 1]!.seq;
				const page2 = store.sessions.eventsPageAfter("s-ev", lastSeq1, {
					maxRows: 100,
					maxBytes: 3000,
				});
				const lastSeq2 = page2.events[page2.events.length - 1]!.seq;
				const page3 = store.sessions.eventsPageAfter("s-ev", lastSeq2, { maxRows: 100 });
				const cmdEv = page1.events.find((e) => e.event.case === "command");
				const storedArgv = cmdEv?.event.case === "command" ? cmdEv.event.value.argv : "";
				return {
					toArrayCalls,
					storedArgvLen: storedArgv.length,
					storedArgvEllipsis: storedArgv.endsWith("…"),
					p1Len: page1.events.length,
					p1More: page1.hasMore,
					p2Len: page2.events.length,
					p2More: page2.hasMore,
					p3More: page3.hasMore,
					totalStreamed: page1.events.length + page2.events.length + page3.events.length,
				};
			} finally {
				state.storage.sql.exec = origExec;
			}
		});

		expect(res.toArrayCalls).toBe(0);
		expect(res.storedArgvLen).toBeLessThanOrEqual(2049);
		expect(res.storedArgvEllipsis).toBe(true);
		expect(res.p1Len).toBe(3);
		expect(res.p1More).toBe(true);
		expect(res.p2Len).toBe(2);
		expect(res.p2More).toBe(true);
		expect(res.p3More).toBe(false);
		expect(res.totalStreamed).toBe(7);
	});

	it("keeps FreshenStore.listReadonly(0) from pinning unbounded history in cache", async () => {
		const stub = (env as unknown as ControllerEnv).CONTROLLER.getByName("freshen-unbounded-cache");
		const res = await runInDurableObject(stub, (instance: ControllerDO, state) => {
			const store = (instance as unknown as { store: ControllerStore }).store;
			const now = 1_760_000_000_000;
			state.storage.sql.exec(
				`INSERT INTO base_freshens (id, base_id, node_id, project, state, created_at, ended_at, doc)
				 VALUES ('f-old', 'b-old', 'n1', 'app', 'succeeded', ?, ?, '{"id":"f-old","baseId":"b-old","nodeId":"n1","project":"app","createdAt":"1000","endedAt":"2000"}')`,
				1000,
				2000,
			);
			state.storage.sql.exec(
				`INSERT INTO base_freshens (id, base_id, node_id, project, state, created_at, ended_at, doc)
				 VALUES ('f-new', 'b-new', 'n1', 'app', 'succeeded', ?, ?, '{"id":"f-new","baseId":"b-new","nodeId":"n1","project":"app","createdAt":"1760000000000","endedAt":"1760000001000"}')`,
				now,
				now + 1000,
			);
			// Warm bounded 24h cache first.
			const recent1 = store.freshens.listReadonly(now - 3600_000);
			// Unbounded `--since all` read must return everything without replacing the bounded cache.
			const all = store.freshens.listReadonly(0);
			let recentReads = 0;
			const origExec = state.storage.sql.exec.bind(state.storage.sql);
			state.storage.sql.exec = ((query: string, ...bindings: unknown[]) => {
				const cur = origExec(query, ...bindings);
				recentReads += cur.rowsRead;
				return cur;
			}) as typeof state.storage.sql.exec;
			try {
				const recent2 = store.freshens.listReadonly(now - 3600_000);
				return {
					recent1Ids: recent1.map((f) => f.id),
					allIds: all.map((f) => f.id),
					recent2Ids: recent2.map((f) => f.id),
					recentReads,
				};
			} finally {
				state.storage.sql.exec = origExec;
			}
		});

		expect(res.recent1Ids).toEqual(["f-new"]);
		expect(res.allIds).toEqual(["f-new", "f-old"]);
		expect(res.recent2Ids).toEqual(["f-new"]);
		expect(res.recentReads).toBe(0);
	});
});
