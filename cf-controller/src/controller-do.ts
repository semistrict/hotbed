import { SandboxScheduler, type SandboxRequest, type SandboxResult } from "./sandboxes.ts";
import { canonicalOrgId, doNameForOrg } from "./orgs.ts";
import { D7Dispatch } from "./d7-dispatch.ts";
import { D7 } from "./d7.ts";
import { d7Api } from "./d7-api.ts";
import type { CellUsageResult, CollectorBindings } from "./collector.ts";
import { DurableObject } from "cloudflare:workers";
import { drizzle, type DrizzleSqliteDODatabase } from "drizzle-orm/durable-sqlite";
import { migrate } from "drizzle-orm/durable-sqlite/migrator";
import migrations from "../drizzle/migrations.js";
import { handleAdminRoute } from "./admin-routes.ts";
import { handleSyncBundleRoute } from "./sync-bundles-route.ts";
import {
	authenticateRequest,
	INTERNAL_DEFAULT_DO_HEADER,
	INTERNAL_ORG_HEADER,
	INTERNAL_ORIGIN_HEADER,
	isOrgAdminCaller,
	type AuthEnv,
	type CallerIdentity,
} from "./auth.ts";
import { canonicalBouncerOrigin } from "./bouncer.ts";
import { BuildDistributor, normalizeArtifactKey, type BuildsEnv } from "./builds.ts";
import { CommandStoreClient, type CommandDO } from "./command-do.ts";
import { WorkerStoreClient, type WorkerDO } from "./worker-do.ts";
import { createConnectFetchDispatcher, type ConnectFetchDispatcher } from "./connect-adapter.ts";
import { ControllerContext } from "./context.ts";
import * as dbSchema from "./db/schema.ts";
import {
	CONTROLLER_ADMIN_DENIED_TABLES,
	executeReadOnlySqlRpc,
	inspectDoSchema,
	type DoSchemaInfo,
	type DoSqlRpcResult,
	type SqlParamValue,
} from "./do-sql.ts";
import { decodeCrockfordBase32, decodePathSegment, encodeCrockfordBase32 } from "./encoding.ts";
import { connectErrorResponse, ErrorCode, fromUnknownError } from "./errors.ts";
import {
	AgentService,
	BenchmarkService,
	BoardService,
	CIService,
	CloudflareAuthService,
	CloudService,
	ClusterService,
	DaemonLogLevel,
	FailureWatchService,
	FalsimService,
	GitAuthService,
	IssueService,
	MemoryService,
	QuestionService,
	ReviewService,
	ScheduleService,
	SessionService,
	SkillService,
	WorkspaceService,
} from "./gen/hotbed/v1/hotbed_pb.ts";
import { randomHex } from "./ids.ts";
import { controllerCall } from "./mcp-tools.ts";
import { handleMcp } from "./mcp-events.ts";
import { QuestionBridgeHub } from "./question-bridge.ts";
import { createAgentService } from "./services/agents.ts";
import { createBenchmarkService } from "./services/benchmarks.ts";
import {
	createBoardService,
	serveBoardAttachment,
	type BoardServiceBundle,
} from "./services/board.ts";
import { AwsProvider, parseAwsCredentials } from "./cloud/aws.ts";
import { CLOUD_POLICIES, CLOUD_PROVIDER_NAMES } from "./cloud/policies.ts";
import { directFetch } from "./cloud/provider.ts";
import { workerRelay } from "./cloud/relay.ts";
import { VULTR_API_BASE, VultrProvider } from "./cloud/vultr.ts";
import { createCloudService, type CloudServiceBundle } from "./services/cloud.ts";
import { hasReachablePendingMigrations, reconcilePendingMigrations } from "./services/migration.ts";
import {
	createCloudflareAuthService,
	type CloudflareAuthServiceBundle,
} from "./services/cfauth.ts";
import { createClusterService } from "./services/cluster.ts";
import { ciArtifactSigningSecret } from "./ci-artifacts-route.ts";
import {
	createCIService,
	type CIRunner,
	type GitHubWebhookDeliveryInput,
	type GitHubWebhookDeliveryResult,
} from "./services/ci.ts";
import { createFailureWatchService } from "./services/failure-watches.ts";
import { createFalsimService, type FalsimServiceWithMaintenance } from "./services/falsim.ts";
import { createGitAuthService } from "./services/gitauth.ts";
import { createIssueService } from "./services/issues.ts";
import { createMemoryService } from "./services/memories.ts";
import { createQuestionService } from "./services/questions.ts";
import { createReviewService } from "./services/reviews.ts";
import { createScheduleService, type ScheduleRunner } from "./services/schedules.ts";
import { createSessionService } from "./services/sessions.ts";
import { createSkillService } from "./services/skills.ts";
import { createWorkspaceService } from "./services/workspaces.ts";
import { ControllerStore, workspaceReleasedError } from "./store/index.ts";
import { idChunks } from "./store/kernel.ts";
import type { TenantRegistryDO } from "./tenant-registry-do.ts";
import { handleTestHarness, MortalTunnelClient, TestOverrides } from "./test-harness.ts";
import { parseProxyPath } from "./tunnel.ts";
import {
	WorkerTunnelClient,
	type TunnelPresenceRegistry,
	type WorkerTunnelDO,
} from "./worker-tunnel-do.ts";
import { isBouncerEnabled } from "./bouncer.ts";
import { isOrgAliasOf } from "./orgs.ts";
import type { UniversalLinksEnv } from "./universal-links.ts";

export interface ControllerEnv extends AuthEnv, BuildsEnv, CollectorBindings, UniversalLinksEnv {
	SANDBOX_CLIENTS?: string;
	CONTROLLER: DurableObjectNamespace<ControllerDO>;
	TENANT_REGISTRY?: DurableObjectNamespace<TenantRegistryDO>;
	COMMAND: DurableObjectNamespace<CommandDO>;
	WORKER: DurableObjectNamespace<WorkerDO>;
	WORKER_TUNNEL: DurableObjectNamespace<WorkerTunnelDO>;
	CLUSTER_ID?: string;
	CONTROLLER_NAME?: string;
	ALLOW_LOCAL_REPOS?: string;
	TEST_HARNESS?: string;
	ASSETS?: Fetcher;
	/** Vultr's API, which cloud nodes are rented through (default https://api.vultr.com). */
	VULTR_API_BASE?: string;
}

/** Lightweight request metadata forwarded from the edge to ControllerDO for auth & routing. */
export interface EdgeAuthRequestInfo {
	url: string;
	method: string;
	headers: [string, string][];
}

export interface EdgeErrorResponseDTO {
	ok: false;
	status: number;
	body: string;
	contentType?: string;
}

export type AuthorizeWorkerTunnelResult =
	| {
			ok: true;
			clusterId: string;
			nodeId: string;
			hostname: string;
			connectedAt: number;
	  }
	| EdgeErrorResponseDTO;

export type ResolveWorkerTargetResult =
	| {
			ok: true;
			clusterId: string;
			nodeId: string;
			host: string;
			reconnectWaitMs: number;
	  }
	| EdgeErrorResponseDTO;

export interface ControllerHealth {
	ok: true;
	clusterId: string;
	orgId?: string;
	cladefsTenantId?: number;
	orgsEnabled: boolean;
	version: string;
	build: number;
	commit: string;
	connectedWorkers: number;
}

type Refusal = { ok: false; code: string; message: string; status: number };

export type RevokeUserApiTokensResult = { ok: true; revoked: number } | Refusal;

/** Who a session check found: the body of GET /auth/check, and of checkApiToken. */
export interface AuthCheck {
	ok: true;
	login: string;
	userId?: string;
	orgId?: string;
	cladefsTenantId?: number;
	orgRole?: string;
	authMethod: string;
}

export type ApiTokenCheckResult =
	| AuthCheck
	| {
			ok: false;
			status: number;
			error: { code: string; message: string; suggestion?: string; retryable?: boolean };
	  };

/**
 * The calls a join token (hbj_...) may make: joining, and a cloud node's
 * first boot asking for the build it installs, its secrets, and reporting.
 */
const JOIN_TOKEN_PATHS = new Set([
	"/hotbed.v1.ClusterService/Join",
	"/hotbed.v1.ClusterService/GetBuild",
	"/hotbed.v1.CloudService/ReportCloudBoot",
	"/hotbed.v1.CloudService/TakeCloudBootSecrets",
]);

const ACTIVE_ALARM_MS = 15_000;
const IDLE_ALARM_MS = 60_000;
const SLOW_MAINTENANCE_STEP_MS = 2_000;
const SLOW_MAINTENANCE_TOTAL_MS = 5_000;
const SLOW_CONTROLLER_RPC_MS = 5_000;
// Streaming, long-poll, and worker-relayed blocking RPCs that legitimately stay
// open past SLOW_CONTROLLER_RPC_MS and should not trigger slow-RPC warnings.
const SLOW_RPC_EXEMPT_PATHS = new Set<string>([
	"/hotbed.v1.SessionService/WatchSession",
	"/hotbed.v1.SessionService/Poll",
	"/hotbed.v1.SessionService/EndSession",
	"/hotbed.v1.BoardService/ListBoardEvents",
	"/hotbed.v1.BoardService/ClaimBoardTask",
	"/hotbed.v1.WorkspaceService/CreateWorkspace",
	"/hotbed.v1.WorkspaceService/WatchWorkspace",
	"/hotbed.v1.WorkspaceService/Sync",
	"/hotbed.v1.WorkspaceService/DownloadFiles",
	"/hotbed.v1.WorkspaceService/PullRepoChanges",
	"/hotbed.v1.WorkspaceService/ListFiles",
	"/hotbed.v1.WorkspaceService/PutFile",
	"/hotbed.v1.WorkspaceService/DeleteFile",
	"/hotbed.v1.WorkspaceService/RunCommand",
	"/hotbed.v1.WorkspaceService/QueryOutput",
	"/hotbed.v1.WorkspaceService/StopCommand",
	"/hotbed.v1.WorkspaceService/PauseCommand",
	"/hotbed.v1.WorkspaceService/ResumeCommand",
	"/hotbed.v1.WorkspaceService/SendInput",
	"/hotbed.v1.WorkspaceService/ReleaseWorkspace",
	"/hotbed.v1.WorkspaceService/SnapshotWorkspace",
	"/hotbed.v1.WorkspaceService/CaptureWorkspaceBase",
	"/hotbed.v1.WorkspaceService/MigrateWorkspace",
	"/hotbed.v1.WorkspaceService/OpenShell",
	"/hotbed.v1.WorkspaceService/FollowLog",
	"/hotbed.v1.WorkspaceService/TraceCommand",
	"/hotbed.v1.WorkspaceService/SampleCommand",
	"/hotbed.v1.CIService/RunCIWorkflow",
	"/hotbed.v1.CIService/TriggerCIWorkflow",
	"/hotbed.v1.CIService/RerunCINode",
	"/hotbed.v1.ClusterService/DrainNode",
	"/hotbed.v1.ClusterService/StopNodeWork",
	"/hotbed.v1.ClusterService/RetireNode",
	"/hotbed.v1.ClusterService/UpgradeSystem",
	"/hotbed.v1.ClusterService/EnsureOSBaseImage",
	"/hotbed.v1.CloudService/CreateCloudNode",
	"/hotbed.v1.CloudService/DestroyCloudNode",
	"/hotbed.v1.GitAuthService/CompleteGitHubLogin",
	"/hotbed.v1.CloudflareAuthService/CompleteCloudflareLogin",
	"/hotbed.v1.FalsimService/StartFalsimRun",
	"/hotbed.v1.FalsimService/CommitFalsimRootfs",
]);
const CLUSTER_ID_META_KEY = "cluster_id";
const ORG_ID_META_KEY = "org_id";
const CLADEFS_TENANT_ID_META_KEY = "cladefs_tenant_id";
const CLADEFS_TENANT_ORG_KEY_META_KEY = "cladefs_tenant_org_key";
const TUNNEL_CONNECTED_NODES_META_KEY = "tunnel_connected_nodes";
const TENANT_REGISTRY_DO_NAME = "global";

function requestFromAuthInfo(info: EdgeAuthRequestInfo): Request {
	return new Request(info.url, {
		method: info.method || "GET",
		headers: new Headers(info.headers),
	});
}

async function errorResponseDTO(res: Response): Promise<EdgeErrorResponseDTO> {
	return {
		ok: false,
		status: res.status,
		body: await res.text(),
		contentType: res.headers.get("Content-Type") ?? undefined,
	};
}

function jsonErrorDTO(status: number, payload: unknown): EdgeErrorResponseDTO {
	return {
		ok: false,
		status,
		body: JSON.stringify(payload),
		contentType: "application/json",
	};
}

/** How long one step of the maintenance alarm may hold up the next. */
export const MAINTENANCE_STEP_TIMEOUT_MS = 45_000;

export class ControllerDO extends DurableObject<ControllerEnv> {
	private db!: DrizzleSqliteDODatabase<typeof dbSchema>;
	private store!: ControllerStore;
	private tunnel!: WorkerTunnelClient;
	private readonly connectedTunnels = new Map<string, string>();
	private d7!: D7;
	private questionBridge!: QuestionBridgeHub;
	private builds!: BuildDistributor;
	private ctrl!: ControllerContext;
	private sandboxes!: SandboxScheduler;
	async sandbox(request: SandboxRequest): Promise<SandboxResult> {
		if (canonicalOrgId(request.caller.org, this.env) !== this.ctrl.orgId) return { status: 403 };
		return this.sandboxes.handle(request);
	}
	private scheduleRunner!: ScheduleRunner;
	private ciRunner!: CIRunner;
	private boardSvc!: BoardServiceBundle;
	private cloudSvc!: CloudServiceBundle;
	private cfAuthSvc!: CloudflareAuthServiceBundle;
	private falsimSvc!: FalsimServiceWithMaintenance;
	private dispatcher!: ConnectFetchDispatcher;
	private cachedPublicOrigin: string | null = null;
	private scheduledAlarmAt: number | null = null;
	private ensureAlarmInFlight: Promise<void> | null = null;
	/** In-flight RPC AbortControllers keyed by edge cancelId (propagating client disconnect across Workers RPC). */
	private readonly inflightRequests = new Map<string, AbortController>();
	/** What /__test/* set: kept across initRuntime. */
	private readonly test = new TestOverrides();

	constructor(ctx: DurableObjectState, env: ControllerEnv) {
		super(ctx, env);
		let reconcileIds: string[] = [];
		void this.ctx
			.blockConcurrencyWhile(async () => {
				// Auto-run bundled Drizzle Kit migrations before any request or alarm is delivered.
				this.db = drizzle(this.ctx.storage, { schema: dbSchema });
				await migrate(this.db, migrations);

				this.store = new ControllerStore(this.ctx.storage, this.db);
				this.store.memories.autoApproveLegacyProposed();
				this.store.ci.reconcileOrphanedJobs(Date.now());
				this.questionBridge = new QuestionBridgeHub(this.ctx, this.store.d7.events, () =>
					this.ctrl.now(),
				);
				this.loadConnectedTunnels();
				reconcileIds = this.store.fleet.list().map((n) => n.node.id);
				// Auto-reply to question-bridge keepalive pings without waking ControllerDO.
				this.ctx.setWebSocketAutoResponse(new WebSocketRequestResponsePair("ping", "pong"));
				// Close any legacy hibernated /ws/worker sockets left on ControllerDO from
				// before WorkerTunnelDO rollout so those workers reconnect onto WorkerTunnelDO.
				for (const ws of this.ctx.getWebSockets()) {
					if (!this.questionBridge.isBridgeSocket(ws)) {
						try {
							ws.close(1012, "tunnel moved to WorkerTunnelDO");
						} catch {
							// ignore already-closed socket
						}
					}
				}
				this.initRuntime();
			})
			.then(() => {
				if (this.connectedTunnels.size > 0 || reconcileIds.length > 0) {
					this.ctx.waitUntil(
						this.tunnel
							.reconcileConnected(reconcileIds)
							.then(() => reconcilePendingMigrations(this.ctrl)),
					);
				}
			});
	}

	private loadConnectedTunnels(): void {
		this.connectedTunnels.clear();
		const raw = this.store.meta.get(TUNNEL_CONNECTED_NODES_META_KEY);
		if (!raw) return;
		try {
			const parsed = JSON.parse(raw) as Record<string, unknown>;
			if (parsed && typeof parsed === "object") {
				for (const [nodeId, connId] of Object.entries(parsed)) {
					if (nodeId && typeof connId === "string" && connId) {
						this.connectedTunnels.set(nodeId, connId);
					}
				}
			}
		} catch {
			// Ignore malformed legacy metadata.
		}
	}

	private persistConnectedTunnels(): void {
		const obj: Record<string, string> = {};
		for (const [nodeId, connId] of this.connectedTunnels) {
			obj[nodeId] = connId;
		}
		this.store.meta.set(TUNNEL_CONNECTED_NODES_META_KEY, JSON.stringify(obj));
	}

	private tunnelPresenceRegistry(): TunnelPresenceRegistry {
		return {
			isConnected: (nodeId) => this.connectedTunnels.has(nodeId),
			connIdOf: (nodeId) => this.connectedTunnels.get(nodeId),
			connectedNodeIds: () => new Set(this.connectedTunnels.keys()),
			markConnected: (nodeId, connId) => {
				const wasConnected = this.connectedTunnels.has(nodeId);
				if (this.connectedTunnels.get(nodeId) === connId) return;
				this.connectedTunnels.set(nodeId, connId);
				this.persistConnectedTunnels();
				if (!wasConnected) {
					this.ctrl?.capacityChanges.wake("*");
				}
			},
			markDisconnected: (nodeId, connId) => {
				const cur = this.connectedTunnels.get(nodeId);
				if (cur === undefined) return;
				if (connId && cur !== connId) return;
				this.connectedTunnels.delete(nodeId);
				this.persistConnectedTunnels();
			},
		};
	}

	/** (Re)builds what reads configuration: the context, the services and their router. */
	private initRuntime(): void {
		this.cachedPublicOrigin = null;
		this.scheduledAlarmAt = null;
		this.ensureAlarmInFlight = null;
		const waitUntil = (p: Promise<unknown>) => this.ctx.waitUntil(p);
		this.builds = new BuildDistributor(this.env, this.store.meta, waitUntil);
		if (this.test.buildConfig) {
			this.builds.setTestConfig(this.test.buildConfig);
		}

		const meta = this.store.meta;
		const orgId = meta.get(ORG_ID_META_KEY) ?? "";
		const defaultOrgId = (this.env.DEFAULT_ORG_ID ?? "").trim();
		const allowEnvClusterId = !orgId || (defaultOrgId !== "" && orgId === defaultOrgId);
		let clusterId = allowEnvClusterId ? (this.env.CLUSTER_ID ?? "").trim() : "";
		if (!clusterId) {
			clusterId = meta.get(CLUSTER_ID_META_KEY) ?? "";
			if (!clusterId) {
				clusterId = randomHex(8);
				meta.set(CLUSTER_ID_META_KEY, clusterId);
			}
		}
		const rawTenant = meta.get(CLADEFS_TENANT_ID_META_KEY);
		const cladefsTenantId =
			rawTenant !== null && /^\d+$/.test(rawTenant) ? BigInt(rawTenant) : null;

		if (this.tunnel instanceof MortalTunnelClient) this.tunnel.kill();
		const Tunnel = this.env.TEST_HARNESS === "1" ? MortalTunnelClient : WorkerTunnelClient;
		this.tunnel = new Tunnel({
			ns: this.env.WORKER_TUNNEL,
			clusterId,
			presence: this.tunnelPresenceRegistry(),
			waitUntil,
			reconnectWaitMs: this.test.reconnectWaitMs,
		});

		this.ctrl = new ControllerContext({
			store: this.store,
			commands: new CommandStoreClient(this.env.COMMAND, clusterId),
			workers: new WorkerStoreClient(this.env.WORKER, clusterId),
			tunnel: this.tunnel,
			questionBridge: this.questionBridge,
			builds: this.builds,
			waitUntil,
			clusterId,
			orgId,
			cladefsTenantId,
			controllerName: (this.env.CONTROLLER_NAME ?? "").trim() || "cloudflare-do",
			allowLocalRepos:
				this.test.allowLocalRepos ?? (this.env.ALLOW_LOCAL_REPOS ?? "").trim() === "1",
			nowFn: () => Date.now() + this.test.nowOffsetMs,
		});
		if (this.test.placementWaitCapMs !== undefined) {
			this.ctrl.placementWaitCapMs = this.test.placementWaitCapMs;
		}

		const api = d7Api(this.env);
		this.d7 = new D7(
			this.store.d7,
			api,
			() => canonicalOrgId(this.ctrl.orgId, this.env),
			() => this.ctrl.now(),
			(notice) => this.questionBridge.broadcastReview(notice),
			new D7Dispatch(
				this.store,
				api,
				() => this.ctrl.now(),
				(frame) => this.questionBridge.broadcast(frame),
				(f) => this.ciRunner.openHead(f),
			),
		);
		this.store.failureWatches.setOnQueued((host) => {
			this.questionBridge.broadcastThreadLaunch(host);
		});

		const wsSvc = createWorkspaceService(this.ctrl, this.env.GC_BUCKET);
		const schedSvc = createScheduleService(this.ctrl, wsSvc.helpers);
		this.scheduleRunner = schedSvc.runner;
		const ciSvc = createCIService(
			this.ctrl,
			wsSvc.helpers,
			this.env.GC_BUCKET,
			ciArtifactSigningSecret(this.env),
		);
		this.ciRunner = ciSvc.runner;
		this.ctrl.onRunsSettledFn = () => this.ciRunner.settleCI();
		this.ctrl.onSessionPriorityChangedFn = (sessionId, priority) =>
			this.ciRunner.onSessionPriorityChanged(sessionId, priority);
		this.sandboxes = new SandboxScheduler(this.ctrl);
		this.boardSvc = createBoardService(this.ctrl, this.ctx.storage);
		this.ctrl.boardCountsFn = () => this.boardSvc.store.projectBoardCounts(this.ctrl.now());
		this.ctrl.onSessionsWorkFn = (sessionIds) => {
			this.boardSvc.store.renewSessionLeases(sessionIds, this.ctrl.now(), { includeDue: false });
		};
		const relay = workerRelay(this.ctrl);
		this.cloudSvc = createCloudService(this.ctrl, {
			provider: (name, secret) => {
				switch (name) {
					case "vultr":
						return new VultrProvider(
							secret,
							relay,
							this.test.vultrApiBase ?? ((this.env.VULTR_API_BASE ?? "").trim() || VULTR_API_BASE),
						);
					case "aws": {
						const base = this.test.awsApiBase;
						return new AwsProvider(
							parseAwsCredentials(secret),
							directFetch,
							base ? (service, region) => `${base}/${service}/${region}/` : undefined,
						);
					}
				}
			},
		});
		this.cfAuthSvc = createCloudflareAuthService(this.ctrl);
		this.falsimSvc = createFalsimService(
			this.ctrl,
			ciArtifactSigningSecret(this.env),
			this.env.GC_BUCKET,
		);
		const services = {
			cluster: createClusterService(
				this.ctrl,
				schedSvc.runner,
				wsSvc.helpers,
				this.env.GC_BUCKET,
				this.d7,
				this.env,
			),
			session: createSessionService(this.ctrl),
			question: createQuestionService(this.ctrl),
			memory: createMemoryService(this.ctrl),
			skill: createSkillService(this.ctrl),
			agent: createAgentService(this.ctrl),
			benchmark: createBenchmarkService(this.ctrl),
			failureWatch: createFailureWatchService(this.ctrl),
			review: createReviewService(this.ctrl, this.boardSvc),
			issue: createIssueService(this.ctrl, this.boardSvc),
			gitAuth: createGitAuthService(this.ctrl),
			falsim: this.falsimSvc,
		};
		this.dispatcher = createConnectFetchDispatcher((router) => {
			router.service(ClusterService, services.cluster);
			router.service(SessionService, services.session);
			router.service(WorkspaceService, wsSvc.impl);
			router.service(QuestionService, services.question);
			router.service(MemoryService, services.memory);
			router.service(SkillService, services.skill);
			router.service(AgentService, services.agent);
			router.service(BenchmarkService, services.benchmark);
			router.service(FailureWatchService, services.failureWatch);
			router.service(ReviewService, services.review);
			router.service(IssueService, services.issue);
			router.service(CloudService, this.cloudSvc.impl);
			router.service(ScheduleService, schedSvc.impl);
			router.service(GitAuthService, services.gitAuth);
			router.service(CloudflareAuthService, this.cfAuthSvc.impl);
			router.service(BoardService, this.boardSvc.impl);
			router.service(CIService, ciSvc.impl);
			router.service(FalsimService, services.falsim);
		});
	}

	// ---- Maintenance alarm --------------------------------------------------

	private maintenanceDue = 0;
	private desiredAlarmDelayMs(): number | null {
		if (this.store.d7.events.hasWork()) return this.store.d7.events.captureRun ? 100 : 5000;
		const hasActiveWork =
			this.store.d7.hasWork() ||
			this.store.schedules.hasActive() ||
			this.store.sessions.hasLive() ||
			this.boardSvc.store.hasPendingWork(this.ctrl.now()) ||
			this.store.cloud.hasLive() ||
			this.ciRunner.hasActiveWork() ||
			this.store.falsim.hasActiveRuns() ||
			hasReachablePendingMigrations(this.ctrl);
		if (hasActiveWork) return ACTIVE_ALARM_MS;
		const hasIdleWork =
			this.store.fleet.list().length > 0 ||
			this.builds.needsBackgroundRefresh() ||
			// Its servers are swept for strays, known nodes or none.
			CLOUD_PROVIDER_NAMES.some((name) => this.store.cloud.secret(CLOUD_POLICIES[name].secret));
		return hasIdleWork ? IDLE_ALARM_MS : null;
	}

	private ensureAlarm(): Promise<void> {
		const nowWall = Date.now();
		// Fast path: an active-cadence alarm is already known to be scheduled
		// ahead of now, so skip SQLite probes and DO storage.getAlarm() RPCs.
		if (
			this.scheduledAlarmAt !== null &&
			this.scheduledAlarmAt > nowWall &&
			this.scheduledAlarmAt <= nowWall + ACTIVE_ALARM_MS + 1000 &&
			!this.store.d7.events.fresh
		) {
			return Promise.resolve();
		}
		if (this.ensureAlarmInFlight) {
			return this.ensureAlarmInFlight;
		}
		const run = (async () => {
			const delay = this.desiredAlarmDelayMs();
			if (delay === null) return;
			const now = Date.now();
			const desiredAt = now + delay;
			if (
				this.scheduledAlarmAt !== null &&
				this.scheduledAlarmAt > now &&
				this.scheduledAlarmAt <= desiredAt + 1000
			) {
				return;
			}
			const existing = await this.ctx.storage.getAlarm();
			if (existing !== null && existing > now && existing <= desiredAt + 1000) {
				this.scheduledAlarmAt = existing;
				return;
			}
			await this.ctx.storage.setAlarm(desiredAt);
			this.scheduledAlarmAt = desiredAt;
		})().finally(() => {
			if (this.ensureAlarmInFlight === run) {
				this.ensureAlarmInFlight = null;
			}
		});
		this.ensureAlarmInFlight = run;
		return run;
	}

	async runMaintenance(): Promise<void> {
		this.store.meta.pruneSandboxes(this.ctrl.now());
		const steps: Array<{ name: string; level: DaemonLogLevel; fn: () => Promise<void> | void }> = [
			{ name: "reap idle sessions", level: DaemonLogLevel.ERROR, fn: () => this.ctrl.reapIdle() },
			{
				name: "reconcile pending migrations",
				level: DaemonLogLevel.WARN,
				fn: () => reconcilePendingMigrations(this.ctrl),
			},
			{
				name: "tick schedules",
				level: DaemonLogLevel.ERROR,
				fn: () => this.scheduleRunner.tickSchedules(),
			},
			{
				name: "tick CI DAGs",
				level: DaemonLogLevel.ERROR,
				fn: () => {
					this.ciRunner.resumeStatusReports();
					return this.ciRunner.tickCI();
				},
			},
			{ name: "tick board", level: DaemonLogLevel.ERROR, fn: () => this.boardSvc.tickBoard() },
			{
				name: "reconcile cloud nodes",
				level: DaemonLogLevel.ERROR,
				fn: () => this.cloudSvc.reconcile(),
			},
			{
				name: "reconcile falsim runs",
				level: DaemonLogLevel.WARN,
				fn: () => this.falsimSvc.reconcileActiveRuns(),
			},
			{
				name: "refresh GitHub builds",
				level: DaemonLogLevel.WARN,
				fn: async () => {
					await this.builds.refreshIfStale(this.ctrl.now());
				},
			},
			{
				name: "prune controller store",
				level: DaemonLogLevel.ERROR,
				fn: () => this.ctrl.maybePrune(),
			},
		];
		const passStart = Date.now();
		const stepDurations: Record<string, number> = {};
		for (const step of steps) {
			let timer: ReturnType<typeof setTimeout> | undefined;
			const stepStart = Date.now();
			try {
				await Promise.race([
					Promise.resolve().then(() => step.fn()),
					new Promise<never>((_, reject) => {
						timer = setTimeout(
							() => reject(new Error(`timed out after ${MAINTENANCE_STEP_TIMEOUT_MS}ms`)),
							MAINTENANCE_STEP_TIMEOUT_MS,
						);
					}),
				]);
			} catch (err) {
				this.store.daemonLogs.log(
					step.level,
					step.name,
					{ err: err instanceof Error ? err.message : String(err) },
					this.ctrl.now(),
				);
			} finally {
				if (timer !== undefined) clearTimeout(timer);
				const durationMs = Date.now() - stepStart;
				stepDurations[step.name] = durationMs;
				if (durationMs >= SLOW_MAINTENANCE_STEP_MS) {
					this.store.daemonLogs.log(
						DaemonLogLevel.WARN,
						"slow maintenance step",
						{ step: step.name, durationMs },
						this.ctrl.now(),
					);
				}
			}
		}
		const totalMs = Date.now() - passStart;
		if (totalMs >= SLOW_MAINTENANCE_TOTAL_MS) {
			this.store.daemonLogs.log(
				DaemonLogLevel.WARN,
				"slow maintenance pass",
				{ totalMs, steps: stepDurations },
				this.ctrl.now(),
			);
		}
	}

	override async alarm(): Promise<void> {
		this.scheduledAlarmAt = null;
		this.store.d7.events.fresh = false;
		this.store.d7.events.captureRun = false;
		try {
			if (!this.test.maintenancePaused) {
				const maintain = Date.now() >= this.maintenanceDue || !this.store.d7.events.hasWork();
				if (maintain) this.maintenanceDue = Date.now() + ACTIVE_ALARM_MS;
				await Promise.all([maintain && this.runMaintenance(), this.d7.drain()]);
			}
		} finally {
			const delay = this.desiredAlarmDelayMs();
			if (delay !== null) {
				const nextAt = Date.now() + delay;
				await this.ctx.storage.setAlarm(nextAt);
				this.scheduledAlarmAt = nextAt;
			}
		}
	}

	// ---- WebSocket hibernation ------------------------------------------------

	override webSocketMessage(ws: WebSocket, message: string | ArrayBuffer): void {
		if (this.questionBridge.isBridgeSocket(ws)) {
			this.questionBridge.handleMessage(
				ws,
				message,
				() => this.store.questions.t3Outbox(),
				() => [],
				() => this.store.reviews.recentBatchesForBridge(this.ctrl.now() - 24 * 3600_000, 50),
				() => this.recentCIFailures(),
			);
			return;
		}
		// Any non-bridge socket on ControllerDO is a legacy /ws/worker connection
		// from before WorkerTunnelDO rollout; close with 1012 so it reconnects.
		try {
			ws.close(1012, "tunnel moved to WorkerTunnelDO");
		} catch {
			// ignore
		}
	}

	override webSocketClose(ws: WebSocket, code: number, reason: string, _wasClean: boolean): void {
		if (this.questionBridge.isBridgeSocket(ws)) {
			this.questionBridge.handleClose(ws, code, reason);
		}
	}

	override webSocketError(ws: WebSocket, error: unknown): void {
		const msg = error instanceof Error ? error.message : String(error);
		if (this.questionBridge.isBridgeSocket(ws)) {
			this.questionBridge.handleClose(ws, 1011, msg);
		}
	}

	// ---- Organization binding and authentication ------------------------------

	/**
	 * Why a request for reqOrgId may not reach this controller, or "" when it
	 * may. A controller bound to a legacy ID of reqOrgId (ORG_ID_ALIASES: its
	 * organization's ID before the move to Bouncer) is rebound to reqOrgId.
	 */
	private orgMismatch(reqOrgId: string): string {
		if (!reqOrgId || !this.ctrl.orgId || this.ctrl.orgId === reqOrgId) return "";
		if (isOrgAliasOf(this.ctrl.orgId, reqOrgId, this.env)) {
			this.store.meta.set(ORG_ID_META_KEY, reqOrgId);
			this.ctrl.orgId = reqOrgId;
			return "";
		}
		return `organization mismatch: this controller DO belongs to ${this.ctrl.orgId}, not ${reqOrgId}`;
	}

	private checkOrgMismatch(request: Request): Response | null {
		const message = this.orgMismatch((request.headers.get(INTERNAL_ORG_HEADER) ?? "").trim());
		return message
			? Response.json({ code: ErrorCode.NotAuthorized, message }, { status: 403 })
			: null;
	}

	/**
	 * Binds an unbound controller to orgId, once an authenticated caller
	 * names it, so a request with a forged org-scoped token cannot poison it.
	 */
	private bindOrg(orgId: string): void {
		if (orgId && !this.ctrl.orgId) {
			this.store.meta.set(ORG_ID_META_KEY, orgId);
			this.ctrl.orgId = orgId;
		}
	}

	private async ensureCladefsTenantId(isDefaultHint: boolean): Promise<bigint | null> {
		if (this.ctrl.cladefsTenantId !== null) {
			if (!this.env.TENANT_REGISTRY) {
				return this.ctrl.cladefsTenantId;
			}
			if (this.ctrl.orgId) {
				const recordedOrgKey = this.store.meta.get(CLADEFS_TENANT_ORG_KEY_META_KEY) ?? "";
				if (
					recordedOrgKey === this.ctrl.orgId ||
					!(recordedOrgKey === "default" && this.ctrl.cladefsTenantId === 0n)
				) {
					return this.ctrl.cladefsTenantId;
				}
			}
		}
		const defaultOrgId = (this.env.DEFAULT_ORG_ID ?? "").trim();
		const isDefault =
			isDefaultHint ||
			(Boolean(defaultOrgId) && this.ctrl.orgId === defaultOrgId) ||
			(!this.ctrl.orgId && !defaultOrgId) ||
			this.store.cladefs.hasLegacyTenantZeroData();
		const orgKey = this.ctrl.orgId || (isDefault ? "default" : "");
		if (!orgKey) {
			return this.ctrl.cladefsTenantId;
		}
		const recordedOrgKey = this.store.meta.get(CLADEFS_TENANT_ORG_KEY_META_KEY) ?? "";
		if (this.ctrl.cladefsTenantId !== null) {
			if (recordedOrgKey === orgKey || !this.env.TENANT_REGISTRY) {
				return this.ctrl.cladefsTenantId;
			}
			// If we initially claimed tenant 0 under the legacy "default" placeholder
			// before org_id was bound, promote the global registry row to orgId now.
			if (!(recordedOrgKey === "default" && this.ctrl.cladefsTenantId === 0n && isDefault)) {
				return this.ctrl.cladefsTenantId;
			}
		}
		if (!this.env.TENANT_REGISTRY) {
			return this.ctrl.cladefsTenantId;
		}
		// Never share an in-flight DO RPC promise across requests: workerd rejects
		// awaiting I/O created in another request's context. TenantRegistryDO.assignTenant
		// is transactional and idempotent, and once persisted to SQLite meta all
		// subsequent requests return synchronously from memory.
		const registry = this.env.TENANT_REGISTRY.getByName(TENANT_REGISTRY_DO_NAME);
		const assignedStr = await registry.assignTenant(orgKey, { isDefault });
		const assigned = BigInt(assignedStr);
		this.store.meta.set(CLADEFS_TENANT_ID_META_KEY, assignedStr);
		this.store.meta.set(CLADEFS_TENANT_ORG_KEY_META_KEY, orgKey);
		this.ctrl.cladefsTenantId = assigned;
		return assigned;
	}

	private async authRequest(
		request: Request,
		opts?: { allowJoinToken?: boolean },
	): Promise<CallerIdentity> {
		const reqOrgId = (request.headers.get(INTERNAL_ORG_HEADER) ?? "").trim();
		const caller = await authenticateRequest(request, this.env, this.store.tokens, {
			allowJoinToken: opts?.allowJoinToken,
			trustInternalHeader: true,
			nowMs: this.ctrl.now(),
			orgId: this.ctrl.orgId || reqOrgId,
		});
		this.bindOrg(reqOrgId || caller.orgId);
		await this.ensureCladefsTenantId(request.headers.get(INTERNAL_DEFAULT_DO_HEADER) === "1");
		return caller;
	}

	/** Authenticates request, or answers status with why it failed. */
	private async authOr(
		request: Request,
		status: number,
		opts?: { allowJoinToken?: boolean },
	): Promise<CallerIdentity | Response> {
		try {
			return await this.authRequest(request, opts);
		} catch (err) {
			return Response.json(fromUnknownError(err).toJSON(), { status });
		}
	}

	private authCheck(caller: CallerIdentity): AuthCheck {
		return {
			ok: true,
			login: caller.login,
			userId: caller.userId,
			orgId: caller.orgId || this.ctrl.orgId,
			cladefsTenantId:
				this.ctrl.cladefsTenantId !== null ? Number(this.ctrl.cladefsTenantId) : undefined,
			orgRole: caller.orgRole,
			authMethod: caller.authMethod,
		};
	}

	// ---- Typed Workers RPC methods ----------------------------------------

	getHealth(): ControllerHealth {
		return {
			ok: true,
			clusterId: this.ctrl.clusterId,
			orgId: this.ctrl.orgId || undefined,
			cladefsTenantId:
				this.ctrl.cladefsTenantId !== null ? Number(this.ctrl.cladefsTenantId) : undefined,
			orgsEnabled: isBouncerEnabled(this.env),
			version: this.builds.versionString(),
			build: this.builds.currentBuildNumber(),
			commit: this.builds.controllerCommit(),
			connectedWorkers: this.tunnel.connectedNodeIds().size,
		};
	}

	async revokeUserApiTokens(params: {
		caller: CallerIdentity;
		orgId: string;
		userId: string;
	}): Promise<RevokeUserApiTokensResult> {
		const reqOrgId = params.orgId.trim();
		const mismatch = this.orgMismatch(reqOrgId);
		if (mismatch) {
			return { ok: false, code: ErrorCode.NotAuthorized, message: mismatch, status: 403 };
		}
		if (!isOrgAdminCaller(params.caller)) {
			return {
				ok: false,
				code: ErrorCode.NotAuthorized,
				message: "organization admin required",
				status: 403,
			};
		}
		this.bindOrg(reqOrgId || params.caller.orgId);
		await this.ensureCladefsTenantId(false);
		const userId = params.userId.trim();
		if (!userId) {
			return { ok: false, code: ErrorCode.InvalidArgs, message: "userId is required", status: 400 };
		}
		const revoked = this.store.tokens.revokeApiTokensForUser(userId, this.ctrl.now());
		return { ok: true, revoked };
	}

	async checkApiToken(params: {
		bearer: string;
		orgId: string;
		isDefaultDo: boolean;
	}): Promise<ApiTokenCheckResult> {
		const reqOrgId = params.orgId.trim();
		const mismatch = this.orgMismatch(reqOrgId);
		if (mismatch) {
			return {
				ok: false,
				status: 403,
				error: { code: ErrorCode.NotAuthorized, message: mismatch },
			};
		}
		try {
			const headers = new Headers({ Authorization: `Bearer ${params.bearer}` });
			if (reqOrgId) headers.set(INTERNAL_ORG_HEADER, reqOrgId);
			if (params.isDefaultDo) headers.set(INTERNAL_DEFAULT_DO_HEADER, "1");
			const caller = await this.authRequest(
				new Request("https://controller.internal/auth/check", { headers }),
			);
			if (caller.role !== "owner") {
				return {
					ok: false,
					status: 403,
					error: { code: ErrorCode.NotAuthorized, message: "Forbidden" },
				};
			}
			return this.authCheck(caller);
		} catch (err) {
			return { ok: false, status: 401, error: fromUnknownError(err).toJSON() };
		}
	}

	/**
	 * Read-only SQL query executed via typed Workers RPC by Admin Explorer.
	 * Restricts tables holding plaintext secrets or active auth handoffs
	 * (`git_credentials`, `cloudflare_credentials`, `kv_meta`).
	 */
	adminQuerySql(
		query: string,
		params: SqlParamValue[] = [],
		opts?: { maxRows?: number },
	): DoSqlRpcResult {
		return executeReadOnlySqlRpc(this.ctx.storage.sql, query, params, {
			...opts,
			deniedTables: CONTROLLER_ADMIN_DENIED_TABLES,
		});
	}

	/** Schema & metadata inspection executed via typed Workers RPC by Admin Explorer. */
	async adminInspectSchema(): Promise<
		DoSchemaInfo & { clusterId: string; orgId: string; cladefsTenantId: string | null }
	> {
		const schema = await inspectDoSchema(this.ctx.storage.sql, this.ctx.storage, {
			deniedTables: CONTROLLER_ADMIN_DENIED_TABLES,
		});
		return {
			...schema,
			clusterId: this.ctrl.clusterId,
			orgId: this.ctrl.orgId,
			cladefsTenantId:
				this.ctrl.cladefsTenantId !== null ? this.ctrl.cladefsTenantId.toString() : null,
		};
	}

	/** Processes a verified-by-HMAC GitHub CI webhook delivery via typed Workers RPC. */
	async handleGitHubWebhook(
		webhookId: string,
		delivery: GitHubWebhookDeliveryInput,
	): Promise<GitHubWebhookDeliveryResult> {
		const res = await this.ciRunner.handleGitHubWebhook(webhookId, delivery);
		if (res.triggeredRuns && res.triggeredRuns > 0) {
			this.ctx.waitUntil(this.ensureAlarm());
		}
		return res;
	}

	/**
	 * Reports whether the default org's controller config pauses the daily
	 * scheduled CladeFS bucket GC sweep (`OrgControllerConfig.gc_sweep_paused`).
	 */
	isGcSweepPaused(): boolean {
		return this.store.workerConfigs.get("")?.controller?.gcSweepPaused === true;
	}

	/**
	 * Reconciles the cached `gc_cell_usage` roster against a full bucket listing:
	 * inserts newly discovered cells (preserving existing measurements) and
	 * prunes cells no longer present in R2, using batched SQL statements so large
	 * buckets (thousands of cells) stay well within DO SQLite budgets.
	 */
	syncGcCellRoster(
		cells: Array<{ id: string; tenant: string }>,
		sweepStartedMs: number | null,
	): void {
		const now = Date.now();
		const present = new Set<string>();
		const uniqueCells: Array<{ id: string; tenant: string }> = [];
		for (const entry of cells) {
			if (!entry.id || present.has(entry.id)) continue;
			present.add(entry.id);
			uniqueCells.push({ id: entry.id, tenant: entry.tenant || "0" });
		}
		const sql = this.ctx.storage.sql;
		this.ctx.storage.transactionSync(() => {
			const existing = new Set<string>();
			const stale: string[] = [];
			for (const row of sql.exec(`SELECT cell FROM gc_cell_usage`)) {
				const id = typeof row.cell === "string" ? row.cell : "";
				if (!id) continue;
				existing.add(id);
				if (!present.has(id)) stale.push(id);
			}
			const toInsert = uniqueCells.filter((e) => !existing.has(e.id));
			// 3 bind params per row -> 30 rows = 90 params (< Cloudflare DO 100-param limit).
			const ROSTER_INSERT_BATCH = 30;
			for (let i = 0; i < toInsert.length; i += ROSTER_INSERT_BATCH) {
				const slice = toInsert.slice(i, i + ROSTER_INSERT_BATCH);
				const placeholders: string[] = [];
				const values: unknown[] = [];
				for (const e of slice) {
					placeholders.push("(?, ?, ?)");
					values.push(e.id, e.tenant, now);
				}
				sql.exec(
					`INSERT OR IGNORE INTO gc_cell_usage (cell, tenant, updated_at) VALUES ${placeholders.join(", ")}`,
					...values,
				);
			}
			for (const chunk of idChunks(stale)) {
				sql.exec(`DELETE FROM gc_cell_usage WHERE cell IN (${chunk.ph})`, ...chunk.ids);
			}
			if (sweepStartedMs !== null && Number.isFinite(sweepStartedMs)) {
				sql.exec(
					`INSERT INTO kv_meta (key, value) VALUES ('gc:last_sweep_started_ms', ?)
					 ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
					String(Math.trunc(sweepStartedMs)),
				);
			}
		});
	}

	/** Upserts measured per-cell R2 lease usage rows into `gc_cell_usage` in batched multi-row statements. */
	upsertGcCellUsage(rows: CellUsageResult[]): void {
		const valid = rows.filter((r) => Boolean(r.cell));
		if (valid.length === 0) return;
		const now = Date.now();
		const sql = this.ctx.storage.sql;
		// 7 bind params per row -> 14 rows = 98 params (< Cloudflare DO 100-param limit).
		const USAGE_UPSERT_BATCH = 14;
		this.ctx.storage.transactionSync(() => {
			for (let i = 0; i < valid.length; i += USAGE_UPSERT_BATCH) {
				const slice = valid.slice(i, i + USAGE_UPSERT_BATCH);
				const placeholders: string[] = [];
				const values: unknown[] = [];
				for (const row of slice) {
					placeholders.push("(?, ?, ?, ?, ?, ?, ?)");
					values.push(
						row.cell,
						row.tenant || "0",
						row.measuredUnixMs ?? null,
						row.objects ?? null,
						row.bytes ?? null,
						row.kinds ? JSON.stringify(row.kinds) : null,
						now,
					);
				}
				sql.exec(
					`INSERT INTO gc_cell_usage (cell, tenant, measured_unix_ms, objects, bytes, kinds_json, updated_at)
					 VALUES ${placeholders.join(", ")}
					 ON CONFLICT(cell) DO UPDATE SET
					   tenant = excluded.tenant,
					   measured_unix_ms = excluded.measured_unix_ms,
					   objects = excluded.objects,
					   bytes = excluded.bytes,
					   kinds_json = excluded.kinds_json,
					   updated_at = excluded.updated_at`,
					...values,
				);
			}
		});
	}

	/** Removes a completely collected cell from the cached `gc_cell_usage` table. */
	deleteGcCellUsage(cellId: string): void {
		if (!cellId) return;
		this.deleteGcCellUsageBatch([cellId]);
	}

	/** Removes a batch of completely collected cells from `gc_cell_usage` in chunked DELETEs. */
	deleteGcCellUsageBatch(cellIds: string[]): void {
		const valid = cellIds.filter(Boolean);
		if (valid.length === 0) return;
		const sql = this.ctx.storage.sql;
		this.ctx.storage.transactionSync(() => {
			for (const chunk of idChunks(valid)) {
				sql.exec(`DELETE FROM gc_cell_usage WHERE cell IN (${chunk.ph})`, ...chunk.ids);
			}
		});
	}

	/**
	 * Returns cached per-cell GC usage and pause status from SQLite so
	 * `GET /api/gc/status` responds in milliseconds without scanning R2.
	 */
	getGcStatusSnapshot(): {
		paused: boolean;
		lastSweepStartedMs: number | null;
		cells: number;
		measuredCells: number;
		totalObjects: number;
		totalBytes: number;
		usage: CellUsageResult[];
	} {
		const sql = this.ctx.storage.sql;
		const paused = this.isGcSweepPaused();
		const sweepRow = this.store.kernel.first(
			`SELECT value FROM kv_meta WHERE key = 'gc:last_sweep_started_ms'`,
		);
		const parsedSweep =
			typeof sweepRow?.value === "string" && sweepRow.value.length > 0
				? Number(sweepRow.value)
				: NaN;
		const lastSweepStartedMs = Number.isFinite(parsedSweep) ? parsedSweep : null;

		const cursor = sql.exec(
			`SELECT cell, tenant, measured_unix_ms, objects, bytes, kinds_json
			 FROM gc_cell_usage
			 ORDER BY cell ASC`,
		);

		const usage: CellUsageResult[] = [];
		let measuredCells = 0;
		let totalObjects = 0;
		let totalBytes = 0;
		for (const r of cursor) {
			if (typeof r.cell !== "string" || !r.cell) continue;
			const measuredUnixMs = typeof r.measured_unix_ms === "number" ? r.measured_unix_ms : null;
			const objects = typeof r.objects === "number" ? r.objects : null;
			const bytes = typeof r.bytes === "number" ? r.bytes : null;
			let kinds: CellUsageResult["kinds"] = null;
			if (typeof r.kinds_json === "string" && r.kinds_json.length > 0) {
				try {
					kinds = JSON.parse(r.kinds_json) as CellUsageResult["kinds"];
				} catch {
					kinds = null;
				}
			}
			if (objects !== null && bytes !== null) {
				measuredCells++;
				totalObjects += objects;
				totalBytes += bytes;
			}
			usage.push({
				tenant: typeof r.tenant === "string" && r.tenant.length > 0 ? r.tenant : "0",
				cell: r.cell,
				measuredUnixMs,
				objects,
				bytes,
				kinds,
			});
		}
		return {
			paused,
			lastSweepStartedMs,
			cells: usage.length,
			measuredCells,
			totalObjects,
			totalBytes,
			usage,
		};
	}

	/**
	 * Lists every live CladeFS cell ID (`<base32-tenant>/<base32-cell>`) referenced
	 * by ControllerDO across `shared_bases`, `workspace_snapshots`, `workspace_captures`,
	 * `node_state` (bases, workspaces and what those are forked from), and OS base images in `kv_meta`.
	 */
	listLiveCladefsCells(): string[] {
		const out = new Set<string>();
		const toBigInt = (v: unknown): bigint | null => {
			if (typeof v === "bigint") return v;
			if (typeof v === "number" && Number.isFinite(v)) return BigInt(Math.trunc(v));
			if (typeof v === "string" && /^\d+$/.test(v.trim())) return BigInt(v.trim());
			return null;
		};
		const add = (tenantRaw: unknown, cellRaw: unknown) => {
			const tenant = toBigInt(tenantRaw);
			const cell = toBigInt(cellRaw);
			if (tenant !== null && cell !== null && cell > 0n) {
				out.add(`${encodeCrockfordBase32(tenant)}/${encodeCrockfordBase32(cell)}`);
			}
		};
		const sql = this.ctx.storage.sql;
		for (const r of sql.exec("SELECT tenant, cell FROM shared_bases")) {
			add(r.tenant, r.cell);
		}
		for (const r of sql.exec("SELECT tenant, cell FROM shared_base_holders")) {
			add(r.tenant, r.cell);
		}
		for (const r of sql.exec(
			"SELECT tenant, cell FROM workspace_snapshots WHERE deleted_at IS NULL",
		)) {
			add(r.tenant, r.cell);
		}
		for (const r of sql.exec(
			"SELECT tenant, cell FROM workspace_captures WHERE deleted_at IS NULL AND cell != '0'",
		)) {
			add(r.tenant, r.cell);
		}
		for (const r of sql.exec(
			"SELECT tenant, cell FROM falsim_rootfs_snapshots WHERE deleted_at IS NULL AND cell != '0'",
		)) {
			add(r.tenant, r.cell);
		}
		for (const r of sql.exec(
			"SELECT spec_json FROM falsim_runs WHERE state IN ('queued', 'running', 'merging')",
		)) {
			if (typeof r.spec_json !== "string") continue;
			for (const ref of this.store.falsim.referencedCellsForSpec(r.spec_json)) {
				add(ref.tenant, ref.cell);
			}
		}
		for (const r of sql.exec(
			`SELECT json_extract(doc, '$.cladefsCell.tenant') AS tenant,
			        json_extract(doc, '$.cladefsCell.cell') AS cell
			 FROM node_state
			 WHERE kind IN ('base', 'workspace')
			   AND json_extract(doc, '$.cladefsCell.cell') IS NOT NULL`,
		)) {
			// Proto3 JSON omits default uint64 value 0, so cladefsCell.tenant is NULL for tenant 0.
			add(r.tenant ?? 0, r.cell);
		}
		for (const r of sql.exec(
			`SELECT json_extract(doc, '$.cladefsCell.forkedFrom.tenant') AS tenant,
			        json_extract(doc, '$.cladefsCell.forkedFrom.cell') AS cell
			 FROM node_state
			 WHERE kind = 'workspace'
			   AND json_extract(doc, '$.cladefsCell.forkedFrom.cell') IS NOT NULL`,
		)) {
			add(r.tenant ?? 0, r.cell);
		}
		// Use exact ASCII range bounds (`:` = 0x3a, `;` = 0x3b) instead of LIKE so
		// SQLite seeks kv_meta's primary key B-tree instead of full-scanning kv_meta.
		for (const r of sql.exec(
			"SELECT value FROM kv_meta WHERE key >= 'os-base-image:' AND key < 'os-base-image;'",
		)) {
			if (typeof r.value !== "string") continue;
			try {
				const parsed = JSON.parse(r.value) as {
					tenant?: string | number;
					cell?: string | number;
				};
				add(parsed?.tenant ?? 0, parsed?.cell);
			} catch {
				// Ignore malformed OS base image entry.
			}
		}
		return [...out].sort();
	}

	/**
	 * Queues verified orphaned leaf cells (`<base32-tenant>/<base32-cell>`) to be
	 * retired via worker `DeleteCell` on upcoming heartbeats. Re-checks live roots
	 * so no referenced root cell can ever be queued.
	 */
	enqueueOrphanRetires(cellIds: string[]): {
		queued: number;
		skippedLive: number;
		invalid: number;
		pendingTotal: number;
	} {
		const live = new Set(this.listLiveCladefsCells());
		const toQueue: Array<{ tenant: bigint; cell: bigint }> = [];
		let skippedLive = 0;
		let invalid = 0;
		for (const raw of cellIds) {
			const trimmed = raw.trim().toLowerCase();
			if (live.has(trimmed)) {
				skippedLive++;
				continue;
			}
			const parts = trimmed.split("/");
			if (parts.length !== 2) {
				invalid++;
				continue;
			}
			const tenant = decodeCrockfordBase32(parts[0]);
			const cell = decodeCrockfordBase32(parts[1]);
			if (tenant === null || cell === null || cell <= 0n) {
				invalid++;
				continue;
			}
			toQueue.push({ tenant, cell });
		}
		const res = this.store.cladefs.enqueueOrphanRetires(toQueue);
		return { queued: res.queued, skippedLive, invalid, pendingTotal: res.pendingTotal };
	}

	// ---- Worker tunnel presence & edge authorization RPCs ------------------

	/** Records that nodeId's WorkerTunnelDO accepted an active WebSocket tunnel. */
	reportTunnelConnected(nodeId: string, connId: string): void {
		if (!nodeId || !connId) return;
		this.connectedTunnels.set(nodeId, connId);
		this.persistConnectedTunnels();
		this.ctrl.capacityChanges.wake("*");
	}

	/** Records that nodeId's WorkerTunnelDO closed its last open WebSocket for connId. */
	reportTunnelDisconnected(nodeId: string, connId: string): void {
		if (!nodeId) return;
		const cur = this.connectedTunnels.get(nodeId);
		if (cur === undefined) return;
		if (connId && cur !== connId) return;
		this.connectedTunnels.delete(nodeId);
		this.persistConnectedTunnels();
	}

	/** Authorizes a worker's `/ws/worker` upgrade so the edge can route it to WorkerTunnelDO. */
	async authorizeWorkerTunnel(info: EdgeAuthRequestInfo): Promise<AuthorizeWorkerTunnelResult> {
		const request = requestFromAuthInfo(info);
		const mismatch = this.checkOrgMismatch(request);
		if (mismatch) return errorResponseDTO(mismatch);
		const caller = await this.authOr(request, 403);
		if (caller instanceof Response) return errorResponseDTO(caller);
		if (caller.orgRole === "viewer") {
			return jsonErrorDTO(403, {
				code: ErrorCode.NotAuthorized,
				message: "viewer role is read-only and cannot connect as a worker",
			});
		}
		// Pin nodeId to the token's DB-bound identity for worker-token auth so
		// one worker token can never hijack another node's WebSocket tunnel.
		const header = (name: string) => (request.headers.get(name) ?? "").trim();
		const worker = caller.role === "worker";
		const nodeId = worker ? caller.nodeId : header("X-Hotbed-Node-Id") || caller.nodeId;
		const hostname = worker
			? caller.hostname || nodeId
			: header("X-Hotbed-Host") || caller.hostname || nodeId;
		if (!nodeId) {
			return jsonErrorDTO(400, {
				code: ErrorCode.InvalidArgs,
				message: "X-Hotbed-Node-Id header is required",
			});
		}
		this.ctx.waitUntil(this.ensureAlarm());
		return {
			ok: true,
			clusterId: this.ctrl.clusterId,
			nodeId,
			hostname,
			connectedAt: this.ctrl.now(),
		};
	}

	/** Authorizes and resolves `/proxy/{workspace}/{port}[/...]` to its worker's WorkerTunnelDO. */
	async resolveProxyTarget(info: EdgeAuthRequestInfo): Promise<ResolveWorkerTargetResult> {
		const request = requestFromAuthInfo(info);
		const mismatch = this.checkOrgMismatch(request);
		if (mismatch) return errorResponseDTO(mismatch);
		const caller = await this.authOr(request, 403);
		if (caller instanceof Response) return errorResponseDTO(caller);
		if (caller.role === "worker" || caller.orgRole === "viewer") {
			return jsonErrorDTO(403, {
				code: ErrorCode.NotAuthorized,
				message: "a worker or a viewer cannot proxy to workspaces",
			});
		}
		const url = new URL(request.url);
		const parsed = parseProxyPath(url.pathname, url.search);
		if (!parsed) {
			return jsonErrorDTO(400, {
				code: ErrorCode.InvalidArgs,
				message: "proxy path must be /proxy/{workspace}/{port}[/...]",
			});
		}
		try {
			await this.ctrl.awaitMigrationCutover(parsed.workspace);
			const row = this.store.workspaces.get(parsed.workspace);
			if (row.released) {
				throw workspaceReleasedError(row);
			}
			if (row.session) {
				this.store.sessions.touch(row.session, this.ctrl.now());
			}
			const fleetRow = this.store.fleet.get(row.node);
			const host = fleetRow.node.hostname || row.node;
			const caps =
				fleetRow.hb?.resources?.capabilities ?? fleetRow.node.resources?.capabilities ?? [];
			if (!caps.includes("http-proxy")) {
				return jsonErrorDTO(503, {
					code: ErrorCode.PlatformNotSupported,
					message: `worker ${host} does not support HTTP/WebSocket port proxying yet (upgrade worker)`,
				});
			}
			return {
				ok: true,
				clusterId: this.ctrl.clusterId,
				nodeId: row.node,
				host,
				reconnectWaitMs: this.tunnel.reconnectWaitMs,
			};
		} catch (err) {
			const he = fromUnknownError(err);
			return jsonErrorDTO(he.code === ErrorCode.NotFound ? 404 : 500, he.toJSON());
		}
	}

	/** Authorizes and resolves `/ws/pipe` to its worker's WorkerTunnelDO. */
	async resolvePipeTarget(info: EdgeAuthRequestInfo): Promise<ResolveWorkerTargetResult> {
		const request = requestFromAuthInfo(info);
		const mismatch = this.checkOrgMismatch(request);
		if (mismatch) return errorResponseDTO(mismatch);
		const caller = await this.authOr(request, 403);
		if (caller instanceof Response) return errorResponseDTO(caller);
		if (caller.role === "worker" || caller.orgRole === "viewer") {
			return jsonErrorDTO(403, {
				code: ErrorCode.NotAuthorized,
				message: "a worker or a viewer opens no pipes to workspaces",
			});
		}
		const url = new URL(request.url);
		const workspace = url.searchParams.get("workspace") ?? "";
		const kind = url.searchParams.get("kind") ?? "";
		const port = Number(url.searchParams.get("port") ?? "0");
		if ((kind !== "ssh" && kind !== "port") || (kind === "port" && !(port > 0 && port < 65536))) {
			return jsonErrorDTO(400, {
				code: ErrorCode.InvalidArgs,
				message: "kind is ssh, or port with a port from 1 to 65535",
			});
		}
		try {
			await this.ctrl.awaitMigrationCutover(workspace);
			const row = this.store.workspaces.get(workspace);
			if (row.released) {
				throw workspaceReleasedError(row);
			}
			const host = this.store.fleet.get(row.node).node.hostname || row.node;
			return {
				ok: true,
				clusterId: this.ctrl.clusterId,
				nodeId: row.node,
				host,
				reconnectWaitMs: this.tunnel.reconnectWaitMs,
			};
		} catch (err) {
			return jsonErrorDTO(404, fromUnknownError(err).toJSON());
		}
	}

	// ---- HTTP -------------------------------------------------------------

	/**
	 * Cloudflare Workers requires WebSocket upgrade responses (101 with webSocket)
	 * to return from DO `fetch()`. ControllerDO only terminates `/ws/questions`
	 * WebSockets; worker tunnels (`/ws/worker`), `/proxy/`, and `/ws/pipe` run on
	 * per-worker `WorkerTunnelDO` instances.
	 */
	override async fetch(request: Request): Promise<Response> {
		const url = new URL(request.url);
		const path = url.pathname;
		if (path !== "/ws/questions") {
			return new Response("Use typed Workers RPC methods on ControllerDO", { status: 405 });
		}
		const mismatch = this.checkOrgMismatch(request);
		if (mismatch) return mismatch;
		if ((request.headers.get("Upgrade") ?? "").toLowerCase() !== "websocket") {
			return new Response("Expected Upgrade: websocket", { status: 426 });
		}
		const caller = await this.authOr(request, 403);
		if (caller instanceof Response) return caller;
		return this.acceptQuestionBridge(caller);
	}

	private recentCIFailures() {
		return this.store.ci.failuresForBridge({ since: this.ctrl.now() - 5 * 60_000 });
	}

	/** /ws/questions: the outbound T3 Code question bridge. */
	private acceptQuestionBridge(caller: CallerIdentity): Response {
		if (caller.role !== "owner") {
			return Response.json(
				{
					code: ErrorCode.NotAuthorized,
					message: "owner or user authentication required for /ws/questions",
				},
				{ status: 403 },
			);
		}
		const pair = new WebSocketPair();
		this.questionBridge.accept(
			pair[1],
			{
				kind: "question-bridge",
				hostname: caller.hostname,
				login: caller.login,
				connectedAt: this.ctrl.now(),
			},
			this.store.questions.t3Outbox(),
			[],
			this.store.reviews.recentBatchesForBridge(this.ctrl.now() - 24 * 3600_000, 50),
			this.recentCIFailures(),
		);
		return new Response(null, { status: 101, webSocket: pair[0] });
	}

	/** Aborts an in-flight handleHttpRequest call whose edge HTTP client disconnected. */
	cancelHttpRequest(cancelId: string): void {
		const ac = this.inflightRequests.get(cancelId);
		if (!ac) return;
		this.inflightRequests.delete(cancelId);
		ac.abort(new Error("client disconnected"));
	}

	async handleHttpRequest(request: Request, cancelId?: string): Promise<Response> {
		const url = new URL(request.url);
		const pathname = url.pathname;

		// Local test harness control endpoints (never active in production)
		if (this.env.TEST_HARNESS === "1" && pathname.startsWith("/__test/")) {
			return handleTestHarness(
				{
					overrides: this.test,
					store: this.store,
					tunnel: this.tunnel,
					questionBridge: this.questionBridge,
					runtime: () => ({
						ctrl: this.ctrl,
						builds: this.builds,
						scheduleRunner: this.scheduleRunner,
						boardSvc: this.boardSvc,
						cloudSvc: this.cloudSvc,
					}),
					restart: () => this.initRuntime(),
				},
				request,
				url,
			);
		}

		// Health check (unauthenticated)
		if (pathname === "/healthz" && request.method === "GET") {
			return Response.json(this.getHealth());
		}

		// Defense-in-depth: refuse organization mismatches before handling any route
		// (without mutating SQLite; org_id is only persisted after authRequest succeeds).
		const mismatch = this.checkOrgMismatch(request);
		if (mismatch) return mismatch;

		if (pathname === "/mcp") {
			const caller = await this.authOr(request, 401);
			if (caller instanceof Response) return caller;
			// Same read access as GetQuestion, including organization viewers.
			if (caller.role !== "owner") return new Response("Forbidden", { status: 403 });
			return handleMcp(
				request,
				this.store.questions,
				this.ctx.id.toString(),
				() => this.ctrl.now(),
				controllerCall(request, this.dispatcher, caller, this.builds.currentBuildNumber()),
				(made) => this.store.calls.add([made]),
			);
		}

		// Cockpit cookie auth (/auth/login, /auth/logout) is served at the edge by
		// handleAuthRoute; only the session check reaches the DO.
		if (pathname === "/auth/check" && request.method === "GET") {
			const caller = await this.authOr(request, 401);
			if (caller instanceof Response) return caller;
			if (caller.role !== "owner") return new Response("Forbidden", { status: 403 });
			return Response.json(this.authCheck(caller));
		}

		const admin = await handleAdminRoute(request, pathname, {
			tokens: this.store.tokens,
			orgId: () => this.ctrl.orgId,
			now: () => this.ctrl.now(),
			authenticate: (req) => this.authRequest(req),
		});
		if (admin) return admin;

		// Binary build downloads (/builds/{build}/{asset})
		if (
			pathname.startsWith("/builds/") &&
			(request.method === "GET" || request.method === "HEAD")
		) {
			const caller = await this.authOr(request, 403, { allowJoinToken: true });
			if (caller instanceof Response) return caller;
			const parts = pathname.slice("/builds/".length).split("/");
			if (parts.length !== 2 || !/^\d+$/.test(parts[0]) || !parts[1]) {
				return new Response("Not Found", { status: 404 });
			}
			return this.builds.serveAsset(Number(parts[0]), parts[1], request.method);
		}

		// Managed artifact downloads (/artifacts/{namespace}/{tag}/{asset}, served from R2)
		if (
			pathname.startsWith("/artifacts/") &&
			(request.method === "GET" || request.method === "HEAD")
		) {
			const caller = await this.authOr(request, 403, { allowJoinToken: true });
			if (caller instanceof Response) return caller;
			const key = normalizeArtifactKey(pathname.slice("/artifacts/".length));
			if (!key) return new Response(null, { status: 404 });
			if (key.startsWith("sandboxes/")) {
				// Managed artifacts share a global bucket. Only the publishing fleet
				// and the worker selected for this exact image may retrieve the tar.
				const selected =
					caller.authMethod === "worker-token" &&
					this.store.meta.get("sandbox-grant:" + caller.nodeId + ":" + key) === "1";
				if (
					doNameForOrg(this.ctrl.orgId, this.env) !== "default" ||
					(!isOrgAdminCaller(caller) && !selected)
				)
					return new Response(null, { status: 403 });
			}
			return this.builds.serveArtifact(key, request.method);
		}

		// Board attachment downloads (/board/attachments/{id})
		if (
			pathname.startsWith("/board/attachments/") &&
			(request.method === "GET" || request.method === "HEAD")
		) {
			const caller = await this.authOr(request, 403);
			if (caller instanceof Response) return caller;
			if (caller.role === "worker") {
				return Response.json(
					{ code: ErrorCode.NotAuthorized, message: "workers cannot download board attachments" },
					{ status: 403 },
				);
			}
			const id = decodePathSegment(pathname.slice("/board/attachments/".length));
			if (!id) {
				return Response.json(
					{ code: ErrorCode.InvalidArgs, message: "attachment ID is required" },
					{ status: 400 },
				);
			}
			return serveBoardAttachment(this.boardSvc.store, request, id);
		}

		// Staged large sync bundle uploads (/sync-bundles/{id}, stored in R2)
		if (pathname.startsWith("/sync-bundles/")) {
			const caller = await this.authOr(request, 401);
			if (caller instanceof Response) return caller;
			if (caller.role !== "owner") {
				return Response.json(
					{
						code: ErrorCode.NotAuthorized,
						message: "owner authentication required for /sync-bundles/",
					},
					{ status: 403 },
				);
			}
			return handleSyncBundleRoute(
				request,
				url,
				this.env.GC_BUCKET,
				this.ctrl.clusterId,
				this.ctrl.now(),
			);
		}

		// Streaming Cloudflare v4 API proxy for workers and workspaces (/cf-api/...)
		if (pathname.startsWith("/cf-api/")) {
			const caller = await this.authOr(request, 403);
			if (caller instanceof Response) return caller;
			return this.cfAuthSvc.handleHTTPProxy(request, caller);
		}

		// ConnectRPC endpoints (/hotbed.v1.<Service>/<Method>)
		if (this.dispatcher.hasPath(pathname)) {
			let reqAC: AbortController | undefined;
			if (cancelId) {
				reqAC = new AbortController();
				this.inflightRequests.set(cancelId, reqAC);
			}
			try {
				let caller: CallerIdentity;
				try {
					caller = await this.authRequest(request, {
						allowJoinToken: JOIN_TOKEN_PATHS.has(pathname),
					});
				} catch (err) {
					return connectErrorResponse(err, {
						"Hotbed-Build": String(this.builds.currentBuildNumber()),
					});
				}
				const bouncerOrigin =
					(request.headers.get(INTERNAL_ORIGIN_HEADER) ?? "").trim() ||
					canonicalBouncerOrigin(this.env);
				const origin = bouncerOrigin || url.origin;
				if (!this.cachedPublicOrigin) {
					this.cachedPublicOrigin = this.store.meta.get("public_origin") ?? "";
				}
				const curOrigin = this.cachedPublicOrigin;
				const isWorkersDev = !bouncerOrigin && url.hostname.endsWith(".workers.dev");
				if (
					(bouncerOrigin ||
						((url.protocol === "https:" || url.protocol === "http:") &&
							!url.hostname.endsWith(".internal"))) &&
					curOrigin !== origin &&
					!(isWorkersDev && curOrigin !== "" && !curOrigin.endsWith(".workers.dev"))
				) {
					this.store.meta.set("public_origin", origin);
					this.cachedPublicOrigin = origin;
				}
				const rpcStart = Date.now();
				const tunnel = this.tunnel;
				const rpcPromise = this.dispatcher.handle(
					request,
					caller,
					this.builds.currentBuildNumber(),
					bouncerOrigin,
					reqAC?.signal,
				);
				let res: Response;
				if (tunnel instanceof MortalTunnelClient) {
					rpcPromise.catch(() => {});
					const out = await Promise.race([rpcPromise, tunnel.killed.then(() => null)]);
					if (out === null) {
						// Match a real Cloudflare Durable Object deploy/eviction reset so
						// index.ts maps it to retryable CONTROLLER_UNREACHABLE instead of
						// workerd failing the hanging MortalTunnelClient promise with a bare 500.
						throw Object.assign(
							new Error("Durable Object reset because its runtime was restarted."),
							{ retryable: true },
						);
					}
					res = out;
				} else {
					res = await rpcPromise;
				}
				const rpcMs = Date.now() - rpcStart;
				if (rpcMs >= SLOW_CONTROLLER_RPC_MS && !SLOW_RPC_EXEMPT_PATHS.has(pathname)) {
					this.store.daemonLogs.log(
						DaemonLogLevel.WARN,
						"slow controller RPC",
						{
							path: pathname,
							durationMs: rpcMs,
							status: res.status,
							caller: caller.hostname || caller.userId || caller.role,
						},
						this.ctrl.now(),
					);
				}
				if (request.method === "POST") {
					this.ctx.waitUntil(this.ensureAlarm());
				}
				return res;
			} finally {
				if (cancelId) {
					this.inflightRequests.delete(cancelId);
				}
			}
		}

		return new Response("Not Found", { status: 404 });
	}
}
