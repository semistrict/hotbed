import { create } from "@bufbuild/protobuf";
import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import { CommandProgressSchema } from "../api";
import {
  CommandProgressCard,
  CommandProgressInline,
  formatProgressPercent,
  hasCommandProgress,
  progressSearchText,
} from "./CommandProgress";

describe("CommandProgress", () => {
  it("formats percentages cleanly and detects present progress", () => {
    expect(formatProgressPercent(92)).toBe("92%");
    expect(formatProgressPercent(37.5)).toBe("37.5%");
    expect(formatProgressPercent(0)).toBe("0%");
    expect(formatProgressPercent(120)).toBe("100%");
    expect(formatProgressPercent(-5)).toBe("0%");

    expect(hasCommandProgress(undefined)).toBe(false);
    expect(hasCommandProgress(create(CommandProgressSchema, {}))).toBe(false);
    expect(hasCommandProgress(create(CommandProgressSchema, { status: "Warming cache" }))).toBe(true);
    expect(hasCommandProgress(create(CommandProgressSchema, { percent: 0 }))).toBe(true);
  });

  it("renders inline progress with bar, count, status, and ETA", () => {
    const p = create(CommandProgressSchema, {
      status: "Linking chrome",
      percent: 92,
      done: 920n,
      total: 1000n,
      etaSeconds: 45n,
      updatedAt: 95_000n,
    });
    const html = renderToStaticMarkup(<CommandProgressInline progress={p} now={100_000} />);
    expect(html).toContain("92%");
    expect(html).toContain("(920/1000)");
    expect(html).toContain("Linking chrome");
    expect(html).toContain("ETA 45 s");
    expect(html).toContain('role="progressbar"');
    expect(html).toContain('aria-valuenow="92"');
    expect(progressSearchText(p)).toContain("92%");
    expect(progressSearchText(p)).toContain("Linking chrome");
  });

  it("renders status-only progress without a progressbar", () => {
    const p = create(CommandProgressSchema, { status: "Migrating database" });
    const html = renderToStaticMarkup(<CommandProgressInline progress={p} />);
    expect(html).toContain("Migrating database");
    expect(html).not.toContain('role="progressbar"');
  });

  it("renders CommandProgressCard for live and finished commands", () => {
    const p = create(CommandProgressSchema, {
      status: "Running integration suite",
      percent: 64.5,
      updatedAt: 90_000n,
    });
    const liveHtml = renderToStaticMarkup(<CommandProgressCard progress={p} live now={100_000} />);
    expect(liveHtml).toContain("Progress");
    expect(liveHtml).toContain("64.5%");
    expect(liveHtml).toContain("Running integration suite");
    expect(liveHtml).toContain('role="progressbar"');

    const doneHtml = renderToStaticMarkup(<CommandProgressCard progress={p} live={false} now={100_000} />);
    expect(doneHtml).toContain("Last reported progress");
    expect(doneHtml).toContain("64.5%");
  });
});
