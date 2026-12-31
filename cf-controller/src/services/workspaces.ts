import type { ServiceImpl } from "@connectrpc/connect";
import { clone, create, type MessageShape } from "@bufbuild/protobuf";
import {
	DaemonLogLevel,
	BaseState,
	CaptureWorkspaceBaseRequestSchema,
	CladefsCellSchema,
	CommandInterventionSchema,
	CommandLogSchema,
	CommandProfileSchema,
	CommandProgressSchema,
	CommandSchema,
	CommandEstimateSchema,
	CommandState,
	CreateWorkspaceRequestSchema,
	DaemonLogSourceSchema,
	DeleteFileRequestSchema,
	DeleteFileResponseSchema,
	DeleteWorkspaceCaptureRequestSchema,
	DeleteWorkspaceCaptureResponseSchema,
	DeleteWorkspaceSnapshotRequestSchema,
	DeleteWorkspaceSnapshotResponseSchema,
	FileContentSchema,
	GetCommandRequestSchema,
	GetDaemonLogsRequestSchema,
	GetDaemonLogsResponseSchema,
	GetFileRequestSchema,
	DownloadFilesRequestSchema,
	FileArchiveChunkSchema,
	PullRepoChangesChunkSchema,
	PullRepoChangesRequestSchema,
	GetLogLinesRequestSchema,
	GetProfileRequestSchema,
	GetWorkspaceRequestSchema,
	InspectCommandRequestSchema,
	FollowLogRequestSchema,
	LogChunkSchema,
	QueryOutputRequestSchema,
	OutputQuerySchema,
	KeptOutputSchema,
	OutputFilterSchema,
	DetachCommandRequestSchema,
	SendInputRequestSchema,
	SendInputResponseSchema,
	InspectCommandResponseSchema,
	ListCommandsResponseSchema,
	ListFilesRequestSchema,
	ListFilesResponseSchema,
	ListWorkspaceCapturesResponseSchema,
	ListWorkspaceSnapshotsResponseSchema,
	ListWorkspacesResponseSchema,
	OpenShellRequestSchema,
	OpenShellResponseSchema,
	PauseCommandRequestSchema,
	PlacementDecisionSchema,
	PlacementSchema,
	PutFileRequestSchema,
	PutFileResponseSchema,
	RebuiltSchema,
	ReleaseWorkspaceRequestSchema,
	ReleaseWorkspaceResponseSchema,
	ResumeCommandRequestSchema,
	SharedBaseSchema,
	SnapshotWorkspaceRequestSchema,
	StartCommandRequestSchema,
	RunCommandRequestSchema,
	SampleCommandChunkSchema,
	SampleCommandRequestSchema,
	StopCommandRequestSchema,
	TraceCommandChunkSchema,
	TraceCommandRequestSchema,
	WorkspaceCaptureMetaSchema,
	WorkspaceCaptureSchema,
	WorkspaceSchema,
	WorkspaceSnapshotSchema,
	WatchWorkspaceRequestSchema,
	SyncRequestSchema,
	SyncResponseSchema,
	WorkspaceService,
	WorkspaceState,
	type Base,
	type Command,
	type CommandProfile,
	type CreateWorkspaceRequest,
	type DaemonLogEntry,
	type DaemonLogSource,
	type FinishedCommand,
	type GetProfileRequest,
	type Node,
	type OutputFilter,
	type PlacementDecision,
	type Project,
	type PutFileRequest,
	type RunCommandRequest,
	type Session,
	type Step,
	type StopCommandRequest,
	type Workspace,
	type HostedProject,
} from "../gen/hotbed/v1/hotbed_pb.ts";
import type { CapacityTurn, CapacityWait } from "../capacity-waiters.ts";
import { keptLogId } from "../command-do.ts";
import { getCaller } from "../connect-adapter.ts";
import { canonicalizeSharedBase, hostedProject } from "../project-scope.ts";
import {
	WORKER_RPC_TIMEOUT_MS,
	hydrateCommandView,
	hydrateWorkspaceView,
	type ControllerContext,
} from "../context.ts";
import { parseDurationMs } from "../durations.ts";
import { cellKey } from "../store/cladefs.ts";
import { waitAtMost } from "../waits.ts";
import {
	ErrorCode,
	codeOf,
	fromUnknownError,
	fromWorkerError,
	hotbedError,
	type HotbedError,
} from "../errors.ts";
import { SAFE_SYNC_BUNDLE_ID_RE, syncBundleR2Key } from "../sync-bundles-route.ts";
import { checkCommandDescription, newCommandId, newId } from "../ids.ts";
import { DEFAULT_QUEUE_LIMIT_MS, queueExpiredError } from "../queue-limit.ts";
import {
	canReceiveMove,
	buildCandidates,
	buildPlacementDecision,
	chooseCandidate,
	isWorkspaceSyncingCheckout,
	nodeFitsOnline,
	supportsGuestKvm,
	DEFAULT_VM_MEMORY_ESTIMATE_BYTES,
	FAILED_MIGRATION_COOLDOWN_MS,
	MIGRATION_COOLDOWN_MS,
	type Candidate,
	type CIPlacementWait,
	type MovableWorkspace,
	type ReadonlyNodeView,
} from "../placement.ts";
import { isCommandLive } from "../wakeups.ts";
import { checkKept, keptNumber } from "../kept-output.ts";
import {
	appliedFilter,
	isFilterEmpty,
	queryStoredKept,
	queryStoredOutputPages,
} from "../output-query.ts";
import { isProfileKind, queryProfile } from "../profile-query.ts";
import {
	sessionEndedError,
	workspaceReleasedError,
	type CommandRoute,
	type WorkspaceRow,
} from "../store/index.ts";
import type { SharedBaseWithMeta } from "../store/cladefs.ts";
import { migrateWorkspace, reconcilePendingMigration } from "./migration.ts";
import { AUTO_PRECOPY_TIMEOUT_MS } from "./workspace-move.ts";
import {
	hasPendingMigration,
	pendingMigrations,
	type PendingMigrationRecord,
} from "./pending-migrations.ts";

const DEFAULT_COMMAND_LIMIT = 50;
const BASE_CAPTURE_MAX_AGE_MS = 6 * 3600_000;
const OFFLINE_RETRYABLE_WINDOW_MS = 5 * 60_000;
const MIGRATE_PROGRESS_WAIT_MS = 15_000;

function formatTransferBytes(bytes: number): string {
	const gib = 1024 ** 3;
	const mib = 1024 ** 2;
	if (bytes >= gib) return `${(bytes / gib).toFixed(1)} GiB`;
	if (bytes >= mib) return `${Math.round(bytes / mib)} MiB`;
	return `${Math.max(1, Math.round(bytes / 1024))} KiB`;
}

function formatElapsedDuration(ms: number): string {
	const secs = Math.floor(ms / 1000);
	if (secs < 60) return `${secs}s`;
	const mins = Math.floor(secs / 60);
	const rem = secs % 60;
	return rem > 0 ? `${mins}m${rem}s` : `${mins}m`;
}

function formatMigrationProgress(rec: PendingMigrationRecord | undefined, nowMs: number): string {
	if (!rec) return "";
	const parts: string[] = [];
	if (rec.stage) parts.push(rec.stage);
	const copied = rec.copiedBytes ?? 0;
	const disk = rec.diskBytes ?? 0;
	if (copied > 0 && disk > 0) {
		parts.push(`pre-copied ${formatTransferBytes(copied)} / ${formatTransferBytes(disk)}`);
	} else if (copied > 0) {
		parts.push(`pre-copied ${formatTransferBytes(copied)}`);
	} else if (disk > 0) {
		parts.push(formatTransferBytes(disk));
	}
	const elapsedMs = rec.startedAt > 0 ? nowMs - rec.startedAt : 0;
	if (elapsedMs >= 1000) {
		parts.push(`${formatElapsedDuration(elapsedMs)} elapsed`);
	}
	return parts.join(", ");
}

function annotateMigrationReason(
	ws: Workspace,
	pending: Record<string, PendingMigrationRecord>,
	nowMs: number,
): Workspace {
	const rec = pending[ws.id];
	if (!rec || rec.phase !== "moving") return ws;
	const base = rec.targetHost
		? `migrating from ${rec.sourceHost} to ${rec.targetHost}`
		: `migrating from ${rec.sourceHost}`;
	const progress = formatMigrationProgress(rec, nowMs);
	const note = progress ? `${base} (${progress})` : base;
	if (ws.reason.includes(base)) return ws;
	ws.reason = ws.reason ? `${ws.reason} (${note})` : note;
	return ws;
}

function movingWorkspaceBusyError(
	wsId: string,
	sourceHost: string,
	targetHost: string,
	rec?: PendingMigrationRecord,
	nowMs = 0,
) {
	const where = targetHost ? `from ${sourceHost} to ${targetHost}` : `from ${sourceHost}`;
	const progress = formatMigrationProgress(rec, nowMs);
	const detail = progress ? ` (${progress})` : "";
	const msg = `moving workspace ${wsId} ${where}${detail}; waiting for transfer to finish`;
	return hotbedError(ErrorCode.NodesBusy, msg, {
		retryable: true,
		suggestion: "hotbed run waits automatically until the workspace finishes moving",
	});
}

function formatOfflineAge(ms: number): string {
	const totalSecs = Math.max(1, Math.floor(ms / 1000));
	const days = Math.floor(totalSecs / 86_400);
	const hours = Math.floor((totalSecs % 86_400) / 3600);
	const mins = Math.floor((totalSecs % 3600) / 60);
	if (days > 0) return hours > 0 ? `${days}d${hours}h` : `${days}d`;
	if (hours > 0) return mins > 0 ? `${hours}h${mins}m` : `${hours}h`;
	return `${Math.max(1, mins)}m`;
}

/**
 * Decides whether a newly allocated workspace should open a bucket-backed cell
 * and auto-capture its disk as the project's shared R2 warm base once a
 * command succeeds (then swap to local-only ephemeral for subsequent runs).
 *
 * Returns false for ~99% of sessions so routine work stays local-only (0 R2 bytes).
 */
export function shouldCaptureProjectBase(opts: {
	req: CreateWorkspaceRequest;
	hosted: HostedProject;
	latest: SharedBaseWithMeta | undefined;
	inFlight: boolean;
	captureIntervalMs: number;
	nowMs: number;
}): boolean {
	const { req, hosted, latest, inFlight, captureIntervalMs, nowMs } = opts;
	if (req.noCapture || req.placement?.bench || req.baseImage) return false;
	if ((req.placement?.runtime || req.runtime) === "host") return false;
	if (req.captureBase || req.resumeCapture) return true;
	if (req.fromSnapshot) return false;
	// Throwaway workspaces (--fork) promise their contents are discarded once
	// the command ends; never auto-capture them into the shared project base
	// (board #20109). Explicit --capture-base (checked above) still opts in.
	if (req.throwaway) return false;
	// Checkouts with uncommitted edits must not auto-capture into the shared
	// project base (board #20218). Explicit --capture-base still opts in.
	if (req.dirty) return false;
	if (inFlight) return false;
	if (!latest) return true;
	if (latest.base.scratchEpoch < hosted.scratchEpoch) return true;
	const wantSetupRev = hosted.setupRevision ?? 0n;
	if (wantSetupRev > 0n && (latest.base.setupRevision ?? 0n) < wantSetupRev) return true;
	if (req.repo && !latest.base.repos[req.repo]) return true;
	const capturedAt = Number(latest.base.capturedAt) || latest.seenAt;
	const age = nowMs - capturedAt;
	if (age < captureIntervalMs) return false;
	const callerTime = Number(req.baseCommitTime);
	const baseTime = Number(latest.base.baseCommitTime);
	if (callerTime > 0 && baseTime > 0 && callerTime < baseTime) {
		return false;
	}
	const commitMoved =
		req.baseCommit !== "" && req.repo !== "" && latest.base.repos[req.repo] !== req.baseCommit;
	return commitMoved || age >= BASE_CAPTURE_MAX_AGE_MS;
}
const DIAGNOSE_RPC_TIMEOUT_MS = 90_000;
// File RPCs (ListFiles/GetFile/PutFile/DeleteFile) may need to boot an idle
// Firecracker VM on a busy host before guestd answers, which can exceed the
// default 30s WORKER_RPC_TIMEOUT_MS.
const FILE_RPC_TIMEOUT_MS = 90_000;
// A sync's bundles pass through the controller to the worker, which applies
// them: big checkouts over slow links take minutes.
const SYNC_RPC_TIMEOUT_MS = 15 * 60_000;
const SNAPSHOT_RPC_TIMEOUT_MS = 10 * 60_000;
// Keep each forwarded PutFile payload comfortably below Cloudflare DO's 1 MiB
// WebSocket frame limit (512 KiB raw -> ~683 KiB base64 in tunnel JSON).
const PUT_FILE_CHUNK_BYTES = 512 * 1024;
// Waiting QueryOutput calls (--wait, --until) are sliced into bounded worker
// tunnel RPCs so a worker restart or silent tunnel drop never strands a call
// for the full 10-minute wait budget.
const QUERY_OUTPUT_SLICE_SEC = 30;
const QUERY_OUTPUT_RECONNECT_GRACE_MS = 30_000;
const QUERY_OUTPUT_RETRY_POLL_MS = 250;
// How long before its caller's deadline a handler answers, for the answer's
// way back to the caller.
const ANSWER_MARGIN_MS = 5_000;
const WORKER_PROBE_TIMEOUT_MS = 5_000;
const DAEMON_LOG_WORKER_TIMEOUT_MS = 5_000;
const DEFAULT_DAEMON_LOG_LIMIT = 200;
const MAX_DAEMON_LOG_LIMIT = 1000;
const CAPACITY_WAIT_MS = 5_000;
const WORKSPACE_RACE_HEDGE_MS = 2_000;
const WORKSPACE_RACE_PREPARE_WAIT_MS = 1_500;

/**
 * Whether a worker's failure to make a workspace sends the run to another
 * node: it cannot be reached, cannot reach the repo, or has no room for the
 * workspace (NODES_BUSY: its disk, which its last heartbeat had not yet
 * shown short).
 */
function passOver(err: unknown): boolean {
	const c = codeOf(err);
	return (
		c === ErrorCode.WorkerUnreachable ||
		c === ErrorCode.RepoUnreachable ||
		c === ErrorCode.NodesBusy
	);
}

/** req, its placement carrying the disk and baseline VM memory a new workspace is expected to need. */
function withWorkspaceEstimates(
	req: CreateWorkspaceRequest,
	diskEst: bigint,
	defaultVMMem: bigint,
): CreateWorkspaceRequest {
	const out = clone(CreateWorkspaceRequestSchema, req);
	const placement = out.placement ?? create(PlacementSchema);
	placement.diskEstimateBytes = diskEst;
	if (
		defaultVMMem > 0n &&
		placement.memoryLowBytes === 0n &&
		placement.memoryEstimateBytes === 0n
	) {
		placement.memoryEstimateBytes = defaultVMMem;
	}
	out.placement = placement;
	return out;
}

function isUnreachable(err: unknown): boolean {
	return codeOf(err) === ErrorCode.WorkerUnreachable;
}

function commandOfHistory(f: FinishedCommand): Command {
	const ended = f.endedAt;
	const started = ended - BigInt(Math.round(f.seconds * 1000));
	const queuedAt = started - BigInt(Math.round(f.queuedSeconds * 1000));
	return create(CommandSchema, {
		id: f.id,
		workspaceId: f.workspaceId,
		nodeId: f.nodeId,
		argv: f.argv,
		description: f.description,
		kind: f.kind,
		state: f.state,
		queuedAt,
		startedAt: started,
		endedAt: ended,
		exitCode: f.exitCode,
		// An ended command's memory is its peak, as its worker reports it
		// the moment it ends.
		memoryBytes: f.peakMemoryBytes,
		coldSeconds: f.coldSeconds,
		reason: f.reason,
		sessionId: f.sessionId,
		bench: f.bench,
		project: f.project,
		repo: f.repoId,
		runtime: f.runtime,
		rebuilt:
			f.rebuilt !== undefined && f.of !== undefined
				? create(RebuiltSchema, { units: f.rebuilt, of: f.of })
				: undefined,
		interventions: f.interventions.map((iv) => clone(CommandInterventionSchema, iv)),
		samples: f.samples,
		estimate: f.estimate ? clone(CommandEstimateSchema, f.estimate) : undefined,
		placement: f.placement ? clone(PlacementDecisionSchema, f.placement) : undefined,
		progress: f.progress ? clone(CommandProgressSchema, f.progress) : undefined,
		filter: f.filter ? clone(OutputFilterSchema, f.filter) : undefined,
		ssh: f.ssh,
		input: f.input,
		kept: f.kept ? clone(KeptOutputSchema, f.kept) : undefined,
	});
}

/** Whether `c`'s command line, description or piped-in script holds `match` (ListCommandsRequest.match). */
function matchesCommand(c: Command, match: string): boolean {
	return (
		!match || c.argv.includes(match) || c.description.includes(match) || c.input.includes(match)
	);
}

/**
 * The capability of a worker that keeps a run's output filter and takes a
 * query's exclude and repeated grep (internal/worker/output_query.go).
 */
const OUTPUT_FILTER_CAPABILITY = "output-filter";

/**
 * The capability of a worker whose workspaces have hotbed-keep and that
 * answers a query of what it kept (internal/worker/kept.go).
 */
const OUTPUT_KEEP_CAPABILITY = "output-keep";

/** How often a call refused because its workspace is moving is sent, each after a move of it ended. */
const MAX_MOVE_SENDS = 4;

/** Whether f filters anything (outq.FilterEmpty's opposite). */
function hasOutputFilter(f: OutputFilter | undefined): boolean {
	return !isFilterEmpty(f);
}

export interface LazyWorkspaceSession {
	/** Project name used to evaluate placement before creating the session. */
	project: string;
	/**
	 * Creates (or returns) the live session once placement has selected a node
	 * and is about to allocate a workspace. Never called when all nodes are busy
	 * or placement rejects the request.
	 */
	ensure: () => Session;
}

export interface CreateWhenFreeOptions {
	signal?: AbortSignal;
	ciWait?: CIPlacementWait;
	lazySession?: LazyWorkspaceSession;
	/**
	 * How long it may queue for capacity (queueLimitMs), counted from sinceMs
	 * (ctrl.now()); by default DEFAULT_QUEUE_LIMIT_MS from the call.
	 */
	queue?: { limitMs: number; sinceMs: number };
}

/** When a placement stops queueing for capacity (wall clock), and the limit that set it. */
interface QueueDeadline {
	atMs: number;
	limitMs: number;
}

export interface WorkspaceHelpers {
	createWorkspaceInternal(
		req: CreateWorkspaceRequest,
		syncHost: string,
		signal?: AbortSignal,
	): Promise<Workspace>;
	/** createWorkspaceInternal, placing again for as long as every fit node is full. */
	createWhenFree(req: CreateWorkspaceRequest, opts?: CreateWhenFreeOptions): Promise<Workspace>;
	runCommandInternal(req: RunCommandRequest): Promise<Command>;
	viewCommandById(id: string): Command | null;
	stopCommandInternal(req: StopCommandRequest): Promise<Command>;
	/**
	 * Workspace id has project p's current setup already, if it had revision
	 * `before`: it moves to p's without running anything.
	 */
	adoptSetup(id: string, before: bigint, p: Project): Promise<void>;
}

/** Which of a placement's options made it replace the session's workspace. */
function replaceWhy(req: CreateWorkspaceRequest): string {
	if (req.fresh) return "--fresh";
	if (req.resumeCapture) return "--resume-capture";
	return "--capture-base";
}

/**
 * Releases a workspace a failed or abandoned creation left behind (reason:
 * why). One the worker no longer has needs nothing; one on an unreachable
 * worker has its row released here, and the worker's next heartbeat
 * releases it there.
 */
export async function releaseFailedWorkspace(
	ctrl: ControllerContext,
	id: string,
	reason: string,
): Promise<void> {
	try {
		await ctrl.releaseWorkspace(id, reason);
	} catch (err) {
		const c = codeOf(err);
		if (c === ErrorCode.NotFound) return;
		if (c === ErrorCode.WorkerUnreachable) {
			ctrl.store.workspaces.release(id, ctrl.now(), reason);
			return;
		}
		throw err;
	}
}

/**
 * Gives up the losing creation of a workspace race: aborts it, and releases
 * whatever it made once it settles. That cleanup is the controller's
 * background work (ControllerContext.waitUntil): the winner's response
 * does not wait for it, and it still finishes once that response is sent.
 */
export function discardRacedWorkspace(
	ctrl: ControllerContext,
	node: Pick<Candidate, "host"> & { view: { node: { id: string } } },
	workspaceId: string,
	ac: AbortController,
	creating: Promise<{ ws?: Workspace; err?: unknown }>,
): void {
	ac.abort();
	ctrl.waitUntil(
		creating.then(async (res) => {
			if (res.ws) {
				try {
					await releaseFailedWorkspace(ctrl, res.ws.id, "it lost a placement race to another node");
				} catch (err) {
					ctrl.store.daemonLogs.log(
						DaemonLogLevel.WARN,
						"release the losing workspace of a race",
						{ workspace: res.ws.id, node: node.host, err: String(err) },
						ctrl.now(),
					);
				}
				return;
			}
			// The worker may have made it just as the controller aborted its
			// CreateWorkspace: release it by ID. One never made, or on a worker
			// gone away, answers NotFound or unreachable, which is the outcome
			// wanted.
			try {
				await ctrl.tunnel.callUnary(
					node.view.node.id,
					node.host,
					"/hotbed.v1.WorkspaceService/ReleaseWorkspace",
					ReleaseWorkspaceRequestSchema,
					create(ReleaseWorkspaceRequestSchema, { id: workspaceId }),
					ReleaseWorkspaceResponseSchema,
					WORKER_RPC_TIMEOUT_MS,
				);
			} catch {
				// See above: never made, or its worker is unreachable.
			}
		}),
	);
}

export function createWorkspaceService(
	ctrl: ControllerContext,
	bucket?: R2Bucket,
): {
	impl: ServiceImpl<typeof WorkspaceService>;
	helpers: WorkspaceHelpers;
} {
	function ensureOnlineWorker(nodeId: string): { host: string } {
		const row = ctrl.store.fleet.get(nodeId);
		const node = ctrl.withOnline(row.node);
		if (!node.online) {
			const lastSeen = Number(node.lastSeen ?? 0n);
			const offlineMs = lastSeen > 0 ? Math.max(0, ctrl.now() - lastSeen) : 0;
			// Only treat an offline worker as transiently retryable during a brief
			// restart/auto-upgrade window. Draining or long-offline nodes (e.g. a
			// powered-off laptop or destroyed cloud host) should fail fast instead
			// of spinning client ride-out loops for minutes.
			const transient =
				!node.draining && (lastSeen === 0 || offlineMs <= OFFLINE_RETRYABLE_WINDOW_MS);
			const detail = node.draining
				? " (draining)"
				: lastSeen > 0 && !transient
					? ` (last seen ${formatOfflineAge(offlineMs)} ago)`
					: "";
			throw hotbedError(ErrorCode.WorkerUnreachable, `${row.node.hostname} is offline${detail}`, {
				retryable: transient,
			});
		}
		return { host: row.node.hostname };
	}

	function workspaceOf(id: string): { host: string; row: WorkspaceRow; project: string } {
		const row = ctrl.store.workspaces.get(id);
		if (row.released) {
			throw workspaceReleasedError(row);
		}
		const sess = ctrl.store.sessions.live(row.session, ctrl.now());
		const { host } = ensureOnlineWorker(row.node);
		return { host, row, project: sess.project };
	}

	/**
	 * Whether `failure` is node `nodeId`'s worker refusing a call, with nothing
	 * done, because workspace `id` is moving off it (workspace.moving in
	 * internal/worker/migrate.go) or has (it knows it no more).
	 */
	function refusedByMove(id: string, nodeId: string, failure: HotbedError): boolean {
		if (failure.code === ErrorCode.NotFound) {
			return ctrl.store.workspaces.get(id).node !== nodeId;
		}
		return (
			failure.code === ErrorCode.Conflict &&
			failure.retryable &&
			failure.message.includes("migrating")
		);
	}

	/**
	 * Waits until no move of workspace `id` is under way: its node starts no
	 * work in it from the move's start. What only reads or changes its files
	 * waits for no more than the cutover (awaitMigrationCutover).
	 */
	async function moveOver(id: string): Promise<void> {
		if (!ctrl.activeMigrationPromises.has(id) && hasPendingMigration(ctrl.store.meta, id)) {
			await reconcilePendingMigration(ctrl, id);
		}
		await ctrl.activeMigrationPromises.get(id);
		await ctrl.awaitMigrationCutover(id);
	}

	/**
	 * Calls the worker of workspace `id`, on the node a move of it leaves it
	 * on, once `ready` (moveOver, for what starts work). One already on its way
	 * to the node it leaves is refused there (refusedByMove) and sent again.
	 * One that failed any other way may have been done, so never is.
	 */
	async function onWorkspaceNode<T>(
		id: string,
		call: (at: ReturnType<typeof workspaceOf>) => Promise<T>,
		ready = (ws: string) => ctrl.awaitMigrationCutover(ws),
	): Promise<T> {
		for (let sent = 1; ; sent++) {
			await ready(id);
			const at = workspaceOf(id);
			try {
				return await call(at);
			} catch (err) {
				const failure = fromWorkerError(at.host, err);
				if (sent >= MAX_MOVE_SENDS || !refusedByMove(id, at.row.node, failure)) throw failure;
				if (!ctrl.activeMigrationPromises.has(id) && hasPendingMigration(ctrl.store.meta, id)) {
					await reconcilePendingMigration(ctrl, id);
				} else {
					await ctrl.activeMigrationPromises.get(id);
				}
			}
		}
	}

	/**
	 * Refuses a call that needs `cap` of node `nodeId`'s worker (at `host`)
	 * when its build does not advertise it: an older worker would ignore
	 * what the call asks and do something else (Resources.capabilities).
	 */
	function requireCapability(nodeId: string, host: string, cap: string, what: string): void {
		const row = ctrl.store.fleet.tryGetActive(nodeId);
		const caps = row?.hb?.resources?.capabilities ?? row?.node.resources?.capabilities ?? [];
		if (!caps.includes(cap)) {
			throw hotbedError(
				ErrorCode.PlatformNotSupported,
				`worker ${host} does not support ${what} yet (upgrade worker)`,
				{
					suggestion:
						"wait for the worker to auto-upgrade to the controller's build (hotbed nodes)",
				},
			);
		}
	}

	/** What `nodeId`'s worker, `host`, answers a GetProfile with, if it can profile what `req` asks. */
	async function workerProfile(
		nodeId: string,
		host: string,
		req: GetProfileRequest,
	): Promise<CommandProfile> {
		const res = await ctrl.tunnel.callUnary(
			nodeId,
			host,
			"/hotbed.v1.WorkspaceService/GetProfile",
			GetProfileRequestSchema,
			req,
			CommandProfileSchema,
			WORKER_RPC_TIMEOUT_MS,
		);
		if (!isProfileKind(res, req)) {
			throw hotbedError(
				ErrorCode.PlatformNotSupported,
				`${host}'s worker is too old to profile waits`,
			).withSuggestion("wait for the worker to upgrade to the controller's build (hotbed nodes)");
		}
		return res;
	}

	function commandOf(id: string): { host: string; nodeId: string; session: string } {
		const route = ctrl.store.commands.lookup(id);
		if (route.session) ctrl.store.sessions.touch(route.session, ctrl.now());
		const { host } = ensureOnlineWorker(route.node);
		return { host, nodeId: route.node, session: route.session };
	}

	function viewWorkspace(id: string): Workspace {
		for (const [nodeId, state] of ctrl.store.nodeState.allViewsReadonly()) {
			const raw = state.workspaces.find((w) => w.id === id);
			if (!raw) continue;
			const row = ctrl.store.fleet.tryGetActive(nodeId);
			if (!row) continue;
			const ws = clone(WorkspaceSchema, raw);
			ws.node = row.node.hostname;
			if (ws.sessionId) {
				const sess = ctrl.store.sessions.tryGet(ws.sessionId);
				if (sess?.project) ws.project = sess.project;
			}
			if (ctrl.withOnline(row.node).online && row.hb) {
				const hbWs = row.hb.workspaces.find((u) => u.id === ws.id);
				if (hbWs) {
					ws.exclusiveBytes = hbWs.exclusiveBytes;
					ws.sharedBytes = hbWs.sharedBytes;
				}
			}
			return ws;
		}
		throw hotbedError(ErrorCode.NotFound, `no workspace ${id}`);
	}

	function viewCommandById(id: string): Command | null {
		const vc = ctrl.store.commands.view(id);
		if (!vc) return null;
		let row;
		try {
			row = ctrl.store.fleet.get(vc.nodeId);
		} catch {
			return null;
		}
		const cmd = vc.cmd;
		if (cmd.sessionId) {
			const sess = ctrl.store.sessions.tryGet(cmd.sessionId);
			if (sess?.project) cmd.project = sess.project;
		}
		if (ctrl.withOnline(row.node).online && row.hb && isCommandLive(cmd.state)) {
			const u = row.hb.commands.find((x) => x.id === cmd.id);
			if (u) {
				cmd.cpuCores = u.cpuCores;
				cmd.memoryBytes = u.memoryBytes;
				cmd.swapBytes = u.swapBytes;
				cmd.droppedOutputBytes = u.droppedOutputBytes;
				if (cmd.state === CommandState.QUEUED && u.reason) cmd.reason = u.reason;
			}
		}
		return cmd;
	}

	function baseCommand(id: string, route: CommandRoute, wasUnreachable: boolean): Command | null {
		let nodeId = route.node;
		let b: Base | undefined = route.base;
		if (route.source === "freshen") return null;
		if (route.source !== "base") {
			const found = ctrl.store.commands.baseBuiltBy(id);
			if (!found) return null;
			nodeId = found.nodeId;
			b = found.base;
		}
		if (!b) return null;
		const nid = b.nodeId || nodeId;
		const baseRuntime =
			b.runtime || (b.cladefsCell ? (b.id.includes("-vm-") ? "vm" : "cladefs") : "");
		const cmd = create(CommandSchema, {
			id,
			nodeId: nid,
			project: b.project,
			kind: "freshen",
			runtime: baseRuntime,
			argv: b.cladefsCell ? `freshen ${b.id}` : `freshen ${b.project} g${b.generation}`,
			endedAt: b.builtAt,
		});
		const failedStep = b.steps.find((st) => st.ran && !st.ok);
		if (failedStep) {
			cmd.state = CommandState.FAILED;
			cmd.reason = `base ${b.id} failed at step ${failedStep.name}`;
			return cmd;
		}
		if (b.state === BaseState.WARM) {
			cmd.state = CommandState.SUCCEEDED;
		} else if (b.state === BaseState.STALE) {
			if (b.builtAt !== undefined && b.builtAt > 0n) {
				cmd.state = CommandState.SUCCEEDED;
			} else {
				cmd.state = CommandState.CANCELLED;
				cmd.reason = `base ${b.id} became stale without completing`;
			}
		} else if (b.state === BaseState.FAILED) {
			cmd.state = CommandState.FAILED;
			cmd.reason = `base ${b.id} failed to freshen`;
		} else {
			if (wasUnreachable) return null;
			cmd.state = CommandState.FAILED;
			cmd.reason = `base ${b.id} freshen is no longer tracked by its worker`;
		}
		return cmd;
	}

	async function getWorkspaceInternal(id: string): Promise<Workspace> {
		try {
			const { host, row, project } = workspaceOf(id);
			try {
				const ws = await ctrl.tunnel.callUnary(
					row.node,
					host,
					"/hotbed.v1.WorkspaceService/GetWorkspace",
					GetWorkspaceRequestSchema,
					create(GetWorkspaceRequestSchema, { id }),
					WorkspaceSchema,
					WORKER_RPC_TIMEOUT_MS,
				);
				const nodeRow = ctrl.store.fleet.get(row.node);
				ws.node = nodeRow.node.hostname;
				ws.project = project;
				if (ws.captureId && ws.captureBase && ws.cladefsCell && ws.cladefsCell.cell > 0n) {
					const arch = nodeRow.hb?.resources?.arch ?? nodeRow.node.resources?.arch ?? "";
					ctrl.store.captures.syncFromWorkspace(ws, row.node, arch, ctrl.now());
				}
				return annotateMigrationReason(ws, pendingMigrations(ctrl.store.meta), ctrl.now());
			} catch (err) {
				const werr = fromWorkerError(host, err);
				if (isUnreachable(werr)) {
					return annotateMigrationReason(
						viewWorkspace(id),
						pendingMigrations(ctrl.store.meta),
						ctrl.now(),
					);
				}
				throw werr;
			}
		} catch (err) {
			if (isUnreachable(err)) {
				return annotateMigrationReason(
					viewWorkspace(id),
					pendingMigrations(ctrl.store.meta),
					ctrl.now(),
				);
			}
			throw err;
		}
	}

	/**
	 * The session's workspace ws, handed out again: when the project's setup
	 * has moved past the revision ws has, its node runs the steps added or
	 * changed since in it first, and it is preparing until they end (callers
	 * wait for a workspace to be ready). One whose revision is unknown, or
	 * whose revision's steps were never kept, runs every step: steps are
	 * safe to repeat.
	 */
	async function catchUpSetup(
		sess: Session,
		ws: Workspace,
		placement: CreateWorkspaceRequest["placement"],
	): Promise<Workspace> {
		if (ws.runtime === "host") return ws;
		if (ws.state !== WorkspaceState.IDLE && ws.state !== WorkspaceState.ACTIVE) return ws;
		const p = ctrl.store.projects.get(sess.project);
		if (ws.setupRevision !== undefined && ws.setupRevision >= p.setupRevision) return ws;
		const since = ws.setupRevision;
		const steps =
			since === undefined ? p.steps : (ctrl.store.projects.stepsSince(p, since) ?? p.steps);
		return resumeWorkspace(sess, ws, p, steps, placement);
	}

	/**
	 * Workspace id has p's current setup already, if it had the revision
	 * before (hotbed step add ran the one step that changed in it): it moves
	 * on without running anything. Anything else is left for its next hand-out.
	 */
	async function adoptSetup(id: string, before: bigint, p: Project): Promise<void> {
		const ws = await getWorkspaceInternal(id);
		if (ws.setupRevision !== before) return;
		await resumeWorkspace(
			ctrl.store.sessions.live(ctrl.store.workspaces.get(id).session, ctrl.now()),
			ws,
			p,
			[],
		);
	}

	/** Has ws's node bring it to p's setup revision by running steps in it. */
	async function resumeWorkspace(
		sess: Session,
		ws: Workspace,
		p: Project,
		steps: Step[],
		placement?: CreateWorkspaceRequest["placement"],
	): Promise<Workspace> {
		const fwd = create(CreateWorkspaceRequestSchema, {
			id: ws.id,
			sessionId: sess.id,
			project: hostedProject(ctrl, p),
			resume: true,
			catchUpSteps: steps,
			placement,
		});
		const { host, row } = workspaceOf(ws.id);
		try {
			const caught = await ctrl.tunnel.callUnary(
				row.node,
				host,
				"/hotbed.v1.WorkspaceService/CreateWorkspace",
				CreateWorkspaceRequestSchema,
				fwd,
				WorkspaceSchema,
				WORKER_RPC_TIMEOUT_MS,
			);
			caught.node = ws.node;
			caught.project = ws.project;
			return caught;
		} catch (err) {
			const werr = fromWorkerError(host, err);
			// As getWorkspaceInternal does: an unreachable node's workspace is
			// handed out as last seen, and the run fails reaching it.
			if (isUnreachable(werr)) return ws;
			// The controller deploys before its workers, and a worker built
			// before resume reads this as a second CreateWorkspace of an ID it
			// has, which it refuses with CONFLICT: hand the workspace out as
			// it is, as before resume, until its node runs a build that knows it.
			if (codeOf(werr) === ErrorCode.Conflict) return ws;
			throw werr;
		}
	}

	async function waitCapacity(
		hosts: string[],
		deadlineMs: number,
		signal?: AbortSignal,
	): Promise<void> {
		if (signal?.aborted) return;
		const rem = deadlineMs - Date.now();
		if (rem <= 0) return;
		const waiters = [ctrl.capacityChanges.wait("*"), ...hosts.map((h) => ctrl.nodeChanges.wait(h))];
		try {
			await waitAtMost(Promise.race(waiters.map((w) => w.promise)), rem, signal);
		} finally {
			for (const w of waiters) w.cancel();
		}
	}

	function formatWaitSuffix(waitStartMs: number): string {
		if (waitStartMs <= 0) return "";
		const secs = Math.max(1, Math.round((Date.now() - waitStartMs) / 1000));
		return ` (waited ${secs}s for capacity)`;
	}

	function finalizeDecision(
		d: PlacementDecision,
		winner: Candidate,
		reason: string,
	): PlacementDecision {
		d.nodeId = winner.view.node.id;
		d.hostname = winner.host;
		d.reason = reason;
		for (const pc of d.candidates) {
			pc.chosen = pc.nodeId === d.nodeId;
		}
		ctrl.store.fleet.addPlacement(d, ctrl.now());
		return d;
	}

	function allocateWorkspaceLocked(
		sess: Session,
		projectName: string,
		hosted: HostedProject,
		node: Candidate,
		req: CreateWorkspaceRequest,
		syncHost: string,
		ciMaxDefaultVmCpus = 0,
	): CreateWorkspaceRequest {
		const chosenArch = node.view.hb?.resources?.arch ?? "";
		const reqRuntime = req.placement?.runtime || req.runtime || "";
		const chosenRuntimes = (node.view.hb?.resources?.runtimes ?? []).filter(
			(r) => r === "vm" || r === "cladefs",
		);
		const sharedBaseRuntime = reqRuntime || chosenRuntimes[0] || "";
		const latest = ctrl.store.cladefs.latestSharedBaseWithMeta(
			projectName,
			chosenArch,
			ctrl.cladefsTenantId,
			sharedBaseRuntime,
		);
		const nowMs = ctrl.now();
		const captureKey = ctrl.baseCaptureKey(projectName, chosenArch, sharedBaseRuntime);
		const captureBase = shouldCaptureProjectBase({
			req,
			hosted,
			latest,
			inFlight: ctrl.isBaseCaptureInFlight(captureKey, nowMs),
			captureIntervalMs: ctrl.baseCaptureIntervalMs(),
			nowMs,
		});
		const explicitCapture = req.captureBase || Boolean(req.resumeCapture);
		const captureId = explicitCapture ? req.resumeCapture || req.captureId || `cap-${newId()}` : "";
		const sharedBase =
			req.fresh ||
			req.baseImage ||
			reqRuntime === "host" ||
			req.fromSnapshot ||
			req.resumeCaptureTarget
				? undefined
				: latest?.base;
		const fencingToken = ctrl.store.cladefs.nextFencingToken();
		const fwd = create(CreateWorkspaceRequestSchema, {
			repo: req.repo,
			agent: sess.agent,
			id: newId(),
			sessionId: sess.id,
			syncDir: req.syncDir,
			syncHost: req.syncDir ? syncHost : "",
			project: hosted,
			runtime: reqRuntime,
			placement: req.placement ? clone(PlacementSchema, req.placement) : undefined,
			sharedBase,
			fencingToken,
			throwaway: req.throwaway,
			diskReserveBytes: req.placement?.diskEstimateBytes ?? 0n,
			noCapture:
				req.noCapture ||
				Boolean(req.baseImage) ||
				reqRuntime === "host" ||
				(req.placement?.bench ?? false) ||
				(Boolean(req.fromSnapshot) && !explicitCapture) ||
				(req.dirty && !explicitCapture),
			dirty: req.dirty,
			checkoutHead: req.checkoutHead,
			captureBase,
			captureId,
			preserveCaptureCell: explicitCapture,
			fresh: req.fresh,
			baseImage: req.baseImage,
			baseCommit: req.baseCommit,
			baseCommitTime: req.baseCommitTime,
			fromSnapshot: req.fromSnapshot,
			fromSnapshotCell: req.fromSnapshotCell
				? clone(CladefsCellSchema, req.fromSnapshotCell)
				: undefined,
			fromSnapshotMeta: req.fromSnapshotMeta
				? clone(WorkspaceCaptureMetaSchema, req.fromSnapshotMeta)
				: undefined,
			resumeCapture: req.resumeCapture,
			resumeCaptureTarget: req.resumeCaptureTarget
				? clone(WorkspaceCaptureSchema, req.resumeCaptureTarget)
				: undefined,
		});
		const ok = ctrl.store.workspaces.addLive(
			fwd.id,
			sess.id,
			node.view.node.id,
			sess.agent,
			nowMs,
			req.throwaway,
		);
		if (!ok) {
			const cur = ctrl.store.sessions.get(sess.id);
			throw sessionEndedError(sess.id, cur.endReason);
		}
		if (captureBase) {
			ctrl.markBaseCapture(captureKey, fwd.id, nowMs);
		}
		if (explicitCapture && captureId) {
			if (req.resumeCaptureTarget) {
				const resumed = clone(WorkspaceCaptureSchema, req.resumeCaptureTarget);
				resumed.workspaceId = fwd.id;
				resumed.sessionId = sess.id;
				resumed.nodeId = node.view.node.id;
				resumed.updatedAt = BigInt(nowMs);
				if (resumed.cell && fencingToken > resumed.cell.fencingToken) {
					resumed.cell.fencingToken = fencingToken;
				}
				ctrl.store.captures.put(resumed);
			} else {
				ctrl.store.captures.put(
					create(WorkspaceCaptureSchema, {
						id: captureId,
						project: projectName,
						workspaceId: fwd.id,
						sessionId: sess.id,
						nodeId: node.view.node.id,
						arch: chosenArch,
						runtime: sharedBaseRuntime,
						createdAt: BigInt(nowMs),
						updatedAt: BigInt(nowMs),
					}),
				);
			}
		}
		ctrl.markCreatingWS(fwd.id, fwd.runtime, sess.id);
		const memClaim =
			(req.placement?.memoryLowBytes ?? 0n) > 0n
				? req.placement!.memoryLowBytes
				: (req.placement?.memoryEstimateBytes ?? 0n);
		const diskClaim = req.placement?.diskEstimateBytes ?? 0n;
		const vcpuClaim =
			node.cpus > 0
				? (req.placement?.vmCpus ?? 0) > 0
					? Math.min(req.placement!.vmCpus, node.cpus)
					: ciMaxDefaultVmCpus > 0
						? Math.min(ciMaxDefaultVmCpus, node.cpus)
						: node.cpus
				: 0;
		ctrl.reserveNodeClaim(
			fwd.id,
			node.view.node.id,
			memClaim,
			diskClaim,
			nowMs,
			120_000,
			vcpuClaim,
		);
		return fwd;
	}

	function linkAbort(parent?: AbortSignal): { ac: AbortController; unlink: () => void } {
		const ac = new AbortController();
		if (!parent) return { ac, unlink: () => {} };
		if (parent.aborted) {
			ac.abort();
			return { ac, unlink: () => {} };
		}
		const onAbort = () => ac.abort();
		parent.addEventListener("abort", onAbort, { once: true });
		return { ac, unlink: () => parent.removeEventListener("abort", onAbort) };
	}

	async function raceWorkspaces(
		sess: Session,
		req: CreateWorkspaceRequest,
		syncHost: string,
		primary: Candidate,
		primaryFwd: CreateWorkspaceRequest,
		runnerUp: Candidate,
		runnerUpFwdInitial: CreateWorkspaceRequest | undefined,
		decision: PlacementDecision,
		waitStartMs: number,
		signal?: AbortSignal,
	): Promise<{ ws?: Workspace; passedOver?: { node: Candidate; err: unknown }[]; err?: unknown }> {
		let releaseSessionRace!: () => void;
		let raceToken: Promise<void> | null = null;
		if (!req.throwaway) {
			raceToken = new Promise<void>((r) => {
				releaseSessionRace = r;
			});
			ctrl.sessionRaces.set(sess.id, raceToken);
		}
		const l1 = linkAbort(signal);
		const l2 = linkAbort(signal);
		type Attempt = {
			node: Candidate;
			fwd: CreateWorkspaceRequest;
			ac: AbortController;
			promise: Promise<{ ws?: Workspace; err?: unknown }>;
			done: boolean;
			res?: { ws?: Workspace; err?: unknown };
		};
		const startAttempt = (
			node: Candidate,
			fwd: CreateWorkspaceRequest,
			ac: AbortController,
		): Attempt => {
			const att: Attempt = {
				node,
				fwd,
				ac,
				done: false,
				promise: makeWorkspace(sess, node, fwd, ac.signal).then(
					(ws) => {
						att.done = true;
						att.res = { ws };
						return att.res;
					},
					(err) => {
						att.done = true;
						att.res = { err };
						return att.res;
					},
				),
			};
			return att;
		};

		const waitSuffix = formatWaitSuffix(waitStartMs);
		const baseReason = decision.reason;

		try {
			const a1 = startAttempt(primary, primaryFwd, l1.ac);
			let a2: Attempt | null = runnerUpFwdInitial
				? startAttempt(runnerUp, runnerUpFwdInitial, l2.ac)
				: null;

			const launchRunnerUp = async (): Promise<Attempt | null> => {
				if (a2 || signal?.aborted) return a2;
				try {
					const fwd2 = await ctrl.withPlacementLock(() => {
						const p = ctrl.store.projects.get(sess.project);
						const hosted = hostedProject(ctrl, p);
						if (!req.throwaway) {
							const existing = ctrl.store.workspaces
								.ofSession(sess.id)
								.find((w) => !w.throwaway && w.node === runnerUp.view.node.id);
							if (existing) return null;
						}
						return allocateWorkspaceLocked(sess, p.name, hosted, runnerUp, req, syncHost);
					});
					if (!fwd2) return null;
					a2 = startAttempt(runnerUp, fwd2, l2.ac);
					return a2;
				} catch {
					return null;
				}
			};

			// Hedged mode: give the clearly cheaper primary a short head start. If it
			// returns a ready workspace before the hedge timer, never touch runnerUp.
			if (!a2) {
				let timer: ReturnType<typeof setTimeout> | undefined;
				const hedge = new Promise<"hedge">((resolve) => {
					timer = setTimeout(() => resolve("hedge"), WORKSPACE_RACE_HEDGE_MS);
				});
				const first = await Promise.race([a1.promise.then(() => "p1" as const), hedge]);
				if (timer !== undefined) clearTimeout(timer);
				if (first === "p1") {
					const r1 = a1.res!;
					const sameArch =
						Boolean(primary.view.hb?.resources?.arch) &&
						primary.view.hb?.resources?.arch === runnerUp.view.hb?.resources?.arch;
					if (r1.ws && (r1.ws.state !== WorkspaceState.PREPARING || !runnerUp.warm || sameArch)) {
						r1.ws.placement = finalizeDecision(decision, primary, baseReason + waitSuffix);
						return { ws: r1.ws };
					}
					if (r1.err && (signal?.aborted || !passOver(r1.err))) {
						return { err: r1.err };
					}
					// Primary returned PREPARING while runnerUp has a warm base, or primary
					// failed with passOver: immediately launch runnerUp to race or take over.
					await launchRunnerUp();
				} else {
					// Primary is still creating past the hedge delay: start runnerUp in parallel.
					await launchRunnerUp();
				}
			}

			if (!a2) {
				const r1 = await a1.promise;
				if (r1.ws) {
					r1.ws.placement = finalizeDecision(decision, primary, baseReason + waitSuffix);
					return { ws: r1.ws };
				}
				return {
					err: r1.err,
					passedOver: passOver(r1.err) ? [{ node: primary, err: r1.err }] : undefined,
				};
			}

			// Parallel race between primary (a1) and runnerUp (a2).
			// First READY (!PREPARING) workspace wins immediately; PREPARING waits for
			// the other racer in case the other finishes READY.
			const isReady = (r?: { ws?: Workspace; err?: unknown }) =>
				Boolean(r?.ws && r.ws.state !== WorkspaceState.PREPARING);

			if (!a1.done && !a2.done) {
				await Promise.race([a1.promise, a2.promise]);
			}

			if (isReady(a1.res)) {
				discardRacedWorkspace(ctrl, a2.node, a2.fwd.id, a2.ac, a2.promise);
				a1.res!.ws!.placement = finalizeDecision(
					decision,
					primary,
					`${baseReason} (raced ${runnerUp.host})${waitSuffix}`,
				);
				return { ws: a1.res!.ws };
			}
			if (isReady(a2.res)) {
				discardRacedWorkspace(ctrl, a1.node, a1.fwd.id, a1.ac, a1.promise);
				a2.res!.ws!.placement = finalizeDecision(
					decision,
					runnerUp,
					`won workspace race against ${primary.host}${waitSuffix}`,
				);
				return { ws: a2.res!.ws };
			}

			// Neither is READY yet. If one already returned PREPARING while the other
			// is still in flight, give the other racer a short grace window to finish
			// READY before picking the PREPARING workspace and discarding the slow one.
			if ((a1.done && a1.res?.ws) || (a2.done && a2.res?.ws)) {
				const pending = a1.done ? a2.promise : a1.promise;
				await waitAtMost(
					pending.then(() => {}),
					WORKSPACE_RACE_PREPARE_WAIT_MS,
					signal,
				);
			} else {
				await Promise.all([a1.promise, a2.promise]);
			}
			const r1 = a1.res;
			const r2 = a2.res;
			if (isReady(r1)) {
				discardRacedWorkspace(ctrl, a2.node, a2.fwd.id, a2.ac, a2.promise);
				r1!.ws!.placement = finalizeDecision(
					decision,
					primary,
					`${baseReason} (raced ${runnerUp.host})${waitSuffix}`,
				);
				return { ws: r1!.ws };
			}
			if (isReady(r2)) {
				discardRacedWorkspace(ctrl, a1.node, a1.fwd.id, a1.ac, a1.promise);
				r2!.ws!.placement = finalizeDecision(
					decision,
					runnerUp,
					`won workspace race against ${primary.host}${waitSuffix}`,
				);
				return { ws: r2!.ws };
			}
			// Both are PREPARING, or one succeeded as PREPARING while the other failed/stalled.
			if (r1?.ws) {
				discardRacedWorkspace(ctrl, a2.node, a2.fwd.id, a2.ac, a2.promise);
				r1.ws.placement = finalizeDecision(
					decision,
					primary,
					`${baseReason} (raced ${runnerUp.host})${waitSuffix}`,
				);
				return { ws: r1.ws };
			}
			if (r2?.ws) {
				discardRacedWorkspace(ctrl, a1.node, a1.fwd.id, a1.ac, a1.promise);
				r2.ws.placement = finalizeDecision(
					decision,
					runnerUp,
					`won workspace race against ${primary.host}${waitSuffix}`,
				);
				return { ws: r2.ws };
			}
			// Both failed.
			const passedOver: { node: Candidate; err: unknown }[] = [];
			if (r1 && passOver(r1.err)) passedOver.push({ node: primary, err: r1.err });
			if (r2 && passOver(r2.err)) passedOver.push({ node: runnerUp, err: r2.err });
			return {
				err: r1?.err ?? r2?.err,
				passedOver: passedOver.length > 0 ? passedOver : undefined,
			};
		} finally {
			l1.unlink();
			l2.unlink();
			if (raceToken) {
				if (ctrl.sessionRaces.get(sess.id) === raceToken) {
					ctrl.sessionRaces.delete(sess.id);
				}
				releaseSessionRace();
			}
		}
	}

	async function createWorkspaceInternal(
		reqIn: CreateWorkspaceRequest,
		syncHost: string,
		signal?: AbortSignal,
		queueDeadline?: QueueDeadline,
		ciWait?: CIPlacementWait,
		lazySession?: LazyWorkspaceSession,
	): Promise<Workspace> {
		const requestedRt = reqIn.placement?.runtime || reqIn.runtime || "";
		if (
			requestedRt &&
			requestedRt !== "vm" &&
			requestedRt !== "cladefs" &&
			requestedRt !== "host"
		) {
			throw hotbedError(
				ErrorCode.InvalidArgs,
				`unknown runtime "${requestedRt}" (want vm, cladefs, or host)`,
			).withSuggestion("use --runtime vm, --runtime cladefs, or --runtime host");
		}
		if (reqIn.placement?.kvm && reqIn.placement.runtime !== "vm") {
			throw hotbedError(ErrorCode.InvalidArgs, "--kvm requires --runtime vm");
		}
		if (requestedRt === "host") {
			if (reqIn.placement?.vmCpus || reqIn.placement?.vmMemoryBytes) {
				throw hotbedError(
					ErrorCode.InvalidArgs,
					"--vm-cpus and --vm-mem require the vm runtime, not --runtime host",
				).withSuggestion("drop --vm-cpus/--vm-mem for --runtime host, or run with --runtime vm");
			}
			if (reqIn.captureBase || reqIn.resumeCapture || reqIn.fromSnapshot) {
				throw hotbedError(
					ErrorCode.InvalidArgs,
					"--capture-base, --resume-capture, and --from-snapshot are not supported with --runtime host",
				);
			}
		}
		let sess: Session | null = null;
		let endWork: (() => void) | null = null;
		const ensureSession = (): Session => {
			if (sess) return sess;
			if (!lazySession) {
				throw hotbedError(ErrorCode.Internal, "missing session for workspace creation");
			}
			sess = lazySession.ensure();
			ctrl.noteSessionWork(sess.id);
			endWork = ctrl.beginActiveSessionWork(sess.id);
			return sess;
		};
		if (!lazySession) {
			sess = ctrl.store.sessions.live(reqIn.sessionId, ctrl.now());
			ctrl.noteSessionWork(sess.id);
			endWork = ctrl.beginActiveSessionWork(sess.id);
		}
		const project = sess ? sess.project : lazySession!.project;
		try {
			return await createWorkspaceForSession(
				() => sess,
				ensureSession,
				project,
				reqIn,
				syncHost,
				signal,
				queueDeadline,
				ciWait,
			);
		} finally {
			endWork?.();
		}
	}

	// Replacement releases the existing workspace before normal placement.
	// Reject impossible KVM requirements first, including the capture's arch.
	function checkKvmReplacement(
		projectName: string,
		req: CreateWorkspaceRequest,
		requiredCapability?: string,
	) {
		const placement = req.placement;
		if (!placement?.kvm) return;
		const project = ctrl.store.projects.get(projectName);
		const candidates = buildCandidates(ctrl.readonlyViews(), projectName, new Map());
		const { err } = chooseCandidate(candidates, placement, project.hosts, true, {
			requiredCapability,
		});
		if (err) throw err;
	}
	async function createWorkspaceForSession(
		getSession: () => Session | null,
		ensureSession: () => Session,
		project: string,
		req: CreateWorkspaceRequest,
		syncHost: string,
		signal?: AbortSignal,
		queueDeadline?: QueueDeadline,
		ciWait?: CIPlacementWait,
	): Promise<Workspace> {
		// A CI job queues by itself (CIMemoryQueue).
		const turn = ciWait ? undefined : ctrl.capacityWaiters.turn();
		try {
			return await placeWorkspace(
				getSession,
				ensureSession,
				project,
				req,
				syncHost,
				turn,
				signal,
				queueDeadline,
				ciWait,
			);
		} finally {
			turn?.end();
		}
	}

	async function placeWorkspace(
		getSession: () => Session | null,
		ensureSession: () => Session,
		project: string,
		reqIn: CreateWorkspaceRequest,
		syncHost: string,
		turn: CapacityTurn | undefined,
		signal?: AbortSignal,
		queueDeadline?: QueueDeadline,
		ciWait?: CIPlacementWait,
	): Promise<Workspace> {
		const requestedRt = reqIn.placement?.runtime || reqIn.runtime || "";
		const mayUseVM =
			requestedRt === "vm" ||
			(requestedRt === "" &&
				(ctrl.store.fleet?.list?.() ?? []).some((nr) =>
					(nr.hb?.resources?.runtimes ?? nr.node.resources?.runtimes ?? []).includes("vm"),
				));
		const req = withWorkspaceEstimates(
			reqIn,
			ctrl.store.workspaces.diskEstimate(project),
			mayUseVM ? DEFAULT_VM_MEMORY_ESTIMATE_BYTES : 0n,
		);
		const explicitWsId = req.id.trim();
		if (
			explicitWsId &&
			(req.throwaway || req.fresh || Boolean(req.fromSnapshot) || Boolean(req.resumeCapture))
		) {
			throw hotbedError(
				ErrorCode.InvalidArgs,
				"-w/--workspace cannot be combined with --fork, --fresh, --from-snapshot, or --resume-capture",
			);
		}
		let reusableCaptureWsId = "";
		if (req.resumeCapture) {
			if (req.noCapture || req.fresh || req.fromSnapshot || req.placement?.bench) {
				throw hotbedError(
					ErrorCode.InvalidArgs,
					"--resume-capture cannot be combined with --no-capture, --fresh, --from-snapshot, or --bench",
				);
			}
			const cap = ctrl.store.captures.get(req.resumeCapture);
			if (!cap) {
				throw hotbedError(
					ErrorCode.NotFound,
					`no resumable capture ${req.resumeCapture}`,
				).withSuggestion("hotbed workspace captures lists resumable captures");
			}
			if (cap.project && cap.project !== project) {
				const sessId = getSession()?.id || reqIn.sessionId;
				throw hotbedError(
					ErrorCode.InvalidArgs,
					`capture ${cap.id} belongs to project ${cap.project}, not session ${sessId}'s project ${project}`,
				);
			}
			if (!cap.cell || cap.cell.cell === 0n) {
				throw hotbedError(
					ErrorCode.Conflict,
					`capture ${cap.id} has no persistent cell yet`,
				).withSuggestion(
					"wait for its workspace to finish preparing, or start a new --capture-base run",
				);
			}
			const placement = req.placement ?? create(PlacementSchema);
			if (cap.arch) {
				if (placement.arch && placement.arch !== cap.arch) {
					throw hotbedError(
						ErrorCode.InvalidArgs,
						`capture ${cap.id} is ${cap.arch}, which conflicts with --arch ${placement.arch}`,
					);
				}
				placement.arch = cap.arch;
			}
			if (cap.runtime) {
				if (requestedRt && requestedRt !== cap.runtime) {
					throw hotbedError(
						ErrorCode.InvalidArgs,
						`capture ${cap.id} uses runtime ${cap.runtime}, which conflicts with --runtime ${requestedRt}`,
					);
				}
				placement.runtime = cap.runtime;
			}
			req.placement = placement;
			req.captureBase = true;
			req.captureId = cap.id;

			// Fast path: if this capture's existing workspace is still live, healthy,
			// owned by this session on an online node that fits placement, reuse it
			// directly without dropping and re-taking the bucket cell.
			let canReuse = false;
			const curSessForResume = getSession();
			if (!req.throwaway && cap.workspaceId && curSessForResume) {
				let oldRow: WorkspaceRow | null = null;
				try {
					oldRow = ctrl.store.workspaces.get(cap.workspaceId);
				} catch {
					oldRow = null;
				}
				if (oldRow && !oldRow.released && oldRow.session === curSessForResume.id) {
					const nodeRow = ctrl.store.fleet.tryGetActive(oldRow.node);
					const found = ctrl.store.nodeState
						.allViewsReadonly()
						.get(oldRow.node)
						?.workspaces.find((w) => w.id === cap.workspaceId);
					const nodeFits =
						Boolean(nodeRow && ctrl.withOnline(nodeRow.node).online) &&
						ctrl.tunnel.isConnected(oldRow.node) &&
						(placement.node
							? nodeRow?.node.hostname === placement.node
							: !ctrl.store.cloud.isReserved(oldRow.node)) &&
						(!placement.kvm || supportsGuestKvm(nodeRow)) &&
						(placement.vmCpus === 0 || (nodeRow?.hb?.resources?.cpus ?? 0) >= placement.vmCpus) &&
						(placement.vmMemoryBytes === 0n ||
							(nodeRow?.hb?.resources?.memoryBytes ?? 0n) >= placement.vmMemoryBytes);
					if (
						nodeFits &&
						found &&
						found.captureId === cap.id &&
						found.captureBase &&
						(found.state === WorkspaceState.IDLE || found.state === WorkspaceState.ACTIVE)
					) {
						canReuse = true;
						reusableCaptureWsId = cap.workspaceId;
					}
				}
			}
			if (!canReuse) {
				checkKvmReplacement(project, req, "capture-resume");
				if (cap.workspaceId) {
					let oldRow: WorkspaceRow | null = null;
					try {
						oldRow = ctrl.store.workspaces.get(cap.workspaceId);
					} catch {
						oldRow = null;
					}
					if (oldRow && !oldRow.released) {
						await releaseFailedWorkspace(
							ctrl,
							cap.workspaceId,
							`capture ${cap.id} resumes in a new workspace`,
						);
					}
				}
				req.resumeCaptureTarget = clone(WorkspaceCaptureSchema, cap);
			}
		}
		if (req.fromSnapshot) {
			const snap = ctrl.store.snapshots.get(req.fromSnapshot);
			if (!snap || !snap.cell || snap.cell.cell === 0n || snap.cell.version === 0n) {
				throw hotbedError(
					ErrorCode.NotFound,
					`no workspace snapshot ${req.fromSnapshot}`,
				).withSuggestion("hotbed workspace snapshots lists available snapshots");
			}
			const placement = req.placement ?? create(PlacementSchema);
			if (snap.arch) {
				if (placement.arch && placement.arch !== snap.arch) {
					throw hotbedError(
						ErrorCode.InvalidArgs,
						`snapshot ${snap.id} is ${snap.arch}, which conflicts with --arch ${placement.arch}`,
					);
				}
				placement.arch = snap.arch;
			}
			if (snap.runtime) {
				if (requestedRt && requestedRt !== snap.runtime) {
					throw hotbedError(
						ErrorCode.InvalidArgs,
						`snapshot ${snap.id} uses runtime ${snap.runtime}, which conflicts with --runtime ${requestedRt}`,
					);
				}
				placement.runtime = snap.runtime;
			}
			req.placement = placement;
			req.fromSnapshotCell = clone(CladefsCellSchema, snap.cell);
			req.fromSnapshotMeta = snap.meta ? clone(WorkspaceCaptureMetaSchema, snap.meta) : undefined;
		}
		const skip = new Set<string>();
		// Nodes skipped as they said they had no room (NODES_BUSY): once no
		// other node can take the run, it waits for theirs, as for full nodes.
		const roomless = new Map<string, string>();
		// Workspaces whose automatic cold migration could not run during this
		// placement attempt (e.g. capturing, retiring VM, or transient EBUSY):
		// prevents tight retry loops hammering the source node and lets placement
		// immediately reuse the workspace in place or pick another path cleanly.
		const unmovableWs = new Set<string>();
		let lastErr: unknown = null;
		let capacityWaitStartedAt = 0;
		let capacityDeadline = 0;
		let effectiveQueueDeadline = queueDeadline?.atMs ?? 0;

		while (true) {
			const curSess = getSession();
			if (!req.throwaway && curSess) {
				const inFlightRace = ctrl.sessionRaces.get(curSess.id);
				if (inFlightRace) {
					await inFlightRace;
					if (signal?.aborted) throw hotbedError(ErrorCode.Internal, "placement canceled");
				}
			}
			const waitInFlightMigration = async (wsId: string): Promise<boolean> => {
				const inFlightMig = ctrl.activeMigrationPromises?.get(wsId);
				if (!inFlightMig) return false;
				const baseSliceMs = ctrl.migrationProgressWaitMs ?? MIGRATE_PROGRESS_WAIT_MS;
				// Bound inline wait for both attached and --detach calls so --detach
				// never hangs silently for minutes behind an in-flight migration (#20731).
				const waitSliceMs = req.waitForCapacity ? baseSliceMs : Math.min(baseSliceMs, 5_000);
				let done = false;
				const tracked = inFlightMig.finally(() => {
					done = true;
				});
				await Promise.race([tracked, sleepAbortable(waitSliceMs, signal)]);
				if (signal?.aborted) throw hotbedError(ErrorCode.Internal, "placement canceled");
				if (!done) {
					const rec = pendingMigrations(ctrl.store.meta)[wsId];
					throw movingWorkspaceBusyError(
						wsId,
						rec?.sourceHost || "source node",
						rec?.targetHost || "",
						rec,
						ctrl.now(),
					);
				}
				return true;
			};
			if (explicitWsId) {
				await waitInFlightMigration(explicitWsId);
			} else if (
				!req.throwaway &&
				!req.fresh &&
				!req.captureBase &&
				!req.resumeCapture &&
				!req.fromSnapshot &&
				curSess
			) {
				// Avoid forking a duplicate workspace while one of this session's
				// workspaces is already mid-migration (#20684).
				for (const wsId of curSess.workspaceIds) {
					if (await waitInFlightMigration(wsId)) break;
				}
			}
			const claimed = await claim(
				getSession,
				ensureSession,
				project,
				req,
				syncHost,
				skip,
				unmovableWs,
				signal,
				capacityWaitStartedAt,
				reusableCaptureWsId,
				ciWait,
			);
			if (claimed.err && roomless.size > 0) {
				claimed.allBusy = true;
				claimed.busyHosts = [...roomless.values()];
				claimed.fullHosts = [...roomless.values()];
				claimed.busyReasons = [...roomless.values()].map(
					(h) => `${h}: reported no room to admit workspace`,
				);
				for (const id of roomless.keys()) skip.delete(id);
				roomless.clear();
				lastErr = null;
			} else if (claimed.allBusy && roomless.size > 0) {
				// Include previously skipped roomless nodes in both the capacity wait
				// wakeups and the user-visible busy summary so no eligible node vanishes
				// while waiting.
				const extraHosts = [...roomless.values()].filter(
					(h) => !(claimed.busyHosts ?? []).includes(h),
				);
				claimed.busyHosts = [...(claimed.busyHosts ?? []), ...extraHosts];
				claimed.fullHosts = [...(claimed.fullHosts ?? []), ...extraHosts];
				claimed.busyReasons = [
					...(claimed.busyReasons ?? []),
					...extraHosts.map((h) => `${h}: reported no room to admit workspace`),
				];
				for (const id of roomless.keys()) skip.delete(id);
				roomless.clear();
				lastErr = null;
			}
			if (claimed.allBusy) {
				const hosts = claimed.busyHosts ?? [];
				const reasons = claimed.busyReasons ?? [];
				const waitFor = (ms: number): CapacityWait => ({
					session: getSession()?.id ?? "",
					arch: req.placement?.arch ?? "",
					hosts: claimed.fullHosts ?? [],
					untilMs: ctrl.now() + ms,
				});
				if (!req.waitForCapacity) {
					// Keep its place briefly so a human/agent retrying
					// `hotbed run --detach` can claim the next freed slot (#19101).
					turn?.retry(waitFor(15_000));
					// A CI job started by an elevated-priority session also holds room in
					// capacityWaiters so lower-priority interactive runs and worker queues
					// yield to it across its retry backoff (#20245). Scheduled CI has no
					// asking session and stays out.
					if (ciWait) {
						if (ciWait.sessionId && ctrl.capacityWaiters.priorityOf(ciWait.sessionId) > 0) {
							ctrl.capacityWaiters.set(
								ciWait.jobId,
								{
									session: ciWait.sessionId,
									arch: req.placement?.arch ?? "",
									hosts: claimed.fullHosts ?? [],
									untilMs: ctrl.now() + 3 * 60_000,
								},
								ciWait.jobId,
							);
						} else {
							ctrl.capacityWaiters.delete(ciWait.jobId);
						}
					}
					const notQueuedMsg =
						reasons.length > 0
							? `all eligible nodes are currently full (not queued):\n  ${reasons.join("\n  ")}`
							: `all eligible nodes are currently full (${hosts.join(", ")}) (not queued)`;
					throw hotbedError(ErrorCode.NodesBusy, notQueuedMsg, {
						retryable: true,
						suggestion:
							"retry shortly, or run attached (without --detach) so hotbed run waits for a node to free up",
					});
				}
				const busyMsg =
					reasons.length > 0
						? `all eligible nodes are currently full; queued at controller, waiting for capacity:\n  ${reasons.join("\n  ")}`
						: `all eligible nodes are currently full (${hosts.join(", ")}); queued at controller, waiting for any to free up`;
				const nowMs = Date.now();
				if (capacityWaitStartedAt === 0) {
					capacityWaitStartedAt = nowMs;
					if (effectiveQueueDeadline === 0) {
						effectiveQueueDeadline =
							capacityWaitStartedAt + (ctrl.maxQueueWaitMs || DEFAULT_QUEUE_LIMIT_MS);
					}
					capacityDeadline = Math.min(
						capacityWaitStartedAt +
							Math.min(CAPACITY_WAIT_MS, ctrl.placementWaitCapMs || CAPACITY_WAIT_MS),
						effectiveQueueDeadline,
					);
				}
				if (signal?.aborted) {
					throw hotbedError(ErrorCode.Internal, "placement canceled");
				}
				if (nowMs >= effectiveQueueDeadline) {
					if (claimed.transientOfflineErr) {
						throw claimed.transientOfflineErr;
					}
					throw queueExpiredError(queueDeadline?.limitMs ?? DEFAULT_QUEUE_LIMIT_MS);
				}
				if (nowMs >= capacityDeadline) {
					// Keep its place across the brief CLI retry gap.
					turn?.retry(waitFor(10_000));
					if (claimed.transientOfflineErr) {
						throw claimed.transientOfflineErr;
					}
					throw hotbedError(ErrorCode.NodesBusy, busyMsg, {
						retryable: true,
						suggestion: "hotbed run waits automatically until a node frees up",
					});
				}
				turn?.wait(waitFor(Math.max(10_000, capacityDeadline - nowMs + 10_000)));
				await waitCapacity(hosts, capacityDeadline, signal);
				continue;
			}
			if (claimed.err) {
				turn?.done(getSession()?.id ?? "");
				if (ciWait) ctrl.capacityWaiters.delete(ciWait.jobId);
				if (lastErr) throw lastErr;
				throw claimed.err;
			}
			const activeSess = ensureSession();
			turn?.done(activeSess.id);
			if (ciWait) ctrl.capacityWaiters.delete(ciWait.jobId);
			const node = claimed.node!;
			if (claimed.migrate) {
				const mig = claimed.migrate;
				const waitSliceMs = ctrl.migrationProgressWaitMs ?? MIGRATE_PROGRESS_WAIT_MS;
				try {
					const migAbort = new AbortController();
					const forwardAbort = () => migAbort.abort();
					signal?.addEventListener("abort", forwardAbort, { once: true });
					let settled = false;
					let migErr: unknown;
					const migPromise = migrateWorkspace(ctrl, mig.wsId, {
						targetNode: node.view.node.id,
						coldOnly: true,
						preCopyTimeoutMs: mig.explicit
							? undefined
							: (ctrl.autoMigrationPreCopyTimeoutMs ?? AUTO_PRECOPY_TIMEOUT_MS),
						signal: migAbort.signal,
					}).then(
						() => {
							settled = true;
						},
						(err) => {
							migErr = err;
							settled = true;
						},
					);
					await Promise.race([migPromise, sleepAbortable(waitSliceMs, signal)]);
					signal?.removeEventListener("abort", forwardAbort);
					if (signal?.aborted) {
						migAbort.abort();
						await migPromise;
						throw hotbedError(ErrorCode.Internal, "placement canceled");
					}
					if (!settled) {
						// Keep transferring in the background and report live progress
						// (for both attached runs and --detach) instead of hanging silently
						// on "waiting for workspace placement" for minutes (#20684, #20731).
						ctrl.waitUntil(
							migPromise.then(() => {
								if (migErr !== undefined) {
									ctrl.releaseNodeClaim?.(mig.wsId);
									ctrl.noteWorkspaceMigrationFailed?.(mig.wsId, node.view.node.id, ctrl.now());
									ctrl.store.daemonLogs?.log(
										DaemonLogLevel.WARN,
										"automatic workspace migration failed in background; keeping workspace on source",
										{
											workspace: mig.wsId,
											source: mig.sourceHost,
											target: node.host,
											err: fromUnknownError(migErr).message,
										},
										ctrl.now(),
									);
									return;
								}
								if (claimed.decision) {
									ctrl.store.fleet.addPlacement(claimed.decision, ctrl.now());
								}
							}),
						);
						throw movingWorkspaceBusyError(
							mig.wsId,
							mig.sourceHost,
							node.host,
							pendingMigrations(ctrl.store.meta)[mig.wsId],
							ctrl.now(),
						);
					}
					if (migErr !== undefined) {
						throw migErr;
					}
					if (claimed.decision) {
						ctrl.store.fleet.addPlacement(claimed.decision, ctrl.now());
					}
				} catch (err) {
					if (
						codeOf(err) === ErrorCode.NodesBusy &&
						err instanceof Error &&
						err.message.startsWith("moving workspace ")
					) {
						throw err;
					}
					ctrl.releaseNodeClaim?.(mig.wsId);
					if (signal?.aborted) throw err;
					const errCode = codeOf(err);
					const errMsg = err instanceof Error ? err.message : String(err);
					// If another caller is already migrating this exact workspace, await
					// that in-flight migration once before re-claiming (never busy-spin).
					if (errCode === ErrorCode.Conflict && errMsg.includes("already being migrated")) {
						const inflight = ctrl.activeMigrationPromises?.get(mig.wsId);
						if (inflight) {
							await inflight;
							if (signal?.aborted) throw err;
							continue;
						}
					}
					// If the target node rejected the migration due to lack of room
					// (NodesBusy), pass over that target and wait for capacity instead
					// of marking the workspace unmovable (#20288).
					if (errCode === ErrorCode.NodesBusy) {
						skip.add(node.view.node.id);
						roomless.set(node.view.node.id, node.host);
						lastErr = err;
						continue;
					}
					ctrl.noteWorkspaceMigrationFailed?.(mig.wsId, node.view.node.id, ctrl.now());
					ctrl.store.daemonLogs?.log(
						DaemonLogLevel.WARN,
						"automatic workspace migration skipped; keeping workspace on source",
						{
							workspace: mig.wsId,
							source: mig.sourceHost,
							target: node.host,
							err: errMsg,
						},
						ctrl.now(),
					);
					// Mark this workspace unmovable for the remainder of this placement
					// attempt so claim() never spins retrying the same failed move and
					// immediately falls back to reusing it on source (or placing cleanly).
					unmovableWs.add(mig.wsId);
					if (!explicitWsId) {
						continue;
					}
					// For explicit -w: if the source node itself fits the request without
					// moving, re-enter claim() to reuse the workspace in place; if the
					// caller required a move (e.g. --node target, --mem, or --vm-cpus too
					// large for source), fail with the migration error directly (#20288).
					const sourceView = ctrl.readonlyViews().find((nv) => nv.node.id === mig.sourceNodeId);
					const projectHosts = ctrl.store.projects.get?.(project)?.hosts ?? [];
					const effSourceOk =
						Boolean(sourceView) &&
						(!req.placement?.node || req.placement.node === mig.sourceHost) &&
						nodeFitsOnline(sourceView!, req.placement, projectHosts);
					if (effSourceOk) {
						continue;
					}
					throw err;
				}
				const ws = await getWorkspaceInternal(mig.wsId);
				const ready = await catchUpSetup(activeSess, ws, req.placement);
				ready.placement = claimed.decision;
				return ready;
			}
			if (!claimed.fwd) {
				const inflight = ctrl.creatingWS.get(node.mine);
				if (inflight) await inflight.promise;
				try {
					const ws = await getWorkspaceInternal(node.mine);
					if (ws.state === WorkspaceState.FAILED) {
						await releaseFailedWorkspace(ctrl, ws.id, "it failed");
						continue;
					}
					if (ws.state === WorkspaceState.RELEASED) {
						ctrl.store.workspaces.release(ws.id, ctrl.now(), "its node reported it released");
						continue;
					}
					const ready = await catchUpSetup(activeSess, ws, req.placement);
					ready.placement = claimed.decision;
					return ready;
				} catch (err) {
					if (codeOf(err) === ErrorCode.NotFound && !ctrl.creatingWS.has(node.mine)) {
						ctrl.store.workspaces.reconcileMissing(
							node.mine,
							ctrl.now(),
							"its node no longer has it (placement)",
						);
						continue;
					}
					throw err;
				}
			}

			if (claimed.runnerUp && claimed.decision) {
				const raced = await raceWorkspaces(
					activeSess,
					req,
					syncHost,
					node,
					claimed.fwd,
					claimed.runnerUp,
					claimed.runnerUpFwd,
					claimed.decision,
					capacityWaitStartedAt,
					signal,
				);
				if (raced.ws) return raced.ws;
				if (signal?.aborted || !raced.passedOver || raced.passedOver.length === 0) {
					throw raced.err;
				}
				for (const s of raced.passedOver) {
					skip.add(s.node.view.node.id);
					if (codeOf(s.err) === ErrorCode.NodesBusy) roomless.set(s.node.view.node.id, s.node.host);
				}
				lastErr = raced.err;
				continue;
			}

			try {
				const ws = await makeWorkspace(activeSess, node, claimed.fwd, signal);
				ws.placement = claimed.decision;
				return ws;
			} catch (err) {
				if (signal?.aborted || !passOver(err)) throw err;
				skip.add(node.view.node.id);
				if (codeOf(err) === ErrorCode.NodesBusy) roomless.set(node.view.node.id, node.host);
				lastErr = err;
			}
		}
	}

	function isWorkspaceBusyOnView(wsId: string, view: ReadonlyNodeView | undefined): boolean {
		if (!view) return false;
		for (const cmd of view.commands) {
			if (
				cmd.workspaceId === wsId &&
				(cmd.state === CommandState.RUNNING ||
					cmd.state === CommandState.QUEUED ||
					cmd.state === CommandState.PARKED ||
					cmd.state === CommandState.PAUSED)
			) {
				return true;
			}
		}
		return false;
	}

	function isWorkspaceBusy(
		wsId: string,
		found: Workspace | undefined,
		sourceView: ReadonlyNodeView | undefined,
	): boolean {
		return (
			ctrl.creatingWS.has(wsId) ||
			(ctrl.activeMigrations?.has(wsId) ?? false) ||
			found?.state === WorkspaceState.PREPARING ||
			found?.state === WorkspaceState.ACTIVE ||
			(found ? isWorkspaceSyncingCheckout(found) : false) ||
			isWorkspaceBusyOnView(wsId, sourceView) ||
			(ctrl.isWorkspaceBusyInController?.(wsId, sourceView, ctrl.now()) ?? false)
		);
	}

	type MoveAssessment =
		| { kind: "movable"; target: MovableWorkspace }
		| {
				kind: "transient";
				target: MovableWorkspace;
				reason: "source-offline" | "source-tunnel-disconnected" | "workspace-busy";
		  }
		| { kind: "unmovable" };

	function assessMovableWorkspace(
		w: WorkspaceRow,
		found: Workspace | undefined,
		sourceView: ReadonlyNodeView | undefined,
		unmovableWs?: ReadonlySet<string>,
		explicit = false,
	): MoveAssessment {
		if (w.throwaway || !sourceView) return { kind: "unmovable" };
		if (unmovableWs?.has(w.id)) return { kind: "unmovable" };
		const wsRuntime = found?.runtime || ctrl.creatingWS.get(w.id)?.runtime || "";
		if (wsRuntime && wsRuntime !== "vm") return { kind: "unmovable" };
		if (!found && !ctrl.creatingWS.has(w.id)) return { kind: "unmovable" };
		if (found?.captureBase) return { kind: "unmovable" };
		if (sourceView.hb?.cladefsStore?.mismatch) return { kind: "unmovable" };
		const res = sourceView.hb?.resources ?? sourceView.node.resources;
		const caps = res?.capabilities ?? [];
		if (!caps.includes("move")) return { kind: "unmovable" };
		if (sourceView.hb && !sourceView.hb.cladefsPeerAddr) return { kind: "unmovable" };
		const arch = found?.cladefsCell?.arch || res?.arch || "";
		if (!arch) return { kind: "unmovable" };
		// Read live exclusiveBytes from the node's latest heartbeat (matching
		// hydrateWorkspaceView/viewWorkspace): cached nodeState Workspace protos
		// only carry PushEvents snapshots (often 0n), which otherwise bypassed
		// AUTO_CROSS_SITE_MOVE_MAX_BYTES / AUTO_SAME_SITE_MOVE_MAX_BYTES.
		const hbWs = sourceView.hb?.workspaces.find((u) => u.id === w.id);
		const exclusiveBytes =
			hbWs && hbWs.exclusiveBytes > 0n ? hbWs.exclusiveBytes : (found?.exclusiveBytes ?? 0n);
		const target: MovableWorkspace = {
			wsId: w.id,
			sourceNodeId: sourceView.node.id,
			sourceHost: sourceView.node.hostname || sourceView.node.id,
			arch,
			os: res?.os ?? "",
			runtime: "vm",
			sourceSite: sourceView.hb?.cladefsPeerSite ?? "",
			exclusiveBytes,
			explicit,
			recentlyMoved:
				ctrl.wasWorkspaceMigratedRecently?.(w.id, ctrl.now(), MIGRATION_COOLDOWN_MS) ?? false,
			failedTargets: explicit
				? undefined
				: ctrl.failedMigrationTargets?.(w.id, ctrl.now(), FAILED_MIGRATION_COOLDOWN_MS),
		};
		if (!sourceView.online || !sourceView.hb) {
			return { kind: "transient", target, reason: "source-offline" };
		}
		if (sourceView.tunnelConnected === false) {
			return { kind: "transient", target, reason: "source-tunnel-disconnected" };
		}
		if (found?.state !== WorkspaceState.IDLE || isWorkspaceBusy(w.id, found, sourceView)) {
			return { kind: "transient", target, reason: "workspace-busy" };
		}
		return { kind: "movable", target };
	}

	function movableWorkspaceOf(
		w: WorkspaceRow,
		found: Workspace | undefined,
		sourceView: ReadonlyNodeView | undefined,
		unmovableWs?: ReadonlySet<string>,
	): MovableWorkspace | null {
		const a = assessMovableWorkspace(w, found, sourceView, unmovableWs);
		return a.kind === "movable" ? a.target : null;
	}

	async function claim(
		getSession: () => Session | null,
		ensureSession: () => Session,
		project: string,
		req: CreateWorkspaceRequest,
		syncHost: string,
		skip: Set<string>,
		unmovableWs: ReadonlySet<string>,
		signal?: AbortSignal,
		waitStartMs = 0,
		reusableCaptureWsId = "",
		ciWait?: CIPlacementWait,
	): Promise<{
		node?: Candidate;
		fwd?: CreateWorkspaceRequest;
		migrate?: MovableWorkspace;
		runnerUp?: Candidate;
		runnerUpFwd?: CreateWorkspaceRequest;
		decision?: PlacementDecision;
		allBusy?: boolean;
		busyHosts?: string[];
		busyReasons?: string[];
		fullHosts?: string[];
		transientOfflineErr?: unknown;
		err?: unknown;
	}> {
		const probed = new Map<string, Workspace | null>();
		while (true) {
			const step = await ctrl.withPlacementLock(() => {
				const cur = getSession();
				const p = ctrl.store.projects.get(project);
				const hosted = hostedProject(ctrl, p);
				if (
					req.repo &&
					!hosted.repos.some((r) => r.id === req.repo || r.aliasIds.includes(req.repo))
				) {
					throw hotbedError(
						ErrorCode.InvalidArgs,
						`session ${cur?.id || req.sessionId} works on project ${p.name}, which holds no repo ${req.repo}`,
					).withSuggestion(
						`hotbed project add ${p.name} --repo REMOTE adds the repo's remote to it; or start a session in a project that holds it (hotbed session start -p PROJECT)`,
					);
				}
				const reqRuntime = req.placement?.runtime || req.runtime || "";
				const runtimeMatches = (wsRuntime: string): boolean => {
					if (reqRuntime === "host") return wsRuntime === "host";
					if (!reqRuntime) return wsRuntime !== "host";
					return wsRuntime === "" || wsRuntime === reqRuntime;
				};
				const requiredCapability = req.resumeCaptureTarget
					? "capture-resume"
					: req.fromSnapshot
						? "snapshots"
						: req.baseImage
							? "base-image"
							: undefined;
				const held = cur ? ctrl.store.workspaces.ofSession(cur.id) : [];
				const nvs = ctrl.readonlyViews();
				const needRelease: Array<{ row: WorkspaceRow; reason: string }> = [];
				const needProbe: WorkspaceRow[] = [];
				const mine = new Map<string, Pick<Workspace, "id" | "state">>();
				const movableWithAge: Array<{ m: MovableWorkspace; lastActiveAt: bigint }> = [];
				const explicitWsId = req.id.trim();
				let placementForChoice = req.placement;
				let eligibleNvs = nvs.filter((nv) => !skip.has(nv.node.id));

				if (explicitWsId) {
					const sessId = cur?.id || req.sessionId;
					const targetRow = held.find((w) => w.id === explicitWsId);
					if (!targetRow) {
						let stored: WorkspaceRow | null = null;
						try {
							stored = ctrl.store.workspaces.get(explicitWsId);
						} catch {
							stored = null;
						}
						if (stored && stored.session === sessId && stored.released) {
							throw hotbedError(
								ErrorCode.NotFound,
								`workspace ${explicitWsId} is released${stored.releasedReason ? `: ${stored.releasedReason}` : ""}`,
							).withSuggestion("run again without -w for a new workspace");
						}
						throw hotbedError(
							ErrorCode.NotFound,
							`session ${sessId} has no workspace ${explicitWsId}`,
						).withSuggestion("hotbed session status lists the session's workspaces");
					}
					if (targetRow.throwaway) {
						throw hotbedError(
							ErrorCode.InvalidArgs,
							`workspace ${explicitWsId} is a throwaway (--fork): it goes once its command ends`,
						).withSuggestion(
							"run in the session's workspace instead: drop --fork from the first run, then -w its workspace",
						);
					}
					const found = findWSInViews(nvs, targetRow.id) ?? probed.get(targetRow.id) ?? undefined;
					if (!found && !ctrl.creatingWS.has(targetRow.id) && !probed.has(targetRow.id)) {
						return { kind: "reconcile" as const, needRelease: [], needProbe: [targetRow] };
					}
					if (found?.state === WorkspaceState.FAILED || found?.state === WorkspaceState.RELEASED) {
						const label = found.state === WorkspaceState.FAILED ? "failed" : "released";
						throw hotbedError(
							ErrorCode.NotFound,
							`workspace ${explicitWsId} is ${label}${found.reason ? `: ${found.reason}` : ""}`,
						).withSuggestion("run again without -w for a new workspace");
					}
					const wsRuntime = found?.runtime || ctrl.creatingWS.get(targetRow.id)?.runtime || "";
					if (reqRuntime && wsRuntime && reqRuntime !== wsRuntime) {
						throw hotbedError(
							ErrorCode.InvalidArgs,
							`workspace ${explicitWsId} uses runtime ${wsRuntime}, not --runtime ${reqRuntime}`,
						).withSuggestion("drop --runtime: -w selects the workspace");
					}
					const sourceView = nvs.find((nv) => nv.node.id === targetRow.node);
					const sourceHost = sourceView?.node.hostname || targetRow.node;
					const wsArch = found?.cladefsCell?.arch || sourceView?.hb?.resources?.arch || "";
					if (req.placement?.arch && wsArch && req.placement.arch !== wsArch) {
						throw hotbedError(
							ErrorCode.InvalidArgs,
							`workspace ${explicitWsId} is ${wsArch}, not --arch ${req.placement.arch}`,
						).withSuggestion("drop --arch: -w selects the workspace");
					}
					const eff = req.placement
						? clone(PlacementSchema, req.placement)
						: create(PlacementSchema);
					if (!eff.runtime && wsRuntime) eff.runtime = wsRuntime;
					if (!eff.arch && wsRuntime !== "host" && wsArch) eff.arch = wsArch;
					// Only bypass automatic move size caps and failed-target cooldowns
					// for `-w` when the caller explicitly asked for another `--node` or
					// the workspace's current node cannot satisfy the request (e.g.
					// draining, `--mem`, `--vm-cpus`, `--kvm`). When the source node
					// already fits, moving a >8 GiB workspace for mild CPU load balancing
					// stalls `hotbed run` for 5+ minutes (#20830).
					const sourceFitsOnline =
						Boolean(sourceView) &&
						(!eff.node || eff.node === sourceHost) &&
						nodeFitsOnline(sourceView!, eff, p.hosts, requiredCapability);
					const moveAssess = assessMovableWorkspace(
						targetRow,
						found,
						sourceView,
						unmovableWs,
						!sourceFitsOnline,
					);
					const structuralTarget = moveAssess.kind !== "unmovable" ? moveAssess.target : null;
					if (eff.node && eff.node !== sourceHost) {
						const namedView = nvs.find((nv) => nv.node.hostname === eff.node);
						if (!namedView) {
							throw hotbedError(
								ErrorCode.InvalidArgs,
								`no node is called ${eff.node}`,
							).withSuggestion(
								"hotbed nodes lists the nodes; prefer leaving --node unset so the controller picks",
							);
						}
						if (!structuralTarget) {
							throw hotbedError(
								ErrorCode.InvalidArgs,
								`workspace ${explicitWsId} is on ${sourceHost}, not --node ${eff.node}`,
							).withSuggestion("drop --node: -w says where it runs");
						}
						if (!canReceiveMove(namedView, structuralTarget)) {
							const namedArch = namedView.hb?.resources?.arch ?? "";
							if (namedArch && namedArch !== structuralTarget.arch) {
								throw hotbedError(
									ErrorCode.InvalidArgs,
									`workspace ${explicitWsId} is ${structuralTarget.arch} on ${sourceHost}, not ${namedArch} on --node ${eff.node}`,
								).withSuggestion("drop --node: -w selects the workspace");
							}
							throw hotbedError(
								ErrorCode.InvalidArgs,
								`workspace ${explicitWsId} on ${sourceHost} cannot move to --node ${eff.node}`,
							).withSuggestion("drop --node: -w selects the workspace");
						}
					}
					mine.set(targetRow.node, {
						id: targetRow.id,
						state:
							found?.state ??
							(ctrl.creatingWS.has(targetRow.id)
								? WorkspaceState.PREPARING
								: WorkspaceState.UNSPECIFIED),
					});
					if (moveAssess.kind === "movable") {
						movableWithAge.push({ m: moveAssess.target, lastActiveAt: found?.lastActiveAt ?? 0n });
						eligibleNvs = eligibleNvs.filter(
							(nv) => nv.node.id === targetRow.node || canReceiveMove(nv, moveAssess.target),
						);
					} else if (moveAssess.kind === "transient") {
						// Structurally movable workspace whose source is momentarily
						// unreachable (e.g. tunnel reconnecting after a controller deploy)
						// or busy: do not pin to sourceHost and permanently reject against
						// a too-small source when a valid target exists (#20288).
						const moveEligibleNvs = eligibleNvs.filter(
							(nv) => nv.node.id === targetRow.node || canReceiveMove(nv, moveAssess.target),
						);
						const scopedMoveNvs = eff.node
							? moveEligibleNvs.filter((nv) => nv.node.hostname === eff.node)
							: moveEligibleNvs;
						const anyFits = scopedMoveNvs.some((nv) =>
							nodeFitsOnline(nv, eff, p.hosts, requiredCapability),
						);
						if (moveAssess.reason === "source-tunnel-disconnected") {
							if (anyFits) {
								return {
									kind: "done" as const,
									allBusy: true,
									busyHosts: [sourceHost],
									busyReasons: [`${sourceHost}: tunnel disconnected`],
									fullHosts: [],
								};
							}
							eligibleNvs = moveEligibleNvs;
						} else if (moveAssess.reason === "source-offline") {
							if (anyFits) {
								const offlineErr = hotbedError(
									ErrorCode.WorkerUnreachable,
									`workspace ${explicitWsId} is on ${sourceHost}, which is offline`,
									{
										retryable: true,
										suggestion:
											"wait for the node to reconnect, or drop -w to place on another node",
									},
								);
								if (waitStartMs > 0) {
									return {
										kind: "done" as const,
										allBusy: true,
										busyHosts: [sourceHost],
										busyReasons: [offlineErr.message],
										transientOfflineErr: offlineErr,
									};
								}
								return { kind: "done" as const, err: offlineErr };
							}
							eligibleNvs = moveEligibleNvs;
						} else {
							// workspace-busy: reuse in place on source when source fits; if
							// source does not fit (e.g. --mem exceeds source RAM) and another
							// move target does, wait for the workspace to become idle to move.
							const sourceFits =
								Boolean(sourceView) &&
								(!eff.node || eff.node === sourceHost) &&
								nodeFitsOnline(sourceView!, eff, p.hosts, requiredCapability);
							if (sourceFits) {
								if (!eff.node && !ctrl.store.cloud.isReserved(targetRow.node)) {
									eff.node = sourceHost;
								}
								eligibleNvs = eligibleNvs.filter((nv) => nv.node.id === targetRow.node);
							} else if (anyFits) {
								return {
									kind: "done" as const,
									allBusy: true,
									busyHosts: [sourceHost],
									busyReasons: [
										`${sourceHost}: workspace ${explicitWsId} is busy; waiting for it to become idle to move`,
									],
									fullHosts: [],
								};
							} else {
								eligibleNvs = moveEligibleNvs;
							}
						}
					} else {
						// Not a reserved node: the run has to name that one itself.
						if (!eff.node && !ctrl.store.cloud.isReserved(targetRow.node)) eff.node = sourceHost;
						eligibleNvs = eligibleNvs.filter((nv) => nv.node.id === targetRow.node);
					}
					placementForChoice = eff;
				} else if (!req.throwaway && !req.fromSnapshot) {
					// A throwaway run (--fork) or snapshot fork (--from-snapshot) always
					// creates a new workspace alongside any existing session workspaces
					// without reusing, moving, or releasing them.
					const canAutoMove = !req.fresh && !req.resumeCapture && !req.captureBase;
					for (const w of held) {
						const found = findWSInViews(nvs, w.id) ?? probed.get(w.id) ?? undefined;
						if (found?.state === WorkspaceState.FAILED) {
							needRelease.push({ row: w, reason: "it failed" });
							continue;
						}
						if (!found && !ctrl.creatingWS.has(w.id) && !probed.has(w.id)) {
							needProbe.push(w);
							continue;
						}
						const wsRuntime = found?.runtime || ctrl.creatingWS.get(w.id)?.runtime || "";
						if (!runtimeMatches(wsRuntime)) {
							continue;
						}
						// --fresh, --resume-capture, or explicit --capture-base on an existing
						// non-resumable workspace replaces an idle one so the run starts on the
						// requested cell. Never release a busy workspace out from under live
						// commands, syncs, migrations, or another concurrent placement: leave it
						// running and create the new workspace beside it.
						if (
							!w.throwaway &&
							w.id !== reusableCaptureWsId &&
							(req.fresh ||
								Boolean(req.resumeCapture) ||
								(req.captureBase && (!found?.captureBase || !found?.captureId)))
						) {
							const sourceView = nvs.find((nv) => nv.node.id === w.node);
							if (isWorkspaceBusy(w.id, found, sourceView)) continue;
							needRelease.push({
								row: w,
								reason: `a ${replaceWhy(req)} placement in session ${cur!.id} replaced it`,
							});
							continue;
						}
						// A throwaway workspace is no one's to run in again.
						if (!w.throwaway) {
							mine.set(w.node, {
								id: w.id,
								state:
									found?.state ??
									(ctrl.creatingWS.has(w.id)
										? WorkspaceState.PREPARING
										: WorkspaceState.UNSPECIFIED),
							});
							if (canAutoMove) {
								const sourceView = nvs.find((nv) => nv.node.id === w.node);
								const m = movableWorkspaceOf(w, found, sourceView, unmovableWs);
								if (m) {
									movableWithAge.push({ m, lastActiveAt: found?.lastActiveAt ?? 0n });
								}
							}
						}
					}
					if (needRelease.length > 0 || needProbe.length > 0) {
						if (needRelease.length) checkKvmReplacement(project, req, requiredCapability);
						return { kind: "reconcile" as const, needRelease, needProbe };
					}
				}
				movableWithAge.sort((a, b) =>
					b.lastActiveAt > a.lastActiveAt ? 1 : b.lastActiveAt < a.lastActiveAt ? -1 : 0,
				);
				const movable = movableWithAge.map((x) => x.m);
				const reqRuntimeForWarm = placementForChoice?.runtime ?? "";
				const pendingByNode = ctrl.pendingNodeResources?.(eligibleNvs, ctrl.now());
				// Its priority as it is now: it may have changed while the run waited.
				const { capacityWaiters } = ctrl;
				const prioritySessionId = cur?.id || ciWait?.sessionId || "";
				const priority = capacityWaiters.priorityOf(prioritySessionId);
				const cs = buildCandidates(
					eligibleNvs,
					p.name,
					mine,
					(arch, runtimes) => {
						const targetRuntimes = reqRuntimeForWarm
							? runtimes.includes(reqRuntimeForWarm)
								? [reqRuntimeForWarm]
								: []
							: runtimes;
						return targetRuntimes.some((rt) =>
							ctrl.store.cladefs.hasSharedBase(
								p.name,
								arch,
								ctrl.cladefsTenantId,
								rt,
								p.scratchEpoch,
							),
						);
					},
					p.scratchEpoch,
					pendingByNode,
					movable,
					(cmd) => capacityWaiters.priorityOf(cmd.sessionId) < priority,
					ctrl.now(),
				);
				for (const c of cs) {
					c.keptFor = capacityWaiters.keptFor(c.host, prioritySessionId);
				}
				const {
					chosen,
					runnerUp: rawRunnerUp,
					raceImmediate,
					allBusy,
					busyHosts,
					busyReasons,
					fullHosts,
					why,
					err,
				} = chooseCandidate(cs, placementForChoice, p.hosts, req.syncDir !== "", {
					waitForCapacity: req.waitForCapacity,
					ciWait,
					requiredCapability,
				});
				// Never race explicit capture creations or resumes across two nodes: a
				// single persistent bucket cell owns the capture lineage.
				const runnerUp = req.captureBase || req.resumeCapture ? undefined : rawRunnerUp;
				if (allBusy) {
					return { kind: "done" as const, allBusy: true, busyHosts, busyReasons, fullHosts };
				}
				// Already parked waiting for capacity when every eligible node blinked
				// offline (retryable WorkerUnreachable: offline-but-registered nodes
				// still fit the requirements): stay in waitCapacity until a worker
				// beats back or capacityDeadline expires instead of refusing mid-wait
				// (#17500).
				if (waitStartMs > 0 && err && err.code === ErrorCode.WorkerUnreachable && err.retryable) {
					return {
						kind: "done" as const,
						allBusy: true,
						busyHosts: [],
						busyReasons: [err.message],
						transientOfflineErr: err,
					};
				}
				const waitSuffix = formatWaitSuffix(waitStartMs);
				const moveWhy =
					chosen?.moveFrom && !err
						? `moved workspace ${chosen.moveFrom.wsId} from ${chosen.moveFrom.sourceHost} to ${chosen.host} (${why})`
						: why;
				const d = buildPlacementDecision(
					cs,
					placementForChoice,
					p.hosts,
					chosen,
					runnerUp ? moveWhy : moveWhy + waitSuffix,
					err,
					{
						noSync: req.syncDir === "",
						throwaway: req.throwaway,
						requiredCapability,
					},
				);
				d.sessionId = cur?.id || req.sessionId;
				d.project = p.name;
				d.repo = req.repo;
				if (err || !chosen) {
					if (!runnerUp) {
						ctrl.store.fleet.addPlacement(d, ctrl.now());
					}
					return { kind: "done" as const, decision: d, err };
				}
				// Placement succeeded: create the lazy session now (never on NodesBusy
				// or placement rejection) before recording the decision and allocating.
				const activeSess = ensureSession();
				d.sessionId = activeSess.id;
				req.sessionId = activeSess.id;
				if (!runnerUp && !chosen.moveFrom) {
					ctrl.store.fleet.addPlacement(d, ctrl.now());
				}
				if (chosen.mine) {
					const memClaim =
						(placementForChoice?.memoryLowBytes ?? 0n) > 0n
							? placementForChoice!.memoryLowBytes
							: (placementForChoice?.memoryEstimateBytes ?? 0n);
					if (memClaim > 0n && !chosen.mineBusy) {
						ctrl.reserveNodeClaim?.(
							chosen.mine,
							chosen.view.node.id,
							memClaim,
							0n,
							ctrl.now(),
							15_000,
						);
					}
					return { kind: "done" as const, node: chosen, decision: d };
				}
				if (chosen.moveFrom) {
					const memClaim =
						(placementForChoice?.memoryLowBytes ?? 0n) > 0n
							? placementForChoice!.memoryLowBytes
							: (placementForChoice?.memoryEstimateBytes ?? 0n);
					if (memClaim > 0n) {
						ctrl.reserveNodeClaim?.(
							chosen.moveFrom.wsId,
							chosen.view.node.id,
							memClaim,
							0n,
							ctrl.now(),
							15_000,
						);
					}
					return { kind: "done" as const, node: chosen, migrate: chosen.moveFrom, decision: d };
				}
				const ciMaxDefaultVmCpus = ciWait?.maxDefaultVmCpus ?? 0;
				const fwd = allocateWorkspaceLocked(
					activeSess,
					p.name,
					hosted,
					chosen,
					req,
					syncHost,
					ciMaxDefaultVmCpus,
				);
				let runnerUpFwd: CreateWorkspaceRequest | undefined;
				if (runnerUp && raceImmediate) {
					runnerUpFwd = allocateWorkspaceLocked(
						activeSess,
						p.name,
						hosted,
						runnerUp,
						req,
						syncHost,
						ciMaxDefaultVmCpus,
					);
				}
				return {
					kind: "done" as const,
					node: chosen,
					fwd,
					runnerUp,
					runnerUpFwd,
					decision: d,
				};
			});

			if (step.kind === "done") {
				return step;
			}
			for (const { row, reason } of step.needRelease) {
				await releaseFailedWorkspace(ctrl, row.id, reason);
			}
			for (const w of step.needProbe) {
				probed.set(w.id, null);
				try {
					const { host } = ensureOnlineWorker(w.node);
					const gws = await ctrl.tunnel.callUnary(
						w.node,
						host,
						"/hotbed.v1.WorkspaceService/GetWorkspace",
						GetWorkspaceRequestSchema,
						create(GetWorkspaceRequestSchema, { id: w.id }),
						WorkspaceSchema,
						WORKER_PROBE_TIMEOUT_MS,
					);
					probed.set(w.id, gws);
					if (gws.state === WorkspaceState.FAILED) {
						await releaseFailedWorkspace(ctrl, w.id, "it failed");
					} else if (gws.state === WorkspaceState.RELEASED) {
						ctrl.store.workspaces.release(w.id, ctrl.now(), "its node reported it released");
					}
				} catch (err) {
					if (codeOf(err) === ErrorCode.NotFound) {
						ctrl.store.workspaces.reconcileMissing(
							w.id,
							ctrl.now(),
							"its node no longer has it (placement)",
						);
					}
				}
			}
			if (signal?.aborted) {
				throw hotbedError(ErrorCode.Internal, "placement canceled");
			}
		}
	}

	async function makeWorkspace(
		sess: Session,
		node: Candidate,
		fwd: CreateWorkspaceRequest,
		signal?: AbortSignal,
	): Promise<Workspace> {
		try {
			const { host } = ensureOnlineWorker(node.view.node.id);
			let ws: Workspace;
			try {
				ws = await ctrl.tunnel.callUnary(
					node.view.node.id,
					host,
					"/hotbed.v1.WorkspaceService/CreateWorkspace",
					CreateWorkspaceRequestSchema,
					fwd,
					WorkspaceSchema,
					120_000,
					signal,
				);
			} catch (err) {
				ctrl.releaseNodeClaim(fwd.id);
				ctrl.clearBaseCaptureForWorkspace(fwd.id);
				if (fwd.captureId && !fwd.resumeCaptureTarget) {
					ctrl.store.captures.removeUnallocated(fwd.captureId);
				}
				if (signal?.aborted) {
					// The worker may still finish creating the workspace after we aborted
					// the RPC; mark it released instead of dropping the row so toRelease()
					// reaps it on the worker's next heartbeat.
					ctrl.store.workspaces.release(fwd.id, ctrl.now(), "its creation was canceled");
				} else {
					ctrl.store.workspaces.drop(fwd.id);
				}
				throw fromWorkerError(node.host, err);
			}
			ctrl.store.workspaces.noteCreated(fwd.id, ws.nodeEpoch, ws.createdSeq);
			const wRow = ctrl.store.workspaces.get(fwd.id);
			const sessNow = ctrl.store.sessions.tryGet(sess.id);
			if (wRow.released || (sessNow && sessNow.endedAt !== undefined)) {
				try {
					await ctrl.tunnel.callUnary(
						node.view.node.id,
						host,
						"/hotbed.v1.WorkspaceService/ReleaseWorkspace",
						ReleaseWorkspaceRequestSchema,
						create(ReleaseWorkspaceRequestSchema, { id: fwd.id }),
						ReleaseWorkspaceResponseSchema,
						WORKER_RPC_TIMEOUT_MS,
					);
				} catch {
					// Worker's next heartbeat picks up the released workspace row via toRelease().
				}
				ctrl.store.workspaces.release(
					fwd.id,
					ctrl.now(),
					`session ${sess.id} ended as it was made`,
				);
				ctrl.releaseNodeClaim(fwd.id);
				if (sessNow && sessNow.endedAt !== undefined) {
					throw sessionEndedError(sess.id, sessNow.endReason);
				}
				// Released while the worker made it: the row says by whom.
				throw workspaceReleasedError(ctrl.store.workspaces.get(fwd.id));
			}
			ws.node = node.host;
			ws.project = sess.project;
			if (ws.captureId && ws.captureBase && ws.cladefsCell && ws.cladefsCell.cell > 0n) {
				const arch = node.view.hb?.resources?.arch ?? node.view.node.resources?.arch ?? "";
				ctrl.store.captures.syncFromWorkspace(ws, node.view.node.id, arch, ctrl.now());
			}
			return ws;
		} finally {
			ctrl.unmarkCreatingWS(fwd.id);
		}
	}

	async function createWhenFree(
		req: CreateWorkspaceRequest,
		{ signal, ciWait, lazySession, queue }: CreateWhenFreeOptions = {},
	): Promise<Workspace> {
		const waitMs = queue
			? queue.sinceMs + queue.limitMs - ctrl.now()
			: ctrl.maxQueueWaitMs || DEFAULT_QUEUE_LIMIT_MS;
		const queueDeadline: QueueDeadline = {
			atMs: Date.now() + waitMs,
			limitMs: queue?.limitMs ?? DEFAULT_QUEUE_LIMIT_MS,
		};
		while (true) {
			// Before placing, not only once it finds no room: a start resumed
			// after its limit passed does not run however free the nodes are.
			// One that waited to its limit still takes room found on its last look.
			if (Date.now() >= queueDeadline.atMs) throw queueExpiredError(queueDeadline.limitMs);
			try {
				return await createWorkspaceInternal(req, "", signal, queueDeadline, ciWait, lazySession);
			} catch (err) {
				// Non-blocking callers (e.g. CI dispatch with waitForCapacity: false) manage
				// their own persistent queue + alarm backoff; return NodesBusy immediately
				// instead of parking for minutes until signal abort ("placement canceled")
				// and starving smaller queued jobs behind them (board #17013).
				if (!req.waitForCapacity || signal?.aborted || codeOf(err) !== ErrorCode.NodesBusy) {
					throw err;
				}
			}
		}
	}

	async function runCommandInternal(req: RunCommandRequest): Promise<Command> {
		const fwd = clone(RunCommandRequestSchema, req);
		fwd.description = checkCommandDescription(fwd.description);
		if (!fwd.id) fwd.id = newCommandId(fwd.description);
		return onWorkspaceNode(req.workspaceId, (at) => sendCommand(fwd, at, req.id !== ""), moveOver);
	}

	/** Sends run `fwd` to the worker its workspace is on; `named` when its caller chose its ID, and so may be sending it again. */
	async function sendCommand(
		fwd: RunCommandRequest,
		{ host, row, project }: ReturnType<typeof workspaceOf>,
		named: boolean,
	): Promise<Command> {
		if (hasOutputFilter(fwd.filter)) {
			requireCapability(
				row.node,
				host,
				OUTPUT_FILTER_CAPABILITY,
				"output filters (--grep, --exclude, --head, --tail)",
			);
		}
		// Only publish confirmed commands. A worker event may register a command
		// while its RPC is in flight. Losing the reply must never erase that route.
		const register = () => {
			ctrl.store.commands.add(fwd.id, row.session, row.node, row.id, ctrl.now());
			ctrl.noteRecentWorkspaceCommand(row.id, fwd.id, ctrl.now());
		};
		ctrl.noteSessionWork(row.session);
		const endCmd = ctrl.beginWorkspaceCommand(row.id, row.node);
		try {
			const cmd = await ctrl.tunnel.callUnary(
				row.node,
				host,
				"/hotbed.v1.WorkspaceService/RunCommand",
				RunCommandRequestSchema,
				fwd,
				CommandSchema,
				WORKER_RPC_TIMEOUT_MS,
			);
			register();
			cmd.project = project;
			return cmd;
		} catch (err) {
			const failure = fromWorkerError(host, err);
			if (failure.code === ErrorCode.Conflict && named) {
				// A retry can beat the queued event. Restore routing for GetCommand
				// and output only if this worker confirms the original workspace.
				const existing = await ctrl.tunnel
					.callUnary(
						row.node,
						host,
						"/hotbed.v1.WorkspaceService/GetCommand",
						GetCommandRequestSchema,
						create(GetCommandRequestSchema, { id: fwd.id }),
						CommandSchema,
						WORKER_RPC_TIMEOUT_MS,
					)
					.catch((lookupErr: unknown) => {
						const lookupFailure = fromWorkerError(host, lookupErr);
						if (isUnreachable(lookupFailure)) throw lookupFailure;
						return undefined;
					});
				if (
					existing?.id === fwd.id &&
					existing.workspaceId === row.id &&
					existing.sessionId === row.session
				)
					register();
			}
			throw failure;
		} finally {
			endCmd();
		}
	}

	async function byHand(
		id: string,
		reqSession: string,
		diagnose: boolean,
		procedure: string,
		call: (nodeId: string, host: string, timeoutMs: number) => Promise<Command>,
	): Promise<Command> {
		const route = ctrl.store.commands.lookup(id);
		if (reqSession && reqSession !== route.session) {
			throw hotbedError(ErrorCode.NotFound, `session ${reqSession} has no command ${id}`);
		}
		if (route.session) ctrl.store.sessions.touch(route.session, ctrl.now());
		const { host } = ensureOnlineWorker(route.node);
		const timeout = diagnose ? DIAGNOSE_RPC_TIMEOUT_MS : WORKER_RPC_TIMEOUT_MS;
		try {
			const res = await call(route.node, host, timeout);
			if (route.session) {
				const sess = ctrl.store.sessions.tryGet(route.session);
				if (sess) res.project = sess.project;
			}
			return res;
		} catch (err) {
			throw fromWorkerError(host, err);
		}
	}

	function notifyExternalIntervention(
		kind: "stop" | "pause",
		reqSession: string,
		callerHost: string,
		comment: string,
		cmd: Command,
	): void {
		if (!ctrl.questionBridge || !cmd.sessionId || reqSession === cmd.sessionId) {
			return;
		}
		const sess = ctrl.store.sessions.tryGet(cmd.sessionId);
		if (!sess?.t3codeThreadId) {
			return;
		}
		const last =
			cmd.interventions.length > 0 ? cmd.interventions[cmd.interventions.length - 1] : undefined;
		const by = last?.by?.session
			? `session ${last.by.session}${last.by.host ? ` on ${last.by.host}` : ""}`
			: last?.by?.host || callerHost || "user";
		ctrl.questionBridge.broadcastIntervention({
			commandId: cmd.id,
			seq: last?.seq ?? 1,
			kind,
			sessionId: cmd.sessionId,
			t3codeThreadId: sess.t3codeThreadId,
			argv: cmd.argv,
			by,
			comment: last?.comment || comment || "",
			diagnosed: Boolean(last?.diagnosed),
			at: Number(last?.by?.at ?? BigInt(ctrl.now())),
		});
	}

	async function stopCommandInternal(req: StopCommandRequest): Promise<Command> {
		const fwd = clone(StopCommandRequestSchema, req);
		fwd.host = "";
		fwd.internal = true;
		if (!fwd.reason) fwd.reason = "stopped by controller";
		return byHand(
			fwd.id,
			"",
			fwd.diagnose,
			"/hotbed.v1.WorkspaceService/StopCommand",
			(nodeId, host, t) =>
				ctrl.tunnel.callUnary(
					nodeId,
					host,
					"/hotbed.v1.WorkspaceService/StopCommand",
					StopCommandRequestSchema,
					fwd,
					CommandSchema,
					t,
				),
		);
	}

	/** Refuses to anyone else what the controller asks of workers to move a workspace. */
	const stepOfMove = (rpc: string) => (): never => {
		throw hotbedError(
			ErrorCode.NotAuthorized,
			`WorkspaceService.${rpc} is an internal controller-to-worker RPC`,
		).withSuggestion("run `hotbed workspace migrate` or `hotbed node drain` instead");
	};

	const impl: ServiceImpl<typeof WorkspaceService> = {
		async createWorkspace(req, ctx) {
			const caller = getCaller(ctx.values);
			return createWorkspaceInternal(req, caller.hostname, ctx.signal);
		},

		async getWorkspace(req) {
			return getWorkspaceInternal(req.id);
		},

		async *watchWorkspace(req, ctx) {
			const { host, row } = workspaceOf(req.id);
			const nodeRow = ctrl.store.fleet.get(row.node);
			const arch = nodeRow.hb?.resources?.arch ?? nodeRow.node.resources?.arch ?? "";
			try {
				for await (const ws of ctrl.tunnel.callServerStream(
					row.node,
					host,
					"/hotbed.v1.WorkspaceService/WatchWorkspace",
					WatchWorkspaceRequestSchema,
					req,
					WorkspaceSchema,
					ctx.signal,
					(headers) => {
						const progress = headers["Hotbed-Progress"];
						if (progress) ctx.responseHeader.set("Hotbed-Progress", progress);
					},
				)) {
					if (ws.captureId && ws.captureBase && ws.cladefsCell && ws.cladefsCell.cell > 0n) {
						ctrl.store.captures.syncFromWorkspace(ws, row.node, arch, ctrl.now());
					}
					yield ws;
				}
			} catch (err) {
				throw fromWorkerError(host, err);
			}
		},

		async listWorkspaces(req) {
			const sess = req.sessionId ? ctrl.store.sessions.live(req.sessionId, ctrl.now()) : null;
			const filterProject = req.project ? ctrl.store.projects.get(req.project).name : "";
			const nvs = ctrl.readonlyViews();
			const viewIds: string[] = [];
			const sessIds: string[] = [];
			for (const nv of nvs) {
				for (const ws of nv.workspaces) {
					if (ws.state !== WorkspaceState.RELEASED) {
						viewIds.push(ws.id);
						if (ws.sessionId) sessIds.push(ws.sessionId);
					}
				}
			}
			const releasedWS = ctrl.store.workspaces.released(viewIds);
			const sessProj = ctrl.store.sessions.projectsFor(sessIds);
			const pendingMigs = pendingMigrations(ctrl.store.meta);
			const out: Workspace[] = [];
			const seen = new Set<string>();
			for (const nv of nvs) {
				const wsUsage =
					nv.online && nv.hb && nv.hb.workspaces.length > 0
						? new Map(nv.hb.workspaces.map((u) => [u.id, u]))
						: undefined;
				for (const ws of nv.workspaces) {
					if (ws.state === WorkspaceState.RELEASED || releasedWS.has(ws.id)) continue;
					if (req.sessionId && ws.sessionId !== req.sessionId) continue;
					const proj = sessProj.get(ws.sessionId) || ws.project;
					if (filterProject && proj !== filterProject) continue;
					out.push(
						annotateMigrationReason(
							hydrateWorkspaceView(ws, nv, proj, wsUsage),
							pendingMigs,
							ctrl.now(),
						),
					);
					seen.add(ws.id);
				}
			}
			const missingIds = (sess?.workspaceIds ?? []).filter((id) => !seen.has(id));
			if (missingIds.length > 0) {
				const fetched = await Promise.all(
					missingIds.map(async (id) => {
						try {
							return await getWorkspaceInternal(id);
						} catch (err) {
							if (codeOf(err) === ErrorCode.NotFound && !ctrl.creatingWS.has(id)) {
								ctrl.store.workspaces.reconcileMissing(
									id,
									ctrl.now(),
									"its node no longer has it (workspace list)",
								);
							}
							return null;
						}
					}),
				);
				for (const ws of fetched) {
					if (!ws) continue;
					if (filterProject && ws.project !== filterProject) continue;
					out.push(ws);
				}
			}
			out.sort((a, b) => Number(a.createdAt - b.createdAt));
			return create(ListWorkspacesResponseSchema, { workspaces: out });
		},

		async releaseWorkspace(req, ctx) {
			workspaceOf(req.id);
			const caller = getCaller(ctx.values);
			await ctrl.releaseWorkspace(
				req.id,
				`released on request by ${caller.login || caller.hostname || "a client"}`,
			);
			return create(ReleaseWorkspaceResponseSchema);
		},

		async sync(reqs, ctx) {
			// The first message names the workspace; the rest are its
			// bundles' bytes, passed on as they come (or streamed from R2 when
			// header.r2BundleId names a staged multipart upload).
			const it = reqs[Symbol.asyncIterator]();
			const first = await it.next();
			if (first.done || first.value.msg.case !== "header") {
				throw hotbedError(ErrorCode.InvalidArgs, "a sync starts with its header");
			}
			const head = first.value;
			const header = first.value.msg.value;
			await moveOver(header.workspaceId);
			const { host, row } = workspaceOf(header.workspaceId);
			ctrl.noteSessionWork(row.session);
			const endWork = ctrl.beginActiveSessionWork(row.session);
			const endSync = ctrl.beginWorkspaceSync?.(header.workspaceId, row.node);

			const stagedId = header.r2BundleId.trim();
			let stagedKey = "";
			let stagedObj: R2ObjectBody | null = null;
			let syncOk = false;
			// Whether the client will send this sync again, staged bundle and all.
			let willRetry = false;
			try {
				if (stagedId) {
					if (!SAFE_SYNC_BUNDLE_ID_RE.test(stagedId)) {
						throw hotbedError(ErrorCode.InvalidArgs, "invalid r2_bundle_id");
					}
					if (!bucket) {
						throw hotbedError(
							ErrorCode.Conflict,
							"R2 staging bucket is not configured on this controller",
						);
					}
					stagedKey = syncBundleR2Key(ctrl.clusterId, stagedId);
					stagedObj = await bucket.get(stagedKey);
					if (!stagedObj) {
						throw hotbedError(ErrorCode.NotFound, `staged sync bundle ${stagedId} not found in R2`);
					}
				}

				if (header.repoFiles && header.repo) {
					ctrl.store.projects.updateRepoFingerprint({ repoId: header.repo }, header.repoFiles);
				}

				// Clear r2BundleId before forwarding so old and new workers alike see a
				// standard SyncHeader followed by 256 KiB chunk frames.
				const forwardedHead = stagedId
					? create(SyncRequestSchema, {
							msg: {
								case: "header",
								value: { ...header, r2BundleId: "" },
							},
						})
					: head;

				async function* all() {
					yield forwardedHead;
					if (stagedObj) {
						// Drain any trailing client stream messages (should be none).
						for (let r = await it.next(); !r.done; r = await it.next()) {
							// ignore
						}
						const reader = stagedObj.body.getReader();
						const chunkSize = 256 << 10;
						const onAbort = () => {
							void reader.cancel().catch(() => {});
						};
						ctx.signal?.addEventListener("abort", onAbort, { once: true });
						try {
							while (!ctx.signal?.aborted) {
								const { done, value } = await reader.read();
								if (done || ctx.signal?.aborted) break;
								for (let off = 0; off < value.byteLength; off += chunkSize) {
									if (ctx.signal?.aborted) break;
									const slice = value.subarray(off, Math.min(off + chunkSize, value.byteLength));
									yield create(SyncRequestSchema, {
										msg: { case: "chunk", value: slice },
									});
								}
							}
						} finally {
							ctx.signal?.removeEventListener("abort", onAbort);
							void reader.cancel().catch(() => {});
							reader.releaseLock();
						}
						return;
					}
					for (let r = await it.next(); !r.done; r = await it.next()) yield r.value;
				}
				try {
					const res = await ctrl.tunnel.callClientStream(
						row.node,
						host,
						"/hotbed.v1.WorkspaceService/Sync",
						SyncRequestSchema,
						all(),
						SyncResponseSchema,
						SYNC_RPC_TIMEOUT_MS,
						ctx.signal,
					);
					if (res.setupCommand) {
						// Register the worker-started setup command immediately so callers
						// (e.g. `hotbed step add` or `hotbed logs`) can attach to it right
						// after Sync returns without racing asynchronous PushEvents delivery.
						ctrl.store.commands.add(res.setupCommand, row.session, row.node, row.id, ctrl.now());
					}
					syncOk = true;
					return res;
				} catch (err) {
					let failure = fromWorkerError(host, err);
					// The client's stream is read once, so a sync a move refuses
					// cannot be sent on from here: its client sends it again, as
					// it does whenever the worker is out of reach.
					if (refusedByMove(header.workspaceId, row.node, failure)) {
						failure = hotbedError(ErrorCode.WorkerUnreachable, failure.message, {
							retryable: true,
						});
					}
					willRetry = failure.code === ErrorCode.WorkerUnreachable && failure.retryable;
					throw failure;
				}
			} finally {
				// One never sent again goes with its expiresAt (sweepCIObjects).
				if (stagedKey && bucket && !willRetry) {
					await bucket.delete(stagedKey).catch(() => {});
				}
				endSync?.(syncOk);
				endWork();
			}
		},

		async listFiles(req) {
			return onWorkspaceNode(req.workspaceId, ({ host, row }) =>
				ctrl.tunnel.callUnary(
					row.node,
					host,
					"/hotbed.v1.WorkspaceService/ListFiles",
					ListFilesRequestSchema,
					req,
					ListFilesResponseSchema,
					FILE_RPC_TIMEOUT_MS,
				),
			);
		},

		async getFile(req) {
			return onWorkspaceNode(req.workspaceId, ({ host, row }) =>
				ctrl.tunnel.callUnary(
					row.node,
					host,
					"/hotbed.v1.WorkspaceService/GetFile",
					GetFileRequestSchema,
					req,
					FileContentSchema,
					FILE_RPC_TIMEOUT_MS,
				),
			);
		},

		async *downloadFiles(req, ctx) {
			// Relayed as the caller reads it (the tunnel's window): an
			// archive of any size passes through, never kept whole.
			await ctrl.awaitMigrationCutover(req.workspaceId);
			const { host, row } = workspaceOf(req.workspaceId);
			try {
				yield* ctrl.tunnel.callServerStream(
					row.node,
					host,
					"/hotbed.v1.WorkspaceService/DownloadFiles",
					DownloadFilesRequestSchema,
					req,
					FileArchiveChunkSchema,
					ctx.signal,
				);
			} catch (err) {
				throw fromWorkerError(host, err);
			}
		},

		async *pullRepoChanges(req, ctx) {
			await ctrl.awaitMigrationCutover(req.workspaceId);
			const { host, row } = workspaceOf(req.workspaceId);
			try {
				yield* ctrl.tunnel.callServerStream(
					row.node,
					host,
					"/hotbed.v1.WorkspaceService/PullRepoChanges",
					PullRepoChangesRequestSchema,
					req,
					PullRepoChangesChunkSchema,
					ctx.signal,
				);
			} catch (err) {
				throw fromWorkerError(host, err);
			}
		},

		async putFile(req) {
			const put = (part: PutFileRequest) =>
				onWorkspaceNode(req.workspaceId, ({ host, row }) =>
					ctrl.tunnel.callUnary(
						row.node,
						host,
						"/hotbed.v1.WorkspaceService/PutFile",
						PutFileRequestSchema,
						part,
						PutFileResponseSchema,
						FILE_RPC_TIMEOUT_MS,
					),
				);
			if (req.data.byteLength <= PUT_FILE_CHUNK_BYTES) return put(req);
			// Transparently chunk payloads larger than 512 KiB so every tunnel
			// WebSocket frame stays well below Cloudflare DO's 1 MiB limit.
			let lastResp = create(PutFileResponseSchema, { path: req.path, sizeBytes: 0n });
			const baseOffset = req.offset;
			for (let offset = 0; offset < req.data.byteLength; offset += PUT_FILE_CHUNK_BYTES) {
				const end = Math.min(offset + PUT_FILE_CHUNK_BYTES, req.data.byteLength);
				const isFirst = offset === 0;
				const isLast = end >= req.data.byteLength;
				lastResp = await put(
					create(PutFileRequestSchema, {
						workspaceId: req.workspaceId,
						path: req.path,
						data: req.data.subarray(offset, end),
						mode: req.mode,
						mkdirParents: isFirst ? req.mkdirParents : false,
						append: baseOffset === undefined ? (isFirst ? req.append : true) : false,
						offset: baseOffset !== undefined ? baseOffset + BigInt(offset) : undefined,
						renameTo: isLast ? req.renameTo : "",
					}),
				);
			}
			return lastResp;
		},

		async deleteFile(req) {
			return onWorkspaceNode(req.workspaceId, ({ host, row }) =>
				ctrl.tunnel.callUnary(
					row.node,
					host,
					"/hotbed.v1.WorkspaceService/DeleteFile",
					DeleteFileRequestSchema,
					req,
					DeleteFileResponseSchema,
					FILE_RPC_TIMEOUT_MS,
				),
			);
		},

		async snapshotWorkspace(req) {
			const { host, row } = workspaceOf(req.workspaceId);
			requireCapability(row.node, host, "snapshots", "workspace snapshots");
			const snapshotId = `snap-${newId()}`;
			const fwd = create(SnapshotWorkspaceRequestSchema, {
				workspaceId: req.workspaceId,
				name: req.name,
				stopCommands: req.stopCommands,
				release: req.release,
				snapshotId,
				fencingToken: ctrl.store.cladefs.nextFencingToken(),
			});
			let snap;
			const endSave = ctrl.beginWorkspaceSave(row.id);
			try {
				snap = await ctrl.tunnel.callUnary(
					row.node,
					host,
					"/hotbed.v1.WorkspaceService/SnapshotWorkspace",
					SnapshotWorkspaceRequestSchema,
					fwd,
					WorkspaceSnapshotSchema,
					SNAPSHOT_RPC_TIMEOUT_MS,
				);
			} catch (err) {
				throw fromWorkerError(host, err);
			} finally {
				endSave();
				ctrl.store.sessions.touch(row.session, ctrl.now());
			}
			if (!snap.id) snap.id = snapshotId;
			if (!snap.nodeId) snap.nodeId = row.node;
			if (!snap.sessionId) snap.sessionId = row.session;
			if (snap.cell && snap.cell.fencingToken === 0n) {
				snap.cell.fencingToken = fwd.fencingToken;
			}
			if (snap.createdAt === 0n) snap.createdAt = BigInt(ctrl.now());
			ctrl.store.snapshots.put(snap);
			if (req.release) {
				ctrl.store.workspaces.release(row.id, ctrl.now(), `snapshot ${snap.id} released it`);
			}
			return snap;
		},

		async getWorkspaceSnapshot(req) {
			if (!req.id) {
				throw hotbedError(ErrorCode.InvalidArgs, "snapshot id is required");
			}
			const snap = ctrl.store.snapshots.get(req.id);
			if (!snap) {
				throw hotbedError(ErrorCode.NotFound, `no workspace snapshot ${req.id}`).withSuggestion(
					"hotbed workspace snapshots lists available snapshots",
				);
			}
			return snap;
		},

		async listWorkspaceSnapshots(req) {
			const project = req.project
				? (ctrl.store.projects.find(req.project)?.name ?? req.project)
				: undefined;
			return create(ListWorkspaceSnapshotsResponseSchema, {
				snapshots: ctrl.store.snapshots.list({
					project,
					workspaceId: req.workspaceId || undefined,
					sessionId: req.sessionId || undefined,
				}),
			});
		},

		async deleteWorkspaceSnapshot(req) {
			if (!req.id) {
				throw hotbedError(ErrorCode.InvalidArgs, "snapshot id is required");
			}
			const snap = ctrl.store.snapshots.get(req.id);
			if (!snap) {
				throw hotbedError(ErrorCode.NotFound, `no workspace snapshot ${req.id}`).withSuggestion(
					"hotbed workspace snapshots lists available snapshots",
				);
			}
			const candidates = ctrl.store.fleet
				.list()
				.filter(
					(n) =>
						ctrl.withOnline(n.node).online &&
						ctrl.tunnel.isConnected(n.node.id) &&
						!n.hb?.cladefsStore?.mismatch &&
						(n.hb?.resources?.capabilities ?? []).includes("snapshots"),
				);
			candidates.sort((a, b) => {
				if (a.node.id === snap.nodeId) return -1;
				if (b.node.id === snap.nodeId) return 1;
				return 0;
			});
			let deletedImmediately = false;
			// While a workspace is forked from it, its cell stays: a heartbeat
			// retires it once none is.
			const forkedFrom =
				snap.cell !== undefined && ctrl.store.nodeState.workspaceOrigins().has(cellKey(snap.cell));
			if (snap.cell && !forkedFrom && candidates.length > 0) {
				const target = candidates[0];
				const deleteCell = clone(CladefsCellSchema, snap.cell);
				const currentToken = ctrl.store.cladefs.currentFencingToken();
				if (currentToken > deleteCell.fencingToken) {
					deleteCell.fencingToken = currentToken;
				}
				try {
					await ctrl.tunnel.callUnary(
						target.node.id,
						target.node.hostname,
						"/hotbed.v1.WorkspaceService/DeleteWorkspaceSnapshot",
						DeleteWorkspaceSnapshotRequestSchema,
						create(DeleteWorkspaceSnapshotRequestSchema, {
							id: snap.id,
							cell: deleteCell,
						}),
						DeleteWorkspaceSnapshotResponseSchema,
						WORKER_RPC_TIMEOUT_MS,
					);
					deletedImmediately = true;
				} catch {
					// Fall back to async heartbeat retirement below.
				}
			}
			if (deletedImmediately) {
				ctrl.store.snapshots.remove(snap.id);
			} else {
				ctrl.store.snapshots.markDeleted(snap.id, ctrl.now());
			}
			return create(DeleteWorkspaceSnapshotResponseSchema, {
				id: snap.id,
				deleted: true,
			});
		},

		async captureWorkspaceBase(req) {
			const { host, row } = workspaceOf(req.workspaceId);
			requireCapability(row.node, host, "capture-base", "explicit workspace base capture");
			const fwd = create(CaptureWorkspaceBaseRequestSchema, {
				workspaceId: req.workspaceId,
				stopCommands: req.stopCommands,
				fencingToken: ctrl.store.cladefs.nextFencingToken(),
			});
			let base;
			const endSave = ctrl.beginWorkspaceSave(row.id);
			try {
				base = await ctrl.tunnel.callUnary(
					row.node,
					host,
					"/hotbed.v1.WorkspaceService/CaptureWorkspaceBase",
					CaptureWorkspaceBaseRequestSchema,
					fwd,
					SharedBaseSchema,
					SNAPSHOT_RPC_TIMEOUT_MS,
				);
			} catch (err) {
				throw fromWorkerError(host, err);
			} finally {
				endSave();
				ctrl.store.sessions.touch(row.session, ctrl.now());
			}
			if (base.cell && base.cell.fencingToken === 0n) {
				base.cell.fencingToken = fwd.fencingToken;
			}
			const canonBase = canonicalizeSharedBase(ctrl, base);
			const nodeRow = ctrl.store.fleet.tryGetActive(row.node);
			const arch = nodeRow?.hb?.resources?.arch ?? nodeRow?.node.resources?.arch ?? "";
			const recorded = ctrl.store.cladefs.recordCapturedBase(
				row.node,
				arch,
				canonBase,
				ctrl.now(),
				ctrl.cladefsTenantId,
			);
			if (recorded) {
				ctrl.clearBaseCaptureForKey(
					recorded.project,
					recorded.arch,
					recorded.runtime,
					recorded.tenant,
				);
			}
			if (canonBase.cell && canonBase.cell.cell > 0n) {
				ctrl.store.captures.completeByCell(canonBase.cell.tenant, canonBase.cell.cell);
			}
			ctrl.store.captures.completeByWorkspace(row.id);
			return canonBase;
		},

		async listWorkspaceCaptures(req) {
			const project = req.project
				? (ctrl.store.projects.find(req.project)?.name ?? req.project)
				: undefined;
			return create(ListWorkspaceCapturesResponseSchema, {
				captures: ctrl.store.captures.list({
					project,
					sessionId: req.sessionId || undefined,
				}),
			});
		},

		async deleteWorkspaceCapture(req) {
			if (!req.id) {
				throw hotbedError(ErrorCode.InvalidArgs, "capture id is required");
			}
			const cap = ctrl.store.captures.get(req.id);
			if (!cap) {
				throw hotbedError(ErrorCode.NotFound, `no resumable capture ${req.id}`).withSuggestion(
					"hotbed workspace captures lists resumable captures",
				);
			}
			if (cap.workspaceId) {
				let oldRow: WorkspaceRow | null = null;
				try {
					oldRow = ctrl.store.workspaces.get(cap.workspaceId);
				} catch {
					oldRow = null;
				}
				if (oldRow && !oldRow.released) {
					await releaseFailedWorkspace(
						ctrl,
						cap.workspaceId,
						`capture ${cap.id} resumes in a new workspace`,
					);
				}
			}
			const candidates = ctrl.store.fleet
				.list()
				.filter(
					(n) =>
						ctrl.withOnline(n.node).online &&
						ctrl.tunnel.isConnected(n.node.id) &&
						!n.hb?.cladefsStore?.mismatch &&
						(n.hb?.resources?.capabilities ?? []).includes("capture-resume"),
				);
			candidates.sort((a, b) => {
				if (a.node.id === cap.nodeId) return -1;
				if (b.node.id === cap.nodeId) return 1;
				return 0;
			});
			let deletedImmediately = false;
			if (cap.cell && cap.cell.cell > 0n && candidates.length > 0) {
				const target = candidates[0];
				const deleteCell = clone(CladefsCellSchema, cap.cell);
				const currentToken = ctrl.store.cladefs.currentFencingToken();
				if (currentToken > deleteCell.fencingToken) {
					deleteCell.fencingToken = currentToken;
				}
				try {
					await ctrl.tunnel.callUnary(
						target.node.id,
						target.node.hostname,
						"/hotbed.v1.WorkspaceService/DeleteWorkspaceCapture",
						DeleteWorkspaceCaptureRequestSchema,
						create(DeleteWorkspaceCaptureRequestSchema, {
							id: cap.id,
							cell: deleteCell,
						}),
						DeleteWorkspaceCaptureResponseSchema,
						WORKER_RPC_TIMEOUT_MS,
					);
					deletedImmediately = true;
				} catch {
					// Fall back to async heartbeat retirement below.
				}
			}
			if (deletedImmediately || !cap.cell || cap.cell.cell === 0n) {
				ctrl.store.captures.remove(cap.id);
			} else {
				ctrl.store.captures.markDeleted(cap.id, ctrl.now());
			}
			return create(DeleteWorkspaceCaptureResponseSchema, {
				id: cap.id,
				deleted: true,
			});
		},

		async runCommand(req) {
			return runCommandInternal(req);
		},

		async openShell(req) {
			return onWorkspaceNode(
				req.workspaceId,
				({ host, row }) =>
					ctrl.tunnel.callUnary(
						row.node,
						host,
						"/hotbed.v1.WorkspaceService/OpenShell",
						OpenShellRequestSchema,
						req,
						OpenShellResponseSchema,
						WORKER_RPC_TIMEOUT_MS,
					),
				moveOver,
			);
		},

		async getCommand(req, ctx) {
			let route: CommandRoute | null = null;
			let err: unknown = null;
			try {
				route = ctrl.store.commands.lookup(req.id);
			} catch (e) {
				if (codeOf(e) !== ErrorCode.NotFound) throw e;
				err = e;
			}
			if (route) {
				if (route.session) ctrl.store.sessions.touch(route.session, ctrl.now());
				// Once a command reaches a terminal state, its worker snapshot in
				// node_state (or its archived FinishedCommand after worker pruning) is
				// immutable: serve directly from ControllerDO without an unnecessary
				// worker-tunnel RTT or stall during worker reconnects.
				const vcmd = viewCommandById(req.id);
				if (vcmd && !isCommandLive(vcmd.state)) {
					return vcmd;
				}
				// Match liveFromNodes: when the worker's tunnel is currently down
				// (e.g. during a self-upgrade restart) and we already have a
				// node_state view, return it immediately instead of stalling 5s on
				// WorkerTunnelDO reconnect wait only to fall back to vcmd anyway.
				if (vcmd && ctrl.tunnel.isConnected && !ctrl.tunnel.isConnected(route.node)) {
					return vcmd;
				}
				if (!vcmd && (route.source === "commands" || route.source === "history")) {
					const f = ctrl.store.commands.finished(req.id);
					if (f) {
						return commandOfHistory(f);
					}
				}
				let host = route.node;
				try {
					host = ensureOnlineWorker(route.node).host;
					const cmd = await ctrl.tunnel.callUnary(
						route.node,
						host,
						"/hotbed.v1.WorkspaceService/GetCommand",
						GetCommandRequestSchema,
						req,
						CommandSchema,
						WORKER_RPC_TIMEOUT_MS,
						ctx.signal,
					);
					if (route.session) {
						const sess = ctrl.store.sessions.tryGet(route.session);
						if (sess) cmd.project = sess.project;
					}
					return cmd;
				} catch (e) {
					err = fromWorkerError(host, e);
				}
			}

			// lookup() checks commands -> history -> base -> freshen, so history can
			// hold a record when lookup stopped at commands or matched history itself,
			// but has already been ruled out when lookup fell through to base/freshen
			// or NotFound.
			const mayHaveHistory =
				route !== null && (route.source === "commands" || route.source === "history");

			if (isUnreachable(err)) {
				const vcmd = viewCommandById(req.id);
				if (vcmd) return vcmd;
				if (mayHaveHistory) {
					const f = ctrl.store.commands.finished(req.id);
					if (f) {
						return commandOfHistory(f);
					}
				}
				if (route) {
					const bc = baseCommand(req.id, route, true);
					if (bc) return bc;
				}
				throw err;
			}
			if (codeOf(err) === ErrorCode.NotFound) {
				if (mayHaveHistory) {
					const f = ctrl.store.commands.finished(req.id);
					if (f) {
						return commandOfHistory(f);
					}
				}
				const vcmd = viewCommandById(req.id);
				if (vcmd && !isCommandLive(vcmd.state)) return vcmd;
				if (route) {
					const bc = baseCommand(req.id, route, false);
					if (bc) return bc;
				}
				if (route?.node) {
					const sess = route.session ? ctrl.store.sessions.tryGet(route.session) : null;
					return create(CommandSchema, {
						id: req.id,
						nodeId: route.node,
						sessionId: route.session,
						project: sess?.project ?? "",
						kind: !route.session && req.id.startsWith("f-") ? "freshen" : "",
						state: CommandState.FAILED,
						reason: "command is no longer tracked by its worker",
					});
				}
			}
			throw err;
		},

		async listCommands(req) {
			if (req.limit !== undefined && req.limit < 0) {
				throw hotbedError(
					ErrorCode.InvalidArgs,
					`limit ${req.limit}: give 0 for as many ended commands as one answer takes, or a positive number`,
				);
			}
			let sess: Session | null = null;
			if (req.sessionId) {
				ctrl.store.sessions.touch(req.sessionId, ctrl.now());
				sess = ctrl.store.sessions.tryGet(req.sessionId);
			}
			const filterProject = req.project ? ctrl.store.projects.get(req.project).name : "";
			const nvs = ctrl.readonlyViews();
			let targetNodes: Set<string> | null = null;
			if (req.sessionId) {
				targetNodes = new Set<string>();
				for (const sw of sess?.workspaces ?? []) {
					if (sw.releasedAt === undefined) targetNodes.add(sw.nodeId);
				}
				for (const nv of nvs) {
					for (const ws of nv.workspaces) {
						if (ws.sessionId === req.sessionId && ws.state !== WorkspaceState.RELEASED) {
							targetNodes.add(nv.node.id);
						}
					}
					for (const c of nv.commands) {
						if (c.sessionId === req.sessionId && isCommandLive(c.state)) {
							targetNodes.add(nv.node.id);
						}
					}
				}
			}
			const live =
				targetNodes !== null && targetNodes.size === 0
					? new Map<string, Command[]>()
					: await ctrl.liveNodeCommands(nvs, targetNodes, req.sessionId);
			const fallbackSessIds: string[] = [];
			for (const nv of nvs) {
				if (live.has(nv.node.id)) continue;
				for (const c of nv.commands) {
					if (req.sessionId && c.sessionId !== req.sessionId) continue;
					if (c.sessionId) fallbackSessIds.push(c.sessionId);
				}
			}
			const fallbackProj =
				fallbackSessIds.length > 0
					? ctrl.store.sessions.projectsFor(fallbackSessIds)
					: new Map<string, string>();
			const running: Command[] = [];
			const endedView: Command[] = [];
			for (const nv of nvs) {
				const liveCmds = live.get(nv.node.id);
				if (liveCmds) {
					for (const c of liveCmds) {
						if (req.sessionId && c.sessionId !== req.sessionId) continue;
						if (filterProject && c.project !== filterProject) continue;
						if (!matchesCommand(c, req.match)) continue;
						if (c.endedAt === undefined) running.push(c);
						else endedView.push(c);
					}
					continue;
				}
				const cmdUsage =
					nv.online && nv.hb && nv.hb.commands.length > 0
						? new Map(nv.hb.commands.map((u) => [u.id, u]))
						: undefined;
				for (const c of nv.commands) {
					if (req.sessionId && c.sessionId !== req.sessionId) continue;
					const proj = fallbackProj.get(c.sessionId) || c.project;
					if (filterProject && proj !== filterProject) continue;
					if (!matchesCommand(c, req.match)) continue;
					const hydrated = hydrateCommandView(c, nv, proj, cmdUsage);
					if (hydrated.endedAt === undefined) running.push(hydrated);
					else endedView.push(hydrated);
				}
			}
			const limit = req.limit !== undefined ? req.limit : DEFAULT_COMMAND_LIMIT;
			let picked = [...endedView];
			let total = endedView.length;
			if (req.ended) {
				const { items, total: kept } = ctrl.store.commands.historyMatching(
					{ project: filterProject, session: req.sessionId, match: req.match },
					limit,
				);
				const viewIds = endedView.map((c) => c.id);
				const inHist = ctrl.store.commands.inHistory(viewIds);
				total = kept + viewIds.filter((id) => !inHist.has(id)).length;
				const seen = new Set(viewIds);
				for (const h of items) {
					if (!seen.has(h.id)) {
						const cmd = commandOfHistory(h);
						if (cmd.placement && cmd.placement.candidates.length > 0) {
							cmd.placement.candidates = [];
						}
						picked.push(cmd);
					}
				}
			}
			picked.sort((a, b) => {
				const ea = a.endedAt ?? 0n;
				const eb = b.endedAt ?? 0n;
				if (eb !== ea) return eb > ea ? 1 : -1;
				return a.id < b.id ? -1 : a.id > b.id ? 1 : 0;
			});
			if (limit > 0 && picked.length > limit) {
				picked = picked.slice(0, limit);
			}
			const all = [...running, ...picked];
			all.sort((a, b) => {
				if (a.queuedAt !== b.queuedAt) return a.queuedAt < b.queuedAt ? -1 : 1;
				return a.id < b.id ? -1 : a.id > b.id ? 1 : 0;
			});
			return create(ListCommandsResponseSchema, {
				commands: all,
				more: Math.max(0, total - picked.length),
			});
		},

		async stopCommand(req, ctx) {
			const fwd = clone(StopCommandRequestSchema, req);
			fwd.host = getCaller(ctx.values).hostname;
			fwd.internal = false;
			fwd.reason = "";
			const res = await byHand(
				fwd.id,
				fwd.sessionId,
				fwd.diagnose,
				"/hotbed.v1.WorkspaceService/StopCommand",
				(nodeId, host, t) =>
					ctrl.tunnel.callUnary(
						nodeId,
						host,
						"/hotbed.v1.WorkspaceService/StopCommand",
						StopCommandRequestSchema,
						fwd,
						CommandSchema,
						t,
					),
			);
			notifyExternalIntervention("stop", fwd.sessionId, fwd.host, fwd.comment, res);
			return res;
		},

		async pauseCommand(req, ctx) {
			const fwd = clone(PauseCommandRequestSchema, req);
			fwd.host = getCaller(ctx.values).hostname;
			const res = await byHand(
				fwd.id,
				fwd.sessionId,
				fwd.diagnose,
				"/hotbed.v1.WorkspaceService/PauseCommand",
				(nodeId, host, t) =>
					ctrl.tunnel.callUnary(
						nodeId,
						host,
						"/hotbed.v1.WorkspaceService/PauseCommand",
						PauseCommandRequestSchema,
						fwd,
						CommandSchema,
						t,
					),
			);
			notifyExternalIntervention("pause", fwd.sessionId, fwd.host, fwd.comment, res);
			return res;
		},

		async resumeCommand(req, ctx) {
			const fwd = clone(ResumeCommandRequestSchema, req);
			fwd.host = getCaller(ctx.values).hostname;
			return byHand(
				fwd.id,
				fwd.sessionId,
				false,
				"/hotbed.v1.WorkspaceService/ResumeCommand",
				(nodeId, host, t) =>
					ctrl.tunnel.callUnary(
						nodeId,
						host,
						"/hotbed.v1.WorkspaceService/ResumeCommand",
						ResumeCommandRequestSchema,
						fwd,
						CommandSchema,
						t,
					),
			);
		},

		async startCommand(req, ctx) {
			const fwd = clone(StartCommandRequestSchema, req);
			fwd.host = getCaller(ctx.values).hostname;
			return byHand(
				fwd.id,
				fwd.sessionId,
				false,
				"/hotbed.v1.WorkspaceService/StartCommand",
				(nodeId, host, t) =>
					ctrl.tunnel.callUnary(
						nodeId,
						host,
						"/hotbed.v1.WorkspaceService/StartCommand",
						StartCommandRequestSchema,
						fwd,
						CommandSchema,
						t,
					),
			);
		},

		async *followLog(req, ctx) {
			// The command's worker has its output as its log keeps it (cut
			// past its limit); what the controller keeps of it serves a
			// reader the worker cannot answer, gone or forgetful.
			const reqOffset = Number(req.offset);
			let nextOffset = req.offset;
			let relayed = false;
			let failed: unknown = null;
			let host = "";
			let followedSession = "";
			try {
				followedSession = ctrl.store.commands.lookup(req.id).session;
			} catch {
				// Command may only be in view or history; best-effort lookup.
			}
			if (followedSession) ctrl.noteSessionWork(followedSession);
			const endWork = ctrl.beginActiveSessionWork(followedSession);
			try {
				for (let hops = 0; hops < 4; hops++) {
					let currentNodeId = "";
					try {
						const route = commandOf(req.id);
						currentNodeId = route.nodeId;
						host = route.host;
						const fwdReq =
							nextOffset === req.offset
								? req
								: create(FollowLogRequestSchema, { ...req, offset: nextOffset });
						for await (const chunk of ctrl.tunnel.callServerStream(
							route.nodeId,
							route.host,
							"/hotbed.v1.WorkspaceService/FollowLog",
							FollowLogRequestSchema,
							fwdReq,
							LogChunkSchema,
							ctx.signal,
						)) {
							relayed = true;
							if (chunk.nextOffset > nextOffset) {
								nextOffset = chunk.nextOffset;
							}
							yield chunk;
						}
						return;
					} catch (err) {
						failed = host ? fromWorkerError(host, err) : err;
						const code = codeOf(failed);
						// If the command live-migrated to another node, seamlessly follow
						// its log stream on the new owner from the last yielded offset.
						if (
							(code === ErrorCode.WorkerUnreachable || code === ErrorCode.NotFound) &&
							!ctx.signal.aborted
						) {
							try {
								const wsId = ctrl.store.commands.view(req.id)?.cmd.workspaceId;
								if (wsId) {
									await ctrl.awaitMigrationCutover(wsId);
								}
								const latest = ctrl.store.commands.lookup(req.id);
								if (latest.node !== currentNodeId) {
									continue;
								}
							} catch {
								// fall through
							}
						}
						if (
							relayed ||
							req.follow ||
							req.wait ||
							(code !== ErrorCode.WorkerUnreachable && code !== ErrorCode.NotFound)
						) {
							throw failed;
						}
						break;
					}
				}
				const OUTPUT_STREAM_PAGE_BYTES = 2 * 1024 * 1024;
				const status = await ctrl.commands.outputStatus(req.id);
				// When the worker is merely unreachable (e.g. restarting mid-drain),
				// only serve from CommandDO once outputPusher has written EOF; an
				// incomplete prefix (hasOutput && !eof) would look like clean EOF to
				// drainLog and silently drop the command's trailing output.
				if (!status.hasOutput || (codeOf(failed) === ErrorCode.WorkerUnreachable && !status.eof)) {
					throw failed;
				}
				let cursor = reqOffset;
				for (;;) {
					const page = await ctrl.commands.readOutputChunks(
						req.id,
						cursor,
						OUTPUT_STREAM_PAGE_BYTES,
					);
					if (!page.hasOutput || page.chunks.length === 0) break;
					const prevCursor = cursor;
					for (const c of page.chunks) {
						if (c.nextOffset <= cursor) continue;
						let data = c.data;
						// If caller requested a mid-chunk offset on normal (non-marker) data, slice to cursor.
						if (cursor > c.offset && c.nextOffset === c.offset + c.data.byteLength) {
							const skip = cursor - c.offset;
							if (skip >= data.byteLength) continue;
							data = data.subarray(skip);
						}
						yield create(LogChunkSchema, {
							data,
							nextOffset: BigInt(c.nextOffset),
							receivedAt: req.timestamps ? BigInt(c.receivedAt) : 0n,
						});
						cursor = c.nextOffset;
					}
					if (!page.hasMore || page.eof || cursor <= prevCursor) break;
				}
			} finally {
				endWork();
				if (followedSession) ctrl.noteSessionWork(followedSession);
			}
		},

		async getLogLines(req) {
			const effectiveTail = req.tail > 0 ? req.tail : 2000;
			const streamed = await ctrl.commands.getOutputLines(req.id, effectiveTail);
			const streamedLog = () =>
				create(CommandLogSchema, {
					commandId: req.id,
					lines: streamed.lines,
					cut: streamed.cut,
					lineTimestamps: streamed.lineTimestamps.map((t) => BigInt(t)),
				});
			// Only serve straight from CommandDO once outputPusher has written EOF;
			// while chunks are still in flight (hasOutput && !eof), the worker holds
			// the complete log and CommandDO only has an incomplete prefix.
			if (streamed.hasOutput && streamed.eof) {
				return streamedLog();
			}
			const finished = ctrl.store.commands.finished(req.id);
			let cached = finished ? await ctrl.commands.getOutputLog(req.id) : null;
			if (cached && (!cached.cut || cached.tail >= effectiveTail)) {
				return sliceCommandLog(cached.log, effectiveTail);
			}
			try {
				const { host, nodeId } = commandOf(req.id);
				const res = await ctrl.tunnel.callUnary(
					nodeId,
					host,
					"/hotbed.v1.WorkspaceService/GetLogLines",
					GetLogLinesRequestSchema,
					req,
					CommandLogSchema,
					WORKER_RPC_TIMEOUT_MS,
				);
				if (finished || ctrl.store.commands.finished(req.id)) {
					await ctrl.commands.saveOutputLog(req.id, effectiveTail, res, ctrl.now());
				}
				return res;
			} catch (err) {
				if (streamed.hasOutput) {
					return streamedLog();
				}
				if (!cached) {
					cached = await ctrl.commands.getOutputLog(req.id);
				}
				if (cached) {
					return sliceCommandLog(cached.log, effectiveTail);
				}
				let host = "";
				try {
					const route = ctrl.store.commands.lookup(req.id);
					host = ctrl.store.fleet.get(route.node).node.hostname;
				} catch {
					// Command or node not found; rethrow original error below.
				}
				if (host) {
					throw fromWorkerError(host, err);
				}
				throw err;
			}
		},

		async queryOutput(req, ctx) {
			const backfillFinished = (out: MessageShape<typeof OutputQuerySchema>) => {
				if (out.state === CommandState.UNSPECIFIED || !out.progress) {
					// Its worker has forgotten it, ended: history has how.
					const f = ctrl.store.commands.finished(req.id);
					if (f) {
						if (!out.kept && f.kept) out.kept = clone(KeptOutputSchema, f.kept);
						if (out.state === CommandState.UNSPECIFIED) {
							out.state = f.state;
							out.exitCode = f.exitCode;
						}
						if (!out.progress && f.progress) {
							out.progress = clone(CommandProgressSchema, f.progress);
						}
					}
				}
				return out;
			};
			const finishedWithoutLog = (err: unknown): MessageShape<typeof OutputQuerySchema> | null => {
				if (codeOf(err) !== ErrorCode.NotFound) return null;
				const f = ctrl.store.commands.finished(req.id);
				if (!f) return null;
				// The run's filter is of its own output, not of what it kept.
				const runFilter =
					req.kept || isFilterEmpty(f.filter) ? undefined : clone(OutputFilterSchema, f.filter!);
				const note = req.kept
					? "its kept log is gone: its worker pruned it before all of it was stored here"
					: f.ssh
						? "its output is not kept: it ran in hotbed shell"
						: f.reason
							? `no log on worker: ${f.reason}`
							: "no log on worker (command ended without output or its log was pruned)";
				return create(OutputQuerySchema, {
					commandId: req.id,
					state: f.state,
					exitCode: f.exitCode,
					totalLines: 0n,
					nextLine: 0n,
					totalBytes: 0n,
					omitted: note,
					waited: req.wait || req.until ? "ended" : "",
					progress: f.progress ? clone(CommandProgressSchema, f.progress) : undefined,
					filter: appliedFilter(req, runFilter),
					runFilter,
					kept: f.kept ? clone(KeptOutputSchema, f.kept) : undefined,
				});
			};
			// Serve finished commands from CommandDO when their worker is offline,
			// unreachable, or has pruned the local log file (skipping --since-sync,
			// which depends on worker-local sync byte offsets).
			const tryStoredOutput = async (
				err: unknown,
			): Promise<MessageShape<typeof OutputQuerySchema> | null> => {
				const code = codeOf(err);
				if (
					req.sinceSync ||
					(code !== ErrorCode.WorkerUnreachable && code !== ErrorCode.NotFound)
				) {
					return null;
				}
				const f = ctrl.store.commands.finished(req.id);
				if (!f) return null;
				if (req.kept) checkKept(req.id, keptNumber(req), f.kept);
				const logId = req.kept ? keptLogId(req.id) : req.id;
				const status = await ctrl.commands.outputStatus(logId);
				if (status.hasOutput && status.eof) {
					const OUTPUT_STREAM_PAGE_BYTES = 2 * 1024 * 1024;
					async function* iterStoredPages() {
						let cursor = 0;
						for (;;) {
							const page = await ctrl.commands.readOutputChunks(
								logId,
								cursor,
								OUTPUT_STREAM_PAGE_BYTES,
							);
							if (!page.hasOutput || page.chunks.length === 0) break;
							const prevCursor = cursor;
							const fresh = [];
							for (const c of page.chunks) {
								if (c.nextOffset <= cursor) continue;
								fresh.push(c);
								cursor = c.nextOffset;
							}
							if (fresh.length > 0) yield fresh;
							if (!page.hasMore || page.eof || cursor <= prevCursor) break;
						}
					}
					const query = req.kept ? queryStoredKept : queryStoredOutputPages;
					return query(req, iterStoredPages(), f);
				}
				return finishedWithoutLog(err);
			};

			// Each time the command's worker is looked up (again on a retry,
			// which follows a migrated command), it must take what is asked.
			const resolveCommandTarget = () => {
				const r = ctrl.store.commands.lookup(req.id);
				const { host } = ensureOnlineWorker(r.node);
				if (req.exclude.length > 0 || req.grep.length > 1) {
					requireCapability(
						r.node,
						host,
						OUTPUT_FILTER_CAPABILITY,
						"--exclude or more than one --grep",
					);
				}
				if (req.kept) requireCapability(r.node, host, OUTPUT_KEEP_CAPABILITY, "--kept");
				return { route: r, nodeId: r.node, host };
			};
			let target: ReturnType<typeof resolveCommandTarget>;
			try {
				target = resolveCommandTarget();
			} catch (err) {
				const fallback = await tryStoredOutput(err);
				if (fallback) return fallback;
				throw err;
			}
			if (target.route.session) ctrl.store.sessions.touch(target.route.session, ctrl.now());

			if ((!req.wait && !req.until) || req.timeoutSeconds < 0) {
				// Retry once on a retryable WorkerUnreachable (e.g. brief worker
				// tunnel reconnect/upgrade or live migration cutover) so a plain
				// read rides out reconnects and follows migrated commands.
				for (let attempt = 0; attempt < 2; attempt++) {
					if (attempt > 0) {
						try {
							target = resolveCommandTarget();
						} catch (err) {
							const fallback = await tryStoredOutput(err);
							if (fallback) return fallback;
							throw err;
						}
					}
					try {
						const out = await ctrl.tunnel.callUnary(
							target.nodeId,
							target.host,
							"/hotbed.v1.WorkspaceService/QueryOutput",
							QueryOutputRequestSchema,
							req,
							OutputQuerySchema,
							WORKER_RPC_TIMEOUT_MS,
							ctx.signal,
						);
						return backfillFinished(out);
					} catch (err) {
						const werr = fromWorkerError(target.host, err);
						if (
							attempt === 0 &&
							werr.code === ErrorCode.WorkerUnreachable &&
							werr.retryable &&
							!ctx.signal.aborted
						) {
							await sleepAbortable(QUERY_OUTPUT_RETRY_POLL_MS, ctx.signal);
							if (!ctx.signal.aborted) {
								continue;
							}
						}
						const fallback = await tryStoredOutput(werr);
						if (fallback) return fallback;
						throw werr;
					}
				}
			}

			// Slice waiting queries (--wait, --until) into bounded worker tunnel
			// calls and ride out brief worker reconnects (e.g. auto-upgrade or
			// live migration cutover) within the caller's timeout budget so a
			// dead socket or moved workspace never strands a wait.
			// The caller's own deadline (Connect-Timeout-Ms) bounds it too: the
			// answer, or why there is none, goes back before the caller gives up,
			// never racing it (a slow worker's last slice once ran past it, and
			// the caller heard "canceled").
			const now = Date.now();
			const answerBy = answerDeadline(now, ctx.timeoutMs());
			// Each slice keeps its worker its full WORKER_RPC_TIMEOUT_MS to
			// answer: the last one starts in time to end by answerBy.
			const deadline = Math.min(
				now + Math.min(Math.max(req.timeoutSeconds || 60, 0), 600) * 1000,
				answerBy - WORKER_RPC_TIMEOUT_MS,
			);
			let unreachableSince = 0;

			while (true) {
				try {
					target = resolveCommandTarget();
				} catch (err) {
					const fallback = await tryStoredOutput(err);
					if (fallback) return fallback;
					throw err;
				}
				const remainingMs = Math.max(0, deadline - Date.now());
				const sliceSec = Math.max(
					1,
					Math.min(QUERY_OUTPUT_SLICE_SEC, Math.ceil(remainingMs / 1000)),
				);
				const sliceReq = clone(QueryOutputRequestSchema, req);
				sliceReq.timeoutSeconds = sliceSec;
				try {
					const out = await ctrl.tunnel.callUnary(
						target.nodeId,
						target.host,
						"/hotbed.v1.WorkspaceService/QueryOutput",
						QueryOutputRequestSchema,
						sliceReq,
						OutputQuerySchema,
						Math.max(1, Math.min(WORKER_RPC_TIMEOUT_MS + sliceSec * 1000, answerBy - Date.now())),
						ctx.signal,
					);
					unreachableSince = 0;
					backfillFinished(out);
					if (out.waited !== "timeout" || Date.now() >= deadline || ctx.signal.aborted) {
						return out;
					}
					if (target.route.session) ctrl.store.sessions.touch(target.route.session, ctrl.now());
				} catch (err) {
					const werr = fromWorkerError(target.host, err);
					if (
						(werr.code === ErrorCode.WorkerUnreachable ||
							werr.code === ErrorCode.ControllerUnreachable) &&
						werr.retryable &&
						!ctx.signal.aborted
					) {
						const now = Date.now();
						if (unreachableSince === 0) unreachableSince = now;
						// Allow a short post-deadline reconnect window (within the caller's
						// answerBy budget) so a brief worker/controller rollover right at the
						// end of a slice doesn't fail with WORKER_UNREACHABLE.
						const sliceReconnectCap = Math.max(
							deadline,
							Math.min(deadline + 5_000, answerBy - WORKER_RPC_TIMEOUT_MS),
						);
						const retryDeadline = Math.min(
							sliceReconnectCap,
							unreachableSince + QUERY_OUTPUT_RECONNECT_GRACE_MS,
						);
						const left = retryDeadline - now;
						if (left > 0) {
							await sleepAbortable(Math.min(QUERY_OUTPUT_RETRY_POLL_MS, left), ctx.signal);
							if (!ctx.signal.aborted) {
								continue;
							}
						}
					}
					const fallback = await tryStoredOutput(werr);
					if (fallback) return fallback;
					throw werr;
				}
			}
		},

		async detachCommand(req) {
			return byHand(
				req.id,
				req.sessionId,
				false,
				"/hotbed.v1.WorkspaceService/DetachCommand",
				(nodeId, host, t) =>
					ctrl.tunnel.callUnary(
						nodeId,
						host,
						"/hotbed.v1.WorkspaceService/DetachCommand",
						DetachCommandRequestSchema,
						req,
						CommandSchema,
						t,
					),
			);
		},

		async sendInput(req) {
			const route = ctrl.store.commands.lookup(req.id);
			if (req.sessionId && req.sessionId !== route.session) {
				throw hotbedError(ErrorCode.NotFound, `session ${req.sessionId} has no command ${req.id}`);
			}
			const { host } = ensureOnlineWorker(route.node);
			try {
				return await ctrl.tunnel.callUnary(
					route.node,
					host,
					"/hotbed.v1.WorkspaceService/SendInput",
					SendInputRequestSchema,
					req,
					SendInputResponseSchema,
					WORKER_RPC_TIMEOUT_MS,
				);
			} catch (err) {
				throw fromWorkerError(host, err);
			}
		},

		async inspectCommand(req) {
			const { host, nodeId } = commandOf(req.id);
			try {
				return await ctrl.tunnel.callUnary(
					nodeId,
					host,
					"/hotbed.v1.WorkspaceService/InspectCommand",
					InspectCommandRequestSchema,
					req,
					InspectCommandResponseSchema,
					WORKER_RPC_TIMEOUT_MS,
				);
			} catch (err) {
				throw fromWorkerError(host, err);
			}
		},

		async *traceCommand(req, ctx) {
			const { host, nodeId, session } = commandOf(req.id);
			let touched = Date.now();
			for await (const chunk of ctrl.tunnel.callServerStream(
				nodeId,
				host,
				"/hotbed.v1.WorkspaceService/TraceCommand",
				TraceCommandRequestSchema,
				req,
				TraceCommandChunkSchema,
				ctx.signal,
			)) {
				yield chunk;
				if (session && Date.now() - touched > 60_000) {
					touched = Date.now();
					ctrl.store.sessions.touch(session, ctrl.now());
				}
			}
		},

		async *sampleCommand(req, ctx) {
			const { host, nodeId, session } = commandOf(req.id);
			let touched = Date.now();
			for await (const chunk of ctrl.tunnel.callServerStream(
				nodeId,
				host,
				"/hotbed.v1.WorkspaceService/SampleCommand",
				SampleCommandRequestSchema,
				req,
				SampleCommandChunkSchema,
				ctx.signal,
			)) {
				yield chunk;
				if (session && Date.now() - touched > 60_000) {
					touched = Date.now();
					ctrl.store.sessions.touch(session, ctrl.now());
				}
			}
		},

		async getProfile(req) {
			if (req.target.case === "commandId") {
				const id = req.target.value;
				if (!id.trim() || id.trim() !== id) {
					throw hotbedError(ErrorCode.InvalidArgs, "valid command ID is required").withSuggestion(
						"pass a command ID (`hotbed profile CMD`)",
					);
				}
				const stored = await ctrl.commands.getProfile(id);
				if (stored) {
					stored.live = false;
					return queryProfile(stored, req);
				}
				try {
					const { host, nodeId } = commandOf(id);
					return await workerProfile(nodeId, host, req);
				} catch (err) {
					const f = ctrl.store.commands.finished(id);
					if (f) {
						return create(CommandProfileSchema, {
							commandId: id,
							kind: req.kind,
							profiler: "opentelemetry-ebpf-profiler",
							live: false,
							active: false,
							statusNote: "no continuous eBPF samples were recorded for this command",
						});
					}
					throw err;
				}
			}
			if (req.target.case === "node") {
				const target = req.target.value.trim();
				if (!target) {
					throw hotbedError(
						ErrorCode.InvalidArgs,
						"node hostname or ID is required",
					).withSuggestion("pass a node name from `hotbed nodes`");
				}
				const n = ctrl.findNodeByNameOrId(target);
				const { host } = ensureOnlineWorker(n.node.id);
				const res = await workerProfile(n.node.id, host, req);
				if (!res.node) res.node = host;
				return res;
			}
			throw hotbedError(
				ErrorCode.InvalidArgs,
				"profile target (command_id or node) is required",
			).withSuggestion(
				"pass a command ID (`hotbed profile CMD`) or a node (`hotbed profile --node HOST`)",
			);
		},

		async getDaemonLogs(req) {
			const nowMs = ctrl.now();
			const limit =
				req.limit <= 0 ? DEFAULT_DAEMON_LOG_LIMIT : Math.min(req.limit, MAX_DAEMON_LOG_LIMIT);
			let fromMs = Number(req.fromMs);
			const toMs = Number(req.toMs) || nowMs;
			if (req.since && fromMs === 0) {
				fromMs = nowMs - parseDurationMs(req.since);
			}
			const normalized = create(GetDaemonLogsRequestSchema, {
				level: req.level,
				query: req.query,
				fromMs: BigInt(fromMs),
				toMs: BigInt(toMs),
				limit,
				includeInfo: req.includeInfo,
			});

			const target = req.source.trim();
			if (target === "controller") {
				return ctrl.store.daemonLogs.query(
					ctrl.controllerName,
					req.level,
					req.query,
					fromMs,
					toMs,
					limit,
					nowMs,
					req.includeInfo,
				);
			}

			const queryWorkerLogs = async (
				node: Node,
				timeoutMs: number,
				failIfUnreachable: boolean,
			): Promise<{ entries: DaemonLogEntry[]; source: DaemonLogSource; truncated: boolean }> => {
				const doRes = await ctrl.workers.queryLogs(node.id, node.hostname, {
					level: req.level,
					includeInfo: req.includeInfo,
					query: req.query,
					fromMs,
					toMs,
					limit,
					nowMs,
				});
				if (doRes.hasStreamedLogs) {
					return { entries: doRes.entries, source: doRes.source, truncated: doRes.truncated };
				}
				// Fallback for workers on older builds that have not streamed logs into WorkerDO yet.
				const liveNode = ctrl.withOnline(node);
				if (!liveNode.online || !ctrl.tunnel.isConnected(node.id)) {
					if (failIfUnreachable) {
						ensureOnlineWorker(node.id);
					}
					return {
						entries: [],
						source: unreachableDaemonLogSource(
							liveNode,
							liveNode.online ? "tunnel disconnected" : "offline",
						),
						truncated: false,
					};
				}
				try {
					const res = await ctrl.tunnel.callUnary(
						node.id,
						node.hostname,
						"/hotbed.v1.WorkspaceService/GetDaemonLogs",
						GetDaemonLogsRequestSchema,
						normalized,
						GetDaemonLogsResponseSchema,
						timeoutMs,
					);
					fillWorkerLogMetadata(res.entries, res.sources, node.hostname);
					const src =
						res.sources[0] ??
						create(DaemonLogSourceSchema, {
							source: node.hostname,
							role: "worker",
							host: node.hostname,
							reachable: true,
						});
					return { entries: res.entries, source: src, truncated: res.truncated };
				} catch (err) {
					if (failIfUnreachable) throw err;
					return {
						entries: [],
						source: unreachableDaemonLogSource(liveNode, String(err)),
						truncated: false,
					};
				}
			};

			const rows = ctrl.store.fleet.list();
			if (target) {
				const match = rows.find((r) => r.node.hostname === target || r.node.id === target);
				if (!match) {
					throw hotbedError(ErrorCode.NotFound, `no daemon log source "${target}"`).withSuggestion(
						`pass "controller" or a node name from hotbed nodes`,
					);
				}
				const wr = await queryWorkerLogs(match.node, WORKER_RPC_TIMEOUT_MS, true);
				return create(GetDaemonLogsResponseSchema, {
					entries: wr.entries,
					sources: [wr.source],
					truncated: wr.truncated,
				});
			}

			const ctrlRes = ctrl.store.daemonLogs.query(
				ctrl.controllerName,
				req.level,
				req.query,
				fromMs,
				toMs,
				limit,
				nowMs,
				req.includeInfo,
			);
			const workerResults = await Promise.all(
				rows.map((r) => queryWorkerLogs(r.node, DAEMON_LOG_WORKER_TIMEOUT_MS, false)),
			);

			let allEntries: DaemonLogEntry[] = [...ctrlRes.entries];
			const sources: DaemonLogSource[] = [...ctrlRes.sources];
			let truncated = ctrlRes.truncated;
			for (const wr of workerResults) {
				allEntries.push(...wr.entries);
				sources.push(wr.source);
				if (wr.truncated) truncated = true;
			}
			allEntries.sort((a, b) => {
				if (b.at !== a.at) return b.at > a.at ? 1 : -1;
				if (a.source !== b.source) return a.source < b.source ? -1 : 1;
				return a.msg < b.msg ? -1 : a.msg > b.msg ? 1 : 0;
			});
			if (allEntries.length > limit) {
				allEntries = allEntries.slice(0, limit);
				truncated = true;
			}
			sources.sort((a, b) => {
				if (a.role !== b.role) {
					if (a.role === "controller") return -1;
					if (b.role === "controller") return 1;
				}
				return a.source < b.source ? -1 : a.source > b.source ? 1 : 0;
			});
			return create(GetDaemonLogsResponseSchema, { entries: allEntries, sources, truncated });
		},

		upgradeSystem() {
			throw hotbedError(
				ErrorCode.NotAuthorized,
				"WorkspaceService.UpgradeSystem is an internal controller-to-worker RPC",
			).withSuggestion("run `hotbed system upgrade` instead");
		},

		installCloudSSHKey() {
			throw hotbedError(
				ErrorCode.NotAuthorized,
				"WorkspaceService.InstallCloudSSHKey is an internal controller-to-worker RPC",
			).withSuggestion("use hotbed cloud authorize-ssh");
		},

		relayCloudRequest() {
			throw hotbedError(
				ErrorCode.NotAuthorized,
				"WorkspaceService.RelayCloudRequest is an internal controller-to-worker RPC",
			).withSuggestion("use hotbed cloud, which relays its Vultr calls through a worker");
		},

		importOSBaseImage() {
			throw hotbedError(
				ErrorCode.NotAuthorized,
				"WorkspaceService.ImportOSBaseImage is an internal controller-to-worker RPC",
			).withSuggestion(
				"workers request raw XFS base images through ClusterService.EnsureOSBaseImage",
			);
		},

		async migrateWorkspace(req, ctx) {
			const caller = getCaller(ctx.values);
			if (caller.role === "worker" || caller.orgRole === "viewer") {
				throw hotbedError(ErrorCode.NotAuthorized, "workers and viewers cannot migrate workspaces");
			}
			return migrateWorkspace(ctrl, req.workspaceId, {
				targetNode: req.targetNode,
				signal: ctx.signal,
			});
		},

		prepareWorkspaceMigration: stepOfMove("PrepareWorkspaceMigration"),
		allowWorkspacePreCopy: stepOfMove("AllowWorkspacePreCopy"),
		preCopyWorkspace: stepOfMove("PreCopyWorkspace"),
		freezeWorkspaceMigration: stepOfMove("FreezeWorkspaceMigration"),
		readKeptLog: stepOfMove("ReadKeptLog"),
		writeKeptLog: stepOfMove("WriteKeptLog"),
		importWorkspaceMigration: stepOfMove("ImportWorkspaceMigration"),
		finalizeWorkspaceMigration: stepOfMove("FinalizeWorkspaceMigration"),
		abortWorkspaceMigration: stepOfMove("AbortWorkspaceMigration"),
		startWorkerFalsimShard: stepOfMove("StartWorkerFalsimShard"),
		getWorkerFalsimShard: stepOfMove("GetWorkerFalsimShard"),
		cancelWorkerFalsimShard: stepOfMove("CancelWorkerFalsimShard"),
		mergeWorkerFalsimReports: stepOfMove("MergeWorkerFalsimReports"),
		commitWorkerFalsimRootfs: stepOfMove("CommitWorkerFalsimRootfs"),
	};

	return {
		impl,
		helpers: {
			createWorkspaceInternal,
			createWhenFree,
			runCommandInternal,
			viewCommandById,
			stopCommandInternal,
			adoptSetup,
		},
	};
}

function sliceCommandLog(
	log: import("../gen/hotbed/v1/hotbed_pb.ts").CommandLog,
	tail: number,
): import("../gen/hotbed/v1/hotbed_pb.ts").CommandLog {
	if (tail <= 0 || log.lines.length <= tail) return log;
	const start = log.lines.length - tail;
	const lineTimestamps =
		log.lineTimestamps.length === log.lines.length ? log.lineTimestamps.slice(start) : [];
	return create(CommandLogSchema, {
		commandId: log.commandId,
		lines: log.lines.slice(start),
		cut: log.cut,
		lineTimestamps,
	});
}

function findWSInViews(nvs: readonly ReadonlyNodeView[], id: string): Workspace | undefined {
	for (const nv of nvs) {
		const w = nv.workspaces.find((ws) => ws.id === id);
		if (w) return w;
	}
	return undefined;
}

function fillWorkerLogMetadata(
	entries: DaemonLogEntry[],
	sources: DaemonLogSource[],
	host: string,
): void {
	for (const e of entries) {
		if (!e.source) e.source = host;
		if (!e.role) e.role = "worker";
		if (!e.host) e.host = host;
	}
	for (const s of sources) {
		if (!s.source) s.source = host;
		if (!s.role) s.role = "worker";
		if (!s.host) s.host = host;
	}
}

function unreachableDaemonLogSource(n: Node, msg: string): DaemonLogSource {
	const prev = n.daemonLogs;
	return create(DaemonLogSourceSchema, {
		source: n.hostname,
		role: "worker",
		host: n.hostname,
		reachable: false,
		error: msg,
		errors24h: prev?.errors24h ?? 0,
		warns24h: prev?.warns24h ?? 0,
		lastAt: prev?.lastAt ?? 0n,
		diskBytes: prev?.diskBytes ?? 0n,
		files: prev?.files ?? 0,
		maxFileBytes: prev?.maxFileBytes ?? 0n,
		maxFiles: prev?.maxFiles ?? 0,
		maxAgeDays: prev?.maxAgeDays ?? 0,
	});
}

/**
 * When a handler must have answered a caller whose deadline is timeoutMs
 * away (undefined: it set none): ANSWER_MARGIN_MS before it, or halfway
 * there when less time is left than that.
 */
function answerDeadline(now: number, timeoutMs: number | undefined): number {
	if (timeoutMs === undefined) return Infinity;
	return now + timeoutMs - Math.min(ANSWER_MARGIN_MS, timeoutMs / 2);
}

function sleepAbortable(ms: number, signal?: AbortSignal): Promise<void> {
	if (ms <= 0 || signal?.aborted) return Promise.resolve();
	return new Promise<void>((resolve) => {
		const done = () => {
			clearTimeout(timer);
			signal?.removeEventListener("abort", done);
			resolve();
		};
		const timer = setTimeout(done, ms);
		signal?.addEventListener("abort", done, { once: true });
	});
}
