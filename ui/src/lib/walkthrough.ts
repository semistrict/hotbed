import { parsePatchFiles, type FileDiffMetadata } from "@pierre/diffs";
import {
  DiffFilterKind,
  WalkthroughStepKind,
  type DiffFile,
  type DiffHunk,
  type Finding,
  type HunkFold,
  type ReviewEvent,
  type ReviewWalkthrough,
  type StepHunk,
  type WalkthroughStats,
  type WalkthroughStep,
} from "../api";

export type DiffRowKind = "add" | "del" | "ctx" | "meta";

export interface DiffRow {
  /** 1-based index within the rendered slice (matches HunkFold coordinates). */
  readonly sliceIndex: number;
  /** 1-based index within the original DiffHunk.content. */
  readonly bodyIndex: number;
  readonly kind: DiffRowKind;
  readonly oldLine: number | null;
  readonly newLine: number | null;
  /** Line content without the leading '+', '-', or ' ' marker. */
  readonly text: string;
}

export type RenderedHunkItem =
  | { readonly type: "row"; readonly row: DiffRow }
  | {
      readonly type: "fold";
      readonly key: string;
      readonly reason: string;
      readonly additions: number;
      readonly deletions: number;
      readonly rows: readonly DiffRow[];
    };

/**
 * Parses a DiffHunk (or a 1-based inclusive sub-hunk slice) into numbered diff
 * rows with accurate old/new file line numbers even when a git hunk is split
 * across multiple walkthrough steps.
 */
export function parseHunkRows(hunk: DiffHunk, slice?: { lineStart: number; lineEnd: number }): DiffRow[] {
  const rawLines = hunk.content ? hunk.content.split("\n") : [];
  if (rawLines.length === 0) return [];

  const start = slice && slice.lineStart > 0 ? slice.lineStart : 1;
  const end = slice && slice.lineEnd > 0 ? Math.min(slice.lineEnd, rawLines.length) : rawLines.length;

  let oldLn = hunk.oldStart;
  let newLn = hunk.newStart;
  const rows: DiffRow[] = [];

  for (let i = 0; i < rawLines.length; i++) {
    const raw = rawLines[i]!;
    const bodyIndex = i + 1;
    const prefix = raw[0] ?? " ";
    let kind: DiffRowKind = "ctx";
    let rowOld: number | null = null;
    let rowNew: number | null = null;
    let text = raw.slice(1);

    if (prefix === "+") {
      kind = "add";
      rowNew = newLn;
      newLn++;
    } else if (prefix === "-") {
      kind = "del";
      rowOld = oldLn;
      oldLn++;
    } else if (prefix === "\\") {
      kind = "meta";
      text = raw;
    } else {
      kind = "ctx";
      rowOld = oldLn;
      rowNew = newLn;
      oldLn++;
      newLn++;
    }

    if (bodyIndex >= start && bodyIndex <= end) {
      rows.push({
        sliceIndex: bodyIndex - start + 1,
        bodyIndex,
        kind,
        oldLine: rowOld,
        newLine: rowNew,
        text,
      });
    }
  }
  return rows;
}

/**
 * Applies HunkFolds to parsed diff rows unless disabled or
 * individually expanded by the viewer.
 */
export function applyHunkFolds(
  rows: readonly DiffRow[],
  folds: readonly HunkFold[],
  expandedKeys: ReadonlySet<string>,
  showRaw: boolean,
): RenderedHunkItem[] {
  if (showRaw || folds.length === 0) {
    return rows.map((row) => ({ type: "row", row }));
  }

  const sorted = [...folds].sort((a, b) => a.startLine - b.startLine);
  const out: RenderedHunkItem[] = [];
  let foldCursor = 0;

  for (let i = 0; i < rows.length; ) {
    const row = rows[i]!;
    while (foldCursor < sorted.length && sorted[foldCursor]!.endLine < row.sliceIndex) {
      foldCursor++;
    }
    const f = sorted[foldCursor];
    if (f && row.sliceIndex >= f.startLine && row.sliceIndex <= f.endLine) {
      const key = `${f.startLine}-${f.endLine}`;
      const bucket: DiffRow[] = [];
      let additions = 0;
      let deletions = 0;
      while (i < rows.length && rows[i]!.sliceIndex <= f.endLine) {
        const cur = rows[i]!;
        bucket.push(cur);
        if (cur.kind === "add") additions++;
        else if (cur.kind === "del") deletions++;
        i++;
      }
      if (expandedKeys.has(key)) {
        for (const r of bucket) out.push({ type: "row", row: r });
      } else {
        out.push({
          type: "fold",
          key,
          reason: f.reason,
          additions,
          deletions,
          rows: bucket,
        });
      }
      foldCursor++;
      continue;
    }
    out.push({ type: "row", row });
    i++;
  }
  return out;
}

export interface FileStepRef {
  readonly stepIndex: number;
  readonly stepTitle: string;
  readonly isOther: boolean;
}

/** Maps each file path to the distinct walkthrough steps that touch it, in reading order. */
export function buildFileStepsIndex(wt: ReviewWalkthrough): Map<string, FileStepRef[]> {
  const hunkById = new Map(wt.hunks.map((h) => [h.id, h]));
  const map = new Map<string, FileStepRef[]>();
  for (const step of wt.steps) {
    const isOther = step.kind === WalkthroughStepKind.OTHER;
    const seenPaths = new Set<string>();
    for (const sh of step.hunks) {
      const h = hunkById.get(sh.hunkId);
      if (!h || seenPaths.has(h.path)) continue;
      seenPaths.add(h.path);
      let list = map.get(h.path);
      if (!list) {
        list = [];
        map.set(h.path, list);
      }
      list.push({ stepIndex: step.index, stepTitle: step.title, isOther });
    }
  }
  return map;
}

/** Maps each hunk ID to the walkthrough step(s) referencing it. */
export function buildHunkStepsIndex(wt: ReviewWalkthrough): Map<string, FileStepRef[]> {
  const map = new Map<string, FileStepRef[]>();
  for (const step of wt.steps) {
    const isOther = step.kind === WalkthroughStepKind.OTHER;
    for (const sh of step.hunks) {
      let list = map.get(sh.hunkId);
      if (!list) {
        list = [];
        map.set(sh.hunkId, list);
      }
      if (!list.some((x) => x.stepIndex === step.index)) {
        list.push({ stepIndex: step.index, stepTitle: step.title, isOther });
      }
    }
  }
  return map;
}

/** Line delta (+additions / -deletions) for a StepHunk (respecting sub-hunk slices). */
export function stepHunkDelta(sh: StepHunk, hunk: DiffHunk | undefined): { additions: number; deletions: number } {
  if (!hunk) return { additions: 0, deletions: 0 };
  if (sh.lineStart <= 0 && sh.lineEnd <= 0) {
    return { additions: hunk.additions, deletions: hunk.deletions };
  }
  const rows = parseHunkRows(hunk, { lineStart: sh.lineStart, lineEnd: sh.lineEnd });
  let additions = 0;
  let deletions = 0;
  for (const r of rows) {
    if (r.kind === "add") additions++;
    else if (r.kind === "del") deletions++;
  }
  return { additions, deletions };
}

/** Aggregate additions, deletions, and distinct files touched by a step. */
export function stepSummaryStats(step: WalkthroughStep, hunkById: ReadonlyMap<string, DiffHunk>) {
  let additions = 0;
  let deletions = 0;
  const files: string[] = [];
  const seen = new Set<string>();
  for (const sh of step.hunks) {
    const h = hunkById.get(sh.hunkId);
    if (!h) continue;
    const d = stepHunkDelta(sh, h);
    additions += d.additions;
    deletions += d.deletions;
    if (!seen.has(h.path)) {
      seen.add(h.path);
      files.push(h.path);
    }
  }
  return { additions, deletions, files };
}

/**
 * Matches review Findings whose file + line range fall on or near this hunk
 * (within 3 lines of context) so Bug Catcher annotations appear inline inside
 * the walkthrough and file views.
 */
export function findingsForHunk(
  findings: readonly Finding[],
  hunk: DiffHunk,
  slice?: { lineStart: number; lineEnd: number },
): Finding[] {
  const rows = parseHunkRows(hunk, slice);
  let minNew = Infinity;
  let maxNew = -Infinity;
  let minOld = Infinity;
  let maxOld = -Infinity;
  for (const r of rows) {
    if (r.newLine !== null) {
      if (r.newLine < minNew) minNew = r.newLine;
      if (r.newLine > maxNew) maxNew = r.newLine;
    }
    if (r.oldLine !== null) {
      if (r.oldLine < minOld) minOld = r.oldLine;
      if (r.oldLine > maxOld) maxOld = r.oldLine;
    }
  }
  const pad = 3;
  return findings.filter((f) =>
    f.locations.some((loc) => {
      if (loc.path !== hunk.path && loc.path !== hunk.oldPath) return false;
      if (loc.startLine === 0) return true;
      const locEnd = loc.endLine >= loc.startLine ? loc.endLine : loc.startLine;
      const hitsNew = maxNew >= 0 && loc.startLine <= maxNew + pad && locEnd >= minNew - pad;
      const hitsOld = maxOld >= 0 && loc.startLine <= maxOld + pad && locEnd >= minOld - pad;
      return hitsNew || hitsOld;
    }),
  );
}

/**
 * Builds a valid unified git patch string for a DiffHunk (or sub-hunk slice),
 * optionally splitting around unexpanded HunkFolds so @pierre/diffs renders
 * accurate file line numbers, syntax highlighting, word diffs, and split/unified
 * layouts.
 */
export function buildHunkPatch(
  hunk: DiffHunk,
  slice?: { lineStart: number; lineEnd: number },
  folds: readonly HunkFold[] = [],
  expandedFolds: ReadonlySet<string> = new Set(),
  showRaw = false,
): string {
  const rows = parseHunkRows(hunk, slice);
  if (rows.length === 0) return "";

  const items = applyHunkFolds(rows, folds, expandedFolds, showRaw);
  const segments: DiffRow[][] = [];
  let current: DiffRow[] = [];
  for (const item of items) {
    if (item.type === "row") {
      current.push(item.row);
    } else if (current.length > 0) {
      segments.push(current);
      current = [];
    }
  }
  if (current.length > 0) segments.push(current);
  if (segments.length === 0) return "";

  const oldPath = hunk.oldPath || hunk.path;
  const newPath = hunk.path || oldPath;
  const out: string[] = [
    `diff --git a/${oldPath} b/${newPath}`,
    `--- a/${oldPath}`,
    `+++ b/${newPath}`,
  ];

  for (let s = 0; s < segments.length; s++) {
    const seg = segments[s]!;
    let oldStart = 0;
    let oldCount = 0;
    let newStart = 0;
    let newCount = 0;
    const body: string[] = [];

    for (const r of seg) {
      if (r.kind === "add") {
        if (newStart === 0 && r.newLine !== null) newStart = r.newLine;
        newCount++;
        body.push(`+${r.text}`);
      } else if (r.kind === "del") {
        if (oldStart === 0 && r.oldLine !== null) oldStart = r.oldLine;
        oldCount++;
        body.push(`-${r.text}`);
      } else if (r.kind === "meta") {
        body.push(r.text);
      } else {
        if (oldStart === 0 && r.oldLine !== null) oldStart = r.oldLine;
        if (newStart === 0 && r.newLine !== null) newStart = r.newLine;
        oldCount++;
        newCount++;
        body.push(` ${r.text}`);
      }
    }

    if (oldStart === 0) oldStart = Math.max(0, hunk.oldStart);
    if (newStart === 0) newStart = Math.max(0, hunk.newStart);
    const ctx = s === 0 && hunk.headerContext ? ` ${hunk.headerContext}` : "";
    out.push(`@@ -${oldStart},${oldCount} +${newStart},${newCount} @@${ctx}`);
    out.push(...body);
  }

  return `${out.join("\n")}\n`;
}

/**
 * Parses a DiffHunk (or slice + folds) into a @pierre/diffs FileDiffMetadata
 * object with a stable cacheKey for worker-pool highlighting reuse.
 */
export function parseHunkFileDiff(
  hunk: DiffHunk,
  slice?: { lineStart: number; lineEnd: number },
  folds: readonly HunkFold[] = [],
  expandedFolds: ReadonlySet<string> = new Set(),
  showRaw = false,
): FileDiffMetadata | undefined {
  const patch = buildHunkPatch(hunk, slice, folds, expandedFolds, showRaw);
  if (!patch) return undefined;
  const cacheKeyPrefix = [
    hunk.id,
    slice ? `${slice.lineStart}-${slice.lineEnd}` : "full",
    showRaw ? "raw" : [...expandedFolds].sort().join(","),
  ].join(":");
  const parsed = parsePatchFiles(patch, { cacheKeyPrefix });
  return parsed[0]?.files[0];
}

/**
 * Resolves a line number on a diff side ("additions" | "deletions") to a
 * guaranteed rendered line inside the hunk/slice so @pierre/diffs always
 * attaches the annotation visibly even if a finding spans past a hunk edge.
 */
export function resolveAnchorLineInHunk(
  hunk: DiffHunk,
  slice: { lineStart: number; lineEnd: number } | undefined,
  preferredSide: "additions" | "deletions",
  targetLine: number,
): { side: "additions" | "deletions"; lineNumber: number } | null {
  const rows = parseHunkRows(hunk, slice);
  const addLines: number[] = [];
  const delLines: number[] = [];
  for (const r of rows) {
    if (r.newLine !== null) addLines.push(r.newLine);
    if (r.oldLine !== null) delLines.push(r.oldLine);
  }
  const pickNearest = (lines: number[]) => {
    if (lines.length === 0) return null;
    if (targetLine <= 0) return lines[0]!;
    let best = lines[0]!;
    let bestDist = Math.abs(best - targetLine);
    for (const ln of lines) {
      const dist = Math.abs(ln - targetLine);
      if (dist < bestDist) {
        best = ln;
        bestDist = dist;
      }
    }
    return best;
  };
  if (preferredSide === "deletions") {
    const ln = pickNearest(delLines);
    if (ln !== null) return { side: "deletions", lineNumber: ln };
    const fallback = pickNearest(addLines);
    return fallback !== null ? { side: "additions", lineNumber: fallback } : null;
  }
  const ln = pickNearest(addLines);
  if (ln !== null) return { side: "additions", lineNumber: ln };
  const fallback = pickNearest(delLines);
  return fallback !== null ? { side: "deletions", lineNumber: fallback } : null;
}

/**
 * Line-anchored comments (startLine > 0) belonging to this hunk/slice, matched
 * either by explicit hunkId or by path + line range overlap.
 */
export function lineAnchoredComments(
  events: readonly ReviewEvent[],
  hunk: DiffHunk,
  slice?: { lineStart: number; lineEnd: number },
): ReviewEvent[] {
  const rows = parseHunkRows(hunk, slice);
  let minNew = Infinity;
  let maxNew = -Infinity;
  let minOld = Infinity;
  let maxOld = -Infinity;
  for (const r of rows) {
    if (r.newLine !== null) {
      if (r.newLine < minNew) minNew = r.newLine;
      if (r.newLine > maxNew) maxNew = r.newLine;
    }
    if (r.oldLine !== null) {
      if (r.oldLine < minOld) minOld = r.oldLine;
      if (r.oldLine > maxOld) maxOld = r.oldLine;
    }
  }
  return events.filter((e) => {
    if (e.what !== "responded" || e.findingId !== 0 || e.startLine <= 0) return false;
    if (e.hunkId && e.hunkId !== hunk.id) return false;
    if (e.path && e.path !== hunk.path && e.path !== hunk.oldPath) return false;
    const end = e.endLine >= e.startLine ? e.endLine : e.startLine;
    if (e.lineSide === "deletions") {
      if (maxOld >= 0 && e.startLine <= maxOld && end >= minOld) return true;
      return Boolean(e.hunkId && e.hunkId === hunk.id && !slice);
    }
    if (maxNew >= 0 && e.startLine <= maxNew && end >= minNew) return true;
    return Boolean(e.hunkId && e.hunkId === hunk.id && !slice);
  });
}

/** Responses anchored to a specific walkthrough step (and optionally a specific hunk, excluding line-anchored comments). */
export function walkthroughComments(events: readonly ReviewEvent[], stepIndex: number, hunkId?: string): ReviewEvent[] {
  return events.filter((e) => {
    if (e.what !== "responded" || e.findingId !== 0) return false;
    if (hunkId !== undefined) {
      return e.hunkId === hunkId && e.startLine === 0 && (e.walkthroughStep === stepIndex || e.walkthroughStep === 0);
    }
    return e.walkthroughStep === stepIndex && e.hunkId === "" && e.startLine === 0;
  });
}

/** Percentage of changed lines removed/folded as non-essential noise (0..100). */
export function noiseReductionPercent(stats?: WalkthroughStats): number {
  if (!stats || stats.totalChangedLines <= 0) return 0;
  const visibleEssential = Math.max(0, stats.essentialChangedLines - stats.foldedChangedLines);
  const removed = Math.max(0, stats.totalChangedLines - visibleEssential);
  return Math.min(100, Math.round((removed / stats.totalChangedLines) * 100));
}

export interface OtherCategoryGroup {
  readonly kind: DiffFilterKind;
  readonly label: string;
  readonly shortLabel: string;
  readonly description: string;
  readonly hunks: readonly StepHunk[];
  readonly files: readonly string[];
  readonly additions: number;
  readonly deletions: number;
  readonly changedLines: number;
  readonly percentOfOther: number;
  readonly percentOfTotal: number;
}

const OTHER_CATEGORY_META: Record<
  DiffFilterKind,
  { label: string; shortLabel: string; description: string; tieBreak: number }
> = {
  [DiffFilterKind.GENERATED]: {
    label: "Generated & lockfiles",
    shortLabel: "Generated",
    description: "Auto-generated code, protobuf bindings, snapshots, and lockfiles",
    tieBreak: 0,
  },
  [DiffFilterKind.BOILERPLATE]: {
    label: "Non-essential & boilerplate",
    shortLabel: "Non-essential",
    description: "Mechanical wiring, formatting, or low-signal edits set aside from the story",
    tieBreak: 1,
  },
  [DiffFilterKind.MOVED]: {
    label: "Moved code",
    shortLabel: "Moved",
    description: "Code relocated verbatim across hunks or files",
    tieBreak: 2,
  },
  [DiffFilterKind.IMPORTS]: {
    label: "Imports & includes",
    shortLabel: "Imports",
    description: "Pure import, include, or dependency declaration churn",
    tieBreak: 3,
  },
  [DiffFilterKind.ESSENTIAL]: {
    label: "Other changes",
    shortLabel: "Other",
    description: "Changes set aside from the primary narrative steps",
    tieBreak: 4,
  },
  [DiffFilterKind.UNSPECIFIED]: {
    label: "Other changes",
    shortLabel: "Other",
    description: "Changes set aside from the primary narrative steps",
    tieBreak: 5,
  },
};

function effectiveOtherFilterKind(sh: StepHunk, hunk: DiffHunk): DiffFilterKind {
  const raw = sh.filterKind !== DiffFilterKind.UNSPECIFIED ? sh.filterKind : hunk.filterKind;
  if (raw === DiffFilterKind.UNSPECIFIED || raw === DiffFilterKind.ESSENTIAL) {
    return DiffFilterKind.BOILERPLATE;
  }
  return raw;
}

/**
 * Groups hunks in the final "Other changes" step by noise category, computing
 * per-category line counts, file counts, and percentages so reviewers can see
 * at a glance how many lines belong to generated code, imports, moves, or
 * boilerplate before expanding anything. Sorted largest-first by changed lines.
 */
export function groupOtherHunksByCategory(
  step: WalkthroughStep | undefined,
  hunkById: ReadonlyMap<string, DiffHunk>,
  totalChangedLines?: number,
): OtherCategoryGroup[] {
  if (!step || step.hunks.length === 0) return [];

  const buckets = new Map<
    DiffFilterKind,
    { hunks: StepHunk[]; files: string[]; seenFiles: Set<string>; additions: number; deletions: number }
  >();

  let otherTotalLines = 0;

  for (const sh of step.hunks) {
    const h = hunkById.get(sh.hunkId);
    if (!h) continue;
    const kind = effectiveOtherFilterKind(sh, h);
    let bucket = buckets.get(kind);
    if (!bucket) {
      bucket = { hunks: [], files: [], seenFiles: new Set(), additions: 0, deletions: 0 };
      buckets.set(kind, bucket);
    }
    const delta = stepHunkDelta(sh, h);
    bucket.hunks.push(sh);
    bucket.additions += delta.additions;
    bucket.deletions += delta.deletions;
    otherTotalLines += delta.additions + delta.deletions;
    if (!bucket.seenFiles.has(h.path)) {
      bucket.seenFiles.add(h.path);
      bucket.files.push(h.path);
    }
  }

  const groups: OtherCategoryGroup[] = [];
  for (const [kind, bucket] of buckets) {
    const meta = OTHER_CATEGORY_META[kind] ?? OTHER_CATEGORY_META[DiffFilterKind.BOILERPLATE];
    const changedLines = bucket.additions + bucket.deletions;
    const percentOfOther = otherTotalLines > 0 ? Math.round((changedLines / otherTotalLines) * 100) : 0;
    const percentOfTotal =
      totalChangedLines && totalChangedLines > 0 ? Math.round((changedLines / totalChangedLines) * 100) : 0;
    groups.push({
      kind,
      label: meta.label,
      shortLabel: meta.shortLabel,
      description: meta.description,
      hunks: bucket.hunks,
      files: bucket.files,
      additions: bucket.additions,
      deletions: bucket.deletions,
      changedLines,
      percentOfOther,
      percentOfTotal,
    });
  }

  groups.sort((a, b) => {
    if (b.changedLines !== a.changedLines) return b.changedLines - a.changedLines;
    const ta = OTHER_CATEGORY_META[a.kind]?.tieBreak ?? 99;
    const tb = OTHER_CATEGORY_META[b.kind]?.tieBreak ?? 99;
    return ta - tb;
  });

  return groups;
}

/** Deterministic comma-separated count for line/hunk totals (e.g. 6,302). */
export function formatCount(n: number): string {
  return n.toLocaleString("en-US");
}

export function filterKindLabel(kind: DiffFilterKind): string {
  switch (kind) {
    case DiffFilterKind.IMPORTS:
      return "imports";
    case DiffFilterKind.GENERATED:
      return "generated";
    case DiffFilterKind.MOVED:
      return "moved";
    case DiffFilterKind.BOILERPLATE:
      return "non-essential";
    case DiffFilterKind.ESSENTIAL:
      return "essential";
    default:
      return "other";
  }
}

export function stepKindLabel(kind: WalkthroughStepKind): string {
  switch (kind) {
    case WalkthroughStepKind.CORE:
      return "core";
    case WalkthroughStepKind.SUPPORTING:
      return "supporting";
    case WalkthroughStepKind.TESTS:
      return "tests";
    case WalkthroughStepKind.OTHER:
      return "other";
    default:
      return "step";
  }
}

/** Folder-compressed tree node for the Devin-Review-style File Tree view. */
export interface FileTreeNode {
  readonly name: string;
  readonly path: string;
  readonly file?: DiffFile;
  readonly children: FileTreeNode[];
}

export function buildFileTree(files: readonly DiffFile[]): FileTreeNode[] {
  interface MutableDir {
    name: string;
    path: string;
    dirs: Map<string, MutableDir>;
    files: DiffFile[];
  }
  const root: MutableDir = { name: "", path: "", dirs: new Map(), files: [] };

  for (const f of files) {
    const parts = f.path.split("/").filter(Boolean);
    let cur = root;
    for (let i = 0; i < parts.length - 1; i++) {
      const seg = parts[i]!;
      let next = cur.dirs.get(seg);
      if (!next) {
        next = { name: seg, path: cur.path ? `${cur.path}/${seg}` : seg, dirs: new Map(), files: [] };
        cur.dirs.set(seg, next);
      }
      cur = next;
    }
    cur.files.push(f);
  }

  function compress(dir: MutableDir): FileTreeNode[] {
    const nodes: FileTreeNode[] = [];
    const sortedDirs = [...dir.dirs.values()].sort((a, b) => a.name.localeCompare(b.name));
    for (let d of sortedDirs) {
      let label = d.name;
      while (d.files.length === 0 && d.dirs.size === 1) {
        const only = [...d.dirs.values()][0]!;
        label = `${label}/${only.name}`;
        d = only;
      }
      nodes.push({ name: label, path: d.path, children: compress(d) });
    }
    const sortedFiles = [...dir.files].sort((a, b) => a.path.localeCompare(b.path));
    for (const f of sortedFiles) {
      const base = f.path.split("/").pop() ?? f.path;
      nodes.push({ name: base, path: f.path, file: f, children: [] });
    }
    return nodes;
  }

  return compress(root);
}

/** Split a file path into directory prefix + bold basename for crisp UI display. */
export function splitPath(path: string): { dir: string; base: string } {
  const idx = path.lastIndexOf("/");
  if (idx < 0) return { dir: "", base: path };
  return { dir: path.slice(0, idx + 1), base: path.slice(idx + 1) };
}
