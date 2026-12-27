import { create } from "@bufbuild/protobuf";
import { describe, expect, it } from "vitest";
import { BoardMessageSchema, BoardTaskState, BoardThreadSummarySchema } from "../api";
import { DEFAULT_TASKS_TAB, isTasksTab, TASKS_TABS, taskFix } from "../lib/board";
import {
  canReopenBoardTask,
  orderBoardTasksForDisplay,
  orderBoardThreadsForDisplay,
  tasksRefetchIntervalMs,
} from "./board";

function summary(id: number) {
  return create(BoardThreadSummarySchema, {
    message: create(BoardMessageSchema, { id: BigInt(id), text: `Item ${id}` }),
  });
}

describe("board & tasks viewmodel helpers", () => {
  it("reverses chronological ListBoardThreads pages so newest activity appears first", () => {
    const input = [summary(10), summary(20), summary(30)];
    const out = orderBoardThreadsForDisplay(input);
    expect(out.map((s) => Number(s.message?.id))).toEqual([30, 20, 10]);
    expect(input.map((s) => Number(s.message?.id))).toEqual([10, 20, 30]);
  });

  it("reverses latest-ordered task tabs (newest first) while preserving FIFO order on queue tabs", () => {
    const input = [summary(1), summary(2), summary(3)];
    expect(orderBoardTasksForDisplay(input, true).map((s) => Number(s.message?.id))).toEqual([3, 2, 1]);
    expect(orderBoardTasksForDisplay(input, false).map((s) => Number(s.message?.id))).toEqual([1, 2, 3]);
    expect(input.map((s) => Number(s.message?.id))).toEqual([1, 2, 3]);
  });

  it("only marks FAILED tasks as reopenable, matching BoardStore.reopenTask", () => {
    expect(canReopenBoardTask(BoardTaskState.FAILED)).toBe(true);
    expect(canReopenBoardTask(BoardTaskState.COMPLETED)).toBe(false);
    expect(canReopenBoardTask(BoardTaskState.CANCELED)).toBe(false);
    expect(canReopenBoardTask(BoardTaskState.READY)).toBe(false);
    expect(canReopenBoardTask(BoardTaskState.CLAIMED)).toBe(false);
    expect(canReopenBoardTask(BoardTaskState.BLOCKED)).toBe(false);
    expect(canReopenBoardTask(BoardTaskState.WAITING)).toBe(false);
  });

  it("puts blocked tasks first, and opens on them", () => {
    expect(TASKS_TABS[0]).toMatchObject({ tab: "blocked", states: [BoardTaskState.BLOCKED] });
    expect(DEFAULT_TASKS_TAB).toBe("blocked");
    expect(new Set(TASKS_TABS.map((t) => t.tab)).size).toBe(TASKS_TABS.length);
    expect(isTasksTab("open")).toBe(true);
    expect(isTasksTab("nonsense")).toBe(false);
    expect(isTasksTab(undefined)).toBe(false);
  });

  it("says what a task's fixed-by mark names, and links only web addresses", () => {
    const fix = (fixedBy: string, state = BoardTaskState.READY) =>
      taskFix(create(BoardMessageSchema, { labels: { "fixed-by": fixedBy }, task: { state } }));
    const pr = "https://github.com/semistrict/cladefs/pull/457";
    expect(fix(pr)).toEqual({ label: "close once merged", name: "semistrict/cladefs#457", href: pr });
    expect(fix(pr, BoardTaskState.COMPLETED)?.label).toBe("fixed by");
    expect(fix("https://github.com/semistrict/cladefs/commit/41f2cce2aa")?.name).toBe("semistrict/cladefs@41f2cce");
    expect(fix("41f2cce2")).toEqual({ label: "close once merged", name: "41f2cce2", href: undefined });
    expect(fix("javascript:alert(1)")?.href).toBeUndefined();
    expect(taskFix(create(BoardMessageSchema, { task: { state: BoardTaskState.READY } }))).toBeNull();
    expect(taskFix(create(BoardMessageSchema, { labels: { "fixed-by": pr } }))).toBeNull();
  });

  it("backs off polling on closed-state archive tabs while keeping live queue tabs fast", () => {
    expect(tasksRefetchIntervalMs("open")).toBe(4000);
    expect(tasksRefetchIntervalMs("ready")).toBe(4000);
    expect(tasksRefetchIntervalMs("claimed")).toBe(4000);
    expect(tasksRefetchIntervalMs("blocked")).toBe(4000);
    expect(tasksRefetchIntervalMs("waiting")).toBe(4000);
    expect(tasksRefetchIntervalMs("all")).toBe(4000);
    expect(tasksRefetchIntervalMs("completed")).toBe(15_000);
    expect(tasksRefetchIntervalMs("failed")).toBe(15_000);
    expect(tasksRefetchIntervalMs("canceled")).toBe(15_000);
  });
});
