import { create } from "@bufbuild/protobuf";
import { describe, expect, it } from "vitest";
import {
  CommandEventSchema,
  CommandLimitsSchema,
  CommandSchema,
  CommandState,
  PlacementCandidateSchema,
  PlacementDecisionSchema,
  RebuiltSchema,
  RepoSummarySchema,
  SnapshotSchema,
} from "../api";
import { finishedFromCommand } from "../lib/data";
import { hhmmssms } from "../lib/format";
import { formatTimeLimit, repoUnitLabel, tone } from "./Command";

describe("formatTimeLimit", () => {
  it("formats soft and hard time limits from CommandLimits", () => {
    const both = create(CommandLimitsSchema, { softLimitSeconds: 600n, hardLimitSeconds: 900n });
    expect(formatTimeLimit("test", both)).toEqual({ value: "10m 0s", unit: "/ 15m 0s", foot: "soft / hard" });

    const softOnly = create(CommandLimitsSchema, { softLimitSeconds: 300n, hardLimitSeconds: 0n });
    expect(formatTimeLimit("shell", softOnly)).toEqual({ value: "5m 0s", foot: "soft limit" });

    const hardOnly = create(CommandLimitsSchema, { softLimitSeconds: 0n, hardLimitSeconds: 1800n });
    expect(formatTimeLimit("freshen", hardOnly)).toEqual({ value: "30m 0s", foot: "hard limit" });
  });

  it("reports history-only commands without recorded limits as unavailable rather than unlimited", () => {
    expect(formatTimeLimit("test", undefined)).toEqual({ value: "—", foot: "not recorded in history" });
    expect(formatTimeLimit("shell", undefined)).toEqual({ value: "—", foot: "not recorded in history" });
    expect(formatTimeLimit("server", undefined)).toEqual({ value: "—", foot: "not recorded in history" });
  });

  it("shows none (and dev server wording for servers) only when live limits are explicitly zero", () => {
    const none = create(CommandLimitsSchema, { softLimitSeconds: 0n, hardLimitSeconds: 0n });
    expect(formatTimeLimit("server", none)).toEqual({ value: "none", foot: "dev servers run until released" });
    expect(formatTimeLimit("shell", none)).toEqual({ value: "none", foot: undefined });
    expect(formatTimeLimit("freshen", none)).toEqual({ value: "none", foot: undefined });
  });
});

describe("repoUnitLabel", () => {
  const s = create(SnapshotSchema, {
    repos: [
      create(RepoSummarySchema, { id: "cladefs", language: "rust" }),
      create(RepoSummarySchema, { id: "hotbed", language: "go" }),
      create(RepoSummarySchema, { id: "web", language: "typescript" }),
      create(RepoSummarySchema, { id: "misc", language: "zig" }),
    ],
  });

  it("uses Crates for Rust repos, Packages for Go/TS/JS/Python, and Units otherwise", () => {
    expect(repoUnitLabel(s, "cladefs")).toBe("Crates");
    expect(repoUnitLabel(s, "hotbed")).toBe("Packages");
    expect(repoUnitLabel(s, "web")).toBe("Packages");
    expect(repoUnitLabel(s, "misc")).toBe("Units");
    expect(repoUnitLabel(s, "unknown")).toBe("Units");
    expect(repoUnitLabel(s, null)).toBe("Units");
  });
});

describe("tone", () => {
  it("uses high-contrast warning-ink for warning log lines", () => {
    expect(tone("warning: unused variable `x`")).toBe("text-warning-ink");
    expect(tone("  warning[E0001]: something")).toBe("text-warning-ink");
    expect(tone("error[E0308]: mismatched types")).toBe("text-critical");
    expect(tone("Finished `dev` profile")).toBe("text-good-ink");
  });
});

describe("hhmmssms", () => {
  it("formats local wall time with zero-padded milliseconds", () => {
    const d = new Date(2026, 4, 10, 9, 5, 7, 42);
    expect(hhmmssms(d.getTime())).toBe("09:05:07.042");
    expect(hhmmssms(BigInt(d.getTime()))).toBe("09:05:07.042");
  });
});

describe("finishedFromCommand", () => {
  it("converts an archived GetCommand record into a FinishedCommand with timings, parks, and placement", () => {
    const cmd = create(CommandSchema, {
      id: "cmd-old-1",
      workspaceId: "ws-1",
      nodeId: "n1",
      project: "hotbed",
      repo: "hotbed",
      argv: "go test -race ./...",
      description: "race suite",
      kind: "test",
      state: CommandState.FAILED,
      queuedAt: 10_000n,
      startedAt: 12_500n,
      endedAt: 20_000n,
      exitCode: 1,
      memoryBytes: 512_000_000n,
      coldSeconds: 30,
      reason: "exit 1",
      sessionId: "calm-fox",
      runtime: "vm",
      rebuilt: create(RebuiltSchema, { units: 4, of: 12 }),
      timeline: [
        create(CommandEventSchema, { what: "parked", at: 15_000n }),
        create(CommandEventSchema, { what: "resumed", at: 16_000n }),
        create(CommandEventSchema, { what: "parked", at: 17_000n }),
      ],
      samples: 3,
      placement: create(PlacementDecisionSchema, {
        reason: "least costly",
        candidates: [create(PlacementCandidateSchema, { nodeId: "n1", hostname: "ubu1", chosen: true })],
      }),
    });

    const f = finishedFromCommand(cmd);
    expect(f.id).toBe("cmd-old-1");
    expect(f.repoId).toBe("hotbed");
    expect(f.argv).toBe("go test -race ./...");
    expect(f.queuedSeconds).toBe(2.5);
    expect(f.seconds).toBe(7.5);
    expect(f.endedAt).toBe(20_000n);
    expect(f.peakMemoryBytes).toBe(512_000_000n);
    expect(f.rebuilt).toBe(4);
    expect(f.of).toBe(12);
    expect(f.parks).toBe(2);
    expect(f.samples).toBe(3);
    expect(f.placement?.candidates).toHaveLength(1);
  });
});
