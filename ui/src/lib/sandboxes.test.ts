import { create } from "@bufbuild/protobuf";
import { describe, expect, it } from "vitest";
import {
  CommandSchema,
  CommandState,
  FinishedCommandSchema,
  SessionSchema,
  SnapshotSchema,
  WorkspaceSchema,
  WorkspaceState,
} from "../api";
import { d7Sandboxes, isD7Command, isD7Session, nonD7Commands, nonD7History } from "./sandboxes";

describe("d7 sandboxes helpers", () => {
  it("identifies d7 sessions by dy7- prefix or dockyard agent", () => {
    expect(isD7Session({ id: "dy7-abc-123", agent: "other" })).toBe(true);
    expect(isD7Session({ id: "warm-fox", agent: "dockyard7" })).toBe(true);
    expect(isD7Session({ id: "warm-fox", agent: "dockyard" })).toBe(true);
    expect(isD7Session({ id: "warm-fox", agent: "Mac" })).toBe(false);
  });

  it("excludes d7 commands and history from non-d7 views while keeping normal commands", () => {
    const s = create(SnapshotSchema, {
      now: 1_700_000_000_000n,
      sessions: [
        create(SessionSchema, { id: "dy7-aaa", agent: "dockyard7", project: "d7", startedAt: 1_699_999_000_000n, lastActiveAt: 1_699_999_500_000n }),
        create(SessionSchema, { id: "custom-d7", agent: "dockyard7", project: "d7", startedAt: 1_699_999_000_000n, lastActiveAt: 1_699_999_500_000n }),
        create(SessionSchema, { id: "bold-otter", agent: "Mac", project: "hotbed", startedAt: 1_699_999_000_000n, lastActiveAt: 1_699_999_500_000n }),
      ],
      commands: [
        create(CommandSchema, { id: "t3-serve-1", sessionId: "dy7-aaa", kind: "server", state: CommandState.RUNNING }),
        create(CommandSchema, { id: "t3-serve-2", sessionId: "custom-d7", kind: "server", state: CommandState.RUNNING }),
        create(CommandSchema, { id: "cmd-normal", sessionId: "bold-otter", kind: "test", state: CommandState.RUNNING }),
        create(CommandSchema, { id: "cmd-nosess", sessionId: "", kind: "freshen", state: CommandState.RUNNING }),
      ],
      history: [
        create(FinishedCommandSchema, { id: "h-d7", sessionId: "dy7-aaa", state: CommandState.SUCCEEDED }),
        create(FinishedCommandSchema, { id: "h-d7-agent", sessionId: "custom-d7", state: CommandState.FAILED }),
        create(FinishedCommandSchema, { id: "h-normal", sessionId: "bold-otter", state: CommandState.SUCCEEDED }),
      ],
    });

    expect(nonD7Commands(s).map((c) => c.id)).toEqual(["cmd-normal", "cmd-nosess"]);
    expect(nonD7History(s).map((c) => c.id)).toEqual(["h-normal"]);
    expect(isD7Command({ sessionId: "dy7-unknown" })).toBe(true);
    expect(isD7Command({ sessionId: "" })).toBe(false);
  });

  it("groups live and ended d7 sandboxes with workspace, server command, resource totals, and idle countdown", () => {
    const now = 1_700_000_000_000n;
    const s = create(SnapshotSchema, {
      now,
      sessions: [
        create(SessionSchema, {
          id: "dy7-live-1",
          agent: "dockyard7",
          project: "dockyard7",
          startedAt: now - 7_200_000n,
          lastActiveAt: now - 1_200_000n, // 20m ago -> 40m left
        }),
        create(SessionSchema, {
          id: "dy7-ended-1",
          agent: "dockyard7",
          project: "d7",
          startedAt: now - 10_000_000n,
          lastActiveAt: now - 5_000_000n,
          endedAt: now - 1_400_000n,
          endReason: "abandoned: nothing called it for 1h0m0s",
        }),
        create(SessionSchema, {
          id: "normal-session",
          agent: "Mac",
          project: "hotbed",
          startedAt: now - 1000n,
          lastActiveAt: now - 500n,
        }),
      ],
      workspaces: [
        create(WorkspaceSchema, {
          id: "ws-1",
          sessionId: "dy7-live-1",
          agent: "dockyard7",
          nodeId: "n1",
          project: "dockyard7",
          state: WorkspaceState.ACTIVE,
          exclusiveBytes: 2_000_000_000n,
        }),
      ],
      commands: [
        create(CommandSchema, {
          id: "t3-serve-3wxr",
          sessionId: "dy7-live-1",
          workspaceId: "ws-1",
          nodeId: "n1",
          kind: "server",
          state: CommandState.RUNNING,
          cpuCores: 0.05,
          memoryBytes: 400_000_000n,
          swapBytes: 1_200_000_000n,
          url: "http://ubu1:3773",
          description: "t3-serve",
        }),
      ],
      history: [
        create(FinishedCommandSchema, { id: "probe-1", sessionId: "dy7-live-1", state: CommandState.SUCCEEDED }),
        create(FinishedCommandSchema, { id: "probe-2", sessionId: "dy7-live-1", state: CommandState.FAILED }),
      ],
    });

    const { live, ended } = d7Sandboxes(s);
    expect(live).toHaveLength(1);
    expect(ended).toHaveLength(1);

    const sb = live[0]!;
    expect(sb.sessionId).toBe("dy7-live-1");
    expect(sb.activeWorkspace?.id).toBe("ws-1");
    expect(sb.serverCommand?.id).toBe("t3-serve-3wxr");
    expect(sb.cpuCores).toBeCloseTo(0.05);
    expect(sb.memoryBytes).toBe(400_000_000n);
    expect(sb.swapBytes).toBe(1_200_000_000n);
    expect(sb.diskBytes).toBe(2_000_000_000n);
    expect(sb.endedCommands).toBe(2);
    expect(sb.failedCommands).toBe(1);
    expect(sb.idleLeftMs).toBe(40 * 60 * 1000);

    expect(ended[0]!.sessionId).toBe("dy7-ended-1");
    expect(ended[0]!.idleLeftMs).toBeNull();
    expect(ended[0]!.endReason).toContain("abandoned");
  });
});
