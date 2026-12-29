import { sql } from "drizzle-orm";
import {
	blob,
	index,
	integer,
	primaryKey,
	sqliteTable,
	text,
	uniqueIndex,
} from "drizzle-orm/sqlite-core";

/**
 * Drizzle SQLite schema for the single Durable Object controller (`ControllerDO`).
 *
 * Run `pnpm -C cf-controller run db:generate` after editing this file; the
 * generated migrations in `drizzle/` auto-run inside `ControllerDO`'s
 * `blockConcurrencyWhile` startup hook.
 */

export const kvMeta = sqliteTable("kv_meta", {
	key: text("key").primaryKey(),
	value: text("value").notNull(),
});

export const workerTokens = sqliteTable(
	"worker_tokens",
	{
		tokenHash: text("token_hash").primaryKey(),
		nodeId: text("node_id").notNull(),
		hostname: text("hostname").notNull(),
		createdAt: integer("created_at").notNull(),
		revokedAt: integer("revoked_at"),
	},
	(t) => [index("worker_tokens_node").on(t.nodeId)],
);

export const joinTokens = sqliteTable(
	"join_tokens",
	{
		id: text("id").primaryKey(),
		tokenHash: text("token_hash").notNull().unique(),
		label: text("label").notNull().default(""),
		createdBy: text("created_by").notNull().default(""),
		createdAt: integer("created_at").notNull(),
		expiresAt: integer("expires_at"),
		revokedAt: integer("revoked_at"),
	},
	(t) => [index("join_tokens_created").on(t.createdAt)],
);

export const apiTokens = sqliteTable(
	"api_tokens",
	{
		id: text("id").primaryKey(),
		tokenHash: text("token_hash").notNull().unique(),
		name: text("name").notNull(),
		userId: text("user_id").notNull(),
		// The name the owner was shown by when they minted it (their Hotbed login).
		login: text("login").notNull(),
		orgRole: text("org_role").notNull().default("member"),
		createdAt: integer("created_at").notNull(),
		lastUsedAt: integer("last_used_at"),
		expiresAt: integer("expires_at"),
		revokedAt: integer("revoked_at"),
	},
	(t) => [index("api_tokens_user").on(t.userId), index("api_tokens_created").on(t.createdAt)],
);

export const daemonLogs = sqliteTable(
	"daemon_logs",
	{
		id: integer("id").primaryKey({ autoIncrement: true }),
		at: integer("at").notNull(),
		level: integer("level").notNull(),
		msg: text("msg").notNull(),
		attrsJson: text("attrs_json").notNull().default(""),
		sourceLoc: text("source_loc").notNull().default(""),
	},
	(t) => [index("daemon_logs_at").on(t.at)],
);

export const nodes = sqliteTable("nodes", {
	id: text("id").primaryKey(),
	hostname: text("hostname").notNull(),
	login: text("login").notNull(),
	// Unused: workers listen on no address (they dial the controller's
	// tunnel). Kept, empty, so no live Durable Object needs a migration.
	addr: text("addr").notNull().default(""),
	joinedAt: integer("joined_at").notNull(),
	lastSeen: integer("last_seen"),
	epoch: text("epoch").notNull().default(""),
	applied: integer("applied").notNull().default(0),
	appliedAt: integer("applied_at").notNull().default(0),
	heartbeat: text("heartbeat"),
	retiredAt: integer("retired_at"),
	draining: integer("draining").notNull().default(0),
	drainReason: text("drain_reason").notNull().default(""),
});

export const nodeState = sqliteTable(
	"node_state",
	{
		nodeId: text("node_id").notNull(),
		kind: text("kind").notNull(),
		id: text("id").notNull(),
		doc: text("doc").notNull(),
	},
	(t) => [
		primaryKey({ columns: [t.nodeId, t.kind, t.id] }),
		// A command's or base's view looked up by its id alone, whichever node has it.
		index("node_state_kind_id").on(t.kind, t.id),
	],
);

export const repos = sqliteTable("repos", {
	id: text("id").primaryKey(),
	doc: text("doc").notNull(),
});

export const projects = sqliteTable("projects", {
	id: integer("id").primaryKey({ autoIncrement: true }),
	name: text("name").notNull().unique(),
	createdAt: integer("created_at").notNull(),
	setup: text("setup").notNull().default("{}"),
	// Maintained transactionally by SQLite triggers on board_messages so
	// BoardStore.projectBoardCounts() reads O(#projects) per snapshot instead
	// of scanning every undeleted board root (#16598).
	boardThreadsCount: integer("board_threads_count").notNull().default(0),
});

export const projectRepos = sqliteTable(
	"project_repos",
	{
		projectId: integer("project_id")
			.notNull()
			.references(() => projects.id),
		remote: text("remote").notNull(),
	},
	(t) => [
		primaryKey({ columns: [t.projectId, t.remote] }),
		index("project_repos_remote").on(t.remote),
	],
);

export const projectAliases = sqliteTable(
	"project_aliases",
	{
		alias: text("alias").primaryKey(),
		projectId: integer("project_id")
			.notNull()
			.references(() => projects.id, { onDelete: "cascade" }),
		createdAt: integer("created_at").notNull(),
	},
	(t) => [index("project_aliases_project").on(t.projectId)],
);

export const projectRepoAliases = sqliteTable(
	"project_repo_aliases",
	{
		remote: text("remote").primaryKey(),
		projectId: integer("project_id")
			.notNull()
			.references(() => projects.id, { onDelete: "cascade" }),
		createdAt: integer("created_at").notNull(),
	},
	(t) => [index("project_repo_aliases_project").on(t.projectId)],
);

export const projectChanges = sqliteTable(
	"project_changes",
	{
		seq: integer("seq").primaryKey({ autoIncrement: true }),
		projectId: integer("project_id")
			.notNull()
			.references(() => projects.id),
		what: text("what").notNull(),
		repo: text("repo").notNull(),
		at: integer("at").notNull(),
		session: text("session").notNull(),
		host: text("host").notNull(),
		reason: text("reason").notNull(),
	},
	(t) => [index("project_changes_project").on(t.projectId, t.seq)],
);

// Every version of each project's setup (its steps, hosts and scratch epoch),
// kept for good: a workspace records the revision it has, and the steps it
// lacks are those of the current revision that its revision's do not hold.
export const projectSetups = sqliteTable(
	"project_setups",
	{
		projectId: integer("project_id")
			.notNull()
			.references(() => projects.id),
		revision: integer("revision").notNull(),
		setup: text("setup").notNull(),
		at: integer("at").notNull(),
	},
	(t) => [primaryKey({ columns: [t.projectId, t.revision] })],
);

export const sessions = sqliteTable(
	"sessions",
	{
		id: text("id").primaryKey(),
		agent: text("agent").notNull(),
		projectId: integer("project_id")
			.notNull()
			.references(() => projects.id),
		t3codeThreadId: text("t3code_thread_id").notNull().default(""),
		t3codeThreadUrl: text("t3code_thread_url").notNull().default(""),
		model: text("model").notNull().default(""),
		startedAt: integer("started_at").notNull(),
		lastActiveAt: integer("last_active_at").notNull(),
		endedAt: integer("ended_at"),
		endReason: text("end_reason").notNull().default(""),
		// Where its work stands while the nodes are full, and the user's words
		// approving it (SetSessionPriority).
		priority: integer("priority").notNull().default(0),
		priorityApproval: text("priority_approval").notNull().default(""),
		// Optional asking session whose live priority this child session (e.g. a CI
		// run/job session) inherits dynamically (#20245).
		parentSessionId: text("parent_session_id").notNull().default(""),
	},
	(t) => [
		index("sessions_project").on(t.projectId, t.endedAt),
		// The live sessions (NULL) and those ended since a time, as SessionStore.recent() reads them.
		index("sessions_ended").on(t.endedAt),
		index("sessions_t3code_thread_id")
			.on(t.t3codeThreadId, t.lastActiveAt)
			.where(sql`${t.t3codeThreadId} != ''`),
		// Partial index for SessionStore.prune() reaping legacy empty CI capacity-wait
		// sessions without scanning all historical ended sessions every 10 minutes.
		index("sessions_cap_wait_ended")
			.on(t.endedAt)
			.where(sql`${t.endedAt} IS NOT NULL AND ${t.endReason} = 'CI job waiting for capacity'`),
	],
);

export const workspaces = sqliteTable(
	"workspaces",
	{
		id: text("id").primaryKey(),
		sessionId: text("session_id").notNull(),
		nodeId: text("node_id").notNull(),
		agent: text("agent").notNull(),
		createdAt: integer("created_at").notNull(),
		forkMillis: integer("fork_millis"),
		releasedAt: integer("released_at"),
		// Who released it and why (WorkspaceStore.release): what a call that
		// needed it reports ("workspace X was released: REASON").
		releasedReason: text("released_reason"),
		// A throwaway workspace (hotbed run --fork): never the session's
		// workspace on its node.
		throwaway: integer("throwaway", { mode: "boolean" }).notNull().default(false),
		// The most disk it held of its own, as its node last said
		// (Workspace.disk_peak_bytes): what its project's new workspaces are
		// expected to need.
		diskPeakBytes: integer("disk_peak_bytes"),
		// Worker event-stream epoch and seq that recorded this workspace's
		// creation: applyCheckpoint skips live rows whose (node_epoch, created_seq)
		// is newer than the checkpoint's (epoch, seq) (board #17430).
		nodeEpoch: text("node_epoch"),
		createdSeq: integer("created_seq"),
	},
	(t) => [
		index("workspaces_session").on(t.sessionId),
		index("workspaces_created").on(t.createdAt),
		index("workspaces_live_node")
			.on(t.nodeId, t.createdAt)
			.where(sql`${t.releasedAt} IS NULL`),
		index("workspaces_released_disk")
			.on(t.releasedAt)
			.where(sql`${t.releasedAt} IS NOT NULL AND ${t.diskPeakBytes} > 0`),
	],
);

export const commands = sqliteTable(
	"commands",
	{
		id: text("id").primaryKey(),
		sessionId: text("session_id").notNull(),
		nodeId: text("node_id").notNull(),
		workspaceId: text("workspace_id").notNull(),
		createdAt: integer("created_at").notNull(),
	},
	(t) => [index("commands_session").on(t.sessionId), index("commands_created").on(t.createdAt)],
);

export const sessionEvents = sqliteTable(
	"session_events",
	{
		seq: integer("seq").primaryKey({ autoIncrement: true }),
		sessionId: text("session_id").notNull(),
		doc: text("doc").notNull(),
	},
	(t) => [index("session_events_session").on(t.sessionId, t.seq)],
);

export const history = sqliteTable(
	"history",
	{
		id: text("id").primaryKey(),
		nodeId: text("node_id").notNull(),
		repoId: text("repo_id").notNull(),
		endedAt: integer("ended_at").notNull(),
		doc: text("doc").notNull(),
		projectId: integer("project_id").references(() => projects.id),
		sessionId: text("session_id").notNull().default(""),
	},
	(t) => [
		index("history_ended").on(t.endedAt),
		index("history_project").on(t.projectId, t.endedAt),
		index("history_session").on(t.sessionId, t.endedAt),
	],
);

/** The hotbed commands and MCP tool calls sessions made (SessionCall). */
export const sessionCalls = sqliteTable(
	"session_calls",
	{
		id: text("id").primaryKey(),
		sessionId: text("session_id").notNull(),
		startedAt: integer("started_at").notNull(),
		/** NULL when it was killed. */
		endedAt: integer("ended_at"),
		command: text("command").notNull(),
		outcome: integer("outcome").notNull(),
		errorCode: text("error_code").notNull(),
		build: integer("build").notNull(),
		doc: text("doc").notNull(),
	},
	(t) => [
		index("session_calls_started").on(t.startedAt),
		index("session_calls_session").on(t.sessionId, t.startedAt),
		// CallStore.list / summarize filtered by --outcome or --command stream in
		// started_at DESC order and serve COUNT(*) from a covering index without
		// scanning every call's heap row in the window.
		index("session_calls_outcome_started").on(t.outcome, t.startedAt),
		index("session_calls_command_started").on(t.command, t.startedAt),
	],
);

export const placements = sqliteTable(
	"placements",
	{
		id: integer("id").primaryKey({ autoIncrement: true }),
		at: integer("at").notNull(),
		sessionId: text("session_id").notNull(),
		doc: text("doc").notNull(),
	},
	(t) => [index("placements_at").on(t.at)],
);

export const schedules = sqliteTable(
	"schedules",
	{
		name: text("name").primaryKey(),
		projectId: integer("project_id")
			.notNull()
			.references(() => projects.id),
		doc: text("doc").notNull(),
		nextAt: integer("next_at"),
	},
	(t) => [index("schedules_project").on(t.projectId)],
);

export const scheduleRuns = sqliteTable(
	"schedule_runs",
	{
		id: integer("id").primaryKey({ autoIncrement: true }),
		schedule: text("schedule").notNull(),
		sessionId: text("session_id").notNull().default(""),
		commandId: text("command_id").notNull().default(""),
		endedAt: integer("ended_at"),
		doc: text("doc").notNull(),
	},
	(t) => [
		index("schedule_runs_schedule").on(t.schedule, t.id),
		index("schedule_runs_session").on(t.sessionId),
		index("schedule_runs_live")
			.on(t.endedAt)
			.where(sql`${t.endedAt} IS NULL`),
	],
);

export const questions = sqliteTable(
	"questions",
	{
		id: integer("id").primaryKey({ autoIncrement: true }),
		projectId: integer("project_id")
			.notNull()
			.references(() => projects.id),
		repo: text("repo").notNull(),
		state: text("state").notNull(),
		rank: integer("rank").notNull(),
		askedBy: text("asked_by").notNull(),
		t3codeThreadId: text("t3code_thread_id").notNull().default(""),
		askedAt: integer("asked_at").notNull(),
		updatedAt: integer("updated_at").notNull(),
		doc: text("doc").notNull(),
	},
	(t) => [
		index("questions_project").on(t.projectId, t.state),
		index("questions_t3code_thread_id")
			.on(t.t3codeThreadId)
			.where(sql`${t.t3codeThreadId} != ''`),
	],
);

export const questionChanges = sqliteTable(
	"question_changes",
	{
		seq: integer("seq").primaryKey({ autoIncrement: true }),
		questionId: integer("question_id")
			.notNull()
			.references(() => questions.id),
		what: text("what").notNull(),
		at: integer("at").notNull(),
		session: text("session").notNull(),
		host: text("host").notNull(),
		reason: text("reason").notNull(),
		doc: text("doc").notNull(),
	},
	(t) => [
		index("question_changes_question").on(t.questionId, t.seq),
		index("question_answers_seq")
			.on(t.questionId, t.seq)
			.where(sql`${t.what} = 'answered'`),
		index("question_answers_at")
			.on(t.questionId, t.at, t.seq)
			.where(sql`${t.what} = 'answered'`),
	],
);

// Workers on rented servers (CloudService): doc is the CloudNode as protobuf
// JSON; its state, its node once joined and the join token its first boot
// authenticates with are copied out to find it by.
export const cloudNodes = sqliteTable(
	"cloud_nodes",
	{
		hostname: text("hostname").primaryKey(),
		state: text("state").notNull(),
		joinTokenId: text("join_token_id").notNull(),
		nodeId: text("node_id").notNull().default(""),
		createdAt: integer("created_at").notNull(),
		doc: text("doc").notNull(),
	},
	(t) => [
		index("cloud_nodes_state").on(t.state),
		index("cloud_nodes_join_token").on(t.joinTokenId),
	],
);

// The secrets cloud nodes are made with (CloudService.PutCloudSecret), by
// name; never returned by any call.
export const cloudSecrets = sqliteTable("cloud_secrets", {
	name: text("name").primaryKey(),
	value: text("value").notNull(),
	updatedAt: integer("updated_at").notNull(),
	updatedBy: text("updated_by").notNull(),
});

export const reviews = sqliteTable(
	"reviews",
	{
		id: integer("id").primaryKey({ autoIncrement: true }),
		projectId: integer("project_id")
			.notNull()
			.references(() => projects.id),
		state: text("state").notNull(),
		requestedBy: text("requested_by").notNull(),
		requestedAt: integer("requested_at").notNull(),
		updatedAt: integer("updated_at").notNull(),
		repo: text("repo").notNull().default(""),
		branch: text("branch").notNull().default(""),
		doc: text("doc").notNull(),
	},
	(t) => [
		index("reviews_project").on(t.projectId, t.state),
		// A session's reviews in a state: the done ones it still has findings to
		// resolve in, which session start and poll remind it of.
		index("reviews_requester").on(t.requestedBy, t.state),
		// ReviewStore.list() streams newest-first (requested_at DESC, id DESC)
		// without scanning historical docs or building a temp B-tree sort.
		index("reviews_requested_at").on(t.requestedAt, t.id),
		index("reviews_project_requested_at").on(t.projectId, t.requestedAt, t.id),
		index("reviews_state_requested_at").on(t.state, t.requestedAt, t.id),
		index("reviews_project_state_requested_at").on(t.projectId, t.state, t.requestedAt, t.id),
		index("reviews_repo_branch_requested_at").on(t.repo, t.branch, t.requestedAt, t.id),
	],
);

export const reviewThreads = sqliteTable(
	"review_threads",
	{
		t3codeThreadId: text("t3code_thread_id").notNull(),
		reviewId: integer("review_id")
			.notNull()
			.references(() => reviews.id, { onDelete: "cascade" }),
	},
	(t) => [
		primaryKey({ columns: [t.t3codeThreadId, t.reviewId] }),
		index("review_threads_review").on(t.reviewId),
	],
);

export const reviewFindings = sqliteTable(
	"review_findings",
	{
		id: integer("id").primaryKey({ autoIncrement: true }),
		reviewId: integer("review_id")
			.notNull()
			.references(() => reviews.id),
		doc: text("doc").notNull(),
	},
	(t) => [
		index("review_findings_review").on(t.reviewId, t.id),
		// The findings still to resolve: undecided, or accepted and not yet
		// fixed (or otherwise settled). ReviewStore names this WHERE exactly
		// (UNRESOLVED_FINDING). Every write evaluates it: json_valid first (CASE
		// keeps the order), as a finding is inserted with an empty doc to get
		// its id.
		index("review_findings_unresolved")
			.on(t.reviewId)
			.where(
				sql`CASE WHEN json_valid(${t.doc}) THEN COALESCE(json_extract(${t.doc}, '$.decision'), 'FINDING_DECISION_OPEN') ELSE '' END IN ('FINDING_DECISION_OPEN', 'FINDING_DECISION_UNSPECIFIED', 'FINDING_DECISION_ACCEPTED')`,
			),
	],
);

export const reviewEvents = sqliteTable(
	"review_events",
	{
		seq: integer("seq").primaryKey({ autoIncrement: true }),
		reviewId: integer("review_id")
			.notNull()
			.references(() => reviews.id),
		findingId: integer("finding_id").notNull(),
		what: text("what").notNull(),
		at: integer("at").notNull(),
		session: text("session").notNull(),
		host: text("host").notNull(),
		quick: text("quick").notNull(),
		text: text("text").notNull(),
		doc: text("doc").notNull(),
		byDoc: text("by_doc").notNull().default(""),
		reviewerId: integer("reviewer_id").notNull().default(0),
		walkthroughStep: integer("walkthrough_step").notNull().default(0),
		hunkId: text("hunk_id").notNull().default(""),
		path: text("path").notNull().default(""),
		lineSide: text("line_side").notNull().default(""),
		startLine: integer("start_line").notNull().default(0),
		endLine: integer("end_line").notNull().default(0),
	},
	(t) => [
		index("review_events_review").on(t.reviewId, t.seq),
		// ReviewStore.attachCountsBatch counts responded events per review as a
		// covering partial index without fetching large review_events.doc heap rows.
		index("review_events_responded")
			.on(t.reviewId)
			.where(sql`${t.what} = 'responded'`),
	],
);

// PR walkthrough payload per review (immutable diff files/hunks + ordered
// narrative steps + noise-reduction stats), kept out of reviews.doc so ListReviews
// and the 2s GetReview poll never pay for reading or serializing large diffs.
export const reviewWalkthroughs = sqliteTable("review_walkthroughs", {
	reviewId: integer("review_id")
		.primaryKey()
		.references(() => reviews.id),
	updatedAt: integer("updated_at").notNull(),
	doc: text("doc").notNull(),
});

// Submitted PR review batches (overall verdict/comment + grouped inline comments),
// persisted so /ws/questions reconnect snapshots never drop user review wakeups.
export const reviewBatches = sqliteTable(
	"review_batches",
	{
		id: integer("id").primaryKey({ autoIncrement: true }),
		reviewId: integer("review_id")
			.notNull()
			.references(() => reviews.id),
		createdAt: integer("created_at").notNull(),
		doc: text("doc").notNull(),
	},
	(t) => [
		index("review_batches_created_at").on(t.createdAt),
		index("review_batches_review").on(t.reviewId, t.id),
	],
);

export const gitCredentials = sqliteTable(
	"git_credentials",
	{
		name: text("name").primaryKey(),
		host: text("host").notNull(),
		doc: text("doc").notNull(),
		secret: text("secret").notNull(),
	},
	(t) => [index("git_credentials_host").on(t.host)],
);

export const cloudflareCredentials = sqliteTable("cloudflare_credentials", {
	name: text("name").primaryKey(),
	doc: text("doc").notNull(),
	secret: text("secret").notNull(),
});

/**
 * Project bases in the shared bucket, a cladefs cell each, as workers hold
 * them: one chain of bases per project, arch and runtime, which every node of
 * that arch forks its workspaces from and builds the next base on. `base` is
 * the SharedBase (protobuf JSON); `seen_at` is when a worker first reported
 * it, which orders a chain; `replaced_at` is when a newer base of its chain
 * was first reported (null for the newest); `node_id` is the node that
 * deletes the cell once it goes (its first holder, its builder, or a node that
 * took it over from a retired one); `unheld_since` is when the last worker
 * stopped holding it.
 */
export const sharedBases = sqliteTable(
	"shared_bases",
	{
		tenant: text("tenant").notNull(),
		cell: text("cell").notNull(),
		project: text("project").notNull(),
		arch: text("arch").notNull(),
		runtime: text("runtime").notNull(),
		seenAt: integer("seen_at").notNull(),
		replacedAt: integer("replaced_at"),
		base: text("base").notNull(),
		nodeId: text("node_id").notNull(),
		unheldSince: integer("unheld_since"),
	},
	(t) => [
		primaryKey({ columns: [t.tenant, t.cell] }),
		index("shared_bases_lineage").on(t.project, t.arch, t.runtime, t.tenant, t.replacedAt),
	],
);

/** Which worker holds which shared base: no base is deleted while held. */
export const sharedBaseHolders = sqliteTable(
	"shared_base_holders",
	{
		nodeId: text("node_id").notNull(),
		tenant: text("tenant").notNull(),
		cell: text("cell").notNull(),
	},
	(t) => [
		primaryKey({ columns: [t.nodeId, t.tenant, t.cell] }),
		index("shared_base_holders_cell").on(t.tenant, t.cell),
	],
);

export const cladefsRetiredIncarnations = sqliteTable("cladefs_retired_incarnations", {
	incarnation: text("incarnation").primaryKey(),
	nodeId: text("node_id").notNull(),
	hostname: text("hostname").notNull(),
	retiredAt: integer("retired_at").notNull(),
});

/**
 * Durable workspace-level CladeFS snapshots stored in the shared bucket,
 * independent of project shared bases and surviving workspace release and
 * session end. `deletedAt` is set when deletion was requested while no worker
 * could immediately delete the bucket cell; `basesToRetire` drains those cells
 * asynchronously on the next online worker heartbeat.
 */
export const workspaceSnapshots = sqliteTable(
	"workspace_snapshots",
	{
		id: text("id").primaryKey(),
		name: text("name").notNull().default(""),
		project: text("project").notNull().default(""),
		workspaceId: text("workspace_id").notNull().default(""),
		sessionId: text("session_id").notNull().default(""),
		nodeId: text("node_id").notNull().default(""),
		tenant: text("tenant").notNull(),
		cell: text("cell").notNull(),
		version: text("version").notNull(),
		arch: text("arch").notNull(),
		runtime: text("runtime").notNull(),
		createdAt: integer("created_at").notNull(),
		deletedAt: integer("deleted_at"),
		doc: text("doc").notNull(),
	},
	(t) => [
		index("workspace_snapshots_project").on(t.project, t.createdAt),
		index("workspace_snapshots_workspace").on(t.workspaceId, t.createdAt),
		index("workspace_snapshots_cell").on(t.tenant, t.cell),
		index("workspace_snapshots_deleted")
			.on(t.deletedAt)
			.where(sql`${t.deletedAt} IS NOT NULL`),
	],
);

/**
 * Durable in-progress resumable workspace captures (--capture-base) stored in
 * the shared CladeFS bucket. Each row tracks an active or interrupted
 * persistent capture cell so if a command, VM, worker, or node crashes partway
 * through a long build, another run can take over the exact same cell via
 * CreateWorkspaceRequest.resume_capture. Completed captures are removed once
 * their cell is promoted to shared_bases; deleted captures have `deletedAt` set
 * when no online worker could immediately delete the bucket cell and are
 * drained asynchronously via HeartbeatResponse.retire_bases.
 */
export const workspaceCaptures = sqliteTable(
	"workspace_captures",
	{
		id: text("id").primaryKey(),
		project: text("project").notNull().default(""),
		workspaceId: text("workspace_id").notNull().default(""),
		sessionId: text("session_id").notNull().default(""),
		nodeId: text("node_id").notNull().default(""),
		tenant: text("tenant").notNull().default("0"),
		cell: text("cell").notNull().default("0"),
		arch: text("arch").notNull().default(""),
		runtime: text("runtime").notNull().default(""),
		createdAt: integer("created_at").notNull(),
		updatedAt: integer("updated_at").notNull(),
		deletedAt: integer("deleted_at"),
		doc: text("doc").notNull(),
	},
	(t) => [
		index("workspace_captures_project").on(t.project, t.updatedAt),
		index("workspace_captures_workspace").on(t.workspaceId),
		index("workspace_captures_cell").on(t.tenant, t.cell),
		index("workspace_captures_deleted")
			.on(t.deletedAt)
			.where(sql`${t.deletedAt} IS NOT NULL`),
	],
);

export const memories = sqliteTable(
	"memories",
	{
		id: integer("id").primaryKey({ autoIncrement: true }),
		projectId: integer("project_id").references(() => projects.id),
		agentId: integer("agent_id").references(() => persistentAgents.id),
		scopeKey: text("scope_key").notNull().default(""),
		repo: text("repo").notNull().default(""),
		slug: text("slug").notNull(),
		state: text("state").notNull(),
		rank: integer("rank").notNull().default(0),
		proposedBy: text("proposed_by").notNull().default(""),
		proposedAt: integer("proposed_at").notNull(),
		updatedAt: integer("updated_at").notNull(),
		searchText: text("search_text").notNull().default(""),
		doc: text("doc").notNull(),
	},
	(t) => [
		uniqueIndex("memories_approved_slug")
			.on(t.scopeKey, t.slug)
			.where(sql`${t.state} = 'MEMORY_STATE_APPROVED'`),
		index("memories_scope_state").on(t.projectId, t.state, t.rank, t.updatedAt),
		index("memories_agent_state").on(t.agentId, t.state, t.rank, t.updatedAt),
		index("memories_state_updated").on(t.state, t.updatedAt, t.id),
	],
);

export const memoryChanges = sqliteTable(
	"memory_changes",
	{
		seq: integer("seq").primaryKey({ autoIncrement: true }),
		memoryId: integer("memory_id")
			.notNull()
			.references(() => memories.id),
		what: text("what").notNull(),
		at: integer("at").notNull(),
		session: text("session").notNull(),
		host: text("host").notNull(),
		reason: text("reason").notNull(),
		doc: text("doc").notNull(),
	},
	(t) => [index("memory_changes_memory").on(t.memoryId, t.seq)],
);

export const skills = sqliteTable(
	"skills",
	{
		id: integer("id").primaryKey({ autoIncrement: true }),
		projectId: integer("project_id").references(() => projects.id),
		scopeKey: text("scope_key").notNull().default(""),
		repo: text("repo").notNull().default(""),
		name: text("name").notNull(),
		state: text("state").notNull(),
		rank: integer("rank").notNull().default(0),
		createdBy: text("created_by").notNull().default(""),
		createdAt: integer("created_at").notNull(),
		updatedAt: integer("updated_at").notNull(),
		searchText: text("search_text").notNull().default(""),
		doc: text("doc").notNull(),
	},
	(t) => [
		uniqueIndex("skills_active_name")
			.on(t.scopeKey, t.name)
			.where(sql`${t.state} = 'SKILL_STATE_ACTIVE'`),
		index("skills_scope_state").on(t.projectId, t.state, t.rank, t.updatedAt),
		index("skills_state_updated").on(t.state, t.updatedAt, t.id),
	],
);

export const skillFiles = sqliteTable(
	"skill_files",
	{
		skillId: integer("skill_id")
			.notNull()
			.references(() => skills.id, { onDelete: "cascade" }),
		path: text("path").notNull(),
		size: integer("size").notNull(),
		digest: text("digest").notNull(),
		mimeType: text("mime_type").notNull(),
		binary: integer("binary", { mode: "boolean" }).notNull().default(false),
		chunkCount: integer("chunk_count").notNull().default(0),
	},
	(t) => [primaryKey({ columns: [t.skillId, t.path] })],
);

export const skillFileChunks = sqliteTable(
	"skill_file_chunks",
	{
		skillId: integer("skill_id")
			.notNull()
			.references(() => skills.id, { onDelete: "cascade" }),
		path: text("path").notNull(),
		chunkIndex: integer("chunk_index").notNull(),
		data: blob("data", { mode: "buffer" }).notNull(),
	},
	(t) => [primaryKey({ columns: [t.skillId, t.path, t.chunkIndex] })],
);

export const skillChanges = sqliteTable(
	"skill_changes",
	{
		seq: integer("seq").primaryKey({ autoIncrement: true }),
		skillId: integer("skill_id")
			.notNull()
			.references(() => skills.id, { onDelete: "cascade" }),
		what: text("what").notNull(),
		at: integer("at").notNull(),
		session: text("session").notNull(),
		host: text("host").notNull(),
		reason: text("reason").notNull(),
		doc: text("doc").notNull(),
	},
	(t) => [index("skill_changes_skill").on(t.skillId, t.seq)],
);

export const workerConfigs = sqliteTable("worker_configs", {
	scope: text("scope").primaryKey(),
	revision: integer("revision").notNull().default(1),
	doc: text("doc").notNull(),
	updatedAt: integer("updated_at").notNull(),
	updatedBy: text("updated_by").notNull().default(""),
});

export const baseFreshens = sqliteTable(
	"base_freshens",
	{
		id: text("id").primaryKey(),
		nodeId: text("node_id").notNull(),
		baseId: text("base_id").notNull(),
		project: text("project").notNull(),
		runtime: text("runtime").notNull().default(""),
		state: text("state").notNull(),
		cold: integer("cold").notNull().default(0),
		createdAt: integer("created_at").notNull(),
		startedAt: integer("started_at"),
		endedAt: integer("ended_at"),
		doc: text("doc").notNull(),
	},
	(t) => [
		index("base_freshens_created").on(t.createdAt),
		index("base_freshens_ended").on(t.endedAt),
		index("base_freshens_project_created").on(t.project, t.createdAt),
		index("base_freshens_node_created").on(t.nodeId, t.createdAt),
		index("base_freshens_base").on(t.baseId, t.nodeId),
	],
);

// ---- Native message board & task queue (scoped by Hotbed projects) ----

export const boardMessages = sqliteTable(
	"board_messages",
	{
		id: integer("id").primaryKey({ autoIncrement: true }),
		projectId: integer("project_id")
			.notNull()
			.references(() => projects.id),
		externalId: text("external_id"),
		idempotencyKey: text("idempotency_key"),
		re: integer("re"),
		replyTo: integer("reply_to"),
		byActor: text("by_actor").notNull(),
		byPrincipal: text("by_principal").notNull(),
		byProfile: text("by_profile"),
		textLower: text("text_lower").notNull().default(""),
		deleted: integer("deleted").notNull().default(0),
		createdAt: integer("created_at").notNull(),
		editedAt: integer("edited_at"),
		repliesCount: integer("replies_count").notNull().default(0),
		lastActivityId: integer("last_activity_id").notNull().default(0),
		lastActivityAt: integer("last_activity_at").notNull().default(0),
		version: integer("version").notNull().default(0),
		revision: integer("revision").notNull().default(1),
		hasTask: integer("has_task").notNull().default(0),
		taskState: text("task_state"),
		taskOwner: text("task_owner"),
		taskFor: text("task_for"),
		taskLeaseUntil: integer("task_lease_until"),
		doc: text("doc").notNull(),
	},
	(t) => [
		uniqueIndex("board_messages_external_id")
			.on(t.externalId)
			.where(sql`${t.externalId} IS NOT NULL`),
		uniqueIndex("board_messages_idempotency")
			.on(t.idempotencyKey)
			.where(sql`${t.idempotencyKey} IS NOT NULL`),
		index("board_messages_project_re").on(t.projectId, t.re, t.lastActivityAt, t.id),
		// All-projects BoardStore.listThreads() and BoardStore.listTasks(latest, includeAll)
		// walk root threads in last_activity_at order without scanning every root or sorting.
		// Leading `re` (0 bytes when NULL) gives SQLite an equality match on `re IS NULL`
		// so the planner always prefers it over `board_messages_re (re, id)` + temp B-tree.
		index("board_messages_roots_activity")
			.on(t.re, t.lastActivityAt, t.id)
			.where(sql`${t.re} IS NULL`),
		index("board_messages_re").on(t.re, t.id),
		index("board_messages_by_actor").on(t.byActor, t.id),
		// BoardStore.listActors(projectId) probes per-project actor activity as a
		// covering index without fetching board_messages heap rows.
		index("board_messages_project_by_actor").on(t.projectId, t.byActor),
		index("board_messages_by_principal").on(t.byPrincipal, t.id),
		index("board_messages_tasks").on(t.projectId, t.hasTask, t.taskState, t.id),
		// BoardStore.listTasks(projectId, includeAll=true) walks a project's tasks
		// in id or last_activity_at order without scanning non-tasks or building a
		// temp B-tree sort over completed history.
		index("board_messages_project_all_tasks_id")
			.on(t.projectId, t.id)
			.where(sql`${t.re} IS NULL AND ${t.hasTask} = 1 AND ${t.deleted} = 0`),
		index("board_messages_project_all_tasks_activity")
			.on(t.projectId, t.lastActivityAt, t.id)
			.where(sql`${t.re} IS NULL AND ${t.hasTask} = 1 AND ${t.deleted} = 0`),
		// All-projects BoardStore.listTasks(latest=false) and claimNextReadyTask()
		// seek directly by task_state without scanning completed/non-task rows.
		index("board_messages_tasks_state_id")
			.on(t.taskState, t.id)
			.where(sql`${t.re} IS NULL AND ${t.hasTask} = 1 AND ${t.deleted} = 0`),
		// BoardStore.listTasks(latest=true) walks recently active tasks for a state
		// (all projects or one project) in DESC order without a temp B-tree sort.
		index("board_messages_tasks_activity")
			.on(t.taskState, t.lastActivityAt, t.id)
			.where(sql`${t.re} IS NULL AND ${t.hasTask} = 1 AND ${t.deleted} = 0`),
		index("board_messages_project_tasks_activity")
			.on(t.projectId, t.taskState, t.lastActivityAt, t.id)
			.where(sql`${t.re} IS NULL AND ${t.hasTask} = 1 AND ${t.deleted} = 0`),
		index("board_messages_task_lease")
			.on(t.taskLeaseUntil)
			.where(sql`${t.taskState} = 'claimed' AND ${t.taskLeaseUntil} IS NOT NULL`),
		// BoardStore.projectBoardCounts() names this WHERE exactly.
		index("board_messages_open_tasks")
			.on(t.projectId, t.taskState, t.taskLeaseUntil)
			.where(
				sql`${t.re} IS NULL AND ${t.deleted} = 0 AND ${t.hasTask} = 1 AND ${t.taskState} IN ('waiting','ready','claimed','blocked')`,
			),
	],
);

/**
 * Inverted term index for board messages:
 * - labels: term = label key, value = label value
 * - mentions: term = '@', value = handle or actor ID
 * - attachments: term = '^', value = attachment ID
 * - task needs: term = '>needs', value = prerequisite message ID
 */
export const boardTerms = sqliteTable(
	"board_terms",
	{
		messageId: integer("message_id")
			.notNull()
			.references(() => boardMessages.id, { onDelete: "cascade" }),
		term: text("term").notNull(),
		value: text("value").notNull(),
	},
	(t) => [
		primaryKey({ columns: [t.messageId, t.term, t.value] }),
		index("board_terms_lookup").on(t.term, t.value, t.messageId),
	],
);

export const boardEvents = sqliteTable(
	"board_events",
	{
		seq: integer("seq").primaryKey({ autoIncrement: true }),
		at: integer("at").notNull(),
		projectId: integer("project_id").references(() => projects.id),
		type: text("type").notNull(),
		messageId: integer("message_id"),
		threadId: integer("thread_id"),
		actorId: text("actor_id").notNull().default(""),
		beforeDoc: text("before_doc"),
		afterDoc: text("after_doc"),
		doc: text("doc").notNull(),
	},
	(t) => [
		index("board_events_project").on(t.projectId, t.seq),
		index("board_events_thread").on(t.threadId, t.seq),
	],
);

export const boardActors = sqliteTable(
	"board_actors",
	{
		id: text("id").primaryKey(),
		kind: text("kind").notNull(),
		handle: text("handle").notNull(),
		handleLower: text("handle_lower").notNull(),
		name: text("name").notNull(),
		sessionId: text("session_id").notNull().default(""),
		updatedAt: integer("updated_at").notNull(),
		doc: text("doc").notNull(),
	},
	(t) => [index("board_actors_handle").on(t.handleLower)],
);

export const boardSchemas = sqliteTable("board_schemas", {
	id: text("id").primaryKey(),
	name: text("name").notNull(),
	version: integer("version").notNull(),
	description: text("description").notNull().default(""),
	schemaJson: text("schema_json").notNull(),
	byActor: text("by_actor").notNull().default(""),
	createdAt: integer("created_at").notNull(),
});

export const boardAttachments = sqliteTable("board_attachments", {
	id: text("id").primaryKey(),
	name: text("name").notNull(),
	contentType: text("content_type").notNull(),
	size: integer("size").notNull(),
	uploader: text("uploader").notNull().default(""),
	createdAt: integer("created_at").notNull(),
});

export const boardAttachmentChunks = sqliteTable(
	"board_attachment_chunks",
	{
		attachmentId: text("attachment_id")
			.notNull()
			.references(() => boardAttachments.id, { onDelete: "cascade" }),
		chunkIndex: integer("chunk_index").notNull(),
		data: blob("data", { mode: "buffer" }).notNull(),
	},
	(t) => [primaryKey({ columns: [t.attachmentId, t.chunkIndex] })],
);

export const boardSchedules = sqliteTable(
	"board_schedules",
	{
		id: integer("id").primaryKey({ autoIncrement: true }),
		projectId: integer("project_id")
			.notNull()
			.references(() => projects.id),
		re: integer("re"),
		state: text("state").notNull(),
		nextAt: integer("next_at"),
		byActor: text("by_actor").notNull(),
		doc: text("doc").notNull(),
	},
	(t) => [
		index("board_schedules_due")
			.on(t.state, t.nextAt)
			.where(sql`${t.state} = 'pending'`),
		index("board_schedules_re").on(t.re, t.state),
		index("board_schedules_project").on(t.projectId, t.state),
	],
);

export const boardTaskBatches = sqliteTable("board_task_batches", {
	idempotencyKey: text("idempotency_key").primaryKey(),
	requestDigest: text("request_digest").notNull(),
	projectId: integer("project_id")
		.notNull()
		.references(() => projects.id),
	taskIdsJson: text("task_ids_json").notNull(),
	createdAt: integer("created_at").notNull(),
});

export const boardImportNeeds = sqliteTable(
	"board_import_needs",
	{
		messageId: integer("message_id")
			.notNull()
			.references(() => boardMessages.id, { onDelete: "cascade" }),
		needExternalId: text("need_external_id").notNull(),
	},
	(t) => [primaryKey({ columns: [t.messageId, t.needExternalId] })],
);

// ---- GitHub-compatible CI runs, DAG jobs, and R2 object pointers ------------

export const ciRuns = sqliteTable(
	"ci_runs",
	{
		id: text("id").primaryKey(),
		project: text("project").notNull(),
		repo: text("repo").notNull().default(""),
		workflowName: text("workflow_name").notNull(),
		workflowFile: text("workflow_file").notNull().default(""),
		workflowYaml: text("workflow_yaml").notNull(),
		ref: text("ref").notNull().default("refs/heads/main"),
		sha: text("sha").notNull().default(""),
		treeSha: text("tree_sha").notNull().default(""),
		// What the run's jobs check out, as ci_attempts names it: a Git tree where
		// one is known, else the commit, or a head and the base merged into it.
		source: text("source").notNull().default(""),
		fresh: integer("fresh").notNull().default(0),
		event: text("event").notNull().default("workflow_dispatch"),
		actor: text("actor").notNull().default(""),
		status: text("status").notNull(),
		conclusion: text("conclusion").notNull().default(""),
		sessionId: text("session_id").notNull().default(""),
		// The caller's session that started this CI run (empty for scheduled or
		// webhook runs), whose live priority the run's jobs inherit (#20245).
		requestedSessionId: text("requested_session_id").notNull().default(""),
		keepOnFail: integer("keep_on_fail").notNull().default(1),
		keepWorkspace: integer("keep_workspace").notNull().default(0),
		extraEnvJson: text("extra_env_json").notNull().default("{}"),
		inputsJson: text("inputs_json").notNull().default("{}"),
		webhookId: text("webhook_id").notNull().default(""),
		githubRepo: text("github_repo").notNull().default(""),
		githubPrNumber: integer("github_pr_number").notNull().default(0),
		githubDeliveryId: text("github_delivery_id").notNull().default(""),
		clean: integer("clean").notNull().default(1),
		bundleObjectKey: text("bundle_object_key").notNull().default(""),
		startedAt: integer("started_at").notNull().default(0),
		endedAt: integer("ended_at").notNull().default(0),
		durationMs: integer("duration_ms").notNull().default(0),
		createdAt: integer("created_at").notNull(),
	},
	(t) => [
		index("ci_runs_created").on(t.createdAt),
		index("ci_runs_project_created").on(t.project, t.createdAt),
		index("ci_runs_status").on(t.status),
		index("ci_runs_project_sha")
			.on(t.project, t.sha, t.createdAt)
			.where(sql`${t.sha} != ''`),
		index("ci_runs_github_delivery")
			.on(t.githubDeliveryId)
			.where(sql`${t.githubDeliveryId} != ''`),
		index("ci_runs_project_workflow_completed")
			.on(t.project, t.workflowName, t.createdAt)
			.where(sql`${t.status} = 'completed'`),
	],
);

// One writer per GitHub commit and workflow. Keep its published contexts across
// same-SHA replacements so a queued job can invalidate an earlier result.
export const ciStatusReports = sqliteTable(
	"ci_status_reports",
	{
		scope: text("scope").primaryKey(),
		runId: text("run_id")
			.notNull()
			.references(() => ciRuns.id, { onDelete: "cascade" }),
		createdAt: integer("created_at").notNull(),
		dueAt: integer("due_at").notNull(),
		sent: text("sent").notNull().default("[]"),
		failures: integer("failures").notNull().default(0),
	},
	(t) => [
		index("ci_status_reports_run").on(t.runId),
		index("ci_status_reports_due")
			.on(t.dueAt)
			.where(sql`${t.dueAt} > 0`),
	],
);

// ci_jobs holds the current attempt. Preserve each execution across in-place retries.
export const ciAttempts = sqliteTable(
	"ci_attempts",
	{
		id: integer("id").primaryKey({ autoIncrement: true }),
		project: text("project").notNull(),
		repo: text("repo").notNull(),
		source: text("source").notNull(),
		specHash: text("spec_hash").notNull(),
		jobId: text("job_id").notNull(),
		attempt: integer("attempt").notNull(),
		conclusion: text("conclusion").notNull(),
		reusable: integer("reusable").notNull(),
		endedAt: integer("ended_at").notNull(),
		durationMs: integer("duration_ms").notNull(),
		commandId: text("command_id").notNull(),
	},
	(t) => [
		uniqueIndex("ci_attempts_job").on(t.jobId, t.attempt),
		index("ci_attempts_source").on(t.project, t.repo, t.source, t.specHash, t.reusable, t.id),
	],
);

export const ciJobs = sqliteTable(
	"ci_jobs",
	{
		id: text("id").primaryKey(),
		runId: text("run_id")
			.notNull()
			.references(() => ciRuns.id, { onDelete: "cascade" }),
		jobKey: text("job_key").notNull(),
		name: text("name").notNull(),
		attempt: integer("attempt").notNull().default(1),
		layer: integer("layer").notNull().default(0),
		status: text("status").notNull(),
		conclusion: text("conclusion").notNull().default(""),
		runsOn: text("runs_on").notNull().default(""),
		needsJson: text("needs_json").notNull().default("[]"),
		matrixJson: text("matrix_json").notNull().default("{}"),
		workspaceId: text("workspace_id").notNull().default(""),
		commandId: text("command_id").notNull().default(""),
		nodeId: text("node_id").notNull().default(""),
		outputsJson: text("outputs_json").notNull().default("{}"),
		stepsJson: text("steps_json").notNull().default("[]"),
		annotationsJson: text("annotations_json").notNull().default("[]"),
		summary: text("summary").notNull().default(""),
		logObjectKey: text("log_object_key").notNull().default(""),
		logBytesRaw: integer("log_bytes_raw").notNull().default(0),
		logExpiresAt: integer("log_expires_at").notNull().default(0),
		keepWorkspace: integer("keep_workspace").notNull().default(0),
		overridesJson: text("overrides_json").notNull().default("{}"),
		githubCheckRunId: text("github_check_run_id").notNull().default(""),
		specHash: text("spec_hash").notNull().default(""),
		sha: text("sha").notNull().default(""),
		reusable: integer("reusable").notNull().default(0),
		mergeGroup: text("merge_group").notNull().default(""),
		reusedFromJobId: text("reused_from_job_id").notNull().default(""),
		reusedFromRunId: text("reused_from_run_id").notNull().default(""),
		skipReason: text("skip_reason").notNull().default(""),
		skippedBy: text("skipped_by").notNull().default(""),
		skipId: text("skip_id").notNull().default(""),
		startedAt: integer("started_at").notNull().default(0),
		endedAt: integer("ended_at").notNull().default(0),
		durationMs: integer("duration_ms").notNull().default(0),
		errorMsg: text("error_msg").notNull().default(""),
	},
	(t) => [
		index("ci_jobs_run").on(t.runId),
		index("ci_jobs_command").on(t.commandId),
		index("ci_jobs_status").on(t.status),
		index("ci_jobs_failed_ended")
			.on(t.endedAt)
			.where(sql`${t.conclusion} = 'failure'`),
		index("ci_jobs_github_check_run")
			.on(t.githubCheckRunId)
			.where(sql`${t.githubCheckRunId} != ''`),
		index("ci_jobs_key_completed_ended")
			.on(t.jobKey, t.endedAt)
			.where(sql`${t.status} = 'completed' AND ${t.commandId} != ''`),
	],
);

export const ciBlobs = sqliteTable(
	"ci_blobs",
	{
		objectKey: text("object_key").primaryKey(),
		kind: text("kind").notNull(),
		runId: text("run_id").notNull(),
		jobId: text("job_id").notNull().default(""),
		name: text("name").notNull().default(""),
		bucket: text("bucket").notNull().default(""),
		bytesRaw: integer("bytes_raw").notNull().default(0),
		bytesStored: integer("bytes_stored").notNull().default(0),
		contentType: text("content_type").notNull().default("application/gzip"),
		createdAt: integer("created_at").notNull(),
		expiresAt: integer("expires_at").notNull(),
	},
	(t) => [index("ci_blobs_run").on(t.runId, t.kind), index("ci_blobs_expiry").on(t.expiresAt)],
);

export const ciWorkflows = sqliteTable(
	"ci_workflows",
	{
		id: text("id").primaryKey(),
		project: text("project").notNull(),
		name: text("name").notNull(),
		repo: text("repo").notNull().default(""),
		workflowName: text("workflow_name").notNull(),
		workflowFile: text("workflow_file").notNull().default(""),
		workflowYaml: text("workflow_yaml").notNull(),
		defaultRef: text("default_ref").notNull().default("refs/heads/main"),
		pushBranchesJson: text("push_branches_json").notNull().default("[]"),
		pushTagsJson: text("push_tags_json").notNull().default("[]"),
		pullRequest: integer("pull_request").notNull().default(0),
		cronsJson: text("crons_json").notNull().default("[]"),
		workflowDispatch: integer("workflow_dispatch").notNull().default(1),
		paused: integer("paused").notNull().default(0),
		keepOnFail: integer("keep_on_fail").notNull().default(1),
		jobCount: integer("job_count").notNull().default(0),
		matrixJobCount: integer("matrix_job_count").notNull().default(0),
		jobKeysJson: text("job_keys_json").notNull().default("[]"),
		excludeJobsJson: text("exclude_jobs_json").notNull().default("[]"),
		nextAt: integer("next_at").notNull().default(0),
		lastRunId: text("last_run_id").notNull().default(""),
		lastRunAt: integer("last_run_at").notNull().default(0),
		createdAt: integer("created_at").notNull(),
		updatedAt: integer("updated_at").notNull(),
	},
	(t) => [
		uniqueIndex("ci_workflows_project_name").on(t.project, t.name),
		index("ci_workflows_next").on(t.paused, t.nextAt),
	],
);

export const ciGithubWebhooks = sqliteTable(
	"ci_github_webhooks",
	{
		id: text("id").primaryKey(),
		project: text("project").notNull(),
		repo: text("repo").notNull().default(""),
		githubRepo: text("github_repo").notNull(),
		githubHost: text("github_host").notNull().default("github.com"),
		secret: text("secret").notNull(),
		reportMode: text("report_mode").notNull().default("auto"),
		appId: text("app_id").notNull().default(""),
		appInstallationId: text("app_installation_id").notNull().default(""),
		appPrivateKeyPem: text("app_private_key_pem").notNull().default(""),
		allowForkPrs: integer("allow_fork_prs").notNull().default(0),
		githubHookId: text("github_hook_id").notNull().default(""),
		active: integer("active").notNull().default(1),
		lastDeliveryAt: integer("last_delivery_at").notNull().default(0),
		lastDeliveryId: text("last_delivery_id").notNull().default(""),
		lastEvent: text("last_event").notNull().default(""),
		lastError: text("last_error").notNull().default(""),
		createdAt: integer("created_at").notNull(),
		updatedAt: integer("updated_at").notNull(),
	},
	(t) => [
		index("ci_github_webhooks_project").on(t.project),
		index("ci_github_webhooks_repo").on(t.githubRepo),
	],
);

export const ciJobSkips = sqliteTable(
	"ci_job_skips",
	{
		id: text("id").primaryKey(),
		project: text("project").notNull(),
		repo: text("repo").notNull().default(""),
		sha: text("sha").notNull().default(""),
		treeSha: text("tree_sha").notNull().default(""),
		workflowName: text("workflow_name").notNull().default(""),
		allJobs: integer("all_jobs").notNull().default(0),
		jobSelectorsJson: text("job_selectors_json").notNull().default("[]"),
		reason: text("reason").notNull(),
		actor: text("actor").notNull().default(""),
		sessionId: text("session_id").notNull().default(""),
		t3codeThreadId: text("t3code_thread_id").notNull().default(""),
		createdAt: integer("created_at").notNull(),
	},
	(t) => [
		index("ci_job_skips_project_sha").on(t.project, t.sha),
		index("ci_job_skips_project_tree").on(t.project, t.treeSha),
		index("ci_job_skips_project_created").on(t.project, t.createdAt),
	],
);

// ---- Persistent-identity agents (cross-project, ranked, with change trail & messages) ----

export const persistentAgents = sqliteTable(
	"persistent_agents",
	{
		id: integer("id").primaryKey({ autoIncrement: true }),
		projectId: integer("project_id").references(() => projects.id),
		slug: text("slug").notNull(),
		name: text("name").notNull(),
		description: text("description").notNull(),
		avatarSeed: text("avatar_seed").notNull().default(""),
		t3codeThreadId: text("t3code_thread_id").notNull().default(""),
		t3codeThreadUrl: text("t3code_thread_url").notNull().default(""),
		sessionId: text("session_id").notNull().default(""),
		state: text("state").notNull(),
		rank: integer("rank").notNull().default(0),
		createdAt: integer("created_at").notNull(),
		updatedAt: integer("updated_at").notNull(),
		searchText: text("search_text").notNull().default(""),
		doc: text("doc").notNull(),
	},
	(t) => [
		uniqueIndex("persistent_agents_active_slug")
			.on(t.slug)
			.where(sql`${t.state} = 'PERSISTENT_AGENT_STATE_ACTIVE'`),
		uniqueIndex("persistent_agents_active_t3code_thread")
			.on(t.t3codeThreadId)
			.where(sql`${t.state} = 'PERSISTENT_AGENT_STATE_ACTIVE' AND ${t.t3codeThreadId} != ''`),
		index("persistent_agents_state_rank").on(t.state, t.rank, t.updatedAt),
		index("persistent_agents_project").on(t.projectId, t.state),
	],
);

export const agentChanges = sqliteTable(
	"agent_changes",
	{
		seq: integer("seq").primaryKey({ autoIncrement: true }),
		agentId: integer("agent_id")
			.notNull()
			.references(() => persistentAgents.id, { onDelete: "cascade" }),
		what: text("what").notNull(),
		at: integer("at").notNull(),
		session: text("session").notNull(),
		host: text("host").notNull(),
		reason: text("reason").notNull(),
		doc: text("doc").notNull(),
	},
	(t) => [index("agent_changes_agent").on(t.agentId, t.seq)],
);

export const agentMessages = sqliteTable(
	"agent_messages",
	{
		id: integer("id").primaryKey({ autoIncrement: true }),
		agentId: integer("agent_id")
			.notNull()
			.references(() => persistentAgents.id, { onDelete: "cascade" }),
		targetT3codeThreadId: text("target_t3code_thread_id").notNull().default(""),
		senderSession: text("sender_session").notNull().default(""),
		senderT3codeThreadId: text("sender_t3code_thread_id").notNull().default(""),
		senderLogin: text("sender_login").notNull().default(""),
		body: text("body").notNull(),
		createdAt: integer("created_at").notNull(),
		doc: text("doc").notNull(),
	},
	(t) => [
		index("agent_messages_agent").on(t.agentId, t.id),
		index("agent_messages_created").on(t.createdAt),
	],
);

/**
 * Cached per-cell R2 usage recorded by the embedded cladefs bucket collector
 * during sweeps (`sweepBucket` / `collectCells`) and manual `POST /api/gc/cell/*`
 * passes, so `GET /api/gc/status` answers from SQLite in milliseconds instead of
 * scanning thousands of R2 leases per HTTP request.
 */
export const gcCellUsage = sqliteTable("gc_cell_usage", {
	cell: text("cell").primaryKey(),
	tenant: text("tenant").notNull(),
	measuredUnixMs: integer("measured_unix_ms"),
	objects: integer("objects"),
	bytes: integer("bytes"),
	kindsJson: text("kinds_json"),
	updatedAt: integer("updated_at").notNull(),
});

// ---- Structured benchmark & profiling results ------------------------------

export const benchmarks = sqliteTable(
	"benchmarks",
	{
		id: integer("id").primaryKey({ autoIncrement: true }),
		projectId: integer("project_id")
			.notNull()
			.references(() => projects.id),
		slug: text("slug").notNull(),
		kind: text("kind").notNull(),
		title: text("title").notNull(),
		recordedAt: integer("recorded_at").notNull(),
		updatedAt: integer("updated_at").notNull(),
		sessionId: text("session_id").notNull().default(""),
		gitRepo: text("git_repo").notNull().default(""),
		gitBranch: text("git_branch").notNull().default(""),
		gitCommit: text("git_commit").notNull().default(""),
		envHost: text("env_host").notNull().default(""),
		isolatedBench: integer("isolated_bench").notNull().default(0),
		baselineId: integer("baseline_id"),
		tagsJson: text("tags_json").notNull().default("[]"),
		suitesJson: text("suites_json").notNull().default("[]"),
		searchText: text("search_text").notNull().default(""),
		summaryDoc: text("summary_doc").notNull(),
		doc: text("doc").notNull(),
	},
	(t) => [
		uniqueIndex("benchmarks_project_slug").on(t.projectId, t.slug),
		index("benchmarks_slug").on(t.slug, t.recordedAt, t.id),
		index("benchmarks_project_recorded").on(t.projectId, t.recordedAt, t.id),
		index("benchmarks_recorded").on(t.recordedAt, t.id),
		index("benchmarks_session").on(t.sessionId, t.recordedAt),
		index("benchmarks_baseline")
			.on(t.baselineId)
			.where(sql`${t.baselineId} IS NOT NULL`),
		index("benchmarks_commit")
			.on(t.projectId, t.gitCommit)
			.where(sql`${t.gitCommit} != ''`),
		index("benchmarks_branch")
			.on(t.projectId, t.gitBranch, t.recordedAt, t.id)
			.where(sql`${t.gitBranch} != ''`),
		index("benchmarks_host")
			.on(t.projectId, t.envHost, t.recordedAt, t.id)
			.where(sql`${t.envHost} != ''`),
	],
);

// ---- Failure watches ---------------------------------------------------------

/** Jobs whose failed runs start a T3 Code thread: a scheduled command (schedule), or a project's CI workflow. */
export const failureWatches = sqliteTable("failure_watches", {
	name: text("name").primaryKey(),
	schedule: text("schedule").notNull().default(""),
	project: text("project").notNull(),
	workflow: text("workflow").notNull().default(""),
	doc: text("doc").notNull(),
});

/** Failed runs of watched jobs, each with the thread its host's daemon starts for it. */
export const threadLaunches = sqliteTable(
	"thread_launches",
	{
		id: integer("id").primaryKey({ autoIncrement: true }),
		watch: text("watch")
			.notNull()
			.references(() => failureWatches.name, { onDelete: "cascade" }),
		runId: text("run_id").notNull(),
		host: text("host").notNull(),
		state: integer("state").notNull(),
		claimedAt: integer("claimed_at"),
		doc: text("doc").notNull(),
	},
	(t) => [
		uniqueIndex("thread_launches_run").on(t.watch, t.runId),
		index("thread_launches_watch").on(t.watch, t.id),
		// ThreadLaunchState PENDING and STARTING.
		index("thread_launches_open")
			.on(t.host, t.state, t.id)
			.where(sql`${t.state} IN (1, 2)`),
	],
);

// A submitted review and its per-recipient routing decisions commit together.
// A null deadline means terminal. Keep receipts across restarts and reconnects.
export const d7Deliveries = sqliteTable(
	"d7_deliveries",
	{
		id: integer("id").primaryKey({ autoIncrement: true }),
		batchId: integer("batch_id").notNull(),
		thread: text("thread").notNull(),
		destination: text("destination").notNull().default(""),
		environment: text("environment").notNull(),
		link: text("link").notNull(),
		org: text("org").notNull(),
		message: text("message").notNull(),
		status: text("status").notNull(),
		receipt: text("receipt").notNull().default(""),
		reason: text("reason").notNull().default(""),
		attempts: integer("attempts").notNull().default(0),
		due: integer("due"),
	},
	(t) => [
		uniqueIndex("d7_batch_thread").on(t.batchId, t.thread),
		index("d7_due").on(t.due, t.id),
		index("d7_fifo")
			.on(t.thread, t.id)
			.where(sql`due IS NOT NULL`),
		index("d7_status").on(t.status, t.id),
	],
);

export const d7Bindings = sqliteTable("d7_bindings", {
	thread: text("thread").primaryKey(),
	link: text("link").notNull(),
	environment: text("environment").notNull(),
});

export const reviewSubmissions = sqliteTable("review_submissions", {
	key: text("key").primaryKey(),
	request: text("request").notNull(),
	response: text("response").notNull(),
});

// One immutable source event per candidate thread, including the legacy route
// decision. Reconnect snapshots consult this record even after an unlink.
export const d7Events = sqliteTable(
	"d7_events",
	{
		id: integer("id").primaryKey({ autoIncrement: true }),
		eventKey: text("event_key").notNull(),
		subject: text("subject").notNull(),
		thread: text("thread").notNull(),
		link: text("link").notNull(),
		org: text("org").notNull(),
		spec: text("spec").notNull(),
		status: text("status").notNull(),
		receipt: text("receipt").notNull().default(""),
		invalid: integer("invalid").notNull().default(0),
		attempts: integer("attempts").notNull().default(0),
		reason: text("reason").notNull().default(""),
		due: integer("due"),
	},
	(t) => [
		uniqueIndex("d7_event_target").on(t.eventKey, t.thread),
		index("d7_event_due").on(t.due, t.id),
		index("d7_event_subject")
			.on(t.subject, t.thread)
			.where(sql`due IS NOT NULL`),
		index("d7_event_fifo")
			.on(t.thread, t.id)
			.where(sql`due IS NOT NULL AND receipt = ''`),
		index("d7_event_state").on(t.link, t.status, t.id),
	],
);

export const falsimRootfsSnapshots = sqliteTable(
	"falsim_rootfs_snapshots",
	{
		id: text("id").primaryKey(),
		project: text("project").notNull(),
		name: text("name").notNull(),
		tenant: text("tenant").notNull().default("0"),
		cell: text("cell").notNull(),
		version: text("version").notNull(),
		sizeBytes: integer("size_bytes").notNull().default(0),
		sizeMib: integer("size_mib").notNull().default(512),
		imageFormat: text("image_format").notNull().default("ext4"),
		rootHash: text("root_hash").notNull().default(""),
		manifestSha256: text("manifest_sha256").notNull().default(""),
		manifestJson: text("manifest_json").notNull().default("[]"),
		baseSnapshotId: text("base_snapshot_id").notNull().default(""),
		fileCount: integer("file_count").notNull().default(0),
		createdAt: integer("created_at").notNull(),
		createdBy: text("created_by").notNull().default(""),
		deletedAt: integer("deleted_at"),
	},
	(t) => [
		index("falsim_rootfs_proj_name").on(t.project, t.name, t.createdAt),
		index("falsim_rootfs_created").on(t.createdAt),
		index("falsim_rootfs_deleted").on(t.deletedAt),
	],
);

export const falsimRuns = sqliteTable(
	"falsim_runs",
	{
		id: text("id").primaryKey(),
		project: text("project").notNull().default(""),
		sessionId: text("session_id").notNull().default(""),
		kind: text("kind").notNull().default("explore"),
		state: text("state").notNull().default("queued"),
		specJson: text("spec_json").notNull(),
		optionsJson: text("options_json").notNull().default("{}"),
		knownProbesJson: text("known_probes_json").notNull().default("[]"),
		overrideJson: text("override_json").notNull().default(""),
		shardsRequested: integer("shards_requested").notNull().default(1),
		arch: text("arch").notNull().default("amd64"),
		requestedNode: text("requested_node").notNull().default(""),
		memBytes: integer("mem_bytes").notNull().default(0),
		wantReportHtml: integer("want_report_html").notNull().default(0),
		wantRepro: integer("want_repro").notNull().default(0),
		progressJson: text("progress_json").notNull().default(""),
		summaryJson: text("summary_json").notNull().default(""),
		artifactsJson: text("artifacts_json").notNull().default("[]"),
		error: text("error").notNull().default(""),
		createdAt: integer("created_at").notNull(),
		startedAt: integer("started_at"),
		finishedAt: integer("finished_at"),
		createdBy: text("created_by").notNull().default(""),
	},
	(t) => [
		index("falsim_runs_project").on(t.project, t.createdAt),
		index("falsim_runs_state").on(t.state, t.createdAt),
	],
);

export const falsimRunShards = sqliteTable(
	"falsim_run_shards",
	{
		runId: text("run_id")
			.notNull()
			.references(() => falsimRuns.id, { onDelete: "cascade" }),
		shardIndex: integer("shard_index").notNull(),
		shardCount: integer("shard_count").notNull(),
		nodeId: text("node_id").notNull(),
		hostname: text("hostname").notNull(),
		state: text("state").notNull().default("queued"),
		progressJson: text("progress_json").notNull().default(""),
		summaryJson: text("summary_json").notNull().default(""),
		artifactsJson: text("artifacts_json").notNull().default("[]"),
		error: text("error").notNull().default(""),
		startedAt: integer("started_at"),
		finishedAt: integer("finished_at"),
	},
	(t) => [
		primaryKey({ columns: [t.runId, t.shardIndex] }),
		index("falsim_shards_node").on(t.nodeId, t.state),
	],
);
