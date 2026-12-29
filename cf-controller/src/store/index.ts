// ControllerStore: ControllerDO's SQLite, one domain store per table group,
// each built over one SqlKernel. Callers reach a domain directly
// (store.sessions.get(id), store.questions.change(...)); a domain store takes
// the others it needs in its constructor, so the wiring below is the whole
// dependency graph.
import type { DrizzleSqliteDODatabase } from "drizzle-orm/durable-sqlite";
import type * as dbSchema from "../db/schema.ts";
import { ciRunFailure, scheduledRunFailure } from "../job-failures.ts";
import { AgentStore } from "./agents.ts";
import { BenchmarkStore } from "./benchmarks.ts";
import { CallStore } from "./calls.ts";
import { CaptureStore } from "./captures.ts";
import { CIStore } from "./ci.ts";
import { CladefsStore } from "./cladefs.ts";
import { CloudStore } from "./cloud.ts";
import { CloudflareCredentialStore } from "./cloudflare-credentials.ts";
import { CommandStore } from "./commands.ts";
import { DaemonLogStore } from "./daemon-logs.ts";
import { FailureWatchStore } from "./failure-watches.ts";
import { FalsimStore } from "./falsim.ts";
import { FleetStore } from "./fleet.ts";
import { FreshenStore } from "./freshens.ts";
import { GitCredentialStore } from "./git-credentials.ts";
import { SqlKernel } from "./kernel.ts";
import { MemoryStore } from "./memories.ts";
import { MetaStore } from "./meta.ts";
import { NodeStateStore } from "./node-state.ts";
import { ProjectStore } from "./projects.ts";
import { renameProjectTx, type RenameProjectInput } from "./project-rename.ts";
import { QuestionStore } from "./questions.ts";
import { D7Store } from "./d7.ts";
import { ReviewStore } from "./reviews.ts";
import { ScheduleStore } from "./schedules.ts";
import { SessionStore } from "./sessions.ts";
import { SkillStore } from "./skills.ts";
import { SnapshotStore } from "./snapshots.ts";
import { TokenStore } from "./tokens.ts";
import { WorkerConfigStore } from "./worker-configs.ts";
import { WorkspaceStore } from "./workspaces.ts";

export { KEEP_HISTORY_MS, type CommandRoute } from "./commands.ts";
export { KEEP_PLACEMENTS_MS, type SampleRow } from "./fleet.ts";
export type {
	CloudflareCredentialSecret,
	StoredCloudflareCredential,
} from "./cloudflare-credentials.ts";
export type { GitCredentialSecret, StoredGitCredential } from "./git-credentials.ts";
export { LOST_DETAIL, type NodeStateView, type PushResult } from "./node-state.ts";
export { sessionEndedError } from "./sessions.ts";
export type { ForkRow, WorkspaceRow } from "./workspaces.ts";
export { WorkspaceReleasedError, workspaceReleasedError } from "./workspaces.ts";
export { SqlKernel };

export class ControllerStore {
	readonly kernel: SqlKernel;
	readonly meta: MetaStore;
	readonly tokens: TokenStore;
	readonly daemonLogs: DaemonLogStore;
	readonly workerConfigs: WorkerConfigStore;
	readonly gitCredentials: GitCredentialStore;
	readonly cloudflareCredentials: CloudflareCredentialStore;
	readonly cloud: CloudStore;
	readonly cladefs: CladefsStore;
	readonly projects: ProjectStore;
	readonly workspaces: WorkspaceStore;
	readonly sessions: SessionStore;
	readonly freshens: FreshenStore;
	readonly commands: CommandStore;
	readonly fleet: FleetStore;
	readonly nodeState: NodeStateStore;
	readonly schedules: ScheduleStore;
	readonly questions: QuestionStore;
	readonly reviews: ReviewStore;
	readonly d7: D7Store;
	readonly memories: MemoryStore;
	readonly skills: SkillStore;
	readonly agents: AgentStore;
	readonly benchmarks: BenchmarkStore;
	readonly calls: CallStore;
	readonly snapshots: SnapshotStore;
	readonly captures: CaptureStore;
	readonly ci: CIStore;
	readonly failureWatches: FailureWatchStore;
	readonly falsim: FalsimStore;

	constructor(storage: DurableObjectStorage, db: DrizzleSqliteDODatabase<typeof dbSchema>) {
		const sql = new SqlKernel(storage, db);
		this.kernel = sql;
		this.meta = new MetaStore(sql);
		this.tokens = new TokenStore(sql, this.meta);
		this.daemonLogs = new DaemonLogStore(sql);
		this.workerConfigs = new WorkerConfigStore(sql);
		this.gitCredentials = new GitCredentialStore(sql);
		this.cloudflareCredentials = new CloudflareCredentialStore(sql);
		this.cloud = new CloudStore(sql);
		this.cladefs = new CladefsStore(sql, this.meta);
		this.projects = new ProjectStore(sql);
		this.workspaces = new WorkspaceStore(sql);
		this.sessions = new SessionStore(sql, this.projects, this.workspaces, this.meta);
		this.workspaces.setOnWorkspaceChanged((ev) => {
			this.sessions.applyWorkspaceChange(ev);
			this.nodeState.invalidateToRelease();
		});
		this.freshens = new FreshenStore(sql);
		this.commands = new CommandStore(sql, this.freshens);
		this.captures = new CaptureStore(sql);
		this.nodeState = new NodeStateStore(
			sql,
			this.commands,
			this.freshens,
			this.sessions,
			this.workspaces,
			this.captures,
		);
		this.commands.setNodeState(this.nodeState);
		this.sessions.setOnSessionLifecycleChanged(() => {
			this.nodeState.invalidateToRelease();
		});
		this.workspaces.setOnNodeStateWorkspaceDeleted((wsId) => {
			this.nodeState.invalidateWorkspace(wsId);
		});
		this.fleet = new FleetStore(sql, this.sessions, this.nodeState, (nodeId) => {
			this.cladefs.invalidateNode(nodeId);
			this.nodeState.invalidateNode(nodeId);
		});
		this.schedules = new ScheduleStore(sql, this.projects, () => {
			this.sessions.invalidateRecent();
		});
		this.d7 = new D7Store(sql, this.meta);
		this.questions = new QuestionStore(sql, this.projects, this.sessions, this.d7.events);
		this.reviews = new ReviewStore(sql, this.projects, this.sessions, this.d7);
		this.memories = new MemoryStore(sql, this.projects);
		this.projects.setOnRepoFingerprintChanged(() => {
			this.memories.invalidateCaches();
		});
		this.skills = new SkillStore(sql, this.projects);
		this.agents = new AgentStore(sql, this.projects, () => {
			this.memories.invalidateCaches();
		});
		this.benchmarks = new BenchmarkStore(sql, this.projects);
		this.calls = new CallStore(sql);
		this.snapshots = new SnapshotStore(sql);
		this.ci = new CIStore(sql);
		this.failureWatches = new FailureWatchStore(sql, this.d7.events, this.meta);
		this.falsim = new FalsimStore(sql);
		// Hooked here, where every end of a run passes, not at the many places
		// that end one.
		this.schedules.setOnRunEnded((run) => {
			const failure = scheduledRunFailure(run);
			if (!failure) return;
			// Pausing or removing a schedule stops the run it was starting.
			const sc = this.schedules.tryGet(run.schedule);
			if (!sc || (sc.paused && run.slotAt !== undefined && !run.commandId)) return;
			this.failureWatches.recordFailure({ schedule: run.schedule }, failure);
		});
		this.ci.setOnRunFailed((run) => {
			const failure = ciRunFailure(run, this.ci.listJobs(run.id));
			// A run has its workflow's own name, not the one it is registered by.
			for (const wf of this.ci.listWorkflows(run.project)) {
				if (wf.workflowName !== run.workflowName) continue;
				this.failureWatches.recordFailure({ project: wf.project, workflow: wf.name }, failure);
			}
		});
	}

	/**
	 * Atomically renames a project (and optionally one of its repos + git remote)
	 * across every store table and invalidates all in-memory caches.
	 */
	renameProject(input: RenameProjectInput) {
		return renameProjectTx(this.kernel, this.projects, input);
	}

	/**
	 * Drops every controller-side CladeFS reference (shared bases, holders,
	 * retired incarnations, workspace snapshots & captures, OS base image
	 * pointers, and cached GC cell usage) in a single transaction.
	 */
	wipeCladefsData(): void {
		this.kernel.tx(() => {
			this.cladefs.wipeAll();
			this.snapshots.wipeAll();
			this.captures.wipeAll();
			this.falsim.wipeAllRootfs();
			this.meta.deletePrefix("os-base-image:");
			this.kernel.exec("DELETE FROM gc_cell_usage");
		});
	}

	onCacheInvalidate(fn: () => void): void {
		this.kernel.onRollback(fn);
	}

	/**
	 * Drops what each domain keeps only for a while. Freshens go before
	 * commands: a command row is kept while a freshen still names it.
	 */
	prune(nowMs: number): void {
		this.fleet.prune(nowMs);
		this.freshens.prune(nowMs);
		this.commands.prune(nowMs);
		this.calls.prune(nowMs);
		this.schedules.prune();
		this.daemonLogs.prune(nowMs);
		this.sessions.prune(nowMs);
		this.cladefs.prune(nowMs);
		this.captures.pruneAbandoned(nowMs);
		this.ci.prune(nowMs);
		this.meta.prune(nowMs);
	}
}
