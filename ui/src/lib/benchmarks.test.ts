import { create } from "@bufbuild/protobuf";
import { describe, expect, it } from "vitest";
import {
  BenchmarkCaseSchema,
  BenchmarkCompareVerdict,
  BenchmarkDirection,
  BenchmarkSummarySchema,
} from "../api";
import {
  computeSampleStats,
  directionLabel,
  distinctFacets,
  formatDeltaPct,
  formatMetricNumber,
  formatMetricValue,
  formatSpeedup,
  groupCasesBySuite,
  prettyExtraJson,
  verdictStyle,
} from "./benchmarks";

describe("benchmarks UI helpers", () => {
  it("formats metric numbers, deltas, and speedups cleanly", () => {
    expect(formatMetricNumber(0)).toBe("0");
    expect(formatMetricValue(24617.4, "ops/s")).toContain("ops/s");
    expect(formatDeltaPct(12.34)).toBe("+12.3%");
    expect(formatDeltaPct(-5.5)).toBe("-5.5%");
    expect(formatDeltaPct(undefined)).toBe("n/a");
    expect(formatSpeedup(1.666)).toBe("1.67×");
    expect(formatSpeedup(undefined)).toBe("—");
  });

  it("computes sample statistics and spread percentage", () => {
    const stats = computeSampleStats([98, 100, 102], 100);
    expect(stats).not.toBeNull();
    expect(stats?.count).toBe(3);
    expect(stats?.min).toBe(98);
    expect(stats?.max).toBe(102);
    expect(stats?.median).toBe(100);
    expect(stats?.mean).toBeCloseTo(100);
    expect(stats?.spreadPct).toBeCloseTo(4.0);

    expect(computeSampleStats([])).toBeNull();
    expect(computeSampleStats([42], 42)?.spreadPct).toBeNull();
    expect(computeSampleStats([Number.NaN, Number.POSITIVE_INFINITY])).toBeNull();
    const cleaned = computeSampleStats([Number.NaN, 10, 20, Number.POSITIVE_INFINITY], Number.NaN);
    expect(cleaned?.count).toBe(2);
    expect(cleaned?.median).toBe(15);
    expect(cleaned?.spreadPct).toBeCloseTo((10 / 15) * 100);
  });

  it("maps directions and verdicts to human-readable labels", () => {
    expect(directionLabel(BenchmarkDirection.LOWER_IS_BETTER)).toBe("lower is better");
    expect(directionLabel(BenchmarkDirection.HIGHER_IS_BETTER)).toBe("higher is better");
    expect(directionLabel(BenchmarkDirection.INFORMATIONAL)).toBe("informational");
    expect(verdictStyle(BenchmarkCompareVerdict.IMPROVED).label).toBe("improved");
    expect(verdictStyle(BenchmarkCompareVerdict.REGRESSED).label).toBe("regressed");
    expect(verdictStyle(BenchmarkCompareVerdict.NOISY).label).toBe("noisy");
  });

  it("groups cases by suite and extracts distinct facets", () => {
    const grouped = groupCasesBySuite([
      create(BenchmarkCaseSchema, { suite: "wal", name: "a" }),
      create(BenchmarkCaseSchema, { suite: "sqlite", name: "b" }),
      create(BenchmarkCaseSchema, { suite: "wal", name: "c" }),
    ]);
    expect(grouped.map((g) => [g.suite, g.cases.map((c) => c.name)])).toEqual([
      ["wal", ["a", "c"]],
      ["sqlite", ["b"]],
    ]);

    const facets = distinctFacets([
      create(BenchmarkSummarySchema, {
        kind: "benchmark",
        suites: ["sqlite", "wal"],
        environment: { host: "ubu1" },
        git: { branch: "main" },
      }),
      create(BenchmarkSummarySchema, {
        kind: "profile",
        suites: ["wal"],
        environment: { host: "vultr-1" },
        git: { branch: "t3/opt" },
      }),
    ]);
    expect(facets).toEqual({
      kinds: ["benchmark", "profile"],
      suites: ["sqlite", "wal"],
      hosts: ["ubu1", "vultr-1"],
      branches: ["main", "t3/opt"],
    });
  });

  it("pretty-prints valid extra_json and preserves raw fallback", () => {
    expect(prettyExtraJson("")).toBeNull();
    expect(prettyExtraJson('{"a":1}')).toBe('{\n  "a": 1\n}');
    expect(prettyExtraJson("not-json")).toBe("not-json");
  });
});
