// A finished command's profile, queried on the controller, reads as the
// worker's live one does (internal/profiler.QueryProfile, internal/flame).
import { create, toBinary } from "@bufbuild/protobuf";
import { describe, expect, it } from "vite-plus/test";
import {
	CommandProfileSchema,
	FoldedStackSchema,
	GetProfileRequestSchema,
	ProfileBucketSchema,
	ProfileFrameSchema,
} from "../src/gen/hotbed/v1/hotbed_pb.ts";
import { profileSizeUpperBound, queryProfile } from "../src/profile-query.ts";

const raw = create(CommandProfileSchema, {
	commandId: "cmd-prof",
	totalSamples: 8n,
	frames: [
		create(ProfileFrameSchema, { name: "do_sys_open", module: "vmlinux", frameType: "kernel" }),
		create(ProfileFrameSchema, { name: "main", module: "app", frameType: "native", sourceLine: 1 }),
		create(ProfileFrameSchema, { name: "main", module: "app", frameType: "native", sourceLine: 2 }),
		create(ProfileFrameSchema, { name: "", module: "libc.so.6", frameType: "native" }),
	],
	stacks: [
		create(FoldedStackSchema, { frames: [1, 0], samples: 5n, leafType: "kernel", comm: "app" }),
		create(FoldedStackSchema, { frames: [2, 3], samples: 3n, leafType: "native", comm: "app" }),
	],
});

function query(q: string) {
	return queryProfile(raw, create(GetProfileRequestSchema, { query: q }));
}

describe("queryProfile, as internal/profiler.QueryProfile", () => {
	it("finds kernel frames by their _[k] label", () => {
		const out = query("_[k]");
		expect(out.matchedSamples).toBe(5n);
		expect(out.stacks.map((s) => s.samples)).toEqual([5n]);
	});

	it("labels a nameless frame [unknown], whatever its module", () => {
		expect(query("[unknown]").matchedSamples).toBe(3n);
		expect(query("<unknown>").matchedSamples).toBe(0n);
	});

	it("keys its frame table by function name and type, as flame.Table does", () => {
		const out = query("");
		expect(out.frames.map((f) => [f.name, f.frameType, f.sourceLine])).toEqual([
			["main", "native", 1],
			["do_sys_open", "kernel", 0],
			["", "native", 0],
		]);
		expect(out.stacks.map((s) => s.frames)).toEqual([
			[0, 1],
			[0, 2],
		]);
	});

	it("deduplicates recursive frames in totalSamples while counting selfSamples at the leaf", () => {
		const recursive = create(CommandProfileSchema, {
			commandId: "cmd-rec",
			totalSamples: 10n,
			frames: [
				create(ProfileFrameSchema, { name: "main", frameType: "go" }),
				create(ProfileFrameSchema, { name: "walk", frameType: "go" }),
				create(ProfileFrameSchema, { name: "leaf", frameType: "go" }),
			],
			stacks: [
				create(FoldedStackSchema, {
					frames: [0, 1, 1, 1, 2],
					samples: 6n,
					leafType: "go",
					comm: "app",
				}),
				create(FoldedStackSchema, {
					frames: [0, 1, 1],
					samples: 4n,
					leafType: "go",
					comm: "app",
				}),
			],
		});
		const out = queryProfile(recursive, create(GetProfileRequestSchema, {}));
		expect(
			out.topFunctions.map((fn) => ({
				name: out.frames[fn.frame]?.name,
				self: fn.selfSamples,
				total: fn.totalSamples,
			})),
		).toEqual([
			{ name: "leaf", self: 6n, total: 6n },
			{ name: "walk", self: 4n, total: 10n },
			{ name: "main", self: 0n, total: 10n },
		]);
	});

	it("profileSizeUpperBound is always >= actual encoded binary size, including multibyte UTF-8 and big buckets", () => {
		const p = create(CommandProfileSchema, {
			commandId: "cmd-utf8-🔥",
			profiler: "opentelemetry-ebpf-profiler",
			node: "vultr-ord-b92f",
			statusNote: "status 日本語 note 🚀",
			totalSamples: 1_000_000_000_000n,
			matchedSamples: 999_999_999_999n,
			comms: ["proc-αβγ", "worker-🚀"],
			frameTypes: ["kernel", "go", "native"],
			frames: [
				create(ProfileFrameSchema, {
					name: "pkg.函数<🚀>",
					module: "/usr/bin/日本語",
					frameType: "go",
					sourceFile: "/src/文件.go",
					sourceLine: 99999,
				}),
			],
			stacks: [
				create(FoldedStackSchema, {
					frames: [0, 0, 0, 0, 0],
					samples: 999_999_999_999n,
					leafType: "go",
					comm: "proc-αβγ",
				}),
			],
			buckets: [
				create(ProfileBucketSchema, {
					t: 1_797_820_000_000n,
					samples: 999_999_999_999n,
					kernelSamples: 123_456_789n,
					userSamples: 999_876_543_210n,
					topFrame: 0,
					durationMs: 5000n,
					stackIndexes: [0],
					stackSamples: [999_999_999_999n],
				}),
			],
		});
		const queried = queryProfile(p, create(GetProfileRequestSchema, {}));
		const actualBytes = toBinary(CommandProfileSchema, queried).byteLength;
		expect(profileSizeUpperBound(queried)).toBeGreaterThanOrEqual(actualBytes);
	});

	it("condenses rare stacks into [rare stacks] without losing samples or listing [rare stacks] in topFunctions (#20192)", () => {
		const frames = [
			create(ProfileFrameSchema, { name: "rustc::main", frameType: "native" }),
			create(ProfileFrameSchema, { name: "rustc::codegen", frameType: "native" }),
			create(ProfileFrameSchema, { name: "rustc::typeck", frameType: "native" }),
		];
		const stacks = [];
		const b0Idx: number[] = [];
		const b0Cnt: bigint[] = [];
		for (let i = 0; i < 40; i++) {
			const leafId = frames.length;
			frames.push(create(ProfileFrameSchema, { name: `leaf_${i}`, frameType: "native" }));
			const caller = i < 20 ? 1 : 2;
			stacks.push(
				create(FoldedStackSchema, {
					frames: [0, caller, leafId],
					samples: 1n,
					leafType: "native",
					comm: "rustc",
				}),
			);
			b0Idx.push(i);
			b0Cnt.push(1n);
		}
		const prof = create(CommandProfileSchema, {
			commandId: "cmd-condense",
			totalSamples: 40n,
			frames,
			stacks,
			buckets: [
				create(ProfileBucketSchema, {
					t: 5000n,
					samples: 40n,
					userSamples: 40n,
					topFrame: 1,
					durationMs: 5000n,
					stackIndexes: b0Idx,
					stackSamples: b0Cnt,
				}),
			],
		});

		const out = queryProfile(prof, create(GetProfileRequestSchema, { limit: 4 }));
		expect(out.stacks.length).toBeLessThanOrEqual(4);
		const totalOut = out.stacks.reduce((acc, s) => acc + s.samples, 0n);
		expect(totalOut).toBe(40n);
		expect(out.stacks.map((s) => s.frames.map((id) => out.frames[id]?.name).join(";"))).toEqual([
			"rustc::main;rustc::typeck;[rare stacks]",
			"rustc::main;rustc::codegen;[rare stacks]",
			"rustc::main;rustc::codegen;leaf_0",
			"rustc::main;rustc::codegen;leaf_1",
		]);
		expect(out.buckets[0]!.stackSamples.reduce((acc, n) => acc + n, 0n)).toBe(40n);

		// Re-querying the condensed profile must not surface [rare stacks] in topFunctions.
		const requeried = queryProfile(out, create(GetProfileRequestSchema, {}));
		expect(
			requeried.topFunctions.some((fn) => requeried.frames[fn.frame]?.name === "[rare stacks]"),
		).toBe(false);
	});

	it("condenses very deep stacks iteratively without overflowing the call stack", () => {
		const depth = 20_000;
		const frames = [
			create(ProfileFrameSchema, { name: "f0" }),
			create(ProfileFrameSchema, { name: "f1" }),
		];
		const deep = Array.from({ length: depth }, (_, i) => i & 1);
		const prof = create(CommandProfileSchema, {
			totalSamples: 3n,
			frames,
			stacks: [
				create(FoldedStackSchema, { frames: deep, samples: 1n }),
				create(FoldedStackSchema, { frames: [...deep, 0], samples: 1n }),
				create(FoldedStackSchema, { frames: [...deep, 1], samples: 1n }),
			],
		});

		const out = queryProfile(prof, create(GetProfileRequestSchema, { limit: 2 }));
		expect(out.stacks.length).toBeLessThanOrEqual(2);
		expect(out.stacks.reduce((acc, s) => acc + s.samples, 0n)).toBe(3n);
	});

	it("keeps the names of small programs beside a few that fill the limit (#20249)", () => {
		const frames = [create(ProfileFrameSchema, { name: "big", frameType: "process" })];
		const stacks = [];
		// 400 stacks of 100 samples, each of which has more than a small program.
		for (let i = 0; i < 400; i++) {
			frames.push(create(ProfileFrameSchema, { name: `big_${i}`, frameType: "native" }));
			stacks.push(
				create(FoldedStackSchema, {
					frames: [0, frames.length - 1],
					samples: 100n,
					leafType: "native",
					comm: "big",
				}),
			);
		}
		for (let i = 0; i < 10; i++) {
			const root = frames.length;
			frames.push(create(ProfileFrameSchema, { name: `small_${i}`, frameType: "process" }));
			for (let j = 0; j < 10; j++) {
				frames.push(create(ProfileFrameSchema, { name: `leaf_${i}_${j}`, frameType: "native" }));
				stacks.push(
					create(FoldedStackSchema, {
						frames: [root, frames.length - 1],
						samples: 1n,
						leafType: "native",
						comm: `small_${i}`,
					}),
				);
			}
		}
		const prof = create(CommandProfileSchema, {
			commandId: "cmd-small",
			totalSamples: 40_100n,
			frames,
			stacks,
		});
		const out = queryProfile(prof, create(GetProfileRequestSchema, { limit: 200 }));
		expect(out.stacks.length).toBeLessThanOrEqual(200);
		const small = out.stacks.filter((s) => s.comm.startsWith("small_"));
		expect(small.map((s) => `${out.frames[s.frames[0]!]?.name} ${s.samples}`).sort()).toEqual(
			Array.from({ length: 10 }, (_, i) => `small_${i} 10`),
		);
	});
});
