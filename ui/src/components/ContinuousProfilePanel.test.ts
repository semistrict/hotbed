import { create } from "@bufbuild/protobuf";
import { createElement } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it, vi } from "vitest";
import { ProfileBucketSchema, ProfileFrameSchema, ProfileKind, ProfileVMSchema } from "../api";

vi.mock("@tanstack/react-router", () => ({ Link: ({ children }: { children?: unknown }) => children }));

import { aggregateTimelineBuckets, profileAmount, ProfileVMs, resolveBucketTopFrame, selectDisplayTimeline, TimelineBuckets } from "./ContinuousProfilePanel";

describe("ContinuousProfilePanel timeline frame resolution", () => {
  it("resolves retained bucket topFrame IDs against the unfiltered frame table after zooming into a bucket", () => {
    const fullFrames = [
      create(ProfileFrameSchema, { name: "runtime.schedule", frameType: "go" }),
      create(ProfileFrameSchema, { name: "encodeResponse", frameType: "go" }),
      create(ProfileFrameSchema, { name: "vfs_write", frameType: "kernel" }),
    ];
    const b0 = create(ProfileBucketSchema, { t: 1000n, durationMs: 5000n, samples: 12n, userSamples: 10n, kernelSamples: 2n, topFrame: 0 });
    const b1 = create(ProfileBucketSchema, { t: 6000n, durationMs: 5000n, samples: 25n, userSamples: 20n, kernelSamples: 5n, topFrame: 1 });
    const b2 = create(ProfileBucketSchema, { t: 11000n, durationMs: 5000n, samples: 18n, userSamples: 4n, kernelSamples: 14n, topFrame: 2 });
    const rangeTimeline = { buckets: [b0, b1, b2], frames: fullFrames };

    // Drilling into b1 produces a filtered response whose frame table is
    // renumbered (e.g. only 1 frame at index 0, belonging to a different function
    // than fullFrames[0]).
    const filteredFrames = [
      create(ProfileFrameSchema, { name: "encodeResponse", frameType: "go" }),
    ];
    const filteredBucket = create(ProfileBucketSchema, { t: 6000n, durationMs: 5000n, samples: 25n, userSamples: 20n, kernelSamples: 5n, topFrame: 0 });
    const current = { buckets: [filteredBucket], frames: filteredFrames };

    const display = selectDisplayTimeline(b1, rangeTimeline, current);
    expect(display.buckets).toEqual([b0, b1, b2]);
    expect(display.buckets.map((b) => resolveBucketTopFrame(b, display.frames))).toEqual([
      "runtime.schedule",
      "encodeResponse",
      "vfs_write",
    ]);
  });

  it("uses the current response's buckets and frames when no bucket window is selected", () => {
    const oldFrames = [create(ProfileFrameSchema, { name: "oldFn", frameType: "go" })];
    const newFrames = [create(ProfileFrameSchema, { name: "newFn", frameType: "go" })];
    const bOld = create(ProfileBucketSchema, { t: 1000n, durationMs: 5000n, samples: 5n, topFrame: 0 });
    const bNew = create(ProfileBucketSchema, { t: 6000n, durationMs: 5000n, samples: 9n, topFrame: 0 });

    const display = selectDisplayTimeline(null, { buckets: [bOld, bNew], frames: oldFrames }, { buckets: [bNew], frames: newFrames });
    expect(display.buckets).toEqual([bNew]);
    expect(resolveBucketTopFrame(display.buckets[0]!, display.frames)).toBe("newFn");
  });

  it("downsamples 360 5s buckets to <= 60 merged buckets and renders 0-sample buckets as muted baselines", () => {
    const frames = [
      create(ProfileFrameSchema, { name: "idle", frameType: "kernel" }),
      create(ProfileFrameSchema, { name: "hotFn", frameType: "native" }),
    ];
    const buckets = Array.from({ length: 360 }, (_, i) =>
      create(ProfileBucketSchema, {
        t: BigInt(i * 5_000),
        durationMs: 5_000n,
        samples: i < 6 ? 0n : i === 10 ? 50n : BigInt((i % 10) + 1),
        userSamples: i < 6 ? 0n : i === 10 ? 50n : BigInt((i % 10) + 1),
        kernelSamples: 0n,
        topFrame: i === 10 ? 1 : 0,
      }),
    );

    const merged = aggregateTimelineBuckets(buckets, 60);
    expect(merged).toHaveLength(60);
    expect(merged[0]?.samples).toBe(0n);
    expect(merged[0]?.durationMs).toBe(30_000n);
    expect(merged[1]?.topFrame).toBe(1);
    const totalRaw = buckets.reduce((a, b) => a + b.samples, 0n);
    const totalMerged = merged.reduce((a, b) => a + b.samples, 0n);
    expect(totalMerged).toBe(totalRaw);

    const html = renderToStaticMarkup(
      createElement(TimelineBuckets, { buckets: merged, frames, selected: null, onSelect: () => {} }),
    );
    expect(html).toContain("bg-muted-foreground/25");
  });
});

describe("ProfileVMs", () => {
  const vm = (id: string, samples: bigint, note = "") => create(ProfileVMSchema, { id, samples, note });
  const text = (vms: ReturnType<typeof vm>[], kind = ProfileKind.CPU) =>
    renderToStaticMarkup(createElement(ProfileVMs, { profile: { vms, totalSamples: 200n, kind } }))
      .replace(/<[^>]*>/g, "")
      .replace(/\s+/g, " ");

  it("says how much of the node's time each VM used", () => {
    const got = text([vm("aaa", 100n), vm("bbb", 50n)]);
    expect(got).toContain("2 VMs used 75.0% of this time:");
    expect(got).toContain("aaa 50.0%");
    expect(got).toContain("bbb 25.0%");
    expect(got).not.toContain("without a profile");
  });

  it("says whose threads waited, which is no share of the node's time", () => {
    const got = text([vm("aaa", 150n), vm("bbb", 50n)], ProfileKind.WAIT);
    expect(got).toContain("2 VMs waited, each this share:");
    expect(got).toContain("aaa 75.0%");
    expect(got).toContain("bbb 25.0%");
    expect(got).not.toContain("used");
  });

  it("names the VMs whose time it cannot break down, and why", () => {
    const got = text([vm("aaa", 100n), vm("bbb", 10n, "not running"), vm("ccc", 4n, "no answer")]);
    expect(got).toContain("7.0% is of 2 without a profile to say what ran: bbb, not running (+1 more)");
  });
});

describe("what a profile counts", () => {
  it("is samples of a CPU's, and milliseconds of a wait's", () => {
    expect(profileAmount(ProfileKind.CPU, 90_000n)).toBe("90,000 samples");
    expect(profileAmount(ProfileKind.UNSPECIFIED, 3n)).toBe("3 samples"); // an old worker's
    expect(profileAmount(ProfileKind.WAIT, 90_000n)).toBe("1m 30s");
  });

  it("shows on a bucket how long threads waited in it", () => {
    const buckets = [0n, 5000n].map((t) => create(ProfileBucketSchema, { t, durationMs: 5000n, samples: 2500n, userSamples: 2500n }));
    const html = renderToStaticMarkup(createElement(TimelineBuckets, { buckets, frames: [], selected: null, kind: ProfileKind.WAIT, onSelect: () => {} }));
    expect(html).toContain("2.5 s waited");
    expect(html).not.toContain("samples");
  });
});
