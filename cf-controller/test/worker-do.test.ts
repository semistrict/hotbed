import { env, runInDurableObject, SELF } from "cloudflare:test";
import { create } from "@bufbuild/protobuf";
import { createClient, type Interceptor } from "@connectrpc/connect";
import { createFetchClient } from "@connectrpc/connect/protocol";
import { createTransport } from "@connectrpc/connect/protocol-connect";
import { describe, expect, it, vi } from "vite-plus/test";
import {
	AdminScopeError,
	resolveScopedInspectableDo,
	type AdminOrgScope,
} from "../src/admin-cf-api.ts";
import type { ControllerEnv } from "../src/controller-do.ts";
import {
	ClusterService,
	DaemonLogEntrySchema,
	DaemonLogLevel,
	EventRefSchema,
	EventSchema,
	NodeUsageSchema,
	ResourcesSchema,
	WorkerEventSchema,
	WorkspaceService,
} from "../src/gen/hotbed/v1/hotbed_pb.ts";
import {
	appendSampleToHourBlocks,
	buildHourBlocks,
	dropHourBlocksBefore,
	nodeSeries,
	nodeSeriesFromBlocks,
} from "../src/series.ts";
import {
	KEEP_WORKER_INFO_LOGS_MS,
	workerDoName,
	type WorkerDO,
	type WorkerSample,
} from "../src/worker-do.ts";

/** Runs fn in the WorkerDO, counting the SQLite rows its statements read. */
function rowsReadBy<T>(
	stub: DurableObjectStub<WorkerDO>,
	fn: (instance: WorkerDO) => T | Promise<T>,
): Promise<{ rowsRead: number; result: T }> {
	return runInDurableObject(stub, async (instance: WorkerDO, state) => {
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

function sampleAt(t: number, i: number): WorkerSample {
	return {
		t,
		cpu: (i % 10) / 10,
		memory: 0.5,
		psi: 0,
		cpuPsi: 0,
		holding: i % 3 === 0,
		running: i % 4,
		queued: 0,
		parked: 0,
		oom: Math.floor(i / 500),
		r2Up: i * 1000,
		r2Down: i * 10,
		r2Puts: i,
		r2Gets: i,
		r2Fails: 0,
		r2WaitNs: 0,
		peerGiven: 0,
		peerServed: 0,
		peerGivenBytes: 0,
		peerServedBytes: 0,
	};
}

const OWNER_TOKEN = "test-owner-secret";
// Dedicated org so this suite never collides with ControllerDO("default") state
// mutated by other test files (e.g. test/bouncer.test.ts binding DEFAULT_ORG_ID)
// when Vitest reuses a worker across files.
const TEST_ORG_ID = "org_worker_do_test";
const TEST_CONTROLLER_DO = `org:${TEST_ORG_ID}`;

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

describe("WorkerDO per-org / per-worker SQLite storage", () => {
	it("streams worker slog (INFO/WARN/ERROR), samples, and feed events into WorkerDO without bloating ControllerDO", async () => {
		const testEnv = env as unknown as ControllerEnv;
		const owner = makeClients(OWNER_TOKEN, { "X-Hotbed-Org-Id": TEST_ORG_ID });

		// Mint an org-scoped join token so all calls route deterministically to
		// ControllerDO("org:org_worker_do_test").
		const joinTokenRes = await SELF.fetch("https://controller.test/admin/join-tokens", {
			method: "POST",
			headers: {
				Authorization: `Bearer ${OWNER_TOKEN}`,
				"X-Hotbed-Org-Id": TEST_ORG_ID,
				"Content-Type": "application/json",
			},
			body: JSON.stringify({ label: "worker-do-test" }),
		});
		expect(joinTokenRes.status).toBe(201);
		const { token: joinToken } = (await joinTokenRes.json()) as { token: string };
		expect(joinToken.startsWith(`hbj_${TEST_ORG_ID}.`)).toBe(true);

		// Join worker "ubu1" with a dedicated node identity.
		const joinClient = makeClients(joinToken, {
			"X-Hotbed-Node-ID": "node-ubu1",
			"X-Hotbed-Host": "ubu1",
		});
		const joined = await joinClient.cluster.join({});
		expect(joined.clusterId).toBeTruthy();
		expect(joined.workerToken.startsWith(`hbw_${TEST_ORG_ID}.`)).toBe(true);

		const worker = makeClients(joined.workerToken, {
			"X-Hotbed-Node-ID": "node-ubu1",
			"X-Hotbed-Host": "ubu1",
		});

		const nowMs = Date.now();

		// 1. Heartbeat records telemetry samples into WorkerDO, NOT ControllerDO.samples.
		await worker.cluster.heartbeat({
			clusterId: joined.clusterId,
			resources: create(ResourcesSchema, { arch: "amd64", cpus: 16, memoryBytes: 32n << 30n }),
			usage: create(NodeUsageSchema, { cpuBusy: 0.42, memoryUsedBytes: 16n << 30n }),
		});

		// 2. PushEvents records feed events (like auto-capture) into WorkerDO, NOT ControllerDO.events.
		await worker.cluster.pushEvents({
			clusterId: joined.clusterId,
			epoch: "e1",
			checkpoint: { seq: 1n, bases: [], workspaces: [], commands: [] },
			events: [
				create(EventSchema, {
					seq: 1n,
					at: BigInt(nowMs),
					feed: create(WorkerEventSchema, {
						at: BigInt(nowMs),
						kind: "base",
						text: "captured hotbed-vm-cap-ws1 ← ws1",
						ref: create(EventRefSchema, { type: "workspace", id: "ws1" }),
					}),
				}),
			],
		});

		// 3. PushDaemonLogs streams INFO, WARN, and ERROR into WorkerDO (idempotent by epoch+seq).
		const entries = [
			create(DaemonLogEntrySchema, {
				at: BigInt(nowMs - 2000),
				level: DaemonLogLevel.INFO,
				msg: "auto-captured workspace as project base",
				attrsJson: '{"workspace":"ws1","project":"hotbed"}',
				sourceLoc: "internal/worker/cladefs_backend.go:1024",
				seq: 1n,
			}),
			create(DaemonLogEntrySchema, {
				at: BigInt(nowMs - 1000),
				level: DaemonLogLevel.WARN,
				msg: "cladefsd cell still busy",
				attrsJson: '{"retryIn":"100ms"}',
				sourceLoc: "internal/worker/cladefs_backend.go:367",
				seq: 2n,
			}),
			create(DaemonLogEntrySchema, {
				at: BigInt(nowMs),
				level: DaemonLogLevel.ERROR,
				msg: "vm guest sync failed",
				attrsJson: '{"vm":"ws1"}',
				sourceLoc: "internal/vm/manager.go:726",
				seq: 3n,
			}),
		];
		const push1 = await worker.cluster.pushDaemonLogs({
			clusterId: joined.clusterId,
			epoch: "ep-1",
			entries,
		});
		expect(push1.ackedSeq).toBe(3n);

		// Retrying the same batch must not duplicate rows.
		const push2 = await worker.cluster.pushDaemonLogs({
			clusterId: joined.clusterId,
			epoch: "ep-1",
			entries,
		});
		expect(push2.ackedSeq).toBe(3n);

		// ControllerDO keeps no samples or events of its own: those live in WorkerDOs.
		const ctrlStub = testEnv.CONTROLLER.getByName(TEST_CONTROLLER_DO);
		const ctrlTables = await ctrlStub.adminQuerySql(
			"SELECT name FROM sqlite_master WHERE type = 'table' AND name IN ('samples', 'events')",
		);
		expect(ctrlTables.ok && ctrlTables.result.rows).toEqual([]);

		// Verify WorkerDO holds all 3 tables (worker_logs, worker_samples, worker_events).
		const wStub = testEnv.WORKER.getByName(workerDoName(joined.clusterId, "node-ubu1"));
		const wLogs = await wStub.adminQuerySql("SELECT COUNT(*) AS c FROM worker_logs");
		const wSamples = await wStub.adminQuerySql("SELECT COUNT(*) AS c FROM worker_samples");
		const wEvents = await wStub.adminQuerySql("SELECT COUNT(*) AS c FROM worker_events");
		expect(wLogs.ok && Number(wLogs.result.rows[0].c)).toBe(3);
		expect(wSamples.ok && Number(wSamples.result.rows[0].c)).toBe(1);
		expect(wEvents.ok && Number(wEvents.result.rows[0].c)).toBe(1);

		// 4. GetDaemonLogs works directly from WorkerDO even with NO open worker tunnel!
		// Default (UNSPECIFIED, includeInfo=false): returns WARN + ERROR only.
		const warnErr = await owner.workspaces.getDaemonLogs({ source: "ubu1" });
		expect(warnErr.entries.map((e) => e.level)).toEqual([
			DaemonLogLevel.ERROR,
			DaemonLogLevel.WARN,
		]);
		expect(warnErr.sources[0]?.reachable).toBe(true);
		expect(warnErr.sources[0]?.errors24h).toBe(1);
		expect(warnErr.sources[0]?.warns24h).toBe(1);

		// --level info returns INFO entries (e.g. auto-capture).
		const infoOnly = await owner.workspaces.getDaemonLogs({
			source: "ubu1",
			level: DaemonLogLevel.INFO,
			query: "auto-captured",
		});
		expect(infoOnly.entries).toHaveLength(1);
		expect(infoOnly.entries[0].msg).toBe("auto-captured workspace as project base");

		// --include-info returns INFO + WARN + ERROR combined.
		const allLevels = await owner.workspaces.getDaemonLogs({
			source: "ubu1",
			includeInfo: true,
		});
		expect(allLevels.entries).toHaveLength(3);

		// 5. listEvents and getSnapshot aggregate from WorkerDO transparently.
		const evRes = await owner.cluster.listEvents({ node: "ubu1", kinds: ["base"] });
		expect(evRes.events).toHaveLength(1);
		expect(evRes.events[0].text).toContain("hotbed-vm-cap-ws1");

		const snap = await owner.cluster.getSnapshot({});
		expect(snap.events.some((e) => e.text.includes("hotbed-vm-cap-ws1"))).toBe(true);
		expect(snap.series["node-ubu1"]?.samples.length).toBe(1);
		const ubuNode = snap.nodes.find((n) => n.id === "node-ubu1");
		expect(ubuNode?.daemonLogs?.errors24h).toBe(1);
		expect(ubuNode?.daemonLogs?.warns24h).toBe(1);

		// 6. WorkerDO prunes expired INFO logs (>48h) while retaining WARN/ERROR (<14d).
		await wStub.pruneNow(nowMs + KEEP_WORKER_INFO_LOGS_MS + 10_000);
		const afterPrune = await owner.workspaces.getDaemonLogs({
			source: "ubu1",
			includeInfo: true,
		});
		expect(afterPrune.entries.map((e) => e.level)).toEqual([
			DaemonLogLevel.ERROR,
			DaemonLogLevel.WARN,
		]);
	});

	it("serves the cockpit's charts of a day of samples from memory, as SQLite holds them", async () => {
		// The cockpit asks every second: reading a day of 5s samples (17k
		// rows) per worker each time is what this keeps from SQLite.
		const testEnv = env as unknown as ControllerEnv;
		const stub = testEnv.WORKER.getByName(workerDoName("cluster-cockpit", "node-cockpit"));
		const now = Date.now();
		const count = 500;
		await runInDurableObject(stub, async (w: WorkerDO) => {
			for (let i = 0; i < count; i++) {
				const t = now - (count - i) * 5000;
				await w.recordSample({
					nodeId: "node-cockpit",
					host: "h",
					sample: sampleAt(t, i),
					nowMs: t,
				});
			}
		});
		// Recorded again at the same time: it replaces the one there.
		const replaced = { ...sampleAt(now - 5000, count - 1), cpu: 0.99 };
		await stub.recordSample({ nodeId: "node-cockpit", host: "h", sample: replaced, nowMs: now });

		const fromSqlite = async () =>
			runInDurableObject(stub, (_instance: WorkerDO, state) =>
				state.storage.sql
					.exec("SELECT * FROM worker_samples WHERE t >= ? ORDER BY t", now - 24 * 3600_000)
					.toArray()
					.map((r): WorkerSample => ({
						t: Number(r.t),
						cpu: Number(r.cpu),
						memory: Number(r.memory),
						psi: Number(r.psi),
						cpuPsi: Number(r.cpu_psi),
						holding: Number(r.holding) !== 0,
						running: Number(r.running),
						queued: Number(r.queued),
						parked: Number(r.parked),
						oom: Number(r.oom),
						r2Up: Number(r.r2_up),
						r2Down: Number(r.r2_down),
						r2Puts: Number(r.r2_puts),
						r2Gets: Number(r.r2_gets),
						r2Fails: Number(r.r2_fails),
						r2WaitNs: Number(r.r2_wait_ns),
						peerGiven: Number(r.peer_given),
						peerServed: Number(r.peer_served),
						peerGivenBytes: Number(r.peer_given_bytes),
						peerServedBytes: Number(r.peer_served_bytes),
					})),
			);

		const first = await stub.cockpit({ nowMs: now, eventLimit: 50 });
		expect(first.series).toEqual(nodeSeries(await fromSqlite(), now));
		expect(first.series.live.at(-1)?.cpuBusy).toBe(0.99);

		// A new sample: the next answer has it, without reading the day again.
		await stub.recordSample({
			nodeId: "node-cockpit",
			host: "h",
			sample: sampleAt(now, count),
			nowMs: now,
		});
		const next = await rowsReadBy(stub, (w) => w.cockpit({ nowMs: now + 1, eventLimit: 50 }));
		expect(next.result.series).toEqual(nodeSeries(await fromSqlite(), now + 1));
		expect(next.rowsRead).toBeLessThan(20);

		// Asked again before anything changed: answered as it was, reading nothing.
		const again = await rowsReadBy(stub, (w) => w.cockpit({ nowMs: now + 2, eventLimit: 50 }));
		expect(again.result).toEqual(next.result);
		expect(again.rowsRead).toBe(0);
	});

	it("sums a worker's log for the cockpit reading only its warnings and errors", async () => {
		const testEnv = env as unknown as ControllerEnv;
		const stub = testEnv.WORKER.getByName(workerDoName("cluster-cockpit", "node-chatty"));
		const now = Date.now();
		const entry = (seq: number, level: DaemonLogLevel, at: number) => ({
			at,
			level,
			msg: `m${seq}`,
			attrsJson: "",
			sourceLoc: "",
			seq,
		});
		const entries = Array.from({ length: 3000 }, (_, i) =>
			entry(i + 1, DaemonLogLevel.INFO, now - 3000 + i),
		);
		entries.push(entry(3001, DaemonLogLevel.WARN, now - 10));
		entries.push(entry(3002, DaemonLogLevel.ERROR, now - 5));
		entries.push(entry(3003, DaemonLogLevel.ERROR, now - 48 * 3600_000));
		await stub.appendLogs({ nodeId: "node-chatty", host: "h", epoch: "e", entries, nowMs: now });

		const { rowsRead, result } = await rowsReadBy(stub, (w) =>
			w.cockpit({ nowMs: now, eventLimit: 10 }),
		);
		expect(result.logSummary).toMatchObject({
			hasStreamedLogs: true,
			errors24h: 1,
			warns24h: 1,
			lastAt: now - 5,
		});
		expect(rowsRead).toBeLessThan(20);
	});

	it("prunes logs under cap and looks up ackedSeq via partial index without scanning INFO rows", async () => {
		const testEnv = env as unknown as ControllerEnv;
		const stub = testEnv.WORKER.getByName(workerDoName("cluster-prune", "node-prune-reads"));
		const now = Date.now();
		const entry = (seq: number, level: DaemonLogLevel, at: number) => ({
			at,
			level,
			msg: `m${seq}`,
			attrsJson: "",
			sourceLoc: "",
			seq,
		});
		const initial = Array.from({ length: 2500 }, (_, i) =>
			entry(i + 1, DaemonLogLevel.INFO, now - 5000 + i),
		);
		initial.push(entry(2501, DaemonLogLevel.WARN, now - 10));
		initial.push(entry(2502, DaemonLogLevel.ERROR, now - 5));
		await stub.appendLogs({
			nodeId: "node-prune-reads",
			host: "h",
			epoch: "ep-a",
			entries: initial,
			nowMs: now,
		});

		// Under the cap, pruneNow must not scan the 2,500 INFO rows.
		const pruneRes = await rowsReadBy(stub, (w) => w.pruneNow(now));
		expect(pruneRes.rowsRead).toBeLessThan(25);

		// Empty-batch / seq=0 ackedSeq lookup must use the partial worker_logs_epoch_seq index.
		const ackRes = await rowsReadBy(stub, (w) =>
			w.appendLogs({
				nodeId: "node-prune-reads",
				host: "h",
				epoch: "ep-a",
				entries: [],
				nowMs: now,
			}),
		);
		expect(ackRes.result.ackedSeq).toBe(2502);
		expect(ackRes.rowsRead).toBeLessThan(20);

		// Capping non-INFO rows must not scan the 2,500 INFO rows.
		await stub.appendLogs({
			nodeId: "node-prune-reads",
			host: "h",
			epoch: "ep-a",
			entries: [
				entry(2503, DaemonLogLevel.WARN, now - 4),
				entry(2504, DaemonLogLevel.ERROR, now - 3),
				entry(2505, DaemonLogLevel.WARN, now - 2),
			],
			nowMs: now,
		});
		const capOther = await rowsReadBy(stub, (w) => w.pruneNow(now, { other: 2 }));
		expect(capOther.rowsRead).toBeLessThan(50);

		const remainingOther = await stub.queryLogs({
			level: DaemonLogLevel.UNSPECIFIED,
			includeInfo: false,
			query: "",
			fromMs: 0,
			toMs: 0,
			limit: 50,
			nowMs: now,
		});
		expect(remainingOther.entries.map((e) => e.seq)).toEqual([2505, 2504]);
	});

	it("enforces INFO and non-INFO row caps with timestamp tie-breaking and duplicate retries", async () => {
		const testEnv = env as unknown as ControllerEnv;
		const stub = testEnv.WORKER.getByName(workerDoName("cluster-prune", "node-prune-caps"));
		const now = Date.now();
		const entry = (seq: number, level: DaemonLogLevel, at: number) => ({
			at,
			level,
			msg: `m${seq}`,
			attrsJson: "",
			sourceLoc: "",
			seq,
		});

		// Include tied timestamps (at = now - 100) to verify id DESC tie-breaking.
		const batch = [
			entry(1, DaemonLogLevel.INFO, now - 200),
			entry(2, DaemonLogLevel.INFO, now - 100),
			entry(3, DaemonLogLevel.INFO, now - 100),
			entry(4, DaemonLogLevel.INFO, now - 100),
			entry(5, DaemonLogLevel.INFO, now - 50),
			entry(6, DaemonLogLevel.WARN, now - 300),
			entry(7, DaemonLogLevel.ERROR, now - 100),
			entry(8, DaemonLogLevel.WARN, now - 100),
			entry(9, DaemonLogLevel.ERROR, now - 10),
		];
		await stub.appendLogs({
			nodeId: "node-prune-caps",
			host: "h",
			epoch: "ep-1",
			entries: batch,
			nowMs: now,
		});
		// Duplicate retry inflates upper-bound counters without inserting new rows.
		await stub.appendLogs({
			nodeId: "node-prune-caps",
			host: "h",
			epoch: "ep-1",
			entries: batch,
			nowMs: now,
		});

		// Cap above actual count (5 INFO, 4 non-INFO) must keep every row and resync upper bounds.
		await stub.pruneNow(now, { info: 6, other: 5 });
		const allBefore = await stub.queryLogs({
			level: DaemonLogLevel.UNSPECIFIED,
			includeInfo: true,
			query: "",
			fromMs: 0,
			toMs: 0,
			limit: 50,
			nowMs: now,
		});
		expect(allBefore.entries).toHaveLength(9);

		// Cap to 3 INFO (keep seq 5, 4, 3) and 2 non-INFO (keep seq 9, 8).
		await stub.pruneNow(now, { info: 3, other: 2 });
		const infoAfter = await stub.queryLogs({
			level: DaemonLogLevel.INFO,
			includeInfo: true,
			query: "",
			fromMs: 0,
			toMs: 0,
			limit: 50,
			nowMs: now,
		});
		expect(infoAfter.entries.map((e) => e.seq)).toEqual([5, 4, 3]);

		const otherAfter = await stub.queryLogs({
			level: DaemonLogLevel.UNSPECIFIED,
			includeInfo: false,
			query: "",
			fromMs: 0,
			toMs: 0,
			limit: 50,
			nowMs: now,
		});
		expect(otherAfter.entries.map((e) => e.seq)).toEqual([9, 8]);
	});

	it("enforces strict per-organization scoping on Admin Agent WORKER DO access", async () => {
		const testEnv = env as unknown as ControllerEnv;
		const ctrlStub = testEnv.CONTROLLER.getByName(TEST_CONTROLLER_DO);
		const health = await ctrlStub.getHealth();
		const scope: AdminOrgScope = {
			controllerDoName: TEST_CONTROLLER_DO,
			orgId: TEST_ORG_ID,
		};

		// Same-org WorkerDO resolves cleanly.
		const ok = await resolveScopedInspectableDo(testEnv, scope, {
			binding: "WORKER",
			name: workerDoName(health.clusterId, "node-ubu1"),
		});
		expect(ok.label).toBe(`WORKER(worker:${health.clusterId}:node-ubu1)`);

		// Cross-org cluster prefix is rejected with 403 AdminScopeError.
		await expect(
			resolveScopedInspectableDo(testEnv, scope, {
				binding: "WORKER",
				name: workerDoName("other-org-cluster", "node-ubu1"),
			}),
		).rejects.toThrow(AdminScopeError);
	});

	it("keeps cockpit at zero SQLite reads across heartbeat samples and queries WARN/ERROR without scanning INFO", async () => {
		const testEnv = env as unknown as ControllerEnv;
		const stub = testEnv.WORKER.getByName(workerDoName("cluster-opt", "node-opt"));
		const now = Date.now();
		const entry = (seq: number, level: DaemonLogLevel, at: number) => ({
			at,
			level,
			msg: `m${seq}`,
			attrsJson: "",
			sourceLoc: "",
			seq,
		});

		// Seed 2,500 INFO logs, 0 WARN/ERROR logs, 20 events, and initial sample.
		const infoBatch = Array.from({ length: 2500 }, (_, i) =>
			entry(i + 1, DaemonLogLevel.INFO, now - 5000 + i),
		);
		await stub.appendLogs({
			nodeId: "node-opt",
			host: "h",
			epoch: "ep-1",
			entries: infoBatch,
			nowMs: now,
		});
		await stub.appendEvents({
			nodeId: "node-opt",
			host: "h",
			events: Array.from({ length: 20 }, (_, i) => ({
				at: now - 1000 + i,
				kind: "admit",
				text: `ev-${i}`,
				refType: "command",
				refId: `c-${i}`,
			})),
		});
		await stub.recordSample({
			nodeId: "node-opt",
			host: "h",
			sample: sampleAt(now - 5000, 1),
			nowMs: now,
		});

		// 1. Default queryLogs (WARN+ERROR only) on a worker with 2,500 INFO logs and 0 warnings
		//    must not scan INFO rows.
		const emptyWarnErr = await rowsReadBy(stub, (w) =>
			w.queryLogs({
				level: DaemonLogLevel.UNSPECIFIED,
				includeInfo: false,
				query: "",
				fromMs: now - 3600_000,
				toMs: 0,
				limit: 50,
				nowMs: now,
			}),
		);
		expect(emptyWarnErr.result.entries).toEqual([]);
		expect(emptyWarnErr.result.truncated).toBe(false);
		expect(emptyWarnErr.rowsRead).toBeLessThan(20);

		// 2. Warm cockpit() caches, then record a new heartbeat sample: cockpit() must read
		//    ZERO SQLite rows because events and logs did not change.
		const warm = await stub.cockpit({ nowMs: now, eventLimit: 20 });
		expect(warm.events).toHaveLength(20);
		await stub.recordSample({
			nodeId: "node-opt",
			host: "h",
			sample: sampleAt(now, 2),
			nowMs: now,
		});
		const afterBeat = await rowsReadBy(stub, (w) =>
			w.cockpit({ nowMs: now + 100, eventLimit: 20 }),
		);
		expect(afterBeat.rowsRead).toBe(0);
		expect(afterBeat.result.events).toHaveLength(20);

		// 3. Append mixed WARN/ERROR logs (with tied timestamps) and verify merged queryLogs
		//    ordering, truncation, and bounded rowsRead without scanning INFO rows.
		const mixed: ReturnType<typeof entry>[] = [];
		for (let i = 0; i < 40; i++) {
			// Share timestamp every pair to exercise id DESC tie-breaking across WARN & ERROR.
			const at = now + 1000 + Math.floor(i / 2) * 10;
			mixed.push(entry(2501 + i, i % 2 === 0 ? DaemonLogLevel.WARN : DaemonLogLevel.ERROR, at));
		}
		await stub.appendLogs({
			nodeId: "node-opt",
			host: "h",
			epoch: "ep-1",
			entries: mixed,
			nowMs: now + 2000,
		});
		const top5 = await rowsReadBy(stub, (w) =>
			w.queryLogs({
				level: DaemonLogLevel.UNSPECIFIED,
				includeInfo: false,
				query: "",
				fromMs: 0,
				toMs: 0,
				limit: 5,
				nowMs: now + 2000,
			}),
		);
		expect(top5.result.truncated).toBe(true);
		expect(top5.result.entries.map((e) => e.seq)).toEqual([2540, 2539, 2538, 2537, 2536]);
		expect(top5.rowsRead).toBeLessThan(100);

		// Appending logs must have invalidated cockpit's logSummary memo immediately.
		const afterLogs = await stub.cockpit({ nowMs: now + 2000, eventLimit: 20 });
		expect(afterLogs.logSummary.warns24h).toBe(20);
		expect(afterLogs.logSummary.errors24h).toBe(20);

		// 4. queryLogs() reuses the shared logSummaryMemo (same minute, no new logs)
		//    so repeated queries only read the matching log rows and skip summary counts.
		const repeatedWarnOnly = await rowsReadBy(stub, (w) =>
			w.queryLogs({
				level: DaemonLogLevel.ERROR,
				includeInfo: false,
				query: "",
				fromMs: 0,
				toMs: 0,
				limit: 2,
				nowMs: now + 2000,
			}),
		);
		expect(repeatedWarnOnly.result.entries).toHaveLength(2);
		expect(repeatedWarnOnly.result.summary.warns24h).toBe(20);
		expect(repeatedWarnOnly.result.summary.errors24h).toBe(20);
		// Only 3 index/table rows for LIMIT 2 + 1; zero rows for summary counts.
		expect(repeatedWarnOnly.rowsRead).toBeLessThanOrEqual(8);

		// Duplicate retry of already-stored logs must not bust cockpit/logSummary memos.
		await stub.appendLogs({
			nodeId: "node-opt",
			host: "h",
			epoch: "ep-1",
			entries: mixed,
			nowMs: now + 2000,
		});
		const afterDupRetry = await rowsReadBy(stub, (w) =>
			w.cockpit({ nowMs: now + 2000, eventLimit: 20 }),
		);
		expect(afterDupRetry.rowsRead).toBe(0);

		// First empty appendLogs on a fresh WorkerDO must flip cached hasStreamedLogs immediately.
		const freshStub = testEnv.WORKER.getByName(workerDoName("cluster-opt", "node-empty-stream"));
		const beforeStream = await freshStub.queryLogs({
			level: DaemonLogLevel.UNSPECIFIED,
			includeInfo: false,
			query: "",
			fromMs: 0,
			toMs: 0,
			limit: 10,
			nowMs: now,
		});
		expect(beforeStream.hasStreamedLogs).toBe(false);
		await freshStub.appendLogs({
			nodeId: "node-empty-stream",
			host: "h",
			epoch: "ep-1",
			entries: [],
			nowMs: now,
		});
		const afterEmptyStream = await freshStub.queryLogs({
			level: DaemonLogLevel.UNSPECIFIED,
			includeInfo: false,
			query: "",
			fromMs: 0,
			toMs: 0,
			limit: 10,
			nowMs: now,
		});
		expect(afterEmptyStream.hasStreamedLogs).toBe(true);
	});

	it("preserves seriesMemo and logSummaryMemo across pure-INFO appendLogs and compacts expired samples lazily", async () => {
		const testEnv = env as unknown as ControllerEnv;
		const stub = testEnv.WORKER.getByName(workerDoName("cluster-opt", "node-info-memo"));
		const now = Date.now();

		// Seed an initial INFO log and warm cockpit() (populates seriesMemo, eventsMemo, logSummaryMemo).
		await stub.appendLogs({
			nodeId: "node-info-memo",
			host: "h",
			epoch: "ep-1",
			entries: [
				{
					at: now - 2000,
					level: DaemonLogLevel.INFO,
					msg: "boot",
					attrsJson: "",
					sourceLoc: "",
					seq: 1,
				},
			],
			nowMs: now,
		});
		await stub.recordSample({
			nodeId: "node-info-memo",
			host: "h",
			sample: sampleAt(now - 5000, 1),
			nowMs: now - 5000,
		});
		const warm = await stub.cockpit({ nowMs: now, eventLimit: 10 });
		expect(warm.logSummary.lastAt).toBe(now - 2000);
		expect(warm.logSummary.warns24h).toBe(0);
		expect(warm.logSummary.errors24h).toBe(0);

		// A pure-INFO batch with no WARN/ERROR present advances lastAt in place and
		// leaves cockpit() at 0 SQLite rows read.
		await stub.appendLogs({
			nodeId: "node-info-memo",
			host: "h",
			epoch: "ep-1",
			entries: [
				{
					at: now - 500,
					level: DaemonLogLevel.INFO,
					msg: "tick",
					attrsJson: "",
					sourceLoc: "",
					seq: 2,
				},
			],
			nowMs: now,
		});
		const afterInfo = await rowsReadBy(stub, (w) => w.cockpit({ nowMs: now, eventLimit: 10 }));
		expect(afterInfo.rowsRead).toBe(0);
		expect(afterInfo.result.logSummary.lastAt).toBe(now - 500);
		expect(afterInfo.result.logSummary.warns24h).toBe(0);
		expect(afterInfo.result.series).toEqual(warm.series);

		// A WARN log busts logSummaryMemo and pins lastAt to the WARN timestamp.
		await stub.appendLogs({
			nodeId: "node-info-memo",
			host: "h",
			epoch: "ep-1",
			entries: [
				{
					at: now - 300,
					level: DaemonLogLevel.WARN,
					msg: "slow",
					attrsJson: "",
					sourceLoc: "",
					seq: 3,
				},
			],
			nowMs: now,
		});
		const afterWarn = await stub.cockpit({ nowMs: now, eventLimit: 10 });
		expect(afterWarn.logSummary.warns24h).toBe(1);
		expect(afterWarn.logSummary.lastAt).toBe(now - 300);

		// A subsequent pure-INFO batch keeps lastAt pinned to the WARN and reads 0 SQLite rows.
		await stub.appendLogs({
			nodeId: "node-info-memo",
			host: "h",
			epoch: "ep-1",
			entries: [
				{
					at: now - 100,
					level: DaemonLogLevel.INFO,
					msg: "ok",
					attrsJson: "",
					sourceLoc: "",
					seq: 4,
				},
			],
			nowMs: now,
		});
		const afterWarnInfo = await rowsReadBy(stub, (w) => w.cockpit({ nowMs: now, eventLimit: 10 }));
		expect(afterWarnInfo.rowsRead).toBe(0);
		expect(afterWarnInfo.result.logSummary.warns24h).toBe(1);
		expect(afterWarnInfo.result.logSummary.lastAt).toBe(now - 300);

		// Verify nodeSeries with non-zero startIdx matches slicing identically.
		const all = Array.from({ length: 40 }, (_, i) => sampleAt(now - (40 - i) * 60_000, i));
		expect(nodeSeries(all, now, 12)).toEqual(nodeSeries(all.slice(12), now));
	});

	it("matches nodeSeries bit-for-bit via incremental HourBlocks across restarts, quiet hours, and window slides", () => {
		const baseHour = Math.floor(1_800_000_000_000 / 3_600_000) * 3_600_000;
		const samples: WorkerSample[] = [];
		let r2Up = 0;
		let r2Down = 0;
		let r2Puts = 0;
		let r2Gets = 0;
		let oom = 2;
		// 26 hours of samples (3 per hour + denser last 20 minutes) with:
		// - daemon restarts resetting R2 and OOM counters mid-hour and across hours
		// - quiet hours with all-zero object-store counters
		for (let h = 0; h < 26; h++) {
			const quietHour = h === 4 || h === 5 || h === 17;
			const stepMs = h === 25 ? 60_000 : 1_200_000;
			const perHour = h === 25 ? 30 : 3;
			for (let k = 0; k < perHour; k++) {
				const t = baseHour + h * 3_600_000 + k * stepMs + 5_000;
				const idx = samples.length;
				if ((h === 7 && k === 1) || (h === 19 && k === 0)) {
					// Simulated daemon restart: counters drop back near zero.
					r2Up = 50;
					r2Down = 20;
					r2Puts = 1;
					r2Gets = 2;
					oom = 0;
				} else {
					r2Up += 1000 + idx * 7;
					r2Down += 500 + idx * 3;
					r2Puts += 2;
					r2Gets += 3;
					if (idx % 9 === 0) oom++;
				}
				samples.push({
					t,
					cpu: (idx % 10) / 10,
					memory: 0.25 + (idx % 5) * 0.1,
					psi: (idx % 3) * 0.05,
					cpuPsi: (idx % 4) * 0.02,
					holding: idx % 4 === 0,
					running: idx % 6,
					queued: idx % 3,
					parked: idx % 2,
					oom,
					r2Up: quietHour ? 0 : r2Up,
					r2Down: quietHour ? 0 : r2Down,
					r2Puts: quietHour ? 0 : r2Puts,
					r2Gets: quietHour ? 0 : r2Gets,
					r2Fails: quietHour ? 0 : idx % 5,
					r2WaitNs: quietHour ? 0 : idx * 100_000,
					peerGiven: quietHour ? 0 : idx,
					peerServed: quietHour ? 0 : idx * 2,
					peerGivenBytes: quietHour ? 0 : idx * 4096,
					peerServedBytes: quietHour ? 0 : idx * 8192,
				});
			}
		}

		// Build incrementally one sample at a time (matching WorkerDO.recordSample)
		// and compare against buildHourBlocks and full nodeSeries across many startIdx positions.
		const incremental = buildHourBlocks(samples.slice(0, 10), 0);
		for (let i = 10; i < samples.length; i++) {
			appendSampleToHourBlocks(incremental, samples[i]!, i);
		}
		expect(incremental).toEqual(buildHourBlocks(samples, 0));

		const nowMs = samples[samples.length - 1]!.t + 1_000;
		for (const startIdx of [
			0,
			1,
			3,
			5,
			11,
			18,
			22,
			50,
			samples.length - 15,
			samples.length - 1,
			samples.length,
		]) {
			const blocksCopy = incremental.slice();
			dropHourBlocksBefore(blocksCopy, startIdx);
			expect(nodeSeriesFromBlocks(samples, blocksCopy, nowMs, startIdx)).toEqual(
				nodeSeries(samples, nowMs, startIdx),
			);
		}
	});

	it("batches multi-row worker_logs and worker_events inserts cleanly across duplicates and levels", async () => {
		const testEnv = env as unknown as ControllerEnv;
		const stub = testEnv.WORKER.getByName(workerDoName("cluster-batch", "node-batch"));
		const now = Date.now();
		// 30 entries (>2 multi-row batches of 12) mixing INFO, WARN, ERROR.
		const firstBatch = Array.from({ length: 30 }, (_, i) => ({
			at: now - 5000 + i * 10,
			level:
				i % 10 === 0
					? DaemonLogLevel.ERROR
					: i % 5 === 0
						? DaemonLogLevel.WARN
						: DaemonLogLevel.INFO,
			msg: `msg-${i + 1}`,
			attrsJson: "",
			sourceLoc: "",
			seq: i + 1,
		}));
		const r1 = await stub.appendLogs({
			nodeId: "node-batch",
			host: "batch-host",
			epoch: "ep-batch",
			entries: firstBatch,
			nowMs: now,
		});
		expect(r1.ackedSeq).toBe(30);

		// Retry overlapping [20..35]: seq 20..30 must be ignored while 31..35 insert cleanly.
		const retryBatch = Array.from({ length: 16 }, (_, i) => ({
			at: now - 4000 + i * 10,
			level: i + 20 === 33 ? DaemonLogLevel.WARN : DaemonLogLevel.INFO,
			msg: `msg-${i + 20}`,
			attrsJson: "",
			sourceLoc: "",
			seq: i + 20,
		}));
		const r2 = await stub.appendLogs({
			nodeId: "node-batch",
			host: "batch-host",
			epoch: "ep-batch",
			entries: retryBatch,
			nowMs: now,
		});
		expect(r2.ackedSeq).toBe(35);

		const sum = (await stub.cockpit({ nowMs: now, eventLimit: 10 })).logSummary;
		// Errors: seq 1, 11, 21 (3). Warns: seq 6, 16, 26, 33 (4).
		expect(sum.errors24h).toBe(3);
		expect(sum.warns24h).toBe(4);

		// 40 events (>2 multi-row batches of 18) all persisted in order.
		await stub.appendEvents({
			nodeId: "node-batch",
			host: "batch-host",
			events: Array.from({ length: 40 }, (_, i) => ({
				at: now - 2000 + i,
				kind: "admit",
				text: `batch-ev-${i}`,
				refType: "command",
				refId: `cmd-${i}`,
			})),
		});
		const recent = await stub.recentEvents({ limit: 50 });
		expect(recent).toHaveLength(40);
		expect(recent[0]!.text).toBe("batch-ev-39");
		expect(recent[39]!.text).toBe("batch-ev-0");
	});

	it("cockpit queries admissionEvents via worker_events_kind_at so bursts of regular events never evict them and memoizes across samples", async () => {
		const testEnv = env as unknown as ControllerEnv;
		const stub = testEnv.WORKER.getByName(workerDoName("cluster-adm-ev", "node-adm-ev"));
		const now = Date.now();

		// 3 older admission events buried behind 600 newer regular "fork" events.
		await stub.appendEvents({
			nodeId: "node-adm-ev",
			host: "adm-host",
			events: [
				{ at: now - 10_000, kind: "hold", text: "held for memory", refType: "", refId: "" },
				{ at: now - 9_000, kind: "wait", text: "waiting for ram", refType: "command", refId: "c1" },
				{ at: now - 8_000, kind: "unhold", text: "resumed work", refType: "", refId: "" },
				...Array.from({ length: 600 }, (_, i) => ({
					at: now - 7_000 + i,
					kind: "fork",
					text: `fork-${i}`,
					refType: "workspace",
					refId: `ws-${i}`,
				})),
			],
		});

		// Verify indexed kind lookup touches only the 3 admission rows (not the 600 forks).
		const filtered = await rowsReadBy(stub, (inst) =>
			inst.recentEvents({ kinds: ["hold", "unhold", "wait"], limit: 50 }),
		);
		expect(filtered.result.map((e) => e.kind)).toEqual(["unhold", "wait", "hold"]);
		expect(filtered.rowsRead).toBeLessThanOrEqual(10);

		// Cockpit returns 80 general events AND preserves the 3 buried admission events.
		const c1 = await rowsReadBy(stub, (inst) =>
			inst.cockpit({
				nowMs: now,
				eventLimit: 80,
				admissionKinds: ["hold", "unhold", "wait"],
				admissionLimit: 500,
			}),
		);
		expect(c1.result.events).toHaveLength(80);
		expect(c1.result.events[0]!.text).toBe("fork-599");
		expect(c1.result.admissionEvents.map((e) => e.kind)).toEqual(["unhold", "wait", "hold"]);
		expect(c1.rowsRead).toBeLessThan(100);

		// A new heartbeat sample invalidates samplesVersion/cockpitMemo, but eventsMemo
		// and admissionEventsMemo must still be reused (0 SQLite event rows read).
		await stub.recordSample({
			nodeId: "node-adm-ev",
			host: "adm-host",
			sample: sampleAt(now + 5_000, 1),
			nowMs: now + 5_000,
		});
		const c2 = await rowsReadBy(stub, (inst) =>
			inst.cockpit({
				nowMs: now + 5_000,
				eventLimit: 80,
				admissionKinds: ["hold", "unhold", "wait"],
				admissionLimit: 500,
			}),
		);
		expect(c2.result.events).toHaveLength(80);
		expect(c2.result.admissionEvents.map((e) => e.kind)).toEqual(["unhold", "wait", "hold"]);
		expect(c2.rowsRead).toBe(0);
	});

	it("prunes worker_logs caps via worker_logs_level_at range seeks without scanning unrelated INFO rows", async () => {
		const testEnv = env as unknown as ControllerEnv;
		const stub = testEnv.WORKER.getByName(workerDoName("cluster-prune-plan", "node-prune-plan"));
		const now = Date.now();

		// Seed 600 INFO rows + 20 WARN/ERROR rows (including timestamp ties).
		await stub.appendLogs({
			nodeId: "node-prune-plan",
			host: "prune-host",
			epoch: "ep-prune",
			entries: [
				...Array.from({ length: 600 }, (_, i) => ({
					at: now - 10_000 + Math.floor(i / 2),
					level: DaemonLogLevel.INFO,
					msg: `info-${i}`,
					attrsJson: "",
					sourceLoc: "",
					seq: i + 1,
				})),
				...Array.from({ length: 20 }, (_, i) => ({
					at: now - 5_000 + Math.floor(i / 2),
					level: i % 2 === 0 ? DaemonLogLevel.WARN : DaemonLogLevel.ERROR,
					msg: `other-${i}`,
					attrsJson: "",
					sourceLoc: "",
					seq: 1000 + i,
				})),
			],
			nowMs: now,
		});

		// Pruning non-INFO cap down to 10 must NOT scan the 600 INFO rows.
		const otherPrune = await rowsReadBy(stub, (inst) => {
			inst.pruneNow(now, { info: 1000, other: 10 });
			return inst.queryLogs({
				level: DaemonLogLevel.UNSPECIFIED,
				includeInfo: false,
				query: "",
				fromMs: 0,
				toMs: 0,
				limit: 50,
				nowMs: now,
			});
		});
		expect(otherPrune.result.entries).toHaveLength(10);
		expect(otherPrune.result.entries[0]!.msg).toBe("other-19");
		expect(otherPrune.result.entries[9]!.msg).toBe("other-10");
		expect(otherPrune.rowsRead).toBeLessThan(200);

		// Verify EXPLAIN QUERY PLAN for INFO cap DELETE seeks on (level=? AND at<=?)
		// and confirm pruning INFO cap down to 590 keeps exact newest 590 rows.
		const infoCheck = await runInDurableObject(stub, (inst, state) => {
			const plan = state.storage.sql
				.exec<{ detail: string }>(
					`EXPLAIN QUERY PLAN DELETE FROM worker_logs INDEXED BY worker_logs_level_at
					 WHERE level = ? AND at <= ? AND (at < ? OR id <= ?)`,
					DaemonLogLevel.INFO,
					now - 9_900,
					now - 9_900,
					10,
				)
				.toArray()
				.map((r) => r.detail)
				.join(" | ");
			inst.pruneNow(now, { info: 590, other: 10 });
			const remainingInfo = Number(
				state.storage.sql
					.exec("SELECT COUNT(*) AS n FROM worker_logs WHERE level = ?", DaemonLogLevel.INFO)
					.one().n,
			);
			return { plan, remainingInfo };
		});
		expect(infoCheck.plan).toContain("USING INDEX worker_logs_level_at");
		expect(infoCheck.plan).toMatch(/at\s*<=|at\s*</);
		expect(infoCheck.remainingInfo).toBe(590);
	});
});
