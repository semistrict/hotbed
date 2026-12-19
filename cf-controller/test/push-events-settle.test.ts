import { create } from "@bufbuild/protobuf";
import { createContextValues, type HandlerContext } from "@connectrpc/connect";
import { describe, expect, it, vi } from "vite-plus/test";
import { CALLER_KEY } from "../src/connect-adapter.ts";
import { ControllerContext } from "../src/context.ts";
import { PushEventsRequestSchema } from "../src/gen/hotbed/v1/hotbed_pb.ts";
import { createClusterService } from "../src/services/cluster.ts";
import type { ScheduleRunner } from "../src/services/schedules.ts";
import type { WorkspaceHelpers } from "../src/services/workspaces.ts";

describe("ClusterService.pushEvents settlement", () => {
	it("settles scheduled runs synchronously and runs async session/CI settlement in waitUntil", async () => {
		const waitUntilPromises: Array<Promise<unknown>> = [];
		let releaseFinish!: () => void;
		const finishGate = new Promise<void>((resolve) => {
			releaseFinish = resolve;
		});

		const calls: string[] = [];
		const toEnd = [{ id: "sess-1", reason: "its scheduled run succeeded" }];
		const settleScheduleRunsSync = vi.fn(() => {
			calls.push("sync");
			return toEnd;
		});
		const finishSettledRuns = vi.fn(async (arg: typeof toEnd) => {
			calls.push(`async-start:${arg.length}`);
			await finishGate;
			calls.push("async-done");
		});

		const ctrl = {
			clusterId: "test-cluster",
			now: () => 1_700_000_000_000,
			creatingWorkspacesSet: () => new Set<string>(),
			waitUntil: (p: Promise<unknown>) => {
				waitUntilPromises.push(p);
			},
			sessionWakes: { wakeAll: vi.fn() },
			noteSessionsWork: vi.fn(),
			loseRuns: vi.fn(),
			settleScheduleRunsSync,
			finishSettledRuns,
			nodeChanges: { wake: vi.fn() },
			capacityChanges: { wake: vi.fn() },
			workers: { appendEvents: vi.fn(async () => {}) },
			store: {
				fleet: { has: () => true },
				nodeState: {
					push: () => ({
						applied: 1n,
						checkpointNeeded: false,
						feedEvents: [],
						sessions: new Set<string>(),
						lost: [],
						finished: true,
					}),
				},
			},
		} as unknown as ControllerContext;

		const svc = createClusterService(
			ctrl,
			{} as unknown as ScheduleRunner,
			{} as unknown as WorkspaceHelpers,
		);

		const values = createContextValues().set(CALLER_KEY, {
			role: "worker",
			login: "worker",
			userId: "",
			orgId: "org-1",
			orgRole: "",
			nodeId: "node-1",
			hostname: "worker-1",
			authMethod: "worker-token",
		});
		const ctx = { values } as unknown as HandlerContext;

		const res = await svc.pushEvents(
			create(PushEventsRequestSchema, {
				clusterId: "test-cluster",
				events: [],
			}),
			ctx,
		);

		// PushEvents returned immediately without awaiting finishGate, while
		// synchronous SQLite settlement already ran and async settlement was queued.
		expect(res.applied).toBe(1n);
		expect(settleScheduleRunsSync).toHaveBeenCalledTimes(1);
		expect(finishSettledRuns).toHaveBeenCalledWith(toEnd);
		expect(waitUntilPromises).toHaveLength(1);
		expect(calls).toEqual(["sync", "async-start:1"]);

		releaseFinish();
		await Promise.all(waitUntilPromises);
		expect(calls).toEqual(["sync", "async-start:1", "async-done"]);
	});

	it("skips onRunsSettledFn when settleRuns is called with skipCISettle", async () => {
		const onRunsSettledFn = vi.fn(async () => {});
		const fakeCtrl = Object.assign(Object.create(ControllerContext.prototype), {
			store: {
				schedules: {
					allLiveRuns: () => [],
				},
			},
			onRunsSettledFn,
		}) as ControllerContext;

		await fakeCtrl.settleRuns({ skipCISettle: true });
		expect(onRunsSettledFn).not.toHaveBeenCalled();

		await fakeCtrl.settleRuns();
		expect(onRunsSettledFn).toHaveBeenCalledTimes(1);
	});
});
