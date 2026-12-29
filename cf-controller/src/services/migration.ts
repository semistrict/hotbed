import { create } from "@bufbuild/protobuf";
import {
	DaemonLogLevel,
	DrainNodeResponseSchema,
	MigratedWorkspaceSchema,
	WorkspaceState,
	type Command,
	type DrainNodeResponse,
	type MigratedWorkspace,
} from "../gen/hotbed/v1/hotbed_pb.ts";
import type { ControllerContext } from "../context.ts";
import { ErrorCode, fromUnknownError, hotbedError, type HotbedError } from "../errors.ts";
import { chooseMigrationTarget, nodeTemplateFingerprint, type NodeRow } from "../placement.ts";
import { isCommandLive } from "../wakeups.ts";
import {
	hasPendingMigration,
	hasPendingMigrations,
	pendingMigrations,
} from "./pending-migrations.ts";
import { WorkspaceMove, type UpkeepLimits } from "./workspace-move.ts";

/** Per-RPC timeout during background migration reconciliation (kept well below MAINTENANCE_STEP_TIMEOUT_MS = 45s). */
export const RECONCILE_RPC_TIMEOUT_MS = 10_000;
/** Overall budget for one reconcilePendingMigrations pass so hung workers never trip the 45s maintenance step timeout. */
export const RECONCILE_STEP_BUDGET_MS = 30_000;

/** Whether a move is pending that nothing in memory is about to end. */
export function hasOrphanedPendingMigrations(ctrl: ControllerContext): boolean {
	if (!hasPendingMigrations(ctrl.store.meta)) return false;
	for (const id of Object.keys(pendingMigrations(ctrl.store.meta))) {
		if (!ctrl.activeMigrations.has(id)) return true;
	}
	return false;
}

/**
 * Whether a pending move's source can be asked to go on with it now. One that
 * cannot is seen to as nodes send heartbeats.
 */
export function hasReachablePendingMigrations(ctrl: ControllerContext): boolean {
	return Object.values(pendingMigrations(ctrl.store.meta)).some((rec) =>
		ctrl.tunnel.isConnected(rec.sourceId),
	);
}

export interface MigrateWorkspaceOptions {
	targetNode?: string;
	/**
	 * When true (used by automatic placement mobility), refuse and abort cleanly
	 * if the workspace has any live command or live VM instead of live-migrating
	 * a running workload.
	 */
	coldOnly?: boolean;
	/** Optional cap on pre-copy duration before aborting cleanly back to source. */
	preCopyTimeoutMs?: number;
	signal?: AbortSignal;
}

export interface DrainNodeOptions {
	to?: string;
	reason?: string;
	noCordon?: boolean;
	signal?: AbortSignal;
}

/** Runs `run`, which moves workspace `id`, or ends its last move, as the only one to. */
async function whileMoving<T>(
	ctrl: ControllerContext,
	id: string,
	run: () => Promise<T>,
): Promise<T> {
	ctrl.activeMigrations.add(id);
	let over!: () => void;
	ctrl.activeMigrationPromises.set(id, new Promise<void>((resolve) => (over = resolve)));
	try {
		return await run();
	} finally {
		ctrl.activeMigrations.delete(id);
		ctrl.activeMigrationPromises.delete(id);
		over();
	}
}

/**
 * Moves a workspace, and what runs in it, from the worker that has it to a
 * compatible one:
 *   1. The source starts nothing new in it (PrepareWorkspaceMigration).
 *   2. A target is chosen, by what the workspace is found to need.
 *   3. The target copies most of its disk and memory while it runs on.
 *   4. The source suspends it, and the target copies the rest, takes it over
 *      and has it go on. Requests for it wait meanwhile.
 *   5. It is the target's here, and the source removes what it still has.
 *
 * If a step before 5 fails, WorkspaceMove.settle has it go on where it can.
 */
export async function migrateWorkspace(
	ctrl: ControllerContext,
	workspaceIdRaw: string,
	opts: MigrateWorkspaceOptions = {},
): Promise<MigratedWorkspace> {
	const workspaceId = workspaceIdRaw.trim();
	if (!workspaceId) {
		throw hotbedError(ErrorCode.InvalidArgs, "workspace ID is required");
	}
	const refuseIfMoving = () => {
		if (ctrl.activeMigrations.has(workspaceId)) {
			throw hotbedError(ErrorCode.Conflict, `workspace ${workspaceId} is already being migrated`);
		}
	};
	refuseIfMoving();
	const last = pendingMigrations(ctrl.store.meta)[workspaceId];
	if (last) {
		await reconcilePendingMigration(ctrl, workspaceId);
		refuseIfMoving();
		if (hasPendingMigration(ctrl.store.meta, workspaceId)) {
			throw hotbedError(
				ErrorCode.Conflict,
				`the last move of workspace ${workspaceId}, from ${last.sourceHost}, is not over yet`,
				{ retryable: true, suggestion: `see that ${last.sourceHost} is online (hotbed nodes)` },
			);
		}
	}
	return whileMoving(ctrl, workspaceId, () => migrate(ctrl, workspaceId, opts));
}

async function migrate(
	ctrl: ControllerContext,
	workspaceId: string,
	opts: MigrateWorkspaceOptions,
): Promise<MigratedWorkspace> {
	const startedAt = Date.now();
	const coldOnly = Boolean(opts.coldOnly);
	const wsRow = ctrl.store.workspaces.get(workspaceId);
	if (wsRow.released) {
		throw hotbedError(ErrorCode.Conflict, `workspace ${workspaceId} has already been released`);
	}
	const sourceId = wsRow.node;
	const views = ctrl.readonlyViews();
	const sourceView = views.find((v) => v.node.id === sourceId);
	if (!sourceView) {
		throw hotbedError(
			ErrorCode.NotFound,
			`source node ${sourceId} for workspace ${workspaceId} no longer exists`,
		);
	}
	const sourceHost = sourceView.node.hostname || sourceId;
	if (!sourceView.online || !sourceView.hb || !ctrl.tunnel.isConnected(sourceId)) {
		throw hotbedError(
			ErrorCode.WorkerUnreachable,
			`${sourceHost} is offline; cannot migrate workspace ${workspaceId}`,
			{ retryable: true },
		);
	}
	const wsProto = sourceView.workspaces.find((w) => w.id === workspaceId);
	if (wsProto?.state === WorkspaceState.PREPARING) {
		throw hotbedError(
			ErrorCode.Conflict,
			`workspace ${workspaceId} is still preparing on ${sourceHost}`,
			{ retryable: true, suggestion: "retry once workspace preparation finishes" },
		);
	}

	const becameBusy = (when: string) =>
		hotbedError(
			ErrorCode.Conflict,
			`workspace ${workspaceId} became busy on ${sourceHost} ${when} automatic migration`,
			{ retryable: true },
		);
	const sourceRes = sourceView.hb.resources;
	const sourceCaps = sourceRes?.capabilities ?? [];
	const commands = sourceView.commands.filter((c) => c.workspaceId === workspaceId);
	const hasRunningCmd = commands.some((c) => isCommandLive(c.state));
	if (
		coldOnly &&
		(hasRunningCmd || ctrl.isWorkspaceBusyInController?.(workspaceId, sourceView, ctrl.now()))
	) {
		throw becameBusy("before");
	}
	const runtime = wsProto?.runtime || "vm";
	const live = hasRunningCmd && runtime === "vm";
	if (!sourceCaps.includes(live ? "move-running" : "move")) {
		throw hotbedError(
			ErrorCode.PlatformNotSupported,
			`${sourceHost}'s worker does not support workspace migration yet (upgrade worker)`,
			{
				suggestion: "wait for the worker to auto-upgrade to the controller's build (hotbed nodes)",
			},
		);
	}

	// Asked here first, so that nothing is done to the workspace if no node can
	// have it.
	const wanted = {
		sourceNodeId: sourceId,
		runtime,
		arch: sourceRes?.arch ?? "",
		os: sourceRes?.os ?? "",
		cpuVendor: sourceRes?.cpuVendor ?? "",
		cpuFingerprint: sourceRes?.cpuFingerprint ?? "",
		targetNode: (opts.targetNode ?? "").trim(),
		requiredCapabilities: capabilitiesCommandsNeed(commands, sourceCaps),
	};
	chooseMigrationTarget(views, {
		...wanted,
		cpuTemplateFingerprint: nodeTemplateFingerprint(sourceRes),
		live,
	});

	const move = new WorkspaceMove(
		ctrl,
		{
			workspaceId,
			sourceId,
			sourceHost,
			targetId: "",
			targetHost: "",
			phase: "moving",
			sessionId: wsRow.session,
			startedAt: ctrl.now(),
		},
		opts.signal,
	);
	move.sourcePeerAddr();
	const prep = await move.prepare(coldOnly);
	try {
		if (coldOnly && (prep.hasLiveVm || prep.liveCommands > 0)) throw becameBusy("before");
		const { node } = chooseMigrationTarget(ctrl.readonlyViews(), {
			...wanted,
			cpuVendor: prep.cpuVendor || wanted.cpuVendor,
			cpuFingerprint: prep.cpuFingerprint || wanted.cpuFingerprint,
			live: prep.hasLiveVm,
			residentBytes: prep.residentMemoryBytes,
			diskBytes: prep.diskBytes,
		});
		move.to({ id: node.id, host: node.hostname || node.id });
	} catch (err) {
		await move.settle();
		throw err;
	}

	const { targetId, targetHost } = move.rec;
	const imported = await move.complete({
		live: prep.hasLiveVm,
		coldOnly,
		preCopyTimeoutMs: opts.preCopyTimeoutMs,
		check(payload) {
			if (coldOnly && (payload.commands.length > 0 || payload.vm !== undefined)) {
				throw becameBusy("during");
			}
			// What its commands need is final now: one may have been queued since
			// the target was chosen.
			const targetCaps = ctrl.store.fleet.tryGetActive(targetId)?.hb?.resources?.capabilities ?? [];
			for (const cap of capabilitiesCommandsNeed(
				payload.commands.flatMap((mc) => (mc.command ? [mc.command] : [])),
				sourceCaps,
			)) {
				if (!targetCaps.includes(cap)) {
					throw hotbedError(
						ErrorCode.PlatformNotSupported,
						`${targetHost} does not support ${cap}, which workspace ${workspaceId}'s commands need, yet (worker upgrade pending): migration aborted, the workspace stays on ${sourceHost}`,
						{
							suggestion:
								"wait for the worker to auto-upgrade to the controller's build (hotbed nodes), or name another --target-node",
						},
					);
				}
			}
		},
	});
	const finalized = await move.finalize();
	if (imported.resumeError) {
		throw await moveBack(ctrl, move, imported.resumeError, finalized);
	}

	const cmdsCount = imported.commands.length;
	const ev = {
		at: ctrl.now(),
		kind: "migrate",
		text: `workspace ${workspaceId} ${prep.hasLiveVm ? "live-migrated" : "migrated"} ${sourceHost} -> ${targetHost}${cmdsCount > 0 ? ` (${cmdsCount} command${cmdsCount === 1 ? "" : "s"})` : ""}`,
		refType: "workspace",
		refId: workspaceId,
	};
	await Promise.allSettled([
		ctrl.workers.appendEvents(sourceId, sourceHost, [ev]),
		ctrl.workers.appendEvents(targetId, targetHost, [ev]),
	]);
	return create(MigratedWorkspaceSchema, {
		workspaceId,
		sessionId: wsRow.session,
		sourceNode: sourceHost,
		targetNode: targetHost,
		live: prep.hasLiveVm,
		pauseMillis: BigInt(prep.hasLiveVm ? move.pauseMillis : 0),
		durationMillis: BigInt(Math.max(0, Date.now() - startedAt)),
		commandsMoved: cmdsCount,
	});
}

/**
 * Takes a workspace that `move` took to its target, where its VM cannot go on
 * (`why`), back to the source, where it ran. If it cannot go on there either,
 * the node that has it goes on without what ran in it. Returns what to say of it.
 */
async function moveBack(
	ctrl: ControllerContext,
	move: WorkspaceMove,
	why: string,
	finalized: boolean,
): Promise<HotbedError> {
	const { workspaceId, sourceId, sourceHost, targetId, targetHost, sessionId } = move.rec;
	const failed = (then: string) =>
		hotbedError(
			ErrorCode.Internal,
			`the VM of workspace ${workspaceId} could not go on on ${targetHost} (${why}): ${then}`,
		);
	const lost = (host: string, err: string) =>
		failed(
			`nor could it back on ${sourceHost} (${err}). The workspace is on ${host} with its files, and what ran in it is lost`,
		);
	// The source takes no workspace that it still has a move of. The target
	// gives the VM up by itself after a while (reapStaleMigrations).
	if (!finalized) return lost(targetHost, "it has yet to end the move");
	const back = new WorkspaceMove(ctrl, {
		workspaceId,
		sourceId: targetId,
		sourceHost: targetHost,
		targetId: sourceId,
		targetHost: sourceHost,
		phase: "moving",
		sessionId,
		startedAt: ctrl.now(),
	});
	try {
		await back.prepare(false);
		// It stands still already, so one copy ahead has all of it.
		const { resumeError } = await back.complete({ live: false });
		await back.finalize();
		if (!resumeError) return failed(`it moved back, and goes on on ${sourceHost}`);
		await move.settle();
		return lost(sourceHost, resumeError);
	} catch (err) {
		return lost(targetHost, fromUnknownError(err).message);
	}
}

/**
 * Cordons nodeRow so no new work is placed on it, then migrates every live
 * workspace off it. Leaves the node cordoned unless opts.noCordon is true and
 * all migrations succeeded.
 */
export async function drainNode(
	ctrl: ControllerContext,
	nodeRow: NodeRow,
	opts: DrainNodeOptions = {},
): Promise<DrainNodeResponse> {
	const nodeId = nodeRow.node.id;
	const host = nodeRow.node.hostname || nodeId;
	const reason = (opts.reason ?? "").trim() || "draining";

	ctrl.store.fleet.setDraining(nodeId, true, reason);
	ctrl.nodeChanges.wake(host);
	ctrl.capacityChanges.wake("*");

	const liveWorkspaces = ctrl.store.workspaces.liveOnNode(nodeId);
	const results: MigratedWorkspace[] = [];
	let migratedCount = 0;
	let failedCount = 0;

	for (const ws of liveWorkspaces) {
		try {
			const moved = await migrateWorkspace(ctrl, ws.id, {
				targetNode: opts.to,
				signal: opts.signal,
			});
			migratedCount++;
			results.push(moved);
		} catch (err) {
			failedCount++;
			results.push(
				create(MigratedWorkspaceSchema, {
					workspaceId: ws.id,
					sessionId: ws.session,
					sourceNode: host,
					error: fromUnknownError(err).message,
				}),
			);
		}
	}

	let draining = true;
	if (opts.noCordon && failedCount === 0) {
		ctrl.store.fleet.setDraining(nodeId, false, "");
		draining = false;
		ctrl.nodeChanges.wake(host);
		ctrl.capacityChanges.wake("*");
	}

	return create(DrainNodeResponseSchema, {
		node: host,
		draining,
		migratedCount,
		failedCount,
		workspaces: results,
	});
}

/**
 * The worker capabilities beyond moving a workspace that `commands` need of the
 * node they move to, from one with `sourceCaps`: "output-filter" for one run
 * with a filter, which an older worker would drop, showing all of its output;
 * "output-keep" for any that runs, or is to run, where hotbed-keep is: its
 * script may yet use it, which an older worker would refuse, and what the log
 * has already an older worker would drop.
 */
export function capabilitiesCommandsNeed(
	commands: Command[],
	sourceCaps: readonly string[],
): string[] {
	const live = commands.filter((c) => isCommandLive(c.state));
	const need: string[] = [];
	if (live.some((c) => c.filter !== undefined)) need.push("output-filter");
	if (live.length > 0 && sourceCaps.includes("output-keep")) need.push("output-keep");
	return need;
}

/**
 * Ends the last move of a workspace, which a ControllerDO reset or a worker out
 * of reach cut short, if it can be yet: the workspace goes on on its source, or
 * on its target if that has some of it already (WorkspaceMove.settle).
 */
export async function reconcilePendingMigration(
	ctrl: ControllerContext,
	workspaceId: string,
	limits: UpkeepLimits = {},
): Promise<void> {
	if (ctrl.activeMigrations.has(workspaceId)) {
		await ctrl.activeMigrationPromises.get(workspaceId);
		return;
	}
	const rec = pendingMigrations(ctrl.store.meta)[workspaceId];
	if (!rec) return;
	await whileMoving(ctrl, workspaceId, () =>
		reconcile(ctrl, new WorkspaceMove(ctrl, rec), {
			timeoutMs: RECONCILE_RPC_TIMEOUT_MS,
			...limits,
		}),
	);
}

async function reconcile(
	ctrl: ControllerContext,
	move: WorkspaceMove,
	limits: UpkeepLimits,
): Promise<void> {
	const sourceGone = !ctrl.store.fleet.tryGetActive(move.source.id);
	const forget = () => {
		move.log(DaemonLogLevel.WARN, "forgot a workspace migration whose source node is retired");
		move.over();
	};
	if (move.rec.phase === "finalizing") {
		if (sourceGone) forget();
		else await move.finalize(limits);
		return;
	}
	const endCutover = ctrl.beginMigrationCutover(move.rec.workspaceId);
	let at;
	try {
		at = await move.settle(limits);
		if (typeof at !== "string") move.commit(at);
	} finally {
		endCutover();
	}
	if (at === "stays") {
		move.log(DaemonLogLevel.INFO, "recovered interrupted workspace migration: it stays on source");
		return;
	}
	if (at === "unknown") {
		if (sourceGone) forget();
		return;
	}
	move.log(DaemonLogLevel.INFO, "recovered interrupted workspace migration onto target");
	const finalized = await move.finalize(limits);
	if (at.resumeError) {
		const err = await moveBack(ctrl, move, at.resumeError, finalized);
		move.log(DaemonLogLevel.WARN, err.message);
	}
}

/** Reconciles every orphaned pending migration left behind by a ControllerDO reset or disconnect. */
export async function reconcilePendingMigrations(
	ctrl: ControllerContext,
	opts?: { rpcTimeoutMs?: number; budgetMs?: number },
): Promise<void> {
	if (!hasPendingMigrations(ctrl.store.meta)) return;
	// Never block maintenance or heartbeats awaiting a normal in-flight migration.
	const eligible = Object.keys(pendingMigrations(ctrl.store.meta)).filter(
		(id) => !ctrl.activeMigrations.has(id),
	);
	if (eligible.length === 0) return;

	const budgetMs = opts?.budgetMs ?? RECONCILE_STEP_BUDGET_MS;
	const rpcTimeoutMs = Math.min(opts?.rpcTimeoutMs ?? RECONCILE_RPC_TIMEOUT_MS, budgetMs);
	const ac = new AbortController();
	let timer!: ReturnType<typeof setTimeout>;
	const spent = new Promise<void>((resolve) => {
		timer = setTimeout(() => {
			ac.abort(new Error(`reconcilePendingMigrations budget (${budgetMs}ms) exceeded`));
			// What this ends still notes that it did.
			setTimeout(resolve, 0);
		}, budgetMs);
	});
	try {
		// A move that can only go forward may take longer than the budget has:
		// it goes on by itself then.
		const all = Promise.allSettled(
			eligible.map((id) =>
				reconcilePendingMigration(ctrl, id, { timeoutMs: rpcTimeoutMs, signal: ac.signal }),
			),
		);
		ctrl.waitUntil(all);
		await Promise.race([all, spent]);
	} finally {
		clearTimeout(timer);
	}
}
