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
});
