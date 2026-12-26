import { create } from "@bufbuild/protobuf";
import { env, runInDurableObject } from "cloudflare:test";
import { describe, expect, it } from "vite-plus/test";
import type { ControllerEnv } from "../src/controller-do.ts";
import { StampSchema } from "../src/gen/hotbed/v1/hotbed_pb.ts";
import type { ControllerStore } from "../src/store/index.ts";

const inController = <T>(name: string, fn: (store: ControllerStore) => T) =>
	runInDurableObject((env as unknown as ControllerEnv).CONTROLLER.getByName(name), (instance) =>
		fn((instance as unknown as { store: ControllerStore }).store),
	);

describe("session priorities", () => {
	it("names the live sessions whose priority is not 0, and forgets one with the work it was for", async () => {
		await inController("session-priority-test", (store) => {
			store.projects.add(
				"prio",
				["github.com/semistrict/prio"],
				create(StampSchema, { at: 1_000n }),
			);
			const thread = { id: "", url: "" };
			for (const id of ["raised-elk", "plain-owl"]) {
				store.sessions.start(id, "agent", "prio", thread, 1_000);
			}
			expect(store.sessions.priorities()).toEqual(new Map());

			// Read before it is set, so that a stale cache would show.
			store.sessions.recent(1, "", "");
			store.sessions.setPriority("raised-elk", 10, "yes, bump it");
			expect(store.sessions.priorities()).toEqual(new Map([["raised-elk", 10]]));
			const reads = [
				store.sessions.get("raised-elk"),
				store.sessions.recent(1, "", "").find((s) => s.id === "raised-elk"),
				store.sessions.recent(1, "prio", "").find((s) => s.id === "raised-elk"),
			];
			for (const s of reads) {
				expect(s).toMatchObject({ priority: 10, priorityApproval: "yes, bump it" });
			}
			store.sessions.invalidateRecent();
			expect(store.sessions.get("raised-elk").priority).toBe(10);
			expect(
				store.sessions.recent(1, "", "").find((s) => s.id === "raised-elk")?.priorityApproval,
			).toBe("yes, bump it");

			store.sessions.endAndWorkspaces("raised-elk", "ended by its agent", 2_000);
			expect(store.sessions.priorities()).toEqual(new Map());
			// The user approved it for the work that ended.
			store.sessions.resume("raised-elk", 3_000);
			expect(store.sessions.priorities()).toEqual(new Map());
			expect(store.sessions.get("raised-elk")).toMatchObject({ priority: 0, priorityApproval: "" });
		});
	});

	it("dynamically inherits a parent session's live priority for child CI sessions without copying (#20245)", async () => {
		await inController("session-priority-inherit-test", (store) => {
			store.projects.add(
				"prio",
				["github.com/semistrict/prio"],
				create(StampSchema, { at: 1_000n }),
			);
			const thread = { id: "", url: "" };
			store.sessions.start("asking-elk", "agent", "prio", thread, 1_000);
			store.sessions.start("ci-run1-test", "ci:CI/test", "prio", thread, 1_100, "", "asking-elk");
			store.sessions.start("ci-sched-test", "ci:Nightly/test", "prio", thread, 1_200);

			// Parent is at 0 -> child is at 0.
			expect(store.sessions.priorities()).toEqual(new Map());

			// Raising parent immediately raises the live child session too (not copied).
			store.sessions.setPriority("asking-elk", 20, "urgent fix");
			expect(store.sessions.priorities()).toEqual(
				new Map([
					["asking-elk", 20],
					["ci-run1-test", 20],
				]),
			);

			// A child started while parent is urgent also inherits 20, then follows parent down.
			store.sessions.start("ci-run1-lint", "ci:CI/lint", "prio", thread, 1_300, "", "asking-elk");
			expect(store.sessions.priorities().get("ci-run1-lint")).toBe(20);
			expect(store.sessions.priorities().has("ci-sched-test")).toBe(false);

			store.sessions.setPriority("asking-elk", 10, "urgent fix");
			expect(store.sessions.priorities()).toEqual(
				new Map([
					["asking-elk", 10],
					["ci-run1-test", 10],
					["ci-run1-lint", 10],
				]),
			);

			// Ending the asking session drops its elevated priority and its children's.
			store.sessions.endAndWorkspaces("asking-elk", "done", 2_000);
			expect(store.sessions.priorities()).toEqual(new Map());
		});
	});
});
