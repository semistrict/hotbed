import { create } from "@bufbuild/protobuf";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { DiffHunkSchema } from "../api";
import {
  createPendingComment,
  formatPendingAnchor,
  loadPendingComments,
  pendingHunkComments,
  pendingLineCommentsForHunk,
  savePendingComments,
} from "./pendingReview";

describe("pendingReview", () => {
  beforeEach(() => {
    const store = new Map<string, string>();
    vi.stubGlobal("localStorage", {
      getItem: (k: string) => store.get(k) ?? null,
      setItem: (k: string, v: string) => {
        store.set(k, v);
      },
      removeItem: (k: string) => {
        store.delete(k);
      },
      clear: () => store.clear(),
    });
  });

  afterEach(() => {
    vi.unstubAllGlobals();
  });

  it("persists and loads pending comments per review ID", () => {
    const c1 = createPendingComment({
      text: "Handle nil error here",
      walkthroughStep: 1,
      hunkId: "h1",
      path: "cmd/hotbed/review.go",
      lineSide: "additions",
      startLine: 42,
      endLine: 45,
    });
    savePendingComments(1043, [c1]);
    expect(loadPendingComments(1043)).toHaveLength(1);
    expect(loadPendingComments(1043)[0]?.text).toBe("Handle nil error here");
    expect(loadPendingComments(9999)).toEqual([]);

    savePendingComments(1043, []);
    expect(loadPendingComments(1043)).toEqual([]);
  });

  it("formats line, old-side, hunk, and step anchors cleanly", () => {
    expect(
      formatPendingAnchor(
        createPendingComment({
          text: "a",
          walkthroughStep: 1,
          hunkId: "h1",
          path: "ui/src/pages/Review.tsx",
          lineSide: "additions",
          startLine: 10,
          endLine: 14,
        }),
      ),
    ).toBe("Review.tsx:10–14");

    expect(
      formatPendingAnchor(
        createPendingComment({
          text: "b",
          walkthroughStep: 1,
          hunkId: "h1",
          path: "ui/src/pages/Review.tsx",
          lineSide: "deletions",
          startLine: 7,
          endLine: 7,
        }),
      ),
    ).toBe("Review.tsx:7 (old)");

    expect(
      formatPendingAnchor(
        createPendingComment({
          text: "c",
          walkthroughStep: 2,
          hunkId: "",
          path: "",
          lineSide: "",
          startLine: 0,
          endLine: 0,
        }),
      ),
    ).toBe("Step 2");
  });

  it("matches line comments and hunk/step comments accurately", () => {
    const hunk = create(DiffHunkSchema, {
      id: "h1",
      path: "internal/t3bridge/bridge.go",
      oldStart: 10,
      oldCount: 4,
      newStart: 10,
      newCount: 8,
    });
    const lineC = createPendingComment({
      text: "check backoff",
      walkthroughStep: 1,
      hunkId: "h1",
      path: "internal/t3bridge/bridge.go",
      lineSide: "additions",
      startLine: 12,
      endLine: 13,
    });
    const hunkC = createPendingComment({
      text: "overall hunk note",
      walkthroughStep: 1,
      hunkId: "h1",
      path: "internal/t3bridge/bridge.go",
      lineSide: "",
      startLine: 0,
      endLine: 0,
    });
    const stepC = createPendingComment({
      text: "step note",
      walkthroughStep: 1,
      hunkId: "",
      path: "",
      lineSide: "",
      startLine: 0,
      endLine: 0,
    });

    const all = [lineC, hunkC, stepC];
    expect(pendingLineCommentsForHunk(all, hunk)).toEqual([lineC]);
    expect(pendingHunkComments(all, 1, "h1")).toEqual([hunkC]);
    expect(pendingHunkComments(all, 1)).toEqual([stepC]);
  });
});
