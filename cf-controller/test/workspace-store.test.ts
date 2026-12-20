import { env, runInDurableObject } from "cloudflare:test";
import { create } from "@bufbuild/protobuf";
import { describe, expect, it } from "vite-plus/test";
import type { ControllerEnv } from "../src/controller-do.ts";
import {
	CommandState,
	FinishedCommandSchema,
	StampSchema,
	WorkspaceSchema,
	WorkspaceState,
} from "../src/gen/hotbed/v1/hotbed_pb.ts";
import { workspaceReleasedError, type ControllerStore } from "../src/store/index.ts";

const inController = <T>(fn: (store: ControllerStore) => T) =>
	runInDurableObject(
		(env as unknown as ControllerEnv).CONTROLLER.getByName("default"),
		(instance) => fn((instance as unknown as { store: ControllerStore }).store),
	);

const MiB = 1n << 20n;

describe("WorkspaceStore.diskEstimate", () => {
	// Issue 44 + outlier resistance: what a project's new workspace is expected
	// to need is the second-highest peak among its seven newest released
	// workspaces (or max when fewer than 3 exist), so a single extreme outlier
	// cannot lock out healthy nodes while repeated real builds still set it.
	it("uses the second-highest of the newest released workspaces and ignores a single outlier", async () => {
		const est = await inController((store) => {
			store.projects.add("disk-proj", [], create(StampSchema, { at: 1n, host: "test" }));
			store.projects.add("other-proj", [], create(StampSchema, { at: 1n, host: "test" }));
			const thread = { id: "", url: "" };
			store.sessions.start("disk-sess", "agent", "disk-proj", thread, 1);
			store.sessions.start("other-sess", "agent", "other-proj", thread, 1);
			const out: Record<string, bigint> = { none: store.workspaces.diskEstimate("disk-proj") };
			const note = (id: string, sessionId: string, peak: bigint, releasedAt?: number) =>
				store.workspaces.note(
					"n1",
					create(WorkspaceSchema, {
						id,
						sessionId,
						agent: "agent",
						createdAt: 1n,
						diskPeakBytes: peak,
						state: releasedAt ? WorkspaceState.RELEASED : WorkspaceState.ACTIVE,
						lastActiveAt: BigInt(releasedAt ?? 0),
					}),
				);
			// Oldest first: two 90 MiB builds, then seven small ones; a live
			// workspace and another project's say nothing of it.
			note("w-big-a", "disk-sess", 90n * MiB, 10);
			note("w-big-b", "disk-sess", 90n * MiB, 11);
			for (let i = 0; i < 7; i++) note(`w-small-${i}`, "disk-sess", BigInt(i + 1) * MiB, 20 + i);
			note("w-live", "disk-sess", 500n * MiB);
			note("w-other", "other-sess", 700n * MiB, 30);
			out.past = store.workspaces.diskEstimate("disk-proj");
			// A peak only grows: a later, smaller report leaves it.
			note("w-small-6", "disk-sess", 1n * MiB, 26);
			out.kept = store.workspaces.diskEstimate("disk-proj");
			// A single extreme outlier (e.g. 209 GiB stress test) does not poison the estimate.
			note("w-outlier", "disk-sess", 209_000n * MiB, 40);
			out.outlier = store.workspaces.diskEstimate("disk-proj");
			// A second real build at 60 MiB raises the estimate to 60 MiB (still ignoring the 209 GiB spike).
			note("w-build-2", "disk-sess", 60n * MiB, 41);
			out.recent = store.workspaces.diskEstimate("disk-proj");
			return out;
		});
		expect(est.none).toBe(0n);
		expect(est.past).toBe(6n * MiB); // second-highest of 1..7 MiB; w-big-a/b aged out
		expect(est.kept).toBe(6n * MiB);
		expect(est.outlier).toBe(7n * MiB); // single 209 GiB spike does not override 1..7 MiB
		expect(est.recent).toBe(60n * MiB);
	});
});

describe("WorkspaceStore.release", () => {
	it("records who released a workspace and why, keeps the first reason, and names it in the error", async () => {
		const got = await inController((store) => {
			store.projects.add("rel-proj", [], create(StampSchema, { at: 1n, host: "test" }));
			store.sessions.start("rel-sess", "agent", "rel-proj", { id: "", url: "" }, 1);
			store.workspaces.addLive("rel-ws", "rel-sess", "n1", "agent", 2);
			const live = store.workspaces.get("rel-ws");
			store.workspaces.release("rel-ws", 3, "a --fresh placement in session rel-sess replaced it");
			store.workspaces.release("rel-ws", 4, "session rel-sess ended: done");
			const row = store.workspaces.get("rel-ws");
			return { live, row, message: workspaceReleasedError(row).message };
		});
		expect(got.live).toMatchObject({ released: false, releasedReason: "" });
		expect(got.row).toMatchObject({
			released: true,
			releasedReason: "a --fresh placement in session rel-sess replaced it",
		});
		expect(got.message).toBe(
			"workspace rel-ws was released: a --fresh placement in session rel-sess replaced it",
		);
	});
});

describe("WorkspaceStore.diskEstimate cache & CommandStore.finishedBatch", () => {
	it("caches diskEstimate across calls and invalidates on release, drop, and rollback", async () => {
		const res = await runInDurableObject(
			(env as unknown as ControllerEnv).CONTROLLER.getByName("disk-cache-test"),
			(instance, state) => {
				const store = (instance as unknown as { store: ControllerStore }).store;
				store.projects.add("cache-proj", [], create(StampSchema, { at: 1n, host: "test" }));
				store.sessions.start("cache-sess", "agent", "cache-proj", { id: "", url: "" }, 1);
				store.workspaces.note(
					"n1",
					create(WorkspaceSchema, {
						id: "cw-1",
						sessionId: "cache-sess",
						agent: "agent",
						createdAt: 1n,
						diskPeakBytes: 50n * MiB,
						state: WorkspaceState.RELEASED,
						lastActiveAt: 10n,
					}),
				);
				const first = store.workspaces.diskEstimate("cache-proj");
				let rowsRead = 0;
				const origExec = state.storage.sql.exec.bind(state.storage.sql);
				state.storage.sql.exec = ((query: string, ...bindings: unknown[]) => {
					const cur = origExec(query, ...bindings);
					rowsRead += cur.rowsRead;
					return cur;
				}) as typeof state.storage.sql.exec;
				const second = store.workspaces.diskEstimate("cache-proj");
				state.storage.sql.exec = origExec;

				// Rollback after mutating a workspace must invalidate the cached estimate.
				try {
					store.kernel.tx(() => {
						store.workspaces.drop("cw-1");
						expect(store.workspaces.diskEstimate("cache-proj")).toBe(0n);
						throw new Error("rollback");
					});
				} catch {
					// expected rollback
				}
				const afterRollback = store.workspaces.diskEstimate("cache-proj");
				store.workspaces.drop("cw-1");
				const afterDrop = store.workspaces.diskEstimate("cache-proj");
				return { first, second, rowsRead, afterRollback, afterDrop };
			},
		);
		expect(res.first).toBe(50n * MiB);
		expect(res.second).toBe(50n * MiB);
		expect(res.rowsRead).toBe(0);
		expect(res.afterRollback).toBe(50n * MiB);
		expect(res.afterDrop).toBe(0n);
	});

	it("batches history lookups in CommandStore.finishedBatch preserving project", async () => {
		const res = await inController((store) => {
			store.projects.add("batch-proj", [], create(StampSchema, { at: 1n, host: "test" }));
			store.sessions.start("batch-sess", "agent", "batch-proj", { id: "", url: "" }, 1);
			store.commands.addHistory(
				"n1",
				create(FinishedCommandSchema, {
					id: "c-batch-1",
					sessionId: "batch-sess",
					nodeId: "n1",
					state: CommandState.SUCCEEDED,
					endedAt: 100n,
					peakMemoryBytes: 64n * MiB,
				}),
			);
			store.commands.addHistory(
				"n1",
				create(FinishedCommandSchema, {
					id: "c-batch-2",
					sessionId: "batch-sess",
					nodeId: "n1",
					state: CommandState.FAILED,
					failure: "oom",
					endedAt: 200n,
					peakMemoryBytes: 256n * MiB,
				}),
			);
			const empty = store.commands.finishedBatch([]);
			const got = store.commands.finishedBatch(["c-batch-1", "c-batch-2", "c-batch-1", "missing"]);
			return {
				emptySize: empty.size,
				gotSize: got.size,
				c1Project: got.get("c-batch-1")?.project,
				c1Peak: got.get("c-batch-1")?.peakMemoryBytes,
				c2Failure: got.get("c-batch-2")?.failure,
				hasMissing: got.has("missing"),
			};
		});
		expect(res).toEqual({
			emptySize: 0,
			gotSize: 2,
			c1Project: "batch-proj",
			c1Peak: 64n * MiB,
			c2Failure: "oom",
			hasMissing: false,
		});
	});
});
