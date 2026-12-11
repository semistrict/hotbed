import type { DiffHunk } from "../api";
import { splitPath } from "./walkthrough";

export interface PendingReviewComment {
  readonly id: string;
  readonly text: string;
  readonly walkthroughStep: number;
  readonly hunkId: string;
  readonly path: string;
  readonly lineSide: "additions" | "deletions" | "";
  readonly startLine: number;
  readonly endLine: number;
  readonly createdAt: number;
}

export type NewPendingReviewComment = Omit<PendingReviewComment, "id" | "createdAt">;

function storageKey(reviewId: number): string {
  return `hotbed:review:pending-comments:${reviewId}`;
}

export function loadPendingComments(reviewId: number): PendingReviewComment[] {
  try {
    const raw = localStorage.getItem(storageKey(reviewId));
    if (!raw) return [];
    const parsed = JSON.parse(raw);
    if (!Array.isArray(parsed)) return [];
    return parsed.filter(
      (item): item is PendingReviewComment =>
        typeof item === "object" &&
        item !== null &&
        typeof item.id === "string" &&
        typeof item.text === "string" &&
        typeof item.walkthroughStep === "number" &&
        typeof item.hunkId === "string" &&
        typeof item.path === "string" &&
        (item.lineSide === "additions" || item.lineSide === "deletions" || item.lineSide === "") &&
        typeof item.startLine === "number" &&
        typeof item.endLine === "number" &&
        typeof item.createdAt === "number",
    );
  } catch {
    return [];
  }
}

export function savePendingComments(reviewId: number, comments: readonly PendingReviewComment[]): void {
  try {
    if (comments.length === 0) {
      localStorage.removeItem(storageKey(reviewId));
    } else {
      localStorage.setItem(storageKey(reviewId), JSON.stringify(comments));
    }
  } catch {
    // ignore storage quota/privacy errors
  }
}

export function createPendingComment(input: NewPendingReviewComment): PendingReviewComment {
  const startLine = input.startLine > 0 ? input.startLine : 0;
  const endLine = startLine > 0 ? Math.max(startLine, input.endLine || startLine) : 0;
  return {
    id: `draft-${Date.now().toString(36)}-${Math.random().toString(36).slice(2, 8)}`,
    text: input.text.trim(),
    walkthroughStep: input.walkthroughStep,
    hunkId: input.hunkId.trim(),
    path: input.path.trim(),
    lineSide: startLine > 0 ? input.lineSide || "additions" : "",
    startLine,
    endLine,
    createdAt: Date.now(),
  };
}

export function formatPendingAnchor(c: PendingReviewComment): string {
  if (c.path) {
    const { base } = splitPath(c.path);
    const label = base || c.path;
    if (c.startLine > 0) {
      const range = c.endLine > c.startLine ? `${c.startLine}–${c.endLine}` : `${c.startLine}`;
      const old = c.lineSide === "deletions" ? " (old)" : "";
      return `${label}:${range}${old}`;
    }
    if (c.hunkId) return `${label} (${c.hunkId})`;
    return label;
  }
  if (c.walkthroughStep > 0) {
    return c.hunkId ? `Step ${c.walkthroughStep} (${c.hunkId})` : `Step ${c.walkthroughStep}`;
  }
  if (c.hunkId) return c.hunkId;
  return "General";
}

export function pendingLineCommentsForHunk(
  comments: readonly PendingReviewComment[],
  hunk: DiffHunk,
  slice?: { lineStart: number; lineEnd: number },
): PendingReviewComment[] {
  const newLo = slice && slice.lineStart > 0 ? slice.lineStart : hunk.newStart;
  const newHi =
    slice && slice.lineEnd > 0 ? slice.lineEnd : hunk.newStart + Math.max(hunk.newCount, 1) - 1;
  const oldLo = hunk.oldStart;
  const oldHi = hunk.oldStart + Math.max(hunk.oldCount, 1) - 1;

  return comments.filter((c) => {
    if (c.startLine <= 0) return false;
    if (c.hunkId && c.hunkId === hunk.id) {
      if (slice && (slice.lineStart > 0 || slice.lineEnd > 0) && c.lineSide !== "deletions") {
        const end = c.endLine >= c.startLine ? c.endLine : c.startLine;
        return end >= newLo && c.startLine <= newHi;
      }
      return true;
    }
    if (c.path !== hunk.path && c.path !== hunk.oldPath) return false;
    const end = c.endLine >= c.startLine ? c.endLine : c.startLine;
    if (c.lineSide === "deletions") {
      return end >= oldLo && c.startLine <= oldHi;
    }
    return end >= newLo && c.startLine <= newHi;
  });
}

export function pendingHunkComments(
  comments: readonly PendingReviewComment[],
  stepIndex: number,
  hunkId?: string,
): PendingReviewComment[] {
  return comments.filter((c) => {
    if (c.startLine > 0) return false;
    if (hunkId !== undefined) {
      return c.hunkId === hunkId;
    }
    return c.walkthroughStep === stepIndex && c.hunkId === "";
  });
}
