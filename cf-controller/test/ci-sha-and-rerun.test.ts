import { CapacityWaiters } from "../src/capacity-waiters.ts";
import type { ControllerEnv } from "../src/controller-do.ts";
import type { ControllerStore } from "../src/store/index.ts";
import { env, runInDurableObject, SELF } from "cloudflare:test";
import { create, fromJsonString, toBinary } from "@bufbuild/protobuf";
import {
	createClient,
	createContextValues,
	type HandlerContext,
	type Interceptor,
} from "@connectrpc/connect";
import { createFetchClient } from "@connectrpc/connect/protocol";
import { createTransport } from "@connectrpc/connect/protocol-connect";
import { describe, expect, it, vi } from "vite-plus/test";
import { signGitHubWebhookBody } from "../src/ci-github.ts";
import {
	GzippedBodyTooLargeError,
	gunzipBytes,
	gzipBytes,
	readGzippedR2Bytes,
	readGzippedR2Slice,
} from "../src/ci-gc.ts";
import {
	interpolateMatrixExpr,
	jobSpecHash,
	parseWorkflowPlan,
	type JobInputs,
} from "../src/ci-yaml.ts";
import { CALLER_KEY } from "../src/connect-adapter.ts";
import type { ControllerContext } from "../src/context.ts";
import { ErrorCode, HotbedError } from "../src/errors.ts";
import {
	type RunCommandRequest,
	type CreateWorkspaceRequest,
	CancelCIRunRequestSchema,
	CIAnnotationSchema,
	CIMergeSpecSchema,
	CIRunDetailSchema,
	GetCILogRequestSchema,
	GetCIRunRequestSchema,
	CommandState,
	CIRerunMode,
	CIService,
	ClusterService,
	ReportCIJobResultRequestSchema,
	RerunCINodesRequestSchema,
	StartCIRunRequestSchema,
} from "../src/gen/hotbed/v1/hotbed_pb.ts";
import {
	CI_LOG_ARCHIVE_PAGE_BYTES,
	MAX_JOB_ANNOTATIONS,
	MAX_JOB_ERROR_MSG_BYTES,
	MAX_JOB_SUMMARY_BYTES,
	MAX_RUN_DETAIL_ANNOTATIONS,
	MAX_RUN_DETAIL_TOTAL_SUMMARY_BYTES,
	boundJobAnnotations,
	boundJobSummary,
	boundRunDetailSummaries,
	collectRunDetailAnnotations,
	createCIService,
	extractCIResultAndStreamGzip,
} from "../src/services/ci.ts";
import type { WorkspaceHelpers } from "../src/services/workspaces.ts";
import type {
	CIBlobRow,
	CIGithubWebhookRow,
	CIJobRow,
	CIRunRow,
	CIStatusReport,
	CIWorkflowRow,
} from "../src/store/ci.ts";

const OWNER_TOKEN = "test-owner-secret";

function makeFakeHandlerCtx(): HandlerContext {
	const values = createContextValues().set(CALLER_KEY, {
		role: "owner",
		nodeId: "node-macbook",
		hostname: "macbook",
		login: "ramon",
		userId: "user-ramon",
		orgId: "default",
		orgRole: "owner",
		authMethod: "bearer",
	});
	return { values } as unknown as HandlerContext;
}

function makeClients() {
	const authInterceptor: Interceptor = (next) => async (req) => {
		req.header.set("Authorization", `Bearer ${OWNER_TOKEN}`);
		req.header.set("X-Hotbed-Host", "macbook");
		return next(req);
	};
	const transport = createTransport({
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
	return {
		cluster: createClient(ClusterService, transport),
		ci: createClient(CIService, transport),
	};
}

function makeMemoryR2() {
	const objects = new Map<
		string,
		{
			bytes: Uint8Array;
			httpMetadata?: Record<string, string>;
			customMetadata?: Record<string, string>;
		}
	>();
	const bucket = {
		async put(
			key: string,
			value: Uint8Array | ArrayBuffer | ReadableStream<Uint8Array> | string,
			opts?: {
				httpMetadata?: Record<string, string>;
				customMetadata?: Record<string, string>;
			},
		) {
			let bytes: Uint8Array;
			if (value instanceof Uint8Array) {
				bytes = new Uint8Array(value);
			} else if (value instanceof ArrayBuffer) {
				bytes = new Uint8Array(value);
			} else if (typeof value === "string") {
				bytes = new TextEncoder().encode(value);
			} else {
				const reader = value.getReader();
				const chunks: Uint8Array[] = [];
				let total = 0;
				for (;;) {
					const { done, value: ch } = await reader.read();
					if (done) break;
					chunks.push(ch);
					total += ch.byteLength;
				}
				bytes = new Uint8Array(total);
				let off = 0;
				for (const ch of chunks) {
					bytes.set(ch, off);
					off += ch.byteLength;
				}
			}
			objects.set(key, {
				bytes,
				httpMetadata: opts?.httpMetadata,
				customMetadata: opts?.customMetadata,
			});
			return { key, size: bytes.byteLength };
		},
		async get(key: string) {
			const hit = objects.get(key);
			if (!hit) return null;
			return {
				key,
				size: hit.bytes.byteLength,
				httpMetadata: hit.httpMetadata,
				customMetadata: hit.customMetadata,
				body: new ReadableStream<Uint8Array>({
					start(controller) {
						controller.enqueue(new Uint8Array(hit.bytes));
						controller.close();
					},
				}),
				async arrayBuffer() {
					return hit.bytes.slice().buffer;
				},
			};
		},
		async delete(keys: string | string[]) {
			for (const key of [keys].flat()) objects.delete(key);
		},
		async list(opts?: { prefix?: string; limit?: number }) {
			const prefix = opts?.prefix ?? "";
			const limit = opts?.limit ?? 1000;
			const matching = [...objects.entries()]
				.filter(([k]) => k.startsWith(prefix))
				.sort(([a], [b]) => a.localeCompare(b))
				.slice(0, limit);
			return {
				objects: matching.map(([key, v]) => ({
					key,
					size: v.bytes.byteLength,
					uploaded: new Date(10_000),
					customMetadata: v.customMetadata,
				})),
				truncated: false,
				delimitedPrefixes: [],
			};
		},
	} as unknown as R2Bucket;
	return { bucket, objects };
}

function makeInMemoryCIHarness(
	placement?: Promise<void>,
	fleetNodes?: Array<{
		id: string;
		hostname: string;
		online: boolean;
		draining?: boolean;
		resources?: { os?: string; arch?: string; runtimes: string[] };
	}>,
) {
	const worker = { online: false, busy: false };
	let clock = 10_000;
	const runs = new Map<string, CIRunRow>();
	const jobs = new Map<string, CIJobRow>();
	const blobs = new Map<string, CIBlobRow>();
	const reports = new Map<string, CIStatusReport>();
	const webhooks = new Map<string, CIGithubWebhookRow>();
	const workflows = new Map<string, CIWorkflowRow>();
	const logs: string[] = [];
	const stoppedCommands: Array<{ id: string; reason: string }> = [];
	const releasedWorkspaces: string[] = [];
	const endedSessions: Array<{ id: string; reason: string }> = [];
	const pending: Array<Promise<unknown>> = [];
	const r2 = makeMemoryR2();
	const launched: string[][] = [];
	const requests: RunCommandRequest[] = [];
	const placements: CreateWorkspaceRequest[] = [];
	const trials: CIJobRow[] = [];
	const results = new Map<string, { state: CommandState; text: string }>();

	const ctrl = {
		capacityWaiters: new CapacityWaiters(
			() => clock,
			() => 0,
			() => {},
		),
		commands: {
			outputStatus: async () => ({ eof: true, hasOutput: true }),
			readOutputChunks: async (id: string) => {
				const data = new TextEncoder().encode(results.get(id)?.text ?? `streaming ${id}`);
				return { hasOutput: true, chunks: [{ data, offset: 0, nextOffset: data.byteLength }] };
			},
		},
		clusterId: "cluster-test",
		orgId: "default",
		now: () => {
			clock += 10;
			return clock;
		},
		waitUntil: (p: Promise<unknown>) => {
			pending.push(p);
		},
		withOnline: <T>(node: T): T => node,
		releaseWorkspace: async (wsId: string) => {
			releasedWorkspaces.push(wsId);
		},
		endSession: async (sessId: string, reason: string) => {
			endedSessions.push({ id: sessId, reason });
		},
		store: {
			commands: { finished: (id: string) => results.get(id) },
			meta: {
				get: () => "https://hotbed.test",
				set: () => {},
			},
			gitCredentials: {
				byHost: (host: string) => [
					{
						cred: {
							name: "gh-test",
							host,
							repos: ["acme/demo"],
							apiUrl: "",
						},
						secret: { token: "gho_test_token" },
					},
				],
			},
			projects: {
				list: () => [{ name: "demo", repos: ["https://github.com/acme/demo.git"] }],
				get: () => ({ name: "demo", repos: ["https://github.com/acme/demo.git"] }),
			},
			repos: {
				list: () => [],
				byUrl: () => undefined,
			},
			fleet: {
				list: () =>
					fleetNodes ? fleetNodes.map((node) => ({ node })) : worker.online ? [{ node: {} }] : [],
			},
			sessions: {
				tryGet: () => undefined,
				start: () => {},
				touch: () => {},
			},
			workspaces: {
				get: (wsId: string) => ({ id: wsId, session: `sess-${wsId}` }),
			},
			secrets: {
				valuesForProject: () => ({}),
			},
			daemonLogs: {
				log: (_level: number, msg: string) => logs.push(msg),
			},
			ci: {
				latestStatusRun: (run: CIRunRow) =>
					[...runs.values()]
						.filter(
							(r) =>
								r.webhookId &&
								r.githubRepo === run.githubRepo &&
								r.sha === run.sha &&
								r.workflowName === run.workflowName,
						)
						.sort((a, b) => b.createdAt - a.createdAt)[0]?.id,
				statusReport: (scope: string) => reports.get(scope),
				saveStatusReport: (report: CIStatusReport) => reports.set(report.scope, { ...report }),
				dueStatusReports: (now: number) =>
					[...reports.values()].filter((r) => r.dueAt > 0 && r.dueAt <= now).map((r) => r.scope),
				dueWorkflows: (now: number) =>
					[...workflows.values()].filter((w) => !w.paused && w.nextAt > 0 && w.nextAt <= now),
				listWebhooks: (project: string) =>
					[...webhooks.values()].filter((w) => w.project === project),
				activeRuns: () =>
					[...runs.values()].filter((r) => r.status === "queued" || r.status === "running"),
				runningJobs: () => [...jobs.values()].filter((j) => j.status === "running"),
				getJob: (id: string) => ({ ...jobs.get(id)! }),
				recordMergeAttempt: (_run: CIRunRow, job: CIJobRow) => trials.push(job),
				deleteJob: (id: string) => {
					jobs.delete(id);
				},
				insertRun: (row: CIRunRow) => {
					runs.set(row.id, { ...row });
				},
				getRun: (id: string) => {
					const r = runs.get(id);
					if (!r) throw new Error(`run ${id} not found`);
					return { ...r };
				},
				tryGetRun: (id: string) => {
					const r = runs.get(id);
					return r ? { ...r } : undefined;
				},
				updateRun: (id: string, patch: Partial<CIRunRow>) => {
					const cur = runs.get(id);
					if (cur) Object.assign(cur, patch);
				},
				listRuns: (project: string, limit: number, sha = "") => {
					const normSha = sha.trim().toLowerCase();
					return [...runs.values()]
						.filter(
							(r) =>
								(!project || r.project === project) &&
								(!normSha || r.sha.toLowerCase().startsWith(normSha)),
						)
						.sort((a, b) => b.createdAt - a.createdAt)
						.slice(0, limit || 50)
						.map((r) => ({ ...r }));
				},
				upsertJob: (row: CIJobRow) => {
					jobs.set(row.id, { ...row });
				},
				listJobs: (runId: string) =>
					[...jobs.values()]
						.filter((j) => j.runId === runId)
						.sort((a, b) => (a.layer !== b.layer ? a.layer - b.layer : a.id.localeCompare(b.id)))
						.map((j) => ({ ...j })),
				updateJob: (id: string, patch: Partial<CIJobRow>) => {
					const cur = jobs.get(id);
					if (cur) Object.assign(cur, patch);
				},
				findReusablePassingJob: (
					project: string,
					repo: string,
					source: string,
					specHash: string,
				) => {
					const matches = [...jobs.values()]
						.filter((j) => {
							if (j.status !== "completed" || j.conclusion !== "success") return false;
							if (!j.reusable || j.reusedFromJobId || j.specHash !== specHash) return false;
							const r = runs.get(j.runId);
							return Boolean(
								r && r.project === project && r.repo === repo && r.source === source && r.clean,
							);
						})
						.sort((a, b) => b.endedAt - a.endedAt);
					return matches[0] ? { ...matches[0] } : undefined;
				},
				findActiveCleanRunForSHA: (
					project: string,
					repo: string,
					workflowName: string,
					sha: string,
				) => {
					const normSha = sha.trim().toLowerCase();
					const matches = [...runs.values()]
						.filter(
							(r) =>
								r.project === project &&
								r.repo === repo &&
								r.workflowName === workflowName &&
								r.sha.toLowerCase() === normSha &&
								r.clean &&
								(r.status === "queued" || r.status === "running"),
						)
						.sort((a, b) => b.createdAt - a.createdAt);
					return matches[0] ? { ...matches[0] } : undefined;
				},
				listRunJobCounts: (runIds: string[]) => {
					const out = new Map<
						string,
						{ total: number; completed: number; running: number; failed: number; reused: number }
					>();
					for (const id of runIds) {
						const c = { total: 0, completed: 0, running: 0, failed: 0, reused: 0 };
						for (const j of jobs.values()) {
							if (j.runId !== id) continue;
							c.total++;
							if (j.status === "completed") c.completed++;
							if (j.status === "running") c.running++;
							if (j.conclusion === "failure") c.failed++;
							if (j.reusedFromJobId) c.reused++;
						}
						out.set(id, c);
					}
					return out;
				},
				upsertBlob: (row: CIBlobRow) => {
					blobs.set(row.objectKey, { ...row });
				},
				listRunBlobs: (runId: string) => [...blobs.values()].filter((b) => b.runId === runId),
				recentCompletedRunDurations: () => [],
				recentCompletedJobDurations: () => [],
				tryGetWebhook: (id: string) => webhooks.get(id),
				updateWebhook: (id: string, patch: Partial<CIGithubWebhookRow>) => {
					const cur = webhooks.get(id);
					if (cur) Object.assign(cur, patch);
				},
				listWorkflows: (project: string) =>
					[...workflows.values()].filter((w) => !project || w.project === project),
				updateWorkflow: (id: string, patch: Partial<CIWorkflowRow>) => {
					const cur = workflows.get(id);
					if (cur) Object.assign(cur, patch);
				},
				findRunByDeliveryId: (deliveryId: string) =>
					[...runs.values()].find((r) => r.githubDeliveryId === deliveryId),
				activeRunsForPR: (project: string, workflowName: string, prNumber: number) =>
					[...runs.values()].filter(
						(r) =>
							r.project === project &&
							(!workflowName || r.workflowName === workflowName) &&
							r.githubPrNumber === prNumber &&
							(r.status === "queued" || r.status === "running"),
					),
			},
		},
	} as unknown as ControllerContext;

	const ws = {
		createWhenFree: async (req: CreateWorkspaceRequest) => {
			placements.push(req);
			if (worker.busy) throw new HotbedError(ErrorCode.NodesBusy, "worker full");
			await placement;
			return { id: "ws-" + launched.length, nodeId: "node" };
		},
		runCommandInternal: async (req: RunCommandRequest) => {
			requests.push(req);
			return { id: "cmd-" + launched.push(req.env) };
		},
		stopCommandInternal: async (req: { id: string; reason: string }) => {
			stoppedCommands.push({ id: req.id, reason: req.reason });
			return {};
		},
	} as unknown as WorkspaceHelpers;

	const service = createCIService(ctrl, ws, r2.bucket, "test-artifact-secret");
	return {
		...service,
		ctrl,
		reports,
		commands: ctrl.commands,
		logs,
		worker,
		elapse: (ms: number) => {
			clock += ms;
		},
		launched,
		requests,
		placements,
		trials,
		finish: (
			j: CIJobRow,
			conclusion: string,
			conflict?: CIJobRow,
			reported: { outputs?: Record<string, string>; reads_run?: boolean } = {},
		) => {
			const marker = btoa(
				JSON.stringify({
					run_id: j.runId,
					job_id: j.id,
					attempt: j.attempt,
					merge_conflict: conflict && { members: [{ job_id: conflict.id, sha: conflict.sha }] },
					conclusion,
					...reported,
					sha: "c".repeat(40),
				}),
			);
			results.set(j.commandId, {
				state: conclusion === "failure" ? CommandState.FAILED : CommandState.SUCCEEDED,
				text:
					conclusion === "missing marker" ? "truncated" : `log\n::hotbed-ci-result::${marker}\n`,
			});
		},
		runs,
		jobs,
		webhooks,
		workflows,
		r2,
		stoppedCommands,
		releasedWorkspaces,
		endedSessions,
		flush: async () => {
			while (pending.length > 0) {
				await Promise.all(pending.splice(0));
			}
		},
	};
}

function statusWebhook(): CIGithubWebhookRow {
	return {
		id: "ghw_dyn",
		project: "demo",
		repo: "demo",
		githubRepo: "acme/demo",
		githubHost: "github.com",
		secret: "whsec_dyn",
		reportMode: "status",
		appId: "",
		appInstallationId: "",
		appPrivateKeyPem: "",
		allowForkPrs: 0,
		githubHookId: "",
		active: 1,
		lastDeliveryAt: 0,
		lastDeliveryId: "",
		lastEvent: "",
		lastError: "",
		createdAt: 1000,
		updatedAt: 1000,
	};
}

describe("GitHub status ownership", () => {
	type Status = { context: string; state: string; target_url: string; description: string };
	async function setup() {
		const h = makeInMemoryCIHarness();
		h.webhooks.set("ghw_dyn", statusWebhook());
		const start = async (sha = "a".repeat(40)) => {
			const run = await h.impl.startCIRun(
				create(StartCIRunRequestSchema, {
					project: "demo",
					repo: "demo",
					sha,
					fresh: true,
					workflowYaml: `
name: CI
on: push
jobs:
  test:
    runs-on: ubuntu-latest
    strategy:
      matrix:
        slot: [a, b, c, d, e, f, g, h, i]
    steps:
      - run: echo test
`,
				}),
				makeFakeHandlerCtx(),
			);
			if (!run.id) throw new Error("missing CI run ID");
			Object.assign(h.runs.get(run.id)!, { webhookId: "ghw_dyn", githubRepo: "acme/demo" });
			return run.id;
		};
		const rerun = (runId: string, index: number) =>
			h.impl.rerunCINodes(
				create(RerunCINodesRequestSchema, { runId, jobId: runId + "/test-" + index }),
				makeFakeHandlerCtx(),
			);
		const cancel = (runId: string) =>
			h.impl.cancelCIRun(create(CancelCIRunRequestSchema, { runId }), makeFakeHandlerCtx());
		const posted: Status[] = [];
		const original = globalThis.fetch;
		const intercept = (send: (s: Status) => Promise<void>) => {
			globalThis.fetch = (async (_input: unknown, init?: RequestInit) => {
				if (typeof init?.body !== "string") throw new Error("expected a status POST");
				const body = JSON.parse(init.body) as Status;
				await send(body);
				posted.push(body);
				return Response.json({});
			}) as typeof fetch;
		};
		const runId = await start();
		intercept(async () => {});
		return {
			h,
			runId,
			start,
			rerun,
			cancel,
			posted,
			intercept,
			restore: () => {
				globalThis.fetch = original;
			},
		};
	}

	it("does not create nine errors for jobs cancelled before launch, but blocks manual cancellation", async () => {
		const { h, runId, cancel, posted, restore } = await setup();
		try {
			await cancel(runId);
			await h.flush();
			expect(posted).toEqual([
				expect.objectContaining({
					context: "hotbed / CI",
					state: "error",
					description: expect.stringContaining("Cancelled"),
				}),
			]);
		} finally {
			restore();
		}
	});

	it("serializes a delayed cancellation with the same-SHA replacement and ignores later stale updates", async () => {
		const { h, runId, start, rerun, cancel, posted, intercept, restore } = await setup();
		const sent = Promise.withResolvers<void>();
		const release = Promise.withResolvers<void>();
		try {
			intercept(async (s) => {
				if (s.state === "error") {
					sent.resolve();
					await release.promise;
				}
			});
			await cancel(runId);
			await sent.promise;
			expect(JSON.parse([...h.reports.values()][0].sent)[0][1]).toMatchObject({ uncertain: true });
			const next = await start();
			await rerun(next, 0);
			release.resolve();
			await h.flush();
			await rerun(runId, 1);
			await h.flush();
			expect(posted.at(-1)).toMatchObject({
				state: "pending",
				target_url: "https://hotbed.test/ci/" + next,
			});
			expect(posted.filter((s) => s.state === "error" && s.context !== "hotbed / CI")).toEqual([]);
		} finally {
			release.resolve();
			restore();
		}
	});

	it("retires only pending legs when a replacement explicitly skips the dynamic matrix", async () => {
		const { h, runId, start, rerun, posted, restore } = await setup();
		try {
			const dynamic = `
name: CI
on: push
jobs:
  test:
    if: "false"
    runs-on: ubuntu-latest
    strategy:
      matrix:
        include: \${{ fromJson(needs.changes.outputs.matrix) }}
    steps:
      - run: echo test
`;
			h.runs.get(runId)!.workflowYaml = dynamic;
			const failed = h.jobs.get(runId + "/test-0")!;
			Object.assign(failed, { status: "completed", conclusion: "failure" });
			await rerun(runId, 1);
			await h.flush();
			const pending = h.jobs.get(runId + "/test-1")!;
			const latest = (job: CIJobRow) =>
				posted.filter((s) => s.context === "hotbed / CI / " + job.name).at(-1);
			expect(latest(pending)?.state).toBe("pending");
			const next = await start();
			h.runs.get(next)!.workflowYaml = dynamic;
			const placeholder = h.jobs.get(next + "/test-0")!;
			for (const [id, j] of h.jobs) if (j.runId === next) h.jobs.delete(id);
			h.jobs.set(next + "/test", {
				...placeholder,
				id: next + "/test",
				matrixJson: "{}",
				status: "completed",
				conclusion: "skipped",
			});
			await h.runner.settleCI();
			await h.flush();
			expect(latest(pending)).toMatchObject({
				state: "success",
				description: "Skipped: not in the replacement matrix",
			});
			expect(latest(failed)?.state).toBe("failure");
		} finally {
			restore();
		}
	});

	it("rejects stale reports from before rollout even with no stored writer", async () => {
		const { h, start, runId, cancel, posted, restore } = await setup();
		try {
			const newer = await start();
			await cancel(runId);
			await h.flush();
			expect(posted).toEqual([]);
			await cancel(newer);
			await h.flush();
			expect(posted.map((s) => s.target_url)).toEqual(["https://hotbed.test/ci/" + newer]);
		} finally {
			restore();
		}
	});

	it("coalesces case-insensitive duplicates and keeps a queued sibling pending", async () => {
		const { h, runId, rerun, posted, restore } = await setup();
		try {
			const first = h.jobs.get(runId + "/test-0")!;
			first.name = "Same";
			Object.assign(h.jobs.get(runId + "/test-1")!, {
				status: "completed",
				conclusion: "success",
				name: "SAME",
			});
			await rerun(runId, 2);
			await h.flush();
			expect(
				posted.filter((s) => s.context.toLowerCase().endsWith("/ same")).map((s) => s.state),
			).toEqual(["pending"]);
			Object.assign(first, { status: "completed", conclusion: "failure" });
			await rerun(runId, 3);
			await h.flush();
			expect(
				posted.filter((s) => s.context.toLowerCase().endsWith("/ same")).map((s) => s.state),
			).toEqual(["pending", "failure"]);
		} finally {
			restore();
		}
	});

	it("ignores old command output that arrives after a rerun", async () => {
		const { h, runId, rerun, posted, restore } = await setup();
		const output = Promise.withResolvers<void>();
		const reading = Promise.withResolvers<void>();
		try {
			const job = h.jobs.get(runId + "/test-0")!;
			Object.assign(job, { status: "running", startedAt: 1, commandId: "old" });
			h.finish(job, "success");
			h.commands.outputStatus = async () => {
				reading.resolve();
				await output.promise;
				return { eof: true, hasOutput: true };
			};
			const settling = h.runner.settleCI();
			await reading.promise;
			await rerun(runId, 0);
			output.resolve();
			await settling;
			await h.flush();
			expect(h.logs).not.toContain("ci settleRun failed");
			expect(job).toMatchObject({ status: "queued", attempt: 2, conclusion: "" });
			expect(posted.some((s) => s.state === "success")).toBe(false);
		} finally {
			output.resolve();
			restore();
		}
	});

	it("retries a lost response without reposting successful contexts", async () => {
		const { h, runId, rerun, intercept, posted, restore } = await setup();
		try {
			let failed = false;
			intercept(async (s) => {
				if (!failed && s.context === "hotbed / CI") {
					failed = true;
					throw new Error("connection lost");
				}
			});
			await rerun(runId, 0);
			await h.flush();
			expect(failed).toBe(true);
			h.elapse(61_000);
			h.runner.resumeStatusReports();
			await h.flush();
			expect(posted.map((s) => s.context).sort()).toEqual([
				"hotbed / CI",
				"hotbed / CI / " + h.jobs.get(runId + "/test-0")!.name,
			]);
			h.elapse(61_000);
			h.runner.resumeStatusReports();
			await h.flush();
			expect(posted).toHaveLength(2);
		} finally {
			restore();
		}
	});

	it("refreshes a published context when its replacement is queued, without affecting a different commit", async () => {
		const { h, runId, start, cancel, rerun, posted, restore } = await setup();
		try {
			const job = h.jobs.get(runId + "/test-0")!;
			Object.assign(job, { status: "running", startedAt: 1 });
			await cancel(runId);
			await h.flush();
			const next = await start();
			await rerun(next, 1);
			await h.flush();
			const context = "hotbed / CI / " + job.name;
			expect(posted.filter((s) => s.context === context).map((s) => s.state)).toEqual([
				"error",
				"pending",
			]);
			const other = await start("b".repeat(40));
			await cancel(other);
			await h.flush();
			expect(posted.filter((s) => s.target_url.endsWith(other)).map((s) => s.context)).toEqual([
				"hotbed / CI",
			]);
		} finally {
			restore();
		}
	});

	it("replaces only rerun failures with pending and preserves a failed sibling through cancellation", async () => {
		const { h, runId, rerun, cancel, posted, restore } = await setup();
		try {
			for (const i of [0, 1])
				Object.assign(h.jobs.get(runId + "/test-" + i)!, {
					status: "completed",
					conclusion: "failure",
				});
			await cancel(runId);
			await h.flush();
			const context = (i: number) => "hotbed / CI / " + h.jobs.get(runId + "/test-" + i)!.name;
			const latest = (name: string) => posted.filter((s) => s.context === name).at(-1)?.state;
			expect(latest("hotbed / CI")).toBe("failure");
			expect(latest(context(0))).toBe("failure");
			await rerun(runId, 0);
			await h.flush();
			expect(latest(context(0))).toBe("pending");
			expect(latest(context(1))).toBe("failure");
			expect(latest("hotbed / CI")).toBe("failure");
		} finally {
			restore();
		}
	});
});

describe("PR priority over scheduled workflows", () => {
	async function start(h: ReturnType<typeof makeInMemoryCIHarness>, event: string, jobs: string) {
		const run = await h.impl.startCIRun(
			create(StartCIRunRequestSchema, {
				project: "demo",
				repo: "demo",
				event,
				fresh: true,
				workflowYaml: `name: ${event}\njobs:\n${jobs}`,
			}),
			makeFakeHandlerCtx(),
		);
		await h.flush();
		return (key: string) => h.jobs.get(`${run.id}/${key}`)!;
	}
	const check = "  check:\n    runs-on: ubuntu-latest\n    steps:\n      - run: echo ok\n";

	it("launches emulation on x86 with a clean ARM checkout and a separate cache", async () => {
		const h = makeInMemoryCIHarness();
		h.worker.online = true;
		await start(h, "push", check.replace("ubuntu-latest", "hotbed-emulated-arm64"));
		expect(h.placements[0]).toMatchObject({
			placement: { arch: "amd64", os: "linux", runtime: "vm" },
			fresh: true,
			noCapture: true,
			baseImage: "",
		});
		expect(h.requests[0]).toMatchObject({
			args: ["/run/hotbed-tools/hotbed-guestd", "--emulate-arm64", "ci"],
			repo: "",
		});
		const spec = JSON.parse(atob(h.launched[0][0].split("=").slice(1).join("=")));
		expect(spec.work_dir).toBe("/work/demo");
		expect(spec.cache_base_url).toContain("/demo-trusted-emulated-arm64");
	});

	it("keeps the next slot for a PR during capacity backoff, including a new cron run", async () => {
		const h = makeInMemoryCIHarness();
		h.worker.online = true;
		h.worker.busy = true;
		const pr = await start(h, "pull_request", check);
		expect(pr("check").errorMsg).toContain("worker full");
		h.worker.busy = false;
		const nightly = await start(h, "schedule", check);
		expect(nightly("check").status).toBe("queued");
		await h.runner.tickCI();
		await h.flush();
		expect(h.launched).toHaveLength(0);

		h.elapse(16_000);
		await h.runner.tickCI();
		await h.flush();
		expect(pr("check").status).toBe("running");
		expect(nightly("check").status).toBe("queued");
		await h.runner.tickCI();
		await h.flush();
		expect(nightly("check").status).toBe("running");
	});

	it("gives a long-waiting schedule a turn despite new checks on the same architecture", async () => {
		const h = makeInMemoryCIHarness();
		const nightly = await start(h, "schedule", check);
		h.elapse(30 * 60_000);
		const pr = await start(h, "pull_request", check);
		await h.runner.tickCI();
		await h.flush();
		expect(nightly("check").status).toBe("running");
		expect(pr("check").status).toBe("running");
	});

	it("lets unrelated scheduled work run while a newer PR takes the contested architecture", async () => {
		const h = makeInMemoryCIHarness();
		const nightly = await start(
			h,
			"schedule",
			check +
				`
  other:
    runs-on: ubuntu-24.04-arm
    steps:
      - run: echo ok
`,
		);
		const pr = await start(h, "pull_request", check);
		await h.runner.tickCI();
		await h.flush();
		expect(pr("check").status).toBe("running");
		expect(nightly("check").status).toBe("queued");
		expect(nightly("other").status).toBe("running");
	});

	it("always yields scheduled CI to an interactive session waiting on a matching architecture (#19101)", async () => {
		const h = makeInMemoryCIHarness();
		const nightly = await start(
			h,
			"schedule",
			check +
				`
  other:
    runs-on: ubuntu-24.04-arm
    steps:
      - run: echo ok
`,
		);
		// Even past the 30-minute PR yield cap, a live waiting interactive session holds priority.
		h.elapse(45 * 60_000);
		const turn = h.ctrl.capacityWaiters.turn();
		turn.wait({
			session: "interactive-1",
			arch: "amd64",
			hosts: [],
			untilMs: h.ctrl.now() + 25_000,
		});
		await h.runner.tickCI();
		await h.flush();
		expect(nightly("check").status).toBe("queued");
		expect(nightly("other").status).toBe("running");

		// Once the interactive waiter gets placed and clears, scheduled CI resumes immediately.
		turn.done("interactive-1");
		await h.runner.tickCI();
		await h.flush();
		expect(nightly("check").status).toBe("running");
	});

	it("gives up a cancelled job's place in line only once the cancellation is stored (#20327)", async () => {
		const h = makeInMemoryCIHarness();
		const pr = await start(h, "pull_request", check);
		const { id, runId } = pr("check");
		const { capacityWaiters, store } = h.ctrl;
		capacityWaiters.set(
			id,
			{ session: "elk", arch: "amd64", hosts: ["a"], untilMs: h.ctrl.now() + 60_000 },
			id,
		);
		const cancel = async () =>
			h.impl.cancelCIRun(create(CancelCIRunRequestSchema, { runId }), makeFakeHandlerCtx());

		// As SqlKernel.tx: what throws leaves the jobs as they were.
		const tx = <T>(fn: () => T): T => {
			const before = [...h.jobs].map(([key, job]) => [key, { ...job }] as const);
			try {
				return fn();
			} catch (err) {
				for (const [key, job] of before) h.jobs.set(key, job);
				throw err;
			}
		};
		Object.assign(store, { kernel: { tx } });
		vi.spyOn(store.ci, "updateRun").mockImplementationOnce(() => {
			throw new Error("disk I/O error");
		});
		await expect(cancel()).rejects.toThrow("disk I/O error");
		expect(pr("check").status).toBe("queued");
		expect(capacityWaiters.waitingFor("amd64")).toBe(true);
		await cancel();
		expect(pr("check").conclusion).toBe("cancelled");
		expect(capacityWaiters.waitingFor("amd64")).toBe(false);
	});

	it("caps concurrent scheduled CI jobs globally across overlapping cron runs without blocking PRs", async () => {
		const h = makeInMemoryCIHarness();
		const sixJobs = Array.from(
			{ length: 6 },
			(_, i) => `  j${i}:\n    runs-on: ubuntu-latest\n    steps:\n      - run: echo ${i}\n`,
		).join("");
		const hunt = await start(h, "schedule", sixJobs);
		const nightly = await start(h, "schedule", sixJobs);

		// Run enough ticks to saturate past the per-tick launch cap (2/tick).
		for (let i = 0; i < 8; i++) {
			await h.runner.tickCI();
			await h.flush();
		}
		const huntRunning = Array.from({ length: 6 }, (_, i) => hunt(`j${i}`)).filter(
			(j) => j.status === "running",
		).length;
		const nightlyRunning = Array.from({ length: 6 }, (_, i) => nightly(`j${i}`)).filter(
			(j) => j.status === "running",
		).length;
		// Overlapping scheduled runs share the global cap of 8 fairly (4 + 4) instead of running all 12.
		expect(huntRunning).toBe(4);
		expect(nightlyRunning).toBe(4);

		// PR checks are unaffected by the global scheduled CI cap.
		const pr = await start(h, "pull_request", check);
		await h.runner.tickCI();
		await h.flush();
		expect(pr("check").status).toBe("running");
	});
});

describe("automatic branch merge queue", () => {
	const workflowYaml = `name: branch checks
jobs:
  check:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v4
      - run: go test ./...
`;
	const ctx = makeFakeHandlerCtx();
	async function start(
		h: ReturnType<typeof makeInMemoryCIHarness>,
		branch: string,
		yaml = workflowYaml,
		fresh = false,
	) {
		const run = await h.impl.startCIRun(
			create(StartCIRunRequestSchema, {
				project: "demo",
				repo: "demo",
				ref: `refs/heads/${branch}`,
				sha: branch.repeat(40),
				workflowYaml: yaml,
				localGitBundle: new Uint8Array([1]),
				fresh,
			}),
			ctx,
		);
		return h.jobs.get(`${run.id}/check`)!;
	}

	async function batch() {
		const h = makeInMemoryCIHarness();
		const a = await start(h, "a");
		const b = await start(h, "b");
		await h.runner.tickCI();
		await h.flush();
		expect(h.launched).toHaveLength(0);
		h.elapse(5000);
		await h.runner.tickCI();
		await h.flush();
		expect(h.launched).toHaveLength(1);
		expect(a.status).toBe("running");
		expect(b.mergeGroup).toBeTruthy();
		expect(b.mergeGroup).toBe(a.mergeGroup);
		return { h, a, b };
	}

	it("runs one pinned merge, shares logs and checks, and never caches the merge for a branch", async () => {
		const { h, a, b } = await batch();
		const env = h.launched[0];
		expect(env.some((e) => e.startsWith("HOTBED_CI_JOB_SPEC="))).toBe(false);
		const spec = fromJsonString(
			CIMergeSpecSchema,
			env.find((e) => e.startsWith("HOTBED_CI_MERGE_SPEC="))!.split(/=(.*)/s)[1],
		);
		expect(spec.group?.members.map((m) => m.sha)).toEqual([a.sha, b.sha]);
		for (const j of [a, b]) {
			expect(spec.bundles[j.id].url).toBe(
				`https://hotbed.test/ci-artifacts/cluster-test/${j.runId}/__git_bundle__`,
			);
		}
		await h.runner.tickCI();
		await h.flush();
		expect(h.launched).toHaveLength(1);
		const live = await h.impl.getCILog(
			create(GetCILogRequestSchema, { runId: b.runId, jobId: b.id }),
			ctx,
		);
		expect(live.text).toBe(`streaming ${a.commandId}`);
		h.finish(a, "success");
		await h.runner.settleCI();
		await h.flush();
		for (const j of [a, b]) {
			expect(h.runs.get(j.runId)).toMatchObject({ sha: j.sha, conclusion: "success" });
			expect(j).toMatchObject({ conclusion: "success", reusable: 0 });
			expect(j.summary).toContain("c".repeat(40));
			expect(j.logObjectKey).toBeTruthy();
			expect(j.logObjectKey).toBe(a.logObjectKey);
		}
		expect(h.trials).toMatchObject([{ id: a.id, attempt: 1, conclusion: "success", reusable: 0 }]);
		expect((await start(h, "b")).status).toBe("queued");
	});

	it.each(["failure", "missing marker", "cancelled follower"])(
		"retries surviving branches separately after %s",
		async (mode) => {
			const { h, a, b } = await batch();
			if (mode === "cancelled follower") {
				await h.impl.cancelCIRun(create(CancelCIRunRequestSchema, { runId: b.runId }), ctx);
			}
			h.finish(a, mode === "cancelled follower" ? "success" : mode);
			await h.runner.settleCI();
			await h.flush();
			expect(h.releasedWorkspaces).toHaveLength(1);
			expect(h.trials).toMatchObject([
				{ id: a.id, attempt: 1, conclusion: mode === "cancelled follower" ? "success" : "failure" },
			]);
			expect(a).toMatchObject({ attempt: 2, mergeGroup: "", status: "queued", commandId: "" });
			if (mode === "cancelled follower") expect(b.conclusion).toBe("cancelled");
			else expect(b).toMatchObject({ attempt: 2, mergeGroup: "", status: "queued" });
			await h.runner.tickCI();
			await h.flush();
			expect(h.launched[1].some((e) => e.startsWith("HOTBED_CI_JOB_SPEC="))).toBe(true);
		},
	);

	it("unblocks the follower when the command owner cancels", async () => {
		const { h, a, b } = await batch();
		await h.impl.cancelCIRun(create(CancelCIRunRequestSchema, { runId: a.runId }), ctx);
		await h.runner.settleCI();
		expect(b).toMatchObject({ attempt: 2, mergeGroup: "", status: "queued" });
		expect(a.conclusion).toBe("cancelled");
	});

	it("drops a cancelled member during placement before invoking the runner", async () => {
		const placement = Promise.withResolvers<void>();
		const h = makeInMemoryCIHarness(placement.promise);
		const a = await start(h, "a");
		const b = await start(h, "b");
		h.elapse(5000);
		await h.runner.tickCI();
		expect(a.mergeGroup).toBeTruthy();
		await h.impl.cancelCIRun(create(CancelCIRunRequestSchema, { runId: b.runId }), ctx);
		placement.resolve();
		await h.flush();
		expect(h.launched).toHaveLength(0);
		expect(h.releasedWorkspaces).toHaveLength(1);
		expect(b.conclusion).toBe("cancelled");
		expect(a).toMatchObject({ attempt: 2, mergeGroup: "", status: "queued" });
	});

	it("only gives clean same-repo PR checks the worker build cache", async () => {
		for (const kind of ["trusted", "fork", "unknown", "fresh", "push", "dirty", "retry"]) {
			const h = makeInMemoryCIHarness();
			const j = await start(h, "a");
			Object.assign(h.runs.get(j.runId)!, {
				event: kind === "push" ? "push" : "pull_request",
				clean: kind === "dirty" ? 0 : 1,
				fresh: kind === "fresh" ? 1 : 0,
				extraEnvJson: JSON.stringify(
					kind === "unknown" ? {} : { GITHUB_PR_IS_FORK: String(kind === "fork") },
				),
			});
			if (kind === "retry") j.attempt = 2;
			h.elapse(5000);
			await h.runner.tickCI();
			await h.flush();
			expect(h.launched, kind).toHaveLength(1);
			expect(h.launched[0].includes("HOTBED_CI_CACHE_REPO=demo"), kind).toBe(kind === "trusted");
		}
	});

	it("groups trusted PRs on one pinned base, leaving a different base alone", async () => {
		const h = makeInMemoryCIHarness();
		const a = await start(h, "a");
		const b = await start(h, "b");
		const c = await start(h, "c");
		for (const j of [a, b, c])
			Object.assign(h.runs.get(j.runId)!, {
				event: "pull_request",
				extraEnvJson: JSON.stringify({
					GITHUB_PR_IS_FORK: "false",
					GITHUB_BASE_SHA: (j === c ? "e" : "d").repeat(40),
				}),
			});
		h.elapse(5000);
		await h.runner.tickCI();
		await h.flush();
		expect(a.mergeGroup).toContain("d".repeat(40));
		expect(b.mergeGroup).toBe(a.mergeGroup);
		expect(c.mergeGroup).toBe("");
	});

	const matrixCheck = `name: PR checks
env:
  BUILD_COMMIT: \${{ github.sha }}
jobs:
  changes:
    runs-on: ubuntu-latest
    outputs:
      linux: \${{ steps.plan.outputs.linux }}
    steps:
      - run: echo plan
  check:
    needs: changes
    if: needs.changes.outputs.linux != ''
    runs-on: ubuntu-24.04
    strategy:
      matrix:
        include: \${{ fromJson(needs.changes.outputs.linux) }}
    steps:
      - uses: actions/checkout@v4
        with:
          submodules: \${{ matrix.submodules }}
      - uses: ./.github/actions/bazel
      - run: echo TMPDIR=/mnt/tmp >> "$GITHUB_ENV"
      - run: bazel test \${{ matrix.targets }}
`;
	async function matrixRuns(yaml = matrixCheck) {
		const h = makeInMemoryCIHarness();
		const ids: string[] = [];
		// Includes a stack c -> b -> a, with the child queued first.
		for (const [branch, base] of [
			["c", "b"],
			["a", "f"],
			["b", "a"],
			["d", "f"],
			["e", "f"],
			["9", "f"],
		]) {
			const j = await start(h, branch, yaml);
			ids.push(j.runId);
			Object.assign(h.runs.get(j.runId)!, {
				event: "pull_request",
				webhookId: "same-repo",
				extraEnvJson: JSON.stringify({
					GITHUB_PR_IS_FORK: "false",
					GITHUB_BASE_SHA: base.repeat(40),
				}),
			});
			Object.assign(h.jobs.get(j.runId + "/changes")!, {
				status: "completed",
				conclusion: "success",
				outputsJson: JSON.stringify({
					linux: JSON.stringify([
						{ targets: branch === "9" ? "//other" : "//core", submodules: false },
					]),
				}),
			});
		}
		h.elapse(5000);
		await h.runner.tickCI();
		await h.flush();
		return { h, legs: ids.map((id) => h.jobs.get(id + "/check-0")!) };
	}

	it("runs five identical expanded checks once, keeps a distinct target separate and pins every base", async () => {
		const { h, legs } = await matrixRuns();
		expect(new Set(legs.map((leg) => leg.specHash)).size).toBe(6);
		expect(h.launched).toHaveLength(2);
		const group = JSON.parse(legs[0].mergeGroup);
		expect(group.baseSha).toBe("f".repeat(40));
		expect(group.members).toHaveLength(5);
		for (const leg of legs.slice(0, 5)) {
			expect(leg.mergeGroup).toBe(legs[0].mergeGroup);
			expect(leg.reusable).toBe(0);
		}
		expect(legs[5].mergeGroup).toBe("");
		expect(h.launched.every((env) => env.includes("HOTBED_CI_CACHE_REPO=demo"))).toBe(true);
	});

	it("retries a smaller group after a checkout conflict and keeps dependent heads out", async () => {
		const { h, legs } = await matrixRuns();
		const [child, parent, conflict, d, e] = legs;
		const original = legs.find((leg) => leg.mergeGroup && leg.commandId)!;
		h.finish(original, "failure", conflict);
		await h.runner.settleCI();
		await h.flush();
		expect(child.mergeGroup).toBe("");
		expect(conflict.mergeGroup).toBe("");
		for (const j of [parent, d, e]) {
			expect(j.attempt).toBe(2);
			expect(
				JSON.parse(j.mergeGroup)
					.members.map((m: { jobId: string }) => m.jobId)
					.sort(),
			).toEqual([parent.id, d.id, e.id].sort());
		}
		await h.runner.tickCI();
		await h.flush();
		expect(h.launched).toHaveLength(5);
		const second = legs.find((leg) => leg.mergeGroup && leg.commandId)!;
		h.finish(second, "failure", e);
		await h.runner.settleCI();
		await h.flush();
		for (const leg of legs) expect(leg.mergeGroup).toBe("");
	});

	it("keeps dynamic checks that consume upstream or PR-specific values separate", async () => {
		for (const value of [
			"$GITHUB_REF",
			"${{ needs.changes.outputs.linux }}",
			"${{ strategy.job-index }}",
			"${{ github.ref }}",
		]) {
			const { legs } = await matrixRuns(
				matrixCheck.replace("bazel test", "echo " + value + " && bazel test"),
			);
			for (const leg of legs) expect(leg.mergeGroup, value).toBe("");
		}
	});

	it("keeps fresh, fork, context-sensitive and custom checkout jobs separate", async () => {
		for (const kind of ["fresh", "fork", "context", "checkout", "artifact", "environment"]) {
			const h = makeInMemoryCIHarness();
			let yaml = workflowYaml;
			if (kind === "context") yaml = yaml.replace("go test ./...", "echo $GITHUB_REF");
			if (kind === "checkout")
				yaml = yaml.replace("checkout@v4", "checkout@v4\n        with:\n          ref: main");
			if (kind === "artifact") yaml += "      - uses: actions/upload-artifact@v4\n";
			if (kind === "environment")
				yaml = yaml.replace("steps:", "environment: production\n    steps:");
			const a = await start(h, "a", yaml);
			const b = await start(h, "b", yaml, kind === "fresh");
			if (kind === "fork") {
				for (const j of [a, b])
					Object.assign(h.runs.get(j.runId)!, {
						event: "pull_request",
						extraEnvJson: JSON.stringify({
							GITHUB_PR_IS_FORK: String(j === b),
							GITHUB_BASE_SHA: "d".repeat(40),
						}),
					});
			}
			h.elapse(5000);
			await h.runner.tickCI();
			await h.flush();
			expect(a.status, kind).toBe("running");
			expect(a.mergeGroup, kind).toBe("");
			expect(b.mergeGroup, kind).toBe("");
		}
	});
});

describe("jobSpecHash", () => {
	const yaml = `
name: CI
on: [push, pull_request]
jobs:
  build:
    name: Build
    runs-on: ubuntu-24.04
    steps:
      - run: go build ./...
  test:
    needs: build
    if: success()
    runs-on: ubuntu-24.04
    strategy:
      matrix:
        slot: [a, b]
    steps:
      - run: go test -run \${{ matrix.slot }} ./...
`;
	function hash(text: string, slot: string, changed: Partial<JobInputs> = {}) {
		const plan = parseWorkflowPlan(text);
		return jobSpecHash(plan, plan.jobs.get("test")!, {
			runId: "run",
			runsOn: "ubuntu-24.04",
			matrix: { slot },
			index: 0,
			total: 2,
			runInputs: {},
			needs: { build: { result: "success", outputs: {} } },
			decided: true,
			...changed,
		});
	}

	it("leaves out what a cell does not execute, and tells apart all it does", async () => {
		const base = await hash(yaml, "a");
		const same: Array<[string, Partial<JobInputs>?]> = [
			[yaml.replace("needs: build", "name: Renamed\n    needs: build")],
			[yaml.replace("slot: [a, b]", "slot: [a, b, c]"), { total: 3 }],
			[yaml.replace("if: success()", "if: always()")],
			// How an upstream is defined does not matter, only what it says.
			[yaml.replace("go build", "go build -v")],
			[yaml, { runId: "another" }],
		];
		for (const [text, inputs] of same) expect(await hash(text, "a", inputs), text).toBe(base);
		const other: Array<[string, string, Partial<JobInputs>?]> = [
			[yaml, "b"],
			[yaml.replace("go test", "go test -v"), "a"],
			[yaml.replace("jobs:", "env:\n  GO_ENV: prod\njobs:"), "a"],
			[yaml, "a", { runsOn: "macos-15" }],
			[yaml, "a", { runInputs: { fuzz: true } }],
		];
		for (const [text, slot, inputs] of other)
			expect(await hash(text, slot, inputs), text + JSON.stringify(inputs)).not.toBe(base);
	});

	it("tells an output that is missing from an empty one", async () => {
		const text = yaml.replace("go test", "go test -tags '${{ toJSON(needs.build.outputs.tag) }}'");
		const needs = (outputs: Record<string, string>) => ({
			needs: { build: { result: "success", outputs } },
		});
		expect(await hash(text, "a", needs({}))).not.toBe(await hash(text, "a", needs({ tag: "" })));
		const same = async (a: Record<string, string>, b: Record<string, string>) =>
			(await hash(text, "a", needs(a))) === (await hash(text, "a", needs(b)));
		expect(await same({ Tag: "x", other: "1" }, { Tag: "x", other: "2" })).toBe(true);
		expect(await same({ Tag: "x" }, { Tag: "y" })).toBe(false);
		// The exact name wins. Without it any of those alike may.
		expect(await same({ Tag: "1", tag: "x" }, { Tag: "2", tag: "x" })).toBe(true);
		expect(await same({ Tag: "1", tag: "x" }, { Tag: "1", tag: "y" })).toBe(false);
		expect(await same({ Tag: "1", TAG: "x" }, { Tag: "1", TAG: "y" })).toBe(false);
	});

	it("belongs to its run when anything it depends on is not resolved", async () => {
		for (const unresolved of [
			{ decided: false },
			{ matrix: { slot: "${{ needs.build.outputs.slot }}" } },
			{ runsOn: "${{ needs.build.outputs.runner }}" },
		]) {
			expect(await hash(yaml, "a", { ...unresolved, runId: "first" })).not.toBe(
				await hash(yaml, "a", { ...unresolved, runId: "second" }),
			);
		}
	});
});

/**
 * Lets a run go to its end, each job passing with its outputs, and names the
 * jobs that ran.
 */
async function runToEnd(
	h: ReturnType<typeof makeInMemoryCIHarness>,
	runId: string,
	outputs: Record<string, Record<string, string>> = {},
	opts: { reads_run?: boolean } = {},
): Promise<string[]> {
	const ran = new Set<string>();
	for (let tick = 0; tick < 20 && h.runs.get(runId)!.status !== "completed"; tick++) {
		h.elapse(5000);
		await h.runner.tickCI();
		await h.flush();
		for (const j of h.jobs.values()) {
			if (j.runId !== runId || j.status !== "running" || ran.has(j.id)) continue;
			ran.add(j.id);
			h.finish(j, "success", undefined, {
				outputs: outputs[j.jobKey],
				reads_run: opts.reads_run,
			});
		}
	}
	expect(h.runs.get(runId)).toMatchObject({ status: "completed", conclusion: "success" });
	return [...ran].map((id) => id.slice(runId.length + 1)).sort();
}

describe("reuse of a pass across runs of one source", () => {
	const ctx = makeFakeHandlerCtx();
	const treeSha = "7".repeat(40);
	// `changes` and `stamp` read their run, so each run has them again. All else
	// is as reusable as what it takes from them.
	const yaml = `
name: CI
on: [push, pull_request]
jobs:
  changes:
    runs-on: ubuntu-24.04
    outputs:
      targets: \${{ steps.plan.outputs.targets }}
      code: \${{ steps.plan.outputs.code }}
      note: \${{ steps.plan.outputs.note }}
    steps:
      - id: plan
        run: plan \${{ github.event.pull_request.base.sha || github.event.before }}
  unit:
    needs: changes
    if: needs.changes.outputs.code == 'true'
    runs-on: ubuntu-24.04
    strategy:
      matrix:
        target: \${{ fromJson(needs.changes.outputs.targets) }}
    steps:
      - run: bazel test \${{ matrix.target }}
  lint:
    needs: changes
    if: needs.changes.outputs.code == 'true'
    runs-on: ubuntu-24.04
    steps:
      - run: make lint
  report:
    needs: [changes, lint]
    runs-on: ubuntu-24.04
    steps:
      - run: echo \${{ needs.changes.outputs.note }}
  stamp:
    runs-on: ubuntu-24.04
    steps:
      - run: make release COMMIT=\${{ github.sha }}
`;
	const plan = (targets: string[], note = "all", code = "true") => ({
		changes: { targets: JSON.stringify(targets), note, code },
	});

	let commit = 0;
	/** Runs a new commit of the same tree to its end. */
	async function run(
		h: ReturnType<typeof makeInMemoryCIHarness>,
		outputs: Record<string, Record<string, string>>,
		workflowYaml = yaml,
		request: { fresh?: boolean; event?: string } = {},
		opts: Parameters<typeof runToEnd>[3] = {},
	) {
		const { id } = await start(h, workflowYaml, request);
		const ran = await runToEnd(h, id, outputs, opts);
		const jobs = [...h.jobs.values()].filter((j) => j.runId === id);
		const reused = jobs
			.filter((j) => j.reusedFromJobId)
			.map((j) => j.id.slice(id.length + 1))
			.sort();
		return { id, ran, reused, jobs };
	}

	/** Starts a run of a new commit of the same tree. */
	async function start(
		h: ReturnType<typeof makeInMemoryCIHarness>,
		workflowYaml = yaml,
		request: { fresh?: boolean; event?: string } = {},
	) {
		return h.impl.startCIRun(
			create(StartCIRunRequestSchema, {
				project: "demo",
				repo: "demo",
				workflowYaml,
				sha: (++commit).toString(16).padStart(40, "0"),
				treeSha,
				event: "push",
				...request,
			}),
			ctx,
		) as Promise<{ id: string }>;
	}

	it("runs again what reads its run, and reuses what takes the same from it", async () => {
		const h = makeInMemoryCIHarness();
		const outputs = plan(["//a", "//b"]);
		const first = await run(h, outputs);
		expect(first.ran).toEqual(["changes", "lint", "report", "stamp", "unit-0", "unit-1"]);
		const second = await run(h, outputs);
		expect(second.ran).toEqual(["changes", "stamp"]);
		expect(second.reused).toEqual(["lint", "report", "unit-0", "unit-1"]);
		// A third takes them from the run that executed them, never from a copy.
		const third = await run(h, outputs);
		expect(third.ran).toEqual(["changes", "stamp"]);
		for (const j of third.jobs.filter((j) => j.reusedFromJobId))
			expect(j.reusedFromRunId).toBe(first.id);
	});

	it("runs exactly what takes something else from an upstream", async () => {
		const h = makeInMemoryCIHarness();
		await run(h, plan(["//a", "//b"]));
		const other = await run(h, plan(["//new", "//b", "//a"], "some"));
		// //a and //b moved to other places in the matrix and are still the same cells.
		expect(other.ran).toEqual(["changes", "report", "stamp", "unit-0"]);
		expect(other.reused).toEqual(["lint", "unit-1", "unit-2"]);
		const none = await run(h, plan(["//a"], "all", "false"));
		expect(none.ran).toEqual(["changes", "stamp"]);
		expect(none.reused).toEqual([]);
		expect(none.jobs.find((j) => j.jobKey === "lint")?.conclusion).toBe("skipped");
	});

	it("follows every way a job can read its run or its upstreams", async () => {
		// What lint runs, and whether a pass of it counts when `changes` says the
		// same again, and when it says something else in an output.
		const cases: Array<[step: string, same: boolean, noteChanged: boolean]> = [
			["run: make lint", true, true],
			["run: echo ${{ needs.changes.outputs.code }} ${{ needs.changes.result }}", true, true],
			["run: echo ${{ needs.changes.outputs.note }}", true, false],
			["run: echo ${{ needs.Changes.outputs.NOTE }}", true, false],
			["run: echo '${{ toJSON(needs) }}'", true, false],
			["run: echo '${{ toJSON(needs.changes) }}'", true, false],
			["run: echo ${{ needs['changes'].outputs.note }}", true, false],
			["run: echo ${{ join(needs.*.outputs.note) }}", true, false],
			["run: echo '${{ toJSON( needs ) }}'", true, false],
			["run: echo '${{ needs }}'", true, false],
			["run: echo my needs (all of them) ${{ env.HOME }} ${{ env['HOME'] }}", true, true],
			["if: contains(needs.changes.outputs.note, 'a')\n        run: make lint", true, false],
			["run: echo ${{ github.sha }}", false, false],
			["run: echo '${{ toJSON (github) }}'", false, false],
			["run: echo '${{ toJSON(env) }}'", false, false],
			["run: echo ${{ env[format('{0}_SHA', 'GITHUB')] }}", false, false],
			["if: github.ref_protected\n        run: make lint", false, false],
			["run: echo ${{ github['sha'] }}", false, false],
			["run: echo '${{ toJSON(github) }}'", false, false],
			["run: echo $GITHUB_SHA", false, false],
			["run: git diff $GITHUB_BASE_SHA", false, false],
			["run: echo $GITHUB_RUN_ID", false, false],
			["run: echo $HOTBED_CI_RUN_ID", false, false],
			// The word starts a line, which an escaped newline would hide.
			['run: |\n          test "${{\n          github.sha }}"', false, false],
		];
		// Unread by the controller's parser, so it may hold any of these.
		cases.push(["&lint {run: make lint}", false, false], ["*lint", false, false]);
		for (const [step, same, noteChanged] of cases) {
			const h = makeInMemoryCIHarness();
			const text = yaml.replace("run: make lint", step);
			await run(h, plan(["//a"]), text);
			expect((await run(h, plan(["//a"]), text)).reused.includes("lint"), step).toBe(same);
			expect((await run(h, plan(["//a"], "new"), text)).reused.includes("lint"), step).toBe(
				noteChanged,
			);
		}
	});

	it("runs every job that exchanges artifacts, and reuses those behind it", async () => {
		const text = `
name: Release
on: push
jobs:
  build:
    runs-on: ubuntu-24.04
    steps:
      - run: make build
      - uses: actions/upload-artifact@v4
  package:
    needs: build
    runs-on: ubuntu-24.04
    steps:
      - uses: actions/download-artifact@v4
      - run: make package
  lint:
    needs: build
    runs-on: ubuntu-24.04
    steps:
      - uses: actions/checkout@v4
      - run: make lint
`;
		const h = makeInMemoryCIHarness();
		await run(h, {}, text);
		const again = await run(h, {}, text);
		expect(again.ran).toEqual(["build", "package"]);
		expect(again.reused).toEqual(["lint"]);
	});

	it("reuses a pass only while its large outputs can be read", async () => {
		const text = `
name: CI
on: push
jobs:
  build:
    runs-on: ubuntu-24.04
    outputs:
      log: \${{ steps.b.outputs.log }}
    steps:
      - id: b
        run: make
  use:
    needs: build
    runs-on: ubuntu-24.04
    steps:
      - run: use '\${{ needs.build.outputs.log }}'
`;
		const outputs = { build: { log: "long ".repeat(2000) } };
		for (const [broken, reused] of [
			["nothing", ["build", "use"]],
			// `build` runs and says the same again, so `use` is still covered.
			["gone", ["use"]],
			["unreadable", ["use"]],
		] as const) {
			const h = makeInMemoryCIHarness();
			await run(h, outputs, text);
			const get = h.r2.bucket.get.bind(h.r2.bucket);
			const output = [...h.r2.objects.keys()].find((key) => key.includes("/outputs/"))!;
			if (broken === "gone") h.r2.objects.delete(output);
			if (broken === "unreadable")
				h.r2.bucket.get = (async (key: string) => {
					if (key === output) throw new Error("storage is down");
					return get(key);
				}) as typeof get;
			expect((await run(h, outputs, text)).reused, broken).toEqual(reused);
		}
	});

	it("fails a job whose upstream output is lost instead of running it on a reference", async () => {
		const text = `
name: CI
on: push
jobs:
  a:
    runs-on: ubuntu-24.04
    outputs:
      v: \${{ steps.v.outputs.v }}
    steps:
      - id: v
        run: compute
  b:
    needs: a
    runs-on: ubuntu-24.04
    steps:
      - run: use \${{ needs.a.outputs.v }}
`;
		const h = makeInMemoryCIHarness();
		const { id } = await start(h, text);
		await h.runner.tickCI();
		await h.flush();
		h.finish(h.jobs.get(`${id}/a`)!, "success", undefined, { outputs: { v: "x".repeat(9000) } });
		const put = h.r2.bucket.put.bind(h.r2.bucket);
		h.r2.bucket.put = (async (key: string, ...rest: [never]) =>
			key.includes("/outputs/") ? { key, size: 1 } : put(key, ...rest)) as typeof put;
		for (let i = 0; i < 3; i++) {
			await h.runner.tickCI();
			await h.flush();
		}
		expect(h.jobs.get(`${id}/b`)).toMatchObject({
			status: "completed",
			conclusion: "failure",
			commandId: "",
			errorMsg: expect.stringContaining("is lost"),
		});
	});

	it("reuses a job with an action of its own only once the runner has read the action", async () => {
		const text = yaml.replace("run: make lint", "uses: ./.github/actions/lint");
		for (const [reads_run, reused] of [
			[undefined, ["report", "unit-0"]],
			// What the runner saw counts for a job without an action too.
			[true, []],
			[false, ["lint", "report", "unit-0"]],
		] as const) {
			const h = makeInMemoryCIHarness();
			await run(h, plan(["//a"]), text, {}, { reads_run });
			const again = await run(h, plan(["//a"]), text, {}, { reads_run });
			expect(again.reused, String(reads_run)).toEqual(reused);
		}
	});

	it("keeps a pass of a rerun only if the rerun changed nothing", async () => {
		for (const [change, reused] of [
			[{}, true],
			[{ arch: "arm64" }, false],
			[{ vmMemoryBytes: 64n << 30n }, false],
			[{ env: ["CI_SKIP_SLOW=1"] }, false],
		] as const) {
			const h = makeInMemoryCIHarness();
			const { id } = await run(h, plan(["//a"]));
			await h.impl.rerunCINodes(
				create(RerunCINodesRequestSchema, {
					runId: id,
					jobId: `${id}/lint`,
					mode: CIRerunMode.CI_RERUN_MODE_SINGLE,
					...change,
					env: "env" in change ? [...change.env] : [],
				}),
				ctx,
			);
			expect(await runToEnd(h, id)).toEqual(["lint"]);
			const again = await run(h, plan(["//a"]));
			expect(again.reused.includes("lint"), Object.keys(change).join()).toBe(reused);
		}
	});

	it("resolves a waiting job anew when what it needs runs again", async () => {
		const text = `
name: CI
on: push
jobs:
  a:
    runs-on: ubuntu-24.04
    outputs:
      v: \${{ steps.v.outputs.v }}
    steps:
      - id: v
        run: compute \${{ github.sha }}
  b:
    needs: a
    runs-on: ubuntu-24.04
    steps:
      - run: use \${{ needs.a.outputs.v }}
`;
		const h = makeInMemoryCIHarness();
		const { id } = await start(h, text);
		const tick = async () => {
			h.elapse(120_000);
			await h.runner.tickCI();
			await h.flush();
		};
		const rerunA = () =>
			h.impl.rerunCINodes(
				create(RerunCINodesRequestSchema, {
					runId: id,
					jobId: `${id}/a`,
					mode: CIRerunMode.CI_RERUN_MODE_SINGLE,
				}),
				ctx,
			);
		await tick();
		h.finish(h.jobs.get(`${id}/a`)!, "success", undefined, { outputs: { v: "X" } });
		// b is resolved for X, and finds no room.
		h.worker.busy = true;
		await tick();
		expect(h.jobs.get(`${id}/b`)).toMatchObject({ status: "queued", specHash: /./ });
		await rerunA();
		h.worker.busy = false;
		h.elapse(120_000);
		await runToEnd(h, id, { a: { v: "Y" } });
		// What b did was for Y.
		expect((await run(h, { a: { v: "Y" } }, text)).reused).toEqual(["b"]);
		expect((await run(h, { a: { v: "X" } }, text)).reused).toEqual([]);

		// While b runs it is too late: what it reads of a is of either execution.
		const running = await start(h, text);
		await tick();
		h.finish(h.jobs.get(`${running.id}/a`)!, "success", undefined, { outputs: { v: "Z" } });
		await tick();
		const b = h.jobs.get(`${running.id}/b`)!;
		expect(b).toMatchObject({ status: "running", reusable: 1 });
		await h.impl.rerunCINodes(
			create(RerunCINodesRequestSchema, {
				runId: running.id,
				jobId: `${running.id}/a`,
				mode: CIRerunMode.CI_RERUN_MODE_SINGLE,
			}),
			ctx,
		);
		expect(h.jobs.get(b.id)).toMatchObject({ status: "running", reusable: 0 });
	});

	it("expands a matrix of a run from before jobs were resolved, and a rerun one without reuse", async () => {
		const h = makeInMemoryCIHarness();
		const outputs = plan(["//a", "//b"]);
		await run(h, outputs);
		for (const [row, ran] of [
			[{ specHash: "of-the-old-planner" }, ["changes", "stamp"]],
			[{ attempt: 2 }, ["changes", "stamp", "unit-0", "unit-1"]],
		] as const) {
			const { id } = await start(h);
			Object.assign(h.jobs.get(`${id}/unit`)!, row);
			expect(await runToEnd(h, id, outputs)).toEqual(ran);
			expect(h.jobs.has(`${id}/unit`)).toBe(false);
		}
	});

	it("keeps fresh, scheduled and rerun jobs running", async () => {
		const h = makeInMemoryCIHarness();
		const outputs = plan(["//a"]);
		const all = ["changes", "lint", "report", "stamp", "unit-0"];
		await run(h, outputs);
		expect((await run(h, outputs, yaml, { fresh: true })).ran).toEqual(all);
		expect((await run(h, outputs, yaml, { event: "schedule" })).ran).toEqual(all);
		const reused = await run(h, outputs);
		expect(reused.reused).toContain("lint");
		await h.impl.rerunCINodes(
			create(RerunCINodesRequestSchema, {
				runId: reused.id,
				jobId: `${reused.id}/lint`,
				mode: CIRerunMode.CI_RERUN_MODE_SINGLE,
			}),
			ctx,
		);
		expect(await runToEnd(h, reused.id)).toEqual(["lint"]);
		expect(h.jobs.get(`${reused.id}/lint`)).toMatchObject({ attempt: 2, reusedFromJobId: "" });
	});

	it("does not report a pass for a job whose condition is false in this run", async () => {
		const h = makeInMemoryCIHarness();
		const text = `
name: CI
on: [push, pull_request]
jobs:
  publish:
    if: github.event_name == 'push'
    runs-on: ubuntu-24.04
    steps:
      - run: make publish
  test:
    runs-on: ubuntu-24.04
    steps:
      - run: make test
`;
		await run(h, {}, text);
		const pr = await run(h, {}, text, { event: "pull_request" });
		expect(pr.ran).toEqual([]);
		expect(pr.reused).toEqual(["test"]);
		expect(pr.jobs.find((j) => j.jobKey === "publish")?.conclusion).toBe("skipped");
	});

	/** A GitHub repo with one CI job of one step, and a pull request on it. */
	async function onGitHub(
		step: string,
		test: (repo: {
			h: ReturnType<typeof makeInMemoryCIHarness>;
			commits: { base: string; moved: string; head: string; squash: string };
			/** Each delivers the event and names the run it got. */
			pullRequest: (baseSha: string) => Promise<string>;
			push: (sha: string) => Promise<string>;
		}) => Promise<void>,
	) {
		const [base, moved, head, squash] = ["d", "e", "a", "b"].map((c) => c.repeat(40)) as [
			string,
			string,
			string,
			string,
		];
		const h = makeInMemoryCIHarness();
		const hook = statusWebhook();
		h.webhooks.set(hook.id, hook);
		const workflowYaml = `name: CI\non: [push, pull_request]\njobs:\n  test:\n    runs-on: ubuntu-24.04\n    steps:\n      - ${step}\n`;
		h.workflows.set("wf", {
			id: "wf",
			project: "demo",
			name: "ci",
			repo: "demo",
			workflowName: "CI",
			workflowFile: "",
			workflowYaml,
			defaultRef: "refs/heads/main",
			pushBranchesJson: '["**"]',
			pushTagsJson: "[]",
			pullRequest: 1,
			cronsJson: "[]",
			workflowDispatch: 0,
			paused: 0,
			keepOnFail: 1,
			jobCount: 1,
			matrixJobCount: 1,
			jobKeysJson: '["test"]',
			excludeJobsJson: "[]",
			nextAt: 0,
			lastRunId: "",
			lastRunAt: 0,
			createdAt: 1,
			updatedAt: 1,
		});
		const original = globalThis.fetch;
		globalThis.fetch = (async (input: unknown) => {
			const url = String(input instanceof Request ? input.url : input);
			if (url.includes(`/git/commits/${head}`))
				return Response.json({ sha: head, tree: { sha: treeSha } });
			if (url.includes(`/compare/${base}...${head}`)) return Response.json({ behind_by: 0 });
			if (url.includes(`/compare/${moved}...${head}`)) return Response.json({ behind_by: 3 });
			if (url.includes("/statuses/")) return Response.json({ id: 1 }, { status: 201 });
			return Response.json({}, { status: 404 });
		}) as typeof fetch;
		let delivery = 0;
		const deliver = async (event: string, payload: object) => {
			const body = JSON.stringify({ repository: { full_name: "acme/demo" }, ...payload });
			const res = await h.runner.handleGitHubWebhook(hook.id, {
				event,
				deliveryId: `d${++delivery}`,
				signature256: await signGitHubWebhookBody(hook.secret, body),
				body,
			});
			const { triggeredRuns } = JSON.parse(res.bodyJson) as { triggeredRuns: string[] };
			expect(triggeredRuns).toHaveLength(1);
			return triggeredRuns[0]!;
		};
		const pullRequest = (baseSha: string) =>
			deliver("pull_request", {
				action: "opened",
				number: 5,
				pull_request: {
					number: 5,
					head: { sha: head, ref: "feat", repo: { full_name: "acme/demo" } },
					base: { sha: baseSha, ref: "main", repo: { full_name: "acme/demo" } },
				},
			});
		const push = (sha: string) =>
			deliver("push", {
				ref: "refs/heads/main",
				after: sha,
				head_commit: { id: sha, tree_id: treeSha },
			});
		try {
			await test({ h, commits: { base, moved, head, squash }, pullRequest, push });
		} finally {
			globalThis.fetch = original;
		}
	}

	it("tells a pull request merged into a newer base from its head's own tree", () =>
		onGitHub("run: make test", async ({ h, commits, pullRequest, push }) => {
			const { base, moved, head, squash } = commits;
			// Behind its base: what it tests is in no commit, and the head's tree is untested.
			const behind = await pullRequest(moved);
			expect(h.runs.get(behind)?.source).toBe(`${head}+${moved}`);
			// Nor is the run under way the one of the head merged into another base.
			const current = await pullRequest(base);
			expect(current).not.toBe(behind);
			expect(h.runs.get(current)?.source).toBe(treeSha);
			expect(await runToEnd(h, behind)).toEqual(["test"]);
			expect(await runToEnd(h, current)).toEqual(["test"]);
			expect(await runToEnd(h, await pullRequest(moved))).toEqual([]);
			// Up to date with its base, it tested the very tree its squash pushes.
			const pushed = await push(squash);
			expect(await runToEnd(h, pushed)).toEqual([]);
			expect(h.jobs.get(`${pushed}/test`)?.reusedFromRunId).toBe(current);
		}));

	it("shares a run under way only if no unread action may tell two events apart", async () => {
		for (const [step, shared] of [
			["run: make test", true],
			["uses: ./.github/actions/test", false],
		] as const)
			await onGitHub(step, async ({ commits, pullRequest }) => {
				const first = await pullRequest(commits.base);
				expect((await pullRequest(commits.base)) === first, step).toBe(shared);
			});
	});
});

describe("SHA-keyed CI reuse and safe mid-run reruns", () => {
	const shaA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa";
	const shaB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb";

	const wfYaml = `
name: CI
on: [push, pull_request]
jobs:
  build:
    runs-on: ubuntu-24.04
    steps:
      - run: echo build
  test:
    needs: build
    runs-on: ubuntu-24.04
    strategy:
      matrix:
        slot: [a, b, c]
    steps:
      - run: echo test \${{ matrix.slot }}
  deploy:
    needs: test
    runs-on: ubuntu-24.04
    steps:
      - run: echo deploy
`;

	it("reuses clean passing jobs across runs for the same SHA and respects --fresh/dirty/env/schedule", async () => {
		const h = makeInMemoryCIHarness();

		// 1. Clean pre-PR run on shaA with a local git bundle.
		const run1 = await h.impl.startCIRun(
			create(StartCIRunRequestSchema, {
				project: "demo",
				repo: "demo",
				workflowYaml: wfYaml,
				workflowFile: ".github/workflows/ci.yml",
				sha: shaA,
				ref: "refs/heads/feat/sha",
				event: "workflow_dispatch",
				localGitBundle: new Uint8Array([1, 2, 3, 4]),
			}),
			makeFakeHandlerCtx(),
		);
		const run1Id = run1.id!;
		expect(run1.clean).toBe(true);
		expect(run1.jobsReused).toBe(0);
		expect(h.runs.get(run1Id)?.bundleObjectKey).toContain("__git_bundle__.tar");

		// build + test-0..2 + deploy all pass, with outputs.
		await runToEnd(h, run1Id, { build: { binary_sha: "deadbeef" } });

		// 2. Full reuse: a PR run for the same SHA & identical YAML completes immediately with 100% reuse.
		const run2 = await h.impl.startCIRun(
			create(StartCIRunRequestSchema, {
				project: "demo",
				repo: "demo",
				workflowYaml: wfYaml,
				workflowFile: ".github/workflows/ci.yml",
				sha: shaA,
				ref: "refs/pull/12/head",
				event: "pull_request",
			}),
			makeFakeHandlerCtx(),
		);
		expect(run2.status).toBe("completed");
		expect(run2.conclusion).toBe("success");
		expect(run2.jobsTotal).toBe(5);
		expect(run2.jobsReused).toBe(5);
		const run2Jobs = [...h.jobs.values()].filter((j) => j.runId === run2.id);
		expect(run2Jobs.every((j) => j.reusedFromRunId === run1.id)).toBe(true);
		expect(run2Jobs.find((j) => j.jobKey === "build")?.outputsJson).toContain("deadbeef");

		// 3. Partial reuse: edit `deploy` step -> build + test(a,b,c) are reused, deploy runs.
		const editedYaml = wfYaml.replace("echo deploy", "echo deploy-v2");
		const run3 = await h.impl.startCIRun(
			create(StartCIRunRequestSchema, {
				project: "demo",
				repo: "demo",
				workflowYaml: editedYaml,
				workflowFile: ".github/workflows/ci.yml",
				sha: shaA,
				ref: "refs/pull/12/head",
				event: "pull_request",
			}),
			makeFakeHandlerCtx(),
		);
		expect(run3.status).toBe("running");
		expect(run3.jobsTotal).toBe(5);
		expect(run3.jobsReused).toBe(4);
		const run3Deploy = [...h.jobs.values()].find(
			(j) => j.runId === run3.id && j.jobKey === "deploy",
		);
		expect(run3Deploy?.status).toBe("queued");
		expect(run3Deploy?.reusedFromRunId).toBe("");

		// 4. --fresh bypasses reuse completely.
		const runFresh = await h.impl.startCIRun(
			create(StartCIRunRequestSchema, {
				project: "demo",
				repo: "demo",
				workflowYaml: wfYaml,
				sha: shaA,
				fresh: true,
			}),
			makeFakeHandlerCtx(),
		);
		expect(runFresh.status).toBe("running");
		expect(runFresh.jobsReused).toBe(0);

		// 5. Dirty, custom-env, and schedule runs are marked clean=false / reusable=0 and never seed reuse.
		const dirtyRun = await h.impl.startCIRun(
			create(StartCIRunRequestSchema, {
				project: "demo",
				repo: "demo",
				workflowYaml: wfYaml,
				sha: shaB,
				dirty: true,
			}),
			makeFakeHandlerCtx(),
		);
		const customEnvRun = await h.impl.startCIRun(
			create(StartCIRunRequestSchema, {
				project: "demo",
				repo: "demo",
				workflowYaml: wfYaml,
				sha: shaB,
				env: ["DEBUG=1"],
			}),
			makeFakeHandlerCtx(),
		);
		const schedRun = await h.impl.startCIRun(
			create(StartCIRunRequestSchema, {
				project: "demo",
				repo: "demo",
				workflowYaml: wfYaml,
				sha: shaB,
				event: "schedule",
			}),
			makeFakeHandlerCtx(),
		);
		for (const r of [dirtyRun, customEnvRun, schedRun]) {
			expect(r.clean).toBe(false);
			for (const j of h.jobs.values()) {
				if (j.runId === r.id) {
					expect(j.reusable).toBe(0);
					j.status = "completed";
					j.conclusion = "success";
					j.endedAt = 30_000;
				}
			}
		}
		// Clean run on shaB must NOT reuse any of those non-reusable runs!
		const cleanB = await h.impl.startCIRun(
			create(StartCIRunRequestSchema, {
				project: "demo",
				repo: "demo",
				workflowYaml: wfYaml,
				sha: shaB,
				event: "pull_request",
			}),
			makeFakeHandlerCtx(),
		);
		expect(cleanB.clean).toBe(true);
		expect(cleanB.jobsReused).toBe(0);
	});

	it("safely reruns failed or targeted jobs mid-run without clobbering running/queued/passed siblings", async () => {
		const h = makeInMemoryCIHarness();
		const run = await h.impl.startCIRun(
			create(StartCIRunRequestSchema, {
				project: "demo",
				repo: "demo",
				workflowYaml: wfYaml,
				sha: shaA,
			}),
			makeFakeHandlerCtx(),
		);

		// Put run into an active mid-run state:
		// - build: completed / success
		// - test-0: completed / failure
		// - test-1: running (cmd-test-1, ws-test-1)
		// - test-2: completed / success
		// - deploy: queued (waiting on test)
		const buildJob = h.jobs.get(`${run.id}/build`)!;
		buildJob.status = "completed";
		buildJob.conclusion = "success";

		const test0 = h.jobs.get(`${run.id}/test-0`)!;
		test0.status = "completed";
		test0.conclusion = "failure";
		test0.errorMsg = "flaky timeout";

		const test1 = h.jobs.get(`${run.id}/test-1`)!;
		test1.status = "running";
		test1.commandId = "cmd-test-1";
		test1.workspaceId = "ws-test-1";

		const test2 = h.jobs.get(`${run.id}/test-2`)!;
		test2.status = "completed";
		test2.conclusion = "success";

		// 1. Rerun FAILED mid-run: ONLY test-0 resets; test-1 keeps running, test-2 stays passed, deploy stays queued!
		await h.impl.rerunCINodes(
			create(RerunCINodesRequestSchema, {
				runId: run.id,
				mode: CIRerunMode.CI_RERUN_MODE_FAILED,
			}),
			makeFakeHandlerCtx(),
		);
		expect(h.jobs.get(`${run.id}/test-0`)).toMatchObject({
			status: "queued",
			attempt: 2,
			conclusion: "",
		});
		expect(h.jobs.get(`${run.id}/test-1`)).toMatchObject({
			status: "running",
			attempt: 1,
			commandId: "cmd-test-1",
			workspaceId: "ws-test-1",
		});
		expect(h.jobs.get(`${run.id}/test-2`)).toMatchObject({
			status: "completed",
			conclusion: "success",
			attempt: 1,
		});
		expect(h.jobs.get(`${run.id}/build`)).toMatchObject({
			status: "completed",
			conclusion: "success",
			attempt: 1,
		});
		expect(h.jobs.get(`${run.id}/deploy`)).toMatchObject({ status: "queued", attempt: 1 });
		expect(h.stoppedCommands).toHaveLength(0);
		expect(h.releasedWorkspaces).toHaveLength(0);

		// 2. Explicitly rerun the STILL-RUNNING job test-1 with custom --env DEBUG=1:
		// must stop cmd-test-1, release ws-test-1, bump attempt to 2, and mark reusable=0.
		await h.impl.rerunCINodes(
			create(RerunCINodesRequestSchema, {
				runId: run.id,
				mode: CIRerunMode.CI_RERUN_MODE_SINGLE,
				jobId: `${run.id}/test-1`,
				env: ["DEBUG=1"],
			}),
			makeFakeHandlerCtx(),
		);
		expect(h.stoppedCommands).toEqual([
			{ id: "cmd-test-1", reason: `CI node rerun (${run.id}/test-1)` },
		]);
		expect(h.releasedWorkspaces).toEqual(["ws-test-1"]);
		expect(h.jobs.get(`${run.id}/test-1`)).toMatchObject({
			status: "queued",
			attempt: 2,
			commandId: "",
			workspaceId: "",
			reusable: 0,
		});
		// Sibling test-2 is still untouched!
		expect(h.jobs.get(`${run.id}/test-2`)).toMatchObject({
			status: "completed",
			conclusion: "success",
			attempt: 1,
		});
	});

	it("expands matrix expressions in job names and never leaks unexpanded dynamic placeholders to GitHub statuses", async () => {
		expect(
			interpolateMatrixExpr(
				"test (${{ matrix.cfg.name }} / ${{ matrix['slot'] }} #${{ strategy.job-index }}/${{ strategy.job-total }})",
				{ cfg: { name: "unit" }, slot: "core" },
				4,
				1,
			),
		).toBe("test (unit / core #1/4)");
		expect(
			interpolateMatrixExpr("run (${{ matrix.label || matrix.name }})", { name: "scripts" }, 2, 0),
		).toBe("run (scripts)");
		expect(interpolateMatrixExpr("test (${{ matrix.name }})", {}, 1, 0)).toBe(
			"test (${{ matrix.name }})",
		);

		const h = makeInMemoryCIHarness();
		h.webhooks.set("ghw_dyn", statusWebhook());

		const postedStatuses: Array<{ context: string; state: string; description: string }> = [];
		const origFetch = globalThis.fetch;
		globalThis.fetch = (async (input: unknown, init?: RequestInit) => {
			const url = typeof input === "string" ? input : input instanceof URL ? input.toString() : "";
			if ((init?.method ?? "GET").toUpperCase() === "GET") {
				if (url.includes("/actions/runs")) return Response.json({ workflow_runs: [] });
				if (url.includes("/check-runs")) return Response.json({ check_runs: [] });
			}
			const rawBody = typeof init?.body === "string" ? init.body : "{}";
			const body = JSON.parse(rawBody) as {
				context: string;
				state: string;
				description: string;
			};
			postedStatuses.push(body);
			return Response.json({ id: postedStatuses.length }, { status: 201 });
		}) as typeof fetch;

		try {
			const dynYaml = `
name: CI
on: [push, pull_request]
jobs:
  changes:
    runs-on: ubuntu-24.04
    steps:
      - run: echo changes
  test:
    name: test (\${{ matrix.name }})
    needs: [changes]
    if: needs.changes.outputs.has_linux == 'true'
    runs-on: ubuntu-24.04
    strategy:
      matrix:
        include: \${{ fromJson(needs.changes.outputs.linux) }}
    steps:
      - run: echo \${{ matrix.name }}
  macos:
    name: macos (\${{matrix.name}})
    needs: [changes]
    if: needs.changes.outputs.has_macos == 'true'
    runs-on: macos-15
    strategy:
      matrix:
        include: \${{ fromJson(needs.changes.outputs.macos) }}
    steps:
      - run: echo macos
  plain:
    needs: [changes]
    runs-on: ubuntu-24.04
    strategy:
      matrix:
        include: \${{ fromJson(needs.changes.outputs.plain) }}
    steps:
      - run: echo plain
  soak:
    needs: [changes]
    if: needs.changes.outputs.run_soak == 'true'
    runs-on: ubuntu-24.04
    steps:
      - run: echo soak
`;
			// 1. Trigger a PR-linked run via webhook metadata: initial sync must NOT post any
			// unexpanded dynamic-matrix placeholders (neither `${{ matrix.name }}`, `${{matrix.name}}`, nor `plain`).
			const run1 = await h.impl.startCIRun(
				create(StartCIRunRequestSchema, {
					project: "demo",
					repo: "demo",
					workflowYaml: dynYaml,
					sha: shaA,
					ref: "refs/pull/52/head",
					event: "pull_request",
				}),
				makeFakeHandlerCtx(),
			);
			const run1Id = run1.id!;
			h.runs.get(run1Id)!.webhookId = "ghw_dyn";
			h.runs.get(run1Id)!.githubRepo = "acme/demo";
			h.runs.get(run1Id)!.githubPrNumber = 52;

			// Simulate initial GitHub sync before `changes` finishes.
			await h.runner.tickCI();
			await h.flush();

			// In Commit Status mode, queued jobs (like `soak` waiting on `needs: [changes]`)
			// must NOT be posted as `pending` (which GitHub/T3 renders as "Running"), while
			// the run-level status (`hotbed / CI`) is `pending` and `changes` (which launched) is posted.
			expect(postedStatuses.some((s) => s.context === "hotbed / CI" && s.state === "pending")).toBe(
				true,
			);
			expect(postedStatuses.some((s) => s.context === "hotbed / CI / changes")).toBe(true);
			expect(postedStatuses.some((s) => s.context === "hotbed / CI / soak")).toBe(false);

			// Complete `changes` with 2 linux legs, has_macos=false (so `macos` skips!), run_soak=false, and 2 plain legs.
			const changes1 = h.jobs.get(`${run1Id}/changes`)!;
			changes1.status = "completed";
			changes1.conclusion = "success";
			changes1.outputsJson = JSON.stringify({
				has_linux: "true",
				has_macos: "false",
				run_soak: "false",
				linux: JSON.stringify([
					{ name: "unit (core)", parts: "unit", use_bazel: true },
					{ name: "scripts", parts: "scripts", use_bazel: false },
				]),
				macos: "[]",
				plain: JSON.stringify([{ slot: "a" }, { slot: "b" }]),
			});
			await h.runner.tickCI();
			await h.flush();

			// Expanded dynamic jobs are created with interpolated names, and stay `queued`
			// until a worker starts them — so Commit Status mode must NOT falsely post them
			// as `pending` ("Running") while queued.
			const leg0 = h.jobs.get(`${run1Id}/test-0`)!;
			const leg1 = h.jobs.get(`${run1Id}/test-1`)!;
			const plain0 = h.jobs.get(`${run1Id}/plain-0`)!;
			const plain1 = h.jobs.get(`${run1Id}/plain-1`)!;
			expect(leg0.name).toBe("test (unit (core))");
			expect(leg1.name).toBe("test (scripts)");
			expect(plain0.name).toBe("plain (slot=a)");
			expect(plain1.name).toBe("plain (slot=b)");

			const contexts = postedStatuses.map((s) => s.context);
			expect(postedStatuses.some((s) => s.description === "Queued on Hotbed")).toBe(false);
			for (const j of [leg0, leg1, plain0, plain1]) {
				const ctxName = `hotbed / CI / ${j.name}`;
				if (j.status === "queued") {
					expect(contexts).not.toContain(ctxName);
				} else {
					expect(contexts).toContain(ctxName);
				}
			}
			expect(contexts.some((c) => c.includes("${{"))).toBe(false);
			expect(contexts).not.toContain("hotbed / CI / plain");

			const soakStatuses = postedStatuses.filter((s) => s.context === "hotbed / CI / soak");
			expect(soakStatuses).toHaveLength(1);
			expect(soakStatuses[0]).toMatchObject({ state: "success", description: "Skipped" });

			// 2. Expanded dynamic legs have distinct specHashes and support SHA-keyed reuse on a second run!
			expect(leg0.specHash).toBeTruthy();
			expect(leg1.specHash).toBeTruthy();
			expect(leg0.specHash).not.toBe(leg1.specHash);

			leg0.status = "completed";
			leg0.conclusion = "success";
			leg0.endedAt = 40_000;
			leg0.durationMs = 2000;

			const run2 = await h.impl.startCIRun(
				create(StartCIRunRequestSchema, {
					project: "demo",
					repo: "demo",
					workflowYaml: dynYaml,
					sha: shaA,
					ref: "refs/pull/52/head",
					event: "pull_request",
				}),
				makeFakeHandlerCtx(),
			);
			const run2Id = run2.id!;
			const changes2 = h.jobs.get(`${run2Id}/changes`)!;
			changes2.status = "completed";
			changes2.conclusion = "success";
			changes2.outputsJson = changes1.outputsJson;
			await h.runner.tickCI();
			await h.flush();

			// leg0 ("unit (core)") was reused from run1; leg1 ("scripts") had not completed so is NOT reused (runs fresh).
			expect(h.jobs.get(`${run2Id}/test-0`)).toMatchObject({
				name: "test (unit (core))",
				status: "completed",
				conclusion: "success",
				reusedFromRunId: run1Id,
				reusedFromJobId: leg0.id,
			});
			expect(h.jobs.get(`${run2Id}/test-1`)).toMatchObject({
				name: "test (scripts)",
				status: "running",
				reusedFromRunId: "",
			});

			// 3. Cancelling a run before dynamic expansion must NEVER post `${{ matrix.name }}` either.
			postedStatuses.length = 0;
			const run3 = await h.impl.startCIRun(
				create(StartCIRunRequestSchema, {
					project: "demo",
					repo: "demo",
					workflowYaml: dynYaml,
					sha: shaB,
					ref: "refs/pull/53/head",
					event: "pull_request",
				}),
				makeFakeHandlerCtx(),
			);
			const run3Id = run3.id!;
			h.runs.get(run3Id)!.webhookId = "ghw_dyn";
			h.runs.get(run3Id)!.githubRepo = "acme/demo";
			await h.impl.cancelCIRun(
				create(CancelCIRunRequestSchema, { runId: run3Id }),
				makeFakeHandlerCtx(),
			);
			await h.flush();
			expect(postedStatuses.some((s) => s.context.includes("${{"))).toBe(false);
			expect(postedStatuses.map((s) => s.context)).not.toContain("hotbed / CI / plain");
		} finally {
			globalThis.fetch = origFetch;
		}
	});
});

describe("ControllerDO SHA adoption and --sha filtering", () => {
	it("reuses a tested tree on a squash push and preserves attempts across retries", async () => {
		const { cluster, ci } = makeClients();
		const project = "squash-ci";
		await cluster.addProject({ name: project, repos: ["https://github.com/acme/squash-ci.git"] });
		const workflowYaml = `name: Squash
on:
  push:
    branches: [main]
jobs:
  test:
    runs-on: ubuntu-24.04
    strategy:
      matrix:
        shard: [a, b]
    steps:
      - run: echo ok
`;
		await ci.registerCIWorkflow({
			project,
			name: "squash",
			workflowFile: ".github/workflows/ci.yml",
			workflowYaml,
		});
		const hook = await ci.createCIWebhook({
			project,
			githubRepo: "acme/squash-ci",
			reportMode: "none",
		});
		const treeSha = "c".repeat(40);
		const original = await ci.triggerCIWorkflow({
			project,
			name: "squash",
			sha: "a".repeat(40),
			treeSha,
		});
		const stub = (env as unknown as ControllerEnv).CONTROLLER.getByName("default");
		await runInDurableObject(stub, (instance) => {
			const store = (instance as unknown as { store: ControllerStore }).store.ci;
			for (const job of store.listJobs(original.id))
				store.updateJob(job.id, { status: "completed", conclusion: "success", endedAt: 10 });
			store.updateRun(original.id, { status: "completed", conclusion: "success" });
		});
		const sha = "b".repeat(40);
		const body = JSON.stringify({
			after: sha,
			ref: "refs/heads/main",
			head_commit: { id: sha, tree_id: treeSha },
			repository: { full_name: "acme/squash-ci" },
		});
		const response = await SELF.fetch(hook.webhook!.webhookUrl, {
			method: "POST",
			headers: {
				"Content-Type": "application/json",
				"X-GitHub-Event": "push",
				"X-GitHub-Delivery": "squash-push",
				"X-Hub-Signature-256": await signGitHubWebhookBody(hook.secret, body),
			},
			body,
		});
		expect(response.status).toBe(200);
		const [push] = (await ci.listCIRuns({ project, sha })).runs;
		expect(push).toMatchObject({ sha, treeSha, jobsReused: 2, conclusion: "success" });
		const trigger = { project, name: "squash", sha: "d".repeat(40), treeSha };
		expect((await ci.triggerCIWorkflow({ ...trigger, treeSha: "e".repeat(40) })).jobsReused).toBe(
			0,
		);
		const fresh = await ci.triggerCIWorkflow({ ...trigger, fresh: true });
		expect(fresh.jobsReused).toBe(0);
		await runInDurableObject(stub, (instance, state) => {
			const store = (instance as unknown as { store: ControllerStore }).store.ci;
			const [job] = store.listJobs(fresh.id);
			store.updateJob(job.id, { status: "completed", conclusion: "failure" });
			store.updateJob(job.id, { status: "queued", attempt: 2, conclusion: "" });
			store.updateJob(job.id, { status: "completed", conclusion: "failure" });
			expect(
				state.storage.sql
					.exec("SELECT attempt FROM ci_attempts WHERE job_id=? ORDER BY attempt", job.id)
					.toArray(),
			).toEqual([{ attempt: 1 }, { attempt: 2 }]);
		});
		expect((await ci.triggerCIWorkflow(trigger)).jobsReused).toBe(1);
	});
	it("adopts an active clean pre-PR run on pull_request webhook and filters runs by --sha prefix", async () => {
		const { cluster, ci } = makeClients();
		const proj = `sha-adopt-${crypto.randomUUID().slice(0, 6)}`;

		await cluster.addProject({
			name: proj,
			repos: ["https://github.com/acme/adopt.git"],
		});

		const wfYaml = `name: Adopt CI
on:
  push:
    branches: [main]
  pull_request:
jobs:
  lint:
    runs-on: ubuntu-24.04
    steps:
      - run: echo lint
  test:
    runs-on: ubuntu-24.04
    steps:
      - run: echo ok
`;
		await ci.registerCIWorkflow({
			project: proj,
			name: "adopt-ci",
			workflowFile: ".github/workflows/ci.yml",
			workflowYaml: wfYaml,
		});

		const created = await ci.createCIWebhook({
			project: proj,
			githubRepo: "acme/adopt",
			reportMode: "none",
		});
		const wh = created.webhook!;

		const sha = "c0ffee1234567890c0ffee1234567890c0ffee12";
		// Agent runs CI interactively BEFORE pushing/opening PR.
		const prePrRun = await ci.startCIRun({
			project: proj,
			workflowYaml: wfYaml,
			workflowFile: ".github/workflows/ci.yml",
			sha,
			ref: "refs/heads/feat/adopt",
			event: "workflow_dispatch",
		});
		expect(prePrRun.clean).toBe(true);
		expect(prePrRun.githubPrNumber).toBe(0);

		// Oversized local bundle (> 16 MiB) is rejected cleanly.
		await expect(
			ci.startCIRun({
				project: proj,
				workflowYaml: wfYaml,
				sha,
				localGitBundle: new Uint8Array(16 * 1024 * 1024 + 1),
			}),
		).rejects.toThrow(/exceeds maximum/);

		// A job can fail before the PR webhook adopts this still-running workflow.
		const stub = (env as unknown as ControllerEnv).CONTROLLER.getByName("default");
		await runInDurableObject(stub, (instance) => {
			const { ci, sessions } = (instance as unknown as { store: ControllerStore }).store;
			sessions.start("adopter", "", proj, { id: "adopter-thread", url: "" }, Date.now());
			ci.updateJob(prePrRun.id + "/lint", {
				status: "completed",
				conclusion: "failure",
				endedAt: Date.now(),
			});
			expect(ci.failuresForBridge({ runId: prePrRun.id })).toEqual([]);
		});
		const bridge = await SELF.fetch("https://controller.test/ws/questions", {
			headers: {
				Upgrade: "websocket",
				Authorization: "Bearer " + OWNER_TOKEN,
				"X-Hotbed-Host": "macbook",
			},
		});
		const socket = bridge.webSocket!;
		socket.accept();
		const frames: unknown[] = [];
		socket.addEventListener("message", (ev) => {
			frames.push(JSON.parse(String(ev.data)));
		});
		// PR opens with the exact same SHA -> webhook adopts the in-flight pre-PR run instead of creating a duplicate!
		const payload = JSON.stringify({
			action: "opened",
			number: 99,
			repository: { full_name: "acme/adopt" },
			sender: { login: "ramon" },
			pull_request: {
				number: 99,
				head: { sha, ref: "feat/adopt", repo: { full_name: "acme/adopt" } },
				base: { ref: "main", repo: { full_name: "acme/adopt" } },
			},
		});
		const sig = await signGitHubWebhookBody(created.secret, payload);
		const res = await SELF.fetch(wh.webhookUrl, {
			method: "POST",
			headers: {
				"Content-Type": "application/json",
				"X-GitHub-Event": "pull_request",
				"X-GitHub-Delivery": "deliv-adopt-1",
				"X-Hub-Signature-256": sig,
			},
			body: payload,
		});
		expect(res.status).toBe(200);
		const body = (await res.json()) as { triggeredRuns: string[] };
		expect(body.triggeredRuns).toEqual([prePrRun.id]);

		await expect
			.poll(() => frames)
			.toContainEqual(
				expect.objectContaining({
					type: "ci_failure",
					ciFailure: expect.objectContaining({
						githubPrNumber: 99,
						githubRepo: "acme/adopt",
						jobId: prePrRun.id + "/lint",
						candidateThreadIds: ["adopter-thread"],
						sha,
					}),
				}),
			);
		socket.close();

		// Verify run now carries PR #99 and webhook linkage, and only 1 run exists for this SHA.
		const listedByPrefix = await ci.listCIRuns({ project: proj, sha: "c0ffee12" });
		expect(listedByPrefix.runs).toHaveLength(1);
		expect(listedByPrefix.runs[0].id).toBe(prePrRun.id);
		expect(listedByPrefix.runs[0].githubPrNumber).toBe(99);
		expect(listedByPrefix.runs[0].webhookId).toBe(wh.id);
		expect(listedByPrefix.runs[0].githubRepo).toBe("acme/adopt");

		const listedMismatch = await ci.listCIRuns({ project: proj, sha: "deadbeef" });
		expect(listedMismatch.runs).toHaveLength(0);
	}, 30_000);

	it("lists 200 CI runs without exceeding DO SQLite's bound variable limit (board #17255)", async () => {
		const testEnv = env as unknown as ControllerEnv;
		const proj = `ci-bulk-${Date.now()}`;
		const { cluster, ci } = makeClients();
		await cluster.addProject({ name: proj, repos: ["https://github.com/acme/demo.git"] });

		// Seed 160 runs (> Cloudflare DO SQLite's 100-variable IN() limit) with 1 job each.
		const stub = testEnv.CONTROLLER.get(testEnv.CONTROLLER.idFromName("default"));
		await runInDurableObject(stub, (inst) => {
			const store = (inst as unknown as { store: ControllerStore }).store;
			const now = Date.now();
			for (let i = 0; i < 160; i++) {
				const runId = `ci-bulk-${proj}-${i}`;
				store.ci.insertRun({
					id: runId,
					project: proj,
					repo: "demo",
					workflowName: "CI",
					workflowFile: ".github/workflows/ci.yml",
					workflowYaml: "name: CI\njobs:\n  lint:\n    steps:\n      - run: echo ok\n",
					ref: "refs/heads/main",
					sha: `${i.toString(16).padStart(40, "0")}`,
					treeSha: "",
					event: "push",
					actor: "ramon",
					status: "completed",
					conclusion: i % 5 === 0 ? "failure" : "success",
					sessionId: `sess-${runId}`,
					keepWorkspace: 0,
					keepOnFail: 0,
					extraEnvJson: "{}",
					bundleObjectKey: "",
					source: "",
					fresh: 0,
					webhookId: "",
					githubRepo: "acme/demo",
					githubPrNumber: 0,
					githubDeliveryId: "",
					clean: 1,
					startedAt: now - (200 - i) * 1000,
					endedAt: now - (200 - i) * 1000 + 500,
					durationMs: 500,
					createdAt: now - (200 - i) * 1000,
				});
				store.ci.upsertJob({
					id: `${runId}/lint`,
					runId,
					jobKey: "lint",
					name: "lint",
					attempt: 1,
					layer: 0,
					status: "completed",
					conclusion: i % 5 === 0 ? "failure" : "success",
					runsOn: "ubuntu-latest",
					needsJson: "[]",
					matrixJson: "{}",
					workspaceId: "",
					commandId: `cmd-${i}`,
					nodeId: "n1",
					outputsJson: "{}",
					stepsJson: "[]",
					annotationsJson: "[]",
					summary: "",
					logObjectKey: "",
					logBytesRaw: 0,
					logExpiresAt: 0,
					keepWorkspace: 0,
					overridesJson: "{}",
					githubCheckRunId: "",
					specHash: "h1",
					sha: `${i.toString(16).padStart(40, "0")}`,
					reusable: 1,
					reusedFromJobId: "",
					reusedFromRunId: "",
					startedAt: now - (200 - i) * 1000,
					endedAt: now - (200 - i) * 1000 + 500,
					durationMs: 500,
					errorMsg: "",
				});
			}
		});

		const res = await ci.listCIRuns({ project: proj, limit: 200 });
		expect(res.runs).toHaveLength(160);
		for (const r of res.runs) {
			expect(r.jobsTotal).toBe(1);
			expect(r.jobsCompleted).toBe(1);
		}
		const resAll = await ci.listCIRuns({ all: true, limit: 200 });
		expect(resAll.runs.length).toBeGreaterThanOrEqual(160);
	}, 30_000);

	it("listCIRuns filters by -r/--repo, infers its project, and rejects unknown repos", async () => {
		const testEnv = env as unknown as ControllerEnv;
		const suffix = crypto.randomUUID().slice(0, 6);
		const proj = `ci-repo-${suffix}`;
		const repoA = `repo-a-${suffix}`;
		const repoB = `repo-b-${suffix}`;
		const { cluster, ci } = makeClients();
		await cluster.addProject({
			name: proj,
			repos: [`https://github.com/acme/${repoA}.git`, `https://github.com/acme/${repoB}.git`],
		});
		await cluster.putRepo({
			project: proj,
			repo: { id: repoA, url: `https://github.com/acme/${repoA}.git` },
		});
		await cluster.putRepo({
			project: proj,
			repo: { id: repoB, url: `https://github.com/acme/${repoB}.git` },
		});

		const stub = testEnv.CONTROLLER.get(testEnv.CONTROLLER.idFromName("default"));
		await runInDurableObject(stub, (inst) => {
			const store = (inst as unknown as { store: ControllerStore }).store;
			const now = Date.now();
			for (const [id, repo] of [
				[`ci-repo-run-a-${suffix}`, repoA],
				[`ci-repo-run-b-${suffix}`, repoB],
			] as const) {
				store.ci.insertRun({
					id,
					project: proj,
					repo,
					workflowName: "CI",
					workflowFile: ".github/workflows/ci.yml",
					workflowYaml: "name: CI\non: [push]\njobs:\n  t:\n    steps:\n      - run: echo ok\n",
					ref: "refs/heads/main",
					sha: "a".repeat(40),
					treeSha: "",
					event: "push",
					actor: "tester",
					status: "completed",
					conclusion: "success",
					sessionId: "",
					keepOnFail: 0,
					keepWorkspace: 0,
					extraEnvJson: "{}",
					inputsJson: "{}",
					webhookId: "",
					githubRepo: "",
					githubPrNumber: 0,
					githubDeliveryId: "",
					clean: 1,
					fresh: 0,
					bundleObjectKey: "",
					startedAt: now - 1000,
					endedAt: now,
					durationMs: 1000,
					createdAt: now,
				});
			}
		});

		const onlyA = await ci.listCIRuns({ repo: repoA });
		expect(onlyA.runs.map((r) => r.id)).toEqual([`ci-repo-run-a-${suffix}`]);

		const onlyBByUrl = await ci.listCIRuns({ repo: `https://github.com/acme/${repoB}.git` });
		expect(onlyBByUrl.runs.map((r) => r.id)).toEqual([`ci-repo-run-b-${suffix}`]);

		await expect(ci.listCIRuns({ repo: `no-such-repo-${suffix}` })).rejects.toThrow(
			`no repo no-such-repo-${suffix}`,
		);
	});

	it("recentCompletedJobCommandIds finds completed matrix legs behind >10 newer running/cancelled runs (#14974)", async () => {
		const proj = `hist-mem-${crypto.randomUUID().slice(0, 6)}`;
		const stub = (env as unknown as ControllerEnv).CONTROLLER.getByName("default");
		await runInDurableObject(stub, (instance) => {
			const store = (instance as unknown as { store: ControllerStore }).store.ci;
			const now = Date.now();
			const baseRun = (id: string, createdAt: number, status: string) => ({
				id,
				project: proj,
				repo: "cladefs",
				workflowName: "CI",
				workflowFile: ".github/workflows/ci.yml",
				ref: "refs/heads/main",
				sha: "a".repeat(40),
				treeSha: "",
				event: "pull_request",
				actor: "tester",
				status,
				conclusion: status === "completed" ? "success" : "",
				sessionId: id,
				workflowYaml: "name: CI\non: [pull_request]\njobs: {}",
				extraEnvJson: "{}",
				keepOnFail: 0,
				keepWorkspace: 0,
				clean: 1,
				fresh: 0,
				githubRepo: "",
				githubPrNumber: 0,
				githubDeliveryId: "",
				webhookId: "",
				bundleObjectKey: "",
				source: "",
				createdAt,
				startedAt: createdAt,
				endedAt: status === "completed" ? createdAt + 1000 : 0,
				durationMs: status === "completed" ? 1000 : 0,
			});
			const baseJob = (
				runId: string,
				id: string,
				name: string,
				status: string,
				commandId: string,
				endedAt: number,
			) => ({
				id,
				runId,
				jobKey: "test",
				name,
				layer: 1,
				attempt: 1,
				status,
				conclusion: status === "completed" ? "success" : "",
				runsOn: "ubuntu-latest",
				needsJson: "[]",
				matrixJson: `{"leg":${JSON.stringify(name)}}`,
				workspaceId: "",
				commandId,
				nodeId: "n1",
				outputsJson: "{}",
				stepsJson: "[]",
				annotationsJson: "[]",
				summary: "",
				logObjectKey: "",
				logBytesRaw: 0,
				logExpiresAt: 0,
				keepWorkspace: 0,
				overridesJson: "{}",
				githubCheckRunId: "",
				specHash: "h1",
				sha: "a".repeat(40),
				reusable: 1,
				reusedFromJobId: "",
				reusedFromRunId: "",
				startedAt: endedAt ? endedAt - 500 : 0,
				endedAt,
				durationMs: endedAt ? 500 : 0,
				errorMsg: "",
			});

			// Older completed run with historical memory-heavy leg.
			const oldRunId = `${proj}-old`;
			store.insertRun(baseRun(oldRunId, now - 100_000, "completed"));
			store.upsertJob(
				baseJob(
					oldRunId,
					`${oldRunId}/clippy`,
					"test (clippy (core))",
					"completed",
					"cmd-clippy-hist",
					now - 99_000,
				),
			);

			// 15 newer running/cancelled runs where clippy hasn't completed (only a sibling leg completed).
			for (let i = 0; i < 15; i++) {
				const runId = `${proj}-new-${i}`;
				const ts = now - (15 - i) * 1000;
				store.insertRun(baseRun(runId, ts, i % 2 === 0 ? "running" : "completed"));
				store.upsertJob(baseJob(runId, `${runId}/clippy`, "test (clippy (core))", "queued", "", 0));
				store.upsertJob(
					baseJob(runId, `${runId}/scripts`, "test (scripts)", "completed", `cmd-scripts-${i}`, ts),
				);
			}

			const clippyHist = store.recentCompletedJobCommandIds(
				proj,
				"CI",
				"test",
				10,
				"test (clippy (core))",
			);
			expect(clippyHist.map((r) => r.commandId)).toEqual(["cmd-clippy-hist"]);
		});
	});
});

describe("offline-architecture head-of-line starvation and retry backoff", () => {
	it("skips queued jobs with no capable online node so older darwin/arm64 runs never starve newer amd64 runs", async () => {
		const h = makeInMemoryCIHarness(undefined, [
			{
				id: "node-mac",
				hostname: "mac",
				online: false,
				resources: { os: "darwin", arch: "arm64", runtimes: ["host", "vm"] },
			},
			{
				id: "node-ubu1",
				hostname: "ubu1",
				online: true,
				resources: { os: "linux", arch: "amd64", runtimes: ["host", "vm"] },
			},
		]);

		// Queue 15 older runs (> MAX_LAUNCHES_PER_TICK=12) targeting offline mac/arm64.
		const unplaceableJobIds: string[] = [];
		for (let i = 0; i < 15; i++) {
			const runsOn = i % 2 === 0 ? "macos-latest" : "ubuntu-24.04-arm";
			const run = await h.impl.startCIRun(
				create(StartCIRunRequestSchema, {
					project: "demo",
					repo: "demo",
					event: "pull_request",
					fresh: true,
					workflowYaml: `name: mac-${i}\njobs:\n  build:\n    runs-on: ${runsOn}\n    steps:\n      - run: echo ok\n`,
				}),
				makeFakeHandlerCtx(),
			);
			unplaceableJobIds.push(`${run.id}/build`);
		}

		// Queue a newer amd64 run.
		const amd64Run = await h.impl.startCIRun(
			create(StartCIRunRequestSchema, {
				project: "demo",
				repo: "demo",
				event: "pull_request",
				fresh: true,
				workflowYaml:
					"name: linux-amd64\njobs:\n  test:\n    runs-on: ubuntu-24.04\n    steps:\n      - run: echo ok\n",
			}),
			makeFakeHandlerCtx(),
		);
		await h.flush();

		// The amd64 job must launch immediately without being starved by the 15 older mac/arm64 runs.
		expect(h.jobs.get(`${amd64Run.id}/test`)?.status).toBe("running");
		expect(h.launched).toHaveLength(1);
		for (const id of unplaceableJobIds) {
			expect(h.jobs.get(id)?.status).toBe("queued");
		}
	});

	it("backs off exponentially on repeated retryable launch failures", async () => {
		const h = makeInMemoryCIHarness();
		h.worker.online = true;
		h.worker.busy = true;

		const run = await h.impl.startCIRun(
			create(StartCIRunRequestSchema, {
				project: "demo",
				repo: "demo",
				event: "pull_request",
				fresh: true,
				workflowYaml:
					"name: backoff\njobs:\n  check:\n    runs-on: ubuntu-latest\n    steps:\n      - run: echo ok\n",
			}),
			makeFakeHandlerCtx(),
		);
		await h.flush();
		const jobId = `${run.id}/check`;
		// Attempt 1 failed -> 15s backoff.
		expect(h.jobs.get(jobId)?.status).toBe("queued");
		expect(h.jobs.get(jobId)?.errorMsg).toContain("worker full");

		// After 16s, attempt 2 runs and fails -> 30s backoff.
		h.elapse(16_000);
		await h.runner.tickCI();
		await h.flush();
		expect(h.jobs.get(jobId)?.status).toBe("queued");

		// Worker becomes free; 16s later is still within the 30s backoff window -> must not launch yet.
		h.worker.busy = false;
		h.elapse(16_000);
		await h.runner.tickCI();
		await h.flush();
		expect(h.jobs.get(jobId)?.status).toBe("queued");
		expect(h.launched).toHaveLength(0);

		// Another 16s (32s total > 30s) -> launches now.
		h.elapse(16_000);
		await h.runner.tickCI();
		await h.flush();
		expect(h.jobs.get(jobId)?.status).toBe("running");
		expect(h.launched).toHaveLength(1);
	});
});

describe("scheduled CI workflows refresh YAML from defaultRef (#17505)", () => {
	const STALE_YAML = `
name: Nightly
on:
  schedule:
    - cron: "0 6 * * *"
jobs:
  old-job:
    runs-on: ubuntu-latest
    steps:
      - run: cargo nextest
`;
	const FRESH_YAML = `
name: Nightly
on:
  schedule:
    - cron: "0 7 * * *"
jobs:
  bazel-soak:
    runs-on: ubuntu-latest
    steps:
      - run: bazel test //...
  new-fuzz:
    runs-on: ubuntu-latest
    steps:
      - run: bazel test //fuzz/...
`;

	function cronHarness(opts: { fetchStatus: number; fetchBody?: string }) {
		const nowMs = 10_000;
		const wf: CIWorkflowRow = {
			id: "wf-nightly",
			project: "demo",
			name: "nightly",
			repo: "demo",
			workflowName: "Nightly",
			workflowFile: ".github/workflows/nightly.yml",
			workflowYaml: STALE_YAML,
			defaultRef: "refs/heads/main",
			pushBranchesJson: "[]",
			pushTagsJson: "[]",
			pullRequest: 0,
			cronsJson: JSON.stringify(["0 6 * * *"]),
			workflowDispatch: 0,
			paused: 0,
			keepOnFail: 1,
			jobCount: 1,
			matrixJobCount: 1,
			jobKeysJson: JSON.stringify(["old-job"]),
			excludeJobsJson: "[]",
			nextAt: nowMs - 1000,
			lastRunId: "",
			lastRunAt: 0,
			createdAt: nowMs - 86_400_000,
			updatedAt: nowMs - 86_400_000,
		};
		const webhook: CIGithubWebhookRow = {
			id: "wh-1",
			project: "demo",
			repo: "demo",
			githubRepo: "acme/demo",
			githubHost: "github.com",
			secret: "test-secret",
			reportMode: "status",
			appId: "",
			appInstallationId: "",
			appPrivateKeyPem: "",
			allowForkPrs: 0,
			githubHookId: "",
			active: 1,
			lastDeliveryAt: 0,
			lastDeliveryId: "",
			lastEvent: "",
			lastError: "",
			createdAt: nowMs - 86_400_000,
			updatedAt: nowMs - 86_400_000,
		};
		const h = makeInMemoryCIHarness();
		h.webhooks.set(webhook.id, webhook);
		h.workflows.set(wf.id, wf);
		const fetchedUrls: string[] = [];

		const origFetch = globalThis.fetch;
		globalThis.fetch = (async (input: RequestInfo | URL) => {
			const url = typeof input === "string" ? input : input instanceof URL ? input.href : input.url;
			fetchedUrls.push(url);
			if (opts.fetchStatus === 200) {
				return new Response(opts.fetchBody ?? FRESH_YAML, { status: 200 });
			}
			return new Response("upstream error", { status: opts.fetchStatus });
		}) as typeof fetch;

		return {
			...h,
			wf,
			webhook,
			fetchedUrls,
			get createdRuns() {
				return [...h.runs.values()];
			},
			get createdJobs() {
				return [...h.jobs.values()];
			},
			restore: () => {
				globalThis.fetch = origFetch;
			},
		};
	}

	it("fetches latest YAML at defaultRef on cron fire and syncs stored registration", async () => {
		const h = cronHarness({ fetchStatus: 200 });
		try {
			await h.runner.tickCI();
			expect(
				h.fetchedUrls.some((u) => u.includes("/contents/.github/workflows/nightly.yml?ref=main")),
			).toBe(true);
			expect(h.createdRuns).toHaveLength(1);
			expect(h.createdRuns[0].workflowYaml).toBe(FRESH_YAML);
			expect(h.createdJobs.map((j) => j.jobKey)).toEqual(["bazel-soak", "new-fuzz"]);
			expect(h.wf.workflowYaml).toBe(FRESH_YAML);
			expect(h.wf.jobCount).toBe(2);
			expect(JSON.parse(h.wf.jobKeysJson)).toEqual(["bazel-soak", "new-fuzz"]);
			expect(JSON.parse(h.wf.cronsJson)).toEqual(["0 7 * * *"]);
			expect(h.logs.filter((m) => m.includes("falling back"))).toEqual([]);
		} finally {
			h.restore();
		}
	});

	it("cancels a stale cron slot when the workflow no longer has a schedule", async () => {
		const h = cronHarness({
			fetchStatus: 200,
			fetchBody:
				"name: Manual\non: [workflow_dispatch]\njobs:\n  manual:\n    runs-on: ubuntu-latest\n    steps:\n      - run: echo manual\n",
		});
		try {
			await h.runner.tickCI();
			expect(h.createdRuns).toHaveLength(0);
			expect(h.wf.nextAt).toBe(0);
			expect(h.wf.cronsJson).toBe("[]");
		} finally {
			h.restore();
		}
	});
	it("warns and falls back to stored YAML when GitHub fetch fails on cron fire", async () => {
		const h = cronHarness({ fetchStatus: 500 });
		try {
			await h.runner.tickCI();
			expect(h.createdRuns).toHaveLength(1);
			expect(h.createdRuns[0].workflowYaml).toBe(STALE_YAML);
			expect(h.createdJobs.map((j) => j.jobKey)).toEqual(["old-job"]);
			expect(h.logs.some((w) => w.includes("could not refresh YAML from GitHub"))).toBe(true);
		} finally {
			h.restore();
		}
	});

	it("refreshes schedule-only workflow YAML when a default-branch push webhook modifies it", async () => {
		const h = cronHarness({ fetchStatus: 200 });
		try {
			const payload = JSON.stringify({
				ref: "refs/heads/main",
				after: "a".repeat(40),
				repository: { full_name: "acme/demo", default_branch: "main" },
				commits: [{ id: "a".repeat(40), modified: [".github/workflows/nightly.yml"] }],
			});
			const sig = await signGitHubWebhookBody(h.webhook.secret, payload);
			const res = await h.runner.handleGitHubWebhook(h.webhook.id, {
				event: "push",
				deliveryId: "del-1",
				signature256: sig,
				body: payload,
			});
			expect(res.status).toBe(200);
			// Did not spuriously launch a push run for a schedule-only workflow.
			expect(h.createdRuns).toHaveLength(0);
			// Refreshed stored YAML, job metadata, and cron schedule.
			expect(h.wf.workflowYaml).toBe(FRESH_YAML);
			expect(h.wf.jobCount).toBe(2);
			expect(JSON.parse(h.wf.jobKeysJson)).toEqual(["bazel-soak", "new-fuzz"]);
			expect(JSON.parse(h.wf.cronsJson)).toEqual(["0 7 * * *"]);
		} finally {
			h.restore();
		}
	});

	it("cancelCIRun atomically completes run and jobs before async cleanup so concurrent launchJob cannot leave an orphan running job", async () => {
		const placement = Promise.withResolvers<void>();
		const h = makeInMemoryCIHarness(placement.promise);

		const started = await h.impl.startCIRun(
			create(StartCIRunRequestSchema, {
				project: "demo",
				repo: "demo",
				sha: "a".repeat(40),
				fresh: true,
				workflowYaml: `
name: CI
on: push
jobs:
  a:
    runs-on: ubuntu-latest
    steps:
      - run: echo a
  b:
    runs-on: ubuntu-latest
    steps:
      - run: echo b
`,
			}),
			makeFakeHandlerCtx(),
		);
		if (!started.id) throw new Error("missing CI run ID");
		const runId = started.id;

		// Kick off a tick that starts launching jobs (suspended inside createWhenFree).
		const tickPromise = h.runner.tickCI();
		await Promise.resolve();
		await Promise.resolve();

		// Cancel the run while launches are mid-flight.
		const cancelPromise = h.impl.cancelCIRun(
			create(CancelCIRunRequestSchema, { runId }),
			makeFakeHandlerCtx(),
		);
		// Immediately after cancelCIRun enters, both the run and all jobs must
		// already be marked completed synchronously before any async cleanup completes.
		expect(h.runs.get(runId)?.status).toBe("completed");
		for (const j of h.jobs.values()) {
			if (j.runId === runId) {
				expect(j.status).toBe("completed");
				expect(j.conclusion).toBe("cancelled");
			}
		}

		// Now unblock the in-flight launch and let both settle.
		placement.resolve();
		await Promise.all([cancelPromise, tickPromise]);

		// No job may have transitioned back to running, and no command should be left unstopped.
		expect([...h.jobs.values()].filter((j) => j.runId === runId && j.status === "running")).toEqual(
			[],
		);
		expect(h.launched).toHaveLength(0);
	});

	it("bounds CI annotations, summaries, and error messages on write and in GetCIRun so large runs stay well under ConnectRPC 4 MiB", async () => {
		const h = makeInMemoryCIHarness();
		const matrixJobs = Array.from({ length: 15 }, (_, i) => `leg-${i}`);
		const started = await h.impl.startCIRun(
			create(StartCIRunRequestSchema, {
				project: "demo",
				repo: "demo",
				sha: "b".repeat(40),
				fresh: true,
				workflowYaml: `
name: Nightly
on: schedule
jobs:
  soak:
    runs-on: ubuntu-latest
    strategy:
      matrix:
        leg: [${matrixJobs.join(", ")}]
    steps:
      - run: echo soak
`,
			}),
			makeFakeHandlerCtx(),
		);
		const runId = started.id!;

		// 1. Write path (reportCIJobResult) caps annotations, summary, and errorMsg before storing.
		const targetJob = [...h.jobs.values()].find((j) => j.runId === runId)!;
		const manyAnns = Array.from({ length: 120 }, (_, i) =>
			create(CIAnnotationSchema, {
				level: "error",
				title: "madsim: a new failure",
				message: `seed ${i}: ${"x".repeat(300)}`,
			}),
		);
		await h.impl.reportCIJobResult(
			create(ReportCIJobResultRequestSchema, {
				runId,
				jobId: targetJob.id,
				attempt: targetJob.attempt,
				annotations: manyAnns,
				summary: "S".repeat(120 * 1024),
				errorMsg: "E".repeat(12 * 1024),
			}),
			makeFakeHandlerCtx(),
		);
		const stored = h.jobs.get(targetJob.id)!;
		const storedAnns = JSON.parse(stored.annotationsJson) as Array<{
			level: string;
			title: string;
		}>;
		expect(storedAnns).toHaveLength(MAX_JOB_ANNOTATIONS + 1);
		expect(storedAnns.at(-1)?.title).toBe("annotations truncated");
		expect(new TextEncoder().encode(stored.summary).byteLength).toBeLessThanOrEqual(
			MAX_JOB_SUMMARY_BYTES,
		);
		expect(stored.summary).toContain("summary truncated");
		expect(new TextEncoder().encode(stored.errorMsg).byteLength).toBeLessThanOrEqual(
			MAX_JOB_ERROR_MSG_BYTES,
		);

		// 2. Read path (getCIRun) also bounds pre-existing bloated rows (e.g. 15 legs x 1,000 annotations
		//    x 188 KiB summaries ~= 7 MiB raw, matching live ci-9d8378b1) cleanly under 1 MiB.
		const enc = new TextEncoder();
		const bigAnns = JSON.stringify(
			Array.from({ length: 1000 }, (_, i) => ({
				level: "error",
				title: "madsim: a new failure",
				message: `seed ${i}: ephemeral_promotion_seeds_part_cache_for_subsequent_forks`,
			})),
		);
		const bigSummary = "# Failure table\n" + "| seed | failure |\n".repeat(10_000);
		for (const j of h.jobs.values()) {
			if (j.runId !== runId) continue;
			j.annotationsJson = bigAnns;
			j.summary = bigSummary;
		}

		const detail = create(
			CIRunDetailSchema,
			await h.impl.getCIRun(create(GetCIRunRequestSchema, { runId }), makeFakeHandlerCtx()),
		);
		// Every leg gets fair representation, total annotations stay at MAX_RUN_DETAIL_ANNOTATIONS + 1 notice.
		expect(detail.annotations).toHaveLength(MAX_RUN_DETAIL_ANNOTATIONS + 1);
		expect(detail.annotations.at(-1)?.title).toBe("annotations truncated");
		const jobsRepresented = new Set(
			detail.annotations.filter((a) => a.jobId !== "").map((a) => a.jobId),
		);
		expect(jobsRepresented.size).toBe(15);

		// Total summary bytes across all jobs stay within MAX_RUN_DETAIL_TOTAL_SUMMARY_BYTES.
		const totalSummaryBytes = detail.jobs.reduce(
			(acc, j) => acc + enc.encode(j.summary).byteLength,
			0,
		);
		expect(totalSummaryBytes).toBeLessThanOrEqual(MAX_RUN_DETAIL_TOTAL_SUMMARY_BYTES);
		for (const j of detail.jobs) {
			expect(j.summary).toContain("summary truncated");
		}

		// Serialized protobuf stays far below ConnectRPC's 4 MiB default limit.
		const wireBytes = toBinary(CIRunDetailSchema, detail).byteLength;
		expect(wireBytes).toBeLessThan(1024 * 1024);

		// 3. Water-filling helper preserves small summaries intact while trimming huge ones.
		const mixedSummaries = boundRunDetailSummaries(
			[
				{ id: "small", summary: "ok" },
				{ id: "huge", summary: "H".repeat(200 * 1024) },
			],
			40 * 1024,
			32 * 1024,
		);
		expect(mixedSummaries.get("small")).toBe("ok");
		expect(enc.encode(mixedSummaries.get("huge")!).byteLength).toBeLessThanOrEqual(32 * 1024);

		// 4. Direct helper sanity checks.
		expect(boundJobAnnotations([{ level: "error", message: "ok" }])).toHaveLength(1);
		expect(boundJobSummary("short summary")).toBe("short summary");
		const fairAnns = collectRunDetailAnnotations(
			[
				{ id: "j1", annotationsJson: JSON.stringify([{ level: "error", message: "only one" }]) },
				{
					id: "j2",
					annotationsJson: JSON.stringify(
						Array.from({ length: 10 }, (_, i) => ({ level: "error", message: `m${i}` })),
					),
				},
			],
			5,
		);
		expect(fairAnns.filter((a) => a.jobId === "j1")).toHaveLength(1);
		expect(fairAnns.filter((a) => a.jobId === "j2")).toHaveLength(4);
		expect(fairAnns.at(-1)?.title).toBe("annotations truncated");
	});

	it("extractCIResultAndStreamGzip streams chunks into gzip, handles split markers and >256 KiB single lines, and strips malformed markers", async () => {
		const enc = new TextEncoder();
		const dec = new TextDecoder();
		const markerPayload = btoa(
			JSON.stringify({
				conclusion: "success",
				sha: "c".repeat(40),
				outputs: { result: "ok" },
			}),
		);
		const hugeLine = "Z".repeat(300 * 1024);
		const parts = [
			enc.encode("line-1\n"),
			// Split marker across two chunks + malformed marker in the middle.
			enc.encode("before\n::hotbed-ci-result::not-valid-base64!!!\n::hotbed-ci-"),
			enc.encode(`result::${markerPayload}\nafter\n`),
			// Giant single line with no newline split across two chunks.
			enc.encode(hugeLine.slice(0, 180 * 1024)),
			enc.encode(hugeLine.slice(180 * 1024)),
			enc.encode("\ntail-no-nl"),
		];
		async function* gen() {
			for (const p of parts) yield p;
		}
		const res = await extractCIResultAndStreamGzip(gen(), true);
		expect(res.envelope).toMatchObject({
			conclusion: "success",
			sha: "c".repeat(40),
			outputs: { result: "ok" },
		});
		expect(res.compressed).not.toBeNull();
		const plain = dec.decode(await gunzipBytes(res.compressed!));
		const expected = `line-1\nbefore\nafter\n${hugeLine}\ntail-no-nl`;
		expect(plain).toBe(expected);
		expect(res.bytesRaw).toBe(enc.encode(expected).byteLength);
		expect(plain).not.toContain("::hotbed-ci-result::");

		// When compress=false (no R2 bucket), still extracts envelope and byte count without gzipping.
		const uncomp = await extractCIResultAndStreamGzip(gen(), false);
		expect(uncomp.compressed).toBeNull();
		expect(uncomp.envelope?.conclusion).toBe("success");
		expect(uncomp.bytesRaw).toBe(res.bytesRaw);
		expect(CI_LOG_ARCHIVE_PAGE_BYTES).toBe(2 * 1024 * 1024);
	});

	it("readGzippedR2Slice streams UTF-8-safe slices from gzipped R2 bodies and cancels early once page is full", async () => {
		const enc = new TextEncoder();
		const dec = new TextDecoder();
		// Build a log with an emoji across a page boundary followed by high-entropy
		// ASCII so the gzip payload spans dozens of chunks instead of collapsing to
		// a single DEFLATE block.
		const prefix = "hello";
		const emoji = "😀"; // 4 UTF-8 bytes at offsets 5..8
		const headBytes = enc.encode(`${prefix}${emoji}\n`);
		const tailLen = 256 * 1024;
		const fullBytes = new Uint8Array(headBytes.byteLength + tailLen);
		fullBytes.set(headBytes, 0);
		let rng = 0x12345678;
		for (let i = 0; i < tailLen; i++) {
			rng ^= rng << 13;
			rng ^= rng >>> 17;
			rng ^= rng << 5;
			fullBytes[headBytes.byteLength + i] = 32 + ((rng >>> 0) % 95);
		}
		const gz = await gzipBytes(fullBytes);
		expect(gz.byteLength).toBeGreaterThan(64 * 1024);

		// Stream gz in small 1 KiB chunks and track how many chunks are pulled.
		const makeTrackedStream = () => {
			let offset = 0;
			let pulledChunks = 0;
			let cancelled = false;
			const totalChunks = Math.ceil(gz.byteLength / 1024);
			const stream = new ReadableStream<Uint8Array>(
				{
					pull(controller) {
						if (offset >= gz.byteLength) {
							controller.close();
							return;
						}
						pulledChunks++;
						const end = Math.min(gz.byteLength, offset + 1024);
						controller.enqueue(gz.subarray(offset, end));
						offset = end;
					},
					cancel() {
						cancelled = true;
					},
				},
				{ highWaterMark: 0 },
			);
			return {
				stream,
				stats: () => ({ pulledChunks, totalChunks, cancelled }),
			};
		};

		// 1. Cut right in the middle of the 4-byte emoji (maxBytes=7): backs off to "hello" and stops early.
		const s1 = makeTrackedStream();
		const p1 = await readGzippedR2Slice(s1.stream, 0, 7, fullBytes.byteLength);
		expect(dec.decode(p1.slice)).toBe("hello");
		expect(p1.start).toBe(0);
		expect(p1.totalBytes).toBe(fullBytes.byteLength);
		expect(p1.eof).toBe(false);
		expect(s1.stats().cancelled).toBe(true);
		expect(s1.stats().pulledChunks).toBeLessThan(s1.stats().totalChunks);

		// 2. Resume at offset 5 with maxBytes=2 (< 4-byte emoji): still emits the full emoji intact.
		const s2 = makeTrackedStream();
		const p2 = await readGzippedR2Slice(s2.stream, 5, 2, fullBytes.byteLength);
		expect(dec.decode(p2.slice)).toBe(emoji);
		expect(p2.start).toBe(5);
		expect(p2.eof).toBe(false);
		expect(s2.stats().cancelled).toBe(true);

		// 3. Past EOF cancels immediately without pulling any chunks.
		const s3 = makeTrackedStream();
		const p3 = await readGzippedR2Slice(
			s3.stream,
			fullBytes.byteLength + 10,
			1024,
			fullBytes.byteLength,
		);
		expect(p3.slice.byteLength).toBe(0);
		expect(p3.start).toBe(fullBytes.byteLength);
		expect(p3.eof).toBe(true);
		expect(s3.stats().cancelled).toBe(true);
		expect(s3.stats().pulledChunks).toBe(0);

		// 4. Unknown totalBytes (0) streams to EOF while still slicing cleanly.
		const p4 = await readGzippedR2Slice(gz, 5, 5, 0);
		expect(dec.decode(p4.slice)).toBe(`${emoji}\n`);
		expect(p4.totalBytes).toBe(fullBytes.byteLength);
		expect(p4.eof).toBe(false);

		// 5. readGzippedR2Bytes streams cleanly within limit and cancels early when exceeding maxBytes.
		const small = await readGzippedR2Bytes(await gzipBytes(enc.encode("ok-blob")), 1024);
		expect(dec.decode(small)).toBe("ok-blob");
		const s5 = makeTrackedStream();
		await expect(readGzippedR2Bytes(s5.stream, 1024)).rejects.toBeInstanceOf(
			GzippedBodyTooLargeError,
		);
		expect(s5.stats().cancelled).toBe(true);
		expect(s5.stats().pulledChunks).toBeLessThan(s5.stats().totalChunks);
	});
});
