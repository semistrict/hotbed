import { snapshotInputs } from "../falsim-spec.ts";
import { create } from "@bufbuild/protobuf";
import { createContextValues, type HandlerContext } from "@connectrpc/connect";
import { describe, expect, it } from "vitest";
import { CALLER_KEY } from "../connect-adapter.ts";
import type { ControllerContext } from "../context.ts";
import { ErrorCode, hotbedError } from "../errors.ts";
import {
	AdmissionSchema,
	CladefsCellSchema,
	CommitFalsimRootfsRequestSchema,
	FalsimProgressSchema,
	FalsimRootfsSnapshotSchema,
	FalsimRunSchema,
	FalsimShardSchema,
	HeartbeatRequestSchema,
	ManagedArtifactSchema,
	NodeSchema,
	NodeUsageSchema,
	ResourcesSchema,
	StartFalsimRunRequestSchema,
	WorkerConfigSchema,
	WorkerFalsimShardStatusSchema,
	WorkerSystemConfigSchema,
} from "../gen/hotbed/v1/hotbed_pb.ts";
import { placementFromRunsOn } from "./ci.ts";
import {
	aggregateProgress,
	createFalsimService,
	diffManifests,
	requiresEbpfRust,
	requiresFullV3Cpu,
} from "./falsim.ts";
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
		expect(snapshotInputs(spec).refs).toEqual([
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
		expect(snapshotInputs(repro).refs).toEqual(["cladefs-snap://fsnap-repro"]);
		expect(() => snapshotInputs("{not-json")).toThrow(/invalid spec_json/);
	});

	it("uses the same pinned mount cells for placement and retention", () => {
		const ref = "cladefs-snap://fsnap-input";
		const nodes = [
			{
				mounts: [{ source: ref, read_only: true }, { source: ref + "/bin/tool" }],
				disk_image: ref + "/disk.raw",
			},
			{ root: "cladefs-snap://fsnap-base", mounts: [{ source: ref }] },
		];
		for (const input of [{ nodes }, { spec: { nodes } }]) {
			expect(snapshotInputs(JSON.stringify(input)).refs).toEqual([
				"cladefs-snap://fsnap-base",
				ref,
			]);
		}
		for (const source of [
			"/host",
			"relative",
			ref + "/../x",
			ref + "//file",
			ref + "/./x",
			"cladefs-snap://latest",
		]) {
			expect(() => snapshotInputs(JSON.stringify({ nodes: [{ mounts: [{ source }] }] }))).toThrow(
				/mount source/,
			);
		}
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
				falsimBpfToolchain: {
					amd64: create(ManagedArtifactSchema, {
						version: "v0.11.0",
						path: "/artifacts/falsim/v0.11.0/falsim-bpf-toolchain-linux-amd64.tar.gz",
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
		expect(merged.system?.falsimBpfToolchain.amd64?.version).toBe("v0.11.0");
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

	it("prefers falsim-l0 workers with memory headroom and fails over on Conflict (#20845)", async () => {
		const GiB = 1024n * 1024n * 1024n;
		const makeNode = (opts: {
			id: string;
			hostname: string;
			memGiB: bigint;
			usedGiB: bigint;
			reservedGiB?: bigint;
			caps: string[];
			holding?: boolean;
		}) => ({
			node: create(NodeSchema, {
				id: opts.id,
				hostname: opts.hostname,
				online: true,
				draining: false,
				reserved: false,
			}),
			hb: create(HeartbeatRequestSchema, {
				resources: create(ResourcesSchema, {
					os: "linux",
					arch: "amd64",
					memoryBytes: opts.memGiB * GiB,
					capabilities: opts.caps,
				}),
				usage: create(NodeUsageSchema, {
					memoryUsedBytes: opts.usedGiB * GiB,
				}),
				reservedMemoryBytes: (opts.reservedGiB ?? 0n) * GiB,
				admission: create(AdmissionSchema, { holding: Boolean(opts.holding) }),
			}),
		});

		const fleetNodes = [
			// Non-L0 workspace host with high total RAM or tight RAM must lose to falsim-l0 workers.
			makeNode({
				id: "n-ubu2",
				hostname: "ubu2",
				memGiB: 8n,
				usedGiB: 7n,
				caps: ["falsim-rootfs", "falsim-rootfs-incr"],
			}),
			makeNode({
				id: "n-nonl0-big",
				hostname: "nonl0-big",
				memGiB: 64n,
				usedGiB: 2n,
				caps: ["falsim-rootfs", "falsim-rootfs-incr"],
			}),
			makeNode({
				id: "n-ubu1",
				hostname: "ubu1",
				memGiB: 18n,
				usedGiB: 8n,
				caps: ["falsim-l0", "falsim-rootfs", "falsim-rootfs-incr"],
			}),
			makeNode({
				id: "n-vultr",
				hostname: "vultr-ord-b92f",
				memGiB: 167n,
				usedGiB: 20n,
				caps: ["falsim-l0", "falsim-rootfs", "falsim-rootfs-incr"],
			}),
		];

		const calls: Array<{ nodeId: string; fencingToken: bigint }> = [];
		let nextFence = 10n;
		let failFirst: Error | null = null;
		const ctrl = {
			now: () => 1_800_000_000_000,
			waitUntil: () => {},
			withOnline: (n: unknown) => n,
			tunnel: {
				isConnected: () => true,
				callUnary: async (
					nodeId: string,
					_host: string,
					_proc: string,
					_reqSchema: unknown,
					req: { fencingToken?: bigint },
				) => {
					calls.push({ nodeId, fencingToken: req.fencingToken ?? 0n });
					if (calls.length === 1 && failFirst) {
						throw failFirst;
					}
					return create(FalsimRootfsSnapshotSchema, {
						project: "cladefs",
						name: "sancov-x86_64",
						sizeBytes: 512n << 20n,
						cell: create(CladefsCellSchema, { tenant: 0n, cell: 42n, version: 1n }),
					});
				},
			},
			store: {
				meta: { get: () => null },
				fleet: { list: () => fleetNodes },
				cladefs: { nextFencingToken: () => ++nextFence },
				falsim: {
					insertRootfs: (rec: { id: string; project: string; name: string }) =>
						create(FalsimRootfsSnapshotSchema, {
							id: rec.id,
							project: rec.project,
							name: rec.name,
						}),
				},
			},
		} as unknown as ControllerContext;

		const svc = createFalsimService(ctrl);
		const values = createContextValues().set(CALLER_KEY, {
			login: "test@example.com",
			role: "admin",
		} as never);
		const ctx = {
			signal: new AbortController().signal,
			values,
		} as unknown as HandlerContext;

		// 1. Picks falsim-l0 worker with the most actual free RAM (vultr-ord-b92f) first.
		await svc.commitFalsimRootfs(
			create(CommitFalsimRootfsRequestSchema, {
				project: "cladefs",
				name: "sancov-x86_64",
				sizeMib: 512,
				tarData: new Uint8Array([1, 2, 3]),
			}),
			ctx,
		);
		expect(calls.map((c) => c.nodeId)).toEqual(["n-vultr"]);

		// 2. When the top worker returns Conflict (e.g. insufficient memory budget),
		//    fails over to the next falsim-l0 worker (ubu1) with a fresh fencing token.
		calls.length = 0;
		failFirst = hotbedError(
			ErrorCode.Conflict,
			"insufficient memory budget on node vultr-ord-b92f",
		);
		await svc.commitFalsimRootfs(
			create(CommitFalsimRootfsRequestSchema, {
				project: "cladefs",
				name: "sancov-x86_64",
				sizeMib: 512,
				tarData: new Uint8Array([1, 2, 3]),
			}),
			ctx,
		);
		expect(calls.map((c) => c.nodeId)).toEqual(["n-vultr", "n-ubu1"]);
		expect(calls[1].fencingToken).toBeGreaterThan(calls[0].fencingToken);

		// 3. Non-retryable errors (e.g. InvalidArgs) are NOT retried on another node.
		calls.length = 0;
		failFirst = hotbedError(ErrorCode.InvalidArgs, "corrupt tar payload");
		await expect(
			svc.commitFalsimRootfs(
				create(CommitFalsimRootfsRequestSchema, {
					project: "cladefs",
					name: "sancov-x86_64",
					sizeMib: 512,
					tarData: new Uint8Array([1, 2, 3]),
				}),
				ctx,
			),
		).rejects.toThrow(/corrupt tar payload/);
		expect(calls.map((c) => c.nodeId)).toEqual(["n-vultr"]);
	});

	it("places multi-shard L0 falsim runs by available memory budget, shrinks when needed, fails fast when none fit, and fails over on stale-heartbeat rejection", async () => {
		const MiB = 1024n * 1024n;
		const GiB = 1024n * MiB;
		const makeNode = (opts: {
			id: string;
			hostname: string;
			memMiB: bigint;
			reservedMiB?: bigint;
			usedMiB?: bigint;
		}) => ({
			node: create(NodeSchema, {
				id: opts.id,
				hostname: opts.hostname,
				online: true,
				draining: false,
				reserved: false,
			}),
			hb: create(HeartbeatRequestSchema, {
				resources: create(ResourcesSchema, {
					os: "linux",
					arch: "amd64",
					memoryBytes: opts.memMiB * MiB,
					capabilities: ["falsim-l0", "falsim-snap-read"],
				}),
				usage: create(NodeUsageSchema, {
					memoryUsedBytes: (opts.usedMiB ?? 0n) * MiB,
				}),
				reservedMemoryBytes: (opts.reservedMiB ?? 0n) * MiB,
				admission: create(AdmissionSchema, { holding: false }),
			}),
		});

		const makeHarness = (
			fleetNodes: ReturnType<typeof makeNode>[],
			onStart?: (nodeId: string, shardIndex: number, shardCount: number) => void,
		) => {
			const dispatches: Array<{ nodeId: string; shardIndex: number; shardCount: number }> = [];
			const reassignments: Array<{ shardIndex: number; nodeId: string; hostname: string }> = [];
			let createdRun: ReturnType<typeof create<typeof FalsimRunSchema>> | null = null;
			const ctrl = {
				now: () => 1_800_000_000_000,
				waitUntil: () => {},
				withOnline: (n: unknown) => n,
				tunnel: {
					isConnected: () => true,
					callUnary: async (
						nodeId: string,
						_host: string,
						_proc: string,
						_reqSchema: unknown,
						req: { runId: string; shardIndex: number; shardCount: number },
					) => {
						dispatches.push({ nodeId, shardIndex: req.shardIndex, shardCount: req.shardCount });
						onStart?.(nodeId, req.shardIndex, req.shardCount);
						return create(WorkerFalsimShardStatusSchema, {
							runId: req.runId,
							shardIndex: req.shardIndex,
							state: "running",
							startedAt: 1_800_000_000_000n,
						});
					},
				},
				store: {
					meta: { get: () => null },
					fleet: { list: () => fleetNodes },
					falsim: {
						createRun: (input: {
							id: string;
							shardsRequested: number;
							shards: Array<{
								shardIndex: number;
								shardCount: number;
								nodeId: string;
								hostname: string;
							}>;
						}) => {
							createdRun = create(FalsimRunSchema, {
								id: input.id,
								state: "running",
								shardsRequested: input.shardsRequested,
								shards: input.shards.map((s) =>
									create(FalsimShardSchema, {
										shardIndex: s.shardIndex,
										shardCount: s.shardCount,
										nodeId: s.nodeId,
										hostname: s.hostname,
										state: "dispatching",
									}),
								),
							});
							return createdRun;
						},
						getRun: () => (createdRun ? { run: createdRun } : null),
						reassignShard: (
							_runId: string,
							shardIndex: number,
							nodeId: string,
							hostname: string,
						) => {
							reassignments.push({ shardIndex, nodeId, hostname });
							const s = createdRun?.shards.find((x) => x.shardIndex === shardIndex);
							if (s) {
								s.nodeId = nodeId;
								s.hostname = hostname;
							}
						},
						updateShard: (input: { shardIndex: number; state: string; error?: string }) => {
							const s = createdRun?.shards.find((x) => x.shardIndex === input.shardIndex);
							if (s) {
								s.state = input.state;
								if (input.error) s.error = input.error;
							}
						},
						updateRun: (_id: string, patch: { state?: string; error?: string }) => {
							if (createdRun) {
								if (patch.state) createdRun.state = patch.state;
								if (patch.error) createdRun.error = patch.error;
							}
							return true;
						},
					},
				},
			} as unknown as ControllerContext;

			const svc = createFalsimService(ctrl);
			const values = createContextValues().set(CALLER_KEY, {
				login: "test@example.com",
				role: "admin",
			} as never);
			const ctx = {
				signal: new AbortController().signal,
				values,
			} as unknown as HandlerContext;
			return { svc, ctx, dispatches, reassignments, getRun: () => createdRun };
		};

		// 1. Exact reproduction: 2 shards @ 9856 MiB with ubu1 (18.5 GiB total, 10.2 GiB reserved -> 8.3 GiB free)
		//    and vultr-ord-b92f (167 GiB total, 40 GiB reserved -> 127 GiB free).
		//    Both shards must land on vultr-ord-b92f; ubu1 must NOT be assigned a shard.
		{
			const h = makeHarness([
				makeNode({ id: "n-ubu1", hostname: "ubu1", memMiB: 18921n, reservedMiB: 10406n }),
				makeNode({
					id: "n-vultr",
					hostname: "vultr-ord-b92f",
					memMiB: 171557n,
					reservedMiB: 40642n,
				}),
			]);
			const run = await h.svc.startFalsimRun(
				create(StartFalsimRunRequestSchema, {
					project: "cladefs",
					kind: "explore",
					specJson: '{"nodes":[]}',
					shards: 2,
					memBytes: 9856n * MiB,
				}),
				h.ctx,
			);
			expect(run.shards).toHaveLength(2);
			expect(h.dispatches.map((d) => d.nodeId)).toEqual(["n-vultr", "n-vultr"]);
		}

		// 2. When both nodes have sufficient memory headroom, spread across distinct nodes.
		{
			const h = makeHarness([
				makeNode({ id: "n-ubu1", hostname: "ubu1", memMiB: 18921n, reservedMiB: 4096n }),
				makeNode({
					id: "n-vultr",
					hostname: "vultr-ord-b92f",
					memMiB: 171557n,
					reservedMiB: 20480n,
				}),
			]);
			await h.svc.startFalsimRun(
				create(StartFalsimRunRequestSchema, {
					project: "cladefs",
					kind: "explore",
					specJson: '{"nodes":[]}',
					shards: 2,
					memBytes: 4n * GiB,
				}),
				h.ctx,
			);
			expect(h.dispatches.map((d) => d.nodeId)).toEqual(["n-vultr", "n-ubu1"]);
		}

		// 3. Physical memory usage (usage.memoryUsedBytes) also disqualifies tight nodes.
		{
			const h = makeHarness([
				makeNode({
					id: "n-ubu1",
					hostname: "ubu1",
					memMiB: 18921n,
					reservedMiB: 0n,
					usedMiB: 14000n,
				}),
				makeNode({
					id: "n-vultr",
					hostname: "vultr-ord-b92f",
					memMiB: 171557n,
					reservedMiB: 0n,
					usedMiB: 20480n,
				}),
			]);
			await h.svc.startFalsimRun(
				create(StartFalsimRunRequestSchema, {
					project: "cladefs",
					kind: "explore",
					specJson: '{"nodes":[]}',
					shards: 2,
					memBytes: 9856n * MiB,
				}),
				h.ctx,
			);
			expect(h.dispatches.map((d) => d.nodeId)).toEqual(["n-vultr", "n-vultr"]);
		}

		// 4. Multi-shard explore gracefully shrinks shard count when total cluster capacity
		//    only fits fewer shards than requested (instead of launching and failing extra shards).
		{
			const h = makeHarness([
				makeNode({ id: "n-ubu1", hostname: "ubu1", memMiB: 18921n, reservedMiB: 12000n }),
				makeNode({
					id: "n-vultr",
					hostname: "vultr-ord-b92f",
					memMiB: 20480n,
					reservedMiB: 6144n,
				}),
			]);
			const run = await h.svc.startFalsimRun(
				create(StartFalsimRunRequestSchema, {
					project: "cladefs",
					kind: "explore",
					specJson: '{"nodes":[]}',
					shards: 3,
					memBytes: 9856n * MiB,
				}),
				h.ctx,
			);
			expect(run.shards).toHaveLength(1);
			expect(h.dispatches).toEqual([{ nodeId: "n-vultr", shardIndex: 0, shardCount: 1 }]);
		}

		// 5. When NO node has memory budget for even 1 shard, reject upfront with NodesBusy
		//    before creating a run or starting any shard.
		{
			const h = makeHarness([
				makeNode({ id: "n-ubu1", hostname: "ubu1", memMiB: 18921n, reservedMiB: 12000n }),
				makeNode({
					id: "n-vultr",
					hostname: "vultr-ord-b92f",
					memMiB: 16384n,
					reservedMiB: 10240n,
				}),
			]);
			await expect(
				h.svc.startFalsimRun(
					create(StartFalsimRunRequestSchema, {
						project: "cladefs",
						kind: "explore",
						specJson: '{"nodes":[]}',
						shards: 2,
						memBytes: 9856n * MiB,
					}),
					h.ctx,
				),
			).rejects.toThrow(/insufficient memory budget.*9856 MiB.*ubu1:.*vultr-ord-b92f:/);
			expect(h.dispatches).toHaveLength(0);
			expect(h.getRun()).toBeNull();
		}

		// 6. Stale-heartbeat race: ubu1 initially looks free, rejects with legacy Conflict
		//    "insufficient memory budget", and controller fails over shard 1 to vultr-ord-b92f.
		{
			let rejectedUbu1 = false;
			const h = makeHarness(
				[
					makeNode({ id: "n-ubu1", hostname: "ubu1", memMiB: 18921n, reservedMiB: 4096n }),
					makeNode({
						id: "n-vultr",
						hostname: "vultr-ord-b92f",
						memMiB: 171557n,
						reservedMiB: 20480n,
					}),
				],
				(nodeId) => {
					if (nodeId === "n-ubu1" && !rejectedUbu1) {
						rejectedUbu1 = true;
						throw hotbedError(
							ErrorCode.Conflict,
							"insufficient memory budget on node ubu1 for L0 falsim (9856 MiB requested)",
						);
					}
				},
			);
			const run = await h.svc.startFalsimRun(
				create(StartFalsimRunRequestSchema, {
					project: "cladefs",
					kind: "explore",
					specJson: '{"nodes":[]}',
					shards: 2,
					memBytes: 9856n * MiB,
				}),
				h.ctx,
			);
			expect(h.reassignments).toEqual([
				{ shardIndex: 1, nodeId: "n-vultr", hostname: "vultr-ord-b92f" },
			]);
			expect(
				(run.shards ?? []).map((s) => ({ idx: s.shardIndex, node: s.nodeId, state: s.state })),
			).toEqual([
				{ idx: 0, node: "n-vultr", state: "running" },
				{ idx: 1, node: "n-vultr", state: "running" },
			]);
		}
	});

	it("routes cpu=v3 and legacy replay-repro runs to falsim-l0-v3 (ERMS) hosts and excludes v3-compat-only hosts", async () => {
		expect(requiresFullV3Cpu("replay-repro", "amd64", '{"cpu":"v3","spec":{"nodes":[]}}')).toBe(
			true,
		);
		expect(
			requiresFullV3Cpu("replay-repro", "amd64", '{"cpu":"x86-64-v3","spec":{"nodes":[]}}'),
		).toBe(true);
		// Legacy repro artifacts without an explicit cpu field default to full v3 in falsim.
		expect(requiresFullV3Cpu("replay-repro", "amd64", '{"spec":{"nodes":[]}}')).toBe(true);
		expect(
			requiresFullV3Cpu("replay-repro", "amd64", '{"cpu":"v3-compat","spec":{"nodes":[]}}'),
		).toBe(false);
		expect(requiresFullV3Cpu("replay-repro", "amd64", '{"cpu":"host","spec":{"nodes":[]}}')).toBe(
			false,
		);
		expect(requiresFullV3Cpu("replay-repro", "arm64", '{"cpu":"v3","spec":{"nodes":[]}}')).toBe(
			false,
		);
		expect(requiresFullV3Cpu("explore", "amd64", '{"nodes":[]}')).toBe(false);
		expect(requiresFullV3Cpu("explore", "amd64", '{"nodes":[]}', '{"cpu":"v3"}')).toBe(true);

		const GiB = 1024n * 1024n * 1024n;
		const makeNode = (id: string, hostname: string, memGiB: bigint, caps: string[]) => ({
			node: create(NodeSchema, {
				id,
				hostname,
				online: true,
				draining: false,
				reserved: false,
			}),
			hb: create(HeartbeatRequestSchema, {
				resources: create(ResourcesSchema, {
					os: "linux",
					arch: "amd64",
					memoryBytes: memGiB * GiB,
					capabilities: caps,
				}),
				admission: create(AdmissionSchema, { holding: false }),
			}),
		});

		const runOn = async (
			fleetNodes: ReturnType<typeof makeNode>[],
			kind: string,
			specJson: string,
		) => {
			const dispatches: string[] = [];
			let createdRun: ReturnType<typeof create<typeof FalsimRunSchema>> | null = null;
			const ctrl = {
				now: () => 1_800_000_000_000,
				waitUntil: () => {},
				withOnline: (n: unknown) => n,
				tunnel: {
					isConnected: () => true,
					callUnary: async (
						nodeId: string,
						_host: string,
						_proc: string,
						_reqSchema: unknown,
						req: { runId: string; shardIndex: number },
					) => {
						dispatches.push(nodeId);
						return create(WorkerFalsimShardStatusSchema, {
							runId: req.runId,
							shardIndex: req.shardIndex,
							state: "running",
							startedAt: 1_800_000_000_000n,
						});
					},
				},
				store: {
					meta: { get: () => null },
					fleet: { list: () => fleetNodes },
					falsim: {
						getRootfs: (ref: string) => ({
							imageFormat: "mount-tar",
							snapshot: create(FalsimRootfsSnapshotSchema, {
								project: ref.endsWith("-foreign") ? "other" : "cladefs",
								rootRef: ref,
								rootHash: "a".repeat(64),
								sizeBytes: 1024n,
								cell: { cell: 2n, version: 1n },
							}),
						}),
						createRun: (input: {
							id: string;
							shardsRequested: number;
							shards: Array<{ shardIndex: number; nodeId: string; hostname: string }>;
						}) => {
							createdRun = create(FalsimRunSchema, {
								id: input.id,
								state: "running",
								shardsRequested: input.shardsRequested,
								shards: input.shards.map((s) =>
									create(FalsimShardSchema, {
										shardIndex: s.shardIndex,
										nodeId: s.nodeId,
										hostname: s.hostname,
										state: "dispatching",
									}),
								),
							});
							return createdRun;
						},
						getRun: () => (createdRun ? { run: createdRun } : null),
						updateShard: () => {},
						updateRun: () => true,
					},
				},
			} as unknown as ControllerContext;
			const svc = createFalsimService(ctrl);
			const values = createContextValues().set(CALLER_KEY, {
				login: "test@example.com",
				role: "admin",
			} as never);
			const ctx = { signal: new AbortController().signal, values } as unknown as HandlerContext;
			await svc.startFalsimRun(
				create(StartFalsimRunRequestSchema, {
					project: "cladefs",
					kind,
					specJson,
					shards: 1,
				}),
				ctx,
			);
			return dispatches;
		};

		const vultrCompat = makeNode("n-vultr", "vultr-ord-b92f", 167n, [
			"falsim-l0",
			"falsim-l0-v3-compat",
			"falsim-snap-read",
		]);
		const ubu1V3 = makeNode("n-ubu1", "ubu1", 18n, [
			"falsim-l0",
			"falsim-l0-v3",
			"falsim-snap-read",
		]);

		// Neither ordinary runs nor nested reproducers may reach a pre-mount
		// worker, even when it has the most free memory.
		const upgraded = makeNode("n-mounts", "new", 18n, [
			"falsim-l0",
			"falsim-snap-read",
			"falsim-mounts",
		]);
		const mountSpec = {
			nodes: [{ mounts: [{ source: "cladefs-snap://fsnap-app/tool", target: "/tool" }] }],
		};
		for (const kind of ["run", "explore", "replay-repro"]) {
			const spec = JSON.stringify(
				kind === "replay-repro" ? { cpu: "v3-compat", spec: mountSpec } : mountSpec,
			);
			expect(await runOn([vultrCompat, upgraded], kind, spec)).toEqual(["n-mounts"]);
			await expect(runOn([vultrCompat], kind, spec)).rejects.toThrow(/falsim-mounts/);
			await expect(
				runOn([upgraded], kind, spec.replace("fsnap-app", "fsnap-foreign")),
			).rejects.toThrow(/project/);
		}

		// 1. replay-repro with cpu="v3" routes to ubu1 (ERMS) despite vultr having 9x more RAM.
		expect(
			await runOn([vultrCompat, ubu1V3], "replay-repro", '{"cpu":"v3","spec":{"nodes":[]}}'),
		).toEqual(["n-ubu1"]);

		// 2. Legacy replay-repro without cpu field also routes to ubu1 (ERMS).
		expect(await runOn([vultrCompat, ubu1V3], "replay-repro", '{"spec":{"nodes":[]}}')).toEqual([
			"n-ubu1",
		]);

		// 3. replay-repro with cpu="v3-compat" can still pick larger vultr-ord-b92f.
		expect(
			await runOn([vultrCompat, ubu1V3], "replay-repro", '{"cpu":"v3-compat","spec":{"nodes":[]}}'),
		).toEqual(["n-vultr"]);

		// 4. explore (auto cpu) still picks larger vultr-ord-b92f.
		expect(await runOn([vultrCompat, ubu1V3], "explore", '{"nodes":[]}')).toEqual(["n-vultr"]);

		// 5. cpu="v3" fails cleanly upfront when only a v3-compat-only node is online.
		await expect(
			runOn([vultrCompat], "replay-repro", '{"cpu":"v3","spec":{"nodes":[]}}'),
		).rejects.toThrow(/falsim-l0-v3.*ERMS/);

		// 6. Specs declaring EbpfSpec::RustSource route only to falsim-ebpf-rust nodes.
		expect(requiresEbpfRust('{"nodes":[]}')).toBe(false);
		expect(requiresEbpfRust('{"ebpf":[{"kind":"program","hooks":[]}]}')).toBe(false);
		expect(requiresEbpfRust('{"ebpf":[{"kind":"rust_source","source":"fn a(){}"}]}')).toBe(true);
		expect(
			requiresEbpfRust(
				'{"nodes":[{"name":"n1","ebpf":[{"kind":"rust_source","source":"fn a(){}"}]}]}',
			),
		).toBe(true);
		expect(requiresEbpfRust('{"spec":{"ebpf":[{"kind":"rust_source","source":"fn a(){}"}]}}')).toBe(
			true,
		);

		const rustCapable = makeNode("n-bpf", "ubu1", 18n, [
			"falsim-l0",
			"falsim-l0-v3",
			"falsim-snap-read",
			"falsim-ebpf-rust",
		]);
		const rustSpec = JSON.stringify({
			ebpf: [{ kind: "rust_source", name: "det", source: "// rust ebpf" }],
			nodes: [],
		});
		expect(await runOn([vultrCompat, rustCapable], "explore", rustSpec)).toEqual(["n-bpf"]);
		await expect(runOn([vultrCompat], "explore", rustSpec)).rejects.toThrow(/falsim-ebpf-rust/);
	});
});
