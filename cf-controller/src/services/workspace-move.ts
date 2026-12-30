import {
	create,
	type DescMessage,
	type DescMethodUnary,
	type MessageInitShape,
	type MessageShape,
} from "@bufbuild/protobuf";
import { WORKER_RPC_TIMEOUT_MS, type ControllerContext } from "../context.ts";
import { codeOf, ErrorCode, fromUnknownError, hotbedError } from "../errors.ts";
import {
	DaemonLogLevel,
	ImportWorkspaceMigrationResponseSchema,
	MigrationTargetSchema,
	WorkspaceService,
	WorkspaceState,
	type ImportWorkspaceMigrationResponse,
	type MigrationPayload,
	type MigrationTarget,
	type PrepareWorkspaceMigrationResponse,
} from "../gen/hotbed/v1/hotbed_pb.ts";
import { isCommandLive } from "../wakeups.ts";
import { KeptLogCopies } from "./kept-log-copies.ts";
import {
	clearPendingMigration,
	savePendingMigration,
	type PendingMigrationRecord,
} from "./pending-migrations.ts";

// The CLI waits for longer than all of these take together (migrateRPCTimeout
// in cmd/hotbed/workspace.go).
const PREPARE_TIMEOUT_MS = 5 * 60_000;
/**
 * Of all passes together. Not longer than the source keeps a prepared move that
 * nothing more is asked of (stalePreCopyAfter).
 */
const PRECOPY_TIMEOUT_MS = 15 * 60_000;
/**
 * Bounded pre-copy timeout for opportunistic automatic placement moves (where
 * the source node still fits the run) so a slow transfer aborts cleanly and
 * falls back to source rather than stalling `hotbed run` for 5-15m (#20830).
 */
export const AUTO_PRECOPY_TIMEOUT_MS = 90_000;
const FREEZE_TIMEOUT_MS = 2 * 60_000;
const IMPORT_TIMEOUT_MS = 2 * 60_000;

/** How often what changed of a running VM's cells is copied again before it is suspended. */
const PRECOPY_PASSES = 3;
/** So little changed since the last pass that the rest can be copied while the VM is suspended. */
const PRECOPY_ENOUGH_BYTES = 64n << 20n;

const steps = WorkspaceService.method;

export interface MoveNode {
	id: string;
	host: string;
}

/** What a cutover may still find wrong with a frozen workspace: it throws, and nothing moved. */
export type FrozenCheck = (payload: MigrationPayload) => void;

export interface UpkeepLimits {
	timeoutMs?: number;
	signal?: AbortSignal;
}

/**
 * The move of one workspace from the node that has it to another, by the steps
 * that the workers take (WorkspaceService.PrepareWorkspaceMigration and on).
 * The source has the plans for its cells, so all that the journal needs to
 * have is that it moves, and where to.
 *
 * Whoever makes one holds the workspace in ControllerContext.activeMigrations.
 */
export class WorkspaceMove {
	/** How the plans name the target. Fixed, for a cell to be offered by the plan it was copied ahead by. */
	private planned?: MigrationTarget;
	private frozenAt = 0;
	/** How long nothing ran in the workspace, once it moved. */
	pauseMillis = 0;

	/** `signal` calls the move off, as long as it can be: not what settle and finalize do. */
	constructor(
		private readonly ctrl: ControllerContext,
		readonly rec: PendingMigrationRecord,
		private signal?: AbortSignal,
	) {}

	get source(): MoveNode {
		return { id: this.rec.sourceId, host: this.rec.sourceHost };
	}

	get target(): MoveNode {
		return { id: this.rec.targetId, host: this.rec.targetHost };
	}

	private call<I extends DescMessage, O extends DescMessage>(
		at: MoveNode,
		method: DescMethodUnary<I, O>,
		req: MessageInitShape<I>,
		timeoutMs: number,
	): Promise<MessageShape<O>> {
		return this.ctrl.tunnel.callUnary(
			at.id,
			at.host,
			`/${WorkspaceService.typeName}/${method.name}`,
			method.input,
			create(method.input, req),
			method.output,
			timeoutMs,
			this.signal,
		);
	}

	private warn(what: string, err: unknown): void {
		this.log(DaemonLogLevel.WARN, what, { err: fromUnknownError(err).message });
	}

	log(level: DaemonLogLevel, what: string, more: Record<string, string> = {}): void {
		this.ctrl.store.daemonLogs.log(
			level,
			what,
			{
				workspace: this.rec.workspaceId,
				source: this.rec.sourceHost,
				target: this.rec.targetHost,
				...more,
			},
			this.ctrl.now(),
		);
	}

	private save(): void {
		savePendingMigration(this.ctrl.store.meta, this.rec);
	}

	private setStage(stage: string, extra?: { diskBytes?: number; copiedBytes?: number }): void {
		this.rec.stage = stage;
		this.rec.stageAt = this.ctrl.now();
		if (extra?.diskBytes !== undefined && extra.diskBytes > 0) {
			this.rec.diskBytes = extra.diskBytes;
		}
		if (extra?.copiedBytes !== undefined && extra.copiedBytes > 0) {
			this.rec.copiedBytes = extra.copiedBytes;
		}
		this.save();
	}

	/** Forgets the move. */
	over(): void {
		clearPendingMigration(this.ctrl.store.meta, this.rec.workspaceId);
	}

	/** Has the source start nothing more in the workspace. If this throws, it goes on there. */
	async prepare(coldOnly: boolean): Promise<PrepareWorkspaceMigrationResponse> {
		const srcHbWs = this.ctrl.store.fleet
			.tryGetActive(this.rec.sourceId)
			?.hb?.workspaces.find((u) => u.id === this.rec.workspaceId);
		this.setStage("preparing", {
			diskBytes:
				srcHbWs && srcHbWs.exclusiveBytes > 0n ? Number(srcHbWs.exclusiveBytes) : undefined,
		});
		try {
			const prep = await this.call(
				this.source,
				steps.prepareWorkspaceMigration,
				{ workspaceId: this.rec.workspaceId, coldOnly },
				PREPARE_TIMEOUT_MS,
			);
			if (prep.diskBytes > 0n) {
				this.rec.diskBytes = Number(prep.diskBytes);
				this.save();
			}
			return prep;
		} catch (err) {
			await this.settle();
			throw err;
		}
	}

	to(target: MoveNode): void {
		this.rec.targetId = target.id;
		this.rec.targetHost = target.host;
		this.save();
	}

	private plan(): MigrationTarget {
		if (!this.planned) {
			const cladefsIncarnation =
				this.ctrl.store.fleet.tryGetActive(this.rec.targetId)?.hb?.cladefsIncarnation ?? 0n;
			if (!cladefsIncarnation) {
				throw hotbedError(
					ErrorCode.WorkerUnreachable,
					`${this.rec.targetHost} does not say that its cladefsd runs`,
					{ retryable: true },
				);
			}
			this.planned = create(MigrationTargetSchema, {
				cladefsIncarnation,
				fencingToken: this.ctrl.store.cladefs.nextFencingToken(),
			});
		}
		return this.planned;
	}

	/** Where the source gives its cells away. */
	sourcePeerAddr(): string {
		const addr = this.ctrl.store.fleet.tryGetActive(this.rec.sourceId)?.hb?.cladefsPeerAddr;
		if (!addr) {
			throw hotbedError(
				ErrorCode.PlatformNotSupported,
				`${this.rec.sourceHost}'s cladefsd listens for no other node's`,
				{
					suggestion: `give it an address that the other nodes reach: vm.cladefsPeerAddr of its worker config (hotbed config set ${this.rec.sourceHost})`,
				},
			);
		}
		return addr;
	}

	/**
	 * Copies most of the workspace while it is in use, so that it stands still
	 * for only as long as the rest takes: again and again if its VM runs.
	 */
	async copyAhead(live: boolean, preCopyTimeoutMs = PRECOPY_TIMEOUT_MS): Promise<void> {
		const { workspaceId } = this.rec;
		const end = Date.now() + preCopyTimeoutMs;
		for (let pass = 1; ; pass++) {
			const remaining = end - Date.now();
			if (remaining <= 0) {
				throw hotbedError(
					ErrorCode.WorkerUnreachable,
					`pre-copy of workspace ${workspaceId} to ${this.rec.targetHost} exceeded ${Math.round(preCopyTimeoutMs / 1000)}s budget`,
					{ retryable: true },
				);
			}
			const { cells } = await this.call(
				this.source,
				steps.allowWorkspacePreCopy,
				{ workspaceId, target: this.plan() },
				Math.min(FREEZE_TIMEOUT_MS, remaining),
			);
			const copyRemaining = end - Date.now();
			if (copyRemaining <= 0) {
				throw hotbedError(
					ErrorCode.WorkerUnreachable,
					`pre-copy of workspace ${workspaceId} to ${this.rec.targetHost} exceeded ${Math.round(preCopyTimeoutMs / 1000)}s budget`,
					{ retryable: true },
				);
			}
			this.setStage(`pre-copy pass ${pass}`);
			const { copiedBytes } = await this.call(
				this.target,
				steps.preCopyWorkspace,
				{ cells, sourcePeerAddr: this.sourcePeerAddr() },
				copyRemaining,
			);
			if (copiedBytes > 0n) {
				this.rec.copiedBytes = (this.rec.copiedBytes ?? 0) + Number(copiedBytes);
				this.save();
			}
			if (!live || pass === PRECOPY_PASSES || copiedBytes <= PRECOPY_ENOUGH_BYTES) return;
		}
	}

	/**
	 * Suspends the workspace on the source and has it go on on the target. If it
	 * fails, settle finds out where the workspace is.
	 */
	async cutOver(
		coldOnly: boolean,
		logs: KeptLogCopies,
		check?: FrozenCheck,
	): Promise<ImportWorkspaceMigrationResponse> {
		this.frozenAt ||= Date.now();
		this.setStage("freezing");
		const { payload } = await this.call(
			this.source,
			steps.freezeWorkspaceMigration,
			{ workspaceId: this.rec.workspaceId, target: this.plan(), coldOnly },
			FREEZE_TIMEOUT_MS,
		);
		if (!payload) {
			throw hotbedError(
				ErrorCode.Internal,
				`${this.rec.sourceHost} returned an empty migration payload for ${this.rec.workspaceId}`,
			);
		}
		check?.(payload);
		for (const mc of payload.commands) {
			if (mc.command && mc.keptLogSize > 0n) {
				await logs.finish(mc.command.id, mc.keptLogSize);
			}
		}
		this.setStage("transferring cells");
		const imported = await this.call(
			this.target,
			steps.importWorkspaceMigration,
			{ payload, sourcePeerAddr: this.sourcePeerAddr() },
			IMPORT_TIMEOUT_MS,
		);
		this.pauseMillis = Date.now() - this.frozenAt;
		return imported;
	}

	/**
	 * Ends a move that failed, or that it is not known what became of. Unless
	 * the target has some of the workspace already, it goes on on the source, and
	 * "stays". Otherwise it can go on nowhere but there, and this has it do so.
	 * Neither may work for now ("unknown"): then the journal keeps the move, for
	 * reconcilePendingMigrations to ask again.
	 */
	async settle(
		limits: UpkeepLimits = {},
	): Promise<"stays" | "unknown" | ImportWorkspaceMigrationResponse> {
		this.signal = limits.signal;
		const timeoutMs = limits.timeoutMs ?? WORKER_RPC_TIMEOUT_MS;
		if (!this.ctrl.tunnel.isConnected(this.rec.sourceId)) return this.arrived(timeoutMs);
		try {
			const { moved } = await this.call(
				this.source,
				steps.abortWorkspaceMigration,
				{ workspaceId: this.rec.workspaceId },
				timeoutMs,
			);
			if (!moved) {
				this.over();
				return "stays";
			}
		} catch (err) {
			this.warn("abort workspace migration on source failed", err);
			return "unknown";
		}
		// Its cells take as long as they take. The target's cladefsd may be another
		// than the one they were planned for.
		this.signal = undefined;
		this.planned = undefined;
		try {
			return await this.cutOver(
				false,
				new KeptLogCopies(this.ctrl, this.source, this.target, undefined),
			);
		} catch (err) {
			this.warn("complete workspace migration that got under way failed", err);
			return "unknown";
		}
	}

	/**
	 * Asks the target for the workspace, for want of a source to ask: it has it
	 * only once it has all of it. If it does not, that says nothing.
	 */
	private async arrived(timeoutMs: number): Promise<"unknown" | ImportWorkspaceMigrationResponse> {
		if (!this.rec.targetId || !this.ctrl.tunnel.isConnected(this.rec.targetId)) return "unknown";
		try {
			const workspace = await this.call(
				this.target,
				steps.getWorkspace,
				{ id: this.rec.workspaceId },
				timeoutMs,
			);
			if (workspace.state === WorkspaceState.RELEASED) return "unknown";
			const { commands } = await this.call(
				this.target,
				steps.listCommands,
				{ sessionId: this.rec.sessionId },
				timeoutMs,
			);
			return create(ImportWorkspaceMigrationResponseSchema, {
				workspace,
				commands: commands.filter((c) => c.workspaceId === this.rec.workspaceId),
			});
		} catch (err) {
			if (codeOf(err) !== ErrorCode.NotFound) {
				this.warn("ask the target of a workspace migration for the workspace failed", err);
			}
			return "unknown";
		}
	}

	/** Makes the workspace the target's here. */
	commit(imported: ImportWorkspaceMigrationResponse): void {
		const { workspaceId, sourceId, targetId, sessionId } = this.rec;
		const nowMs = this.ctrl.now();
		this.ctrl.store.nodeState.migrateWorkspaceState(
			workspaceId,
			sourceId,
			targetId,
			imported.workspace,
			imported.commands,
			nowMs,
		);
		this.rec.phase = "finalizing";
		this.rec.stage = "finalizing";
		this.rec.stageAt = nowMs;
		this.save();
		this.ctrl.noteWorkspaceMigrated?.(workspaceId, nowMs);
		if (sessionId) this.ctrl.store.sessions.touch(sessionId, nowMs);
		this.ctrl.nodeChanges.wake(this.rec.sourceHost);
		this.ctrl.nodeChanges.wake(this.rec.targetHost);
		this.ctrl.capacityChanges.wake("*");
	}

	/** Removes what the source still has of a workspace that moved, or says that it could not yet. */
	async finalize(limits: UpkeepLimits = {}): Promise<boolean> {
		this.signal = limits.signal;
		if (!this.ctrl.tunnel.isConnected(this.rec.sourceId)) return false;
		try {
			await this.call(
				this.source,
				steps.finalizeWorkspaceMigration,
				{ workspaceId: this.rec.workspaceId },
				limits.timeoutMs ?? WORKER_RPC_TIMEOUT_MS,
			);
		} catch (err) {
			this.warn("finalize workspace migration on source failed", err);
			return false;
		}
		this.over();
		return true;
	}

	/**
	 * Takes a prepared workspace to its target, and returns what is there then.
	 * If this throws, the workspace goes on where it was, or settle is to be asked
	 * again.
	 */
	async complete(opts: {
		live: boolean;
		coldOnly?: boolean;
		preCopyTimeoutMs?: number;
		check?: FrozenCheck;
	}): Promise<ImportWorkspaceMigrationResponse> {
		const logs = new KeptLogCopies(this.ctrl, this.source, this.target, this.signal);
		let endCutover = () => {};
		try {
			let imported: ImportWorkspaceMigrationResponse;
			try {
				await this.copyAhead(opts.live, opts.preCopyTimeoutMs);
				await logs.copyAhead(this.keptCommands());
				endCutover = this.ctrl.beginMigrationCutover(this.rec.workspaceId);
				imported = await this.cutOver(opts.coldOnly ?? false, logs, opts.check);
			} catch (err) {
				const at = await this.settle();
				if (typeof at === "string") throw err;
				imported = at;
			}
			this.commit(imported);
			return imported;
		} finally {
			endCutover();
		}
	}

	private keptCommands(): string[] {
		const view = this.ctrl.readonlyViews().find((v) => v.node.id === this.rec.sourceId);
		return (view?.commands ?? [])
			.filter((c) => c.workspaceId === this.rec.workspaceId && isCommandLive(c.state) && c.kept)
			.map((c) => c.id);
	}
}
