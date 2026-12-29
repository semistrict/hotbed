import type { ServiceImpl } from "@connectrpc/connect";
import { clone, create } from "@bufbuild/protobuf";
import {
	CreateWorkspaceRequestSchema,
	DaemonLogLevel,
	DeleteScheduleResponseSchema,
	ListSchedulesResponseSchema,
	PlacementSchema,
	RunCommandRequestSchema,
	RunOutcome,
	ScheduledCommandSchema,
	ScheduledRunSchema,
	ScheduleService,
	StopCommandRequestSchema,
	type RunCommandRequest,
	type ScheduledCommand,
	type ScheduledRun,
} from "../gen/hotbed/v1/hotbed_pb.ts";
import { getCaller } from "../connect-adapter.ts";
import { listedProject, repoById, sessionProject } from "../project-scope.ts";
import { type ControllerContext } from "../context.ts";
import { setupStepsReminder } from "../reminders.ts";
import { formatInTimeZone, parseCron } from "../cron.ts";
import { ErrorCode, codeOf, fromUnknownError, hotbedError } from "../errors.ts";
import { canonicalRemote } from "../gitops.ts";
import { checkCommandDescription, newCommandId } from "../ids.ts";
import { checkFilterCounts } from "../output-query.ts";
import { queueLimitMs } from "../queue-limit.ts";
import type { WorkspaceHelpers } from "./workspaces.ts";

const SLOT_GRACE_MS = 5 * 60_000;
const RUNS_LISTED = 10;
const RUNS_SHOWN = 50;
const MAX_SCHEDULE_NAME = 30;
const SCHEDULE_NAME_RE = /^[a-z][a-z0-9]*(-[a-z0-9]+)*$/;

/** The least memory a run may ask its VM's guest to see (the worker's minVMMemory). */
const MIN_VM_MEMORY_BYTES = 512n * 1024n * 1024n;

/**
 * Refuses a command that every worker would refuse whatever its node, rather
 * than let each of its schedule's runs fail to start. Whether a filter's
 * patterns compile is the client's to check (cliHooks.Pattern): there is no
 * RE2 here.
 */
function checkEveryRunCouldStart(cmd: RunCommandRequest): void {
	cmd.description = checkCommandDescription(cmd.description);
	const priority = cmd.limits?.priority ?? 0;
	if (priority < -100 || priority > 100) {
		throw hotbedError(ErrorCode.InvalidArgs, `priority ${priority} out of range [-100, 100]`);
	}
	if (cmd.vmCpus < 0) {
		throw hotbedError(ErrorCode.InvalidArgs, `--vm-cpus ${cmd.vmCpus} must not be negative`);
	}
	if (cmd.vmMemoryBytes !== 0n && cmd.vmMemoryBytes < MIN_VM_MEMORY_BYTES) {
		throw hotbedError(
			ErrorCode.InvalidArgs,
			`--vm-mem ${cmd.vmMemoryBytes} bytes: a VM takes at least 512M`,
		);
	}
	if (cmd.filter) {
		checkFilterCounts(cmd.filter);
		for (const flag of ["grep", "exclude"] as const) {
			if (cmd.filter[flag].includes("")) {
				throw hotbedError(
					ErrorCode.InvalidArgs,
					`--${flag} is empty: an empty pattern matches every line`,
				);
			}
		}
	}
}

export interface ScheduleRunner {
	tickSchedules(): Promise<void>;
	allSchedules(project: string): ScheduledCommand[];
}

export function createScheduleService(
	ctrl: ControllerContext,
	ws: WorkspaceHelpers,
): { impl: ServiceImpl<typeof ScheduleService>; runner: ScheduleRunner } {
	function planNext(sc: ScheduledCommand): void {
		sc.nextAt = undefined;
		if (sc.paused) return;
		const parsed = parseCron(sc.cron, ctrl.now());
		const next = parsed.next(ctrl.now());
		if (next !== null) sc.nextAt = BigInt(next);
	}

	function withRuns(sc: ScheduledCommand, limit: number): ScheduledCommand {
		sc.runs = ctrl.store.schedules.runs(sc.name, limit);
		return sc;
	}

	function allSchedules(project: string): ScheduledCommand[] {
		const all = ctrl.store.schedules.list(project);
		if (all.length === 0) return all;
		const runsMap = ctrl.store.schedules.recentRuns(project, RUNS_LISTED);
		for (const sc of all) {
			sc.runs = runsMap.get(sc.name) ?? [];
		}
		return all;
	}

	function runSession(baseName: string, agent: string, project: string): string {
		for (let n = 1; n <= 20; n++) {
			const id = n === 1 ? baseName : `${baseName}-${n}`;
			try {
				ctrl.store.sessions.start(id, agent, project, { id: "", url: "" }, ctrl.now());
				return id;
			} catch (err) {
				if (codeOf(err) !== ErrorCode.Conflict) throw err;
			}
		}
		throw hotbedError(ErrorCode.Conflict, `no free session name for ${baseName}`);
	}

	function cancelStartingRuns(schedule: string, scheduledOnly: boolean, why: string): void {
		for (const sr of ctrl.startingRuns.values()) {
			if (schedule && sr.schedule !== schedule) continue;
			if (scheduledOnly && !sr.scheduled) continue;
			if (!sr.stopWhy) sr.stopWhy = why;
			sr.abort.abort();
		}
	}

	async function notStarted(run: ScheduledRun, why: unknown): Promise<ScheduledRun> {
		const msg = fromUnknownError(why).message;
		const ended = BigInt(ctrl.now());
		run.outcome = RunOutcome.NOT_STARTED;
		run.reason = msg;
		run.endedAt = ended;
		const ok = ctrl.store.schedules.updateLiveRun(run);
		if (!ok) return ctrl.store.schedules.getRun(run.id);
		if (run.sessionId) {
			try {
				await ctrl.endSession(run.sessionId, "its scheduled run could not start");
			} catch (err) {
				ctrl.store.daemonLogs.log(
					DaemonLogLevel.ERROR,
					"end session of run that could not start",
					{ session: run.sessionId, err: String(err) },
					ctrl.now(),
				);
			}
		}
		return run;
	}

	function reserveRun(
		sc: ScheduledCommand,
		slot: bigint | undefined,
		timeZone: string,
	): { run: ScheduledRun; key?: string; abort?: AbortController } {
		const nowMs = ctrl.now();
		const atMs = slot !== undefined ? Number(slot) : nowMs;
		const run = create(ScheduledRunSchema, {
			schedule: sc.name,
			slotAt: slot,
			startedAt: BigInt(nowMs),
			outcome: RunOutcome.RUNNING,
		});
		let project;
		try {
			project = ctrl.store.projects.get(sc.project);
		} catch (err) {
			const he = fromUnknownError(err);
			run.outcome = RunOutcome.NOT_STARTED;
			run.reason = he.message;
			run.endedAt = BigInt(nowMs);
			return { run: ctrl.store.schedules.addRun(run) };
		}
		const sessName = `${sc.name}-${formatInTimeZone(atMs, timeZone, "session")}`;
		run.sessionId = runSession(sessName, `schedule:${sc.name}`, project.name);
		ctrl.store.schedules.addRun(run);
		return { run, ...trackStart(run) };
	}

	/** Marks run as being started by this controller, until finishStart ends. */
	function trackStart(run: ScheduledRun): { key: string; abort: AbortController } {
		const key = String(run.id);
		const abort = new AbortController();
		ctrl.startingRuns.set(key, {
			schedule: run.schedule,
			scheduled: run.slotAt !== undefined,
			stopWhy: "",
			abort,
		});
		return { key, abort };
	}

	/**
	 * Takes up again a start that a controller restart interrupted, or records
	 * why it no longer should be. The run keeps its row and its session, so it
	 * still holds off the schedule's other runs, and placement hands it the
	 * workspace it already got, if any.
	 */
	async function resumeStart(id: bigint): Promise<void> {
		// Read now: a tick that waited may find that a later one has already
		// taken this up, and seen it through.
		const run = ctrl.store.schedules.getRun(id);
		if (run.endedAt !== undefined || run.commandId || ctrl.startingRuns.has(String(id))) return;
		let sc: ScheduledCommand | undefined;
		try {
			sc = ctrl.store.schedules.get(run.schedule);
		} catch (err) {
			if (codeOf(err) !== ErrorCode.NotFound) throw err;
		}
		// One created since the run started is another schedule of that name.
		if (!sc || sc.createdAt > run.startedAt) {
			await notStarted(run, new Error(`schedule ${run.schedule} was deleted while starting`));
			return;
		}
		if (sc.paused && run.slotAt !== undefined) {
			await notStarted(run, new Error(`schedule ${sc.name} was paused while starting`));
			return;
		}
		// A command a worker is known to have is past starting: it only needs noting.
		if (!run.startingCommandId || !ownCommandExists(run)) {
			// Placement counts the same limit from the same time.
			if (ctrl.now() >= Number(run.startedAt) + queueLimitMs(sc.command?.limits)) {
				await notStarted(
					run,
					new Error(
						"the controller stopped while starting it, and was not back within its queue limit",
					),
				);
				return;
			}
			// The slot, and any workspace it got, were for the schedule as it was
			// then: what it says now runs at its own next slot.
			if (sc.updatedAt > run.startedAt) {
				await notStarted(run, new Error(`schedule ${sc.name} was changed while starting`));
				return;
			}
		}
		const { key, abort } = trackStart(run);
		ctrl.waitUntil(finishStart(sc, run, key, abort, true));
	}

	/**
	 * Records the workspace run's command goes to and the ID it will have,
	 * before it is sent. Only the first call for a run decides: a start taken
	 * up again gets what the interrupted one recorded. False: run has ended,
	 * or has its command.
	 */
	function reserveCommand(run: ScheduledRun, description: string): boolean {
		const stored = ctrl.store.schedules.getRun(run.id);
		if (stored.endedAt !== undefined || stored.commandId) return false;
		if (stored.startingCommandId) {
			run.workspaceId = stored.workspaceId;
			run.nodeId = stored.nodeId;
			run.startingCommandId = stored.startingCommandId;
			return true;
		}
		// Runs of one schedule share a slug and a short suffix tells them
		// apart: never take an earlier run's ID.
		do {
			run.startingCommandId = newCommandId(description);
		} while (commandSession(run.startingCommandId) !== undefined);
		return ctrl.store.schedules.updateLiveRun(run);
	}

	/** The session of command id, live or finished; undefined if none has that ID. */
	function commandSession(id: string): string | undefined {
		try {
			return ctrl.store.commands.lookup(id).session;
		} catch (err) {
			if (codeOf(err) === ErrorCode.NotFound) return undefined;
			throw err;
		}
	}

	/** Whether a worker is known to have, or have had, the command run is starting. */
	function ownCommandExists(run: ScheduledRun): boolean {
		return commandSession(run.startingCommandId) === run.sessionId;
	}

	/** Sends run's command unless a worker has it already: an earlier send's reply may be lost. */
	async function sendCommandOnce(run: ScheduledRun, req: RunCommandRequest): Promise<void> {
		if (ownCommandExists(run)) return;
		try {
			await ws.runCommandInternal(req);
		} catch (err) {
			// The worker refuses an ID it has, and runCommandInternal then
			// registers the command, once the worker confirms it.
			if (!ownCommandExists(run)) throw err;
		}
	}

	async function finishStart(
		sc: ScheduledCommand,
		run: ScheduledRun,
		key: string,
		abort: AbortController,
		resumed = false,
	): Promise<ScheduledRun> {
		const sr = ctrl.startingRuns.get(key);
		try {
			if (sr?.stopWhy) return await notStarted(run, new Error(sr.stopWhy));
			const cmdReq = clone(RunCommandRequestSchema, sc.command!);
			if (!cmdReq.description) cmdReq.description = sc.name;
			// One whose command may have been sent already goes on with that.
			if (!run.startingCommandId) {
				const w = await ws.createWhenFree(
					create(CreateWorkspaceRequestSchema, {
						sessionId: run.sessionId,
						repo: sc.repo,
						waitForCapacity: true,
						checkoutHead: true,
						placement: create(PlacementSchema, {
							node: sc.node,
							arch: sc.arch,
							bench: sc.command?.bench ?? false,
							memoryLowBytes: sc.command?.limits?.memoryLowBytes ?? 0n,
							memoryEstimateBytes: sc.command?.estimate?.memoryBytes ?? 0n,
							// Only a VM is sized.
							runtime: sc.command?.vmCpus || sc.command?.vmMemoryBytes ? "vm" : "",
							vmCpus: sc.command?.vmCpus ?? 0,
							vmMemoryBytes: sc.command?.vmMemoryBytes ?? 0n,
						}),
					}),
					{
						signal: abort.signal,
						// While every node is full the run waits here, with no command
						// yet whose own limit could count. Once placed, the command
						// queues on its node under that limit, as with hotbed run --wait.
						queue: {
							limitMs: queueLimitMs(sc.command?.limits),
							sinceMs: Number(run.startedAt),
						},
					},
				);
				run.workspaceId = w.id;
				run.nodeId = w.nodeId;
				cmdReq.placement = w.placement;
				if (sr?.stopWhy) return await notStarted(run, new Error(sr.stopWhy));
			}
			if (!reserveCommand(run, cmdReq.description)) {
				return ctrl.store.schedules.getRun(run.id);
			}
			const commandId = run.startingCommandId;
			cmdReq.workspaceId = run.workspaceId;
			cmdReq.id = commandId;
			cmdReq.attached = false;
			cmdReq.port = 0;
			cmdReq.repo = sc.repo;
			await sendCommandOnce(run, cmdReq);

			if (sr?.stopWhy) {
				try {
					await ws.stopCommandInternal(
						create(StopCommandRequestSchema, { id: commandId, internal: true, reason: sr.stopWhy }),
					);
				} catch {
					// best effort
				}
				return await notStarted(run, new Error(sr.stopWhy));
			}

			run.commandId = commandId;
			run.startingCommandId = "";
			const ok = ctrl.store.schedules.updateLiveRun(run);
			if (!ok) {
				try {
					await ws.stopCommandInternal(
						create(StopCommandRequestSchema, {
							id: commandId,
							internal: true,
							reason: "scheduled run ended concurrently",
						}),
					);
				} catch {
					// best effort
				}
				return ctrl.store.schedules.getRun(run.id);
			}
			return run;
		} catch (err) {
			// Workers reconnect after the controller does: a later tick tries
			// again, for as long as resumeStart allows.
			if (resumed && !sr?.stopWhy && codeOf(err) === ErrorCode.WorkerUnreachable) return run;
			return await notStarted(run, sr?.stopWhy ? new Error(sr.stopWhy) : err);
		} finally {
			ctrl.startingRuns.delete(key);
		}
	}

	async function tickSchedules(): Promise<void> {
		// 1. Take up again the starts whose DO was evicted mid-launch.
		const liveRuns = ctrl.store.schedules.allLiveRuns();
		let hasLiveWithCommand = false;
		for (const run of liveRuns) {
			if (!run.commandId && !ctrl.startingRuns.has(String(run.id))) {
				await resumeStart(run.id);
			} else if (run.commandId) {
				hasLiveWithCommand = true;
			}
		}
		// 2. Settle finished scheduled runs (CI runs are settled by tickCI next).
		// Skip the second allLiveRuns() query when no scheduled run has a live command.
		if (hasLiveWithCommand) {
			await ctrl.settleRuns({ skipCISettle: true });
		}

		// 3. Check due schedules.
		const nowMs = ctrl.now();
		const toLaunch: Array<{
			sc: ScheduledCommand;
			run: ScheduledRun;
			key: string;
			abort: AbortController;
		}> = [];
		for (const sc of ctrl.store.schedules.listDue(nowMs)) {
			if (sc.paused || sc.nextAt === undefined) continue;
			const first = Number(sc.nextAt);
			if (nowMs < first) continue;
			let parsed;
			try {
				parsed = parseCron(sc.cron, nowMs);
			} catch {
				continue;
			}
			const slots: number[] = [first];
			let t = parsed.next(first);
			while (t !== null && t <= nowMs) {
				slots.push(t);
				t = parsed.next(t);
			}
			const latest = slots[slots.length - 1];
			let missed = slots.slice(0, -1);
			if (nowMs - latest > SLOT_GRACE_MS) missed = slots;

			const next = parsed.next(nowMs);
			ctrl.store.schedules.setNextAt(sc.name, next !== null ? BigInt(next) : undefined);

			if (missed.length > 0) {
				const ended = BigInt(nowMs);
				const plural = missed.length === 1 ? "slot" : "slots";
				ctrl.store.schedules.addRun(
					create(ScheduledRunSchema, {
						schedule: sc.name,
						slotAt: BigInt(missed[missed.length - 1]),
						startedAt: ended,
						endedAt: ended,
						outcome: RunOutcome.MISSED,
						reason: `the controller was down: missed ${missed.length} ${plural} since ${formatInTimeZone(missed[0], parsed.timeZone, "hm")}`,
					}),
				);
			}
			if (missed.length < slots.length) {
				const prev = ctrl.store.schedules.liveRun(sc.name);
				if (prev) {
					const how =
						prev.slotAt !== undefined
							? `due at ${formatInTimeZone(Number(prev.slotAt), parsed.timeZone, "hm")}`
							: `started at ${formatInTimeZone(Number(prev.startedAt), parsed.timeZone, "hm")}`;
					const nowBig = BigInt(nowMs);
					ctrl.store.schedules.addRun(
						create(ScheduledRunSchema, {
							schedule: sc.name,
							slotAt: BigInt(latest),
							startedAt: nowBig,
							endedAt: nowBig,
							outcome: RunOutcome.SKIPPED,
							reason: `the run ${how} (${prev.sessionId}) was still in progress`,
						}),
					);
				} else {
					const res = reserveRun(sc, BigInt(latest), parsed.timeZone);
					if (res.key && res.abort) {
						toLaunch.push({ sc, run: res.run, key: res.key, abort: res.abort });
					}
				}
			}
		}

		// Launch in waitUntil so workspace creation / capacity waits cannot block
		// ControllerDO.runMaintenance() (or trip its 45s step timeout); ctrl.startingRuns
		// already tracks each in-flight launch across subsequent alarms.
		for (const p of toLaunch) {
			ctrl.waitUntil(finishStart(p.sc, p.run, p.key, p.abort));
		}
	}

	const impl: ServiceImpl<typeof ScheduleService> = {
		putSchedule(req, ctx) {
			if (!req.schedule) {
				throw hotbedError(ErrorCode.InvalidArgs, "no scheduled command");
			}
			const sc = clone(ScheduledCommandSchema, req.schedule);
			if (!SCHEDULE_NAME_RE.test(sc.name) || sc.name.length > MAX_SCHEDULE_NAME) {
				throw hotbedError(
					ErrorCode.InvalidArgs,
					`scheduled command name "${sc.name}" must be lowercase words joined by dashes, at most ${MAX_SCHEDULE_NAME} characters`,
				);
			}
			parseCron(sc.cron, ctrl.now());
			const repo = repoById(ctrl, sc.repo);
			const { project, changed } = sessionProject(
				ctrl,
				getCaller(ctx.values),
				sc.project,
				canonicalRemote(repo.url),
			);
			sc.project = project.name;
			if (!sc.command || sc.command.args.length === 0) {
				throw hotbedError(
					ErrorCode.InvalidArgs,
					`scheduled command ${sc.name} has no command`,
				).withSuggestion("hotbed schedule add NAME REPO --cron '0 2 * * *' -- CMD...");
			}
			for (const kv of sc.command.env) {
				const eq = kv.indexOf("=");
				if (eq <= 0) {
					throw hotbedError(ErrorCode.InvalidArgs, `env "${kv}" is not KEY=VALUE`);
				}
			}
			checkEveryRunCouldStart(sc.command);
			sc.command.workspaceId = "";
			sc.command.id = "";
			sc.command.attached = false;
			sc.command.port = 0;
			if (sc.command.estimate) {
				if (sc.command.estimate.memoryBytes < 0n) {
					throw hotbedError(ErrorCode.InvalidArgs, "--mem must not be negative");
				}
				if (sc.command.estimate.memoryBytes > 0n && !sc.command.estimate.source) {
					sc.command.estimate.source = "given";
				}
			}

			const nowBig = BigInt(ctrl.now());
			sc.createdAt = nowBig;
			sc.updatedAt = nowBig;
			sc.runs = [];
			sc.reminder = undefined;
			try {
				const old = ctrl.store.schedules.get(sc.name);
				sc.createdAt = old.createdAt;
			} catch {
				// new schedule
			}
			planNext(sc);
			ctrl.store.schedules.put(sc);
			if (sc.paused) {
				cancelStartingRuns(sc.name, true, `schedule ${sc.name} was paused while starting`);
			}
			const out = withRuns(sc, RUNS_LISTED);
			const reminders: string[] = [];
			if (changed) reminders.push(setupStepsReminder(project));
			if (sc.node) {
				reminders.push(
					`warning: pinning schedule ${sc.name} to --node ${sc.node} is discouraged (runs cannot fail over if ${sc.node} is offline or busy); prefer requirements (--arch, --bench, --vm-cpus, --vm-mem) unless you specifically need that host`,
				);
			}
			if (reminders.length > 0) out.reminder = reminders.join("\n");
			return out;
		},

		listSchedules(req) {
			const project = listedProject(ctrl, req);
			return create(ListSchedulesResponseSchema, { schedules: allSchedules(project) });
		},

		getSchedule(req) {
			return withRuns(ctrl.store.schedules.get(req.name), RUNS_SHOWN);
		},

		deleteSchedule(req) {
			if (!ctrl.store.schedules.delete(req.name)) {
				throw hotbedError(ErrorCode.NotFound, `no scheduled command ${req.name}`).withSuggestion(
					"hotbed schedule ls",
				);
			}
			cancelStartingRuns(req.name, false, `schedule ${req.name} was deleted while starting`);
			return create(DeleteScheduleResponseSchema);
		},

		async runSchedule(req) {
			const sc = ctrl.store.schedules.get(req.name);
			await ctrl.settleRuns();
			const prev = ctrl.store.schedules.liveRun(sc.name);
			if (prev) {
				throw hotbedError(
					ErrorCode.Conflict,
					`a run of ${sc.name} is in progress, in session ${prev.sessionId}`,
				).withSuggestion(
					`hotbed poll -s ${prev.sessionId} until it ends, or hotbed session end -s ${prev.sessionId} to stop it`,
				);
			}
			const parsed = parseCron(sc.cron, ctrl.now());
			const res = reserveRun(sc, undefined, parsed.timeZone);
			if (!res.key || !res.abort) return res.run;
			// Start placement and command launch in waitUntil so RunSchedule answers
			// as soon as the run and its session are recorded, rather than holding the
			// caller's HTTP request open across potentially hour-long capacity waits
			// (#19742).
			const out = clone(ScheduledRunSchema, res.run);
			ctrl.waitUntil(finishStart(sc, res.run, res.key, res.abort));
			return out;
		},

		pauseSchedule(req) {
			const sc = ctrl.store.schedules.get(req.name);
			sc.paused = req.paused;
			sc.updatedAt = BigInt(ctrl.now());
			planNext(sc);
			ctrl.store.schedules.put(sc);
			if (sc.paused) {
				cancelStartingRuns(sc.name, true, `schedule ${sc.name} was paused while starting`);
			}
			return withRuns(sc, RUNS_LISTED);
		},
	};

	return {
		impl,
		runner: { tickSchedules, allSchedules },
	};
}
