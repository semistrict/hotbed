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
});
