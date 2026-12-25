import { create } from "@bufbuild/protobuf";
import { describe, expect, it } from "vite-plus/test";
import {
	buildFreshenSummary,
	isNonFreshenBaseEvent,
	isSyntheticWarmBaseFreshen,
	mergeBaseIntoFreshen,
	mergeCommandIntoFreshen,
	withLiveState,
} from "../src/freshens.ts";
import {
	AppliedStepSchema,
	BaseSchema,
	BaseState,
	CommandSchema,
	CommandState,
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

	it("skips auto-captured and peer-adopted warm base events while keeping real freshens", () => {
		const captured = create(BaseSchema, {
			id: "hotbed-vm-cap-hepdyvhe",
			project: "hotbed",
			state: BaseState.WARM,
			createdAt: 1000n,
			builtAt: 1000n,
			steps: [create(AppliedStepSchema, { name: "build", hash: "h1", ran: false, ok: true })],
		});
		expect(isNonFreshenBaseEvent(captured, "")).toBe(true);
		expect(isNonFreshenBaseEvent(captured, "warm")).toBe(true);
		expect(isNonFreshenBaseEvent(captured, "stale")).toBe(true);

		// A previously stored synthetic row from an auto-capture is also filtered out.
		const synthetic = mergeBaseIntoFreshen(null, "n1", captured, "warm", "", 1000);
		expect(isSyntheticWarmBaseFreshen(synthetic)).toBe(true);

		// Real freshens with a command, timings, phases, ran steps, or failure are kept.
		const withCommand = create(BaseSchema, { ...captured, command: "f-hotbed-vm-1-abc" });
		expect(isNonFreshenBaseEvent(withCommand, "warm")).toBe(false);

		const withRanStep = create(BaseSchema, {
			...captured,
			steps: [
				create(AppliedStepSchema, { name: "build", hash: "h1", ran: true, ok: true, seconds: 5 }),
			],
		});
		expect(isNonFreshenBaseEvent(withRanStep, "warm")).toBe(false);
		expect(
			isSyntheticWarmBaseFreshen(mergeBaseIntoFreshen(null, "n1", withRanStep, "warm", "", 1000)),
		).toBe(false);

		const failedPrep = create(BaseSchema, {
			...captured,
			state: BaseState.FAILED,
			failureReason: "fork failed",
		});
		expect(isNonFreshenBaseEvent(failedPrep, "failed")).toBe(false);
	});

	it("persists node hostname and resolves retired cloud node hostnames via hostLookup", () => {
		const base = create(BaseSchema, {
			id: "hotbed-vm-abc",
			project: "hotbed",
			state: BaseState.WARM,
			command: "f-hotbed-vm-abc-1",
			createdAt: 1000n,
			builtAt: 5000n,
		});
		const withHost = mergeBaseIntoFreshen(
			null,
			"node-aws-1",
			base,
			"warm",
			"",
			5000,
			"aws-us-east-2-520c",
		);
		expect(withHost.node).toBe("aws-us-east-2-520c");

		const cmd = create(CommandSchema, {
			id: "f-hotbed-vm-abc-2",
			project: "hotbed",
			kind: "freshen",
			state: CommandState.SUCCEEDED,
			queuedAt: 1000n,
			endedAt: 6000n,
		});
		const fromCmd = mergeCommandIntoFreshen(
			null,
			"node-aws-1",
			cmd,
			"exited",
			"",
			6000,
			"aws-us-east-2-520c",
		);
		expect(fromCmd.node).toBe("aws-us-east-2-520c");

		// Legacy stored freshens without f.node resolve retired nodes once via hostLookup.
		const legacy1 = mergeBaseIntoFreshen(null, "node-retired", base, "warm", "", 5000);
		const legacy2 = mergeBaseIntoFreshen(
			null,
			"node-retired",
			create(BaseSchema, { ...base, id: "hotbed-vm-def", command: "f-hotbed-vm-def-1" }),
			"warm",
			"",
			7000,
		);
		expect(legacy1.node).toBe("");
		let lookups = 0;
		const enriched = withLiveState([withHost, legacy1, legacy2], [], 10000, (id) => {
			lookups++;
			return id === "node-retired" ? "vultr-retired-01" : "";
		});
		expect(lookups).toBe(1);
		expect(enriched.map((f) => f.node)).toEqual([
			"aws-us-east-2-520c",
			"vultr-retired-01",
			"vultr-retired-01",
		]);
		const sum = buildFreshenSummary(enriched, 0);
		expect(sum.byNodeProject.map((np) => np.node).sort()).toEqual([
			"aws-us-east-2-520c",
			"vultr-retired-01",
		]);
	});
});
