import { create } from "@bufbuild/protobuf";
import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import { SessionSchema } from "../api";
import { SessionPriorityTag } from "./SessionPriorityTag";

const tag = (over: { priority?: number; priorityApproval?: string; endedAt?: bigint }) =>
  renderToStaticMarkup(<SessionPriorityTag session={create(SessionSchema, { id: "late-elk", ...over })} />);

describe("SessionPriorityTag", () => {
  it("shows a live session's priority and the user's words approving it", () => {
    const html = tag({ priority: 10, priorityApproval: "yes, bump it" });
    expect(html).toContain("high priority");
    expect(html).toContain("approved: yes, bump it");
    expect(tag({ priority: 15 })).toContain("15 priority");
    expect(tag({ priority: -10 })).toContain("low priority");
  });

  it("shows nothing for a session at the priority all start with, or one that ended", () => {
    expect(tag({})).toBe("");
    expect(tag({ priority: 10, endedAt: 1n })).toBe("");
  });
});
