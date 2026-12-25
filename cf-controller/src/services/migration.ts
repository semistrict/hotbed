import { create } from "@bufbuild/protobuf";
import {
	AbortWorkspaceMigrationRequestSchema,
	AbortWorkspaceMigrationResponseSchema,
	CommandState,
	DaemonLogLevel,
	DrainNodeResponseSchema,
	FinalizeWorkspaceMigrationRequestSchema,
	FinalizeWorkspaceMigrationResponseSchema,
	FreezeWorkspaceMigrationRequestSchema,
	FreezeWorkspaceMigrationResponseSchema,
	ImportWorkspaceMigrationRequestSchema,
	ImportWorkspaceMigrationResponseSchema,
	MigratedWorkspaceSchema,
	PrepareWorkspaceMigrationRequestSchema,
	PrepareWorkspaceMigrationResponseSchema,
	WorkspaceState,
	type Command,
	type DrainNodeResponse,
	type MigratedWorkspace,
} from "../gen/hotbed/v1/hotbed_pb.ts";
import { WORKER_RPC_TIMEOUT_MS, type ControllerContext } from "../context.ts";
import { ErrorCode, fromUnknownError, hotbedError } from "../errors.ts";
import { chooseMigrationTarget, nodeTemplateFingerprint, type NodeRow } from "../placement.ts";

const MIGRATION_PREPARE_TIMEOUT_MS = 5 * 60_000;
const MIGRATION_FREEZE_TIMEOUT_MS = 2 * 60_000;
const MIGRATION_IMPORT_TIMEOUT_MS = 2 * 60_000;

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
		const requiredCapabilities = capabilitiesCommandsNeed(
			sourceView.commands.filter((c) => c.workspaceId === workspaceId),
		);
		const hasRunningCmd = sourceView.commands.some(
			(c) =>
				c.workspaceId === workspaceId &&
				(c.state === CommandState.RUNNING ||
					c.state === CommandState.PAUSED ||
					c.state === CommandState.QUEUED ||
					c.state === CommandState.PARKED),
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
		const sourceCaps = sourceView.hb.resources?.capabilities ?? [];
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

		const sourceToken = ctrl.store.cladefs.nextFencingToken();
		const prep = await ctrl.tunnel.callUnary(
			sourceId,
			sourceHost,
			"/hotbed.v1.WorkspaceService/PrepareWorkspaceMigration",
			PrepareWorkspaceMigrationRequestSchema,
			create(PrepareWorkspaceMigrationRequestSchema, {
				workspaceId,
				fencingToken: sourceToken,
			}),
			PrepareWorkspaceMigrationResponseSchema,
			MIGRATION_PREPARE_TIMEOUT_MS,
			opts.signal,
		);

		const abortSource = async (reFence: boolean) => {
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
			} catch (abortErr) {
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
		const endCutover = ctrl.beginMigrationCutover(workspaceId);
		let frozen = false;
		let pauseMillis = 0n;
		let imported;
		try {
			const freezeStart = Date.now();
			const freezeRes = await ctrl.tunnel.callUnary(
				sourceId,
				sourceHost,
				"/hotbed.v1.WorkspaceService/FreezeWorkspaceMigration",
				FreezeWorkspaceMigrationRequestSchema,
				create(FreezeWorkspaceMigrationRequestSchema, {
					workspaceId,
					fencingToken: sourceToken,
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
			const targetToken = ctrl.store.cladefs.nextFencingToken();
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

		// Ownership has moved to target; clean up source best-effort.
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
		} catch (finErr) {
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
 * The worker capabilities beyond live-migrate that commands need of the
 * node they move to: "output-filter" for one run with a filter, which an
 * older worker would drop, showing all of its output.
 */
export function capabilitiesCommandsNeed(commands: Command[]): string[] {
	return commands.some((c) => c.filter !== undefined) ? ["output-filter"] : [];
}
