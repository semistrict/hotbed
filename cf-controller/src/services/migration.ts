import { create } from "@bufbuild/protobuf";
import {
	AbortWorkspaceMigrationRequestSchema,
	AbortWorkspaceMigrationResponseSchema,
	DaemonLogLevel,
	DrainNodeResponseSchema,
	FinalizeWorkspaceMigrationRequestSchema,
	FinalizeWorkspaceMigrationResponseSchema,
	FreezeWorkspaceMigrationRequestSchema,
	FreezeWorkspaceMigrationResponseSchema,
	GetWorkspaceRequestSchema,
	ImportWorkspaceMigrationRequestSchema,
	ImportWorkspaceMigrationResponseSchema,
	ListCommandsRequestSchema,
	ListCommandsResponseSchema,
	MigratedWorkspaceSchema,
	PrepareWorkspaceMigrationRequestSchema,
	PrepareWorkspaceMigrationResponseSchema,
	ReadKeptLogRequestSchema,
	ReadKeptLogResponseSchema,
	WorkspaceSchema,
	WorkspaceState,
	WriteKeptLogRequestSchema,
	WriteKeptLogResponseSchema,
	type Command,
	type DrainNodeResponse,
	type MigratedWorkspace,
	type Workspace,
} from "../gen/hotbed/v1/hotbed_pb.ts";
import { WORKER_RPC_TIMEOUT_MS, type ControllerContext } from "../context.ts";
import { codeOf, ErrorCode, fromUnknownError, hotbedError } from "../errors.ts";
import { chooseMigrationTarget, nodeTemplateFingerprint, type NodeRow } from "../placement.ts";
import type { MetaStore } from "../store/meta.ts";
import { isCommandLive } from "../wakeups.ts";

const MIGRATION_PREPARE_TIMEOUT_MS = 5 * 60_000;
const MIGRATION_FREEZE_TIMEOUT_MS = 2 * 60_000;
const MIGRATION_IMPORT_TIMEOUT_MS = 2 * 60_000;

export const PENDING_MIGRATIONS_META_KEY = "pending_migrations";
/** Wait briefly before aborting source if target says NotFound in phase="importing", so an in-flight import isn't raced. */
const PENDING_IMPORT_ABORT_GRACE_MS = 10_000;
/** Stop retrying an unrecoverable pending migration after 15 minutes so a permanently dead node never leaks alarms. */
const PENDING_MIGRATION_EXPIRE_MS = 15 * 60_000;
/** Per-RPC timeout during background migration reconciliation (kept well below MAINTENANCE_STEP_TIMEOUT_MS = 45s). */
export const RECONCILE_RPC_TIMEOUT_MS = 10_000;
/** Overall budget for one reconcilePendingMigrations pass so hung workers never trip the 45s maintenance step timeout. */
export const RECONCILE_STEP_BUDGET_MS = 30_000;

export type PendingMigrationPhase = "preparing" | "freezing" | "importing" | "finalizing";

export interface PendingMigrationRecord {
	workspaceId: string;
	sourceId: string;
	sourceHost: string;
	targetId: string;
	targetHost: string;
	phase: PendingMigrationPhase;
	sessionId: string;
	startedAt: number;
	phaseAt: number;
}

function readPendingMigrationMap(meta: MetaStore): Record<string, PendingMigrationRecord> {
	const raw = meta.get(PENDING_MIGRATIONS_META_KEY);
	if (!raw) return {};
	try {
		const parsed = JSON.parse(raw) as unknown;
		if (!parsed || typeof parsed !== "object" || Array.isArray(parsed)) return {};
		return parsed as Record<string, PendingMigrationRecord>;
	} catch {
		return {};
	}
}

function writePendingMigrationMap(
	meta: MetaStore,
	map: Record<string, PendingMigrationRecord>,
): void {
	if (Object.keys(map).length === 0) {
		meta.delete(PENDING_MIGRATIONS_META_KEY);
	} else {
		meta.set(PENDING_MIGRATIONS_META_KEY, JSON.stringify(map));
	}
}

export function hasPendingMigrations(meta: MetaStore): boolean {
	return meta.get(PENDING_MIGRATIONS_META_KEY) !== null;
}

export function hasPendingMigration(meta: MetaStore, workspaceId: string): boolean {
	if (!hasPendingMigrations(meta)) return false;
	return Boolean(readPendingMigrationMap(meta)[workspaceId]);
}

/**
 * True when there is at least one persisted pending migration that is NOT
 * currently being driven by an active in-memory `migrateWorkspace` call.
 */
export function hasOrphanedPendingMigrations(ctrl: ControllerContext): boolean {
	if (!hasPendingMigrations(ctrl.store.meta)) return false;
	for (const id of Object.keys(readPendingMigrationMap(ctrl.store.meta))) {
		if (!ctrl.activeMigrations.has(id)) return true;
	}
	return false;
}

function savePendingMigration(meta: MetaStore, rec: PendingMigrationRecord): void {
	const map = readPendingMigrationMap(meta);
	map[rec.workspaceId] = rec;
	writePendingMigrationMap(meta, map);
}

function clearPendingMigration(meta: MetaStore, workspaceId: string): void {
	if (!hasPendingMigrations(meta)) return;
	const map = readPendingMigrationMap(meta);
	if (!(workspaceId in map)) return;
	delete map[workspaceId];
	writePendingMigrationMap(meta, map);
}

export interface MigrateWorkspaceOptions {
	targetNode?: string;
	/**
	 * When true (used by automatic placement mobility), refuse and abort cleanly
	 * if the workspace has any live command or live VM instead of live-migrating
	 * a running workload.
	 */
	coldOnly?: boolean;
	signal?: AbortSignal;
}

export interface DrainNodeOptions {
	to?: string;
	reason?: string;
	noCordon?: boolean;
	signal?: AbortSignal;
}

/**
 * Orchestrates live (or cold) migration of a single workspace from its current
 * worker to a compatible target worker:
 *   1. PrepareWorkspaceMigration on source (pre-copy / promote cells while VM runs)
 *   2. Choose target node with exact VM/memory/disk requirements
 *   3. Hold proxy/pipe cutover gate -> FreezeWorkspaceMigration on source
 *   4. ImportWorkspaceMigration on target with strictly higher fencing token
 *   5. Atomic SQLite ownership cutover (workspaces, commands, node_state)
 *   6. Release cutover gate & best-effort FinalizeWorkspaceMigration on source
 *
 * If any step before step 5 fails, AbortWorkspaceMigration resumes/reopens the
 * workspace cleanly on source so no running job or sandbox is lost.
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
	if (ctrl.activeMigrations.has(workspaceId)) {
		throw hotbedError(ErrorCode.Conflict, `workspace ${workspaceId} is already being migrated`);
	}
	// If an earlier migration was interrupted by a ControllerDO reset, finish
	// reconciling it before starting a new move.
	if (hasPendingMigration(ctrl.store.meta, workspaceId)) {
		await reconcilePendingMigration(ctrl, workspaceId);
		if (ctrl.activeMigrations.has(workspaceId)) {
			throw hotbedError(ErrorCode.Conflict, `workspace ${workspaceId} is already being migrated`);
		}
	}

	ctrl.activeMigrations.add(workspaceId);
	let resolveMigrationDone!: () => void;
	const migrationDone = new Promise<void>((resolve) => {
		resolveMigrationDone = resolve;
	});
	ctrl.activeMigrationPromises?.set(workspaceId, migrationDone);
	const startedAt = Date.now();
	try {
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

		// Fast-fail before promoting cells or pausing a live VM when the pinned
		// target (or every remaining node) is already incompatible (e.g. different
		// CPU fingerprint, architecture, OS, offline, or draining).
		const targetArg = (opts.targetNode ?? "").trim();
		const sourceCaps = sourceView.hb.resources?.capabilities ?? [];
		const requiredCapabilities = capabilitiesCommandsNeed(
			sourceView.commands.filter((c) => c.workspaceId === workspaceId),
			sourceCaps,
		);
		const hasRunningCmd = sourceView.commands.some(
			(c) => c.workspaceId === workspaceId && isCommandLive(c.state),
		);
		if (
			opts.coldOnly &&
			(hasRunningCmd || ctrl.isWorkspaceBusyInController?.(workspaceId, sourceView, ctrl.now()))
		) {
			throw hotbedError(
				ErrorCode.Conflict,
				`workspace ${workspaceId} became busy on ${sourceHost} before automatic migration`,
				{ retryable: true },
			);
		}
		const liveWanted = hasRunningCmd && (wsProto?.runtime || "vm") === "vm";
		const sourceSupports = liveWanted
			? sourceCaps.includes("live-migrate")
			: sourceCaps.includes("cold-migrate") || sourceCaps.includes("live-migrate");
		if (!sourceSupports) {
			throw hotbedError(
				ErrorCode.PlatformNotSupported,
				`${sourceHost}'s worker does not support workspace migration yet (upgrade worker)`,
				{
					suggestion:
						"wait for the worker to auto-upgrade to the controller's build (hotbed nodes)",
				},
			);
		}
		chooseMigrationTarget(views, {
			sourceNodeId: sourceId,
			runtime: wsProto?.runtime || "vm",
			arch: sourceView.hb.resources?.arch ?? "",
			os: sourceView.hb.resources?.os ?? "",
			cpuVendor: sourceView.hb.resources?.cpuVendor ?? "",
			cpuFingerprint: sourceView.hb.resources?.cpuFingerprint ?? "",
			cpuTemplateFingerprint: nodeTemplateFingerprint(sourceView.hb.resources),
			live: liveWanted,
			targetNode: targetArg,
			requiredCapabilities,
		});

		const journalStartedAt = ctrl.now();
		const recordPhase = (phase: PendingMigrationPhase, targetId = "", targetHost = ""): void => {
			savePendingMigration(ctrl.store.meta, {
				workspaceId,
				sourceId,
				sourceHost,
				targetId,
				targetHost,
				phase,
				sessionId: wsRow.session,
				startedAt: journalStartedAt,
				phaseAt: ctrl.now(),
			});
		};

		const sourceToken = ctrl.store.cladefs.nextFencingToken();
		recordPhase("preparing");
		let prep;
		try {
			prep = await ctrl.tunnel.callUnary(
				sourceId,
				sourceHost,
				"/hotbed.v1.WorkspaceService/PrepareWorkspaceMigration",
				PrepareWorkspaceMigrationRequestSchema,
				create(PrepareWorkspaceMigrationRequestSchema, {
					workspaceId,
					fencingToken: sourceToken,
					coldOnly: Boolean(opts.coldOnly),
				}),
				PrepareWorkspaceMigrationResponseSchema,
				MIGRATION_PREPARE_TIMEOUT_MS,
				opts.signal,
			);
		} catch (prepErr) {
			const c = codeOf(prepErr);
			if (
				c === ErrorCode.Conflict ||
				c === ErrorCode.NotFound ||
				c === ErrorCode.PlatformNotSupported ||
				c === ErrorCode.InvalidArgs
			) {
				clearPendingMigration(ctrl.store.meta, workspaceId);
			}
			throw prepErr;
		}

		const abortSource = async (reFence: boolean): Promise<boolean> => {
			const abortToken = reFence ? ctrl.store.cladefs.nextFencingToken() : 0n;
			try {
				await ctrl.tunnel.callUnary(
					sourceId,
					sourceHost,
					"/hotbed.v1.WorkspaceService/AbortWorkspaceMigration",
					AbortWorkspaceMigrationRequestSchema,
					create(AbortWorkspaceMigrationRequestSchema, {
						workspaceId,
						fencingToken: abortToken,
					}),
					AbortWorkspaceMigrationResponseSchema,
					WORKER_RPC_TIMEOUT_MS,
				);
				clearPendingMigration(ctrl.store.meta, workspaceId);
				return true;
			} catch (abortErr) {
				if (codeOf(abortErr) === ErrorCode.NotFound) {
					clearPendingMigration(ctrl.store.meta, workspaceId);
					return true;
				}
				ctrl.store.daemonLogs.log(
					DaemonLogLevel.WARN,
					"abort workspace migration on source failed",
					{
						workspace: workspaceId,
						source: sourceHost,
						err: fromUnknownError(abortErr).message,
					},
					ctrl.now(),
				);
				return false;
			}
		};

		if (opts.coldOnly && (prep.hasLiveVm || prep.liveCommands > 0)) {
			await abortSource(false);
			throw hotbedError(
				ErrorCode.Conflict,
				`workspace ${workspaceId} became busy on ${sourceHost} before automatic migration`,
				{ retryable: true },
			);
		}

		let targetView;
		try {
			targetView = chooseMigrationTarget(ctrl.readonlyViews(), {
				sourceNodeId: sourceId,
				runtime: wsProto?.runtime || "vm",
				arch: sourceView.hb.resources?.arch ?? "",
				os: sourceView.hb.resources?.os ?? "",
				cpuVendor: prep.cpuVendor || sourceView.hb.resources?.cpuVendor || "",
				cpuFingerprint: prep.cpuFingerprint || sourceView.hb.resources?.cpuFingerprint || "",
				live: prep.hasLiveVm,
				residentBytes: prep.residentMemoryBytes,
				diskBytes: prep.diskBytes,
				targetNode: targetArg,
				requiredCapabilities,
			});
		} catch (err) {
			await abortSource(false);
			throw err;
		}

		const targetId = targetView.node.id;
		const targetHost = targetView.node.hostname || targetId;
		const keptLogs = new KeptLogCopies(
			ctrl,
			{ id: sourceId, host: sourceHost },
			{ id: targetId, host: targetHost },
			opts.signal,
		);
		try {
			await keptLogs.copyAhead(
				(ctrl.readonlyViews().find((v) => v.node.id === sourceId)?.commands ?? [])
					.filter((c) => c.workspaceId === workspaceId && isCommandLive(c.state) && c.kept)
					.map((c) => c.id),
			);
		} catch (err) {
			await abortSource(false);
			throw err;
		}
		const endCutover = ctrl.beginMigrationCutover(workspaceId);
		let frozen = false;
		let pauseMillis = 0n;
		let imported;
		try {
			recordPhase("freezing", targetId, targetHost);
			const freezeStart = Date.now();
			const freezeRes = await ctrl.tunnel.callUnary(
				sourceId,
				sourceHost,
				"/hotbed.v1.WorkspaceService/FreezeWorkspaceMigration",
				FreezeWorkspaceMigrationRequestSchema,
				create(FreezeWorkspaceMigrationRequestSchema, {
					workspaceId,
					fencingToken: sourceToken,
					coldOnly: Boolean(opts.coldOnly),
				}),
				FreezeWorkspaceMigrationResponseSchema,
				MIGRATION_FREEZE_TIMEOUT_MS,
				opts.signal,
			);
			frozen = true;
			if (!freezeRes.payload) {
				throw hotbedError(
					ErrorCode.Internal,
					`${sourceHost} returned an empty migration payload for ${workspaceId}`,
				);
			}
			if (
				opts.coldOnly &&
				(freezeRes.payload.commands.length > 0 || freezeRes.payload.vm !== undefined)
			) {
				throw hotbedError(
					ErrorCode.Conflict,
					`workspace ${workspaceId} became busy on ${sourceHost} during automatic migration`,
					{ retryable: true },
				);
			}
			// What the frozen workspace's commands need, now final (one may
			// have been queued since the target was chosen): a target without
			// it aborts the migration, and the source resumes.
			const targetCaps = ctrl.store.fleet.tryGetActive(targetId)?.hb?.resources?.capabilities ?? [];
			for (const cap of capabilitiesCommandsNeed(
				freezeRes.payload.commands.flatMap((mc) => (mc.command ? [mc.command] : [])),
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
			for (const mc of freezeRes.payload.commands) {
				if (mc.command && mc.keptLogSize > 0n) {
					await keptLogs.finish(mc.command.id, mc.keptLogSize);
				}
			}
			const targetToken = ctrl.store.cladefs.nextFencingToken();
			// Persist "importing" BEFORE the irreversible target import RPC so a
			// ControllerDO reset mid-import knows to probe target and commit or
			// cleanly re-fence source instead of stranding the workspace (#19914).
			recordPhase("importing", targetId, targetHost);
			imported = await ctrl.tunnel.callUnary(
				targetId,
				targetHost,
				"/hotbed.v1.WorkspaceService/ImportWorkspaceMigration",
				ImportWorkspaceMigrationRequestSchema,
				create(ImportWorkspaceMigrationRequestSchema, {
					payload: freezeRes.payload,
					fencingToken: targetToken,
				}),
				ImportWorkspaceMigrationResponseSchema,
				MIGRATION_IMPORT_TIMEOUT_MS,
				opts.signal,
			);
			if (prep.hasLiveVm) {
				pauseMillis = BigInt(Math.max(0, Date.now() - freezeStart));
			}

			// Atomic ownership cutover in controller SQLite.
			const cutoverNow = ctrl.now();
			ctrl.store.nodeState.migrateWorkspaceState(
				workspaceId,
				sourceId,
				targetId,
				imported.workspace,
				imported.commands,
				cutoverNow,
			);
			recordPhase("finalizing", targetId, targetHost);
			ctrl.noteWorkspaceMigrated?.(workspaceId, cutoverNow);
			if (wsRow.session) {
				ctrl.store.sessions.touch(wsRow.session, cutoverNow);
			}
		} catch (err) {
			await abortSource(frozen);
			throw err;
		} finally {
			endCutover();
		}

		// Ownership has moved to target; clean up source best-effort (retried by
		// reconcilePendingMigrations if source is unreachable or DO resets).
		try {
			await ctrl.tunnel.callUnary(
				sourceId,
				sourceHost,
				"/hotbed.v1.WorkspaceService/FinalizeWorkspaceMigration",
				FinalizeWorkspaceMigrationRequestSchema,
				create(FinalizeWorkspaceMigrationRequestSchema, { workspaceId }),
				FinalizeWorkspaceMigrationResponseSchema,
				WORKER_RPC_TIMEOUT_MS,
			);
			clearPendingMigration(ctrl.store.meta, workspaceId);
		} catch (finErr) {
			if (codeOf(finErr) === ErrorCode.NotFound) {
				clearPendingMigration(ctrl.store.meta, workspaceId);
			} else {
				ctrl.store.daemonLogs.log(
					DaemonLogLevel.WARN,
					"finalize workspace migration on source failed",
					{
						workspace: workspaceId,
						source: sourceHost,
						target: targetHost,
						err: fromUnknownError(finErr).message,
					},
					ctrl.now(),
				);
			}
		}

		const nowMs = ctrl.now();
		const durationMillis = BigInt(Math.max(0, Date.now() - startedAt));
		const mode = prep.hasLiveVm ? "live-migrated" : "migrated";
		const cmdsCount = imported.commands.length;
		const text = `workspace ${workspaceId} ${mode} ${sourceHost} -> ${targetHost}${cmdsCount > 0 ? ` (${cmdsCount} command${cmdsCount === 1 ? "" : "s"})` : ""}`;
		const ev = {
			at: nowMs,
			kind: "migrate",
			text,
			refType: "workspace",
			refId: workspaceId,
		};
		await Promise.allSettled([
			ctrl.workers.appendEvents(sourceId, sourceHost, [ev]),
			ctrl.workers.appendEvents(targetId, targetHost, [ev]),
		]);

		ctrl.nodeChanges.wake(sourceHost);
		ctrl.nodeChanges.wake(targetHost);
		ctrl.capacityChanges.wake("*");

		return create(MigratedWorkspaceSchema, {
			workspaceId,
			sessionId: wsRow.session,
			sourceNode: sourceHost,
			targetNode: targetHost,
			live: prep.hasLiveVm,
			pauseMillis,
			durationMillis,
			commandsMoved: cmdsCount,
		});
	} finally {
		ctrl.activeMigrations.delete(workspaceId);
		ctrl.activeMigrationPromises?.delete(workspaceId);
		resolveMigrationDone();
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
 * The worker capabilities beyond live-migrate that `commands` need of the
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

/** How much of a kept log may be left to copy once its run is paused. */
const KEPT_LOG_LEFT_BYTES = 1n << 20n;
/** How often a log that grows as fast as it is copied is gone after before then. */
const KEPT_LOG_PASSES = 5;

/**
 * Copies the kept logs (KeptOutput) of the commands of a workspace that moves
 * from `source` to `target`: only the worker has all of one, so what is not
 * copied is lost. Most of each goes ahead, before the workspace is frozen, as
 * its disk and memory do, and what it got since after.
 */
export class KeptLogCopies {
	/** How much of each command's log `target` has. */
	private readonly copied = new Map<string, bigint>();

	constructor(
		private readonly ctrl: ControllerContext,
		private readonly source: { id: string; host: string },
		private readonly target: { id: string; host: string },
		private readonly signal: AbortSignal | undefined,
	) {}

	/** Copies what `commandIds`' logs have, until little is left of them. */
	async copyAhead(commandIds: string[]): Promise<void> {
		for (const id of commandIds) {
			for (let pass = 0; pass < KEPT_LOG_PASSES; pass++) {
				if ((await this.copy(id)) <= KEPT_LOG_LEFT_BYTES) break;
			}
		}
	}

	/** Copies the rest of a frozen command's log, which is `size` bytes. */
	async finish(commandId: string, size: bigint): Promise<void> {
		await this.copy(commandId);
		const copied = this.copied.get(commandId) ?? 0n;
		if (copied !== size) {
			throw hotbedError(
				ErrorCode.Internal,
				`copied ${copied} of the ${size} bytes command ${commandId} kept of its output to ${this.target.host}: migration aborted`,
				{ retryable: true },
			);
		}
	}

	/** Copies a log up to the size it had at first, and says how much it grew since. */
	private async copy(commandId: string): Promise<bigint> {
		let end: bigint | undefined;
		for (;;) {
			const offset = this.copied.get(commandId) ?? 0n;
			const part = await this.ctrl.tunnel.callUnary(
				this.source.id,
				this.source.host,
				"/hotbed.v1.WorkspaceService/ReadKeptLog",
				ReadKeptLogRequestSchema,
				create(ReadKeptLogRequestSchema, { commandId, offset }),
				ReadKeptLogResponseSchema,
				WORKER_RPC_TIMEOUT_MS,
				this.signal,
			);
			end ??= part.size;
			const last = part.chunks.at(-1);
			if (!last) return part.size - offset;
			await this.ctrl.tunnel.callUnary(
				this.target.id,
				this.target.host,
				"/hotbed.v1.WorkspaceService/WriteKeptLog",
				WriteKeptLogRequestSchema,
				create(WriteKeptLogRequestSchema, { commandId, chunks: part.chunks }),
				WriteKeptLogResponseSchema,
				WORKER_RPC_TIMEOUT_MS,
				this.signal,
			);
			this.copied.set(commandId, last.nextOffset);
			if (last.nextOffset >= end) return part.size - last.nextOffset;
		}
	}
}

/**
 * Reconciles one pending migration interrupted by a ControllerDO reset or
 * transient worker disconnect (#19914):
 * - `finalizing`: retry `FinalizeWorkspaceMigration` on source.
 * - `preparing` / `freezing`: abort on source immediately (with re-fence if frozen).
 * - `importing`: probe target with `GetWorkspace`. If target holds the workspace,
 *   commit `migrateWorkspaceState` to target and finalize source; if target reports
 *   `NotFound` past the short in-flight grace window, re-fence and abort source.
 */
export async function reconcilePendingMigration(
	ctrl: ControllerContext,
	workspaceId: string,
	opts?: { rpcTimeoutMs?: number; signal?: AbortSignal },
): Promise<void> {
	if (ctrl.activeMigrations.has(workspaceId)) {
		await ctrl.activeMigrationPromises?.get(workspaceId);
		return;
	}
	const rec = readPendingMigrationMap(ctrl.store.meta)[workspaceId];
	if (!rec) return;

	const rpcTimeoutMs = opts?.rpcTimeoutMs ?? RECONCILE_RPC_TIMEOUT_MS;
	const signal = opts?.signal;

	ctrl.activeMigrations.add(workspaceId);
	let resolveDone!: () => void;
	const donePromise = new Promise<void>((resolve) => {
		resolveDone = resolve;
	});
	ctrl.activeMigrationPromises?.set(workspaceId, donePromise);
	try {
		const finalizeSource = async (): Promise<boolean> => {
			if (!ctrl.tunnel.isConnected(rec.sourceId)) return false;
			try {
				await ctrl.tunnel.callUnary(
					rec.sourceId,
					rec.sourceHost,
					"/hotbed.v1.WorkspaceService/FinalizeWorkspaceMigration",
					FinalizeWorkspaceMigrationRequestSchema,
					create(FinalizeWorkspaceMigrationRequestSchema, { workspaceId }),
					FinalizeWorkspaceMigrationResponseSchema,
					rpcTimeoutMs,
					signal,
				);
				return true;
			} catch (err) {
				if (codeOf(err) === ErrorCode.NotFound) return true;
				ctrl.store.daemonLogs.log(
					DaemonLogLevel.WARN,
					"reconcile pending migration: finalize source failed",
					{
						workspace: workspaceId,
						source: rec.sourceHost,
						err: fromUnknownError(err).message,
					},
					ctrl.now(),
				);
				return false;
			}
		};

		const abortSource = async (reFence: boolean): Promise<boolean> => {
			if (!ctrl.tunnel.isConnected(rec.sourceId)) return false;
			const token = reFence ? ctrl.store.cladefs.nextFencingToken() : 0n;
			try {
				await ctrl.tunnel.callUnary(
					rec.sourceId,
					rec.sourceHost,
					"/hotbed.v1.WorkspaceService/AbortWorkspaceMigration",
					AbortWorkspaceMigrationRequestSchema,
					create(AbortWorkspaceMigrationRequestSchema, {
						workspaceId,
						fencingToken: token,
					}),
					AbortWorkspaceMigrationResponseSchema,
					rpcTimeoutMs,
					signal,
				);
				return true;
			} catch (err) {
				if (codeOf(err) === ErrorCode.NotFound) return true;
				ctrl.store.daemonLogs.log(
					DaemonLogLevel.WARN,
					"reconcile pending migration: abort source failed",
					{
						workspace: workspaceId,
						source: rec.sourceHost,
						err: fromUnknownError(err).message,
					},
					ctrl.now(),
				);
				return false;
			}
		};

		let wsRow;
		try {
			wsRow = ctrl.store.workspaces.get(workspaceId);
		} catch (err) {
			if (codeOf(err) !== ErrorCode.NotFound) throw err;
		}
		if (!wsRow || wsRow.released) {
			// Workspace was released meanwhile; clean up source best-effort and clear.
			if (rec.phase === "finalizing") {
				await finalizeSource();
			} else {
				await abortSource(false);
			}
			clearPendingMigration(ctrl.store.meta, workspaceId);
			return;
		}

		let resolved = false;
		if (rec.phase === "finalizing") {
			resolved = await finalizeSource();
		} else if (rec.phase === "preparing" || rec.phase === "freezing") {
			resolved = await abortSource(rec.phase === "freezing");
			if (resolved) {
				ctrl.store.daemonLogs.log(
					DaemonLogLevel.INFO,
					"recovered interrupted workspace migration by aborting source",
					{
						workspace: workspaceId,
						source: rec.sourceHost,
						phase: rec.phase,
					},
					ctrl.now(),
				);
			}
		} else if (rec.phase === "importing") {
			if (wsRow.node === rec.targetId) {
				// Ownership already moved to target before the reset; only source cleanup remains.
				savePendingMigration(ctrl.store.meta, {
					...rec,
					phase: "finalizing",
					phaseAt: ctrl.now(),
				});
				resolved = await finalizeSource();
			} else if (rec.targetId && ctrl.tunnel.isConnected(rec.targetId)) {
				let targetWs: Workspace | null = null;
				let targetMissing = false;
				try {
					const got = await ctrl.tunnel.callUnary(
						rec.targetId,
						rec.targetHost,
						"/hotbed.v1.WorkspaceService/GetWorkspace",
						GetWorkspaceRequestSchema,
						create(GetWorkspaceRequestSchema, { id: workspaceId }),
						WorkspaceSchema,
						rpcTimeoutMs,
						signal,
					);
					if (got.state === WorkspaceState.RELEASED) {
						targetMissing = true;
					} else {
						targetWs = got;
					}
				} catch (err) {
					if (codeOf(err) === ErrorCode.NotFound) {
						targetMissing = true;
					} else {
						ctrl.store.daemonLogs.log(
							DaemonLogLevel.WARN,
							"reconcile pending migration: probe target failed",
							{
								workspace: workspaceId,
								target: rec.targetHost,
								err: fromUnknownError(err).message,
							},
							ctrl.now(),
						);
					}
				}

				if (targetWs) {
					// Target already imported the workspace and owns its CladeFS cell:
					// commit controller ownership to target, then finalize source.
					let targetCmds: Command[] = ctrl.store.nodeState
						.view(rec.targetId)
						.commands.filter((c) => c.workspaceId === workspaceId);
					try {
						const listed = await ctrl.tunnel.callUnary(
							rec.targetId,
							rec.targetHost,
							"/hotbed.v1.WorkspaceService/ListCommands",
							ListCommandsRequestSchema,
							create(ListCommandsRequestSchema, { sessionId: rec.sessionId }),
							ListCommandsResponseSchema,
							rpcTimeoutMs,
							signal,
						);
						targetCmds = listed.commands.filter((c) => c.workspaceId === workspaceId);
					} catch {
						// Fall back to nodeState view commands.
					}
					const nowMs = ctrl.now();
					ctrl.store.nodeState.migrateWorkspaceState(
						workspaceId,
						rec.sourceId,
						rec.targetId,
						targetWs,
						targetCmds,
						nowMs,
					);
					savePendingMigration(ctrl.store.meta, {
						...rec,
						phase: "finalizing",
						phaseAt: nowMs,
					});
					ctrl.noteWorkspaceMigrated?.(workspaceId, nowMs);
					if (wsRow.session) {
						ctrl.store.sessions.touch(wsRow.session, nowMs);
					}
					ctrl.nodeChanges.wake(rec.sourceHost);
					ctrl.nodeChanges.wake(rec.targetHost);
					ctrl.capacityChanges.wake("*");
					ctrl.store.daemonLogs.log(
						DaemonLogLevel.INFO,
						"recovered interrupted workspace migration onto target",
						{
							workspace: workspaceId,
							source: rec.sourceHost,
							target: rec.targetHost,
							commands: targetCmds.length,
						},
						nowMs,
					);
					resolved = await finalizeSource();
				} else if (targetMissing && ctrl.now() - rec.phaseAt >= PENDING_IMPORT_ABORT_GRACE_MS) {
					// Target has no workspace and the in-flight import grace window elapsed:
					// safely re-fence and resume on source.
					resolved = await abortSource(true);
					if (resolved) {
						ctrl.store.daemonLogs.log(
							DaemonLogLevel.INFO,
							"recovered interrupted workspace migration by re-fencing source",
							{
								workspace: workspaceId,
								source: rec.sourceHost,
								target: rec.targetHost,
							},
							ctrl.now(),
						);
					}
				}
			}
		}

		if (resolved) {
			clearPendingMigration(ctrl.store.meta, workspaceId);
		} else if (ctrl.now() - rec.startedAt > PENDING_MIGRATION_EXPIRE_MS) {
			ctrl.store.daemonLogs.log(
				DaemonLogLevel.WARN,
				"expired unrecoverable pending workspace migration journal entry",
				{
					workspace: workspaceId,
					source: rec.sourceHost,
					target: rec.targetHost,
					phase: rec.phase,
				},
				ctrl.now(),
			);
			clearPendingMigration(ctrl.store.meta, workspaceId);
		}
	} finally {
		ctrl.activeMigrations.delete(workspaceId);
		ctrl.activeMigrationPromises?.delete(workspaceId);
		resolveDone();
	}
}

/** Reconciles every orphaned pending migration left behind by a ControllerDO reset or disconnect. */
export async function reconcilePendingMigrations(
	ctrl: ControllerContext,
	opts?: { rpcTimeoutMs?: number; budgetMs?: number },
): Promise<void> {
	if (!hasPendingMigrations(ctrl.store.meta)) return;
	// Never block maintenance or heartbeats awaiting a normal in-flight migration.
	const eligible = Object.keys(readPendingMigrationMap(ctrl.store.meta)).filter(
		(id) => !ctrl.activeMigrations.has(id),
	);
	if (eligible.length === 0) return;

	const budgetMs = opts?.budgetMs ?? RECONCILE_STEP_BUDGET_MS;
	const rpcTimeoutMs = Math.min(opts?.rpcTimeoutMs ?? RECONCILE_RPC_TIMEOUT_MS, budgetMs);
	const ac = new AbortController();
	const timer = setTimeout(() => {
		ac.abort(new Error(`reconcilePendingMigrations budget (${budgetMs}ms) exceeded`));
	}, budgetMs);
	try {
		await Promise.allSettled(
			eligible.map((id) =>
				reconcilePendingMigration(ctrl, id, { rpcTimeoutMs, signal: ac.signal }),
			),
		);
	} finally {
		clearTimeout(timer);
	}
}
