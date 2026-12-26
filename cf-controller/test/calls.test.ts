import type { ControllerEnv } from "../src/controller-do.ts";
import type { ControllerStore } from "../src/store/index.ts";
import { env, runInDurableObject } from "cloudflare:test";
import { create, type MessageInitShape } from "@bufbuild/protobuf";
import { describe, expect, it } from "vite-plus/test";
import {
	CallGrouping,
	CallOutcome,
	SessionCallSchema,
	StampSchema,
} from "../src/gen/hotbed/v1/hotbed_pb.ts";
import { KEEP_HISTORY_MS } from "../src/store/commands.ts";
import { str } from "../src/sql-values.ts";

const NOW = 1_700_000_000_000;
const ANY = { project: "", session: "", command: "", outcome: CallOutcome.UNSPECIFIED, sinceMs: 0 };

/** A controller's store with sessions "app-1" and "app-2" of project "app", and "lib-1" of "lib". */
async function withStore(name: string, use: (store: ControllerStore) => void): Promise<void> {
	const ns = (env as unknown as ControllerEnv).CONTROLLER;
	await runInDurableObject(ns.get(ns.idFromName(name)), async (instance) => {
		const store = (instance as unknown as { store: ControllerStore }).store;
		for (const p of ["app", "lib"]) {
			store.projects.add(p, [], create(StampSchema, { at: BigInt(NOW) }));
		}
		store.sessions.start("app-1", "agent", "app", { id: "", url: "" }, NOW);
		store.sessions.start("app-2", "agent", "app", { id: "", url: "" }, NOW);
		store.sessions.start("lib-1", "agent", "lib", { id: "", url: "" }, NOW);
		use(store);
	});
}

/** A call `at` seconds in that took `seconds`, or was killed. */
function call(
	id: string,
	sessionId: string,
	command: string,
	at: number,
	seconds: number | null,
	more: MessageInitShape<typeof SessionCallSchema> = {},
) {
	const startedAt = NOW + at * 1000;
	return create(SessionCallSchema, {
		id,
		sessionId,
		command,
		startedAt: BigInt(startedAt),
		endedAt: seconds === null ? undefined : BigInt(startedAt + seconds * 1000),
		outcome: seconds === null ? CallOutcome.KILLED : CallOutcome.OK,
		...more,
	});
}

describe("the calls sessions made of hotbed", () => {
	it("keeps each once, however often it is sent, and only a session's", async () => {
		await withStore("calls-once", (store) => {
			const poll = call("c1", "app-1", "poll", 0, 2);
			store.calls.add([poll]);
			store.calls.add([
				create(SessionCallSchema, { ...poll, outcome: CallOutcome.KILLED }),
				call("c2", "no-such-session", "ps", 1, 1),
			]);
			const { calls, more } = store.calls.list(ANY, 10);
			expect(calls.map((c) => [c.id, c.outcome, c.project])).toEqual([
				["c1", CallOutcome.OK, "app"],
			]);
			expect(more).toBe(0);
		});
	});

	it("cuts an error's message, and lists the newest first, by what is asked", async () => {
		await withStore("calls-list", (store) => {
			const failed = {
				outcome: CallOutcome.ERROR,
				errorCode: "NOT_FOUND",
				error: "x".repeat(5000),
			};
			store.calls.add([
				call("c1", "app-1", "output", 0, 1, failed),
				call("c2", "app-1", "ps", 1, 1),
				call("c3", "app-2", "output", 2, 1),
				call("c4", "lib-1", "output", 3, 1),
			]);
			const ids = (filter: Partial<typeof ANY>, limit = 10) =>
				store.calls.list({ ...ANY, ...filter }, limit).calls.map((c) => c.id);
			expect(ids({})).toEqual(["c4", "c3", "c2", "c1"]);
			expect(ids({ project: "app" })).toEqual(["c3", "c2", "c1"]);
			expect(ids({ session: "app-1" })).toEqual(["c2", "c1"]);
			expect(ids({ command: "output", project: "app" })).toEqual(["c3", "c1"]);
			expect(ids({ outcome: CallOutcome.ERROR })).toEqual(["c1"]);
			expect(ids({ sinceMs: NOW + 2000 })).toEqual(["c4", "c3"]);
			expect(store.calls.list(ANY, 3).more).toBe(1);
			const [cut] = store.calls.list({ ...ANY, outcome: CallOutcome.ERROR }, 1).calls;
			expect(cut.error.length).toBeLessThan(310);
		});
	});

	it("counts them by what they have in common", async () => {
		await withStore("calls-stats", (store) => {
			store.calls.add([
				call("c1", "app-1", "run", 0, 10),
				call("c2", "app-1", "run", 1, 30, { outcome: CallOutcome.COMMAND_FAILED, exitCode: 1 }),
				call("c3", "app-2", "run", 2, null),
				call("c4", "app-2", "ps", 3, 1, { outcome: CallOutcome.INTERRUPTED }),
				call("c5", "lib-1", "", 4, 1, { outcome: CallOutcome.ERROR, errorCode: "INVALID_ARGS" }),
			]);
			const { groups, total } = store.calls.summarize(ANY, CallGrouping.COMMAND);
			expect(groups.map((g) => [g.key, g.calls])).toEqual([
				["run", 3],
				["", 1],
				["ps", 1],
			]);
			expect(groups[0]).toMatchObject({
				sessions: 2,
				ok: 1,
				commandFailed: 1,
				killed: 1,
				// The killed one ended nobody knows when.
				duration: { count: 2, totalSeconds: 40, maxSeconds: 30 },
			});
			expect(total).toMatchObject({ calls: 5, sessions: 3, errors: 1, interrupted: 1 });
			const keys = (by: Exclude<CallGrouping, CallGrouping.UNSPECIFIED>) =>
				store.calls.summarize(ANY, by).groups.map((g) => [g.key, g.calls]);
			expect(keys(CallGrouping.PROJECT)).toEqual([
				["app", 4],
				["lib", 1],
			]);
			expect(keys(CallGrouping.SESSION)).toEqual([
				["app-1", 2],
				["app-2", 2],
				["lib-1", 1],
			]);
			expect(keys(CallGrouping.BUILD)).toEqual([["0", 5]]);
		});
	});

	it("forgets them when it forgets command history", async () => {
		await withStore("calls-prune", (store) => {
			store.calls.add([call("old", "app-1", "ps", 0, 1), call("new", "app-1", "ps", 10, 1)]);
			store.calls.prune(NOW + 5000 + KEEP_HISTORY_MS);
			expect(store.calls.list(ANY, 10).calls.map((c) => c.id)).toEqual(["new"]);
		});
	});

	it("streams list without temp B-tree sorting, preserves same-ms id order, and skips unused joins in summarize", async () => {
		const ns = (env as unknown as ControllerEnv).CONTROLLER;
		const res = await runInDurableObject(
			ns.get(ns.idFromName("calls-plan-and-ties")),
			(instance, state) => {
				const store = (instance as unknown as { store: ControllerStore }).store;
				for (const p of ["app", "lib"]) {
					store.projects.add(p, [], create(StampSchema, { at: BigInt(NOW) }));
				}
				store.sessions.start("app-1", "agent", "app", { id: "", url: "" }, NOW);
				store.sessions.start("lib-1", "agent", "lib", { id: "", url: "" }, NOW);

				const planOf = (sql: string, ...args: unknown[]) =>
					store.kernel
						.rows(`EXPLAIN QUERY PLAN ${sql}`, ...args)
						.map((r) => str(r.detail))
						.join(" | ");

				const plans = {
					listAll: planOf(
						`SELECT c.doc, p.name AS project FROM session_calls c INDEXED BY session_calls_started
						 JOIN sessions s ON s.id = c.session_id JOIN projects p ON p.id = s.project_id
						 WHERE c.started_at >= ? ORDER BY c.started_at DESC LIMIT ?`,
						NOW,
						10,
					),
					listSession: planOf(
						`SELECT c.doc, p.name AS project FROM session_calls c INDEXED BY session_calls_session
						 JOIN sessions s ON s.id = c.session_id JOIN projects p ON p.id = s.project_id
						 WHERE c.started_at >= ? AND c.session_id = ? ORDER BY c.started_at DESC LIMIT ?`,
						NOW,
						"app-1",
						10,
					),
					countAll: planOf(
						`SELECT COUNT(*) AS n FROM session_calls c INDEXED BY session_calls_started WHERE c.started_at >= ?`,
						NOW,
					),
					summarizeCommand: planOf(
						`SELECT c.command AS key, c.session_id, c.outcome, (c.ended_at - c.started_at) / 1000.0 AS seconds
						 FROM session_calls c INDEXED BY session_calls_started WHERE c.started_at >= ?`,
						NOW,
					),
					listOutcome: planOf(
						`SELECT c.doc, p.name AS project FROM session_calls c INDEXED BY session_calls_outcome_started
						 JOIN sessions s ON s.id = c.session_id JOIN projects p ON p.id = s.project_id
						 WHERE c.started_at >= ? AND c.outcome = ? ORDER BY c.started_at DESC LIMIT ?`,
						NOW,
						CallOutcome.ERROR,
						10,
					),
					countOutcome: planOf(
						`SELECT COUNT(*) AS n FROM session_calls c INDEXED BY session_calls_outcome_started WHERE c.started_at >= ? AND c.outcome = ?`,
						NOW,
						CallOutcome.ERROR,
					),
					listCommand: planOf(
						`SELECT c.doc, p.name AS project FROM session_calls c INDEXED BY session_calls_command_started
						 JOIN sessions s ON s.id = c.session_id JOIN projects p ON p.id = s.project_id
						 WHERE c.started_at >= ? AND c.command = ? ORDER BY c.started_at DESC LIMIT ?`,
						NOW,
						"run",
						10,
					),
					countCommand: planOf(
						`SELECT COUNT(*) AS n FROM session_calls c INDEXED BY session_calls_command_started WHERE c.started_at >= ? AND c.command = ?`,
						NOW,
						"run",
					),
				};

				// Seed 150 calls across timestamps plus 4 calls sharing the exact same boundary ms
				// inserted in non-alphabetical ID order to test boundary tie-breaking.
				const batch = [];
				for (let i = 0; i < 150; i++) {
					batch.push(
						call(`old-${String(i).padStart(3, "0")}`, i % 2 === 0 ? "app-1" : "lib-1", "ps", i, 1),
					);
				}
				batch.push(
					call("tie-d", "app-1", "run", 200, 1),
					call("tie-b", "app-1", "run", 200, 1),
					call("tie-a", "app-1", "run", 200, 1),
					call("tie-c", "app-1", "run", 200, 1),
					call("newest", "app-1", "run", 201, 1),
					call("err-1", "app-1", "output", 202, 1, {
						outcome: CallOutcome.ERROR,
						errorCode: "INVALID_ARGS",
					}),
				);
				store.calls.add(batch);

				const measureReads = <T>(fn: () => T): { totalReads: number; docReads: number; out: T } => {
					let totalReads = 0;
					let docReads = 0;
					const origExec = state.storage.sql.exec.bind(state.storage.sql);
					state.storage.sql.exec = ((query: string, ...args: unknown[]) => {
						const cur = origExec(query, ...args);
						const isDoc = query.includes("SELECT c.doc");
						let counted = false;
						const countOnce = () => {
							if (!counted) {
								counted = true;
								totalReads += cur.rowsRead;
								if (isDoc) docReads += cur.rowsRead;
							}
						};
						return new Proxy(cur, {
							get(target, prop, receiver) {
								if (prop === Symbol.iterator) {
									return function* () {
										try {
											for (const row of target) yield row;
										} finally {
											countOnce();
										}
									};
								}
								if (prop === "one") {
									return () => {
										try {
											return target.one();
										} finally {
											countOnce();
										}
									};
								}
								return Reflect.get(target, prop, receiver);
							},
						});
					}) as typeof state.storage.sql.exec;
					try {
						const out = fn();
						return { totalReads, docReads, out };
					} finally {
						state.storage.sql.exec = origExec;
					}
				};

				const top3Measured = measureReads(() => store.calls.list(ANY, 3));
				const errMeasured = measureReads(() =>
					store.calls.list({ ...ANY, outcome: CallOutcome.ERROR }, 5),
				);
				const cmdMeasured = measureReads(() => store.calls.list({ ...ANY, command: "run" }, 3));
				const top3 = top3Measured.out;
				const projTop3 = store.calls.list({ ...ANY, project: "app" }, 3);
				const summaryCmd = store.calls.summarize(ANY, CallGrouping.COMMAND);
				return {
					plans,
					listDocReads: top3Measured.docReads,
					errTotalReads: errMeasured.totalReads,
					errIds: errMeasured.out.calls.map((c) => c.id),
					cmdTotalReads: cmdMeasured.totalReads,
					cmdIds: cmdMeasured.out.calls.map((c) => c.id),
					cmdMore: cmdMeasured.out.more,
					top3Ids: top3.calls.map((c) => c.id),
					top3More: top3.more,
					projTop3Ids: projTop3.calls.map((c) => c.id),
					projTop3Projects: projTop3.calls.map((c) => c.project),
					projTop3More: projTop3.more,
					summaryGroups: summaryCmd.groups.map((g) => [g.key, g.calls]),
				};
			},
		);

		expect(res.plans.listAll).toContain("session_calls_started");
		expect(res.plans.listAll).not.toContain("TEMP B-TREE");
		expect(res.plans.listSession).toContain("session_calls_session");
		expect(res.plans.listSession).not.toContain("TEMP B-TREE");
		expect(res.plans.countAll).toContain("COVERING INDEX session_calls_started");
		expect(res.plans.countAll).not.toContain("sessions");
		expect(res.plans.summarizeCommand).toContain("session_calls_started");
		expect(res.plans.summarizeCommand).not.toContain("sessions");
		expect(res.plans.listOutcome).toContain("session_calls_outcome_started");
		expect(res.plans.listOutcome).not.toContain("TEMP B-TREE");
		expect(res.plans.countOutcome).toContain("COVERING INDEX session_calls_outcome_started");
		expect(res.plans.listCommand).toContain("session_calls_command_started");
		expect(res.plans.listCommand).not.toContain("TEMP B-TREE");
		expect(res.plans.countCommand).toContain("COVERING INDEX session_calls_command_started");
		// Top 3 = err-1 (202) + newest (201) + tie-a (200), reading only O(limit + ties) rows.
		expect(res.top3Ids).toEqual(["err-1", "newest", "tie-a"]);
		expect(res.top3More).toBe(153);
		expect(res.listDocReads).toBeLessThan(40);
		// Outcome and command filters seek directly via composite indexes without scanning the 150 ps calls.
		expect(res.errIds).toEqual(["err-1"]);
		expect(res.errTotalReads).toBeLessThan(15);
		expect(res.cmdIds).toEqual(["newest", "tie-a", "tie-b"]);
		expect(res.cmdMore).toBe(2);
		expect(res.cmdTotalReads).toBeLessThan(45);
		expect(res.projTop3Ids).toEqual(["err-1", "newest", "tie-a"]);
		expect(res.projTop3Projects).toEqual(["app", "app", "app"]);
		expect(res.projTop3More).toBe(78);
		expect(res.summaryGroups).toEqual([
			["ps", 150],
			["run", 5],
			["output", 1],
		]);
	});
});
