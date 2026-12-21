import { createElement } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import { durationMs, formatCIETA, liveElapsedMs, useNow } from "./ciTiming";

describe("ciTiming", () => {
  it("formats milliseconds without the 1000x seconds confusion", () => {
    expect(durationMs(450)).toBe("450 ms");
    expect(durationMs(14_200)).toBe("14 s");
    expect(durationMs(474_000)).toBe("7m 54s");
    expect(durationMs(900_000n)).toBe("15m 0s");
  });

  it("computes live elapsed time while running and recorded duration once completed", () => {
    const start = 1_700_000_000_000;
    expect(liveElapsedMs("running", start, 0, start + 125_000)).toBe(125_000);
    expect(liveElapsedMs("completed", start, 83_000, start + 500_000)).toBe(83_000);
    expect(liveElapsedMs("queued", 0, 0, start + 500_000)).toBe(0);
  });

  it("formats remaining ETA, over-estimate, queued typical, and no-baseline states", () => {
    const now = Date.UTC(2026, 11, 5, 16, 50, 0);
    const inProgress = formatCIETA({
      status: "running",
      elapsedMs: 300_000,
      estimatedTotalMs: 900_000,
      nowMs: now,
    });
    expect(inProgress.label).toBe("~10m 0s left");
    expect(inProgress.over).toBe(false);
    expect(inProgress.progress).toBeCloseTo(1 / 3, 2);

    const withEndAt = formatCIETA({
      status: "running",
      elapsedMs: 300_000,
      estimatedTotalMs: 600_000,
      estimatedEndAt: now + 180_000,
      nowMs: now,
    });
    expect(withEndAt.label).toBe("~3m 0s left");
    expect(withEndAt.sub).toMatch(/^≈\d{2}:\d{2}$/);

    const over = formatCIETA({
      status: "running",
      elapsedMs: 720_000,
      estimatedTotalMs: 600_000,
      nowMs: now,
    });
    expect(over.label).toBe("over est (+2m 0s)");
    expect(over.over).toBe(true);
    expect(over.progress).toBe(1);

    const noHistory = formatCIETA({
      status: "running",
      elapsedMs: 60_000,
      estimatedTotalMs: 0,
      nowMs: now,
    });
    expect(noHistory.label).toBe("no baseline yet");
    expect(noHistory.progress).toBeNull();

    const queued = formatCIETA({
      status: "queued",
      elapsedMs: 0,
      estimatedTotalMs: 240_000,
      nowMs: now,
    });
    expect(queued.label).toBe("~4m 0s typ");
  });

  it("renders useNow safely in environments without document (SSR / React Native)", () => {
    function Probe({ active }: { active: boolean }) {
      const now = useNow(active);
      return createElement("span", null, String(now > 0));
    }
    expect(renderToStaticMarkup(createElement(Probe, { active: true }))).toBe("<span>true</span>");
    expect(renderToStaticMarkup(createElement(Probe, { active: false }))).toBe("<span>true</span>");
  });
});
