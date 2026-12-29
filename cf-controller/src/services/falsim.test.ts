import { create } from "@bufbuild/protobuf";
import { describe, expect, it } from "vitest";
import {
	FalsimProgressSchema,
	FalsimShardSchema,
	ManagedArtifactSchema,
	WorkerConfigSchema,
	WorkerSystemConfigSchema,
} from "../gen/hotbed/v1/hotbed_pb.ts";
import { placementFromRunsOn } from "./ci.ts";
import { aggregateProgress, diffManifests, extractSnapshotRefs } from "./falsim.ts";
import { mergeWorkerConfig, validateWorkerConfig } from "../worker-config.ts";

describe("falsim controller helpers", () => {
	it("diffs rootfs manifests into sorted upload and delete lists", () => {
		const prev = [
			{ path: "bin/a", sha256: "111", mode: 0o755, size: 10, symlink: "", isDir: false },
			{ path: "bin/b", sha256: "222", mode: 0o755, size: 20, symlink: "", isDir: false },
			{ path: "etc/old", sha256: "333", mode: 0o644, size: 5, symlink: "", isDir: false },
			{ path: "lib/link", sha256: "", mode: 0o777, size: 0, symlink: "v1", isDir: false },
		];
		const next = [
			{ path: "bin/a", sha256: "111", mode: 0o755, size: 10, symlink: "", isDir: false },
			{ path: "bin/b", sha256: "222-new", mode: 0o755, size: 22, symlink: "", isDir: false },
			{ path: "bin/c", sha256: "444", mode: 0o755, size: 30, symlink: "", isDir: false },
			{ path: "lib/link", sha256: "", mode: 0o777, size: 0, symlink: "v2", isDir: false },
		];
		const diff = diffManifests(prev, next);
		expect(diff.uploadPaths).toEqual(["bin/b", "bin/c", "lib/link"]);
		expect(diff.deletePaths).toEqual(["etc/old"]);

		// Type changes (file -> dir, dir -> file, file -> symlink) emit both delete and upload.
		const typeChange = diffManifests(
			[
				{ path: "a", sha256: "1", mode: 0o644, size: 1, symlink: "", isDir: false },
				{ path: "b", sha256: "", mode: 0o755, size: 0, symlink: "", isDir: true },
			],
			[
				{ path: "a", sha256: "", mode: 0o755, size: 0, symlink: "", isDir: true },
				{ path: "b", sha256: "2", mode: 0o644, size: 2, symlink: "", isDir: false },
			],
		);
		expect(typeChange.deletePaths).toEqual(["a", "b"]);
		expect(typeChange.uploadPaths).toEqual(["a", "b"]);
	});

	it("extracts unique cladefs-snap:// refs from cluster spec JSON and rejects invalid JSON", () => {
		const spec = JSON.stringify({
			name: "cladefs-3n",
			nodes: [
				{ name: "n1", root: "cladefs-snap://fsnap-abc" },
				{ name: "n2", root: "cladefs-snap://fsnap-abc" },
				{ name: "n3", root: "cladefs-snap://fsnap-def" },
				{ name: "local", root: "/tmp/local.erofs" },
			],
		});
		expect(extractSnapshotRefs(spec)).toEqual([
			"cladefs-snap://fsnap-abc",
			"cladefs-snap://fsnap-def",
		]);
		// MinimizedReproducer nests ClusterSpecFile under top-level "spec" (#8128).
		const repro = JSON.stringify({
			lineage: [{ seed: 1 }],
			spec: {
				name: "cladefs-3n",
				nodes: [{ name: "n1", root: "cladefs-snap://fsnap-repro", root_hash: "deadbeef" }],
			},
		});
		expect(extractSnapshotRefs(repro)).toEqual(["cladefs-snap://fsnap-repro"]);
		expect(() => extractSnapshotRefs("{not-json")).toThrow(/invalid spec_json/);
	});

	it("aggregates multi-shard progress cleanly", () => {
		const agg = aggregateProgress(
			[
				create(FalsimShardSchema, {
					shardIndex: 0,
					state: "running",
					progress: create(FalsimProgressSchema, {
						branches: 100n,
						passed: 98n,
						failed: 2n,
						branchesPerSec: 12.5,
						features: 420n,
						elapsedMs: 8000n,
					}),
				}),
				create(FalsimShardSchema, {
					shardIndex: 1,
					state: "completed",
					progress: create(FalsimProgressSchema, {
						branches: 120n,
						passed: 120n,
						failed: 0n,
						branchesPerSec: 15.0,
						features: 510n,
						elapsedMs: 7500n,
					}),
				}),
			],
			1_700_000_000_000,
		);
		expect(agg.branches).toBe(220n);
		expect(agg.passed).toBe(218n);
		expect(agg.failed).toBe(2n);
		expect(agg.branchesPerSec).toBeCloseTo(27.5);
		expect(agg.features).toBe(510n);
		expect(agg.elapsedMs).toBe(8000n);
		expect(agg.status).toContain("across 2 shards (1 active)");
	});

	it("validates and merges system.falsim managed artifacts in WorkerConfig", () => {
		const validSha = "a".repeat(64);
		const defaults = create(WorkerConfigSchema, {
			system: create(WorkerSystemConfigSchema, {
				falsim: {
					amd64: create(ManagedArtifactSchema, {
						version: "v0.9.0",
						url: "https://hotbed.example.com/artifacts/falsim/v0.9.0/falsim-linux-amd64",
						sha256: validSha,
					}),
				},
				falsimKernel: {
					amd64: create(ManagedArtifactSchema, {
						version: "v0.9.0",
						url: "https://hotbed.example.com/artifacts/falsim/v0.9.0/vmlinux-amd64",
						sha256: validSha,
					}),
				},
				falsimInitrd: {
					amd64: create(ManagedArtifactSchema, {
						version: "v0.9.0",
						url: "https://hotbed.example.com/artifacts/falsim/v0.9.0/initrd-amd64",
						sha256: validSha,
					}),
				},
				falsimBin: "/usr/local/bin/falsim",
			}),
		});
		expect(() => validateWorkerConfig(defaults)).not.toThrow();

		const overrideSha = "b".repeat(64);
		const override = create(WorkerConfigSchema, {
			system: create(WorkerSystemConfigSchema, {
				falsim: {
					amd64: create(ManagedArtifactSchema, {
						version: "v0.9.1",
						url: "https://hotbed.example.com/artifacts/falsim/v0.9.1/falsim-linux-amd64",
						sha256: overrideSha,
					}),
				},
			}),
		});
		const merged = mergeWorkerConfig(defaults, override);
		expect(merged.system?.falsim.amd64?.version).toBe("v0.9.1");
		expect(merged.system?.falsimKernel.amd64?.version).toBe("v0.9.0");
		expect(merged.system?.falsimInitrd.amd64?.version).toBe("v0.9.0");
		expect(merged.system?.falsimBin).toBe("/usr/local/bin/falsim");

		const bad = create(WorkerConfigSchema, {
			system: create(WorkerSystemConfigSchema, {
				falsim: {
					amd64: create(ManagedArtifactSchema, {
						url: "https://hotbed.example.com/x",
						sha256: "not-a-sha256",
					}),
				},
			}),
		});
		expect(() => validateWorkerConfig(bad)).toThrow(/sha256/);
	});

	it("maps hotbed-falsim runs-on labels to Linux amd64/arm64 placement", () => {
		expect(placementFromRunsOn("hotbed-falsim")).toEqual({
			os: "linux",
			arch: "amd64",
			runtime: "vm",
			baseImage: "",
		});
		expect(placementFromRunsOn("hotbed-falsim-arm64")).toEqual({
			os: "linux",
			arch: "arm64",
			runtime: "vm",
			baseImage: "",
		});
	});
});
