import { describe, expect, it } from "vitest";
import { gunzipBytes, gzipBytes, sweepCIObjects } from "../src/ci-gc.ts";
import {
	computeCriticalPath,
	computeDownstreamSet,
	interpolateMatrixExpr,
	parseWorkflowPlan,
} from "../src/ci-yaml.ts";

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
