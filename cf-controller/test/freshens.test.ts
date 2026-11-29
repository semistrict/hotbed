import { create } from "@bufbuild/protobuf";
import { describe, expect, it } from "vite-plus/test";
import { mergeBaseIntoFreshen } from "../src/freshens.ts";
import {
	BaseSchema,
	BaseState,
	FreshenPhaseSchema,
	FreshenState,
} from "../src/gen/hotbed/v1/hotbed_pb.ts";

describe("mergeBaseIntoFreshen", () => {
	// A worker registers a base it builds before its freshen command queues,
	// while it provisions the base image and forks the base it builds on
	// (issue 47): the freshen is listed, queued, with the part preparing now,
	// under the ID its command then has, and stays one freshen once it runs.
	it("lists a base while its build prepares, as one freshen with its command", () => {
		const base = create(BaseSchema, {
			id: "p-vm-1",
			project: "p",
			state: BaseState.BUILDING,
			command: "f-p-vm-1-abc",
			createdAt: 1000n,
		});
		let f = mergeBaseIntoFreshen(null, "n1", base, "building", "preparing", 1000);
		f = mergeBaseIntoFreshen(f, "n1", base, "preparing", "provisioning the base image k", 2000);
		expect(f.id).toBe("f-p-vm-1-abc");
		expect(f.state).toBe(FreshenState.QUEUED);
		expect(f.currentPhase).toBe("prep:provisioning the base image k");

		base.phases = [
			create(FreshenPhaseSchema, {
				name: "base_image",
				startedAt: 1000n,
				endedAt: 901000n,
				seconds: 900,
			}),
		];
		f = mergeBaseIntoFreshen(f, "n1", base, "preparing", "forking k", 901000);
		expect(f.currentPhase).toBe("prep:forking k");
		expect(f.phases.map((p) => p.name)).toEqual(["base_image"]);

		f = mergeBaseIntoFreshen(f, "n1", base, "building", "from nothing", 902000);
		f = mergeBaseIntoFreshen(f, "n1", base, "progress", "", 903000);
		expect(f.id).toBe("f-p-vm-1-abc");
		expect(f.state).toBe(FreshenState.RUNNING);

		// A preparation that failed ends it, and a late phase does not revive it.
		const failed = create(BaseSchema, {
			...base,
			state: BaseState.FAILED,
			failureReason: "fork: gone",
		});
		let g = mergeBaseIntoFreshen(null, "n1", base, "building", "preparing", 1000);
		g = mergeBaseIntoFreshen(g, "n1", failed, "failed", "base p-vm-1 failed: fork: gone", 2000);
		g = mergeBaseIntoFreshen(g, "n1", base, "preparing", "late", 3000);
		expect(g.state).toBe(FreshenState.FAILED);
		expect(g.reason).toBe("fork: gone");
		expect(g.currentPhase).toBe("");
	});
});
