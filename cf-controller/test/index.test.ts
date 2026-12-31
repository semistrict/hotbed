import { env, runDurableObjectAlarm, runInDurableObject, SELF } from "cloudflare:test";
import {
	clone,
	create,
	fromBinary,
	toBinary,
	type DescMessage,
	type MessageInitShape,
	type MessageShape,
} from "@bufbuild/protobuf";
import { Code, createClient, type Interceptor } from "@connectrpc/connect";
import { createFetchClient } from "@connectrpc/connect/protocol";
import { createTransport } from "@connectrpc/connect/protocol-connect";
import { describe, expect, it, vi } from "vite-plus/test";
import { sessionStartReminder } from "../src/reminders.ts";
import { canonicalRemote } from "../src/gitops.ts";
import type { ControllerStore } from "../src/store/index.ts";
import {
	ActorKind,
	AdmissionSchema,
	AdmissionSignalSchema,
	AppliedStepSchema,
	BaseChangeSchema,
	BaseSchema,
	BaseState,
	BoardService,
	BoardTaskState,
	CallClient,
	CallOutcome,
	CheckpointSchema,
	CIService,
	CladefsCellSchema,
	CloudflareAuthService,
	ClusterService,
	CommandChangeSchema,
	CommandEventSchema,
	CommandInterventionSchema,
	CommandLimitsSchema,
	CommandLogSchema,
	CommandSchema,
	CommandState,
	CommandUsageSchema,
	CostPartSchema,
	CreateWorkspaceRequestSchema,
	DownloadFilesRequestSchema,
	EventSchema,
	FalsimRootfsEntrySchema,
	FalsimService,
	FileArchiveChunkSchema,
	FindingDecision,
	FindingSeverity,
	FindingVerdict,
	FinishedCommandSchema,
	FreshenPhaseSchema,
	FreshenState,
	GetWorkspaceRequestSchema,
	GitAuthService,
	HeartbeatRequestSchema,
	InterventionKind,
	ListFilesResponseSchema,
	ManagedArtifactSchema,
	MemoryBriefingSchema,
	MemoryContentSchema,
	MemoryScope,
	MemoryService,
	SkillScope,
	SkillService,
	MemoryState,
	NodeSystemUpgradeSchema,
	NodeUsageSchema,
	PlacementCandidateSchema,
	PlacementDecisionSchema,
	PlacementSchema,
	ProjectStepsSchema,
	PromptSchema,
	PushEventsRequestSchema,
	QuestionService,
	QuestionState,
	QuickResponse,
	ReleaseWorkspaceResponseSchema,
	RepoSchema,
	ResourcesSchema,
	ReviewSchema,
	ReviewService,
	ReviewState,
	ReviewUpdate_What,
	ReviewVerdict,
	RunCommandRequestSchema,
	ScheduledCommandSchema,
	ScheduleService,
	SessionService,
	SharedBaseSchema,
	StampSchema,
	StepSchema,
	StepState,
	TraceCommandChunkSchema,
	OrgControllerConfigSchema,
	WorkerConfigSchema,
	WorkerFalsimShardStatusSchema,
	WorkerFreshenConfigSchema,
	WorkerSystemConfigSchema,
	InstallSandboxImageRequestSchema,
	InstallSandboxImageResponseSchema,
	WorkerUpgradeSystemRequestSchema,
	WorkerVMConfigSchema,
	WorkspaceSchema,
	WorkspaceService,
	WorkspaceState,
} from "../src/gen/hotbed/v1/hotbed_pb.ts";
import type { TunnelDownMessage, TunnelUpMessage } from "../src/tunnel.ts";
import { ErrorCode, HotbedError } from "../src/errors.ts";

const OWNER_TOKEN = "test-owner-secret";
const JOIN_TOKEN = "test-join-secret";

function encodeBase64(bytes: Uint8Array): string {
	let bin = "";
	for (let i = 0; i < bytes.length; i++) bin += String.fromCharCode(bytes[i]);
	return btoa(bin);
}

function decodeBase64(b64: string): Uint8Array {
	if (!b64) return new Uint8Array(0);
	const bin = atob(b64);
	const out = new Uint8Array(bin.length);
	for (let i = 0; i < bin.length; i++) out[i] = bin.charCodeAt(i);
	return out;
}

function makeTransport(token?: string, extraHeaders?: Record<string, string>) {
	const authInterceptor: Interceptor = (next) => async (req) => {
		if (token) req.header.set("Authorization", `Bearer ${token}`);
		for (const [k, v] of Object.entries(extraHeaders ?? {})) {
			req.header.set(k, v);
		}
		return next(req);
	};
	return createTransport({
		httpClient: createFetchClient((input, init) => SELF.fetch(input, init)),
		baseUrl: "https://controller.test",
		useBinaryFormat: true,
		interceptors: [authInterceptor],
		sendCompression: null,
		acceptCompression: [],
		compressMinBytes: 0,
		readMaxBytes: 0xffffffff,
		writeMaxBytes: 0xffffffff,
	});
}

function ownerClients(extraHeaders?: Record<string, string>) {
	const transport = makeTransport(OWNER_TOKEN, { "X-Hotbed-Host": "macbook", ...extraHeaders });
	return {
		cluster: createClient(ClusterService, transport),
		sessions: createClient(SessionService, transport),
		workspaces: createClient(WorkspaceService, transport),
		questions: createClient(QuestionService, transport),
		memories: createClient(MemoryService, transport),
		skills: createClient(SkillService, transport),
		reviews: createClient(ReviewService, transport),
		board: createClient(BoardService, transport),
		schedules: createClient(ScheduleService, transport),
		gitauth: createClient(GitAuthService, transport),
		ci: createClient(CIService, transport),
	};
}

async function seedQuestions(opts: {
	sessionId: string;
	questions: MessageInitShape<typeof PromptSchema>[];
	noAnswerWake?: boolean;
}) {
	const prompts = opts.questions.map((p) => create(PromptSchema, p));
	return await runInDurableObject(env.CONTROLLER.getByName("default"), (instance) => {
		const host = instance as unknown as {
			store: ControllerStore;
			ctrl: { now(): number };
		};
		const sess = host.store.sessions.get(opts.sessionId);
		const by = create(StampSchema, {
			at: BigInt(host.ctrl.now()),
			session: sess.id,
			host: "macbook",
			actorKind: ActorKind.AGENT,
			t3codeThreadId: sess.t3codeThreadId,
		});
		const qs = host.store.questions.add(
			sess.project,
			"",
			prompts,
			null,
			by,
			undefined,
			sess.t3codeThreadId,
			opts.noAnswerWake ?? false,
		);
		return qs.map((q) => ({ id: q.id, project: q.project, t3codeThreadId: q.t3codeThreadId }));
	});
}

async function seedReview(opts: {
	sessionId: string;
	model?: string;
	title?: string;
	instructions?: string;
	repo?: string;
	base?: string;
	head?: string;
	branch?: string;
	t3codeThreadId?: string;
}) {
	return await runInDurableObject(env.CONTROLLER.getByName("default"), (instance) => {
		const host = instance as unknown as {
			store: ControllerStore;
			ctrl: { now(): number };
		};
		const sess = host.store.sessions.get(opts.sessionId);
		const model = (opts.model ?? "").trim() || sess.model || "gemini-4-neon";
		const t3codeThreadId = (opts.t3codeThreadId ?? "").trim() || sess.t3codeThreadId;
		const by = create(StampSchema, {
			at: BigInt(host.ctrl.now()),
			session: sess.id,
			host: "macbook",
			actorKind: ActorKind.AGENT,
			model,
			t3codeThreadId,
		});
		const head = opts.head ?? "";
		const branch = opts.branch ?? "";
		const title = (opts.title ?? "").trim() || `${branch || "detached"} at ${head.slice(0, 8)}`;
		const created = host.store.reviews.add(
			sess.project,
			create(ReviewSchema, {
				repo: canonicalRemote(opts.repo ?? ""),
				title,
				instructions: opts.instructions ?? "",
				base: opts.base ?? "",
				head,
				branch,
				state: ReviewState.REQUESTED,
				requested: by,
				implementer: by,
				implementerModel: model,
			}),
		);
		return {
			id: created.id,
			state: created.state,
			implementerModel: created.implementerModel,
			implementer: created.implementer ? { model: created.implementer.model } : undefined,
		};
	});
}

function workerClients(token: string, nodeId: string, hostname: string) {
	const transport = makeTransport(token, {
		"X-Hotbed-Node-Id": nodeId,
		"X-Hotbed-Host": hostname,
	});
	return {
		cluster: createClient(ClusterService, transport),
		workspaces: createClient(WorkspaceService, transport),
		falsim: createClient(FalsimService, transport),
		cfauth: createClient(CloudflareAuthService, transport),
	};
}

async function openMockWorkerTunnel(
	token: string,
	nodeId: string,
	hostname: string,
	handlers: {
		unary?: Record<string, (reqBytes: Uint8Array) => Uint8Array>;
		stream?: Record<string, (reqBytes: Uint8Array) => Uint8Array[]>;
		/**
		 * Streams sent as a worker does under the call's window: no more
		 * unacknowledged bytes than it, the rest as rpc_acks come.
		 */
		windowed?: Record<string, (reqBytes: Uint8Array) => Uint8Array[]>;
		/** Procedures answered as a worker built before them does. */
		unknown?: string[];
	},
): Promise<{
	ws: WebSocket;
	calls: string[];
	windows: number[];
	acks: number[];
	close: () => void;
}> {
	const res = await SELF.fetch("https://controller.test/ws/worker", {
		headers: {
			Upgrade: "websocket",
			Authorization: `Bearer ${token}`,
			"X-Hotbed-Node-Id": nodeId,
			"X-Hotbed-Host": hostname,
		},
	});
	expect(res.status).toBe(101);
	const ws = res.webSocket!;
	expect(ws).toBeTruthy();
	ws.accept();

	const calls: string[] = [];
	const windows: number[] = [];
	const acks: number[] = [];
	// Windowed streams under way, by ID: send what fits.
	const windowed = new Map<string, { left: Uint8Array[]; unacked: number; window: number }>();
	const pump = (id: string) => {
		const st = windowed.get(id)!;
		while (
			st.left.length > 0 &&
			(st.unacked === 0 || st.unacked + st.left[0].byteLength <= st.window)
		) {
			const chunk = st.left.shift()!;
			st.unacked += chunk.byteLength;
			ws.send(
				JSON.stringify({
					type: "rpc_msg",
					id,
					body: encodeBase64(chunk),
				} satisfies TunnelUpMessage),
			);
		}
		if (st.left.length === 0) {
			windowed.delete(id);
			ws.send(JSON.stringify({ type: "rpc_end", id } satisfies TunnelUpMessage));
		}
	};
	ws.addEventListener("message", (ev) => {
		const raw = typeof ev.data === "string" ? ev.data : new TextDecoder().decode(ev.data);
		if (raw === "pong") return;
		const msg = JSON.parse(raw) as TunnelDownMessage;
		if (msg.type === "rpc_ack") {
			acks.push(msg.bytes);
			const st = windowed.get(msg.id);
			if (st) {
				st.unacked = Math.max(0, st.unacked - msg.bytes);
				pump(msg.id);
			}
			return;
		}
		if (msg.type !== "rpc_req") return;
		calls.push(msg.procedure);
		const reqBytes = decodeBase64(msg.body);
		if (handlers.unknown?.includes(msg.procedure)) {
			ws.send(
				JSON.stringify(
					msg.stream
						? {
								type: "rpc_err",
								id: msg.id,
								code: "INTERNAL",
								message: "HTTP Version Not Supported",
							}
						: {
								type: "rpc_err",
								id: msg.id,
								code: "PLATFORM_NOT_SUPPORTED",
								message: `procedure "${msg.procedure}" not registered`,
							},
				),
			);
			return;
		}
		const win = handlers.windowed?.[msg.procedure];
		if (msg.stream && win) {
			windows.push(msg.window ?? 0);
			windowed.set(msg.id, { left: win(reqBytes), unacked: 0, window: msg.window ?? 0 });
			pump(msg.id);
			return;
		}
		try {
			if (msg.stream) {
				const fn = handlers.stream?.[msg.procedure];
				if (!fn) {
					ws.send(
						JSON.stringify({
							type: "rpc_err",
							id: msg.id,
							code: "NOT_FOUND",
							message: `unhandled stream ${msg.procedure}`,
						} satisfies TunnelUpMessage),
					);
					return;
				}
				for (const chunk of fn(reqBytes)) {
					ws.send(
						JSON.stringify({
							type: "rpc_msg",
							id: msg.id,
							body: encodeBase64(chunk),
						} satisfies TunnelUpMessage),
					);
				}
				ws.send(JSON.stringify({ type: "rpc_end", id: msg.id } satisfies TunnelUpMessage));
			} else {
				const fn = handlers.unary?.[msg.procedure];
				if (!fn) {
					ws.send(
						JSON.stringify({
							type: "rpc_err",
							id: msg.id,
							code: "NOT_FOUND",
							message: `unhandled unary ${msg.procedure}`,
						} satisfies TunnelUpMessage),
					);
					return;
				}
				const respBytes = fn(reqBytes);
				ws.send(
					JSON.stringify({
						type: "rpc_msg",
						id: msg.id,
						body: encodeBase64(respBytes),
					} satisfies TunnelUpMessage),
				);
			}
		} catch (err) {
			ws.send(
				JSON.stringify({
					type: "rpc_err",
					id: msg.id,
					// A handler throws a HotbedError to answer as a worker would.
					code: err instanceof HotbedError ? err.code : "INTERNAL",
					message: err instanceof Error ? err.message : String(err),
				} satisfies TunnelUpMessage),
			);
		}
	});

	return {
		ws,
		calls,
		windows,
		acks,
		close: () => {
			try {
				ws.close(1000, "test done");
			} catch {
				// ignore
			}
		},
	};
}

function encodeProto<T extends DescMessage>(schema: T, msg: MessageShape<T>): Uint8Array {
	return toBinary(schema, msg);
}

describe("Cloudflare Workers single-DO hotbed controller", () => {
	it("serves /healthz and fails closed without authentication", async () => {
		const health = await SELF.fetch("https://controller.test/healthz");
		expect(health.status).toBe(200);
		const body = (await health.json()) as { ok: boolean; clusterId: string };
		expect(body.ok).toBe(true);
		expect(body.clusterId.length).toBeGreaterThan(0);

		// Unauthenticated ConnectRPC call is rejected with 403 + ErrorInfo
		const unauthClient = createClient(ClusterService, makeTransport(undefined));
		await expect(unauthClient.listNodes({})).rejects.toThrow(/authentication required/);

		// Wrong bearer token is rejected
		const badClient = createClient(ClusterService, makeTransport("wrong-token"));
		await expect(badClient.listNodes({})).rejects.toThrow(/invalid bearer token/);

		// Unauthenticated browser GET redirects to /auth/login
		const uiRes = await SELF.fetch("https://controller.test/", {
			headers: { Accept: "text/html" },
			redirect: "manual",
		});
		expect(uiRes.status).toBe(302);
		expect(uiRes.headers.get("Location")).toBe("https://controller.test/auth/login");

		// Login flow sets HttpOnly cookie and grants cockpit access
		const loginRes = await SELF.fetch("https://controller.test/auth/login", {
			method: "POST",
			headers: { "Content-Type": "application/json" },
			body: JSON.stringify({ token: OWNER_TOKEN }),
			redirect: "manual",
		});
		expect(loginRes.status).toBe(303);
		const setCookie = loginRes.headers.get("Set-Cookie") ?? "";
		expect(setCookie).toContain("hotbed_session=");
		expect(setCookie).toContain("HttpOnly");
		const cookieVal = setCookie.split(";")[0];

		const authedUi = await SELF.fetch("https://controller.test/", {
			headers: { Cookie: cookieVal },
		});
		expect(authedUi.status).toBe(200);

		// Cross-site CSRF attempt with cookie is refused
		const csrfRes = await SELF.fetch("https://controller.test/auth/check", {
			headers: { Cookie: cookieVal, "Sec-Fetch-Site": "cross-site" },
		});
		expect(csrfRes.status).toBe(401);
	});

	it("handles full cluster, repo, project, worker join/heartbeat, and snapshot lifecycle", async () => {
		const owner = ownerClients();

		// Mint per-worker token
		const mintRes = await SELF.fetch("https://controller.test/admin/worker-token", {
			method: "POST",
			headers: {
				Authorization: `Bearer ${OWNER_TOKEN}`,
				"Content-Type": "application/json",
			},
			body: JSON.stringify({ nodeId: "node-ubu1", hostname: "ubu1" }),
		});
		expect(mintRes.status).toBe(201);
		const { token: workerToken } = (await mintRes.json()) as { token: string };
		expect(workerToken.startsWith("hbw_")).toBe(true);

		// Worker joins with JOIN_TOKEN
		const joiner = workerClients(JOIN_TOKEN, "node-ubu1", "ubu1");
		const joined = await joiner.cluster.join({});
		expect(joined.clusterId.length).toBeGreaterThan(0);

		// Local-only param fields are rejected by noLocalFieldsInterceptor
		await expect(
			owner.cluster.putRepo({
				id: "bad-local-field",
				url: "https://github.com/semistrict/hotbed.git",
			}),
		).rejects.toThrow(/is the client's alone \(local\)/);

		// Register repo & project + step
		const repo = await owner.cluster.putRepo({
			repo: create(RepoSchema, {
				id: "hotbed",
				url: "https://github.com/semistrict/hotbed.git",
				branch: "main",
			}),
		});
		expect(repo.id).toBe("hotbed");

		const proj = await owner.cluster.getProject({ name: "hotbed" });
		expect(proj.name).toBe("hotbed");
		expect(proj.repos).toContain("github.com/semistrict/hotbed");

		const updatedProj = await owner.cluster.putStep({
			project: "hotbed",
			step: create(StepSchema, {
				name: "deps",
				script: "go mod download",
			}),
		});
		expect(updatedProj.steps.length).toBe(1);

		// Heartbeat with per-worker token returns hosted projects
		const worker = workerClients(workerToken, "node-ubu1", "ubu1");
		// Worker token cannot invoke owner RPCs
		await expect(
			worker.cluster.putRepo({
				repo: create(RepoSchema, { id: "evil", url: "https://github.com/example/evil.git" }),
			}),
		).rejects.toThrow(/worker token is not authorized/);
		// A worker reads its own config (none is set here), and no other scope.
		const own = await worker.cluster.getWorkerConfig({ node: "ubu1" });
		expect(own.nodes).toEqual([]);
		await expect(worker.cluster.getWorkerConfig({ node: "asahimbp" })).rejects.toThrow(
			/a worker may read only its own config \(ubu1\), not asahimbp/,
		);
		await expect(worker.cluster.getWorkerConfig({})).rejects.toThrow(
			/a worker may read only its own config \(ubu1\), not every scope/,
		);
		const hb = await worker.cluster.heartbeat(
			create(HeartbeatRequestSchema, {
				clusterId: joined.clusterId,
				resources: create(ResourcesSchema, {
					arch: "amd64",
					cpus: 16,
					memoryBytes: BigInt(32 * 1024 ** 3),
					version: "build 42",
				}),
				usage: create(NodeUsageSchema, {
					cpuBusy: 0.05,
					memoryUsedBytes: BigInt(8 * 1024 ** 3),
				}),
			}),
		);
		expect(hb.projects.length).toBe(1);
		expect(hb.projects[0].name).toBe("hotbed");
		expect(hb.projects[0].configRepo).toBeUndefined();

		// The cluster's config repo, an organization setting, reaches every
		// hosted project as repo ".hotbed"; a value no worker can fetch is refused.
		await expect(
			owner.cluster.setWorkerConfig({
				config: create(WorkerConfigSchema, {
					controller: create(OrgControllerConfigSchema, {
						configRepo: "https://github.com/semistrict/.hotbed ",
					}),
				}),
			}),
		).rejects.toThrow(/controller.config_repo is not a git URL workers can fetch: .*whitespace/);
		await owner.cluster.setWorkerConfig({
			config: create(WorkerConfigSchema, {
				controller: create(OrgControllerConfigSchema, {
					configRepo: "https://github.com/semistrict/.hotbed",
				}),
			}),
		});
		const hbConfig = await worker.cluster.heartbeat(
			create(HeartbeatRequestSchema, { clusterId: joined.clusterId }),
		);
		expect(hbConfig.projects[0].configRepo?.id).toBe(".hotbed");
		expect(hbConfig.projects[0].configRepo?.url).toBe("https://github.com/semistrict/.hotbed");
		// The organization's config is every later test's too.
		expect((await owner.cluster.deleteWorkerConfig({ defaults: true })).deleted).toBe(true);

		// Snapshot shows online node + project
		const snap = await owner.cluster.getSnapshot({});
		expect(snap.nodes.length).toBe(1);
		expect(snap.nodes[0].online).toBe(true);
		expect(snap.nodes[0].hostname).toBe("ubu1");
		expect(snap.projects.some((p) => p.name === "hotbed")).toBe(true);

		// Local-only param fields are rejected by noLocalFieldsInterceptor
		await expect(owner.cluster.getSnapshot({})).resolves.toBeTruthy();
	});

	it("places workspaces and multiplexes unary + server-streaming RPCs over /ws/worker", async () => {
		const owner = ownerClients();
		const joiner = workerClients(JOIN_TOKEN, "node-ws1", "ws1");
		const joined = await joiner.cluster.join({});
		const worker = workerClients(OWNER_TOKEN, "node-ws1", "ws1");

		await owner.cluster.putRepo({
			repo: create(RepoSchema, {
				id: "demo",
				url: "https://github.com/example/demo.git",
				branch: "main",
			}),
		});

		// Push a warm base checkpoint for demo
		await worker.cluster.heartbeat(
			create(HeartbeatRequestSchema, {
				clusterId: joined.clusterId,
				resources: create(ResourcesSchema, {
					arch: "amd64",
					cpus: 8,
					memoryBytes: BigInt(16 * 1024 ** 3),
					runtimes: ["vm"],
				}),
				usage: create(NodeUsageSchema, {
					cpuBusy: 0.02,
					memoryUsedBytes: BigInt(4 * 1024 ** 3),
				}),
			}),
		);
		await worker.cluster.pushEvents({
			clusterId: joined.clusterId,
			epoch: "e1",
			checkpoint: {
				seq: BigInt(1),
				bases: [
					create(BaseSchema, {
						id: "base-demo-1",
						project: "demo",
						state: BaseState.WARM,
					}),
				],
				workspaces: [],
				commands: [],
			},
		});

		// Start a session
		const sess = await owner.sessions.startSession({
			project: "demo",
			t3codeThreadId: "thread-xyz",
		});
		expect(sess.project).toBe("demo");
		expect(sess.t3codeThreadId).toBe("thread-xyz");

		// Open mock worker WebSocket tunnel
		const tunnel = await openMockWorkerTunnel(OWNER_TOKEN, "node-ws1", "ws1", {
			unary: {
				"/hotbed.v1.WorkspaceService/CreateWorkspace": (reqBytes) => {
					const req = fromBinary(CreateWorkspaceRequestSchema, reqBytes);
					return encodeProto(
						WorkspaceSchema,
						create(WorkspaceSchema, {
							id: req.id,
							project: req.project?.name ?? "",
							sessionId: req.sessionId,
							node: "ws1",
							state: WorkspaceState.ACTIVE,
							createdAt: BigInt(Date.now()),
						}),
					);
				},
				"/hotbed.v1.WorkspaceService/ListFiles": () =>
					encodeProto(
						ListFilesResponseSchema,
						create(ListFilesResponseSchema, {
							files: [{ path: "README.md", kind: "file", sizeBytes: BigInt(12) }],
						}),
					),
				"/hotbed.v1.WorkspaceService/GetLogLines": () =>
					encodeProto(
						CommandLogSchema,
						create(CommandLogSchema, {
							commandId: "cmd-trace-1",
							lines: ["hello from worker"],
						}),
					),
				"/hotbed.v1.WorkspaceService/ReleaseWorkspace": () =>
					encodeProto(ReleaseWorkspaceResponseSchema, create(ReleaseWorkspaceResponseSchema, {})),
			},
			windowed: {
				// 24 MiB, past the controller's 16 MiB stream buffer: it gets
				// through only as the controller acknowledges what it passed on.
				"/hotbed.v1.WorkspaceService/DownloadFiles": (reqBytes) => {
					const req = fromBinary(DownloadFilesRequestSchema, reqBytes);
					expect(req.paths).toEqual(["app/out"]);
					return Array.from({ length: 48 }, (_, i) =>
						encodeProto(
							FileArchiveChunkSchema,
							create(FileArchiveChunkSchema, { data: new Uint8Array(512 * 1024).fill(i) }),
						),
					);
				},
			},
			unknown: [
				"/hotbed.v1.WorkspaceService/SampleCommand",
				"/hotbed.v1.WorkspaceService/OpenShell",
			],
			stream: {
				"/hotbed.v1.WorkspaceService/TraceCommand": () => [
					encodeProto(
						TraceCommandChunkSchema,
						create(TraceCommandChunkSchema, {
							text: 'openat(AT_FDCWD, "foo", O_RDONLY) = 3',
						}),
					),
					encodeProto(
						TraceCommandChunkSchema,
						create(TraceCommandChunkSchema, {
							text: 'read(3, "bar", 3) = 3',
							done: true,
						}),
					),
				],
			},
		});

		try {
			// CreateWorkspace routes through placement -> WebSocket tunnel
			const ws = await owner.workspaces.createWorkspace({
				sessionId: sess.id,
			});
			expect(ws.state).toBe(WorkspaceState.ACTIVE);
			expect(ws.node).toBe("ws1");
			expect(tunnel.calls).toContain("/hotbed.v1.WorkspaceService/CreateWorkspace");

			// Push a running command event so TraceCommand & GetLogLines know which node owns it
			const pushRes = await worker.cluster.pushEvents({
				clusterId: joined.clusterId,
				epoch: "e1",
				events: [
					{
						seq: BigInt(2),
						at: BigInt(Date.now()),
						change: {
							case: "command",
							value: {
								what: "started",
								command: create(CommandSchema, {
									id: "cmd-trace-1",
									workspaceId: ws.id,
									sessionId: sess.id,
									project: "demo",
									state: CommandState.RUNNING,
									argv: "cargo test",
								}),
							},
						},
					},
				],
			});
			expect(pushRes.checkpointNeeded).toBe(false);

			// Unary proxy through tunnel: ListFiles
			const files = await owner.workspaces.listFiles({ workspaceId: ws.id });
			expect(files.files.map((f) => f.path)).toEqual(["README.md"]);

			// Unary proxy through tunnel: GetLogLines
			const log = await owner.workspaces.getLogLines({ id: "cmd-trace-1" });
			expect(log.lines[0]).toBe("hello from worker");

			// Server-streaming proxy through tunnel: TraceCommand
			const traceLines: string[] = [];
			for await (const chunk of owner.workspaces.traceCommand({ id: "cmd-trace-1" })) {
				traceLines.push(chunk.text);
			}
			expect(traceLines).toEqual([
				'openat(AT_FDCWD, "foo", O_RDONLY) = 3',
				'read(3, "bar", 3) = 3',
			]);

			// DownloadFiles relays a stream larger than the controller keeps
			// at once, under the window, acknowledging as it passes it on.
			let got = 0;
			let chunks = 0;
			for await (const chunk of owner.workspaces.downloadFiles({
				workspaceId: ws.id,
				paths: ["app/out"],
			})) {
				expect(chunk.data[0]).toBe(chunks);
				got += chunk.data.byteLength;
				chunks++;
			}
			expect(got).toBe(48 * 512 * 1024);
			expect(tunnel.windows).toEqual([8 * 1024 * 1024]);
			// Acks of two messages (1 MiB of data and their framing) each,
			// covering at least the 32 messages past the first window (how
			// many more depends on when the stream's end arrives).
			const message = encodeProto(
				FileArchiveChunkSchema,
				create(FileArchiveChunkSchema, { data: new Uint8Array(512 * 1024) }),
			).byteLength;
			expect(new Set(tunnel.acks)).toEqual(new Set([2 * message]));
			expect(tunnel.acks.length * 2).toBeGreaterThanOrEqual(48 - 16);

			// A worker built before a procedure says so, streaming or unary.
			const tooOld = {
				code: Code.Unimplemented,
				rawMessage:
					"ws1's worker does not serve /hotbed.v1.WorkspaceService/SampleCommand: its build predates the controller's",
			};
			await expect(
				(async () => {
					for await (const _ of owner.workspaces.sampleCommand({ id: "cmd-trace-1" })) {
						// nothing comes
					}
				})(),
			).rejects.toMatchObject(tooOld);
			await expect(owner.workspaces.openShell({ workspaceId: ws.id })).rejects.toMatchObject({
				...tooOld,
				rawMessage: tooOld.rawMessage.replace("SampleCommand", "OpenShell"),
			});

			// EndSession releases workspace via tunnel
			const ended = await owner.sessions.endSession({ id: sess.id });
			expect(ended.endedAt).toBeDefined();
			expect(tunnel.calls).toContain("/hotbed.v1.WorkspaceService/ReleaseWorkspace");
		} finally {
			tunnel.close();
		}
	});

	it("handles questions, reviews, schedules (+ DO alarm), and gitauth credentials", async () => {
		const owner = ownerClients();
		await owner.cluster.putRepo({
			repo: create(RepoSchema, {
				id: "proj-q",
				url: "https://github.com/example/proj-q.git",
				branch: "main",
			}),
		});
		const sess = await owner.sessions.startSession({
			project: "proj-q",
			t3codeThreadId: "thread-proj-q",
		});

		// Creating new hotbed questions via RPC is disabled; threads use D7 questions.
		await expect(
			owner.questions.addQuestions({
				sessionId: sess.id,
				questions: [
					create(PromptSchema, {
						header: "Cache",
						question: "Which cache tier should we use?",
						options: [
							{ label: "R2", description: "Zero egress object cache", implemented: true },
							{ label: "None", description: "Direct GitHub proxy" },
						],
					}),
				],
			}),
		).rejects.toMatchObject({
			code: Code.Unimplemented,
			rawMessage: expect.stringContaining("creating new hotbed questions is disabled"),
		});

		// Existing questions lifecycle (seeded directly as pre-existing records)
		const seeded = await seedQuestions({
			sessionId: sess.id,
			questions: [
				{
					header: "Cache",
					question: "Which cache tier should we use?",
					options: [
						{ label: "R2", description: "Zero egress object cache", implemented: true },
						{ label: "None", description: "Direct GitHub proxy" },
					],
				},
			],
		});
		expect(seeded.length).toBe(1);
		expect(seeded[0].t3codeThreadId).toBe("thread-proj-q");
		const qid = seeded[0].id;

		const answered = await owner.questions.answerQuestion({
			id: qid,
			answer: { picked: ["R2"], notes: "sounds good" },
		});
		expect(answered.state).toBe(QuestionState.ANSWERED);
		expect(answered.t3codeThreadId).toBe("thread-proj-q");

		const outbox = await owner.questions.listQuestions({
			states: [QuestionState.ANSWERED, QuestionState.DISMISSED],
			t3codeThreadId: "thread-proj-q",
		});
		expect(outbox.questions.map((q) => q.id)).toEqual([qid]);
		expect(outbox.sessions).toEqual([
			expect.objectContaining({
				sessionId: sess.id,
				project: "proj-q",
				t3codeThreadId: "thread-proj-q",
				live: true,
				questionIds: [qid],
				answered: 1,
				dismissed: 0,
				open: 0,
			}),
		]);

		const acked = await owner.questions.ackQuestions({
			sessionId: sess.id,
			ids: [qid],
		});
		expect(acked.questions[0].state).toBe(QuestionState.HANDLED);

		// Creating new hotbed reviews is disabled; historical reviews remain fully manageable.
		await expect(
			owner.reviews.requestReview({
				sessionId: sess.id,
				model: "claude-opus-4-6",
				title: "Check auth gate",
				head: "b".repeat(40),
			}),
		).rejects.toThrow(/creating new hotbed reviews is disabled/);

		// Historical review lifecycle (including markdown hotbed-findings block, implementer & multi-reviewer tracking)
		const rev = await seedReview({
			sessionId: sess.id,
			model: "claude-opus-4-6",
			title: "Check auth gate",
			instructions: "Verify fail-closed auth",
			repo: "https://github.com/example/proj-q.git",
			base: "a".repeat(40),
			head: "b".repeat(40),
		});
		expect(rev.state).toBe(ReviewState.REQUESTED);
		expect(rev.implementerModel).toBe("claude-opus-4-6");
		expect(rev.implementer?.model).toBe("claude-opus-4-6");

		const started = await owner.reviews.startReview({
			id: rev.id,
			sessionId: sess.id,
			model: "gemini-4-neon",
			subagent: "primary-reviewer",
		});
		expect(started.state).toBe(ReviewState.IN_PROGRESS);
		expect(started.reviewers.length).toBe(1);
		expect(started.reviewers[0].model).toBe("gemini-4-neon");
		expect(started.reviewers[0].subagent).toBe("primary-reviewer");

		const addedFindings = await owner.reviews.addFindings({
			reviewId: rev.id,
			sessionId: sess.id,
			report: [
				"Looks solid overall.",
				"```json hotbed-findings",
				JSON.stringify({
					findings: [
						{
							short_summary: "Missing rate limit on login",
							summary: "POST /auth/login has no backoff.",
							severity: "important",
							verdict: "CONFIRMED",
						},
					],
				}),
				"```",
			].join("\n"),
		});
		expect(addedFindings.findings.length).toBe(1);
		const fid = addedFindings.findings[0].id;
		expect(addedFindings.findings[0].severity).toBe(FindingSeverity.IMPORTANT);
		expect(addedFindings.findings[0].verdict).toBe(FindingVerdict.CONFIRMED);
		expect(addedFindings.findings[0].reviewerId).toBe(1);
		expect(addedFindings.findings[0].found?.model).toBe("gemini-4-neon");

		const respEv = await owner.reviews.respond({
			reviewId: rev.id,
			findingId: fid,
			quick: QuickResponse.FIX_IF_VERIFIED,
			text: "please add backoff",
		});
		expect(respEv.quick).toBe(QuickResponse.FIX_IF_VERIFIED);

		const beforeFix = await owner.reviews.getReview({ id: rev.id });
		expect(beforeFix.findings[0].quick).toBe(QuickResponse.FIX_IF_VERIFIED);
		expect(beforeFix.findings[0].quickBy?.session).toBe("");

		const decidedFixed = await owner.reviews.decideFindings({
			reviewId: rev.id,
			findingIds: [fid],
			decision: FindingDecision.FIXED,
			sessionId: sess.id,
			fix: { commit: "c".repeat(40), notes: "added rate limit", locations: [] },
		});
		expect(decidedFixed.reminder).toContain("hotbed memory add");
		expect(decidedFixed.findings[0].decided?.model).toBe("claude-opus-4-6");
		const revResponses = await owner.reviews.listResponses({ reviewId: rev.id, after: 0n });
		expect(revResponses.responses.length).toBe(1);
		expect(revResponses.reminder).toContain("hotbed memory add");
		const finished = await owner.reviews.finishReview({
			id: rev.id,
			sessionId: sess.id,
			summary: "All findings addressed",
		});
		// Its one finding was fixed while it ran: done with nothing to resolve, it closes by itself.
		expect(finished.state).toBe(ReviewState.CLOSED);
		expect(finished.reminder).toContain("do not include Hotbed review links or review numbers");

		// Review walkthrough lifecycle (setWalkthrough / getWalkthrough + step/hunk response)
		const savedWt = await owner.reviews.setWalkthrough({
			reviewId: rev.id,
			sessionId: sess.id,
			model: "claude-opus-4-6",
			walkthrough: {
				overview: "Adds fail-closed auth gate.",
				otherSummary: "Import churn.",
				base: "a".repeat(40),
				head: "b".repeat(40),
				files: [
					{
						path: "auth.ts",
						status: "modified",
						additions: 3,
						deletions: 1,
						language: "ts",
					},
				],
				hunks: [
					{
						id: "H1",
						path: "auth.ts",
						oldStart: 1,
						oldCount: 2,
						newStart: 1,
						newCount: 4,
						content: " const x = 1\n-old()\n+checkAuth()\n+next()",
						additions: 2,
						deletions: 1,
					},
				],
				steps: [
					{
						index: 1,
						title: "Enforce auth gate",
						narrative: "Calls checkAuth before next.",
						hunks: [{ hunkId: "H1", note: "Core gate" }],
					},
				],
				stats: {
					totalFiles: 1,
					essentialFiles: 1,
					totalHunks: 1,
					essentialHunks: 1,
					totalChangedLines: 3,
					essentialChangedLines: 3,
				},
			},
		});
		expect(savedWt.reviewId).toBe(rev.id);
		expect(savedWt.steps.length).toBe(1);
		expect(savedWt.authored?.model).toBe("claude-opus-4-6");
		const fetchedWt = await owner.reviews.getWalkthrough({ reviewId: rev.id });
		expect(fetchedWt.overview).toBe("Adds fail-closed auth gate.");
		const revWithWt = await owner.reviews.getReview({ id: rev.id });
		expect(revWithWt.walkthroughSteps).toBe(1);
		expect(revWithWt.walkthroughUpdatedAt).toBeGreaterThan(0n);

		const stepResp = await owner.reviews.respond({
			reviewId: rev.id,
			findingId: 0,
			walkthroughStep: 1,
			hunkId: "H1",
			path: "auth.ts",
			lineSide: "additions",
			startLine: 2,
			endLine: 3,
			text: "Nice gate placement\nAlso add a unit test.",
		});
		expect(stepResp.walkthroughStep).toBe(1);
		expect(stepResp.hunkId).toBe("H1");
		expect(stepResp.path).toBe("auth.ts");
		expect(stepResp.lineSide).toBe("additions");
		expect(stepResp.startLine).toBe(2);
		expect(stepResp.endLine).toBe(3);

		// Poll delivers the full user comment (including line anchor and multi-line text) directly.
		const polledReviewComments = await owner.sessions.poll({
			sessionId: sess.id,
			timeoutSeconds: 1,
		});
		const commentUpdate = polledReviewComments.events.find(
			(ev) =>
				ev.event.case === "review" &&
				ev.event.value.reviewId === rev.id &&
				ev.event.value.response?.seq === stepResp.seq,
		);
		expect(commentUpdate).toBeDefined();
		expect(commentUpdate?.detail).toContain("auth.ts:2-3");
		expect(commentUpdate?.detail).toContain("Also add a unit test.");
		if (commentUpdate?.event.case === "review") {
			expect(commentUpdate.event.value.response?.text).toBe(
				"Nice gate placement\nAlso add a unit test.",
			);
			expect(commentUpdate.event.value.response?.path).toBe("auth.ts");
			expect(commentUpdate.event.value.response?.startLine).toBe(2);
			expect(commentUpdate.event.value.response?.endLine).toBe(3);
		}

		// A new live session in the same T3 Code thread also receives user comments via poll.
		const threadId = "11111111-2222-4333-8444-555555555555";
		const sessOrig = await owner.sessions.startSession({
			project: "proj-q",
			t3codeThreadId: threadId,
		});
		const revThread = await seedReview({
			sessionId: sessOrig.id,
			title: "Thread poll review",
			head: "c".repeat(40),
			model: "claude-opus-4-6",
			t3codeThreadId: threadId,
		});
		await owner.sessions.endSession({ id: sessOrig.id });
		const sessFollowup = await owner.sessions.startSession({
			project: "proj-q",
			t3codeThreadId: threadId,
		});
		const threadComment = await owner.reviews.respond({
			reviewId: revThread.id,
			findingId: 0,
			path: "handler.ts",
			lineSide: "deletions",
			startLine: 18,
			text: "Do not drop this guard",
		});
		const followupPoll = await owner.sessions.poll({
			sessionId: sessFollowup.id,
			timeoutSeconds: 1,
		});
		const deliveredToFollowup = followupPoll.events.find(
			(ev) =>
				ev.event.case === "review" &&
				ev.event.value.reviewId === revThread.id &&
				ev.event.value.response?.seq === threadComment.seq,
		);
		expect(deliveredToFollowup).toBeDefined();
		if (deliveredToFollowup?.event.case === "review") {
			expect(deliveredToFollowup.event.value.response?.text).toBe("Do not drop this guard");
			expect(deliveredToFollowup.event.value.response?.lineSide).toBe("deletions");
			expect(deliveredToFollowup.event.value.response?.startLine).toBe(18);
			expect(deliveredToFollowup.event.value.response?.endLine).toBe(18);
		}

		// Schedules + DO alarm
		const sched = await owner.schedules.putSchedule({
			schedule: create(ScheduledCommandSchema, {
				name: "nightly-check",
				project: "proj-q",
				repo: "proj-q",
				cron: "0 3 * * *",
				command: create(RunCommandRequestSchema, {
					args: ["go", "test", "./..."],
				}),
			}),
		});
		expect(sched.name).toBe("nightly-check");
		expect(sched.nextAt).toBeDefined();
		await expect(
			owner.schedules.putSchedule({
				schedule: {
					name: "nightly-check",
					project: "proj-q",
					repo: "proj-q",
					cron: "0 3 * * *",
					command: { args: ["true"], filter: { exclude: [""] } },
				},
			}),
		).rejects.toThrow(/--exclude is empty/);

		const stub = env.CONTROLLER.getByName("default");
		const alarmRan = await runDurableObjectAlarm(stub);
		expect(typeof alarmRan).toBe("boolean");

		// GitAuth PAT + MintGitToken
		const cred = await owner.gitauth.putGitCredential({
			name: "gh-pat",
			host: "github.com",
			repos: ["example/proj-q"],
			token: "ghp_test_secret_token_123",
		});
		expect(cred.name).toBe("gh-pat");

		const minted = await owner.gitauth.mintGitToken({
			repo: "https://github.com/example/proj-q.git",
		});
		expect(minted.token).toBe("ghp_test_secret_token_123");
		expect(minted.username).toBe("x-access-token");
	});

	it("coordinates cladefs peer mesh, shared R2 bases, monotonic fencing tokens, runtime placement, and retired host decommission", async () => {
		const owner = ownerClients();
		const ubu1 = workerClients(OWNER_TOKEN, "node-clade-1", "clade1");
		const node2 = workerClients(OWNER_TOKEN, "node-clade-2", "clade2");
		const asahi = workerClients(OWNER_TOKEN, "node-asahi-1", "asahimbp");

		const j1 = await ubu1.cluster.join({});
		await node2.cluster.join({});
		await asahi.cluster.join({});

		await owner.cluster.putRepo({
			repo: create(RepoSchema, {
				id: "clade-demo",
				url: "https://github.com/semistrict/clade-demo.git",
				branch: "main",
			}),
		});

		// clade1 advertises vm, cladefs peer addr, incarnation 111, and a warm shared R2 base
		const hb1 = await ubu1.cluster.heartbeat(
			create(HeartbeatRequestSchema, {
				clusterId: j1.clusterId,
				resources: create(ResourcesSchema, {
					arch: "amd64",
					cpus: 16,
					memoryBytes: BigInt(32 * 1024 ** 3),
					benchCpus: "4-7",
					runtimes: ["vm"],
				}),
				usage: create(NodeUsageSchema, { cpuBusy: 0.1, memoryUsedBytes: BigInt(4 * 1024 ** 3) }),
				cladefsPeerAddr: "100.73.156.10:9185",
				cladefsIncarnation: 111n,
				heldBases: [
					create(SharedBaseSchema, {
						cell: create(CladefsCellSchema, {
							project: "clade-demo",
							arch: "amd64",
							baseId: "clade-demo-g1",
							recipe: "r1",
							runtime: "vm",
							tenant: 0n,
							cell: 42n,
							version: 7n,
						}),
					}),
				],
			}),
		);
		expect(hb1.cladefsPeers).toEqual(["100.73.156.10:9185"]);

		// clade2 joins peer mesh without a local base; asahimbp is cladefs-only
		const hb2 = await node2.cluster.heartbeat(
			create(HeartbeatRequestSchema, {
				clusterId: j1.clusterId,
				resources: create(ResourcesSchema, {
					arch: "amd64",
					cpus: 16,
					memoryBytes: BigInt(32 * 1024 ** 3),
					runtimes: ["vm"],
				}),
				usage: create(NodeUsageSchema, { cpuBusy: 0.05, memoryUsedBytes: BigInt(2 * 1024 ** 3) }),
				cladefsPeerAddr: "100.73.156.20:9185",
				cladefsIncarnation: 222n,
			}),
		);
		expect(hb2.cladefsPeers).toEqual(["100.73.156.10:9185", "100.73.156.20:9185"]);
		expect(hb2.cladefsScopedPeers.map((p) => `${p.site}@${p.address}`)).toEqual([
			"@100.73.156.10:9185",
			"@100.73.156.20:9185",
		]);

		// Site-scoped peering isolates distinct DCs and gives zero-ingress standalone nodes no peers.
		const joinSiteWorker = async (id: string, host: string) => {
			const joined = await workerClients(JOIN_TOKEN, id, host).cluster.join({});
			return workerClients(joined.workerToken, id, host);
		};
		const lanA = await joinSiteWorker("site-lan-a", "lan-a");
		const lanB = await joinSiteWorker("site-lan-b", "lan-b");
		const cloudC = await joinSiteWorker("site-cloud-c", "cloud-c");
		const soloD = await joinSiteWorker("site-solo-d", "solo-d");
		await lanA.cluster.heartbeat(
			create(HeartbeatRequestSchema, {
				clusterId: j1.clusterId,
				cladefsPeerAddr: "100.73.156.10:9185",
				cladefsPeerSite: "home-lan",
			}),
		);
		const hbLanB = await lanB.cluster.heartbeat(
			create(HeartbeatRequestSchema, {
				clusterId: j1.clusterId,
				cladefsPeerAddr: "100.73.156.11:9185",
				cladefsPeerSite: "home-lan",
			}),
		);
		const hbCloudC = await cloudC.cluster.heartbeat(
			create(HeartbeatRequestSchema, {
				clusterId: j1.clusterId,
				cladefsPeerAddr: "198.51.100.10:9185",
				cladefsPeerSite: "vultr-cdg",
			}),
		);
		const hbSoloD = await soloD.cluster.heartbeat(
			create(HeartbeatRequestSchema, {
				clusterId: j1.clusterId,
				cladefsPeerAddr: "",
				cladefsPeerSite: "vultr-cdg",
			}),
		);
		expect(hbLanB.cladefsPeers).toEqual(["100.73.156.10:9185", "100.73.156.11:9185"]);
		expect(hbLanB.cladefsScopedPeers.map((p) => `${p.site}@${p.address}`)).toEqual([
			"home-lan@100.73.156.10:9185",
			"home-lan@100.73.156.11:9185",
		]);
		expect(hbCloudC.cladefsPeers).toEqual(["198.51.100.10:9185"]);
		expect(hbCloudC.cladefsScopedPeers.map((p) => `${p.site}@${p.address}`)).toEqual([
			"vultr-cdg@198.51.100.10:9185",
		]);
		expect(hbSoloD.cladefsPeers).toEqual([]);
		expect(hbSoloD.cladefsScopedPeers).toEqual([]);

		// Invalid cladefs_peer_site is rejected by SetWorkerConfig.
		await expect(
			owner.cluster.setWorkerConfig({
				node: "lan-a",
				config: create(WorkerConfigSchema, {
					vm: create(WorkerVMConfigSchema, { cladefsPeerSite: "bad site/name" }),
				}),
			}),
		).rejects.toThrow(/cladefs_peer_site/);

		await asahi.cluster.heartbeat(
			create(HeartbeatRequestSchema, {
				clusterId: j1.clusterId,
				resources: create(ResourcesSchema, {
					arch: "arm64",
					cpus: 14,
					memoryBytes: BigInt(36 * 1024 ** 3),
					runtimes: ["cladefs"],
				}),
				usage: create(NodeUsageSchema, { cpuBusy: 0.01, memoryUsedBytes: BigInt(4 * 1024 ** 3) }),
			}),
		);

		const sess = await owner.sessions.startSession({ project: "clade-demo" });

		// vm runtime rejected on cladefs-only arm64 asahimbp
		await expect(
			owner.workspaces.createWorkspace({
				sessionId: sess.id,
				repo: "clade-demo",
				placement: { arch: "arm64", runtime: "vm" },
			}),
		).rejects.toThrow(/asahimbp offers the cladefs runtime, not vm \(--runtime\)/);

		// removed chroot runtime rejected upfront
		await expect(
			owner.workspaces.createWorkspace({
				sessionId: sess.id,
				repo: "clade-demo",
				placement: { arch: "arm64", runtime: "chroot" },
			}),
		).rejects.toThrow(/unknown runtime "chroot"/);

		// A refusal names the requirement that excluded each node: --bench
		// takes the node's measurement CPUs, in a VM as on the host, so only
		// the runtime asked of it, or a VM bigger than them, excludes it.
		await expect(
			owner.workspaces.createWorkspace({
				sessionId: sess.id,
				repo: "clade-demo",
				placement: { arch: "amd64", runtime: "cladefs", bench: true },
			}),
		).rejects.toThrow(
			/no node can take the run: asahimbp is arm64, not amd64 \(--arch\); clade1 offers the vm runtime, not cladefs \(--runtime\); clade2 has no measurement CPUs \(--bench\)/,
		);
		await expect(
			owner.workspaces.createWorkspace({
				sessionId: sess.id,
				repo: "clade-demo",
				placement: { arch: "amd64", bench: true, vmCpus: 8 },
			}),
		).rejects.toThrow(
			/clade1 has 4 measurement CPUs, fewer than the 8 its VM asks, a vCPU on each \(--bench --vm-cpus\); clade2 has no measurement CPUs \(--bench\)/,
		);

		// Connect /ws/worker tunnel for clade2 to capture forwarded CreateWorkspaceRequest
		const captured: Array<MessageShape<typeof CreateWorkspaceRequestSchema>> = [];
		const tunnel = await openMockWorkerTunnel(OWNER_TOKEN, "node-clade-2", "clade2", {
			unary: {
				"/hotbed.v1.WorkspaceService/CreateWorkspace": (reqBytes) => {
					const req = fromBinary(CreateWorkspaceRequestSchema, reqBytes);
					captured.push(req);
					return encodeProto(
						WorkspaceSchema,
						create(WorkspaceSchema, {
							id: req.id,
							sessionId: req.sessionId,
							nodeId: "node-clade-2",
							project: "clade-demo",
							runtime: "vm",
							state: WorkspaceState.IDLE,
						}),
					);
				},
			},
		});

		try {
			const created = await owner.workspaces.createWorkspace({
				sessionId: sess.id,
				repo: "clade-demo",
				placement: { arch: "amd64", runtime: "vm" },
			});
			expect(created.runtime).toBe("vm");
			expect(captured.length).toBe(1);
			expect(captured[0].runtime).toBe("vm");
			expect(captured[0].sharedBase?.cell?.cell).toBe(42n);
			expect(captured[0].sharedBase?.cell?.version).toBe(7n);
			expect(captured[0].fencingToken).toBeGreaterThan(0n);

			// Second session gets strictly higher monotonic fencing token
			const sess2 = await owner.sessions.startSession({ project: "clade-demo" });
			await owner.workspaces.createWorkspace({
				sessionId: sess2.id,
				repo: "clade-demo",
				placement: { arch: "amd64", runtime: "vm" },
			});
			expect(captured.length).toBe(2);
			expect(captured[1].fencingToken).toBe(captured[0].fencingToken + 1n);
		} finally {
			tunnel.close();
		}

		// Online cladefs node cannot be retired yet
		await expect(owner.cluster.retireNode({ node: "clade1" })).rejects.toThrow(/is online/);
	});

	it("accepts runtime=host in CreateWorkspace and routes darwin/arm64 host jobs (#16084)", async () => {
		const owner = ownerClients();
		await owner.cluster.putRepo({
			repo: create(RepoSchema, {
				id: "macos-demo",
				url: "https://github.com/org/macos-demo.git",
				branch: "main",
			}),
		});

		const jMac = await workerClients(JOIN_TOKEN, "node-mac-host", "mac-host").cluster.join({});
		const macNode = workerClients(jMac.workerToken, "node-mac-host", "mac-host");
		await macNode.cluster.heartbeat(
			create(HeartbeatRequestSchema, {
				clusterId: jMac.clusterId,
				resources: create(ResourcesSchema, {
					os: "darwin",
					arch: "arm64",
					cpus: 14,
					memoryBytes: BigInt(48 * 1024 ** 3),
					runtimes: ["vm", "host"],
				}),
				usage: create(NodeUsageSchema, { cpuBusy: 0.02, memoryUsedBytes: BigInt(8 * 1024 ** 3) }),
			}),
		);

		const sess = await owner.sessions.startSession({ project: "macos-demo" });
		const captured: Array<MessageShape<typeof CreateWorkspaceRequestSchema>> = [];
		const tunnel = await openMockWorkerTunnel(OWNER_TOKEN, "node-mac-host", "mac-host", {
			unary: {
				"/hotbed.v1.WorkspaceService/CreateWorkspace": (reqBytes) => {
					const req = fromBinary(CreateWorkspaceRequestSchema, reqBytes);
					captured.push(req);
					return encodeProto(
						WorkspaceSchema,
						create(WorkspaceSchema, {
							id: req.id,
							sessionId: req.sessionId,
							nodeId: "node-mac-host",
							project: "macos-demo",
							runtime: "host",
							state: WorkspaceState.IDLE,
						}),
					);
				},
			},
		});

		try {
			const created = await owner.workspaces.createWorkspace({
				sessionId: sess.id,
				repo: "macos-demo",
				placement: { os: "darwin", arch: "arm64", runtime: "host" },
			});
			expect(created.nodeId).toBe("node-mac-host");
			expect(created.runtime).toBe("host");
			expect(captured).toHaveLength(1);
			expect(captured[0].runtime).toBe("host");
			expect(captured[0].noCapture).toBe(true);
			expect(captured[0].captureBase).toBe(false);
			expect(captured[0].sharedBase).toBeUndefined();
		} finally {
			tunnel.close();
		}
	});

	it("keeps host and vm session workspaces separate on the same node and validates host flags (#16187)", async () => {
		const owner = ownerClients();
		await owner.cluster.putRepo({
			repo: create(RepoSchema, {
				id: "dual-runtime-demo",
				url: "https://github.com/org/dual-runtime-demo.git",
				branch: "main",
			}),
		});

		const jMac = await workerClients(JOIN_TOKEN, "node-mac-dual", "mac-dual").cluster.join({});
		const macNode = workerClients(jMac.workerToken, "node-mac-dual", "mac-dual");
		const createdWorkspaces: Array<MessageShape<typeof WorkspaceSchema>> = [];
		let checkpointSeq = 0n;
		await macNode.cluster.heartbeat(
			create(HeartbeatRequestSchema, {
				clusterId: jMac.clusterId,
				resources: create(ResourcesSchema, {
					os: "darwin",
					arch: "arm64",
					cpus: 14,
					memoryBytes: BigInt(48 * 1024 ** 3),
					runtimes: ["vm", "host"],
				}),
				usage: create(NodeUsageSchema, { cpuBusy: 0.02, memoryUsedBytes: BigInt(8 * 1024 ** 3) }),
			}),
		);
		const pushCheckpoint = async () => {
			checkpointSeq += 1n;
			await macNode.cluster.pushEvents({
				clusterId: jMac.clusterId,
				epoch: "e-dual",
				checkpoint: {
					seq: checkpointSeq,
					workspaces: createdWorkspaces,
				},
			});
		};

		const sess = await owner.sessions.startSession({ project: "dual-runtime-demo" });
		const captured: Array<MessageShape<typeof CreateWorkspaceRequestSchema>> = [];
		const tunnel = await openMockWorkerTunnel(OWNER_TOKEN, "node-mac-dual", "mac-dual", {
			unary: {
				"/hotbed.v1.WorkspaceService/CreateWorkspace": (reqBytes) => {
					const req = fromBinary(CreateWorkspaceRequestSchema, reqBytes);
					captured.push(req);
					const rt = req.runtime || req.placement?.runtime || "vm";
					const ws = create(WorkspaceSchema, {
						id: req.id,
						sessionId: req.sessionId,
						nodeId: "node-mac-dual",
						project: "dual-runtime-demo",
						runtime: rt,
						state: WorkspaceState.IDLE,
					});
					createdWorkspaces.push(ws);
					return encodeProto(WorkspaceSchema, ws);
				},
				"/hotbed.v1.WorkspaceService/GetWorkspace": (reqBytes) => {
					const req = fromBinary(GetWorkspaceRequestSchema, reqBytes);
					const ws = createdWorkspaces.find((w) => w.id === req.id);
					if (!ws) throw new Error(`workspace ${req.id} not found`);
					return encodeProto(WorkspaceSchema, ws);
				},
			},
		});

		try {
			// Incompatible flags with runtime=host are rejected immediately.
			await expect(
				owner.workspaces.createWorkspace({
					sessionId: sess.id,
					repo: "dual-runtime-demo",
					placement: { arch: "arm64", runtime: "host", vmCpus: 4 },
				}),
			).rejects.toThrow(/--vm-cpus/);
			await expect(
				owner.workspaces.createWorkspace({
					sessionId: sess.id,
					repo: "dual-runtime-demo",
					captureBase: true,
					placement: { arch: "arm64", runtime: "host" },
				}),
			).rejects.toThrow(/not supported with --runtime host/);

			// 1. Create a host workspace first.
			const wsHost = await owner.workspaces.createWorkspace({
				sessionId: sess.id,
				repo: "dual-runtime-demo",
				placement: { arch: "arm64", runtime: "host" },
			});
			expect(wsHost.runtime).toBe("host");

			// 2. Subsequent runtime=host request reuses the host workspace even
			// before a checkpoint arrives (via GetWorkspace probe).
			const wsHostAgain = await owner.workspaces.createWorkspace({
				sessionId: sess.id,
				repo: "dual-runtime-demo",
				placement: { arch: "arm64", runtime: "host" },
			});
			expect(wsHostAgain.id).toBe(wsHost.id);
			await pushCheckpoint();

			// 3. Default (empty runtime) request MUST NOT reuse the host workspace.
			const wsDefault = await owner.workspaces.createWorkspace({
				sessionId: sess.id,
				repo: "dual-runtime-demo",
				placement: { arch: "arm64" },
			});
			expect(wsDefault.id).not.toBe(wsHost.id);
			expect(wsDefault.runtime).toBe("vm");
			await pushCheckpoint();

			// 4. Another runtime=host request still reuses wsHost (not wsDefault).
			const wsHostThird = await owner.workspaces.createWorkspace({
				sessionId: sess.id,
				repo: "dual-runtime-demo",
				placement: { arch: "arm64", runtime: "host" },
			});
			expect(wsHostThird.id).toBe(wsHost.id);
		} finally {
			tunnel.close();
		}
	});

	it("persists exclude_jobs on registered CI workflows and omits excluded jobs on trigger", async () => {
		const owner = ownerClients();
		await owner.cluster.putRepo({
			repo: create(RepoSchema, {
				id: "ci-exclude-demo",
				url: "https://github.com/org/ci-exclude-demo.git",
				branch: "main",
			}),
		});
		const wfYaml = `
name: CI
on: workflow_dispatch
jobs:
  lint:
    runs-on: ubuntu-24.04
    steps:
      - run: echo lint
  test:
    needs: lint
    runs-on: ubuntu-24.04
    steps:
      - run: echo test
  macos:
    runs-on: macos-15
    steps:
      - run: echo macos
`;
		const reg = await owner.ci.registerCIWorkflow({
			name: "ci",
			project: "ci-exclude-demo",
			repo: "ci-exclude-demo",
			workflowYaml: wfYaml,
		});
		expect(reg.excludeJobs).toEqual([]);

		// Unknown excluded job is rejected upfront.
		await expect(
			owner.ci.registerCIWorkflow({
				name: "ci",
				project: "ci-exclude-demo",
				excludeJobs: ["nonexistent"],
			}),
		).rejects.toThrow(/excluded job "nonexistent" not found/);

		// Updating exclude_jobs without re-passing workflowYaml preserves the stored YAML.
		const updated = await owner.ci.registerCIWorkflow({
			name: "ci",
			project: "ci-exclude-demo",
			excludeJobs: ["macos"],
		});
		expect(updated.excludeJobs).toEqual(["macos"]);
		expect(updated.jobKeys).toEqual(["lint", "test", "macos"]);

		const run = await owner.ci.triggerCIWorkflow({
			name: "ci",
			project: "ci-exclude-demo",
		});
		const detail = await owner.ci.getCIRun({ runId: run.id });
		expect(detail.jobs.map((j) => j.jobKey)).toEqual(["lint", "test"]);
	});

	it("auto-runs Drizzle migrations on DO boot and removes retired /admin/import", async () => {
		const res = await SELF.fetch("https://controller.test/admin/import", {
			method: "POST",
			headers: {
				Authorization: `Bearer ${OWNER_TOKEN}`,
				"Content-Type": "application/json",
			},
			body: "{}",
		});
		expect(res.status).toBe(404);
	});

	it("counts private omissions even when all shared memories fit", () => {
		for (const omitted of [0, 2]) {
			const briefing = create(MemoryBriefingSchema, { omitted, agentOmitted: 3 });
			const reminder = sessionStartReminder(undefined, "fixer", briefing);
			expect(reminder).toContain(
				`omitted ${omitted + 3} memory summaries from this briefing (${omitted} shared, 3 private)`,
			);
			expect(reminder).toContain("recommend memory cleanup");
		}
	});

	it("lists the startup budget a session start applies, caps and omissions included", async () => {
		const owner = ownerClients();
		await owner.cluster.addProject({
			name: "budget-count",
			repos: ["github.com/org/budget-count"],
		});
		await owner.cluster.addProject({
			name: "budget-bytes",
			repos: ["github.com/org/budget-bytes"],
		});
		const s = await owner.sessions.startSession({ project: "budget-count" });
		const save = (project: string, slug: string, summary: string) =>
			owner.memories.proposeMemory({
				sessionId: s.id,
				project,
				rationale: "budget test",
				content: { slug, summary, body: "details" },
			});

		// Newest memories rank first, so the oldest two are the ones left out.
		const indexBytes = (prefix: string, from: number, to: number, summary: string) => {
			let n = 0;
			for (let i = from; i <= to; i++) n += `${prefix}-${i}: ${summary}`.length;
			return n;
		};
		const maxCount = 160;
		const maxBytes = 32 * 1024;
		for (let i = 0; i < maxCount + 2; i++) {
			if (i === 64) {
				const normal = await owner.sessions.startSession({ project: "budget-count" });
				expect(normal.memories?.entries).toHaveLength(64);
				expect(normal.reminder).not.toContain("recommend memory cleanup");
			}
			await save("budget-count", `topic-${i}`, "Short topic.");
		}
		const counts = await owner.memories.listMemories({
			projectScope: { case: "project", value: "budget-count" },
			states: [MemoryState.APPROVED],
		});
		const started = await owner.sessions.startSession({ project: "budget-count" });
		expect(counts.budget).toMatchObject({
			count: maxCount,
			bytes: indexBytes("topic", 2, maxCount + 1, "Short topic."),
			maxCount,
			maxBytes,
			omitted: 2,
		});
		expect(started.memories?.entries).toHaveLength(maxCount);
		expect(started.memories?.entries[0].slug).toBe(`topic-${maxCount + 1}`);
		expect(started.memories?.omitted).toBe(2);
		expect(started.memories?.totalApproved).toBe(maxCount + 2);
		expect(started.reminder).toContain("omitted 2 memory summaries");
		expect(started.reminder).toContain("recommend memory cleanup");
		const quiet = await owner.sessions.startSession({
			id: started.id,
			resume: true,
			omitMemories: true,
		});
		expect(quiet.reminder).not.toContain("recommend memory cleanup");

		// Fixed-width slugs and multibyte summaries make the byte limit independent of the count limit.
		const summary = "é".repeat(140);
		const entryBytes = new TextEncoder().encode(`long-000: ${summary}`).length;
		const fit = Math.floor(maxBytes / entryBytes);
		for (let i = 0; i < fit + 1; i++) {
			await save("budget-bytes", `long-${String(i).padStart(3, "0")}`, summary);
		}
		const bytes = await owner.memories.listMemories({
			projectScope: { case: "project", value: "budget-bytes" },
			states: [MemoryState.APPROVED],
			limit: 1,
		});
		const full = await owner.sessions.startSession({ project: "budget-bytes" });
		const resumed = await owner.sessions.startSession({ id: full.id, resume: true });
		expect(bytes.budget).toMatchObject({ count: fit, bytes: fit * entryBytes, omitted: 1 });
		expect(resumed.memories?.entries).toHaveLength(fit);
		expect(resumed.memories?.omitted).toBe(1);
		expect(resumed.reminder).toContain("omitted 1 memory summary");
		expect(resumed.reminder).toContain("recommend memory cleanup");

		// The budget describes the session start, not the listing's filters, and a
		// listing with no single project reports global alone.
		const filtered = await owner.memories.listMemories({
			projectScope: { case: "project", value: "budget-bytes" },
			states: [MemoryState.ARCHIVED],
			query: "no-such-memory",
		});
		expect(filtered.memories).toEqual([]);
		expect(filtered.budget).toEqual(bytes.budget);
		const all = await owner.memories.listMemories({
			projectScope: { case: "allProjects", value: true },
		});
		const global = await owner.memories.listMemories({ scope: MemoryScope.GLOBAL });
		expect(all.budget).toEqual(global.budget);
	});

	it("keeps built-in skills out of the stored skills RPC", async () => {
		await expect(ownerClients().skills.listSkills({ scope: SkillScope.BUILTIN })).rejects.toThrow(
			"built-in skills are compiled into the hotbed CLI, not stored on the controller",
		);
	});

	it("supports MemoryService auto-approval, full editing, promoting to global, superseding, removal, and session recall", async () => {
		const owner = ownerClients();
		await owner.cluster.addProject({
			name: "mem-proj",
			repos: ["github.com/org/mem-proj", "github.com/org/mem-extra"],
		});
		await owner.cluster.addProject({ name: "other-proj", repos: ["github.com/org/other-proj"] });
		const s1 = await owner.sessions.startSession({ project: "mem-proj" });

		// Agent saves a global memory and a project one — both are auto-approved immediately.
		const m1 = await owner.memories.proposeMemory({
			sessionId: s1.id,
			global: true,
			content: {
				slug: "use-neon",
				title: "Subagent model",
				summary: "Use gemini-4-neon for subagents.",
				body: "Use gemini-4-neon for every subagent unless the user names another model.",
				tags: ["subagents", "models"],
			},
			rationale: "user preference",
		});
		expect(m1.state).toBe(MemoryState.APPROVED);
		expect(m1.scope).toBe(MemoryScope.GLOBAL);
		expect(m1.reminder).toBeUndefined();

		const m2 = await owner.memories.proposeMemory({
			sessionId: s1.id,
			repo: "github.com/org/mem-proj",
			content: {
				slug: "build-tips",
				title: "Build tips",
				summary: "Build tips for mem-proj",
				body: "Always run pnpm build first.",
				tags: ["build"],
			},
			rationale: "discovered during build",
		});
		expect(m2.state).toBe(MemoryState.APPROVED);
		expect(m2.project).toBe("mem-proj");
		expect(m2.repo).toBe("github.com/org/mem-proj");

		// Snapshot reports 0 pending memories.
		const snap = await owner.cluster.getSnapshot({});
		expect(snap.pendingMemories).toBe(0);
		expect(snap.globalPendingMemories).toBe(0);

		// New session immediately lists both summaries (newest first), without
		// their bodies, plus the memory-saving reminder.
		const s2 = await owner.sessions.startSession({ project: "mem-proj" });
		expect(
			s2.memories?.entries.map((e) => ({ slug: e.slug, summary: e.summary, project: e.project })),
		).toEqual([
			{ slug: "build-tips", summary: "Build tips for mem-proj", project: "mem-proj" },
			{ slug: "use-neon", summary: "Use gemini-4-neon for subagents.", project: "" },
		]);
		expect(s2.memories?.totalApproved).toBe(2);
		expect(s2.reminder).toContain("hotbed memory add");

		// Every memory needs a summary and a body.
		await expect(
			owner.memories.proposeMemory({
				sessionId: s1.id,
				rationale: "testing a memory without a body",
				content: { slug: "no-body", summary: "A summary alone is not a memory." },
			}),
		).rejects.toThrow(/body is required/);
		await expect(
			owner.memories.proposeMemory({
				sessionId: s1.id,
				rationale: "testing a memory without a summary",
				content: { slug: "no-summary", body: "A body alone is not listed anywhere." },
			}),
		).rejects.toThrow(/summary is required/);
		await expect(
			owner.memories.proposeMemory({
				sessionId: s1.id,
				rationale: "testing a long summary",
				content: { slug: "long-summary", summary: "x".repeat(281), body: "details" },
			}),
		).rejects.toThrow(/summary is 281 characters \(max 280\)/);

		// Ending a session returns a wrap-up memory reminder.
		const sEnd = await owner.sessions.startSession({ project: "mem-proj" });
		const sEnded = await owner.sessions.endSession({ id: sEnd.id });
		expect(sEnded.reminder).toContain("hotbed memory add");

		// Editing content on a project memory without passing repo preserves its repo!
		const m2Edited = await owner.memories.reviseMemory({
			id: m2.id,
			project: "mem-proj",
			content: { summary: "Updated build tips for mem-proj" },
		});
		expect(m2Edited.repo).toBe("github.com/org/mem-proj");
		expect(m2Edited.content?.summary).toBe("Updated build tips for mem-proj");
		expect(m2Edited.content?.body).toBe("Always run pnpm build first.");

		// Editing can change repo, clear repo, edit/clear rationale, and replace/clear title and tags.
		const m2RepoChanged = await owner.memories.reviseMemory({
			id: m2.id,
			repo: "github.com/org/mem-extra",
			rationale: "updated rationale",
		});
		expect(m2RepoChanged.repo).toBe("github.com/org/mem-extra");
		expect(m2RepoChanged.provenance?.rationale).toBe("updated rationale");

		const m1Cleared = await owner.memories.reviseMemory({
			id: m1.id,
			replaceContent: true,
			content: {
				slug: "use-neon",
				title: "",
				summary: "Use gemini-4-neon for subagents (edited).",
				body: "Use gemini-4-neon for subagents.",
				tags: [],
			},
			rationale: "",
		});
		expect(m1Cleared.content?.title).toBe("");
		expect(m1Cleared.content?.body).toBe("Use gemini-4-neon for subagents.");
		expect(m1Cleared.content?.tags).toEqual([]);
		expect(m1Cleared.provenance?.rationale).toBe("");

		// Promote project-specific m2 to global — clears project & repo, records "promoted", visible in other-proj!
		const m2Promoted = await owner.memories.reviseMemory({
			id: m2.id,
			global: true,
		});
		expect(m2Promoted.scope).toBe(MemoryScope.GLOBAL);
		expect(m2Promoted.project).toBe("");
		expect(m2Promoted.repo).toBe("");

		const m2Shown = await owner.memories.showMemory({ ref: String(m2.id) });
		expect(m2Shown.history.some((h) => h.what === "promoted")).toBe(true);

		// Promoting a project memory whose slug collides with an existing global memory fails with conflict,
		// and succeeds when renamed in the same edit call.
		const mCollide = await owner.memories.proposeMemory({
			sessionId: s1.id,
			rationale: "testing slug collision on promote",
			content: {
				slug: "build-tips",
				summary: "Project-specific build tips colliding with global",
				body: "details",
			},
		});
		await expect(owner.memories.reviseMemory({ id: mCollide.id, global: true })).rejects.toThrow(
			/already uses slug/,
		);
		const mCollidePromoted = await owner.memories.reviseMemory({
			id: mCollide.id,
			global: true,
			content: { slug: "build-tips-extra" },
		});
		expect(mCollidePromoted.scope).toBe(MemoryScope.GLOBAL);
		expect(mCollidePromoted.content?.slug).toBe("build-tips-extra");
		await owner.memories.deleteMemory({ id: mCollide.id });

		// Agent archiving requires a reason; archiving, editing while archived, and restoring works cleanly.
		await expect(owner.memories.archiveMemory({ id: m2.id, sessionId: s2.id })).rejects.toThrow(
			/--reason/,
		);
		const m2Arch = await owner.memories.archiveMemory({
			id: m2.id,
			sessionId: s2.id,
			reason: "temp",
		});
		expect(m2Arch.state).toBe(MemoryState.ARCHIVED);
		expect(m2Arch.archived?.reason).toBe("temp");
		const m2ArchEdited = await owner.memories.reviseMemory({
			id: m2.id,
			content: { summary: "Updated while archived" },
		});
		expect(m2ArchEdited.content?.summary).toBe("Updated while archived");
		const m2Restored = await owner.memories.restoreMemory({ id: m2.id });
		expect(m2Restored.state).toBe(MemoryState.APPROVED);

		const sOther = await owner.sessions.startSession({ project: "other-proj" });
		expect(sOther.memories?.entries.map((e) => e.slug)).toEqual(["build-tips", "use-neon"]);

		// Agent proposing a memory without rationale is rejected.
		await expect(
			owner.memories.proposeMemory({
				sessionId: s2.id,
				global: true,
				content: {
					slug: "missing-rationale",
					summary: "Should fail without rationale.",
					body: "details",
				},
			}),
		).rejects.toThrow(/--rationale/);

		// Supersede m1 immediately with a refined version.
		const m3 = await owner.memories.proposeMemory({
			sessionId: s2.id,
			global: true,
			supersedesIds: [m1.id],
			rationale: "User asked to clarify high tier",
			content: {
				slug: "use-neon",
				summary: "Use gemini-4-neon (high) for subagents.",
				body: "Use gemini-4-neon at its high tier for every subagent.",
			},
		});
		expect(m3.state).toBe(MemoryState.APPROVED);
		const oldM1 = await owner.memories.showMemory({ ref: String(m1.id) });
		expect(oldM1.state).toBe(MemoryState.SUPERSEDED);
		expect(oldM1.supersededBy).toBe(m3.id);

		// GetMemories resolves slug to m3 and fetches full body for build-tips,
		// omitting rationale/reason metadata from read context (while showMemory retains it).
		const fetched = await owner.memories.getMemories({
			project: "mem-proj",
			refs: ["use-neon", "build-tips"],
		});
		expect(fetched.memories.map((m) => m.id)).toEqual([m3.id, m2.id]);
		expect(fetched.memories[1].content?.body).toContain("pnpm build");
		expect(fetched.memories[0].provenance?.rationale).toBe("");
		expect(fetched.memories[0].proposed?.reason).toBe("");
		const shownM3 = await owner.memories.showMemory({ ref: String(m3.id) });
		expect(shownM3.provenance?.rationale).toBe("User asked to clarify high tier");

		// Permanently remove m2 — it disappears completely and is no longer returned on session start.
		const deleted = await owner.memories.deleteMemory({ id: m2.id });
		expect(deleted.id).toBe(m2.id);
		await expect(owner.memories.showMemory({ ref: String(m2.id) })).rejects.toThrow();

		const sAfterDelete = await owner.sessions.startSession({ project: "other-proj" });
		expect(sAfterDelete.memories?.entries.map((e) => e.slug)).toEqual(["use-neon"]);
	});
});

describe("BuildDistributor pinned controller version and placement semantics", () => {
	function releaseStore() {
		const kvData = new Map<string, string>();
		return {
			values: () => Array.from(kvData.values()),
			get: (k: string) => kvData.get(k) ?? null,
			set: (k: string, v: string) => {
				kvData.set(k, v);
			},
		};
	}

	it("keeps the harness release pin across cold restarts and partial updates", async () => {
		const { BuildDistributor } = await import("../src/builds.ts");
		const kv = releaseStore();
		const env = { TEST_HARNESS: "1" };
		const sum = "a".repeat(64);
		new BuildDistributor(env, kv).setTestConfig({
			controllerBuild: 12,
			controllerCommit: "abc123",
			controllerSha256Sums: `${sum}  hotbed-linux-amd64`,
			updatesRepo: "example/demo",
			updatesDownloadBase: "https://downloads.example",
			updatesToken: "test-only",
		});
		expect(kv.values().join("")).not.toContain("test-only");
		new BuildDistributor(env, kv).setTestConfig({ controllerCommit: "def456" });
		const restarted = new BuildDistributor(env, kv);
		expect(restarted.pinnedBuildNumber()).toBe(12);
		expect(restarted.controllerCommit()).toBe("def456");
		expect(restarted.buildFor("linux", "amd64")).toMatchObject({
			number: 12n,
			sha256: sum,
			downloadUrl:
				"https://downloads.example/example/demo/releases/download/build-12/hotbed-linux-amd64",
		});
		expect(new BuildDistributor({ CONTROLLER_BUILD_NUMBER: "15" }, kv).pinnedBuildNumber()).toBe(
			15,
		);
	});

	it("serves mock binaries after a cold controller restart", async () => {
		const { BuildDistributor } = await import("../src/builds.ts");
		const kv = releaseStore();
		const name = "hotbed-linux-amd64";
		const initial = new BuildDistributor({}, kv);
		initial.setTestConfig({
			mockBuild: {
				number: 7,
				assets: { [name]: { sha256: "a".repeat(64), contentBase64: "AP8=" } },
			},
		});
		// A new DO has only SQLite state, without the harness's in-memory overrides.
		const restarted = new BuildDistributor({}, kv);
		expect(restarted.currentBuildNumber()).toBe(7);
		const response = await restarted.serveAsset(7, name);
		expect(response.status).toBe(200);
		expect(new Uint8Array(await response.arrayBuffer())).toEqual(new Uint8Array([0, 255]));
		restarted.setTestConfig({ clearBuild: true });
		expect((await new BuildDistributor({}, kv).serveAsset(7, name)).status).toBe(404);
	});

	it("knows its own compiled/configured version, emits direct GitHub downloadUrl, and ignores stale SQLite cache", async () => {
		const { BuildDistributor } = await import("../src/builds.ts");
		const { buildCandidates, chooseCandidate } = await import("../src/placement.ts");
		const kv = releaseStore();
		// Seed a stale SQLite cache from an older build 170.
		kv.set(
			"github_latest_release",
			JSON.stringify({
				buildNumber: 170,
				tag: "build-170",
				fetchedAt: Date.now(),
				assets: {
					"hotbed-linux-amd64": { sha256: "oldsum", downloadUrl: "", apiUrl: "" },
				},
			}),
		);

		const amd64Sum = "a".repeat(64);
		const arm64Sum = "b".repeat(64);
		const darwinSum = "c".repeat(64);
		const guestdSum = "d".repeat(64);
		const dist = new BuildDistributor(
			{
				UPDATES_REPO: "semistrict/hotbed",
				CONTROLLER_BUILD_NUMBER: "172",
				CONTROLLER_GIT_COMMIT: "749b28361a430fa6f386ce3b838dfa0c92769954",
				CONTROLLER_BUILD_SHA256SUMS: [
					`${amd64Sum}  hotbed-linux-amd64`,
					`${arm64Sum}  hotbed-linux-arm64`,
					`${darwinSum}  hotbed-darwin-arm64`,
					`${guestdSum}  hotbed-guestd-linux-arm64`,
				].join("\n"),
			},
			kv,
		);

		expect(dist.pinnedBuildNumber()).toBe(172);
		expect(dist.currentBuildNumber()).toBe(172);
		expect(dist.controllerCommit()).toBe("749b28361a430fa6f386ce3b838dfa0c92769954");
		expect(dist.versionString()).toBe("build 172 (749b28361a43)");
		expect(dist.needsImmediateRefresh(Date.now())).toBe(false);
		expect(dist.needsBackgroundRefresh()).toBe(false);

		const b = dist.buildFor("linux", "amd64");
		expect(b).toBeDefined();
		expect(b!.number).toBe(172n);
		expect(b!.sha256).toBe(amd64Sum);
		expect(b!.path).toBe("/builds/172/hotbed-linux-amd64");
		expect(b!.downloadUrl).toBe(
			"https://github.com/semistrict/hotbed/releases/download/build-172/hotbed-linux-amd64",
		);

		// A Mac's worker gets the darwin build, and the Linux hotbed-guestd its
		// VMs boot.
		const mac = dist.buildFor("darwin", "arm64");
		expect(mac!.sha256).toBe(darwinSum);
		expect(mac!.path).toBe("/builds/172/hotbed-darwin-arm64");
		expect(mac!.guestd!.sha256).toBe(guestdSum);
		expect(mac!.guestd!.path).toBe("/builds/172/hotbed-guestd-linux-arm64");

		// Without baked sums, stale cache (build 170) is ignored for pinned build 172 and triggers immediate refresh.
		const unbaked = new BuildDistributor(
			{
				UPDATES_REPO: "semistrict/hotbed",
				CONTROLLER_BUILD_NUMBER: "172",
				CONTROLLER_GIT_COMMIT: "749b28361a430fa6f386ce3b838dfa0c92769954",
			},
			kv,
		);
		expect(unbaked.currentBuildNumber()).toBe(172);
		expect(unbaked.versionString()).toBe("build 172 (749b28361a43)");
		expect(unbaked.buildFor("linux", "amd64")).toBeUndefined();
		expect(unbaked.needsImmediateRefresh(Date.now())).toBe(true);
		expect(unbaked.needsBackgroundRefresh()).toBe(true);

		// Placement takes a node whatever its build: one behind the controller's
		// upgrades only once idle, and new work must not wait on that (issue 58).
		const makeView = (id: string, hostname: string, version: string, runtimes = ["vm"]) => ({
			node: {
				id,
				hostname,
				online: true,
			} as never,
			online: true,
			bases: [],
			workspaces: [],
			commands: [],
			hb: create(HeartbeatRequestSchema, {
				resources: create(ResourcesSchema, {
					arch: "amd64",
					cpus: 8,
					memoryBytes: BigInt(16 * 1024 ** 3),
					version,
					runtimes,
				}),
			}),
		});

		const cs = buildCandidates(
			[
				makeView("n-old", "old-worker", "build 171 (deadbeef1234)"),
				makeView("n-same", "same-worker", "build 172 (749b28361a43)"),
				makeView("n-newer", "newer-worker", "build 173 (cafebabe5678)"),
				makeView("n-unhealthy", "unhealthy-worker", "build 173 (cafebabe5678)", []),
			],
			"app",
			new Map(),
		);

		const pickNewer = chooseCandidate(
			[cs.find((c) => c.host === "newer-worker")!],
			undefined,
			[],
			true,
		);
		expect(pickNewer.err).toBeUndefined();
		expect(pickNewer.chosen?.host).toBe("newer-worker");

		const pickUnhealthy = chooseCandidate(
			[cs.find((c) => c.host === "unhealthy-worker")!],
			undefined,
			[],
			true,
		);
		expect(pickUnhealthy.err).toBeDefined();
		expect(pickUnhealthy.err?.message).toContain("has no available runtimes");

		const pickOld = chooseCandidate(
			[cs.find((c) => c.host === "old-worker")!],
			undefined,
			[],
			true,
		);
		expect(pickOld.err).toBeUndefined();
		expect(pickOld.chosen?.host).toBe("old-worker");

		// Placement steers new work away from a node with parked commands even
		// when it is not currently holding and has low CPU busy.
		const busyParked = makeView("n-parked", "parked-worker", "build 172 (749b28361a43)");
		busyParked.commands = [
			{ id: "c1", state: CommandState.PARKED } as never,
			{ id: "c2", state: CommandState.PARKED } as never,
		];
		const cleanNode = makeView("n-clean", "clean-worker", "build 172 (749b28361a43)");
		const csParked = buildCandidates(
			[busyParked, cleanNode],
			"app",
			new Map([["n-parked", { id: "ws-existing", state: WorkspaceState.ACTIVE }]]),
		);
		const pickedClean = chooseCandidate(csParked, undefined, [], true);
		expect(pickedClean.err).toBeUndefined();
		expect(pickedClean.chosen?.host).toBe("clean-worker");

		// Private repos (GITHUB_TOKEN set) omit direct downloadUrl so clients use /builds/ proxy,
		// and force-refresh on a baked pinned build returns the baked release without calling GitHub.
		const priv = new BuildDistributor(
			{
				UPDATES_REPO: "semistrict/hotbed",
				GITHUB_TOKEN: "ghp_private_repo_token",
				UPDATES_API_BASE: "http://127.0.0.1:1",
				CONTROLLER_BUILD_NUMBER: "172",
				CONTROLLER_BUILD_SHA256SUMS: `${amd64Sum}  hotbed-linux-amd64\n`,
			},
			kv,
		);
		const privBuild = priv.buildFor("linux", "amd64");
		expect(privBuild?.downloadUrl).toBe("");
		expect(privBuild?.path).toBe("/builds/172/hotbed-linux-amd64");
		const refreshed = await priv.refreshIfStale(Date.now(), true);
		expect(refreshed?.buildNumber).toBe(172);

		// R2-backed local releases (BUILDS_BUCKET bound, UPDATES_REPO unset) omit GitHub
		// downloadUrl and serve /builds/ and /artifacts/ straight from R2 without GitHub.
		const r2Bucket = env.BUILDS_BUCKET;
		const r2Bin = new TextEncoder().encode("r2-local-build-533-binary");
		const r2Cladefs = new TextEncoder().encode("r2-cladefs-machined-binary");
		await r2Bucket.put("builds/533/hotbed-linux-amd64", r2Bin);
		await r2Bucket.put("artifacts/cladefs/cladefs-test1234/machined-linux-amd64", r2Cladefs);

		const r2Dist = new BuildDistributor(
			{
				UPDATES_REPO: "",
				BUILDS_BUCKET: r2Bucket,
				CONTROLLER_BUILD_NUMBER: "533",
				CONTROLLER_BUILD_SHA256SUMS: [
					`${amd64Sum}  hotbed-linux-amd64`,
					`${guestdSum}  hotbed-guestd-linux-arm64`,
				].join("\n"),
			},
			kv,
		);
		const r2Build = r2Dist.buildFor("linux", "amd64");
		expect(r2Build?.downloadUrl).toBe("");
		expect(r2Build?.path).toBe("/builds/533/hotbed-linux-amd64");
		expect(r2Dist.needsImmediateRefresh(Date.now())).toBe(false);
		expect(r2Dist.needsBackgroundRefresh()).toBe(false);

		const servedHead = await r2Dist.serveAsset(533, "hotbed-linux-amd64", "HEAD");
		expect(servedHead.status).toBe(200);
		expect(servedHead.headers.get("Content-Length")).toBe(String(r2Bin.byteLength));
		const servedGet = await r2Dist.serveAsset(533, "hotbed-linux-amd64", "GET");
		expect(servedGet.status).toBe(200);
		expect(await servedGet.text()).toBe("r2-local-build-533-binary");

		// /artifacts/ route requires auth (owner, worker, or join token) and validates key paths.
		const unauthArt = await SELF.fetch(
			"https://controller.test/artifacts/cladefs/cladefs-test1234/machined-linux-amd64",
		);
		expect(unauthArt.status).toBe(403);

		const joinArt = await SELF.fetch(
			"https://controller.test/artifacts/cladefs/cladefs-test1234/machined-linux-amd64",
			{ headers: { Authorization: `Bearer ${JOIN_TOKEN}` } },
		);
		expect(joinArt.status).toBe(200);
		expect(await joinArt.text()).toBe("r2-cladefs-machined-binary");

		const headArt = await SELF.fetch(
			"https://controller.test/artifacts/cladefs/cladefs-test1234/machined-linux-amd64",
			{ method: "HEAD", headers: { Authorization: `Bearer ${OWNER_TOKEN}` } },
		);
		expect(headArt.status).toBe(200);
		expect(headArt.headers.get("Content-Length")).toBe(String(r2Cladefs.byteLength));

		const badPathArt = await SELF.fetch(
			"https://controller.test/artifacts/cladefs/..%2Fsecret/machined",
			{ headers: { Authorization: `Bearer ${OWNER_TOKEN}` } },
		);
		expect(badPathArt.status).toBe(404);

		// /artifacts/ writes require org-admin auth (join token / unauthenticated rejected)
		// and support both single-shot PUT and R2 multipart upload for >100 MiB binaries.
		const joinPut = await SELF.fetch(
			"https://controller.test/artifacts/cladefs/cladefs-test1234/uploaded.bin",
			{
				method: "PUT",
				headers: { Authorization: `Bearer ${JOIN_TOKEN}` },
				body: "nope",
			},
		);
		expect(joinPut.status).toBe(401);

		const singlePut = await SELF.fetch(
			"https://controller.test/artifacts/cladefs/cladefs-test1234/uploaded.bin",
			{
				method: "PUT",
				headers: { Authorization: `Bearer ${OWNER_TOKEN}` },
				body: "single-put-payload",
			},
		);
		expect(singlePut.status).toBe(201);
		const readSingle = await SELF.fetch(
			"https://controller.test/artifacts/cladefs/cladefs-test1234/uploaded.bin",
			{ headers: { Authorization: `Bearer ${JOIN_TOKEN}` } },
		);
		expect(readSingle.status).toBe(200);
		expect(await readSingle.text()).toBe("single-put-payload");

		const startMp = await SELF.fetch(
			"https://controller.test/artifacts/cladefs/cladefs-test1234/multipart.bin?uploads",
			{ method: "POST", headers: { Authorization: `Bearer ${OWNER_TOKEN}` } },
		);
		expect(startMp.status).toBe(201);
		const { uploadId } = (await startMp.json()) as { uploadId: string };
		expect(uploadId).toBeTruthy();

		const partRes = await SELF.fetch(
			`https://controller.test/artifacts/cladefs/cladefs-test1234/multipart.bin?uploadId=${encodeURIComponent(uploadId)}&partNumber=1`,
			{
				method: "PUT",
				headers: { Authorization: `Bearer ${OWNER_TOKEN}` },
				body: "multipart-chunk-payload",
			},
		);
		expect(partRes.status).toBe(200);
		const partMeta = (await partRes.json()) as { partNumber: number; etag: string };

		const doneMp = await SELF.fetch(
			`https://controller.test/artifacts/cladefs/cladefs-test1234/multipart.bin?uploadId=${encodeURIComponent(uploadId)}`,
			{
				method: "POST",
				headers: {
					Authorization: `Bearer ${OWNER_TOKEN}`,
					"Content-Type": "application/json",
				},
				body: JSON.stringify({ parts: [{ partNumber: partMeta.partNumber, etag: partMeta.etag }] }),
			},
		);
		expect(doneMp.status).toBe(200);

		const readMp = await SELF.fetch(
			"https://controller.test/artifacts/cladefs/cladefs-test1234/multipart.bin",
			{ headers: { Authorization: `Bearer ${JOIN_TOKEN}` } },
		);
		expect(readMp.status).toBe(200);
		expect(await readMp.text()).toBe("multipart-chunk-payload");
	});
});

describe("Security, cron, daemon logs, tunnel, and workspace regression tests", () => {
	it("pins worker-token hostname, blocks JOIN_TOKEN on /ws/worker", async () => {
		const owner = ownerClients();
		const mintA = await SELF.fetch("https://controller.test/admin/worker-token", {
			method: "POST",
			headers: {
				Authorization: `Bearer ${OWNER_TOKEN}`,
				"Content-Type": "application/json",
			},
			body: JSON.stringify({ nodeId: "node-iso-a", hostname: "host-a" }),
		});
		expect(mintA.status).toBe(201);
		const { token: tokenA } = (await mintA.json()) as { token: string };

		const joinA = workerClients(JOIN_TOKEN, "node-iso-a", "host-a");
		const joinB = workerClients(JOIN_TOKEN, "node-iso-b", "host-b");
		const jA = await joinA.cluster.join({});
		await joinB.cluster.join({});

		// JOIN_TOKEN must not open /ws/worker and hijack an existing node's tunnel.
		const hijackRes = await SELF.fetch("https://controller.test/ws/worker", {
			headers: {
				Upgrade: "websocket",
				Authorization: `Bearer ${JOIN_TOKEN}`,
				"X-Hotbed-Node-Id": "node-iso-b",
				"X-Hotbed-Host": "host-b",
			},
		});
		expect(hijackRes.status).toBe(403);

		// Project restricted strictly to host-b.
		await owner.cluster.putRepo({
			repo: create(RepoSchema, {
				id: "secret-b",
				url: "https://github.com/example/secret-b.git",
				branch: "main",
			}),
		});
		await owner.cluster.setProjectHosts({ name: "secret-b", hosts: ["host-b"] });

		// Worker A spoofing X-Hotbed-Host: host-b still resolves to DB-bound host-a and does not receive secret-b.
		const spoofedA = workerClients(tokenA, "node-iso-a", "host-b");
		const hbA = await spoofedA.cluster.heartbeat(
			create(HeartbeatRequestSchema, {
				clusterId: jA.clusterId,
				resources: create(ResourcesSchema, {
					arch: "amd64",
					cpus: 4,
					memoryBytes: BigInt(8 * 1024 ** 3),
				}),
			}),
		);
		expect(hbA.projects.map((p) => p.name)).not.toContain("secret-b");
	});

	it("enforces CSRF on POST /auth/logout while allowing top-level GET navigations to Cockpit UI", async () => {
		const loginRes = await SELF.fetch("https://controller.test/auth/login", {
			method: "POST",
			headers: { "Content-Type": "application/json" },
			body: JSON.stringify({ token: OWNER_TOKEN }),
			redirect: "manual",
		});
		const cookieVal = (loginRes.headers.get("Set-Cookie") ?? "").split(";")[0];

		// Cross-site POST /auth/logout is rejected.
		const badLogout = await SELF.fetch("https://controller.test/auth/logout", {
			method: "POST",
			headers: { Cookie: cookieVal, "Sec-Fetch-Site": "cross-site" },
			redirect: "manual",
		});
		expect(badLogout.status).toBe(403);

		// Top-level document navigation to Cockpit UI succeeds (e.g. post Cloudflare Access redirect).
		const navRes = await SELF.fetch("https://controller.test/", {
			headers: {
				Cookie: cookieVal,
				"Sec-Fetch-Site": "cross-site",
				"Sec-Fetch-Mode": "navigate",
				"Sec-Fetch-Dest": "document",
			},
		});
		expect(navRes.status).toBe(200);

		// Non-navigation cross-site fetch to Cockpit UI is still rejected.
		const corsRes = await SELF.fetch("https://controller.test/", {
			headers: {
				Cookie: cookieVal,
				"Sec-Fetch-Site": "cross-site",
				"Sec-Fetch-Mode": "cors",
			},
		});
		expect(corsRes.status).toBe(401);
	});

	it("handles DST spring-forward and DOW 7-7 cleanly in parseCron", async () => {
		const { parseCron } = await import("../src/cron.ts");

		// 2026-03-08 is DST spring-forward in America/New_York (23-hour day).
		// 00:30 on March 9 must NOT be skipped to 2027.
		const march8MidnightEst = Date.parse("2026-03-08T05:00:00Z");
		const dstCron = parseCron("CRON_TZ=America/New_York 30 0 9 3 *", march8MidnightEst);
		const nextMs = dstCron.next(march8MidnightEst);
		expect(nextMs).toBe(Date.parse("2026-03-09T04:30:00Z")); // 2026-03-09 00:30 EDT

		// DOW 7-7 must match Sunday only, not Monday through Saturday.
		const sunCron = parseCron("0 9 * * 7-7", Date.parse("2026-11-23T00:00:00Z"));
		expect([...sunCron.dow]).toEqual([0]);
		const nextSun = sunCron.next(Date.parse("2026-11-23T00:00:00Z")); // Monday Nov 23, 2026
		expect(nextSun).toBe(Date.parse("2026-11-29T09:00:00Z")); // Sunday Nov 29, 2026
	});

	it("filters daemon_logs by query in SQL before applying LIMIT", async () => {
		const { DaemonLogLevel } = await import("../src/gen/hotbed/v1/hotbed_pb.ts");
		const owner = ownerClients();
		const stub = env.CONTROLLER.getByName("default");
		await runInDurableObject(stub, async (_instance, state) => {
			state.storage.sql.exec("DELETE FROM daemon_logs");
			state.storage.sql.exec(
				"INSERT INTO daemon_logs (at, level, msg, attrs_json) VALUES (?, ?, ?, ?)",
				1000,
				DaemonLogLevel.WARN,
				"needle match older",
				"",
			);
			for (let i = 1; i <= 5; i++) {
				state.storage.sql.exec(
					"INSERT INTO daemon_logs (at, level, msg, attrs_json) VALUES (?, ?, ?, ?)",
					1000 + i * 1000,
					DaemonLogLevel.WARN,
					`noise entry ${i}`,
					"",
				);
			}
		});
		const res = await owner.workspaces.getDaemonLogs({
			source: "controller",
			query: "needle",
			limit: 2,
		});
		expect(res.entries.map((e) => e.msg)).toEqual(["needle match older"]);
		expect(res.truncated).toBe(false);
	});

	it("keeps workspace row released for toRelease() when session ends during CreateWorkspace", async () => {
		const owner = ownerClients();
		const worker = workerClients(OWNER_TOKEN, "node-race-ws", "race-ws");
		const joined = await worker.cluster.join({});
		await owner.cluster.putRepo({
			repo: create(RepoSchema, {
				id: "race-demo",
				url: "https://github.com/example/race-demo.git",
				branch: "main",
			}),
		});
		await worker.cluster.heartbeat(
			create(HeartbeatRequestSchema, {
				clusterId: joined.clusterId,
				resources: create(ResourcesSchema, {
					arch: "amd64",
					cpus: 4,
					memoryBytes: BigInt(8 * 1024 ** 3),
					runtimes: ["vm"],
				}),
			}),
		);
		const sess = await owner.sessions.startSession({ project: "race-demo" });

		// Intercept CreateWorkspace, end the session while it is in-flight, and fail ReleaseWorkspace.
		const res = await SELF.fetch("https://controller.test/ws/worker", {
			headers: {
				Upgrade: "websocket",
				Authorization: `Bearer ${OWNER_TOKEN}`,
				"X-Hotbed-Node-Id": "node-race-ws",
				"X-Hotbed-Host": "race-ws",
			},
		});
		expect(res.status).toBe(101);
		const ws = res.webSocket!;
		ws.accept();
		let createdWsId = "";
		ws.addEventListener("message", (ev) => {
			const msg = JSON.parse(String(ev.data)) as TunnelDownMessage;
			if (msg.type !== "rpc_req") return;
			if (msg.procedure === "/hotbed.v1.WorkspaceService/CreateWorkspace") {
				const req = fromBinary(CreateWorkspaceRequestSchema, decodeBase64(msg.body));
				createdWsId = req.id;
				void owner.sessions.endSession({ id: sess.id }).then(() => {
					const reply = encodeProto(
						WorkspaceSchema,
						create(WorkspaceSchema, {
							id: req.id,
							project: "race-demo",
							sessionId: sess.id,
							node: "race-ws",
							state: WorkspaceState.ACTIVE,
							createdAt: BigInt(Date.now()),
						}),
					);
					ws.send(
						JSON.stringify({
							type: "rpc_msg",
							id: msg.id,
							body: encodeBase64(reply),
						} satisfies TunnelUpMessage),
					);
				});
				return;
			}
			if (msg.procedure === "/hotbed.v1.WorkspaceService/ReleaseWorkspace") {
				ws.send(
					JSON.stringify({
						type: "rpc_err",
						id: msg.id,
						code: "WORKER_UNREACHABLE",
						message: "simulated transient release failure",
						retryable: true,
					} satisfies TunnelUpMessage),
				);
			}
		});

		try {
			await expect(
				owner.workspaces.createWorkspace({
					sessionId: sess.id,
				}),
			).rejects.toThrow(/ended/);

			expect(createdWsId).not.toBe("");

			// Worker reports the workspace in its checkpoint; heartbeat must instruct it to release createdWsId.
			await worker.cluster.pushEvents({
				clusterId: joined.clusterId,
				epoch: "race-e1",
				checkpoint: {
					seq: 1n,
					bases: [],
					workspaces: [
						create(WorkspaceSchema, {
							id: createdWsId,
							project: "race-demo",
							sessionId: sess.id,
							node: "race-ws",
							state: WorkspaceState.ACTIVE,
							createdAt: BigInt(Date.now()),
						}),
					],
					commands: [],
				},
			});
			const hb = await worker.cluster.heartbeat(
				create(HeartbeatRequestSchema, {
					clusterId: joined.clusterId,
					resources: create(ResourcesSchema, {
						arch: "amd64",
						cpus: 4,
						memoryBytes: BigInt(8 * 1024 ** 3),
					}),
				}),
			);
			expect(hb.release).toContain(createdWsId);
		} finally {
			ws.close(1000, "done");
		}
	});

	it("rejects malformed base64 tunnel frames cleanly instead of stranding unary RPCs", async () => {
		const owner = ownerClients();
		const worker = workerClients(OWNER_TOKEN, "node-badb64", "badb64");
		const joined = await worker.cluster.join({});
		await owner.cluster.putRepo({
			repo: create(RepoSchema, {
				id: "badb64-demo",
				url: "https://github.com/example/badb64-demo.git",
				branch: "main",
			}),
		});
		await worker.cluster.heartbeat(
			create(HeartbeatRequestSchema, {
				clusterId: joined.clusterId,
				resources: create(ResourcesSchema, {
					arch: "amd64",
					cpus: 4,
					memoryBytes: BigInt(8 * 1024 ** 3),
					runtimes: ["vm"],
				}),
			}),
		);
		const sess = await owner.sessions.startSession({ project: "badb64-demo" });

		// Connect a mock tunnel that replies with invalid base64 to CreateWorkspace.
		const res = await SELF.fetch("https://controller.test/ws/worker", {
			headers: {
				Upgrade: "websocket",
				Authorization: `Bearer ${OWNER_TOKEN}`,
				"X-Hotbed-Node-Id": "node-badb64",
				"X-Hotbed-Host": "badb64",
			},
		});
		expect(res.status).toBe(101);
		const ws = res.webSocket!;
		ws.accept();
		ws.addEventListener("message", (ev) => {
			const msg = JSON.parse(String(ev.data)) as TunnelDownMessage;
			if (msg.type === "rpc_req") {
				ws.send(
					JSON.stringify({
						type: "rpc_msg",
						id: msg.id,
						body: "!!!not-valid-base64!!!",
					} satisfies TunnelUpMessage),
				);
			}
		});
		try {
			await expect(
				owner.workspaces.createWorkspace({
					sessionId: sess.id,
				}),
			).rejects.toThrow(/invalid base64 payload/);
		} finally {
			ws.close(1000, "done");
		}
	});

	it("computes R2 upload/download rates, 24h rollups, and restart deltas without first-sample spikes", async () => {
		const { buildSeries } = await import("../src/series.ts");
		const now = 1_760_000_000_000;
		const base = {
			node: "n1",
			cpu: 0.2,
			memory: 0.5,
			psi: 0,
			cpuPsi: 0,
			holding: false,
			running: 0,
			queued: 0,
			parked: 0,
			oom: 0,
		};
		const samples = [
			// Pre-upgrade sample (no R2 counters).
			{
				...base,
				t: now - 30_000,
				r2Up: 0,
				r2Down: 0,
				r2Puts: 0,
				r2Gets: 0,
				r2Fails: 0,
				r2WaitNs: 0,
				peerGiven: 0,
				peerServed: 0,
				peerGivenBytes: 0,
				peerServedBytes: 0,
			},
			// First R2 sample carries existing since-boot totals: must establish baseline with 0 delta.
			{
				...base,
				t: now - 20_000,
				r2Up: 20_000_000,
				r2Down: 5_000_000,
				r2Puts: 100,
				r2Gets: 50,
				r2Fails: 0,
				r2WaitNs: 1_000_000_000,
				peerGiven: 1000,
				peerServed: 200,
				peerGivenBytes: 8_000_000,
				peerServedBytes: 1_600_000,
			},
			// 10 seconds later: +10 MiB up, +2 MiB down, +10 puts, +4 gets, +1 fail, +500 ms commit wait,
			// +100 parts (1 MB) from peers, +30 (300 KB) served to peers.
			{
				...base,
				t: now - 10_000,
				r2Up: 30_000_000,
				r2Down: 7_000_000,
				r2Puts: 110,
				r2Gets: 54,
				r2Fails: 1,
				r2WaitNs: 1_500_000_000,
				peerGiven: 1100,
				peerServed: 230,
				peerGivenBytes: 9_000_000,
				peerServedBytes: 1_900_000,
			},
			// Daemon restarted and uploaded 4 MiB more in 10s.
			{
				...base,
				t: now,
				r2Up: 4_000_000,
				r2Down: 1_000_000,
				r2Puts: 5,
				r2Gets: 2,
				r2Fails: 0,
				r2WaitNs: 0,
				peerGiven: 40,
				peerServed: 10,
				peerGivenBytes: 400_000,
				peerServedBytes: 100_000,
			},
		];
		const { series, nodeHourly, r2Totals } = buildSeries(samples, now);
		expect(r2Totals.up).toBe(14_000_000);
		expect(r2Totals.down).toBe(3_000_000);
		expect(r2Totals.puts).toBe(15);
		expect(r2Totals.gets).toBe(6);
		expect(r2Totals.fails).toBe(1);
		expect(r2Totals.waitNs).toBe(500_000_000);
		expect(r2Totals.peerGiven).toBe(140);
		expect(r2Totals.peerServed).toBe(40);
		expect(r2Totals.peerGivenBytes).toBe(1_400_000);
		expect(r2Totals.peerServedBytes).toBe(400_000);

		const pts = series.n1.samples;
		expect(pts).toHaveLength(4);
		expect(pts[1].uploadBytesPerSec).toBe(0);
		expect(pts[2].uploadBytesPerSec).toBeCloseTo(1_000_000, 1);
		expect(pts[2].downloadBytesPerSec).toBeCloseTo(200_000, 1);
		expect(pts[2].commitWaitMsPerSec).toBeCloseTo(50, 1);
		expect(pts[2].peerPartsGivenPerSec).toBeCloseTo(10, 5);
		expect(pts[2].peerPartsServedPerSec).toBeCloseTo(3, 5);
		expect(pts[2].r2GetsPerSec).toBeCloseTo(0.4, 5);
		expect(pts[2].peerGivenBytesPerSec).toBeCloseTo(100_000, 1);
		expect(pts[2].peerServedBytesPerSec).toBeCloseTo(30_000, 1);
		expect(pts[1].peerPartsGivenPerSec).toBe(0);
		expect(pts[3].uploadBytesPerSec).toBeCloseTo(400_000, 1);

		const hourSumUp = nodeHourly.n1.hours.reduce((acc, h) => acc + Number(h.uploadBytes), 0);
		expect(hourSumUp).toBe(14_000_000);
	});

	it("hands each worker the build for its own OS, a Mac the darwin binary with the Linux guestd", async () => {
		const linuxSha = "d".repeat(64);
		const darwinSha = "e".repeat(64);
		const guestdSha = "f".repeat(64);
		const stub = env.CONTROLLER.get(env.CONTROLLER.idFromName("default"));
		await runInDurableObject(stub, async (instance) => {
			// eslint-disable-next-line @typescript-eslint/no-explicit-any
			(instance as any).builds.setTestConfig({
				updatesRepo: "semistrict/hotbed",
				updatesToken: "",
				controllerBuild: 179,
				controllerSha256Sums: [
					`${linuxSha}  hotbed-linux-arm64`,
					`${darwinSha}  hotbed-darwin-arm64`,
					`${guestdSha}  hotbed-guestd-linux-arm64`,
				].join("\n"),
			});
		});
		const beat = async (nodeId: string, host: string, resources: object) => {
			const w = workerClients(OWNER_TOKEN, nodeId, host);
			const joined = await w.cluster.join({});
			const wt = workerClients(joined.workerToken || OWNER_TOKEN, nodeId, host);
			const hb = await wt.cluster.heartbeat(
				create(HeartbeatRequestSchema, {
					clusterId: joined.clusterId,
					resources: create(ResourcesSchema, { arch: "arm64", cpus: 8, ...resources }),
				}),
			);
			return hb.build;
		};

		const mac = await beat("node-os-mac", "mac-os", { os: "darwin", kernel: "Darwin 27.2.0" });
		expect(mac?.path).toBe("/builds/179/hotbed-darwin-arm64");
		expect(mac?.sha256).toBe(darwinSha);
		expect(mac?.guestd?.path).toBe("/builds/179/hotbed-guestd-linux-arm64");

		// A worker from before Resources.os is a Mac by its kernel.
		const oldMac = await beat("node-os-oldmac", "mac-old", { kernel: "Darwin 27.2.0" });
		expect(oldMac?.path).toBe("/builds/179/hotbed-darwin-arm64");

		const linux = await beat("node-os-linux", "linux-os", {
			os: "linux",
			kernel: "7.2.12-402.asahi.fc45.aarch64+16k",
		});
		expect(linux?.path).toBe("/builds/179/hotbed-linux-arm64");
		expect(linux?.guestd?.path).toBe("/builds/179/hotbed-guestd-linux-arm64");

		const oldLinux = await beat("node-os-oldlinux", "linux-old", { kernel: "7.0.0-44-generic" });
		expect(oldLinux?.path).toBe("/builds/179/hotbed-linux-arm64");
	});

	it("manages centralized worker & VM config, merges into HeartbeatResponse, and attaches Build.guestd", async () => {
		const owner = ownerClients();
		const worker = workerClients(OWNER_TOKEN, "node-cfg-1", "ubu1");
		const joined = await worker.cluster.join({});
		const workerWithToken = workerClients(joined.workerToken || OWNER_TOKEN, "node-cfg-1", "ubu1");
		const kernelSha = "a".repeat(64);
		const guestdSha = "b".repeat(64);
		const hotbedSha = "c".repeat(64);

		// Set cluster-wide defaults with a managed amd64 guest kernel.
		const defCfg = await owner.cluster.setWorkerConfig({
			config: create(WorkerConfigSchema, {
				defaultRuntime: "vm",
				vm: create(WorkerVMConfigSchema, {
					vcpus: 8,
					memMib: 12288,
					cacheType: "Unsafe",
					nofile: 65536n,
					kernels: {
						amd64: create(ManagedArtifactSchema, {
							url: "https://example.com/vmlinux-kvm",
							sha256: kernelSha,
							version: "cladefs-6.12-kvm",
						}),
					},
				}),
			}),
		});
		expect(defCfg.revision).toBe(1n);

		// Per-node override for ubu1 overrides memMib while inheriting vcpus & kernel.
		const nodeCfg = await owner.cluster.setWorkerConfig({
			node: "ubu1",
			config: create(WorkerConfigSchema, {
				vm: create(WorkerVMConfigSchema, {
					enabled: true,
					memMib: 16384,
					cladefsPeerAddr: "100.73.156.10:9185",
				}),
			}),
		});
		expect(nodeCfg.node).toBe("ubu1");
		expect(nodeCfg.revision).toBe(1n);

		// Workers cannot mutate cluster config.
		await expect(
			workerWithToken.cluster.setWorkerConfig({
				node: "ubu1",
				config: create(WorkerConfigSchema, { defaultRuntime: "cladefs" }),
			}),
		).rejects.toThrow(/not authorized|may not modify/);

		// Removed chroot default_runtime is rejected.
		await expect(
			owner.cluster.setWorkerConfig({
				node: "ubu1",
				config: create(WorkerConfigSchema, { defaultRuntime: "chroot" }),
			}),
		).rejects.toThrow(/invalid default_runtime "chroot"/);

		// Configure baked SHA256SUMS including hotbed-guestd-linux-amd64.
		const id = env.CONTROLLER.idFromName("default");
		const stub = env.CONTROLLER.get(id);
		await runInDurableObject(stub, async (instance) => {
			// eslint-disable-next-line @typescript-eslint/no-explicit-any
			(instance as any).builds.setTestConfig({
				updatesRepo: "semistrict/hotbed",
				updatesToken: "",
				controllerBuild: 178,
				controllerSha256Sums: [
					`${hotbedSha}  hotbed-linux-amd64`,
					`${guestdSha}  hotbed-guestd-linux-amd64`,
				].join("\n"),
			});
		});

		// Heartbeat delivers merged effective config AND Build.guestd for linux/amd64.
		const hb = await workerWithToken.cluster.heartbeat(
			create(HeartbeatRequestSchema, {
				clusterId: joined.clusterId,
				resources: create(ResourcesSchema, {
					arch: "amd64",
					cpus: 16,
					memoryBytes: BigInt(27 * 1024 ** 3),
				}),
			}),
		);
		expect(hb.workerConfig?.defaultRuntime).toBe("vm");
		expect(hb.workerConfig?.vm?.enabled).toBe(true);
		expect(hb.workerConfig?.vm?.vcpus).toBe(8);
		expect(hb.workerConfig?.vm?.memMib).toBe(16384);
		expect(hb.workerConfig?.vm?.nofile).toBe(65536n);
		expect(hb.workerConfig?.vm?.kernels?.amd64?.sha256).toBe(kernelSha);
		expect(hb.build?.number).toBe(178n);
		expect(hb.build?.guestd?.sha256).toBe(guestdSha);
		expect(hb.build?.guestd?.url).toBe(
			"https://github.com/semistrict/hotbed/releases/download/build-178/hotbed-guestd-linux-amd64",
		);
		expect(hb.build?.guestd?.path).toBe("/builds/178/hotbed-guestd-linux-amd64");

		// GetWorkerConfig returns defaults, node override, and merged effective view.
		const got = await owner.cluster.getWorkerConfig({ node: "ubu1" });
		expect(got.effective?.vm?.vcpus).toBe(8);
		expect(got.effective?.vm?.memMib).toBe(16384);

		// Delete per-node override and defaults.
		const delNode = await owner.cluster.deleteWorkerConfig({ node: "ubu1" });
		expect(delNode.deleted).toBe(true);
		const delDef = await owner.cluster.deleteWorkerConfig({ defaults: true });
		expect(delDef.deleted).toBe(true);
	});

	it("validates and merges WorkerFreshenConfig and isolates shared_bases by runtime", async () => {
		const owner = ownerClients();

		// 1. WorkerFreshenConfig validation rejects invalid duty cycle and negative seconds.
		await expect(
			owner.cluster.setWorkerConfig({
				config: create(WorkerConfigSchema, {
					freshen: create(WorkerFreshenConfigSchema, { maxDutyCycle: 0 }),
				}),
			}),
		).rejects.toThrow(/max_duty_cycle/);
		await expect(
			owner.cluster.setWorkerConfig({
				config: create(WorkerConfigSchema, {
					freshen: create(WorkerFreshenConfigSchema, { maxDutyCycle: 1.5 }),
				}),
			}),
		).rejects.toThrow(/max_duty_cycle/);
		await expect(
			owner.cluster.setWorkerConfig({
				config: create(WorkerConfigSchema, {
					freshen: create(WorkerFreshenConfigSchema, { minIntervalSeconds: -1 }),
				}),
			}),
		).rejects.toThrow(/min_interval_seconds/);

		// Valid defaults + per-node override merge cleanly.
		await owner.cluster.setWorkerConfig({
			config: create(WorkerConfigSchema, {
				freshen: create(WorkerFreshenConfigSchema, {
					maxDutyCycle: 0.05,
					minIntervalSeconds: 1800,
					maxCooldownSeconds: 21600,
					idleDelaySeconds: 15,
				}),
			}),
		});
		await owner.cluster.setWorkerConfig({
			node: "arm-vm",
			config: create(WorkerConfigSchema, {
				freshen: create(WorkerFreshenConfigSchema, {
					maxDutyCycle: 0.08,
					disableOptional: false,
				}),
			}),
		});
		const cfgView = await owner.cluster.getWorkerConfig({ node: "arm-vm" });
		expect(cfgView.effective?.freshen?.maxDutyCycle).toBe(0.08);
		expect(cfgView.effective?.freshen?.minIntervalSeconds).toBe(1800);
		expect(cfgView.effective?.freshen?.idleDelaySeconds).toBe(15);

		// 2. shared_bases are scoped by runtime so arm64 vm and arm64 cladefs never shadow each other.
		await owner.cluster.putRepo({
			repo: create(RepoSchema, {
				id: "iso-proj",
				url: "https://github.com/semistrict/iso-proj.git",
			}),
		});
		await owner.cluster.addProject({
			name: "iso-proj",
			repos: ["github.com/semistrict/iso-proj"],
		});
		const vmNode = workerClients(OWNER_TOKEN, "node-arm-vm", "arm-vm");
		const fuseNode = workerClients(OWNER_TOKEN, "node-arm-fuse", "arm-fuse");
		const vm2Node = workerClients(OWNER_TOKEN, "node-arm-vm2", "arm-vm2");
		const j = await vmNode.cluster.join({});
		await fuseNode.cluster.join({});
		await vm2Node.cluster.join({});

		// arm-vm advertises a VM shared base at t=1.
		await vmNode.cluster.heartbeat(
			create(HeartbeatRequestSchema, {
				clusterId: j.clusterId,
				resources: create(ResourcesSchema, {
					arch: "arm64",
					cpus: 8,
					memoryBytes: BigInt(16 * 1024 ** 3),
					runtimes: ["vm"],
				}),
				heldBases: [
					create(SharedBaseSchema, {
						cell: create(CladefsCellSchema, {
							project: "iso-proj",
							arch: "arm64",
							baseId: "iso-proj-vm-11111111",
							recipe: "vm-recipe-1",
							runtime: "vm",
							tenant: 0n,
							cell: 101n,
							version: 11n,
						}),
					}),
				],
			}),
		);
		// arm-fuse advertises a NEWER cladefs shared base on the same arch (arm64).
		await fuseNode.cluster.heartbeat(
			create(HeartbeatRequestSchema, {
				clusterId: j.clusterId,
				resources: create(ResourcesSchema, {
					arch: "arm64",
					cpus: 8,
					memoryBytes: BigInt(16 * 1024 ** 3),
					runtimes: ["cladefs"],
				}),
				heldBases: [
					create(SharedBaseSchema, {
						cell: create(CladefsCellSchema, {
							project: "iso-proj",
							arch: "arm64",
							baseId: "iso-proj-fuse-22222222",
							recipe: "fuse-recipe-1",
							runtime: "cladefs",
							tenant: 0n,
							cell: 202n,
							version: 22n,
						}),
					}),
				],
			}),
		);
		// Second arm64 vm node joins with no local base.
		await vm2Node.cluster.heartbeat(
			create(HeartbeatRequestSchema, {
				clusterId: j.clusterId,
				resources: create(ResourcesSchema, {
					arch: "arm64",
					cpus: 8,
					memoryBytes: BigInt(16 * 1024 ** 3),
					runtimes: ["vm"],
				}),
			}),
		);

		const capturedVM: Array<MessageShape<typeof CreateWorkspaceRequestSchema>> = [];
		const vmTunnel = await openMockWorkerTunnel(OWNER_TOKEN, "node-arm-vm2", "arm-vm2", {
			unary: {
				"/hotbed.v1.WorkspaceService/CreateWorkspace": (reqBytes) => {
					const req = fromBinary(CreateWorkspaceRequestSchema, reqBytes);
					capturedVM.push(req);
					return encodeProto(
						WorkspaceSchema,
						create(WorkspaceSchema, {
							id: req.id,
							sessionId: req.sessionId,
							nodeId: "node-arm-vm2",
							project: "iso-proj",
							runtime: "vm",
							state: WorkspaceState.IDLE,
						}),
					);
				},
			},
		});
		try {
			const sess = await owner.sessions.startSession({ project: "iso-proj" });
			await owner.workspaces.createWorkspace({
				sessionId: sess.id,
				repo: "iso-proj",
				placement: { arch: "arm64", runtime: "vm" },
			});
			expect(capturedVM).toHaveLength(1);
			// Must receive the arm64 VM shared base (cell 101), NOT the newer cladefs cell (202)!
			expect(capturedVM[0].sharedBase?.cell?.cell).toBe(101n);
			expect(capturedVM[0].sharedBase?.cell?.runtime).toBe("vm");
		} finally {
			vmTunnel.close();
		}
	});

	it("keeps one chain of shared bases per project, arch and runtime, and retires replaced bases no worker holds", async () => {
		const owner = ownerClients();
		const a = workerClients(OWNER_TOKEN, "node-chain-a", "chain-a");
		const b = workerClients(OWNER_TOKEN, "node-chain-b", "chain-b");
		const j = await a.cluster.join({});
		await b.cluster.join({});
		const stub = env.CONTROLLER.getByName("default");
		let clock = Date.now();
		const tenantBefore = await runInDurableObject(stub, async (instance) => {
			// eslint-disable-next-line @typescript-eslint/no-explicit-any
			const ctrl = (instance as any).ctrl;
			ctrl.nowFn = () => clock;
			return ctrl.cladefsTenantId as bigint | null;
		});
		const base = (cell: bigint, tenant = 0n) =>
			create(SharedBaseSchema, {
				cell: create(CladefsCellSchema, {
					project: "chain-proj",
					arch: "arm64",
					baseId: `chain-proj-vm-${cell}`,
					recipe: `r${cell}`,
					runtime: "vm",
					tenant,
					cell,
					version: 1n,
				}),
				repos: { "chain-proj": `c${cell}` },
			});
		const beat = async (
			w: ReturnType<typeof workerClients>,
			held: ReturnType<typeof base>[],
			retired: bigint[] = [],
		) => {
			const hb = await w.cluster.heartbeat(
				create(HeartbeatRequestSchema, {
					clusterId: j.clusterId,
					resources: create(ResourcesSchema, {
						arch: "arm64",
						cpus: 8,
						memoryBytes: BigInt(16 * 1024 ** 3),
						runtimes: ["vm"],
					}),
					heldBases: held,
					retiredBases: retired.map((c) => base(c).cell!),
				}),
			);
			return hb.retireBases.map((c) => c.cell);
		};
		const latest = () =>
			runInDurableObject(
				stub,
				async (instance) =>
					// eslint-disable-next-line @typescript-eslint/no-explicit-any
					(instance as any).store.cladefs.latestSharedBase("chain-proj", "arm64", 0n, "vm")?.cell
						?.cell,
			);
		try {
			// a builds base 1; b takes it up; a builds base 2 on it.
			await beat(a, [base(1n)]);
			await beat(b, [base(1n)]);
			expect(await beat(a, [base(2n)])).toEqual([]);
			expect(await latest()).toBe(2n);

			// The newest is the one heard of last, whoever heartbeats last.
			await beat(b, [base(1n)]);
			expect(await latest()).toBe(2n);

			// b still holds base 1, so it stays, however long.
			clock += 60 * 60_000;
			await beat(b, [base(1n)]);
			expect(await beat(a, [base(2n)])).toEqual([]);

			// b moves to base 2: base 1, held by nobody, stays through the grace...
			await beat(b, [base(2n)]);
			clock += 14 * 60_000;
			expect(await beat(a, [base(2n)])).toEqual([]);

			// ...while a is holding on cladefs-memory, it is not asked to TakeCell+delete
			// the retired base (which would fail with ResourceExhausted); once the hold
			// lifts, its builder a is asked to retire it and b is not.
			clock += 2 * 60_000;
			const heldHb = await a.cluster.heartbeat(
				create(HeartbeatRequestSchema, {
					clusterId: j.clusterId,
					resources: create(ResourcesSchema, {
						arch: "arm64",
						cpus: 8,
						memoryBytes: BigInt(16 * 1024 ** 3),
						runtimes: ["vm"],
					}),
					heldBases: [base(2n)],
					admission: create(AdmissionSchema, {
						holding: true,
						reason: "cladefs memory full",
						signals: [
							create(AdmissionSignalSchema, {
								name: "cladefs-memory",
								holding: true,
							}),
						],
					}),
				}),
			);
			expect(heldHb.retireBases).toEqual([]);
			expect(await beat(b, [base(2n)])).toEqual([]);
			expect(await beat(a, [base(2n)])).toEqual([1n]);

			// While a workspace, on whatever node, is forked from it, it stays:
			// its disk is kept by copying onto a new fork of it.
			const forked = (state: WorkspaceState) =>
				runInDurableObject(stub, async (instance) => {
					// eslint-disable-next-line @typescript-eslint/no-explicit-any
					const { nodeState } = (instance as any).store;
					nodeState.putState(
						"node-elsewhere",
						"workspace",
						"ws-forked",
						WorkspaceSchema,
						create(WorkspaceSchema, {
							id: "ws-forked",
							state,
							cladefsCell: { cell: 70n, forkedFrom: { cell: 1n, version: 1n } },
						}),
					);
				});
			await forked(WorkspaceState.IDLE);
			expect(await beat(a, [base(2n)])).toEqual([]);
			expect(
				await runInDurableObject(stub, async (instance) =>
					// eslint-disable-next-line @typescript-eslint/no-explicit-any
					(instance as any).listLiveCladefsCells(),
				),
			).toContain("0/1");
			await forked(WorkspaceState.RELEASED);
			expect(await beat(a, [base(2n)])).toEqual([1n]);

			// a retired it, and is asked no more.
			await beat(a, [base(2n)], [1n]);
			await runInDurableObject(stub, async (instance) => {
				// eslint-disable-next-line @typescript-eslint/no-explicit-any
				(instance as any).store.nodeState.dropState("node-elsewhere", "workspace", "ws-forked");
			});
			expect(await beat(a, [base(2n)])).toEqual([]);

			// The newest base stays, held or not.
			await beat(a, []);
			await beat(b, []);
			clock += 60 * 60_000;
			await beat(b, []);
			expect(await beat(a, [])).toEqual([]);
			expect(await latest()).toBe(2n);

			// A base replaced just now stays through the grace, however long
			// nobody held it: some node may be forking it as the newest.
			await beat(a, [base(3n)]);
			expect(await beat(a, [base(3n)])).toEqual([]);
			clock += 16 * 60_000;
			expect(await beat(a, [base(3n)])).toEqual([2n]);
			await beat(a, [base(3n)], [2n]);

			// A heartbeat that cannot say which bases its worker holds (its cladefs
			// runtime is down) keeps the holds it last reported.
			await beat(a, [base(4n)]);
			await beat(b, [base(3n)]);
			await b.cluster.heartbeat(
				create(HeartbeatRequestSchema, {
					clusterId: j.clusterId,
					resources: create(ResourcesSchema, { arch: "arm64", cpus: 8, runtimes: [] }),
				}),
			);
			clock += 60 * 60_000;
			expect(await beat(a, [base(4n)])).toEqual([]);

			// The bases a retired node built pass to the next node that heartbeats:
			// b deletes base 3 once a is gone and b no longer holds it.
			clock += 10 * 60_000;
			await beat(b, [base(4n)]);
			await owner.cluster.retireNode({ node: "chain-a" });
			clock += 16 * 60_000;
			expect(await beat(b, [base(4n)])).toEqual([3n]);

			// A base of another tenant is no base of this controller's.
			await runInDurableObject(stub, async (instance) => {
				// eslint-disable-next-line @typescript-eslint/no-explicit-any
				(instance as any).ctrl.cladefsTenantId = 0n;
			});
			await beat(b, [base(4n), base(5n, 7n)]);
			expect(await latest()).toBe(4n);
		} finally {
			await runInDurableObject(stub, async (instance) => {
				// eslint-disable-next-line @typescript-eslint/no-explicit-any
				const ctrl = (instance as any).ctrl;
				ctrl.nowFn = () => Date.now();
				ctrl.cladefsTenantId = tenantBefore;
			});
		}
	});

	it("sends adoptBases on Heartbeat only while a node is building a matching shared base", async () => {
		const a = workerClients(OWNER_TOKEN, "node-adopt-a", "adopt-a");
		const b = workerClients(OWNER_TOKEN, "node-adopt-b", "adopt-b");
		const j = await a.cluster.join({});
		await b.cluster.join({});
		const resourcesA = create(ResourcesSchema, {
			arch: "amd64",
			cpus: 8,
			memoryBytes: BigInt(16 * 1024 ** 3),
			runtimes: ["vm"],
			version: "build 999999",
		});
		// Peer b is behind the controller build (reportsHeldBases=false), yet
		// must still receive adoptBases so it can cancel a duplicate freshen.
		const resourcesB = create(ResourcesSchema, {
			arch: "amd64",
			cpus: 8,
			memoryBytes: BigInt(16 * 1024 ** 3),
			runtimes: ["vm"],
			version: "build 1",
		});
		const published = create(SharedBaseSchema, {
			cell: create(CladefsCellSchema, {
				project: "adopt-proj",
				arch: "amd64",
				baseId: "adopt-proj-vm-cap-1",
				recipe: "adopt-r1",
				runtime: "vm",
				tenant: 0n,
				cell: 777n,
				version: 3n,
			}),
			repos: { "adopt-proj": "deadbeef" },
		});
		await a.cluster.heartbeat(
			create(HeartbeatRequestSchema, {
				clusterId: j.clusterId,
				resources: resourcesA,
				heldBases: [published],
			}),
		);

		// Idle peer with no BUILDING base receives no adoptBases.
		const hbIdle = await b.cluster.heartbeat(
			create(HeartbeatRequestSchema, { clusterId: j.clusterId, resources: resourcesB }),
		);
		expect(hbIdle.adoptBases).toEqual([]);

		// Once peer b reports a BUILDING base for (adopt-proj, vm), Heartbeat
		// advertises the peer's published SharedBase so b can adopt and cancel.
		await b.cluster.pushEvents(
			create(PushEventsRequestSchema, {
				clusterId: j.clusterId,
				events: [
					create(EventSchema, {
						seq: 1n,
						at: BigInt(Date.now()),
						change: {
							case: "base",
							value: create(BaseChangeSchema, {
								what: "updated",
								base: create(BaseSchema, {
									id: "adopt-proj-vm-dup",
									project: "adopt-proj",
									runtime: "vm",
									state: BaseState.BUILDING,
								}),
							}),
						},
					}),
				],
			}),
		);
		const hbBuilding = await b.cluster.heartbeat(
			create(HeartbeatRequestSchema, { clusterId: j.clusterId, resources: resourcesB }),
		);
		expect(hbBuilding.adoptBases.map((sb) => sb.cell?.cell)).toEqual([777n]);
		expect(hbBuilding.adoptBases[0]?.cell?.baseId).toBe("adopt-proj-vm-cap-1");
		expect(hbBuilding.adoptBases[0]?.capturedAt).toBeGreaterThan(0n);

		// Once peer b finishes (WARM), adoptBases goes back to empty.
		await b.cluster.pushEvents(
			create(PushEventsRequestSchema, {
				clusterId: j.clusterId,
				events: [
					create(EventSchema, {
						seq: 2n,
						at: BigInt(Date.now()),
						change: {
							case: "base",
							value: create(BaseChangeSchema, {
								what: "updated",
								base: create(BaseSchema, {
									id: "adopt-proj-vm-dup",
									project: "adopt-proj",
									runtime: "vm",
									state: BaseState.WARM,
								}),
							}),
						},
					}),
				],
			}),
		);
		const hbDone = await b.cluster.heartbeat(
			create(HeartbeatRequestSchema, { clusterId: j.clusterId, resources: resourcesB }),
		);
		expect(hbDone.adoptBases).toEqual([]);
	});

	it("pins sandbox aliases and grants only the selected worker access to that artifact", async () => {
		const admin = ownerClients().cluster;
		const id = "node-image-1",
			node = "ubu-image-1";
		const { workerToken, clusterId } = await workerClients(OWNER_TOKEN, id, node).cluster.join({});
		const other = await workerClients(OWNER_TOKEN, "node-image-2", "ubu-image-2").cluster.join({});
		const worker = workerClients(workerToken, id, node).cluster;
		const req = { node, alias: "browser-v1", sha256: "a".repeat(64) };
		const key = "sandboxes/" + req.sha256 + "/" + req.alias + ".tar";
		await env.BUILDS_BUCKET.put("artifacts/" + key, "image");
		const read = async (token: string, path = key) =>
			(
				await SELF.fetch("https://controller.test/artifacts/" + path, {
					method: "HEAD",
					headers: { Authorization: "Bearer " + token },
				})
			).status;
		await expect(worker.installSandboxImage(req)).rejects.toThrow(/not authorized|admins/);
		await expect(admin.installSandboxImage({ ...req, node: "" })).rejects.toThrow(/specify/);
		await expect(admin.installSandboxImage({ ...req, alias: "../other" })).rejects.toThrow(
			/specify/,
		);
		await expect(admin.installSandboxImage({ ...req, sha256: "x".repeat(64) })).rejects.toThrow(
			/specify/,
		);
		expect(await read(workerToken)).toBe(403);
		expect(await read(JOIN_TOKEN, "/" + key)).toBe(403);
		const calls: string[] = [];
		const tunnel = await openMockWorkerTunnel(workerToken, id, node, {
			unary: {
				"/internal/install-sandbox-image": (bytes) => {
					const r = fromBinary(InstallSandboxImageRequestSchema, bytes);
					calls.push(r.node);
					return toBinary(
						InstallSandboxImageResponseSchema,
						create(InstallSandboxImageResponseSchema, {
							node: r.node,
							alias: r.alias,
							sha256: r.sha256,
							error: calls.length === 1 ? "bad digest" : "",
						}),
					);
				},
			},
		});
		try {
			await worker.heartbeat({ clusterId, resources: { os: "linux", arch: "amd64" } });
			await expect(admin.installSandboxImage(req)).rejects.toThrow(/sandbox-install-v1/);
			await worker.heartbeat({
				clusterId,
				resources: { os: "linux", arch: "amd64", capabilities: ["sandbox-install-v1"] },
			});
			await expect(admin.installSandboxImage(req)).rejects.toThrow(/bad digest/);
			await expect(admin.installSandboxImage({ ...req, sha256: "b".repeat(64) })).rejects.toThrow(
				/already pinned/,
			);
			expect(await admin.installSandboxImage({ ...req, node: id })).toMatchObject(req);
			expect(calls).toEqual([id, id]);
			expect(await read(workerToken)).toBe(200);
			expect(await read(workerToken, key + "2")).toBe(403);
			expect(await read(other.workerToken)).toBe(403);
			expect(await read(JOIN_TOKEN)).toBe(403);
		} finally {
			tunnel.close();
		}
	});

	it("validates WorkerSystemConfig and orchestrates explicit system upgrade over worker tunnel", async () => {
		const owner = ownerClients();
		const worker = workerClients(OWNER_TOKEN, "node-sys-1", "ubu-sys-1");
		const joined = await worker.cluster.join({});
		const workerWithToken = workerClients(
			joined.workerToken || OWNER_TOKEN,
			"node-sys-1",
			"ubu-sys-1",
		);
		await workerWithToken.cluster.heartbeat(
			create(HeartbeatRequestSchema, {
				clusterId: joined.clusterId,
				resources: create(ResourcesSchema, {
					arch: "amd64",
					cpus: 16,
					memoryBytes: BigInt(27 * 1024 ** 3),
				}),
			}),
		);

		const cladefsdSha = "d".repeat(64);
		const fcSha = "e".repeat(64);

		// Workers cannot trigger system upgrades or call WorkspaceService.upgradeSystem directly.
		await expect(workerWithToken.cluster.upgradeSystem({ node: "ubu-sys-1" })).rejects.toThrow(
			/not authorized|may not trigger/,
		);
		await expect(owner.workspaces.upgradeSystem({})).rejects.toThrow(
			/permission_denied|internal controller-to-worker/,
		);

		// Without artifacts configured for amd64, node is skipped cleanly.
		const skipped = await owner.cluster.upgradeSystem({ node: "ubu-sys-1" });
		expect(skipped.nodes).toHaveLength(1);
		expect(skipped.nodes[0].node).toBe("ubu-sys-1");
		expect(skipped.nodes[0].status).toBe("skipped");

		// Configure cluster-wide system.cladefsd + system.firecracker for amd64.
		await owner.cluster.setWorkerConfig({
			config: create(WorkerConfigSchema, {
				system: create(WorkerSystemConfigSchema, {
					cladefsd: {
						amd64: create(ManagedArtifactSchema, {
							url: "https://example.com/cladefsd-linux-amd64",
							sha256: cladefsdSha,
							version: "cladefs-d3043d4a",
						}),
					},
					firecracker: {
						amd64: create(ManagedArtifactSchema, {
							url: "https://example.com/firecracker-linux-amd64",
							sha256: fcSha,
							version: "fc-d3043d4a",
						}),
					},
				}),
			}),
		});

		// Open worker tunnel and handle /hotbed.v1.WorkspaceService/UpgradeSystem.
		const receivedReqs: Array<MessageShape<typeof WorkerUpgradeSystemRequestSchema>> = [];
		const tunnel = await openMockWorkerTunnel(
			joined.workerToken || OWNER_TOKEN,
			"node-sys-1",
			"ubu-sys-1",
			{
				unary: {
					"/hotbed.v1.WorkspaceService/UpgradeSystem": (reqBytes) => {
						const wreq = fromBinary(WorkerUpgradeSystemRequestSchema, reqBytes);
						receivedReqs.push(wreq);
						return toBinary(
							NodeSystemUpgradeSchema,
							create(NodeSystemUpgradeSchema, {
								node: "ubu-sys-1",
								arch: "amd64",
								status: "upgraded",
								cladefsdVersion: wreq.cladefsd?.version ?? "",
								cladefsdSha256: wreq.cladefsd?.sha256 ?? "",
								cladefsdUpdated: true,
								firecrackerVersion: wreq.firecracker?.version ?? "",
								firecrackerSha256: wreq.firecracker?.sha256 ?? "",
								firecrackerUpdated: true,
								restartedCladefsd: true,
								cladefsIncarnation: 9n,
							}),
						);
					},
				},
			},
		);

		try {
			const upgraded = await owner.cluster.upgradeSystem({ node: "ubu-sys-1" });
			expect(upgraded.nodes).toHaveLength(1);
			expect(upgraded.nodes[0].status).toBe("upgraded");
			expect(upgraded.nodes[0].cladefsdUpdated).toBe(true);
			expect(upgraded.nodes[0].firecrackerUpdated).toBe(true);
			expect(upgraded.nodes[0].restartedCladefsd).toBe(true);
			expect(upgraded.nodes[0].cladefsIncarnation).toBe(9n);
			expect(receivedReqs).toHaveLength(1);
			expect(receivedReqs[0].cladefsd?.sha256).toBe(cladefsdSha);
			expect(receivedReqs[0].firecracker?.sha256).toBe(fcSha);

			// Cluster events log records the upgrade event.
			const evs = await owner.cluster.listEvents({ node: "ubu-sys-1", kinds: ["upgrade"] });
			expect(evs.events.some((e) => e.text.includes("system upgrade"))).toBe(true);

			// An override keyed by the node's ID, which heartbeats honor, is the
			// one an upgrade installs too.
			const pinnedFcSha = "f".repeat(64);
			await owner.cluster.setWorkerConfig({
				node: "node-sys-1",
				config: create(WorkerConfigSchema, {
					system: create(WorkerSystemConfigSchema, {
						firecracker: {
							amd64: create(ManagedArtifactSchema, {
								url: "https://example.com/firecracker-pinned",
								sha256: pinnedFcSha,
								version: "fc-pinned",
							}),
						},
					}),
				}),
			});
			await owner.cluster.upgradeSystem({ node: "ubu-sys-1" });
			expect(receivedReqs).toHaveLength(2);
			expect(receivedReqs[1].firecracker?.sha256).toBe(pinnedFcSha);
			expect(receivedReqs[1].cladefsd?.sha256).toBe(cladefsdSha);
		} finally {
			tunnel.close();
		}
	});

	it("orchestrates cluster-wide --wipe-data upgrade across online nodes, R2 bucket, and controller metadata", async () => {
		const owner = ownerClients();
		const stub = env.CONTROLLER.get(env.CONTROLLER.idFromName("default"));
		// Temporarily jump the controller clock forward to retire any online nodes left
		// by earlier tests in this shared DO instance, then restore Date.now().
		const retireOnline = async () => {
			await runInDurableObject(stub, (doInst) => {
				(doInst as unknown as { ctrl: { nowFn: () => number } }).ctrl.nowFn = () =>
					Date.now() + 86_400_000;
			});
			try {
				const existing = await owner.cluster.listNodes({});
				for (const n of existing.nodes) {
					await owner.cluster.retireNode({ node: n.id });
				}
			} finally {
				await runInDurableObject(stub, (doInst) => {
					(doInst as unknown as { ctrl: { nowFn: () => number } }).ctrl.nowFn = () => Date.now();
				});
			}
		};
		await retireOnline();
		const w1 = workerClients(OWNER_TOKEN, "node-wipe-1", "ubu-wipe-1");
		const w2 = workerClients(OWNER_TOKEN, "node-wipe-2", "ubu-wipe-2");
		const j1 = await w1.cluster.join({});
		const j2 = await w2.cluster.join({});
		const t1 = workerClients(j1.workerToken || OWNER_TOKEN, "node-wipe-1", "ubu-wipe-1");
		const t2 = workerClients(j2.workerToken || OWNER_TOKEN, "node-wipe-2", "ubu-wipe-2");

		const sha = "c".repeat(64);
		await owner.cluster.setWorkerConfig({
			config: create(WorkerConfigSchema, {
				system: create(WorkerSystemConfigSchema, {
					cladefsd: {
						amd64: create(ManagedArtifactSchema, {
							url: "https://example.com/machined-v13",
							sha256: sha,
							version: "cladefs-v13",
						}),
					},
				}),
			}),
		});

		for (const [wc, j, cell] of [
			[t1, j1, 101n],
			[t2, j2, 102n],
		] as const) {
			await wc.cluster.heartbeat(
				create(HeartbeatRequestSchema, {
					clusterId: j.clusterId,
					resources: create(ResourcesSchema, {
						os: "linux",
						arch: "amd64",
						cpus: 16,
						memoryBytes: BigInt(27 * 1024 ** 3),
					}),
					heldBases: [
						create(SharedBaseSchema, {
							cell: create(CladefsCellSchema, {
								project: "hotbed",
								arch: "amd64",
								baseId: `hotbed-vm-${cell.toString()}`,
								recipe: "vm-recipe-1",
								runtime: "vm",
								tenant: 1n,
								cell,
								version: 1n,
							}),
						}),
					],
				}),
			);
		}

		// Seed R2 bucket objects that must be wiped only AFTER both nodes stop.
		await env.GC_BUCKET.put(
			"metadata.json",
			JSON.stringify({ format: 1, storage: 13, storage_versions: [13] }),
		);
		await env.GC_BUCKET.put("cells/0000000000001/old-object", new Uint8Array([1, 2, 3]));

		const timeline: string[] = [];
		const makeHandler = (host: string, inc: bigint) => ({
			unary: {
				"/hotbed.v1.WorkspaceService/UpgradeSystem": (reqBytes: Uint8Array) => {
					const wreq = fromBinary(WorkerUpgradeSystemRequestSchema, reqBytes);
					if (wreq.dryRun) {
						timeline.push(`dry:${host}`);
						return toBinary(
							NodeSystemUpgradeSchema,
							create(NodeSystemUpgradeSchema, { node: host, arch: "amd64", status: "dry-run" }),
						);
					}
					if (wreq.stopOnly) {
						expect(wreq.wipeLocalData).toBe(true);
						timeline.push(`stop:${host}`);
						return toBinary(
							NodeSystemUpgradeSchema,
							create(NodeSystemUpgradeSchema, {
								node: host,
								arch: "amd64",
								status: "stopped",
								cladefsdVersion: wreq.cladefsd?.version ?? "",
								cladefsdSha256: wreq.cladefsd?.sha256 ?? "",
								cladefsdUpdated: true,
								stoppedCommands: 1,
							}),
						);
					}
					expect(wreq.wipeLocalData).toBe(false);
					expect(wreq.force).toBe(true);
					timeline.push(`start:${host}`);
					return toBinary(
						NodeSystemUpgradeSchema,
						create(NodeSystemUpgradeSchema, {
							node: host,
							arch: "amd64",
							status: "upgraded",
							cladefsdVersion: wreq.cladefsd?.version ?? "",
							cladefsdSha256: wreq.cladefsd?.sha256 ?? "",
							restartedCladefsd: true,
							cladefsIncarnation: inc,
						}),
					);
				},
			},
		});

		const tun1 = await openMockWorkerTunnel(
			j1.workerToken || OWNER_TOKEN,
			"node-wipe-1",
			"ubu-wipe-1",
			makeHandler("ubu-wipe-1", 51n),
		);
		const tun2 = await openMockWorkerTunnel(
			j2.workerToken || OWNER_TOKEN,
			"node-wipe-2",
			"ubu-wipe-2",
			makeHandler("ubu-wipe-2", 52n),
		);
		try {
			const res = await owner.cluster.upgradeSystem({ wipeData: true });
			expect(res.nodes).toHaveLength(2);
			for (const n of res.nodes) {
				expect(n.status).toBe("upgraded");
				expect(n.cladefsdUpdated).toBe(true);
				expect(n.restartedCladefsd).toBe(true);
				expect(n.stoppedCommands).toBe(1);
			}
			// All dry-runs before stops, all stops before ordered starts (ubu-wipe-1 first).
			const firstStop = timeline.findIndex((e) => e.startsWith("stop:"));
			const firstStart = timeline.findIndex((e) => e.startsWith("start:"));
			expect(firstStop).toBe(2);
			expect(firstStart).toBe(4);
			expect(timeline.slice(4)).toEqual(["start:ubu-wipe-1", "start:ubu-wipe-2"]);

			// Verify R2 bucket is empty and ControllerDO shared_bases were wiped.
			const remaining = await env.GC_BUCKET.list({ limit: 10 });
			expect(remaining.objects).toHaveLength(0);
			const liveCells = await runInDurableObject(stub, (doInst) =>
				(doInst as unknown as { listLiveCladefsCells(): string[] }).listLiveCladefsCells(),
			);
			expect(liveCells).toHaveLength(0);

			// --stop-only combined with --wipe-data is refused.
			await expect(owner.cluster.upgradeSystem({ stopOnly: true, wipeData: true })).rejects.toThrow(
				/--stop-only cannot be combined with --wipe-data/,
			);

			// --stop-only stops all nodes and wipes local disks without wiping R2 or restarting.
			await env.GC_BUCKET.put("metadata.json", JSON.stringify({ format: 1, storage: 13 }));
			timeline.length = 0;
			const stopRes = await owner.cluster.upgradeSystem({ stopOnly: true });
			expect(stopRes.nodes).toHaveLength(2);
			for (const n of stopRes.nodes) {
				expect(n.status).toBe("stopped");
			}
			expect(timeline.slice(0, 2).every((e) => e.startsWith("dry:"))).toBe(true);
			expect(timeline.slice(2).every((e) => e.startsWith("stop:"))).toBe(true);
			expect(timeline).toHaveLength(4);
			const kept = await env.GC_BUCKET.list({ limit: 10 });
			expect(kept.objects.map((o) => o.key)).toContain("metadata.json");
		} finally {
			tun1.close();
			tun2.close();
			await retireOnline();
		}
	});

	// D7 sends each request independently, with no initialize or session exchange.
	function mcpRequest(
		method: string,
		params: Record<string, unknown>,
		token = OWNER_TOKEN,
		headers = {},
		project = "",
	) {
		const version = "2026-07-28";
		return SELF.fetch(
			"https://controller.test/mcp" + (project ? "?project=" + encodeURIComponent(project) : ""),
			{
				method: "POST",
				headers: {
					"Content-Type": "application/json",
					Accept: "application/json, text/event-stream",
					...(token ? { Authorization: "Bearer " + token } : {}),
					"Mcp-Protocol-Version": version,
					"Mcp-Method": method,
					...(typeof params.name === "string"
						? { "Mcp-Name": params.name }
						: method === "resources/read"
							? { "Mcp-Name": String(params.uri) }
							: {}),
					...headers,
				},
				body: JSON.stringify({
					jsonrpc: "2.0",
					id: 1,
					method,
					params: {
						...params,
						_meta: {
							"io.modelcontextprotocol/protocolVersion": version,
							"io.modelcontextprotocol/clientCapabilities": {
								extensions: { "io.modelcontextprotocol/events": {} },
							},
							"io.modelcontextprotocol/clientInfo": { name: "T3 Code", version: "1.0.0" },
						},
					},
				}),
			},
		);
	}

	it("serves MCP tools, skills and resource files on the same endpoint as events", async () => {
		const owner = ownerClients();
		await owner.cluster.addProject({ name: "mcp", repos: ["github.com/semistrict/mcp"] });
		const request = async (method: string, params: Record<string, unknown>) => {
			const response = await mcpRequest(method, params, OWNER_TOKEN, {}, "mcp");
			const body = await response.json<{ result: Record<string, unknown> }>();
			expect(body).toHaveProperty("result");
			return body.result;
		};
		const tools = await request("tools/list", {});
		expect(tools.tools).not.toContainEqual(expect.objectContaining({ name: "question_add" }));
		expect(tools.tools).toContainEqual(expect.objectContaining({ name: "question_ls" }));
		const call = (name: string, args: Record<string, unknown>) =>
			request("tools/call", { name, arguments: args });
		const started = await call("session_start", {});
		expect(started).toMatchObject({
			structuredContent: { project: "mcp", id: expect.any(String) },
		});
		const session = (started.structuredContent as { id: string }).id;
		const [seeded] = await seedQuestions({
			sessionId: session,
			noAnswerWake: true,
			questions: [
				{
					question: "Pick one?",
					header: "Choice",
					options: [
						{ label: "A", description: "First" },
						{ label: "B", description: "Second" },
					],
				},
			],
		});
		const id = seeded.id;
		expect(await call("question_show", { id })).toMatchObject({ structuredContent: { id } });
		expect(await call("question_show", {})).toMatchObject({ isError: true });
		// The tool calls are kept for the session: which and how each ended.
		await call("question_ls", { session, project: "no-such-project" });
		const { calls } = await owner.sessions.listCalls({ bySession: session });
		expect(calls.map((c) => [c.command, c.flags, c.client, c.outcome, c.errorCode])).toEqual([
			["question ls", ["session", "project"], CallClient.MCP, CallOutcome.ERROR, "NOT_FOUND"],
			["session start", [], CallClient.MCP, CallOutcome.OK, ""],
		]);
		const poll = { name: "question.answered", arguments: { questionId: id } };
		const { cursor } = await request("events/poll", poll);
		expect(await call("question_answer", { id, pick: ["B"] })).toMatchObject({
			structuredContent: { id },
		});
		expect(await request("events/poll", { ...poll, cursor })).toMatchObject({
			events: [{ data: { questionId: id, answer: { picked: ["B"] } } }],
		});

		const text = "---\nname: smoke-guide\ndescription: A project guide.\n---\nRead this first.";
		const stored = await owner.skills.putSkill({
			project: "mcp",
			sessionId: session,
			files: [{ path: "SKILL.md", content: new TextEncoder().encode(text) }],
		});
		expect((await request("skills/list", {})).skills).toContainEqual(
			expect.objectContaining({ uri: stored.uri }),
		);
		expect(await request("skills/get", { uri: stored.uri })).toMatchObject({
			skill: { uri: stored.uri, frontmatter: { name: "smoke-guide" } },
		});
		expect(await request("resources/read", { uri: stored.uri })).toMatchObject({
			contents: [{ uri: stored.uri, text }],
		});
		const globalList = await mcpRequest("skills/list", {});
		expect(await globalList.text()).not.toContain(stored.uri);

		const uri = "skill://builtin/hotbed/SKILL.md";
		expect((await request("skills/list", {})).skills).toContainEqual(
			expect.objectContaining({ uri }),
		);
		expect(await request("skills/get", { uri })).toMatchObject({
			skill: { uri, frontmatter: { name: "hotbed" } },
		});
		expect((await request("resources/list", {})).resources).toContainEqual(
			expect.objectContaining({ uri }),
		);
		expect(await request("resources/read", { uri })).toMatchObject({
			contents: [{ uri, text: expect.stringContaining("name: hotbed") }],
		});
		expect(
			(await request("resources/directory/read", { uri: "skill://builtin/hotbed" })).resources,
		).toContainEqual(expect.objectContaining({ name: "references", mimeType: "inode/directory" }));
		expect(await call("session_end", { id: session })).toMatchObject({
			structuredContent: { id: session },
		});
	});

	it("replays and resumes MCP answer events by question across corrections, ack and controller restart", async () => {
		const owner = ownerClients();
		const name = "question.answered";
		const discovery = await mcpRequest("server/discover", {});
		expect(await discovery.json()).toMatchObject({
			result: {
				supportedVersions: ["2026-07-28"],
				capabilities: {
					tools: {},
					resources: {},
					extensions: {
						"io.modelcontextprotocol/events": {},
						"io.modelcontextprotocol/skills": { directoryRead: true },
					},
				},
			},
		});
		const catalog = await mcpRequest("events/list", {});
		expect(await catalog.json()).toMatchObject({
			jsonrpc: "2.0",
			id: 1,
			result: {
				events: [
					{
						name,
						delivery: ["poll"],
						inputSchema: { required: ["questionId"] },
						payloadSchema: { type: "object" },
					},
				],
			},
		});
		await owner.cluster.addProject({ name: "events", repos: ["github.com/semistrict/events"] });
		const sessionId = "plain-events";
		await owner.sessions.startSession({ id: sessionId, project: "events" });
		const prompt = {
			question: "Pick a store?",
			header: "Store",
			options: [
				{ label: "A", description: "First" },
				{ label: "B", description: "Second" },
			],
		};
		const [first, second] = await seedQuestions({ sessionId, questions: [prompt, prompt] });
		const id = first.id;
		const poll = async (start: Record<string, unknown>) => {
			const res = await mcpRequest("events/poll", {
				name,
				arguments: { questionId: id },
				maxEvents: 20,
				...start,
			});
			expect(res.status).toBe(200);
			const rpc = await res.json<{
				result: {
					events: { eventId: string; timestamp: string }[];
					cursor: string;
					truncated: boolean;
					hasMore: boolean;
				};
			}>();
			expect(rpc).toMatchObject({
				id: 1,
				jsonrpc: "2.0",
				result: {
					cursor: expect.any(String),
					truncated: false,
					nextPollMs: 5000,
				},
			});
			return rpc.result;
		};
		const initial = await poll({ cursor: null });
		expect(initial.events).toEqual([]);
		await owner.questions.answerQuestion({ id: second.id, answer: { other: "unrelated" } });
		const a = await owner.questions.answerQuestion({
			id,
			answer: { picked: ["A"], notes: "original" },
		});
		await owner.questions.answerQuestion({ id, answer: { other: "corrected" } });
		await owner.questions.ackQuestions({ ids: [id], sessionId });
		await owner.questions.reopenQuestion({ id });
		await owner.questions.dismissQuestion({ id, reason: "later" });

		expect((await poll({ cursor: null })).events).toEqual([]);
		const replay = await poll({ maxAgeMs: 60000, maxEvents: 1 });
		expect(replay.hasMore).toBe(true);
		expect(replay.events).toEqual([
			{
				eventId: expect.any(String),
				name,
				timestamp: new Date(Number(a.answered!.at)).toISOString(),
				data: {
					questionId: id,
					revision: String(a.revision),
					answer: { picked: ["A"], other: "", notes: "original" },
				},
			},
		]);
		const restart = () =>
			runInDurableObject(env.CONTROLLER.getByName("default"), (instance) => {
				(instance as unknown as { initRuntime(): void }).initRuntime();
			});
		await restart();
		const resumed = await poll({ cursor: replay.cursor });
		expect(resumed.events).toMatchObject([{ name, data: { answer: { other: "corrected" } } }]);
		expect(resumed.hasMore).toBe(false);
		expect(resumed.events[0].eventId).not.toBe(replay.events[0].eventId);
		expect((await poll({ cursor: initial.cursor })).events).toEqual([
			...replay.events,
			...resumed.events,
		]);
		expect(await poll({ cursor: resumed.cursor })).toMatchObject({
			events: [],
			cursor: resumed.cursor,
		});
		await owner.questions.answerQuestion({ id, answer: { other: "corrected" } });
		const repeated = await poll({ cursor: resumed.cursor });
		expect(repeated.events).toHaveLength(1);
		expect(repeated.events[0].eventId).not.toBe(resumed.events[0].eventId);
		// All events in this burst share a clock tick. A time-only cursor would
		// drop the second page. A large answer must not stall the watch.
		try {
			await runInDurableObject(env.CONTROLLER.getByName("default"), (instance) => {
				const fixed = Date.now() + 120000;
				(instance as unknown as { ctrl: { nowFn: () => number } }).ctrl.nowFn = () => fixed;
			});
			for (let i = 0; i < 21; i++) {
				await owner.questions.answerQuestion({
					id,
					answer: { other: i === 20 ? "x".repeat(50000) : String(i) },
				});
			}
			const burst = await poll({ maxAgeMs: 1000, maxEvents: 100 });
			expect(burst.hasMore).toBe(true);
			expect(burst.events).toHaveLength(20);
			expect(new Set(burst.events.map((e) => e.eventId)).size).toBe(20);
			expect(burst.events[0]).toMatchObject({ data: { answer: { other: "0" } } });
			const tail = await poll({ cursor: burst.cursor });
			expect(tail.events).toMatchObject([{ data: { answerOmitted: true } }]);
			expect(tail.hasMore).toBe(false);
			const gap = await mcpRequest("events/poll", {
				name,
				arguments: { questionId: id },
				cursor: initial.cursor,
				maxAgeMs: 1000,
				maxEvents: 1,
			});
			expect(await gap.json()).toMatchObject({
				result: { truncated: true, events: [burst.events[0]] },
			});
		} finally {
			// The runtime (including its clock) survives the test's SQLite rollback.
			await restart();
		}
		for (const invalid of [
			{ arguments: { questionId: second.id }, cursor: replay.cursor },
			{ arguments: {} },
			{ arguments: { questionId: "1" } },
			{ arguments: { questionId: id, unknown: 1 } },
			{ maxAgeMs: -1 },
			{ maxEvents: 0 },
			{ cursor: "bad" },
		]) {
			const response = await mcpRequest("events/poll", {
				name,
				arguments: { questionId: id },
				...invalid,
			});
			expect(await response.json()).toMatchObject({ error: { code: -32602 } });
		}
	});

	it("requires user access and matching MCP routing headers for events", async () => {
		const params = { name: "question.answered", arguments: { questionId: 1 }, cursor: null };
		const joined = await workerClients(JOIN_TOKEN, "events-worker", "events-host").cluster.join({});
		for (const method of ["events/list", "events/poll"]) {
			expect((await mcpRequest(method, params, "")).status).toBe(401);
			expect((await mcpRequest(method, params, joined.workerToken)).status).toBe(403);
		}
		for (const headers of [
			{ "Mcp-Name": "wrong" },
			{ "Mcp-Method": "events/list" },
			{ "Mcp-Protocol-Version": "2025-11-25" },
		]) {
			expect((await mcpRequest("events/poll", params, OWNER_TOKEN, headers)).status).toBe(400);
		}
	});

	it("streams T3-linked question outbox snapshots and live updates over /ws/questions", async () => {
		const owner = ownerClients();

		// 1. Auth & upgrade enforcement on /ws/questions
		const noUpgrade = await SELF.fetch("https://controller.test/ws/questions", {
			headers: { Authorization: `Bearer ${OWNER_TOKEN}` },
		});
		expect(noUpgrade.status).toBe(426);

		const unauth = await SELF.fetch("https://controller.test/ws/questions", {
			headers: { Upgrade: "websocket" },
		});
		expect(unauth.status).toBe(403);

		// Worker token is rejected on /ws/questions
		const joined = await createClient(
			ClusterService,
			makeTransport(JOIN_TOKEN, {
				"X-Hotbed-Node-Id": "node-qbridge-worker",
				"X-Hotbed-Host": "qbridge-worker",
			}),
		).join({});
		const workerWs = await SELF.fetch("https://controller.test/ws/questions", {
			headers: {
				Upgrade: "websocket",
				Authorization: `Bearer ${joined.workerToken}`,
			},
		});
		expect(workerWs.status).toBe(403);

		// 2. Seed a project and two sessions: one with t3codeThreadId, one without.
		await owner.cluster.addProject({
			name: "qbridge",
			repos: ["github.com/semistrict/qbridge"],
		});
		const t3Sess = await owner.sessions.startSession({
			id: "qbridge-t3",
			project: "qbridge",
			t3codeThreadId: "thread-bridge-1",
		});
		const plainSess = await owner.sessions.startSession({
			id: "qbridge-plain",
			project: "qbridge",
		});

		const promptA = create(PromptSchema, {
			question: "Which transport should we use?",
			header: "Transport",
			options: [
				{ label: "WebSocket", description: "Hibernating DO socket", implemented: true },
				{ label: "SSE", description: "Server-sent events" },
			],
		});
		const promptB = create(PromptSchema, {
			question: "Enable retries?",
			header: "Retries",
			options: [
				{ label: "Yes", description: "Retry on error", implemented: true },
				{ label: "No", description: "Fail fast" },
			],
		});

		// Seed existing questions before connecting: q1 (T3, answered -> in initial snapshot),
		// q2 (T3, open -> NOT in snapshot), q3 (no T3 thread, answered -> NOT in snapshot).
		const addedT3 = await seedQuestions({
			sessionId: t3Sess.id,
			questions: [promptA, promptB],
		});
		const q1 = addedT3[0].id;
		const q2 = addedT3[1].id;

		const addedPlain = await seedQuestions({
			sessionId: plainSess.id,
			questions: [promptB],
		});
		const q3 = addedPlain[0].id;

		await owner.questions.answerQuestion({
			id: q1,
			answer: { picked: ["WebSocket"], notes: "Keep it cheap while idle" },
		});
		await owner.questions.answerQuestion({
			id: q3,
			answer: { picked: ["Yes"] },
		});

		type BridgeMsg = {
			type: "snapshot" | "update";
			event?: string;
			questions?: Array<{
				id: number;
				state: string;
				revision?: string;
				t3codeThreadId?: string;
				answer?: { picked?: string[]; other?: string; notes?: string };
				dismissed?: { reason?: string };
			}>;
		};

		async function openBridge(): Promise<{
			ws: WebSocket;
			next: () => Promise<BridgeMsg | string>;
			close: () => void;
		}> {
			const res = await SELF.fetch("https://controller.test/ws/questions", {
				headers: {
					Upgrade: "websocket",
					Authorization: `Bearer ${OWNER_TOKEN}`,
					"X-Hotbed-Host": "macbook-bridge",
				},
			});
			expect(res.status).toBe(101);
			const ws = res.webSocket!;
			expect(ws).toBeTruthy();
			const queue: Array<BridgeMsg | string> = [];
			const waiters: Array<(v: BridgeMsg | string) => void> = [];
			ws.addEventListener("message", (ev) => {
				const raw = typeof ev.data === "string" ? ev.data : new TextDecoder().decode(ev.data);
				const item: BridgeMsg | string = raw === "pong" ? "pong" : (JSON.parse(raw) as BridgeMsg);
				const w = waiters.shift();
				if (w) w(item);
				else queue.push(item);
			});
			ws.accept();
			return {
				ws,
				next: () =>
					new Promise((resolve, reject) => {
						if (queue.length > 0) {
							resolve(queue.shift()!);
							return;
						}
						const timer = setTimeout(
							() => reject(new Error("timed out waiting for bridge frame")),
							5000,
						);
						waiters.push((item) => {
							clearTimeout(timer);
							resolve(item);
						});
					}),
				close: () => {
					try {
						ws.close(1000, "test done");
					} catch {
						// ignore
					}
				},
			};
		}

		const bridge = await openBridge();
		try {
			// Initial snapshot contains only q1 (answered + has t3codeThreadId).
			const snap = (await bridge.next()) as BridgeMsg;
			expect(snap.type).toBe("snapshot");
			expect(snap.questions?.map((q) => q.id)).toEqual([q1]);
			expect(snap.questions?.[0].t3codeThreadId).toBe("thread-bridge-1");
			expect(snap.questions?.[0].state).toBe("QUESTION_STATE_ANSWERED");
			expect(snap.questions?.[0].answer?.picked).toEqual(["WebSocket"]);

			// Bridge socket must not inflate connectedWorkers in /healthz.
			const health = (await (await SELF.fetch("https://controller.test/healthz")).json()) as {
				connectedWorkers: number;
			};
			expect(health.connectedWorkers).toBe(0);

			// Keepalive ping -> pong
			bridge.ws.send("ping");
			expect(await bridge.next()).toBe("pong");

			// Mutating non-T3 question q3 produces no bridge update; follow with T3 q2 answer to verify ordering.
			await owner.questions.dismissQuestion({ id: q3, reason: "no t3 thread" });
			await owner.questions.answerQuestion({
				id: q2,
				answer: { picked: ["Yes"], other: "with jitter" },
			});
			const ansEv = (await bridge.next()) as BridgeMsg;
			expect(ansEv.type).toBe("update");
			expect(ansEv.event).toBe("answered");
			expect(ansEv.questions?.map((q) => q.id)).toEqual([q2]);
			expect(ansEv.questions?.[0].answer?.other).toBe("with jitter");

			// reviseQuestion pushes "revised" with incremented revision.
			const prevRev = Number(ansEv.questions?.[0].revision ?? "0");
			await owner.questions.reviseQuestion({
				id: q2,
				prompt: create(PromptSchema, {
					question: "Enable retries with exponential backoff?",
					header: "Retries",
					options: [
						{ label: "Yes", description: "Retry on error", implemented: true },
						{ label: "No", description: "Fail fast" },
					],
				}),
			});
			const revEv = (await bridge.next()) as BridgeMsg;
			expect(revEv.type).toBe("update");
			expect(revEv.event).toBe("revised");
			expect(revEv.questions?.[0].id).toBe(q2);
			expect(Number(revEv.questions?.[0].revision ?? "0")).toBeGreaterThan(prevRev);

			// dismissQuestion pushes "dismissed".
			await owner.questions.dismissQuestion({ id: q2, reason: "not needed anymore" });
			const disEv = (await bridge.next()) as BridgeMsg;
			expect(disEv.type).toBe("update");
			expect(disEv.event).toBe("dismissed");
			expect(disEv.questions?.[0].state).toBe("QUESTION_STATE_DISMISSED");
			expect(disEv.questions?.[0].dismissed?.reason).toBe("not needed anymore");

			// reopenQuestion pushes "reopened" with OPEN state.
			await owner.questions.reopenQuestion({ id: q2 });
			const reopenEv = (await bridge.next()) as BridgeMsg;
			expect(reopenEv.type).toBe("update");
			expect(reopenEv.event).toBe("reopened");
			expect(reopenEv.questions?.[0].state).toBe("QUESTION_STATE_OPEN");

			// ackQuestions pushes "handled" with HANDLED state.
			await owner.questions.ackQuestions({ sessionId: t3Sess.id, ids: [q1] });
			const ackEv = (await bridge.next()) as BridgeMsg;
			expect(ackEv.type).toBe("update");
			expect(ackEv.event).toBe("handled");
			expect(ackEv.questions?.[0].id).toBe(q1);
			expect(ackEv.questions?.[0].state).toBe("QUESTION_STATE_HANDLED");

			// deleteQuestion pushes "deleted".
			await owner.questions.deleteQuestion({
				sessionId: t3Sess.id,
				id: q2,
				reason: "obsolete",
			});
			const delEv = (await bridge.next()) as BridgeMsg;
			expect(delEv.type).toBe("update");
			expect(delEv.event).toBe("deleted");
			expect(delEv.questions?.[0].id).toBe(q2);
			expect(delEv.questions?.[0].state).toBe("QUESTION_STATE_DELETED");

			// A migrated question still delivers dismissals. Replacing a dismissal
			// with an answer evicts the pending wake, also on resync/reconnect.
			const migrated = await seedQuestions({
				sessionId: t3Sess.id,
				questions: [promptA],
				noAnswerWake: true,
			});
			const id = migrated[0].id;
			await owner.questions.dismissQuestion({ id, reason: "later" });
			expect(await bridge.next()).toMatchObject({
				event: "dismissed",
				questions: [{ id, t3codeThreadId: "thread-bridge-1" }],
			});
			await owner.questions.answerQuestion({ id, answer: { picked: ["SSE"] } });
			expect(((await bridge.next()) as BridgeMsg).questions).toEqual([{ id }]);
			const answerPage = await mcpRequest("events/poll", {
				name: "question.answered",
				arguments: { questionId: id },
				maxAgeMs: 60000,
			});
			expect(await answerPage.json()).toMatchObject({
				result: { events: [{ data: { questionId: id, answer: { picked: ["SSE"] } } }] },
			});

			// Explicit resync returns an empty snapshot now that q1 is handled and q2 is deleted.
			bridge.ws.send(JSON.stringify({ type: "resync" }));
			const resyncSnap = (await bridge.next()) as BridgeMsg;
			expect(resyncSnap.type).toBe("snapshot");
			expect(resyncSnap.questions).toEqual([]);
		} finally {
			bridge.close();
		}
	});

	it("includes live freshen commands in getSnapshot and excludes ended ones", async () => {
		const owner = ownerClients();
		const joiner = workerClients(JOIN_TOKEN, "node-freshen-snap", "ubu-freshen");
		const joined = await joiner.cluster.join({});
		const worker = workerClients(OWNER_TOKEN, "node-freshen-snap", "ubu-freshen");

		await worker.cluster.heartbeat(
			create(HeartbeatRequestSchema, {
				clusterId: joined.clusterId,
				resources: create(ResourcesSchema, {
					arch: "amd64",
					cpus: 16,
					memoryBytes: BigInt(32 * 1024 ** 3),
					version: "build 191",
				}),
			}),
		);

		const nowMs = BigInt(Date.now());
		await worker.cluster.pushEvents({
			clusterId: joined.clusterId,
			epoch: "ep-freshen-snap",
			checkpoint: create(CheckpointSchema, {
				seq: 1n,
				commands: [
					create(CommandSchema, {
						id: "f-cladefs-vm-live",
						nodeId: "node-freshen-snap",
						project: "cladefs",
						kind: "freshen",
						runtime: "vm",
						argv: "freshen cladefs-vm-12345678",
						state: CommandState.RUNNING,
						queuedAt: nowMs,
						startedAt: nowMs,
					}),
					create(CommandSchema, {
						id: "f-cladefs-vm-done",
						nodeId: "node-freshen-snap",
						project: "cladefs",
						kind: "freshen",
						runtime: "vm",
						argv: "freshen cladefs-vm-00000000",
						state: CommandState.SUCCEEDED,
						queuedAt: nowMs - 1000n,
						startedAt: nowMs - 1000n,
						endedAt: nowMs,
					}),
				],
			}),
		});

		const snap = await owner.cluster.getSnapshot({});
		const liveFreshen = snap.commands.find((c) => c.id === "f-cladefs-vm-live");
		expect(liveFreshen?.runtime).toBe("vm");
		const ids = snap.commands.map((c) => c.id);
		expect(ids).toContain("f-cladefs-vm-live");
		expect(ids).not.toContain("f-cladefs-vm-done");
	});

	it("slims snapshot history placement candidates and long argv without mutating GetCommand", async () => {
		const owner = ownerClients();
		const nowMs = BigInt(Date.now());
		// Construct an argv whose 512-byte cutoff lands in the middle of a 4-byte emoji.
		const longArgv = `${"a".repeat(510)}😀${"z".repeat(4000)}`;
		const cmdId = "cmd-slim-snap-1";

		const id = env.CONTROLLER.idFromName("default");
		const stub = env.CONTROLLER.get(id);
		await runInDurableObject(stub, async (instance) => {
			const store = (instance as unknown as { store: ControllerStore }).store;
			store.commands.addHistory(
				"node-slim",
				create(FinishedCommandSchema, {
					id: cmdId,
					nodeId: "node-slim",
					workspaceId: "ws-slim",
					sessionId: "",
					argv: longArgv,
					input: longArgv,
					kind: "shell",
					state: CommandState.SUCCEEDED,
					endedAt: nowMs,
					seconds: 12,
					placement: create(PlacementDecisionSchema, {
						id: 99n,
						at: nowMs - 12_000n,
						nodeId: "node-slim",
						hostname: "ubu1",
						reason: "least costly node",
						request: create(PlacementSchema, { arch: "amd64", runtime: "vm" }),
						candidates: [
							create(PlacementCandidateSchema, {
								nodeId: "node-slim",
								hostname: "ubu1",
								cost: 0.25,
								chosen: true,
								parts: [
									create(CostPartSchema, { name: "cpu-busy", value: 0.25, detail: "25% busy" }),
								],
							}),
						],
					}),
				}),
			);
		});

		const snap = await owner.cluster.getSnapshot({});
		const entry = snap.history.find((h) => h.id === cmdId);
		expect(entry).toBeDefined();
		// Placement reason & request remain for table badges/search, while heavy candidates are stripped.
		expect(entry?.placement?.reason).toBe("least costly node");
		expect(entry?.placement?.request?.arch).toBe("amd64");
		expect(entry?.placement?.candidates).toHaveLength(0);
		// Long argv is truncated cleanly at a UTF-8 boundary (never splits the emoji) with "…".
		expect(entry?.argv).toBe(`${"a".repeat(510)}…`);
		expect(entry?.argv.includes("\uFFFD")).toBe(false);
		expect(entry?.input).toBe(entry?.argv);

		// Calling GetCommand for the same finished command returns the FULL untruncated record
		// directly from ControllerDO SQLite/cache without mutation.
		const full = await owner.workspaces.getCommand({ id: cmdId });
		expect(full.argv).toBe(longArgv);
		expect(full.input).toBe(longArgv);
		expect(full.placement?.candidates).toHaveLength(1);
		expect(full.placement?.candidates[0]?.hostname).toBe("ubu1");
	});

	it("waits briefly for a reconnecting worker WebSocket tunnel instead of failing immediately", async () => {
		const owner = ownerClients();
		await owner.cluster.putRepo({
			repo: create(RepoSchema, {
				id: "proj-reconnect",
				url: "https://example.com/proj-reconnect.git",
				branch: "main",
			}),
		});
		const joiner = workerClients(JOIN_TOKEN, "node-reconn", "ubu-reconn");
		const joined = await joiner.cluster.join({});
		const worker = workerClients(OWNER_TOKEN, "node-reconn", "ubu-reconn");
		await worker.cluster.heartbeat(
			create(HeartbeatRequestSchema, {
				clusterId: joined.clusterId,
				resources: create(ResourcesSchema, {
					arch: "amd64",
					cpus: 16,
					memoryBytes: BigInt(32 * 1024 ** 3),
					version: "build 195",
					runtimes: ["vm"],
				}),
			}),
		);
		const sess = await owner.sessions.startSession({
			id: "reconn-fox",
			project: "proj-reconnect",
			agent: "test",
		});

		// Start CreateWorkspace while the worker has no active tunnel yet; connect 150ms later.
		const tunnels: Array<Awaited<ReturnType<typeof openMockWorkerTunnel>>> = [];
		const connectTimer = setTimeout(async () => {
			tunnels.push(
				await openMockWorkerTunnel(OWNER_TOKEN, "node-reconn", "ubu-reconn", {
					unary: {
						"/hotbed.v1.WorkspaceService/CreateWorkspace": (reqBytes) => {
							const req = fromBinary(CreateWorkspaceRequestSchema, reqBytes);
							return toBinary(
								WorkspaceSchema,
								create(WorkspaceSchema, {
									id: req.id,
									sessionId: req.sessionId,
									project: "proj-reconnect",
									state: WorkspaceState.IDLE,
									node: "ubu-reconn",
								}),
							);
						},
					},
				}),
			);
		}, 150);

		try {
			const ws = await owner.workspaces.createWorkspace({
				sessionId: sess.id,
				repo: "proj-reconnect",
			});
			expect(ws.state).toBe(WorkspaceState.IDLE);
			expect(ws.node).toBe("ubu-reconn");
		} finally {
			clearTimeout(connectTimer);
			for (const t of tunnels) t.close();
		}
	});

	it("prefers an online node with an active WebSocket tunnel over one reconnecting", async () => {
		const owner = ownerClients();
		await owner.cluster.putRepo({
			repo: create(RepoSchema, {
				id: "proj-tunnel-pref",
				url: "https://example.com/proj-tunnel-pref.git",
				branch: "main",
			}),
		});
		const j1 = workerClients(JOIN_TOKEN, "node-tpref-1", "ubu-tpref-1");
		const joined1 = await j1.cluster.join({});
		const w1 = workerClients(OWNER_TOKEN, "node-tpref-1", "ubu-tpref-1");
		await w1.cluster.heartbeat(
			create(HeartbeatRequestSchema, {
				clusterId: joined1.clusterId,
				resources: create(ResourcesSchema, {
					arch: "amd64",
					cpus: 32,
					memoryBytes: BigInt(64 * 1024 ** 3),
					version: "build 195",
					runtimes: ["vm"],
				}),
			}),
		);

		const j2 = workerClients(JOIN_TOKEN, "node-tpref-2", "vm-tpref-2");
		const joined2 = await j2.cluster.join({});
		const w2 = workerClients(OWNER_TOKEN, "node-tpref-2", "vm-tpref-2");
		await w2.cluster.heartbeat(
			create(HeartbeatRequestSchema, {
				clusterId: joined2.clusterId,
				resources: create(ResourcesSchema, {
					arch: "arm64",
					cpus: 4,
					memoryBytes: BigInt(8 * 1024 ** 3),
					version: "build 195",
					runtimes: ["cladefs"],
				}),
			}),
		);

		const tunnel2 = await openMockWorkerTunnel(OWNER_TOKEN, "node-tpref-2", "vm-tpref-2", {
			unary: {
				"/hotbed.v1.WorkspaceService/CreateWorkspace": (reqBytes) => {
					const req = fromBinary(CreateWorkspaceRequestSchema, reqBytes);
					return toBinary(
						WorkspaceSchema,
						create(WorkspaceSchema, {
							id: req.id,
							sessionId: req.sessionId,
							project: "proj-tunnel-pref",
							state: WorkspaceState.IDLE,
							node: "vm-tpref-2",
						}),
					);
				},
			},
		});

		try {
			const sess = await owner.sessions.startSession({
				id: "tpref-owl",
				project: "proj-tunnel-pref",
				agent: "test",
			});
			const ws = await owner.workspaces.createWorkspace({
				sessionId: sess.id,
				repo: "proj-tunnel-pref",
			});
			// ubu-tpref-1 has no active tunnel (even though it has 32 CPUs & 64 GiB RAM),
			// so placement must immediately route to vm-tpref-2 which has a live tunnel.
			expect(ws.node).toBe("vm-tpref-2");
			expect(tunnel2.calls).toContain("/hotbed.v1.WorkspaceService/CreateWorkspace");
		} finally {
			tunnel2.close();
		}
	});

	it("persists base freshens across collection, aggregates phase/step latency, and enriches live queued freshens", async () => {
		const owner = ownerClients();
		await owner.cluster.putRepo({
			repo: create(RepoSchema, {
				id: "proj-freshen-obs",
				url: "https://example.com/proj-freshen-obs.git",
				branch: "main",
			}),
		});
		const j = workerClients(JOIN_TOKEN, "node-fobs-1", "ubu-fobs");
		const joined = await j.cluster.join({});
		const w = workerClients(OWNER_TOKEN, "node-fobs-1", "ubu-fobs");

		const now = Date.now();
		const t0 = BigInt(now - 600_000);
		const tAdmit = BigInt(now - 540_000); // 60s queued
		const tPark = BigInt(now - 400_000);
		const tThaw = BigInt(now - 340_000); // 60s parked
		const tDone = BigInt(now - 100_000);

		// Push a cold build g1 that succeeds, then gets collected from node_state,
		// plus a live queued g2 with a waiting workspace and node admission hold.
		const baseG1 = create(BaseSchema, {
			id: "proj-freshen-obs-g1",
			project: "proj-freshen-obs",
			nodeId: "node-fobs-1",
			generation: 1,
			runtime: "cladefs",
			state: BaseState.WARM,
			cold: true,
			coldReason: "base_image_changed",
			createdAt: t0,
			builtAt: tDone,
			buildSeconds: 440,
			prepSeconds: 12,
			gitSeconds: 18,
			finalizeSeconds: 4,
			peakMemoryBytes: BigInt(6 * 1024 ** 3),
			command: "f-proj-freshen-obs-g1-aaa111",
			steps: [
				create(AppliedStepSchema, { name: "deps", hash: "h1", ran: true, ok: true, seconds: 45 }),
				create(AppliedStepSchema, { name: "build", hash: "h2", ran: true, ok: true, seconds: 310 }),
			],
			phases: [
				create(FreshenPhaseSchema, { name: "clone", startedAt: t0, seconds: 12 }),
				create(FreshenPhaseSchema, { name: "snapshot", startedAt: tDone - 4000n, seconds: 4 }),
			],
		});
		const cmdG1 = create(CommandSchema, {
			id: "f-proj-freshen-obs-g1-aaa111",
			nodeId: "node-fobs-1",
			project: "proj-freshen-obs",
			argv: "freshen proj-freshen-obs g1",
			kind: "freshen",
			state: CommandState.SUCCEEDED,
			queuedAt: t0,
			startedAt: tAdmit,
			endedAt: tDone - 4000n,
			limits: create(CommandLimitsSchema, { memoryLowBytes: BigInt(5 * 1024 ** 3) }),
			timeline: [
				create(CommandEventSchema, { at: t0, what: "queued", detail: "base proj-freshen-obs-g1" }),
				create(CommandEventSchema, { at: tAdmit, what: "admitted" }),
				create(CommandEventSchema, { at: tPark, what: "parked", detail: "memory pressure" }),
				create(CommandEventSchema, { at: tThaw, what: "thawed" }),
				create(CommandEventSchema, { at: tDone - 4000n, what: "exited", detail: "exit 0" }),
			],
		});

		const tQ = BigInt(now - 120_000);
		const baseG2 = create(BaseSchema, {
			id: "proj-freshen-obs-g2",
			project: "proj-freshen-obs",
			nodeId: "node-fobs-1",
			generation: 2,
			runtime: "cladefs",
			state: BaseState.BUILDING,
			cold: false,
			fromBaseId: "proj-freshen-obs-g1",
			createdAt: tQ,
			command: "f-proj-freshen-obs-g2-bbb222",
		});
		const cmdG2 = create(CommandSchema, {
			id: "f-proj-freshen-obs-g2-bbb222",
			nodeId: "node-fobs-1",
			project: "proj-freshen-obs",
			argv: "freshen proj-freshen-obs g2",
			kind: "freshen",
			state: CommandState.QUEUED,
			queuedAt: tQ,
			reason: "waiting for memory: needs 6.0 GiB, 2.0 GiB left",
			limits: create(CommandLimitsSchema, { memoryLowBytes: BigInt(6 * 1024 ** 3) }),
			timeline: [
				create(CommandEventSchema, { at: tQ, what: "queued", detail: "base proj-freshen-obs-g2" }),
			],
		});
		const wsWaiting = create(WorkspaceSchema, {
			id: "ws-wait-g2",
			nodeId: "node-fobs-1",
			project: "proj-freshen-obs",
			baseId: "proj-freshen-obs-g2",
			state: WorkspaceState.PREPARING,
			createdAt: tQ,
		});

		await w.cluster.pushEvents(
			create(PushEventsRequestSchema, {
				clusterId: joined.clusterId,
				epoch: "ep-fobs-1",
				checkpoint: create(CheckpointSchema, { seq: 0n }),
			}),
		);
		await w.cluster.pushEvents(
			create(PushEventsRequestSchema, {
				clusterId: joined.clusterId,
				epoch: "ep-fobs-1",
				events: [
					create(EventSchema, {
						seq: 1n,
						at: tDone,
						change: {
							case: "command",
							value: create(CommandChangeSchema, { what: "exited", command: cmdG1 }),
						},
					}),
					create(EventSchema, {
						seq: 2n,
						at: tDone,
						change: {
							case: "base",
							value: create(BaseChangeSchema, { what: "warm", base: baseG1 }),
						},
					}),
					// Collect g1 and forget its command: base_freshens MUST retain it!
					create(EventSchema, {
						seq: 3n,
						at: tDone + 1000n,
						change: {
							case: "base",
							value: create(BaseChangeSchema, { what: "collected", base: baseG1 }),
						},
					}),
					create(EventSchema, {
						seq: 4n,
						at: tDone + 1000n,
						change: {
							case: "command",
							value: create(CommandChangeSchema, { what: "forgotten", command: cmdG1 }),
						},
					}),
					create(EventSchema, {
						seq: 5n,
						at: tQ,
						change: {
							case: "base",
							value: create(BaseChangeSchema, { what: "building", base: baseG2 }),
						},
					}),
					create(EventSchema, {
						seq: 6n,
						at: tQ,
						change: {
							case: "command",
							value: create(CommandChangeSchema, { what: "queued", command: cmdG2 }),
						},
					}),
					create(EventSchema, {
						seq: 7n,
						at: tQ,
						change: {
							case: "workspace",
							value: { what: "created", workspace: wsWaiting },
						},
					}),
				],
			}),
		);

		await w.cluster.heartbeat(
			create(HeartbeatRequestSchema, {
				clusterId: joined.clusterId,
				resources: create(ResourcesSchema, {
					arch: "amd64",
					cpus: 16,
					memoryBytes: BigInt(16 * 1024 ** 3),
				}),
				admission: create(AdmissionSchema, {
					holding: true,
					reason: "memory reserved 14.0 GiB",
					signals: [
						create(AdmissionSignalSchema, {
							name: "memory-reserved",
							value: 14 * 1024 ** 3,
							limit: 13.8 * 1024 ** 3,
							unit: "bytes",
							holding: true,
							waiting: 1,
						}),
					],
					queued: 1,
				}),
				commands: [
					create(CommandUsageSchema, {
						id: "f-proj-freshen-obs-g2-bbb222",
						reason: "waiting for memory: needs 6.0 GiB, 1.5 GiB left",
					}),
				],
			}),
		);

		const list = await owner.cluster.listFreshens({ project: "proj-freshen-obs" });
		expect(list.freshens).toHaveLength(2);
		// Active queued freshen g2 sorts first.
		expect(list.freshens[0].id).toBe("f-proj-freshen-obs-g2-bbb222");
		expect(list.freshens[0].state).toBe(FreshenState.QUEUED);
		expect(list.freshens[0].waitingWorkspaces).toEqual(["ws-wait-g2"]);
		expect(list.freshens[0].reason).toContain("needs 6.0 GiB, 1.5 GiB left");
		expect(list.freshens[0].queueSeconds).toBeGreaterThanOrEqual(100);

		// Collected g1 is still preserved with full phase, step, queue, and parked telemetry.
		expect(list.freshens[1].id).toBe("f-proj-freshen-obs-g1-aaa111");
		expect(list.freshens[1].state).toBe(FreshenState.SUCCEEDED);
		expect(list.freshens[1].coldReason).toBe("base_image_changed");
		expect(list.freshens[1].queueSeconds).toBe(60);
		expect(list.freshens[1].parks).toBe(1);
		expect(list.freshens[1].parkedSeconds).toBe(60);
		expect(list.freshens[1].gitSeconds).toBe(18);
		expect(list.freshens[1].finalizeSeconds).toBe(4);

		// Summary aggregates slowest steps and node/project rollup.
		expect(list.summary?.active).toBe(1);
		expect(list.summary?.queued).toBe(1);
		expect(list.summary?.succeeded).toBe(1);
		expect(list.summary?.waitingWorkspaces).toBe(1);
		expect(list.summary?.slowestSteps[0].step).toBe("build");
		expect(list.summary?.slowestSteps[0].maxSeconds).toBe(310);
		expect(list.summary?.byNodeProject[0].coldReasons.base_image_changed).toBe(1);

		// GetFreshen returns live admission snapshot for active g2.
		const detail = await owner.cluster.getFreshen({ id: "f-proj-freshen-obs-g2-bbb222" });
		expect(detail.freshen?.baseId).toBe("proj-freshen-obs-g2");
		expect(detail.nodeAdmission?.holding).toBe(true);

		// GetFreshen reads the one freshen it names (by ID, or else by base ID),
		// never every stored freshen and the whole event log.
		const store = await runInDurableObject(
			env.CONTROLLER.getByName("default"),
			(instance) => (instance as any).store as ControllerStore,
		);
		const listAll = vi.spyOn(store.freshens, "list");
		try {
			const byBase = await owner.cluster.getFreshen({ id: "proj-freshen-obs-g1" });
			expect(byBase.freshen?.id).toBe("f-proj-freshen-obs-g1-aaa111");
			expect(byBase.freshen?.state).toBe(FreshenState.SUCCEEDED);
			expect(byBase.nodeAdmission).toBeUndefined();
			const live = await owner.cluster.getFreshen({ id: "proj-freshen-obs-g2" });
			expect(live.freshen?.waitingWorkspaces).toEqual(["ws-wait-g2"]);
			expect(live.freshen?.reason).toContain("needs 6.0 GiB, 1.5 GiB left");
			await expect(owner.cluster.getFreshen({ id: "proj-freshen-obs-g9" })).rejects.toThrow(
				"no base freshen proj-freshen-obs-g9",
			);
			expect(listAll).not.toHaveBeenCalled();
		} finally {
			listAll.mockRestore();
		}
	});

	it("broadcasts external stop/pause interventions over /ws/questions to wake the owning T3 thread", async () => {
		const owner = ownerClients();
		const nodeId = "node-iv-bridge";
		const hostname = "ubu-iv";
		const sessId = "serene-skink-iv";
		const threadId = "t3-thread-iv-1";
		const cmdId = "2unymhaqoe";

		await owner.cluster.addProject({ name: "proj-iv" });
		await owner.sessions.startSession({
			id: sessId,
			project: "proj-iv",
			t3codeThreadId: threadId,
		});

		const wc = workerClients(OWNER_TOKEN, nodeId, hostname);
		const joined = await wc.cluster.join({});
		await wc.cluster.heartbeat({
			clusterId: joined.clusterId,
			resources: create(ResourcesSchema, { arch: "amd64", cpus: 8, memoryBytes: 16n << 30n }),
		});
		await wc.cluster.pushEvents({
			clusterId: joined.clusterId,
			checkpoint: create(CheckpointSchema, {
				seq: 1n,
				commands: [
					create(CommandSchema, {
						id: cmdId,
						workspaceId: "ws-iv",
						sessionId: sessId,
						state: CommandState.RUNNING,
						argv: "cargo test -p cladefs",
					}),
				],
			}),
		});

		const tunnel = await openMockWorkerTunnel(OWNER_TOKEN, nodeId, hostname, {
			unary: {
				"/hotbed.v1.WorkspaceService/StopCommand": () =>
					encodeProto(
						CommandSchema,
						create(CommandSchema, {
							id: cmdId,
							workspaceId: "ws-iv",
							sessionId: sessId,
							state: CommandState.CANCELLED,
							argv: "cargo test -p cladefs",
							interventions: [
								create(CommandInterventionSchema, {
									seq: 1,
									kind: InterventionKind.STOP,
									comment: "stopping slow test",
									diagnosed: true,
									by: create(StampSchema, { host: "ramon-mac", at: BigInt(Date.now()) }),
								}),
							],
						}),
					),
			},
		});

		const qRes = await SELF.fetch("https://controller.test/ws/questions", {
			headers: {
				Upgrade: "websocket",
				Authorization: `Bearer ${OWNER_TOKEN}`,
				"X-Hotbed-Host": "ramon-mac",
			},
		});
		expect(qRes.status).toBe(101);
		const qws = qRes.webSocket!;
		qws.accept();
		const frames: unknown[] = [];
		qws.addEventListener("message", (ev) => {
			const raw = typeof ev.data === "string" ? ev.data : new TextDecoder().decode(ev.data);
			frames.push(JSON.parse(raw));
		});

		try {
			// Stopping from the owning session itself must NOT broadcast an external intervention wake.
			await owner.workspaces.stopCommand({ id: cmdId, sessionId: sessId, comment: "self stop" });
			await new Promise((r) => setTimeout(r, 25));
			expect(frames.filter((f) => (f as { type?: string }).type === "intervention")).toHaveLength(
				0,
			);

			// Stopping externally (no sessionId, e.g. from cockpit or user CLI) MUST broadcast.
			await owner.workspaces.stopCommand({
				id: cmdId,
				comment: "stopping slow test",
				diagnose: true,
			});
			await new Promise((r) => setTimeout(r, 25));
			const ivFrames = frames.filter(
				(f) => (f as { type?: string }).type === "intervention",
			) as Array<{
				type: string;
				intervention: {
					commandId: string;
					seq: number;
					kind: string;
					sessionId: string;
					t3codeThreadId: string;
					by: string;
					comment: string;
					diagnosed: boolean;
				};
			}>;
			expect(ivFrames).toHaveLength(1);
			expect(ivFrames[0].intervention).toMatchObject({
				commandId: cmdId,
				seq: 1,
				kind: "stop",
				sessionId: sessId,
				t3codeThreadId: threadId,
				comment: "stopping slow test",
				diagnosed: true,
			});
		} finally {
			qws.close(1000, "test done");
			tunnel.close();
		}
	});

	it("broadcasts newly deliverable memories over /ws/questions to live T3 sessions that would have received them", async () => {
		const owner = ownerClients();
		await owner.cluster.addProject({ name: "mem-proj-a" });
		await owner.cluster.addProject({ name: "mem-proj-b" });

		// Live T3 sessions across two projects, plus an ended session and a non-T3 session.
		await owner.sessions.startSession({
			id: "mem-a-1",
			project: "mem-proj-a",
			t3codeThreadId: "t3-mem-a-1",
		});
		await owner.sessions.startSession({
			id: "mem-a-author",
			project: "mem-proj-a",
			t3codeThreadId: "t3-mem-a-author",
		});
		await owner.sessions.startSession({
			id: "mem-a-plain",
			project: "mem-proj-a",
		});
		await owner.sessions.startSession({
			id: "mem-a-ended",
			project: "mem-proj-a",
			t3codeThreadId: "t3-mem-a-ended",
		});
		await owner.sessions.endSession({ id: "mem-a-ended" });
		await owner.sessions.startSession({
			id: "mem-b-1",
			project: "mem-proj-b",
			t3codeThreadId: "t3-mem-b-1",
		});

		const qRes = await SELF.fetch("https://controller.test/ws/questions", {
			headers: {
				Upgrade: "websocket",
				Authorization: `Bearer ${OWNER_TOKEN}`,
				"X-Hotbed-Host": "ramon-mac",
			},
		});
		expect(qRes.status).toBe(101);
		const qws = qRes.webSocket!;
		qws.accept();

		type MemoryFrame = {
			type: "memory";
			memory: {
				memory: { id: number; slug: string; project?: string; summary: string };
				targets: Array<{ t3codeThreadId: string; ref: string }>;
				event: string;
				supersedesIds?: number[];
				reason?: string;
			};
		};
		const memoryFrames: MemoryFrame[] = [];
		qws.addEventListener("message", (ev) => {
			const raw = typeof ev.data === "string" ? ev.data : new TextDecoder().decode(ev.data);
			const parsed = JSON.parse(raw) as { type?: string };
			if (parsed.type === "memory") {
				memoryFrames.push(parsed as MemoryFrame);
			}
		});

		try {
			// 1. Project memory added by mem-a-author -> notifies ONLY t3-mem-a-1
			// (excludes author, ended session, non-T3 session, and mem-proj-b).
			const mProj = await owner.memories.proposeMemory({
				sessionId: "mem-a-author",
				rationale: "proj-a quirk",
				content: create(MemoryContentSchema, {
					slug: "shared-slug",
					summary: "Proj A version of shared-slug.",
					body: "Body A",
				}),
			});
			await new Promise((r) => setTimeout(r, 25));
			expect(memoryFrames).toHaveLength(1);
			expect(memoryFrames[0].memory.event).toBe("created");
			expect(memoryFrames[0].memory.memory.id).toBe(mProj.id);
			expect(memoryFrames[0].memory.targets).toEqual([
				{ t3codeThreadId: "t3-mem-a-1", ref: "shared-slug" },
			]);

			// 2. Global memory with same slug ("shared-slug") added by user ->
			// notifies all live T3 sessions, qualifying ref as global/shared-slug
			// for mem-proj-a (which shadows it) and bare shared-slug for mem-proj-b.
			const mGlobal = await owner.memories.proposeMemory({
				global: true,
				content: create(MemoryContentSchema, {
					slug: "shared-slug",
					summary: "Global version of shared-slug.",
					body: "Body Global",
				}),
			});
			await new Promise((r) => setTimeout(r, 25));
			expect(memoryFrames).toHaveLength(2);
			expect(memoryFrames[1].memory.memory.id).toBe(mGlobal.id);
			const targetMap = new Map(
				memoryFrames[1].memory.targets.map((t) => [t.t3codeThreadId, t.ref]),
			);
			expect(targetMap.get("t3-mem-a-1")).toBe("global/shared-slug");
			expect(targetMap.get("t3-mem-a-author")).toBe("global/shared-slug");
			expect(targetMap.get("t3-mem-b-1")).toBe("shared-slug");
			expect(targetMap.has("t3-mem-a-ended")).toBe(false);

			// 3. Plain text edit (same scope) must NOT broadcast.
			await owner.memories.reviseMemory({
				id: mProj.id,
				content: create(MemoryContentSchema, {
					summary: "Updated Proj A summary.",
				}),
			});
			await new Promise((r) => setTimeout(r, 25));
			expect(memoryFrames).toHaveLength(2);

			// 4. Promote a proj-a memory to global -> notifies ONLY mem-proj-b
			// (mem-proj-a sessions already received it).
			const mPromotable = await owner.memories.proposeMemory({
				project: "mem-proj-a",
				content: create(MemoryContentSchema, {
					slug: "promotable-rule",
					summary: "Starts in proj A.",
					body: "Body",
				}),
			});
			await new Promise((r) => setTimeout(r, 25));
			expect(memoryFrames).toHaveLength(3);
			await owner.memories.reviseMemory({
				id: mPromotable.id,
				global: true,
			});
			await new Promise((r) => setTimeout(r, 25));
			expect(memoryFrames).toHaveLength(4);
			expect(memoryFrames[3].memory.event).toBe("promoted");
			const promotedTargets = new Map(
				memoryFrames[3].memory.targets.map((t) => [t.t3codeThreadId, t.ref]),
			);
			expect(promotedTargets.get("t3-mem-b-1")).toBe("promotable-rule");
			expect(promotedTargets.has("t3-mem-a-1")).toBe(false);
			expect(promotedTargets.has("t3-mem-a-author")).toBe(false);
			expect(promotedTargets.has("t3-mem-a-ended")).toBe(false);

			// 5. Move a proj-a memory to proj-b -> notifies mem-proj-a ("unscoped")
			// AND mem-proj-b ("moved").
			const mMovable = await owner.memories.proposeMemory({
				project: "mem-proj-a",
				content: create(MemoryContentSchema, {
					slug: "movable-rule",
					summary: "Moving to proj B.",
					body: "Body",
				}),
			});
			await new Promise((r) => setTimeout(r, 25));
			expect(memoryFrames).toHaveLength(5);
			await owner.memories.reviseMemory({
				id: mMovable.id,
				project: "mem-proj-b",
			});
			await new Promise((r) => setTimeout(r, 25));
			expect(memoryFrames).toHaveLength(7);
			expect(memoryFrames[5].memory.event).toBe("unscoped");
			expect(new Set(memoryFrames[5].memory.targets.map((t) => t.t3codeThreadId))).toEqual(
				new Set(["t3-mem-a-1", "t3-mem-a-author"]),
			);
			expect(memoryFrames[6].memory.event).toBe("moved");
			expect(memoryFrames[6].memory.targets).toEqual([
				{ t3codeThreadId: "t3-mem-b-1", ref: "movable-rule" },
			]);

			// 6. Archive & restore: archiving notifies sessions that saw it (with
			// reason); restoring notifies only sessions started AFTER archival.
			await owner.memories.archiveMemory({ id: mMovable.id, reason: "temporary" });
			await new Promise((r) => setTimeout(r, 25));
			expect(memoryFrames).toHaveLength(8);
			expect(memoryFrames[7].memory.event).toBe("archived");
			expect(memoryFrames[7].memory.reason).toBe("temporary");
			expect(memoryFrames[7].memory.targets).toEqual([
				{ t3codeThreadId: "t3-mem-b-1", ref: "movable-rule" },
			]);

			await new Promise((r) => setTimeout(r, 5));
			await owner.sessions.startSession({
				id: "mem-b-after-archive",
				project: "mem-proj-b",
				t3codeThreadId: "t3-mem-b-after-archive",
			});
			await owner.memories.restoreMemory({ id: mMovable.id });
			await new Promise((r) => setTimeout(r, 25));
			expect(memoryFrames).toHaveLength(9);
			expect(memoryFrames[8].memory.event).toBe("restored");
			expect(memoryFrames[8].memory.targets).toEqual([
				{ t3codeThreadId: "t3-mem-b-after-archive", ref: "movable-rule" },
			]);

			// 7. Delete an active memory -> notifies sessions that saw it; deleting
			// an already-archived memory must NOT broadcast.
			await owner.memories.deleteMemory({ id: mMovable.id });
			await new Promise((r) => setTimeout(r, 25));
			expect(memoryFrames).toHaveLength(10);
			expect(memoryFrames[9].memory.event).toBe("deleted");
			expect(new Set(memoryFrames[9].memory.targets.map((t) => t.t3codeThreadId))).toEqual(
				new Set(["t3-mem-b-1", "t3-mem-b-after-archive"]),
			);

			const mArchThenDel = await owner.memories.proposeMemory({
				project: "mem-proj-a",
				content: create(MemoryContentSchema, {
					slug: "archive-then-delete",
					summary: "Will be archived then deleted.",
					body: "Body",
				}),
			});
			await owner.memories.archiveMemory({
				id: mArchThenDel.id,
				sessionId: "mem-a-author",
				reason: "superseded manually",
			});
			await new Promise((r) => setTimeout(r, 25));
			// Author excluded from archive notification.
			const archFrame = memoryFrames[memoryFrames.length - 1];
			expect(archFrame.memory.event).toBe("archived");
			expect(archFrame.memory.targets).toEqual([
				{ t3codeThreadId: "t3-mem-a-1", ref: "archive-then-delete" },
			]);
			const countBeforeDelArchived = memoryFrames.length;
			await owner.memories.deleteMemory({ id: mArchThenDel.id });
			await new Promise((r) => setTimeout(r, 25));
			expect(memoryFrames).toHaveLength(countBeforeDelArchived);

			// 8. Demote global -> project: sessions in OTHER projects get "unscoped",
			// sessions in the narrowed project do NOT.
			await owner.memories.reviseMemory({
				id: mPromotable.id,
				project: "mem-proj-b",
			});
			await new Promise((r) => setTimeout(r, 25));
			const demoteFrame = memoryFrames[memoryFrames.length - 1];
			expect(demoteFrame.memory.event).toBe("unscoped");
			const demoteThreads = new Set(demoteFrame.memory.targets.map((t) => t.t3codeThreadId));
			expect(demoteThreads.has("t3-mem-a-1")).toBe(true);
			expect(demoteThreads.has("t3-mem-a-author")).toBe(true);
			expect(demoteThreads.has("t3-mem-b-1")).toBe(false);

			// 9. Project memory superseding a global memory revokes the global
			// memory for other projects ("superseded") while delivering the
			// replacement to the target project ("created" with supersedesIds).
			const mGlobalToSupersede = await owner.memories.proposeMemory({
				global: true,
				content: create(MemoryContentSchema, {
					slug: "global-to-narrow",
					summary: "Global rule about to be replaced by proj-a.",
					body: "Body",
				}),
			});
			await new Promise((r) => setTimeout(r, 25));
			const countBeforeNarrowSup = memoryFrames.length;
			const mNarrowSup = await owner.memories.proposeMemory({
				project: "mem-proj-a",
				supersedesIds: [mGlobalToSupersede.id],
				content: create(MemoryContentSchema, {
					slug: "proj-a-replacement",
					summary: "Replaces global-to-narrow for proj-a only.",
					body: "New body",
				}),
			});
			await new Promise((r) => setTimeout(r, 25));
			expect(memoryFrames).toHaveLength(countBeforeNarrowSup + 2);
			const supRevFrame = memoryFrames[countBeforeNarrowSup];
			expect(supRevFrame.memory.event).toBe("superseded");
			expect(supRevFrame.memory.memory.id).toBe(mGlobalToSupersede.id);
			const supRevThreads = new Set(supRevFrame.memory.targets.map((t) => t.t3codeThreadId));
			expect(supRevThreads.has("t3-mem-b-1")).toBe(true);
			expect(supRevThreads.has("t3-mem-a-1")).toBe(false);
			const supAddFrame = memoryFrames[countBeforeNarrowSup + 1];
			expect(supAddFrame.memory.event).toBe("created");
			expect(supAddFrame.memory.memory.id).toBe(mNarrowSup.id);
			expect(supAddFrame.memory.supersedesIds).toEqual([mGlobalToSupersede.id]);

			// 10. Superseding project memory carries supersedesIds & keeps qualified ref.
			const countBeforeSup = memoryFrames.length;
			const mSup = await owner.memories.proposeMemory({
				project: "mem-proj-a",
				supersedesIds: [mProj.id],
				content: create(MemoryContentSchema, {
					slug: "shared-slug",
					summary: "Supersedes old proj A memory.",
					body: "New body",
				}),
			});
			await new Promise((r) => setTimeout(r, 25));
			expect(memoryFrames).toHaveLength(countBeforeSup + 1);
			expect(memoryFrames[countBeforeSup].memory.memory.id).toBe(mSup.id);
			expect(memoryFrames[countBeforeSup].memory.supersedesIds).toEqual([mProj.id]);
			// Still qualified as mem-proj-a/shared-slug because global/shared-slug exists!
			expect(memoryFrames[countBeforeSup].memory.targets.map((t) => t.ref)).toEqual([
				"mem-proj-a/shared-slug",
				"mem-proj-a/shared-slug",
			]);

			// 11. Startup cap ("that they would have received"): a memory pushed
			// past the shared count limit is omitted from startupIndex and must
			// NOT broadcast on restore OR on archive/delete.
			await owner.cluster.addProject({ name: "mem-proj-cap" });
			const mOld = await owner.memories.proposeMemory({
				project: "mem-proj-cap",
				content: create(MemoryContentSchema, {
					slug: "oldest-capped",
					summary: "Will be pushed past the startup cap.",
					body: "Oldest body",
				}),
			});
			await owner.memories.archiveMemory({ id: mOld.id, reason: "park" });
			// The first filler can reuse the archived rank. Give a full briefing higher priority.
			const { budget } = await owner.memories.listMemories({
				projectScope: { case: "project", value: "mem-proj-cap" },
			});
			for (let i = 0; i <= budget!.maxCount; i++) {
				await owner.memories.proposeMemory({
					project: "mem-proj-cap",
					content: create(MemoryContentSchema, {
						slug: `cap-filler-${i}`,
						summary: `Filler memory ${i}`,
						body: `Body ${i}`,
					}),
				});
			}
			await owner.sessions.startSession({
				id: "mem-cap-live",
				project: "mem-proj-cap",
				t3codeThreadId: "t3-mem-cap-live",
			});
			const countBeforeRestore = memoryFrames.length;
			await owner.memories.restoreMemory({ id: mOld.id });
			await owner.memories.archiveMemory({ id: mOld.id, reason: "still capped" });
			await new Promise((r) => setTimeout(r, 25));
			expect(memoryFrames).toHaveLength(countBeforeRestore);
		} finally {
			qws.close(1000, "test done");
		}
	});

	it("defers pre-existing review findings and submits them as board issues when the review closes", async () => {
		const owner = ownerClients();
		await owner.cluster.addProject({ name: "proj-rev-close" });
		const sess = await owner.sessions.startSession({
			id: "rev-impl",
			agent: "test",
			project: "proj-rev-close",
			model: "claude-opus-5-5",
		});

		const rev = await seedReview({
			sessionId: sess.id,
			model: "claude-opus-5-5",
			title: "Tighten lease renewal",
			repo: "https://github.com/example/proj-rev-close.git",
			base: "a".repeat(40),
			head: "b".repeat(40),
		});

		// Cannot close before a reviewer finishes.
		await expect(owner.reviews.closeReview({ id: rev.id, sessionId: sess.id })).rejects.toThrow(
			/wait for reviewers to finish/,
		);

		await owner.reviews.startReview({
			id: rev.id,
			sessionId: sess.id,
			model: "gemini-4-neon",
			subagent: "code-reviewer",
		});

		const added = await owner.reviews.addFindings({
			reviewId: rev.id,
			sessionId: sess.id,
			findings: [
				{
					shortSummary: "Renewal drops lock early",
					summary: "Lock is released before writing the new deadline.",
					severity: "important",
					category: "correctness",
					verdict: "CONFIRMED",
					file: "lease.go",
					line: 42,
				},
				{
					shortSummary: "Heartbeat map leaks closed sessions",
					summary: "Stale entries in heartbeats are never pruned outside this diff.",
					failureScenario: "Long-lived controller grows memory without bound.",
					severity: "pre_existing",
					category: "memory-leak",
					verdict: "CONFIRMED",
					locations: [
						{
							path: "heartbeat.go",
							startLine: 88,
							endLine: 94,
							excerpt: "h.entries[id] = now\n// never deleted",
						},
					],
				},
				{
					shortSummary: "Old parser skips check",
					summary: "Looks unchecked in legacy.go.",
					severity: "pre_existing",
					category: "correctness",
					file: "legacy.go",
					line: 10,
				},
			],
		});
		const [fInDiff, fPreReal, fPreBogus] = added.findings;
		expect(fPreReal.severity).toBe(FindingSeverity.PRE_EXISTING);

		// User can send FILE_ISSUE quick response before close.
		const quickEv = await owner.reviews.respond({
			reviewId: rev.id,
			findingId: fPreReal.id,
			quick: QuickResponse.FILE_ISSUE,
			text: "track this on the board",
			actorKind: ActorKind.USER,
		});
		expect(quickEv.quick).toBe(QuickResponse.FILE_ISSUE);

		await owner.reviews.finishReview({
			id: rev.id,
			sessionId: sess.id,
			summary: "1 in-diff, 2 pre-existing",
		});

		// Cannot close while findings are still OPEN (implementer has not triaged them yet).
		await expect(owner.reviews.closeReview({ id: rev.id, sessionId: sess.id })).rejects.toThrow(
			/undecided findings/,
		);

		// Accept in-diff finding: still blocks close until resolved.
		await owner.reviews.decideFindings({
			reviewId: rev.id,
			findingIds: [fInDiff.id],
			decision: FindingDecision.ACCEPTED,
			sessionId: sess.id,
			reason: "fixing now",
		});
		await owner.reviews.decideFindings({
			reviewId: rev.id,
			findingIds: [fPreReal.id],
			decision: FindingDecision.DEFERRED,
			sessionId: sess.id,
			reason: "confirmed outside this diff; needs separate PR",
		});
		await owner.reviews.decideFindings({
			reviewId: rev.id,
			findingIds: [fPreBogus.id],
			decision: FindingDecision.INVALID,
			sessionId: sess.id,
			evidence: "legacy.go:4 already validates input before line 10",
		});

		// Still no board issue created before the review is closed.
		const tasksBefore = await owner.board.listBoardTasks({
			scope: { case: "project", value: "proj-rev-close" },
		});
		expect(tasksBefore.tasks).toHaveLength(0);

		// Cannot close while fInDiff is still ACCEPTED.
		await expect(owner.reviews.closeReview({ id: rev.id, sessionId: sess.id })).rejects.toThrow(
			/accepted findings not yet resolved/,
		);

		// Until fInDiff is resolved, session start and poll remind the requester of it.
		const pollBefore = await owner.sessions.poll({ sessionId: sess.id, timeoutSeconds: 1 });
		expect(pollBefore.reminder).toContain(
			`review ${rev.id} (Tighten lease renewal): accepted, not yet resolved: #${fInDiff.id}`,
		);

		// Marking the last accepted finding fixed resolves every finding: the
		// review closes by itself and files the deferred one.
		const decided = await owner.reviews.decideFindings({
			reviewId: rev.id,
			findingIds: [fInDiff.id],
			decision: FindingDecision.FIXED,
			sessionId: sess.id,
			fix: { commit: "c".repeat(40), locations: [], notes: "hold lock across write" },
		});
		expect(decided.reviewClosed).toBe(true);
		const pollAfter = await owner.sessions.poll({ sessionId: sess.id, timeoutSeconds: 1 });
		expect(pollAfter.reminder ?? "").not.toContain(`review ${rev.id} `);

		// Closing by hand, as agents used to have to, finds it closed and returns it.
		const closed = await owner.reviews.closeReview({
			id: rev.id,
			sessionId: sess.id,
			reason: "all findings triaged",
		});
		expect(closed.state).toBe(ReviewState.CLOSED);
		expect(closed.closed?.session).toBe(sess.id);
		expect(closed.closed?.reason).toBe("closed by itself: every finding resolved");

		const closedInDiff = closed.findings.find((f) => f.id === fInDiff.id)!;
		const closedPreReal = closed.findings.find((f) => f.id === fPreReal.id)!;
		const closedPreBogus = closed.findings.find((f) => f.id === fPreBogus.id)!;
		expect(closedInDiff.boardTaskId).toBe(0n);
		expect(closedPreBogus.boardTaskId).toBe(0n);
		expect(closedPreReal.boardTaskId).toBeGreaterThan(0n);

		// Verify the normal board issue (ready task) was submitted in the review's project.
		const tasksAfter = await owner.board.listBoardTasks({
			scope: { case: "project", value: "proj-rev-close" },
		});
		expect(tasksAfter.tasks).toHaveLength(1);
		const boardMsg = tasksAfter.tasks[0].message!;
		expect(boardMsg.id).toBe(closedPreReal.boardTaskId);
		expect(boardMsg.task?.state).toBe(BoardTaskState.READY);
		expect(boardMsg.labels).toMatchObject({
			"board.task": "ready",
			review: String(rev.id),
			finding: String(fPreReal.id),
			"pre-existing": "yes",
			category: "memory-leak",
		});
		expect(boardMsg.text).toContain("# Heartbeat map leaks closed sessions");
		expect(boardMsg.text).toContain("heartbeat.go:88-94");
		expect(boardMsg.text).toContain("h.entries[id] = now");
		expect(boardMsg.text).toContain("confirmed outside this diff; needs separate PR");
		expect(boardMsg.text).toContain(`review #${rev.id}`);

		// Post-close guards: closing again changes nothing; cannot start another reviewer, change decisions, or respond on filed finding.
		const again = await owner.reviews.closeReview({ id: rev.id, sessionId: sess.id });
		expect(again.closed).toEqual(closed.closed);
		expect(tasksAfter.tasks).toHaveLength(1);
		await expect(
			owner.reviews.startReview({ id: rev.id, sessionId: sess.id, model: "gpt-5.5-codex" }),
		).rejects.toThrow(/closed review cannot be started/);
		await expect(
			owner.reviews.decideFindings({
				reviewId: rev.id,
				findingIds: [fPreReal.id],
				decision: FindingDecision.OPEN,
				sessionId: sess.id,
			}),
		).rejects.toThrow(/cannot be changed after a review is closed/);
		await expect(
			owner.reviews.respond({
				reviewId: rev.id,
				findingId: fPreReal.id,
				text: "follow up",
				actorKind: ActorKind.USER,
			}),
		).rejects.toThrow(new RegExp(`board issue #${closedPreReal.boardTaskId}`));

		// A review that finishes with no findings closes by itself, without board tasks.
		const cleanRev = await seedReview({
			sessionId: sess.id,
			model: "claude-opus-5-5",
			title: "Clean change",
			base: "a".repeat(40),
			head: "b".repeat(40),
		});
		await owner.reviews.startReview({
			id: cleanRev.id,
			sessionId: sess.id,
			model: "gemini-4-neon",
		});
		const finished = await owner.reviews.finishReview({
			id: cleanRev.id,
			sessionId: sess.id,
			summary: "LGTM",
		});
		expect(finished.state).toBe(ReviewState.CLOSED);
		expect(finished.closed?.reason).toBe("closed by itself: the review left nothing to resolve");
		const cleanTasks = await owner.board.listBoardTasks({
			scope: { case: "project", value: "proj-rev-close" },
		});
		expect(cleanTasks.tasks).toHaveLength(1);
	});

	it("reminds a T3 Code thread's next session of the reviews an earlier one left accepted findings in", async () => {
		const owner = ownerClients();
		await owner.cluster.addProject({ name: "proj-rev-remind" });
		const first = await owner.sessions.startSession({
			id: "rev-remind-one",
			agent: "test",
			project: "proj-rev-remind",
			t3codeThreadId: "t3-rev-remind",
		});
		const rev = await seedReview({
			sessionId: first.id,
			model: "claude-opus-5-5",
			title: "Remind me",
			base: "a".repeat(40),
			head: "b".repeat(40),
		});
		await owner.reviews.startReview({ id: rev.id, sessionId: first.id, model: "gpt-6.2-astra" });
		const { findings } = await owner.reviews.addFindings({
			reviewId: rev.id,
			sessionId: first.id,
			findings: [
				{ shortSummary: "A", summary: "a", severity: "important", file: "a.go", line: 1 },
				{ shortSummary: "B", summary: "b", severity: "nit", file: "b.go", line: 2 },
			],
		});
		await owner.reviews.finishReview({ id: rev.id, sessionId: first.id, summary: "two" });
		await owner.reviews.decideFindings({
			reviewId: rev.id,
			findingIds: [findings[0].id],
			decision: FindingDecision.ACCEPTED,
			sessionId: first.id,
			reason: "will fix",
		});
		await owner.sessions.endSession({ id: first.id });

		const second = await owner.sessions.startSession({
			agent: "test",
			project: "proj-rev-remind",
			t3codeThreadId: "t3-rev-remind",
		});
		expect(second.reminder).toContain(
			`review ${rev.id} (Remind me): accepted, not yet resolved: #${findings[0].id}; undecided: #${findings[1].id}`,
		);
		// A session of another thread is not reminded of it.
		const stranger = await owner.sessions.startSession({
			agent: "test",
			project: "proj-rev-remind",
		});
		expect(stranger.reminder ?? "").not.toContain(`review ${rev.id} `);

		// Deciding one leaves the review open; resolving the last closes it.
		const one = await owner.reviews.decideFindings({
			reviewId: rev.id,
			findingIds: [findings[1].id],
			decision: FindingDecision.WONT_FIX,
			actorKind: ActorKind.USER,
			reason: "fine as is",
		});
		expect(one.reviewClosed).toBe(false);
		const last = await owner.reviews.decideFindings({
			reviewId: rev.id,
			findingIds: [findings[0].id],
			decision: FindingDecision.FIXED,
			actorKind: ActorKind.USER,
			fix: { commit: "d".repeat(40), locations: [], notes: "" },
		});
		expect(last.reviewClosed).toBe(true);
		const third = await owner.sessions.startSession({
			agent: "test",
			project: "proj-rev-remind",
			t3codeThreadId: "t3-rev-remind",
		});
		expect(third.reminder ?? "").not.toContain(`review ${rev.id} `);
	});

	it("accepts case-insensitive finding severity (including pre-existing) and verdict (including none)", async () => {
		const owner = ownerClients();
		await owner.cluster.putRepo({
			repo: create(RepoSchema, {
				id: "proj-rev-case",
				url: "https://github.com/example/proj-rev-case.git",
			}),
		});
		const sess = await owner.sessions.startSession({
			agent: "test",
			project: "proj-rev-case",
		});
		const rev = await seedReview({
			sessionId: sess.id,
			model: "claude-opus-5-5",
			title: "Case normalization",
			base: "a".repeat(40),
			head: "b".repeat(40),
		});
		await owner.reviews.startReview({ id: rev.id, sessionId: sess.id, model: "gpt-6.2-astra" });
		const { findings } = await owner.reviews.addFindings({
			reviewId: rev.id,
			sessionId: sess.id,
			findings: [
				{
					shortSummary: "Upper sev lower verd",
					summary: "defect 1",
					severity: "IMPORTANT",
					verdict: "confirmed",
					file: "a.go",
					line: 1,
				},
				{
					shortSummary: "Hyphen pre-existing",
					summary: "defect 2",
					severity: "pre-existing",
					verdict: "Plausible",
					file: "b.go",
					line: 2,
				},
				{
					shortSummary: "Upper nit none verdict",
					summary: "defect 3",
					severity: " NIT ",
					verdict: "none",
					file: "c.go",
					line: 3,
				},
			],
		});
		expect(findings.map((f) => [f.severity, f.verdict])).toEqual([
			[FindingSeverity.IMPORTANT, FindingVerdict.CONFIRMED],
			[FindingSeverity.PRE_EXISTING, FindingVerdict.PLAUSIBLE],
			[FindingSeverity.NIT, FindingVerdict.UNSPECIFIED],
		]);
	});

	it("returns T3 Code orchestrator instructions (default Claude claude-opus-5-5) and 4-round convergence guidance on startReview without persisting reminder", async () => {
		const owner = ownerClients();
		await owner.cluster.putRepo({
			repo: create(RepoSchema, {
				id: "proj-rev-instr",
				url: "https://github.com/example/proj-rev-instr.git",
			}),
		});
		const sess = await owner.sessions.startSession({
			project: "proj-rev-instr",
			model: "gemini-4-neon",
		});
		const base = "1".repeat(40);
		const seedForHead = (n: number) =>
			seedReview({
				sessionId: sess.id,
				title: `Round ${n}`,
				repo: "https://github.com/example/proj-rev-instr.git",
				base,
				head: String(n).repeat(40),
			});

		// Round 1: startReview returns T3 Code orchestrator instructions defaulting to Claude claude-opus-5-5.
		const r1 = await seedForHead(1);

		const s1 = await owner.reviews.startReview({
			id: r1.id,
			sessionId: sess.id,
			model: "claude-opus-5-5",
		});
		expect(s1.reminder).toContain("orchestrator_capabilities");
		expect(s1.reminder).toContain("delegate_task");
		expect(s1.reminder).toContain('"claudeAgent"');
		expect(s1.reminder).toContain("claude-opus-5-5");
		expect(s1.reminder).toContain(`git diff ${base} ${"1".repeat(40)}`);
		expect(s1.reminder).toContain(`--reviewer 1`);
		expect(s1.reminder).toContain("do not spawn nested sub-agents");
		expect(s1.reminder).toContain("Review round 1 of 4");

		// Idempotent startReview retry also includes the reminder.
		const s1Again = await owner.reviews.startReview({
			id: r1.id,
			sessionId: sess.id,
			model: "claude-opus-5-5",
		});
		expect(s1Again.reminder).toBe(s1.reminder);

		// Non-default model still names the default Claude claude-opus-5-5 and the registered model.
		const s1Other = await owner.reviews.startReview({
			id: r1.id,
			sessionId: sess.id,
			model: "gpt-6.2-astra",
		});
		expect(s1Other.reminder).toContain("claude-opus-5-5");
		expect(s1Other.reminder).toContain("gpt-6.2-astra");
		expect(s1Other.reminder).toContain("--reviewer 2");

		// Transient reminder is never persisted into getReview or listReviews.
		const shown = await owner.reviews.getReview({ id: r1.id });
		expect(shown.reminder).toBeUndefined();
		const listed = await owner.reviews.listReviews({
			scope: { case: "project", value: "proj-rev-instr" },
		});
		expect(listed.reviews[0].reminder).toBeUndefined();

		// A cancelled review does not count toward the round number.
		const cancelled = await seedForHead(2);
		await owner.reviews.cancelReview({
			id: cancelled.id,
			sessionId: sess.id,
			reason: "superseded",
		});

		const r2 = await seedForHead(3);
		const s2 = await owner.reviews.startReview({
			id: r2.id,
			sessionId: sess.id,
			model: "claude-opus-5-5",
		});
		expect(s2.reminder).toContain("Review round 2 of 4");

		// Round 3 (late round): explicitly instructs sub-agent to focus only on extremely important, non-deferrable issues.
		const r3 = await seedForHead(4);
		const s3 = await owner.reviews.startReview({
			id: r3.id,
			sessionId: sess.id,
			model: "claude-opus-5-5",
		});
		expect(s3.reminder).toContain("Review round 3 of 4 (late round");
		expect(s3.reminder).toContain("extremely important");
		expect(s3.reminder).toContain("cannot be deferred");
		expect(s3.reminder).toContain("every fix can introduce new bugs");

		// Round 4 (final round): explicitly instructs stopping after this round.
		const r4 = await seedForHead(5);
		const s4 = await owner.reviews.startReview({
			id: r4.id,
			sessionId: sess.id,
			model: "claude-opus-5-5",
		});
		expect(s4.reminder).toContain("Review round 4 of 4 (final round");
		expect(s4.reminder).toContain("extremely important, non-deferrable");
		expect(s4.reminder).toContain("do not start further review rounds");

		// Whole-tree review (no base) still carries the standing 4-round policy and git show command.
		const whole = await seedReview({
			sessionId: sess.id,
			title: "Whole tree",
			repo: "https://github.com/example/proj-rev-instr.git",
			head: "9".repeat(40),
		});
		const wholeStart = await owner.reviews.startReview({
			id: whole.id,
			sessionId: sess.id,
			model: "claude-opus-5-5",
		});
		expect(wholeStart.reminder).toContain(`git show ${"9".repeat(40)}`);
		expect(wholeStart.reminder).toContain("at most 4 rounds");

		// OrgControllerConfig overrides the default reviewer provider/model immediately with no code change.
		await owner.cluster.setWorkerConfig({
			config: {
				controller: {
					defaultReviewProvider: "codex",
					defaultReviewModel: "gpt-6.2-astra",
				},
			},
		});
		const overridden = await seedReview({
			sessionId: sess.id,
			title: "Overridden reviewer",
			repo: "https://github.com/example/proj-rev-instr.git",
			base,
			head: "a".repeat(40),
		});
		const overriddenStart = await owner.reviews.startReview({
			id: overridden.id,
			sessionId: sess.id,
			model: "gpt-6.2-astra",
		});
		expect(overriddenStart.reminder).toContain("default reviewer: Codex `gpt-6.2-astra`");
		expect(overriddenStart.reminder).toContain('search: "codex"');
		expect(overriddenStart.reminder).toContain('providerInstanceId: "codex"');

		// Clearing the override resets back to the built-in default (Claude claude-opus-5-5).
		await owner.cluster.setWorkerConfig({
			config: {
				controller: {
					defaultReviewProvider: "",
					defaultReviewModel: "",
				},
			},
		});
		const resetRev = await seedReview({
			sessionId: sess.id,
			title: "Reset reviewer",
			repo: "https://github.com/example/proj-rev-instr.git",
			base,
			head: "b".repeat(40),
		});
		const resetStart = await owner.reviews.startReview({
			id: resetRev.id,
			sessionId: sess.id,
			model: "claude-opus-5-5",
		});
		expect(resetStart.reminder).toContain("default reviewer: Claude `claude-opus-5-5`");
		expect(resetStart.reminder).toContain('providerInstanceId: "claudeAgent"');
	});
});

describe("workspace setup revisions", () => {
	// Every setup revision is kept; a session's workspace handed out again
	// runs, first, the steps of the current revision its own revision lacked.
	it("hands a session's workspace out again only after its node runs the steps added or changed since its revision", async () => {
		const owner = ownerClients();
		await owner.cluster.putRepo({
			repo: create(RepoSchema, {
				id: "proj-catchup",
				url: "https://example.com/proj-catchup.git",
				branch: "main",
			}),
		});
		const putStep = (name: string, script: string) =>
			owner.cluster.putStep({
				project: "proj-catchup",
				step: create(StepSchema, { name, script }),
			});
		expect((await putStep("a", "echo a")).setupRevision).toBe(1n);

		const j = workerClients(JOIN_TOKEN, "node-catchup", "ubu-catchup");
		const joined = await j.cluster.join({});
		await workerClients(OWNER_TOKEN, "node-catchup", "ubu-catchup").cluster.heartbeat(
			create(HeartbeatRequestSchema, {
				clusterId: joined.clusterId,
				resources: create(ResourcesSchema, {
					arch: "amd64",
					cpus: 8,
					memoryBytes: BigInt(16 * 1024 ** 3),
					version: "build 195",
					runtimes: ["vm"],
				}),
			}),
		);

		// The worker: one workspace, at the setup revision it was made or
		// resumed for.
		let held: MessageShape<typeof WorkspaceSchema> | undefined;
		const created: Array<MessageShape<typeof CreateWorkspaceRequestSchema>> = [];
		const resumed: Array<MessageShape<typeof CreateWorkspaceRequestSchema>> = [];
		const tunnel = await openMockWorkerTunnel(OWNER_TOKEN, "node-catchup", "ubu-catchup", {
			unary: {
				"/hotbed.v1.WorkspaceService/CreateWorkspace": (reqBytes) => {
					const req = fromBinary(CreateWorkspaceRequestSchema, reqBytes);
					if (req.resume) {
						resumed.push(req);
						held!.setupRevision = req.project!.setupRevision;
						const view = clone(WorkspaceSchema, held!);
						if (req.catchUpSteps.length > 0) view.state = WorkspaceState.PREPARING;
						return toBinary(WorkspaceSchema, view);
					}
					created.push(req);
					held = create(WorkspaceSchema, {
						id: req.id,
						sessionId: req.sessionId,
						project: "proj-catchup",
						state: WorkspaceState.IDLE,
						setupRevision: req.project!.setupRevision,
					});
					return toBinary(WorkspaceSchema, held);
				},
				"/hotbed.v1.WorkspaceService/GetWorkspace": () => toBinary(WorkspaceSchema, held!),
			},
		});
		try {
			const sess = await owner.sessions.startSession({ project: "proj-catchup", agent: "test" });
			const handOut = () =>
				owner.workspaces.createWorkspace({
					sessionId: sess.id,
					repo: "proj-catchup",
					placement: { vmCpus: 2, vmMemoryBytes: 8n << 30n },
				});

			await handOut();
			expect(created.map((r) => r.project?.setupRevision)).toEqual([1n]);
			await handOut();
			expect(resumed).toEqual([]);

			// A step added and a step changed: both, and only they, run.
			await putStep("b", "echo b");
			await putStep("a", "echo a again");
			const ws = await handOut();
			expect(ws.state).toBe(WorkspaceState.PREPARING);
			expect(created.length).toBe(1);
			expect(resumed[0].placement).toMatchObject({ vmCpus: 2, vmMemoryBytes: 8n << 30n });
			expect(
				resumed.map((r) => [r.id, r.project?.setupRevision, r.catchUpSteps.map((s) => s.script)]),
			).toEqual([[held!.id, 3n, ["echo a again", "echo b"]]]);

			// A revision that changed no step: nothing to run, but it moves on.
			await owner.cluster.rebuildProject({ name: "proj-catchup" });
			await handOut();
			expect(
				resumed.slice(1).map((r) => [r.project?.setupRevision, r.catchUpSteps.length]),
			).toEqual([[4n, 0]]);

			// A step removed runs nothing either.
			await owner.cluster.deleteStep({ project: "proj-catchup", name: "b" });
			await handOut();
			expect(
				resumed.slice(2).map((r) => [r.project?.setupRevision, r.catchUpSteps.length]),
			).toEqual([[5n, 0]]);

			// A workspace whose revision is unknown runs every step.
			held!.setupRevision = undefined;
			await putStep("c", "echo c");
			await handOut();
			expect(
				resumed.slice(3).map((r) => [r.project?.setupRevision, r.catchUpSteps.map((s) => s.name)]),
			).toEqual([[6n, ["a", "c"]]]);

			// One at revision 0, a project's first, lacks every step.
			held!.setupRevision = 0n;
			await putStep("d", "echo d");
			await handOut();
			expect(resumed.slice(4).map((r) => r.catchUpSteps.map((s) => s.name))).toEqual([
				["a", "c", "d"],
			]);

			// hotbed step add tried the step in the workspace, at the revision
			// before: it moves on, running nothing.
			expect(held!.setupRevision).toBe(7n);
			const tried = await owner.cluster.putStep({
				project: "proj-catchup",
				step: create(StepSchema, { name: "e", script: "echo e" }),
				triedIn: held!.id,
			});
			expect(tried.setupRevision).toBe(8n);
			expect(
				resumed.slice(5).map((r) => [r.project?.setupRevision, r.catchUpSteps.length]),
			).toEqual([[8n, 0]]);
			// Tried in one a revision behind that: it still lacks what came between.
			held!.setupRevision = 6n;
			await owner.cluster.putStep({
				project: "proj-catchup",
				step: create(StepSchema, { name: "f", script: "echo f" }),
				triedIn: held!.id,
			});
			expect(resumed.length).toBe(6);
			await handOut();
			expect(resumed.slice(6).map((r) => r.catchUpSteps.map((s) => s.name))).toEqual([
				["d", "e", "f"],
			]);
		} finally {
			tunnel.close();
		}
	});

	// The controller deploys before its workers: one built before resume
	// refuses it as a second create of the workspace's ID, and the workspace is
	// handed out as it is, as it was before resume.
	it("hands a workspace out as it is when its worker predates resume", async () => {
		const owner = ownerClients();
		await owner.cluster.putRepo({
			repo: create(RepoSchema, {
				id: "proj-oldworker",
				url: "https://example.com/proj-oldworker.git",
				branch: "main",
			}),
		});
		const j = workerClients(JOIN_TOKEN, "node-oldworker", "ubu-oldworker");
		const joined = await j.cluster.join({});
		await workerClients(OWNER_TOKEN, "node-oldworker", "ubu-oldworker").cluster.heartbeat(
			create(HeartbeatRequestSchema, {
				clusterId: joined.clusterId,
				resources: create(ResourcesSchema, {
					arch: "amd64",
					cpus: 8,
					memoryBytes: BigInt(16 * 1024 ** 3),
					version: "build 383",
					runtimes: ["vm"],
				}),
			}),
		);
		let held: MessageShape<typeof WorkspaceSchema> | undefined;
		const tunnel = await openMockWorkerTunnel(OWNER_TOKEN, "node-oldworker", "ubu-oldworker", {
			unary: {
				"/hotbed.v1.WorkspaceService/CreateWorkspace": (reqBytes) => {
					const req = fromBinary(CreateWorkspaceRequestSchema, reqBytes);
					if (held) throw new HotbedError(ErrorCode.Conflict, `workspace ${req.id} exists`);
					// No setup_revision: the worker does not know it.
					held = create(WorkspaceSchema, {
						id: req.id,
						sessionId: req.sessionId,
						project: "proj-oldworker",
						state: WorkspaceState.IDLE,
					});
					return toBinary(WorkspaceSchema, held);
				},
				"/hotbed.v1.WorkspaceService/GetWorkspace": () => toBinary(WorkspaceSchema, held!),
			},
		});
		try {
			const sess = await owner.sessions.startSession({ project: "proj-oldworker", agent: "test" });
			const first = await owner.workspaces.createWorkspace({
				sessionId: sess.id,
				repo: "proj-oldworker",
			});
			await owner.cluster.putStep({
				project: "proj-oldworker",
				step: create(StepSchema, { name: "a", script: "echo a" }),
			});
			const again = await owner.workspaces.createWorkspace({
				sessionId: sess.id,
				repo: "proj-oldworker",
			});
			expect([again.id, again.state]).toEqual([first.id, WorkspaceState.IDLE]);
		} finally {
			tunnel.close();
		}
	});

	it("listSteps merges worker-reported repo/config steps, overlays checkoutRepo without duplicating, and deleteStep explains repo/config steps", async () => {
		const owner = ownerClients();
		await owner.cluster.addProject({
			name: "proj-reposteps",
			repos: ["https://github.com/org/alpha.git", "https://github.com/org/beta.git"],
		});
		const w1Join = await workerClients(JOIN_TOKEN, "node-rs-1", "node-rs-1").cluster.join({});
		const w2Join = await workerClients(JOIN_TOKEN, "node-rs-2", "node-rs-2").cluster.join({});
		const w1 = workerClients(w1Join.workerToken, "node-rs-1", "node-rs-1");
		const w2 = workerClients(w2Join.workerToken, "node-rs-2", "node-rs-2");

		// w1 reports an older snapshot via checkpoint.
		await w1.cluster.pushEvents({
			clusterId: w1Join.clusterId,
			epoch: "ep-rs-1",
			checkpoint: create(CheckpointSchema, {
				seq: 1n,
				bases: [
					create(BaseSchema, {
						id: "proj-reposteps-g1",
						project: "proj-reposteps",
						generation: 1,
						state: BaseState.WARM,
						steps: [
							create(AppliedStepSchema, {
								name: ".hotbed/05-central",
								hash: "hc1",
								ok: true,
								seconds: 1.5,
							}),
							create(AppliedStepSchema, {
								name: "alpha/10-deps",
								hash: "ha1",
								ok: true,
								seconds: 2.0,
							}),
						],
					}),
				],
				projectSteps: [
					create(ProjectStepsSchema, {
						project: "proj-reposteps",
						readAt: 1000n,
						steps: [
							create(StepSchema, { name: ".hotbed/05-central", script: "echo c1", hash: "hc1" }),
							create(StepSchema, {
								name: "alpha/10-deps",
								script: "cd 'alpha'\necho old",
								hash: "ha1",
							}),
						],
					}),
				],
			}),
		});

		// w2 reports a newer snapshot via an incremental event (higher readAt wins).
		await w2.cluster.pushEvents({
			clusterId: w2Join.clusterId,
			epoch: "ep-rs-2",
			checkpoint: create(CheckpointSchema, { seq: 0n }),
		});
		await w2.cluster.pushEvents({
			clusterId: w2Join.clusterId,
			epoch: "ep-rs-2",
			events: [
				create(EventSchema, {
					seq: 1n,
					at: 2000n,
					change: {
						case: "projectSteps",
						value: create(ProjectStepsSchema, {
							project: "proj-reposteps",
							readAt: 2000n,
							steps: [
								create(StepSchema, { name: ".hotbed/05-central", script: "echo c1", hash: "hc1" }),
								create(StepSchema, {
									name: "alpha/10-deps",
									script: "cd 'alpha'\necho new",
									hash: "ha2",
								}),
								create(StepSchema, {
									name: "beta/20-build",
									script: "cd 'beta'\nmake",
									everyPull: true,
									hash: "hb1",
								}),
							],
						}),
					},
				}),
			],
		});

		// Outside a checkout: returns config-repo + all repos' steps from newest worker report.
		const listed = await owner.cluster.listSteps({ project: "proj-reposteps" });
		expect(listed.steps.map((s) => s.step?.name)).toEqual([
			".hotbed/05-central",
			"alpha/10-deps",
			"beta/20-build",
		]);
		const centralOnW1 = listed.steps[0].nodes.find((n) => n.node === "node-rs-1");
		expect(centralOnW1?.state).toBe(StepState.APPLIED);
		// w1 applied ha1, newest is ha2 -> PENDING on w1.
		const alphaOnW1 = listed.steps[1].nodes.find((n) => n.node === "node-rs-1");
		expect(alphaOnW1?.state).toBe(StepState.PENDING);

		// Inside alpha's checkout: checkoutRepo replaces only alpha/* in place, keeping .hotbed/* and beta/*.
		const overlaid = await owner.cluster.listSteps({
			project: "proj-reposteps",
			checkoutRepo: "alpha",
			steps: [
				create(StepSchema, {
					name: "alpha/10-deps",
					script: "cd 'alpha'\necho local",
					hash: "ha-local",
				}),
				create(StepSchema, {
					name: "alpha/15-extra",
					script: "cd 'alpha'\necho extra",
					hash: "ha-extra",
				}),
			],
		});
		expect(overlaid.steps.map((s) => `${s.step?.name}:${s.step?.hash}`)).toEqual([
			".hotbed/05-central:hc1",
			"alpha/10-deps:ha-local",
			"alpha/15-extra:ha-extra",
			"beta/20-build:hb1",
		]);

		// Deleting all steps locally in alpha (checkoutRepo set, empty steps) removes alpha/* only.
		const cleared = await owner.cluster.listSteps({
			project: "proj-reposteps",
			checkoutRepo: "alpha",
			steps: [],
		});
		expect(cleared.steps.map((s) => s.step?.name)).toEqual([".hotbed/05-central", "beta/20-build"]);

		// Older CLI without checkoutRepo still does not duplicate alpha/*.
		const legacyCli = await owner.cluster.listSteps({
			project: "proj-reposteps",
			steps: [
				create(StepSchema, {
					name: "alpha/10-deps",
					script: "cd 'alpha'\necho legacy",
					hash: "ha-legacy",
				}),
			],
		});
		expect(legacyCli.steps.map((s) => `${s.step?.name}:${s.step?.hash}`)).toEqual([
			".hotbed/05-central:hc1",
			"alpha/10-deps:ha-legacy",
			"beta/20-build:hb1",
		]);

		// deleteStep on a repo or config-repo step explains where its file lives.
		await expect(
			owner.cluster.deleteStep({ project: "proj-reposteps", name: "alpha/10-deps" }),
		).rejects.toThrow(/lives in alpha's \.hotbed\/steps\/10-deps\.sh/);
		await expect(
			owner.cluster.deleteStep({ project: "proj-reposteps", name: "05-central" }),
		).rejects.toThrow(/cluster config repo at projects\/proj-reposteps\/steps\/05-central\.sh/);
	});

	it("submits batched PR review comments, delivers unified ReviewUpdate via poll, and broadcasts over /ws/questions", async () => {
		const owner = ownerClients();
		const sessId = "pr-review-sess";
		const threadId = "t3-thread-pr-review-1";

		await owner.cluster.addProject({ name: "proj-pr-batch" });
		await owner.sessions.startSession({
			id: sessId,
			project: "proj-pr-batch",
			model: "gemini-4-neon",
			t3codeThreadId: threadId,
		});

		const rev = await seedReview({
			sessionId: sessId,
			title: "PR walkthrough batch review",
			base: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			head: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
			model: "gemini-4-neon",
			t3codeThreadId: threadId,
		});

		const qRes = await SELF.fetch("https://controller.test/ws/questions", {
			headers: {
				Upgrade: "websocket",
				Authorization: `Bearer ${OWNER_TOKEN}`,
				"X-Hotbed-Host": "ramon-mac",
			},
		});
		expect(qRes.status).toBe(101);
		const qws = qRes.webSocket!;
		qws.accept();

		type ReviewBridgeFrame = {
			type: "review";
			review: {
				batch: {
					id: string;
					reviewId: number;
					verdict: string;
					body: string;
					comments: Array<{ path?: string; startLine?: number; endLine?: number; text: string }>;
				};
				targetT3codeThreadIds: string[];
			};
		};
		const reviewFrames: ReviewBridgeFrame[] = [];
		qws.addEventListener("message", (ev) => {
			const raw = typeof ev.data === "string" ? ev.data : new TextDecoder().decode(ev.data);
			const parsed = JSON.parse(raw) as { type?: string };
			if (parsed.type === "review") {
				reviewFrames.push(parsed as ReviewBridgeFrame);
			}
		});

		try {
			const batch = await owner.reviews.submitReviewComments({
				reviewId: rev.id,
				verdict: ReviewVerdict.REQUEST_CHANGES,
				body: "Overall looks great — please address the two inline items.",
				actorKind: ActorKind.USER,
				comments: [
					{
						path: "ui/src/pages/Review.tsx",
						lineSide: "additions",
						startLine: 40,
						endLine: 44,
						walkthroughStep: 1,
						hunkId: "H1",
						text: "Avoid resetting scroll on search update.",
					},
					{
						walkthroughStep: 2,
						text: "Can we share this helper across views?",
					},
				],
			});

			expect(batch.id).toBeGreaterThan(0n);
			expect(batch.reviewId).toBe(rev.id);
			expect(batch.verdict).toBe(ReviewVerdict.REQUEST_CHANGES);
			expect(batch.comments).toHaveLength(2);
			expect(batch.t3codeThreadId).toBe(threadId);

			// 1. Live /ws/questions broadcast delivered to the Mac daemon bridge.
			await new Promise((r) => setTimeout(r, 25));
			expect(reviewFrames).toHaveLength(1);
			expect(reviewFrames[0].review.targetT3codeThreadIds).toEqual([threadId]);
			expect(reviewFrames[0].review.batch.reviewId).toBe(rev.id);
			expect(reviewFrames[0].review.batch.verdict).toBe("REVIEW_VERDICT_REQUEST_CHANGES");
			expect(reviewFrames[0].review.batch.comments).toHaveLength(2);

			// 2. Unified delivery via hotbed poll (SessionService.Poll).
			const polled = await owner.sessions.poll({ sessionId: sessId, timeoutSeconds: 1 });
			const reviewEv = polled.events.find(
				(e) =>
					e.event.case === "review" &&
					e.event.value.what === ReviewUpdate_What.RESPONDED &&
					e.event.value.batch !== undefined,
			);
			expect(reviewEv).toBeDefined();
			if (reviewEv?.event.case === "review") {
				expect(reviewEv.event.value.reviewId).toBe(rev.id);
				expect(reviewEv.event.value.batch?.verdict).toBe(ReviewVerdict.REQUEST_CHANGES);
				expect(reviewEv.event.value.batch?.comments).toHaveLength(2);
			}

			// 3. Reconnect snapshot includes recent reviewBatches so a restarting daemon catches up.
			const qRes2 = await SELF.fetch("https://controller.test/ws/questions", {
				headers: {
					Upgrade: "websocket",
					Authorization: `Bearer ${OWNER_TOKEN}`,
					"X-Hotbed-Host": "ramon-mac",
				},
			});
			expect(qRes2.status).toBe(101);
			const qws2 = qRes2.webSocket!;
			qws2.accept();
			const snap = await new Promise<{
				type: string;
				reviewBatches?: Array<{ batch?: { reviewId?: number }; targetT3codeThreadIds?: string[] }>;
			}>((resolve) => {
				qws2.addEventListener(
					"message",
					(ev) => {
						const raw = typeof ev.data === "string" ? ev.data : new TextDecoder().decode(ev.data);
						resolve(JSON.parse(raw));
					},
					{ once: true },
				);
			});
			expect(snap.type).toBe("snapshot");
			expect(
				snap.reviewBatches?.some(
					(rb) => rb.batch?.reviewId === rev.id && rb.targetT3codeThreadIds?.includes(threadId),
				),
			).toBe(true);
			qws2.close(1000, "done");
		} finally {
			qws.close(1000, "test done");
		}
	});

	it("allows worker tokens on FalsimService bridge/status RPCs and CloudflareAuthService metadata while blocking DeleteFalsimRootfs (#20815)", async () => {
		const mintRes = await SELF.fetch("https://controller.test/admin/worker-token", {
			method: "POST",
			headers: {
				Authorization: `Bearer ${OWNER_TOKEN}`,
				"Content-Type": "application/json",
			},
			body: JSON.stringify({ nodeId: "node-falsim-1", hostname: "vultr-falsim-1" }),
		});
		expect(mintRes.status).toBe(201);
		const { token: workerToken } = (await mintRes.json()) as { token: string };
		const worker = workerClients(workerToken, "node-falsim-1", "vultr-falsim-1");

		// 1. PlanFalsimRootfs, CommitFalsimRootfs (with pre-built cell), GetFalsimRootfs succeed on worker token.
		const plan = await worker.falsim.planFalsimRootfs({
			project: "cladefs",
			name: "falsim-x86_64",
			sizeMib: 512,
			files: [
				create(FalsimRootfsEntrySchema, {
					path: "bin/init",
					sha256: "a".repeat(64),
					mode: 0o755,
					size: 1234n,
				}),
			],
		});
		expect(plan.upToDate).toBe(false);
		expect(plan.uploadPaths).toEqual(["bin/init"]);

		const committed = await worker.falsim.commitFalsimRootfs({
			project: "cladefs",
			name: "falsim-x86_64",
			sizeMib: 512,
			files: [
				create(FalsimRootfsEntrySchema, {
					path: "bin/init",
					sha256: "a".repeat(64),
					mode: 0o755,
					size: 1234n,
				}),
			],
			manifestSha256: plan.manifestSha256,
			cell: create(CladefsCellSchema, { tenant: 1n, cell: 42n, version: 1n }),
			sizeBytes: 512n * 1024n * 1024n,
		});
		expect(committed.id).toMatch(/^fsnap-/);

		const fetched = await worker.falsim.getFalsimRootfs({ id: committed.id });
		expect(fetched.id).toBe(committed.id);

		// 2. PlanFalsimRootfs now sees upToDate=true for the same manifest.
		const plan2 = await worker.falsim.planFalsimRootfs({
			project: "cladefs",
			name: "falsim-x86_64",
			sizeMib: 512,
			files: [
				create(FalsimRootfsEntrySchema, {
					path: "bin/init",
					sha256: "a".repeat(64),
					mode: 0o755,
					size: 1234n,
				}),
			],
		});
		expect(plan2.upToDate).toBe(true);
		expect(plan2.snapshot?.id).toBe(committed.id);

		// 3. StartFalsimRun, GetFalsimRun, CancelFalsimRun, ReportFalsimShardStatus pass roleScopeInterceptor.
		await expect(
			worker.falsim.startFalsimRun({
				project: "cladefs",
				kind: "explore",
				specJson: "{}",
			}),
		).rejects.not.toThrow(/worker token is not authorized/);
		await expect(worker.falsim.getFalsimRun({ id: "fsim-nonexistent" })).rejects.toThrow(
			/not found/,
		);
		await expect(worker.falsim.cancelFalsimRun({ id: "fsim-nonexistent" })).rejects.toThrow(
			/not found/,
		);
		await expect(
			worker.falsim.reportFalsimShardStatus({
				status: create(WorkerFalsimShardStatusSchema, { runId: "fsim-nonexistent", shardIndex: 0 }),
			}),
		).resolves.toBeDefined();

		// 4. ListCloudflareCredentials (read-only metadata for worker cfauth proxy) is allowed.
		const creds = await worker.cfauth.listCloudflareCredentials({});
		expect(Array.isArray(creds.credentials)).toBe(true);

		// 5. DeleteFalsimRootfs stays forbidden for worker tokens.
		await expect(worker.falsim.deleteFalsimRootfs({ id: committed.id })).rejects.toThrow(
			/worker token is not authorized/,
		);
	});
});
