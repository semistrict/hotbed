import { env, runInDurableObject } from "cloudflare:test";
import { create } from "@bufbuild/protobuf";
import { describe, expect, it } from "vite-plus/test";
import type { ControllerEnv } from "../src/controller-do.ts";
import { StampSchema, WorkspaceSchema, WorkspaceState } from "../src/gen/hotbed/v1/hotbed_pb.ts";
import type { ControllerStore } from "../src/store/index.ts";

const inController = <T>(fn: (store: ControllerStore) => T) =>
	runInDurableObject(
		(env as unknown as ControllerEnv).CONTROLLER.getByName("default"),
		(instance) => fn((instance as unknown as { store: ControllerStore }).store),
	);

const MiB = 1n << 20n;

describe("WorkspaceStore.diskEstimate", () => {
	// Issue 44: what a project's new workspace is expected to need is the
	// most one of its five newest released workspaces held, as their nodes
	// said: a quick check in the newest says little of what a build needs.
	it("is the most of the project's five newest released workspaces' peaks", async () => {
		const est = await inController((store) => {
			store.projects.add("disk-proj", [], create(StampSchema, { at: 1n, host: "test" }));
			store.projects.add("other-proj", [], create(StampSchema, { at: 1n, host: "test" }));
			const thread = { id: "", url: "" };
			store.sessions.start("disk-sess", "agent", "disk-proj", thread, 1);
			store.sessions.start("other-sess", "agent", "other-proj", thread, 1);
			const out: Record<string, bigint> = { none: store.workspaces.diskEstimate("disk-proj") };
			const note = (id: string, sessionId: string, peak: bigint, releasedAt?: number) =>
				store.workspaces.note(
					"n1",
					create(WorkspaceSchema, {
						id,
						sessionId,
						agent: "agent",
						createdAt: 1n,
						diskPeakBytes: peak,
						state: releasedAt ? WorkspaceState.RELEASED : WorkspaceState.ACTIVE,
						lastActiveAt: BigInt(releasedAt ?? 0),
					}),
				);
			// Oldest first: a 90 MiB build, then five small ones; a live
			// workspace and another project's say nothing of it.
			note("w-big", "disk-sess", 90n * MiB, 10);
			for (let i = 0; i < 5; i++) note(`w-small-${i}`, "disk-sess", BigInt(i + 1) * MiB, 20 + i);
			note("w-live", "disk-sess", 500n * MiB);
			note("w-other", "other-sess", 700n * MiB, 30);
			out.past = store.workspaces.diskEstimate("disk-proj");
			// A peak only grows: a later, smaller report leaves it.
			note("w-small-4", "disk-sess", 1n * MiB, 24);
			out.kept = store.workspaces.diskEstimate("disk-proj");
			// The big build within the five newest again: it counts.
			note("w-big-2", "disk-sess", 60n * MiB, 40);
			out.recent = store.workspaces.diskEstimate("disk-proj");
			return out;
		});
		expect(est.none).toBe(0n);
		expect(est.past).toBe(5n * MiB); // w-big is the sixth newest
		expect(est.kept).toBe(5n * MiB);
		expect(est.recent).toBe(60n * MiB);
	});
});
