import { env, runInDurableObject } from "cloudflare:test";
import { beforeEach, describe, expect, it } from "vitest";
import { seedGcStatusFromBucket, type CellMessage } from "../src/collector.ts";
import type { ControllerEnv } from "../src/controller-do.ts";
import { handleGcRoute } from "../src/gc.ts";
import worker from "../src/index.ts";

const OWNER_AUTH = { Authorization: "Bearer test-owner-secret" };
const controllerEnv = env as unknown as ControllerEnv;

// A segment of cell 0/1 of tenant 0, which has no head: a dead cell's, garbage to the collector.
// cladefs's keys name tenants and cells by 13-character base32 IDs.
const STRAY = "tenants/0000000000000/cells/0000000000001/e/0000000000001/seg/0000000000000";

async function gc(path: string, method: "GET" | "POST" = "GET", headers = OWNER_AUTH) {
	const req = new Request(`https://hotbed.test${path}`, { method, headers });
	const res = await handleGcRoute(req, new URL(req.url), controllerEnv);
	return { status: res!.status, body: (await res!.json()) as Record<string, unknown> };
}

// CladeFS bucket gate metadata matching the live hotbed-cladefs bucket (storage 13,
// required by cladefs-gc after cladefs#364 reset formats to storage 13 / layout 45).
const BUCKET_METADATA = JSON.stringify({ format: 1, storage: 13, storage_versions: [13] });

// The controller runs cladefs's bucket collector itself (src/collector.ts): /api/gc calls it
// in-process on the cells' bucket, its cron trigger sweeps, and its queue collects.
describe("the controller's bucket collector", () => {
	// The bucket's objects and cached GC table outlive a test: each starts clean.
	beforeEach(async () => {
		for (;;) {
			const listed = await controllerEnv.GC_BUCKET.list();
			if (listed.objects.length === 0) break;
			await controllerEnv.GC_BUCKET.delete(listed.objects.map((o) => o.key));
		}
		await controllerEnv.GC_BUCKET.put("metadata.json", BUCKET_METADATA);
		const stub = controllerEnv.CONTROLLER.getByName("default");
		await runInDurableObject(stub, (_instance, state) => {
			state.storage.sql.exec(`DELETE FROM gc_cell_usage`);
			state.storage.sql.exec(`DELETE FROM kv_meta WHERE key = 'gc:last_sweep_started_ms'`);
		});
	});

	it("refuses unauthenticated requests", async () => {
		expect((await gc("/api/gc/status", "GET", {} as typeof OWNER_AUTH)).status).toBe(401);
	});

	it("refuses a malformed cell ID, touching nothing", async () => {
		await controllerEnv.GC_BUCKET.put(STRAY, new Uint8Array([1, 2, 3, 4]));
		expect(await gc("/api/gc/cell/0/bad!id", "POST")).toEqual({
			status: 400,
			body: { message: "invalid cell id" },
		});
		expect(await controllerEnv.GC_BUCKET.head(STRAY)).not.toBeNull();
	});

	it("reports the bucket it reads, healthy", async () => {
		expect(await gc("/api/gc/status")).toEqual({
			status: 200,
			body: {
				bucket: "hotbed-cladefs",
				queue: "hotbed-gc-cells",
				schedule: "0 4 * * *",
				paused: false,
				healthy: true,
				cells: 0,
				measuredCells: 0,
				totalObjects: 0,
				totalBytes: 0,
				usage: [],
			},
		});
	});

	it("serves /api/gc/status from ControllerDO cache in O(1) R2 calls without listing the bucket", async () => {
		const stub = controllerEnv.CONTROLLER.getByName("default");
		await stub.syncGcCellRoster(
			[
				{ id: "0/1", tenant: "0" },
				{ id: "0/2", tenant: "0" },
				{ id: "0/3", tenant: "0" },
			],
			1_797_600_000_000,
		);
		await stub.upsertGcCellUsage([
			{
				tenant: "0",
				cell: "0/1",
				measuredUnixMs: 1_797_600_010_000,
				objects: 12,
				bytes: 4096,
				kinds: { segment: { objects: 10, bytes: 4000 }, head: { objects: 2, bytes: 96 } },
			},
			{
				tenant: "0",
				cell: "0/2",
				measuredUnixMs: 1_797_600_020_000,
				objects: 5,
				bytes: 1024,
				kinds: { segment: { objects: 5, bytes: 1024 } },
			},
		]);

		let listCalls = 0;
		const guardedBucket = new Proxy(controllerEnv.GC_BUCKET, {
			get(target, prop, receiver) {
				if (prop === "list") {
					return () => {
						listCalls++;
						throw new Error("unexpected R2 list on warm /api/gc/status");
					};
				}
				const value = Reflect.get(target, prop, receiver);
				return typeof value === "function" ? value.bind(target) : value;
			},
		});
		const guardedEnv: ControllerEnv = { ...controllerEnv, GC_BUCKET: guardedBucket };
		const req = new Request("https://hotbed.test/api/gc/status", { headers: OWNER_AUTH });
		const res = await handleGcRoute(req, new URL(req.url), guardedEnv);
		expect(res!.status).toBe(200);
		expect(listCalls).toBe(0);
		expect(await res!.json()).toEqual({
			bucket: "hotbed-cladefs",
			queue: "hotbed-gc-cells",
			schedule: "0 4 * * *",
			paused: false,
			healthy: true,
			cells: 3,
			measuredCells: 2,
			totalObjects: 17,
			totalBytes: 5120,
			usage: [
				{
					tenant: "0",
					cell: "0/1",
					measuredUnixMs: 1_797_600_010_000,
					objects: 12,
					bytes: 4096,
					kinds: { segment: { objects: 10, bytes: 4000 }, head: { objects: 2, bytes: 96 } },
				},
				{
					tenant: "0",
					cell: "0/2",
					measuredUnixMs: 1_797_600_020_000,
					objects: 5,
					bytes: 1024,
					kinds: { segment: { objects: 5, bytes: 1024 } },
				},
				{
					tenant: "0",
					cell: "0/3",
					measuredUnixMs: null,
					objects: null,
					bytes: null,
					kinds: null,
				},
			],
		});
	});

	it("bounds cold-start bucket seeding to maxMeasure cells and caches the full roster", async () => {
		for (const c of ["0000000000001", "0000000000002", "0000000000003", "0000000000004"]) {
			await controllerEnv.GC_BUCKET.put(
				`tenants/0000000000000/cells/${c}/e/0000000000001/seg/0000000000000`,
				new Uint8Array([1, 2]),
			);
		}
		const seeded = await seedGcStatusFromBucket(controllerEnv, 2);
		expect(seeded.cells).toBe(4);
		expect(seeded.usage.map((u) => u.cell)).toEqual(["0/1", "0/2", "0/3", "0/4"]);

		const snap = await controllerEnv.CONTROLLER.getByName("default").getGcStatusSnapshot();
		expect(snap.cells).toBe(4);
	});

	it("dry-runs and collects a dead cell's stray segment", async () => {
		await controllerEnv.GC_BUCKET.put(STRAY, new Uint8Array([1, 2, 3, 4]));

		const dry = await gc("/api/gc/dry-run/0/1");
		expect(dry.status).toBe(200);
		expect(dry.body).toMatchObject({
			cell: "0/1",
			doomed: [{ key: STRAY, size: 4 }],
			fenced: false,
		});
		expect(await controllerEnv.GC_BUCKET.head(STRAY)).not.toBeNull();

		const collected = await gc("/api/gc/cell/0/1", "POST");
		expect(collected.status).toBe(200);
		expect(collected.body).toMatchObject({ cell: "0/1", deleted: 1, deletedBytes: 4 });
		expect(await controllerEnv.GC_BUCKET.head(STRAY)).toBeNull();
	});

	it("sweeps on its cron trigger, a queue message a cell, and collects each on its queue", async () => {
		await controllerEnv.GC_BUCKET.put(STRAY, new Uint8Array([1, 2, 3, 4]));
		// The sweep's queue, held here: the test hands its messages to the queue handler itself.
		const queued: CellMessage[] = [];
		const sweepEnv: ControllerEnv = {
			...controllerEnv,
			GC_QUEUE: {
				async sendBatch(messages: Iterable<MessageSendRequest<CellMessage>>) {
					for (const m of messages) queued.push(m.body);
				},
			} as unknown as Queue<CellMessage>,
		};
		await worker.scheduled({} as ScheduledController, sweepEnv);
		expect(queued).toEqual([
			{ cell: "0/1", sweepStartedMs: expect.any(Number), leaseMs: 600_000, shredded: [] },
		]);
		const afterSweep = await controllerEnv.CONTROLLER.getByName("default").getGcStatusSnapshot();
		expect(afterSweep.cells).toBe(1);
		expect(afterSweep.lastSweepStartedMs).toBeTypeOf("number");

		const answers: string[] = [];
		const messages = queued.map((body, i): Message<CellMessage> => ({
			id: `m${i}`,
			timestamp: new Date(),
			attempts: 1,
			body,
			ack: () => answers.push(`ack ${body.cell}`),
			retry: () => answers.push(`retry ${body.cell}`),
		}));
		await worker.queue(
			{
				queue: "hotbed-gc-cells",
				messages,
				ackAll() {},
				retryAll() {},
			} as unknown as MessageBatch<CellMessage>,
			controllerEnv,
		);
		expect(answers).toEqual(["ack 0/1"]);
		expect(await controllerEnv.GC_BUCKET.head(STRAY)).toBeNull();
		const afterCollect = await controllerEnv.CONTROLLER.getByName("default").getGcStatusSnapshot();
		expect(afterCollect.cells).toBe(0);
	});

	it("skips the scheduled bucket GC sweep when gc_sweep_paused is set", async () => {
		await controllerEnv.GC_BUCKET.put(STRAY, new Uint8Array([1, 2, 3, 4]));
		const queued: CellMessage[] = [];
		const sweepEnv: ControllerEnv = {
			...controllerEnv,
			GC_QUEUE: {
				async sendBatch(messages: Iterable<MessageSendRequest<CellMessage>>) {
					for (const m of messages) queued.push(m.body);
				},
			} as unknown as Queue<CellMessage>,
		};

		const setPaused = async (paused: boolean) => {
			const res = await worker.fetch(
				new Request("https://hotbed.test/hotbed.v1.ClusterService/SetWorkerConfig", {
					method: "POST",
					headers: { ...OWNER_AUTH, "Content-Type": "application/json" },
					body: JSON.stringify({ config: { controller: { gcSweepPaused: paused } } }),
				}),
				controllerEnv,
			);
			expect(res.status).toBe(200);
		};

		await setPaused(true);
		try {
			expect((await gc("/api/gc/status")).body).toMatchObject({ paused: true });
			await worker.scheduled({} as ScheduledController, sweepEnv);
			expect(queued).toEqual([]);
			expect(await controllerEnv.GC_BUCKET.head(STRAY)).not.toBeNull();

			await setPaused(false);
			expect((await gc("/api/gc/status")).body).toMatchObject({ paused: false });
			await worker.scheduled({} as ScheduledController, sweepEnv);
			expect(queued).toEqual([
				{ cell: "0/1", sweepStartedMs: expect.any(Number), leaseMs: 600_000, shredded: [] },
			]);
		} finally {
			await setPaused(false);
		}
	});

	it("returns paginated orphan audit data and enqueues orphan retires", async () => {
		// Seed a node_state workspace whose proto3 JSON omits default uint64 tenant=0.
		const stub = controllerEnv.CONTROLLER.getByName("default");
		await runInDurableObject(stub, (_instance, state) => {
			state.storage.sql.exec(
				`INSERT OR REPLACE INTO node_state (node_id, kind, id, doc) VALUES (?, ?, ?, ?)`,
				"node-1",
				"workspace",
				"ws-live-1",
				JSON.stringify({ id: "ws-live-1", cladefsCell: { cell: "42", version: "1" } }),
			);
		});

		const res = await gc("/api/gc/orphans?offset=0&limit=50");
		expect(res.status).toBe(200);
		expect(res.body).toMatchObject({
			totalCells: 0,
			offset: 0,
			limit: 50,
			nextOffset: null,
			cells: [],
			liveRoots: expect.arrayContaining(["0/1a"]),
		});

		const retire = await worker.fetch(
			new Request("https://hotbed.test/api/gc/orphans/retire", {
				method: "POST",
				headers: {
					...OWNER_AUTH,
					"Content-Type": "application/json",
				},
				body: JSON.stringify({ cells: ["0/1", "0/1a", "bad-id"] }),
			}),
			controllerEnv,
		);
		expect(retire.status).toBe(200);
		expect(await retire.json()).toEqual({
			queued: 1,
			skippedLive: 1,
			invalid: 1,
			pendingTotal: 1,
		});
	});

	it("batches large gc_cell_usage roster sync, usage upserts, and deletions across SQLite bind-parameter chunks", async () => {
		const stub = controllerEnv.CONTROLLER.getByName("default");
		const initialRoster = Array.from({ length: 105 }, (_, i) => ({
			id: `0/${(i + 1).toString(32)}`,
			tenant: "0",
		}));
		await stub.syncGcCellRoster(initialRoster, 1_797_700_000_000);
		let snap = await stub.getGcStatusSnapshot();
		expect(snap.cells).toBe(105);
		expect(snap.measuredCells).toBe(0);

		// Batch-upsert 35 cells (> 14-row batch size) and verify existing measurements survive a roster sync.
		const measured = initialRoster.slice(0, 35).map((c, i) => ({
			tenant: "0",
			cell: c.id,
			measuredUnixMs: 1_797_700_010_000 + i,
			objects: i + 1,
			bytes: (i + 1) * 100,
			kinds: null,
		}));
		await stub.upsertGcCellUsage(measured);
		snap = await stub.getGcStatusSnapshot();
		expect(snap.measuredCells).toBe(35);
		expect(snap.totalObjects).toBe((35 * 36) / 2);

		// Re-sync keeping first 20 + adding 5 new cells -> prunes 85 stale rows (> 80 idChunks size).
		const nextRoster = [
			...initialRoster.slice(0, 20),
			...Array.from({ length: 5 }, (_, i) => ({
				id: `0/${(200 + i).toString(32)}`,
				tenant: "0",
			})),
		];
		await stub.syncGcCellRoster(nextRoster, 1_797_700_020_000);
		snap = await stub.getGcStatusSnapshot();
		expect(snap.cells).toBe(25);
		expect(snap.measuredCells).toBe(20);
		expect(snap.totalObjects).toBe((20 * 21) / 2);

		// Batch-delete 10 measured cells in a single RPC.
		await stub.deleteGcCellUsageBatch(initialRoster.slice(0, 10).map((c) => c.id));
		snap = await stub.getGcStatusSnapshot();
		expect(snap.cells).toBe(15);
		expect(snap.measuredCells).toBe(10);
	});
});
