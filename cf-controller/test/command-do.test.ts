import { env, runDurableObjectAlarm, runInDurableObject, SELF } from "cloudflare:test";
import { create, fromBinary, toBinary } from "@bufbuild/protobuf";
import { createClient, type Interceptor } from "@connectrpc/connect";
import { createFetchClient } from "@connectrpc/connect/protocol";
import { createTransport } from "@connectrpc/connect/protocol-connect";
import { describe, expect, it, vi } from "vite-plus/test";
import {
	CommandStoreClient,
	commandDoName,
	MAX_RPC_OUTPUT_BYTES,
	type CommandDO,
} from "../src/command-do.ts";
import { KEEP_HISTORY_MS } from "../src/store/index.ts";
import type { ControllerEnv } from "../src/controller-do.ts";
import {
	CheckpointSchema,
	ClusterService,
	CommandDiagnosticsSchema,
	CommandInterventionSchema,
	CommandLogSchema,
	CommandProfileSchema,
	CommandSampleSchema,
	CommandSchema,
	CommandState,
	FinishedCommandSchema,
	InterventionKind,
	ProfileFunctionSchema,
	ResourcesSchema,
	StampSchema,
	WorkspaceService,
} from "../src/gen/hotbed/v1/hotbed_pb.ts";
import type { TunnelDownMessage, TunnelUpMessage } from "../src/tunnel.ts";

const OWNER_TOKEN = "test-owner-secret";
const JOIN_TOKEN = "test-join-secret";

function makeClients(token: string, extraHeaders: Record<string, string> = {}) {
	const authInterceptor: Interceptor = (next) => async (req) => {
		req.header.set("Authorization", `Bearer ${token}`);
		for (const [k, v] of Object.entries(extraHeaders)) req.header.set(k, v);
		return next(req);
	};
	const transport = createTransport({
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
	return {
		cluster: createClient(ClusterService, transport),
		workspaces: createClient(WorkspaceService, transport),
	};
}

describe("CommandDO per-command SQLite storage via typed Workers RPC", () => {
	it("isolates per-command profiles, diagnostics, samples, and output logs across CommandDO instances and prunes on alarm", async () => {
		const testEnv = env as unknown as ControllerEnv;
		const cmdA = testEnv.COMMAND.getByName(commandDoName("cluster-test", "cmd-a"));
		const cmdB = testEnv.COMMAND.getByName(commandDoName("cluster-test", "cmd-b"));
		const baseNow = Date.now();

		// 1. Profile stored in cmdA is invisible to cmdB
		const profA = create(CommandProfileSchema, {
			commandId: "cmd-a",
			profiler: "opentelemetry-ebpf-profiler",
			totalSamples: 42n,
			topFunctions: [
				create(ProfileFunctionSchema, { frame: 0, selfSamples: 42n, totalSamples: 42n }),
			],
		});
		await cmdA.saveProfile({
			nodeId: "node-1",
			endedAtMs: baseNow,
			doc: toBinary(CommandProfileSchema, profA),
			nowMs: baseNow,
		});
		const gotProfA = await cmdA.getProfile();
		expect(gotProfA).not.toBeNull();
		expect(fromBinary(CommandProfileSchema, gotProfA!).totalSamples).toBe(42n);
		expect(await cmdB.getProfile()).toBeNull();

		// 2. Diagnostics ordered by seq
		await cmdA.saveDiagnostics({
			nodeId: "node-1",
			seq: 1,
			createdAtMs: baseNow + 1000,
			doc: '{"commandId":"cmd-a","intervention":{"seq":1}}',
			nowMs: baseNow + 1000,
		});
		await cmdA.saveDiagnostics({
			nodeId: "node-1",
			seq: 2,
			createdAtMs: baseNow + 2000,
			doc: '{"commandId":"cmd-a","intervention":{"seq":2}}',
			nowMs: baseNow + 2000,
		});
		expect(await cmdA.hasDiagnostics()).toBe(true);
		expect(await cmdB.hasDiagnostics()).toBe(false);
		expect(await cmdA.getDiagnostic(2)).toContain('"seq":2');
		expect(await cmdA.listDiagnosticsAfter(1)).toHaveLength(1);

		// 3. Samples keep only newest maxSamples
		for (let seq = 1; seq <= 4; seq++) {
			const s = create(CommandSampleSchema, { commandId: "cmd-a", seq, durationSeconds: 3 });
			await cmdA.saveSample({
				nodeId: "node-1",
				seq,
				createdAtMs: baseNow + seq * 1000,
				meta: JSON.stringify({ commandId: "cmd-a", seq }),
				doc: toBinary(CommandSampleSchema, s),
				maxSamples: 2,
				nowMs: baseNow + seq * 1000,
			});
		}
		expect(await cmdA.listSamples()).toHaveLength(2);
		expect(await cmdA.getSample(1)).toBeNull();
		expect(await cmdA.getSample(2)).toBeNull();
		expect(await cmdA.getSample(3)).not.toBeNull();
		expect(await cmdA.getSample(4)).not.toBeNull();

		// 4. Cached output log preserves per-line timestamps
		const log = create(CommandLogSchema, {
			commandId: "cmd-a",
			lines: ["alpha", "beta"],
			lineTimestamps: [BigInt(baseNow + 1234), BigInt(baseNow + 2567)],
			cut: false,
		});
		await cmdA.saveOutputLog({
			tail: 2000,
			cut: false,
			doc: toBinary(CommandLogSchema, log),
			nowMs: baseNow + 3000,
		});
		const gotLog = await cmdA.getOutputLog();
		expect(gotLog).not.toBeNull();
		const decodedLog = fromBinary(CommandLogSchema, gotLog!.doc);
		expect(decodedLog.lines).toEqual(["alpha", "beta"]);
		expect(decodedLog.lineTimestamps).toEqual([BigInt(baseNow + 1234), BigInt(baseNow + 2567)]);

		// 5. Alarm self-prunes expired CommandDO storage
		await cmdA.expireNowForTest();
		await runDurableObjectAlarm(cmdA);
		expect(await cmdA.getProfile()).toBeNull();
	});

	it("routes PushEvents profiles/diagnostics, SaveCommandDiagnostics, SaveCommandSample, and GetProfile through CommandDO", async () => {
		const testEnv = env as unknown as ControllerEnv;
		const owner = makeClients(OWNER_TOKEN);
		const joiner = makeClients(JOIN_TOKEN, {
			"X-Hotbed-Node-Id": "node-cmddo",
			"X-Hotbed-Host": "cmddo-host",
		});

		const joined = await joiner.cluster.join({});
		expect(joined.workerToken).toBeTruthy();
		const worker = makeClients(joined.workerToken, {
			"X-Hotbed-Node-Id": "node-cmddo",
			"X-Hotbed-Host": "cmddo-host",
		});
		const cmdId = "cmd-do-e2e-1";
		const nowMs = BigInt(Date.now());

		const pushRes = await worker.cluster.pushEvents({
			clusterId: joined.clusterId,
			epoch: "epoch-cmddo",
			checkpoint: {
				seq: 1n,
				commands: [
					create(CommandSchema, {
						id: cmdId,
						workspaceId: "ws-1",
						nodeId: "node-cmddo",
						state: CommandState.SUCCEEDED,
						argv: "go test ./...",
						endedAt: nowMs,
					}),
				],
			},
			events: [
				{
					seq: 1n,
					at: nowMs,
					change: {
						case: "command",
						value: {
							what: "finished",
							command: create(CommandSchema, {
								id: cmdId,
								workspaceId: "ws-1",
								nodeId: "node-cmddo",
								state: CommandState.SUCCEEDED,
								argv: "go test ./...",
								endedAt: nowMs,
							}),
							finished: create(FinishedCommandSchema, {
								id: cmdId,
								workspaceId: "ws-1",
								nodeId: "node-cmddo",
								state: CommandState.SUCCEEDED,
								argv: "go test ./...",
								endedAt: nowMs,
								seconds: 1.5,
							}),
							profile: create(CommandProfileSchema, {
								commandId: cmdId,
								profiler: "opentelemetry-ebpf-profiler",
								active: true,
								totalSamples: 99n,
								topFunctions: [
									create(ProfileFunctionSchema, {
										frame: 0,
										selfSamples: 99n,
										totalSamples: 99n,
									}),
								],
							}),
						},
					},
				},
			],
		});
		expect(pushRes.checkpointNeeded).toBe(false);

		// Profile is read back via GetProfile from CommandDO
		const prof = await owner.workspaces.getProfile({
			target: { case: "commandId", value: cmdId },
		});
		expect(prof.totalSamples).toBe(99n);
		expect(prof.live).toBe(false);

		// Verify it physically lives in CommandDO (accessed via typed RPC)
		const directCmdDo = testEnv.COMMAND.getByName(commandDoName(joined.clusterId, cmdId));
		expect(await directCmdDo.getProfile()).not.toBeNull();

		// SaveCommandDiagnostics & GetCommandDiagnostics
		await worker.cluster.saveCommandDiagnostics({
			diagnostics: create(CommandDiagnosticsSchema, {
				commandId: cmdId,
				intervention: create(CommandInterventionSchema, {
					seq: 1,
					kind: InterventionKind.STOP,
					comment: "stuck",
					by: create(StampSchema, { at: nowMs, host: "cmddo-host" }),
				}),
			}),
		});
		const diags = await owner.cluster.getCommandDiagnostics({ id: cmdId });
		expect(diags.diagnostics).toHaveLength(1);
		expect(diags.diagnostics[0].intervention?.comment).toBe("stuck");
		expect(await directCmdDo.hasDiagnostics()).toBe(true);

		// SaveCommandSample, ListCommandSamples, GetCommandSample
		await worker.cluster.saveCommandSample({
			sample: create(CommandSampleSchema, {
				commandId: cmdId,
				seq: 1,
				durationSeconds: 3,
				by: create(StampSchema, { at: nowMs, host: "cmddo-host" }),
			}),
		});
		const listed = await owner.cluster.listCommandSamples({ id: cmdId });
		expect(listed.samples).toHaveLength(1);
		expect(listed.samples[0].seq).toBe(1);
		const fetchedSample = await owner.cluster.getCommandSample({ id: cmdId, seq: 1 });
		expect(fetchedSample.durationSeconds).toBe(3);

		// Cached output log in CommandDO is returned by GetLogLines even when worker is offline
		const cachedLog = create(CommandLogSchema, {
			commandId: cmdId,
			lines: ["line-1", "line-2", "line-3"],
			lineTimestamps: [1_700_000_001_000n, 1_700_000_002_000n, 1_700_000_003_000n],
			cut: false,
		});
		await directCmdDo.saveOutputLog({
			tail: 2000,
			cut: false,
			doc: toBinary(CommandLogSchema, cachedLog),
			nowMs: Number(nowMs),
		});
		const tail2 = await owner.workspaces.getLogLines({ id: cmdId, tail: 2 });
		expect(tail2.lines).toEqual(["line-2", "line-3"]);
		expect(tail2.lineTimestamps).toEqual([1_700_000_002_000n, 1_700_000_003_000n]);

		// Workers push live output chunks to CommandDO as output arrives; GetLogLines
		// and FollowLog serve directly from CommandDO without hitting any worker tunnel.
		const liveCmdId = "c-live-stream";
		await worker.cluster.pushEvents({
			clusterId: joined.clusterId,
			epoch: "epoch-live-stream",
			checkpoint: create(CheckpointSchema, {
				seq: 1n,
				commands: [
					create(CommandSchema, {
						id: liveCmdId,
						workspaceId: "ws-live-stream",
						nodeId: "node-cmddo",
						state: CommandState.RUNNING,
						argv: "echo live",
					}),
				],
			}),
		});
		// Another joined worker cannot forge output or samples for this worker's
		// command, nor write to an unknown command ID (#20169).
		const otherNodeId = "node-other-worker";
		const otherJoin = await makeClients(JOIN_TOKEN, {
			"X-Hotbed-Node-Id": otherNodeId,
			"X-Hotbed-Host": "other-worker",
		}).cluster.join({});
		const otherWorker = makeClients(otherJoin.workerToken, {
			"X-Hotbed-Node-Id": otherNodeId,
			"X-Hotbed-Host": "other-worker",
		});
		await expect(
			otherWorker.cluster.pushCommandOutput({
				commandId: liveCmdId,
				chunks: [
					{
						offset: 0n,
						nextOffset: 4n,
						receivedAt: 1_700_000_000_000n,
						data: new TextEncoder().encode("fake"),
					},
				],
				eof: false,
			}),
		).rejects.toThrow(/does not own command/);
		await expect(
			otherWorker.cluster.saveCommandSample({
				sample: create(CommandSampleSchema, {
					commandId: liveCmdId,
					seq: 99,
					durationSeconds: 1,
					by: create(StampSchema, { at: nowMs, host: "other-worker" }),
				}),
			}),
		).rejects.toThrow(/does not own command/);
		await expect(
			otherWorker.cluster.saveCommandDiagnostics({
				diagnostics: create(CommandDiagnosticsSchema, {
					commandId: liveCmdId,
					intervention: create(CommandInterventionSchema, {
						seq: 1,
						kind: InterventionKind.STOP,
						comment: "forged",
						by: create(StampSchema, { at: nowMs, host: "other-worker" }),
					}),
				}),
			}),
		).rejects.toThrow(/does not own command/);
		await expect(
			otherWorker.cluster.pushCommandOutput({
				commandId: "c-unknown-command",
				chunks: [],
				eof: false,
			}),
		).rejects.toThrow(/no command/);
		const enc = new TextEncoder();
		const b1 = enc.encode("hello\nprogress 10%\rprogress 100%\n");
		const r1 = await worker.cluster.pushCommandOutput({
			commandId: liveCmdId,
			chunks: [
				{
					offset: 0n,
					nextOffset: BigInt(b1.byteLength),
					receivedAt: 1_700_000_100_000n,
					data: b1,
				},
			],
			eof: false,
		});
		expect(r1.ackedOffset).toBe(BigInt(b1.byteLength));

		// Duplicate retry at offset 0 is idempotent.
		const rDup = await worker.cluster.pushCommandOutput({
			commandId: liveCmdId,
			chunks: [
				{
					offset: 0n,
					nextOffset: BigInt(b1.byteLength),
					receivedAt: 1_700_000_100_000n,
					data: b1,
				},
			],
			eof: false,
		});
		expect(rDup.ackedOffset).toBe(BigInt(b1.byteLength));

		// Second chunk arrives with ANSI color + eof=true.
		const b2 = enc.encode("\x1b[32mok\x1b[0m\n");
		const r2 = await worker.cluster.pushCommandOutput({
			commandId: liveCmdId,
			chunks: [
				{
					offset: BigInt(b1.byteLength),
					nextOffset: BigInt(b1.byteLength + b2.byteLength),
					receivedAt: 1_700_000_200_000n,
					data: b2,
				},
			],
			eof: true,
		});
		expect(r2.ackedOffset).toBe(BigInt(b1.byteLength + b2.byteLength));

		// GetLogLines settles CR redraws and strips ANSI escapes with exact per-line timestamps.
		const liveLines = await owner.workspaces.getLogLines({ id: liveCmdId, tail: 10 });
		expect(liveLines.lines).toEqual(["hello", "progress 100%", "ok"]);
		expect(liveLines.lineTimestamps).toEqual([
			1_700_000_100_000n,
			1_700_000_100_000n,
			1_700_000_200_000n,
		]);

		// FollowLog (non-follow) streams raw chunks & timestamps directly from CommandDO,
		// including mid-chunk offset slicing.
		const rawChunks: Array<{ text: string; nextOffset: bigint; receivedAt: bigint }> = [];
		for await (const chunk of owner.workspaces.followLog({
			id: liveCmdId,
			offset: 6n, // after "hello\n"
			follow: false,
			timestamps: true,
		})) {
			rawChunks.push({
				text: new TextDecoder().decode(chunk.data),
				nextOffset: chunk.nextOffset,
				receivedAt: chunk.receivedAt,
			});
		}
		expect(rawChunks).toEqual([
			{
				text: "progress 10%\rprogress 100%\n",
				nextOffset: BigInt(b1.byteLength),
				receivedAt: 1_700_000_100_000n,
			},
			{
				text: "\x1b[32mok\x1b[0m\n",
				nextOffset: BigInt(b1.byteLength + b2.byteLength),
				receivedAt: 1_700_000_200_000n,
			},
		]);

		// QueryOutput serves finished commands directly from CommandDO when the worker
		// is offline, supporting settling, range paging, grep, and exclude.
		await worker.cluster.pushCommandOutput({
			commandId: cmdId,
			chunks: [
				{
					offset: 0n,
					nextOffset: BigInt(b1.byteLength),
					receivedAt: 1_700_000_100_000n,
					data: b1,
				},
				{
					offset: BigInt(b1.byteLength),
					nextOffset: BigInt(b1.byteLength + b2.byteLength),
					receivedAt: 1_700_000_200_000n,
					data: b2,
				},
			],
			eof: true,
		});
		const queried = await owner.workspaces.queryOutput({
			id: cmdId,
			grep: ["progress|ok"],
			exclude: ["hello"],
		});
		expect(queried.state).toBe(CommandState.SUCCEEDED);
		expect(queried.totalLines).toBe(3n);
		expect(queried.matches).toBe(2n);
		expect(queried.lines.map((l) => [l.number, l.text, l.match])).toEqual([
			[2n, "progress 100%", true],
			[3n, "ok", true],
		]);
	});

	it("serves ControllerDO via typed Workers RPC and rejects non-WebSocket HTTP fetch() calls", async () => {
		const testEnv = env as unknown as ControllerEnv;
		const stub = testEnv.CONTROLLER.getByName("rpc-only-check");

		// Typed Workers RPC works
		const health = await stub.getHealth();
		expect(health.ok).toBe(true);
		expect(health.clusterId).toBeTruthy();

		// Legacy /internal/* HTTP routes no longer exist even via handleHttpRequest
		const internalRes = await stub.handleHttpRequest(
			new Request("https://controller.test/internal/signup/check", {
				method: "POST",
				body: JSON.stringify({ userId: "u1" }),
			}),
		);
		expect(internalRes.status).toBe(404);

		// Direct stub.fetch() refuses non-WebSocket HTTP calls
		const directFetchRes = await stub.fetch(new Request("https://controller.test/healthz"));
		expect(directFetchRes.status).toBe(405);

		// Main ControllerDO SQLite no longer has command_profiles, command_diagnostics, or command_samples tables
		const tables = await runInDurableObject(stub, (_instance, state) =>
			state.storage.sql
				.exec("SELECT name FROM sqlite_master WHERE type = 'table'")
				.toArray()
				.map((r) => (typeof r.name === "string" ? r.name : "")),
		);
		expect(tables).not.toContain("command_profiles");
		expect(tables).not.toContain("command_diagnostics");
		expect(tables).not.toContain("command_samples");
	});

	it("reads stored output from the tail only up to its byte budget", async () => {
		const testEnv = env as unknown as ControllerEnv;
		const stub = testEnv.COMMAND.getByName(commandDoName("cluster-test", "cmd-budget"));
		const chunkBytes = 256 << 10;
		const chunkCount = 40;
		const line = `${"x".repeat(1023)}\n`;
		const chunks = Array.from({ length: chunkCount }, (_, i) => ({
			offset: i * chunkBytes,
			nextOffset: (i + 1) * chunkBytes,
			receivedAt: 1_700_000_000_000 + i,
			data: new TextEncoder().encode(line.repeat(chunkBytes / line.length)),
		}));
		for (let i = 0; i < chunkCount; i += 8) {
			await stub.appendOutputChunks({ chunks: chunks.slice(i, i + 8), eof: i + 8 >= chunkCount });
		}

		const { rowsRead, result } = await runInDurableObject(stub, (instance: CommandDO, state) => {
			const cursors: SqlStorageCursor<Record<string, SqlStorageValue>>[] = [];
			const exec = state.storage.sql.exec.bind(state.storage.sql);
			const spy = vi
				.spyOn(state.storage.sql, "exec")
				.mockImplementation((query: string, ...bindings: unknown[]) => {
					const cursor = exec(query, ...bindings);
					if (query.includes("ORDER BY offset DESC")) cursors.push(cursor);
					return cursor;
				});
			try {
				const result = instance.getOutputLines(10, 64 << 10);
				return { rowsRead: cursors.map((c) => c.rowsRead), result };
			} finally {
				spy.mockRestore();
			}
		});
		// The 2 MiB read budget is 8 chunks of 256 KiB; the ninth crosses it, and the cursor has read one row ahead.
		expect(rowsRead).toEqual([10]);
		expect(result.lines).toEqual(Array.from({ length: 10 }, () => "x".repeat(1023)));
		expect(result.eof).toBe(true);
	});

	/** Runs fn in the CommandDO, counting the SQLite rows its statements read. */
	async function rowsReadBy<T>(
		stub: DurableObjectStub<CommandDO>,
		fn: (instance: CommandDO) => T | Promise<T>,
	): Promise<{ rowsRead: number; result: T }> {
		return runInDurableObject(stub, async (instance: CommandDO, state) => {
			const cursors: SqlStorageCursor<Record<string, SqlStorageValue>>[] = [];
			const exec = state.storage.sql.exec.bind(state.storage.sql);
			const spy = vi
				.spyOn(state.storage.sql, "exec")
				.mockImplementation((query: string, ...bindings: unknown[]) => {
					const cursor = exec(query, ...bindings);
					cursors.push(cursor);
					return cursor;
				});
			try {
				const result = await fn(instance);
				return { rowsRead: cursors.reduce((n, c) => n + c.rowsRead, 0), result };
			} finally {
				spy.mockRestore();
			}
		});
	}

	it("appends to and reads a long stored log touching only the rows each call needs", async () => {
		// Rows read are billed: a push or read that scans the log costs as
		// many rows as it holds chunks (tens of thousands), on every call.
		const testEnv = env as unknown as ControllerEnv;
		const stub = testEnv.COMMAND.getByName(commandDoName("cluster-test", "cmd-long-log"));
		const chunk = (i: number) => ({
			offset: i * 10,
			nextOffset: i * 10 + 10,
			receivedAt: 1_700_000_000_000 + i,
			data: new TextEncoder().encode(`line ${String(i).padStart(4, "0")}\n`),
		});
		const count = 3000;
		for (let i = 0; i < count; i += 500) {
			await stub.appendOutputChunks({
				chunks: Array.from({ length: 500 }, (_, j) => chunk(i + j)),
				eof: false,
			});
		}

		const append = await rowsReadBy(stub, (cmd) =>
			cmd.appendOutputChunks({ chunks: [chunk(count)], eof: false }),
		);
		expect(append.result.ackedOffset).toBe((count + 1) * 10);
		expect(append.rowsRead).toBeLessThan(6);

		// From mid-way through the last stored chunk but one.
		const tail = await rowsReadBy(stub, (cmd) => cmd.readOutputChunks(count * 10 - 5));
		expect(tail.result.chunks.map((c) => c.offset)).toEqual([(count - 1) * 10, count * 10]);
		expect(tail.result.eof).toBe(false);
		expect(tail.rowsRead).toBeLessThan(6);

		// From the start, stopped at a byte budget: the rest is left unread.
		const head = await rowsReadBy(stub, (cmd) => cmd.readOutputChunks(0, 25));
		expect(head.result.chunks.map((c) => c.offset)).toEqual([0, 10, 20]);
		expect(head.rowsRead).toBeLessThan(8);

		const status = await rowsReadBy(stub, (cmd) => cmd.outputStatus());
		expect(status.result).toEqual({ eof: false, hasOutput: true });
		expect(status.rowsRead).toBe(0);

		// Polling at the current tail with no new bytes reads zero SQLite rows.
		const endOffset = (count + 1) * 10;
		const atTail = await rowsReadBy(stub, (cmd) => cmd.readOutputChunks(endOffset));
		expect(atTail.result).toEqual({ chunks: [], eof: false, hasOutput: true, hasMore: false });
		expect(atTail.rowsRead).toBe(0);

		// Appending a new chunk updates cachedEnd immediately and stays zero-read on warm metadata.
		const nextAppend = await rowsReadBy(stub, (cmd) =>
			cmd.appendOutputChunks({ chunks: [chunk(count + 1)], eof: true }),
		);
		expect(nextAppend.result.ackedOffset).toBe((count + 2) * 10);
		expect(nextAppend.rowsRead).toBeLessThanOrEqual(2);

		const newTail = await rowsReadBy(stub, (cmd) => cmd.readOutputChunks(endOffset));
		expect(newTail.result.chunks.map((c) => c.offset)).toEqual([endOffset]);
		expect(newTail.result.eof).toBe(true);

		const pastEof = await rowsReadBy(stub, (cmd) => cmd.readOutputChunks((count + 2) * 10));
		expect(pastEof.result).toEqual({ chunks: [], eof: true, hasOutput: true, hasMore: false });
		expect(pastEof.rowsRead).toBe(0);

		// clear() wipes cached state so subsequent reads see an empty DO.
		await stub.clear();
		expect(await stub.outputStatus()).toEqual({ eof: false, hasOutput: false });
		expect(await stub.readOutputChunks(0)).toEqual({ chunks: [], eof: false, hasOutput: false });
	});

	it("reads from any offset what lies past it, and claims EOF only for a read that reached the end", async () => {
		const testEnv = env as unknown as ControllerEnv;
		const stub = testEnv.COMMAND.getByName(commandDoName("cluster-test", "cmd-read-offsets"));
		const enc = (s: string) => new TextEncoder().encode(s);
		// Plain bytes, a gap the worker skipped, then more bytes.
		await stub.appendOutputChunks({
			chunks: [
				{ offset: 0, nextOffset: 4, receivedAt: 1, data: enc("abcd") },
				{ offset: 4, nextOffset: 8, receivedAt: 2, data: enc("efgh") },
				{ offset: 12, nextOffset: 16, receivedAt: 3, data: enc("mnop") },
			],
			eof: true,
		});
		const offsets = async (after: number, maxBytes = 0) => {
			const r = await stub.readOutputChunks(after, maxBytes);
			return { at: r.chunks.map((c) => c.offset), eof: r.eof };
		};
		expect(await offsets(0)).toEqual({ at: [0, 4, 12], eof: true });
		expect(await offsets(3)).toEqual({ at: [0, 4, 12], eof: true });
		expect(await offsets(4)).toEqual({ at: [4, 12], eof: true });
		expect(await offsets(9)).toEqual({ at: [12], eof: true });
		expect(await offsets(16)).toEqual({ at: [], eof: true });
		expect(await offsets(100)).toEqual({ at: [], eof: true });
		expect(await offsets(0, 5)).toEqual({ at: [0, 4], eof: false });
		// Stopped at the budget by the last chunk: that is the end.
		expect(await offsets(9, 4)).toEqual({ at: [12], eof: true });
	});

	it("still reads and appends to a log stored before pushes kept chunks from overlapping", async () => {
		// Before 5b0afba1 a retried push could store a chunk inside one
		// already stored: such logs live on for 30 days.
		const testEnv = env as unknown as ControllerEnv;
		const stub = testEnv.COMMAND.getByName(commandDoName("cluster-test", "cmd-overlapping"));
		await stub.appendOutputChunks({ chunks: [], eof: false });
		await runInDurableObject(stub, (instance: CommandDO, state) => {
			const bytes = (n: number, c: string) => new TextEncoder().encode(c.repeat(n));
			state.storage.sql.exec("DELETE FROM command_meta WHERE key = 'output_contiguous'");
			state.storage.sql.exec(
				"INSERT INTO command_output_chunks (offset, next_offset, received_at, data) VALUES (0, 100, 1, ?), (40, 60, 2, ?)",
				bytes(100, "a"),
				bytes(20, "b"),
			);
			instance.resetCacheForTest();
		});
		const read = await stub.readOutputChunks(70);
		expect(read.chunks.map((c) => [c.offset, c.nextOffset])).toEqual([[0, 100]]);
		const { ackedOffset } = await stub.appendOutputChunks({
			chunks: [
				{
					offset: 60,
					nextOffset: 110,
					receivedAt: 3,
					data: new TextEncoder().encode("c".repeat(50)),
				},
			],
			eof: true,
		});
		expect(ackedOffset).toBe(110);
		expect((await stub.readOutputChunks(100)).chunks.map((c) => [c.offset, c.nextOffset])).toEqual([
			[100, 110],
		]);
	});

	it("checks a log stored before it was marked once, and seeks in it from then on", async () => {
		const testEnv = env as unknown as ControllerEnv;
		const stub = testEnv.COMMAND.getByName(commandDoName("cluster-test", "cmd-unmarked"));
		await stub.appendOutputChunks({ chunks: [], eof: false });
		await runInDurableObject(stub, (instance: CommandDO, state) => {
			for (let i = 0; i < 1000; i++) {
				state.storage.sql.exec(
					"INSERT INTO command_output_chunks (offset, next_offset, received_at, data) VALUES (?, ?, 1, ?)",
					i * 4,
					i * 4 + 4,
					new TextEncoder().encode("abc\n"),
				);
			}
			state.storage.sql.exec("DELETE FROM command_meta WHERE key = 'output_contiguous'");
			instance.resetCacheForTest();
		});
		const first = await rowsReadBy(stub, (cmd) => cmd.readOutputChunks(3998));
		expect(first.result.chunks.map((c) => c.offset)).toEqual([3996]);
		const next = await rowsReadBy(stub, (cmd) => cmd.readOutputChunks(3998));
		expect(next.result.chunks.map((c) => c.offset)).toEqual([3996]);
		expect(next.rowsRead).toBeLessThan(6);
	});

	it("counts unread bytes past afterOffset toward maxBytes so multi-byte sequences spanning chunks stay readable (#16599)", async () => {
		const testEnv = env as unknown as ControllerEnv;
		const stub = testEnv.COMMAND.getByName(commandDoName("cluster-test", "cmd-unread-budget"));
		const sample = new TextEncoder().encode("012345678€tail");
		await stub.appendOutputChunks({
			chunks: [
				// First chunk ends with the first byte (0xE2) of € at offset 9.
				{ offset: 0, nextOffset: 10, receivedAt: 1, data: sample.subarray(0, 10) },
				{ offset: 10, nextOffset: sample.byteLength, receivedAt: 2, data: sample.subarray(10) },
			],
			eof: true,
		});
		const res = await stub.readOutputChunks(9, 4);
		expect(res.chunks.map((c) => c.offset)).toEqual([0, 10]);
		expect(res.eof).toBe(true);
	});

	it("keeps output at least the retention past its latest push", async () => {
		const testEnv = env as unknown as ControllerEnv;
		const stub = testEnv.COMMAND.getByName(commandDoName("cluster-test", "cmd-expiry"));
		const t0 = Date.now() + 86400_000;
		const enc = (x: string) => new TextEncoder().encode(x);
		await stub.appendOutputChunks({
			chunks: [{ offset: 0, nextOffset: 2, receivedAt: 1, data: enc("a\n") }],
			eof: false,
			nowMs: t0,
		});
		const later = t0 + 59 * 60_000;
		await stub.appendOutputChunks({
			chunks: [{ offset: 2, nextOffset: 4, receivedAt: 2, data: enc("b\n") }],
			eof: true,
			nowMs: later,
		});
		const alarm = await runInDurableObject(stub, (_instance: CommandDO, state) =>
			state.storage.getAlarm(),
		);
		expect(alarm).toBeGreaterThanOrEqual(later + KEEP_HISTORY_MS);
	});

	it("keeps its count of stored bytes true through pushes, retries and compaction", async () => {
		// The cap check reads the kept count rather than summing the log.
		const testEnv = env as unknown as ControllerEnv;
		const stub = testEnv.COMMAND.getByName(commandDoName("cluster-test", "cmd-byte-count"));
		const counts = () =>
			runInDurableObject(stub, (_instance: CommandDO, state) => ({
				kept: Number(
					state.storage.sql
						.exec("SELECT value FROM command_meta WHERE key = 'output_bytes'")
						.toArray()[0]?.value ?? -1,
				),
				actual: Number(
					state.storage.sql
						.exec("SELECT COALESCE(SUM(LENGTH(data)), 0) AS n FROM command_output_chunks")
						.one().n,
				),
			}));
		const mib = 1 << 20;
		const line = `${"y".repeat(1023)}\n`;
		const big = new TextEncoder().encode(line.repeat(mib / line.length));
		const chunkAt = (i: number) => ({
			offset: i * mib,
			nextOffset: (i + 1) * mib,
			receivedAt: 1_700_000_000_000 + i,
			data: big,
		});

		await stub.appendOutputChunks({ chunks: [chunkAt(0), chunkAt(1)], eof: false });
		expect(await counts()).toEqual({ kept: 2 * mib, actual: 2 * mib });
		// A retried push stores nothing twice.
		await stub.appendOutputChunks({ chunks: [chunkAt(1), chunkAt(2)], eof: false });
		expect(await counts()).toEqual({ kept: 3 * mib, actual: 3 * mib });

		// A log stored before the count was kept is counted once.
		await runInDurableObject(stub, (instance: CommandDO, state) => {
			state.storage.sql.exec("DELETE FROM command_meta WHERE key = 'output_bytes'");
			instance.resetCacheForTest();
		});
		await stub.appendOutputChunks({ chunks: [chunkAt(3)], eof: false });
		expect(await counts()).toEqual({ kept: 4 * mib, actual: 4 * mib });

		// Past the 32 MiB cap the middle goes, for a marker.
		for (let i = 4; i < 36; i += 4) {
			await stub.appendOutputChunks({
				chunks: [chunkAt(i), chunkAt(i + 1), chunkAt(i + 2), chunkAt(i + 3)],
				eof: i + 4 >= 36,
			});
			const c = await counts();
			expect(c.kept).toBe(c.actual);
		}
		const after = await counts();
		expect(after.actual).toBeLessThanOrEqual(32 * mib);
		const lines = await stub.getOutputLines(5);
		expect(lines.cut).toBe(true);
		expect(lines.eof).toBe(true);
	});

	it("keeps the longer chunk a push retried from the same offset", async () => {
		// A push stored, whose answer was lost: the worker pushes again from
		// the same offset, its chunk there now longer (a live command's
		// bytes wait for their timestamp; once it ended they all go). Nothing
		// it pushed may be lost.
		const testEnv = env as unknown as ControllerEnv;
		const stub = testEnv.COMMAND.getByName(commandDoName("cluster-test", "cmd-retried"));
		const enc = (s: string) => new TextEncoder().encode(s);
		await stub.appendOutputChunks({
			chunks: [
				{ offset: 0, nextOffset: 6, receivedAt: 1, data: enc("first\n") },
				{ offset: 6, nextOffset: 9, receivedAt: 2, data: enc("sec") },
			],
			eof: false,
		});
		const { ackedOffset } = await stub.appendOutputChunks({
			chunks: [
				{ offset: 0, nextOffset: 6, receivedAt: 1, data: enc("first\n") },
				{ offset: 6, nextOffset: 13, receivedAt: 2, data: enc("second\n") },
				{ offset: 13, nextOffset: 19, receivedAt: 3, data: enc("third\n") },
			],
			eof: true,
		});
		expect(ackedOffset).toBe(19);
		expect((await stub.getOutputLines()).lines).toEqual(["first", "second", "third"]);
		const read = await stub.readOutputChunks(0);
		expect(new TextDecoder().decode(new Uint8Array(read.chunks.flatMap((c) => [...c.data])))).toBe(
			"first\nsecond\nthird\n",
		);

		// Pushed again cut shorter, and the next push from where that one
		// ended: nothing is repeated either.
		const again = testEnv.COMMAND.getByName(commandDoName("cluster-test", "cmd-retried-short"));
		await again.appendOutputChunks({
			chunks: [{ offset: 0, nextOffset: 13, receivedAt: 1, data: enc("first\nsecond\n") }],
			eof: false,
		});
		await again.appendOutputChunks({
			chunks: [{ offset: 0, nextOffset: 9, receivedAt: 1, data: enc("first\nsec") }],
			eof: false,
		});
		await again.appendOutputChunks({
			chunks: [
				{ offset: 9, nextOffset: 13, receivedAt: 2, data: enc("ond\n") },
				{ offset: 13, nextOffset: 19, receivedAt: 3, data: enc("third\n") },
			],
			eof: true,
		});
		expect((await again.getOutputLines()).lines).toEqual(["first", "second", "third"]);
	});

	it("serves writes after clear() wiped the schema on a live instance", async () => {
		const testEnv = env as unknown as ControllerEnv;
		const stub = testEnv.COMMAND.getByName(commandDoName("cluster-test", "cmd-cleared"));
		const data = new TextEncoder().encode("before\n");
		await stub.appendOutputChunks({
			chunks: [{ offset: 0, nextOffset: data.byteLength, receivedAt: 1, data }],
			eof: true,
		});
		await stub.clear();
		expect(await stub.getOutputLines()).toEqual({
			lines: [],
			lineTimestamps: [],
			cut: false,
			eof: false,
			hasOutput: false,
		});
		const after = new TextEncoder().encode("after\n");
		await stub.appendOutputChunks({
			chunks: [{ offset: 0, nextOffset: after.byteLength, receivedAt: 2, data: after }],
			eof: true,
		});
		expect((await stub.getOutputLines()).lines).toEqual(["after"]);
	});

	it("queries the online worker when CommandDO only holds an incomplete prefix, and falls back if offline", async () => {
		const owner = makeClients(OWNER_TOKEN);
		const nodeId = "node-partial-log";
		const hostname = "partial-log-host";
		const joiner = makeClients(JOIN_TOKEN, {
			"X-Hotbed-Node-Id": nodeId,
			"X-Hotbed-Host": hostname,
		});
		const joined = await joiner.cluster.join({});
		const worker = makeClients(joined.workerToken, {
			"X-Hotbed-Node-Id": nodeId,
			"X-Hotbed-Host": hostname,
		});
		await worker.cluster.heartbeat({
			clusterId: joined.clusterId,
			resources: create(ResourcesSchema, { arch: "amd64", cpus: 4, memoryBytes: 4n << 30n }),
		});

		const cmdId = "cmd-partial-prefix";
		await worker.cluster.pushEvents({
			clusterId: joined.clusterId,
			epoch: "epoch-partial",
			checkpoint: create(CheckpointSchema, {
				seq: 1n,
				commands: [
					create(CommandSchema, {
						id: cmdId,
						workspaceId: "ws-partial",
						nodeId,
						state: CommandState.RUNNING,
						argv: "emit-big-log",
					}),
				],
			}),
		});

		// Push only the first prefix chunk with eof=false (more output still on the worker).
		const enc = new TextEncoder();
		const prefix = enc.encode("prefix-only\n");
		await worker.cluster.pushCommandOutput({
			commandId: cmdId,
			chunks: [
				{
					offset: 0n,
					nextOffset: BigInt(prefix.byteLength),
					receivedAt: 1_700_000_001_000n,
					data: prefix,
				},
			],
			eof: false,
		});

		// Connect a live worker tunnel that serves the full log on GetLogLines.
		const wsRes = await SELF.fetch("https://controller.test/ws/worker", {
			headers: {
				Upgrade: "websocket",
				Authorization: `Bearer ${joined.workerToken}`,
				"X-Hotbed-Node-Id": nodeId,
				"X-Hotbed-Host": hostname,
			},
		});
		expect(wsRes.status).toBe(101);
		const ws = wsRes.webSocket!;
		ws.accept();
		let workerCalls = 0;
		let forgetCommand = false;
		ws.addEventListener("message", (ev) => {
			const raw = typeof ev.data === "string" ? ev.data : new TextDecoder().decode(ev.data);
			if (raw === "pong") return;
			const msg = JSON.parse(raw) as TunnelDownMessage;
			if (msg.type !== "rpc_req" || msg.procedure !== "/hotbed.v1.WorkspaceService/GetLogLines") {
				return;
			}
			workerCalls++;
			if (forgetCommand) {
				ws.send(
					JSON.stringify({
						type: "rpc_err",
						id: msg.id,
						code: "not_found",
						message: "command forgotten",
					} satisfies TunnelUpMessage),
				);
				return;
			}
			const body = toBinary(
				CommandLogSchema,
				create(CommandLogSchema, {
					commandId: cmdId,
					lines: ["final-line-from-worker"],
					cut: true,
				}),
			);
			let bin = "";
			for (let i = 0; i < body.length; i++) bin += String.fromCharCode(body[i]);
			ws.send(
				JSON.stringify({
					type: "rpc_msg",
					id: msg.id,
					body: btoa(bin),
				} satisfies TunnelUpMessage),
			);
		});

		try {
			// While eof=false and worker is online, GetLogLines must ask the worker rather than returning the stale prefix.
			const fromWorker = await owner.workspaces.getLogLines({ id: cmdId, tail: 3 });
			expect(workerCalls).toBe(1);
			expect(fromWorker.lines).toEqual(["final-line-from-worker"]);
			expect(fromWorker.cut).toBe(true);

			// If the worker fails (e.g. forgot the command or went offline), GetLogLines falls back to the partial prefix.
			forgetCommand = true;
			const fallback = await owner.workspaces.getLogLines({ id: cmdId, tail: 3 });
			expect(workerCalls).toBe(2);
			expect(fallback.lines).toEqual(["prefix-only"]);

			// Once eof=true arrives in CommandDO, GetLogLines serves directly from CommandDO without hitting the worker.
			const suffix = enc.encode("final-line-in-do\n");
			await worker.cluster.pushCommandOutput({
				commandId: cmdId,
				chunks: [
					{
						offset: BigInt(prefix.byteLength),
						nextOffset: BigInt(prefix.byteLength + suffix.byteLength),
						receivedAt: 1_700_000_002_000n,
						data: suffix,
					},
				],
				eof: true,
			});
			const complete = await owner.workspaces.getLogLines({ id: cmdId, tail: 3 });
			expect(workerCalls).toBe(2);
			expect(complete.lines).toEqual(["prefix-only", "final-line-in-do"]);
		} finally {
			ws.close(1000, "test done");
		}
	});

	it("followLog does not serve an incomplete CommandDO prefix as clean EOF when the worker is unreachable", async () => {
		const owner = makeClients(OWNER_TOKEN);
		const nodeId = "node-follow-partial";
		const hostname = "follow-partial-host";
		const joiner = makeClients(JOIN_TOKEN, {
			"X-Hotbed-Node-Id": nodeId,
			"X-Hotbed-Host": hostname,
		});
		const joined = await joiner.cluster.join({});
		const worker = makeClients(joined.workerToken, {
			"X-Hotbed-Node-Id": nodeId,
			"X-Hotbed-Host": hostname,
		});
		await worker.cluster.heartbeat({
			clusterId: joined.clusterId,
			resources: create(ResourcesSchema, { arch: "amd64", cpus: 4, memoryBytes: 4n << 30n }),
		});

		const cmdId = "cmd-follow-partial";
		await worker.cluster.pushEvents({
			clusterId: joined.clusterId,
			epoch: "epoch-follow",
			checkpoint: create(CheckpointSchema, {
				seq: 1n,
				commands: [
					create(CommandSchema, {
						id: cmdId,
						workspaceId: "ws-follow",
						nodeId,
						state: CommandState.SUCCEEDED,
						argv: "echo before && echo after",
					}),
				],
			}),
		});

		const enc = new TextEncoder();
		const before = enc.encode("before\n");
		await worker.cluster.pushCommandOutput({
			commandId: cmdId,
			chunks: [
				{
					offset: 0n,
					nextOffset: BigInt(before.byteLength),
					receivedAt: 1_700_000_001_000n,
					data: before,
				},
			],
			eof: false,
		});

		// Connect a worker tunnel that answers FollowLog with unavailable
		// (e.g. shutting down mid-drain), which maps to WorkerUnreachable immediately.
		const wsRes = await SELF.fetch("https://controller.test/ws/worker", {
			headers: {
				Upgrade: "websocket",
				Authorization: `Bearer ${joined.workerToken}`,
				"X-Hotbed-Node-Id": nodeId,
				"X-Hotbed-Host": hostname,
			},
		});
		expect(wsRes.status).toBe(101);
		const ws = wsRes.webSocket!;
		ws.accept();
		ws.addEventListener("message", (ev) => {
			const raw = typeof ev.data === "string" ? ev.data : new TextDecoder().decode(ev.data);
			if (raw === "pong") return;
			const msg = JSON.parse(raw) as TunnelDownMessage;
			if (msg.type !== "rpc_req" || msg.procedure !== "/hotbed.v1.WorkspaceService/FollowLog") {
				return;
			}
			ws.send(
				JSON.stringify({
					type: "rpc_err",
					id: msg.id,
					code: "WORKER_UNREACHABLE",
					message: "worker shutting down",
					retryable: true,
				} satisfies TunnelUpMessage),
			);
		});

		try {
			// Worker returns WorkerUnreachable while CommandDO only holds "before\n"
			// with eof=false: FollowLog(follow=false, offset=7) must fail with
			// WorkerUnreachable so drainLog retries instead of exiting 0 missing "after\n".
			await expect(async () => {
				for await (const _chunk of owner.workspaces.followLog({
					id: cmdId,
					offset: BigInt(before.byteLength),
					follow: false,
					wait: false,
				})) {
					// consume
				}
			}).rejects.toThrow();

			// Once outputPusher delivers the remaining chunk with eof=true, FollowLog
			// serves the complete tail from CommandDO even when the worker is unavailable.
			const after = enc.encode("after\n");
			await worker.cluster.pushCommandOutput({
				commandId: cmdId,
				chunks: [
					{
						offset: BigInt(before.byteLength),
						nextOffset: BigInt(before.byteLength + after.byteLength),
						receivedAt: 1_700_000_002_000n,
						data: after,
					},
				],
				eof: true,
			});
			const chunks: Uint8Array[] = [];
			for await (const chunk of owner.workspaces.followLog({
				id: cmdId,
				offset: BigInt(before.byteLength),
				follow: false,
				wait: false,
			})) {
				chunks.push(chunk.data);
			}
			const decoded = new TextDecoder().decode(
				chunks.reduce((acc, c) => {
					const out = new Uint8Array(acc.length + c.length);
					out.set(acc);
					out.set(c, acc.length);
					return out;
				}, new Uint8Array()),
			);
			expect(decoded).toBe("after\n");
		} finally {
			ws.close(1000, "test done");
		}
	});

	it("paginates readOutputChunks past MAX_RPC_OUTPUT_BYTES without exceeding DO RPC limits", async () => {
		const cmdId = "c-large-rpc-output";
		const clusterId = "test-large-rpc";
		const testEnv = env as unknown as ControllerEnv;
		const store = new CommandStoreClient(testEnv.COMMAND, clusterId);
		const stub = testEnv.COMMAND.getByName(commandDoName(clusterId, cmdId));

		// Push 5 × 4 MiB = 20 MiB (> 16 MiB MAX_RPC_OUTPUT_BYTES, < 32 MiB stored cap).
		const chunkSize = 4 << 20;
		const totalChunks = 5;
		for (let i = 0; i < totalChunks; i++) {
			const data = new Uint8Array(chunkSize);
			data.fill(0x41 + i);
			await stub.appendOutputChunks({
				chunks: [
					{
						offset: i * chunkSize,
						nextOffset: (i + 1) * chunkSize,
						receivedAt: 1_700_000_000_000 + i,
						data,
					},
				],
				eof: i === totalChunks - 1,
				nowMs: 1_700_000_000_000 + i,
			});
		}

		// Direct DO RPC caps a single return at MAX_RPC_OUTPUT_BYTES (16 MiB) and signals hasMore.
		const singlePage = await stub.readOutputChunks(0, 0);
		expect(singlePage.hasOutput).toBe(true);
		expect(singlePage.hasMore).toBe(true);
		expect(singlePage.eof).toBe(false);
		const singlePageBytes = singlePage.chunks.reduce((sum, c) => sum + c.data.byteLength, 0);
		expect(singlePageBytes).toBeLessThanOrEqual(MAX_RPC_OUTPUT_BYTES);
		expect(singlePage.chunks.length).toBe(4);

		// CommandStoreClient paginates transparently and reassembles all 20 MiB in order.
		const full = await store.readOutputChunks(cmdId, 0, 0);
		expect(full.hasOutput).toBe(true);
		expect(full.eof).toBe(true);
		expect(full.hasMore).toBe(false);
		expect(full.chunks.length).toBe(totalChunks);
		for (let i = 0; i < totalChunks; i++) {
			expect(full.chunks[i]!.offset).toBe(i * chunkSize);
			expect(full.chunks[i]!.nextOffset).toBe((i + 1) * chunkSize);
			expect(full.chunks[i]!.data.byteLength).toBe(chunkSize);
			expect(full.chunks[i]!.data[0]).toBe(0x41 + i);
		}
	});

	it("never materializes empty SQLite tables on read misses or post-expiry reads", async () => {
		const testEnv = env as unknown as ControllerEnv;
		const stub = testEnv.COMMAND.getByName(commandDoName("cluster-test", "cmd-never-written"));

		const assertAllReadsEmptyWithoutTables = async () => {
			expect(await stub.getProfile()).toBeNull();
			expect(await stub.getDiagnostic(1)).toBeNull();
			expect(await stub.listDiagnosticsAfter(0)).toEqual([]);
			expect(await stub.hasDiagnostics()).toBe(false);
			expect(await stub.listSamples()).toEqual([]);
			expect(await stub.getSample(1)).toBeNull();
			expect(await stub.getOutputLog()).toBeNull();
			expect(await stub.outputStatus()).toEqual({ eof: false, hasOutput: false });
			expect(await stub.readOutputChunks(0, 0)).toEqual({
				chunks: [],
				eof: false,
				hasOutput: false,
			});
			expect(await stub.getOutputLines(10, 4096)).toEqual({
				lines: [],
				lineTimestamps: [],
				cut: false,
				eof: false,
				hasOutput: false,
			});
			const schema = await stub.adminInspectSchema();
			expect(schema.tables).toEqual([]);
		};

		// 1. Fresh nonexistent CommandDO stays completely unmaterialized after every read RPC.
		await assertAllReadsEmptyWithoutTables();

		// 2. After writing data and expiring via alarm, subsequent reads still leave zero tables.
		await stub.appendOutputChunks({
			chunks: [
				{
					offset: 0,
					nextOffset: 5,
					receivedAt: Date.now(),
					data: new TextEncoder().encode("hi!\n\n"),
				},
			],
			eof: true,
		});
		expect((await stub.adminInspectSchema()).tables.length).toBeGreaterThan(0);
		await stub.expireNowForTest();
		await runDurableObjectAlarm(stub);
		await assertAllReadsEmptyWithoutTables();
	});

	it("memoizes getOutputLines with zero SQLite reads until new chunks or eof arrive", async () => {
		const testEnv = env as unknown as ControllerEnv;
		const stub = testEnv.COMMAND.getByName(commandDoName("cluster-test", "cmd-lines-memo"));
		const enc = (s: string) => new TextEncoder().encode(s);
		const b1 = enc("line-1\nline-2\n");
		await stub.appendOutputChunks({
			chunks: [{ offset: 0, nextOffset: b1.byteLength, receivedAt: 1000, data: b1 }],
			eof: false,
		});

		const first = await rowsReadBy(stub, (cmd) => cmd.getOutputLines(20, 4096));
		expect(first.rowsRead).toBeGreaterThan(0);
		expect(first.result).toEqual({
			lines: ["line-1", "line-2"],
			lineTimestamps: [1000, 1000],
			cut: false,
			eof: false,
			hasOutput: true,
		});

		// Repeated poll with identical params hits memo with 0 SQLite rows read.
		const cached = await rowsReadBy(stub, (cmd) => cmd.getOutputLines(20, 4096));
		expect(cached.rowsRead).toBe(0);
		expect(cached.result).toEqual(first.result);

		// Duplicate retried push changes nothing and keeps the memo hot.
		await stub.appendOutputChunks({
			chunks: [{ offset: 0, nextOffset: b1.byteLength, receivedAt: 1000, data: b1 }],
			eof: false,
		});
		const afterDup = await rowsReadBy(stub, (cmd) => cmd.getOutputLines(20, 4096));
		expect(afterDup.rowsRead).toBe(0);

		// Appending a new chunk invalidates the memo.
		const b2 = enc("line-3\n");
		await stub.appendOutputChunks({
			chunks: [
				{
					offset: b1.byteLength,
					nextOffset: b1.byteLength + b2.byteLength,
					receivedAt: 2000,
					data: b2,
				},
			],
			eof: false,
		});
		const afterAppend = await rowsReadBy(stub, (cmd) => cmd.getOutputLines(20, 4096));
		expect(afterAppend.rowsRead).toBeGreaterThan(0);
		expect(afterAppend.result.lines).toEqual(["line-1", "line-2", "line-3"]);
		expect(afterAppend.result.eof).toBe(false);

		// Flipping eof with empty chunks invalidates the memo.
		await stub.appendOutputChunks({ chunks: [], eof: true });
		const afterEof = await rowsReadBy(stub, (cmd) => cmd.getOutputLines(20, 4096));
		expect(afterEof.rowsRead).toBeGreaterThan(0);
		expect(afterEof.result.eof).toBe(true);

		// Subsequent poll on finished command is served from memo with 0 SQLite reads.
		const afterEofCached = await rowsReadBy(stub, (cmd) => cmd.getOutputLines(20, 4096));
		expect(afterEofCached.rowsRead).toBe(0);
		expect(afterEofCached.result.eof).toBe(true);
	});

	it("coalesces same-timestamp chunks, batches multi-row inserts, and compacts via forward cursor without scanning the 28 MiB tail", async () => {
		const testEnv = env as unknown as ControllerEnv;
		const stub = testEnv.COMMAND.getByName(commandDoName("cluster-test", "cmd-batch-compact"));
		const enc = (s: string) => new TextEncoder().encode(s);

		// 1. Coalescing + multi-row batching (>20 distinct-timestamp chunks plus same-ts runs).
		const chunks: Array<{
			offset: number;
			nextOffset: number;
			receivedAt: number;
			data: Uint8Array;
		}> = [];
		let off = 0;
		// 5 adjacent chunks sharing receivedAt=1000 -> coalesced into 1 SQLite row.
		for (let i = 0; i < 5; i++) {
			const data = enc(`same-${i}\n`);
			chunks.push({ offset: off, nextOffset: off + data.byteLength, receivedAt: 1000, data });
			off += data.byteLength;
		}
		// 25 chunks with distinct timestamps -> spans multiple 20-row multi-value INSERT batches.
		for (let i = 0; i < 25; i++) {
			const data = enc(`uniq-${i}\n`);
			chunks.push({
				offset: off,
				nextOffset: off + data.byteLength,
				receivedAt: 2000 + i,
				data,
			});
			off += data.byteLength;
		}
		const pushed = await stub.appendOutputChunks({ chunks, eof: false });
		expect(pushed.ackedOffset).toBe(off);
		const storedCount = await runInDurableObject(stub, (_instance: CommandDO, state) =>
			Number(state.storage.sql.exec("SELECT COUNT(*) AS n FROM command_output_chunks").one().n),
		);
		// 1 coalesced row + 25 distinct rows = 26 rows (not 30).
		expect(storedCount).toBe(26);
		const lines = await stub.getOutputLines(100, 1 << 20);
		expect(lines.lines).toHaveLength(30);
		expect(lines.lineTimestamps.slice(0, 5)).toEqual([1000, 1000, 1000, 1000, 1000]);
		expect(lines.lineTimestamps[5]).toBe(2000);
		expect(lines.lineTimestamps[29]).toBe(2024);

		// 2. Compaction forward cursor: push 33 MiB in 128 KiB chunks (264 chunks total)
		//    and verify the compacting push reads far fewer rows than the 28 MiB tail (~224 rows).
		const compactStub = testEnv.COMMAND.getByName(
			commandDoName("cluster-test", "cmd-forward-compact"),
		);
		const chunkSize = 128 << 10;
		const payload = new Uint8Array(chunkSize);
		payload.fill(65); // 'A'
		payload[chunkSize - 1] = 10; // '\n'
		let cursor = 0;
		// Push 32 MiB in 256 chunks (just at the cap, no compaction yet).
		for (let batch = 0; batch < 16; batch++) {
			const batchChunks = [];
			for (let k = 0; k < 16; k++) {
				batchChunks.push({
					offset: cursor,
					nextOffset: cursor + chunkSize,
					receivedAt: 10_000 + batch * 16 + k,
					data: payload,
				});
				cursor += chunkSize;
			}
			await compactStub.appendOutputChunks({ chunks: batchChunks, eof: false });
		}
		// One more 128 KiB chunk pushes total to 32 MiB + 128 KiB -> triggers compaction.
		// Forward cursor only scans head (16 chunks = 2 MiB) + dropped middle (~33 chunks = 4.125 MiB),
		// never scanning the remaining ~208 tail chunks (~26-28 MiB).
		const trigger = await rowsReadBy(compactStub, (cmd) =>
			cmd.appendOutputChunks({
				chunks: [
					{
						offset: cursor,
						nextOffset: cursor + chunkSize,
						receivedAt: 20_000,
						data: payload,
					},
				],
				eof: true,
			}),
		);
		expect(trigger.result.ackedOffset).toBe(cursor + chunkSize);
		expect(trigger.rowsRead).toBeLessThan(80);
		const after = await runInDurableObject(compactStub, (_instance: CommandDO, state) => ({
			cut: state.storage.sql
				.exec("SELECT value FROM command_meta WHERE key = 'output_cut'")
				.toArray()[0]?.value,
			metaBytes: Number(
				state.storage.sql.exec("SELECT value FROM command_meta WHERE key = 'output_bytes'").one()
					.value,
			),
			actualBytes: Number(
				state.storage.sql
					.exec("SELECT COALESCE(SUM(LENGTH(data)), 0) AS total FROM command_output_chunks")
					.one().total,
			),
		}));
		expect(after.cut).toBe("1");
		expect(after.metaBytes).toBe(after.actualBytes);
		// 2 MiB head + 28 MiB tail + the short "[hotbed: N bytes dropped...]" marker.
		expect(after.actualBytes).toBeLessThanOrEqual((30 << 20) + 128);
	});
});
