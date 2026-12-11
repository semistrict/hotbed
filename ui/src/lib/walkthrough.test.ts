import { create } from "@bufbuild/protobuf";
import { describe, expect, it } from "vitest";
import {
  DiffFileSchema,
  DiffFilterKind,
  DiffHunkSchema,
  FindingSchema,
  FindingSeverity,
  HunkFoldSchema,
  LocationSchema,
  ReviewEventSchema,
  ReviewWalkthroughSchema,
  StepHunkSchema,
  WalkthroughStatsSchema,
  WalkthroughStepKind,
  WalkthroughStepSchema,
} from "../api";
import {
  applyHunkFolds,
  buildFileStepsIndex,
  buildFileTree,
  buildHunkPatch,
  findingsForHunk,
  formatCount,
  groupOtherHunksByCategory,
  lineAnchoredComments,
  noiseReductionPercent,
  parseHunkFileDiff,
  parseHunkRows,
  resolveAnchorLineInHunk,
  walkthroughComments,
} from "./walkthrough";

describe("walkthrough helpers", () => {
  const sampleHunk = create(DiffHunkSchema, {
    id: "H1",
    path: "pkg/auth/token.go",
    oldStart: 10,
    oldCount: 4,
    newStart: 10,
    newCount: 6,
    additions: 3,
    deletions: 1,
    content: [
      " func Token() string {",
      "-  return old()",
      "+  b := make([]byte, 16)",
      "+  rand.Read(b)",
      "+  return hex.EncodeToString(b)",
      " }",
    ].join("\n"),
  });

  it("parses full hunk and sub-hunk slices with accurate line numbers", () => {
    const full = parseHunkRows(sampleHunk);
    expect(full).toHaveLength(6);
    expect(full[0]).toMatchObject({ oldLine: 10, newLine: 10, kind: "ctx", sliceIndex: 1 });
    expect(full[1]).toMatchObject({ oldLine: 11, newLine: null, kind: "del", sliceIndex: 2 });
    expect(full[2]).toMatchObject({ oldLine: null, newLine: 11, kind: "add", sliceIndex: 3 });
    expect(full[4]).toMatchObject({ oldLine: null, newLine: 13, kind: "add", sliceIndex: 5 });

    // Sub-hunk slice starting at body line 3 preserves exact file line numbers (newLine=11).
    const sliced = parseHunkRows(sampleHunk, { lineStart: 3, lineEnd: 5 });
    expect(sliced).toHaveLength(3);
    expect(sliced[0]).toMatchObject({ sliceIndex: 1, bodyIndex: 3, newLine: 11, kind: "add" });
    expect(sliced[2]).toMatchObject({ sliceIndex: 3, bodyIndex: 5, newLine: 13, kind: "add" });
  });

  it("applies interior folds and expands individual folds or raw mode", () => {
    const rows = parseHunkRows(sampleHunk);
    const folds = [create(HunkFoldSchema, { startLine: 3, endLine: 4, reason: "crypto boilerplate" })];

    const abridged = applyHunkFolds(rows, folds, new Set(), false);
    expect(abridged).toHaveLength(5);
    expect(abridged[2]).toMatchObject({
      type: "fold",
      key: "3-4",
      reason: "crypto boilerplate",
      additions: 2,
      deletions: 0,
    });

    const expanded = applyHunkFolds(rows, folds, new Set(["3-4"]), false);
    expect(expanded).toHaveLength(6);
    expect(expanded.every((item) => item.type === "row")).toBe(true);

    const raw = applyHunkFolds(rows, folds, new Set(), true);
    expect(raw).toHaveLength(6);
  });

  it("matches findings to hunks by file and line range", () => {
    const f1 = create(FindingSchema, {
      id: 1,
      title: "Unchecked rand.Read error",
      severity: FindingSeverity.IMPORTANT,
      locations: [create(LocationSchema, { path: "pkg/auth/token.go", startLine: 12 })],
    });
    const f2 = create(FindingSchema, {
      id: 2,
      title: "Far away line",
      severity: FindingSeverity.NIT,
      locations: [create(LocationSchema, { path: "pkg/auth/token.go", startLine: 200 })],
    });
    expect(findingsForHunk([f1, f2], sampleHunk).map((f) => f.id)).toEqual([1]);
  });

  it("maps files across multiple narrative steps and compresses file tree directories", () => {
    const wt = create(ReviewWalkthroughSchema, {
      hunks: [sampleHunk],
      files: [
        create(DiffFileSchema, { path: "cf-controller/src/services/reviews.ts", status: "modified", filterKind: DiffFilterKind.ESSENTIAL }),
        create(DiffFileSchema, { path: "cf-controller/src/services/board.ts", status: "modified", filterKind: DiffFilterKind.ESSENTIAL }),
      ],
      steps: [
        create(WalkthroughStepSchema, {
          index: 1,
          title: "Step 1",
          kind: WalkthroughStepKind.CORE,
          hunks: [create(StepHunkSchema, { hunkId: "H1", lineStart: 1, lineEnd: 3 })],
        }),
        create(WalkthroughStepSchema, {
          index: 2,
          title: "Step 2",
          kind: WalkthroughStepKind.SUPPORTING,
          hunks: [create(StepHunkSchema, { hunkId: "H1", lineStart: 4, lineEnd: 6 })],
        }),
      ],
    });

    const idx = buildFileStepsIndex(wt);
    expect(idx.get("pkg/auth/token.go")?.map((s) => s.stepIndex)).toEqual([1, 2]);

    const tree = buildFileTree(wt.files);
    expect(tree).toHaveLength(1);
    expect(tree[0]!.name).toBe("cf-controller/src/services");
    expect(tree[0]!.children.map((c) => c.name)).toEqual(["board.ts", "reviews.ts"]);
  });

  it("computes noise reduction percentage including folded lines", () => {
    const stats = create(WalkthroughStatsSchema, {
      totalChangedLines: 100,
      essentialChangedLines: 40,
      foldedChangedLines: 10,
    });
    expect(noiseReductionPercent(stats)).toBe(70);
  });

  it("groups set-aside hunks by category sorted by line count descending", () => {
    const hGen1 = create(DiffHunkSchema, {
      id: "H1",
      path: "internal/gen/hotbed.pb.go",
      additions: 800,
      deletions: 200,
      filterKind: DiffFilterKind.GENERATED,
    });
    const hGen2 = create(DiffHunkSchema, {
      id: "H2",
      path: "internal/gen/hotbed.pb.go",
      additions: 150,
      deletions: 50,
      filterKind: DiffFilterKind.GENERATED,
    });
    const hImp = create(DiffHunkSchema, {
      id: "H3",
      path: "ui/src/pages/Review.tsx",
      additions: 12,
      deletions: 2,
      filterKind: DiffFilterKind.IMPORTS,
    });
    const hBoiler = create(DiffHunkSchema, {
      id: "H4",
      path: "cmd/hotbed/api.go",
      additions: 40,
      deletions: 10,
      filterKind: DiffFilterKind.ESSENTIAL,
    });

    const otherStep = create(WalkthroughStepSchema, {
      index: 4,
      title: "Other changes (non-essential)",
      kind: WalkthroughStepKind.OTHER,
      hunks: [
        create(StepHunkSchema, { hunkId: "H3", filterKind: DiffFilterKind.IMPORTS }),
        create(StepHunkSchema, { hunkId: "H1", filterKind: DiffFilterKind.GENERATED }),
        create(StepHunkSchema, { hunkId: "H2", filterKind: DiffFilterKind.GENERATED }),
        // Demoted boilerplate whose underlying hunk was essential falls into BOILERPLATE.
        create(StepHunkSchema, { hunkId: "H4", filterKind: DiffFilterKind.BOILERPLATE }),
      ],
    });

    const hunkById = new Map([hGen1, hGen2, hImp, hBoiler].map((h) => [h.id, h]));
    const groups = groupOtherHunksByCategory(otherStep, hunkById, 2000);

    expect(groups.map((g) => g.kind)).toEqual([
      DiffFilterKind.GENERATED,
      DiffFilterKind.BOILERPLATE,
      DiffFilterKind.IMPORTS,
    ]);
    expect(groups[0]).toMatchObject({
      label: "Generated & lockfiles",
      changedLines: 1200,
      additions: 950,
      deletions: 250,
      files: ["internal/gen/hotbed.pb.go"],
      percentOfTotal: 60,
    });
    expect(groups[0]!.hunks).toHaveLength(2);
    expect(groups[1]).toMatchObject({
      label: "Non-essential & boilerplate",
      changedLines: 50,
      files: ["cmd/hotbed/api.go"],
    });
    expect(groups[2]).toMatchObject({
      label: "Imports & includes",
      changedLines: 14,
      files: ["ui/src/pages/Review.tsx"],
    });
    expect(formatCount(6302)).toBe("6,302");
  });

  it("builds valid unified patches for Pierre Diff from full hunks, slices, and folds", () => {
    const patch = buildHunkPatch(sampleHunk);
    expect(patch).toContain("--- a/pkg/auth/token.go");
    expect(patch).toContain("+++ b/pkg/auth/token.go");
    expect(patch).toContain("@@ -10,3 +10,5 @@");

    const fileDiff = parseHunkFileDiff(sampleHunk);
    expect(fileDiff).toBeDefined();
    expect(fileDiff?.name).toBe("pkg/auth/token.go");
    expect(fileDiff?.hunks).toHaveLength(1);
    expect(fileDiff?.hunks[0]?.additionStart).toBe(10);

    // Sub-hunk slice produces accurate file line coordinates for Pierre Diff.
    const slicedDiff = parseHunkFileDiff(sampleHunk, { lineStart: 3, lineEnd: 5 });
    expect(slicedDiff?.hunks).toHaveLength(1);
    expect(slicedDiff?.hunks[0]?.additionStart).toBe(11);
    expect(slicedDiff?.hunks[0]?.additionLines).toBe(3);

    // Folds split the patch into multiple hunks unless showRaw is enabled.
    const folds = [create(HunkFoldSchema, { startLine: 3, endLine: 4, reason: "boilerplate" })];
    const foldedDiff = parseHunkFileDiff(sampleHunk, undefined, folds, new Set(), false);
    expect(foldedDiff?.hunks).toHaveLength(2);
    const rawDiff = parseHunkFileDiff(sampleHunk, undefined, folds, new Set(), true);
    expect(rawDiff?.hunks).toHaveLength(1);
  });

  it("separates line-anchored comments from hunk-level comments and resolves anchor lines", () => {
    const lineEv = create(ReviewEventSchema, {
      seq: 10n,
      what: "responded",
      walkthroughStep: 1,
      hunkId: "H1",
      path: "pkg/auth/token.go",
      lineSide: "additions",
      startLine: 11,
      endLine: 13,
      text: "Check rand.Read error",
    });
    const hunkEv = create(ReviewEventSchema, {
      seq: 11n,
      what: "responded",
      walkthroughStep: 1,
      hunkId: "H1",
      path: "pkg/auth/token.go",
      text: "General hunk comment",
    });

    expect(lineAnchoredComments([lineEv, hunkEv], sampleHunk).map((e) => e.seq)).toEqual([10n]);
    expect(walkthroughComments([lineEv, hunkEv], 1, "H1").map((e) => e.seq)).toEqual([11n]);
    expect(resolveAnchorLineInHunk(sampleHunk, undefined, "additions", 12)).toEqual({
      side: "additions",
      lineNumber: 12,
    });
    expect(resolveAnchorLineInHunk(sampleHunk, undefined, "deletions", 11)).toEqual({
      side: "deletions",
      lineNumber: 11,
    });
  });
});
