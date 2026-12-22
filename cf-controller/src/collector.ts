// The controller runs cladefs's bucket collector, which reclaims what the cells nodes deleted
// left in the bucket: on its cron trigger it sweeps (one queue message a cell), on its queue it
// collects, and /api/gc and the Admin Explorer call its API in-process, behind the controller's
// auth. It is a cladefs release's (vendor/cladefs-gc, scripts/update-cladefs-gc.sh), pinned by
// SHA-256, so that it moves with the cladefs the fleet runs: deployed apart, as a Worker of its
// own, it fell behind the bucket layout the nodes wrote and skipped every cell while reporting
// healthy (cladefs board 1109).

import {
	collectBatch,
	handle,
	sweep,
	type CellEntry,
	type CellMessage,
	type CellUsageResult,
	type CollectResult,
	type CollectorEnv,
	type LiveCellResult,
	type SweepResult,
} from "../vendor/cladefs-gc/collector.ts";
import type { ControllerEnv } from "./controller-do.ts";
import { probedBridge } from "../vendor/cladefs-gc/r2-bridge.ts";
import {
	cellUsage,
	initSync,
	listCells,
	liveCell,
	readShreddedTenants,
} from "../vendor/cladefs-gc/wasm/gc_wasm.js";
import wasmModule from "../vendor/cladefs-gc/wasm/gc_wasm_bg.wasm";

export type { CellMessage, CellUsageResult, CollectResult };

/**
 * Maximum number of cells measured inline when seeding an empty `gc_cell_usage`
 * cache on a cold `GET /api/gc/status` call. Keeps the cold path well under
 * Cloudflare Workers' subrequest and HTTP timeout limits on large buckets while
 * sweeps populate the full roster asynchronously via `GC_QUEUE`.
 */
export const DEFAULT_COLD_USAGE_SAMPLE = 64;

let wasmReady = false;
function ensureCollectorWasm(): void {
	if (!wasmReady) {
		initSync({ module: wasmModule });
		wasmReady = true;
	}
}

export interface CellAuditEntry {
	id: string;
	tenant: string;
	cell: string;
	live: boolean;
	originParent?: string;
	bytes: number | null;
	objects: number | null;
	measuredUnixMs: number | null;
}

export interface CellAuditPage {
	totalCells: number;
	offset: number;
	limit: number;
	nextOffset: number | null;
	cells: CellAuditEntry[];
}

/**
 * Inspects a bounded page of cells for a single tenant (default `"0"`), reading
 * each cell's head (`liveCell`: live status + `originParent`) and GC lease usage
 * (`cellUsage`: bytes/objects/measuredUnixMs). Bounded to stay safely below
 * Cloudflare Workers' per-request subrequest limit.
 */
export async function inspectCellsPage(
	env: ControllerEnv,
	opts: { tenant?: string; offset?: number; limit?: number } = {},
): Promise<CellAuditPage> {
	ensureCollectorWasm();
	const tenant = (opts.tenant ?? "0").trim().toLowerCase() || "0";
	const offset = Math.max(0, Math.floor(opts.offset ?? 0));
	const limit = Math.max(1, Math.min(350, Math.floor(opts.limit ?? 300)));
	const bridge = await probedBridge(env.GC_BUCKET);
	const allCells = (JSON.parse(await listCells(bridge)) as CellEntry[]).filter(
		(c) => c.tenant.toLowerCase() === tenant,
	);
	const slice = allCells.slice(offset, offset + limit);
	const results: CellAuditEntry[] = Array.from({ length: slice.length });
	let cursor = 0;
	const concurrency = Math.min(16, slice.length);
	await Promise.all(
		Array.from({ length: concurrency }, async () => {
			for (;;) {
				const i = cursor++;
				if (i >= slice.length) break;
				const entry = slice[i];
				const [liveRaw, usageRaw] = await Promise.all([
					liveCell(bridge, entry.id),
					cellUsage(bridge, entry.id),
				]);
				const live = JSON.parse(liveRaw) as LiveCellResult;
				const usage = JSON.parse(usageRaw) as CellUsageResult;
				results[i] = {
					id: entry.id,
					tenant: entry.tenant,
					cell: entry.cell,
					live: Boolean(live.live),
					originParent: live.originParent,
					bytes: usage.bytes,
					objects: usage.objects,
					measuredUnixMs: usage.measuredUnixMs,
				};
			}
		}),
	);
	const nextOffset = offset + slice.length < allCells.length ? offset + slice.length : null;
	return {
		totalCells: allCells.length,
		offset,
		limit,
		nextOffset,
		cells: results,
	};
}

/** What the collector's bindings are on the controller's env. */
export interface CollectorBindings {
	/** The bucket every node's cladefs daemon keeps its cells in (gc-schedule.ts). */
	GC_BUCKET: R2Bucket;
	/** The queue a sweep fans out on (gc-schedule.ts), which the controller consumes. */
	GC_QUEUE: Queue<CellMessage>;
}

function collectorEnv(env: ControllerEnv): CollectorEnv {
	return { BUCKET: env.GC_BUCKET, GC_QUEUE: env.GC_QUEUE };
}

function tenantOfCellId(cellId: string): string {
	const slash = cellId.indexOf("/");
	return slash > 0 ? cellId.slice(0, slash) : "0";
}

/**
 * Sweeps the bucket: one queue message per cell, which `collectCells` collects.
 * Captures the enqueued cell roster from `sendBatch` (zero extra R2 list calls)
 * and synchronizes `ControllerDO`'s cached `gc_cell_usage` roster best-effort.
 */
export async function sweepBucket(env: ControllerEnv): Promise<SweepResult> {
	const enqueued: Array<{ id: string; tenant: string }> = [];
	const teeQueue = {
		send: (msg: CellMessage, options?: QueueSendOptions) => env.GC_QUEUE.send(msg, options),
		async sendBatch(
			messages: Iterable<MessageSendRequest<CellMessage>>,
			options?: QueueSendBatchOptions,
		): Promise<void> {
			const list = Array.isArray(messages) ? messages : [...messages];
			for (const req of list) {
				const id = req.body.cell;
				enqueued.push({ id, tenant: tenantOfCellId(id) });
			}
			await env.GC_QUEUE.sendBatch(list, options);
		},
	} as unknown as Queue<CellMessage>;

	const result = await sweep({ BUCKET: env.GC_BUCKET, GC_QUEUE: teeQueue });
	try {
		await env.CONTROLLER.getByName("default").syncGcCellRoster(enqueued, result.sweepStartedMs);
	} catch (err) {
		console.warn("gc: failed to sync cell roster to ControllerDO after sweep:", err);
	}
	return result;
}

/**
 * Collects the cells of a batch of the queue's messages, then best-effort syncs
 * each acked cell's recorded lease usage (or removal) into `ControllerDO`.
 */
export async function collectCells(
	batch: MessageBatch<CellMessage>,
	env: ControllerEnv,
): Promise<void> {
	const ackedCells: string[] = [];
	const wrappedMessages = batch.messages.map((msg) => ({
		get id() {
			return msg.id;
		},
		get timestamp() {
			return msg.timestamp;
		},
		get attempts() {
			return msg.attempts;
		},
		get body() {
			return msg.body;
		},
		ack() {
			ackedCells.push(msg.body.cell);
			msg.ack();
		},
		retry(options?: QueueRetryOptions) {
			msg.retry(options);
		},
	})) as Message<CellMessage>[];
	const wrappedBatch: MessageBatch<CellMessage> = {
		get queue() {
			return batch.queue;
		},
		get messages() {
			return wrappedMessages;
		},
		get metadata() {
			return batch.metadata;
		},
		ackAll() {
			for (const m of batch.messages) ackedCells.push(m.body.cell);
			batch.ackAll();
		},
		retryAll(options?: QueueRetryOptions) {
			batch.retryAll(options);
		},
	};

	await collectBatch(wrappedBatch, collectorEnv(env));
	if (ackedCells.length === 0) return;

	try {
		ensureCollectorWasm();
		const bridge = await probedBridge(env.GC_BUCKET);
		const uniqueAcked = [...new Set(ackedCells)];
		const toUpsert: CellUsageResult[] = [];
		const toDelete: string[] = [];
		let cursor = 0;
		const concurrency = Math.min(16, uniqueAcked.length);
		await Promise.all(
			Array.from({ length: concurrency }, async () => {
				for (;;) {
					const i = cursor++;
					if (i >= uniqueAcked.length) break;
					const cellId = uniqueAcked[i];
					const usage = JSON.parse(await cellUsage(bridge, cellId)) as CellUsageResult;
					if (usage.measuredUnixMs !== null) {
						toUpsert.push(usage);
					} else {
						const live = JSON.parse(await liveCell(bridge, cellId)) as LiveCellResult;
						if (!live.live) {
							toDelete.push(cellId);
						}
					}
				}
			}),
		);
		const stub = env.CONTROLLER.getByName("default");
		if (toUpsert.length > 0) {
			await stub.upsertGcCellUsage(toUpsert);
		}
		if (toDelete.length > 0) {
			await stub.deleteGcCellUsageBatch(toDelete);
		}
	} catch (err) {
		console.warn("gc: failed to sync collected cell usage to ControllerDO:", err);
	}
}

/**
 * Verifies the embedded collector can read the R2 bucket in O(1) R2 operations
 * (probing conditional-write semantics once per isolate + reading one lease or
 * the events log) rather than scanning every cell in the bucket.
 */
export async function probeCollectorHealth(env: ControllerEnv, sampleCell?: string): Promise<void> {
	ensureCollectorWasm();
	const bridge = await probedBridge(env.GC_BUCKET);
	if (sampleCell) {
		await cellUsage(bridge, sampleCell);
	} else {
		await readShreddedTenants(bridge);
	}
}

/** Reads recorded lease usage for a single cell from R2. */
export async function readCellUsage(env: ControllerEnv, cellId: string): Promise<CellUsageResult> {
	ensureCollectorWasm();
	const bridge = await probedBridge(env.GC_BUCKET);
	return JSON.parse(await cellUsage(bridge, cellId)) as CellUsageResult;
}

export interface GcUsageAggregate {
	cells: number;
	measuredCells: number;
	totalObjects: number;
	totalBytes: number;
	usage: CellUsageResult[];
}

export function summarizeCellUsages(usage: CellUsageResult[]): GcUsageAggregate {
	let measuredCells = 0;
	let totalObjects = 0;
	let totalBytes = 0;
	for (const u of usage) {
		if (u.objects !== null && u.bytes !== null) {
			measuredCells++;
			totalObjects += u.objects;
			totalBytes += u.bytes;
		}
	}
	return {
		cells: usage.length,
		measuredCells,
		totalObjects,
		totalBytes,
		usage,
	};
}

/**
 * Cold-start seed for `GET /api/gc/status` when `ControllerDO`'s `gc_cell_usage`
 * cache is empty: lists the bucket's cells once, measures at most `maxMeasure`
 * cells inline (bounded so large buckets never time out), and seeds `ControllerDO`.
 */
export async function seedGcStatusFromBucket(
	env: ControllerEnv,
	maxMeasure = DEFAULT_COLD_USAGE_SAMPLE,
): Promise<GcUsageAggregate> {
	ensureCollectorWasm();
	const bridge = await probedBridge(env.GC_BUCKET);
	const cells = JSON.parse(await listCells(bridge)) as CellEntry[];
	if (cells.length === 0) {
		return summarizeCellUsages([]);
	}
	const limit = Math.max(0, Math.min(cells.length, Math.floor(maxMeasure)));
	const measured: CellUsageResult[] = Array.from({ length: limit });
	let cursor = 0;
	const concurrency = Math.min(16, limit);
	await Promise.all(
		Array.from({ length: concurrency }, async () => {
			for (;;) {
				const i = cursor++;
				if (i >= limit) break;
				measured[i] = JSON.parse(await cellUsage(bridge, cells[i].id)) as CellUsageResult;
			}
		}),
	);
	const usage: CellUsageResult[] = [...measured];
	for (let i = limit; i < cells.length; i++) {
		usage.push({
			tenant: cells[i].tenant,
			cell: cells[i].id,
			measuredUnixMs: null,
			objects: null,
			bytes: null,
			kinds: null,
		});
	}
	try {
		const stub = env.CONTROLLER.getByName("default");
		await stub.syncGcCellRoster(
			cells.map((c) => ({ id: c.id, tenant: c.tenant })),
			null,
		);
		const measuredRows = measured.filter((u) => u.measuredUnixMs !== null);
		if (measuredRows.length > 0) {
			await stub.upsertGcCellUsage(measuredRows);
		}
	} catch (err) {
		console.warn("gc: failed to persist cold-start usage seed to ControllerDO:", err);
	}
	return summarizeCellUsages(usage);
}

export type CachedGcStatusResult =
	| ({ ok: true; paused: boolean } & GcUsageAggregate)
	| { ok: false; paused: boolean; error: string };

/**
 * Serves bucket GC status from ControllerDO's cached `gc_cell_usage` table
 * (verifying R2 reachability in O(1) operations), or seeds a bounded sample on
 * cold start. Both `/api/gc/status` and `/api/admin-agent/gc?action=status`
 * use this so neither performs an unbounded live `/usage` R2 scan.
 */
export async function readCachedGcStatus(env: ControllerEnv): Promise<CachedGcStatusResult> {
	const stub = env.CONTROLLER.getByName("default");
	const snapshot = await stub.getGcStatusSnapshot();
	const hasCache = snapshot.cells > 0 || snapshot.lastSweepStartedMs !== null;
	try {
		if (hasCache) {
			// Verify the collector still reads the bucket in O(1) R2 operations
			// while serving per-cell usage from ControllerDO's SQLite cache.
			await probeCollectorHealth(env, snapshot.usage[0]?.cell);
			return {
				ok: true,
				paused: snapshot.paused,
				cells: snapshot.cells,
				measuredCells: snapshot.measuredCells,
				totalObjects: snapshot.totalObjects,
				totalBytes: snapshot.totalBytes,
				usage: snapshot.usage,
			};
		}
		const seeded = await seedGcStatusFromBucket(env);
		return {
			ok: true,
			paused: snapshot.paused,
			cells: seeded.cells,
			measuredCells: seeded.measuredCells,
			totalObjects: seeded.totalObjects,
			totalBytes: seeded.totalBytes,
			usage: seeded.usage,
		};
	} catch (err) {
		const error = err instanceof Error ? err.message : String(err);
		return { ok: false, paused: snapshot.paused, error };
	}
}

export interface CollectorReply {
	ok: boolean;
	status: number;
	body: unknown;
}

/**
 * Calls the collector's HTTP API (cladefs's workers/cladefs-gc README) in-process, for a caller
 * the controller already authorized.
 */
export async function callCollector(
	env: ControllerEnv,
	method: "GET" | "POST",
	path: string,
): Promise<CollectorReply> {
	const res = await handle(new Request(`https://collector${path}`, { method }), collectorEnv(env));
	const text = await res.text();
	let body: unknown;
	try {
		body = text ? JSON.parse(text) : {};
	} catch {
		body = { error: text || `HTTP ${res.status}` };
	}
	return { ok: res.ok, status: res.status, body };
}
