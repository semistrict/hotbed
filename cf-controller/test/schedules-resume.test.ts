import { clone, create, type MessageInitShape } from "@bufbuild/protobuf";
import { describe, expect, it } from "vite-plus/test";
import { ControllerContext } from "../src/context.ts";
import { ErrorCode, hotbedError } from "../src/errors.ts";
import {
	RunCommandRequestSchema,
	RunOutcome,
	ScheduledCommandSchema,
	ScheduledRunSchema,
	type RunCommandRequest,
	type ScheduledRun,
} from "../src/gen/hotbed/v1/hotbed_pb.ts";
import { createScheduleService } from "../src/services/schedules.ts";
import type { WorkspaceHelpers } from "../src/services/workspaces.ts";

const NOW = Date.UTC(2026, 11, 25, 7, 37);
const HOUR = 3600_000;

/**
 * A controller just restarted, its store holding runs, and a worker that takes
 * a command ID once. (The whole path, over a real restart and worker, is
 * TestInterruptedStartIsTakenUpAgain in cmd/hotbed.)
 */
function restarted(...runs: MessageInitShape<typeof ScheduledRunSchema>[]) {
	const rows = new Map<bigint, ScheduledRun>();
	for (const [i, r] of runs.entries()) {
		const id = BigInt(i + 1);
		rows.set(
			id,
			create(ScheduledRunSchema, {
				id,
				schedule: `nightly-${id}`,
				slotAt: BigInt(NOW - 7 * 60_000),
				startedAt: BigInt(NOW - 7 * 60_000),
				outcome: RunOutcome.RUNNING,
				sessionId: `s-${id}`,
				...r,
			}),
		);
	}
	const f = {
		rows,
		/** Command ID to its session, as commands.lookup finds them. */
		commands: new Map<string, string>(),
		sent: [] as RunCommandRequest[],
		placed: 0,
		background: [] as Promise<unknown>[],
		endSession: async (_id: string) => {},
		paused: new Set<string>(),
		updatedAt: 0n,
		tick: async () => {},
	};
	const live = () => [...rows.values()].filter((r) => r.endedAt === undefined);
	const ctrl = {
		now: () => NOW,
		waitUntil: (p: Promise<unknown>) => f.background.push(p),
		startingRuns: new Map(),
		settleRuns: async () => {},
		endSession: (id: string) => f.endSession(id),
		store: {
			schedules: {
				allLiveRuns: () => live().map((r) => clone(ScheduledRunSchema, r)),
				getRun: (id: bigint) => clone(ScheduledRunSchema, rows.get(id)!),
				updateLiveRun: (r: ScheduledRun) => {
					if (rows.get(r.id)!.endedAt !== undefined) return false;
					rows.set(r.id, clone(ScheduledRunSchema, r));
					return true;
				},
				get: (name: string) =>
					create(ScheduledCommandSchema, {
						name,
						repo: "app",
						paused: f.paused.has(name),
						updatedAt: f.updatedAt,
						command: create(RunCommandRequestSchema, { args: ["true"] }),
					}),
				listDue: () => [],
			},
			commands: {
				lookup: (id: string) => {
					const session = f.commands.get(id);
					if (session === undefined) throw hotbedError(ErrorCode.NotFound, `no command ${id}`);
					return { session, node: "n1", source: "commands" };
				},
			},
			daemonLogs: { log: () => {} },
		},
	} as unknown as ControllerContext;
	const ws = {
		createWhenFree: async (req: { sessionId: string }) => {
			f.placed++;
			return { id: `ws-${req.sessionId}`, nodeId: "n1" };
		},
		runCommandInternal: async (req: RunCommandRequest) => {
			if (f.commands.has(req.id)) throw hotbedError(ErrorCode.Conflict, "command ID is taken");
			f.sent.push(req);
			f.commands.set(req.id, req.workspaceId.slice("ws-".length));
			return { id: req.id };
		},
		stopCommandInternal: async () => ({}),
	} as unknown as WorkspaceHelpers;
	const { runner } = createScheduleService(ctrl, ws);
	f.tick = () => runner.tickSchedules();
	return Object.assign(f, { ctrl });
}

describe("a scheduled start a controller restart interrupted", () => {
	it("is not started again by an earlier tick that was held up", async () => {
		const f = restarted({}, {});
		f.paused.add("nightly-1");
		let release!: () => void;
		f.endSession = () => new Promise<void>((r) => (release = r));

		const heldUp = f.tick(); // ending run 1's session, with run 2 still to do
		await f.tick();
		await Promise.all(f.background);
		const started = f.rows.get(2n)!.commandId;
		expect(started).not.toBe("");

		release();
		await heldUp;
		await Promise.all(f.background);
		expect(f.sent.map((c) => c.id)).toEqual([started]);
		expect(f.rows.get(2n)!.commandId).toBe(started);
	});

	it("goes on with a command its worker has, however late", async () => {
		const at = BigInt(NOW - 5 * HOUR);
		const f = restarted({
			slotAt: at,
			startedAt: at,
			workspaceId: "ws-x",
			startingCommandId: "c1",
		});
		f.commands.set("c1", "s-1");
		await f.tick();
		await Promise.all(f.background);
		expect(f.rows.get(1n)).toMatchObject({
			outcome: RunOutcome.RUNNING,
			commandId: "c1",
			startingCommandId: "",
		});
		expect(f.sent).toEqual([]);
		expect(f.placed).toBe(0);
	});

	it.each([
		{ got: "nothing yet", run: {} },
		{ got: "its workspace", run: { workspaceId: "ws-s-1", startingCommandId: "c1" } },
	])("does not run a schedule changed since, having got $got", async ({ run }) => {
		const f = restarted(run);
		f.updatedAt = BigInt(NOW - 60_000);
		await f.tick();
		await Promise.all(f.background);
		expect(f.rows.get(1n)).toMatchObject({
			outcome: RunOutcome.NOT_STARTED,
			reason: "schedule nightly-1 was changed while starting",
		});
		expect(f.placed).toBe(0);
		expect(f.sent).toEqual([]);
	});

	it("is given up once its queue limit has passed", async () => {
		const at = BigInt(NOW - 15 * 60_000);
		const f = restarted({ startedAt: at, workspaceId: "ws-s-1", startingCommandId: "c1" });
		await f.tick();
		expect(f.rows.get(1n)!.outcome).toBe(RunOutcome.NOT_STARTED);
		expect(f.sent).toEqual([]);
	});

	it("does not take another session's command for its own", async () => {
		const f = restarted({ workspaceId: "ws-s-1", startingCommandId: "c1" });
		f.commands.set("c1", "someone-else");
		await f.tick();
		await Promise.all(f.background);
		expect(f.rows.get(1n)).toMatchObject({ outcome: RunOutcome.NOT_STARTED, commandId: "" });
	});

	it("is cancelled when its worker had the command and lost it", () => {
		const f = restarted({ workspaceId: "ws-s-1", startingCommandId: "c1" }, {});
		ControllerContext.prototype.loseRuns.call(f.ctrl, ["c1"]);
		expect(f.rows.get(1n)!.outcome).toBe(RunOutcome.CANCELLED);
		expect(f.rows.get(2n)!.outcome).toBe(RunOutcome.RUNNING);
	});
});
