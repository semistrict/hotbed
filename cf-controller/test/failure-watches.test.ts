import { env, runInDurableObject } from "cloudflare:test";
import { create } from "@bufbuild/protobuf";
import { describe, expect, it } from "vite-plus/test";
import type { ControllerEnv } from "../src/controller-do.ts";
import {
	FailureWatchSchema,
	RunOutcome,
	ScheduledCommandSchema,
	ScheduledRunSchema,
	StampSchema,
	ThreadLaunchState,
} from "../src/gen/hotbed/v1/hotbed_pb.ts";
import { ciRunFailure, ciStartFailure, threadMessage } from "../src/job-failures.ts";
import { CLAIM_TIMEOUT_MS } from "../src/store/failure-watches.ts";
import type { ControllerStore } from "../src/store/index.ts";

const inStore = <T>(name: string, fn: (store: ControllerStore) => T) =>
	runInDurableObject((env as unknown as ControllerEnv).CONTROLLER.getByName(name), (instance) => {
		const { store } = instance as unknown as { store: ControllerStore };
		store.projects.add("app", ["github.com/acme/app"], create(StampSchema, { at: 1n }));
		return fn(store);
	});

function watch(store: ControllerStore, name: string, job: object, extra: object = {}): void {
	store.failureWatches.put(
		create(FailureWatchSchema, {
			name,
			project: "app",
			events: ["schedule"],
			host: "mac",
			dir: "/src/app",
			base: "origin/main",
			...job,
			...extra,
		}),
	);
}

const workflow = { job: { case: "workflow" as const, value: "nightly" } };
const schedule = { job: { case: "schedule" as const, value: "bench" } };

function registerNightly(store: ControllerStore): void {
	store.ci.upsertWorkflow({
		id: "wf-1",
		project: "app",
		name: "nightly",
		workflowName: "Nightly",
		workflowYaml: "",
		createdAt: 1,
		updatedAt: 1,
	} as Parameters<typeof store.ci.upsertWorkflow>[0]);
}

function ciRun(store: ControllerStore, id: string, event = "schedule", workflowName = "Nightly") {
	store.ci.insertRun({
		id,
		project: "app",
		workflowName,
		workflowYaml: "",
		event,
		status: "running",
		createdAt: 1,
	});
}

const states = (store: ControllerStore, name: string) =>
	store.failureWatches.launches(name, 10).map((l) => [l.failure!.runId, l.state]);

const { PENDING, STARTING, STARTED, FAILED, SUPERSEDED } = ThreadLaunchState;

describe("failure watches", () => {
	it("queues one launch for a workflow's failed run, however often it completes", () =>
		inStore("fw-ci", (store) => {
			registerNightly(store);
			watch(store, "w", workflow);
			const fail = (id: string) =>
				store.ci.updateRun(id, { status: "completed", conclusion: "failure", endedAt: 5 });
			ciRun(store, "ci-1");
			fail("ci-1");
			const l = store.failureWatches.claim("mac", 10)!;
			l.state = STARTED;
			store.failureWatches.save(l);
			// Its thread reruns the failed jobs, and they fail again.
			store.ci.updateRun("ci-1", { status: "running", conclusion: "" });
			fail("ci-1");
			expect(states(store, "w")).toEqual([["ci-1", STARTED]]);

			ciRun(store, "ci-2", "workflow_dispatch");
			fail("ci-2");
			ciRun(store, "ci-3", "schedule", "Other");
			fail("ci-3");
			ciRun(store, "ci-4");
			store.ci.updateRun("ci-4", { status: "completed", conclusion: "cancelled" });
			ciRun(store, "ci-5");
			store.ci.updateRun("ci-5", { status: "completed", conclusion: "success" });
			expect(states(store, "w")).toEqual([["ci-1", STARTED]]);
		}));

	it("counts a scheduled run that could not start, but not one paused, skipped or missed", () =>
		inStore("fw-sched", (store) => {
			const sc = create(ScheduledCommandSchema, {
				name: "bench",
				project: "app",
				cron: "0 2 * * *",
			});
			store.schedules.put(sc);
			watch(store, "w", schedule);
			const ended = (outcome: RunOutcome, slotAt: bigint) =>
				store.schedules.addRun(
					create(ScheduledRunSchema, {
						schedule: "bench",
						slotAt,
						startedAt: 1n,
						endedAt: 2n,
						outcome,
					}),
				);
			for (const o of [
				RunOutcome.SUCCEEDED,
				RunOutcome.CANCELLED,
				RunOutcome.SKIPPED,
				RunOutcome.MISSED,
			]) {
				ended(o, 1n);
			}
			expect(states(store, "w")).toEqual([]);
			const run = ended(RunOutcome.NOT_STARTED, 2n);
			expect(states(store, "w")).toEqual([[String(run.id), PENDING]]);
			sc.paused = true;
			store.schedules.put(sc);
			ended(RunOutcome.NOT_STARTED, 3n);
			expect(states(store, "w")).toEqual([[String(run.id), PENDING]]);
		}));

	it("hands each launch to its own host once, and gives up on one a dead daemon held", () =>
		inStore("fw-claim", (store) => {
			registerNightly(store);
			watch(store, "w", workflow);
			const fw = store.failureWatches;
			const slot = (at: number) =>
				fw.recordFailure(
					{ project: "app", workflow: "nightly" },
					ciStartFailure("refs/heads/main", at, at, "no node"),
				);
			slot(1);
			expect(fw.claim("other", 10)).toBeUndefined();
			expect(fw.claim("mac", 10)?.failure?.runId).toBe("slot-1");
			expect(fw.claim("mac", 11)).toBeUndefined();
			// One being started is not superseded: its thread is on its way.
			slot(2);
			slot(3);
			expect(states(store, "w")).toEqual([
				["slot-3", PENDING],
				["slot-2", SUPERSEDED],
				["slot-1", STARTING],
			]);
			expect(fw.claim("mac", 11 + CLAIM_TIMEOUT_MS)?.failure?.runId).toBe("slot-3");
			expect(states(store, "w")[2]).toEqual(["slot-1", FAILED]);
		}));

	it("moves what waits when the watch moves, and drops it when paused", () =>
		inStore("fw-move", (store) => {
			registerNightly(store);
			watch(store, "w", workflow);
			store.failureWatches.recordFailure(
				{ project: "app", workflow: "nightly" },
				ciStartFailure("refs/heads/main", 1, 1, "no node"),
			);
			watch(store, "w", workflow, { paused: true });
			expect(states(store, "w")).toEqual([["slot-1", FAILED]]);
			watch(store, "w", workflow, { host: "mini" });
			store.failureWatches.recordFailure(
				{ project: "app", workflow: "nightly" },
				ciStartFailure("refs/heads/main", 2, 2, "no node"),
			);
			watch(store, "w", workflow, { host: "mac" });
			expect(store.failureWatches.claim("mini", 3)).toBeUndefined();
			expect(store.failureWatches.claim("mac", 3)?.failure?.runId).toBe("slot-2");
			expect(store.failureWatches.delete("w")).toBe(true);
			expect(store.failureWatches.launches("w", 10)).toEqual([]);
		}));

	it("tells the thread the run, its failed jobs, and where to look", () =>
		inStore("fw-message", (store) => {
			registerNightly(store);
			watch(store, "w", workflow);
			ciRun(store, "ci-1");
			const run = { ...store.ci.getRun("ci-1"), sha: "abcdef0123456789", ref: "refs/heads/main" };
			const jobs = [
				{ name: "unit", conclusion: "failure" },
				{ name: "lint", conclusion: "success" },
			] as Parameters<typeof ciRunFailure>[1];
			store.failureWatches.recordFailure(
				{ project: "app", workflow: "nightly" },
				ciRunFailure(run, jobs),
			);
			const [l] = store.failureWatches.launches("w", 1);
			const msg = threadMessage(store.failureWatches.get("w"), l, [], "https://hb.test/");
			expect(msg).toContain("ci-1 (schedule, refs/heads/main, abcdef012345)");
			expect(msg).toContain("Failed jobs: unit\n");
			expect(msg).toContain("https://hb.test/ci/ci-1");
			expect(msg).toContain("hotbed ci show ci-1");
			expect(msg).toContain("one already working on this job's failures");
			expect(msg).toContain("Find out why it failed");
		}));
});
