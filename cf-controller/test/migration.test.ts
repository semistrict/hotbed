import { env, runInDurableObject, SELF } from "cloudflare:test";
import { create, fromBinary, toBinary } from "@bufbuild/protobuf";
import { createClient, type Interceptor } from "@connectrpc/connect";
import { createFetchClient } from "@connectrpc/connect/protocol";
import { createTransport } from "@connectrpc/connect/protocol-connect";
import { describe, expect, it } from "vite-plus/test";
import type { BuildDistributor } from "../src/builds.ts";
import {
	MAINTENANCE_STEP_TIMEOUT_MS,
	type ControllerDO,
	type ControllerEnv,
} from "../src/controller-do.ts";
import {
	AbortWorkspaceMigrationRequestSchema,
	AbortWorkspaceMigrationResponseSchema,
	AdmissionSchema,
	AllowWorkspacePreCopyResponseSchema,
	AdmissionSignalSchema,
	CheckpointSchema,
	CloudNodeState,
	CloudService,
	ClusterService,
	CommandSchema,
	CommandState,
	CreateWorkspaceRequestSchema,
	EventSchema,
	FinalizeWorkspaceMigrationRequestSchema,
	FinalizeWorkspaceMigrationResponseSchema,
	FreezeWorkspaceMigrationRequestSchema,
	FreezeWorkspaceMigrationResponseSchema,
	HeartbeatRequestSchema,
	ImportWorkspaceMigrationRequestSchema,
	ImportWorkspaceMigrationResponseSchema,
	ManagedArtifactSchema,
	MigrationPayloadSchema,
	NodeSchema,
	OutputQuerySchema,
	PreCopyWorkspaceRequestSchema,
	PreCopyWorkspaceResponseSchema,
	PrepareWorkspaceMigrationRequestSchema,
	PrepareWorkspaceMigrationResponseSchema,
	PushEventsRequestSchema,
	QueryOutputRequestSchema,
	ReadKeptLogRequestSchema,
	ReadKeptLogResponseSchema,
	RelayCloudRequestRequestSchema,
	RelayCloudRequestResponseSchema,
	ResourcesSchema,
	RunCommandRequestSchema,
	SessionService,
	WorkerConfigSchema,
	WorkerSystemConfigSchema,
	WorkspaceChangeSchema,
	WorkspaceSchema,
	WorkspaceService,
	WorkspaceState,
	WriteKeptLogRequestSchema,
	WriteKeptLogResponseSchema,
	CommandChangeSchema,
	type CommandOutputChunk,
} from "../src/gen/hotbed/v1/hotbed_pb.ts";
import {
	buildCandidates,
	candidateUnfit,
	chooseMigrationTarget,
	migrationTargetUnfit,
	type NodeView,
} from "../src/placement.ts";
import {
	capabilitiesCommandsNeed,
	migrateWorkspace,
	RECONCILE_RPC_TIMEOUT_MS,
	RECONCILE_STEP_BUDGET_MS,
	reconcilePendingMigrations,
} from "../src/services/migration.ts";
import { KeptLogCopies } from "../src/services/kept-log-copies.ts";
import {
	hasPendingMigrations,
	PENDING_MIGRATIONS_META_KEY,
	type PendingMigrationRecord,
} from "../src/services/pending-migrations.ts";
import type { TunnelDownMessage, TunnelUpMessage } from "../src/tunnel.ts";

const OWNER_TOKEN = "test-owner-secret";
const JOIN_TOKEN = "test-join-secret";

function encodeBase64(bytes: Uint8Array): string {
	let bin = "";
	const chunk = 0x8000;
	for (let i = 0; i < bytes.length; i += chunk) {
		bin += String.fromCharCode(...bytes.subarray(i, i + chunk));
	}
	return btoa(bin);
}

function decodeBase64(b64: string): Uint8Array {
	if (!b64) return new Uint8Array(0);
	const bin = atob(b64);
	const out = new Uint8Array(bin.length);
	for (let i = 0; i < bin.length; i++) out[i] = bin.charCodeAt(i);
	return out;
}

function makeTransport(token: string, extraHeaders?: Record<string, string>) {
	const authInterceptor: Interceptor = (next) => async (req) => {
		req.header.set("Authorization", `Bearer ${token}`);
		for (const [k, v] of Object.entries(extraHeaders ?? {})) {
			req.header.set(k, v);
		}
		return next(req);
	};
	return createTransport({
		httpClient: createFetchClient((input, init) => SELF.fetch(input, init)),
		baseUrl: "https://controller.test",
		useBinaryFormat: true,
		interceptors: [authInterceptor],
		sendCompression: null,
		acceptCompression: [],
		compressMinBytes: 0,
		readMaxBytes: 0xffffffff,
		writeMaxBytes: 0xffffffff,
	});
}

function ownerClients() {
	const transport = makeTransport(OWNER_TOKEN, { "X-Hotbed-Host": "macbook" });
	return {
		cluster: createClient(ClusterService, transport),
		sessions: createClient(SessionService, transport),
		workspaces: createClient(WorkspaceService, transport),
		cloud: createClient(CloudService, transport),
	};
}

let incarnations = 0n;

/** What a worker says of its cladefsd, for cells to move from it and to it. */
function cladefsOf(hostname: string) {
	return {
		cladefsIncarnation: ++incarnations,
		cladefsPeerAddr: `${hostname}:9185`,
		cladefsPeerSite: "home",
	};
}

async function joinAndConnectWorker(
	hostname: string,
	opts: {
		arch?: string;
		os?: string;
		cpuVendor?: string;
		runtimes?: string[];
		capabilities?: string[];
		onFrame: (msg: TunnelDownMessage, send: (up: TunnelUpMessage) => void) => void;
	},
) {
	const nodeId = `node-${hostname}`;
	const joinClient = createClient(
		ClusterService,
		makeTransport(JOIN_TOKEN, { "X-Hotbed-Node-Id": nodeId, "X-Hotbed-Host": hostname }),
	);
	const joined = await joinClient.join({});
	const workerToken = joined.workerToken;
	const workerCluster = createClient(ClusterService, makeTransport(workerToken));
	const hb = () =>
		workerCluster.heartbeat(
			create(HeartbeatRequestSchema, {
				clusterId: joined.clusterId,
				...cladefsOf(hostname),
				resources: create(ResourcesSchema, {
					arch: opts.arch ?? "amd64",
					os: opts.os ?? "linux",
					cpuVendor: opts.cpuVendor ?? "AuthenticAMD",
					cpus: 8,
					memoryBytes: 32n * 1024n * 1024n * 1024n,
					runtimes: opts.runtimes ?? ["vm"],
					capabilities: opts.capabilities ?? ["snapshots", "http-proxy", "move", "move-running"],
				}),
			}),
		);
	await hb();

	const res = await SELF.fetch("https://controller.test/ws/worker", {
		headers: {
			Upgrade: "websocket",
			Authorization: `Bearer ${workerToken}`,
			"X-Hotbed-Node-Id": nodeId,
			"X-Hotbed-Host": hostname,
		},
	});
	expect(res.status).toBe(101);
	const ws = res.webSocket!;
	ws.accept();
	const send = (up: TunnelUpMessage) => ws.send(JSON.stringify(up));
	ws.addEventListener("message", (ev) => {
		if (typeof ev.data !== "string" || ev.data === "ping" || ev.data === "pong") return;
		const msg = JSON.parse(ev.data) as TunnelDownMessage;
		opts.onFrame(msg, send);
	});
	return {
		nodeId,
		clusterId: joined.clusterId,
		token: workerToken,
		ws,
		workerCluster,
		heartbeat: hb,
	};
}

describe("migration placement rules", () => {
	function makeView(
		id: string,
		hostname: string,
		over?: Partial<{
			online: boolean;
			draining: boolean;
			drainReason: string;
			arch: string;
			os: string;
			cpuVendor: string;
			cpuTemplate: string;
			cpuFingerprint: string;
			runtimes: string[];
			capabilities: string[];
			memoryBytes: bigint;
			site: string;
		}>,
	): NodeView {
		const res = create(ResourcesSchema, {
			arch: over?.arch ?? "amd64",
			os: over?.os ?? "linux",
			cpuVendor: over?.cpuVendor ?? "AuthenticAMD",
			cpuTemplate: over?.cpuTemplate ?? "",
			cpuFingerprint: over?.cpuFingerprint ?? "",
			cpus: 8,
			memoryBytes: over?.memoryBytes ?? 32n * 1024n * 1024n * 1024n,
			runtimes: over?.runtimes ?? ["vm"],
			capabilities: over?.capabilities ?? ["move", "move-running"],
		});
		return {
			node: create(NodeSchema, {
				id,
				hostname,
				online: over?.online ?? true,
				draining: over?.draining ?? false,
				drainReason: over?.drainReason ?? "",
				resources: res,
			}),
			hb: create(HeartbeatRequestSchema, {
				resources: res,
				cladefsIncarnation: 7n,
				cladefsPeerSite: over?.site ?? "home",
			}),
			online: over?.online ?? true,
			tunnelConnected: true,
			bases: [],
			workspaces: [],
			commands: [],
		};
	}

	it("excludes draining nodes from normal placement", () => {
		const views = [makeView("n1", "ubu1", { draining: true, drainReason: "maintenance" })];
		const cs = buildCandidates(views, "proj", new Map());
		expect(candidateUnfit(cs[0], undefined, [])).toContain("draining (maintenance)");
	});

	it("enforces CPU vendor match for live migration but allows mismatch for cold migration", () => {
		const amd = makeView("n1", "amd-box", { cpuVendor: "AuthenticAMD" });
		const intel = makeView("n2", "intel-box", { cpuVendor: "GenuineIntel" });
		expect(
			migrationTargetUnfit(intel, {
				sourceNodeId: "n1",
				runtime: "vm",
				arch: "amd64",
				cpuVendor: "AuthenticAMD",
				live: true,
			}),
		).toContain("CPU vendor GenuineIntel, not AuthenticAMD");
		expect(
			migrationTargetUnfit(intel, {
				sourceNodeId: "n1",
				runtime: "vm",
				arch: "amd64",
				cpuVendor: "AuthenticAMD",
				live: false,
			}),
		).toBe("");
		expect(
			chooseMigrationTarget([amd, intel], {
				sourceNodeId: "n1",
				runtime: "vm",
				arch: "amd64",
				cpuVendor: "AuthenticAMD",
				live: false,
			}).node.hostname,
		).toBe("intel-box");
	});

	it("says a command run with an output filter needs output-filter of the node it moves to", () => {
		const plain = create(CommandSchema, { id: "plain", state: CommandState.RUNNING });
		const sifted = create(CommandSchema, {
			id: "sifted",
			state: CommandState.QUEUED,
			filter: { grep: ["FAIL"] },
		});
		expect(capabilitiesCommandsNeed([], [])).toEqual([]);
		expect(capabilitiesCommandsNeed([plain], [])).toEqual([]);
		expect(capabilitiesCommandsNeed([plain, sifted], [])).toEqual(["output-filter"]);
	});

	it("says a command that is to run on needs hotbed-keep of the node it moves to, once it has it", () => {
		const caps = ["move", "output-filter", "output-keep"];
		// Whether it has used hotbed-keep or not: its script may yet.
		for (const state of [
			CommandState.RUNNING,
			CommandState.PAUSED,
			CommandState.QUEUED,
			CommandState.PARKED,
		]) {
			const live = create(CommandSchema, { id: "live", state });
			expect(capabilitiesCommandsNeed([live], caps)).toEqual(["output-keep"]);
			expect(capabilitiesCommandsNeed([live], ["move"])).toEqual([]);
		}
		// One that ended has its output with the controller.
		const ended = create(CommandSchema, {
			id: "ended",
			state: CommandState.FAILED,
			filter: { grep: ["FAIL"] },
			kept: { count: 1 },
		});
		expect(capabilitiesCommandsNeed([ended], caps)).toEqual([]);
	});

	it("moves a workspace whose commands have output filters only to a worker that keeps them", () => {
		const opts = {
			sourceNodeId: "n1",
			runtime: "vm",
			arch: "amd64",
			live: true,
			requiredCapabilities: ["output-filter"],
		};
		const old = makeView("n2", "old-worker", { capabilities: ["move", "move-running"] });
		const upgraded = makeView("n3", "new-worker", {
			capabilities: ["move", "move-running", "output-filter"],
		});
		expect(migrationTargetUnfit(old, opts)).toContain("does not support output-filter");
		expect(migrationTargetUnfit(upgraded, opts)).toBe("");
		expect(chooseMigrationTarget([old, upgraded], opts).node.hostname).toBe("new-worker");
		// A workspace with no filtered command may still go to the older one.
		expect(migrationTargetUnfit(old, { ...opts, requiredCapabilities: [] })).toBe("");
	});

	it("requires the capability to move and excludes draining targets", () => {
		const src = makeView("n1", "src");
		const old = makeView("n2", "old-worker", { capabilities: ["snapshots"] });
		const draining = makeView("n3", "draining-box", { draining: true });
		const good = makeView("n4", "good-box");
		expect(
			migrationTargetUnfit(old, {
				sourceNodeId: "n1",
				runtime: "vm",
				arch: "amd64",
				live: true,
			}),
		).toContain("does not support workspace migration yet");
		// A different-arch/OS node (e.g. macOS arm64) without "move" must
		// report its arch/OS mismatch rather than a misleading "worker upgrade pending".
		const mac = makeView("n5", "mac", {
			arch: "arm64",
			os: "darwin",
			capabilities: ["snapshots"],
		});
		expect(
			migrationTargetUnfit(mac, {
				sourceNodeId: "n1",
				runtime: "vm",
				arch: "amd64",
				os: "linux",
				live: true,
			}),
		).toBe("mac is arm64, not amd64");
		expect(
			migrationTargetUnfit(draining, {
				sourceNodeId: "n1",
				runtime: "vm",
				arch: "amd64",
				live: true,
			}),
		).toContain("draining");
		expect(
			chooseMigrationTarget([src, old, draining, good], {
				sourceNodeId: "n1",
				runtime: "vm",
				arch: "amd64",
				live: true,
			}).node.hostname,
		).toBe("good-box");
	});

	it("moves to a node of another peer site too, but not to one whose cladefsd is down", () => {
		const opts = { sourceNodeId: "n1", runtime: "vm", arch: "amd64", live: false };
		// The site says which nodes are near each other, not which can hand cells over.
		const away = makeView("n2", "away", { site: "cloud" });
		const down = makeView("n3", "down");
		down.hb!.cladefsIncarnation = 0n;
		expect(migrationTargetUnfit(away, opts)).toBe("");
		expect(migrationTargetUnfit(down, opts)).toContain("does not say that its cladefsd runs");
	});

	it("allows migration when speculative diskRoomBytes is negative while real disk is healthy, and refuses when disk-free holds", () => {
		const src = makeView("n1", "src");
		const busyDiskRoom = makeView("n2", "busy-room");
		busyDiskRoom.hb!.diskRoomBytes = -2_650_667_827n;
		const fullDisk = makeView("n3", "full-disk");
		fullDisk.hb!.admission = create(AdmissionSchema, {
			holding: true,
			signals: [create(AdmissionSignalSchema, { name: "disk-free", holding: true, detail: "low" })],
		});
		const roomy = makeView("n4", "roomy");
		roomy.hb!.diskRoomBytes = 100_000_000_000n;

		// Negative speculative diskRoomBytes alone must NOT block migration (e.g. pinned --to).
		expect(
			migrationTargetUnfit(busyDiskRoom, {
				sourceNodeId: "n1",
				runtime: "vm",
				arch: "amd64",
				live: true,
				diskBytes: 6_546_944n,
			}),
		).toBe("");
		// Real disk-free admission hold DOES refuse migration.
		expect(
			migrationTargetUnfit(fullDisk, {
				sourceNodeId: "n1",
				runtime: "vm",
				arch: "amd64",
				live: true,
				diskBytes: 6_546_944n,
			}),
		).toContain("holding on disk-free");
		// Automatic selection still prefers the node with positive diskRoomBytes.
		expect(
			chooseMigrationTarget([src, busyDiskRoom, fullDisk, roomy], {
				sourceNodeId: "n1",
				runtime: "vm",
				arch: "amd64",
				live: true,
				diskBytes: 6_546_944n,
			}).node.hostname,
		).toBe("roomy");
	});

	it("enforces CPU fingerprint match for live migration across same-vendor generations but allows cold moves", () => {
		const zenPlus = "linux-x86_64:vendor_id=AuthenticAMD:cpu_family=23:model=24:stepping=1";
		const zen4 = "linux-x86_64:vendor_id=AuthenticAMD:cpu_family=25:model=117:stepping=2";
		const src = makeView("n1", "ubu2", { cpuVendor: "AuthenticAMD", cpuFingerprint: zenPlus });
		const otherGen = makeView("n2", "ubu1", { cpuVendor: "AuthenticAMD", cpuFingerprint: zen4 });
		const sameGen = makeView("n3", "ubu3", { cpuVendor: "AuthenticAMD", cpuFingerprint: zenPlus });
		const oldWorker = makeView("n4", "old-amd", { cpuVendor: "AuthenticAMD", cpuFingerprint: "" });

		// Live migration refuses a different CPU generation even within the same vendor.
		expect(
			migrationTargetUnfit(otherGen, {
				sourceNodeId: "n1",
				runtime: "vm",
				arch: "amd64",
				cpuVendor: "AuthenticAMD",
				cpuFingerprint: zenPlus,
				live: true,
			}),
		).toContain("CPU fingerprint");
		// Cold migration across different CPU generations is allowed.
		expect(
			migrationTargetUnfit(otherGen, {
				sourceNodeId: "n1",
				runtime: "vm",
				arch: "amd64",
				cpuVendor: "AuthenticAMD",
				cpuFingerprint: zenPlus,
				live: false,
			}),
		).toBe("");
		// Rolling upgrade: an older target worker that does not report cpuFingerprint yet falls back to cpuVendor.
		expect(
			migrationTargetUnfit(oldWorker, {
				sourceNodeId: "n1",
				runtime: "vm",
				arch: "amd64",
				cpuVendor: "AuthenticAMD",
				cpuFingerprint: zenPlus,
				live: true,
			}),
		).toBe("");
		// Auto-selection skips the mismatched generation and picks the matching fingerprint.
		expect(
			chooseMigrationTarget([src, otherGen, sameGen], {
				sourceNodeId: "n1",
				runtime: "vm",
				arch: "amd64",
				cpuVendor: "AuthenticAMD",
				cpuFingerprint: zenPlus,
				live: true,
			}).node.hostname,
		).toBe("ubu3");
	});

	it("allows cross-generation live migration when both hosts support the VM's portable CPU template, while refusing pre-template raw VMs and cross-vendor targets", () => {
		const zenPlus = "linux-x86_64:vendor_id=AuthenticAMD:cpu_family=23:model=24:stepping=1";
		const zen4 = "linux-x86_64:vendor_id=AuthenticAMD:cpu_family=25:model=117:stepping=2";
		const intelRaw = "linux-x86_64:vendor_id=GenuineIntel:cpu_family=6:model=143:stepping=8";
		const amdV3 = "linux-x86_64:vendor_id=AuthenticAMD:template=x86-64-v3";

		const dstZen4V3 = makeView("n2", "ubu1", {
			cpuVendor: "AuthenticAMD",
			cpuTemplate: "x86-64-v3",
			cpuFingerprint: zen4,
		});
		const dstZen4NoTpl = makeView("n3", "ubu1-old", {
			cpuVendor: "AuthenticAMD",
			cpuTemplate: "",
			cpuFingerprint: zen4,
		});
		const dstIntelV3 = makeView("n4", "intel1", {
			cpuVendor: "GenuineIntel",
			cpuTemplate: "x86-64-v3",
			cpuFingerprint: intelRaw,
		});

		// Preflight accepts cross-generation AMD target when both advertise x86-64-v3.
		expect(
			migrationTargetUnfit(dstZen4V3, {
				sourceNodeId: "n1",
				runtime: "vm",
				arch: "amd64",
				cpuVendor: "AuthenticAMD",
				cpuFingerprint: zenPlus,
				cpuTemplateFingerprint: amdV3,
				live: true,
			}),
		).toBe("");
		// Post-prepare exact check accepts templated AMD VM on Zen 4 target supporting x86-64-v3.
		expect(
			migrationTargetUnfit(dstZen4V3, {
				sourceNodeId: "n1",
				runtime: "vm",
				arch: "amd64",
				cpuVendor: "AuthenticAMD",
				cpuFingerprint: amdV3,
				live: true,
			}),
		).toBe("");
		// Post-prepare exact check still refuses an older host-passthrough VM on a different AMD generation.
		expect(
			migrationTargetUnfit(dstZen4V3, {
				sourceNodeId: "n1",
				runtime: "vm",
				arch: "amd64",
				cpuVendor: "AuthenticAMD",
				cpuFingerprint: zenPlus,
				live: true,
			}),
		).toContain("CPU fingerprint");
		// Target without portable template support cannot receive a templated VM.
		expect(
			migrationTargetUnfit(dstZen4NoTpl, {
				sourceNodeId: "n1",
				runtime: "vm",
				arch: "amd64",
				cpuVendor: "AuthenticAMD",
				cpuFingerprint: amdV3,
				live: true,
			}),
		).toContain("no portable CPU template");
		// Cross-vendor (AMD -> Intel) is still refused even when both support x86-64-v3.
		expect(
			migrationTargetUnfit(dstIntelV3, {
				sourceNodeId: "n1",
				runtime: "vm",
				arch: "amd64",
				cpuVendor: "AuthenticAMD",
				cpuFingerprint: amdV3,
				live: true,
			}),
		).toContain("incompatible");
	});
});

describe("copying what a run kept to the worker it moves to", () => {
	/** A controller with a source whose log grows by `grows` bytes a read, and a target that takes it. */
	function copying(size: number, grows: number, part = 1 << 20) {
		const log = { size, copied: 0, reads: 0 };
		const callUnary = async (
			node: string,
			_host: string,
			procedure: string,
			_req: unknown,
			req: { commandId: string; offset?: bigint; chunks?: CommandOutputChunk[] },
		) => {
			expect(req.commandId).toBe("c1");
			if (procedure.endsWith("/ReadKeptLog")) {
				expect(node).toBe("src");
				log.reads++;
				const offset = Number(req.offset);
				const end = Math.min(offset + part, log.size);
				const res = create(ReadKeptLogResponseSchema, {
					size: BigInt(log.size),
					chunks:
						end > offset
							? [{ offset: BigInt(offset), nextOffset: BigInt(end), data: new Uint8Array(1) }]
							: [],
				});
				log.size += grows;
				return res;
			}
			expect([node, procedure]).toEqual(["dst", "/hotbed.v1.WorkspaceService/WriteKeptLog"]);
			for (const c of req.chunks!) {
				expect(Number(c.offset)).toBe(log.copied);
				log.copied = Number(c.nextOffset);
			}
			return create(WriteKeptLogResponseSchema);
		};
		const copies = new KeptLogCopies(
			{ tunnel: { callUnary } } as never,
			{ id: "src", host: "src" },
			{ id: "dst", host: "dst" },
			undefined,
		);
		return { log, copies };
	}

	it("copies most of it ahead, and what it got since once the run is paused", async () => {
		const { log, copies } = copying(9 << 20, 100 << 10);
		await copies.copyAhead(["c1"]);
		expect(log.size - log.copied).toBeLessThanOrEqual(1 << 20);
		const [reads, size] = [log.reads, log.size];
		await expect(copies.finish("c1", BigInt(size))).resolves.toBeUndefined();
		expect(log.copied).toBeGreaterThanOrEqual(size);
		expect(log.reads - reads).toBe(1);
	});

	it("does not go after a log that grows as fast as it is copied for ever", async () => {
		const { log, copies } = copying(4 << 20, 2 << 20);
		await copies.copyAhead(["c1"]);
		expect(log.reads).toBeLessThan(200);
	});

	it("refuses to go on without all of it", async () => {
		const { copies } = copying(3 << 20, 0);
		await expect(copies.finish("c1", 4n << 20n)).rejects.toThrow(
			/copied 3145728 of the 4194304 bytes command c1 kept/,
		);
		await expect(copying(0, 0).copies.finish("c1", 5n)).rejects.toThrow(/copied 0 of the 5 bytes/);
	});
});

describe("live migration, draining, rollback, cutover proxy, and stale-event immunity", () => {
	it("migrates a live workspace with running command, rides out cutover for proxy & QueryOutput, ignores stale source events, and supports drain/uncordon", async () => {
		const clients = ownerClients();
		const suffix = `${Date.now()}-${Math.floor(Math.random() * 10000)}`;
		const project = `mig-${suffix}`;
		await clients.cluster.addProject({ name: project, repos: [] });

		const srcHost = `src-${suffix}`;
		const dstHost = `dst-${suffix}`;
		const wsId = { value: "" };
		const cmdId = { value: "" };
		let frozen = false;
		const preCopied: string[] = []; // from where
		const finalized: string[] = [];
		const aborted: string[] = [];
		let failImportOnce = false;
		let holdImportResolve: (() => void) | null = null;
		let importStartedResolve: (() => void) | null = null;
		const proxyHits: string[] = [];
		// What hotbed-keep kept of the run: only its worker has it.
		const keptLog = new TextEncoder().encode("1$ make test\n1| FAIL a\n1= exited 2\n");
		const keptAhead = 13; // of it, before the run was paused
		let keptCopy = new Uint8Array(0);
		let keptAtImport = "";

		const srcWorker = await joinAndConnectWorker(srcHost, {
			onFrame(msg, send) {
				if (msg.type === "http_req") {
					proxyHits.push(`src:${msg.path}`);
					send({
						type: "http_res",
						id: msg.id,
						status: 200,
						body: encodeBase64(new TextEncoder().encode("from-src")),
					});
					send({ type: "http_res_end", id: msg.id });
					return;
				}
				if (msg.type !== "rpc_req") return;
				const reply = <T extends object>(schema: Parameters<typeof toBinary>[0], val: T) => {
					send({
						type: "rpc_msg",
						id: msg.id,
						body: encodeBase64(toBinary(schema as never, val as never)),
					});
					send({ type: "rpc_end", id: msg.id });
				};
				switch (msg.procedure) {
					case "/hotbed.v1.WorkspaceService/CreateWorkspace": {
						const req = fromBinary(CreateWorkspaceRequestSchema, decodeBase64(msg.body));
						wsId.value = req.id;
						reply(
							WorkspaceSchema,
							create(WorkspaceSchema, {
								id: req.id,
								sessionId: req.sessionId,
								project,
								node: srcHost,
								runtime: "vm",
								state: WorkspaceState.ACTIVE,
							}),
						);
						break;
					}
					case "/hotbed.v1.WorkspaceService/RunCommand": {
						const req = fromBinary(RunCommandRequestSchema, decodeBase64(msg.body));
						cmdId.value = req.id;
						reply(
							CommandSchema,
							create(CommandSchema, {
								id: req.id,
								workspaceId: req.workspaceId,
								sessionId: session.id,
								argv: req.args.join(" "),
								state: CommandState.RUNNING,
								kept: { count: 1 },
							}),
						);
						break;
					}
					case "/hotbed.v1.WorkspaceService/AllowWorkspacePreCopy":
						reply(
							AllowWorkspacePreCopyResponseSchema,
							create(AllowWorkspacePreCopyResponseSchema, { cells: [{ cell: 7n }] }),
						);
						break;
					case "/hotbed.v1.WorkspaceService/PrepareWorkspaceMigration": {
						const req = fromBinary(PrepareWorkspaceMigrationRequestSchema, decodeBase64(msg.body));
						frozen = false;
						reply(
							PrepareWorkspaceMigrationResponseSchema,
							create(PrepareWorkspaceMigrationResponseSchema, {
								workspaceId: req.workspaceId,
								hasLiveVm: true,
								vmVcpus: 2,
								vmMemMib: 2048,
								cpuVendor: "AuthenticAMD",
								residentMemoryBytes: 256n * 1024n * 1024n,
								liveCommands: 1,
							}),
						);
						break;
					}
					case "/hotbed.v1.WorkspaceService/FreezeWorkspaceMigration": {
						const req = fromBinary(FreezeWorkspaceMigrationRequestSchema, decodeBase64(msg.body));
						expect(req.target?.cladefsIncarnation).toBeGreaterThan(0n);
						frozen = true;
						reply(
							FreezeWorkspaceMigrationResponseSchema,
							create(FreezeWorkspaceMigrationResponseSchema, {
								payload: create(MigrationPayloadSchema, {
									workspace: create(WorkspaceSchema, {
										id: req.workspaceId,
										sessionId: session.id,
										project,
										runtime: "vm",
										state: WorkspaceState.ACTIVE,
									}),
									commands: [
										{
											command: {
												id: cmdId.value,
												workspaceId: req.workspaceId,
												sessionId: session.id,
												state: CommandState.RUNNING,
												kept: { count: 1, failed: 1 },
											},
											keptLogSize: BigInt(keptLog.length),
										},
									],
								}),
								freezeMillis: 42n,
							}),
						);
						break;
					}
					case "/hotbed.v1.WorkspaceService/ReadKeptLog": {
						const req = fromBinary(ReadKeptLogRequestSchema, decodeBase64(msg.body));
						const offset = Number(req.offset);
						const size = frozen ? keptLog.length : keptAhead;
						const nextOffset = Math.min(offset + 10, size);
						reply(
							ReadKeptLogResponseSchema,
							create(ReadKeptLogResponseSchema, {
								size: BigInt(size),
								chunks:
									nextOffset > offset
										? [
												{
													offset: req.offset,
													nextOffset: BigInt(nextOffset),
													receivedAt: 1n,
													data: keptLog.slice(offset, nextOffset),
												},
											]
										: [],
							}),
						);
						break;
					}
					case "/hotbed.v1.WorkspaceService/FinalizeWorkspaceMigration": {
						const req = fromBinary(FinalizeWorkspaceMigrationRequestSchema, decodeBase64(msg.body));
						finalized.push(req.workspaceId);
						reply(
							FinalizeWorkspaceMigrationResponseSchema,
							create(FinalizeWorkspaceMigrationResponseSchema),
						);
						break;
					}
					case "/hotbed.v1.WorkspaceService/AbortWorkspaceMigration": {
						const req = fromBinary(AbortWorkspaceMigrationRequestSchema, decodeBase64(msg.body));
						aborted.push(req.workspaceId);
						reply(
							AbortWorkspaceMigrationResponseSchema,
							create(AbortWorkspaceMigrationResponseSchema),
						);
						break;
					}
					case "/hotbed.v1.WorkspaceService/QueryOutput": {
						// Source reports retryable WorkerUnreachable during migration cutover.
						send({
							type: "rpc_err",
							id: msg.id,
							code: "WORKER_UNREACHABLE",
							message: "workspace is migrating to another node",
							retryable: true,
						});
						break;
					}
					default:
						send({
							type: "rpc_err",
							id: msg.id,
							code: "INTERNAL",
							message: `unexpected ${msg.procedure}`,
						});
				}
			},
		});

		const dstWorker = await joinAndConnectWorker(dstHost, {
			onFrame(msg, send) {
				if (msg.type === "http_req") {
					proxyHits.push(`dst:${msg.path}`);
					send({
						type: "http_res",
						id: msg.id,
						status: 200,
						body: encodeBase64(new TextEncoder().encode("from-dst")),
					});
					send({ type: "http_res_end", id: msg.id });
					return;
				}
				if (msg.type !== "rpc_req") return;
				const reply = <T extends object>(schema: Parameters<typeof toBinary>[0], val: T) => {
					send({
						type: "rpc_msg",
						id: msg.id,
						body: encodeBase64(toBinary(schema as never, val as never)),
					});
					send({ type: "rpc_end", id: msg.id });
				};
				switch (msg.procedure) {
					case "/hotbed.v1.WorkspaceService/WriteKeptLog": {
						const req = fromBinary(WriteKeptLogRequestSchema, decodeBase64(msg.body));
						expect(req.commandId).toBe(cmdId.value);
						for (const c of req.chunks) {
							// From the start, it is another copy.
							const had = c.offset === 0n ? new Uint8Array(0) : keptCopy;
							expect(Number(c.offset)).toBe(had.length);
							keptCopy = new Uint8Array([...had, ...c.data]);
						}
						reply(WriteKeptLogResponseSchema, create(WriteKeptLogResponseSchema));
						break;
					}
					case "/hotbed.v1.WorkspaceService/PreCopyWorkspace": {
						const req = fromBinary(PreCopyWorkspaceRequestSchema, decodeBase64(msg.body));
						expect(req.cells).toHaveLength(1);
						preCopied.push(req.sourcePeerAddr);
						reply(PreCopyWorkspaceResponseSchema, create(PreCopyWorkspaceResponseSchema));
						break;
					}
					case "/hotbed.v1.WorkspaceService/ImportWorkspaceMigration": {
						const req = fromBinary(ImportWorkspaceMigrationRequestSchema, decodeBase64(msg.body));
						expect(req.sourcePeerAddr).toBe(`${srcHost}:9185`);
						keptAtImport = new TextDecoder().decode(keptCopy);
						if (failImportOnce) {
							failImportOnce = false;
							send({
								type: "rpc_err",
								id: msg.id,
								code: "INTERNAL",
								message: "simulated target restore failure",
							});
							return;
						}
						const finishImport = () => {
							reply(
								ImportWorkspaceMigrationResponseSchema,
								create(ImportWorkspaceMigrationResponseSchema, {
									workspace: create(WorkspaceSchema, {
										id: wsId.value,
										sessionId: session.id,
										project,
										node: dstHost,
										runtime: "vm",
										state: WorkspaceState.ACTIVE,
									}),
									commands: [
										create(CommandSchema, {
											id: cmdId.value,
											workspaceId: wsId.value,
											sessionId: session.id,
											argv: "sleep 60",
											state: CommandState.RUNNING,
										}),
									],
									restoreMillis: 55n,
								}),
							);
						};
						if (holdImportResolve) {
							importStartedResolve?.();
							const resume = new Promise<void>((r) => {
								holdImportResolve = r;
							});
							void resume.then(finishImport);
						} else {
							finishImport();
						}
						break;
					}
					case "/hotbed.v1.WorkspaceService/QueryOutput": {
						const req = fromBinary(QueryOutputRequestSchema, decodeBase64(msg.body));
						reply(
							OutputQuerySchema,
							create(OutputQuerySchema, {
								commandId: req.id,
								state: CommandState.RUNNING,
								totalLines: 3n,
								nextLine: 4n,
								waited: "matched",
							}),
						);
						break;
					}
					default:
						send({
							type: "rpc_err",
							id: msg.id,
							code: "INTERNAL",
							message: `unexpected ${msg.procedure}`,
						});
				}
			},
		});

		const session = await clients.sessions.startSession({
			id: `mig-sess-${suffix}`,
			project,
		});
		const created = await clients.workspaces.createWorkspace({
			sessionId: session.id,
			placement: { node: srcHost, runtime: "vm" },
		});
		expect(created.id).toBeTruthy();
		const ran = await clients.workspaces.runCommand({
			workspaceId: created.id,
			args: ["sleep", "60"],
		});
		expect(ran.id).toBeTruthy();

		// 1. Target failure has the workspace go on on the source.
		failImportOnce = true;
		await expect(
			clients.workspaces.migrateWorkspace({ workspaceId: created.id, targetNode: dstHost }),
		).rejects.toThrow(/simulated target restore failure/);
		expect(aborted).toEqual([created.id]);
		expect(finalized).toEqual([]);
		const keptWhole = new TextDecoder().decode(keptLog);
		expect(keptAtImport).toBe(keptWhole);
		keptAtImport = "";

		// 2. Successful live migration while a /proxy request arrives mid-cutover.
		let releaseImport!: () => void;
		holdImportResolve = () => {};
		const importStarted = new Promise<void>((r) => {
			importStartedResolve = r;
		});
		const migratePromise = clients.workspaces.migrateWorkspace({
			workspaceId: created.id,
			targetNode: dstHost,
		});
		await importStarted;
		releaseImport = holdImportResolve!;

		// Proxy request arrives while workspace is frozen during cutover: it must wait and land on dstHost!
		const proxyPromise = SELF.fetch(`https://controller.test/proxy/${created.id}/8080/health`, {
			headers: { Authorization: `Bearer ${OWNER_TOKEN}` },
		});
		// Release import so cutover finishes.
		releaseImport();

		const migrated = await migratePromise;
		expect(migrated.workspaceId).toBe(created.id);
		expect(migrated.sourceNode).toBe(srcHost);
		expect(migrated.targetNode).toBe(dstHost);
		expect(migrated.live).toBe(true);
		expect(migrated.commandsMoved).toBe(1);
		expect(preCopied).toEqual([`${srcHost}:9185`, `${srcHost}:9185`]);
		expect(finalized).toEqual([created.id]);
		expect(keptAtImport).toBe(keptWhole);

		const proxyRes = await proxyPromise;
		expect(proxyRes.status).toBe(200);
		expect(await proxyRes.text()).toBe("from-dst");
		expect(proxyHits).toEqual(["dst:/health"]);

		// 3. Stale events AND a stale checkpoint from srcWorker must NOT clobber migrated workspace/command.
		await srcWorker.workerCluster.pushEvents(
			create(PushEventsRequestSchema, {
				clusterId: srcWorker.clusterId,
				epoch: "src-epoch-1",
				events: [
					create(EventSchema, {
						seq: 1n,
						at: BigInt(Date.now()),
						change: {
							case: "workspace",
							value: create(WorkspaceChangeSchema, {
								what: "released",
								workspace: create(WorkspaceSchema, {
									id: created.id,
									sessionId: session.id,
									state: WorkspaceState.RELEASED,
								}),
							}),
						},
					}),
					create(EventSchema, {
						seq: 2n,
						at: BigInt(Date.now()),
						change: {
							case: "command",
							value: create(CommandChangeSchema, {
								what: "cancelled",
								command: create(CommandSchema, {
									id: ran.id,
									workspaceId: created.id,
									sessionId: session.id,
									state: CommandState.CANCELLED,
								}),
							}),
						},
					}),
				],
				checkpoint: create(CheckpointSchema, {
					seq: 2n,
					workspaces: [],
					commands: [],
				}),
			}),
		);

		// QueryOutput routes directly to dstHost (the new owner) and sees RUNNING!
		const qRes = await clients.workspaces.queryOutput({ id: ran.id });
		expect(qRes.state).toBe(CommandState.RUNNING);
		expect(qRes.totalLines).toBe(3n);

		// 4. DrainNode & UncordonNode on srcHost (now empty) cordons & uncordons cleanly.
		const drained = await clients.cluster.drainNode({ node: srcHost, reason: "kernel upgrade" });
		expect(drained.node).toBe(srcHost);
		expect(drained.draining).toBe(true);
		expect(drained.migratedCount).toBe(0);
		expect(drained.failedCount).toBe(0);

		const nodeDetail = await clients.cluster.getNode({ node: srcHost });
		expect(nodeDetail.node?.draining).toBe(true);
		expect(nodeDetail.node?.drainReason).toBe("kernel upgrade");

		const uncordoned = await clients.cluster.uncordonNode({ node: srcHost });
		expect(uncordoned.draining).toBe(false);
		expect(uncordoned.drainReason).toBe("");

		await Promise.all([closeSocket(srcWorker.ws), closeSocket(dstWorker.ws)]);
	});

	it("cloud destroy live-migrates workspaces before deleting the server, refuses on failure, and bypasses with --force", async () => {
		const clients = ownerClients();
		const suffix = `cld-${Date.now()}-${Math.floor(Math.random() * 10000)}`;
		const project = `proj-${suffix}`;
		await clients.cluster.addProject({ name: project, repos: [] });

		// Seed a mock linux/amd64 build so createCloudNode passes precondition checks.
		const stub = (env as unknown as ControllerEnv).CONTROLLER.getByName("default");
		await runInDurableObject(stub, (instance: ControllerDO) => {
			const internals = instance as unknown as { builds: BuildDistributor };
			internals.builds.setTestConfig({
				mockBuild: {
					number: 999,
					assets: {
						"hotbed-linux-amd64": {
							sha256: "a".repeat(64),
							contentBase64: "YWJj",
						},
					},
				},
			});
		});

		const vultrDeleted: string[] = [];
		const vultrCreated: Array<{ id: string; label: string; userData: string }> = [];
		let serverSeq = 0;
		let failTargetImport = false;
		let migratedCountOnTarget = 0;

		// Non-cloud worker: relays Vultr API requests and receives migrated workspaces.
		const homeHost = `home-${suffix}`;
		const homeWorker = await joinAndConnectWorker(homeHost, {
			onFrame(msg, send) {
				if (msg.type !== "rpc_req") return;
				const reply = <T extends object>(schema: Parameters<typeof toBinary>[0], val: T) => {
					send({
						type: "rpc_msg",
						id: msg.id,
						body: encodeBase64(toBinary(schema as never, val as never)),
					});
					send({ type: "rpc_end", id: msg.id });
				};
				switch (msg.procedure) {
					case "/hotbed.v1.WorkspaceService/RelayCloudRequest": {
						const req = fromBinary(RelayCloudRequestRequestSchema, decodeBase64(msg.body));
						const url = new URL(req.url);
						const sendJSON = (status: number, body: unknown) =>
							reply(
								RelayCloudRequestResponseSchema,
								create(RelayCloudRequestResponseSchema, {
									status,
									body: new TextEncoder().encode(JSON.stringify(body)),
								}),
							);
						if (req.method === "GET" && url.pathname === "/v2/regions") {
							sendJSON(200, { regions: [{ id: "ewr", city: "New Jersey" }] });
						} else if (req.method === "GET" && url.pathname === "/v2/plans-metal") {
							sendJSON(200, {
								plans_metal: [
									{
										id: "vbm-6c-32gb-amd",
										cpu_model: "EPYC 4245P",
										cpu_cores: 6,
										cpu_threads: 12,
										ram: 32768,
										disk: 960,
										disk_count: 2,
										type: "NVMe",
										hourly_cost: 0.41,
										locations: ["ewr"],
										deploy_ondemand: true,
									},
								],
							});
						} else if (req.method === "GET" && url.pathname === "/v2/regions/ewr/availability") {
							sendJSON(200, { available_plans: ["vbm-6c-32gb-amd"] });
						} else if (req.method === "POST" && url.pathname === "/v2/bare-metals") {
							const body = JSON.parse(new TextDecoder().decode(req.body)) as {
								label: string;
								user_data: string;
							};
							serverSeq++;
							const id = `bm-${serverSeq}`;
							vultrCreated.push({
								id,
								label: body.label,
								userData: new TextDecoder().decode(decodeBase64(body.user_data)),
							});
							sendJSON(202, {
								bare_metal: {
									id,
									status: "active",
									power_status: "running",
									main_ip: "203.0.113.9",
									label: body.label,
									tags: [],
								},
							});
						} else if (req.method === "DELETE" && url.pathname.startsWith("/v2/bare-metals/")) {
							const id = url.pathname.slice("/v2/bare-metals/".length);
							vultrDeleted.push(id);
							reply(
								RelayCloudRequestResponseSchema,
								create(RelayCloudRequestResponseSchema, { status: 204, body: new Uint8Array() }),
							);
						} else {
							sendJSON(404, { error: `unexpected ${req.method} ${url.pathname}` });
						}
						break;
					}
					case "/hotbed.v1.WorkspaceService/PreCopyWorkspace": {
						const req = fromBinary(PreCopyWorkspaceRequestSchema, decodeBase64(msg.body));
						expect(req.cells).toHaveLength(1);
						reply(PreCopyWorkspaceResponseSchema, create(PreCopyWorkspaceResponseSchema));
						break;
					}
					case "/hotbed.v1.WorkspaceService/ImportWorkspaceMigration": {
						if (failTargetImport) {
							send({
								type: "rpc_err",
								id: msg.id,
								code: "INTERNAL",
								message: "target busy during cloud drain",
							});
							return;
						}
						const req = fromBinary(ImportWorkspaceMigrationRequestSchema, decodeBase64(msg.body));
						migratedCountOnTarget++;
						reply(
							ImportWorkspaceMigrationResponseSchema,
							create(ImportWorkspaceMigrationResponseSchema, {
								workspace: create(WorkspaceSchema, {
									id: req.payload?.workspace?.id ?? "",
									sessionId: req.payload?.workspace?.sessionId ?? "",
									project,
									node: homeHost,
									runtime: "vm",
									state: WorkspaceState.ACTIVE,
								}),
								commands: [],
								restoreMillis: 15n,
							}),
						);
						break;
					}
					default:
						send({
							type: "rpc_err",
							id: msg.id,
							code: "INTERNAL",
							message: `unexpected ${msg.procedure}`,
						});
				}
			},
		});

		await clients.cloud.putCloudSecret({ name: "vultr", value: "vultr-secret-key" });
		await clients.cloud.putCloudSecret({
			name: "cladefsd-env",
			value: "CLADEFSD_BUCKET=test\nCLADEFSD_TOKEN=tok\n",
		});
		await clients.cloud.putCloudSecret({ name: "cladefs-master-key", value: "master-key-bytes" });
		await clients.cluster.setWorkerConfig({
			config: create(WorkerConfigSchema, {
				system: create(WorkerSystemConfigSchema, {
					cladefsd: {
						amd64: create(ManagedArtifactSchema, {
							url: "https://example.com/cladefsd",
							sha256: "b".repeat(64),
						}),
					},
					firecracker: {
						amd64: create(ManagedArtifactSchema, {
							url: "https://example.com/firecracker",
							sha256: "c".repeat(64),
						}),
					},
				}),
			}),
		});

		const connectCloudWorker = async (cloudNodeHostname: string, userData: string) => {
			const match = userData.match(/TOKEN=\$\(d '([^']+)'\)/);
			expect(match).toBeTruthy();
			const joinTok = new TextDecoder().decode(decodeBase64(match![1]));
			const cloudNodeId = `node-${cloudNodeHostname}`;
			const joinClient = createClient(
				ClusterService,
				makeTransport(joinTok, {
					"X-Hotbed-Node-Id": cloudNodeId,
					"X-Hotbed-Host": cloudNodeHostname,
				}),
			);
			const joined = await joinClient.join({});
			const workerCluster = createClient(ClusterService, makeTransport(joined.workerToken));
			await workerCluster.heartbeat(
				create(HeartbeatRequestSchema, {
					clusterId: joined.clusterId,
					...cladefsOf(cloudNodeHostname),
					resources: create(ResourcesSchema, {
						arch: "amd64",
						os: "linux",
						cpuVendor: "AuthenticAMD",
						cpus: 6,
						memoryBytes: 32n * 1024n * 1024n * 1024n,
						runtimes: ["vm"],
						capabilities: ["snapshots", "http-proxy", "move", "move-running"],
					}),
				}),
			);
			const res = await SELF.fetch("https://controller.test/ws/worker", {
				headers: {
					Upgrade: "websocket",
					Authorization: `Bearer ${joined.workerToken}`,
					"X-Hotbed-Node-Id": cloudNodeId,
					"X-Hotbed-Host": cloudNodeHostname,
				},
			});
			expect(res.status).toBe(101);
			const ws = res.webSocket!;
			ws.accept();
			const send = (up: TunnelUpMessage) => ws.send(JSON.stringify(up));
			ws.addEventListener("message", (ev) => {
				if (typeof ev.data !== "string" || ev.data === "ping" || ev.data === "pong") return;
				const msg = JSON.parse(ev.data) as TunnelDownMessage;
				if (msg.type !== "rpc_req") return;
				const reply = <T extends object>(schema: Parameters<typeof toBinary>[0], val: T) => {
					send({
						type: "rpc_msg",
						id: msg.id,
						body: encodeBase64(toBinary(schema as never, val as never)),
					});
					send({ type: "rpc_end", id: msg.id });
				};
				switch (msg.procedure) {
					case "/hotbed.v1.WorkspaceService/CreateWorkspace": {
						const req = fromBinary(CreateWorkspaceRequestSchema, decodeBase64(msg.body));
						reply(
							WorkspaceSchema,
							create(WorkspaceSchema, {
								id: req.id,
								sessionId: req.sessionId,
								project,
								node: cloudNodeHostname,
								runtime: "vm",
								state: WorkspaceState.ACTIVE,
							}),
						);
						break;
					}
					case "/hotbed.v1.WorkspaceService/AllowWorkspacePreCopy":
						reply(
							AllowWorkspacePreCopyResponseSchema,
							create(AllowWorkspacePreCopyResponseSchema, { cells: [{ cell: 7n }] }),
						);
						break;
					case "/hotbed.v1.WorkspaceService/PrepareWorkspaceMigration": {
						const req = fromBinary(PrepareWorkspaceMigrationRequestSchema, decodeBase64(msg.body));
						reply(
							PrepareWorkspaceMigrationResponseSchema,
							create(PrepareWorkspaceMigrationResponseSchema, {
								workspaceId: req.workspaceId,
								hasLiveVm: true,
								cpuVendor: "AuthenticAMD",
							}),
						);
						break;
					}
					case "/hotbed.v1.WorkspaceService/FreezeWorkspaceMigration": {
						const req = fromBinary(FreezeWorkspaceMigrationRequestSchema, decodeBase64(msg.body));
						reply(
							FreezeWorkspaceMigrationResponseSchema,
							create(FreezeWorkspaceMigrationResponseSchema, {
								payload: create(MigrationPayloadSchema, {
									workspace: create(WorkspaceSchema, {
										id: req.workspaceId,
										project,
										runtime: "vm",
										state: WorkspaceState.ACTIVE,
									}),
								}),
							}),
						);
						break;
					}
					case "/hotbed.v1.WorkspaceService/FinalizeWorkspaceMigration":
						reply(
							FinalizeWorkspaceMigrationResponseSchema,
							create(FinalizeWorkspaceMigrationResponseSchema),
						);
						break;
					case "/hotbed.v1.WorkspaceService/AbortWorkspaceMigration":
						reply(
							AbortWorkspaceMigrationResponseSchema,
							create(AbortWorkspaceMigrationResponseSchema),
						);
						break;
					default:
						send({
							type: "rpc_err",
							id: msg.id,
							code: "INTERNAL",
							message: `unexpected ${msg.procedure}`,
						});
				}
			});
			return ws;
		};

		// Provision cloud node #1, join it, and start an active workspace on it.
		const cn1 = await clients.cloud.createCloudNode({});
		const cn1Ws = await connectCloudWorker(cn1.hostname, vultrCreated[0].userData);
		const sess1 = await clients.sessions.startSession({ id: `s1-${suffix}`, project });
		await clients.workspaces.createWorkspace({
			sessionId: sess1.id,
			placement: { node: cn1.hostname, runtime: "vm" },
		});

		// 1. If migration fails, destroyCloudNode REFUSES to delete the Vultr server!
		failTargetImport = true;
		await expect(clients.cloud.destroyCloudNode({ hostname: cn1.hostname })).rejects.toThrow(
			/refused to destroy/,
		);
		expect(vultrDeleted).toEqual([]);
		const listedAfterFail = await clients.cloud.listCloudNodes({});
		const cn1Row = listedAfterFail.nodes.find((n) => n.hostname === cn1.hostname);
		expect(cn1Row?.state).toBe(CloudNodeState.READY);

		// 2. Once target succeeds, destroyCloudNode migrates the workspace AND deletes the Vultr server!
		failTargetImport = false;
		const destroyed1 = await clients.cloud.destroyCloudNode({ hostname: cn1.hostname });
		expect(destroyed1.state).toBe(CloudNodeState.DESTROYING);
		expect(migratedCountOnTarget).toBe(1);
		expect(vultrDeleted).toEqual([vultrCreated[0].id]);

		// 3. With force=true, destroyCloudNode bypasses migration and deletes immediately.
		const cn2 = await clients.cloud.createCloudNode({});
		const cn2Ws = await connectCloudWorker(cn2.hostname, vultrCreated[1].userData);
		const sess2 = await clients.sessions.startSession({ id: `s2-${suffix}`, project });
		await clients.workspaces.createWorkspace({
			sessionId: sess2.id,
			placement: { node: cn2.hostname, runtime: "vm" },
		});
		failTargetImport = true;
		const destroyed2 = await clients.cloud.destroyCloudNode({
			hostname: cn2.hostname,
			force: true,
		});
		expect(destroyed2.state).toBe(CloudNodeState.DESTROYING);
		expect(migratedCountOnTarget).toBe(1); // did NOT attempt migration
		expect(vultrDeleted).toEqual([vultrCreated[0].id, vultrCreated[1].id]);

		await Promise.all([closeSocket(cn1Ws), closeSocket(cn2Ws), closeSocket(homeWorker.ws)]);
	});

	it("reconciles pending migrations across ControllerDO reset (#19914)", async () => {
		const clients = ownerClients();
		const suffix = crypto.randomUUID().slice(0, 6);
		const project = `migrec-${suffix}`;
		await clients.cluster.putRepo({
			repo: {
				id: project,
				url: `https://github.com/org/${project}.git`,
			},
		});

		const srcHost = `rec-src-${suffix}`;
		const dstHost = `rec-dst-${suffix}`;
		let wsId = "";
		const finalizedOnSrc: string[] = [];
		const abortedOnSrc: string[] = [];
		let moved = true;

		const srcWorker = await joinAndConnectWorker(srcHost, {
			onFrame(msg, send) {
				if (msg.type !== "rpc_req") return;
				const ok = <T extends Parameters<typeof toBinary>[0]>(
					schema: T,
					val: Parameters<typeof toBinary<T>>[1],
				) => {
					send({ type: "rpc_msg", id: msg.id, body: encodeBase64(toBinary(schema, val)) });
					send({ type: "rpc_end", id: msg.id });
				};
				switch (msg.procedure) {
					case "/hotbed.v1.WorkspaceService/CreateWorkspace": {
						const req = fromBinary(CreateWorkspaceRequestSchema, decodeBase64(msg.body));
						if (!wsId) wsId = req.id;
						ok(
							WorkspaceSchema,
							create(WorkspaceSchema, {
								id: req.id,
								project,
								sessionId: req.sessionId,
								nodeId: `node-${srcHost}`,
								runtime: "vm",
								state: WorkspaceState.IDLE,
							}),
						);
						break;
					}
					case "/hotbed.v1.WorkspaceService/FinalizeWorkspaceMigration": {
						const req = fromBinary(FinalizeWorkspaceMigrationRequestSchema, decodeBase64(msg.body));
						finalizedOnSrc.push(req.workspaceId);
						ok(
							FinalizeWorkspaceMigrationResponseSchema,
							create(FinalizeWorkspaceMigrationResponseSchema),
						);
						break;
					}
					case "/hotbed.v1.WorkspaceService/AbortWorkspaceMigration": {
						const req = fromBinary(AbortWorkspaceMigrationRequestSchema, decodeBase64(msg.body));
						abortedOnSrc.push(req.workspaceId);
						ok(
							AbortWorkspaceMigrationResponseSchema,
							create(AbortWorkspaceMigrationResponseSchema, { moved }),
						);
						break;
					}
					case "/hotbed.v1.WorkspaceService/FreezeWorkspaceMigration": {
						const req = fromBinary(FreezeWorkspaceMigrationRequestSchema, decodeBase64(msg.body));
						ok(
							FreezeWorkspaceMigrationResponseSchema,
							create(FreezeWorkspaceMigrationResponseSchema, {
								payload: { workspace: { id: req.workspaceId }, cells: [{ cell: 7n, moved: true }] },
							}),
						);
						break;
					}
					default:
						send({
							type: "rpc_err",
							id: msg.id,
							code: "INTERNAL",
							message: `unexpected src ${msg.procedure}`,
						});
				}
			},
		});

		const dstWorker = await joinAndConnectWorker(dstHost, {
			onFrame(msg, send) {
				if (msg.type !== "rpc_req") return;
				const ok = <T extends Parameters<typeof toBinary>[0]>(
					schema: T,
					val: Parameters<typeof toBinary<T>>[1],
				) => {
					send({ type: "rpc_msg", id: msg.id, body: encodeBase64(toBinary(schema, val)) });
					send({ type: "rpc_end", id: msg.id });
				};
				switch (msg.procedure) {
					case "/hotbed.v1.WorkspaceService/ImportWorkspaceMigration": {
						const req = fromBinary(ImportWorkspaceMigrationRequestSchema, decodeBase64(msg.body));
						ok(
							ImportWorkspaceMigrationResponseSchema,
							create(ImportWorkspaceMigrationResponseSchema, {
								workspace: {
									id: req.payload?.workspace?.id,
									project,
									sessionId: sess.id,
									nodeId: `node-${dstHost}`,
									runtime: "vm",
									state: WorkspaceState.IDLE,
								},
							}),
						);
						break;
					}
					default:
						send({
							type: "rpc_err",
							id: msg.id,
							code: "INTERNAL",
							message: `unexpected dst ${msg.procedure}`,
						});
				}
			},
		});

		const sess = await clients.sessions.startSession({ id: `s-rec-${suffix}`, project });
		await clients.workspaces.createWorkspace({
			sessionId: sess.id,
			placement: { node: srcHost, runtime: "vm" },
		});

		const testEnv = env as unknown as ControllerEnv;
		const stub = testEnv.CONTROLLER.getByName("default");

		const seedPending = async (rec: PendingMigrationRecord) => {
			await runInDurableObject(stub, (instance: ControllerDO) => {
				const store = (
					instance as unknown as { store: { meta: { set: (k: string, v: string) => void } } }
				).store;
				store.meta.set(PENDING_MIGRATIONS_META_KEY, JSON.stringify({ [rec.workspaceId]: rec }));
			});
		};
		const runMaint = async () => {
			await runInDurableObject(stub, async (instance: ControllerDO) => {
				await instance.runMaintenance();
			});
		};
		const checkPending = async () =>
			runInDurableObject(stub, (instance: ControllerDO) => {
				const store = (
					instance as unknown as { store: { meta: Parameters<typeof hasPendingMigrations>[0] } }
				).store;
				return hasPendingMigrations(store.meta);
			});

		const ownerOf = (id: string) =>
			runInDurableObject(stub, (instance: ControllerDO) =>
				(
					instance as unknown as { store: { workspaces: { ownerOf(id: string): string | null } } }
				).store.workspaces.ownerOf(id),
			);
		const pendingOf = (
			workspaceId: string,
			sessionId: string,
			phase: PendingMigrationRecord["phase"],
		): PendingMigrationRecord => ({
			workspaceId,
			sourceId: srcWorker.nodeId,
			sourceHost: srcHost,
			targetId: dstWorker.nodeId,
			targetHost: dstHost,
			phase,
			sessionId,
			startedAt: Date.now() - 2_000,
		});

		// Case 1 (#19914): DO reset AFTER the target took cells of wsId. Recovery
		// must complete the move, commit ownership to dst and finalize src.
		await seedPending(pendingOf(wsId, sess.id, "moving"));
		await runMaint();
		expect(await checkPending()).toBe(false);
		expect(abortedOnSrc).toEqual([wsId]);
		expect(finalizedOnSrc).toEqual([wsId]);
		expect(await ownerOf(wsId)).toBe(dstWorker.nodeId);

		// Case 2: DO reset before that: the workspace stays on src.
		const sess2 = await clients.sessions.startSession({ id: `s-rec2-${suffix}`, project });
		const created2 = await clients.workspaces.createWorkspace({
			sessionId: sess2.id,
			placement: { node: srcHost, runtime: "vm" },
		});
		moved = false;
		await seedPending(pendingOf(created2.id, sess2.id, "moving"));
		await runMaint();
		expect(await checkPending()).toBe(false);
		expect(abortedOnSrc).toEqual([wsId, created2.id]);
		expect(finalizedOnSrc).toEqual([wsId]);
		expect(await ownerOf(created2.id)).toBe(srcWorker.nodeId);

		// Case 3: DO reset during phase="finalizing" -> retries FinalizeWorkspaceMigration.
		await seedPending(pendingOf(wsId, sess.id, "finalizing"));
		await runMaint();
		expect(await checkPending()).toBe(false);
		expect(finalizedOnSrc).toEqual([wsId, wsId]);

		// Case 4: An actively running in-flight migration in activeMigrations must
		// NOT block runMaintenance() (otherwise slow pre-copies trip the 45s step timeout).
		await seedPending(pendingOf(wsId, sess.id, "moving"));
		let releaseInFlight!: () => void;
		const inFlightPromise = new Promise<void>((resolve) => {
			releaseInFlight = resolve;
		});
		await runInDurableObject(stub, (instance: ControllerDO) => {
			const ctrl = (
				instance as unknown as {
					ctrl: {
						activeMigrations: Set<string>;
						activeMigrationPromises: Map<string, Promise<void>>;
					};
				}
			).ctrl;
			ctrl.activeMigrations.add(wsId);
			ctrl.activeMigrationPromises.set(wsId, inFlightPromise);
		});
		try {
			const t0 = Date.now();
			await runMaint();
			expect(Date.now() - t0).toBeLessThan(5_000);
			// Pending record remains owned by the active migration, untouched by maintenance.
			expect(await checkPending()).toBe(true);
		} finally {
			await runInDurableObject(stub, (instance: ControllerDO) => {
				const ctrl = (
					instance as unknown as {
						ctrl: {
							activeMigrations: Set<string>;
							activeMigrationPromises: Map<string, Promise<void>>;
						};
					}
				).ctrl;
				ctrl.activeMigrations.delete(wsId);
				ctrl.activeMigrationPromises.delete(wsId);
			});
			releaseInFlight();
		}

		await Promise.all([closeSocket(srcWorker.ws), closeSocket(dstWorker.ws)]);
	});

	it("reconciles pending migrations concurrently within a bounded budget below MAINTENANCE_STEP_TIMEOUT_MS", async () => {
		expect(RECONCILE_RPC_TIMEOUT_MS).toBeLessThan(RECONCILE_STEP_BUDGET_MS);
		expect(RECONCILE_STEP_BUDGET_MS).toBeLessThan(MAINTENANCE_STEP_TIMEOUT_MS);

		const nowMs = 1_800_000_000_000;
		const metaMap = new Map<string, string>();
		metaMap.set(
			PENDING_MIGRATIONS_META_KEY,
			JSON.stringify({
				"ws-hung": {
					workspaceId: "ws-hung",
					sourceId: "node-hung",
					sourceHost: "hung-host",
					targetId: "node-dst",
					targetHost: "dst-host",
					phase: "finalizing",
					sessionId: "s-hung",
					startedAt: nowMs - 5_000,
				},
				"ws-fast": {
					workspaceId: "ws-fast",
					sourceId: "node-fast",
					sourceHost: "fast-host",
					targetId: "node-dst",
					targetHost: "dst-host",
					phase: "finalizing",
					sessionId: "s-fast",
					startedAt: nowMs - 5_000,
				},
			}),
		);

		let hungSignalAborted = false;
		let fastFinishedWhileHungInFlight = false;
		let hungInFlight = false;
		const seenTimeouts: number[] = [];

		const ctrl = {
			now: () => nowMs,
			activeMigrations: new Set<string>(),
			activeMigrationPromises: new Map<string, Promise<void>>(),
			store: {
				meta: {
					get: (k: string) => metaMap.get(k) ?? null,
					set: (k: string, v: string) => {
						metaMap.set(k, v);
					},
					delete: (k: string) => {
						metaMap.delete(k);
					},
				},
				workspaces: {
					get: (id: string) => ({ id, node: "node-dst", session: "s", released: false }),
				},
				daemonLogs: {
					log: () => {},
				},
				fleet: { tryGetActive: () => ({}) },
			},
			waitUntil: () => {},
			tunnel: {
				isConnected: () => true,
				callUnary: (
					nodeId: string,
					_host: string,
					_proc: string,
					_reqSchema: unknown,
					_reqMsg: unknown,
					_resSchema: unknown,
					timeoutMs?: number,
					signal?: AbortSignal,
				) => {
					if (timeoutMs !== undefined) seenTimeouts.push(timeoutMs);
					if (nodeId === "node-hung") {
						hungInFlight = true;
						return new Promise((_resolve, reject) => {
							signal?.addEventListener("abort", () => {
								hungSignalAborted = true;
								hungInFlight = false;
								reject(new Error("aborted by reconcile budget"));
							});
						});
					}
					if (hungInFlight) fastFinishedWhileHungInFlight = true;
					return Promise.resolve(create(FinalizeWorkspaceMigrationResponseSchema));
				},
			},
		};

		const t0 = Date.now();
		await reconcilePendingMigrations(ctrl as never, { rpcTimeoutMs: 50, budgetMs: 80 });
		const elapsed = Date.now() - t0;

		expect(elapsed).toBeLessThan(2_000);
		expect(seenTimeouts).toEqual([50, 50]);
		expect(fastFinishedWhileHungInFlight).toBe(true);
		expect(hungSignalAborted).toBe(true);
		expect(ctrl.activeMigrations.size).toBe(0);

		// ws-fast was cleared while ws-hung remains pending for the next maintenance pass.
		const remaining = JSON.parse(metaMap.get(PENDING_MIGRATIONS_META_KEY) ?? "{}") as Record<
			string,
			unknown
		>;
		expect(Object.keys(remaining)).toEqual(["ws-hung"]);
	});

	it("coldOnly migration propagates coldOnly=true on Prepare and Freeze RPCs", async () => {
		const metaMap = new Map<string, string>();
		const seenColdOnly: Array<{ proc: string; coldOnly: boolean }> = [];
		const makeView = (id: string, hostname: string, workspaces: unknown[]): NodeView => ({
			node: create(NodeSchema, { id, hostname, online: true }),
			online: true,
			hb: create(HeartbeatRequestSchema, {
				...cladefsOf(hostname),
				resources: create(ResourcesSchema, {
					arch: "amd64",
					os: "linux",
					cpus: 16,
					memoryBytes: BigInt(32 * 1024 ** 3),
					runtimes: ["vm"],
					capabilities: ["move", "move-running"],
				}),
			}),
			workspaces: workspaces as never,
			commands: [],
			bases: [],
		});
		const wsProto = create(WorkspaceSchema, {
			id: "ws-cold-1",
			sessionId: "s-1",
			runtime: "vm",
			state: WorkspaceState.IDLE,
		});
		const views = [makeView("node-src", "src", [wsProto]), makeView("node-dst", "dst", [])];
		let token = 1n;
		const ctrl = {
			now: () => 1_700_000_000_000,
			activeMigrations: new Set<string>(),
			activeMigrationPromises: new Map<string, Promise<void>>(),
			readonlyViews: () => views,
			beginMigrationCutover: () => () => {},
			store: {
				meta: {
					get: (k: string) => metaMap.get(k) ?? null,
					set: (k: string, v: string) => {
						metaMap.set(k, v);
					},
					delete: (k: string) => {
						metaMap.delete(k);
					},
				},
				workspaces: {
					get: () => ({ id: "ws-cold-1", node: "node-src", session: "s-1", released: false }),
				},
				cladefs: {
					nextFencingToken: () => token++,
				},
				fleet: {
					tryGetActive: (id: string) => views.find((v) => v.node.id === id),
				},
				daemonLogs: {
					log: () => {},
				},
			},
			tunnel: {
				isConnected: () => true,
				callUnary: (
					_nodeId: string,
					_host: string,
					proc: string,
					_reqSchema: unknown,
					reqMsg: { coldOnly?: boolean },
				) => {
					if (
						proc === "/hotbed.v1.WorkspaceService/PrepareWorkspaceMigration" ||
						proc === "/hotbed.v1.WorkspaceService/FreezeWorkspaceMigration"
					) {
						seenColdOnly.push({ proc, coldOnly: Boolean(reqMsg.coldOnly) });
					}
					if (proc === "/hotbed.v1.WorkspaceService/PrepareWorkspaceMigration") {
						return Promise.resolve(
							create(PrepareWorkspaceMigrationResponseSchema, {
								workspaceId: "ws-cold-1",
								hasLiveVm: false,
								liveCommands: 0,
							}),
						);
					}
					if (proc === "/hotbed.v1.WorkspaceService/AllowWorkspacePreCopy") {
						return Promise.resolve(create(AllowWorkspacePreCopyResponseSchema));
					}
					if (proc === "/hotbed.v1.WorkspaceService/PreCopyWorkspace") {
						return Promise.resolve(create(PreCopyWorkspaceResponseSchema));
					}
					if (proc === "/hotbed.v1.WorkspaceService/FreezeWorkspaceMigration") {
						return Promise.reject(new Error("stop after verifying coldOnly on Freeze"));
					}
					return Promise.resolve(create(AbortWorkspaceMigrationResponseSchema));
				},
			},
		};

		await expect(
			migrateWorkspace(ctrl as never, "ws-cold-1", { targetNode: "node-dst", coldOnly: true }),
		).rejects.toThrow("stop after verifying coldOnly on Freeze");
		expect(seenColdOnly).toEqual([
			{ proc: "/hotbed.v1.WorkspaceService/PrepareWorkspaceMigration", coldOnly: true },
			{ proc: "/hotbed.v1.WorkspaceService/FreezeWorkspaceMigration", coldOnly: true },
		]);
		expect(hasPendingMigrations(ctrl.store.meta as never)).toBe(false);
	});
});

function closeSocket(ws?: WebSocket): Promise<void> {
	if (!ws || ws.readyState === WebSocket.CLOSED) return Promise.resolve();
	return new Promise((resolve) => {
		const timer = setTimeout(resolve, 250);
		ws.addEventListener(
			"close",
			() => {
				clearTimeout(timer);
				resolve();
			},
			{ once: true },
		);
		ws.close(1000, "test done");
	});
}
