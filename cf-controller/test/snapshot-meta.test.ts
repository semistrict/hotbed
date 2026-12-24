import { create } from "@bufbuild/protobuf";
import { env, runInDurableObject } from "cloudflare:test";
import { describe, expect, it } from "vite-plus/test";
import type { ControllerEnv } from "../src/controller-do.ts";
import {
	CladefsCellSchema,
	WorkspaceCaptureMetaSchema,
	WorkspaceSnapshotSchema,
} from "../src/gen/hotbed/v1/hotbed_pb.ts";
import type { ControllerStore } from "../src/store/index.ts";

const inController = <T>(name: string, fn: (store: ControllerStore) => T) =>
	runInDurableObject((env as unknown as ControllerEnv).CONTROLLER.getByName(name), (instance) =>
		fn((instance as unknown as { store: ControllerStore }).store),
	);

describe("SnapshotStore metadata persistence", () => {
	it("persists WorkspaceSnapshot.meta (stepHashes, setupHash, repos, repoTrees)", async () => {
		const roundTripped = await inController("snapshot-meta-store", (store) => {
			store.snapshots.put(
				create(WorkspaceSnapshotSchema, {
					id: "snap-meta-1",
					name: "warm-cladefs",
					project: "cladefs",
					workspaceId: "ycg4sfqx",
					sessionId: "novel-possum",
					nodeId: "n-vultr",
					arch: "amd64",
					runtime: "vm",
					cell: create(CladefsCellSchema, {
						tenant: 1n,
						cell: 12345n,
						version: 7n,
						arch: "amd64",
						runtime: "vm",
					}),
					createdAt: 1798100000000n,
					meta: create(WorkspaceCaptureMetaSchema, {
						baseKey: "bk-1",
						setupHash: "sh-1",
						stepHashes: {
							"cladefs/010-host-packages": "h-pkg",
							"cladefs/160-bazel-build": "h-bazel",
						},
						scratchEpoch: 2n,
						repos: { cladefs: "abc123" },
						repoTrees: { cladefs: "tree999" },
						baseCommitTime: 1798000000n,
						setupRevision: 9n,
					}),
				}),
			);
			return store.snapshots.get("snap-meta-1");
		});

		expect(roundTripped?.meta?.setupHash).toBe("sh-1");
		expect(roundTripped?.meta?.stepHashes).toEqual({
			"cladefs/010-host-packages": "h-pkg",
			"cladefs/160-bazel-build": "h-bazel",
		});
		expect(roundTripped?.meta?.repos).toEqual({ cladefs: "abc123" });
		expect(roundTripped?.meta?.repoTrees).toEqual({ cladefs: "tree999" });
		expect(roundTripped?.meta?.setupRevision).toBe(9n);
	});
});
