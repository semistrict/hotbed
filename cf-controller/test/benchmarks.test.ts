import { env } from "cloudflare:test";
import { describe, expect, it } from "vitest";
import { INTERNAL_AUTH_HEADER, INTERNAL_ORG_HEADER, type CallerIdentity } from "../src/auth.ts";
import type { ControllerEnv } from "../src/controller-do.ts";
import {
	benchCommandCompletedReminder,
	benchmarksReminder,
	sessionStartReminder,
} from "../src/reminders.ts";

function callerWithRole(
	orgRole: "admin" | "member" | "viewer",
	login = `${orgRole}@hotbed.test`,
): CallerIdentity {
	return {
		role: "owner",
		nodeId: `user:${login}`,
		hostname: login,
		login,
		userId: `user_${login}`,
		orgId: "org_bench_test",
		orgRole,
		authMethod: "bouncer-token",
	};
}

async function rpc<T = Record<string, unknown>>(
	doName: string,
	proc: string,
	body: Record<string, unknown>,
	caller: CallerIdentity = callerWithRole("admin"),
): Promise<{ status: number; data: T }> {
	const testEnv = env as unknown as ControllerEnv;
	const stub = testEnv.CONTROLLER.getByName(doName);
	const res = await stub.handleHttpRequest(
		new Request(`https://controller.test${proc}`, {
			method: "POST",
			headers: {
				"Content-Type": "application/json",
				[INTERNAL_AUTH_HEADER]: JSON.stringify(caller),
				[INTERNAL_ORG_HEADER]: caller.orgId,
			},
			body: JSON.stringify(body),
		}),
	);
	const data = (await res.json()) as T;
	return { status: res.status, data };
}

describe("BenchmarkService", () => {
	it("records full session/git provenance, compares with noise detection, and enforces viewer read-only", async () => {
		const doName = `bench-test-${crypto.randomUUID()}`;
		const admin = callerWithRole("admin");
		const viewer = callerWithRole("viewer");

		expect(
			(
				await rpc(doName, "/hotbed.v1.ClusterService/AddProject", {
					name: "cladefs",
					repos: ["https://github.com/semistrict/cladefs.git"],
				})
			).status,
		).toBe(200);

		const sessRes = await rpc<{ id: string }>(doName, "/hotbed.v1.SessionService/StartSession", {
			project: "cladefs",
			agent: "claude",
			model: "claude-opus-5-5",
			t3codeThreadId: "thread-bench-1",
			t3codeThreadUrl: "https://t3.test/threads/thread-bench-1",
		});
		expect(sessRes.status).toBe(200);
		const sessionId = sessRes.data.id;

		// Record baseline with full provenance, prose, and sample repeats.
		const baseRes = await rpc<{
			id: number;
			slug: string;
			cockpitUrl: string;
			session: { sessionId: string; agent: string; model: string; t3codeThreadId: string };
			git: { repo: string; commit: string; branch: string };
		}>(doName, "/hotbed.v1.BenchmarkService/RecordBenchmark", {
			sessionId,
			project: "cladefs",
			slug: "2026-12-20-pgbench-base",
			kind: "e2e",
			title: "pgbench XFS DAX baseline",
			tags: ["pgbench", "dax"],
			description: "Scale 50 pgbench across 5x60s runs.",
			expectations: "Expect ~5000 tps with <5% spread.",
			interpretation: "Clean baseline at 5000 tps.",
			data: {
				command: "scripts/perf_nightly.py run",
				git: {
					repo: "github.com/semistrict/cladefs",
					commit: "1111111111111111111111111111111111111111",
					branch: "main",
					dirty: false,
				},
				environment: {
					host: "ubu1",
					arch: "x86_64",
					os: "Linux",
					cpus: 32,
					isolatedBench: true,
					buildConfig: "release-musl",
				},
				cases: [
					{
						suite: "guest-bench",
						name: "pgbench-xfs-dax-disk",
						metrics: [
							{
								name: "pgbench.tps",
								value: 5000,
								unit: "ops/s",
								direction: "BENCHMARK_DIRECTION_HIGHER_IS_BETTER",
								samples: [4950, 5000, 5050],
							},
							{
								name: "boot_ns",
								value: 200_000_000,
								unit: "ns",
								direction: "BENCHMARK_DIRECTION_LOWER_IS_BETTER",
								samples: [150_000_000, 200_000_000, 250_000_000],
							},
						],
					},
				],
			},
		});
		expect(baseRes.status).toBe(200);
		expect(baseRes.data.id).toBe(1);
		expect(baseRes.data.cockpitUrl).toBe("https://controller.test/benchmarks/1");
		expect(baseRes.data.session.sessionId).toBe(sessionId);
		expect(baseRes.data.session.agent).toBe("claude");
		expect(baseRes.data.session.model).toBe("claude-opus-5-5");
		expect(baseRes.data.session.t3codeThreadId).toBe("thread-bench-1");
		expect(baseRes.data.git.repo).toBe("github.com/semistrict/cladefs");

		// Record candidate: pgbench.tps regressed past spread; boot_ns moved within 50% noise floor -> NOISY.
		const candRes = await rpc<{ id: number; baselineId: number; baselineSlug: string }>(
			doName,
			"/hotbed.v1.BenchmarkService/RecordBenchmark",
			{
				sessionId,
				project: "cladefs",
				title: "pgbench XFS DAX candidate",
				baselineRef: "2026-12-20-pgbench-base",
				data: {
					git: {
						repo: "github.com/semistrict/cladefs",
						commit: "2222222222222222222222222222222222222222",
						branch: "t3/dax-opt",
						dirty: false,
					},
					environment: {
						host: "ubu1",
						arch: "x86_64",
						os: "Linux",
						cpus: 32,
						isolatedBench: true,
						buildConfig: "release-musl",
					},
					cases: [
						{
							suite: "guest-bench",
							name: "pgbench-xfs-dax-disk",
							metrics: [
								{
									name: "pgbench.tps",
									value: 4200,
									unit: "ops/s",
									direction: "BENCHMARK_DIRECTION_HIGHER_IS_BETTER",
									samples: [4180, 4200, 4220],
								},
								{
									name: "boot_ns",
									value: 215_000_000,
									unit: "ns",
									direction: "BENCHMARK_DIRECTION_LOWER_IS_BETTER",
									samples: [190_000_000, 215_000_000, 240_000_000],
								},
							],
						},
					],
				},
			},
		);
		expect(candRes.status).toBe(200);
		expect(candRes.data.baselineId).toBe(1);
		expect(candRes.data.baselineSlug).toBe("2026-12-20-pgbench-base");

		// Viewer can list, get, and compare benchmarks.
		const listRes = await rpc<{ benchmarks: Array<{ id: number }> }>(
			doName,
			"/hotbed.v1.BenchmarkService/ListBenchmarks",
			{ project: "cladefs" },
			viewer,
		);
		expect(listRes.status).toBe(200);
		expect(listRes.data.benchmarks.length).toBe(2);

		const getRes = await rpc<{ id: number; description: string }>(
			doName,
			"/hotbed.v1.BenchmarkService/GetBenchmark",
			{ ref: "2026-12-20-pgbench-base", project: "cladefs" },
			viewer,
		);
		expect(getRes.status).toBe(200);
		expect(getRes.data.description).toBe("Scale 50 pgbench across 5x60s runs.");

		const cmpRes = await rpc<{
			rows: Array<{ metric: string; verdict: string; deltaPct: number }>;
			warnings: string[];
		}>(
			doName,
			"/hotbed.v1.BenchmarkService/CompareBenchmarks",
			{ baseline: "1", candidate: "2", project: "cladefs" },
			viewer,
		);
		expect(cmpRes.status).toBe(200);
		expect(cmpRes.data.warnings ?? []).toEqual([]);
		const byMetric = new Map(cmpRes.data.rows.map((r) => [r.metric, r]));
		expect(byMetric.get("pgbench.tps")?.verdict).toBe("BENCHMARK_COMPARE_VERDICT_REGRESSED");
		expect(byMetric.get("boot_ns")?.verdict).toBe("BENCHMARK_COMPARE_VERDICT_NOISY");

		// Viewer cannot record, update, or delete benchmarks.
		for (const [proc, payload] of [
			[
				"/hotbed.v1.BenchmarkService/RecordBenchmark",
				{
					project: "cladefs",
					title: "nope",
					data: {
						cases: [{ suite: "s", name: "c", metrics: [{ name: "m", value: 1, unit: "ms" }] }],
					},
				},
			],
			["/hotbed.v1.BenchmarkService/UpdateBenchmark", { ref: "1", interpretation: "nope" }],
			["/hotbed.v1.BenchmarkService/DeleteBenchmark", { ref: "1" }],
		] as const) {
			const denied = await rpc(doName, proc, payload, viewer);
			expect(denied.status).toBe(403);
		}

		// Admin can update and delete.
		const upd = await rpc<{ interpretation: string }>(
			doName,
			"/hotbed.v1.BenchmarkService/UpdateBenchmark",
			{ ref: "2", interpretation: "Confirmed regression in WAL flush." },
			admin,
		);
		expect(upd.status).toBe(200);
		expect(upd.data.interpretation).toBe("Confirmed regression in WAL flush.");

		const del = await rpc<{ id: number }>(
			doName,
			"/hotbed.v1.BenchmarkService/DeleteBenchmark",
			{ ref: "2" },
			admin,
		);
		expect(del.status).toBe(200);
		expect(del.data.id).toBe(2);

		// Commit prefix filter is case-insensitive and treats SQL LIKE wildcards literally.
		const upperRec = await rpc<{ id: number; git?: { commit?: string } }>(
			doName,
			"/hotbed.v1.BenchmarkService/RecordBenchmark",
			{
				project: "cladefs",
				title: "Upper SHA check",
				data: {
					git: { commit: "DEADBEEF1234", branch: "main" },
					cases: [{ suite: "s", name: "c", metrics: [{ name: "m", value: 1, unit: "ms" }] }],
				},
			},
			admin,
		);
		expect(upperRec.status).toBe(200);
		expect(upperRec.data.git?.commit).toBe("deadbeef1234");

		const byCommitPrefix = await rpc<{ benchmarks: Array<{ id: number }> }>(
			doName,
			"/hotbed.v1.BenchmarkService/ListBenchmarks",
			{ project: "cladefs", commit: "DEAD" },
			viewer,
		);
		expect(byCommitPrefix.status).toBe(200);
		expect(byCommitPrefix.data.benchmarks.map((b) => b.id)).toEqual([upperRec.data.id]);

		const byWildcard = await rpc<{ benchmarks: Array<{ id: number }> }>(
			doName,
			"/hotbed.v1.BenchmarkService/ListBenchmarks",
			{ project: "cladefs", commit: "%" },
			viewer,
		);
		expect(byWildcard.status).toBe(200);
		expect(byWildcard.data.benchmarks ?? []).toEqual([]);
	});

	it("handles negative/zero comparison math, direction mismatches, and validates non-scalar case fields", async () => {
		const doName = `bench-math-${crypto.randomUUID()}`;
		const admin = callerWithRole("admin");

		expect(
			(
				await rpc(doName, "/hotbed.v1.ClusterService/AddProject", {
					name: "proj",
					repos: ["https://github.com/semistrict/proj.git"],
				})
			).status,
		).toBe(200);

		const recA = await rpc<{ id: number }>(
			doName,
			"/hotbed.v1.BenchmarkService/RecordBenchmark",
			{
				project: "proj",
				title: "Base",
				data: {
					cases: [
						{
							suite: "math",
							name: "edge",
							metrics: [
								{
									name: "score",
									value: -10,
									unit: "pts",
									direction: "BENCHMARK_DIRECTION_HIGHER_IS_BETTER",
								},
								{
									name: "zero_lat",
									value: 0,
									unit: "ms",
									direction: "BENCHMARK_DIRECTION_LOWER_IS_BETTER",
								},
								{
									name: "mismatch_dir",
									value: 10,
									unit: "ms",
									direction: "BENCHMARK_DIRECTION_LOWER_IS_BETTER",
								},
							],
						},
					],
				},
			},
			admin,
		);
		expect(recA.status).toBe(200);

		const recB = await rpc<{ id: number }>(
			doName,
			"/hotbed.v1.BenchmarkService/RecordBenchmark",
			{
				project: "proj",
				title: "Cand",
				data: {
					cases: [
						{
							suite: "math",
							name: "edge",
							metrics: [
								{
									name: "score",
									value: -5,
									unit: "pts",
									direction: "BENCHMARK_DIRECTION_HIGHER_IS_BETTER",
								},
								{
									name: "zero_lat",
									value: 5,
									unit: "ms",
									direction: "BENCHMARK_DIRECTION_LOWER_IS_BETTER",
								},
								{
									name: "mismatch_dir",
									value: 8,
									unit: "ms",
									direction: "BENCHMARK_DIRECTION_HIGHER_IS_BETTER",
								},
							],
						},
					],
				},
			},
			admin,
		);
		expect(recB.status).toBe(200);

		const cmp = await rpc<{
			warnings?: string[];
			rows: Array<{ metric: string; deltaPct?: number; speedup?: number; verdict: string }>;
		}>(
			doName,
			"/hotbed.v1.BenchmarkService/CompareBenchmarks",
			{ baseline: String(recA.data.id), candidate: String(recB.data.id), project: "proj" },
			admin,
		);
		expect(cmp.status).toBe(200);
		const byMetric = new Map(cmp.data.rows.map((r) => [r.metric, r]));
		// -10 -> -5 is a +50% improvement, not -50%, and speedup is omitted for negative values.
		expect(byMetric.get("score")?.deltaPct).toBeCloseTo(50);
		expect(byMetric.get("score")?.speedup).toBeUndefined();
		expect(byMetric.get("score")?.verdict).toBe("BENCHMARK_COMPARE_VERDICT_IMPROVED");
		// 0 -> 5 has no meaningful speedup ratio.
		expect(byMetric.get("zero_lat")?.speedup).toBeUndefined();
		expect(byMetric.get("zero_lat")?.verdict).toBe("BENCHMARK_COMPARE_VERDICT_REGRESSED");
		// Direction mismatch emits a warning.
		expect((cmp.data.warnings ?? []).some((w) => w.includes("direction mismatch"))).toBe(true);

		// Invalid non-scalar payloads are rejected cleanly with 400.
		for (const badCase of [
			{
				suite: "s",
				name: "bad-share",
				breakdown: [{ phase: "p", meanUs: 1, sharePct: 120 }],
			},
			{
				suite: "s",
				name: "bad-incl",
				hotspots: [{ symbol: "fn", selfPct: 10, inclusivePct: 150 }],
			},
			{
				suite: "s",
				name: "bad-hist",
				histograms: [{ name: "h", buckets: [{ le: 10, count: -1 }] }],
			},
			{
				suite: "s",
				name: "bad-counter",
				counters: [{ name: "  ", value: 1 }],
			},
		]) {
			const res = await rpc(
				doName,
				"/hotbed.v1.BenchmarkService/RecordBenchmark",
				{ project: "proj", title: "Invalid", data: { cases: [badCase] } },
				admin,
			);
			expect(res.status).toBe(400);
		}
	});

	it("advertises benchmark recording in session-start and on --bench command completion in poll", async () => {
		expect(benchmarksReminder()).toContain("hotbed bench record");
		expect(benchmarksReminder()).toContain("hotbed-benchmarks");
		expect(sessionStartReminder()).toContain("hotbed bench record");
		expect(benchCommandCompletedReminder([])).toBeUndefined();
		expect(benchCommandCompletedReminder(["cmd-bench-1"])).toContain(
			"hotbed bench record --command-id cmd-bench-1",
		);
		expect(benchCommandCompletedReminder(["cmd-bench-1", "cmd-bench-2"])).toContain(
			"--command-id <cmd-bench-1|cmd-bench-2>",
		);

		const doName = `bench-remind-${crypto.randomUUID()}`;
		const admin = callerWithRole("admin");

		expect(
			(
				await rpc(doName, "/hotbed.v1.ClusterService/AddProject", {
					name: "proj",
					repos: ["https://github.com/semistrict/proj.git"],
				})
			).status,
		).toBe(200);

		const sessRes = await rpc<{ id: string; reminder?: string }>(
			doName,
			"/hotbed.v1.SessionService/StartSession",
			{ project: "proj", id: "bench-nudge" },
			admin,
		);
		expect(sessRes.status).toBe(200);
		expect(sessRes.data.reminder).toContain("hotbed bench record");
		expect(sessRes.data.reminder).toContain("hotbed-benchmarks");

		// Join a worker node and emit three command completions:
		// 1) isolated --bench exit 0 -> should trigger bench record reminder
		// 2) normal non-bench exit 0 -> should NOT trigger bench record reminder
		// 3) isolated --bench exit 1 -> should trigger failure memory reminder, not bench record
		const nodeCaller: CallerIdentity = {
			...admin,
			nodeId: "node-bench-1",
			hostname: "ubu-bench",
		};
		const joinRes = await rpc<{ clusterId: string }>(
			doName,
			"/hotbed.v1.ClusterService/Join",
			{},
			nodeCaller,
		);
		expect(joinRes.status).toBe(200);
		const clusterId = joinRes.data.clusterId;

		expect(
			(
				await rpc(
					doName,
					"/hotbed.v1.ClusterService/Heartbeat",
					{
						clusterId,
						resources: { arch: "amd64", cpus: 8, benchCpus: "4-7" },
					},
					nodeCaller,
				)
			).status,
		).toBe(200);

		// Establish the worker's event stream epoch with an initial empty checkpoint.
		expect(
			(
				await rpc(
					doName,
					"/hotbed.v1.ClusterService/PushEvents",
					{ clusterId, epoch: "e1", checkpoint: { seq: "0" } },
					nodeCaller,
				)
			).status,
		).toBe(200);

		const pushCommandExited = async (seq: string, id: string, bench: boolean, exitCode: number) => {
			const res = await rpc(
				doName,
				"/hotbed.v1.ClusterService/PushEvents",
				{
					clusterId,
					epoch: "e1",
					events: [
						{
							seq,
							at: String(Date.now()),
							command: {
								what: "exited",
								command: {
									id,
									workspaceId: "ws-1",
									sessionId: "bench-nudge",
									argv: "cargo bench",
									args: ["cargo", "bench"],
									state: exitCode === 0 ? "COMMAND_STATE_SUCCEEDED" : "COMMAND_STATE_FAILED",
									exitCode,
									bench,
								},
							},
						},
					],
				},
				nodeCaller,
			);
			expect(res.status).toBe(200);
		};

		// 1) Successful --bench command triggers bench recording reminder.
		await pushCommandExited("1", "cmd-bench-ok", true, 0);
		const poll1 = await rpc<{ cursor: string; reminder?: string }>(
			doName,
			"/hotbed.v1.SessionService/Poll",
			{ sessionId: "bench-nudge", timeoutSeconds: 1 },
			admin,
		);
		expect(poll1.status).toBe(200);
		expect(poll1.data.reminder).toContain("hotbed bench record --command-id cmd-bench-ok");

		// 2) Successful non-bench command does NOT trigger bench recording reminder.
		await pushCommandExited("2", "cmd-normal-ok", false, 0);
		const poll2 = await rpc<{ cursor: string; reminder?: string }>(
			doName,
			"/hotbed.v1.SessionService/Poll",
			{ sessionId: "bench-nudge", after: poll1.data.cursor, timeoutSeconds: 1 },
			admin,
		);
		expect(poll2.status).toBe(200);
		expect(poll2.data.reminder ?? "").not.toContain("hotbed bench record");

		// 3) Failed --bench command triggers failure reminder, not bench recording reminder.
		await pushCommandExited("3", "cmd-bench-fail", true, 1);
		const poll3 = await rpc<{ cursor: string; reminder?: string }>(
			doName,
			"/hotbed.v1.SessionService/Poll",
			{ sessionId: "bench-nudge", after: poll2.data.cursor, timeoutSeconds: 1 },
			admin,
		);
		expect(poll3.status).toBe(200);
		expect(poll3.data.reminder ?? "").not.toContain("hotbed bench record");
		expect(poll3.data.reminder).toContain("hotbed memory add");
	});
});
