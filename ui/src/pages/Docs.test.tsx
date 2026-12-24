import { describe, expect, it } from "vitest";
import {
  ARCHITECTURE_PILLARS,
  BUILTIN_SKILLS,
  DOCS_TABS,
  LIFECYCLE_STAGES,
  QUICKSTART_STEPS,
  REFERENCE_GROUPS,
  WORKFLOW_GUIDES,
} from "../lib/docsContent";
import { isDocsTab } from "./Docs";

describe("Docs content and tab helpers", () => {
  it("validates supported docs tab slugs", () => {
    for (const tab of DOCS_TABS) {
      expect(isDocsTab(tab)).toBe(true);
    }
    expect(isDocsTab("unknown")).toBe(false);
    expect(isDocsTab(undefined)).toBe(false);
    expect(isDocsTab(42)).toBe(false);
  });

  it("populates controller origin dynamically in getting-started commands", () => {
    const origin = "https://hotbed.example.test";
    const loginStep = QUICKSTART_STEPS.find((s) => s.id === "login");
    const workerStep = QUICKSTART_STEPS.find((s) => s.id === "workers");
    expect(loginStep).toBeDefined();
    expect(workerStep).toBeDefined();
    expect(loginStep!.snippets(origin)[0]!.code).toContain(`hotbed login ${origin}`);
    expect(workerStep!.snippets(origin)[0]!.code).toContain(`${origin}/worker-setup.sh`);
  });

  it("never uses bare 'DO' in user-facing copy", () => {
    const texts: string[] = [
      ...ARCHITECTURE_PILLARS.flatMap((p) => [p.eyebrow, p.title, p.body]),
      ...LIFECYCLE_STAGES.flatMap((s) => [s.label, s.detail]),
      ...QUICKSTART_STEPS.flatMap((s) => [s.title, s.summary, ...s.details]),
      ...WORKFLOW_GUIDES.flatMap((w) => [w.title, w.tagline, w.observedIn, ...w.howItWorks, ...w.habits]),
      ...REFERENCE_GROUPS.flatMap((g) => [g.title, g.subtitle, ...g.rows.flatMap((r) => [r.job, r.detail])]),
      ...BUILTIN_SKILLS.map((s) => s.when),
    ];
    for (const t of texts) {
      expect(t, `bare "DO" found in: ${t}`).not.toMatch(/\bDO\b/);
    }
  });

  it("covers getting started, real workflows, and CLI reference without duplicate IDs", () => {
    const stepIds = QUICKSTART_STEPS.map((s) => s.id);
    expect(new Set(stepIds).size).toBe(stepIds.length);
    expect(QUICKSTART_STEPS.length).toBeGreaterThanOrEqual(6);

    const wfIds = WORKFLOW_GUIDES.map((w) => w.id);
    expect(new Set(wfIds).size).toBe(wfIds.length);
    expect(wfIds).toEqual(
      expect.arrayContaining([
        "inner-loop",
        "board-batches",
        "persistent-agents",
        "cross-model-reviews",
        "async-questions",
        "memories-skills",
        "ci-surgical",
        "bench-cloud-infra",
      ]),
    );

    const groupIds = REFERENCE_GROUPS.map((g) => g.id);
    expect(new Set(groupIds).size).toBe(groupIds.length);
    const skillNames = BUILTIN_SKILLS.map((s) => s.name);
    expect(new Set(skillNames).size).toBe(skillNames.length);
    expect(skillNames).toContain("hotbed-session-start");
    expect(BUILTIN_SKILLS.length).toBeGreaterThanOrEqual(11);
  });
});
