import { create } from "@bufbuild/protobuf";
import { env, runInDurableObject } from "cloudflare:test";
import { describe, expect, it } from "vite-plus/test";
import type { ControllerEnv } from "../src/controller-do.ts";
import {
	MemoryContentSchema,
	MemoryScope,
	RepoFileFingerprintSchema,
	RepoSchema,
	StampSchema,
} from "../src/gen/hotbed/v1/hotbed_pb.ts";
import {
	fingerprintsEqual,
	globMatch,
	normalizeRepoFingerprint,
	normalizeWhenFiles,
	patternMatchesFingerprint,
	whenFilesMatchProject,
} from "../src/memory-filter.ts";
import type { ControllerStore } from "../src/store/index.ts";

const inController = <T>(name: string, fn: (store: ControllerStore) => T) =>
	runInDurableObject((env as unknown as ControllerEnv).CONTROLLER.getByName(name), (instance) =>
		fn((instance as unknown as { store: ControllerStore }).store),
	);

describe("memory-filter helpers", () => {
	it("normalizes and validates when_files patterns", () => {
		expect(
			normalizeWhenFiles([
				"  *.blood  ",
				"./**/*.blood",
				"/Cargo.toml",
				"fuzz\\",
				"wrangler.*",
				"*.blood",
			]),
		).toEqual(["*.blood", "Cargo.toml", "fuzz/", "wrangler.*"]);

		expect(() => normalizeWhenFiles(["../secret"])).toThrow(/invalid --when-file/);
		expect(() => normalizeWhenFiles(["a\nb"])).toThrow(/invalid --when-file/);
		expect(() => normalizeWhenFiles(["x".repeat(121)])).toThrow(/longer than/);
		expect(() => normalizeWhenFiles(Array.from({ length: 17 }, (_, i) => `f${i}.txt`))).toThrow(
			/too many/,
		);
	});

	it("matches path globs with standard *, ?, and ** semantics", () => {
		expect(globMatch("*.blood", "main.blood")).toBe(true);
		expect(globMatch("*.blood", "src/main.blood")).toBe(false);
		expect(globMatch("**/*.blood", "main.blood")).toBe(true);
		expect(globMatch("**/*.blood", "src/a/main.blood")).toBe(true);
		expect(globMatch("src/*.ts", "src/a.ts")).toBe(true);
		expect(globMatch("src/*.ts", "src/nested/a.ts")).toBe(false);
		expect(globMatch("src/**/*.ts", "src/a.ts")).toBe(true);
		expect(globMatch("src/**/*.ts", "src/nested/a.ts")).toBe(true);
		expect(globMatch("wrangler.*", "wrangler.jsonc")).toBe(true);
		expect(globMatch("foo?bar", "fooxbar")).toBe(true);
		expect(globMatch("foo?bar", "foo/bar")).toBe(false);
	});

	it("matches extensions, dirs, basenames, and shallow paths against fingerprints", () => {
		const fp = create(RepoFileFingerprintSchema, {
			tree: "tree-1",
			extensions: [".blood", ".d.ts", ".rs", ".toml"],
			files: ["Cargo.toml", "cf-controller/wrangler.jsonc", "fuzz/build.sh"],
			dirs: ["cf-controller", "fuzz", "src"],
		});

		expect(patternMatchesFingerprint("*.blood", fp)).toBe(true);
		expect(patternMatchesFingerprint("*.BLOOD", fp)).toBe(true);
		expect(patternMatchesFingerprint("*.go", fp)).toBe(false);
		expect(patternMatchesFingerprint("fuzz/", fp)).toBe(true);
		expect(patternMatchesFingerprint("fuzz/**", fp)).toBe(true);
		expect(patternMatchesFingerprint("bench/", fp)).toBe(false);
		expect(patternMatchesFingerprint("Cargo.toml", fp)).toBe(true);
		expect(patternMatchesFingerprint("wrangler.*", fp)).toBe(true);
		expect(patternMatchesFingerprint("cf-controller/wrangler.*", fp)).toBe(true);
		expect(patternMatchesFingerprint("other/wrangler.*", fp)).toBe(false);

		// Empty whenFiles always matches; non-empty fails closed with no fingerprints.
		expect(whenFilesMatchProject([], [])).toBe(true);
		expect(whenFilesMatchProject(["*.blood"], [])).toBe(false);
		expect(whenFilesMatchProject(["*.go", "*.blood"], [fp])).toBe(true);
		expect(whenFilesMatchProject(["*.go", "*.zig"], [fp])).toBe(false);
	});

	it("treats identical fingerprint sets across different trees as unchanged", () => {
		const a = normalizeRepoFingerprint(
			create(RepoFileFingerprintSchema, {
				tree: "tree-aaa",
				extensions: [".go", "ts"],
				files: ["./go.mod"],
				dirs: ["cmd/"],
			}),
		);
		const b = normalizeRepoFingerprint(
			create(RepoFileFingerprintSchema, {
				tree: "tree-bbb",
				extensions: [".ts", ".go"],
				files: ["go.mod"],
				dirs: ["/cmd"],
			}),
		);
		const c = normalizeRepoFingerprint(
			create(RepoFileFingerprintSchema, {
				tree: "tree-ccc",
				extensions: [".blood", ".go", ".ts"],
				files: ["go.mod"],
				dirs: ["cmd"],
			}),
		);
		expect(fingerprintsEqual(a, b)).toBe(true);
		expect(fingerprintsEqual(a, c)).toBe(false);
	});
});

describe("ControllerStore cached repo fingerprints & memory filtering", () => {
	it("caches fingerprints without redundant writes and filters startupIndex per project", async () => {
		const result = await inController("memory-filter-store", (store) => {
			const stamp = create(StampSchema, { at: BigInt(1000), host: "test" });
			store.projects.putRepo(
				create(RepoSchema, { id: "libxfs", url: "https://github.com/semistrict/libxfs.git" }),
			);
			store.projects.putRepo(
				create(RepoSchema, { id: "hotbed", url: "https://github.com/semistrict/hotbed.git" }),
			);
			store.projects.add("libxfs", ["github.com/semistrict/libxfs"], stamp);
			store.projects.add("hotbed", ["github.com/semistrict/hotbed"], stamp);

			// Seed an unfiltered global memory + a Blood-only global memory.
			store.memories.propose({
				scope: MemoryScope.GLOBAL,
				project: "",
				repo: "",
				supersedesIds: [],
				content: create(MemoryContentSchema, {
					slug: "universal-rule",
					summary: "Applies everywhere.",
					body: "Universal body.",
				}),
				by: stamp,
			});
			store.memories.propose({
				scope: MemoryScope.GLOBAL,
				project: "",
				repo: "",
				supersedesIds: [],
				content: create(MemoryContentSchema, {
					slug: "blood-30s",
					summary: "Blood test 30s limit.",
					body: "Use --release.",
					whenFiles: ["*.blood"],
				}),
				by: stamp,
			});

			// Before fingerprints arrive, filtered memory fails closed for both projects.
			const beforeLibxfs = store.memories.briefing("libxfs").entries.map((e) => e.slug);
			const beforeHotbed = store.memories.briefing("hotbed").entries.map((e) => e.slug);

			// Record initial fingerprints.
			const w1 = store.projects.updateRepoFingerprint(
				{ remote: "https://github.com/semistrict/libxfs.git" },
				create(RepoFileFingerprintSchema, {
					tree: "t1",
					extensions: [".blood", ".rs"],
					files: ["Cargo.toml"],
					dirs: ["fuzz", "src"],
				}),
			);
			const w2 = store.projects.updateRepoFingerprint(
				{ repoId: "hotbed" },
				create(RepoFileFingerprintSchema, {
					tree: "t2",
					extensions: [".go", ".ts"],
					files: ["go.mod"],
					dirs: ["cmd", "cf-controller"],
				}),
			);

			// Re-sending the same tree OR a new tree with identical sets is a 0-write no-op.
			const wSameTree = store.projects.updateRepoFingerprint(
				{ repoId: "libxfs" },
				create(RepoFileFingerprintSchema, {
					tree: "t1",
					extensions: [".blood", ".rs"],
					files: ["Cargo.toml"],
					dirs: ["fuzz", "src"],
				}),
			);
			const wNewTreeSameFiles = store.projects.updateRepoFingerprint(
				{ repoId: "libxfs" },
				create(RepoFileFingerprintSchema, {
					tree: "t1-edited-code",
					extensions: [".blood", ".rs"],
					files: ["Cargo.toml"],
					dirs: ["fuzz", "src"],
				}),
			);

			// putRepo without fileFingerprint preserves the cached fingerprint.
			store.projects.putRepo(
				create(RepoSchema, { id: "libxfs", url: "https://github.com/semistrict/libxfs.git" }),
			);
			const preservedCount = store.projects.fingerprintsForProject("libxfs").length;

			const afterLibxfs = store.memories.briefing("libxfs").entries.map((e) => e.slug);
			const afterHotbed = store.memories.briefing("hotbed").entries.map((e) => e.slug);

			// If hotbed later adds a .blood file, fingerprint update invalidates startupIndex cache.
			const wHotbedBlood = store.projects.updateRepoFingerprint(
				{ repoId: "hotbed" },
				create(RepoFileFingerprintSchema, {
					tree: "t3",
					extensions: [".blood", ".go", ".ts"],
					files: ["go.mod"],
					dirs: ["cmd", "cf-controller"],
				}),
			);
			const hotbedAfterBlood = store.memories.briefing("hotbed").entries.map((e) => e.slug);

			return {
				beforeLibxfs,
				beforeHotbed,
				w1,
				w2,
				wSameTree,
				wNewTreeSameFiles,
				preservedCount,
				afterLibxfs,
				afterHotbed,
				wHotbedBlood,
				hotbedAfterBlood,
			};
		});

		expect(result.beforeLibxfs).toEqual(["universal-rule"]);
		expect(result.beforeHotbed).toEqual(["universal-rule"]);
		expect(result.w1).toBe(true);
		expect(result.w2).toBe(true);
		expect(result.wSameTree).toBe(false);
		expect(result.wNewTreeSameFiles).toBe(false);
		expect(result.preservedCount).toBe(1);
		expect(result.afterLibxfs).toEqual(["blood-30s", "universal-rule"]);
		expect(result.afterHotbed).toEqual(["universal-rule"]);
		expect(result.wHotbedBlood).toBe(true);
		expect(result.hotbedAfterBlood).toEqual(["blood-30s", "universal-rule"]);
	});
});
