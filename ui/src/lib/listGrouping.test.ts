import { create } from "@bufbuild/protobuf";
import { describe, expect, it } from "vitest";
import { BaseSchema, BaseState, ReviewSchema, ReviewState, ReviewerSchema, SessionSchema, SessionWorkspaceSchema } from "../api";
import { baseStandings } from "./projects";
import { byStage, reviewModels, reviewStage } from "./reviews";
import { workspacesByNode } from "./sessions";

describe("workspacesByNode", () => {
  it("lists each node once, nodes still held first, with how many were released", () => {
    const ws = (id: string, nodeId: string, released: boolean) => create(SessionWorkspaceSchema, { id, nodeId, releasedAt: released ? 1n : undefined });
    const session = create(SessionSchema, {
      workspaces: [ws("a", "n1", true), ws("b", "n2", true), ws("c", "n1", true), ws("d", "n2", false), ws("e", "n1", true)],
    });
    expect(workspacesByNode(session).map((g) => [g.nodeId, g.live.map((w) => w.id), g.released])).toEqual([
      ["n2", ["d"], 1],
      ["n1", [], 3],
    ]);
  });
});

describe("baseStandings", () => {
  const base = (nodeId: string, generation: number, state: BaseState, runtime = "") => create(BaseSchema, { nodeId, generation, state, runtime });
  it("names each place once, counting superseded failures instead of listing them", () => {
    const st = baseStandings(
      [
        base("mac", 1, BaseState.FAILED),
        base("mac", 2, BaseState.FAILED),
        base("mac", 3, BaseState.WARM),
        base("ubu1", 2, BaseState.WARM),
        base("ubu1", 3, BaseState.FAILED),
      ],
      (id) => id,
    );
    expect(st).toEqual({ generation: 3, warm: ["mac", "ubu1"], building: [], failed: ["ubu1"], earlierFailures: 2 });
  });
  it("tells a node's runtimes apart only when it keeps bases in more than one", () => {
    const st = baseStandings([base("ubu1", 1, BaseState.WARM, "vm"), base("ubu1", 1, BaseState.WARM, "container"), base("mac", 1, BaseState.WARM, "vm")], (id) => id);
    expect(st.warm).toEqual(["mac", "ubu1 (container)", "ubu1 (vm)"]);
  });
});

describe("review stages", () => {
  const review = (id: number, state: ReviewState, open = 0) => create(ReviewSchema, { id, state, open });
  it("puts findings to decide first, then reviews under way, then those waiting to close", () => {
    const rs = [review(1, ReviewState.DONE), review(2, ReviewState.REQUESTED), review(3, ReviewState.IN_PROGRESS), review(4, ReviewState.DONE, 2), review(5, ReviewState.DONE, 1)];
    expect(byStage(rs).map((r) => r.id)).toEqual([5, 4, 3, 2, 1]);
    expect(reviewStage(review(6, ReviewState.CLOSED))).toBe(4);
  });
  it("names the implementer's model and each reviewer's once", () => {
    const r = create(ReviewSchema, { implementerModel: "claude-opus-5-5", reviewers: [create(ReviewerSchema, { model: "gpt-6.2-astra" }), create(ReviewerSchema, { model: "claude-opus-5-5" })] });
    expect(reviewModels(r)).toEqual(["claude-opus-5-5", "gpt-6.2-astra"]);
  });
});

describe("toResolve", () => {
  it("counts a done review's accepted findings as well as its undecided ones", () => {
    const done = create(ReviewSchema, { id: 1, state: ReviewState.DONE, open: 0, accepted: 2 });
    expect(reviewStage(done)).toBe(0);
    expect(byStage([create(ReviewSchema, { id: 2, state: ReviewState.IN_PROGRESS }), done]).map((r) => r.id)).toEqual([1, 2]);
  });
});
