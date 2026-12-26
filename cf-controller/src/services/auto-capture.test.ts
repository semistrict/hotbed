import { describe, expect, it } from "vitest";
import { create } from "@bufbuild/protobuf";
import { ControllerContext } from "../context.ts";
import {
	CreateWorkspaceRequestSchema,
	HostedProjectSchema,
	PlacementSchema,
	SharedBaseSchema,
} from "../gen/hotbed/v1/hotbed_pb.ts";
import { shouldCaptureProjectBase } from "./workspaces.ts";

describe("shouldCaptureProjectBase", () => {
	const nowMs = 1_800_000_000_000;
	const intervalMs = 30 * 60_000;
	const hosted = create(HostedProjectSchema, { name: "hotbed", scratchEpoch: 1n });
	const freshBase = {
		seenAt: nowMs - 5 * 60_000,
		base: create(SharedBaseSchema, {
			scratchEpoch: 1n,
			capturedAt: BigInt(nowMs - 5 * 60_000),
			baseCommitTime: 1_700_000_000n,
			repos: { hotbed: "aaaa" },
		}),
	};
	const staleBase = {
		seenAt: nowMs - 45 * 60_000,
		base: create(SharedBaseSchema, {
			scratchEpoch: 1n,
			capturedAt: BigInt(nowMs - 45 * 60_000),
			baseCommitTime: 1_700_000_000n,
			repos: { hotbed: "aaaa" },
		}),
	};

	it("captures when no shared base exists yet", () => {
		const req = create(CreateWorkspaceRequestSchema, { repo: "hotbed", syncDir: "/repo" });
		expect(
			shouldCaptureProjectBase({
				req,
				hosted,
				latest: undefined,
				inFlight: false,
				captureIntervalMs: intervalMs,
				nowMs,
			}),
		).toBe(true);
	});

	it("skips capture when another session is already capturing in flight", () => {
		const req = create(CreateWorkspaceRequestSchema, { repo: "hotbed", syncDir: "/repo" });
		expect(
			shouldCaptureProjectBase({
				req,
				hosted,
				latest: undefined,
				inFlight: true,
				captureIntervalMs: intervalMs,
				nowMs,
			}),
		).toBe(false);
	});

	it("keeps routine sessions ephemeral while the shared base is fresh", () => {
		const req = create(CreateWorkspaceRequestSchema, {
			repo: "hotbed",
			syncDir: "/repo",
			baseCommit: "bbbb",
			baseCommitTime: 1_700_001_000n,
		});
		expect(
			shouldCaptureProjectBase({
				req,
				hosted,
				latest: freshBase,
				inFlight: false,
				captureIntervalMs: intervalMs,
				nowMs,
			}),
		).toBe(false);
	});

	it("captures when the shared base is stale and code moved forward", () => {
		const req = create(CreateWorkspaceRequestSchema, {
			repo: "hotbed",
			syncDir: "/repo",
			baseCommit: "bbbb",
			baseCommitTime: 1_700_001_000n,
		});
		expect(
			shouldCaptureProjectBase({
				req,
				hosted,
				latest: staleBase,
				inFlight: false,
				captureIntervalMs: intervalMs,
				nowMs,
			}),
		).toBe(true);
	});

	it("captures immediately when project setupRevision advances past the shared base", () => {
		const req = create(CreateWorkspaceRequestSchema, {
			repo: "hotbed",
			syncDir: "/repo",
			baseCommit: "aaaa",
			baseCommitTime: 1_700_000_000n,
		});
		const updatedProject = create(HostedProjectSchema, {
			name: "hotbed",
			scratchEpoch: 1n,
			setupRevision: 5n,
		});
		expect(
			shouldCaptureProjectBase({
				req,
				hosted: updatedProject,
				latest: freshBase,
				inFlight: false,
				captureIntervalMs: intervalMs,
				nowMs,
			}),
		).toBe(true);
	});

	it("never regresses the shared base from an older branch", () => {
		const req = create(CreateWorkspaceRequestSchema, {
			repo: "hotbed",
			syncDir: "/repo",
			baseCommit: "0000",
			baseCommitTime: 1_699_000_000n,
		});
		expect(
			shouldCaptureProjectBase({
				req,
				hosted,
				latest: staleBase,
				inFlight: false,
				captureIntervalMs: intervalMs,
				nowMs,
			}),
		).toBe(false);
	});

	it("respects --no-capture, --bench, unsynced --fork, and explicit --capture-base", () => {
		expect(
			shouldCaptureProjectBase({
				req: create(CreateWorkspaceRequestSchema, { repo: "hotbed", noCapture: true }),
				hosted,
				latest: undefined,
				inFlight: false,
				captureIntervalMs: intervalMs,
				nowMs,
			}),
		).toBe(false);

		expect(
			shouldCaptureProjectBase({
				req: create(CreateWorkspaceRequestSchema, {
					repo: "hotbed",
					placement: create(PlacementSchema, { bench: true }),
				}),
				hosted,
				latest: undefined,
				inFlight: false,
				captureIntervalMs: intervalMs,
				nowMs,
			}),
		).toBe(false);

		expect(
			shouldCaptureProjectBase({
				req: create(CreateWorkspaceRequestSchema, { repo: "hotbed", throwaway: true }),
				hosted,
				latest: undefined,
				inFlight: false,
				captureIntervalMs: intervalMs,
				nowMs,
			}),
		).toBe(false);

		expect(
			shouldCaptureProjectBase({
				req: create(CreateWorkspaceRequestSchema, { repo: "hotbed", captureBase: true }),
				hosted,
				latest: freshBase,
				inFlight: true,
				captureIntervalMs: intervalMs,
				nowMs,
			}),
		).toBe(true);
	});

	it("never auto-captures --fork (throwaway) workspaces, even when synced and base is missing or stale (#20109)", () => {
		expect(
			shouldCaptureProjectBase({
				req: create(CreateWorkspaceRequestSchema, {
					repo: "hotbed",
					syncDir: "/repo",
					throwaway: true,
				}),
				hosted,
				latest: undefined,
				inFlight: false,
				captureIntervalMs: intervalMs,
				nowMs,
			}),
		).toBe(false);

		expect(
			shouldCaptureProjectBase({
				req: create(CreateWorkspaceRequestSchema, {
					repo: "hotbed",
					syncDir: "/repo",
					throwaway: true,
					baseCommit: "bbbb",
					baseCommitTime: 1_700_001_000n,
				}),
				hosted,
				latest: staleBase,
				inFlight: false,
				captureIntervalMs: intervalMs,
				nowMs,
			}),
		).toBe(false);

		expect(
			shouldCaptureProjectBase({
				req: create(CreateWorkspaceRequestSchema, {
					repo: "hotbed",
					syncDir: "/repo",
					throwaway: true,
					captureBase: true,
				}),
				hosted,
				latest: staleBase,
				inFlight: false,
				captureIntervalMs: intervalMs,
				nowMs,
			}),
		).toBe(true);

		expect(
			shouldCaptureProjectBase({
				req: create(CreateWorkspaceRequestSchema, {
					repo: "hotbed",
					syncDir: "/repo",
					throwaway: true,
					baseCommit: "bbbb",
					baseCommitTime: 1_700_001_000n,
				}),
				hosted,
				latest: freshBase,
				inFlight: false,
				captureIntervalMs: intervalMs,
				nowMs,
			}),
		).toBe(false);

		expect(
			shouldCaptureProjectBase({
				req: create(CreateWorkspaceRequestSchema, {
					repo: "hotbed",
					syncDir: "/repo",
					throwaway: true,
					baseCommit: "bbbb",
					baseCommitTime: 1_700_001_000n,
				}),
				hosted,
				latest: staleBase,
				inFlight: true,
				captureIntervalMs: intervalMs,
				nowMs,
			}),
		).toBe(false);

		expect(
			shouldCaptureProjectBase({
				req: create(CreateWorkspaceRequestSchema, {
					repo: "hotbed",
					syncDir: "/repo",
					throwaway: true,
					noCapture: true,
				}),
				hosted,
				latest: staleBase,
				inFlight: false,
				captureIntervalMs: intervalMs,
				nowMs,
			}),
		).toBe(false);
	});

	it("captures after project rebuild bumps scratch_epoch", () => {
		const rebuilt = create(HostedProjectSchema, { name: "hotbed", scratchEpoch: 2n });
		expect(
			shouldCaptureProjectBase({
				req: create(CreateWorkspaceRequestSchema, { repo: "hotbed", syncDir: "/repo" }),
				hosted: rebuilt,
				latest: freshBase,
				inFlight: false,
				captureIntervalMs: intervalMs,
				nowMs,
			}),
		).toBe(true);
	});

	it("captures when resuming a capture or combining --capture-base with --from-snapshot or --fork", () => {
		expect(
			shouldCaptureProjectBase({
				req: create(CreateWorkspaceRequestSchema, { repo: "hotbed", resumeCapture: "cap-1" }),
				hosted,
				latest: freshBase,
				inFlight: true,
				captureIntervalMs: intervalMs,
				nowMs,
			}),
		).toBe(true);

		expect(
			shouldCaptureProjectBase({
				req: create(CreateWorkspaceRequestSchema, {
					repo: "hotbed",
					fromSnapshot: "snap-1",
					captureBase: true,
				}),
				hosted,
				latest: freshBase,
				inFlight: true,
				captureIntervalMs: intervalMs,
				nowMs,
			}),
		).toBe(true);

		expect(
			shouldCaptureProjectBase({
				req: create(CreateWorkspaceRequestSchema, {
					repo: "hotbed",
					throwaway: true,
					captureBase: true,
				}),
				hosted,
				latest: freshBase,
				inFlight: true,
				captureIntervalMs: intervalMs,
				nowMs,
			}),
		).toBe(true);
	});

	it("skips auto-capture for dirty worktrees unless explicit --capture-base or --resume-capture is set (#20218)", () => {
		expect(
			shouldCaptureProjectBase({
				req: create(CreateWorkspaceRequestSchema, {
					repo: "hotbed",
					syncDir: "/repo",
					dirty: true,
				}),
				hosted,
				latest: undefined,
				inFlight: false,
				captureIntervalMs: intervalMs,
				nowMs,
			}),
		).toBe(false);

		expect(
			shouldCaptureProjectBase({
				req: create(CreateWorkspaceRequestSchema, {
					repo: "hotbed",
					syncDir: "/repo",
					dirty: true,
					captureBase: true,
				}),
				hosted,
				latest: freshBase,
				inFlight: true,
				captureIntervalMs: intervalMs,
				nowMs,
			}),
		).toBe(true);

		expect(
			shouldCaptureProjectBase({
				req: create(CreateWorkspaceRequestSchema, {
					repo: "hotbed",
					syncDir: "/repo",
					dirty: true,
					resumeCapture: "cap-1",
				}),
				hosted,
				latest: freshBase,
				inFlight: true,
				captureIntervalMs: intervalMs,
				nowMs,
			}),
		).toBe(true);
	});
});

describe("ControllerContext.isBaseCaptureInFlight", () => {
	it("clears the in-flight entry once the capturing workspace is no longer live", () => {
		let live = true;
		const fakeCtrl = {
			capturingBase: new Map<string, { wsId: string; since: number }>(),
			store: {
				workspaces: {
					isLive: (id: string) => id === "ws-cap" && live,
				},
			},
		};
		const key = "d7\x00amd64\x000\x00vm";
		ControllerContext.prototype.markBaseCapture.call(fakeCtrl, key, "ws-cap", 1_000);
		expect(ControllerContext.prototype.isBaseCaptureInFlight.call(fakeCtrl, key, 2_000)).toBe(true);

		live = false;
		expect(ControllerContext.prototype.isBaseCaptureInFlight.call(fakeCtrl, key, 3_000)).toBe(
			false,
		);
		expect(fakeCtrl.capturingBase.has(key)).toBe(false);
	});
});
