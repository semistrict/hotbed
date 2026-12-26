import { create } from "@bufbuild/protobuf";
import { afterEach, beforeEach, describe, expect, it, vi } from "vite-plus/test";
import { CapacityWaiters } from "../src/capacity-waiters.ts";
import type { ControllerContext } from "../src/context.ts";
import {
	AdmissionSchema,
	AdmissionSignalSchema,
	CreateWorkspaceRequestSchema,
	HeartbeatRequestSchema,
	NodeSchema,
	ProjectSchema,
	RepoSchema,
	ResourcesSchema,
	RunOutcome,
	RunScheduleRequestSchema,
	ScheduledCommandSchema,
	SessionSchema,
	type ScheduledCommand,
	type ScheduledRun,
} from "../src/gen/hotbed/v1/hotbed_pb.ts";
import { createScheduleService } from "../src/services/schedules.ts";
import { createWorkspaceService } from "../src/services/workspaces.ts";
import { Wakeups } from "../src/wakeups.ts";

const MINUTE = 60_000;
const HOUR = 60 * MINUTE;
const GiB = 1024n ** 3n;

/**
 * The scheduler over the real placement, on a cluster whose only measurement
 * node never has the memory a 10 GiB run needs.
 */
function fullCluster(schedules: ScheduledCommand[], opts: { clockAheadMs?: number } = {}) {
	const runs: ScheduledRun[] = [];
	let claims = 0;
	const fullNode = {
		node: create(NodeSchema, { id: "n1", hostname: "ubu1", online: true }),
		online: true,
		tunnelConnected: true,
		hb: create(HeartbeatRequestSchema, {
			resources: create(ResourcesSchema, {
				arch: "amd64",
				cpus: 16,
				memoryBytes: 18n * GiB,
				runtimes: ["vm"],
				benchCpus: "4-7",
			}),
			reservedMemoryBytes: 12n * GiB,
			admission: create(AdmissionSchema, {
				holding: true,
				reason: "memory reserved",
				signals: [create(AdmissionSignalSchema, { name: "memory-reserved", holding: true })],
			}),
		}),
		commands: [],
		bases: [],
		workspaces: [],
	};
	const background: Promise<unknown>[] = [];
	const ctrl = {
		now: () => Date.now() + (opts.clockAheadMs ?? 0),
		waitUntil: (p: Promise<unknown>) => {
			background.push(p);
		},
		settleRuns: async () => {},
		endSession: async () => {},
		startingRuns: new Map(),
		nodeChanges: new Wakeups(),
		capacityChanges: new Wakeups(),
		capacityWaiters: new CapacityWaiters(
			() => Date.now(),
			() => 0,
			() => {},
		),
		sessionRaces: new Map(),
		creatingWS: new Map(),
		cladefsTenantId: null,
		follows: () => 0,
		noteSessionWork: () => {},
		beginActiveSessionWork: () => () => {},
		readonlyViews: () => {
			claims++;
			return [fullNode];
		},
		withPlacementLock: async <T>(fn: () => T) => fn(),
		store: {
			fleet: { addPlacement: () => {} },
			sessions: {
				start: () => {},
				live: (id: string) => create(SessionSchema, { id, project: "cladefs", agent: "agent" }),
			},
			projects: {
				get: (name: string) =>
					create(ProjectSchema, { name, repos: ["github.com/semistrict/cladefs"] }),
				listRepos: () => [
					create(RepoSchema, { id: "cladefs", url: "https://github.com/semistrict/cladefs.git" }),
				],
			},
			workspaces: { ofSession: () => [], diskEstimate: () => 0n },
			cladefs: { hasSharedBase: () => false },
			workerConfigs: { get: () => null },
			schedules: {
				get: (name: string) => {
					const found = schedules.find((s) => s.name === name);
					if (!found) throw new Error(`no schedule ${name}`);
					return found;
				},
				allLiveRuns: () => runs.filter((r) => r.endedAt === undefined),
				liveRun: (name: string) =>
					runs.find((r) => r.schedule === name && r.endedAt === undefined) ?? null,
				listDue: (nowMs: number) => schedules.filter((s) => Number(s.nextAt) <= nowMs),
				setNextAt: (name: string, next: bigint | undefined) => {
					schedules.find((s) => s.name === name)!.nextAt = next;
				},
				addRun: (run: ScheduledRun) => {
					run.id = BigInt(runs.length + 1);
					runs.push(run);
					return run;
				},
				updateLiveRun: () => true,
			},
		},
	} as unknown as ControllerContext;
	const { helpers } = createWorkspaceService(ctrl);
	const { impl, runner } = createScheduleService(ctrl, helpers);
	return { impl, runner, helpers, runs, background, claims: () => claims };
}

describe("a scheduled run while every node is full", () => {
	beforeEach(() => {
		vi.useFakeTimers();
		vi.setSystemTime(Date.UTC(2026, 11, 22, 7, 30));
	});
	afterEach(() => {
		vi.useRealTimers();
	});

	function nightly(queueLimitSeconds: bigint): ScheduledCommand {
		return create(ScheduledCommandSchema, {
			name: "perf-nightly",
			project: "cladefs",
			repo: "cladefs",
			cron: "CRON_TZ=UTC 30 7 * * *",
			arch: "amd64",
			nextAt: BigInt(Date.now()),
			command: {
				args: ["true"],
				bench: true,
				estimate: { memoryBytes: 10n * GiB },
				limits: { queueLimitSeconds },
			},
		});
	}

	it.each([
		{ asked: "6h", seconds: 6n * 3600n, waits: 6 * HOUR, says: "6h" },
		{ asked: "90m", seconds: 90n * 60n, waits: 90 * MINUTE, says: "1h30m" },
		{ asked: "nothing", seconds: 0n, waits: 15 * MINUTE, says: "15m" },
	])("waits for room as long as its schedule says: $asked", async ({ seconds, waits, says }) => {
		const { runner, runs } = fullCluster([nightly(seconds)]);
		await runner.tickSchedules();
		expect(runs).toHaveLength(1);

		await vi.advanceTimersByTimeAsync(waits - MINUTE);
		expect(runs[0]).toMatchObject({ outcome: RunOutcome.RUNNING, reason: "" });

		await vi.advanceTimersByTimeAsync(2 * MINUTE);
		expect(runs[0]).toMatchObject({
			outcome: RunOutcome.NOT_STARTED,
			reason: `cancelled: nothing can queue for more than ${says}`,
		});
	});

	it("does not place a run whose limit passed before it was resumed", async () => {
		const clockAheadMs = 3 * HOUR;
		const { helpers, claims } = fullCluster([], { clockAheadMs });
		await expect(
			helpers.createWhenFree(
				create(CreateWorkspaceRequestSchema, {
					sessionId: "perf-nightly-20261222-0730",
					waitForCapacity: true,
				}),
				{ queue: { limitMs: 6 * HOUR, sinceMs: Date.now() + clockAheadMs - 7 * HOUR } },
			),
		).rejects.toThrow(/nothing can queue for more than 6h/);
		expect(claims()).toBe(0);
	});

	it("counts the wait from when the run began, not from the placement", async () => {
		const { helpers } = fullCluster([]);
		let failure: unknown;
		const placing = helpers
			.createWhenFree(
				create(CreateWorkspaceRequestSchema, {
					sessionId: "perf-nightly-20261222-0730",
					waitForCapacity: true,
					placement: { bench: true, memoryEstimateBytes: 10n * GiB },
				}),
				{ queue: { limitMs: 6 * HOUR, sinceMs: Date.now() - 5 * HOUR } },
			)
			.catch((err: unknown) => {
				failure = err;
			});
		await vi.advanceTimersByTimeAsync(59 * MINUTE);
		expect(failure).toBeUndefined();
		await vi.advanceTimersByTimeAsync(2 * MINUTE);
		await placing;
		expect(String(failure)).toContain("nothing can queue for more than 6h");
	});

	it("RunSchedule returns immediately with the recorded run and session while every node is full (#19742)", async () => {
		const { impl, runs, background } = fullCluster([nightly(6n * 3600n)]);
		// Must resolve immediately before fake timers advance — never blocking the
		// caller across a 6h capacity wait.
		const run = await impl.runSchedule(
			create(RunScheduleRequestSchema, { name: "perf-nightly" }),
			{} as never,
		);
		expect(run.outcome).toBe(RunOutcome.RUNNING);
		expect(run.sessionId).toMatch(/^perf-nightly-/);
		expect(run.slotAt).toBeUndefined();
		expect(runs).toHaveLength(1);
		expect(background).toHaveLength(1);

		// A second manual RunSchedule while the first is waiting for capacity is refused.
		await expect(
			impl.runSchedule(create(RunScheduleRequestSchema, { name: "perf-nightly" }), {} as never),
		).rejects.toThrow(/in progress/);

		// Background launch keeps waiting until the schedule's 6h queue limit expires.
		await vi.advanceTimersByTimeAsync(6 * HOUR - MINUTE);
		expect(runs[0]).toMatchObject({ outcome: RunOutcome.RUNNING, reason: "" });
		await vi.advanceTimersByTimeAsync(2 * MINUTE);
		await Promise.all(background);
		expect(runs[0]).toMatchObject({
			outcome: RunOutcome.NOT_STARTED,
			reason: "cancelled: nothing can queue for more than 6h",
		});
	});
});
