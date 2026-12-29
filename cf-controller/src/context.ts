import { clone, create } from "@bufbuild/protobuf";
import {
	ActorKind,
	BaseSchema,
	BaseState,
	CommandSchema,
	CommandState,
	DaemonLogLevel,
	KeptRoomSchema,
	ReleaseWorkspaceRequestSchema,
	ReleaseWorkspaceResponseSchema,
	ListCommandsRequestSchema,
	ListCommandsResponseSchema,
	ListWorkspacesRequestSchema,
	ListWorkspacesResponseSchema,
	RunOutcome,
	StampSchema,
	WorkspaceSchema,
	WorkspaceState,
	type Base,
	type CladefsStore,
	type Command,
	type HeartbeatRequest,
	type KeptRoom,
	type Node,
	type Project,
	type Resources,
	type Session,
	type Stamp,
	type Workspace,
} from "./gen/hotbed/v1/hotbed_pb.ts";
import type { CallerIdentity } from "./auth.ts";
import { describeSecrets } from "./cloud/cladefs-secrets.ts";
import type { BuildDistributor } from "./builds.ts";
import { CapacityWaiters } from "./capacity-waiters.ts";
import type { CommandStoreClient } from "./command-do.ts";
import type { WorkerStoreClient } from "./worker-do.ts";
import { ErrorCode, codeOf, hotbedError } from "./errors.ts";
import {
	DEFAULT_VM_MEMORY_ESTIMATE_BYTES,
	type NodeRow,
	type PendingNodeResources,
	type ReadonlyNodeView,
} from "./placement.ts";
import type { QuestionBridgeHub } from "./question-bridge.ts";
import { DEFAULT_REVIEW_MODEL, DEFAULT_REVIEW_PROVIDER, type ReviewDefaults } from "./reminders.ts";
import { ONLINE_WINDOW_MS, Wakeups, isCommandLive } from "./wakeups.ts";
import {
	ControllerStore,
	LOST_DETAIL,
	sessionEndedError,
	type WorkspaceRow,
} from "./store/index.ts";
import { HEARTBEAT_PERSIST_INTERVAL_MS } from "./store/fleet.ts";
import type { WorkerTunnel } from "./tunnel.ts";
import type { T3CodeThread } from "./store/sessions.ts";

export const SESSION_IDLE_MS = 60 * 60_000;
export const OFFLINE_GRACE_MS = 24 * 60 * 60_000;
export const MAX_WAIT_MS = 2 * 60_000;
// How often a stream with nothing to say sends something anyway, as its
// clients count on (api.StreamKeepalive in internal/api/keepalive.go): they
// take one silent for three of these for dead.
export const STREAM_KEEPALIVE_MS = 5_000;
export const WORKER_RPC_TIMEOUT_MS = 30_000;
export const LIVE_QUERY_TIMEOUT_MS = 2_000;
const POST_READY_CLAIM_BRIDGE_MS = 15_000;

/** Room on a node claimed for a workspace whose command is yet to come. */
interface PendingClaim {
	workspaceId: string;
	nodeId: string;
	memoryBytes: bigint;
	diskBytes: bigint;
	vcpus: number;
}
export const PROJECT_NAME_RE = /^[a-z0-9][a-z0-9-]{0,39}$/;
export const REPO_ID_RE = /^[a-z0-9][a-z0-9-]{0,39}$/;
export const STEP_NAME_RE = /^[a-z0-9]+(-[a-z0-9]+)*$/;
export const MAX_T3CODE_THREAD_ID_LEN = 256;
export const MAX_T3CODE_THREAD_URL_LEN = 2048;

export function validateT3CodeThreadId(raw: string): string {
	const tid = raw.trim();
	if (tid.length > MAX_T3CODE_THREAD_ID_LEN) {
		throw hotbedError(
			ErrorCode.InvalidArgs,
			`t3code_thread_id is too long (max ${MAX_T3CODE_THREAD_ID_LEN} bytes)`,
		);
	}
	if (/[\r\n\0]/.test(tid)) {
		throw hotbedError(
			ErrorCode.InvalidArgs,
			"t3code_thread_id must not contain control characters",
		);
	}
	return tid;
}

/**
 * The session's T3 Code thread: its id, and the link T3 Code gives it. The
 * cockpit puts the link in an href, so only an https URL is taken (never
 * javascript: or another scheme), kept as parsed; and only with a thread id,
 * though the link's form is T3 Code's, so it is not checked to name it.
 */
export function validateT3CodeThread(rawId: string, rawUrl: string): T3CodeThread {
	const id = validateT3CodeThreadId(rawId);
	const url = rawUrl.trim();
	if (!url) return { id, url };
	if (!id) {
		throw hotbedError(
			ErrorCode.InvalidArgs,
			"t3code_thread_url needs the t3code_thread_id it links to",
		);
	}
	if (url.length > MAX_T3CODE_THREAD_URL_LEN) {
		throw hotbedError(
			ErrorCode.InvalidArgs,
			`t3code_thread_url is too long (max ${MAX_T3CODE_THREAD_URL_LEN} bytes)`,
		);
	}
	const parsed = URL.parse(url);
	if (parsed?.protocol !== "https:") {
		throw hotbedError(
			ErrorCode.InvalidArgs,
			`t3code_thread_url ${JSON.stringify(url)} is not an https URL`,
		).withSuggestion("pass the link `t3 thread show THREAD --json` prints, or none");
	}
	return { id, url: parsed.href };
}

export interface ScopedRequest {
	scope:
		| { case: "project"; value: string }
		| { case: "allProjects"; value: boolean }
		| { case: undefined; value?: undefined };
	sessionId: string;
	remote: string;
}

export class ControllerContext {
	readonly store: ControllerStore;
	readonly commands: CommandStoreClient;
	readonly workers: WorkerStoreClient;
	readonly tunnel: WorkerTunnel;
	readonly questionBridge?: QuestionBridgeHub;
	readonly builds: BuildDistributor;
	onRunsSettledFn?: () => Promise<void>;
	/** Called when a live session's priority changes so queued CI jobs react immediately (#20245). */
	onSessionPriorityChangedFn?: (sessionId: string, priority: number) => void;
	/**
	 * Keeps the controller alive until p settles, past the request that
	 * started it: background work a response does not wait for
	 * (DurableObjectState.waitUntil).
	 */
	readonly waitUntil: (p: Promise<unknown>) => void;
	/** Woken, by hostname, whenever a node's heartbeat changes what it can serve. */
	readonly nodeChanges = new Wakeups();
	readonly capacityChanges = new Wakeups();
	/** The runs that wait for a node to have room for them. */
	readonly capacityWaiters: CapacityWaiters;
	/**
	 * Caps how long placement waits for capacity; 0 leaves the
	 * defaults. Only tests set it (POST /__test/config wakeWaitMs).
	 */
	placementWaitCapMs = 0;
	/**
	 * Caps total time a request may queue for capacity before cancellation; 0 uses
	 * the 15-minute default. Only tests override it.
	 */
	maxQueueWaitMs = 0;
	readonly sessionWakes = new Wakeups();
	readonly boardWakes = new Wakeups();
	boardCountsFn?: () => Map<
		string,
		{ threads: number; openTasks: number; readyTasks: number; blockedTasks: number }
	>;
	/**
	 * Invoked when one or more sessions prove active hotbed work (starting or
	 * advancing a command, syncing, or finishing a run) so board task leases
	 * held by those sessions stay renewed.
	 */
	onSessionsWorkFn?: (sessionIds: ReadonlySet<string>) => void;
	readonly creatingWS = new Map<
		string,
		{ promise: Promise<void>; resolve: () => void; runtime: string; sessionId: string }
	>();
	/**
	 * Controller-side pending node memory/disk reservations for workspaces allocated
	 * under `withPlacementLock` until the worker's heartbeat reflects the workspace's
	 * running/queued command (or the workspace is released / creation fails). Prevents
	 * concurrent placement bursts (e.g. CI jobs waking together) from double-packing
	 * multiple heavy VMs onto the same node before the next heartbeat (board #17013).
	 */
	readonly pendingNodeClaims = new Map<
		string,
		{ nodeId: string; memoryBytes: bigint; diskBytes: bigint; vcpus: number; expiresAtMs: number }
	>();
	/**
	 * Ref-counted workspaces with an in-flight Sync RPC, keyed by workspace ID.
	 * Pins any `pendingNodeClaims` entry across long VM boots / git applies so
	 * concurrent placements do not double-pack a node mid-sync (#19275).
	 */
	readonly syncingWS = new Map<string, { nodeId: string; count: number }>();
	/**
	 * Ref-counted sessions with an active in-flight workspace RPC
	 * (CreateWorkspace, Sync, FollowLog) so their board task leases are kept
	 * alive across long waits, syncs, and attached runs.
	 */
	private readonly activeSessionWork = new Map<string, number>();
	readonly sessionRaces = new Map<string, Promise<void>>();
	/** Workspaces currently undergoing a migration (rejects concurrent migrations). */
	readonly activeMigrations = new Set<string>();
	/** In-flight migration completion promises so concurrent placement waits cleanly. */
	readonly activeMigrationPromises = new Map<string, Promise<void>>();
	/**
	 * Optional override for how long CreateWorkspace waits inline on an automatic
	 * migration before returning a retryable progress notice to attached clients
	 * (tests only; default 15s).
	 */
	migrationProgressWaitMs?: number;
	/**
	 * Optional override for the pre-copy timeout of opportunistic automatic
	 * cold migrations (tests only; default AUTO_PRECOPY_TIMEOUT_MS = 2m).
	 */
	autoMigrationPreCopyTimeoutMs?: number;
	/**
	 * Last completed migration timestamp per workspace (unix ms) so automatic
	 * placement applies soft anti-ping-pong hysteresis for a few minutes after a
	 * move instead of bouncing a workspace across nodes on minor load noise.
	 */
	private readonly recentMigrations = new Map<string, number>();
	/**
	 * Recent failed automatic migration attempts keyed by `${wsId}\0${targetNodeId}`
	 * -> unix ms, so a stalled/failed move is not immediately retried on the next
	 * `hotbed run` (#20830).
	 */
	private readonly failedMigrations = new Map<string, number>();
	/**
	 * Cutover gates held while a workspace is frozen during migration so
	 * incoming /proxy and /ws/pipe requests wait for ownership cutover instead
	 * of failing against the frozen source VM.
	 */
	private readonly migrationCutovers = new Map<
		string,
		{ promise: Promise<void>; resolve: () => void }
	>();
	/**
	 * Workspaces with an in-flight RunCommand RPC currently being sent to a worker,
	 * so concurrent placement will not cold-migrate the workspace mid-send (#19739).
	 */
	private readonly startingCmdWS = new Map<string, { nodeId: string; count: number }>();
	/**
	 * Recently confirmed command IDs per workspace (bridging the gap between
	 * RunCommand returning and the worker's next PushEvents/Heartbeat view update).
	 */
	private readonly recentCmdWS = new Map<string, Map<string, number>>();
	/**
	 * Tracks live workspaces currently designated to auto-capture a shared R2
	 * project base (keyed by project|arch|tenant|runtime) so concurrent sessions
	 * do not all upload duplicate R2 bases at once.
	 */
	readonly capturingBase = new Map<string, { wsId: string; since: number }>();
	/**
	 * Ref-counted workspaces currently executing an explicit save/capture RPC
	 * (CaptureWorkspaceBase, SnapshotWorkspace). While > 0,
	 * reapIdle will not abandon the owning session.
	 */
	private readonly activeWorkspaceSaves = new Map<string, number>();
	readonly startingRuns = new Map<
		string,
		{ schedule: string; scheduled: boolean; stopWhy: string; abort: AbortController }
	>();
	clusterId: string;
	orgId: string;
	cladefsTenantId: bigint | null;
	readonly controllerName: string;
	readonly allowLocalRepos: boolean;
	nowFn: () => number;
	readonly bootedAtMs: number;

	private placingChain: Promise<void> = Promise.resolve();
	private clusterStore: { env: string; key: string; store: Promise<CladefsStore> } | undefined;
	private sessionChains = new Map<string, Promise<void>>();
	private lastPruneAt = 0;

	constructor(opts: {
		store: ControllerStore;
		commands: CommandStoreClient;
		workers: WorkerStoreClient;
		tunnel: WorkerTunnel;
		questionBridge?: QuestionBridgeHub;
		builds: BuildDistributor;
		waitUntil: (p: Promise<unknown>) => void;
		clusterId: string;
		orgId?: string;
		cladefsTenantId?: bigint | null;
		controllerName: string;
		allowLocalRepos?: boolean;
		nowFn?: () => number;
	}) {
		this.store = opts.store;
		this.commands = opts.commands;
		this.workers = opts.workers;
		this.tunnel = opts.tunnel;
		this.questionBridge = opts.questionBridge;
		this.builds = opts.builds;
		this.waitUntil = opts.waitUntil;
		this.clusterId = opts.clusterId;
		this.orgId = opts.orgId ?? "";
		this.cladefsTenantId = opts.cladefsTenantId ?? null;
		this.controllerName = opts.controllerName;
		this.allowLocalRepos = opts.allowLocalRepos ?? false;
		this.nowFn = opts.nowFn ?? (() => Date.now());
		this.bootedAtMs = this.nowFn();
		this.capacityWaiters = new CapacityWaiters(
			() => this.now(),
			(id) => this.store.sessions.priorities().get(id) ?? 0,
			() => this.capacityChanges.wake("*"),
			this.store.meta,
		);
	}

	now(): number {
		return this.nowFn();
	}

	/** Per-org session idle timeout in milliseconds (default 1h). */
	sessionIdleMs(): number {
		const secs = this.store.workerConfigs.get("")?.controller?.sessionIdleTimeoutSeconds;
		if (secs !== undefined && secs >= 60) {
			return secs * 1000;
		}
		return SESSION_IDLE_MS;
	}

	/** Per-org offline node grace period in milliseconds (default 24h). */
	offlineGraceMs(): number {
		const secs = this.store.workerConfigs.get("")?.controller?.offlineGraceSeconds;
		if (secs !== undefined && secs >= 0) {
			return secs * 1000;
		}
		return OFFLINE_GRACE_MS;
	}

	/** Per-org default reviewer provider and model for T3 Code review delegation. */
	reviewDefaults(): ReviewDefaults {
		const cfg = this.store.workerConfigs.get("")?.controller;
		return {
			provider: cfg?.defaultReviewProvider?.trim() || DEFAULT_REVIEW_PROVIDER,
			model: cfg?.defaultReviewModel?.trim() || DEFAULT_REVIEW_MODEL,
		};
	}

	/** Minimum interval between automatic R2 base captures per (project, arch, runtime). */
	baseCaptureIntervalMs(): number {
		const secs = this.store.workerConfigs.get("")?.freshen?.minIntervalSeconds;
		if (secs !== undefined && secs > 0) {
			return secs * 1000;
		}
		return 30 * 60_000;
	}

	baseCaptureKey(project: string, arch: string, runtime: string): string {
		const tenant = this.cladefsTenantId !== null ? this.cladefsTenantId.toString() : "";
		return `${project}\0${arch}\0${tenant}\0${runtime}`;
	}

	isBaseCaptureInFlight(key: string, nowMs: number): boolean {
		const cur = this.capturingBase.get(key);
		if (!cur) return false;
		if (nowMs - cur.since >= 30 * 60_000) {
			this.capturingBase.delete(key);
			return false;
		}
		if (!this.store.workspaces.isLive(cur.wsId)) {
			this.capturingBase.delete(key);
			return false;
		}
		return true;
	}

	markBaseCapture(key: string, wsId: string, nowMs: number): void {
		this.capturingBase.set(key, { wsId, since: nowMs });
	}

	clearBaseCaptureForWorkspace(wsId: string): void {
		for (const [key, cur] of this.capturingBase) {
			if (cur.wsId === wsId) this.capturingBase.delete(key);
		}
	}

	clearBaseCaptureForKey(project: string, arch: string, runtime: string, tenant: string): void {
		this.capturingBase.delete(`${project}\0${arch}\0${tenant}\0${runtime}`);
		if (this.cladefsTenantId === null) {
			this.capturingBase.delete(`${project}\0${arch}\0\0${runtime}`);
		}
	}

	beginWorkspaceSave(wsId: string): () => void {
		this.activeWorkspaceSaves.set(wsId, (this.activeWorkspaceSaves.get(wsId) ?? 0) + 1);
		let done = false;
		return () => {
			if (done) return;
			done = true;
			const next = (this.activeWorkspaceSaves.get(wsId) ?? 1) - 1;
			if (next <= 0) this.activeWorkspaceSaves.delete(wsId);
			else this.activeWorkspaceSaves.set(wsId, next);
		};
	}

	hasActiveWorkspaceSave(wsId: string): boolean {
		return (this.activeWorkspaceSaves.get(wsId) ?? 0) > 0;
	}

	beginActiveSessionWork(sessionId: string): () => void {
		if (!sessionId) return () => {};
		this.activeSessionWork.set(sessionId, (this.activeSessionWork.get(sessionId) ?? 0) + 1);
		let done = false;
		return () => {
			if (done) return;
			done = true;
			const next = (this.activeSessionWork.get(sessionId) ?? 1) - 1;
			if (next <= 0) this.activeSessionWork.delete(sessionId);
			else this.activeSessionWork.set(sessionId, next);
		};
	}

	noteSessionWork(sessionId: string): void {
		if (!sessionId || !this.onSessionsWorkFn) return;
		this.onSessionsWorkFn(new Set([sessionId]));
	}

	noteSessionsWork(sessionIds: ReadonlySet<string>): void {
		if (sessionIds.size === 0 || !this.onSessionsWorkFn) return;
		this.onSessionsWorkFn(sessionIds);
	}

	/**
	 * Sessions currently running or waiting on live hotbed work (queued/running/
	 * parked commands, workspace creation, sync/follow streams, or explicit
	 * workspace saves). Used to keep their board task claim leases renewed.
	 */
	activeWorkSessionIds(): Set<string> {
		const out = new Set<string>();
		for (const [sid, count] of this.activeSessionWork) {
			if (sid && count > 0) out.add(sid);
		}
		for (const entry of this.creatingWS.values()) {
			if (entry.sessionId) out.add(entry.sessionId);
		}
		this.store.nodeState.addLiveWorkSessionIds(out);
		for (const [wsId, count] of this.activeWorkspaceSaves) {
			if (count <= 0) continue;
			try {
				const row = this.store.workspaces.get(wsId);
				if (row.session) out.add(row.session);
			} catch {
				// Workspace row already gone.
			}
		}
		return out;
	}

	/** Async mutex for placement operations. */
	async withPlacementLock<T>(fn: () => Promise<T> | T): Promise<T> {
		let release!: () => void;
		const next = new Promise<void>((r) => {
			release = r;
		});
		const prev = this.placingChain;
		this.placingChain = prev.then(() => next);
		await prev;
		try {
			return await fn();
		} finally {
			release();
		}
	}

	/** Per-session async mutex matching Go's lockSession. */
	async withSessionLock<T>(id: string, fn: () => Promise<T> | T): Promise<T> {
		let release!: () => void;
		const next = new Promise<void>((r) => {
			release = r;
		});
		const prev = this.sessionChains.get(id) ?? Promise.resolve();
		const tail = prev.then(() => next);
		this.sessionChains.set(id, tail);
		await prev;
		try {
			return await fn();
		} finally {
			release();
			if (this.sessionChains.get(id) === tail) {
				this.sessionChains.delete(id);
			}
		}
	}

	markCreatingWS(id: string, runtime = "", sessionId = ""): void {
		let resolve!: () => void;
		const promise = new Promise<void>((r) => {
			resolve = r;
		});
		this.creatingWS.set(id, { promise, resolve, runtime, sessionId });
	}

	unmarkCreatingWS(id: string): void {
		const entry = this.creatingWS.get(id);
		if (entry) {
			this.creatingWS.delete(id);
			entry.resolve();
		}
		// Keep a short post-create bridge reservation until Sync starts (which
		// pins the claim across its full duration) or RunCommand lands on the
		// worker's next heartbeat.
		const claim = this.pendingNodeClaims.get(id);
		if (claim && !this.syncingWS.has(id)) {
			const bridgeUntil = this.now() + POST_READY_CLAIM_BRIDGE_MS;
			if (bridgeUntil < claim.expiresAtMs) {
				claim.expiresAtMs = bridgeUntil;
			}
		}
	}

	noteWorkspaceMigrated(wsId: string, nowMs: number): void {
		if (!wsId) return;
		this.recentMigrations.set(wsId, nowMs);
		if (this.recentMigrations.size > 512) {
			const cutoff = nowMs - 10 * 60_000;
			for (const [id, at] of this.recentMigrations) {
				if (at < cutoff) this.recentMigrations.delete(id);
			}
		}
	}

	wasWorkspaceMigratedRecently(wsId: string, nowMs: number, windowMs: number): boolean {
		const at = this.recentMigrations.get(wsId);
		if (at === undefined) return false;
		if (nowMs - at >= windowMs) {
			this.recentMigrations.delete(wsId);
			return false;
		}
		return true;
	}

	noteWorkspaceMigrationFailed(wsId: string, targetNodeId: string, nowMs: number): void {
		if (!wsId || !targetNodeId) return;
		this.failedMigrations.set(`${wsId}\0${targetNodeId}`, nowMs);
		if (this.failedMigrations.size > 512) {
			const cutoff = nowMs - 15 * 60_000;
			for (const [key, at] of this.failedMigrations) {
				if (at < cutoff) this.failedMigrations.delete(key);
			}
		}
	}

	failedMigrationTargets(wsId: string, nowMs: number, windowMs: number): Set<string> {
		const out = new Set<string>();
		if (!wsId) return out;
		const prefix = `${wsId}\0`;
		for (const [key, at] of this.failedMigrations) {
			if (nowMs - at >= windowMs) {
				this.failedMigrations.delete(key);
				continue;
			}
			if (key.startsWith(prefix)) {
				out.add(key.slice(prefix.length));
			}
		}
		return out;
	}

	beginWorkspaceSync(wsId: string, nodeId: string): (ok: boolean) => void {
		if (!wsId || !nodeId) return () => {};
		const cur = this.syncingWS.get(wsId);
		if (cur) {
			cur.count += 1;
			cur.nodeId = nodeId;
		} else {
			this.syncingWS.set(wsId, { nodeId, count: 1 });
		}
		let done = false;
		return (ok: boolean) => {
			if (done) return;
			done = true;
			const entry = this.syncingWS.get(wsId);
			if (entry) {
				entry.count -= 1;
				if (entry.count > 0) return;
				this.syncingWS.delete(wsId);
			}
			if (this.creatingWS.has(wsId)) return;
			const claim = this.pendingNodeClaims.get(wsId);
			if (!claim) return;
			if (ok) {
				// Refresh a post-sync bridge until RunCommand arrives on the worker's
				// next heartbeat/PushEvents update (#19275).
				const bridgeUntil = this.now() + POST_READY_CLAIM_BRIDGE_MS;
				if (bridgeUntil > claim.expiresAtMs) {
					claim.expiresAtMs = bridgeUntil;
				}
			} else {
				this.pendingNodeClaims.delete(wsId);
			}
		};
	}

	beginWorkspaceCommand(wsId: string, nodeId: string): () => void {
		if (!wsId || !nodeId) return () => {};
		const cur = this.startingCmdWS.get(wsId);
		if (cur) {
			cur.count += 1;
			cur.nodeId = nodeId;
		} else {
			this.startingCmdWS.set(wsId, { nodeId, count: 1 });
		}
		let done = false;
		return () => {
			if (done) return;
			done = true;
			const entry = this.startingCmdWS.get(wsId);
			if (!entry) return;
			entry.count -= 1;
			if (entry.count <= 0) {
				this.startingCmdWS.delete(wsId);
			}
		};
	}

	noteRecentWorkspaceCommand(
		wsId: string,
		cmdId: string,
		nowMs = this.now(),
		ttlMs = POST_READY_CLAIM_BRIDGE_MS,
	): void {
		if (!wsId || !cmdId) return;
		let cmds = this.recentCmdWS.get(wsId);
		if (!cmds) {
			cmds = new Map();
			this.recentCmdWS.set(wsId, cmds);
		}
		cmds.set(cmdId, nowMs + ttlMs);
	}

	/**
	 * Reports whether the controller already knows wsId is syncing, sending a
	 * command, or has a just-confirmed command not yet reflected in sourceView
	 * (closing the heartbeat lag window against cold auto-migration, #19739).
	 */
	isWorkspaceBusyInController(
		wsId: string,
		sourceView?: ReadonlyNodeView,
		nowMs = this.now(),
	): boolean {
		if (!wsId) return false;
		if (this.syncingWS.has(wsId) || this.startingCmdWS.has(wsId)) {
			return true;
		}
		const recent = this.recentCmdWS.get(wsId);
		if (!recent || recent.size === 0) return false;
		let unseen = false;
		for (const [cmdId, expiresAt] of recent) {
			if (expiresAt <= nowMs) {
				recent.delete(cmdId);
				continue;
			}
			const inView = sourceView?.commands.some((c) => c.id === cmdId) ?? false;
			if (inView || this.store.commands.finished?.(cmdId)) {
				recent.delete(cmdId);
				continue;
			}
			unseen = true;
		}
		if (recent.size === 0) {
			this.recentCmdWS.delete(wsId);
		}
		return unseen;
	}

	reserveNodeClaim(
		wsId: string,
		nodeId: string,
		memoryBytes: bigint,
		diskBytes: bigint,
		nowMs = this.now(),
		ttlMs = 120_000,
		vcpus = 0,
	): void {
		if (!wsId || !nodeId) return;
		this.pendingNodeClaims.set(wsId, {
			nodeId,
			memoryBytes: memoryBytes > 0n ? memoryBytes : 0n,
			diskBytes: diskBytes > 0n ? diskBytes : 0n,
			vcpus: vcpus > 0 ? vcpus : 0,
			expiresAtMs: nowMs + ttlMs,
		});
	}

	releaseNodeClaim(wsId: string): void {
		this.pendingNodeClaims.delete(wsId);
	}

	pendingNodeResources(
		views: readonly ReadonlyNodeView[],
		nowMs = this.now(),
	): Map<string, PendingNodeResources> {
		const out = new Map<
			string,
			{
				memoryBytes: bigint;
				diskBytes: bigint;
				vcpus: number;
				count: number;
				workspaceIds: Set<string>;
			}
		>();
		for (const c of this.pendingClaims(views, nowMs)) {
			const cur = out.get(c.nodeId);
			if (cur) {
				cur.memoryBytes += c.memoryBytes;
				cur.diskBytes += c.diskBytes;
				cur.vcpus += c.vcpus;
				cur.count += 1;
				cur.workspaceIds.add(c.workspaceId);
			} else {
				out.set(c.nodeId, {
					memoryBytes: c.memoryBytes,
					diskBytes: c.diskBytes,
					vcpus: c.vcpus,
					count: 1,
					workspaceIds: new Set([c.workspaceId]),
				});
			}
		}
		return out;
	}

	/**
	 * What a node is to keep room for though it has no command of it yet, so
	 * that its queue does not give the room to a session with a lower priority:
	 * the highest priority that waits for the node, and the runs placed there
	 * whose workspace is still made or synced.
	 */
	keptRooms(nodeId: string): KeptRoom[] {
		const priorities = this.store.sessions.priorities();
		if (priorities.size === 0) return [];
		const views = this.readonlyViews().filter((nv) => nv.node.id === nodeId);
		const rooms: KeptRoom[] = [];
		for (const nv of views) {
			const next = this.capacityWaiters.next(nv.node.hostname);
			if (next) {
				rooms.push(create(KeptRoomSchema, { sessionId: next.session, priority: next.priority }));
			}
		}
		for (const c of this.pendingClaims(views, this.now())) {
			if (c.nodeId !== nodeId || !this.store.workspaces.isLive(c.workspaceId)) continue;
			const sessionId = this.store.workspaces.get(c.workspaceId).session;
			rooms.push(
				create(KeptRoomSchema, {
					sessionId,
					priority: priorities.get(sessionId) ?? 0,
					memoryBytes: c.memoryBytes > 0n ? c.memoryBytes : DEFAULT_VM_MEMORY_ESTIMATE_BYTES,
				}),
			);
		}
		return rooms;
	}

	/**
	 * The claims on nodes of runs placed there that have no live
	 * command in views yet: pendingNodeClaims, less those that are over, and
	 * the syncs of workspaces that had none.
	 */
	private pendingClaims(views: readonly ReadonlyNodeView[], nowMs: number): PendingClaim[] {
		const out: PendingClaim[] = [];
		if (this.pendingNodeClaims.size === 0 && this.syncingWS.size === 0) return out;
		const liveCmdWsByNode = new Map<string, Set<string>>();
		const vmNodes = new Set<string>();
		for (const nv of views) {
			if (nv.hb?.resources?.runtimes.includes("vm")) {
				vmNodes.add(nv.node.id);
			}
			let liveWs: Set<string> | undefined;
			for (const c of nv.commands) {
				if (
					c.workspaceId &&
					(c.state === CommandState.RUNNING ||
						c.state === CommandState.QUEUED ||
						c.state === CommandState.PARKED)
				) {
					if (!liveWs) {
						liveWs = new Set<string>();
						liveCmdWsByNode.set(nv.node.id, liveWs);
					}
					liveWs.add(c.workspaceId);
				}
			}
		}
		for (const [wsId, claim] of this.pendingNodeClaims) {
			const isCreating = this.creatingWS.has(wsId);
			const isSyncing = this.syncingWS.has(wsId);
			if (!isCreating) {
				if (!isSyncing && nowMs >= claim.expiresAtMs) {
					this.pendingNodeClaims.delete(wsId);
					continue;
				}
				if (liveCmdWsByNode.get(claim.nodeId)?.has(wsId)) {
					// Worker heartbeat now accounts for this workspace's live command directly.
					this.pendingNodeClaims.delete(wsId);
					continue;
				}
			}
			out.push({ ...claim, workspaceId: wsId });
		}
		for (const [wsId, entry] of this.syncingWS) {
			if (entry.count <= 0) continue;
			if (out.some((c) => c.workspaceId === wsId && c.nodeId === entry.nodeId)) continue;
			if (liveCmdWsByNode.get(entry.nodeId)?.has(wsId)) continue;
			const mem = vmNodes.has(entry.nodeId) ? DEFAULT_VM_MEMORY_ESTIMATE_BYTES : 0n;
			out.push({
				workspaceId: wsId,
				nodeId: entry.nodeId,
				memoryBytes: mem,
				diskBytes: 0n,
				vcpus: 0,
			});
		}
		return out;
	}

	creatingWorkspacesSet(): Set<string> {
		return new Set(this.creatingWS.keys());
	}

	beginMigrationCutover(wsId: string): () => void {
		let resolve!: () => void;
		const promise = new Promise<void>((r) => {
			resolve = r;
		});
		const entry = { promise, resolve };
		this.migrationCutovers.set(wsId, entry);
		let released = false;
		return () => {
			if (released) return;
			released = true;
			if (this.migrationCutovers.get(wsId) === entry) {
				this.migrationCutovers.delete(wsId);
			}
			resolve();
		};
	}

	async awaitMigrationCutover(wsId: string, timeoutMs = 15_000): Promise<void> {
		const entry = this.migrationCutovers.get(wsId);
		if (!entry) return;
		let timer: ReturnType<typeof setTimeout> | undefined;
		try {
			await Promise.race([
				entry.promise,
				new Promise<void>((resolve) => {
					timer = setTimeout(resolve, timeoutMs);
				}),
			]);
		} finally {
			if (timer !== undefined) clearTimeout(timer);
		}
	}

	/**
	 * clusterCladefsStore is the store the cluster's cladefs secrets name
	 * (cladefsd-env and cladefs-master-key): every node's daemon must run
	 * with them. Undefined while the cluster has none.
	 */
	clusterCladefsStore(): Promise<CladefsStore> | undefined {
		const env = this.store.cloud.secret("cladefsd-env")?.value ?? "";
		const key = this.store.cloud.secret("cladefs-master-key")?.value ?? "";
		if (!env || !key) return undefined;
		if (this.clusterStore?.env !== env || this.clusterStore.key !== key) {
			this.clusterStore = { env, key, store: describeSecrets(env, key) };
		}
		return this.clusterStore.store;
	}

	withOnline(n: Node): Node {
		const nowMs = this.now();
		n.reserved = this.store.cloud.isReserved(n.id);
		if (n.lastSeen === undefined) {
			n.online = false;
			return n;
		}
		const ageMs = nowMs - Number(n.lastSeen);
		if (ageMs <= ONLINE_WINDOW_MS) {
			n.online = true;
			return n;
		}
		// FleetStore throttles SQLite nodes.last_seen writes to
		// HEARTBEAT_PERSIST_INTERVAL_MS (60s), while ONLINE_WINDOW_MS is 15s.
		// Right after a ControllerDO restart/eviction, in-memory liveBeats is
		// empty so actively beating workers whose tunnels are still live in
		// WorkerTunnelDO would otherwise blink offline for 1-5s until their
		// next heartbeat arrives (#17500). Keep tunnel-connected workers online
		// through one ONLINE_WINDOW_MS boot grace window.
		const sinceBootMs = nowMs - this.bootedAtMs;
		n.online =
			sinceBootMs >= 0 &&
			sinceBootMs <= ONLINE_WINDOW_MS &&
			ageMs <= HEARTBEAT_PERSIST_INTERVAL_MS + ONLINE_WINDOW_MS &&
			this.tunnel.isConnected(n.id);
		return n;
	}

	findNodeByNameOrId(name: string): NodeRow {
		for (const r of this.store.fleet.list()) {
			if (r.node.hostname === name || r.node.id === name) {
				return r;
			}
		}
		throw hotbedError(ErrorCode.NotFound, `no node is called ${name}`).withSuggestion(
			"hotbed nodes lists the nodes",
		);
	}

	/**
	 * Retires a node gone for good: it leaves the fleet and placement, its
	 * history stays, and cladefs forgets its daemon's incarnation.
	 */
	async retireNode(r: NodeRow): Promise<void> {
		const nowMs = this.now();
		this.store.fleet.retire(r.node.id, nowMs);
		await this.workers.markRetired(r.node.id, nowMs);
		const inc = r.hb?.cladefsIncarnation ?? 0n;
		if (inc > 0n) {
			this.store.cladefs.recordRetiredIncarnation(inc, r.node.id, r.node.hostname, nowMs);
		}
	}

	findNodeByHost(host: string): NodeRow {
		for (const r of this.store.fleet.list()) {
			if (r.node.hostname === host) return r;
		}
		throw hotbedError(ErrorCode.NotFound, `no node is called ${host}`).withSuggestion(
			"hotbed nodes lists the nodes; a worker joins with hotbed worker init",
		);
	}

	follows(res: Resources | undefined): number {
		if (!this.builds.buildForNode(res)) return 0;
		return this.builds.currentBuildNumber();
	}

	/**
	 * Lightweight read-only view of every node's cached bases, workspaces, commands,
	 * and steps. Skips per-message deep cloning, heartbeat overlay, and session
	 * project hydration — callers MUST NOT mutate any returned protobuf message.
	 */
	readonlyViews(): ReadonlyNodeView[] {
		const rows = this.store.fleet.list();
		const all = this.store.nodeState.allViewsReadonly();
		return rows.map((n) => {
			const v = all.get(n.node.id);
			const node = this.withOnline(n.node);
			return {
				...n,
				node,
				online: node.online,
				tunnelConnected: this.tunnel.isConnected(n.node.id),
				bases: v?.bases ?? [],
				workspaces: v?.workspaces ?? [],
				commands: v?.commands ?? [],
				projectSteps: v?.projectSteps ?? [],
			};
		});
	}

	/** Live commands of a session (or all, for ""), by node. See liveFromNodes. */
	liveNodeCommands(
		nvs: readonly ReadonlyNodeView[],
		nodeIds: Set<string> | null,
		sessionId: string,
	): Promise<Map<string, Command[]>> {
		return this.liveFromNodes(nvs, nodeIds, async (nv) => {
			const res = await this.tunnel.callUnary(
				nv.node.id,
				nv.node.hostname,
				"/hotbed.v1.WorkspaceService/ListCommands",
				ListCommandsRequestSchema,
				create(ListCommandsRequestSchema, { sessionId }),
				ListCommandsResponseSchema,
				LIVE_QUERY_TIMEOUT_MS,
			);
			return res.commands;
		});
	}

	/** Live workspaces, by node. See liveFromNodes. */
	liveNodeWorkspaces(
		nvs: readonly ReadonlyNodeView[],
		nodeIds: Set<string> | null,
	): Promise<Map<string, Workspace[]>> {
		return this.liveFromNodes(nvs, nodeIds, async (nv) => {
			const res = await this.tunnel.callUnary(
				nv.node.id,
				nv.node.hostname,
				"/hotbed.v1.WorkspaceService/ListWorkspaces",
				ListWorkspacesRequestSchema,
				create(ListWorkspacesRequestSchema, {}),
				ListWorkspacesResponseSchema,
				LIVE_QUERY_TIMEOUT_MS,
			);
			for (const ws of res.workspaces) ws.node = nv.node.hostname;
			return res.workspaces;
		});
	}

	/**
	 * Asks each online node with a connected tunnel (of nodeIds, or all) for
	 * its live items in parallel, and files each item under its session's
	 * project. A node that does not answer is left out of the map: its caller
	 * falls back to the cached node_state view.
	 */
	private async liveFromNodes<T extends { sessionId: string; project: string }>(
		nvs: readonly ReadonlyNodeView[],
		nodeIds: Set<string> | null,
		ask: (nv: ReadonlyNodeView) => Promise<T[]>,
	): Promise<Map<string, T[]>> {
		const targets = nvs.filter(
			(nv) =>
				nv.online && this.tunnel.isConnected(nv.node.id) && (!nodeIds || nodeIds.has(nv.node.id)),
		);
		const live = new Map<string, T[]>();
		if (targets.length === 0) return live;

		await Promise.all(
			targets.map(async (nv) => {
				try {
					live.set(nv.node.id, await ask(nv));
				} catch {
					// Fall back to cached node_state view
				}
			}),
		);

		const sessIds: string[] = [];
		for (const items of live.values()) {
			for (const it of items) if (it.sessionId) sessIds.push(it.sessionId);
		}
		const sessProj = this.store.sessions.projectsFor(sessIds);
		for (const items of live.values()) {
			for (const it of items) {
				const p = sessProj.get(it.sessionId);
				if (p) it.project = p;
			}
		}
		return live;
	}

	madeBy(caller: CallerIdentity, reason: string): Stamp {
		return create(StampSchema, {
			at: BigInt(this.now()),
			host: caller.hostname || this.controllerName,
			reason,
		});
	}

	makeStamp(
		caller: CallerIdentity,
		opts: {
			sessionId?: string;
			actorKind?: ActorKind;
			reason?: string;
			model?: string;
			subagent?: string;
			t3codeThreadId?: string;
			fallbackModel?: string;
		},
	): { by: Stamp; project: Project | null; session: Session | null } {
		const sessionId = (opts.sessionId ?? "").trim();
		const reason = opts.reason ?? "";
		const reqKind = opts.actorKind ?? ActorKind.UNSPECIFIED;
		if (reqKind === ActorKind.USER && sessionId) {
			throw hotbedError(
				ErrorCode.InvalidArgs,
				"a user action cannot also name an agent session",
			).withSuggestion("omit -s/--session when passing --as-user");
		}
		if (reqKind === ActorKind.AGENT && !sessionId) {
			throw hotbedError(
				ErrorCode.InvalidArgs,
				"name the session making the change: questions and reviews record which session did what",
			).withSuggestion("pass -s SESSION, set HOTBED_SESSION, or run `hotbed session start`");
		}
		if (!sessionId) {
			const by = create(StampSchema, {
				at: BigInt(this.now()),
				actorKind: ActorKind.USER,
				session: "",
				host: caller.hostname,
				reason,
				user: caller.login || caller.userId || "",
			});
			return { by, project: null, session: null };
		}
		const sess = this.store.sessions.live(sessionId, this.now());
		const project = this.store.projects.get(sess.project);
		const model = (opts.model ?? "").trim() || sess.model || (opts.fallbackModel ?? "").trim();
		const subagent = (opts.subagent ?? "").trim();
		const t3codeThreadId =
			validateT3CodeThreadId(opts.t3codeThreadId ?? "") || sess.t3codeThreadId || "";
		const by = create(StampSchema, {
			at: BigInt(this.now()),
			actorKind: ActorKind.AGENT,
			session: sessionId,
			host: caller.hostname,
			reason,
			model,
			subagent,
			t3codeThreadId,
		});
		return { by, project, session: sess };
	}

	userStamp(
		caller: CallerIdentity,
		sessionId: string,
		reason: string,
	): { by: Stamp; project: Project | null } {
		const { by, project } = this.makeStamp(caller, { sessionId, reason });
		return { by, project };
	}

	agentStamp(
		caller: CallerIdentity,
		sessionId: string,
		reason: string,
		extra?: { model?: string; subagent?: string; t3codeThreadId?: string; fallbackModel?: string },
	): { by: Stamp; project: Project; session: Session } {
		const res = this.makeStamp(caller, {
			sessionId,
			actorKind: ActorKind.AGENT,
			reason,
			...extra,
		});
		return { by: res.by, project: res.project!, session: res.session! };
	}

	/**
	 * Releases workspace id on its worker and then its row. reason says who
	 * released it and why: a later call that needed the workspace reports it.
	 */
	async releaseWorkspace(id: string, reason: string): Promise<void> {
		const w = this.store.workspaces.get(id);
		// A retired node is gone for good and will never send another heartbeat;
		// skip the worker RPC and release the controller's workspace record directly.
		if (this.store.fleet.isMember(w.node)) {
			const row = this.store.fleet.get(w.node);
			const node = this.withOnline(row.node);
			if (node.online && this.tunnel.isConnected(w.node)) {
				try {
					await this.tunnel.callUnary(
						w.node,
						row.node.hostname,
						"/hotbed.v1.WorkspaceService/ReleaseWorkspace",
						ReleaseWorkspaceRequestSchema,
						create(ReleaseWorkspaceRequestSchema, { id }),
						ReleaseWorkspaceResponseSchema,
						WORKER_RPC_TIMEOUT_MS,
					);
				} catch (err) {
					const c = codeOf(err);
					if (c !== ErrorCode.NotFound) {
						throw err;
					}
				}
			} else {
				throw hotbedError(ErrorCode.WorkerUnreachable, `${row.node.hostname} is offline`, {
					retryable: true,
				});
			}
		}
		this.store.workspaces.release(id, this.now(), reason);
		this.clearBaseCaptureForWorkspace(id);
		this.releaseNodeClaim(id);
	}

	async endSession(id: string, reason: string, requireLive = false): Promise<Session> {
		return this.withSessionLock(id, async () => {
			const sess = this.store.sessions.get(id);
			if (requireLive && sess.endedAt !== undefined) {
				throw sessionEndedError(id, sess.endReason);
			}
			const wss = this.store.sessions.endAndWorkspaces(id, reason, this.now());
			return this.finishEndSession(id, reason, wss);
		});
	}

	async finishEndSession(id: string, reason: string, wss: WorkspaceRow[]): Promise<Session> {
		const runs = this.store.schedules.liveRunsOfSession(id);
		const ended = BigInt(this.now());
		for (const run of runs) {
			run.outcome = RunOutcome.CANCELLED;
			run.reason = `its session ended: ${reason}`;
			run.endedAt = ended;
			this.store.schedules.updateLiveRun(run);
		}
		await Promise.all(
			wss.map(async (ws) => {
				try {
					await this.releaseWorkspace(ws.id, `session ${id} ended: ${reason}`);
				} catch (err) {
					const c = codeOf(err);
					if (c === ErrorCode.NotFound) return;
					if (c === ErrorCode.WorkerUnreachable) {
						// Worker's next heartbeat releases it.
						return;
					}
					this.store.daemonLogs.log(
						DaemonLogLevel.WARN,
						"release workspace on session end",
						{ workspace: ws.id, session: id, err: String(err) },
						this.now(),
					);
				}
			}),
		);
		this.sessionWakes.wake(id);
		return this.store.sessions.get(id);
	}

	loseRuns(commandIds: string[]): void {
		if (commandIds.length === 0) return;
		const set = new Set(commandIds);
		const ended = BigInt(this.now());
		for (const run of this.store.schedules.allLiveRuns()) {
			// One still starting may have a command its worker had and lost.
			const id = run.commandId || run.startingCommandId;
			if (!id || !set.has(id)) continue;
			run.outcome = RunOutcome.CANCELLED;
			run.reason = LOST_DETAIL;
			run.endedAt = ended;
			this.store.schedules.updateLiveRun(run);
		}
	}

	settleScheduleRunsSync(): Array<{ id: string; reason: string }> {
		const toEnd: Array<{ id: string; reason: string }> = [];
		for (const run of this.store.schedules.allLiveRuns()) {
			if (!run.commandId) continue;
			const f = this.store.commands.finished(run.commandId);
			if (!f) continue;
			run.endedAt = f.endedAt;
			run.exitCode = f.exitCode;
			run.reason = f.reason;
			if (f.state === CommandState.SUCCEEDED) {
				run.outcome = RunOutcome.SUCCEEDED;
			} else if (f.state === CommandState.CANCELLED) {
				run.outcome = RunOutcome.CANCELLED;
			} else {
				run.outcome = RunOutcome.FAILED;
				if (!run.reason && f.exitCode !== undefined) {
					run.reason = `exited ${f.exitCode}`;
				}
			}
			if (run.outcome !== RunOutcome.SUCCEEDED) {
				this.store.sessions.touch(run.sessionId, this.now());
			}
			const updated = this.store.schedules.updateLiveRun(run);
			if (updated && run.outcome === RunOutcome.SUCCEEDED) {
				toEnd.push({ id: run.sessionId, reason: "its scheduled run succeeded" });
			}
		}
		return toEnd;
	}

	async finishSettledRuns(
		toEnd: Array<{ id: string; reason: string }>,
		opts?: { skipCISettle?: boolean },
	): Promise<void> {
		for (const e of toEnd) {
			try {
				await this.endSession(e.id, e.reason);
			} catch (err) {
				this.store.daemonLogs.log(
					DaemonLogLevel.ERROR,
					"end session of scheduled run",
					{ session: e.id, err: String(err) },
					this.now(),
				);
			}
		}
		if (!opts?.skipCISettle && this.onRunsSettledFn) {
			await this.onRunsSettledFn();
		}
	}

	async settleRuns(opts?: { skipCISettle?: boolean }): Promise<void> {
		const toEnd = this.settleScheduleRunsSync();
		await this.finishSettledRuns(toEnd, opts);
	}

	async reapIdle(): Promise<void> {
		const nowMs = this.now();
		const idleMs = this.sessionIdleMs();
		const graceMs = this.offlineGraceMs();
		const cutoff = nowMs - idleMs;
		const ids = this.store.sessions.idle(cutoff);
		if (ids.length === 0) return;
		const rows = this.store.fleet.list();
		const offline = new Set<string>();
		for (const r of rows) {
			const recent = r.node.lastSeen !== undefined && nowMs - Number(r.node.lastSeen) < graceMs;
			const node = this.withOnline(r.node);
			if (!node.online && recent) offline.add(node.id);
		}
		// Never abandon sessions belonging to active CI runs or running CI jobs;
		// their lifetime is governed by the job's `timeout-minutes` (default 360m),
		// not the interactive 60m session idle timeout (board #16150).
		const activeCISessions = new Set<string>();
		const runningCIWorkspaces = new Set<string>();
		for (const r of this.store.ci.activeRuns()) {
			if (r.sessionId) activeCISessions.add(r.sessionId);
		}
		for (const j of this.store.ci.runningJobs()) {
			if (j.workspaceId) runningCIWorkspaces.add(j.workspaceId);
		}
		for (const id of ids) {
			await this.withSessionLock(id, async () => {
				const sess = this.store.sessions.tryGet(id);
				if (!sess || sess.endedAt !== undefined) return;
				if (activeCISessions.has(id)) {
					return;
				}
				if (
					sess.workspaces.some((w) => w.releasedAt === undefined && runningCIWorkspaces.has(w.id))
				) {
					return;
				}
				if (sess.workspaces.some((w) => w.releasedAt === undefined && offline.has(w.nodeId))) {
					return;
				}
				if (
					sess.workspaces.some(
						(w) => w.releasedAt === undefined && this.hasActiveWorkspaceSave(w.id),
					)
				) {
					return;
				}
				const releasedWS = new Set(
					sess.workspaces.filter((w) => w.releasedAt !== undefined).map((w) => w.id),
				);
				const liveWS: Workspace[] = [];
				const liveCmds: Command[] = [];
				for (const v of this.store.nodeState.allViewsReadonly().values()) {
					for (const ws of v.workspaces) {
						if (
							ws.sessionId === id &&
							ws.state !== WorkspaceState.RELEASED &&
							!releasedWS.has(ws.id)
						) {
							liveWS.push(ws);
						}
					}
					for (const c of v.commands) {
						if (c.sessionId === id && c.kind !== "freshen") {
							liveCmds.push(c);
						}
					}
				}
				const effectiveIdle = effectiveSessionIdleMs({
					baseIdleMs: idleMs,
					lastActiveAtMs: Number(sess.lastActiveAt),
					workspaces: liveWS,
					commands: liveCmds,
				});
				const effectiveCutoff = nowMs - effectiveIdle;
				if (Number(sess.lastActiveAt) > effectiveCutoff) {
					return;
				}
				const reason = `abandoned: nothing called it for ${formatIdleDuration(effectiveIdle)}`;
				const { ended, workspaces } = this.store.sessions.endIfIdleAndWorkspaces(
					id,
					reason,
					this.now(),
					effectiveCutoff,
				);
				if (!ended) return;
				await this.finishEndSession(id, reason, workspaces);
			});
		}
	}

	maybePrune(): void {
		const nowMs = this.now();
		if (this.lastPruneAt === 0) {
			const stored = Number(this.store.meta.get("last_prune_at") ?? "0");
			if (Number.isFinite(stored) && stored > 0) {
				this.lastPruneAt = stored;
			}
		}
		if (nowMs - this.lastPruneAt < 10 * 60_000) return;
		this.lastPruneAt = nowMs;
		this.store.meta.set("last_prune_at", String(nowMs));
		this.store.prune(nowMs);
	}
}

/**
 * Computes the effective idle timeout for a live session.
 *
 * Normally this is `baseIdleMs` (default 1h). If the session holds an
 * unreleased workspace that is capturing/saving its disk (`captureBase: true`,
 * from `--capture-base` or auto-capture) with an ongoing non-paused,
 * non-server, non-bench command, the grace window is extended to
 * `max(2 * baseIdleMs, baseIdleMs + ranBeforeIdleMs)` where `ranBeforeIdleMs`
 * is how long the command had already run when the session was last touched.
 * That gives the job at least 2x what it has already run in total (e.g., a
 * build that ran 1h before going idle gets at least 2h more runway; one
 * detached immediately gets 2h).
 */
export function effectiveSessionIdleMs(opts: {
	baseIdleMs: number;
	lastActiveAtMs: number;
	workspaces: readonly Workspace[];
	commands: readonly Command[];
}): number {
	const { baseIdleMs, lastActiveAtMs, workspaces, commands } = opts;
	const capturingWS = new Set<string>();
	for (const ws of workspaces) {
		if (ws.state !== WorkspaceState.RELEASED && ws.captureBase) {
			capturingWS.add(ws.id);
		}
	}
	if (capturingWS.size === 0) return baseIdleMs;

	let effective = baseIdleMs;
	for (const cmd of commands) {
		if (!capturingWS.has(cmd.workspaceId)) continue;
		if (cmd.kind === "server" || cmd.bench) continue;
		if (
			cmd.state !== CommandState.RUNNING &&
			cmd.state !== CommandState.QUEUED &&
			cmd.state !== CommandState.PARKED
		) {
			continue;
		}
		const startedAt =
			cmd.startedAt !== undefined && cmd.startedAt > 0n
				? Number(cmd.startedAt)
				: Number(cmd.queuedAt);
		const ranBeforeIdleMs = startedAt > 0 ? Math.max(0, lastActiveAtMs - startedAt) : 0;
		const extended = Math.max(2 * baseIdleMs, baseIdleMs + ranBeforeIdleMs);
		if (extended > effective) effective = extended;
	}
	return effective;
}

function formatIdleDuration(ms: number): string {
	const idleSec = Math.round(ms / 1000);
	const hrs = Math.floor(idleSec / 3600);
	const mins = Math.floor((idleSec % 3600) / 60);
	const secs = idleSec % 60;
	return hrs > 0 ? `${hrs}h${mins}m${secs}s` : mins > 0 ? `${mins}m${secs}s` : `${secs}s`;
}

export function inProject(
	what: string,
	id: number,
	ofProject: string,
	project: Project | null,
	by: Stamp,
): void {
	if (!project || ofProject === project.name) return;
	throw hotbedError(
		ErrorCode.Conflict,
		`${what} ${id} is project ${ofProject}'s; session ${by.session} works on ${project.name}`,
	).withSuggestion(`leave it to a session of ${ofProject}`);
}

export function stamped(st?: Stamp): string {
	let who = "by the user";
	if (st?.session) who = `by ${st.session}`;
	if (st?.host) who += ` on ${st.host}`;
	const d = new Date(Number(st?.at ?? 0n));
	return `${who} at ${d.toISOString().replace("T", " ").slice(0, 19)}`;
}

/**
 * Returns a base view with live heartbeat size/progress overlaid. When no live
 * overlay applies, returns the cached read-only Base directly without cloning.
 */
export function hydrateBaseView(
	b: Base,
	nv: ReadonlyNodeView,
	baseUsage?: ReadonlyMap<string, HeartbeatRequest["bases"][number]>,
): Base {
	if (!nv.online || !nv.hb) return b;
	const u = baseUsage ? baseUsage.get(b.id) : nv.hb.bases.find((entry) => entry.id === b.id);
	if (!u) return b;
	const copy = clone(BaseSchema, b);
	copy.sizeBytes = u.sizeBytes;
	if (copy.state === BaseState.BUILDING) copy.progress = u.progress;
	return copy;
}

/**
 * Clones a single cached workspace from a ReadonlyNodeView and hydrates its
 * node hostname, session project, and live heartbeat byte counters.
 */
export function hydrateWorkspaceView(
	ws: Workspace,
	nv: ReadonlyNodeView,
	project?: string,
	wsUsage?: ReadonlyMap<string, HeartbeatRequest["workspaces"][number]>,
): Workspace {
	const copy = clone(WorkspaceSchema, ws);
	copy.node = nv.node.hostname;
	if (project) copy.project = project;
	if (nv.online && nv.hb) {
		const u = wsUsage
			? wsUsage.get(copy.id)
			: nv.hb.workspaces.find((entry) => entry.id === copy.id);
		if (u) {
			copy.exclusiveBytes = u.exclusiveBytes;
			copy.sharedBytes = u.sharedBytes;
		}
	}
	return copy;
}

/**
 * Clones a single cached command from a ReadonlyNodeView and hydrates its
 * session project and live heartbeat resource/progress counters.
 */
export function hydrateCommandView(
	c: Command,
	nv: ReadonlyNodeView,
	project?: string,
	cmdUsage?: ReadonlyMap<string, HeartbeatRequest["commands"][number]>,
): Command {
	const copy = clone(CommandSchema, c);
	if (project) copy.project = project;
	if (nv.online && nv.hb && isCommandLive(copy.state)) {
		const u = cmdUsage
			? cmdUsage.get(copy.id)
			: nv.hb.commands.find((entry) => entry.id === copy.id);
		if (u) {
			copy.cpuCores = u.cpuCores;
			copy.memoryBytes = u.memoryBytes;
			copy.swapBytes = u.swapBytes;
			copy.droppedOutputBytes = u.droppedOutputBytes;
			if (copy.state === CommandState.QUEUED && u.reason) copy.reason = u.reason;
			if (u.progress && (!copy.progress || u.progress.updatedAt >= copy.progress.updatedAt)) {
				copy.progress = u.progress;
			}
		}
	}
	return copy;
}
