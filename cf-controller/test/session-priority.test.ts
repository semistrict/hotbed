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
});
