import { create } from "@bufbuild/protobuf";
import { createContextValues, type HandlerContext } from "@connectrpc/connect";
import { describe, expect, it } from "vite-plus/test";
import {
	fetchGitHubCommitCIState,
	isHotbedOrNonActionsCheckRun,
	matchGitHubJobDeduplication,
	matchGitHubWorkflowDeduplication,
	signGitHubWebhookBody,
} from "../src/ci-github.ts";
import { CALLER_KEY } from "../src/connect-adapter.ts";
import type { ControllerContext } from "../src/context.ts";
import { CancelCIRunRequestSchema, CommandState } from "../src/gen/hotbed/v1/hotbed_pb.ts";
import { createCIService } from "../src/services/ci.ts";
import type { WorkspaceHelpers } from "../src/services/workspaces.ts";
import type {
	CIGithubWebhookRow,
	CIJobRow,
	CIRunRow,
	CIStatusReport,
	CIWorkflowRow,
} from "../src/store/ci.ts";

const TEST_WORKFLOW_YAML = [
	"name: CI",
	"on:",
	"  push:",
	"    branches: [main]",
	"  pull_request:",
	"    branches: [main]",
	"jobs:",
	"  clippy:",
	"    name: test (clippy)",
	"    runs-on: ubuntu-24.04",
	"    steps:",
	"      - run: cargo clippy",
	"  unit:",
	"    name: test (unit)",
	"    runs-on: ubuntu-24.04",
	"    steps:",
	"      - run: cargo test",
].join("\n");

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

function makeDedupHarness(opts?: { onCreateWhenFree?: (signal?: AbortSignal) => Promise<void> }) {
	let nowMs = 1_700_000_000_000;
	const runs = new Map<string, CIRunRow>();
	const jobs = new Map<string, CIJobRow>();
	const workflows = new Map<string, CIWorkflowRow>();
	const webhooks = new Map<string, CIGithubWebhookRow>();
	const reports = new Map<string, CIStatusReport>();
	const pending: Array<Promise<unknown>> = [];
	const launchedJobIds: string[] = [];
	const stoppedCommands: string[] = [];
	const releasedWorkspaces: string[] = [];
	const endedSessions: string[] = [];
	let createWhenFreeCalls = 0;
	let nodeOnline = true;

	const webhook: CIGithubWebhookRow = {
		id: "ghw_dedup",
		project: "cladefs",
		repo: "cladefs",
		githubRepo: "semistrict/cladefs",
		githubHost: "github.com",
		secret: "whsec-dedup-test",
		active: 1,
		allowForkPrs: 0,
		reportMode: "status",
		appId: "",
		appInstallationId: "",
		appPrivateKeyPem: "",
		githubHookId: "",
		lastDeliveryAt: 0,
		lastDeliveryId: "",
		lastEvent: "",
		lastError: "",
		createdAt: 1000,
		updatedAt: 1000,
	};
	webhooks.set(webhook.id, webhook);

	const workflow: CIWorkflowRow = {
		id: "wf_ci",
		project: "cladefs",
		repo: "cladefs",
		name: "CI",
		workflowName: "CI",
		workflowFile: ".github/workflows/ci.yml",
		workflowYaml: TEST_WORKFLOW_YAML,
		defaultRef: "refs/heads/main",
		cronsJson: "[]",
		pushBranchesJson: JSON.stringify(["main"]),
		pushTagsJson: "[]",
		pullRequest: 1,
		workflowDispatch: 0,
		jobCount: 2,
		matrixJobCount: 2,
		jobKeysJson: JSON.stringify(["clippy", "unit"]),
		excludeJobsJson: "[]",
		keepOnFail: 0,
		paused: 0,
		nextAt: 0,
		lastRunId: "",
		lastRunAt: 0,
		createdAt: 1000,
		updatedAt: 1000,
	};
	workflows.set(workflow.id, workflow);

	const ctrl = {
		clusterId: "test-cluster",
		orgId: "default",
		now: () => nowMs,
		waitUntil: (p: Promise<unknown>) => {
			pending.push(p);
		},
		releaseWorkspace: async (wsId: string) => {
			releasedWorkspaces.push(wsId);
		},
		endSession: async (sessId: string) => {
			endedSessions.push(sessId);
		},
		commands: {
			readOutputChunks: async () => ({ chunks: [], eof: true, hasOutput: true }),
			outputStatus: async () => ({ eof: true, hasOutput: true }),
		},
		store: {
			meta: {
				get: (k: string) => (k === "public_origin" ? "https://hotbed.test" : null),
				set: () => {},
			},
			gitCredentials: {
				byHost: (host: string) => [
					{
						cred: {
							name: "gh-test",
							host,
							repos: ["semistrict/cladefs"],
							apiUrl: "",
						},
						secret: { token: "gho_test_token" },
					},
				],
				get: () => ({
					cred: {
						name: "gh-test",
						host: "github.com",
						repos: ["semistrict/cladefs"],
						apiUrl: "",
					},
					secret: { token: "gho_test_token" },
				}),
			},
			ci: {
				tryGetWebhook: (id: string) => webhooks.get(id),
				updateWebhook: (id: string, patch: Partial<CIGithubWebhookRow>) => {
					const cur = webhooks.get(id);
					if (cur) Object.assign(cur, patch);
				},
				listWorkflows: (project: string) =>
					[...workflows.values()].filter((w) => w.project === project),
				updateWorkflow: (id: string, patch: Partial<CIWorkflowRow>) => {
					const cur = workflows.get(id);
					if (cur) Object.assign(cur, patch);
				},
				findRunByDeliveryId: (deliveryId: string) =>
					[...runs.values()].find((r) => r.githubDeliveryId === deliveryId),
				activeRuns: () => [...runs.values()].filter((r) => r.status === "running"),
				activeRunsForPR: (project: string, wfName: string, prNumber: number) =>
					[...runs.values()].filter(
						(r) =>
							r.status === "running" &&
							r.project === project &&
							(!wfName || r.workflowName === wfName) &&
							r.githubPrNumber === prNumber,
					),
				findActiveCleanRunForSHA: () => undefined,
				findReusableActiveRun: () => undefined,
				findReusablePassingJob: () => undefined,
				findMatchingSkips: () => [],
				listSkipsForSHA: () => [],
				insertRun: (row: CIRunRow) => {
					runs.set(row.id, { ...row });
				},
				getRun: (id: string) => runs.get(id)!,
				tryGetRun: (id: string) => runs.get(id),
				updateRun: (id: string, patch: Partial<CIRunRow>) => {
					const cur = runs.get(id);
					if (cur) Object.assign(cur, patch);
				},
				upsertJob: (row: CIJobRow) => {
					jobs.set(row.id, { ...row });
				},
				getJob: (id: string) => jobs.get(id)!,
				listJobs: (runId: string) => [...jobs.values()].filter((j) => j.runId === runId),
				updateJob: (id: string, patch: Partial<CIJobRow>) => {
					const cur = jobs.get(id);
					if (cur) Object.assign(cur, patch);
				},
				runningJobs: () => [...jobs.values()].filter((j) => j.status === "running"),
				recentCompletedJobCommandIds: () => [],
				listRunBlobs: () => [],
				listRunJobCounts: () => new Map(),
				recentCompletedRunDurations: () => [],
				recentCompletedJobDurations: () => [],
				statusReport: (scope: string) => reports.get(scope),
				latestStatusRun: (run: CIRunRow) => run.id,
				saveStatusReport: (r: CIStatusReport) => {
					reports.set(r.scope, { ...r });
				},
				dueStatusReports: () => [...reports.keys()],
				dueWorkflows: () => [],
			},
			fleet: {
				get: () => undefined,
				list: () => (nodeOnline ? [{ node: { id: "ubu1", hostname: "ubu1" } }] : []),
				isMember: () => true,
			},
			projects: {
				get: () => ({
					name: "cladefs",
					repos: [{ id: "cladefs", url: "https://github.com/semistrict/cladefs.git" }],
				}),
			},
			commands: {
				finished: () => undefined,
			},
			sessions: {
				touch: () => {},
				start: () => {},
			},
			workspaces: {
				get: (wsId: string) => ({ id: wsId, session: `sess-${wsId}` }),
			},
			secrets: { valuesForProject: () => ({}) },
			daemonLogs: { log: () => {} },
		},
	} as unknown as ControllerContext;

	const ws = {
		createWhenFree: async (_req: unknown, { signal }: { signal?: AbortSignal } = {}) => {
			createWhenFreeCalls++;
			if (opts?.onCreateWhenFree) {
				await opts.onCreateWhenFree(signal);
			}
			return { id: `ws-${createWhenFreeCalls}`, nodeId: "ubu1" };
		},
		runCommandInternal: async (req: { env?: string[] }) => {
			const specEnv = (req.env ?? []).find((e) => e.startsWith("HOTBED_CI_JOB_SPEC=")) ?? "";
			const spec = JSON.parse(atob(specEnv.slice("HOTBED_CI_JOB_SPEC=".length))) as {
				job_id: string;
			};
			launchedJobIds.push(spec.job_id);
			return { id: `cmd-${spec.job_id}` };
		},
		stopCommandInternal: async (req: { id: string }) => {
			stoppedCommands.push(req.id);
			return { state: CommandState.CANCELLED };
		},
	} as unknown as WorkspaceHelpers;

	const { impl, runner } = createCIService(ctrl, ws, undefined);

	const deliver = async (event: string, deliveryId: string, payload: Record<string, unknown>) => {
		const body = JSON.stringify(payload);
		const sig = await signGitHubWebhookBody(webhook.secret, body);
		const res = await runner.handleGitHubWebhook(webhook.id, {
			event,
			deliveryId,
			signature256: sig,
			body,
			origin: "https://hotbed.test",
		});
		return { status: res.status, body: JSON.parse(res.bodyJson) as Record<string, unknown> };
	};

	const flush = async () => {
		while (pending.length > 0) {
			await Promise.all(pending.splice(0));
		}
	};

	return {
		impl,
		runner,
		runs,
		jobs,
		reports,
		launchedJobIds,
		stoppedCommands,
		releasedWorkspaces,
		endedSessions,
		getCreateWhenFreeCalls: () => createWhenFreeCalls,
		setNodeOnline: (v: boolean) => {
			nodeOnline = v;
		},
		advanceMs: (ms: number) => {
			nowMs += ms;
		},
		deliver,
		flush,
	};
}

function fetchUrl(input: unknown): string {
	if (typeof input === "string") return input;
	if (input instanceof URL) return input.toString();
	if (input instanceof Request) return input.url;
	return "";
}

describe("GitHub Actions smart deduplication (#19145)", () => {
	it("filters out Hotbed and non-Actions check runs and matches job/workflow state accurately", async () => {
		const sha = "1".repeat(40);
		const fakeFetch: typeof fetch = async (input) => {
			const url = fetchUrl(input);
			if (url.includes("/actions/runs")) {
				return Response.json({
					workflow_runs: [
						{
							id: 100,
							name: "CI",
							path: ".github/workflows/ci.yml",
							event: "pull_request",
							status: "in_progress",
							conclusion: null,
						},
					],
				});
			}
			if (url.includes("/check-runs")) {
				return Response.json({
					check_runs: [
						// Hotbed's own statuses/checks must be ignored.
						{
							id: 1,
							name: "hotbed / CI / test (clippy)",
							status: "completed",
							conclusion: "success",
							external_id: "ci-abc/clippy",
							app: { slug: "hotbed-ci" },
						},
						{
							id: 2,
							name: "test (unit)",
							status: "completed",
							conclusion: "success",
							external_id: "ci-abc/unit",
							app: { slug: "hotbed-ci" },
						},
						// Unrelated third-party bot must be ignored.
						{
							id: 3,
							name: "test (unit)",
							status: "completed",
							conclusion: "success",
							external_id: "",
							app: { slug: "codecov" },
						},
						// Genuine GitHub Actions check runs: clippy passed on rerun, lint failed.
						{
							id: 10,
							name: "test (clippy)",
							status: "completed",
							conclusion: "failure",
							app: { slug: "github-actions" },
						},
						{
							id: 11,
							name: "test (clippy)",
							status: "completed",
							conclusion: "success",
							app: { slug: "github-actions" },
						},
						{
							id: 12,
							name: "test (lint)",
							status: "completed",
							conclusion: "failure",
							app: { slug: "github-actions" },
						},
					],
				});
			}
			return new Response("not found", { status: 404 });
		};

		expect(
			isHotbedOrNonActionsCheckRun({
				name: "hotbed / CI",
				app: { slug: "github-actions" },
			}),
		).toBe(true);
		expect(
			isHotbedOrNonActionsCheckRun({
				name: "CI / test (unit)",
				external_id: "ci-123/unit",
			}),
		).toBe(true);
		expect(
			isHotbedOrNonActionsCheckRun({
				name: "test (unit)",
				app: { slug: "github-actions" },
			}),
		).toBe(false);

		const state = await fetchGitHubCommitCIState({
			apiBase: "https://api.github.com",
			token: "gho_test",
			owner: "semistrict",
			repo: "cladefs",
			sha,
			fetcher: fakeFetch,
		});
		expect(state).not.toBeNull();
		// Only the 3 github-actions check runs survive filtering.
		expect(state!.checkRuns.map((c) => c.id)).toEqual([10, 11, 12]);

		// Workflow run is in_progress for pull_request, not push.
		expect(
			matchGitHubWorkflowDeduplication(state!, {
				workflowFile: ".github/workflows/ci.yml",
				workflowName: "CI",
				event: "pull_request",
			})?.kind,
		).toBe("running");
		expect(
			matchGitHubWorkflowDeduplication(state!, {
				workflowFile: ".github/workflows/ci.yml",
				workflowName: "CI",
				event: "push",
			}),
		).toBeNull();

		// Latest check run for clippy (#11) is green.
		expect(
			matchGitHubJobDeduplication(state!, {
				workflowFile: ".github/workflows/ci.yml",
				workflowName: "CI",
				event: "pull_request",
				jobKey: "clippy",
				jobName: "test (clippy)",
			})?.kind,
		).toBe("green");

		// Explicitly failed check run (#12) is NOT masked by an in_progress workflow run.
		expect(
			matchGitHubJobDeduplication(state!, {
				workflowFile: ".github/workflows/ci.yml",
				workflowName: "CI",
				event: "pull_request",
				jobKey: "lint",
				jobName: "test (lint)",
			}),
		).toBeNull();

		// Unstarted job falls back to the active workflow run.
		expect(
			matchGitHubJobDeduplication(state!, {
				workflowFile: ".github/workflows/ci.yml",
				workflowName: "CI",
				event: "pull_request",
				jobKey: "unit",
				jobName: "test (unit)",
			})?.kind,
		).toBe("running");
	});

	it("skips creating webhook runs when GitHub Actions is already green or running/queued", async () => {
		const originalFetch = globalThis.fetch;
		const postedStatuses: Array<{ context: string; state: string; description: string }> = [];
		const shaGreen = "2".repeat(40);
		const shaRunning = "3".repeat(40);

		globalThis.fetch = (async (input: unknown, init?: RequestInit) => {
			const url = fetchUrl(input);
			if (url.includes("/statuses/")) {
				postedStatuses.push(JSON.parse(typeof init?.body === "string" ? init.body : "{}") as never);
				return Response.json({});
			}
			if (url.includes(`/contents/`)) {
				return new Response(TEST_WORKFLOW_YAML, { status: 200 });
			}
			if (url.includes(`/actions/runs?head_sha=${shaGreen}`)) {
				return Response.json({
					workflow_runs: [
						{
							id: 201,
							name: "CI",
							path: ".github/workflows/ci.yml",
							event: "pull_request",
							status: "completed",
							conclusion: "success",
						},
					],
				});
			}
			if (url.includes(`/actions/runs?head_sha=${shaRunning}`)) {
				return Response.json({
					workflow_runs: [
						{
							id: 202,
							name: "CI",
							path: ".github/workflows/ci.yml",
							event: "push",
							status: "queued",
							conclusion: null,
						},
					],
				});
			}
			if (url.includes("/check-runs")) {
				return Response.json({ check_runs: [] });
			}
			return new Response("not found", { status: 404 });
		}) as typeof fetch;

		try {
			const h = makeDedupHarness();

			// 1. PR webhook for a commit already green on GitHub Actions -> skipped without creating a run.
			const prRes = await h.deliver("pull_request", "deliv-green", {
				action: "opened",
				number: 289,
				repository: { full_name: "semistrict/cladefs", default_branch: "main" },
				pull_request: {
					number: 289,
					head: { sha: shaGreen, ref: "feat", repo: { full_name: "semistrict/cladefs" } },
					base: { sha: "0".repeat(40), ref: "main", repo: { full_name: "semistrict/cladefs" } },
				},
			});
			expect(prRes.status).toBe(200);
			expect(prRes.body.triggeredRuns).toEqual([]);
			expect(prRes.body.skippedWorkflows).toEqual([
				expect.objectContaining({
					workflow: "CI",
					reason: expect.stringContaining("Already green on GitHub Actions"),
				}),
			]);

			// 2. Push webhook for a commit already queued on GitHub Actions -> skipped without creating a run.
			const pushRes = await h.deliver("push", "deliv-queued", {
				ref: "refs/heads/main",
				after: shaRunning,
				before: "0".repeat(40),
				repository: { full_name: "semistrict/cladefs", default_branch: "main" },
				head_commit: { id: shaRunning, tree_id: "9".repeat(40) },
			});
			expect(pushRes.status).toBe(200);
			expect(pushRes.body.triggeredRuns).toEqual([]);
			expect(pushRes.body.skippedWorkflows).toEqual([
				expect.objectContaining({
					workflow: "CI",
					reason: expect.stringContaining("Already queued on GitHub Actions"),
				}),
			]);

			await h.flush();
			expect(h.runs.size).toBe(0);
			expect(h.getCreateWhenFreeCalls()).toBe(0);
			expect(postedStatuses).toEqual([]);
		} finally {
			globalThis.fetch = originalFetch;
		}
	});

	it("drops queued Hotbed jobs when GitHub Actions completes green before placement or via check_run webhook, without self-suppressing or posting ERROR", async () => {
		const originalFetch = globalThis.fetch;
		const postedStatuses: Array<{ context: string; state: string; description: string }> = [];
		const sha = "4".repeat(40);
		let githubClippyGreen = false;

		globalThis.fetch = (async (input: unknown, init?: RequestInit) => {
			const url = fetchUrl(input);
			if (url.includes("/statuses/")) {
				postedStatuses.push(JSON.parse(typeof init?.body === "string" ? init.body : "{}") as never);
				return Response.json({});
			}
			if (url.includes("/contents/")) {
				return new Response(TEST_WORKFLOW_YAML, { status: 200 });
			}
			if (url.includes("/actions/runs")) {
				return Response.json({ workflow_runs: [] });
			}
			if (url.includes("/check-runs")) {
				return Response.json({
					check_runs: [
						// Hotbed's own check run must NEVER self-suppress.
						{
							id: 50,
							name: "test (unit)",
							status: "completed",
							conclusion: "success",
							external_id: "ci-self/unit",
							app: { slug: "hotbed-ci" },
						},
						...(githubClippyGreen
							? [
									{
										id: 51,
										name: "test (clippy)",
										status: "completed",
										conclusion: "success",
										app: { slug: "github-actions" },
									},
								]
							: []),
					],
				});
			}
			return new Response("not found", { status: 404 });
		}) as typeof fetch;

		try {
			const h = makeDedupHarness();
			// Start with no free node so Hotbed queues both jobs without booting a VM yet.
			h.setNodeOnline(false);

			const prRes = await h.deliver("pull_request", "deliv-race", {
				action: "opened",
				number: 290,
				repository: { full_name: "semistrict/cladefs", default_branch: "main" },
				pull_request: {
					number: 290,
					head: { sha, ref: "feat-race", repo: { full_name: "semistrict/cladefs" } },
					base: { sha: "0".repeat(40), ref: "main", repo: { full_name: "semistrict/cladefs" } },
				},
			});
			expect(prRes.status).toBe(200);
			const runId = (prRes.body.triggeredRuns as string[])[0]!;
			expect(runId).toBeTruthy();
			await h.flush();
			expect(h.getCreateWhenFreeCalls()).toBe(0);

			// Expire the 10s cache, have GitHub Actions finish `test (clippy)` green, and bring a node online.
			githubClippyGreen = true;
			h.setNodeOnline(true);
			h.advanceMs(15_000);
			await h.runner.tickCI();
			await h.flush();

			// `test (clippy)` was skipped without booting a VM, while `test (unit)` WAS NOT
			// self-suppressed by Hotbed's own check run and launched normally.
			expect(h.jobs.get(`${runId}/clippy`)).toMatchObject({
				status: "completed",
				conclusion: "skipped",
				skippedBy: "github-actions",
			});
			expect(h.launchedJobIds).toEqual([`${runId}/unit`]);
			expect(h.getCreateWhenFreeCalls()).toBe(1);

			// Now test reactive `check_run` AND `workflow_run` webhooks while Hotbed jobs are queued.
			const sha2 = "5".repeat(40);
			githubClippyGreen = false;
			h.setNodeOnline(false);
			const prRes2 = await h.deliver("pull_request", "deliv-cr-hook", {
				action: "opened",
				number: 291,
				repository: { full_name: "semistrict/cladefs", default_branch: "main" },
				pull_request: {
					number: 291,
					head: { sha: sha2, ref: "feat-hook", repo: { full_name: "semistrict/cladefs" } },
					base: { sha: "0".repeat(40), ref: "main", repo: { full_name: "semistrict/cladefs" } },
				},
			});
			const runId2 = (prRes2.body.triggeredRuns as string[])[0]!;
			await h.flush();

			// Incoming `check_run` completed green for clippy skips only clippy.
			const checkRes = await h.deliver("check_run", "deliv-cr-green", {
				action: "completed",
				repository: { full_name: "semistrict/cladefs" },
				check_run: {
					id: 888,
					name: "test (clippy)",
					status: "completed",
					conclusion: "success",
					head_sha: sha2,
					app: { slug: "github-actions" },
				},
			});
			expect(checkRes.status).toBe(200);
			expect(checkRes.body.dedupSkippedJobs).toEqual([`${runId2}/clippy`]);
			expect(h.jobs.get(`${runId2}/unit`)?.status).toBe("queued");

			// Incoming `workflow_run` completed green skips remaining queued job (unit) and settles run.
			const wrRes = await h.deliver("workflow_run", "deliv-wr-green", {
				action: "completed",
				repository: { full_name: "semistrict/cladefs" },
				workflow_run: {
					id: 999,
					name: "CI",
					path: ".github/workflows/ci.yml",
					event: "pull_request",
					status: "completed",
					conclusion: "success",
					head_sha: sha2,
				},
			});
			expect(wrRes.status).toBe(200);
			expect(wrRes.body.dedupSkippedJobs).toEqual([`${runId2}/unit`]);
			expect(h.runs.get(runId2)).toMatchObject({ status: "completed", conclusion: "success" });

			await h.flush();
			// No ERROR commit status was ever posted for any dedup-skipped run/job.
			expect(postedStatuses.filter((s) => s.state === "error")).toEqual([]);
		} finally {
			globalThis.fetch = originalFetch;
		}
	});

	it("clears pending statuses cleanly with success (never ERROR) when cancelling a duplicate run", async () => {
		const originalFetch = globalThis.fetch;
		const postedStatuses: Array<{ context: string; state: string; description: string }> = [];
		const sha = "6".repeat(40);
		let githubWorkflowRunning = false;

		globalThis.fetch = (async (input: unknown, init?: RequestInit) => {
			const url = fetchUrl(input);
			if (url.includes("/statuses/")) {
				postedStatuses.push(JSON.parse(typeof init?.body === "string" ? init.body : "{}") as never);
				return Response.json({});
			}
			if (url.includes("/contents/")) {
				return new Response(TEST_WORKFLOW_YAML, { status: 200 });
			}
			if (url.includes("/actions/runs")) {
				return Response.json({
					workflow_runs: githubWorkflowRunning
						? [
								{
									id: 601,
									name: "CI",
									path: ".github/workflows/ci.yml",
									event: "pull_request",
									status: "in_progress",
									conclusion: null,
								},
							]
						: [],
				});
			}
			if (url.includes("/check-runs")) {
				return Response.json({ check_runs: [] });
			}
			return new Response("not found", { status: 404 });
		}) as typeof fetch;

		try {
			const h = makeDedupHarness();
			const prRes = await h.deliver("pull_request", "deliv-cancel-dup", {
				action: "opened",
				number: 292,
				repository: { full_name: "semistrict/cladefs", default_branch: "main" },
				pull_request: {
					number: 292,
					head: { sha, ref: "feat-dup", repo: { full_name: "semistrict/cladefs" } },
					base: { sha: "0".repeat(40), ref: "main", repo: { full_name: "semistrict/cladefs" } },
				},
			});
			const runId = (prRes.body.triggeredRuns as string[])[0]!;
			await h.flush();

			githubWorkflowRunning = true;
			h.advanceMs(15_000);
			await h.impl.cancelCIRun(create(CancelCIRunRequestSchema, { runId }), makeFakeHandlerCtx());
			await h.flush();

			expect(h.runs.get(runId)).toMatchObject({ status: "completed", conclusion: "success" });
			expect(postedStatuses.filter((s) => s.state === "error")).toEqual([]);
			expect(
				postedStatuses.some(
					(s) =>
						s.context === "hotbed / CI" &&
						s.state === "success" &&
						s.description.includes("Skipped"),
				),
			).toBe(true);
		} finally {
			globalThis.fetch = originalFetch;
		}
	});

	it("stops and skips already-running attempt-1 jobs when check_run or workflow_run arrives after the push webhook race", async () => {
		const originalFetch = globalThis.fetch;
		const postedStatuses: Array<{ context: string; state: string; description: string }> = [];
		const sha = "7".repeat(40);

		globalThis.fetch = (async (input: unknown, init?: RequestInit) => {
			const url = fetchUrl(input);
			if (url.includes("/statuses/")) {
				postedStatuses.push(JSON.parse(typeof init?.body === "string" ? init.body : "{}") as never);
				return Response.json({});
			}
			if (url.includes("/contents/")) {
				return new Response(TEST_WORKFLOW_YAML, { status: 200 });
			}
			if (url.includes("/actions/runs")) {
				return Response.json({ workflow_runs: [] });
			}
			if (url.includes("/check-runs")) {
				return Response.json({ check_runs: [] });
			}
			return new Response("not found", { status: 404 });
		}) as typeof fetch;

		try {
			const h = makeDedupHarness();
			// 1. Push arrives before GitHub Actions creates its workflow_run -> both jobs start running on Hotbed.
			const pushRes = await h.deliver("push", "deliv-push-race", {
				ref: "refs/heads/main",
				after: sha,
				repository: { full_name: "semistrict/cladefs", default_branch: "main" },
				pusher: { name: "ramon" },
			});
			expect(pushRes.status).toBe(200);
			const runId = (pushRes.body.triggeredRuns as string[])[0]!;
			await h.flush();
			// dispatchRun paces launches to 1 per pass; run one tickCI pass so both jobs are running.
			await h.runner.tickCI();
			await h.flush();
			expect(h.jobs.get(`${runId}/clippy`)?.status).toBe("running");
			expect(h.jobs.get(`${runId}/unit`)?.status).toBe("running");

			// 2. 1s later, GitHub Actions fires check_run.created for clippy -> Hotbed stops & skips clippy immediately.
			h.advanceMs(1_000);
			const crRes = await h.deliver("check_run", "deliv-cr-running", {
				action: "created",
				repository: { full_name: "semistrict/cladefs" },
				check_run: {
					id: 701,
					name: "test (clippy)",
					status: "queued",
					conclusion: null,
					head_sha: sha,
					app: { slug: "github-actions" },
				},
			});
			expect(crRes.status).toBe(200);
			expect(crRes.body.dedupSkippedJobs).toEqual([`${runId}/clippy`]);
			await h.flush();
			expect(h.jobs.get(`${runId}/clippy`)).toMatchObject({
				status: "completed",
				conclusion: "skipped",
				skippedBy: "github-actions",
				commandId: "",
				workspaceId: "",
			});
			expect(h.stoppedCommands).toContain(`cmd-${runId}/clippy`);
			expect(h.releasedWorkspaces.length).toBe(1);
			expect(h.jobs.get(`${runId}/unit`)?.status).toBe("running");

			// 3. GitHub Actions fires workflow_run.requested -> Hotbed stops & skips remaining running job (unit) and completes the run.
			const wrRes = await h.deliver("workflow_run", "deliv-wr-running", {
				action: "requested",
				repository: { full_name: "semistrict/cladefs" },
				workflow_run: {
					id: 702,
					name: "CI",
					path: ".github/workflows/ci.yml",
					event: "push",
					status: "queued",
					conclusion: null,
					head_sha: sha,
				},
			});
			expect(wrRes.status).toBe(200);
			expect(wrRes.body.dedupSkippedJobs).toEqual([`${runId}/unit`]);
			await h.flush();
			expect(h.jobs.get(`${runId}/unit`)).toMatchObject({
				status: "completed",
				conclusion: "skipped",
				skippedBy: "github-actions",
				commandId: "",
				workspaceId: "",
			});
			expect(h.stoppedCommands).toContain(`cmd-${runId}/unit`);
			expect(h.releasedWorkspaces.length).toBe(2);
			expect(h.runs.get(runId)).toMatchObject({ status: "completed", conclusion: "success" });
			expect(postedStatuses.filter((s) => s.state === "error")).toEqual([]);
		} finally {
			globalThis.fetch = originalFetch;
		}
	});

	it("aborts an in-flight launching job immediately when workflow_run.requested arrives during placement", async () => {
		const originalFetch = globalThis.fetch;
		const sha = "8".repeat(40);
		let abortedCount = 0;
		let placementStartedResolve: (() => void) | undefined;
		const waitForPlacement = new Promise<void>((resolve) => {
			placementStartedResolve = resolve;
		});

		globalThis.fetch = (async (input: unknown) => {
			const url = fetchUrl(input);
			if (url.includes("/statuses/")) return Response.json({});
			if (url.includes("/contents/")) return new Response(TEST_WORKFLOW_YAML, { status: 200 });
			if (url.includes("/actions/runs")) return Response.json({ workflow_runs: [] });
			if (url.includes("/check-runs")) return Response.json({ check_runs: [] });
			return new Response("not found", { status: 404 });
		}) as typeof fetch;

		try {
			const h = makeDedupHarness({
				onCreateWhenFree: (signal) =>
					new Promise<void>((_resolve, reject) => {
						placementStartedResolve?.();
						const onAbort = () => {
							abortedCount++;
							reject(new DOMException("placement canceled", "AbortError"));
						};
						if (signal?.aborted) {
							onAbort();
							return;
						}
						signal?.addEventListener("abort", onAbort, { once: true });
					}),
			});

			const pushRes = await h.deliver("push", "deliv-push-launching", {
				ref: "refs/heads/main",
				after: sha,
				repository: { full_name: "semistrict/cladefs", default_branch: "main" },
				pusher: { name: "ramon" },
			});
			expect(pushRes.status).toBe(200);
			const runId = (pushRes.body.triggeredRuns as string[])[0]!;
			await waitForPlacement;

			// clippy is blocked inside createWhenFree (launching) while unit is queued;
			// workflow_run.requested aborts clippy's placement and skips both immediately.
			const wrRes = await h.deliver("workflow_run", "deliv-wr-launching", {
				action: "requested",
				repository: { full_name: "semistrict/cladefs" },
				workflow_run: {
					id: 801,
					name: "CI",
					path: ".github/workflows/ci.yml",
					event: "push",
					status: "queued",
					conclusion: null,
					head_sha: sha,
				},
			});
			expect(wrRes.status).toBe(200);
			expect((wrRes.body.dedupSkippedJobs as string[]).sort()).toEqual(
				[`${runId}/clippy`, `${runId}/unit`].sort(),
			);
			await h.flush();

			expect(abortedCount).toBe(1);
			expect(h.launchedJobIds).toEqual([]);
			expect(h.runs.get(runId)).toMatchObject({ status: "completed", conclusion: "success" });
			expect(h.jobs.get(`${runId}/clippy`)).toMatchObject({
				status: "completed",
				conclusion: "skipped",
				skippedBy: "github-actions",
			});
			expect(h.jobs.get(`${runId}/unit`)).toMatchObject({
				status: "completed",
				conclusion: "skipped",
				skippedBy: "github-actions",
			});
		} finally {
			globalThis.fetch = originalFetch;
		}
	});
});
