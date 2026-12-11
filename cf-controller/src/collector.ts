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
	type CollectorEnv,
	type LiveCellResult,
	type SweepResult,
} from "../vendor/cladefs-gc/collector.ts";
import type { ControllerEnv } from "./controller-do.ts";
import { probedBridge } from "../vendor/cladefs-gc/r2-bridge.ts";
import { cellUsage, initSync, listCells, liveCell } from "../vendor/cladefs-gc/wasm/gc_wasm.js";
import wasmModule from "../vendor/cladefs-gc/wasm/gc_wasm_bg.wasm";

export type { CellMessage };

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

/** Sweeps the bucket: one queue message a cell, which collectCells collects. */
export function sweepBucket(env: ControllerEnv): Promise<SweepResult> {
	return sweep(collectorEnv(env));
}

/** Collects the cells of a batch of the queue's messages. */
export function collectCells(batch: MessageBatch<CellMessage>, env: ControllerEnv): Promise<void> {
	return collectBatch(batch, collectorEnv(env));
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
