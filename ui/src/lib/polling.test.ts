import { describe, expect, it } from "vitest";
import { CloudNodeState } from "../api";
import { hasTransitionalCloudNode } from "./cloud";
import { isCIRunActive } from "../pages/CIRun";

describe("adaptive Cockpit polling predicates", () => {
  it("treats queued or running CI runs and jobs as active, and completed/cancelled runs as inactive", () => {
    expect(isCIRunActive(undefined)).toBe(false);
    expect(isCIRunActive({ run: { status: "queued" }, jobs: [] })).toBe(true);
    expect(isCIRunActive({ run: { status: "running" }, jobs: [] })).toBe(true);
    expect(isCIRunActive({ run: { status: "completed" }, jobs: [{ status: "completed" }] })).toBe(false);
    expect(isCIRunActive({ run: { status: "completed" }, jobs: [{ status: "queued" }] })).toBe(true);
    expect(isCIRunActive({ run: { status: "completed" }, jobs: [{ status: "running" }] })).toBe(true);
  });

  it("treats creating, booting, and destroying cloud nodes as transitional", () => {
    expect(hasTransitionalCloudNode(undefined)).toBe(false);
    expect(hasTransitionalCloudNode([])).toBe(false);
    expect(hasTransitionalCloudNode([{ state: CloudNodeState.READY }])).toBe(false);
    expect(hasTransitionalCloudNode([{ state: CloudNodeState.FAILED }, { state: CloudNodeState.DESTROYED }])).toBe(false);
    expect(hasTransitionalCloudNode([{ state: CloudNodeState.READY }, { state: CloudNodeState.CREATING }])).toBe(true);
    expect(hasTransitionalCloudNode([{ state: CloudNodeState.BOOTING }])).toBe(true);
    expect(hasTransitionalCloudNode([{ state: CloudNodeState.DESTROYING }])).toBe(true);
  });
});
