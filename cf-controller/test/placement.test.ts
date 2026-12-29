import { create } from "@bufbuild/protobuf";
import { describe, expect, it } from "vitest";
import {
	AdmissionSchema,
	AdmissionSignalSchema,
	AppliedStepSchema,
	BaseSchema,
	BaseState,
	CladefsCellSchema,
	CladefsStoreSchema,
	CommandLimitsSchema,
	CommandSchema,
	CommandState,
	CommandUsageSchema,
	HeartbeatRequestSchema,
	NodeSchema,
	NodeUsageSchema,
	PlacementSchema,
	ResourcesSchema,
	SharedBaseSchema,
	WorkspaceSchema,
	WorkspaceState,
	WorkspaceUsageSchema,
} from "../src/gen/hotbed/v1/hotbed_pb.ts";
import { ControllerContext, hydrateCommandView, hydrateWorkspaceView } from "../src/context.ts";
import {
	AUTO_CROSS_SITE_MOVE_MAX_BYTES,
	AUTO_SAME_SITE_MOVE_MAX_BYTES,
	CIMemoryQueue,
	type Candidate,
	type NodeView,
	buildCandidates,
	buildPlacementDecision,
	canReceiveMove,
	candidateCost,
	candidateHasCapacity,
	candidateParts,
	candidateUnfit,
	chooseCandidate,
	DEFAULT_VM_MEMORY_ESTIMATE_BYTES,
	cpuCount,
	migrationTargetUnfit,
} from "../src/placement.ts";

// A vm-runtime node with 8 CPUs and 16 GiB of RAM, online and up to date.
function vmNode(overrides: Partial<Candidate> = {}): Candidate {
	const resources = create(ResourcesSchema, {
		arch: "arm64",
		cpus: 8,
		memoryBytes: 16n << 30n,
		runtimes: ["vm"],
	});
	return {
		view: { online: true, hb: { resources }, node: { id: overrides.host ?? "big" } },
		host: "big",
		mine: "",
		warm: true,
		broken: false,
		tunnelConnected: true,
		cpus: 8,
		cpuBusy: 0,
		queued: 0,
		parked: 0,
		ram: 16n << 30n,
		free: 16n << 30n,
		pressure: 0,
		...overrides,
	} as unknown as Candidate;
}

// A vm-runtime node of arch with 16 CPUs, measurement CPUs benchCpus ("" for
// none).
function benchNode(host: string, arch: string, benchCpus: string): Candidate {
	const resources = create(ResourcesSchema, {
		arch,
		cpus: 16,
		memoryBytes: 16n << 30n,
		benchCpus,
		runtimes: ["vm"],
	});
	return vmNode({
		host,
		cpus: 16,
		view: { online: true, hb: { resources }, node: { id: host } },
	} as unknown as Partial<Candidate>);
}

describe("cpuCount", () => {
	it("counts a cpulist's CPUs", () => {
		expect(cpuCount("")).toBe(0);
		expect(cpuCount("7-10")).toBe(4);
		expect(cpuCount("4-7,12-15")).toBe(8);
		expect(cpuCount("3")).toBe(1);
	});
});

describe("candidateUnfit", () => {
	it("requires guest KVM even on a pinned or previously used VM worker", () => {
		const plain = benchNode("plain", "amd64", "");
		plain.mine = "existing";
		const nested = benchNode("nested", "amd64", "");
		nested.view.hb!.resources!.capabilities.push("vm-kvm");
		const p = create(PlacementSchema, { runtime: "vm", kvm: true });
		expect(candidateUnfit(plain, p, [])).toContain("--kvm");
		expect(chooseCandidate([plain, nested], p, [], true).chosen?.host).toBe("nested");
		p.node = "plain";
		expect(chooseCandidate([plain, nested], p, [], true).chosen).toBeUndefined();
		p.runtime = "host";
		expect(candidateUnfit(nested, p, [])).toContain("--kvm");
	});
	it("refuses a node whose cladefs daemon is not on the cluster's bucket", () => {
		const n = vmNode();
		(n.view.hb as { cladefsStore?: unknown }).cladefsStore = create(CladefsStoreSchema, {
			bucket: "file:///private",
			mismatch:
				"its cladefs daemon keeps its cells in file:///private, not the cluster's s3://cells",
		});
		expect(candidateUnfit(n, create(PlacementSchema, {}), [])).toBe(
			"big is not on the cluster's cladefs bucket: its cladefs daemon keeps its cells in file:///private, not the cluster's s3://cells",
		);
	});

	it("leaves out a node too small for the VM a run asks", () => {
		const fits = create(PlacementSchema, { runtime: "vm", vmCpus: 8, vmMemoryBytes: 16n << 30n });
		expect(candidateUnfit(vmNode(), fits, [])).toBe("");
		const cpus = create(PlacementSchema, { runtime: "vm", vmCpus: 9 });
		expect(candidateUnfit(vmNode(), cpus, [])).toBe(
			"big has 8 CPUs, fewer than the 9 its VM asks (--vm-cpus)",
		);
		const mem = create(PlacementSchema, { runtime: "vm", vmMemoryBytes: 17n << 30n });
		expect(candidateUnfit(vmNode(), mem, [])).toBe(
			"big has 17179869184 bytes of RAM, less than the 18253611008 its VM asks (--vm-mem)",
		);
	});
	it("places a measurement on a vm node with measurement CPUs, naming what excludes the rest", () => {
		const bench = create(PlacementSchema, { arch: "amd64", bench: true });
		const ubu1 = benchNode("ubu1", "amd64", "4-7,12-15");
		const amd = benchNode("plain", "amd64", "");
		const mac = benchNode("asahimbp", "arm64", "7-10");
		expect(candidateUnfit(ubu1, bench, [])).toBe("");
		expect(candidateUnfit(amd, bench, [])).toBe("plain has no measurement CPUs (--bench)");
		expect(candidateUnfit(mac, bench, [])).toBe("asahimbp is arm64, not amd64 (--arch)");
		expect(chooseCandidate([amd, mac, ubu1], bench, [], true).chosen?.host).toBe("ubu1");
		expect(candidateUnfit(ubu1, create(PlacementSchema, { bench: true, runtime: "vm" }), [])).toBe(
			"",
		);
		expect(
			candidateUnfit(ubu1, create(PlacementSchema, { bench: true, runtime: "cladefs" }), []),
		).toBe("ubu1 offers the vm runtime, not cladefs (--runtime)");
		expect(candidateUnfit(ubu1, create(PlacementSchema, { bench: true, vmCpus: 8 }), [])).toBe("");
		expect(candidateUnfit(ubu1, create(PlacementSchema, { bench: true, vmCpus: 9 }), [])).toBe(
			"ubu1 has 8 measurement CPUs, fewer than the 9 its VM asks, a vCPU on each (--bench --vm-cpus)",
		);
	});
	it("pins to Placement.node when explicitly requested and enforces other requirements on it", () => {
		const a = { ...benchNode("ubu1", "amd64", ""), cpuBusy: 0.9 };
		const b = { ...benchNode("asahimbp", "arm64", ""), cpuBusy: 0.0 };

		// Pinned to busy ubu1 still chooses ubu1 with reason "the node asked for".
		const pinned = chooseCandidate([a, b], create(PlacementSchema, { node: "ubu1" }), [], true);
		expect(pinned.err).toBeUndefined();
		expect(pinned.chosen?.host).toBe("ubu1");
		expect(pinned.why).toBe("the node asked for");
		expect(pinned.runnerUp).toBeUndefined();

		// Unknown node fails with INVALID_ARGS and discourages --node in suggestion.
		const missing = chooseCandidate([a, b], create(PlacementSchema, { node: "nowhere" }), [], true);
		expect(missing.err).toBeDefined();
		expect(missing.err?.code).toBe("INVALID_ARGS");
		expect(missing.err?.message).toBe("no node is called nowhere");
		expect(missing.err?.suggestion).toContain("leaving --node unset");

		// Conflicting requirement on the pinned node is still enforced, and refusal suggests dropping --node.
		const wrongArch = chooseCandidate(
			[a, b],
			create(PlacementSchema, { node: "ubu1", arch: "arm64" }),
			[],
			true,
		);
		expect(wrongArch.err).toBeDefined();
		expect(wrongArch.err?.code).toBe("INVALID_ARGS");
		expect(wrongArch.err?.message).toContain("ubu1 is amd64, not arm64 (--arch)");
		expect(wrongArch.err?.suggestion).toContain("drop --node");
	});
});

describe("buildPlacementDecision", () => {
	it("records the requested placement constraints, noSync, and throwaway", () => {
		const node = benchNode("big", "arm64", "");
		const other = benchNode("other", "amd64", "");
		const req = create(PlacementSchema, { node: "big", arch: "arm64", memoryLowBytes: 4n << 30n });
		const d = buildPlacementDecision(
			[node, other],
			req,
			[],
			node,
			"the node asked for",
			undefined,
			{
				noSync: true,
				throwaway: true,
			},
		);
		expect(d.request?.node).toBe("big");
		expect(d.request?.arch).toBe("arm64");
		expect(d.request?.memoryLowBytes).toBe(4n << 30n);
		expect(d.noSync).toBe(true);
		expect(d.throwaway).toBe(true);
		expect(d.hostname).toBe("big");
		expect(d.candidates.find((c) => c.hostname === "other")?.unfit).toBe(
			"the run asked for big (--node)",
		);
		expect(
			d.candidates.find((c) => c.hostname === "big")?.parts.some((p) => p.name === "arch-capacity"),
		).toBe(false);
	});
});

describe("late-binding capacity and 2-host racing", () => {
	const holding = create(AdmissionSchema, {
		holding: true,
		reason: "CPU pressure 75%",
		signals: [create(AdmissionSignalSchema, { name: "cpu-pressure", holding: true })],
	});

	it("returns allBusy instead of committing to one full node when waitForCapacity is true", () => {
		const a = vmNode({ host: "a", admission: holding });
		const b = vmNode({ host: "b", free: 0n });
		expect(candidateHasCapacity(a)).toBe(false);
		expect(candidateHasCapacity(b)).toBe(false);

		const res = chooseCandidate([a, b], undefined, [], true, { waitForCapacity: true });
		expect(res.allBusy).toBe(true);
		expect(res.chosen).toBeUndefined();
		expect(res.busyHosts).toEqual(["a", "b"]);

		// Pinned to one host chooses it immediately so worker queues it.
		const pinned = chooseCandidate([a, b], create(PlacementSchema, { node: "a" }), [], true, {
			waitForCapacity: true,
		});
		expect(pinned.allBusy).toBeUndefined();
		expect(pinned.chosen?.host).toBe("a");

		// When only one host fits, choose it immediately so worker queues it.
		const single = chooseCandidate([a], undefined, [], true, {
			waitForCapacity: true,
		});
		expect(single.allBusy).toBeUndefined();
		expect(single.chosen?.host).toBe("a");
	});

	it("gives no node's room to a run it is not kept for, a pinned or detached one either", () => {
		const keptFor = { session: "raised-elk", priority: 10 };
		const a = vmNode({ host: "a", keptFor });
		const b = vmNode({ host: "b" });
		for (const waitForCapacity of [true, false]) {
			expect(chooseCandidate([a, b], undefined, [], true, { waitForCapacity }).chosen?.host).toBe(
				"b",
			);
			const pinned = chooseCandidate([a, b], create(PlacementSchema, { node: "a" }), [], true, {
				waitForCapacity,
			});
			expect(pinned.allBusy).toBe(true);
			expect(pinned.busyReasons).toEqual([
				"a: its next room is for session raised-elk, which has a higher priority (10)",
			]);
		}
	});

	it("tells full nodes from those whose session workspace is busy", () => {
		const full = vmNode({ host: "full", admission: holding });
		const mine = vmNode({ host: "mine", mine: "ws1", mineBusy: true });
		const res = chooseCandidate([full, mine], undefined, [], true, { waitForCapacity: true });
		expect(res.allBusy).toBe(true);
		expect(res.fullHosts).toEqual(["full"]);
	});

	it("leaves out of the full nodes those that never have room for the run", () => {
		const GiB = 1024n ** 3n;
		// 16 GiB fit a 16 GiB node only past its ceiling, idle or not.
		const small = vmNode({ host: "small", ram: 16n * GiB, free: 16n * GiB });
		const busy = vmNode({ host: "busy", ram: 32n * GiB, free: 2n * GiB });
		const p = create(PlacementSchema, { memoryEstimateBytes: 16n * GiB });
		const res = chooseCandidate([small, busy], p, [], true, { waitForCapacity: true });
		expect(res.busyHosts?.toSorted()).toEqual(["busy", "small"]);
		expect(res.fullHosts).toEqual(["busy"]);
		// When no eligible node holds the estimate under 95%, an idle node can
		// take it solo even when two or more nodes are eligible (#20247), and
		// when both are busy both appear in fullHosts so the waiter claims
		// whichever empties first.
		const twin = vmNode({ host: "twin", ram: 16n * GiB, free: 16n * GiB });
		const eitherIdle = chooseCandidate([small, twin], p, [], true, { waitForCapacity: true });
		expect(eitherIdle.chosen?.host).toBe("small");
		const smallBusy = vmNode({ host: "small", ram: 16n * GiB, free: 12n * GiB, running: 1 });
		const twinBusy = vmNode({ host: "twin", ram: 16n * GiB, free: 12n * GiB, running: 1 });
		const eitherBusy = chooseCandidate([smallBusy, twinBusy], p, [], true, {
			waitForCapacity: true,
		});
		expect(eitherBusy.allBusy).toBe(true);
		expect(eitherBusy.fullHosts?.toSorted()).toEqual(["small", "twin"]);
		// Work that ends gives a node no disk.
		const noDisk = vmNode({ host: "no-disk", diskRoom: 1n, admission: holding });
		const full = vmNode({ host: "full", admission: holding });
		const forDisk = create(PlacementSchema, { diskEstimateBytes: 2n * GiB });
		expect(
			chooseCandidate([noDisk, full], forDisk, [], true, { waitForCapacity: true }).fullHosts,
		).toEqual(["full"]);
	});

	it("prefers an eligible node with capacity over a holding/full warm node", () => {
		const fullMine = vmNode({ host: "ubu1", mine: "ws1", admission: holding });
		const freeCold = vmNode({ host: "asahimbp", warm: false, cpuBusy: 0.4 });
		const res = chooseCandidate([fullMine, freeCold], undefined, [], true, {
			waitForCapacity: true,
		});
		expect(res.chosen?.host).toBe("asahimbp");
	});

	it("races immediately when top 2 nodes are within cost margin and hedges otherwise", () => {
		const a = vmNode({ host: "a", cpuBusy: 0.1 });
		const b = vmNode({ host: "b", cpuBusy: 0.2 });
		const close = chooseCandidate([a, b], undefined, [], true, { waitForCapacity: true });
		expect(close.chosen?.host).toBe("a");
		expect(close.runnerUp?.host).toBe("b");
		expect(close.raceImmediate).toBe(true);

		const busy = vmNode({ host: "b", cpuBusy: 0.9 });
		const far = chooseCandidate([a, busy], undefined, [], true, { waitForCapacity: true });
		expect(far.chosen?.host).toBe("a");
		expect(far.runnerUp?.host).toBe("b");
		expect(far.raceImmediate).toBe(false);
	});

	it("prefers an idle smaller-RAM node over a bigger node already running a command", () => {
		const mbp = vmNode({
			host: "ramons-macbook-pro",
			cpus: 15,
			ram: 48n << 30n,
			free: 16n << 30n,
			running: 1,
		});
		const mac = vmNode({
			host: "mac",
			cpus: 11,
			ram: 18n << 30n,
			free: 9n << 30n,
			running: 0,
		});
		expect(candidateCost(mbp)).toBeGreaterThan(candidateCost(mac));
		const res = chooseCandidate([mbp, mac], undefined, [], true, { waitForCapacity: true });
		expect(res.chosen?.host).toBe("mac");
		expect(res.runnerUp?.host).toBe("ramons-macbook-pro");
	});

	it("counts running commands and passes os to sharedWarm in buildCandidates", () => {
		const seenOS: string[] = [];
		const cs = buildCandidates(
			[
				{
					node: create(NodeSchema, { id: "n-mac", hostname: "mac", online: true }),
					online: true,
					hb: create(HeartbeatRequestSchema, {
						resources: create(ResourcesSchema, {
							os: "darwin",
							arch: "arm64",
							cpus: 11,
							memoryBytes: 18n << 30n,
							runtimes: ["vm"],
						}),
					}),
					bases: [],
					workspaces: [],
					commands: [create(CommandSchema, { id: "c1", state: CommandState.RUNNING })],
				},
			],
			"cladefs",
			new Map(),
			(_arch, _runtimes, os) => {
				seenOS.push(os);
				return os !== "darwin";
			},
		);
		expect(seenOS).toEqual(["darwin"]);
		expect(cs[0].warm).toBe(false);
		expect(cs[0].running).toBe(1);
	});

	it("defaults arch-agnostic runs to the arch with the most cluster CPU capacity, spilling over when saturated", () => {
		const archNode = (
			host: string,
			arch: string,
			cpus: number,
			overrides: Partial<Candidate> = {},
		): Candidate => {
			const resources = create(ResourcesSchema, {
				arch,
				cpus,
				memoryBytes: 18n << 30n,
				runtimes: ["vm"],
			});
			return vmNode({
				host,
				cpus,
				view: { online: true, hb: { resources }, node: { id: host } },
				...overrides,
			} as unknown as Partial<Candidate>);
		};

		const ubu1 = archNode("ubu1", "amd64", 16, { cpuBusy: 0.01, warm: true });
		const mac = archNode("mac", "arm64", 11, { cpuBusy: 0.36, warm: false });
		const mbp = archNode("ramons-macbook-pro", "arm64", 15, {
			cpuBusy: 0.84,
			running: 1,
			warm: true,
		});

		// arm64 has 26 CPUs vs amd64's 16 CPUs: arch-agnostic run defaults to arm64
		// (picking mac over busier mbp and over idle ubu1), and records arch-capacity.
		const picked = chooseCandidate([ubu1, mac, mbp], undefined, [], true, {
			waitForCapacity: true,
		});
		expect(picked.chosen?.host).toBe("mac");
		expect(picked.runnerUp?.host).toBe("ramons-macbook-pro");

		const d = buildPlacementDecision(
			[ubu1, mac, mbp],
			undefined,
			[],
			picked.chosen,
			picked.why,
			undefined,
		);
		const ubuCand = d.candidates.find((c) => c.hostname === "ubu1");
		expect(ubuCand?.parts.some((pt) => pt.name === "arch-capacity")).toBe(true);

		// Explicit --arch amd64 applies no arch-capacity penalty and picks ubu1.
		const amdReq = create(PlacementSchema, { arch: "amd64" });
		const explicit = chooseCandidate([ubu1, mac, mbp], amdReq, [], true, {
			waitForCapacity: true,
		});
		expect(explicit.chosen?.host).toBe("ubu1");
		const dExplicit = buildPlacementDecision(
			[ubu1, mac, mbp],
			amdReq,
			[],
			explicit.chosen,
			explicit.why,
			undefined,
		);
		expect(
			dExplicit.candidates
				.find((c) => c.hostname === "ubu1")
				?.parts.some((pt) => pt.name === "arch-capacity"),
		).toBe(false);

		// When all arm64 nodes are saturated, arch-agnostic runs spill over to amd64.
		const macFull = archNode("mac", "arm64", 11, { admission: holding });
		const mbpFull = archNode("ramons-macbook-pro", "arm64", 15, { admission: holding });
		const spillover = chooseCandidate([ubu1, macFull, mbpFull], undefined, [], true, {
			waitForCapacity: true,
		});
		expect(spillover.chosen?.host).toBe("ubu1");

		// Equal-capacity arches have no bias: idle amd64 beats busy arm64.
		const arm16 = archNode("arm16", "arm64", 16, { cpuBusy: 0.9 });
		const balanced = chooseCandidate([ubu1, arm16], undefined, [], true, {
			waitForCapacity: true,
		});
		expect(balanced.chosen?.host).toBe("ubu1");

		// Disconnected tunnels do not count toward an architecture's live capacity.
		const disconnectedArm = archNode("arm-disc", "arm64", 64, { tunnelConnected: false });
		const connectedAmd = archNode("ubu-conn", "amd64", 16, { tunnelConnected: true });
		const discRes = chooseCandidate([disconnectedArm, connectedAmd], undefined, [], true, {
			waitForCapacity: true,
		});
		expect(discRes.chosen?.host).toBe("ubu-conn");
	});

	it("prefers runnable workspace reuse over a cheaper preparing workspace (#10884)", () => {
		const preparing = vmNode({ host: "first", mine: "stuck", mineState: WorkspaceState.PREPARING });
		const ready = vmNode({
			host: "second",
			mine: "idle",
			mineState: WorkspaceState.IDLE,
			free: 10n << 30n,
		});
		const warm = vmNode({ host: "third" });
		for (const waitForCapacity of [true, false]) {
			const choose = (other: Candidate, syncs: boolean, node = "") =>
				chooseCandidate([preparing, other], create(PlacementSchema, { node }), [], syncs, {
					waitForCapacity,
				}).chosen?.host;
			expect(choose(ready, true)).toBe("second");
			expect(choose(ready, false)).toBe("second");
			expect(choose({ ...ready, duplicateColdBuild: true, warm: false }, true)).toBe("second");
			expect(choose({ ...ready, broken: true, warm: false }, true)).toBe("second");
			expect(choose({ ...ready, free: 0n }, true)).toBe("first");
			expect(choose(warm, true)).toBe("third");
			expect(choose(warm, false)).toBe("first");
			expect(choose(ready, true, "first")).toBe("first");
			expect(choose({ ...ready, mineBusy: true }, true)).toBe("first");
			expect(choose({ ...warm, warm: false }, true)).toBe("first");
		}
	});

	it("routes synced runs away from a session's already-busy workspace onto an idle node", () => {
		const cs = buildCandidates(
			[
				{
					node: create(NodeSchema, { id: "n-mbp", hostname: "ramons-macbook-pro", online: true }),
					online: true,
					hb: create(HeartbeatRequestSchema, {
						resources: create(ResourcesSchema, {
							os: "darwin",
							arch: "arm64",
							cpus: 15,
							memoryBytes: 48n << 30n,
							runtimes: ["vm"],
						}),
					}),
					bases: [],
					workspaces: [],
					commands: [
						create(CommandSchema, {
							id: "cmd-run",
							workspaceId: "ws-busy",
							state: CommandState.RUNNING,
						}),
					],
				},
				{
					node: create(NodeSchema, { id: "n-mac", hostname: "mac", online: true }),
					online: true,
					hb: create(HeartbeatRequestSchema, {
						resources: create(ResourcesSchema, {
							os: "darwin",
							arch: "arm64",
							cpus: 11,
							memoryBytes: 18n << 30n,
							runtimes: ["vm"],
						}),
					}),
					bases: [],
					workspaces: [],
					commands: [],
				},
			],
			"cladefs",
			new Map([["n-mbp", { id: "ws-busy", state: WorkspaceState.ACTIVE }]]),
		);
		expect(cs[0].mineBusy).toBe(true);
		expect(cs[0].mineState).toBe(WorkspaceState.ACTIVE);
		expect(candidateHasCapacity(cs[0])).toBe(false);
		expect(cs[1].mineBusy).toBe(false);

		// Synced run routes to idle mac instead of queueing behind ws-busy on mbp.
		const synced = chooseCandidate(cs, undefined, [], true, { waitForCapacity: true });
		expect(synced.chosen?.host).toBe("mac");
		const d = buildPlacementDecision(cs, undefined, [], synced.chosen, synced.why, undefined);
		expect(
			d.candidates
				.find((c) => c.hostname === "ramons-macbook-pro")
				?.parts.some((pt) => pt.name === "workspace-busy"),
		).toBe(true);

		// Unsynced (--no-sync) run still stays pinned to its workspace on mbp.
		const unsynced = chooseCandidate(cs, undefined, [], false, { waitForCapacity: true });
		expect(unsynced.chosen?.host).toBe("ramons-macbook-pro");
	});

	it("holds a new workspace fork when the only fit node has cladefs-memory holding", () => {
		const cladefsFull = create(AdmissionSchema, {
			holding: true,
			reason: "cladefs host memory full",
			signals: [create(AdmissionSignalSchema, { name: "cladefs-memory", holding: true })],
		});
		const ubu = vmNode({ host: "ubu1", mine: "", admission: cladefsFull });

		// Even with only one fit node (pinned) and waitForCapacity: false (--detach),
		// a new workspace fork cannot succeed while cladefs-memory is holding.
		const detached = chooseCandidate([ubu], undefined, [], true, { waitForCapacity: false });
		expect(detached.allBusy).toBe(true);
		expect(detached.chosen).toBeUndefined();
		expect(detached.busyHosts).toEqual(["ubu1"]);

		const attached = chooseCandidate([ubu], undefined, [], true, { waitForCapacity: true });
		expect(attached.allBusy).toBe(true);
		expect(attached.chosen).toBeUndefined();

		// Reusing an existing workspace (mine != "") needs no cladefs fork, so it still places.
		const reuse = chooseCandidate(
			[vmNode({ host: "ubu1", mine: "ws-existing", admission: cladefsFull })],
			undefined,
			[],
			true,
			{ waitForCapacity: false },
		);
		expect(reuse.allBusy).toBeUndefined();
		expect(reuse.chosen?.host).toBe("ubu1");
	});

	// issue 55: ubu1's cladefsd could not reach its bucket, yet runs kept landing on it.
	it("steers away from a node whose cladefsd holds, and waits rather than fork a workspace there", () => {
		const cladefsdFailing = create(AdmissionSchema, {
			holding: true,
			reason: "cladefsd's bucket requests have failed for 3m0s",
			signals: [
				create(AdmissionSignalSchema, {
					name: "cladefsd",
					holding: true,
					detail: "bucket requests failing, no data moved: 70 of 70 failed in 3m0s",
				}),
			],
		});
		const cpuHolding = create(AdmissionSchema, {
			holding: true,
			reason: "CPU pressure 70%",
			signals: [create(AdmissionSignalSchema, { name: "cpu-pressure", holding: true })],
		});
		const ubu = vmNode({ host: "ubu1", mine: "", warm: true, admission: cladefsdFailing });
		const other = vmNode({ host: "vm1", mine: "", warm: false });

		// Another node with room takes it, though ubu1 is warm.
		expect(
			chooseCandidate([ubu, other], undefined, [], true, { waitForCapacity: false }).chosen?.host,
		).toBe("vm1");

		// With no node free, a detached run goes to the node that holds for CPU, which lifts
		// by itself, not the one whose cladefsd may stay broken until someone restarts it.
		const busy = vmNode({ host: "vm1", mine: "", warm: false, admission: cpuHolding });
		expect(
			chooseCandidate([ubu, busy], undefined, [], true, { waitForCapacity: false }).chosen?.host,
		).toBe("vm1");
		const parts = candidateParts(ubu).map((p) => [p.name, p.value]);
		expect(parts).toContainEqual(["cladefsd", 10]);

		// The only fit node: a new workspace waits for it rather than sit preparing there.
		const only = chooseCandidate([ubu], undefined, [], true, { waitForCapacity: false });
		expect(only.allBusy).toBe(true);
		expect(only.chosen).toBeUndefined();
	});
});

const GiB = 1n << 30n;

// What a node holding new work on signal says.
function holdingOn(signal: string, reason: string) {
	return create(AdmissionSchema, {
		holding: true,
		reason,
		signals: [create(AdmissionSignalSchema, { name: signal, holding: true })],
	});
}

describe("disk", () => {
	// Issue 42: a detached run on arm64, with the node that could take it
	// busy for a moment, went to the one holding new work for want of disk,
	// as it scored a little lower, and waited there until the queue limit
	// cancelled it. A disk hold passes only as other workspaces end: no node
	// short of disk is given a new workspace to wait on.
	it("never leaves a run to wait on a node short of disk", () => {
		const mbp = vmNode({
			host: "ramons-macbook-pro",
			cpuBusy: 0.1,
			admission: holdingOn(
				"disk-free",
				"18.9 GiB of disk free; new work starts again once 92.9 GiB is",
			),
		});
		const mac = vmNode({
			host: "mac",
			cpuBusy: 0.5,
			pressure: 70,
			admission: holdingOn("cpu-pressure", "CPU pressure 70%"),
		});
		expect(candidateCost(mbp)).toBeLessThan(candidateCost(mac));
		const detached = chooseCandidate([mbp, mac], undefined, [], true, { waitForCapacity: false });
		expect(detached.chosen?.host).toBe("mac");
		// Attached: waits at the controller for either, as before.
		const attached = chooseCandidate([mbp, mac], undefined, [], true, { waitForCapacity: true });
		expect(attached.allBusy).toBe(true);
		// With every fit node short of disk, the run waits at the controller,
		// where whichever frees up first takes it.
		const both = chooseCandidate(
			[mbp, vmNode({ host: "mac", admission: holdingOn("disk-free", "1 GiB free") })],
			undefined,
			[],
			true,
			{ waitForCapacity: false },
		);
		expect(both.chosen).toBeUndefined();
		expect(both.allBusy).toBe(true);
		expect(both.busyHosts).toEqual(["mac", "ramons-macbook-pro"]);
		// cladefsd's disk governor allowing its cells nothing more is short of disk too.
		const governed = vmNode({
			host: "mac",
			admission: holdingOn("cladefs-disk", "cladefsd refuses writes"),
		});
		expect(
			chooseCandidate([mbp, governed], undefined, [], true, { waitForCapacity: false }).allBusy,
		).toBe(true);
		// The only fit node (pinned) too.
		expect(chooseCandidate([mbp], undefined, [], true, { waitForCapacity: false }).allBusy).toBe(
			true,
		);
		// The session's own workspace there needs no new disk: a run kept in it
		// still goes, to wait for its node.
		const mine = vmNode({ ...mbp, mine: "ws-1" } as Partial<Candidate>);
		expect(
			chooseCandidate([mine], undefined, [], false, { waitForCapacity: false }).chosen?.host,
		).toBe("ramons-macbook-pro");
	});

	// Issue 44: a fork placed on a node with too little disk ran out of it
	// midway through its build. A new workspace goes only where the disk its
	// project's workspaces held fits in the room the node has.
	it("leaves a new workspace room for the disk its project needs", () => {
		const p = create(PlacementSchema, { diskEstimateBytes: 50n * GiB });
		const tight = vmNode({ host: "mac", diskRoom: 30n * GiB });
		const roomy = vmNode({ host: "ramons-macbook-pro", cpuBusy: 0.5, diskRoom: 100n * GiB });
		expect(candidateHasCapacity(tight, p)).toBe(false);
		expect(candidateHasCapacity(roomy, p)).toBe(true);
		expect(candidateHasCapacity(tight)).toBe(true); // no estimate yet: nothing to leave room for
		expect(
			candidateHasCapacity(vmNode({ host: "mac", diskRoom: undefined }), p), // disk not measured yet
		).toBe(true);
		expect(
			chooseCandidate([tight, roomy], p, [], true, { waitForCapacity: false }).chosen?.host,
		).toBe("ramons-macbook-pro");
		expect(
			chooseCandidate([tight, roomy], p, [], true, { waitForCapacity: true }).chosen?.host,
		).toBe("ramons-macbook-pro");
		const alone = chooseCandidate([tight], p, [], true, { waitForCapacity: false });
		expect(alone.chosen).toBeUndefined();
		expect(alone.allBusy).toBe(true);
		// Its own workspace there already holds what it built.
		expect(
			candidateHasCapacity(vmNode({ host: "mac", diskRoom: 30n * GiB, mine: "ws-1" }), p),
		).toBe(true);

		const d = buildPlacementDecision(
			[tight, roomy],
			p,
			[],
			roomy,
			"the least costly node",
			undefined,
		);
		expect(d.request?.diskEstimateBytes).toBe(50n * GiB);
		const part = d.candidates
			.find((c) => c.hostname === "mac")
			?.parts.find((x) => x.name === "disk");
		expect(part?.detail).toBe(
			"the 53687091200 bytes of disk a new workspace of the project is expected to need do not fit in the 32212254720 it has room for",
		);
		expect(part?.value).toBe(1);
	});

	it("takes a node's room for a new workspace as the node says it", () => {
		const view = (diskRoomBytes?: bigint) => ({
			node: create(NodeSchema, { id: "n-mac", hostname: "mac", online: true }),
			online: true,
			hb: create(HeartbeatRequestSchema, {
				resources: create(ResourcesSchema, { arch: "arm64", cpus: 11, runtimes: ["vm"] }),
				diskRoomBytes,
			}),
			bases: [],
			workspaces: [],
			commands: [],
		});
		const [measured, unmeasured] = buildCandidates(
			[view(15n * GiB), view(undefined)],
			"cladefs",
			new Map(),
		);
		expect(measured.diskRoom).toBe(15n * GiB);
		expect(unmeasured.diskRoom).toBeUndefined();
	});

	it("coalesces onto a node already running a cold base build instead of starting a duplicate on a same-arch sibling", () => {
		const buildingNode = {
			node: create(NodeSchema, { id: "n-vultr", hostname: "vultr-ams-9926", online: true }),
			online: true,
			tunnelConnected: true,
			hb: create(HeartbeatRequestSchema, {
				resources: create(ResourcesSchema, {
					arch: "amd64",
					cpus: 48,
					memoryBytes: 192n << 30n,
					runtimes: ["vm"],
				}),
				usage: create(NodeUsageSchema, { cpuBusy: 0.9, memoryUsedBytes: 20n << 30n }),
			}),
			bases: [
				create(BaseSchema, {
					id: "cladefs-vm-new",
					project: "cladefs",
					runtime: "vm",
					state: BaseState.BUILDING,
					cold: true,
					createdAt: 2000n,
					generation: 2,
				}),
			],
			workspaces: [],
			commands: [create(CommandSchema, { id: "f-cladefs", state: CommandState.RUNNING })],
		};
		const idleSibling = {
			node: create(NodeSchema, { id: "n-ubu1", hostname: "ubu1", online: true }),
			online: true,
			tunnelConnected: true,
			hb: create(HeartbeatRequestSchema, {
				resources: create(ResourcesSchema, {
					arch: "amd64",
					cpus: 16,
					memoryBytes: 20n << 30n,
					runtimes: ["vm"],
				}),
				usage: create(NodeUsageSchema, { cpuBusy: 0.0, memoryUsedBytes: 2n << 30n }),
			}),
			bases: [
				create(BaseSchema, {
					id: "cladefs-vm-old",
					project: "cladefs",
					runtime: "vm",
					state: BaseState.WARM,
					builtAt: 1000n,
					generation: 1,
				}),
			],
			workspaces: [],
			commands: [],
		};
		// Even if sharedWarm still reports true for the obsolete pre-rebuild base,
		// buildCandidates sees vultr-ams-9926 cold-building and marks ubu1 as duplicateColdBuild.
		const cs = buildCandidates([buildingNode, idleSibling], "cladefs", new Map(), () => true);
		const vultr = cs.find((c) => c.host === "vultr-ams-9926")!;
		const ubu1 = cs.find((c) => c.host === "ubu1")!;
		expect(vultr.coldBuilding).toBe(true);
		expect(vultr.duplicateColdBuild).toBe(false);
		expect(ubu1.duplicateColdBuild).toBe(true);
		expect(ubu1.warm).toBe(false);

		const res = chooseCandidate(cs, create(PlacementSchema, { arch: "amd64" }), [], true, {
			waitForCapacity: true,
		});
		expect(res.chosen?.host).toBe("vultr-ams-9926");
		expect(res.runnerUp).toBeUndefined();
		expect(candidateParts(ubu1).some((p) => p.name === "duplicate-cold-build")).toBe(true);
	});

	it("still prefers a warm node on another arch while amd64 is cold-building", () => {
		const buildingAmd64 = {
			node: create(NodeSchema, { id: "n-vultr", hostname: "vultr-ams-9926", online: true }),
			online: true,
			tunnelConnected: true,
			hb: create(HeartbeatRequestSchema, {
				resources: create(ResourcesSchema, {
					arch: "amd64",
					cpus: 48,
					memoryBytes: 192n << 30n,
					runtimes: ["vm"],
				}),
			}),
			bases: [
				create(BaseSchema, {
					id: "cladefs-vm-new",
					project: "cladefs",
					runtime: "vm",
					state: BaseState.BUILDING,
					cold: true,
					createdAt: 2000n,
					generation: 2,
				}),
			],
			workspaces: [],
			commands: [],
		};
		const warmArm64 = {
			node: create(NodeSchema, { id: "n-mac", hostname: "mac", online: true }),
			online: true,
			tunnelConnected: true,
			hb: create(HeartbeatRequestSchema, {
				resources: create(ResourcesSchema, {
					arch: "arm64",
					cpus: 11,
					memoryBytes: 18n << 30n,
					runtimes: ["vm"],
				}),
			}),
			bases: [
				create(BaseSchema, {
					id: "cladefs-vm-arm",
					project: "cladefs",
					runtime: "vm",
					state: BaseState.WARM,
					builtAt: 1000n,
					generation: 1,
				}),
			],
			workspaces: [],
			commands: [],
		};
		const cs = buildCandidates([buildingAmd64, warmArm64], "cladefs", new Map(), () => true);
		const mac = cs.find((c) => c.host === "mac")!;
		expect(mac.warm).toBe(true);
		expect(mac.duplicateColdBuild).toBe(false);
	});

	it("marks same-arch siblings as duplicate build during a required incremental setup-step freshen, but not during an optional background freshen", () => {
		const makePair = (opts: {
			priority: number;
			preparingOnBuild: boolean;
			siblingBuiltAt?: bigint;
		}) => {
			const buildingNode = {
				node: create(NodeSchema, { id: "n-vultr", hostname: "vultr-ord-b92f", online: true }),
				online: true,
				tunnelConnected: true,
				hb: create(HeartbeatRequestSchema, {
					resources: create(ResourcesSchema, {
						arch: "amd64",
						cpus: 48,
						memoryBytes: 168n << 30n,
						runtimes: ["vm"],
					}),
					usage: create(NodeUsageSchema, { cpuBusy: 0.13, memoryUsedBytes: 50n << 30n }),
				}),
				bases: [
					create(BaseSchema, {
						id: "cladefs-vm-cap-old",
						project: "cladefs",
						runtime: "vm",
						state: BaseState.WARM,
						builtAt: 1000n,
						generation: 1,
					}),
					create(BaseSchema, {
						id: "cladefs-vm-a8eb02f7",
						project: "cladefs",
						runtime: "vm",
						state: BaseState.BUILDING,
						cold: false,
						command: "f-cladefs-vm-a8eb02f7-cc379a",
						createdAt: 2000n,
						generation: 2,
					}),
				],
				workspaces: opts.preparingOnBuild
					? [
							create(WorkspaceSchema, {
								id: "ws-chief",
								baseId: "cladefs-vm-a8eb02f7",
								state: WorkspaceState.PREPARING,
							}),
						]
					: [],
				commands: [
					create(CommandSchema, {
						id: "f-cladefs-vm-a8eb02f7-cc379a",
						kind: "freshen",
						state: CommandState.RUNNING,
						limits: create(CommandLimitsSchema, { priority: opts.priority }),
					}),
				],
			};
			const sibling = {
				node: create(NodeSchema, { id: "n-ubu2", hostname: "ubu2", online: true }),
				online: true,
				tunnelConnected: true,
				hb: create(HeartbeatRequestSchema, {
					resources: create(ResourcesSchema, {
						arch: "amd64",
						cpus: 8,
						memoryBytes: 8n << 30n,
						runtimes: ["vm"],
					}),
					usage: create(NodeUsageSchema, { cpuBusy: 0.01, memoryUsedBytes: 1n << 30n }),
				}),
				bases: [
					create(BaseSchema, {
						id: "cladefs-vm-cap-gzauthwn",
						project: "cladefs",
						runtime: "vm",
						state: BaseState.WARM,
						builtAt: opts.siblingBuiltAt ?? 1000n,
						generation: 1,
					}),
				],
				workspaces: [],
				commands: [],
			};
			return [buildingNode, sibling];
		};

		// 1. Required incremental freshen (priority 0 + PREPARING workspace):
		// ubu2 holds only an older warm base -> marked duplicateColdBuild & not warm,
		// so chief-mullet stays on vultr-ord-b92f instead of launching a duplicate build on ubu2.
		const reqNodes = makePair({ priority: 0, preparingOnBuild: true });
		const mine = new Map([["n-vultr", { id: "ws-chief", state: WorkspaceState.PREPARING }]]);
		const reqCs = buildCandidates(reqNodes, "cladefs", mine, () => true);
		const reqVultr = reqCs.find((c) => c.host === "vultr-ord-b92f")!;
		const reqUbu2 = reqCs.find((c) => c.host === "ubu2")!;
		expect(reqVultr.duplicateColdBuild).toBe(false);
		expect(reqUbu2.duplicateColdBuild).toBe(true);
		expect(reqUbu2.warm).toBe(false);
		const reqPick = chooseCandidate(
			reqCs,
			create(PlacementSchema, { memoryEstimateBytes: 6n << 30n }),
			[],
			false,
			{
				waitForCapacity: true,
			},
		);
		expect(reqPick.chosen?.host).toBe("vultr-ord-b92f");
		expect(reqPick.runnerUp).toBeUndefined();

		// 2. Optional background freshen (priority -10, no PREPARING workspace):
		// sibling stays warm and is NOT penalized as a duplicate build.
		const optNodes = makePair({ priority: -10, preparingOnBuild: false });
		const optCs = buildCandidates(optNodes, "cladefs", new Map(), () => true);
		const optUbu2 = optCs.find((c) => c.host === "ubu2")!;
		expect(optUbu2.duplicateColdBuild).toBe(false);
		expect(optUbu2.warm).toBe(true);

		// 3. Sibling that already has a warm base newer than the required build stays warm.
		const newerNodes = makePair({ priority: 0, preparingOnBuild: true, siblingBuiltAt: 3000n });
		const newerCs = buildCandidates(newerNodes, "cladefs", mine, () => true);
		const newerUbu2 = newerCs.find((c) => c.host === "ubu2")!;
		expect(newerUbu2.duplicateColdBuild).toBe(false);
		expect(newerUbu2.warm).toBe(true);
	});
});

describe("memory-full placement and headroom", () => {
	// Board 16149 / placement 24000: a detached --fork run with vultr disk-short
	// and ubu1 holding on memory-reserved (swap 99% full, 2.87 GiB free for 16 GiB)
	// was sent onto ubu1 and cancelled after 15m in ubu1's local queue instead of
	// waiting at the controller for any node to free up.
	it("never forks a new workspace onto a memory-holding or memory-short node", () => {
		const p = create(PlacementSchema, {
			memoryEstimateBytes: 16n * GiB,
			diskEstimateBytes: 80n * GiB,
		});
		const vultrDiskShort = vmNode({
			host: "vultr-cdg-e019",
			cpus: 48,
			cpuBusy: 0.22,
			running: 6,
			ram: 251n * GiB,
			free: 200n * GiB,
			diskRoom: 12n * GiB,
		});
		const ubu1SwapFull = vmNode({
			host: "ubu1",
			cpus: 16,
			cpuBusy: 0.99,
			running: 4,
			ram: 19n * GiB,
			free: 3n * GiB,
			diskRoom: 300n * GiB,
			admission: holdingOn(
				"memory-reserved",
				"swap 99% full (0.0 GiB free) while RAM is 90% in use",
			),
		});

		const detached = chooseCandidate([vultrDiskShort, ubu1SwapFull], p, [], true, {
			waitForCapacity: false,
		});
		expect(detached.allBusy).toBe(true);
		expect(detached.chosen).toBeUndefined();
		expect(detached.busyHosts).toEqual(["vultr-cdg-e019", "ubu1"]);

		// Against a transient CPU-pressure hold, detached prefers CPU-holding over memory-holding.
		const cpuBusyNode = vmNode({
			host: "vultr-cdg-e019",
			cpus: 48,
			cpuBusy: 0.9,
			pressure: 70,
			ram: 251n * GiB,
			free: 200n * GiB,
			diskRoom: 300n * GiB,
			admission: holdingOn("cpu-pressure", "CPU pressure 70%"),
		});
		const vsCpu = chooseCandidate([cpuBusyNode, ubu1SwapFull], p, [], true, {
			waitForCapacity: false,
		});
		expect(vsCpu.allBusy).toBeUndefined();
		expect(vsCpu.chosen?.host).toBe("vultr-cdg-e019");

		// memory-pressure holding also waits rather than forking into a thrashing host.
		const memPressure = vmNode({
			host: "ubu1",
			ram: 19n * GiB,
			free: 10n * GiB,
			admission: holdingOn("memory-pressure", "memory pressure 45%"),
		});
		expect(
			chooseCandidate([memPressure], undefined, [], true, { waitForCapacity: false }).allBusy,
		).toBe(true);

		// Reusing the session's existing workspace on a memory-holding node still places there.
		const reuse = chooseCandidate(
			[vmNode({ ...ubu1SwapFull, mine: "ws-existing" } as Partial<Candidate>)],
			p,
			[],
			true,
			{ waitForCapacity: false },
		);
		expect(reuse.allBusy).toBeUndefined();
		expect(reuse.chosen?.host).toBe("ubu1");
	});

	it("rules out undersized nodes for --mem and fails fast when no node has enough RAM (board 16676)", () => {
		const p = create(PlacementSchema, { memoryEstimateBytes: 16n * GiB });
		const ubu2SmallIdle = vmNode({
			host: "ubu2",
			cpus: 8,
			running: 0,
			ram: 8n * GiB,
			free: 7n * GiB,
		});
		const vultrBusy = vmNode({
			host: "vultr-cdg-e019",
			cpus: 48,
			running: 4,
			ram: 251n * GiB,
			free: 10n * GiB, // temporarily short of 16 GiB, but has 251 GiB total
		});

		// With vultr in fit, ubu2 is unfit (8 GiB < 16 GiB) and detached waits for vultr
		// with per-node reasons for both the temporarily full node and the ruled-out node.
		const multi = chooseCandidate([ubu2SmallIdle, vultrBusy], p, [], true, {
			waitForCapacity: false,
		});
		expect(multi.allBusy).toBe(true);
		expect(multi.chosen).toBeUndefined();
		expect(multi.busyHosts).toEqual(["vultr-cdg-e019"]);
		expect(
			multi.busyReasons?.some((r) => r.includes("vultr-cdg-e019") && r.includes("16.0 GiB")),
		).toBe(true);
		expect(multi.busyReasons?.some((r) => r.includes("ubu2") && r.includes("--mem"))).toBe(true);

		// When no node in the fleet has enough total RAM for --mem, fail at once instead of waiting.
		const solo = chooseCandidate([ubu2SmallIdle], p, [], true, { waitForCapacity: false });
		expect(solo.allBusy).toBeUndefined();
		expect(solo.chosen).toBeUndefined();
		expect(solo.err?.message).toContain(
			"ubu2 has 8.0 GiB of RAM, less than the 16.0 GiB requested (--mem)",
		);
	});

	// Placement 23627 (16114-verify-d3pa): a 16 GiB job chose nearly-full 18.5 GiB
	// ubu1 over 251 GiB vultr-cdg-e019 and then got cancelled after 15m waiting for memory.
	it("prefers a node with ample memory headroom when an estimate would consume most of a small node's free RAM", () => {
		const p = create(PlacementSchema, { memoryEstimateBytes: 16n * GiB });
		const ubu1Tight = vmNode({
			host: "ubu1",
			cpus: 16,
			cpuBusy: 0.01,
			running: 0,
			ram: 19n * GiB,
			free: 17n * GiB, // 16 / 17 = 94% of free RAM
		});
		const vultrSpacious = vmNode({
			host: "vultr-cdg-e019",
			cpus: 48,
			cpuBusy: 0.35,
			running: 6,
			ram: 251n * GiB,
			free: 200n * GiB, // 16 / 200 = 8% of free RAM
		});

		expect(candidateParts(ubu1Tight, p).some((pt) => pt.name === "memory-headroom")).toBe(true);
		expect(candidateParts(vultrSpacious, p).some((pt) => pt.name === "memory-headroom")).toBe(
			false,
		);

		const res = chooseCandidate([ubu1Tight, vultrSpacious], p, [], true, {
			waitForCapacity: true,
		});
		expect(res.chosen?.host).toBe("vultr-cdg-e019");
	});

	// Board 16511: an interactive VM run without --mem landed on 8.1 GiB ubu2
	// alongside an active 4 GiB CI VM and got OOM-SIGKILLed. With the 4 GiB
	// default VM memory estimate, idle ubu2 still takes 1 VM solo, while a busy
	// ubu2 steers the second VM onto larger hosts.
	it("steers a default-estimate VM away from a busy 8 GiB node onto larger hosts", () => {
		const p = create(PlacementSchema, { memoryEstimateBytes: DEFAULT_VM_MEMORY_ESTIMATE_BYTES });
		const ubu2Idle = vmNode({
			host: "ubu2",
			cpus: 8,
			cpuBusy: 0.05,
			running: 0,
			ram: 8n * GiB + 70n * 1024n * 1024n,
			free: 8n * GiB + 70n * 1024n * 1024n,
		});
		expect(candidateParts(ubu2Idle, p).some((pt) => pt.name === "memory-headroom")).toBe(false);
		expect(candidateHasCapacity(ubu2Idle, p)).toBe(true);

		const ubu2Busy = vmNode({
			host: "ubu2",
			cpus: 8,
			cpuBusy: 0.15,
			running: 1,
			ram: 8n * GiB + 70n * 1024n * 1024n,
			free: 4n * GiB + 70n * 1024n * 1024n,
		});
		const ubu1 = vmNode({
			host: "ubu1",
			cpus: 16,
			cpuBusy: 0.37,
			running: 1,
			ram: 18n * GiB,
			free: 14n * GiB,
		});
		const vultr = vmNode({
			host: "vultr-cdg-e019",
			cpus: 48,
			cpuBusy: 0.51,
			running: 6,
			ram: 251n * GiB,
			free: 180n * GiB,
		});

		// 4 GiB into 4.07 GiB free on an 8.07 GiB host projects 99.1% RAM usage
		// (> FULL_RAM_FRAC 95%), so busy ubu2 is marked out of memory capacity
		// rather than slipping through with a 0.49 memory-headroom penalty.
		expect(candidateHasCapacity(ubu2Busy, p)).toBe(false);
		expect(candidateParts(ubu2Busy, p).some((pt) => pt.name === "memory")).toBe(true);
		const chosen = chooseCandidate([ubu2Busy, ubu1, vultr], p, [], true, {
			waitForCapacity: true,
		});
		expect(chosen.chosen?.host).not.toBe("ubu2");

		// Even when ubu1 is memory-full and vultr is CPU-busy (84%+), a second
		// 4 GiB VM still routes to spacious vultr (both attached and --fork)
		// instead of co-locating at 99% projected RAM on ubu2.
		const ubu1Full = vmNode({
			host: "ubu1",
			cpus: 16,
			cpuBusy: 0.75,
			pressure: 16,
			running: 3,
			ram: 18n * GiB,
			free: 2n * GiB,
		});
		const vultrBusyCpu = vmNode({
			host: "vultr-cdg-e019",
			cpus: 48,
			cpuBusy: 0.84,
			pressure: 11,
			running: 9,
			ram: 251n * GiB,
			free: 180n * GiB,
		});
		const attached = chooseCandidate([ubu2Busy, ubu1Full, vultrBusyCpu], p, [], true, {
			waitForCapacity: true,
		});
		expect(attached.chosen?.host).toBe("vultr-cdg-e019");
		expect(attached.runnerUp).toBeUndefined();

		const forked = chooseCandidate([ubu2Busy, ubu1Full, vultrBusyCpu], p, [], true, {
			waitForCapacity: false,
		});
		expect(forked.chosen?.host).toBe("vultr-cdg-e019");

		// If busy ubu2 is the ONLY fit node, a detached fork waits at the
		// controller instead of packing a second VM past 95% RAM.
		const busyAlone = chooseCandidate([ubu2Busy], p, [], true, { waitForCapacity: false });
		expect(busyAlone.allBusy).toBe(true);
		expect(busyAlone.chosen).toBeUndefined();
	});

	// Live placement 15:39:12 (clear-horse): a detached --mem 32 GiB run landed
	// on an existing workspace on 18.5 GiB ubu1 instead of queueing behind its
	// busy workspace on 251 GiB vultr because physically undersized RAM paid the
	// same 1.0 cost as transient workspace-busy.
	it("ranks a transiently busy right-sized host ahead of a physically undersized host", () => {
		const p = create(PlacementSchema, { memoryEstimateBytes: 32n * GiB });
		const ubu1Undersized = vmNode({
			host: "ubu1",
			mine: "ws-ubu1",
			mineBusy: false,
			cpus: 16,
			cpuBusy: 0.2,
			pressure: 3,
			running: 1,
			ram: 18n * GiB,
			free: 14n * GiB,
		});
		const vultrRightSizedBusy = vmNode({
			host: "vultr-cdg-e019",
			mine: "ws-vultr",
			mineBusy: true,
			cpus: 48,
			cpuBusy: 0.53,
			pressure: 1,
			running: 7,
			ram: 251n * GiB,
			free: 180n * GiB,
		});

		const memPart = candidateParts(ubu1Undersized, p).find((pt) => pt.name === "memory");
		expect(memPart?.value).toBeGreaterThan(1);

		const res = chooseCandidate([ubu1Undersized, vultrRightSizedBusy], p, [], true, {
			waitForCapacity: false,
		});
		expect(res.chosen?.host).toBe("vultr-cdg-e019");
	});

	it("scores a node with only a pre-rebuild scratchEpoch local base as cold", () => {
		const macStale = {
			online: true,
			tunnelConnected: true,
			node: create(NodeSchema, { id: "n-mac", hostname: "ramons-macbook-pro" }),
			hb: create(HeartbeatRequestSchema, {
				resources: create(ResourcesSchema, {
					arch: "arm64",
					cpus: 15,
					memoryBytes: 48n * GiB,
					runtimes: ["vm"],
				}),
				heldBases: [
					create(SharedBaseSchema, {
						cell: create(CladefsCellSchema, {
							project: "cladefs",
							baseId: "cladefs-vm-cap-old",
							arch: "arm64",
							runtime: "vm",
						}),
						scratchEpoch: 2n,
					}),
				],
			}),
			bases: [
				create(BaseSchema, {
					id: "cladefs-vm-cap-old",
					project: "cladefs",
					state: BaseState.WARM,
					generation: 1,
				}),
			],
			workspaces: [],
			commands: [],
		};
		const ubuWarm = {
			online: true,
			tunnelConnected: true,
			node: create(NodeSchema, { id: "n-ubu", hostname: "ubu1" }),
			hb: create(HeartbeatRequestSchema, {
				resources: create(ResourcesSchema, {
					arch: "amd64",
					cpus: 16,
					memoryBytes: 18n * GiB,
					runtimes: ["vm"],
				}),
				heldBases: [
					create(SharedBaseSchema, {
						cell: create(CladefsCellSchema, {
							project: "cladefs",
							baseId: "cladefs-vm-cap-new",
							arch: "amd64",
							runtime: "vm",
						}),
						scratchEpoch: 8n,
					}),
				],
			}),
			bases: [
				create(BaseSchema, {
					id: "cladefs-vm-cap-new",
					project: "cladefs",
					state: BaseState.WARM,
					generation: 2,
				}),
			],
			workspaces: [],
			commands: [],
		};

		const cs = buildCandidates([macStale, ubuWarm], "cladefs", new Map(), undefined, 8n);
		const macCand = cs.find((c) => c.host === "ramons-macbook-pro")!;
		const ubuCand = cs.find((c) => c.host === "ubu1")!;
		expect(macCand.warm).toBe(false);
		expect(ubuCand.warm).toBe(true);

		const res = chooseCandidate(cs, undefined, [], true, { waitForCapacity: false });
		expect(res.chosen?.host).toBe("ubu1");
	});

	it("prefers a lightly loaded 48-CPU host over an idle 8-CPU host for new workspaces, while keeping locality and overflow", () => {
		const ubu2Idle = vmNode({
			host: "ubu2",
			cpus: 8,
			cpuBusy: 0.006,
			pressure: 1.4,
			running: 0,
			ram: 8n * GiB,
			free: 6n * GiB,
		});
		const vultrLight = vmNode({
			host: "vultr-ams-b0c0",
			cpus: 48,
			cpuBusy: 0.075,
			pressure: 0,
			running: 1,
			ram: 251n * GiB,
			free: 200n * GiB,
		});

		// New/throwaway workspace: 48-CPU vultr (93% idle) beats 8-CPU ubu2 (99% idle).
		const newWs = chooseCandidate([ubu2Idle, vultrLight], undefined, [], true, {
			waitForCapacity: false,
		});
		expect(newWs.chosen?.host).toBe("vultr-ams-b0c0");

		// Decision records the cpu-capacity cost part on the smaller node.
		const dec = buildPlacementDecision(
			[ubu2Idle, vultrLight],
			undefined,
			[],
			newWs.chosen,
			newWs.why,
			undefined,
		);
		const ubu2Dec = dec.candidates.find((c) => c.hostname === "ubu2")!;
		expect(ubu2Dec.parts.some((pt) => pt.name === "cpu-capacity" && pt.value > 0.2)).toBe(true);

		// Overflow: once vultr is heavily busy (>30%), idle ubu2 absorbs new work.
		const vultrBusy = vmNode({
			...vultrLight,
			cpuBusy: 0.45,
			running: 4,
		});
		const overflow = chooseCandidate([ubu2Idle, vultrBusy], undefined, [], true, {
			waitForCapacity: false,
		});
		expect(overflow.chosen?.host).toBe("ubu2");

		// Locality: an existing idle workspace on ubu2 still stays on ubu2 (cpu-capacity < MOVE_COST).
		const ubu2Mine = vmNode({ ...ubu2Idle, mine: "ws-ubu2" });
		const local = chooseCandidate([ubu2Mine, vultrLight], undefined, [], true, {
			waitForCapacity: false,
		});
		expect(local.chosen?.host).toBe("ubu2");
	});

	it("does not apply arch-capacity when arches are within 75% of max capacity (e.g. 24 vs 26 CPUs)", () => {
		const archNode = (
			host: string,
			arch: string,
			cpus: number,
			overrides: Partial<Candidate> = {},
		) => {
			const resources = create(ResourcesSchema, {
				arch,
				cpus,
				memoryBytes: 64n * GiB,
				runtimes: ["vm"],
			});
			return vmNode({
				host,
				cpus,
				ram: 64n * GiB,
				free: 48n * GiB,
				view: { online: true, hb: { resources }, node: { id: host } },
				...overrides,
			} as unknown as Partial<Candidate>);
		};
		// amd64: 16 + 8 = 24 CPUs; arm64: 15 + 11 = 26 CPUs (24/26 = 92.3% >= 75%).
		const ubu1 = archNode("ubu1", "amd64", 16, { cpuBusy: 0.1, warm: true });
		const ubu2 = archNode("ubu2", "amd64", 8, { cpuBusy: 0.1, warm: true });
		const mbp = archNode("ramons-macbook-pro", "arm64", 15, { cpuBusy: 0.2, warm: false });
		const mac = archNode("mac", "arm64", 11, { cpuBusy: 0.2, warm: false });

		const picked = chooseCandidate([ubu1, ubu2, mbp, mac], undefined, [], true, {
			waitForCapacity: true,
		});
		expect(picked.chosen?.host).toBe("ubu1");
		const dec = buildPlacementDecision(
			[ubu1, ubu2, mbp, mac],
			undefined,
			[],
			picked.chosen,
			picked.why,
			undefined,
		);
		expect(
			dec.candidates
				.find((c) => c.hostname === "ubu1")
				?.parts.some((pt) => pt.name === "arch-capacity"),
		).toBe(false);
	});

	it("waits for capacity instead of immediately picking a broken or duplicate-cold-build node", () => {
		const warmBusy = vmNode({
			host: "ubu1",
			cpus: 16,
			warm: true,
			broken: false,
			ram: 32n * GiB,
			free: 2n * GiB,
			running: 2,
		});
		const brokenCold = vmNode({
			host: "mac",
			cpus: 11,
			warm: false,
			broken: true,
			duplicateColdBuild: true,
			ram: 64n * GiB,
			free: 48n * GiB,
		});
		const p = create(PlacementSchema, { memoryEstimateBytes: 6n * GiB });

		// With waitForCapacity=true, waits for healthy ubu1 rather than immediately jumping to broken mac.
		const waiting = chooseCandidate([warmBusy, brokenCold], p, [], true, {
			waitForCapacity: true,
		});
		expect(waiting.allBusy).toBe(true);
		expect(waiting.chosen).toBeUndefined();

		// Once waitForCapacity expires (false), falls back to forkable brokenCold rather than hanging forever.
		const fallback = chooseCandidate([warmBusy, brokenCold], p, [], true, {
			waitForCapacity: false,
		});
		expect(fallback.chosen?.host).toBe("mac");
	});

	it("accounts for queued commands and in-flight freshen memory in buildCandidates so bursts spill to idle siblings (#16856)", () => {
		const mkNode = (
			id: string,
			cpus: number,
			ramGiB: bigint,
			commands: { state: CommandState; memoryLowBytes: bigint }[],
		): NodeView => ({
			node: { id, hostname: id, draining: false, drainReason: "" } as NodeView["node"],
			online: true,
			tunnelConnected: true,
			hb: create(HeartbeatRequestSchema, {
				resources: create(ResourcesSchema, {
					arch: "amd64",
					cpus,
					memoryBytes: ramGiB * GiB,
					runtimes: ["vm"],
				}),
				usage: { cpuBusy: 0.05, memoryUsedBytes: 2n * GiB, cpuPressure: 0 } as NonNullable<
					NodeView["hb"]
				>["usage"],
				reservedMemoryBytes: 0n,
			}),
			bases: [{ id: "base-1", project: "cladefs", state: BaseState.WARM } as NodeView["bases"][0]],
			workspaces: [],
			commands: commands.map((c, i) => ({
				id: `cmd-${i}`,
				workspaceId: `ws-${i}`,
				state: c.state,
				memoryBytes: 0n,
				limits: { memoryLowBytes: c.memoryLowBytes },
			})) as NodeView["commands"],
		});

		// ubu1 (16 CPUs, 18 GiB RAM) has an in-flight 15 GiB freshen + queued 4 GiB job,
		// while heartbeat reservedMemoryBytes hasn't updated yet; ubu2 (8 CPUs, 18 GiB) is idle.
		const ubu1 = mkNode("ubu1", 16, 18n, [
			{ state: CommandState.RUNNING, memoryLowBytes: 15n * GiB },
			{ state: CommandState.QUEUED, memoryLowBytes: 4n * GiB },
		]);
		const ubu2 = mkNode("ubu2", 8, 18n, []);

		const cands = buildCandidates([ubu1, ubu2], "cladefs", new Map());
		const cUbu1 = cands.find((c) => c.host === "ubu1")!;
		expect(cUbu1.free).toBe(0n);

		const p = create(PlacementSchema, { memoryEstimateBytes: 4n * GiB });
		const picked = chooseCandidate(cands, p, [], true, { waitForCapacity: true });
		expect(picked.chosen?.host).toBe("ubu2");
	});

	it("accounts for controller-side pending workspace claims before the next heartbeat so bursts cannot double-pack ubu2 or stampede ubu1 (board #17013)", () => {
		const GiB = 1024n * 1024n * 1024n;
		const ubu2: NodeView = {
			node: create(NodeSchema, { id: "n-ubu2", hostname: "ubu2", online: true }),
			online: true,
			tunnelConnected: true,
			hb: create(HeartbeatRequestSchema, {
				resources: create(ResourcesSchema, {
					arch: "amd64",
					os: "linux",
					cpus: 8,
					memoryBytes: 8n * GiB,
					runtimes: ["vm"],
				}),
				usage: create(NodeUsageSchema, {
					memoryUsedBytes: 1500n * 1024n * 1024n,
				}),
				diskRoomBytes: 40n * GiB,
			}),
			bases: [],
			workspaces: [],
			commands: [],
		};

		// First 4 GiB VM fits cleanly on idle 8 GiB ubu2.
		const p4 = create(PlacementSchema, { memoryEstimateBytes: 4n * GiB });
		const first = chooseCandidate(buildCandidates([ubu2], "cladefs", new Map()), p4, [], false, {
			waitForCapacity: false,
		});
		expect(first.chosen?.host).toBe("ubu2");

		// Second 4 GiB VM arriving before ubu2's next heartbeat sees the pending 4 GiB claim
		// and does NOT double-pack onto 8 GiB ubu2.
		const pending = new Map([["n-ubu2", { memoryBytes: 4n * GiB, diskBytes: 7n * GiB, count: 1 }]]);
		const secondCands = buildCandidates([ubu2], "cladefs", new Map(), undefined, 0n, pending);
		expect(secondCands[0].queued).toBe(1);
		const second = chooseCandidate(secondCands, p4, [], false, { waitForCapacity: false });
		expect(second.allBusy).toBe(true);
		expect(second.chosen).toBeUndefined();
	});

	it("floors running VM commands at DEFAULT_VM_MEMORY_ESTIMATE_BYTES so 8 GiB nodes never co-locate two VMs (#17013)", () => {
		const ubu2WithOneVm: NodeView = {
			node: { id: "ubu2", hostname: "ubu2", draining: false, drainReason: "" } as NodeView["node"],
			online: true,
			tunnelConnected: true,
			hb: create(HeartbeatRequestSchema, {
				resources: create(ResourcesSchema, {
					arch: "amd64",
					cpus: 8,
					memoryBytes: 8n * GiB + 100n * 1024n * 1024n, // 8.1 GiB
					runtimes: ["vm"],
				}),
				usage: {
					cpuBusy: 0.1,
					memoryUsedBytes: 1n * GiB,
					cpuPressure: 0,
				} as NonNullable<NodeView["hb"]>["usage"],
				reservedMemoryBytes: 0n,
			}),
			bases: [{ id: "base-1", project: "cladefs", state: BaseState.WARM } as NodeView["bases"][0]],
			workspaces: [],
			commands: [
				{
					id: "cmd-running-1",
					workspaceId: "ws-1",
					state: CommandState.RUNNING,
					memoryBytes: 300n * 1024n * 1024n, // 300 MiB during early checkout
					limits: { memoryLowBytes: 0n },
				},
			] as NodeView["commands"],
		};

		const cands = buildCandidates([ubu2WithOneVm], "cladefs", new Map());
		const cUbu2 = cands[0]!;
		// Running VM reserves at least 4 GiB even before heartbeat updates, leaving ~4.1 GiB free
		// (~3.7 GiB usable under FULL_RAM_FRAC 95%), so a second 4 GiB VM cannot co-locate on ubu2.
		expect(cUbu2.free).toBeLessThanOrEqual(4n * GiB + 100n * 1024n * 1024n);
		const p = create(PlacementSchema, { memoryEstimateBytes: DEFAULT_VM_MEMORY_ESTIMATE_BYTES });
		const picked = chooseCandidate(cands, p, [], true, { waitForCapacity: false });
		expect(picked.allBusy).toBe(true);
		expect(picked.chosen).toBeUndefined();
	});

	it("penalizes nodes whose older warm base has a newer failed freshen (#17067)", () => {
		const macStale: NodeView = {
			node: { id: "n-mac", hostname: "mac", draining: false, drainReason: "" } as NodeView["node"],
			online: true,
			tunnelConnected: true,
			hb: create(HeartbeatRequestSchema, {
				resources: create(ResourcesSchema, {
					arch: "arm64",
					cpus: 11,
					memoryBytes: 18n * GiB,
					runtimes: ["vm"],
				}),
				usage: { cpuBusy: 0, memoryUsedBytes: 2n * GiB, cpuPressure: 0 } as NonNullable<
					NodeView["hb"]
				>["usage"],
			}),
			bases: [
				{
					id: "cladefs-vm-old",
					project: "cladefs",
					state: BaseState.WARM,
					generation: 10,
				} as NodeView["bases"][0],
				{
					id: "cladefs-vm-failed",
					project: "cladefs",
					state: BaseState.FAILED,
					generation: 11,
				} as NodeView["bases"][0],
			],
			workspaces: [],
			commands: [],
		};
		const ubu1Fresh: NodeView = {
			node: {
				id: "n-ubu1",
				hostname: "ubu1",
				draining: false,
				drainReason: "",
			} as NodeView["node"],
			online: true,
			tunnelConnected: true,
			hb: create(HeartbeatRequestSchema, {
				resources: create(ResourcesSchema, {
					arch: "amd64",
					cpus: 16,
					memoryBytes: 24n * GiB,
					runtimes: ["vm"],
				}),
				usage: { cpuBusy: 0.4, memoryUsedBytes: 6n * GiB, cpuPressure: 0 } as NonNullable<
					NodeView["hb"]
				>["usage"],
			}),
			bases: [
				{
					id: "cladefs-vm-fresh",
					project: "cladefs",
					state: BaseState.WARM,
					generation: 20,
				} as NodeView["bases"][0],
			],
			workspaces: [],
			commands: [],
		};

		const cands = buildCandidates([macStale, ubu1Fresh], "cladefs", new Map());
		expect(cands[0]?.freshenFailed).toBe(true);
		expect(cands[1]?.freshenFailed).toBe(false);

		// Arch-agnostic placement must prefer fresh ubu1 over idle-but-stale mac.
		const picked = chooseCandidate(cands, undefined, [], false);
		expect(picked.chosen?.host).toBe("ubu1");

		// Explicit --arch arm64 still places on mac rather than failing.
		const arm64 = chooseCandidate(cands, create(PlacementSchema, { arch: "arm64" }), [], false);
		expect(arm64.chosen?.host).toBe("mac");
	});
});

describe("CI memory waits", () => {
	const big = vmNode({ running: 1, free: 5n << 30n });
	const small = vmNode({ host: "small", ram: 6n << 30n, free: 6n << 30n });
	function dispatch(
		queue: CIMemoryQueue,
		jobId: string,
		now: number,
		gib: number,
		nodes = [big, small],
	) {
		return chooseCandidate(
			nodes,
			create(PlacementSchema, { memoryEstimateBytes: BigInt(gib) << 30n }),
			[],
			false,
			{ ciWait: { queue, jobId, now } },
		);
	}
	it("lets a single-worker job age across retries without blocking other workers or interactive runs", () => {
		const queue = new CIMemoryQueue();
		for (const now of [0, 120000, 240000]) {
			expect(dispatch(queue, "old", now, 10).allBusy).toBe(true);
		}
		expect(dispatch(queue, "small", 299999, 2, [big]).chosen).toBe(big);
		const wait = dispatch(queue, "small", 300000, 2, [big]);
		expect(wait.allBusy).toBe(true);
		expect(wait.busyReasons?.join()).toContain("old");
		const spare = { ...big, free: big.ram };
		expect(dispatch(queue, "small", 300000, 2, [spare]).chosen).toBe(spare);
		const other = dispatch(queue, "small", 300001, 2);
		expect(other.chosen).toBe(small);
		expect(other.runnerUp).toBeUndefined();
		expect(
			chooseCandidate([big], create(PlacementSchema, { memoryEstimateBytes: 2n << 30n }), [], false)
				.chosen,
		).toBe(big);
		expect(dispatch(queue, "old", 310000, 10, [{ ...big, free: 14n << 30n }]).chosen?.host).toBe(
			"big",
		);

		expect(dispatch(queue, "small", 310001, 2, [big]).chosen).toBe(big);
	});
	it("keeps FIFO priority when two requests become runnable and expires abandoned waits", () => {
		const queue = new CIMemoryQueue();
		for (const now of [0, 120000, 240000]) {
			dispatch(queue, "first", now, 10);
			dispatch(queue, "second", now + 1, 9);
		}
		const idle = { ...big, free: big.ram };
		expect(dispatch(queue, "second", 310000, 9, [idle]).allBusy).toBe(true);
		expect(dispatch(queue, "first", 310001, 10, [idle]).chosen).toBe(idle);
		expect(dispatch(queue, "other", 500000, 2, [big]).chosen).toBe(big);
	});
	it("ages a flexible job on one worker and transfers its wait when that worker drops out", () => {
		const queue = new CIMemoryQueue();
		const larger = vmNode({ host: "larger", ram: 32n << 30n, free: 5n << 30n, running: 1 });
		for (const now of [0, 120000, 240000]) {
			expect(dispatch(queue, "old", now, 10, [larger, big]).allBusy).toBe(true);
		}
		expect(dispatch(queue, "new", 300000, 2, [big]).allBusy).toBe(true);
		expect(dispatch(queue, "new", 300001, 2, [big, larger]).chosen).toBe(larger);
		dispatch(queue, "old", 300002, 10, [larger]);
		expect(dispatch(queue, "new", 300003, 2, [larger]).allBusy).toBe(true);
		expect(dispatch(queue, "new", 300004, 2, [big]).chosen).toBe(big);
		queue.forget("old");
		expect(dispatch(queue, "new", 300005, 2, [larger]).chosen).toBe(larger);
	});
	it("leaves a worker below the projected memory ceiling available to smaller jobs", () => {
		const queue = new CIMemoryQueue();
		const tight = vmNode({ host: "tight", ram: 10n << 30n, free: 4n << 30n, running: 1 });
		for (const now of [0, 120000, 240000]) {
			dispatch(queue, "old", now, 10, [tight, big]);
		}
		expect(dispatch(queue, "small", 300000, 2, [tight, big]).chosen).toBe(tight);
		expect(dispatch(queue, "small", 300001, 2, [big]).allBusy).toBe(true);
	});
	it("waits when an idle worker lacks headroom and another can eventually fit the job", () => {
		const idle = vmNode({ host: "idle", free: 5n << 30n });
		expect(dispatch(new CIMemoryQueue(), "job", 0, 10, [idle, big]).allBusy).toBe(true);
	});
	it("never reserves for impossible or disconnected requests", () => {
		const queue = new CIMemoryQueue();
		for (const now of [0, 120000, 240000, 360000]) {
			dispatch(queue, "impossible", now, 20);
			dispatch(queue, "offline", now, 10, [{ ...big, tunnelConnected: false }]);
		}
		expect(dispatch(queue, "small", 360001, 2, [big]).chosen).toBe(big);
	});
	it("orders waiting CI jobs by their asking session's live priority (#20245)", () => {
		const priorities = new Map<string, number>([["urgent-sess", 20]]);
		const queue = new CIMemoryQueue((id) => priorities.get(id) ?? 0);
		const dispatchWithSession = (
			jobId: string,
			now: number,
			gb: number,
			sessionId: string,
			nodes = [big],
		) =>
			chooseCandidate(
				nodes,
				create(PlacementSchema, { memoryEstimateBytes: BigInt(gb) << 30n }),
				[],
				false,
				{ ciWait: { queue, jobId, now, sessionId } },
			);

		// A normal job has been waiting >5m on big; an urgent job still goes ahead of it.
		for (const now of [0, 120000, 240000, 310000]) {
			expect(dispatchWithSession("normal-old", now, 10, "plain-sess").allBusy).toBe(true);
		}
		expect(dispatchWithSession("urgent-small", 310001, 2, "urgent-sess").chosen).toBe(big);

		// An urgent job waiting for 10 GiB immediately reserves big against a normal 2 GiB job
		// (without waiting 5 minutes) and against scheduled CI (sessionId = "").
		expect(dispatchWithSession("urgent-big", 320000, 10, "urgent-sess").allBusy).toBe(true);
		expect(dispatchWithSession("normal-small", 320001, 2, "plain-sess").allBusy).toBe(true);
		expect(dispatchWithSession("sched-small", 320002, 2, "").allBusy).toBe(true);

		// Lowering the asking session's priority takes effect immediately (not copied).
		priorities.set("urgent-sess", 0);
		expect(dispatchWithSession("normal-small", 320003, 2, "plain-sess").allBusy).toBe(true); // still blocked by normal-old (>5m)
		queue.forget("normal-old");
		expect(dispatchWithSession("normal-small", 320004, 2, "plain-sess").chosen).toBe(big);
	});
});

describe("deterministic setup-step base failures (#19034)", () => {
	function makeNode(
		id: string,
		arch: string,
		cpus: number,
		ramGiB: bigint,
		bases: ReturnType<typeof create<typeof BaseSchema>>[],
	): NodeView {
		return {
			node: create(NodeSchema, { id, hostname: id, online: true }),
			online: true,
			tunnelConnected: true,
			hb: create(HeartbeatRequestSchema, {
				resources: create(ResourcesSchema, {
					os: "linux",
					arch,
					cpus,
					memoryBytes: ramGiB * GiB,
					runtimes: ["vm"],
				}),
				usage: create(NodeUsageSchema, { cpuBusy: 0.1, memoryUsedBytes: 2n * GiB }),
			}),
			bases,
			workspaces: [],
			commands: [],
		};
	}

	function failedStepBase(id: string, failureReason: string) {
		return create(BaseSchema, {
			id,
			project: "cladefs",
			generation: 10,
			state: BaseState.FAILED,
			cold: true,
			runtime: "vm",
			failureReason,
			steps: [
				create(AppliedStepSchema, { name: "cladefs/010-host-packages", ran: true, ok: true }),
				create(AppliedStepSchema, { name: "cladefs/160-bazel-build", ran: true, ok: false }),
			],
		});
	}

	it("does not cascade cold builds to smaller peers after a deterministic setup-step failure when all peers are cold", () => {
		const vultr = makeNode("vultr", "amd64", 48, 168n, [
			failedStepBase("cladefs-vm-98c1744c", "step cladefs/160-bazel-build exited 1"),
		]);
		const ubu1 = makeNode("ubu1", "amd64", 16, 18n, []);
		const ubu2 = makeNode("ubu2", "amd64", 8, 8n, []);

		const cs = buildCandidates([vultr, ubu1, ubu2], "cladefs", new Map());
		expect(cs.find((c) => c.host === "vultr")?.broken).toBe(false);
		expect(cs.find((c) => c.host === "ubu1")?.broken).toBe(false);
		expect(cs.find((c) => c.host === "ubu2")?.broken).toBe(false);

		const dec = chooseCandidate(
			cs,
			create(PlacementSchema, { arch: "amd64", memoryEstimateBytes: 4n * GiB }),
			[],
			true,
		);
		expect(dec.chosen?.host).toBe("vultr");
	});

	it("still marks a node broken when its base failed due to OOM, timeout, or non-step infrastructure error", () => {
		for (const bad of [
			failedStepBase(
				"cladefs-vm-oom",
				"step cladefs/160-bazel-build: its VM was killed by the host's OOM killer",
			),
			failedStepBase(
				"cladefs-vm-timeout",
				"step cladefs/160-bazel-build: its hard time limit of 30m0s passed",
			),
			create(BaseSchema, {
				id: "cladefs-vm-boot",
				project: "cladefs",
				generation: 10,
				state: BaseState.FAILED,
				cold: true,
				runtime: "vm",
				failureReason: "timed out waiting for hotbed-guestd",
			}),
		]) {
			const vultr = makeNode("vultr", "amd64", 48, 168n, [bad]);
			const ubu1 = makeNode("ubu1", "amd64", 16, 18n, []);
			const cs = buildCandidates([vultr, ubu1], "cladefs", new Map());
			expect(cs.find((c) => c.host === "vultr")?.broken).toBe(true);
			expect(cs.find((c) => c.host === "ubu1")?.broken).toBe(false);
			const dec = chooseCandidate(
				cs,
				create(PlacementSchema, { arch: "amd64", memoryEstimateBytes: 4n * GiB }),
				[],
				true,
			);
			expect(dec.chosen?.host).toBe("ubu1");
		}
	});

	it("keeps broken=true on a step-failed cold node when a same-arch peer is warm", () => {
		const warmBase = create(BaseSchema, {
			id: "cladefs-vm-warm",
			project: "cladefs",
			generation: 10,
			state: BaseState.WARM,
			runtime: "vm",
		});
		const vultr = makeNode("vultr", "amd64", 48, 168n, [warmBase]);
		const ubu1 = makeNode("ubu1", "amd64", 16, 18n, [
			failedStepBase("cladefs-vm-fail", "step cladefs/160-bazel-build exited 1"),
		]);
		const cs = buildCandidates([vultr, ubu1], "cladefs", new Map());
		expect(cs.find((c) => c.host === "vultr")?.warm).toBe(true);
		expect(cs.find((c) => c.host === "ubu1")?.broken).toBe(true);
	});

	it("marks all cold peers of a step-failed arch equally broken when another arch is warm", () => {
		const warmBase = create(BaseSchema, {
			id: "cladefs-vm-warm",
			project: "cladefs",
			generation: 10,
			state: BaseState.WARM,
			runtime: "vm",
		});
		const amd = makeNode("vultr", "amd64", 48, 168n, [warmBase]);
		const macBig = makeNode("mac-big", "arm64", 16, 64n, [
			failedStepBase("cladefs-vm-arm", "step cladefs/160-bazel-build exited 1"),
		]);
		const macSmall = makeNode("mac-small", "arm64", 8, 32n, []);
		const cs = buildCandidates([amd, macBig, macSmall], "cladefs", new Map());
		expect(cs.find((c) => c.host === "mac-big")?.broken).toBe(true);
		expect(cs.find((c) => c.host === "mac-small")?.broken).toBe(true);

		// Explicit --arch arm64 still prefers mac-big over mac-small instead of cascading.
		const armOnly = chooseCandidate(
			cs,
			create(PlacementSchema, { arch: "arm64", memoryEstimateBytes: 4n * GiB }),
			[],
			true,
			{ waitForCapacity: false },
		);
		expect(armOnly.chosen?.host).toBe("mac-big");
	});
});

describe("scheduled CI interactive headroom (#19101)", () => {
	it("reserves 12 GiB interactive headroom on the last available node for scheduled CI without blocking interactive or PR runs", () => {
		const vultrFull = vmNode({ host: "vultr", ram: 168n * GiB, free: 2n * GiB, running: 10 });
		const ubu2Full = vmNode({ host: "ubu2", ram: 8n * GiB, free: 1n * GiB, running: 1 });
		const ubu1Free = vmNode({ host: "ubu1", ram: 19n * GiB, free: 16n * GiB, running: 0 });
		const fleet = [vultrFull, ubu2Full, ubu1Free];
		const queue = new CIMemoryQueue();

		// Scheduled CI needing 8 GiB would drop ubu1 below 12 GiB headroom (leaving 0 nodes >= 12 GiB).
		const sched = chooseCandidate(
			fleet,
			create(PlacementSchema, { memoryEstimateBytes: 8n * GiB }),
			[],
			false,
			{ ciWait: { queue, jobId: "hunt/hostile-1", now: 0, scheduled: true } },
		);
		expect(sched.allBusy).toBe(true);
		expect(sched.busyReasons?.join("\n")).toContain(
			"reserving 12.0 GiB interactive headroom from scheduled CI",
		);

		// A scheduled job held back for headroom must not reserve ubu1 against PRs or interactive runs.
		const pr = chooseCandidate(
			fleet,
			create(PlacementSchema, { memoryEstimateBytes: 8n * GiB }),
			[],
			false,
			{ ciWait: { queue, jobId: "pr/test", now: 6 * 60_000, scheduled: false } },
		);
		expect(pr.chosen?.host).toBe("ubu1");

		const interactive = chooseCandidate(
			fleet,
			create(PlacementSchema, { memoryEstimateBytes: 8n * GiB }),
			[],
			false,
		);
		expect(interactive.chosen?.host).toBe("ubu1");
	});

	it("enforces per-node 25% headroom on large nodes so scheduled CI cannot overbook them even when another node has headroom (#19191)", () => {
		// 168 GiB host requires 42 GiB (25%) free from scheduled CI so post-launch
		// VM RSS growth cannot pack it to 0 B free even while another node has headroom.
		const vultrHigh = vmNode({
			host: "vultr",
			ram: 168n * GiB,
			free: 48n * GiB, // usable room under FULL_RAM_FRAC (0.95) is ~39.6 GiB (< 42 GiB)
			running: 8,
		});
		const ubu1Busy = vmNode({
			host: "ubu1",
			ram: 19n * GiB,
			free: 12n * GiB, // usable room ~11.05 GiB; 8 GiB job leaves ~3.05 GiB (< 4.75 GiB 25% floor)
			running: 1,
		});
		const queue = new CIMemoryQueue();

		// Both nodes are held back at their own 25% headroom floors (42 GiB on vultr, 4.75 GiB on ubu1).
		const bothHeld = chooseCandidate(
			[vultrHigh, ubu1Busy],
			create(PlacementSchema, { memoryEstimateBytes: 8n * GiB }),
			[],
			false,
			{ ciWait: { queue, jobId: "hunt/hostile-2", now: 0, scheduled: true } },
		);
		expect(bothHeld.allBusy).toBe(true);
		expect(bothHeld.busyReasons?.join("\n")).toContain(
			"vultr: reserving 42.0 GiB interactive headroom from scheduled CI",
		);
		expect(bothHeld.busyReasons?.join("\n")).toContain(
			"ubu1: reserving 4.8 GiB interactive headroom from scheduled CI",
		);

		// Once vultr has enough room to stay >= 42 GiB after the 8 GiB job (60 GiB free -> 51.6 GiB usable -> 43.6 GiB left),
		// scheduled CI places on vultr while ubu1 remains protected.
		const vultrRoomy = vmNode({
			host: "vultr",
			ram: 168n * GiB,
			free: 60n * GiB,
			running: 6,
		});
		const sched = chooseCandidate(
			[vultrRoomy, ubu1Busy],
			create(PlacementSchema, { memoryEstimateBytes: 8n * GiB }),
			[],
			false,
			{ ciWait: { queue, jobId: "hunt/hostile-3", now: 0, scheduled: true } },
		);
		expect(sched.chosen?.host).toBe("vultr");
	});

	it("scales headroom to 25% on a single small node and never deadlocks an oversized solo job when idle", () => {
		const queue = new CIMemoryQueue();
		// 8 GiB solo node -> headroom is 2 GiB (25%).
		const soloIdle = vmNode({ host: "solo", ram: 8n * GiB, free: 8n * GiB, running: 0 });

		// Oversized 7 GiB scheduled job still runs solo when the single node is completely idle.
		const bigSolo = chooseCandidate(
			[soloIdle],
			create(PlacementSchema, { memoryEstimateBytes: 7n * GiB }),
			[],
			false,
			{ ciWait: { queue, jobId: "hunt/big", now: 0, scheduled: true } },
		);
		expect(bigSolo.chosen?.host).toBe("solo");

		// Once 4 GiB is running (leaving 4 GiB free), a second 3 GiB scheduled job would drop free below 2 GiB.
		const soloHalf = vmNode({ host: "solo", ram: 8n * GiB, free: 4n * GiB, running: 1 });
		const second = chooseCandidate(
			[soloHalf],
			create(PlacementSchema, { memoryEstimateBytes: 3n * GiB }),
			[],
			false,
			{ ciWait: { queue, jobId: "hunt/second", now: 0, scheduled: true } },
		);
		expect(second.allBusy).toBe(true);
		expect(second.busyReasons?.join("\n")).toContain(
			"reserving 2.0 GiB interactive headroom from scheduled CI",
		);
	});

	it("keeps at least one 4 GiB interactive VM slot free on small VM nodes in a multi-node cluster", () => {
		const queue = new CIMemoryQueue();
		// vultr has 35 GiB free (>= 12 GiB cluster headroom, < 42 GiB per-node 25% floor),
		// while 8 GiB ubu2 is idle (7.6 GiB usable). A 4.5 GiB scheduled VM must NOT spill
		// onto ubu2 and leave only 3.1 GiB (< 4 GiB default interactive VM slot).
		const vultrNearCap = vmNode({ host: "vultr", ram: 168n * GiB, free: 35n * GiB, running: 7 });
		const ubu2Idle = vmNode({ host: "ubu2", ram: 8n * GiB, free: 8n * GiB, running: 0 });
		const fleet = [vultrNearCap, ubu2Idle];

		const sched = chooseCandidate(
			fleet,
			create(PlacementSchema, { memoryEstimateBytes: 4n * GiB + 512n * (1n << 20n) }),
			[],
			false,
			{ ciWait: { queue, jobId: "hunt/cladefsd-3", now: 0, scheduled: true } },
		);
		expect(sched.allBusy).toBe(true);
		expect(sched.busyReasons?.join("\n")).toContain(
			"ubu2: reserving 4.0 GiB interactive headroom from scheduled CI",
		);

		// Interactive runs and PR checks can still use ubu2 freely.
		const interactive = chooseCandidate(
			fleet,
			create(PlacementSchema, { memoryEstimateBytes: 4n * GiB }),
			[],
			false,
		);
		expect(interactive.chosen?.host).toBeDefined();

		const prOnUbu2 = chooseCandidate(
			[ubu2Idle, vmNode({ host: "vultr", ram: 168n * GiB, free: 2n * GiB, running: 10 })],
			create(PlacementSchema, { memoryEstimateBytes: 4n * GiB }),
			[],
			false,
			{ ciWait: { queue, jobId: "pr/test", now: 0, scheduled: false } },
		);
		expect(prOnUbu2.chosen?.host).toBe("ubu2");
	});
});

describe("syncing workspace placement reservations (#19275)", () => {
	const GiB = 1024n * 1024n * 1024n;

	function mkVmView(
		id: string,
		hostname: string,
		cpus: number,
		ramGiB: bigint,
		opts?: {
			usedGiB?: bigint;
			cpuBusy?: number;
			workspaces?: NodeView["workspaces"];
			commands?: NodeView["commands"];
		},
	): NodeView {
		return {
			node: create(NodeSchema, { id, hostname, online: true }),
			online: true,
			tunnelConnected: true,
			hb: create(HeartbeatRequestSchema, {
				resources: create(ResourcesSchema, {
					arch: "amd64",
					os: "linux",
					cpus,
					memoryBytes: ramGiB * GiB,
					runtimes: ["vm"],
				}),
				usage: create(NodeUsageSchema, {
					cpuBusy: opts?.cpuBusy ?? 0,
					memoryUsedBytes: (opts?.usedGiB ?? 0n) * GiB,
				}),
			}),
			bases: [create(BaseSchema, { id: `${id}-base`, project: "cladefs", state: BaseState.WARM })],
			workspaces: opts?.workspaces ?? [],
			commands: opts?.commands ?? [],
		};
	}

	function mkCtrl(nowRef: { ms: number }, store: object = {}): ControllerContext {
		return new ControllerContext({
			store: store as never,
			commands: {} as never,
			workers: {} as never,
			tunnel: { isConnected: () => true } as never,
			builds: {} as never,
			waitUntil: () => {},
			clusterId: "test",
			controllerName: "test",
			nowFn: () => nowRef.ms,
		});
	}

	it("pins pendingNodeClaims across Sync past the 15s create bridge so a concurrent fork spreads to an idle peer (#19275)", () => {
		const clock = { ms: 1_000_000 };
		const ctrl = mkCtrl(clock);
		const ubu1 = mkVmView("n-ubu1", "ubu1", 16, 20n, {
			cpuBusy: 0.03,
			usedGiB: 2n,
			workspaces: [
				create(WorkspaceSchema, {
					id: "ihaxyj34",
					state: WorkspaceState.IDLE,
					reason: "syncing cladefs",
				}),
			],
		});
		const ubu2 = mkVmView("n-ubu2", "ubu2", 8, 8n, { cpuBusy: 0.005, usedGiB: 0n });
		const vultr = mkVmView("n-vultr", "vultr", 48, 168n, { cpuBusy: 0.65, usedGiB: 40n });
		const views = [ubu1, ubu2, vultr];

		// Workspace ihaxyj34 (--mem 8G) is created on ubu1, finishes CreateWorkspace in 2s,
		// and enters Sync.
		ctrl.markCreatingWS("ihaxyj34", "vm", "fresh-goat");
		ctrl.reserveNodeClaim("ihaxyj34", "n-ubu1", 8n * GiB, 0n, clock.ms);
		clock.ms += 2_000;
		ctrl.unmarkCreatingWS("ihaxyj34");
		const endSync = ctrl.beginWorkspaceSync("ihaxyj34", "n-ubu1");

		// 28 seconds later (well past the 15s post-create bridge), ihaxyj34 is still syncing
		// on ubu1 when a second --mem 4G --fork arrives.
		clock.ms += 26_000;
		const pending = ctrl.pendingNodeResources(views, clock.ms);
		expect(pending.get("n-ubu1")?.memoryBytes).toBe(8n * GiB);
		expect(pending.get("n-ubu1")?.count).toBe(1);

		const cands = buildCandidates(views, "cladefs", new Map(), undefined, 0n, pending);
		const cUbu1 = cands.find((c) => c.host === "ubu1")!;
		// Deduplicated against nv.workspaces so ihaxyj34 is counted once, not twice.
		expect(cUbu1.queued).toBe(1);
		expect(cUbu1.free).toBe(10n * GiB);

		const picked = chooseCandidate(
			cands,
			create(PlacementSchema, { memoryEstimateBytes: 4n * GiB }),
			[],
			true,
			{ waitForCapacity: true },
		);
		expect(picked.chosen?.host).toBe("ubu2");

		// Completing Sync refreshes a 15s post-sync bridge until RunCommand arrives.
		endSync(true);
		clock.ms += 10_000;
		expect(ctrl.pendingNodeResources(views, clock.ms).get("n-ubu1")?.memoryBytes).toBe(8n * GiB);

		// Past the 15s post-sync bridge with no command, the claim expires cleanly.
		clock.ms += 6_000;
		expect(ctrl.pendingNodeResources(views, clock.ms).has("n-ubu1")).toBe(false);
	});

	it("releases pendingNodeClaims on failed Sync and keeps claims when nv.commands only holds finished commands", () => {
		const clock = { ms: 2_000_000 };
		const ctrl = mkCtrl(clock);

		// A reused workspace with a prior SUCCEEDED command still in nv.commands must NOT
		// prematurely clear the new pendingNodeClaim before the next RunCommand starts.
		const finishedCmd = create(CommandSchema, {
			id: "cmd-old",
			workspaceId: "ws-reuse",
			state: CommandState.SUCCEEDED,
		});
		const ubu1Finished = mkVmView("n-ubu1", "ubu1", 16, 20n, { commands: [finishedCmd] });
		ctrl.reserveNodeClaim("ws-reuse", "n-ubu1", 8n * GiB, 0n, clock.ms, 15_000);
		expect(ctrl.pendingNodeResources([ubu1Finished], clock.ms).get("n-ubu1")?.memoryBytes).toBe(
			8n * GiB,
		);

		// Once a live RUNNING command for ws-reuse appears in nv.commands, the claim hands off.
		const runningCmd = create(CommandSchema, {
			id: "cmd-new",
			workspaceId: "ws-reuse",
			state: CommandState.RUNNING,
		});
		const ubu1Running = mkVmView("n-ubu1", "ubu1", 16, 20n, {
			commands: [finishedCmd, runningCmd],
		});
		expect(ctrl.pendingNodeResources([ubu1Running], clock.ms).has("n-ubu1")).toBe(false);

		// A failed Sync drops the pending claim immediately rather than holding ghost RAM.
		ctrl.reserveNodeClaim("ws-fail", "n-ubu1", 8n * GiB, 0n, clock.ms, 15_000);
		const endFail = ctrl.beginWorkspaceSync("ws-fail", "n-ubu1");
		clock.ms += 5_000;
		endFail(false);
		expect(ctrl.pendingNodeResources([ubu1Finished], clock.ms).has("n-ubu1")).toBe(false);

		// Direct Sync on an unclaimed VM workspace still reserves DEFAULT_VM_MEMORY_ESTIMATE_BYTES.
		const endDirect = ctrl.beginWorkspaceSync("ws-direct", "n-ubu1");
		const directPending = ctrl.pendingNodeResources([ubu1Finished], clock.ms).get("n-ubu1");
		expect(directPending?.count).toBe(1);
		expect(directPending?.memoryBytes).toBe(DEFAULT_VM_MEMORY_ESTIMATE_BYTES);
		endDirect(true);
		expect(ctrl.pendingNodeResources([ubu1Finished], clock.ms).has("n-ubu1")).toBe(false);
	});

	it("leaves out the queued commands that the run goes before", () => {
		const queuedCmd = (sessionId: string) =>
			create(CommandSchema, {
				id: `cmd-${sessionId}`,
				workspaceId: `ws-${sessionId}`,
				sessionId,
				state: CommandState.QUEUED,
				limits: { memoryLowBytes: 5n * GiB },
			});
		const view = mkVmView("n-ubu1", "ubu1", 16, 20n, {
			commands: [queuedCmd("plain"), queuedCmd("raised")],
		});
		const candidate = (goesBefore?: (cmd: { sessionId: string }) => boolean) =>
			buildCandidates(
				[view],
				"cladefs",
				new Map(),
				undefined,
				0n,
				undefined,
				undefined,
				goesBefore,
			)[0];
		expect(candidate()).toMatchObject({ free: 10n * GiB, queued: 2 });
		expect(candidate((cmd) => cmd.sessionId === "plain")).toMatchObject({
			free: 15n * GiB,
			queued: 1,
		});
		// So a run too large to share the only node has it once nothing but
		// commands it goes before are left there, which wait for it in turn.
		const large = create(PlacementSchema, { memoryEstimateBytes: 19n * GiB + GiB / 2n });
		const choose = (c: ReturnType<typeof candidate>) =>
			chooseCandidate([c], large, [], true, { waitForCapacity: true });
		expect(choose(candidate()).fullHosts).toEqual(["ubu1"]);
		expect(choose(candidate(() => true)).chosen?.host).toBe("ubu1");
	});

	it("tells a node which runs to keep room for: who waits, and who is placed but not there yet", () => {
		const clock = { ms: 3_000_000 };
		const ctrl = mkCtrl(clock);
		const priorities = new Map<string, number>();
		const sessionOf: Record<string, string> = { "ws-raised": "raised", "ws-plain": "plain" };
		Object.assign(ctrl.store, {
			sessions: { priorities: () => priorities },
			workspaces: {
				isLive: (id: string) => id in sessionOf,
				get: (id: string) => ({ session: sessionOf[id] }),
			},
		});
		let commands: ReturnType<typeof create<typeof CommandSchema>>[] = [];
		ctrl.readonlyViews = () => [
			mkVmView("n-ubu1", "ubu1", 16, 20n, { commands }),
			mkVmView("n-ubu2", "ubu2", 8, 8n, {}),
		];
		const kept = (node: string) =>
			ctrl.keptRooms(node).map((r) => [r.sessionId, r.priority, r.memoryBytes]);

		const turn = ctrl.capacityWaiters.turn();
		turn.wait({ session: "raised", arch: "", hosts: ["ubu1"], untilMs: clock.ms + 60_000 });
		expect(kept("n-ubu1")).toEqual([]); // every session is at 0
		priorities.set("raised", 10);
		expect(kept("n-ubu1")).toEqual([["raised", 10, 0n]]);
		expect(kept("n-ubu2")).toEqual([]);

		// Placed, its room is kept until its command is there.
		ctrl.reserveNodeClaim("ws-raised", "n-ubu1", 8n * GiB, 0n, clock.ms);
		turn.done("raised");
		expect(kept("n-ubu1")).toEqual([["raised", 10, 8n * GiB]]);
		commands = [
			create(CommandSchema, { id: "c1", workspaceId: "ws-raised", state: CommandState.QUEUED }),
		];
		expect(kept("n-ubu1")).toEqual([]);
	});

	it("goes on keeping room for a raised session's run after a restart, until its client asks again (#20327)", () => {
		const values = new Map<string, string>();
		const start = () => {
			const ctrl = mkCtrl(
				{ ms: 3_000_000 },
				{
					meta: {
						get: (key: string) => values.get(key) ?? null,
						set: (key: string, value: string) => void values.set(key, value),
					},
					sessions: { priorities: () => new Map([["raised", 10]]) },
				},
			);
			ctrl.readonlyViews = () => [mkVmView("n-ubu1", "ubu1", 16, 20n, {})];
			return ctrl;
		};
		const wait = { session: "raised", arch: "", hosts: ["ubu1"], untilMs: 3_060_000 };
		start().capacityWaiters.turn().wait(wait);
		expect(start().keptRooms("n-ubu1")).toMatchObject([{ sessionId: "raised", priority: 10 }]);
	});

	it("accounts for syncing workspaces from nv.workspaces without double-counting live commands or base R2 uploads", () => {
		const ubu1 = mkVmView("n-ubu1", "ubu1", 16, 20n, {
			workspaces: [
				// Syncing checkout with no live command and no pending claim (e.g. after DO restart).
				create(WorkspaceSchema, {
					id: "ws-syncing",
					state: WorkspaceState.IDLE,
					reason: "syncing cladefs",
				}),
				// Base R2 upload on a PREPARING workspace is NOT counted as a checkout sync.
				create(WorkspaceSchema, {
					id: "ws-base-sync",
					state: WorkspaceState.PREPARING,
					reason: "syncing base cladefs-vm-1 to R2",
				}),
				// Workspace already running a command is not double-counted.
				create(WorkspaceSchema, {
					id: "ws-running",
					state: WorkspaceState.ACTIVE,
					reason: "syncing cladefs",
				}),
			],
			commands: [
				create(CommandSchema, {
					id: "cmd-1",
					workspaceId: "ws-running",
					state: CommandState.RUNNING,
				}),
			],
		});

		const [c] = buildCandidates([ubu1], "cladefs", new Map());
		expect(c.running).toBe(1);
		expect(c.queued).toBe(1);
		// 20 GiB - 4 GiB (ws-running vmFloor) - 4 GiB (ws-syncing vmFloor) = 12 GiB.
		expect(c.free).toBe(12n * GiB);
	});

	it("reads live heartbeat command memory on ReadonlyNodeView without mutating cached protos", () => {
		const cachedCmd = create(CommandSchema, {
			id: "cmd-live",
			workspaceId: "ws-live",
			state: CommandState.RUNNING,
			memoryBytes: 0n,
		});
		const cachedWs = create(WorkspaceSchema, {
			id: "ws-live",
			state: WorkspaceState.ACTIVE,
		});
		const ubu1 = mkVmView("n-ubu1", "ubu1", 16, 20n, {
			workspaces: [cachedWs],
			commands: [cachedCmd],
		});
		ubu1.hb!.commands = [
			create(CommandUsageSchema, {
				id: "cmd-live",
				cpuCores: 2.5,
				memoryBytes: 12n * GiB,
			}),
		];
		ubu1.hb!.workspaces = [
			create(WorkspaceUsageSchema, {
				id: "ws-live",
				exclusiveBytes: 3n * GiB,
				sharedBytes: 1n * GiB,
			}),
		];

		const [c] = buildCandidates([ubu1], "cladefs", new Map());
		expect(c.running).toBe(1);
		// 20 GiB - 12 GiB live heartbeat command RSS = 8 GiB free.
		expect(c.free).toBe(8n * GiB);
		// Cached command proto must remain untouched.
		expect(cachedCmd.memoryBytes).toBe(0n);

		const hydratedWs = hydrateWorkspaceView(cachedWs, ubu1, "cladefs");
		expect(hydratedWs.node).toBe("ubu1");
		expect(hydratedWs.project).toBe("cladefs");
		expect(hydratedWs.exclusiveBytes).toBe(3n * GiB);
		expect(hydratedWs.sharedBytes).toBe(1n * GiB);
		expect(cachedWs.node).toBe("");
		expect(cachedWs.project).toBe("");
		expect(cachedWs.exclusiveBytes).toBe(0n);

		const hydratedCmd = hydrateCommandView(cachedCmd, ubu1, "cladefs");
		expect(hydratedCmd.project).toBe("cladefs");
		expect(hydratedCmd.cpuCores).toBe(2.5);
		expect(hydratedCmd.memoryBytes).toBe(12n * GiB);
		expect(cachedCmd.project).toBe("");
		expect(cachedCmd.memoryBytes).toBe(0n);
	});

	it("scores soft-sticky movable workspaces without base penalties and allows --no-sync moves", () => {
		const ubu2 = mkVmView("n-ubu2", "ubu2", 8, 8n, {
			workspaces: [
				create(WorkspaceSchema, {
					id: "ws-mobile",
					state: WorkspaceState.IDLE,
					runtime: "vm",
				}),
			],
		});
		ubu2.hb!.resources!.capabilities = ["move"];
		ubu2.hb!.usage!.cpuBusy = 0.85;

		// Target node has NO warm base of the project (cold), yet receiving an
		// existing CladeFS workspace skips COLD_COST and keeps only MOVE_COST.
		const vultr = mkVmView("n-vultr", "vultr", 48, 168n);
		vultr.hb!.resources!.capabilities = ["move"];
		vultr.bases = [];

		const movable = [
			{
				wsId: "ws-mobile",
				sourceNodeId: "n-ubu2",
				sourceHost: "ubu2",
				arch: "amd64",
				os: "linux",
				runtime: "vm" as const,
				sourceSite: "",
			},
		];
		const mine = new Map([["n-ubu2", { id: "ws-mobile", state: WorkspaceState.IDLE }]]);
		const cs = buildCandidates([ubu2, vultr], "cladefs", mine, undefined, 0n, undefined, movable);
		const vultrCand = cs.find((c) => c.host === "vultr")!;
		expect(vultrCand.moveFrom?.wsId).toBe("ws-mobile");
		const parts = candidateParts(vultrCand);
		expect(
			parts.some((pt) => pt.name === "move" && pt.detail.includes("will move workspace ws-mobile")),
		).toBe(true);
		expect(parts.some((pt) => pt.name === "cold")).toBe(false);

		// Even with syncs=false (--no-sync), a busy source moves the idle workspace
		// to vultr (and never races a runnerUp for a single movable workspace).
		const res = chooseCandidate(cs, undefined, [], false, { waitForCapacity: false });
		expect(res.chosen?.host).toBe("vultr");
		expect(res.chosen?.moveFrom?.wsId).toBe("ws-mobile");
		expect(res.runnerUp).toBeUndefined();

		// What runs nothing moves to a node that cannot go on with a running VM.
		vultr.hb!.cladefsIncarnation = 7n;
		expect(
			migrationTargetUnfit(vultr, {
				sourceNodeId: "n-ubu2",
				runtime: "vm",
				arch: "amd64",
				os: "linux",
				live: false,
			}),
		).toBe("");
		expect(
			migrationTargetUnfit(vultr, {
				sourceNodeId: "n-ubu2",
				runtime: "vm",
				arch: "amd64",
				os: "linux",
				live: true,
			}),
		).toContain("does not support workspace migration");
	});

	it("applies soft cross-site and recent-move hysteresis to prevent WAN ping-pong while still shedding full nodes", () => {
		const vultr = mkVmView("n-vultr", "vultr-ord-b92f", 48, 168n, {
			workspaces: [
				create(WorkspaceSchema, {
					id: "ws-dcn",
					state: WorkspaceState.IDLE,
					runtime: "vm",
				}),
			],
		});
		vultr.hb!.resources!.capabilities = ["move"];
		vultr.hb!.cladefsPeerSite = "vultr-ord";
		vultr.hb!.usage!.cpuBusy = 0.85;

		const ubu1 = mkVmView("n-ubu1", "ubu1", 16, 18n);
		ubu1.hb!.resources!.capabilities = ["move"];
		ubu1.hb!.cladefsPeerSite = "home-lan";
		ubu1.hb!.usage!.cpuBusy = 0.3;

		const ubu2 = mkVmView("n-ubu2", "ubu2", 8, 8n);
		ubu2.hb!.resources!.capabilities = ["move"];
		ubu2.hb!.cladefsPeerSite = "home-lan";
		ubu2.hb!.usage!.cpuBusy = 0.05;

		// 1. Cross-site move (vultr-ord -> home-lan) carries cross-site cost so mild
		//    CPU differences keep the workspace warm on vultr-ord-b92f.
		const movableCrossSite = [
			{
				wsId: "ws-dcn",
				sourceNodeId: "n-vultr",
				sourceHost: "vultr-ord-b92f",
				arch: "amd64",
				os: "linux",
				runtime: "vm" as const,
				sourceSite: "vultr-ord",
			},
		];
		const mineVultr = new Map([["n-vultr", { id: "ws-dcn", state: WorkspaceState.IDLE }]]);
		const csCross = buildCandidates(
			[vultr, ubu1],
			"cladefs",
			mineVultr,
			undefined,
			0n,
			undefined,
			movableCrossSite,
		);
		const ubu1Cand = csCross.find((c) => c.host === "ubu1")!;
		expect(candidateParts(ubu1Cand).some((pt) => pt.name === "cross-site")).toBe(true);
		expect(
			chooseCandidate(csCross, undefined, [], true, { waitForCapacity: false }).chosen?.host,
		).toBe("vultr-ord-b92f");

		// 2. When vultr is genuinely memory-full (+1.00), cross-site migration still happens.
		vultr.hb!.usage!.memoryUsedBytes = 166n << 30n;
		const csFull = buildCandidates(
			[vultr, ubu1],
			"cladefs",
			mineVultr,
			undefined,
			0n,
			undefined,
			movableCrossSite,
		);
		expect(
			chooseCandidate(csFull, undefined, [], true, { waitForCapacity: false }).chosen?.host,
		).toBe("ubu1");
		vultr.hb!.usage!.memoryUsedBytes = 0n;

		// 3. Same-site LAN move (home-lan -> home-lan) adds NO cross-site cost.
		const ubu1WithWs = mkVmView("n-ubu1", "ubu1", 16, 18n, {
			workspaces: [
				create(WorkspaceSchema, {
					id: "ws-lan",
					state: WorkspaceState.IDLE,
					runtime: "vm",
				}),
			],
		});
		ubu1WithWs.hb!.resources!.capabilities = ["move"];
		ubu1WithWs.hb!.cladefsPeerSite = "home-lan";
		ubu1WithWs.hb!.usage!.cpuBusy = 0.9;
		const movableSameSite = [
			{
				wsId: "ws-lan",
				sourceNodeId: "n-ubu1",
				sourceHost: "ubu1",
				arch: "amd64",
				os: "linux",
				runtime: "vm" as const,
				sourceSite: "home-lan",
			},
		];
		const mineUbu1 = new Map([["n-ubu1", { id: "ws-lan", state: WorkspaceState.IDLE }]]);
		const csSame = buildCandidates(
			[ubu1WithWs, ubu2],
			"cladefs",
			mineUbu1,
			undefined,
			0n,
			undefined,
			movableSameSite,
		);
		const ubu2Cand = csSame.find((c) => c.host === "ubu2")!;
		expect(candidateParts(ubu2Cand).some((pt) => pt.name === "cross-site")).toBe(false);
		expect(
			chooseCandidate(csSame, undefined, [], true, { waitForCapacity: false }).chosen?.host,
		).toBe("ubu2");

		// 4. Recent-move cooldown prevents immediate ping-pong on mild load swings,
		//    while still allowing moves when the source node is ruled out by --vm-cpus.
		const movableRecent = [{ ...movableSameSite[0]!, recentlyMoved: true }];
		const csRecent = buildCandidates(
			[ubu1WithWs, ubu2],
			"cladefs",
			mineUbu1,
			undefined,
			0n,
			undefined,
			movableRecent,
		);
		const ubu2Recent = csRecent.find((c) => c.host === "ubu2")!;
		expect(candidateParts(ubu2Recent).some((pt) => pt.name === "recent-move")).toBe(true);
		expect(
			chooseCandidate(csRecent, undefined, [], true, { waitForCapacity: false }).chosen?.host,
		).toBe("ubu1");
		const csRecentForced = buildCandidates(
			[ubu1WithWs, vultr],
			"cladefs",
			mineUbu1,
			undefined,
			0n,
			undefined,
			movableRecent,
		);
		const bigPlacement = create(PlacementSchema, { vmCpus: 32 });
		expect(
			chooseCandidate(csRecentForced, bigPlacement, [], true, { waitForCapacity: false }).chosen
				?.host,
		).toBe("vultr-ord-b92f");
	});
});

describe("reserved nodes", () => {
	const reserved = (over: Partial<Candidate> = {}): Candidate => {
		const c = vmNode({ host: "aws", cpus: 64, ...over });
		c.view.node.reserved = true;
		return c;
	};

	it("take only the runs that name them, whatever they have to offer", () => {
		const cs = [vmNode({ warm: false, cpuBusy: 1 }), reserved()];
		expect(chooseCandidate(cs, undefined, [], true).chosen?.host).toBe("big");
		const named = create(PlacementSchema, { node: "aws" });
		expect(chooseCandidate(cs, named, [], true).chosen?.host).toBe("aws");
	});

	it("do not keep a session whose workspace is there: its next run names it or goes elsewhere", () => {
		const cs = [vmNode(), reserved({ mine: "ws1", mineState: WorkspaceState.IDLE })];
		expect(chooseCandidate(cs, undefined, [], true).chosen?.host).toBe("big");
	});

	it("are refused by name when nothing else can take the run", () => {
		const res = chooseCandidate([reserved()], undefined, [], true);
		expect(res.chosen).toBeUndefined();
		expect(res.err?.message).toContain("aws takes only the runs that name it (--node aws)");
	});

	it("receive no workspace a drain moves off another node, unless named", () => {
		const nv = {
			node: { id: "n-aws", hostname: "aws", reserved: true, draining: false, drainReason: "" },
			online: true,
			tunnelConnected: true,
			hb: create(HeartbeatRequestSchema, {
				cladefsIncarnation: 7n,
				resources: create(ResourcesSchema, {
					arch: "amd64",
					runtimes: ["vm"],
					capabilities: ["move"],
				}),
			}),
		} as unknown as Parameters<typeof migrationTargetUnfit>[0];
		const opts = { sourceNodeId: "n-1", runtime: "vm", arch: "amd64", live: false };
		expect(migrationTargetUnfit(nv, opts)).toContain("sent to it by name");
		expect(migrationTargetUnfit(nv, { ...opts, targetNode: "aws" })).toBe("");
		expect(migrationTargetUnfit(nv, { ...opts, targetNode: "n-aws" })).toBe("");
	});
});

describe("automatic workspace migration size caps (#20731)", () => {
	const GiB = 1024n * 1024n * 1024n;
	const targetView = (id: string, site: string) =>
		({
			node: { id, hostname: id },
			online: true,
			tunnelConnected: true,
			hb: create(HeartbeatRequestSchema, {
				cladefsPeerSite: site,
				resources: create(ResourcesSchema, {
					arch: "amd64",
					os: "linux",
					runtimes: ["vm"],
					capabilities: ["move"],
				}),
			}),
			bases: [],
			workspaces: [],
			commands: [],
		}) as unknown as Parameters<typeof canReceiveMove>[0];

	it("caps implicit cross-site and same-site moves while allowing explicit -w moves of any size", () => {
		const ubu2 = targetView("n-ubu2", "home-lan");
		const vultr = targetView("n-vultr", "vultr-ord");
		const baseMove = {
			wsId: "5ppnby3k",
			sourceNodeId: "n-ubu1",
			sourceHost: "ubu1",
			arch: "amd64",
			os: "linux",
			runtime: "vm" as const,
			sourceSite: "home-lan",
		};

		// Small workspace (<= 4 GiB) may move both same-site and cross-site automatically.
		expect(
			canReceiveMove(ubu2, { ...baseMove, exclusiveBytes: AUTO_CROSS_SITE_MOVE_MAX_BYTES }),
		).toBe(true);
		expect(
			canReceiveMove(vultr, { ...baseMove, exclusiveBytes: AUTO_CROSS_SITE_MOVE_MAX_BYTES }),
		).toBe(true);

		// Medium workspace (6 GiB): skips cross-site WAN auto-move, still allowed same-site.
		expect(canReceiveMove(vultr, { ...baseMove, exclusiveBytes: 6n * GiB })).toBe(false);
		expect(canReceiveMove(ubu2, { ...baseMove, exclusiveBytes: 6n * GiB })).toBe(true);

		// Large workspace (30 GiB): skipped for both implicit cross-site and same-site auto-moves.
		expect(canReceiveMove(vultr, { ...baseMove, exclusiveBytes: 30n * GiB })).toBe(false);
		expect(
			canReceiveMove(ubu2, { ...baseMove, exclusiveBytes: AUTO_SAME_SITE_MOVE_MAX_BYTES + 1n }),
		).toBe(false);

		// Explicit -w move bypasses automatic size caps.
		expect(canReceiveMove(vultr, { ...baseMove, exclusiveBytes: 30n * GiB, explicit: true })).toBe(
			true,
		);
		expect(canReceiveMove(ubu2, { ...baseMove, exclusiveBytes: 30n * GiB, explicit: true })).toBe(
			true,
		);

		// Failed-target cooldown skips a target that recently failed an automatic
		// migration, while forced explicit moves still reach it (#20830).
		const failedTargets = new Set(["n-ubu2"]);
		expect(canReceiveMove(ubu2, { ...baseMove, failedTargets })).toBe(false);
		expect(canReceiveMove(vultr, { ...baseMove, failedTargets })).toBe(true);
		expect(canReceiveMove(ubu2, { ...baseMove, failedTargets, explicit: true })).toBe(true);
	});

	it("scales move cost with exclusive workspace size so multi-GiB workspaces stay on fit source nodes (#20830)", () => {
		const mkNode = (
			id: string,
			host: string,
			cpus: number,
			memGiB: bigint,
			cpuBusy: number,
			workspaces: ReturnType<typeof create<typeof WorkspaceSchema>>[] = [],
		) =>
			({
				node: { id, hostname: host },
				online: true,
				tunnelConnected: true,
				hb: create(HeartbeatRequestSchema, {
					cladefsPeerSite: "home-lan",
					resources: create(ResourcesSchema, {
						arch: "amd64",
						os: "linux",
						cpus,
						memoryBytes: memGiB * GiB,
						runtimes: ["vm"],
						capabilities: ["move"],
					}),
					usage: create(NodeUsageSchema, { cpuBusy, memoryUsedBytes: 2n * GiB }),
				}),
				bases: [],
				workspaces,
				commands: [],
			}) as unknown as Parameters<typeof canReceiveMove>[0];

		const ubu1 = mkNode("n-ubu1", "ubu1", 16, 18n, 0.5, [
			create(WorkspaceSchema, {
				id: "ws-big",
				state: WorkspaceState.IDLE,
				runtime: "vm",
				exclusiveBytes: 12n * GiB,
			}),
		]);
		const ubu2 = mkNode("n-ubu2", "ubu2", 8, 8n, 0.02);

		const mineUbu1 = new Map([["n-ubu1", { id: "ws-big", state: WorkspaceState.IDLE }]]);

		// 1. A 5 GiB same-site workspace carries move-size cost so mild CPU load
		//    on ubu1 (0.50 vs 0.02) does not trigger a multi-minute migration.
		const medMove = [
			{
				wsId: "ws-big",
				sourceNodeId: "n-ubu1",
				sourceHost: "ubu1",
				arch: "amd64",
				os: "linux",
				runtime: "vm" as const,
				sourceSite: "home-lan",
				exclusiveBytes: 5n * GiB,
			},
		];
		const csMed = buildCandidates(
			[ubu1, ubu2],
			"falsim",
			mineUbu1,
			undefined,
			0n,
			undefined,
			medMove,
		);
		const ubu2Med = csMed.find((c) => c.host === "ubu2")!;
		expect(candidateParts(ubu2Med).some((pt) => pt.name === "move-size")).toBe(true);
		expect(
			chooseCandidate(csMed, undefined, [], true, { waitForCapacity: false }).chosen?.host,
		).toBe("ubu1");

		// 2. A 12 GiB workspace (even with explicit=true) carries large-move cost
		//    and stays on moderately busy ubu1 instead of migrating to ubu2.
		const bigMove = [{ ...medMove[0]!, exclusiveBytes: 12n * GiB, explicit: true }];
		const csBig = buildCandidates(
			[ubu1, ubu2],
			"falsim",
			mineUbu1,
			undefined,
			0n,
			undefined,
			bigMove,
		);
		const ubu2Big = csBig.find((c) => c.host === "ubu2")!;
		expect(candidateParts(ubu2Big).some((pt) => pt.name === "large-move")).toBe(true);
		expect(
			chooseCandidate(csBig, undefined, [], true, { waitForCapacity: false }).chosen?.host,
		).toBe("ubu1");
	});
});

describe("CI per-node CPU capacity accounting (#20846)", () => {
	const GiB = 1024n * 1024n * 1024n;
	const nowMs = 1_800_000_000_000;

	function makeFleetNode(opts: {
		id: string;
		host: string;
		cpus: number;
		ramGiB: bigint;
		usedGiB?: bigint;
		cpuBusy?: number;
		commands?: ReturnType<typeof create<typeof CommandSchema>>[];
		hbCommands?: ReturnType<typeof create<typeof CommandUsageSchema>>[];
	}): NodeView {
		const ram = opts.ramGiB * GiB;
		const used = (opts.usedGiB ?? 0n) * GiB;
		return {
			node: create(NodeSchema, { id: opts.id, hostname: opts.host, online: true }),
			online: true,
			tunnelConnected: true,
			hb: create(HeartbeatRequestSchema, {
				resources: create(ResourcesSchema, {
					os: "linux",
					arch: "amd64",
					cpus: opts.cpus,
					memoryBytes: ram,
					runtimes: ["vm"],
				}),
				usage: create(NodeUsageSchema, {
					cpuBusy: opts.cpuBusy ?? 0,
					memoryUsedBytes: used,
				}),
				commands: opts.hbCommands ?? [],
			}),
			bases: [
				create(BaseSchema, {
					id: `b-${opts.host}`,
					project: "cladefs",
					generation: 1,
					state: BaseState.WARM,
					runtime: "vm",
				}),
			],
			workspaces: [],
			commands: opts.commands ?? [],
		};
	}

	it("caps scheduled madsim-soak shards to 2x16 vCPUs on 48-CPU vultr, spills shard 3 to ubu1, and holds shard 4", () => {
		const queue = new CIMemoryQueue();
		const placement = create(PlacementSchema, {
			os: "linux",
			arch: "amd64",
			runtime: "vm",
			memoryEstimateBytes: 4n * GiB,
		});
		const ciOpts = (jobId: string) => ({
			ciWait: { queue, jobId, now: nowMs, scheduled: true, maxDefaultVmCpus: 16 },
		});

		const vultr = makeFleetNode({ id: "n-vultr", host: "vultr-ord-b92f", cpus: 48, ramGiB: 167n });
		const ubu1 = makeFleetNode({ id: "n-ubu1", host: "ubu1", cpus: 16, ramGiB: 18n });
		const ubu2 = makeFleetNode({ id: "n-ubu2", host: "ubu2", cpus: 8, ramGiB: 8n });

		// Simulate tick bursts where pendingNodeClaims reserve 16 vCPUs immediately
		// before worker heartbeats report CPU utilization.
		const pending = new Map([
			["n-vultr", { memoryBytes: 32n * GiB, diskBytes: 0n, vcpus: 32, count: 2 }],
		]);
		const cs2 = buildCandidates(
			[vultr, ubu1, ubu2],
			"cladefs",
			new Map(),
			undefined,
			0n,
			pending,
			undefined,
			undefined,
			nowMs,
		);
		expect(cs2.find((c) => c.host === "vultr-ord-b92f")?.committedCpus).toBe(32);

		// Shard 3: vultr already has 32/36 CPUs committed (32 + 16 > 36), so it spills to idle 16-CPU ubu1!
		const shard3 = chooseCandidate(cs2, placement, [], false, ciOpts("ci-soak/shard-3"));
		expect(shard3.chosen?.host).toBe("ubu1");

		// Shard 4: vultr has 32/36 CPUs committed, ubu1 has 16/16 committed, ubu2 is protected by 4 GiB RAM floor.
		pending.set("n-ubu1", { memoryBytes: 4n * GiB, diskBytes: 0n, vcpus: 16, count: 1 });
		const cs3 = buildCandidates(
			[vultr, ubu1, ubu2],
			"cladefs",
			new Map(),
			undefined,
			0n,
			pending,
			undefined,
			undefined,
			nowMs,
		);
		const shard4 = chooseCandidate(cs3, placement, [], false, ciOpts("ci-soak/shard-4"));
		expect(shard4.allBusy).toBe(true);
		expect(shard4.busyReasons?.join("\n")).toContain(
			"vultr-ord-b92f: reserving CPU headroom from scheduled CI (32/36 CPUs committed, needs 16)",
		);
		expect(shard4.busyReasons?.join("\n")).toContain(
			"ubu1: reserving CPU headroom from scheduled CI (16/12 CPUs committed, needs 16)",
		);
	});

	it("does not block CI behind a steady-state idle interactive VM, but blocks behind warming or busy ones", () => {
		const queue = new CIMemoryQueue();
		const placement = create(PlacementSchema, {
			os: "linux",
			arch: "amd64",
			runtime: "vm",
			memoryEstimateBytes: 4n * GiB,
		});

		// Steady-state idle interactive dev server (vmCpus=0, started 10m ago, 0.2 CPU cores):
		// counts 0.2 CPUs, so scheduled CI still places on vultr.
		const vultrIdleDev = makeFleetNode({
			id: "n-vultr",
			host: "vultr-ord-b92f",
			cpus: 48,
			ramGiB: 167n,
			cpuBusy: 0.01,
			commands: [
				create(CommandSchema, {
					id: "cmd-dev",
					state: CommandState.RUNNING,
					vmCpus: 0,
					startedAt: BigInt(nowMs - 10 * 60_000),
				}),
			],
			hbCommands: [create(CommandUsageSchema, { id: "cmd-dev", cpuCores: 0.2 })],
		});
		const csIdle = buildCandidates(
			[vultrIdleDev],
			"cladefs",
			new Map(),
			undefined,
			0n,
			undefined,
			undefined,
			undefined,
			nowMs,
		);
		expect(csIdle[0]?.committedCpus).toBeCloseTo(0.48, 2);
		const placed = chooseCandidate(csIdle, placement, [], false, {
			ciWait: { queue, jobId: "ci-soak/1", now: nowMs, scheduled: true, maxDefaultVmCpus: 16 },
		});
		expect(placed.chosen?.host).toBe("vultr-ord-b92f");

		// Freshly started interactive command (<90s warmup, vmCpus=0) conservatively reserves full host CPUs.
		const vultrWarming = makeFleetNode({
			id: "n-vultr",
			host: "vultr-ord-b92f",
			cpus: 48,
			ramGiB: 167n,
			cpuBusy: 0.02,
			commands: [
				create(CommandSchema, {
					id: "cmd-new",
					state: CommandState.RUNNING,
					vmCpus: 0,
					startedAt: BigInt(nowMs - 15_000),
				}),
			],
			hbCommands: [create(CommandUsageSchema, { id: "cmd-new", cpuCores: 1.0 })],
		});
		const csWarm = buildCandidates(
			[vultrWarming],
			"cladefs",
			new Map(),
			undefined,
			0n,
			undefined,
			undefined,
			undefined,
			nowMs,
		);
		expect(csWarm[0]?.committedCpus).toBe(48);
		const held = chooseCandidate(csWarm, placement, [], false, {
			ciWait: { queue, jobId: "ci-soak/2", now: nowMs, scheduled: true, maxDefaultVmCpus: 16 },
		});
		expect(held.allBusy).toBe(true);
	});

	it("allows 3x16 vCPU PR matrix shards on 48-CPU vultr and lets solo unbounded PR builds run on lightly loaded nodes", () => {
		const queue = new CIMemoryQueue();
		const placement = create(PlacementSchema, {
			os: "linux",
			arch: "amd64",
			runtime: "vm",
			memoryEstimateBytes: 4n * GiB,
		});

		// 2x16 vCPU shards running (32/48 committed) -> 3rd PR shard (16 vCPUs) fits (48/48).
		const vultr2 = makeFleetNode({
			id: "n-vultr",
			host: "vultr-ord-b92f",
			cpus: 48,
			ramGiB: 167n,
			commands: [
				create(CommandSchema, { id: "c1", state: CommandState.RUNNING, vmCpus: 16 }),
				create(CommandSchema, { id: "c2", state: CommandState.RUNNING, vmCpus: 16 }),
			],
		});
		const ubu1 = makeFleetNode({ id: "n-ubu1", host: "ubu1", cpus: 16, ramGiB: 18n });
		const cs2 = buildCandidates(
			[vultr2, ubu1],
			"cladefs",
			new Map(),
			undefined,
			0n,
			undefined,
			undefined,
			undefined,
			nowMs,
		);
		const pr3 = chooseCandidate(cs2, placement, [], false, {
			ciWait: { queue, jobId: "pr/shard-3", now: nowMs, scheduled: false, maxDefaultVmCpus: 16 },
		});
		expect(pr3.chosen?.host).toBe("vultr-ord-b92f");

		// 3x16 vCPU shards running (48/48 committed) -> 4th PR shard spills to ubu1.
		const vultr3 = makeFleetNode({
			id: "n-vultr",
			host: "vultr-ord-b92f",
			cpus: 48,
			ramGiB: 167n,
			commands: [
				create(CommandSchema, { id: "c1", state: CommandState.RUNNING, vmCpus: 16 }),
				create(CommandSchema, { id: "c2", state: CommandState.RUNNING, vmCpus: 16 }),
				create(CommandSchema, { id: "c3", state: CommandState.RUNNING, vmCpus: 16 }),
			],
		});
		const cs3 = buildCandidates(
			[vultr3, ubu1],
			"cladefs",
			new Map(),
			undefined,
			0n,
			undefined,
			undefined,
			undefined,
			nowMs,
		);
		const pr4 = chooseCandidate(cs3, placement, [], false, {
			ciWait: { queue, jobId: "pr/shard-4", now: nowMs, scheduled: false, maxDefaultVmCpus: 16 },
		});
		expect(pr4.chosen?.host).toBe("ubu1");

		// Solo unbounded PR build (maxDefaultVmCpus=0) still runs on vultr when only 4/48 CPUs are busy (<50%).
		const vultrLight = makeFleetNode({
			id: "n-vultr",
			host: "vultr-ord-b92f",
			cpus: 48,
			ramGiB: 167n,
			cpuBusy: 4 / 48,
		});
		const csLight = buildCandidates(
			[vultrLight],
			"cladefs",
			new Map(),
			undefined,
			0n,
			undefined,
			undefined,
			undefined,
			nowMs,
		);
		const soloPR = chooseCandidate(csLight, placement, [], false, {
			ciWait: { queue, jobId: "pr/solo-build", now: nowMs, scheduled: false },
		});
		expect(soloPR.chosen?.host).toBe("vultr-ord-b92f");
	});

	it("penalizes forking a second workspace when an idle same-arch workspace cannot auto-move", () => {
		const vultr = vmNode({
			host: "vultr-ord-b92f",
			mine: "ws-large",
			mineState: WorkspaceState.IDLE,
			cpus: 48,
			cpuBusy: 0.65,
			warm: true,
			view: {
				online: true,
				node: { id: "n-vultr", hostname: "vultr-ord-b92f" },
				hb: {
					resources: create(ResourcesSchema, {
						arch: "amd64",
						cpus: 48,
						memoryBytes: 167n << 30n,
						runtimes: ["vm"],
					}),
				},
			} as unknown as NodeView,
		});
		const ubu1 = vmNode({
			host: "ubu1",
			mine: "",
			moveFrom: undefined, // e.g. >4 GiB cross-site cap blocked auto-move
			cpus: 16,
			cpuBusy: 0.0,
			warm: true,
			view: {
				online: true,
				node: { id: "n-ubu1", hostname: "ubu1" },
				hb: {
					resources: create(ResourcesSchema, {
						arch: "amd64",
						cpus: 16,
						memoryBytes: 32n << 30n,
						runtimes: ["vm"],
					}),
				},
			} as unknown as NodeView,
		});

		// Without workspace-fragment cost, ubu1 would cost 0.30 + 0.23 = 0.53 and
		// abandon vultr (0.65) to fork a 2nd workspace. With fragmentation cost,
		// vultr stays chosen on moderate load.
		const stay = chooseCandidate([vultr, ubu1], undefined, [], true, { waitForCapacity: true });
		expect(stay.chosen?.host).toBe("vultr-ord-b92f");
		const dec = buildPlacementDecision(
			[vultr, ubu1],
			undefined,
			[],
			stay.chosen,
			stay.why,
			undefined,
		);
		expect(
			dec.candidates
				.find((c) => c.hostname === "ubu1")
				?.parts.some((pt) => pt.name === "workspace-fragment"),
		).toBe(true);

		// When vultr's workspace is actively busy, ubu1 still takes the concurrent run.
		const busyVultr = { ...vultr, mineBusy: true };
		const spill = chooseCandidate([busyVultr, ubu1], undefined, [], true, {
			waitForCapacity: true,
		});
		expect(spill.chosen?.host).toBe("ubu1");
	});
});
