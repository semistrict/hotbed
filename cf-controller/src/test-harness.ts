// The /__test/* control plane: endpoints the local test harnesses
// (cmd/hotbed's cfharness, internal/cfbundle, cmd/dev-cockpit) drive the
// controller with. ControllerDO serves them only when TEST_HARNESS is "1".
import {
	create,
	fromJson,
	toJson,
	type DescMessage,
	type JsonValue,
	type MessageShape,
} from "@bufbuild/protobuf";
import type { BuildDistributor, TestBuildConfig } from "./builds.ts";
import type { ControllerContext } from "./context.ts";
import {
	ActorKind,
	AnswerSchema,
	AskedFromSchema,
	BaseSchema,
	CommandProfileSchema,
	CommandSchema,
	DaemonLogLevel,
	FinishedCommandSchema,
	MemoryContentSchema,
	MemoryProvenanceSchema,
	MemorySchema,
	MemoryScope,
	PersistentAgentMessageSchema,
	PersistentAgentSchema,
	PersistentAgentState,
	PromptSchema,
	QuestionSchema,
	ReviewSchema,
	ReviewState,
	RunOutcome,
	ScheduledRunSchema,
	SessionEventSchema,
	SessionSchema,
	StampSchema,
	WorkspaceSchema,
	type Memory,
	type PersistentAgent,
	type PersistentAgentMessage,
	type Question,
	type Review,
} from "./gen/hotbed/v1/hotbed_pb.ts";
import { canonicalRemote } from "./gitops.ts";
import { projectRepo } from "./services/project-items.ts";
import type { QuestionBridgeHub } from "./question-bridge.ts";
import type { BoardServiceBundle } from "./services/board.ts";
import type { CloudServiceBundle } from "./services/cloud.ts";
import type { ScheduleRunner } from "./services/schedules.ts";
import type { ControllerStore } from "./store/index.ts";
import type { WorkerTunnel } from "./tunnel.ts";
import { WorkerTunnelClient } from "./worker-tunnel-do.ts";

/** What /__test/* changed, which ControllerDO keeps across restarts of its runtime. */
export class TestOverrides {
	/** Added to the wall clock: ControllerContext.now. */
	nowOffsetMs = 0;
	/** Caps placement's capacity waits (ControllerContext.placementWaitCapMs). */
	placementWaitCapMs?: number;
	/** How long a call waits for a disconnected worker (WorkerTunnel.reconnectWaitMs). */
	reconnectWaitMs?: number;
	allowLocalRepos?: boolean;
	buildConfig?: TestBuildConfig;
	/**
	 * Leaves maintenance (reaping idle sessions, ticking schedules and the
	 * board, settling runs) to /__test/reap-idle and the tick endpoints, so
	 * a test that moves the clock never races the real-time DO alarm.
	 */
	maintenancePaused = false;
	/** Where cloud nodes' Vultr calls go: a test's fake Vultr. */
	vultrApiBase?: string;
	/** Where AWS calls go: a test's fake AWS, each service and region at BASE/SERVICE/REGION/. */
	awsApiBase?: string;
}

/**
 * The tunnel of a runtime that restart() can kill: a call it was waiting for,
 * or makes later, then never returns, so its code goes no further, as when the
 * real controller stops. Without this the old runtime would live on beside the
 * new one, writing to the same store.
 */
export class MortalTunnelClient extends WorkerTunnelClient {
	private dead = false;
	private resolveKilled!: () => void;
	/** Resolves once kill() ends this runtime so in-flight HTTP RPCs fail as a DO reset instead of hanging workerd into a bare 500. */
	readonly killed = new Promise<void>((resolve) => {
		this.resolveKilled = resolve;
	});

	kill(): void {
		if (this.dead) return;
		this.dead = true;
		this.resolveKilled();
	}

	override async callUnary<Req extends DescMessage, Res extends DescMessage>(
		nodeId: string,
		host: string,
		procedure: string,
		reqSchema: Req,
		reqMsg: MessageShape<Req>,
		resSchema: Res,
		timeoutMs?: number,
		signal?: AbortSignal,
	): Promise<MessageShape<Res>> {
		const never = () => new Promise<never>(() => {});
		if (this.dead) return never();
		try {
			const res = await super.callUnary(
				nodeId,
				host,
				procedure,
				reqSchema,
				reqMsg,
				resSchema,
				timeoutMs,
				signal,
			);
			return this.dead ? await never() : res;
		} catch (err) {
			if (this.dead) return never();
			throw err;
		}
	}
}

/** ControllerDO's parts as of now: restart() replaces the runtime ones. */
export interface TestHarnessHost {
	readonly overrides: TestOverrides;
	readonly store: ControllerStore;
	readonly tunnel: WorkerTunnel;
	readonly questionBridge: QuestionBridgeHub;
	runtime(): {
		ctrl: ControllerContext;
		builds: BuildDistributor;
		scheduleRunner: ScheduleRunner;
		boardSvc: BoardServiceBundle;
		cloudSvc: CloudServiceBundle;
	};
	restart(): void;
}

async function body<T>(request: Request): Promise<T> {
	return (await request.json().catch(() => ({}))) as T;
}

export async function handleTestHarness(
	host: TestHarnessHost,
	request: Request,
	url: URL,
): Promise<Response> {
	const sub = url.pathname.slice("/__test/".length);
	const post = request.method === "POST";
	const { overrides: o, store } = host;
	if (sub === "clock" && post) {
		const b = await body<{ offsetMs?: number; advanceMs?: number; setNowMs?: number }>(request);
		if (typeof b.offsetMs === "number") o.nowOffsetMs = b.offsetMs;
		else if (typeof b.advanceMs === "number") o.nowOffsetMs += b.advanceMs;
		else if (typeof b.setNowMs === "number") o.nowOffsetMs = b.setNowMs - Date.now();
		return Response.json({ nowMs: host.runtime().ctrl.now(), offsetMs: o.nowOffsetMs });
	}
	if (sub === "config" && post) {
		return Response.json(await configure(host, await body<ConfigBody>(request)));
	}
	if (sub === "reap-idle" && post) {
		await host.runtime().ctrl.reapIdle();
		return Response.json({ ok: true });
	}
	if (sub === "tick-schedules" && post) {
		const rt = host.runtime();
		await rt.scheduleRunner.tickSchedules();
		await rt.ctrl.settleRuns();
		return Response.json({ ok: true });
	}
	if (sub === "tick-board" && post) {
		host.runtime().boardSvc.tickBoard();
		return Response.json({ ok: true });
	}
	if (sub === "tick-cloud" && post) {
		await host.runtime().cloudSvc.reconcile();
		return Response.json({ ok: true });
	}
	if (sub === "restart" && post) {
		host.restart();
		return Response.json({ ok: true, clusterId: host.runtime().ctrl.clusterId });
	}
	if (sub === "daemon-log" && post) {
		const b = await body<{
			level?: string;
			msg?: string;
			attrs?: Record<string, unknown>;
			at?: number;
		}>(request);
		const lvl =
			(b.level ?? "").toLowerCase() === "error" ? DaemonLogLevel.ERROR : DaemonLogLevel.WARN;
		store.daemonLogs.log(lvl, b.msg ?? "", b.attrs, b.at ?? host.runtime().ctrl.now());
		return Response.json({ ok: true });
	}
	if (sub === "seed" && post) {
		const res = seed(host, await body<SeedBody>(request));
		return Response.json(res);
	}
	if (sub === "inspect" && request.method === "GET") {
		return inspect(host, url.searchParams.get("kind") ?? "", url.searchParams.get("id") ?? "");
	}
	return new Response("Not Found", { status: 404 });
}

interface ConfigBody {
	/** Caps placement's capacity waits (ControllerContext.placementWaitCapMs). */
	wakeWaitMs?: number;
	/** How long a call waits for a disconnected worker (WorkerTunnelHub.reconnectWaitMs). */
	reconnectWaitMs?: number;
	allowLocalRepos?: boolean;
	/** Where cloud nodes' Vultr calls go (TestOverrides.vultrApiBase). */
	vultrApiBase?: string;
	/** Where AWS calls go (TestOverrides.awsApiBase). */
	awsApiBase?: string;
	/** false pauses the DO alarm's maintenance (TestOverrides.maintenancePaused). */
	maintenanceAlarm?: boolean;
	updatesRepo?: string;
	updatesApiBase?: string;
	updatesDownloadBase?: string;
	updatesToken?: string;
	controllerBuild?: number;
	controllerCommit?: string;
	controllerSha256Sums?: string;
	mockBuild?: TestBuildConfig["mockBuild"];
	clearBuild?: boolean;
}

const BUILD_KEYS = [
	"updatesRepo",
	"updatesApiBase",
	"updatesDownloadBase",
	"updatesToken",
	"controllerBuild",
	"controllerCommit",
	"controllerSha256Sums",
	"mockBuild",
] as const;

async function configure(host: TestHarnessHost, b: ConfigBody) {
	const o = host.overrides;
	if (typeof b.wakeWaitMs === "number") {
		o.placementWaitCapMs = b.wakeWaitMs;
		host.runtime().ctrl.placementWaitCapMs = b.wakeWaitMs;
	}
	if (typeof b.reconnectWaitMs === "number") {
		o.reconnectWaitMs = b.reconnectWaitMs;
		host.tunnel.reconnectWaitMs = b.reconnectWaitMs;
	}
	if (typeof b.vultrApiBase === "string") {
		o.vultrApiBase = b.vultrApiBase;
		host.restart();
	}
	if (typeof b.awsApiBase === "string") {
		o.awsApiBase = b.awsApiBase;
		host.restart();
	}
	if (typeof b.maintenanceAlarm === "boolean") {
		o.maintenancePaused = !b.maintenanceAlarm;
	}
	if (typeof b.allowLocalRepos === "boolean") {
		o.allowLocalRepos = b.allowLocalRepos;
		host.restart();
	}
	const changed: Partial<TestBuildConfig> = {};
	for (const k of BUILD_KEYS) {
		if (b[k] !== undefined) Object.assign(changed, { [k]: b[k] });
	}
	if (Object.keys(changed).length > 0 || b.clearBuild) {
		o.buildConfig = {
			...o.buildConfig,
			...changed,
			...(b.clearBuild ? { clearBuild: true, mockBuild: undefined } : {}),
		};
		host.runtime().builds.setTestConfig(o.buildConfig);
	}
	return { ok: true, clusterId: host.runtime().ctrl.clusterId };
}

interface SeedBody {
	project?: { name: string; remotes?: string[]; at?: number; reason?: string };
	session?: { id: string; agent: string; project: string; t3codeThreadId?: string; at?: number };
	workspace?: { id: string; sessionId: string; nodeId: string; agent: string; at?: number };
	run?: {
		schedule: string;
		sessionId: string;
		slotAt?: number;
		startedAt?: number;
		outcome?: number;
	};
	questions?: {
		sessionId: string;
		project?: string;
		repo?: string;
		host?: string;
		t3codeThreadId?: string;
		noAnswerWake?: boolean;
		answered?: boolean;
		askedFrom?: JsonValue;
		prompts: JsonValue[];
	};
	agent?: {
		slug: string;
		name: string;
		description: string;
		avatarSeed?: string;
		project?: string;
		t3codeThreadId?: string;
		t3codeThreadUrl?: string;
		sessionId?: string;
		archived?: boolean;
		reason?: string;
		at?: number;
	};
	agentMessage?: {
		agentId: number;
		targetT3codeThreadId?: string;
		senderSession?: string;
		senderT3codeThreadId?: string;
		senderLogin?: string;
		senderProject?: string;
		body: string;
		at?: number;
	};
	agentMemory?: {
		agentId: number;
		slug: string;
		title?: string;
		summary: string;
		body: string;
		rationale?: string;
		sessionId?: string;
		t3codeThreadId?: string;
		at?: number;
	};
	review?: {
		sessionId: string;
		project?: string;
		model?: string;
		subagent?: string;
		t3codeThreadId?: string;
		repo?: string;
		title?: string;
		instructions?: string;
		base?: string;
		head?: string;
		branch?: string;
		snapshotOf?: string;
		host?: string;
		at?: number;
	};
}

function seed(
	host: TestHarnessHost,
	b: SeedBody,
): {
	ok: true;
	questions?: JsonValue[];
	agent?: JsonValue;
	agentMessage?: JsonValue;
	agentMemory?: JsonValue;
	review?: JsonValue;
} {
	const { store } = host;
	const now = host.runtime().ctrl.now();
	if (b.project) {
		store.projects.add(
			b.project.name,
			b.project.remotes ?? [],
			create(StampSchema, { at: BigInt(b.project.at ?? now), reason: b.project.reason ?? "" }),
		);
	}
	if (b.session) {
		store.sessions.start(
			b.session.id,
			b.session.agent,
			b.session.project,
			{ id: b.session.t3codeThreadId ?? "", url: "" },
			b.session.at ?? now,
		);
	}
	if (b.workspace) {
		store.workspaces.addLive(
			b.workspace.id,
			b.workspace.sessionId,
			b.workspace.nodeId,
			b.workspace.agent,
			b.workspace.at ?? now,
		);
	}
	if (b.run) {
		store.schedules.addRun(
			create(ScheduledRunSchema, {
				schedule: b.run.schedule,
				sessionId: b.run.sessionId,
				slotAt: b.run.slotAt !== undefined ? BigInt(b.run.slotAt) : undefined,
				startedAt: BigInt(b.run.startedAt ?? now),
				outcome: (b.run.outcome ?? RunOutcome.RUNNING) as RunOutcome,
			}),
		);
	}
	let seededQuestions: Question[] | undefined;
	if (b.questions) {
		const q = b.questions;
		const sess = store.sessions.tryGet(q.sessionId);
		const projectName = q.project || sess?.project || "";
		const project = store.projects.get(projectName);
		const t3Thread = q.t3codeThreadId ?? "";
		if (t3Thread && sess && !sess.t3codeThreadId) {
			store.sessions.adoptT3CodeThread(sess.id, { id: t3Thread, url: "" });
		}
		const effectiveT3 = t3Thread || sess?.t3codeThreadId || "";
		const askedFrom = q.askedFrom ? fromJson(AskedFromSchema, q.askedFrom) : undefined;
		const repo = projectRepo(project, q.repo ?? "", askedFrom?.remote ?? "");
		const prompts = q.prompts.map((p) => fromJson(PromptSchema, p));
		const decided = q.answered
			? prompts.map((p) =>
					create(AnswerSchema, {
						picked: p.options.filter((o) => o.implemented).map((o) => o.label),
					}),
				)
			: null;
		const by = create(StampSchema, {
			at: BigInt(now),
			session: q.sessionId,
			host: q.host ?? "laptop",
			actorKind: ActorKind.AGENT,
			t3codeThreadId: effectiveT3,
		});
		seededQuestions = store.questions.add(
			project.name,
			repo,
			prompts,
			decided,
			by,
			askedFrom,
			effectiveT3,
			q.noAnswerWake ?? false,
		);
	}
	let seededAgent: PersistentAgent | undefined;
	if (b.agent) {
		const a = b.agent;
		const by = create(StampSchema, {
			at: BigInt(a.at ?? now),
			session: a.sessionId ?? "",
			host: "laptop",
			actorKind: ActorKind.AGENT,
			t3codeThreadId: a.t3codeThreadId ?? "",
			reason: a.reason ?? "",
		});
		seededAgent = store.agents.create({
			slug: a.slug,
			name: a.name,
			description: a.description,
			avatarSeed: a.avatarSeed ?? "",
			project: a.project ?? "",
			t3codeThreadId: a.t3codeThreadId ?? "",
			t3codeThreadUrl: a.t3codeThreadUrl ?? "",
			sessionId: a.sessionId ?? "",
			by,
		});
		if (a.archived) {
			seededAgent = store.agents.change(seededAgent.id, "archived", by, (item) => {
				item.state = PersistentAgentState.ARCHIVED;
				item.archived = by;
			});
		}
	}
	let seededAgentMessage: PersistentAgentMessage | undefined;
	if (b.agentMessage) {
		const m = b.agentMessage;
		const target = store.agents.get(m.agentId);
		seededAgentMessage = store.agents.addMessage({
			agentId: target.id,
			targetT3codeThreadId: m.targetT3codeThreadId ?? target.t3codeThreadId,
			senderSession: m.senderSession ?? "",
			senderT3codeThreadId: m.senderT3codeThreadId ?? "",
			senderLogin: m.senderLogin ?? "",
			senderProject: m.senderProject ?? "",
			body: m.body,
			createdAt: BigInt(m.at ?? now),
		});
	}
	let seededAgentMemory: Memory | undefined;
	if (b.agentMemory) {
		const mem = b.agentMemory;
		const target = store.agents.get(mem.agentId);
		const by = create(StampSchema, {
			at: BigInt(mem.at ?? now),
			session: mem.sessionId ?? "",
			host: "laptop",
			actorKind: ActorKind.AGENT,
			t3codeThreadId: mem.t3codeThreadId ?? target.t3codeThreadId,
			reason: mem.rationale ?? "",
		});
		seededAgentMemory = store.memories.propose({
			scope: MemoryScope.AGENT,
			project: "",
			repo: "",
			agentId: target.id,
			agentSlug: target.slug,
			content: create(MemoryContentSchema, {
				slug: mem.slug,
				title: mem.title ?? "",
				summary: mem.summary,
				body: mem.body,
			}),
			provenance: create(MemoryProvenanceSchema, {
				t3codeThreadId: mem.t3codeThreadId ?? target.t3codeThreadId,
				rationale: mem.rationale ?? "",
			}),
			supersedesIds: [],
			by,
		});
	}
	let seededReview: Review | undefined;
	if (b.review) {
		const rev = b.review;
		const sess = store.sessions.tryGet(rev.sessionId);
		const projectName = rev.project || sess?.project || "";
		const project = store.projects.get(projectName);
		const model = (rev.model ?? "").trim() || sess?.model || "gemini-4-neon";
		const effectiveT3 = (rev.t3codeThreadId ?? "").trim() || sess?.t3codeThreadId || "";
		const by = create(StampSchema, {
			at: BigInt(rev.at ?? now),
			session: rev.sessionId,
			host: rev.host ?? "laptop",
			actorKind: ActorKind.AGENT,
			model,
			subagent: (rev.subagent ?? "").trim(),
			t3codeThreadId: effectiveT3,
		});
		const head = rev.head ?? "";
		const branch = rev.branch ?? "";
		const title = (rev.title ?? "").trim() || `${branch || "detached"} at ${head.slice(0, 8)}`;
		seededReview = store.reviews.add(
			project.name,
			create(ReviewSchema, {
				repo: canonicalRemote(rev.repo ?? ""),
				title,
				instructions: rev.instructions ?? "",
				base: rev.base ?? "",
				head,
				branch,
				snapshotOf: rev.snapshotOf ?? "",
				state: ReviewState.REQUESTED,
				requested: by,
				implementer: by,
				implementerModel: model,
			}),
		);
	}
	return {
		ok: true,
		...(seededQuestions
			? { questions: seededQuestions.map((item) => toJson(QuestionSchema, item)) }
			: {}),
		...(seededAgent ? { agent: toJson(PersistentAgentSchema, seededAgent) } : {}),
		...(seededAgentMessage
			? { agentMessage: toJson(PersistentAgentMessageSchema, seededAgentMessage) }
			: {}),
		...(seededAgentMemory ? { agentMemory: toJson(MemorySchema, seededAgentMemory) } : {}),
		...(seededReview ? { review: toJson(ReviewSchema, seededReview) } : {}),
	};
}

async function inspect(host: TestHarnessHost, kind: string, id: string): Promise<Response> {
	const { store } = host;
	switch (kind) {
		case "connectedWorkers":
			return Response.json({ nodeIds: [...host.tunnel.connectedNodeIds()] });
		case "connectedQuestionBridges":
			return Response.json({ count: host.questionBridge.connectedCount() });
		case "session": {
			const s = store.sessions.tryGet(id);
			return Response.json({ found: Boolean(s), data: s ? toJson(SessionSchema, s) : null });
		}
		case "sessionEvents": {
			const evs = store.sessions.eventsAfter(id, 0n);
			return Response.json({ data: evs.map((e) => toJson(SessionEventSchema, e)) });
		}
		case "nodeView": {
			const cp = store.nodeState.checkpoint(id);
			return Response.json({
				seq: Number(cp.seq),
				bases: cp.bases.map((b) => toJson(BaseSchema, b)),
				workspaces: cp.workspaces.map((w) => toJson(WorkspaceSchema, w)),
				commands: cp.commands.map((c) => toJson(CommandSchema, c)),
			});
		}
		case "finished": {
			const f = store.commands.finished(id);
			return Response.json({
				found: Boolean(f),
				data: f ? toJson(FinishedCommandSchema, f) : null,
			});
		}
		case "history": {
			const hist = store.commands.historySince(0);
			return Response.json({ data: hist.map((h) => toJson(FinishedCommandSchema, h)) });
		}
		case "commandProfile": {
			const p = await host.runtime().ctrl.commands.getProfile(id);
			return Response.json({ found: Boolean(p), data: p ? toJson(CommandProfileSchema, p) : null });
		}
		case "baseByCommand": {
			const b = store.commands.baseBuiltBy(id);
			return Response.json({
				found: Boolean(b),
				nodeId: b?.nodeId ?? "",
				base: b ? toJson(BaseSchema, b.base) : null,
			});
		}
		case "command": {
			try {
				const route = store.commands.lookup(id);
				return Response.json({ found: true, session: route.session, node: route.node });
			} catch {
				return Response.json({ found: false });
			}
		}
		default:
			return Response.json({ error: `unknown inspect kind ${kind}` }, { status: 400 });
	}
}
