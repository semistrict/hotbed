import { SELF } from "cloudflare:test";
import {
	clone,
	create,
	equals,
	fromBinary,
	fromJson,
	toBinary,
	type JsonValue,
} from "@bufbuild/protobuf";
import { createClient, type Interceptor } from "@connectrpc/connect";
import { createFetchClient } from "@connectrpc/connect/protocol";
import { createTransport } from "@connectrpc/connect/protocol-connect";
import { describe, expect, it } from "vite-plus/test";
import outputFilterFixture from "../../testdata/conformance/output_filter.json";
import {
	CheckpointSchema,
	ClusterService,
	CommandChangeSchema,
	CommandSchema,
	CommandState,
	CreateWorkspaceRequestSchema,
	FinishedCommandSchema,
	HeartbeatRequestSchema,
	OutputFilterSchema,
	OutputQuerySchema,
	QueryOutputRequestSchema,
	ResourcesSchema,
	RunCommandRequestSchema,
	SessionService,
	WorkspaceSchema,
	WorkspaceService,
	WorkspaceState,
	type OutputFilter,
	type OutputQuery,
	type QueryOutputRequest,
	type RunCommandRequest,
} from "../src/gen/hotbed/v1/hotbed_pb.ts";
import {
	appliedFilter,
	outputFilterNote,
	queryStoredOutput,
	queryStoredOutputPages,
} from "../src/output-query.ts";
import type { TimedOutputChunk } from "../src/settle.ts";
import type { TunnelDownMessage, TunnelUpMessage } from "../src/tunnel.ts";

const OWNER_TOKEN = "test-owner-secret";
const JOIN_TOKEN = "test-join-secret";

function encodeBase64(bytes: Uint8Array): string {
	let bin = "";
	for (let i = 0; i < bytes.length; i++) bin += String.fromCharCode(bytes[i]);
	return btoa(bin);
}

function decodeBase64(b64: string): Uint8Array {
	const bin = atob(b64);
	const out = new Uint8Array(bin.length);
	for (let i = 0; i < bin.length; i++) out[i] = bin.charCodeAt(i);
	return out;
}

function makeTransport(token: string, extraHeaders?: Record<string, string>) {
	const auth: Interceptor = (next) => async (req) => {
		req.header.set("Authorization", `Bearer ${token}`);
		for (const [k, v] of Object.entries(extraHeaders ?? {})) req.header.set(k, v);
		return next(req);
	};
	return createTransport({
		httpClient: createFetchClient((input, init) => SELF.fetch(input, init)),
		baseUrl: "https://controller.test",
		useBinaryFormat: true,
		interceptors: [auth],
		sendCompression: null,
		acceptCompression: [],
		compressMinBytes: 0,
		readMaxBytes: 0xffffffff,
		writeMaxBytes: 0xffffffff,
	});
}

/**
 * A worker joined and connected, answering CreateWorkspace, RunCommand and
 * QueryOutput, and recording what reached it; `capabilities` is what its
 * next heartbeat advertises.
 */
async function fakeWorker(hostname: string, project: string, capabilities: string[]) {
	const nodeId = `node-${hostname}`;
	const join = createClient(
		ClusterService,
		makeTransport(JOIN_TOKEN, { "X-Hotbed-Node-Id": nodeId, "X-Hotbed-Host": hostname }),
	);
	const joined = await join.join({});
	const cluster = createClient(ClusterService, makeTransport(joined.workerToken));
	const worker = {
		nodeId,
		clusterId: joined.clusterId,
		cluster,
		capabilities,
		forgetQueryOutput: false,
		runs: [] as RunCommandRequest[],
		queries: [] as QueryOutputRequest[],
		heartbeat: () =>
			cluster.heartbeat(
				create(HeartbeatRequestSchema, {
					clusterId: joined.clusterId,
					resources: create(ResourcesSchema, {
						arch: "amd64",
						os: "linux",
						cpus: 8,
						memoryBytes: 16n << 30n,
						runtimes: ["vm"],
						capabilities: worker.capabilities,
					}),
				}),
			),
		ws: undefined as WebSocket | undefined,
	};
	await worker.heartbeat();
	const res = await SELF.fetch("https://controller.test/ws/worker", {
		headers: {
			Upgrade: "websocket",
			Authorization: `Bearer ${joined.workerToken}`,
			"X-Hotbed-Node-Id": nodeId,
			"X-Hotbed-Host": hostname,
		},
	});
	expect(res.status).toBe(101);
	const ws = res.webSocket!;
	ws.accept();
	worker.ws = ws;
	const reply = (id: number | string, body: Uint8Array) =>
		ws.send(JSON.stringify({ type: "rpc_msg", id, body: encodeBase64(body) } as TunnelUpMessage));
	ws.addEventListener("message", (ev) => {
		if (typeof ev.data !== "string" || ev.data === "ping" || ev.data === "pong") return;
		const msg = JSON.parse(ev.data) as TunnelDownMessage;
		if (msg.type !== "rpc_req") return;
		const body = decodeBase64(msg.body);
		switch (msg.procedure) {
			case "/hotbed.v1.WorkspaceService/CreateWorkspace": {
				const req = fromBinary(CreateWorkspaceRequestSchema, body);
				const w = create(WorkspaceSchema, {
					id: req.id,
					project,
					nodeId,
					sessionId: req.sessionId,
					runtime: "vm",
					state: WorkspaceState.IDLE,
					baseId: "baseimage-1",
				});
				reply(msg.id, toBinary(WorkspaceSchema, w));
				return;
			}
			case "/hotbed.v1.WorkspaceService/RunCommand": {
				const req = fromBinary(RunCommandRequestSchema, body);
				worker.runs.push(req);
				const cmd = create(CommandSchema, {
					id: req.id,
					workspaceId: req.workspaceId,
					nodeId,
					args: req.args,
					state: CommandState.QUEUED,
					filter: req.filter,
				});
				reply(msg.id, toBinary(CommandSchema, cmd));
				return;
			}
			case "/hotbed.v1.WorkspaceService/QueryOutput": {
				const req = fromBinary(QueryOutputRequestSchema, body);
				worker.queries.push(req);
				if (worker.forgetQueryOutput) {
					ws.send(
						JSON.stringify({
							type: "rpc_err",
							id: msg.id,
							code: "NOT_FOUND",
							message: "no log on worker",
						} satisfies TunnelUpMessage),
					);
					return;
				}
				reply(
					msg.id,
					toBinary(OutputQuerySchema, create(OutputQuerySchema, { commandId: req.id })),
				);
				return;
			}
		}
	});
	return worker;
}

describe("output filters on a worker built before them", () => {
	it("refuses a run's filter, exclude and repeated grep there, and forwards them once it advertises output-filter", async () => {
		const owner = makeTransport(OWNER_TOKEN, { "X-Hotbed-Host": "macbook" });
		const clusterClient = createClient(ClusterService, owner);
		const sessions = createClient(SessionService, owner);
		const workspaces = createClient(WorkspaceService, owner);
		const project = `filters-${Date.now()}`;
		await clusterClient.addProject({ name: project, repos: [] });
		const worker = await fakeWorker(`worker-filter-${Date.now()}`, project, ["http-proxy"]);
		try {
			const sess = await sessions.startSession({ project, agent: "sifter" });
			const ws = await workspaces.createWorkspace({
				sessionId: sess.id,
				placement: { runtime: "vm", arch: "amd64" },
			});

			// An old worker would ignore the filter and show all of the output.
			await expect(
				workspaces.runCommand({ workspaceId: ws.id, args: ["true"], filter: { grep: ["FAIL"] } }),
			).rejects.toThrow(/does not support output filters/);
			expect(worker.runs).toHaveLength(0);
			const plain = await workspaces.runCommand({ workspaceId: ws.id, args: ["true"] });
			expect(worker.runs).toHaveLength(1);

			// So would it a query's exclude, or all its greps but the last.
			await expect(workspaces.queryOutput({ id: plain.id, exclude: ["noise"] })).rejects.toThrow(
				/does not support --exclude or more than one --grep/,
			);
			await expect(workspaces.queryOutput({ id: plain.id, grep: ["a", "b"] })).rejects.toThrow(
				/does not support/,
			);
			expect(worker.queries).toHaveLength(0);
			// One grep, and unfiltered (it has no run filter to drop), it always took.
			await workspaces.queryOutput({ id: plain.id, grep: ["a"], unfiltered: true });
			expect(worker.queries).toHaveLength(1);

			// Upgraded, it takes them all, as given.
			worker.capabilities = ["http-proxy", "output-filter"];
			await worker.heartbeat();
			const filtered = await workspaces.runCommand({
				workspaceId: ws.id,
				args: ["true"],
				filter: { grep: ["FAIL", "panicked"], exclude: ["noise"], tail: 40 },
			});
			expect(worker.runs.at(-1)?.filter?.grep).toEqual(["FAIL", "panicked"]);
			expect(worker.runs.at(-1)?.filter?.tail).toBe(40);
			expect(filtered.filter?.exclude).toEqual(["noise"]);
			await workspaces.queryOutput({ id: filtered.id, grep: ["a", "b"], exclude: ["c"] });
			expect(worker.queries.at(-1)?.grep).toEqual(["a", "b"]);
			expect(worker.queries.at(-1)?.exclude).toEqual(["c"]);
		} finally {
			worker.ws?.close(1000, "test done");
		}
	});

	it("applies the run's own filter when serving stored output after the worker prunes its log", async () => {
		const owner = makeTransport(OWNER_TOKEN, { "X-Hotbed-Host": "macbook" });
		const clusterClient = createClient(ClusterService, owner);
		const sessions = createClient(SessionService, owner);
		const workspaces = createClient(WorkspaceService, owner);
		const project = `stored-filters-${Date.now()}`;
		await clusterClient.addProject({ name: project, repos: [] });
		const worker = await fakeWorker(`worker-stored-filter-${Date.now()}`, project, [
			"http-proxy",
			"output-filter",
		]);
		try {
			const sess = await sessions.startSession({ project, agent: "sifter" });
			const ws = await workspaces.createWorkspace({
				sessionId: sess.id,
				placement: { runtime: "vm", arch: "amd64" },
			});
			const runFilter = create(OutputFilterSchema, { grep: ["FAIL"], tail: 1 });
			const cmd = await workspaces.runCommand({
				workspaceId: ws.id,
				args: ["sh", "-c", "test"],
				filter: runFilter,
			});

			const finishedCmd = create(CommandSchema, {
				id: cmd.id,
				workspaceId: ws.id,
				nodeId: worker.nodeId,
				sessionId: sess.id,
				args: ["sh", "-c", "test"],
				state: CommandState.FAILED,
				exitCode: 1,
				filter: runFilter,
			});
			const finished = create(FinishedCommandSchema, {
				id: cmd.id,
				nodeId: worker.nodeId,
				workspaceId: ws.id,
				sessionId: sess.id,
				state: CommandState.FAILED,
				exitCode: 1,
				endedAt: BigInt(Date.now()),
				filter: runFilter,
			});
			await worker.cluster.pushEvents({
				clusterId: worker.clusterId,
				epoch: "epoch-stored-filter",
				checkpoint: create(CheckpointSchema, { seq: 1n }),
				events: [
					{
						seq: 2n,
						at: BigInt(Date.now()),
						change: {
							case: "command",
							value: create(CommandChangeSchema, { command: finishedCmd, finished }),
						},
					},
				],
			});

			const logBytes = new TextEncoder().encode(outputFilterFixture.log);
			await worker.cluster.pushCommandOutput({
				commandId: cmd.id,
				chunks: [
					{
						offset: 0n,
						nextOffset: BigInt(logBytes.byteLength),
						receivedAt: BigInt(Date.now()),
						data: logBytes,
					},
				],
				eof: true,
			});

			// Worker pruned its local log so QueryOutput falls back to CommandDO's stored copy.
			worker.forgetQueryOutput = true;

			const byRun = await workspaces.queryOutput({ id: cmd.id });
			expect(byRun.lines.map((l) => `${l.match ? ":" : " "}${l.text}`)).toEqual([":FAIL y"]);
			expect(byRun.filter).toBeDefined();
			expect(equals(OutputFilterSchema, byRun.filter!, runFilter)).toBe(true);
			expect(byRun.runFilter).toBeDefined();
			expect(equals(OutputFilterSchema, byRun.runFilter!, runFilter)).toBe(true);
			expect(outputFilterNote(byRun.filter, byRun.runFilter)).toBe(
				"filter: --grep 'FAIL' --tail 1 (the run's; --unfiltered for all)",
			);

			const widened = await workspaces.queryOutput({ id: cmd.id, ignoreCase: true });
			expect(widened.lines.map((l) => `${l.match ? ":" : " "}${l.text}`)).toEqual([":FAIL y"]);
			expect(widened.filter?.ignoreCase).toBe(true);
			expect(widened.runFilter?.ignoreCase).toBe(false);
			expect(outputFilterNote(widened.filter, widened.runFilter)).toBe(
				"filter: --grep 'FAIL' -i --tail 1 (the run's: --grep 'FAIL' --tail 1)",
			);

			const unfiltered = await workspaces.queryOutput({ id: cmd.id, unfiltered: true });
			expect(unfiltered.lines).toHaveLength(5);
			expect(unfiltered.filter).toBeUndefined();
			expect(unfiltered.runFilter).toBeDefined();
			expect(equals(OutputFilterSchema, unfiltered.runFilter!, runFilter)).toBe(true);
			expect(outputFilterNote(unfiltered.filter, unfiltered.runFilter)).toBe(
				"unfiltered (the run's filter: --grep 'FAIL' --tail 1)",
			);

			const own = await workspaces.queryOutput({ id: cmd.id, grep: ["ok"] });
			expect(own.lines.map((l) => `${l.match ? ":" : " "}${l.text}`)).toEqual([":ok a", ":ok b"]);
			expect(own.filter?.grep).toEqual(["ok"]);
			expect(own.runFilter).toBeDefined();
			expect(equals(OutputFilterSchema, own.runFilter!, runFilter)).toBe(true);
			expect(outputFilterNote(own.filter, own.runFilter)).toBe(
				"filter: --grep 'ok' (the run's: --grep 'FAIL' --tail 1)",
			);
		} finally {
			worker.ws?.close(1000, "test done");
		}
	});
});

describe("output filter conformance, as internal/worker.appliedFilter", () => {
	interface OutputFilterCase {
		name: string;
		run: JsonValue | null;
		request: JsonValue;
		exempt?: boolean;
		wantFilter: JsonValue | null;
		wantRunFilter: JsonValue | null;
		wantLines: string[];
		wantNote: string;
		wantOmittedPrefix?: string;
	}

	const cases = outputFilterFixture.cases as OutputFilterCase[];
	const logBytes = new TextEncoder().encode(outputFilterFixture.log);
	const chunks: TimedOutputChunk[] = [
		{ offset: 0, nextOffset: logBytes.byteLength, receivedAt: 1_700_000_000_000, data: logBytes },
	];

	const parseFilter = (raw: JsonValue | null): OutputFilter | undefined =>
		raw === null ? undefined : fromJson(OutputFilterSchema, raw);

	const expectFilterEq = (got: OutputFilter | undefined, want: OutputFilter | undefined) => {
		if (want === undefined) {
			expect(got).toBeUndefined();
		} else {
			expect(got).toBeDefined();
			expect(equals(OutputFilterSchema, got!, want)).toBe(true);
		}
	};

	const formatLines = (q: OutputQuery): string[] =>
		q.lines.map((l) => `${l.match ? ":" : " "}${l.text}`);

	it("has the cases", () => {
		expect(cases.length).toBeGreaterThan(0);
	});

	it.each(cases)("$name", async (c) => {
		const run = parseFilter(c.run);
		const wantFilter = parseFilter(c.wantFilter);
		const wantRunFilter = parseFilter(c.wantRunFilter);
		const req = fromJson(QueryOutputRequestSchema, c.request ?? {});
		req.id = "c-conf";

		// 1. Direct appliedFilter rule (for exempt targets such as --kept, no run filter is passed).
		const effectiveRun = c.exempt ? undefined : run;
		const runBefore = effectiveRun ? clone(OutputFilterSchema, effectiveRun) : undefined;
		const gotApplied = appliedFilter(req, effectiveRun);
		expectFilterEq(gotApplied, wantFilter);
		expectFilterEq(effectiveRun, runBefore);
		expect(outputFilterNote(gotApplied, wantRunFilter)).toBe(c.wantNote);

		// 2. Full stored-output query (sync + paginated streaming).
		const finished = create(FinishedCommandSchema, {
			id: "c-conf",
			state: CommandState.SUCCEEDED,
			exitCode: 0,
			filter: run,
		});
		const opts = c.exempt ? { applyRunFilter: false } : undefined;
		const syncRes = queryStoredOutput(req, chunks, finished, opts);
		async function* onePage() {
			yield chunks;
		}
		const pagedRes = await queryStoredOutputPages(req, onePage(), finished, opts);

		for (const res of [syncRes, pagedRes]) {
			expect(formatLines(res)).toEqual(c.wantLines);
			expectFilterEq(res.filter, wantFilter);
			expectFilterEq(res.runFilter, wantRunFilter);
			expect(outputFilterNote(res.filter, res.runFilter)).toBe(c.wantNote);
			if (c.wantOmittedPrefix) {
				expect(res.omitted.startsWith(c.wantOmittedPrefix)).toBe(true);
			}
		}
	});
});

describe("what hotbed-keep kept of the commands inside a run", () => {
	it("is asked only of a worker that keeps it, and read here once that worker has pruned it", async () => {
		const owner = makeTransport(OWNER_TOKEN, { "X-Hotbed-Host": "macbook" });
		const clusterClient = createClient(ClusterService, owner);
		const sessions = createClient(SessionService, owner);
		const workspaces = createClient(WorkspaceService, owner);
		const project = `kept-${Date.now()}`;
		await clusterClient.addProject({ name: project, repos: [] });
		const worker = await fakeWorker(`worker-kept-${Date.now()}`, project, ["output-filter"]);
		try {
			const sess = await sessions.startSession({ project, agent: "keeper" });
			const ws = await workspaces.createWorkspace({
				sessionId: sess.id,
				placement: { runtime: "vm", arch: "amd64" },
			});
			const filter = { grep: ["lets nothing through"] };
			const run = await workspaces.runCommand({ workspaceId: ws.id, args: ["true"], filter });

			// An old worker would ignore it, and answer with the run's own output.
			await expect(workspaces.queryOutput({ id: run.id, kept: "2" })).rejects.toThrow(
				/does not support --kept/,
			);
			expect(worker.queries).toHaveLength(0);
			worker.capabilities = ["output-filter", "output-keep"];
			await worker.heartbeat();
			await workspaces.queryOutput({ id: run.id, kept: "2" });
			expect(worker.queries.at(-1)?.kept).toBe("2");

			// It ends, its worker pushes both logs, and in time prunes its own.
			const kept = {
				count: 2,
				failed: 1,
				bytes: 40n,
				commands: [{ number: 2, command: "./bench.sh", exitCode: 4 }],
			};
			const nowMs = BigInt(Date.now());
			const ended = {
				id: run.id,
				workspaceId: ws.id,
				nodeId: worker.nodeId,
				state: CommandState.FAILED,
				exitCode: 4,
				endedAt: nowMs,
				filter,
				kept,
			};
			await worker.cluster.pushEvents({
				clusterId: worker.clusterId,
				epoch: "epoch-kept",
				checkpoint: { seq: 1n, commands: [ended] },
				events: [
					{
						seq: 1n,
						at: nowMs,
						change: {
							case: "command",
							value: { what: "finished", command: ended, finished: ended },
						},
					},
				],
			});
			const push = (text: string, isKept: boolean) => {
				const data = new TextEncoder().encode(text);
				return worker.cluster.pushCommandOutput({
					commandId: run.id,
					kept: isKept,
					chunks: [{ offset: 0n, nextOffset: BigInt(data.length), receivedAt: nowMs, data }],
					eof: true,
				});
			};
			await push("round 1\n", false);
			await push(
				"1$ make\n1| cc\n1= exited 0\n2$ ./bench.sh\n2| round 1\n2| lost it\n2= exited 4\n",
				true,
			);
			worker.forgetQueryOutput = true;

			const own = await workspaces.queryOutput({ id: run.id });
			expect(own.lines).toEqual([]);
			expect(own.kept?.commands[0]?.command).toBe("./bench.sh");
			const bench = await workspaces.queryOutput({ id: run.id, kept: "2" });
			expect(bench.lines.map((l) => l.text)).toEqual(["round 1", "lost it"]);
			expect(bench.keptCommand?.exitCode).toBe(4);
			// The run's filter is of its own output alone.
			expect(bench.runFilter).toBeUndefined();
			const all = await workspaces.queryOutput({ id: run.id, kept: "all" });
			expect(all.lines).toHaveLength(7);
			expect(all.runFilter).toBeUndefined();
			await expect(workspaces.queryOutput({ id: run.id, kept: "3" })).rejects.toThrow(
				/kept the output of 2 commands: there is no number 3/,
			);
			const record = await workspaces.getCommand({ id: run.id });
			expect(record.kept?.failed).toBe(1);
		} finally {
			worker.ws?.close(1000, "test done");
		}
	});
});
