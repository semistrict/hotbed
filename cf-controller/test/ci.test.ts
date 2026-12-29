import { create } from "@bufbuild/protobuf";
import { createContextValues } from "@connectrpc/connect";
import { describe, expect, it } from "vitest";
import { CALLER_KEY } from "../src/connect-adapter.ts";
import { gunzipBytes, gzipBytes, sweepCIObjects } from "../src/ci-gc.ts";
import { estimateRunTiming, medianDurationMs } from "../src/ci-timing.ts";
import {
	computeCriticalPath,
	computeDownstreamSet,
	defaultWorkflowDispatchInputs,
	interpolateMatrixExpr,
	parseWorkflowPlan,
	resolveWorkflowDispatchInputs,
} from "../src/ci-yaml.ts";
import {
	CommandState,
	GetCILogRequestSchema,
	GetCIOutputRequestSchema,
	type GetCILogResponse,
	PlacementSchema,
	ResourcesSchema,
	type RunCommandRequest,
	StartCIRunRequestSchema,
} from "../src/gen/hotbed/v1/hotbed_pb.ts";
import { type Candidate, candidateUnfit, chooseCandidate } from "../src/placement.ts";
import {
	createCIService,
	DEFAULT_SHARED_CI_VM_CPUS,
	defaultCIVMCpusCap,
	isPreStartWorkspaceInfraFailure,
	jobSessionId,
	jobVMCpus,
	jobVMMemoryBytes,
	MAX_LOST_WORKSPACE_LAUNCHES,
	placementFromRunsOn,
} from "../src/services/ci.ts";
import type { ControllerContext } from "../src/context.ts";
import type { WorkspaceHelpers } from "../src/services/workspaces.ts";
import type { CIBlobRow, CIJobRow, CIRunRow } from "../src/store/ci.ts";
import { workspaceReleasedError, type WorkspaceRow } from "../src/store/index.ts";
import { ErrorCode, hotbedError } from "../src/errors.ts";
import { extractLogLines } from "../src/settle.ts";

function fakeR2Bucket(
	entries: Array<{
		key: string;
		size: number;
		uploadedMs: number;
		customMetadata?: Record<string, string>;
	}>,
) {
	const map = new Map(entries.map((e) => [e.key, e]));
	const deleted: string[] = [];
	const bucket = {
		async list(opts?: { prefix?: string; limit?: number; cursor?: string }) {
			const prefix = opts?.prefix ?? "";
			const limit = opts?.limit ?? 1000;
			const start = opts?.cursor ? Number(opts.cursor) : 0;
			const matching = [...map.values()]
				.filter((e) => e.key.startsWith(prefix))
				.sort((a, b) => a.key.localeCompare(b.key));
			const slice = matching.slice(start, start + limit);
			const next = start + slice.length;
			const truncated = next < matching.length;
			return {
				objects: slice.map((e) => ({
					key: e.key,
					size: e.size,
					uploaded: new Date(e.uploadedMs),
					customMetadata: e.customMetadata,
				})),
				truncated,
				cursor: truncated ? String(next) : undefined,
				delimitedPrefixes: [],
			};
		},
		async delete(keys: string | string[]) {
			const list = Array.isArray(keys) ? keys : [keys];
			for (const k of list) {
				deleted.push(k);
				map.delete(k);
			}
		},
	} as unknown as R2Bucket;
	return { bucket, map, deleted };
}

describe("ci-yaml workflow planner", () => {
	it("parses jobs, topological layers, matrix include/exclude, downstream sets, and critical path", () => {
		const yml = `
name: Hotbed CI
on: [push, pull_request]
jobs:
  lint:
    runs-on: ubuntu-latest
    steps:
      - run: echo lint
  build:
    needs: lint
    runs-on: [self-hosted, linux]
    steps:
      - run: |
          echo building
          go build ./...
  test:
    needs: build
    strategy:
      matrix:
        go: ["1.24", "1.25"]
        os: [linux, darwin]
        exclude:
          - go: "1.24"
            os: darwin
        include:
          - go: "1.25"
            os: linux
            race: true
    steps:
      - run: echo test
  deploy:
    needs: [build, test]
    steps:
      - run: echo deploy
`;
		const plan = parseWorkflowPlan(yml);
		expect(plan.name).toBe("Hotbed CI");
		expect(plan.jobOrder).toEqual(["lint", "build", "test", "deploy"]);
		expect(plan.jobs.get("lint")?.layer).toBe(0);
		expect(plan.jobs.get("build")?.layer).toBe(1);
		expect(plan.jobs.get("test")?.layer).toBe(2);
		expect(plan.jobs.get("deploy")?.layer).toBe(3);

		const testMatrix = plan.jobs.get("test")!.matrixCombos;
		expect(testMatrix).toHaveLength(3);
		expect(testMatrix.some((m) => m.go === "1.25" && m.os === "linux" && m.race === "true")).toBe(
			true,
		);

		const ds = computeDownstreamSet(plan, ["build"]);
		expect([...ds].sort()).toEqual(["build", "deploy", "test"]);

		const crit = computeCriticalPath([
			{ jobKey: "lint", needs: [], durationMs: 100 },
			{ jobKey: "build", needs: ["lint"], durationMs: 400 },
			{ jobKey: "test", needs: ["build"], durationMs: 900 },
			{ jobKey: "deploy", needs: ["build", "test"], durationMs: 200 },
		]);
		expect(crit.path).toEqual(["lint", "build", "test", "deploy"]);
		expect(crit.ms).toBe(1600);
	});

	it("rejects cyclic job dependencies", () => {
		const bad = `
name: Bad
jobs:
  a:
    needs: b
    steps:
      - run: echo a
  b:
    needs: a
    steps:
      - run: echo b
`;
		expect(() => parseWorkflowPlan(bad)).toThrow(/cyclic/);
	});

	it("parses cladefs-style triggers, cron schedules, block scalar comments, and matrix include expressions", () => {
		const yml = `
name: Nightly
on:
  push:
    branches: [main]
    tags:
      - 'cladefs-*'
  pull_request:
  schedule:
    - cron: '0 6 * * *'
  workflow_dispatch:
jobs:
  guest-build:
    runs-on: ubuntu-24.04
    steps:
      - name: Build
        run: |
          # shell comment inside block scalar should stay intact
          echo "hello"
  guest-suites:
    name: guest-suites (\${{ matrix.part }}/\${{ strategy.job-total }})
    needs: guest-build
    runs-on: \${{ matrix.runner }}
    strategy:
      matrix:
        include:
          - part: 1
            runner: ubuntu-24.04
          - part: 2
            runner: ubuntu-24.04-arm
    steps:
      - run: echo run
`;
		const plan = parseWorkflowPlan(yml);
		expect(plan.name).toBe("Nightly");
		expect(plan.triggers.pushBranches).toEqual(["main"]);
		expect(plan.triggers.pushTags).toEqual(["cladefs-*"]);
		expect(plan.triggers.pullRequest).toBe(true);
		expect(plan.triggers.crons).toEqual(["0 6 * * *"]);
		expect(plan.triggers.workflowDispatch).toBe(true);

		const suites = plan.jobs.get("guest-suites")!;
		expect(suites.matrixCombos).toHaveLength(2);
		expect(interpolateMatrixExpr(suites.name, suites.matrixCombos[0], 2)).toBe(
			"guest-suites (1/2)",
		);
		expect(interpolateMatrixExpr(suites.runsOn[0], suites.matrixCombos[1], 2)).toBe(
			"ubuntu-24.04-arm",
		);
	});
});

describe("ci-gc R2 archival and TTL expiration", () => {
	it("round-trips gzip compression cleanly", async () => {
		const raw = new TextEncoder().encode("hotbed-ci-output-".repeat(200));
		const gz = await gzipBytes(raw);
		expect(gz.byteLength).toBeLessThan(raw.byteLength);
		const restored = await gunzipBytes(gz);
		expect(new TextDecoder().decode(restored)).toBe(new TextDecoder().decode(raw));
	});

	it("sweeps expired _ci/ objects and leaves fresh CI objects and CladeFS cells untouched", async () => {
		const nowMs = Date.UTC(2026, 11, 5, 12, 0, 0);
		const dayMs = 86_400_000;
		const { bucket, map, deleted } = fakeR2Bucket([
			{
				key: "_ci/cluster-1/logs/ci-1/build-a1.log.gz",
				size: 4096,
				uploadedMs: nowMs - 2 * dayMs,
				customMetadata: { expiresAt: String(nowMs - 1000) },
			},
			{
				key: "_ci/cluster-1/outputs/ci-1/big.gz",
				size: 8192,
				uploadedMs: nowMs - 20 * dayMs,
			},
			{
				key: "_ci/cluster-1/logs/ci-2/fresh.log.gz",
				size: 2048,
				uploadedMs: nowMs - 1 * dayMs,
				customMetadata: { expiresAt: String(nowMs + 10 * dayMs) },
			},
			{
				key: "00000001/cell-keep",
				size: 9999,
				uploadedMs: nowMs - 90 * dayMs,
			},
		]);

		const res = await sweepCIObjects(bucket, { maxAgeDays: 14, nowMs });
		expect(res.deletedObjects).toBe(2);
		expect(res.deletedBytes).toBe(4096 + 8192);
		expect(deleted).toEqual([
			"_ci/cluster-1/logs/ci-1/build-a1.log.gz",
			"_ci/cluster-1/outputs/ci-1/big.gz",
		]);
		expect(map.has("_ci/cluster-1/logs/ci-2/fresh.log.gz")).toBe(true);
		expect(map.has("00000001/cell-keep")).toBe(true);
	});
});

describe("CI runs-on placement (#16076, #16079)", () => {
	function nodeCandidate(
		host: string,
		os: string,
		arch: string,
		runtimes: string[],
		capabilities: string[] = [],
	): Candidate {
		const resources = create(ResourcesSchema, {
			os,
			arch,
			cpus: 16,
			memoryBytes: 32n << 30n,
			runtimes,
			capabilities,
		});
		return {
			view: { online: true, hb: { resources }, node: { id: host } },
			host,
			mine: "",
			warm: true,
			broken: false,
			tunnelConnected: true,
			cpus: 16,
			cpuBusy: 0,
			queued: 0,
			parked: 0,
			ram: 32n << 30n,
			free: 32n << 30n,
			pressure: 0,
		} as unknown as Candidate;
	}

	it("maps macos-15 to darwin/arm64 host runtime and ubuntu-24.04 to vm with ubuntu-24.04 baseImage", () => {
		expect(placementFromRunsOn("macos-15")).toEqual({
			os: "darwin",
			arch: "arm64",
			runtime: "host",
			baseImage: "",
		});
		expect(placementFromRunsOn("macos-13")).toEqual({
			os: "darwin",
			arch: "amd64",
			runtime: "host",
			baseImage: "",
		});
		expect(placementFromRunsOn("ubuntu-24.04")).toEqual({
			os: "",
			arch: "amd64",
			runtime: "vm",
			baseImage: "ubuntu-24.04",
		});
		expect(placementFromRunsOn("ubuntu-24.04-arm")).toEqual({
			os: "",
			arch: "arm64",
			runtime: "vm",
			baseImage: "ubuntu-24.04",
		});
	});

	it("routes macos-15 only to darwin nodes advertising host runtime, never Linux Firecracker VMs", () => {
		const linuxArm = nodeCandidate("arm-linux", "linux", "arm64", ["vm"], ["base-image"]);
		const macOld = nodeCandidate("mac-old", "darwin", "arm64", ["vm"], ["base-image"]);
		const macHost = nodeCandidate(
			"ramons-macbook-pro",
			"darwin",
			"arm64",
			["vm", "host"],
			["base-image"],
		);

		const p = placementFromRunsOn("macos-15");
		const placement = create(PlacementSchema, {
			os: p.os,
			arch: p.arch,
			runtime: p.runtime,
		});
		expect(candidateUnfit(linuxArm, placement, [])).toContain("is linux, not darwin");
		expect(candidateUnfit(macOld, placement, [])).toContain("not host");
		expect(candidateUnfit(macHost, placement, [])).toBe("");

		const chosen = chooseCandidate([linuxArm, macOld, macHost], placement, [], false);
		expect(chosen.err).toBeUndefined();
		expect(chosen.chosen?.host).toBe("ramons-macbook-pro");
	});
});

describe("CI settlement output EOF barrier, SHA recording, and skipped jobs (#16077, #16078)", () => {
	function makeInMemoryR2() {
		const store = new Map<string, Uint8Array>();
		const bucket = {
			async put(key: string, body: ArrayBuffer | Uint8Array) {
				store.set(key, body instanceof Uint8Array ? body : new Uint8Array(body));
			},
			async get(key: string) {
				const data = store.get(key);
				if (!data) return null;
				return {
					async arrayBuffer() {
						return data.buffer.slice(data.byteOffset, data.byteOffset + data.byteLength);
					},
				};
			},
		} as unknown as R2Bucket;
		return { bucket, store };
	}

	function makeSettleHarness(opts: {
		command?: { state: CommandState; queuedAt?: bigint; startedAt?: bigint; reason: string };
		nowMs: number;
		run: CIRunRow;
		jobs: CIJobRow[];
		finishedByCmd: Map<
			string,
			{ state: CommandState; exitCode?: number; seconds: number; endedAt: bigint; reason: string }
		>;
		streamByCmd: Map<
			string,
			{
				chunks: Array<{ offset: number; nextOffset: number; receivedAt: number; data: Uint8Array }>;
				eof: boolean;
				hasOutput: boolean;
			}
		>;
		/** Workspaces already released as the settle runs, by who released them and why. */
		releasedWorkspaces?: Map<string, string>;
		retiredNodes?: Set<string>;
	}) {
		let now = opts.nowMs;
		const run = { ...opts.run };
		const jobs = new Map(opts.jobs.map((j) => [j.id, { ...j }]));
		const blobs: CIBlobRow[] = [];
		const releasedWS: string[] = [];
		const endedSessions: string[] = [];
		const { bucket, store } = makeInMemoryR2();

		const ctrl = {
			clusterId: "test-cluster",
			now: () => now,
			waitUntil: (p: Promise<unknown>) => {
				void p;
			},
			releaseWorkspace: async (wsId: string) => {
				releasedWS.push(wsId);
			},
			endSession: async (sessId: string) => {
				endedSessions.push(sessId);
			},
			commands: {
				// CommandDO's contract: the chunks holding bytes past afterOffset,
				// stopped once they hold maxBytes (and then not at EOF).
				readOutputChunks: async (cmdId: string, afterOffset = 0, maxBytes = 0) => {
					const s = opts.streamByCmd.get(cmdId);
					if (!s) return { chunks: [], eof: false, hasOutput: false };
					const chunks = [];
					let unread = 0;
					for (let i = 0; i < s.chunks.length; i++) {
						const c = s.chunks[i]!;
						if (c.nextOffset <= afterOffset) continue;
						chunks.push(c);
						unread +=
							c.offset < afterOffset && c.nextOffset - c.offset === c.data.byteLength
								? Math.max(0, c.data.byteLength - (afterOffset - c.offset))
								: c.data.byteLength;
						if (maxBytes > 0 && unread >= maxBytes) {
							const hasMore = i + 1 < s.chunks.length;
							return { ...s, chunks, eof: s.eof && !hasMore, hasMore };
						}
					}
					return { ...s, chunks, hasMore: false };
				},
				outputStatus: async (cmdId: string) => {
					const s = opts.streamByCmd.get(cmdId);
					return { eof: s?.eof ?? false, hasOutput: s?.hasOutput ?? false };
				},
				getOutputLines: async (cmdId: string, tail = 2000, maxBytes = 1 << 20) => {
					const s = opts.streamByCmd.get(cmdId);
					if (!s || !s.hasOutput) {
						return { lines: [], lineTimestamps: [], cut: false, eof: false, hasOutput: false };
					}
					const extracted = extractLogLines(s.chunks, tail, maxBytes, false);
					return {
						lines: extracted.lines,
						lineTimestamps: extracted.lineTimestamps,
						cut: extracted.cut,
						eof: s.eof,
						hasOutput: true,
					};
				},
			},
			store: {
				fleet: { isMember: (id: string) => !opts.retiredNodes?.has(id) },
				sessions: { touch: () => {} },
				daemonLogs: { log: () => {} },
				ci: {
					activeRuns: () => (run.status === "running" ? [run] : []),
					getRun: () => run,
					updateRun: (_id: string, patch: Partial<CIRunRow>) => {
						Object.assign(run, patch);
					},
					getJob: (id: string) => jobs.get(id)!,
					listJobs: (runId: string) => [...jobs.values()].filter((j) => j.runId === runId),
					updateJob: (id: string, patch: Partial<CIJobRow>) => {
						Object.assign(jobs.get(id)!, patch);
					},
					upsertBlob: (row: CIBlobRow) => {
						blobs.push(row);
					},
					listRunBlobs: () => blobs,
					runningJobs: () => [...jobs.values()].filter((j) => j.status === "running"),
					listRunJobCounts: () => new Map(),
					recentCompletedRunDurations: () => [],
					recentCompletedJobDurations: () => [],
				},
				commands: {
					finished: (cmdId: string) => opts.finishedByCmd.get(cmdId),
				},
				workspaces: {
					get: (wsId: string) => ({
						id: wsId,
						session: `sess-${wsId}`,
						released: opts.releasedWorkspaces?.has(wsId) ?? false,
						releasedReason: opts.releasedWorkspaces?.get(wsId) ?? "",
					}),
				},
			},
		} as unknown as ControllerContext;

		const stops: string[] = [];
		const stopReasons: string[] = [];
		const ws = {
			viewCommandById: () => opts.command ?? null,
			stopCommandInternal: async (req: { id: string; reason: string }) => {
				stops.push(req.id);
				stopReasons.push(req.reason);
			},
		} as unknown as WorkspaceHelpers;
		const { impl, runner } = createCIService(ctrl, ws, bucket);
		return {
			impl,
			runner,
			run,
			jobs,
			store,
			releasedWS,
			endedSessions,
			stops,
			stopReasons,
			setNow: (ms: number) => {
				now = ms;
			},
		};
	}

	function baseRun(overrides: Partial<CIRunRow> = {}): CIRunRow {
		return {
			id: "ci-test1",
			project: "cladefs",
			repo: "cladefs",
			workflowName: "CI",
			workflowFile: ".github/workflows/ci.yml",
			workflowYaml: "name: CI\njobs:\n  test:\n    steps:\n      - run: echo ok\n",
			ref: "refs/heads/main",
			sha: "",
			event: "workflow_dispatch",
			actor: "ramon",
			status: "running",
			conclusion: "",
			sessionId: "ci-test1",
			requestedSessionId: "",
			keepOnFail: 1,
			keepWorkspace: 0,
			extraEnvJson: "{}",
			inputsJson: "{}",
			webhookId: "",
			githubRepo: "",
			githubPrNumber: 0,
			githubDeliveryId: "",
			clean: 1,
			bundleObjectKey: "",
			source: "",
			treeSha: "",
			fresh: 0,
			startedAt: 1000,
			endedAt: 0,
			durationMs: 0,
			createdAt: 1000,
			...overrides,
		};
	}

	function baseJob(overrides: Partial<CIJobRow> = {}): CIJobRow {
		return {
			id: "ci-test1/test",
			runId: "ci-test1",
			jobKey: "test",
			name: "test",
			attempt: 1,
			layer: 0,
			status: "running",
			conclusion: "",
			runsOn: "ubuntu-24.04",
			needsJson: "[]",
			matrixJson: "{}",
			workspaceId: "ws-1",
			commandId: "cmd-1",
			nodeId: "node-1",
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
			specHash: "",
			sha: "",
			reusable: 0,
			reusedFromJobId: "",
			reusedFromRunId: "",
			mergeGroup: "",
			skipReason: "",
			skippedBy: "",
			skipId: "",
			startedAt: 1000,
			endedAt: 0,
			durationMs: 0,
			errorMsg: "",
			...overrides,
		};
	}

	it("waits for output EOF before archiving logs, parsing steps, and recording run.sha", async () => {
		const enc = new TextEncoder();
		const headChunk = enc.encode("[hotbed/ci] job ci-test1/test\n##[group]Step 1: checkout\n");
		const commitSha = "abcdef0123456789abcdef0123456789abcdef01";
		const envelopeB64 = btoa(
			JSON.stringify({
				run_id: "ci-test1",
				job_id: "ci-test1/test",
				attempt: 1,
				conclusion: "failure",
				sha: commitSha,
				steps: [
					{
						index: 0,
						name: "checkout",
						status: "completed",
						conclusion: "success",
						exit_code: 0,
						started_at: 1000,
						ended_at: 1100,
						duration_ms: 100,
					},
					{
						index: 1,
						name: "test",
						status: "completed",
						conclusion: "failure",
						exit_code: 1,
						started_at: 1100,
						ended_at: 2000,
						duration_ms: 900,
					},
				],
			}),
		);
		const tailChunk = enc.encode(
			`##[endgroup]\n##[group]Step 2: test\nboom\n##[endgroup]\n::hotbed-ci-result::${envelopeB64}\n`,
		);

		const finishedByCmd = new Map([
			[
				"cmd-1",
				{ state: CommandState.FAILED, exitCode: 1, seconds: 1, endedAt: 2000n, reason: "" },
			],
		]);
		const streamByCmd = new Map([
			[
				"cmd-1",
				{
					chunks: [
						{ offset: 0, nextOffset: headChunk.byteLength, receivedAt: 1050, data: headChunk },
					],
					eof: false,
					hasOutput: true,
				},
			],
		]);

		const h = makeSettleHarness({
			nowMs: 2100,
			run: baseRun(),
			jobs: [baseJob()],
			finishedByCmd,
			streamByCmd,
		});

		// Command finished 100ms ago, but outputPusher hasn't sent EOF yet:
		// settleCI MUST NOT archive the truncated prefix!
		await h.runner.settleCI();
		expect(h.jobs.get("ci-test1/test")!.status).toBe("running");
		expect(h.store.size).toBe(0);

		// Now final chunks + EOF land in CommandDO.
		streamByCmd.set("cmd-1", {
			chunks: [
				{ offset: 0, nextOffset: headChunk.byteLength, receivedAt: 1050, data: headChunk },
				{
					offset: headChunk.byteLength,
					nextOffset: headChunk.byteLength + tailChunk.byteLength,
					receivedAt: 2150,
					data: tailChunk,
				},
			],
			eof: true,
			hasOutput: true,
		});
		h.setNow(2200);
		await h.runner.settleCI();

		const job = h.jobs.get("ci-test1/test")!;
		expect(job.status).toBe("completed");
		expect(job.conclusion).toBe("failure");
		expect(h.run.sha).toBe(commitSha);
		const steps = JSON.parse(job.stepsJson) as Array<{ name: string; conclusion: string }>;
		expect(steps).toHaveLength(2);
		expect(steps[1]).toMatchObject({ name: "test", conclusion: "failure" });

		const rawGz = h.store.get(job.logObjectKey)!;
		const plain = new TextDecoder().decode(await gunzipBytes(rawGz));
		expect(plain).toContain("boom");
		expect(plain).not.toContain("::hotbed-ci-result::");
	});

	it("pages a live job log by byte offset without repeating or dropping bytes", async () => {
		const enc = (t: string) => new TextEncoder().encode(t);
		const h = makeSettleHarness({
			nowMs: 2100,
			run: baseRun(),
			jobs: [baseJob()],
			finishedByCmd: new Map(),
			streamByCmd: new Map([
				[
					"cmd-1",
					{
						chunks: [
							{ offset: 0, nextOffset: 10, receivedAt: 1, data: enc("0123456789") },
							// A dropped-bytes marker stands for 490 bytes.
							{ offset: 10, nextOffset: 500, receivedAt: 2, data: enc("[dropped]") },
							{ offset: 500, nextOffset: 510, receivedAt: 3, data: enc("abcdefghij") },
						],
						eof: true,
						hasOutput: true,
					},
				],
			]),
		});
		let text = "";
		let afterOffset = 0n;
		const pages: Array<{ at: bigint; eof: boolean }> = [];
		const pageSizes: number[] = [];
		for (let eof = false; !eof && pages.length < 20;) {
			const res = (await h.impl.getCILog(
				create(GetCILogRequestSchema, { runId: "ci-test1", afterOffset, maxBytes: 4 }),
				{} as never,
			)) as GetCILogResponse;
			text += res.text;
			pageSizes.push(new TextEncoder().encode(res.text).byteLength);
			afterOffset = res.nextOffset;
			eof = res.eof;
			pages.push({ at: res.nextOffset, eof });
		}
		// The marker, longer than a page, is cut to one.
		expect(text).toBe("0123456789[dro" + "abcdefghij");
		expect(pages.at(-1)).toEqual({ at: 510n, eof: true });
		expect(pages.slice(0, -1).every((p) => !p.eof)).toBe(true);
		expect(pageSizes.every((n) => n <= 4)).toBe(true);
	});

	it("returns the last N lines via --tail for both archived R2 and live logs", async () => {
		const enc = (t: string) => new TextEncoder().encode(t);
		const fullLog = ["line-1", "line-2", "line-3 €", "line-4 🚀", "line-5 final"].join("\n") + "\n";
		const fullBytes = enc(fullLog);
		const gz = await gzipBytes(fullBytes);

		// Archived R2 log with tail=2.
		const r2H = makeSettleHarness({
			nowMs: 2100,
			run: baseRun(),
			jobs: [
				baseJob({
					status: "completed",
					conclusion: "success",
					logObjectKey: "_ci/logs/tail.log.gz",
					logBytesRaw: fullBytes.byteLength,
				}),
			],
			finishedByCmd: new Map(),
			streamByCmd: new Map(),
		});
		r2H.store.set("_ci/logs/tail.log.gz", gz);
		const r2Tail = (await r2H.impl.getCILog(
			create(GetCILogRequestSchema, { runId: "ci-test1", tail: 2 }),
			{} as never,
		)) as GetCILogResponse;
		expect(r2Tail.source).toBe("r2");
		expect(r2Tail.text).toBe("line-4 🚀\nline-5 final\n");
		expect(r2Tail.eof).toBe(true);
		expect(r2Tail.totalBytes).toBe(BigInt(fullBytes.byteLength));
		expect(r2Tail.nextOffset).toBe(BigInt(fullBytes.byteLength));

		// Archived R2 log where maxBytes cuts inside a multi-byte UTF-8 character
		// at the front of the rolling window must never emit U+FFFD.
		const r2Capped = (await r2H.impl.getCILog(
			create(GetCILogRequestSchema, { runId: "ci-test1", tail: 10, maxBytes: 22 }),
			{} as never,
		)) as GetCILogResponse;
		expect(r2Capped.text).not.toContain("\uFFFD");
		expect(r2Capped.text).toContain("line-5 final\n");

		// Live CommandDO log with tail=2.
		const liveH = makeSettleHarness({
			nowMs: 2100,
			run: baseRun(),
			jobs: [baseJob()],
			finishedByCmd: new Map(),
			streamByCmd: new Map([
				[
					"cmd-1",
					{
						chunks: [
							{ offset: 0, nextOffset: fullBytes.byteLength, receivedAt: 1, data: fullBytes },
						],
						eof: false,
						hasOutput: true,
					},
				],
			]),
		});
		const liveTail = (await liveH.impl.getCILog(
			create(GetCILogRequestSchema, { runId: "ci-test1", tail: 2 }),
			{} as never,
		)) as GetCILogResponse;
		expect(liveTail.source).toBe("live");
		expect(liveTail.text).toBe("line-4 🚀\nline-5 final\n");
		expect(liveTail.eof).toBe(false);

		// Invalid combinations: negative tail, or tail combined with afterOffset > 0.
		await expect(
			r2H.impl.getCILog(
				create(GetCILogRequestSchema, { runId: "ci-test1", tail: -1 }),
				{} as never,
			),
		).rejects.toThrow(/non-negative/);
		await expect(
			r2H.impl.getCILog(
				create(GetCILogRequestSchema, { runId: "ci-test1", tail: 5, afterOffset: 10n }),
				{} as never,
			),
		).rejects.toThrow(/cannot combine/);
	});

	it("pages UTF-8 live and archived R2 logs without corrupting multi-byte characters (#16599)", async () => {
		const enc = (t: string) => new TextEncoder().encode(t);
		const sample = "A€B🚀éZ";
		const bytes = enc(sample);

		// 1. Exact #16599 scenario and small page sizes on both live and archived R2 logs.
		const gz = await gzipBytes(bytes);
		for (const mode of ["live", "r2"] as const) {
			for (const maxBytes of [1, 2, 3, 4, 5]) {
				const job =
					mode === "r2"
						? baseJob({
								status: "completed",
								conclusion: "success",
								logObjectKey: "_ci/logs/utf8.log.gz",
							})
						: baseJob();
				const h = makeSettleHarness({
					nowMs: 2100,
					run: baseRun(),
					jobs: [job],
					finishedByCmd: new Map(),
					streamByCmd:
						mode === "live"
							? new Map([
									[
										"cmd-1",
										{
											// Split the 3-byte € across two chunks to test cross-chunk boundaries too.
											chunks: [
												{ offset: 0, nextOffset: 2, receivedAt: 1, data: bytes.subarray(0, 2) },
												{
													offset: 2,
													nextOffset: bytes.byteLength,
													receivedAt: 2,
													data: bytes.subarray(2),
												},
											],
											eof: true,
											hasOutput: true,
										},
									],
								])
							: new Map(),
				});
				if (mode === "r2") {
					h.store.set("_ci/logs/utf8.log.gz", gz);
				}

				let text = "";
				let afterOffset = 0n;
				let eof = false;
				let pages = 0;
				while (!eof && pages < 20) {
					const res = (await h.impl.getCILog(
						create(GetCILogRequestSchema, { runId: "ci-test1", afterOffset, maxBytes }),
						{} as never,
					)) as GetCILogResponse;
					expect(res.source).toBe(mode);
					expect(res.text).not.toContain("\ufffd");
					expect(res.nextOffset).toBeGreaterThan(afterOffset);
					text += res.text;
					afterOffset = res.nextOffset;
					eof = res.eof;
					pages++;
				}
				expect(eof).toBe(true);
				expect(afterOffset).toBe(BigInt(bytes.byteLength));
				expect(text).toBe(sample);
			}
		}

		// 2. Live streaming where a multi-byte character arrives split across polls.
		const streamState = {
			chunks: [{ offset: 0, nextOffset: 2, receivedAt: 1, data: bytes.subarray(0, 2) }],
			eof: false,
			hasOutput: true,
		};
		const liveH = makeSettleHarness({
			nowMs: 2100,
			run: baseRun(),
			jobs: [baseJob()],
			finishedByCmd: new Map(),
			streamByCmd: new Map([["cmd-1", streamState]]),
		});
		const p1 = (await liveH.impl.getCILog(
			create(GetCILogRequestSchema, { runId: "ci-test1", afterOffset: 0n, maxBytes: 64 }),
			{} as never,
		)) as GetCILogResponse;
		expect(p1.text).toBe("A");
		expect(p1.nextOffset).toBe(1n);
		expect(p1.eof).toBe(false);

		// Polling again before continuation bytes arrive holds cleanly without U+FFFD.
		const pWait = (await liveH.impl.getCILog(
			create(GetCILogRequestSchema, {
				runId: "ci-test1",
				afterOffset: p1.nextOffset,
				maxBytes: 64,
			}),
			{} as never,
		)) as GetCILogResponse;
		expect(pWait.text).toBe("");
		expect(pWait.nextOffset).toBe(1n);
		expect(pWait.eof).toBe(false);

		// Remaining bytes arrive and the stream reaches EOF.
		streamState.chunks.push({
			offset: 2,
			nextOffset: bytes.byteLength,
			receivedAt: 2,
			data: bytes.subarray(2),
		});
		streamState.eof = true;
		const p2 = (await liveH.impl.getCILog(
			create(GetCILogRequestSchema, {
				runId: "ci-test1",
				afterOffset: pWait.nextOffset,
				maxBytes: 64,
			}),
			{} as never,
		)) as GetCILogResponse;
		expect(p2.text).toBe("€B🚀éZ");
		expect(p2.nextOffset).toBe(BigInt(bytes.byteLength));
		expect(p2.eof).toBe(true);
		expect(p1.text + pWait.text + p2.text).toBe(sample);
	});

	it("keeps live cursor coordinates valid after settlement publishes the shorter R2 archive (#16597)", async () => {
		const enc = (t: string) => new TextEncoder().encode(t);
		const envelopeB64 = btoa(
			JSON.stringify({
				run_id: "ci-test1",
				job_id: "ci-test1/test",
				attempt: 1,
				conclusion: "success",
				sha: "1111111111111111111111111111111111111111",
			}),
		);
		const resultLine = `::hotbed-ci-result::${envelopeB64}\n`;
		const chunks = [
			{ offset: 0, nextOffset: 10, receivedAt: 1, data: enc("0123456789") },
			// Dropped-bytes marker advances live cursor to offset 500 while displaying 9 bytes.
			{ offset: 10, nextOffset: 500, receivedAt: 2, data: enc("[dropped]") },
			{ offset: 500, nextOffset: 510, receivedAt: 3, data: enc("abcdefghi\n") },
			{
				offset: 510,
				nextOffset: 510 + resultLine.length,
				receivedAt: 4,
				data: enc(resultLine),
			},
		];
		const h = makeSettleHarness({
			nowMs: 2100,
			run: baseRun(),
			jobs: [baseJob()],
			finishedByCmd: new Map([
				[
					"cmd-1",
					{ state: CommandState.SUCCEEDED, exitCode: 0, seconds: 1, endedAt: 2100n, reason: "" },
				],
			]),
			streamByCmd: new Map([["cmd-1", { chunks, eof: true, hasOutput: true }]]),
		});

		// 1. Live page reads through the compaction marker -> cursor at offset 500.
		const p1 = (await h.impl.getCILog(
			create(GetCILogRequestSchema, { runId: "ci-test1", afterOffset: 0n, maxBytes: 19 }),
			{} as never,
		)) as GetCILogResponse;
		expect(p1.source).toBe("live");
		expect(p1.text).toBe("0123456789[dropped]");
		expect(p1.nextOffset).toBe(500n);
		expect(p1.eof).toBe(false);

		// 2. Settlement publishes the compact 29-byte R2 archive (result line stripped).
		await h.runner.settleCI();
		const settledJob = h.jobs.get("ci-test1/test")!;
		expect(settledJob.logObjectKey).toBeTruthy();
		expect(settledJob.logBytesRaw).toBe(29);

		// 3. Pinned "live" follow-up page continues in CommandDO coordinates and returns the unread tail.
		const p2Pinned = (await h.impl.getCILog(
			create(GetCILogRequestSchema, {
				runId: "ci-test1",
				afterOffset: p1.nextOffset,
				maxBytes: 10,
				source: p1.source,
			}),
			{} as never,
		)) as GetCILogResponse;
		expect(p2Pinned.source).toBe("live");
		expect(p2Pinned.text).toBe("abcdefghi\n");
		expect(p2Pinned.nextOffset).toBe(510n);
		expect(p2Pinned.eof).toBe(false);

		// 4. Even an unpinned legacy caller crossing settlement with cursor 500 > archive 29 bytes
		// receives the unread tail instead of silent empty EOF.
		const p2Auto = (await h.impl.getCILog(
			create(GetCILogRequestSchema, {
				runId: "ci-test1",
				afterOffset: p1.nextOffset,
				maxBytes: 10,
			}),
			{} as never,
		)) as GetCILogResponse;
		expect(p2Auto.source).toBe("live");
		expect(p2Auto.text).toBe("abcdefghi\n");
		expect(p2Auto.nextOffset).toBe(510n);

		// 5. Pinned "r2" reads the clean archived log from offset 0.
		const r2Full = (await h.impl.getCILog(
			create(GetCILogRequestSchema, {
				runId: "ci-test1",
				afterOffset: 0n,
				maxBytes: 64,
				source: "r2",
			}),
			{} as never,
		)) as GetCILogResponse;
		expect(r2Full.source).toBe("r2");
		expect(r2Full.text).toBe("0123456789[dropped]abcdefghi\n");
		expect(r2Full.eof).toBe(true);

		// 6. Pinned source errors fail clearly instead of silently switching coordinate spaces.
		await expect(
			h.impl.getCILog(
				create(GetCILogRequestSchema, { runId: "ci-test1", source: "bogus" }),
				{} as never,
			),
		).rejects.toThrow(/invalid CI log source/);

		// Remove live CommandDO output to simulate 30-day retention expiry: pinned live cursor > 0 fails clearly.
		const expiredH = makeSettleHarness({
			nowMs: 2100,
			run: baseRun(),
			jobs: [
				baseJob({
					status: "completed",
					conclusion: "success",
					logObjectKey: settledJob.logObjectKey,
				}),
			],
			finishedByCmd: new Map(),
			streamByCmd: new Map(),
		});
		expiredH.store.set(settledJob.logObjectKey, h.store.get(settledJob.logObjectKey)!);
		await expect(
			expiredH.impl.getCILog(
				create(GetCILogRequestSchema, { runId: "ci-test1", afterOffset: 500n, source: "live" }),
				{} as never,
			),
		).rejects.toThrow(/live log stream.*no longer available/);

		// Pinned r2 on an unarchived job fails clearly instead of falling back to live.
		const unarchivedH = makeSettleHarness({
			nowMs: 2100,
			run: baseRun(),
			jobs: [baseJob()],
			finishedByCmd: new Map(),
			streamByCmd: new Map([["cmd-1", { chunks, eof: true, hasOutput: true }]]),
		});
		await expect(
			unarchivedH.impl.getCILog(
				create(GetCILogRequestSchema, { runId: "ci-test1", afterOffset: 0n, source: "r2" }),
				{} as never,
			),
		).rejects.toThrow(/archived R2 log.*not available/);
	});

	it("resolves CI logs and outputs by combined run/job ID, short suffix, or display name and suggests available jobs on miss", async () => {
		const enc = new TextEncoder();
		const jobs = [
			baseJob({
				id: "ci-test1/test-0",
				jobKey: "test",
				name: "test (unit)",
				commandId: "cmd-0",
				outputsJson: JSON.stringify({ suite: "unit" }),
			}),
			baseJob({
				id: "ci-test1/test-1",
				jobKey: "test",
				name: "test (scripts)",
				commandId: "cmd-1",
				outputsJson: JSON.stringify({ suite: "scripts" }),
			}),
		];
		const unitBytes = enc.encode("unit log\n");
		const scriptsBytes = enc.encode("scripts log\n");
		const h = makeSettleHarness({
			nowMs: 2100,
			run: baseRun(),
			jobs,
			finishedByCmd: new Map(),
			streamByCmd: new Map([
				[
					"cmd-0",
					{
						chunks: [
							{ offset: 0, nextOffset: unitBytes.byteLength, receivedAt: 0, data: unitBytes },
						],
						eof: true,
						hasOutput: true,
					},
				],
				[
					"cmd-1",
					{
						chunks: [
							{ offset: 0, nextOffset: scriptsBytes.byteLength, receivedAt: 0, data: scriptsBytes },
						],
						eof: true,
						hasOutput: true,
					},
				],
			]),
		});

		// Combined "runId/suffix" passed as runId with empty jobId.
		const byCombined = await h.impl.getCILog(
			create(GetCILogRequestSchema, { runId: "ci-test1/test-1" }),
			{} as never,
		);
		expect(byCombined.jobId).toBe("ci-test1/test-1");
		expect(byCombined.text).toBe("scripts log\n");

		// Short suffix "test-1" passed as jobId.
		const byShort = await h.impl.getCILog(
			create(GetCILogRequestSchema, { runId: "ci-test1", jobId: "test-1" }),
			{} as never,
		);
		expect(byShort.jobId).toBe("ci-test1/test-1");

		// Display name "test (scripts)" passed as jobId.
		const byDisplayName = await h.impl.getCILog(
			create(GetCILogRequestSchema, { runId: "ci-test1", jobId: "test (scripts)" }),
			{} as never,
		);
		expect(byDisplayName.jobId).toBe("ci-test1/test-1");

		// getCIOutput resolves short suffix & display name too.
		const outByName = await h.impl.getCIOutput(
			create(GetCIOutputRequestSchema, { runId: "ci-test1", jobId: "test (scripts)" }),
			{} as never,
		);
		expect(outByName.jobId).toBe("ci-test1/test-1");
		expect(outByName.outputs).toEqual({ suite: "scripts" });

		// Missing job returns a helpful suggestion listing available jobs.
		let missErr: unknown;
		try {
			await h.impl.getCILog(
				create(GetCILogRequestSchema, { runId: "ci-test1", jobId: "test-99" }),
				{} as never,
			);
		} catch (err) {
			missErr = err;
		}
		expect(missErr).toBeDefined();
		expect(String(missErr)).toContain('CI job "test-99" not found in run "ci-test1"');
		expect((missErr as { suggestion?: string }).suggestion).toContain("test-0 (test (unit))");
		expect((missErr as { suggestion?: string }).suggestion).toContain("test-1 (test (scripts))");
	});

	it("settles skipped jobs as skipped (not failure) and releases their workspaces even with keepOnFail", async () => {
		const enc = new TextEncoder();
		const envelopeB64 = btoa(
			JSON.stringify({
				run_id: "ci-hunt",
				job_id: "ci-hunt/soak",
				attempt: 1,
				conclusion: "skipped",
				sha: "1111111111111111111111111111111111111111",
			}),
		);
		const fullChunk = enc.encode(
			`[hotbed/ci] job skipped by if condition\n::hotbed-ci-result::${envelopeB64}\n`,
		);
		const finishedByCmd = new Map([
			[
				"cmd-skip",
				{ state: CommandState.SUCCEEDED, exitCode: 0, seconds: 0.2, endedAt: 1200n, reason: "" },
			],
		]);
		const streamByCmd = new Map([
			[
				"cmd-skip",
				{
					chunks: [
						{ offset: 0, nextOffset: fullChunk.byteLength, receivedAt: 1200, data: fullChunk },
					],
					eof: true,
					hasOutput: true,
				},
			],
		]);

		const h = makeSettleHarness({
			nowMs: 1250,
			run: baseRun({ id: "ci-hunt", keepOnFail: 1 }),
			jobs: [
				baseJob({
					id: "ci-hunt/soak",
					runId: "ci-hunt",
					jobKey: "soak",
					commandId: "cmd-skip",
					workspaceId: "ws-skip",
				}),
			],
			finishedByCmd,
			streamByCmd,
		});

		await h.runner.settleCI();
		expect(h.jobs.get("ci-hunt/soak")!.conclusion).toBe("skipped");
		expect(h.run.status).toBe("completed");
		expect(h.run.conclusion).toBe("success");
		expect(h.run.sha).toBe("1111111111111111111111111111111111111111");
		expect(h.releasedWS).toEqual(["ws-skip"]);
	});

	it("keeps quiet CI jobs until the workflow timeout and controller grace expire (#17956)", async () => {
		const job = baseJob({ startedAt: 1000 });
		const deadline = job.startedAt + (10 + 1) * 60_000;
		const h = makeSettleHarness({
			nowMs: deadline - 1,
			run: baseRun({
				workflowYaml: "jobs:\n  test:\n    timeout-minutes: 10\n    steps:\n      - run: echo ok\n",
			}),
			jobs: [job],
			finishedByCmd: new Map(),
			streamByCmd: new Map(),
		});
		await h.runner.settleCI();
		expect(h.stops).toEqual([]);
		h.setNow(deadline);
		await h.runner.settleCI();
		expect(h.stops).toEqual([job.commandId]);
	});

	it("gives a queued job its full execution budget and diagnoses a stuck queue (#18579)", async () => {
		const job = baseJob({ startedAt: 1000 });
		const minute = 60_000;
		const command = {
			state: CommandState.QUEUED,
			queuedAt: BigInt(job.startedAt + 2 * minute),
			reason: "waiting for host memory",
		};
		const opts = {
			command,
			nowMs: job.startedAt + 6 * minute,
			run: baseRun({
				workflowYaml: "jobs:\n  test:\n    timeout-minutes: 5\n    steps:\n      - run: echo ok\n",
			}),
			jobs: [job],
			finishedByCmd: new Map(),
			streamByCmd: new Map(),
		};
		const stuck = makeSettleHarness(opts);
		await stuck.runner.settleCI();
		expect(stuck.stops).toEqual([]);
		// Workspace preparation precedes worker enqueue. Even a five-minute
		// job gets the full CI capacity wait plus reporting grace (#18604).
		stuck.setNow(Number(command.queuedAt) + 61 * minute - 1);
		await stuck.runner.settleCI();
		expect(stuck.stops).toEqual([]);
		stuck.setNow(Number(command.queuedAt) + 61 * minute);
		await stuck.runner.settleCI();
		expect(stuck.stopReasons).toEqual([expect.stringContaining("waiting for host memory")]);

		// The worker excludes setup waits. A longer job must retain its
		// original controller backstop even after an hour in the queue.
		const long = makeSettleHarness({ ...opts, run: baseRun(), nowMs: job.startedAt + 63 * minute });
		await long.runner.settleCI();
		expect(long.stops).toEqual([]);
		long.setNow(job.startedAt + 361 * minute);
		await long.runner.settleCI();
		expect(long.stops).toEqual([job.commandId]);

		const startedAt = opts.nowMs - 1000;
		const running = makeSettleHarness({
			...opts,
			command: { state: CommandState.RUNNING, reason: "", startedAt: BigInt(startedAt) },
		});
		running.setNow(startedAt + 6 * minute - 1);
		await running.runner.settleCI();
		expect(running.stops).toEqual([]);
		running.setNow(startedAt + 6 * minute);
		await running.runner.settleCI();
		expect(running.stops).toEqual([job.commandId]);
	});

	it("settles a lost command only after retirement, preserving partial output without EOF (#17786)", async () => {
		const retiredNodes = new Set<string>();
		const data = new TextEncoder().encode("building\n");
		const h = makeSettleHarness({
			nowMs: 1300,
			run: baseRun({ keepOnFail: 0 }),
			jobs: [baseJob()],
			finishedByCmd: new Map(),
			retiredNodes,
			streamByCmd: new Map([
				[
					"cmd-1",
					{
						chunks: [{ offset: 0, nextOffset: data.length, receivedAt: 1100, data }],
						eof: false,
						hasOutput: true,
					},
				],
			]),
		});
		await h.runner.settleCI();
		expect(h.jobs.get("ci-test1/test")!.status).toBe("running");
		retiredNodes.add("node-1");
		await h.runner.settleCI();
		const job = h.jobs.get("ci-test1/test")!;
		expect(job.status).toBe("completed");
		expect(job.conclusion).toBe("failure");
		expect(job.errorMsg).toContain("node-1 was retired");
		expect(h.store.has(job.logObjectKey)).toBe(true);
		expect(h.run.status).toBe("completed");
	});

	it("keeps the log of a job whose workspace was released while it ran and names the release as an infrastructure error", async () => {
		const out = new TextEncoder().encode("[hotbed/ci] job ci-test1/test\nstep 1 running\n");
		const h = makeSettleHarness({
			nowMs: 1300,
			run: baseRun({ keepOnFail: 0 }),
			jobs: [baseJob()],
			finishedByCmd: new Map([
				[
					"cmd-1",
					{
						state: CommandState.CANCELLED,
						seconds: 0.2,
						endedAt: 1200n,
						reason: "lost: its worker no longer has it",
					},
				],
			]),
			streamByCmd: new Map([
				[
					"cmd-1",
					{
						chunks: [{ offset: 0, nextOffset: out.byteLength, receivedAt: 1100, data: out }],
						eof: true,
						hasOutput: true,
					},
				],
			]),
			releasedWorkspaces: new Map([["ws-1", "its node n1 no longer has it (checkpoint)"]]),
		});

		await h.runner.settleCI();
		const job = h.jobs.get("ci-test1/test")!;
		expect(job.status).toBe("completed");
		expect(job.conclusion).not.toBe("success");
		expect(job.errorMsg).toBe(
			"infrastructure error, not the job's: workspace ws-1 was released: its node n1 no longer has it (checkpoint) while the job ran",
		);
		// What it logged before its workspace went is archived.
		expect(job.logObjectKey).not.toBe("");
		expect(h.store.has(job.logObjectKey)).toBe(true);
	});

	it("classifies transient pre-start workspace infra failures without matching setup-step errors", () => {
		expect(
			isPreStartWorkspaceInfraFailure(
				"its workspace failed: could not start Firecracker VM: dial unix /run/machined/machined.sock: connect: no such file or directory",
			),
		).toBe(true);
		expect(
			isPreStartWorkspaceInfraFailure(
				"its workspace failed: workspace w1 failed to boot 3 times in a row (hotbed-guestd timed out)",
			),
		).toBe(true);
		expect(
			isPreStartWorkspaceInfraFailure(
				"its workspace failed: workspace w1's cladefs cell is wedged EBUSY; rerun to get a fresh workspace",
			),
		).toBe(true);
		expect(
			isPreStartWorkspaceInfraFailure(
				"its workspace failed: this node lost the cladefs cell of workspace w1, so nothing can run in it again",
			),
		).toBe(true);
		expect(
			isPreStartWorkspaceInfraFailure(
				"its workspace failed: base foo-vm-abc failed at step 20-deps: exit status 1",
			),
		).toBe(false);
		expect(isPreStartWorkspaceInfraFailure("exit status 1")).toBe(false);
	});

	it("relaunches a job whose workspace failed to boot before execution, then fails cleanly after MAX_LOST_WORKSPACE_LAUNCHES", async () => {
		const vmBootErr =
			"its workspace failed: could not start Firecracker VM: dial unix /run/machined/machined.sock: connect: no such file or directory";
		const finishedByCmd = new Map([
			[
				"cmd-1",
				{
					state: CommandState.FAILED,
					seconds: 0,
					endedAt: 1200n,
					reason: vmBootErr,
				},
			],
		]);
		const h = makeSettleHarness({
			nowMs: 1300,
			run: baseRun({ keepOnFail: 1 }),
			jobs: [baseJob()],
			finishedByCmd,
			streamByCmd: new Map([["cmd-1", { chunks: [], eof: false, hasOutput: false }]]),
		});

		for (let i = 1; i < MAX_LOST_WORKSPACE_LAUNCHES; i++) {
			await h.runner.settleCI();
			const job = h.jobs.get("ci-test1/test")!;
			expect(job.status).toBe("queued");
			expect(job.workspaceId).toBe("");
			expect(job.commandId).toBe("");
			expect(job.errorMsg).toContain(
				`launching again (${i} of ${MAX_LOST_WORKSPACE_LAUNCHES - 1} relaunches)`,
			);
			expect(h.run.status).toBe("running");

			// Simulate the next launch failing the same way before starting.
			const nextCmd = `cmd-${i + 1}`;
			finishedByCmd.set(nextCmd, {
				state: CommandState.FAILED,
				seconds: 0,
				endedAt: BigInt(1200 + i * 20_000),
				reason: vmBootErr,
			});
			h.jobs.set("ci-test1/test", {
				...job,
				status: "running",
				workspaceId: `ws-${i + 1}`,
				commandId: nextCmd,
				nodeId: "node-1",
				startedAt: 1000 + i * 20_000,
			});
		}

		// Final attempt exhausts MAX_LOST_WORKSPACE_LAUNCHES and settles as an infra failure.
		await h.runner.settleCI();
		const finalJob = h.jobs.get("ci-test1/test")!;
		expect(finalJob.status).toBe("completed");
		expect(finalJob.conclusion).toBe("failure");
		expect(finalJob.errorMsg).toBe(
			`infrastructure error, not the job's: ${vmBootErr} (each of its ${MAX_LOST_WORKSPACE_LAUNCHES} launches failed before the job started)`,
		);
		expect(h.run.status).toBe("completed");
	});

	it("does not relaunch a job that fails before starting due to a broken setup step", async () => {
		const setupErr = "its workspace failed: base foo-vm-abc failed at step 20-deps: exit status 1";
		const h = makeSettleHarness({
			nowMs: 1300,
			run: baseRun({ keepOnFail: 0 }),
			jobs: [baseJob()],
			finishedByCmd: new Map([
				[
					"cmd-1",
					{
						state: CommandState.FAILED,
						seconds: 0,
						endedAt: 1200n,
						reason: setupErr,
					},
				],
			]),
			streamByCmd: new Map([["cmd-1", { chunks: [], eof: false, hasOutput: false }]]),
		});

		await h.runner.settleCI();
		const job = h.jobs.get("ci-test1/test")!;
		expect(job.status).toBe("completed");
		expect(job.conclusion).toBe("failure");
		expect(job.errorMsg).toBe(setupErr);
	});
});

describe("CI live timing & DAG-aware ETA estimation", () => {
	it("prefers successful runs for median duration and falls back to failed runs when none succeeded", () => {
		expect(
			medianDurationMs([
				{ conclusion: "failure", durationMs: 5_000 },
				{ conclusion: "success", durationMs: 600_000 },
				{ conclusion: "success", durationMs: 720_000 },
				{ conclusion: "success", durationMs: 900_000 },
			]),
		).toBe(720_000);
		expect(
			medianDurationMs([
				{ conclusion: "failure", durationMs: 100_000 },
				{ conclusion: "failure", durationMs: 200_000 },
			]),
		).toBe(150_000);
		expect(medianDurationMs([])).toBe(0);
	});

	it("estimates remaining wall clock across running jobs, downstream DAG layers, and concurrency cap", () => {
		const nowMs = 1_000_000;
		const est = estimateRunTiming({
			runStatus: "running",
			runStartedAt: nowMs - 120_000,
			nowMs,
			jobs: [
				{
					id: "r1/build",
					jobKey: "build",
					name: "build",
					layer: 0,
					status: "completed",
					needs: [],
					startedAt: nowMs - 120_000,
					durationMs: 60_000,
				},
				{
					id: "r1/test-0",
					jobKey: "test",
					name: "test (sim)",
					layer: 1,
					status: "running",
					needs: ["build"],
					startedAt: nowMs - 60_000,
					durationMs: 0,
				},
				{
					id: "r1/test-1",
					jobKey: "test",
					name: "test (go)",
					layer: 1,
					status: "running",
					needs: ["build"],
					startedAt: nowMs - 60_000,
					durationMs: 0,
				},
				{
					id: "r1/deploy",
					jobKey: "deploy",
					name: "deploy",
					layer: 2,
					status: "queued",
					needs: ["test"],
					startedAt: 0,
					durationMs: 0,
				},
			],
			jobSamples: [
				{ jobKey: "test", name: "test (sim)", conclusion: "success", durationMs: 180_000 },
				{ jobKey: "test", name: "test (go)", conclusion: "success", durationMs: 90_000 },
				{ jobKey: "deploy", name: "deploy", conclusion: "success", durationMs: 45_000 },
			],
			workflowMedianMs: 300_000,
			maxConcurrency: 4,
		});

		expect(est.jobEstimatedMs.get("r1/test-0")).toBe(180_000);
		expect(est.jobEstimatedMs.get("r1/test-1")).toBe(90_000);
		expect(est.jobEstimatedMs.get("r1/deploy")).toBe(45_000);
		// test (sim) has 120s left + deploy needs test (45s) => 165s remaining.
		expect(est.estimatedRemainingMs).toBe(165_000);
		expect(est.estimatedTotalMs).toBe(285_000);
		expect(est.estimatedEndAt).toBe(nowMs + 165_000);
	});

	it("accounts for concurrency cap when many queued jobs exceed single-path critical time", () => {
		const nowMs = 2_000_000;
		const est = estimateRunTiming({
			runStatus: "running",
			runStartedAt: nowMs - 10_000,
			nowMs,
			jobs: Array.from({ length: 8 }, (_, i) => ({
				id: `r2/test-${i}`,
				jobKey: "test",
				name: `test (${i})`,
				layer: 0,
				status: "queued",
				needs: [],
				startedAt: 0,
				durationMs: 0,
			})),
			jobSamples: [{ jobKey: "test", name: "test (0)", conclusion: "success", durationMs: 60_000 }],
			workflowMedianMs: 0,
			maxConcurrency: 4,
		});
		// 8 queued jobs * 60s / 4 concurrent slots = 120s remaining (vs 60s single-job path).
		expect(est.estimatedRemainingMs).toBe(120_000);
		expect(est.estimatedEndAt).toBe(nowMs + 120_000);
	});
});

describe("CI job timeout-minutes parsing (#16150)", () => {
	it("parses explicit timeout-minutes and defaults omitted values to 360", () => {
		const plan = parseWorkflowPlan(`
name: Timeouts
on: push
jobs:
  long-test:
    runs-on: ubuntu-24.04
    timeout-minutes: 90
    steps:
      - run: echo hi
  default-test:
    runs-on: ubuntu-24.04
    steps:
      - run: echo hi
`);
		expect(plan.jobs.get("long-test")?.timeoutMinutes).toBe(90);
		expect(plan.jobs.get("default-test")?.timeoutMinutes).toBe(360);
	});
});

function mkRun(id: string, createdAt: number): CIRunRow {
	return {
		id,
		project: "cladefs",
		repo: "cladefs",
		workflowName: id,
		workflowFile: ".github/workflows/ci.yml",
		workflowYaml: "name: CI\njobs:\n  test:\n    steps:\n      - run: echo ok\n",
		ref: "refs/heads/main",
		sha: "",
		event: "workflow_dispatch",
		actor: "ramon",
		status: "running",
		conclusion: "",
		sessionId: id,
		requestedSessionId: "",
		keepOnFail: 1,
		keepWorkspace: 0,
		extraEnvJson: "{}",
		inputsJson: "{}",
		webhookId: "",
		githubRepo: "",
		githubPrNumber: 0,
		githubDeliveryId: "",
		clean: 1,
		bundleObjectKey: "",
		source: "",
		treeSha: "",
		fresh: 0,
		startedAt: createdAt,
		endedAt: 0,
		durationMs: 0,
		createdAt,
	};
}

function mkJob(runId: string, key: string, status: "queued" | "running", idx: number): CIJobRow {
	return {
		id: `${runId}/${key}`,
		runId,
		jobKey: key,
		name: key,
		attempt: 1,
		layer: 0,
		status,
		conclusion: "",
		runsOn: "ubuntu-24.04",
		needsJson: "[]",
		matrixJson: "{}",
		workspaceId: status === "running" ? `ws-${runId}-${idx}` : "",
		commandId: status === "running" ? `cmd-${runId}-${idx}` : "",
		nodeId: status === "running" ? "node-1" : "",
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
		specHash: "",
		sha: "",
		reusable: 0,
		reusedFromJobId: "",
		reusedFromRunId: "",
		mergeGroup: "",
		skipReason: "",
		skippedBy: "",
		skipId: "",
		startedAt: status === "running" ? 1000 : 0,
		endedAt: 0,
		durationMs: 0,
		errorMsg: "",
	};
}

describe("CI multi-run fairness & global concurrency", () => {
	function makeTickHarness(runs: CIRunRow[], jobs: CIJobRow[]) {
		const runMap = new Map(runs.map((r) => [r.id, { ...r }]));
		const jobMap = new Map(jobs.map((j) => [j.id, { ...j }]));
		const launched: string[] = [];
		const pending: Array<Promise<unknown>> = [];
		const now = 10_000;

		const ctrl = {
			now: () => now,
			waitUntil: (p: Promise<unknown>) => {
				pending.push(p);
			},
			releaseWorkspace: async () => {},
			endSession: async () => {},
			commands: {
				readOutputChunks: async () => ({ chunks: [], eof: true, hasOutput: false }),
			},
			store: {
				ci: {
					dueWorkflows: () => [],
					activeRuns: () => [...runMap.values()].filter((r) => r.status === "running"),
					getRun: (id: string) => runMap.get(id)!,
					updateRun: (id: string, patch: Partial<CIRunRow>) => {
						Object.assign(runMap.get(id)!, patch);
					},
					listJobs: (runId: string) => [...jobMap.values()].filter((j) => j.runId === runId),
					updateJob: (id: string, patch: Partial<CIJobRow>) => {
						Object.assign(jobMap.get(id)!, patch);
					},
					runningJobs: () => [...jobMap.values()].filter((j) => j.status === "running"),
					listRunBlobs: () => [],
					listRunJobCounts: () => new Map(),
					recentCompletedRunDurations: () => [],
					recentCompletedJobDurations: () => [],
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
				secrets: {
					valuesForProject: () => ({}),
				},
				daemonLogs: {
					log: () => {},
				},
			},
		} as unknown as ControllerContext;

		const ws = {
			createWhenFree: async (req: { sessionId: string }) => {
				launched.push(req.sessionId);
				return { id: `ws-${launched.length}`, nodeId: "node-1" };
			},
			runCommandInternal: async () => ({ id: `cmd-${launched.length}` }),
		} as unknown as WorkspaceHelpers;

		const { runner } = createCIService(ctrl, ws, undefined);
		return {
			runner,
			launched,
			jobMap,
			flush: async () => {
				await Promise.all(pending.splice(0));
			},
		};
	}

	it("dispatches a newer idle run ahead of an older busy run even when 8 jobs are already running", async () => {
		const runs = [mkRun("ci-old-1", 1000), mkRun("ci-old-2", 1500), mkRun("ci-new", 2000)];
		const jobs: CIJobRow[] = [
			// Two older runs already occupy 8 slots (4 + 4), and ci-old-1 still has a queued job
			// (or 3+4 = 7 so ci-old-1 could also launch if oldest-first were used).
			mkJob("ci-old-1", "a1", "running", 1),
			mkJob("ci-old-1", "a2", "running", 2),
			mkJob("ci-old-1", "a3", "running", 3),
			mkJob("ci-old-1", "a4", "queued", 4),
			mkJob("ci-old-2", "b1", "running", 5),
			mkJob("ci-old-2", "b2", "running", 6),
			mkJob("ci-old-2", "b3", "running", 7),
			mkJob("ci-old-2", "b4", "running", 8),
			mkJob("ci-old-2", "b5", "running", 9),
			// Newer run has 0 running jobs and 1 queued job.
			mkJob("ci-new", "fast", "queued", 10),
		];
		const h = makeTickHarness(runs, jobs);
		await h.runner.tickCI();
		await h.flush();

		// Global cap must exceed 8 AND fairness must pick ci-new (0 running) FIRST ahead of ci-old-1 (3 running).
		expect(h.jobMap.get("ci-new/fast")?.status).toBe("running");
		expect(h.jobMap.get("ci-old-1/a4")?.status).toBe("running");
		expect(h.launched[0]).toContain("ci-new");
		expect(h.launched[1]).toContain("ci-old-1");
	});

	it("dispatches a higher-priority session's CI run ahead of older runs and propagates parent session (#20245)", async () => {
		const normalRun: CIRunRow = {
			...mkRun("ci-normal", 1000),
			requestedSessionId: "plain-sess",
		};
		const schedRun: CIRunRow = {
			...mkRun("ci-sched", 1500),
			event: "schedule",
			requestedSessionId: "",
		};
		const urgentRun: CIRunRow = {
			...mkRun("ci-urgent", 2000),
			requestedSessionId: "urgent-sess",
		};
		const runMap = new Map([normalRun, schedRun, urgentRun].map((r) => [r.id, { ...r }]));
		const jobs: CIJobRow[] = [
			mkJob("ci-normal", "test", "queued", 1),
			mkJob("ci-sched", "test", "queued", 2),
			mkJob("ci-urgent", "test", "queued", 3),
		];
		const jobMap = new Map(jobs.map((j) => [j.id, { ...j }]));
		const priorities = new Map<string, number>([["urgent-sess", 20]]);
		const startedParents = new Map<string, string>();
		const ciWaitSessions: Array<{ jobId: string; sessionId: string | undefined }> = [];
		const pending: Array<Promise<unknown>> = [];

		const ctrl = {
			now: () => 10_000,
			waitUntil: (p: Promise<unknown>) => {
				pending.push(p);
			},
			capacityWaiters: {
				priorityOf: (id: string) => priorities.get(id) ?? 0,
				waitingFor: () => false,
				delete: () => {},
			},
			releaseWorkspace: async () => {},
			endSession: async () => {},
			commands: {
				readOutputChunks: async () => ({ chunks: [], eof: true, hasOutput: false }),
			},
			store: {
				ci: {
					dueWorkflows: () => [],
					activeRuns: () => [...runMap.values()].filter((r) => r.status === "running"),
					getRun: (id: string) => runMap.get(id)!,
					updateRun: (id: string, patch: Partial<CIRunRow>) => {
						Object.assign(runMap.get(id)!, patch);
					},
					listJobs: (runId: string) => [...jobMap.values()].filter((j) => j.runId === runId),
					updateJob: (id: string, patch: Partial<CIJobRow>) => {
						Object.assign(jobMap.get(id)!, patch);
					},
					runningJobs: () => [...jobMap.values()].filter((j) => j.status === "running"),
					listRunBlobs: () => [],
					listRunJobCounts: () => new Map(),
					recentCompletedRunDurations: () => [],
					recentCompletedJobDurations: () => [],
				},
				commands: { finished: () => undefined },
				sessions: {
					touch: () => {},
					start: (
						id: string,
						_agent: string,
						_project: string,
						_t: unknown,
						_now: number,
						_model = "",
						parentSessionId = "",
					) => {
						startedParents.set(id, parentSessionId);
						return { id };
					},
				},
				workspaces: { get: (wsId: string) => ({ id: wsId, session: `sess-${wsId}` }) },
				secrets: { valuesForProject: () => ({}) },
				daemonLogs: { log: () => {} },
			},
		} as unknown as ControllerContext;

		const ws = {
			createWhenFree: async (
				req: { sessionId: string },
				opts?: {
					ciWait?: { jobId: string; sessionId?: string };
					lazySession?: { ensure: () => unknown };
				},
			) => {
				opts?.lazySession?.ensure();
				if (opts?.ciWait) {
					ciWaitSessions.push({ jobId: opts.ciWait.jobId, sessionId: opts.ciWait.sessionId });
				}
				return { id: `ws-${req.sessionId}`, nodeId: "node-1" };
			},
			runCommandInternal: async () => ({ id: `cmd-${ciWaitSessions.length}` }),
		} as unknown as WorkspaceHelpers;

		const { runner } = createCIService(ctrl, ws, undefined);
		await runner.tickCI();
		await Promise.all(pending.splice(0));

		// Urgent run is dispatched first despite being newest; normal and scheduled follow
		// only after the urgent job's launch clears (pendingPriorityByArch blocks lower
		// priorities on the same arch during the tick).
		expect(ciWaitSessions[0]).toEqual({ jobId: "ci-urgent/test", sessionId: "urgent-sess" });
		const urgentSessId = [...startedParents.keys()].find((k) => k.includes("ci-urgent"));
		expect(urgentSessId).toBeDefined();
		expect(startedParents.get(urgentSessId!)).toBe("urgent-sess");

		// On the next tick once urgent is running, normal and scheduled runs dispatch
		// with their own asking sessions (empty for scheduled).
		await runner.tickCI();
		await Promise.all(pending.splice(0));
		expect(
			ciWaitSessions.some((e) => e.jobId === "ci-normal/test" && e.sessionId === "plain-sess"),
		).toBe(true);
		expect(ciWaitSessions.some((e) => e.jobId === "ci-sched/test" && e.sessionId === "")).toBe(
			true,
		);
		const schedSessId = [...startedParents.keys()].find((k) => k.includes("ci-sched"));
		expect(startedParents.get(schedSessId!)).toBe("");
	});

	it("onSessionPriorityChanged immediately clears CI launch backoff and releases capacityWaiters when lowered", async () => {
		const run: CIRunRow = {
			...mkRun("ci-backoff", 1000),
			requestedSessionId: "ask-sess",
		};
		const job = mkJob("ci-backoff", "test", "queued", 1);
		const runMap = new Map([[run.id, { ...run }]]);
		const jobMap = new Map([[job.id, { ...job }]]);
		const deletedWaiters: string[] = [];
		const pending: Array<Promise<unknown>> = [];
		let failFirst = true;
		let attempts = 0;

		const ctrl = {
			now: () => 10_000,
			waitUntil: (p: Promise<unknown>) => {
				pending.push(p);
			},
			capacityWaiters: {
				priorityOf: () => 20,
				waitingFor: () => false,
				delete: (id: string) => {
					deletedWaiters.push(id);
				},
			},
			releaseWorkspace: async () => {},
			endSession: async () => {},
			commands: {
				readOutputChunks: async () => ({ chunks: [], eof: true, hasOutput: false }),
			},
			store: {
				ci: {
					dueWorkflows: () => [],
					activeRuns: () => [...runMap.values()].filter((r) => r.status === "running"),
					getRun: (id: string) => runMap.get(id)!,
					tryGetRun: (id: string) => runMap.get(id),
					updateRun: (id: string, patch: Partial<CIRunRow>) => {
						Object.assign(runMap.get(id)!, patch);
					},
					listJobs: (runId: string) => [...jobMap.values()].filter((j) => j.runId === runId),
					getJob: (id: string) => jobMap.get(id),
					updateJob: (id: string, patch: Partial<CIJobRow>) => {
						Object.assign(jobMap.get(id)!, patch);
					},
					runningJobs: () => [...jobMap.values()].filter((j) => j.status === "running"),
					listRunBlobs: () => [],
					listRunJobCounts: () => new Map(),
					recentCompletedRunDurations: () => [],
					recentCompletedJobDurations: () => [],
				},
				commands: { finished: () => undefined },
				sessions: {
					touch: () => {},
					start: (id: string) => ({ id }),
				},
				workspaces: { get: (wsId: string) => ({ id: wsId, session: `sess-${wsId}` }) },
				secrets: { valuesForProject: () => ({}) },
				daemonLogs: { log: () => {} },
			},
		} as unknown as ControllerContext;

		const ws = {
			createWhenFree: async (req: { sessionId: string }) => {
				attempts++;
				if (failFirst) {
					failFirst = false;
					throw hotbedError(ErrorCode.NodesBusy, "full", { retryable: true });
				}
				return { id: `ws-${req.sessionId}`, nodeId: "node-1" };
			},
			runCommandInternal: async () => ({ id: "cmd-1" }),
		} as unknown as WorkspaceHelpers;

		const { runner } = createCIService(ctrl, ws, undefined);
		// First tick hits NodesBusy and sets retryAfter backoff.
		await runner.tickCI();
		await Promise.all(pending.splice(0));
		expect(attempts).toBe(1);
		expect(jobMap.get("ci-backoff/test")?.status).toBe("queued");

		// A plain tickCI at the same timestamp stays backed off.
		await runner.tickCI();
		await Promise.all(pending.splice(0));
		expect(attempts).toBe(1);

		// Lowering priority clears capacityWaiters AND clears backoff, waking tickCI immediately.
		runner.onSessionPriorityChanged("ask-sess", 0);
		while (pending.length > 0) {
			await Promise.all(pending.splice(0));
		}
		expect(deletedWaiters).toContain("ci-backoff/test");
		expect(attempts).toBe(2);
		expect(jobMap.get("ci-backoff/test")?.status).toBe("running");
	});

	it("enforces workflow concurrency groups for both cancel-in-progress=true (PR) and false (main) (board #17256)", async () => {
		const concYaml = [
			"name: CI",
			"on: [push, pull_request]",
			"concurrency:",
			"  group: ci-${{ github.ref }}",
			"  cancel-in-progress: ${{ github.event_name == 'pull_request' }}",
			"jobs:",
			"  test:",
			"    runs-on: ubuntu-24.04",
			"    steps:",
			"      - run: echo ok",
			"",
		].join("\n");

		const runPrOld: CIRunRow = {
			...mkRun("ci-pr-old", 1000),
			workflowYaml: concYaml,
			ref: "refs/pull/64/head",
			event: "pull_request",
		};
		const runPrNew: CIRunRow = {
			...mkRun("ci-pr-new", 2000),
			workflowYaml: concYaml,
			ref: "refs/pull/64/head",
			event: "pull_request",
		};
		const runMain1: CIRunRow = {
			...mkRun("ci-main-1", 1000),
			workflowYaml: concYaml,
			ref: "refs/heads/main",
			event: "push",
		};
		const runMain2: CIRunRow = {
			...mkRun("ci-main-2", 2000),
			workflowYaml: concYaml,
			ref: "refs/heads/main",
			event: "push",
		};
		const runMain3: CIRunRow = {
			...mkRun("ci-main-3", 3000),
			workflowYaml: concYaml,
			ref: "refs/heads/main",
			event: "push",
		};

		const runs = [runPrOld, runPrNew, runMain1, runMain2, runMain3];
		const runMap = new Map(runs.map((r) => [r.id, r]));
		const jobs: CIJobRow[] = [
			mkJob("ci-pr-old", "test", "queued", 1),
			mkJob("ci-pr-new", "test", "queued", 2),
			mkJob("ci-main-1", "test", "running", 3),
			mkJob("ci-main-2", "test", "queued", 4),
			mkJob("ci-main-3", "test", "queued", 5),
		];
		const jobMap = new Map(jobs.map((j) => [j.id, { ...j }]));
		const pending: Array<Promise<unknown>> = [];
		const ctrl = {
			now: () => 5000,
			waitUntil: (p: Promise<unknown>) => pending.push(p),
			releaseWorkspace: async () => {},
			endSession: async () => {},
			store: {
				meta: { get: () => undefined },
				projects: {
					tryGet: () => ({ name: "cladefs", repos: [{ name: "cladefs", url: "" }] }),
				},
				ci: {
					dueWorkflows: () => [],
					activeRuns: () => [...runMap.values()].filter((r) => r.status === "running"),
					getRun: (id: string) => runMap.get(id)!,
					tryGetRun: (id: string) => runMap.get(id),
					updateRun: (id: string, patch: Partial<CIRunRow>) => {
						Object.assign(runMap.get(id)!, patch);
					},
					listJobs: (runId: string) => [...jobMap.values()].filter((j) => j.runId === runId),
					updateJob: (id: string, patch: Partial<CIJobRow>) => {
						Object.assign(jobMap.get(id)!, patch);
					},
					runningJobs: () => [...jobMap.values()].filter((j) => j.status === "running"),
					recentCompletedJobCommandIds: () => [],
					listRunBlobs: () => [],
					listRunJobCounts: () => new Map(),
					recentCompletedRunDurations: () => [],
					recentCompletedJobDurations: () => [],
					listWebhooks: () => [],
				},
				fleet: { get: () => undefined, list: () => [] },
				commands: { finished: () => undefined },
				sessions: { touch: () => {}, start: () => {} },
				workspaces: { get: (wsId: string) => ({ id: wsId, session: `sess-${wsId}` }) },
				secrets: { valuesForProject: () => ({}) },
				daemonLogs: { log: () => {} },
			},
		} as unknown as ControllerContext;

		const ws = {
			createWhenFree: async () => ({
				id: `ws-${Math.random().toString(36).slice(2, 8)}`,
				nodeId: "n1",
			}),
			runCommandInternal: async () => ({ id: `cmd-${Math.random().toString(36).slice(2, 8)}` }),
		} as unknown as WorkspaceHelpers;

		const { runner } = createCIService(ctrl, ws, undefined);
		await runner.tickCI();
		await Promise.all(pending.splice(0));

		// PR concurrency (cancel-in-progress: true): older PR run cancelled, newer PR run launched.
		expect(runMap.get("ci-pr-old")).toMatchObject({ status: "completed", conclusion: "cancelled" });
		expect(jobMap.get("ci-pr-new/test")?.status).toBe("running");

		// main concurrency (cancel-in-progress: false): oldest stays running, middle cancelled, newest stays queued.
		expect(runMap.get("ci-main-1")?.status).toBe("running");
		expect(runMap.get("ci-main-2")).toMatchObject({ status: "completed", conclusion: "cancelled" });
		expect(runMap.get("ci-main-3")?.status).toBe("running");
		expect(jobMap.get("ci-main-3/test")?.status).toBe("queued");
	});

	it("rejects ambiguous VM sizes and host requests before placement", () => {
		for (const value of [
			null,
			56,
			"",
			"0G",
			"511M",
			"-1G",
			"1.2G",
			"1G junk",
			"999999999G",
			"${{ matrix.size }}",
		]) {
			expect(() => jobVMMemoryBytes({ HOTBED_VM_MEMORY: value }, "vm")).toThrow(/HOTBED_VM_MEMORY/);
		}
		expect(() => jobVMMemoryBytes({ HOTBED_VM_MEMORY: "56G" }, "host")).toThrow(/VM runner/);
		expect(jobVMMemoryBytes({ HOTBED_VM_MEMORY: "512M" }, "vm")).toBe(512 * 2 ** 20);
	});

	it("validates HOTBED_VM_CPUS and caps default vCPUs for scheduled/matrix CI jobs (#20846)", async () => {
		for (const value of [null, "", "0", "-4", "16.5", "257", "8 cores", "${{ matrix.cpus }}"]) {
			expect(() => jobVMCpus({ HOTBED_VM_CPUS: value }, "vm")).toThrow(/HOTBED_VM_CPUS/);
		}
		expect(() => jobVMCpus({ HOTBED_VM_CPUS: "16" }, "host")).toThrow(/VM runner/);
		expect(jobVMCpus({ HOTBED_VM_CPUS: "16" }, "vm")).toBe(16);
		expect(jobVMCpus({ HOTBED_VM_CPUS: 8 }, "vm")).toBe(8);

		const soloJob = mkJob("r1", "build", "queued", 1);
		expect(defaultCIVMCpusCap({ event: "pull_request" }, soloJob, [soloJob], "vm", "amd64")).toBe(
			0,
		);
		expect(defaultCIVMCpusCap({ event: "schedule" }, soloJob, [soloJob], "vm", "amd64")).toBe(
			DEFAULT_SHARED_CI_VM_CPUS,
		);
		const matrixJobs = [
			mkJob("r1", "madsim-soak", "queued", 1),
			mkJob("r1", "madsim-soak", "queued", 2),
		];
		expect(
			defaultCIVMCpusCap({ event: "pull_request" }, matrixJobs[0]!, matrixJobs, "vm", "amd64"),
		).toBe(DEFAULT_SHARED_CI_VM_CPUS);
		expect(defaultCIVMCpusCap({ event: "schedule" }, soloJob, [soloJob], "host", "arm64")).toBe(0);

		// End-to-end launchJob: scheduled shard without HOTBED_VM_CPUS gets maxDefaultVmCpus=16
		// and boots with vmCpus=16 on 48-CPU vultr, 0 on 16-CPU ubu1; explicit HOTBED_VM_CPUS=12 is honored.
		const run = mkRun("ci-cpus", 1000);
		run.event = "schedule";
		run.workflowYaml = `jobs:
  madsim-soak:
    runs-on: ubuntu-24.04
    steps:
      - run: echo soak
  explicit:
    runs-on: ubuntu-24.04
    env:
      HOTBED_VM_CPUS: "12"
    steps:
      - run: echo explicit`;
		const jobs: CIJobRow[] = [
			{ ...mkJob("ci-cpus", "madsim-soak", "queued", 1), id: "ci-cpus/madsim-soak-1" },
			{ ...mkJob("ci-cpus", "madsim-soak", "queued", 2), id: "ci-cpus/madsim-soak-2" },
			mkJob("ci-cpus", "explicit", "queued", 3),
		];
		const jobMap = new Map(jobs.map((j) => [j.id, { ...j }]));
		const pending: Array<Promise<unknown>> = [];
		const seenCiWaits: Array<{ jobId: string; maxDefaultVmCpus?: number }> = [];
		const seenPlacements: Array<{ vmCpus?: number }> = [];
		const commands: RunCommandRequest[] = [];
		const targetNodes = ["n-vultr", "n-ubu1", "n-vultr"];

		const ctrl = {
			now: () => 10_000,
			waitUntil: (p: Promise<unknown>) => {
				pending.push(p);
			},
			capacityWaiters: { waitingFor: () => false, delete: () => {} },
			releaseWorkspace: async () => {},
			endSession: async () => {},
			commands: {
				readOutputChunks: async () => ({ chunks: [], eof: true, hasOutput: false }),
			},
			store: {
				ci: {
					dueWorkflows: () => [],
					activeRuns: () => [run],
					getRun: () => run,
					tryGetRun: () => run,
					updateRun: () => {},
					listJobs: () => [...jobMap.values()],
					getJob: (id: string) => jobMap.get(id)!,
					tryGetJob: (id: string) => jobMap.get(id),
					updateJob: (id: string, patch: Partial<CIJobRow>) => {
						Object.assign(jobMap.get(id)!, patch);
					},
					runningJobs: () => [...jobMap.values()].filter((j) => j.status === "running"),
					recentCompletedJobCommandIds: () => [],
					listRunBlobs: () => [],
					listRunJobCounts: () => new Map(),
					recentCompletedRunDurations: () => [],
					recentCompletedJobDurations: () => [],
				},
				fleet: {
					list: () => [],
					tryGetActive: (id: string) =>
						id === "n-vultr"
							? { hb: { resources: create(ResourcesSchema, { cpus: 48 }) } }
							: id === "n-ubu1"
								? { hb: { resources: create(ResourcesSchema, { cpus: 16 }) } }
								: undefined,
				},
				commands: { finished: () => undefined },
				sessions: { touch: () => {}, start: () => {} },
				workspaces: { get: (wsId: string) => ({ id: wsId, session: `sess-${wsId}` }) },
				secrets: { valuesForProject: () => ({}) },
				daemonLogs: { log: () => {} },
			},
		} as unknown as ControllerContext;

		const ws = {
			createWhenFree: async (
				req: { placement?: { vmCpus?: number } },
				opts?: { ciWait?: { jobId: string; maxDefaultVmCpus?: number } },
			) => {
				const idx = seenPlacements.length;
				seenPlacements.push({ vmCpus: req.placement?.vmCpus });
				if (opts?.ciWait) {
					seenCiWaits.push({
						jobId: opts.ciWait.jobId,
						maxDefaultVmCpus: opts.ciWait.maxDefaultVmCpus,
					});
				}
				return { id: `ws-${idx + 1}`, nodeId: targetNodes[idx] ?? "n-vultr" };
			},
			runCommandInternal: async (req: RunCommandRequest) => {
				commands.push(req);
				return { id: `cmd-${commands.length}` };
			},
		} as unknown as WorkspaceHelpers;

		const { runner } = createCIService(ctrl, ws, undefined);
		await runner.tickCI();
		await Promise.all(pending.splice(0));
		await runner.tickCI();
		await Promise.all(pending.splice(0));

		// Shard 1 placed on 48-CPU vultr -> capped to 16 vCPUs.
		expect(seenCiWaits[0]).toEqual({ jobId: "ci-cpus/madsim-soak-1", maxDefaultVmCpus: 16 });
		expect(seenPlacements[0]).toEqual({ vmCpus: 0 });
		expect(commands[0]?.vmCpus).toBe(16);
		// Shard 2 placed on 16-CPU ubu1 -> stays 0 (uses all 16 CPUs).
		expect(seenCiWaits[1]).toEqual({ jobId: "ci-cpus/madsim-soak-2", maxDefaultVmCpus: 16 });
		expect(commands[1]?.vmCpus).toBe(0);
		// Explicit HOTBED_VM_CPUS: "12" sets both placement.vmCpus and cmd.vmCpus = 12.
		expect(seenCiWaits[2]).toEqual({ jobId: "ci-cpus/explicit", maxDefaultVmCpus: undefined });
		expect(seenPlacements[2]).toEqual({ vmCpus: 12 });
		expect(commands[2]?.vmCpus).toBe(12);
	});

	it.each([
		["", 0, 12, "history"],
		["56G", 0, 56, "given"],
		["56G", 64, 64, "given"],
	] as const)(
		"places and admits CI with job memory %s and rerun override %i GiB",
		async (memory, override, expected, source) => {
			const runs = [mkRun("ci-mem", 1000)];
			runs[0]!.workflowYaml = `jobs:
  soak:
    runs-on: ubuntu-24.04
    ${memory ? "env:\n      HOTBED_VM_MEMORY: " + memory : ""}
    steps:
      - run: echo ok
  fresh:
    runs-on: ubuntu-24.04
  sim-coverage:
    runs-on: ubuntu-24.04`;
			const jobs: CIJobRow[] = [
				mkJob("ci-mem", "soak", "queued", 1),
				mkJob("ci-mem", "fresh", "queued", 2),
				mkJob("ci-mem", "sim-coverage", "queued", 3),
			];
			if (override) jobs[0]!.overridesJson = JSON.stringify({ vmMemoryBytes: override * 2 ** 30 });
			const createdPlacements: unknown[] = [];
			const commands: RunCommandRequest[] = [];
			const pending: Array<Promise<unknown>> = [];
			const jobMap = new Map(jobs.map((j) => [j.id, { ...j }]));

			const ctrl = {
				now: () => 10_000,
				waitUntil: (p: Promise<unknown>) => {
					pending.push(p);
				},
				releaseWorkspace: async () => {},
				endSession: async () => {},
				commands: {
					readOutputChunks: async () => ({ chunks: [], eof: true, hasOutput: false }),
				},
				store: {
					ci: {
						dueWorkflows: () => [],
						activeRuns: () => runs,
						getRun: () => runs[0]!,
						updateRun: () => {},
						listJobs: () => [...jobMap.values()],
						updateJob: (id: string, patch: Partial<CIJobRow>) => {
							Object.assign(jobMap.get(id)!, patch);
						},
						runningJobs: () => [...jobMap.values()].filter((j) => j.status === "running"),
						recentCompletedJobCommandIds: (_p: string, _w: string, jobKey: string) =>
							jobKey === "soak"
								? [
										{ name: "soak", commandId: "cmd-prev-1", nodeId: "n1", errorMsg: "" },
										{ name: "soak", commandId: "cmd-prev-2", nodeId: "n1", errorMsg: "" },
									]
								: jobKey === "sim-coverage"
									? [
											{
												name: "sim-coverage",
												commandId: "cmd-oom",
												nodeId: "ubu2",
												errorMsg: "its VM ended: firecracker exited with signal: 9 (SIGKILL)",
											},
										]
									: [],
						listRunBlobs: () => [],
						listRunJobCounts: () => new Map(),
						recentCompletedRunDurations: () => [],
						recentCompletedJobDurations: () => [],
					},
					fleet: {
						get: (id: string) =>
							id === "ubu2" ? { node: { resources: { memoryBytes: 8n << 30n } } } : undefined,
					},
					commands: {
						finished: (id: string) =>
							id === "cmd-prev-1"
								? { peakMemoryBytes: 10n << 30n }
								: id === "cmd-prev-2"
									? { peakMemoryBytes: 12n << 30n }
									: id === "cmd-oom"
										? { peakMemoryBytes: 0n }
										: undefined,
					},
					sessions: { touch: () => {}, start: () => {} },
					workspaces: { get: (wsId: string) => ({ id: wsId, session: `sess-${wsId}` }) },
					secrets: { valuesForProject: () => ({}) },
					daemonLogs: { log: () => {} },
				},
			} as unknown as ControllerContext;

			const ws = {
				createWhenFree: async (req: { placement?: { memoryEstimateBytes?: bigint } }) => {
					createdPlacements.push(req.placement);
					return { id: `ws-${createdPlacements.length}`, nodeId: "node-1" };
				},
				runCommandInternal: async (req: RunCommandRequest) => {
					commands.push(req);
					return { id: `cmd-${commands.length}` };
				},
			} as unknown as WorkspaceHelpers;

			const { runner } = createCIService(ctrl, ws, undefined);
			await runner.tickCI();
			await Promise.all(pending.splice(0));
			await runner.tickCI();
			await Promise.all(pending.splice(0));
			await runner.tickCI();
			await Promise.all(pending.splice(0));

			// A long I/O wait must not cancel CI before its job deadline (#17956).
			expect(commands.map((cmd) => cmd.limits?.keepIdle)).toEqual([true, true, true]);
			expect(commands.map((cmd) => cmd.limits?.queueLimitSeconds)).toEqual([3600n, 3600n, 3600n]);
			const bytes = BigInt(expected) << 30n;
			expect(createdPlacements[0]).toMatchObject({
				memoryEstimateBytes: bytes,
				vmMemoryBytes: memory ? bytes : 0n,
				vmCpus: 0,
			});
			expect(commands[0]).toMatchObject({
				vmMemoryBytes: memory ? bytes : 0n,
				vmCpus: 0,
				estimate: { memoryBytes: bytes, source },
			});
			expect(createdPlacements[1]).toMatchObject({
				memoryEstimateBytes: 4n << 30n,
				vmMemoryBytes: 0n,
			});
			expect(commands[1]?.estimate).toMatchObject({ memoryBytes: 4n << 30n, source: "default" });
			// Job previously SIGKILLed on 8 GiB ubu2 escalates to >= 10 GiB so placement skips small-RAM nodes.
			expect(createdPlacements[2]).toMatchObject({ memoryEstimateBytes: 10n << 30n });
			expect(commands[2]?.estimate).toMatchObject({ memoryBytes: 10n << 30n, source: "history" });
		},
	);

	it("evaluates job-level if: before workspace creation and cascades skips (board #16994)", async () => {
		const workflowYaml = [
			"name: CI",
			"on: [pull_request]",
			"jobs:",
			"  changes:",
			"    runs-on: ubuntu-latest",
			"    steps:",
			"      - run: echo changes",
			"  soak:",
			"    needs: changes",
			"    if: needs.changes.outputs.run_soak == 'true'",
			"    runs-on: ubuntu-latest",
			"    steps:",
			"      - run: echo soak",
			"  after-soak:",
			"    needs: soak",
			"    runs-on: ubuntu-latest",
			"    steps:",
			"      - run: echo after-soak",
			"  test:",
			"    needs: changes",
			"    if: needs.changes.outputs.run_test == 'true'",
			"    runs-on: ubuntu-latest",
			"    steps:",
			"      - run: echo test",
			"  gate:",
			"    needs: [changes, soak]",
			"    if: '!failure() && !cancelled()'",
			"    runs-on: ubuntu-latest",
			"    steps:",
			"      - run: echo gate",
		].join("\n");

		const runs: CIRunRow[] = [
			{
				id: "ci-if-test",
				project: "cladefs",
				workflowName: "CI",
				workflowFile: ".github/workflows/ci.yml",
				workflowYaml,
				repo: "cladefs",
				ref: "refs/heads/main",
				sha: "deadbeef",
				event: "pull_request",
				actor: "ramon",
				status: "running",
				conclusion: "",
				sessionId: "sess-if",
				requestedSessionId: "",
				keepWorkspace: 0,
				keepOnFail: 0,
				extraEnvJson: "{}",
				inputsJson: "{}",
				bundleObjectKey: "",
				source: "",
				treeSha: "",
				fresh: 0,
				webhookId: "",
				githubRepo: "echophase/cladefs",
				githubPrNumber: 51,
				githubDeliveryId: "",
				clean: 1,
				startedAt: 1000,
				endedAt: 0,
				durationMs: 0,
				createdAt: 1000,
			},
		];

		const baseJob = (
			id: string,
			jobKey: string,
			needs: string[],
			status: string,
			conclusion = "",
			outputsJson = "{}",
		): CIJobRow => ({
			id,
			runId: "ci-if-test",
			jobKey,
			name: jobKey,
			attempt: 1,
			layer: needs.length === 0 ? 0 : 1,
			status,
			conclusion,
			runsOn: "ubuntu-latest",
			needsJson: JSON.stringify(needs),
			matrixJson: "{}",
			workspaceId: "",
			commandId: "",
			nodeId: "",
			outputsJson,
			stepsJson: "[]",
			annotationsJson: "[]",
			summary: "",
			logObjectKey: "",
			logBytesRaw: 0,
			logExpiresAt: 0,
			keepWorkspace: 0,
			overridesJson: "{}",
			githubCheckRunId: "",
			specHash: "",
			sha: "",
			reusable: 0,
			reusedFromJobId: "",
			reusedFromRunId: "",
			mergeGroup: "",
			skipReason: "",
			skippedBy: "",
			skipId: "",
			startedAt: status === "completed" ? 1000 : 0,
			endedAt: status === "completed" ? 2000 : 0,
			durationMs: status === "completed" ? 1000 : 0,
			errorMsg: "",
		});

		const jobs: CIJobRow[] = [
			baseJob(
				"j-changes",
				"changes",
				[],
				"completed",
				"success",
				JSON.stringify({ run_soak: "false", run_test: "true" }),
			),
			baseJob("j-soak", "soak", ["changes"], "queued"),
			baseJob("j-after-soak", "after-soak", ["soak"], "queued"),
			baseJob("j-test", "test", ["changes"], "queued"),
			baseJob("j-gate", "gate", ["changes", "soak"], "queued"),
		];

		const launchedDescriptions: string[] = [];
		const pending: Array<Promise<unknown>> = [];
		const jobMap = new Map(jobs.map((j) => [j.id, { ...j }]));

		const ctrl = {
			now: () => 5000,
			waitUntil: (p: Promise<unknown>) => {
				pending.push(p);
			},
			releaseWorkspace: async () => {},
			endSession: async () => {},
			commands: {
				readOutputChunks: async () => ({ chunks: [], eof: true, hasOutput: false }),
			},
			store: {
				ci: {
					dueWorkflows: () => [],
					activeRuns: () => runs,
					getRun: () => runs[0]!,
					updateRun: () => {},
					listJobs: () => [...jobMap.values()],
					updateJob: (id: string, patch: Partial<CIJobRow>) => {
						Object.assign(jobMap.get(id)!, patch);
					},
					runningJobs: () => [...jobMap.values()].filter((j) => j.status === "running"),
					recentCompletedJobCommandIds: () => [],
					listRunBlobs: () => [],
					listRunJobCounts: () => new Map(),
					recentCompletedRunDurations: () => [],
					recentCompletedJobDurations: () => [],
				},
				fleet: { get: () => undefined },
				commands: { finished: () => undefined },
				sessions: { touch: () => {}, start: () => {} },
				workspaces: { get: (wsId: string) => ({ id: wsId, session: `sess-${wsId}` }) },
				secrets: { valuesForProject: () => ({}) },
				daemonLogs: { log: () => {} },
			},
		} as unknown as ControllerContext;

		const ws = {
			createWhenFree: async () => ({
				id: `ws-${launchedDescriptions.length + 1}`,
				nodeId: "node-1",
			}),
			runCommandInternal: async (req: { description?: string }) => {
				launchedDescriptions.push(req.description ?? "");
				return { id: `cmd-${launchedDescriptions.length}` };
			},
		} as unknown as WorkspaceHelpers;

		const { runner } = createCIService(ctrl, ws, undefined);
		await runner.tickCI();
		await Promise.all(pending.splice(0));

		// `soak` and its downstream `after-soak` skipped immediately on the first tick with 0ms duration and zero workspace allocation.
		expect(jobMap.get("j-soak")).toMatchObject({
			status: "completed",
			conclusion: "skipped",
			durationMs: 0,
			workspaceId: "",
		});
		expect(jobMap.get("j-after-soak")).toMatchObject({
			status: "completed",
			conclusion: "skipped",
			durationMs: 0,
			workspaceId: "",
		});

		// Second tick launches the second runnable job (MAX_LAUNCHES_PER_TICK paces 1 launch per tick).
		await runner.tickCI();
		await Promise.all(pending.splice(0));

		// `test` (if true) and `gate` (!failure() && !cancelled() with skipped soak) were launched.
		expect(launchedDescriptions.sort()).toEqual(["ci:CI/gate", "ci:CI/test"]);
	});

	it("expands dynamic fromJson() strategy.matrix.include after needs complete and preserves boolean/number types (board #17003)", async () => {
		const workflowYaml = [
			"name: CI",
			"on: [pull_request]",
			"jobs:",
			"  changes:",
			"    runs-on: ubuntu-24.04",
			"    steps:",
			"      - run: echo changes",
			"  test:",
			"    name: test (${{ matrix.name }})",
			"    needs: changes",
			"    if: needs.changes.outputs.has_linux == 'true'",
			"    runs-on: ubuntu-24.04",
			"    strategy:",
			"      fail-fast: false",
			"      matrix:",
			"        include: ${{ fromJson(needs.changes.outputs.linux) }}",
			"    steps:",
			"      - run: echo test",
			"  test-macos:",
			"    name: test (${{ matrix.name }})",
			"    needs: changes",
			"    runs-on: macos-15",
			"    strategy:",
			"      matrix:",
			"        include: ${{ fromJson(needs.changes.outputs.macos) }}",
			"    steps:",
			"      - run: echo macos",
		].join("\n");

		const runs: CIRunRow[] = [
			{
				id: "ci-dyn",
				project: "cladefs",
				workflowName: "CI",
				workflowFile: ".github/workflows/ci.yml",
				workflowYaml,
				repo: "cladefs",
				ref: "refs/pull/52/head",
				sha: "1ad6698be5",
				event: "pull_request",
				actor: "ramon",
				status: "running",
				conclusion: "",
				sessionId: "sess-dyn",
				requestedSessionId: "",
				keepWorkspace: 0,
				keepOnFail: 0,
				extraEnvJson: "{}",
				inputsJson: "{}",
				bundleObjectKey: "",
				source: "",
				treeSha: "",
				fresh: 0,
				webhookId: "",
				githubRepo: "semistrict/cladefs",
				githubPrNumber: 52,
				githubDeliveryId: "",
				clean: 1,
				startedAt: 1000,
				endedAt: 0,
				durationMs: 0,
				createdAt: 1000,
			},
		];

		const linuxMatrix = [
			{ name: "unit (core)", parts: "unit", use_bazel: true, skip_cocci: false, madsim_seeds: 20 },
			{ name: "scripts", parts: "scripts", use_bazel: false, skip_cocci: true, madsim_seeds: 0 },
		];

		const mkJobRow = (
			id: string,
			jobKey: string,
			name: string,
			needs: string[],
			status: string,
			conclusion = "",
			outputsJson = "{}",
		): CIJobRow => ({
			id,
			runId: "ci-dyn",
			jobKey,
			name,
			attempt: 1,
			layer: needs.length === 0 ? 0 : 1,
			status,
			conclusion,
			runsOn: "ubuntu-24.04",
			needsJson: JSON.stringify(needs),
			matrixJson: "{}",
			workspaceId: "",
			commandId: "",
			nodeId: "",
			outputsJson,
			stepsJson: "[]",
			annotationsJson: "[]",
			summary: "",
			logObjectKey: "",
			logBytesRaw: 0,
			logExpiresAt: 0,
			keepWorkspace: 0,
			overridesJson: "{}",
			githubCheckRunId: "",
			specHash: "",
			sha: "1ad6698be5",
			reusable: 1,
			reusedFromJobId: "",
			reusedFromRunId: "",
			mergeGroup: "",
			skipReason: "",
			skippedBy: "",
			skipId: "",
			startedAt: status === "completed" ? 1000 : 0,
			endedAt: status === "completed" ? 2000 : 0,
			durationMs: status === "completed" ? 1000 : 0,
			errorMsg: "",
		});

		const jobMap = new Map<string, CIJobRow>([
			[
				"ci-dyn/changes",
				mkJobRow(
					"ci-dyn/changes",
					"changes",
					"changes",
					[],
					"completed",
					"success",
					JSON.stringify({
						has_linux: "true",
						linux: JSON.stringify(linuxMatrix),
						macos: "[]",
					}),
				),
			],
			[
				"ci-dyn/test",
				mkJobRow("ci-dyn/test", "test", "test (${{ matrix.name }})", ["changes"], "queued"),
			],
			[
				"ci-dyn/test-macos",
				mkJobRow(
					"ci-dyn/test-macos",
					"test-macos",
					"test (${{ matrix.name }})",
					["changes"],
					"queued",
				),
			],
		]);

		const launched: Array<{ description: string; spec: Record<string, unknown> }> = [];
		const pending: Array<Promise<unknown>> = [];

		const ctrl = {
			now: () => 5000,
			waitUntil: (p: Promise<unknown>) => {
				pending.push(p);
			},
			releaseWorkspace: async () => {},
			endSession: async () => {},
			commands: {
				readOutputChunks: async () => ({ chunks: [], eof: true, hasOutput: false }),
			},
			store: {
				ci: {
					dueWorkflows: () => [],
					activeRuns: () => runs,
					getRun: () => runs[0]!,
					updateRun: () => {},
					listJobs: () => [...jobMap.values()],
					updateJob: (id: string, patch: Partial<CIJobRow>) => {
						Object.assign(jobMap.get(id)!, patch);
					},
					upsertJob: (row: CIJobRow) => {
						jobMap.set(row.id, { ...row });
					},
					deleteJob: (id: string) => {
						jobMap.delete(id);
					},
					runningJobs: () => [...jobMap.values()].filter((j) => j.status === "running"),
					recentCompletedJobCommandIds: () => [],
					listRunBlobs: () => [],
					listRunJobCounts: () => new Map(),
					recentCompletedRunDurations: () => [],
					recentCompletedJobDurations: () => [],
				},
				fleet: { get: () => undefined },
				commands: { finished: () => undefined },
				sessions: { touch: () => {}, start: () => {} },
				workspaces: { get: (wsId: string) => ({ id: wsId, session: `sess-${wsId}` }) },
				secrets: { valuesForProject: () => ({}) },
				daemonLogs: { log: () => {} },
			},
		} as unknown as ControllerContext;

		const ws = {
			createWhenFree: async () => ({ id: `ws-${launched.length + 1}`, nodeId: "ubu1" }),
			runCommandInternal: async (req: { description?: string; env?: string[] }) => {
				const specEnv = (req.env ?? []).find((e) => e.startsWith("HOTBED_CI_JOB_SPEC=")) ?? "";
				const specJson = atob(specEnv.slice("HOTBED_CI_JOB_SPEC=".length));
				launched.push({
					description: req.description ?? "",
					spec: JSON.parse(specJson) as Record<string, unknown>,
				});
				return { id: `cmd-${launched.length}` };
			},
		} as unknown as WorkspaceHelpers;

		const { runner } = createCIService(ctrl, ws, undefined);
		await runner.tickCI();
		await Promise.all(pending.splice(0));
		await runner.tickCI();
		await Promise.all(pending.splice(0));

		// Placeholder `ci-dyn/test` was replaced by two expanded legs; empty `test-macos` was skipped.
		expect(jobMap.has("ci-dyn/test")).toBe(false);
		expect(jobMap.get("ci-dyn/test-0")?.name).toBe("test (unit (core))");
		expect(jobMap.get("ci-dyn/test-1")?.name).toBe("test (scripts)");
		expect(jobMap.get("ci-dyn/test-macos")).toMatchObject({
			status: "completed",
			conclusion: "skipped",
			durationMs: 0,
		});

		expect(launched.map((l) => l.description)).toEqual([
			"ci:CI/test (unit (core))",
			"ci:CI/test (scripts)",
		]);
		// Native booleans and numbers must be preserved in specPayload.matrix.
		expect(launched[0]?.spec.matrix).toEqual({
			name: "unit (core)",
			parts: "unit",
			use_bazel: true,
			skip_cocci: false,
			madsim_seeds: 20,
		});
		expect(launched[1]?.spec.matrix).toEqual({
			name: "scripts",
			parts: "scripts",
			use_bazel: false,
			skip_cocci: true,
			madsim_seeds: 0,
		});
	});

	it("does not cross-contaminate OOM escalation across matrix legs or exceed largest compatible node RAM (board #17011)", async () => {
		const ubu1Mem = 18n * (1n << 30n) + (512n << 20n); // 18.5 GiB
		const ubu2Mem = 8n << 30n;
		const peak59 = 5n * (1n << 30n) + (900n << 20n);
		const peak16 = 16n << 30n;

		const runs: CIRunRow[] = [
			{
				id: "ci-oom-cap",
				project: "cladefs",
				workflowName: "CI",
				workflowFile: ".github/workflows/ci.yml",
				workflowYaml:
					"name: CI\njobs:\n  test:\n    runs-on: ubuntu-24.04\n    steps:\n      - run: echo ok\n  heavy:\n    runs-on: ubuntu-24.04\n    steps:\n      - run: echo ok\n",
				repo: "cladefs",
				ref: "refs/heads/main",
				sha: "c67dc9949b",
				event: "pull_request",
				actor: "ramon",
				status: "running",
				conclusion: "",
				sessionId: "sess-oom",
				requestedSessionId: "",
				keepWorkspace: 0,
				keepOnFail: 0,
				extraEnvJson: "{}",
				inputsJson: "{}",
				bundleObjectKey: "",
				source: "",
				treeSha: "",
				fresh: 0,
				webhookId: "",
				githubRepo: "semistrict/cladefs",
				githubPrNumber: 52,
				githubDeliveryId: "",
				clean: 1,
				startedAt: 1000,
				endedAt: 0,
				durationMs: 0,
				createdAt: 1000,
			},
		];

		const mkJob = (id: string, jobKey: string, name: string): CIJobRow => ({
			id,
			runId: "ci-oom-cap",
			jobKey,
			name,
			attempt: 1,
			layer: 0,
			status: "queued",
			conclusion: "",
			runsOn: "ubuntu-24.04",
			needsJson: "[]",
			matrixJson: "{}",
			workspaceId: "",
			commandId: "",
			nodeId: "",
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
			specHash: "",
			sha: "c67dc9949b",
			reusable: 1,
			reusedFromJobId: "",
			reusedFromRunId: "",
			mergeGroup: "",
			skipReason: "",
			skippedBy: "",
			skipId: "",
			startedAt: 0,
			endedAt: 0,
			durationMs: 0,
			errorMsg: "",
		});

		const jobMap = new Map<string, CIJobRow>([
			["ci-oom-cap/test-4", mkJob("ci-oom-cap/test-4", "test", "test (clippy (extra))")],
			["ci-oom-cap/test-0", mkJob("ci-oom-cap/test-0", "test", "test (unit (core))")],
			["ci-oom-cap/heavy", mkJob("ci-oom-cap/heavy", "heavy", "heavy")],
		]);

		const estimates = new Map<string, bigint>();
		const pending: Array<Promise<unknown>> = [];

		const fleetNodes = [
			{ node: { id: "ubu1", resources: { os: "linux", arch: "amd64", memoryBytes: ubu1Mem } } },
			{ node: { id: "ubu2", resources: { os: "linux", arch: "amd64", memoryBytes: ubu2Mem } } },
			{ node: { id: "mac", resources: { os: "darwin", arch: "arm64", memoryBytes: 64n << 30n } } },
		];

		const ctrl = {
			now: () => 5000,
			waitUntil: (p: Promise<unknown>) => {
				pending.push(p);
			},
			releaseWorkspace: async () => {},
			endSession: async () => {},
			commands: {
				readOutputChunks: async () => ({ chunks: [], eof: true, hasOutput: false }),
			},
			store: {
				ci: {
					dueWorkflows: () => [],
					activeRuns: () => runs,
					getRun: () => runs[0]!,
					updateRun: () => {},
					listJobs: () => [...jobMap.values()],
					updateJob: (id: string, patch: Partial<CIJobRow>) => {
						Object.assign(jobMap.get(id)!, patch);
					},
					runningJobs: () => [...jobMap.values()].filter((j) => j.status === "running"),
					recentCompletedJobCommandIds: (_p: string, _w: string, jobKey: string) =>
						jobKey === "test"
							? [
									{
										name: "test (unit (core))",
										commandId: "cmd-test0-oom",
										nodeId: "ubu1",
										errorMsg: "its VM was killed by the host's OOM killer (peak 5.9 GiB)",
									},
								]
							: jobKey === "heavy"
								? [
										{
											name: "heavy",
											commandId: "cmd-heavy-oom",
											nodeId: "ubu1",
											errorMsg: "its VM was killed by the host's OOM killer (peak 16.0 GiB)",
										},
									]
								: [],
					listRunBlobs: () => [],
					listRunJobCounts: () => new Map(),
					recentCompletedRunDurations: () => [],
					recentCompletedJobDurations: () => [],
				},
				fleet: {
					get: (id: string) => fleetNodes.find((n) => n.node.id === id),
					list: () => fleetNodes,
				},
				commands: {
					finished: (id: string) =>
						id === "cmd-test0-oom"
							? { failure: "oom", peakMemoryBytes: peak59 }
							: id === "cmd-heavy-oom"
								? { failure: "oom", peakMemoryBytes: peak16 }
								: undefined,
				},
				sessions: { touch: () => {}, start: () => {} },
				workspaces: { get: (wsId: string) => ({ id: wsId, session: `sess-${wsId}` }) },
				secrets: { valuesForProject: () => ({}) },
				daemonLogs: { log: () => {} },
			},
		} as unknown as ControllerContext;

		let wsCounter = 0;
		const ws = {
			createWhenFree: async () => ({ id: `ws-${++wsCounter}`, nodeId: "ubu1" }),
			runCommandInternal: async (req: {
				description?: string;
				estimate?: { memoryBytes?: bigint };
			}) => {
				estimates.set(req.description ?? "", req.estimate?.memoryBytes ?? 0n);
				return { id: `cmd-${wsCounter}` };
			},
		} as unknown as WorkspaceHelpers;

		const { runner } = createCIService(ctrl, ws, undefined);
		for (let i = 0; i < 3; i++) {
			await runner.tickCI();
			await Promise.all(pending.splice(0));
		}

		// Sibling leg `clippy (extra)` does not inherit `unit (core)`'s OOM escalation.
		expect(estimates.get("ci:CI/test (clippy (extra))")).toBe(peak59);
		// Low-peak (5.9 GiB) co-tenancy OOM on 18.5 GiB ubu1 escalates to 10 GiB floor, NOT 19.5 GiB.
		expect(estimates.get("ci:CI/test (unit (core))")).toBe(10n << 30n);
		// High-peak (16 GiB) OOM on 18.5 GiB ubu1 caps at 85% of ubu1's RAM (ignoring 64 GiB arm64 mac),
		// never 100% which would deadlock whenever anything holds >0 B (board #17444).
		expect(estimates.get("ci:CI/heavy")).toBe((ubu1Mem * 85n) / 100n);
	});

	it("isolates matrix legs with matrixJson from sibling leg peak memory (board #17013)", async () => {
		const ubu1Mem = 18n * (1n << 30n) + (1n << 29n);
		const ubu2Mem = 8n * (1n << 30n);
		const peak98 = 9n * (1n << 30n) + 800n * (1n << 20n);
		const run: CIRunRow = {
			id: "ci-mat-iso",
			project: "cladefs",
			repo: "cladefs",
			workflowName: "CI",
			workflowFile: ".github/workflows/ci.yml",
			workflowYaml:
				"name: CI\non: [pull_request]\njobs:\n  test:\n    runs-on: ubuntu-24.04\n    steps:\n      - run: echo ok\n",
			ref: "refs/pull/52/head",
			sha: "c67dc9949b",
			event: "pull_request",
			actor: "semistrict",
			status: "running",
			conclusion: "",
			sessionId: "ci-mat-iso",
			requestedSessionId: "",
			keepOnFail: 1,
			keepWorkspace: 0,
			extraEnvJson: "{}",
			inputsJson: "{}",
			webhookId: "",
			githubRepo: "",
			githubPrNumber: 52,
			githubDeliveryId: "",
			clean: 1,
			bundleObjectKey: "",
			source: "",
			treeSha: "",
			fresh: 0,
			startedAt: 1000,
			endedAt: 0,
			durationMs: 0,
			createdAt: 1000,
		};
		const jobMap = new Map<string, CIJobRow>([
			[
				"ci-mat-iso/test-8",
				{
					id: "ci-mat-iso/test-8",
					runId: "ci-mat-iso",
					jobKey: "test",
					name: "test (scripts)",
					attempt: 1,
					layer: 0,
					status: "queued",
					conclusion: "",
					runsOn: "ubuntu-24.04",
					needsJson: "[]",
					matrixJson: JSON.stringify({ name: "scripts", parts: "scripts" }),
					workspaceId: "",
					commandId: "",
					nodeId: "",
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
					specHash: "",
					sha: "c67dc9949b",
					reusable: 1,
					reusedFromJobId: "",
					reusedFromRunId: "",
					mergeGroup: "",
					skipReason: "",
					skippedBy: "",
					skipId: "",
					startedAt: 0,
					endedAt: 0,
					durationMs: 0,
					errorMsg: "",
				},
			],
		]);
		const estimates = new Map<string, bigint>();
		const pending: Array<Promise<unknown>> = [];
		const fleetNodes = [
			{ node: { id: "ubu1", resources: { os: "linux", arch: "amd64", memoryBytes: ubu1Mem } } },
			{ node: { id: "ubu2", resources: { os: "linux", arch: "amd64", memoryBytes: ubu2Mem } } },
		];
		const ctrl = {
			now: () => 5000,
			waitUntil: (p: Promise<unknown>) => pending.push(p),
			releaseWorkspace: async () => {},
			endSession: async () => {},
			commands: { readOutputChunks: async () => ({ chunks: [], eof: true, hasOutput: false }) },
			store: {
				ci: {
					dueWorkflows: () => [],
					activeRuns: () => [run],
					getRun: () => run,
					updateRun: () => {},
					listJobs: () => [...jobMap.values()],
					updateJob: (id: string, patch: Partial<CIJobRow>) => {
						Object.assign(jobMap.get(id)!, patch);
					},
					runningJobs: () => [...jobMap.values()].filter((j) => j.status === "running"),
					recentCompletedJobCommandIds: () => [
						{
							name: "test (clippy (core))",
							commandId: "cmd-clippy-98",
							nodeId: "ubu1",
							errorMsg: "",
						},
					],
					listRunBlobs: () => [],
					listRunJobCounts: () => new Map(),
					recentCompletedRunDurations: () => [],
					recentCompletedJobDurations: () => [],
				},
				fleet: {
					get: (id: string) => fleetNodes.find((n) => n.node.id === id),
					list: () => fleetNodes,
				},
				commands: {
					finished: (id: string) =>
						id === "cmd-clippy-98" ? { failure: "", peakMemoryBytes: peak98 } : undefined,
				},
				sessions: { touch: () => {}, start: () => {} },
				workspaces: { get: (wsId: string) => ({ id: wsId, session: `sess-${wsId}` }) },
				secrets: { valuesForProject: () => ({}) },
				daemonLogs: { log: () => {} },
			},
		} as unknown as ControllerContext;
		const ws = {
			createWhenFree: async () => ({ id: "ws-1", nodeId: "ubu2" }),
			runCommandInternal: async (req: {
				description?: string;
				estimate?: { memoryBytes?: bigint };
			}) => {
				estimates.set(req.description ?? "", req.estimate?.memoryBytes ?? 0n);
				return { id: "cmd-1" };
			},
		} as unknown as WorkspaceHelpers;

		const { runner } = createCIService(ctrl, ws, undefined);
		await runner.tickCI();
		await Promise.all(pending.splice(0));

		// `test (scripts)` must NOT inherit `test (clippy (core))`'s 9.8 GiB peak (which locks it off 8.1 GiB ubu2).
		expect(estimates.get("ci:CI/test (scripts)")).toBe(4n << 30n);
	});

	it("recovers stale tickCI and launching locks so hung calls cannot permanently stall CI dispatch", async () => {
		let nowMs = 10_000;
		const runs: CIRunRow[] = [
			{
				id: "ci-stale-lock",
				project: "cladefs",
				workflowName: "CI",
				workflowFile: ".github/workflows/ci.yml",
				workflowYaml:
					"name: CI\njobs:\n  a:\n    runs-on: ubuntu-24.04\n    steps:\n      - run: echo a\n",
				repo: "cladefs",
				ref: "refs/heads/main",
				sha: "deadbeef",
				event: "pull_request",
				actor: "ramon",
				status: "running",
				conclusion: "",
				sessionId: "sess-stale",
				requestedSessionId: "",
				keepWorkspace: 0,
				keepOnFail: 0,
				extraEnvJson: "{}",
				inputsJson: "{}",
				bundleObjectKey: "",
				source: "",
				treeSha: "",
				fresh: 0,
				webhookId: "",
				githubRepo: "semistrict/cladefs",
				githubPrNumber: 54,
				githubDeliveryId: "",
				clean: 1,
				startedAt: 1000,
				endedAt: 0,
				durationMs: 0,
				createdAt: 1000,
			},
		];
		const jobMap = new Map<string, CIJobRow>([
			[
				"ci-stale-lock/a",
				{
					id: "ci-stale-lock/a",
					runId: "ci-stale-lock",
					jobKey: "a",
					name: "a",
					attempt: 1,
					layer: 0,
					status: "queued",
					conclusion: "",
					runsOn: "ubuntu-24.04",
					needsJson: "[]",
					matrixJson: "{}",
					workspaceId: "",
					commandId: "",
					nodeId: "",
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
					specHash: "",
					sha: "deadbeef",
					reusable: 1,
					reusedFromJobId: "",
					reusedFromRunId: "",
					mergeGroup: "",
					skipReason: "",
					skippedBy: "",
					skipId: "",
					startedAt: 0,
					endedAt: 0,
					durationMs: 0,
					errorMsg: "",
				},
			],
		]);

		let createAttempts = 0;
		const pending: Array<Promise<unknown>> = [];
		const warnings: string[] = [];

		const ctrl = {
			now: () => nowMs,
			waitUntil: (p: Promise<unknown>) => {
				pending.push(p);
			},
			releaseWorkspace: async () => {},
			endSession: async () => {},
			commands: {
				readOutputChunks: async () => ({ chunks: [], eof: true, hasOutput: false }),
			},
			store: {
				ci: {
					dueWorkflows: () => [],
					activeRuns: () => runs,
					getRun: () => runs[0]!,
					updateRun: () => {},
					listJobs: () => [...jobMap.values()],
					updateJob: (id: string, patch: Partial<CIJobRow>) => {
						Object.assign(jobMap.get(id)!, patch);
					},
					runningJobs: () => [...jobMap.values()].filter((j) => j.status === "running"),
					recentCompletedJobCommandIds: () => [],
					listRunBlobs: () => [],
					listRunJobCounts: () => new Map(),
					recentCompletedRunDurations: () => [],
					recentCompletedJobDurations: () => [],
				},
				fleet: { get: () => undefined, list: () => [] },
				commands: { finished: () => undefined },
				sessions: { touch: () => {}, start: () => {} },
				workspaces: { get: (wsId: string) => ({ id: wsId, session: `sess-${wsId}` }) },
				secrets: { valuesForProject: () => ({}) },
				daemonLogs: {
					log: (_lvl: unknown, msg: string) => {
						warnings.push(msg);
					},
				},
			},
		} as unknown as ControllerContext;

		const ws = {
			createWhenFree: async () => {
				createAttempts++;
				if (createAttempts === 1) {
					return await new Promise<never>(() => {});
				}
				return { id: "ws-recovered", nodeId: "ubu1" };
			},
			runCommandInternal: async () => ({ id: "cmd-recovered" }),
		} as unknown as WorkspaceHelpers;

		const { runner } = createCIService(ctrl, ws, undefined);
		await runner.tickCI();
		expect(createAttempts).toBe(1);
		expect(jobMap.get("ci-stale-lock/a")?.status).toBe("queued");

		nowMs += 30_000;
		await runner.tickCI();
		expect(createAttempts).toBe(1);

		nowMs += 130_000;
		await runner.tickCI();
		await pending[pending.length - 1];
		expect(createAttempts).toBe(2);
		expect(warnings).toContain("expired stale CI launching guard");
		expect(jobMap.get("ci-stale-lock/a")).toMatchObject({
			status: "running",
			commandId: "cmd-recovered",
		});
	});

	it("injects GITHUB_TOKEN into CI job spec secrets for trusted runs and omits it for fork PRs (board #17232)", async () => {
		const runNormal: CIRunRow = {
			id: "ci-tok-normal",
			project: "cladefs",
			repo: "cladefs",
			workflowName: "CI",
			workflowFile: ".github/workflows/ci.yml",
			workflowYaml:
				"name: CI\njobs:\n  fwd:\n    runs-on: ubuntu-latest\n    steps:\n      - run: echo ok\n",
			ref: "refs/pull/76/head",
			sha: "9c8f719fc376",
			treeSha: "",
			event: "pull_request",
			actor: "ramon",
			status: "running",
			conclusion: "",
			sessionId: "sess-tok-normal",
			requestedSessionId: "",
			keepWorkspace: 0,
			keepOnFail: 0,
			extraEnvJson: JSON.stringify({ GITHUB_PR_IS_FORK: "false" }),
			inputsJson: "{}",
			bundleObjectKey: "",
			source: "",
			fresh: 0,
			webhookId: "",
			githubRepo: "semistrict/cladefs",
			githubPrNumber: 76,
			githubDeliveryId: "",
			clean: 1,
			startedAt: 1000,
			endedAt: 0,
			durationMs: 0,
			createdAt: 1000,
		};
		const runFork: CIRunRow = {
			...runNormal,
			id: "ci-tok-fork",
			sessionId: "sess-tok-fork",
			extraEnvJson: JSON.stringify({ GITHUB_PR_IS_FORK: "true" }),
		};
		const runs = [runNormal, runFork];
		const baseJob: CIJobRow = {
			id: "ci-tok-normal/fwd",
			runId: "ci-tok-normal",
			jobKey: "fwd",
			name: "firecracker-forward",
			attempt: 1,
			layer: 0,
			status: "queued",
			conclusion: "",
			runsOn: "ubuntu-latest",
			needsJson: "[]",
			matrixJson: "{}",
			workspaceId: "",
			commandId: "",
			nodeId: "",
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
			specHash: "",
			sha: "9c8f719fc376",
			reusable: 1,
			reusedFromJobId: "",
			reusedFromRunId: "",
			mergeGroup: "",
			skipReason: "",
			skippedBy: "",
			skipId: "",
			startedAt: 0,
			endedAt: 0,
			durationMs: 0,
			errorMsg: "",
		};
		const jobMap = new Map<string, CIJobRow>([
			["ci-tok-normal/fwd", { ...baseJob }],
			["ci-tok-fork/fwd", { ...baseJob, id: "ci-tok-fork/fwd", runId: "ci-tok-fork" }],
		]);

		const pending: Promise<unknown>[] = [];
		const launchedSpecs = new Map<string, Record<string, unknown>>();
		const ctrl = {
			orgId: "default",
			clusterId: "cluster-1",
			now: () => 2000,
			waitUntil: (p: Promise<unknown>) => pending.push(p),
			scheduleAlarm: () => {},
			store: {
				meta: { get: () => undefined },
				projects: {
					tryGet: () => ({
						name: "cladefs",
						repos: [{ name: "cladefs", url: "https://github.com/semistrict/cladefs.git" }],
					}),
				},
				gitCredentials: {
					byHost: (host: string) =>
						host === "github.com"
							? [
									{
										cred: {
											name: "github",
											host: "github.com",
											apiUrl: "",
											repos: ["semistrict/*"],
										},
										secret: { token: "ghs_org_token_secret" },
									},
								]
							: [],
				},
				ci: {
					dueWorkflows: () => [],
					activeRuns: () => runs,
					getRun: (id: string) => runs.find((r) => r.id === id)!,
					updateRun: () => {},
					listJobs: (runId: string) => [...jobMap.values()].filter((j) => j.runId === runId),
					updateJob: (id: string, patch: Partial<CIJobRow>) => {
						Object.assign(jobMap.get(id)!, patch);
					},
					runningJobs: () => [...jobMap.values()].filter((j) => j.status === "running"),
					recentCompletedJobCommandIds: () => [],
					listRunBlobs: () => [],
					listRunJobCounts: () => new Map(),
					recentCompletedRunDurations: () => [],
					recentCompletedJobDurations: () => [],
					listWebhooks: () => [],
				},
				fleet: { get: () => undefined, list: () => [] },
				commands: { finished: () => undefined },
				sessions: { touch: () => {}, start: () => {} },
				workspaces: { get: (wsId: string) => ({ id: wsId, session: `sess-${wsId}` }) },
				secrets: { valuesForProject: () => ({}) },
				daemonLogs: { log: () => {} },
			},
		} as unknown as ControllerContext;

		const ws = {
			createWhenFree: async () => ({ id: `ws-${launchedSpecs.size + 1}`, nodeId: "ubu1" }),
			runCommandInternal: async (req: { env?: string[] }) => {
				const specEnv = (req.env ?? []).find((e) => e.startsWith("HOTBED_CI_JOB_SPEC=")) ?? "";
				const spec = JSON.parse(atob(specEnv.slice("HOTBED_CI_JOB_SPEC=".length))) as Record<
					string,
					unknown
				>;
				launchedSpecs.set(String(spec.job_id), spec);
				return { id: `cmd-${launchedSpecs.size}` };
			},
		} as unknown as WorkspaceHelpers;

		const { runner } = createCIService(ctrl, ws, undefined);
		await runner.tickCI();
		await Promise.all(pending.splice(0));

		expect(launchedSpecs.get("ci-tok-normal/fwd")?.secrets).toEqual({
			GITHUB_TOKEN: "ghs_org_token_secret",
		});
		expect(launchedSpecs.get("ci-tok-fork/fwd")?.secrets).toBeUndefined();
	});

	it("trims single outlier peaks, ages out superseded OOMs after 2 clean runs, and caps auto --mem below 100% of largest node (board #17444)", async () => {
		const vultrMem = 40n * (1n << 30n) + 300n * (1n << 20n); // ~40.3 GiB
		const run: CIRunRow = {
			id: "ci-17444",
			project: "cladefs",
			repo: "cladefs",
			workflowName: "CI",
			workflowFile: ".github/workflows/ci.yml",
			workflowYaml:
				"name: CI\non: [pull_request]\njobs:\n  scripts:\n    runs-on: ubuntu-24.04\n    steps:\n      - run: echo ok\n  recovered:\n    runs-on: ubuntu-24.04\n    steps:\n      - run: echo ok\n  giant:\n    runs-on: ubuntu-24.04\n    steps:\n      - run: echo ok\n",
			ref: "refs/pull/102/head",
			sha: "abcdef1234",
			event: "pull_request",
			actor: "semistrict",
			status: "running",
			conclusion: "",
			sessionId: "ci-17444",
			requestedSessionId: "",
			keepOnFail: 1,
			keepWorkspace: 0,
			extraEnvJson: "{}",
			inputsJson: "{}",
			webhookId: "",
			githubRepo: "",
			githubPrNumber: 102,
			githubDeliveryId: "",
			clean: 1,
			bundleObjectKey: "",
			source: "",
			treeSha: "",
			fresh: 0,
			startedAt: 1000,
			endedAt: 0,
			durationMs: 0,
			createdAt: 1000,
		};
		const makeJob = (jobKey: string): CIJobRow => ({
			id: `ci-17444/${jobKey}`,
			runId: "ci-17444",
			jobKey,
			name: jobKey,
			matrixJson: "{}",
			needsJson: "[]",
			layer: 0,
			runsOn: "ubuntu-24.04",
			specHash: `hash-${jobKey}`,
			status: "queued",
			conclusion: "",
			attempt: 1,
			nodeId: "",
			workspaceId: "",
			commandId: "",
			reusedFromJobId: "",
			reusedFromRunId: "",
			reusable: 1,
			keepWorkspace: 0,
			skipId: "",
			skipReason: "",
			skippedBy: "",
			stepsJson: "[]",
			outputsJson: "{}",
			errorMsg: "",
			summary: "",
			logObjectKey: "",
			logBytesRaw: 0,
			logExpiresAt: 0,
			startedAt: 0,
			endedAt: 0,
			durationMs: 0,
			annotationsJson: "[]",
			githubCheckRunId: "",
			sha: "abcdef1234",
			mergeGroup: "",
			overridesJson: "{}",
		});
		const jobMap = new Map<string, CIJobRow>([
			["ci-17444/scripts", makeJob("scripts")],
			["ci-17444/recovered", makeJob("recovered")],
			["ci-17444/giant", makeJob("giant")],
		]);
		const estimates = new Map<string, bigint>();
		const pending: Promise<unknown>[] = [];
		const fleetNodes = [
			{
				node: {
					id: "vultr-1",
					resources: { os: "linux", arch: "amd64", memoryBytes: vultrMem },
				},
			},
		];
		const ctrl = {
			now: () => 5000,
			waitUntil: (p: Promise<unknown>) => pending.push(p),
			withOnline: (nr: unknown) => ({ ...(nr as object), online: true }),
			store: {
				projects: { get: () => ({ id: "p1", name: "cladefs", repos: ["cladefs"] }) },
				ci: {
					dueWorkflows: () => [],
					activeRuns: () => [run],
					runningJobs: () => [],
					listJobs: () => [...jobMap.values()],
					getJob: (id: string) => jobMap.get(id),
					updateJob: (id: string, patch: Partial<CIJobRow>) => {
						const j = jobMap.get(id);
						if (j) Object.assign(j, patch);
					},
					updateRun: () => {},
					findReusableJob: () => null,
					findMatchingSkip: () => null,
					recentCompletedJobCommandIds: (_p: string, _w: string, jobKey: string) => {
						if (jobKey === "scripts") {
							// 2 normal runs (~5 GiB) + 1 single poisoned 33.8 GiB outlier -> trimmed to 5.2 GiB.
							return [
								{ name: "scripts", commandId: "s-1", nodeId: "vultr-1", errorMsg: "" },
								{ name: "scripts", commandId: "s-2", nodeId: "vultr-1", errorMsg: "" },
								{ name: "scripts", commandId: "s-outlier", nodeId: "vultr-1", errorMsg: "" },
							];
						}
						if (jobKey === "recovered") {
							// 2 consecutive clean runs (~6 GiB) supersede an older OOM -> no 1.5x escalation.
							return [
								{ name: "recovered", commandId: "r-clean-1", nodeId: "vultr-1", errorMsg: "" },
								{ name: "recovered", commandId: "r-clean-2", nodeId: "vultr-1", errorMsg: "" },
								{
									name: "recovered",
									commandId: "r-old-oom",
									nodeId: "vultr-1",
									errorMsg: "killed by the OOM killer",
								},
							];
						}
						if (jobKey === "giant") {
							// Even a recent 38 GiB OOM on a 40.3 GiB Vultr node caps at 24 GiB (never 40.3 GiB).
							return [
								{
									name: "giant",
									commandId: "g-oom",
									nodeId: "vultr-1",
									errorMsg: "killed by the OOM killer",
								},
							];
						}
						return [];
					},
					listRunBlobs: () => [],
					listRunJobCounts: () => new Map(),
					recentCompletedRunDurations: () => [],
					recentCompletedJobDurations: () => [],
				},
				fleet: {
					get: (id: string) => fleetNodes.find((n) => n.node.id === id),
					list: () => fleetNodes,
				},
				commands: {
					finished: (id: string) => {
						const table: Record<string, { failure?: string; peakMemoryBytes: bigint }> = {
							"s-1": { peakMemoryBytes: 5n << 30n },
							"s-2": { peakMemoryBytes: (5n << 30n) + (200n << 20n) },
							"s-outlier": { peakMemoryBytes: 34n << 30n },
							"r-clean-1": { peakMemoryBytes: 6n << 30n },
							"r-clean-2": { peakMemoryBytes: (6n << 30n) + (100n << 20n) },
							"r-old-oom": { failure: "oom", peakMemoryBytes: 20n << 30n },
							"g-oom": { failure: "oom", peakMemoryBytes: 38n << 30n },
						};
						return table[id];
					},
				},
				sessions: { touch: () => {}, start: () => {} },
				workspaces: { get: (wsId: string) => ({ id: wsId, session: `sess-${wsId}` }) },
				secrets: { valuesForProject: () => ({}) },
				daemonLogs: { log: () => {} },
			},
		} as unknown as ControllerContext;

		let wsCounter = 0;
		const ws = {
			createWhenFree: async () => ({ id: `ws-${++wsCounter}`, nodeId: "vultr-1" }),
			runCommandInternal: async (req: {
				description?: string;
				estimate?: { memoryBytes?: bigint };
			}) => {
				estimates.set(req.description ?? "", req.estimate?.memoryBytes ?? 0n);
				return { id: `cmd-${wsCounter}` };
			},
		} as unknown as WorkspaceHelpers;

		const { runner } = createCIService(ctrl, ws, undefined);
		await runner.tickCI();
		await Promise.all(pending.splice(0));

		// Outlier 34 GiB trimmed to second-highest (5.2 GiB).
		expect(estimates.get("ci:CI/scripts")).toBe((5n << 30n) + (200n << 20n));
		// Superseded old OOM does not escalate; second-highest peak is 6.1 GiB.
		expect(estimates.get("ci:CI/recovered")).toBe((6n << 30n) + (100n << 20n));
		// Recent giant OOM caps at 24 GiB ceiling (well below 40.3 GiB Vultr RAM).
		expect(estimates.get("ci:CI/giant")).toBe(24n << 30n);
	});
});

describe("CI job whose workspace is released under it before it starts", () => {
	// ci-588d69f5/firecracker-forward failed with only "workspace yt2sqp6y was
	// released" and no log: its relaunch reused a session ID (the cut dropped
	// its random suffix), fell back to the run's session, and a sibling job's
	// --fresh placement there released its workspace as the worker made it.

	it("gives every launch a session of its own that keeps its random suffix and fits", () => {
		const id = jobSessionId("ci-588d69f5", "firecracker-forward", "abc123");
		expect(id).toBe("ci-588d69f5-firecracker-f-abc123");
		expect(id.length).toBeLessThanOrEqual(32);
		const ids = new Set(
			Array.from({ length: 50 }, () => jobSessionId("ci-588d69f5", "firecracker-forward")),
		);
		expect(ids.size).toBe(50);
		for (const other of ids) expect(other).not.toBe("ci-588d69f5");
		expect(jobSessionId("ci-1", "Build (linux, x86_64)", "ff00aa")).toBe(
			"ci-1-build-linux-x86-64-ff00aa",
		);
	});

	/** How a launch's workspace is lost: as the worker makes it, or before its command reaches the worker. */
	type Loss = "create" | "command" | "none";

	function launchHarness(losses: Loss[]) {
		const run = mkRun("ci-588d69f5", 1000);
		const job = mkJob(run.id, "firecracker-forward", "queued", 1);
		const jobs = new Map([[job.id, { ...job }]]);
		const sessions: string[] = [];
		const ended: Array<{ id: string; reason: string }> = [];
		const rows = new Map<string, WorkspaceRow>();
		const pending: Array<Promise<unknown>> = [];
		let now = 10_000;
		let launches = 0;

		const replace = (row: WorkspaceRow) => {
			row.released = true;
			row.releasedReason = `a --fresh placement in session ${run.sessionId} replaced it`;
		};
		const ctrl = {
			now: () => now,
			waitUntil: (p: Promise<unknown>) => pending.push(p),
			releaseWorkspace: async (id: string, reason: string) => {
				const row = rows.get(id)!;
				if (!row.released) {
					row.released = true;
					row.releasedReason = reason;
				}
			},
			endSession: async (id: string, reason: string) => {
				ended.push({ id, reason });
			},
			commands: {
				readOutputChunks: async () => ({ chunks: [], eof: true, hasOutput: false }),
			},
			store: {
				ci: {
					dueWorkflows: () => [],
					activeRuns: () => [run],
					getRun: () => run,
					updateRun: (_id: string, patch: Partial<CIRunRow>) => Object.assign(run, patch),
					getJob: (id: string) => jobs.get(id)!,
					listJobs: (runId: string) => [...jobs.values()].filter((j) => j.runId === runId),
					updateJob: (id: string, patch: Partial<CIJobRow>) => Object.assign(jobs.get(id)!, patch),
					runningJobs: () => [...jobs.values()].filter((j) => j.status === "running"),
					listRunBlobs: () => [],
					listRunJobCounts: () => new Map(),
					recentCompletedRunDurations: () => [],
					recentCompletedJobDurations: () => [],
				},
				commands: { finished: () => undefined },
				sessions: {
					touch: () => {},
					start: (id: string) => {
						if (sessions.includes(id) || id === run.sessionId) {
							throw hotbedError(ErrorCode.Conflict, `a session called ${id} exists`);
						}
						sessions.push(id);
					},
				},
				workspaces: {
					get: (id: string) => {
						const row = rows.get(id);
						if (!row) throw hotbedError(ErrorCode.NotFound, `no workspace ${id}`);
						return row;
					},
				},
				secrets: { valuesForProject: () => ({}) },
				daemonLogs: { log: () => {} },
			},
		} as unknown as ControllerContext;

		const ws = {
			createWhenFree: async (
				req: { sessionId: string },
				{ lazySession }: { lazySession?: { ensure: () => unknown } } = {},
			) => {
				launches++;
				lazySession?.ensure();
				const id = `ws-${launches}`;
				const row: WorkspaceRow = {
					id,
					session: req.sessionId,
					node: "node-1",
					agent: "",
					released: false,
					releasedReason: "",
					throwaway: false,
				};
				rows.set(id, row);
				if (losses[launches - 1] === "create") {
					replace(row);
					throw workspaceReleasedError(row);
				}
				return { id, nodeId: "node-1" };
			},
			runCommandInternal: async (req: { workspaceId: string }) => {
				if (losses[launches - 1] === "command") {
					// Released on the controller and reaped by the worker before the
					// command reached it: the worker answers with its own NotFound.
					replace(rows.get(req.workspaceId)!);
					throw hotbedError(ErrorCode.NotFound, `no workspace ${req.workspaceId} on this node`);
				}
				return { id: `cmd-${launches}` };
			},
		} as unknown as WorkspaceHelpers;

		const { runner } = createCIService(ctrl, ws, undefined);
		return {
			run,
			job: () => jobs.get(job.id)!,
			sessions,
			ended,
			launches: () => launches,
			/** Ticks once the job's retry backoff has passed. */
			tick: async () => {
				now += 60_000;
				await runner.tickCI();
				await Promise.all(pending.splice(0));
			},
		};
	}

	it("launches a job again in a new session when its workspace is released as it is made", async () => {
		const h = launchHarness(["create", "none"]);
		await h.tick();
		expect(h.job().status).toBe("queued");
		expect(h.job().errorMsg).toBe(
			`workspace ws-1 was released: a --fresh placement in session ci-588d69f5 replaced it; launching again (1 of ${MAX_LOST_WORKSPACE_LAUNCHES - 1} relaunches)`,
		);
		expect(h.ended).toEqual([
			{ id: h.sessions[0], reason: "CI job's workspace was released before it started" },
		]);

		await h.tick();
		expect(h.job().status).toBe("running");
		expect(h.job().workspaceId).toBe("ws-2");
		expect(h.job().errorMsg).toBe("");
		expect(h.launches()).toBe(2);
		expect(new Set(h.sessions).size).toBe(2);
		expect(h.sessions).not.toContain(h.run.sessionId);
	});

	it("tells a workspace reaped before its command reached the worker apart from a failure of the job", async () => {
		const h = launchHarness(["command", "none"]);
		await h.tick();
		expect(h.job().status).toBe("queued");
		expect(h.job().errorMsg).toMatch(
			/^workspace ws-1 was released: a --fresh placement .* launching again/,
		);
		await h.tick();
		expect(h.job().status).toBe("running");
	});

	it("fails as an infrastructure error, naming the release, once every launch lost its workspace", async () => {
		const h = launchHarness(Array<Loss>(MAX_LOST_WORKSPACE_LAUNCHES).fill("create"));
		for (let i = 0; i < MAX_LOST_WORKSPACE_LAUNCHES; i++) await h.tick();
		expect(h.launches()).toBe(MAX_LOST_WORKSPACE_LAUNCHES);
		expect(h.job().status).toBe("completed");
		expect(h.job().conclusion).toBe("failure");
		expect(h.job().errorMsg).toBe(
			`infrastructure error, not the job's: workspace ws-${MAX_LOST_WORKSPACE_LAUNCHES} was released: a --fresh placement in session ci-588d69f5 replaced it (each of its ${MAX_LOST_WORKSPACE_LAUNCHES} launches lost its workspace before it started)`,
		);
	});

	it("does not create or end a session when createWhenFree rejects with NodesBusy", async () => {
		const started: string[] = [];
		const ended: Array<{ id: string; reason: string }> = [];
		const pending: Promise<unknown>[] = [];
		let busyCalls = 0;
		const run = mkRun("ci-busy-1", 1000);
		const job = mkJob(run.id, "soak", "queued", 1);
		const jobs = new Map([[job.id, { ...job }]]);
		let now = 10_000;
		const ctrl = {
			clusterId: "test-cluster",
			now: () => now,
			waitUntil: (p: Promise<unknown>) => pending.push(p),
			scheduleAlarm: () => {},
			releaseWorkspace: async () => {},
			endSession: async (id: string, reason: string) => {
				ended.push({ id, reason });
			},
			commands: { readOutputChunks: async () => ({ chunks: [], eof: true, hasOutput: false }) },
			store: {
				meta: { get: () => undefined },
				projects: {
					get: () => ({ name: "cladefs", repos: ["https://github.com/semistrict/cladefs.git"] }),
					listRepos: () => [{ id: "cladefs", url: "https://github.com/semistrict/cladefs.git" }],
				},
				ci: {
					dueWorkflows: () => [],
					activeRuns: () => [run],
					getRun: () => run,
					tryGetRun: () => run,
					listJobs: () => [...jobs.values()],
					getJob: (id: string) => jobs.get(id)!,
					updateJob: (id: string, patch: Partial<CIJobRow>) => {
						Object.assign(jobs.get(id)!, patch);
					},
					updateRun: (_id: string, patch: Partial<CIRunRow>) => {
						Object.assign(run, patch);
					},
					runningJobs: () => [...jobs.values()].filter((j) => j.status === "running"),
					listRunBlobs: () => [],
					listRunJobCounts: () => new Map(),
					recentCompletedRunDurations: () => [],
					recentCompletedJobDurations: () => [],
					recentJobMemoryBytes: () => 0n,
					findReusableAttempt: () => null,
					findJobSkip: () => null,
					tryGetWebhook: () => null,
					listWebhooks: () => [],
				},
				commands: { finished: () => undefined },
				sessions: {
					touch: () => {},
					start: (id: string) => {
						started.push(id);
					},
				},
				workspaces: { get: () => null },
				secrets: { valuesForProject: () => ({}) },
				daemonLogs: { log: () => {} },
			},
		} as unknown as ControllerContext;
		const ws = {
			createWhenFree: async () => {
				busyCalls++;
				throw hotbedError(ErrorCode.NodesBusy, "all eligible nodes are currently full", {
					retryable: true,
				});
			},
			runCommandInternal: async () => ({ id: "cmd-never" }),
		} as unknown as WorkspaceHelpers;

		const { runner } = createCIService(ctrl, ws, undefined);
		for (let i = 0; i < 3; i++) {
			now += 180_000;
			await runner.tickCI();
			await Promise.all(pending.splice(0));
		}
		expect(busyCalls).toBe(3);
		expect(started).toEqual([]);
		expect(ended).toEqual([]);
		expect(jobs.get(job.id)!.status).toBe("queued");
	});
});

describe("workflow_dispatch inputs (#17510)", () => {
	const huntYaml = `name: Hunt
on:
  schedule:
    - cron: '0 3 * * *'
  workflow_dispatch:
    inputs:
      cladefsd:
        description: "cladefsd's compromised VM process"
        type: boolean
        default: true
      fuzz:
        description: "deep fuzzing"
        type: boolean
        default: false
      omitted_bool:
        type: boolean
      retries:
        type: number
        default: 5
      mode:
        type: choice
        options: [smoke, hotbed]
        default: smoke
      scale:
        type: string
        default: ''
jobs:
  cladefsd:
    if: github.event_name == 'schedule' || inputs.cladefsd
    runs-on: ubuntu-24.04
    steps:
      - run: echo cladefsd
  fuzz:
    if: github.event_name == 'schedule' || inputs.fuzz
    runs-on: ubuntu-24.04
    steps:
      - run: echo fuzz
`;

	it("parses typed defaults, coerces --input overrides, and rejects invalid inputs", async () => {
		const plan = parseWorkflowPlan(huntYaml, "hunt.yml");
		expect(defaultWorkflowDispatchInputs(plan)).toEqual({
			cladefsd: true,
			fuzz: false,
			omitted_bool: false,
			retries: 5,
			mode: "smoke",
			scale: "",
		});

		const defaults = resolveWorkflowDispatchInputs(plan, "workflow_dispatch", []);
		expect(defaults.hasCustomInputs).toBe(false);
		expect(defaults.inputs).toEqual({
			cladefsd: true,
			fuzz: false,
			omitted_bool: false,
			retries: 5,
			mode: "smoke",
			scale: "",
		});

		const overridden = resolveWorkflowDispatchInputs(plan, "workflow_dispatch", [
			"CLADEFSD=false",
			"fuzz=true",
			"retries=12",
			"mode=hotbed",
			"scale=nightly",
		]);
		expect(overridden.hasCustomInputs).toBe(true);
		expect(overridden.inputs).toEqual({
			cladefsd: false,
			fuzz: true,
			omitted_bool: false,
			retries: 12,
			mode: "hotbed",
			scale: "nightly",
		});

		expect(resolveWorkflowDispatchInputs(plan, "schedule", [])).toEqual({
			inputs: {},
			hasCustomInputs: false,
		});
		expect(() => resolveWorkflowDispatchInputs(plan, "schedule", ["cladefsd=false"])).toThrow(
			/only supported for workflow_dispatch/,
		);
		expect(() => resolveWorkflowDispatchInputs(plan, "workflow_dispatch", ["unknown=1"])).toThrow(
			/unknown workflow_dispatch input "unknown"/,
		);
		expect(() =>
			resolveWorkflowDispatchInputs(plan, "workflow_dispatch", ["cladefsd=maybe"]),
		).toThrow(/invalid boolean value/);
		expect(() => resolveWorkflowDispatchInputs(plan, "workflow_dispatch", ["retries=nan"])).toThrow(
			/invalid number value/,
		);
		expect(() => resolveWorkflowDispatchInputs(plan, "workflow_dispatch", ["mode=bogus"])).toThrow(
			/invalid choice/,
		);

		// Required input without default must fail if omitted and succeed when passed.
		const reqPlan = parseWorkflowPlan(
			`name: Req
on:
  workflow_dispatch:
    inputs:
      target:
        required: true
        type: string
jobs:
  a:
    runs-on: ubuntu-24.04
    steps:
      - run: echo ok
`,
			"req.yml",
		);
		expect(() => resolveWorkflowDispatchInputs(reqPlan, "workflow_dispatch", [])).toThrow(
			/missing required workflow_dispatch input "target"/,
		);
		expect(
			resolveWorkflowDispatchInputs(reqPlan, "workflow_dispatch", ["target=prod"]).inputs,
		).toEqual({
			target: "prod",
		});
	});

	it("evaluates job if: against typed defaults/--input overrides and forwards inputs in HOTBED_CI_JOB_SPEC", async () => {
		const runs = new Map<string, CIRunRow>();
		const jobs = new Map<string, CIJobRow>();
		const launchedSpecs = new Map<string, Record<string, unknown>>();
		const pending: Promise<unknown>[] = [];
		let now = 10_000;

		const ctrl = {
			clusterId: "test-cluster",
			now: () => now,
			waitUntil: (p: Promise<unknown>) => pending.push(p),
			scheduleAlarm: () => {},
			releaseWorkspace: async () => {},
			endSession: async () => {},
			commands: {
				readOutputChunks: async () => ({ chunks: [], eof: true, hasOutput: false }),
			},
			withOnline: (nr: unknown) => ({ ...(nr as object), online: true }),
			store: {
				projects: {
					get: () => ({ id: "p1", name: "cladefs", repos: ["cladefs"] }),
					tryGet: () => ({ id: "p1", name: "cladefs", repos: ["cladefs"] }),
					findByRepo: () => undefined,
					listRepos: () => [],
				},
				repos: {
					tryGet: () => ({ name: "cladefs", url: "https://github.com/semistrict/cladefs.git" }),
				},
				sessions: {
					tryGet: () => undefined,
					start: () => {},
					touch: () => {},
				},
				fleet: {
					list: () => [
						{
							node: {
								id: "vultr-1",
								resources: { os: "linux", arch: "amd64", memoryBytes: 32n * (1n << 30n) },
							},
						},
					],
					get: () => undefined,
					isMember: () => true,
				},
				commands: { tryGet: () => undefined, finished: () => undefined },
				workspaces: {
					tryGet: () => undefined,
					get: (wsId: string) => ({ id: wsId, session: `sess-${wsId}` }),
				},
				secrets: { valuesForProject: () => ({}) },
				meta: { get: () => undefined },
				gitCredentials: { list: () => [] },
				ci: {
					dueWorkflows: () => [],
					insertRun: (r: CIRunRow) => {
						runs.set(r.id, r);
					},
					updateRun: (id: string, patch: Partial<CIRunRow>) => {
						const cur = runs.get(id);
						if (cur) runs.set(id, { ...cur, ...patch });
					},
					getRun: (id: string) => runs.get(id)!,
					getJob: (id: string) => jobs.get(id)!,
					activeRuns: () => [...runs.values()].filter((r) => r.status === "running"),
					listActiveRuns: () => [...runs.values()].filter((r) => r.status === "running"),
					runningJobs: () => [...jobs.values()].filter((j) => j.status === "running"),
					listRunBlobs: () => [],
					recentCompletedRunDurations: () => [],
					recentCompletedJobDurations: () => [],
					upsertJob: (j: CIJobRow) => {
						jobs.set(j.id, j);
					},
					updateJob: (id: string, patch: Partial<CIJobRow>) => {
						const cur = jobs.get(id);
						if (cur) jobs.set(id, { ...cur, ...patch });
					},
					listJobs: (runId: string) => [...jobs.values()].filter((j) => j.runId === runId),
					listRunJobCounts: (runIds: string[]) => {
						const out = new Map<
							string,
							{
								total: number;
								completed: number;
								running: number;
								failed: number;
								reused: number;
								skipped: number;
							}
						>();
						for (const id of runIds) {
							const rj = [...jobs.values()].filter((j) => j.runId === id);
							out.set(id, {
								total: rj.length,
								completed: rj.filter((j) => j.status === "completed").length,
								running: rj.filter((j) => j.status === "running").length,
								failed: rj.filter((j) => j.conclusion === "failure").length,
								reused: 0,
								skipped: rj.filter((j) => j.conclusion === "skipped").length,
							});
						}
						return out;
					},
					listDueWorkflows: () => [],
					listDueWebhooks: () => [],
					recentCompletedJobCommandIds: () => [],
					listJobMemoryPeaks: () => [],
					listBlobs: () => [],
					findMatchingSkips: () => [],
					findReusablePassingJob: () => undefined,
				},
				daemonLogs: { log: () => {} },
			},
		} as unknown as ControllerContext;

		const ws = {
			createWhenFree: async () => ({ id: `ws-${launchedSpecs.size + 1}`, nodeId: "vultr-1" }),
			runCommandInternal: async (req: { env?: string[] }) => {
				const specEnv = (req.env ?? []).find((e) => e.startsWith("HOTBED_CI_JOB_SPEC=")) ?? "";
				const spec = JSON.parse(atob(specEnv.slice("HOTBED_CI_JOB_SPEC=".length))) as Record<
					string,
					unknown
				>;
				launchedSpecs.set(String(spec.job_id), spec);
				return { id: `cmd-${launchedSpecs.size}` };
			},
		} as unknown as WorkspaceHelpers;

		const { impl, runner } = createCIService(ctrl, ws, undefined);
		const ctx = {
			values: createContextValues().set(CALLER_KEY, {
				role: "owner",
				nodeId: "",
				hostname: "mac",
				login: "ramon",
				userId: "u1",
				orgId: "org1",
				orgRole: "owner",
				authMethod: "bearer",
			}),
		} as unknown as Parameters<typeof impl.startCIRun>[1];

		// Default dispatch: cladefsd=true runs, fuzz=false skips.
		const runDefault = await impl.startCIRun(
			create(StartCIRunRequestSchema, {
				project: "cladefs",
				repo: "cladefs",
				workflowYaml: huntYaml,
				workflowFile: ".github/workflows/hunt.yml",
				event: "workflow_dispatch",
			}),
			ctx,
		);
		await Promise.all(pending.splice(0));
		await runner.tickCI();
		await Promise.all(pending.splice(0));

		expect(jobs.get(`${runDefault.id}/cladefsd`)?.status).toBe("running");
		expect(jobs.get(`${runDefault.id}/fuzz`)?.conclusion).toBe("skipped");
		const defaultSpec = launchedSpecs.get(`${runDefault.id}/cladefsd`)!;
		expect(defaultSpec.inputs).toEqual({
			cladefsd: true,
			fuzz: false,
			omitted_bool: false,
			retries: 5,
			mode: "smoke",
			scale: "",
		});
		expect(defaultSpec.event_payload).toEqual({
			inputs: {
				cladefsd: "true",
				fuzz: "false",
				omitted_bool: "false",
				retries: "5",
				mode: "smoke",
				scale: "",
			},
		});

		// Overridden dispatch: cladefsd=false skips, fuzz=true runs with typed overrides.
		const runOverride = await impl.startCIRun(
			create(StartCIRunRequestSchema, {
				project: "cladefs",
				repo: "cladefs",
				workflowYaml: huntYaml,
				workflowFile: ".github/workflows/hunt.yml",
				event: "workflow_dispatch",
				inputs: ["cladefsd=false", "fuzz=true", "mode=hotbed"],
			}),
			ctx,
		);
		await Promise.all(pending.splice(0));
		await runner.tickCI();
		await Promise.all(pending.splice(0));

		expect(jobs.get(`${runOverride.id}/cladefsd`)?.conclusion).toBe("skipped");
		expect(jobs.get(`${runOverride.id}/fuzz`)?.status).toBe("running");
		const overrideSpec = launchedSpecs.get(`${runOverride.id}/fuzz`)!;
		expect(overrideSpec.inputs).toEqual({
			cladefsd: false,
			fuzz: true,
			omitted_bool: false,
			retries: 5,
			mode: "hotbed",
			scale: "",
		});
	});

	it("parses and enforces static and expression strategy.max-parallel without blocking sibling jobs", async () => {
		const yaml = [
			"name: Nightly",
			"on: workflow_dispatch",
			"jobs:",
			"  plan:",
			"    runs-on: ubuntu-24.04",
			"    outputs:",
			"      scale: ${{ steps.plan.outputs.scale }}",
			"    steps:",
			"      - id: plan",
			"        run: echo ok",
			"  soak:",
			"    runs-on: ubuntu-24.04",
			"    strategy:",
			"      max-parallel: 2",
			"      matrix:",
			"        shard: ['1/4', '2/4', '3/4', '4/4']",
			"    steps:",
			"      - run: echo ${{ matrix.shard }}",
			"  dyn-soak:",
			"    needs: [plan]",
			"    runs-on: ubuntu-24.04",
			"    strategy:",
			"      max-parallel: ${{ fromJson(needs.plan.outputs.scale).max_parallel }}",
			"      matrix:",
			"        shard: ['1/3', '2/3', '3/3']",
			"    steps:",
			"      - run: echo ${{ matrix.shard }}",
			"  smoke:",
			"    runs-on: ubuntu-24.04",
			"    steps:",
			"      - run: echo smoke",
			"  ignored-zero:",
			"    runs-on: ubuntu-24.04",
			"    strategy:",
			"      max-parallel: 0",
			"    steps:",
			"      - run: echo zero",
		].join("\n");

		const parsed = parseWorkflowPlan(yaml, "Nightly");
		expect(parsed.jobs.get("soak")?.maxParallel).toBe(2);
		expect(parsed.jobs.get("dyn-soak")?.maxParallel).toBe(
			"${{ fromJson(needs.plan.outputs.scale).max_parallel }}",
		);
		expect(parsed.jobs.get("smoke")?.maxParallel).toBeUndefined();
		expect(parsed.jobs.get("ignored-zero")?.maxParallel).toBeUndefined();

		const runRow: CIRunRow = {
			id: "ci-mp",
			project: "cladefs",
			repo: "cladefs",
			workflowName: "Nightly",
			workflowFile: ".github/workflows/nightly.yml",
			workflowYaml: yaml,
			ref: "refs/heads/main",
			sha: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			event: "workflow_dispatch",
			actor: "ramon",
			status: "running",
			conclusion: "",
			sessionId: "sess-mp",
			requestedSessionId: "",
			keepOnFail: 0,
			keepWorkspace: 0,
			extraEnvJson: "{}",
			inputsJson: "{}",
			bundleObjectKey: "",
			source: "",
			treeSha: "",
			fresh: 1,
			webhookId: "",
			githubRepo: "",
			githubPrNumber: 0,
			githubDeliveryId: "",
			clean: 1,
			startedAt: 1000,
			endedAt: 0,
			durationMs: 0,
			createdAt: 1000,
		};

		const mkRow = (
			id: string,
			jobKey: string,
			name: string,
			needs: string[],
			status: string,
			conclusion = "",
			outputsJson = "{}",
		): CIJobRow => ({
			id,
			runId: "ci-mp",
			jobKey,
			name,
			layer: needs.length > 0 ? 1 : 0,
			needsJson: JSON.stringify(needs),
			status,
			conclusion,
			attempt: 1,
			runsOn: "ubuntu-24.04",
			matrixJson: "{}",
			workspaceId: "",
			commandId: "",
			nodeId: "",
			outputsJson,
			stepsJson: "[]",
			annotationsJson: "[]",
			summary: "",
			logObjectKey: "",
			logBytesRaw: 0,
			logExpiresAt: 0,
			keepWorkspace: 0,
			overridesJson: "{}",
			githubCheckRunId: "",
			specHash: "",
			sha: runRow.sha,
			reusable: 0,
			reusedFromJobId: "",
			reusedFromRunId: "",
			mergeGroup: "",
			skipReason: "",
			skippedBy: "",
			skipId: "",
			startedAt: status === "completed" ? 1000 : 0,
			endedAt: status === "completed" ? 2000 : 0,
			durationMs: status === "completed" ? 1000 : 0,
			errorMsg: "",
		});

		const jobMap = new Map<string, CIJobRow>([
			[
				"ci-mp/plan",
				mkRow(
					"ci-mp/plan",
					"plan",
					"plan",
					[],
					"completed",
					"success",
					JSON.stringify({ scale: JSON.stringify({ max_parallel: 1 }) }),
				),
			],
			["ci-mp/soak-0", mkRow("ci-mp/soak-0", "soak", "soak (1/4)", [], "queued")],
			["ci-mp/soak-1", mkRow("ci-mp/soak-1", "soak", "soak (2/4)", [], "queued")],
			["ci-mp/soak-2", mkRow("ci-mp/soak-2", "soak", "soak (3/4)", [], "queued")],
			["ci-mp/soak-3", mkRow("ci-mp/soak-3", "soak", "soak (4/4)", [], "queued")],
			[
				"ci-mp/dyn-soak-0",
				mkRow("ci-mp/dyn-soak-0", "dyn-soak", "dyn-soak (1/3)", ["plan"], "queued"),
			],
			[
				"ci-mp/dyn-soak-1",
				mkRow("ci-mp/dyn-soak-1", "dyn-soak", "dyn-soak (2/3)", ["plan"], "queued"),
			],
			[
				"ci-mp/dyn-soak-2",
				mkRow("ci-mp/dyn-soak-2", "dyn-soak", "dyn-soak (3/3)", ["plan"], "queued"),
			],
			["ci-mp/smoke", mkRow("ci-mp/smoke", "smoke", "smoke", [], "queued")],
		]);

		const launchedIds: string[] = [];
		const pending: Array<Promise<unknown>> = [];
		const finishedCommands = new Map<string, { state: CommandState; exitCode: number }>();

		const ctrl = {
			now: () => 5000,
			waitUntil: (p: Promise<unknown>) => {
				pending.push(p);
			},
			releaseWorkspace: async () => {},
			endSession: async () => {},
			commands: {
				readOutputChunks: async () => ({ chunks: [], eof: true, hasOutput: true }),
				outputStatus: async () => ({ eof: true, hasOutput: true }),
			},
			store: {
				ci: {
					dueWorkflows: () => [],
					activeRuns: () => (runRow.status === "running" ? [runRow] : []),
					getRun: () => runRow,
					getJob: (id: string) => jobMap.get(id)!,
					updateRun: (_id: string, patch: Partial<CIRunRow>) => {
						Object.assign(runRow, patch);
					},
					listJobs: () => [...jobMap.values()],
					updateJob: (id: string, patch: Partial<CIJobRow>) => {
						Object.assign(jobMap.get(id)!, patch);
					},
					upsertJob: (row: CIJobRow) => {
						jobMap.set(row.id, { ...row });
					},
					deleteJob: (id: string) => {
						jobMap.delete(id);
					},
					runningJobs: () => [...jobMap.values()].filter((j) => j.status === "running"),
					recentCompletedJobCommandIds: () => [],
					listRunBlobs: () => [],
					listRunJobCounts: () => new Map(),
					recentCompletedRunDurations: () => [],
					recentCompletedJobDurations: () => [],
				},
				fleet: { get: () => undefined, list: () => [], isMember: () => true },
				commands: {
					finished: (cmdId: string) => {
						const fin = finishedCommands.get(cmdId);
						return fin
							? {
									id: cmdId,
									state: fin.state,
									exitCode: fin.exitCode,
									seconds: 1,
									endedAt: 5000n,
									reason: "",
								}
							: undefined;
					},
				},
				sessions: { touch: () => {}, start: () => {} },
				workspaces: { get: (wsId: string) => ({ id: wsId, session: `sess-${wsId}` }) },
				secrets: { valuesForProject: () => ({}) },
				daemonLogs: { log: () => {} },
			},
		} as unknown as ControllerContext;

		const ws = {
			createWhenFree: async () => ({ id: `ws-${launchedIds.length + 1}`, nodeId: "ubu1" }),
			runCommandInternal: async (req: { env?: string[] }) => {
				const specEnv = (req.env ?? []).find((e) => e.startsWith("HOTBED_CI_JOB_SPEC=")) ?? "";
				const spec = JSON.parse(atob(specEnv.slice("HOTBED_CI_JOB_SPEC=".length))) as {
					job_id: string;
				};
				launchedIds.push(spec.job_id);
				return { id: `cmd-${spec.job_id}` };
			},
		} as unknown as WorkspaceHelpers;

		const { runner } = createCIService(ctrl, ws, undefined);

		// First tick launches at most 2 soak legs, 1 dyn-soak leg (from needs.plan.outputs.scale),
		// plus the unrelated smoke job (4 total, NOT all 8 queued jobs).
		await runner.tickCI();
		await Promise.all(pending.splice(0));
		expect([...launchedIds].sort()).toEqual([
			"ci-mp/dyn-soak-0",
			"ci-mp/smoke",
			"ci-mp/soak-0",
			"ci-mp/soak-1",
		]);
		expect(jobMap.get("ci-mp/soak-2")?.status).toBe("queued");
		expect(jobMap.get("ci-mp/soak-3")?.status).toBe("queued");
		expect(jobMap.get("ci-mp/dyn-soak-1")?.status).toBe("queued");

		// A second tick while those are still running launches nothing more.
		await runner.tickCI();
		await Promise.all(pending.splice(0));
		expect(launchedIds).toHaveLength(4);

		// Completing soak-0 and dyn-soak-0 opens exactly 1 slot for each matrix.
		finishedCommands.set("cmd-ci-mp/soak-0", { state: CommandState.SUCCEEDED, exitCode: 0 });
		finishedCommands.set("cmd-ci-mp/dyn-soak-0", { state: CommandState.SUCCEEDED, exitCode: 0 });
		await runner.tickCI();
		await Promise.all(pending.splice(0));
		expect([...launchedIds].sort()).toEqual([
			"ci-mp/dyn-soak-0",
			"ci-mp/dyn-soak-1",
			"ci-mp/smoke",
			"ci-mp/soak-0",
			"ci-mp/soak-1",
			"ci-mp/soak-2",
		]);
		expect(jobMap.get("ci-mp/soak-3")?.status).toBe("queued");
		expect(jobMap.get("ci-mp/dyn-soak-2")?.status).toBe("queued");
	});
});
