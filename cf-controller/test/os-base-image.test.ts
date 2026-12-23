import { SELF } from "cloudflare:test";
import { create, fromBinary, toBinary } from "@bufbuild/protobuf";
import { Code, ConnectError, createClient, type Interceptor } from "@connectrpc/connect";
import { createFetchClient } from "@connectrpc/connect/protocol";
import { createTransport } from "@connectrpc/connect/protocol-connect";
import { describe, expect, it } from "vite-plus/test";
import {
	CladefsCellSchema,
	ClusterService,
	EnsureOSBaseImageRequestSchema,
	HeartbeatRequestSchema,
	ImportOSBaseImageRequestSchema,
	ImportOSBaseImageResponseSchema,
	ResourcesSchema,
	WorkspaceService,
} from "../src/gen/hotbed/v1/hotbed_pb.ts";
import type { TunnelDownMessage, TunnelUpMessage } from "../src/tunnel.ts";

const OWNER_TOKEN = "test-owner-secret";
const JOIN_TOKEN = "test-join-secret";

function encodeBase64(bytes: Uint8Array): string {
	let bin = "";
	for (let i = 0; i < bytes.length; i++) bin += String.fromCharCode(bytes[i]!);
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

async function joinWorker(
	hostname: string,
	opts: {
		arch: string;
		os: string;
		onFrame?: (msg: TunnelDownMessage, send: (up: TunnelUpMessage) => void) => void;
	},
) {
	const nodeId = `node-${hostname}`;
	const joinClient = createClient(
		ClusterService,
		makeTransport(JOIN_TOKEN, { "X-Hotbed-Node-Id": nodeId, "X-Hotbed-Host": hostname }),
	);
	const joined = await joinClient.join({});
	const cluster = createClient(ClusterService, makeTransport(joined.workerToken));
	await cluster.heartbeat(
		create(HeartbeatRequestSchema, {
			clusterId: joined.clusterId,
			resources: create(ResourcesSchema, {
				arch: opts.arch,
				os: opts.os,
				cpus: 8,
				memoryBytes: 32n * 1024n * 1024n * 1024n,
				runtimes: ["vm"],
			}),
		}),
	);

	let ws: WebSocket | undefined;
	if (opts.onFrame) {
		const res = await SELF.fetch("https://controller.test/ws/worker", {
			headers: {
				Upgrade: "websocket",
				Authorization: `Bearer ${joined.workerToken}`,
				"X-Hotbed-Node-Id": nodeId,
				"X-Hotbed-Host": hostname,
			},
		});
		expect(res.status).toBe(101);
		ws = res.webSocket!;
		ws.accept();
		const send = (up: TunnelUpMessage) => ws!.send(JSON.stringify(up));
		ws.addEventListener("message", (ev) => {
			if (typeof ev.data !== "string" || ev.data === "ping" || ev.data === "pong") return;
			opts.onFrame!(JSON.parse(ev.data) as TunnelDownMessage, send);
		});
	}
	return { clusterId: joined.clusterId, token: joined.workerToken, cluster, ws };
}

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

describe("EnsureOSBaseImage", () => {
	it("dispatches raw XFS OS base import to Linux workers, skips unimplemented ones, caches in kv_meta, and supports forceRebuild", async () => {
		const calls: Array<{ worker: string; arch: string; key: string }> = [];
		let nextCell = 500n;

		const mac = await joinWorker("mac-arm64", { arch: "arm64", os: "darwin" });
		// Older Linux worker during a rolling deploy: returns unimplemented rpc_err.
		const oldLinux = await joinWorker("linux-a-old", {
			arch: "amd64",
			os: "linux",
			onFrame(msg, send) {
				if (
					msg.type === "rpc_req" &&
					msg.procedure === "/hotbed.v1.WorkspaceService/ImportOSBaseImage"
				) {
					calls.push({ worker: "linux-a-old", arch: "", key: "" });
					send({
						type: "rpc_err",
						id: msg.id,
						code: "unimplemented",
						message: `procedure "${msg.procedure}" not registered`,
					});
				}
			},
		});
		// Upgraded Linux worker: imports arm64 XFS image and returns a versioned R2 cell.
		const newLinux = await joinWorker("linux-b-new", {
			arch: "amd64",
			os: "linux",
			onFrame(msg, send) {
				if (
					msg.type === "rpc_req" &&
					msg.procedure === "/hotbed.v1.WorkspaceService/ImportOSBaseImage"
				) {
					const req = fromBinary(ImportOSBaseImageRequestSchema, decodeBase64(msg.body));
					calls.push({ worker: "linux-b-new", arch: req.arch, key: req.key });
					nextCell += 1n;
					const resp = create(ImportOSBaseImageResponseSchema, {
						cell: create(CladefsCellSchema, {
							tenant: req.tenant,
							cell: nextCell,
							version: 1n,
							arch: req.arch,
							runtime: "vm",
						}),
					});
					send({
						type: "rpc_msg",
						id: msg.id,
						body: encodeBase64(toBinary(ImportOSBaseImageResponseSchema, resp)),
					});
				}
			},
		});

		try {
			// External owner callers cannot invoke EnsureOSBaseImage or ImportOSBaseImage directly.
			const ownerCluster = createClient(ClusterService, makeTransport(OWNER_TOKEN));
			await expect(
				ownerCluster.ensureOSBaseImage(
					create(EnsureOSBaseImageRequestSchema, {
						clusterId: mac.clusterId,
						key: "raw-arm64-k1",
						imageRef: "debian:trixie-slim",
						arch: "arm64",
						diskBytes: 16n << 30n,
					}),
				),
			).rejects.toThrow(/worker/);

			const ownerWorkspaces = createClient(WorkspaceService, makeTransport(OWNER_TOKEN));
			await expect(
				ownerWorkspaces.importOSBaseImage(create(ImportOSBaseImageRequestSchema, {})),
			).rejects.toThrow(/internal controller-to-worker/);

			// First call from macOS dispatches to linux-a-old (unimplemented -> skipped) then linux-b-new.
			const first = await mac.cluster.ensureOSBaseImage(
				create(EnsureOSBaseImageRequestSchema, {
					clusterId: mac.clusterId,
					key: "raw-arm64-k1",
					imageRef: "debian:trixie-slim",
					arch: "arm64",
					dnsServers: ["10.0.2.1"],
					diskBytes: 16n << 30n,
					tenant: 0n,
				}),
			);
			expect(first.cell?.cell).toBe(501n);
			expect(first.cell?.version).toBe(1n);
			expect(calls).toEqual([
				{ worker: "linux-a-old", arch: "", key: "" },
				{ worker: "linux-b-new", arch: "arm64", key: "raw-arm64-k1" },
			]);

			// Second call hits controller kv_meta cache without calling any Linux worker.
			const cached = await mac.cluster.ensureOSBaseImage(
				create(EnsureOSBaseImageRequestSchema, {
					clusterId: mac.clusterId,
					key: "raw-arm64-k1",
					imageRef: "debian:trixie-slim",
					arch: "arm64",
					dnsServers: ["10.0.2.1"],
					diskBytes: 16n << 30n,
					tenant: 0n,
				}),
			);
			expect(cached.cell?.cell).toBe(501n);
			expect(calls).toHaveLength(2);

			// forceRebuild bypasses cache and updates kv_meta with the new cell.
			const rebuilt = await mac.cluster.ensureOSBaseImage(
				create(EnsureOSBaseImageRequestSchema, {
					clusterId: mac.clusterId,
					key: "raw-arm64-k1",
					imageRef: "debian:trixie-slim",
					arch: "arm64",
					dnsServers: ["10.0.2.1"],
					diskBytes: 16n << 30n,
					tenant: 0n,
					forceRebuild: true,
				}),
			);
			expect(rebuilt.cell?.cell).toBe(502n);
			expect(calls).toHaveLength(4);

			// Wrong cluster ID is rejected.
			await expect(
				mac.cluster.ensureOSBaseImage(
					create(EnsureOSBaseImageRequestSchema, {
						clusterId: "other-cluster",
						key: "raw-arm64-k1",
						imageRef: "debian:trixie-slim",
						arch: "arm64",
						diskBytes: 16n << 30n,
					}),
				),
			).rejects.toBeInstanceOf(ConnectError);
			try {
				await mac.cluster.ensureOSBaseImage(
					create(EnsureOSBaseImageRequestSchema, {
						clusterId: mac.clusterId,
						key: "",
						imageRef: "debian:trixie-slim",
						arch: "arm64",
						diskBytes: 16n << 30n,
					}),
				);
			} catch (err) {
				expect(err).toBeInstanceOf(ConnectError);
				expect((err as ConnectError).code).toBe(Code.InvalidArgument);
			}
		} finally {
			await Promise.all([closeSocket(oldLinux.ws), closeSocket(newLinux.ws)]);
		}
	});

	it("shares provisioned baseimg-* cells via lookupOnly/publishCell and prunes superseded slots", async () => {
		const w1 = await joinWorker("linux-pub-1", { arch: "amd64", os: "linux" });
		const w2 = await joinWorker("linux-pub-2", { arch: "amd64", os: "linux" });
		const debianOld = "public.ecr.aws/debian/debian:trixie-slim@sha256:1111";
		const debianNew = "public.ecr.aws/debian/debian:trixie-slim@sha256:2222";
		const ubuntuImg = "public.ecr.aws/ubuntu/ubuntu:24.04@sha256:3333";

		// Lookup miss returns empty without requiring diskBytes or a Linux import tunnel.
		const miss = await w2.cluster.ensureOSBaseImage(
			create(EnsureOSBaseImageRequestSchema, {
				clusterId: w2.clusterId,
				key: "baseimg-debian-old",
				imageRef: debianOld,
				arch: "amd64",
				tenant: 0n,
				lookupOnly: true,
			}),
		);
		expect(miss.cell).toBeUndefined();

		// Worker 1 publishes provisioned amd64 Debian cell + Ubuntu cell + arm64 Debian cell.
		const pub1 = await w1.cluster.ensureOSBaseImage(
			create(EnsureOSBaseImageRequestSchema, {
				clusterId: w1.clusterId,
				key: "baseimg-debian-old",
				imageRef: debianOld,
				arch: "amd64",
				tenant: 0n,
				publishCell: create(CladefsCellSchema, {
					tenant: 0n,
					cell: 801n,
					version: 10n,
					arch: "amd64",
					runtime: "vm",
				}),
			}),
		);
		expect(pub1.cell?.cell).toBe(801n);
		expect(pub1.cell?.version).toBe(10n);

		await w1.cluster.ensureOSBaseImage(
			create(EnsureOSBaseImageRequestSchema, {
				clusterId: w1.clusterId,
				key: "baseimg-ubuntu",
				imageRef: ubuntuImg,
				arch: "amd64",
				tenant: 0n,
				publishCell: create(CladefsCellSchema, {
					tenant: 0n,
					cell: 802n,
					version: 11n,
					arch: "amd64",
					runtime: "vm",
				}),
			}),
		);
		await w1.cluster.ensureOSBaseImage(
			create(EnsureOSBaseImageRequestSchema, {
				clusterId: w1.clusterId,
				key: "baseimg-debian-arm64",
				imageRef: debianOld,
				arch: "arm64",
				tenant: 0n,
				publishCell: create(CladefsCellSchema, {
					tenant: 0n,
					cell: 803n,
					version: 12n,
					arch: "arm64",
					runtime: "vm",
				}),
			}),
		);

		// Worker 2 immediately adopts cell 801 via lookupOnly.
		const hit = await w2.cluster.ensureOSBaseImage(
			create(EnsureOSBaseImageRequestSchema, {
				clusterId: w2.clusterId,
				key: "baseimg-debian-old",
				arch: "amd64",
				tenant: 0n,
				lookupOnly: true,
			}),
		);
		expect(hit.cell?.cell).toBe(801n);
		expect(hit.cell?.version).toBe(10n);

		// Concurrent publish without forceRebuild is first-write-wins (returns canonical 801).
		const raced = await w2.cluster.ensureOSBaseImage(
			create(EnsureOSBaseImageRequestSchema, {
				clusterId: w2.clusterId,
				key: "baseimg-debian-old",
				imageRef: debianOld,
				arch: "amd64",
				tenant: 0n,
				publishCell: create(CladefsCellSchema, {
					tenant: 0n,
					cell: 899n,
					version: 1n,
					arch: "amd64",
					runtime: "vm",
				}),
			}),
		);
		expect(raced.cell?.cell).toBe(801n);

		// forceRebuild overwrites a gone cell.
		const replaced = await w2.cluster.ensureOSBaseImage(
			create(EnsureOSBaseImageRequestSchema, {
				clusterId: w2.clusterId,
				key: "baseimg-debian-old",
				imageRef: debianOld,
				arch: "amd64",
				tenant: 0n,
				forceRebuild: true,
				publishCell: create(CladefsCellSchema, {
					tenant: 0n,
					cell: 804n,
					version: 13n,
					arch: "amd64",
					runtime: "vm",
				}),
			}),
		);
		expect(replaced.cell?.cell).toBe(804n);

		// Publishing a new Debian digest on amd64 prunes the superseded amd64 Debian slot,
		// while preserving amd64 Ubuntu and arm64 Debian.
		await w1.cluster.ensureOSBaseImage(
			create(EnsureOSBaseImageRequestSchema, {
				clusterId: w1.clusterId,
				key: "baseimg-debian-new",
				imageRef: debianNew,
				arch: "amd64",
				tenant: 0n,
				publishCell: create(CladefsCellSchema, {
					tenant: 0n,
					cell: 805n,
					version: 14n,
					arch: "amd64",
					runtime: "vm",
				}),
			}),
		);

		const oldGone = await w2.cluster.ensureOSBaseImage(
			create(EnsureOSBaseImageRequestSchema, {
				clusterId: w2.clusterId,
				key: "baseimg-debian-old",
				arch: "amd64",
				tenant: 0n,
				lookupOnly: true,
			}),
		);
		expect(oldGone.cell).toBeUndefined();

		const ubuntuKept = await w2.cluster.ensureOSBaseImage(
			create(EnsureOSBaseImageRequestSchema, {
				clusterId: w2.clusterId,
				key: "baseimg-ubuntu",
				arch: "amd64",
				tenant: 0n,
				lookupOnly: true,
			}),
		);
		expect(ubuntuKept.cell?.cell).toBe(802n);

		const armKept = await w2.cluster.ensureOSBaseImage(
			create(EnsureOSBaseImageRequestSchema, {
				clusterId: w2.clusterId,
				key: "baseimg-debian-arm64",
				arch: "arm64",
				tenant: 0n,
				lookupOnly: true,
			}),
		);
		expect(armKept.cell?.cell).toBe(803n);
	});
});
