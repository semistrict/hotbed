import { describe, expect, it } from "vitest";
import { formatHotbedUrl, parseHotbedUrl, routeToExpoPath } from "./links";

describe("Universal Links and Hotbed URL parsing", () => {
  it("parses HTTPS universal links for all core native screens", () => {
    expect(parseHotbedUrl("https://hotbed.semistrict.com/")).toEqual({ kind: "home" });
    expect(parseHotbedUrl("https://hotbed.semistrict.com/questions")).toEqual({
      kind: "questions",
      tab: undefined,
      sort: undefined,
    });
    expect(parseHotbedUrl("https://hotbed.semistrict.com/questions?tab=outbox&sort=updated")).toEqual({
      kind: "questions",
      tab: "outbox",
      sort: "updated",
    });
    expect(parseHotbedUrl("https://hotbed.semistrict.com/questions/715")).toEqual({ kind: "question", id: 715 });
    expect(parseHotbedUrl("https://hotbed.semistrict.com/board?q=cladefs&label=area%3Dvm")).toEqual({
      kind: "board",
      q: "cladefs",
      label: "area=vm",
      by: undefined,
    });
    expect(parseHotbedUrl("https://hotbed.semistrict.com/board/12637")).toEqual({ kind: "boardThread", id: "12637" });
    expect(parseHotbedUrl("https://hotbed.semistrict.com/tasks?tab=blocked&q=fuse")).toEqual({
      kind: "tasks",
      tab: "blocked",
      q: "fuse",
    });
    expect(parseHotbedUrl("https://hotbed.semistrict.com/commands?state=running&node=ubu1")).toEqual({
      kind: "commands",
      state: "running",
      node: "ubu1",
      repo: undefined,
      outcome: undefined,
    });
    expect(parseHotbedUrl("https://hotbed.semistrict.com/commands/cmd_abc123")).toEqual({
      kind: "command",
      id: "cmd_abc123",
    });
    expect(parseHotbedUrl("https://hotbed.semistrict.com/history?outcome=failed")).toEqual({
      kind: "commands",
      state: undefined,
      node: undefined,
      repo: undefined,
      outcome: "failed",
    });
    expect(parseHotbedUrl("https://hotbed.semistrict.com/sessions/noted-koala")).toEqual({
      kind: "session",
      id: "noted-koala",
    });
    expect(parseHotbedUrl("https://hotbed.semistrict.com/reviews/42")).toEqual({ kind: "review", id: 42 });
    expect(parseHotbedUrl("https://hotbed.semistrict.com/ci/run-99?job=test-linux")).toEqual({
      kind: "ciRun",
      id: "run-99",
      job: "test-linux",
    });
    expect(parseHotbedUrl("https://hotbed.semistrict.com/cluster")).toEqual({ kind: "cluster" });
    expect(parseHotbedUrl("https://hotbed.semistrict.com/nodes/asahimbp")).toEqual({
      kind: "node",
      hostname: "asahimbp",
    });
  });

  it("parses custom-scheme hotbed:// links identically to HTTPS universal links", () => {
    expect(parseHotbedUrl("hotbed://questions/42")).toEqual({ kind: "question", id: 42 });
    expect(parseHotbedUrl("hotbed://board/13382")).toEqual({ kind: "boardThread", id: "13382" });
    expect(parseHotbedUrl("hotbed://commands/c-1")).toEqual({ kind: "command", id: "c-1" });
    expect(parseHotbedUrl("hotbed://nodes/ubu1")).toEqual({ kind: "node", hostname: "ubu1" });
    expect(parseHotbedUrl("hotbed://tasks?tab=ready")).toEqual({ kind: "tasks", tab: "ready", q: undefined });
  });

  it("maps unsupported desktop-only cockpit routes to webOnly fallback", () => {
    const parsed = parseHotbedUrl("https://hotbed.semistrict.com/admin-explorer?table=nodes");
    expect(parsed).toEqual({
      kind: "webOnly",
      path: "/admin-explorer?table=nodes",
      url: "https://hotbed.semistrict.com/admin-explorer?table=nodes",
    });
    expect(routeToExpoPath(parsed!)).toContain("/open-web?");
  });

  it("converts parsed routes to Expo Router paths and canonical web URLs", () => {
    const q = parseHotbedUrl("https://hotbed.semistrict.com/questions/715")!;
    expect(routeToExpoPath(q)).toBe("/questions/715");
    expect(formatHotbedUrl(q)).toBe("https://hotbed.semistrict.com/questions/715");

    const tasks = parseHotbedUrl("https://hotbed.semistrict.com/tasks?tab=ready")!;
    expect(routeToExpoPath(tasks)).toBe("/(tabs)/board?view=tasks&tab=ready");

    const ci = parseHotbedUrl("https://hotbed.semistrict.com/ci/run-7?job=build")!;
    expect(routeToExpoPath(ci)).toBe("/ci/run-7?job=build");
  });

  it("drops invalid query enum values safely instead of crashing", () => {
    expect(parseHotbedUrl("https://hotbed.semistrict.com/questions?tab=bogus&sort=nope")).toEqual({
      kind: "questions",
      tab: undefined,
      sort: undefined,
    });
    expect(parseHotbedUrl("https://hotbed.semistrict.com/questions/not-a-number")).toEqual({
      kind: "webOnly",
      path: "/questions/not-a-number",
      url: "https://hotbed.semistrict.com/questions/not-a-number",
    });
  });
});
