import { isOrgAdminCaller } from "./auth.ts";
import {
	callCollector,
	inspectCellsPage,
	probeCollectorHealth,
	readCellUsage,
	seedGcStatusFromBucket,
	sweepBucket,
	type CollectResult,
} from "./collector.ts";
import type { ControllerEnv } from "./controller-do.ts";
import { GC_BUCKET_NAME, GC_QUEUE_NAME, GC_SCHEDULE } from "./gc-schedule.ts";
import { edgeCaller, resolveEdgeRouting, withSetCookie } from "./auth-routes.ts";

const BASE32_SEGMENT_RE = /^[0-9a-hjkmnp-tv-z]+$/i;

function isValidCellSegments(tenant: string, cell: string): boolean {
	return (
		tenant.length > 0 &&
		tenant.length <= 16 &&
		cell.length > 0 &&
		cell.length <= 16 &&
		BASE32_SEGMENT_RE.test(tenant) &&
		BASE32_SEGMENT_RE.test(cell)
	);
}

async function authorizeGcRequest(
	request: Request,
	url: URL,
	env: ControllerEnv,
): Promise<{ ok: true; setCookie?: string[] } | { ok: false; response: Response }> {
	let setCookie: string[] | undefined;
	try {
		const routing = await resolveEdgeRouting(request, url, env, {
			allowTopLevelNavigate: false,
		});
		setCookie = routing.setCookie;
		if (routing.needsOrgSelection) {
			return {
				ok: false,
				response: withSetCookie(
					Response.json({ message: "organization selection required" }, { status: 403 }),
					setCookie,
				),
			};
		}

		// Every signed-in user has role "owner"; cluster GC (sweeping, deleting
		// cells) is for organization admins and the global OWNER_TOKEN alone.
		const caller = await edgeCaller(request, env, routing, { allowTopLevelNavigate: false });
		if (!isOrgAdminCaller(caller)) {
			return {
				ok: false,
				response: withSetCookie(
					Response.json(
						{ message: "cluster GC is restricted to organization admins" },
						{ status: 403 },
					),
					setCookie,
				),
			};
		}

		// Cluster-wide R2 garbage collection belongs to the default/owner org alone.
		if (routing.doName !== "default" && !routing.globalAdmin) {
			return {
				ok: false,
				response: withSetCookie(
					Response.json(
						{ message: "cluster GC is restricted to the default organization" },
						{ status: 403 },
					),
					setCookie,
				),
			};
		}
		return { ok: true, setCookie };
	} catch (err) {
		const message = err instanceof Error ? err.message : "authentication required";
		return {
			ok: false,
			response: withSetCookie(Response.json({ message }, { status: 401 }), setCookie),
		};
	}
}

/**
 * Serves authenticated Cockpit GC requests (`/api/gc/*`) from the collector the controller embeds
 * (collector.ts), using `ControllerDO`'s cached `gc_cell_usage` snapshot for `/api/gc/status`.
 */
export async function handleGcRoute(
	request: Request,
	url: URL,
	env: ControllerEnv,
): Promise<Response | null> {
	if (!url.pathname.startsWith("/api/gc/")) {
		return null;
	}

	const auth = await authorizeGcRequest(request, url, env);
	if (!auth.ok) {
		return auth.response;
	}

	const reply = (body: unknown, status = 200) =>
		withSetCookie(Response.json(body, { status }), auth.setCookie);
	const sub = url.pathname.slice("/api/gc".length);

	if (request.method === "GET" && sub === "/status") {
		const where = { bucket: GC_BUCKET_NAME, queue: GC_QUEUE_NAME, schedule: GC_SCHEDULE };
		const stub = env.CONTROLLER.getByName("default");
		const snapshot = await stub.getGcStatusSnapshot();
		const hasCache = snapshot.cells > 0 || snapshot.lastSweepStartedMs !== null;
		try {
			if (hasCache) {
				// Verify the collector still reads the bucket in O(1) R2 operations
				// while serving per-cell usage from ControllerDO's SQLite cache.
				await probeCollectorHealth(env, snapshot.usage[0]?.cell);
				return reply({
					...where,
					paused: snapshot.paused,
					healthy: true,
					cells: snapshot.cells,
					measuredCells: snapshot.measuredCells,
					totalObjects: snapshot.totalObjects,
					totalBytes: snapshot.totalBytes,
					usage: snapshot.usage,
				});
			}
			const seeded = await seedGcStatusFromBucket(env);
			return reply({
				...where,
				paused: snapshot.paused,
				healthy: true,
				cells: seeded.cells,
				measuredCells: seeded.measuredCells,
				totalObjects: seeded.totalObjects,
				totalBytes: seeded.totalBytes,
				usage: seeded.usage,
			});
		} catch (err) {
			const error = err instanceof Error ? err.message : String(err);
			return reply(
				{
					...where,
					paused: snapshot.paused,
					healthy: false,
					cells: 0,
					measuredCells: 0,
					totalObjects: 0,
					totalBytes: 0,
					usage: [],
					error,
				},
				502,
			);
		}
	}

	if (request.method === "POST" && sub === "/sweep") {
		try {
			const result = await sweepBucket(env);
			return reply(result, 200);
		} catch (err) {
			const error = err instanceof Error ? err.message : String(err);
			return reply({ error }, 500);
		}
	}

	if (request.method === "GET" && sub === "/orphans") {
		const offset = Number(url.searchParams.get("offset") ?? "0") || 0;
		const limit = Number(url.searchParams.get("limit") ?? "300") || 300;
		const includeRoots = offset === 0 || url.searchParams.get("roots") === "1";
		const [page, liveRoots] = await Promise.all([
			inspectCellsPage(env, { tenant: "0", offset, limit }),
			includeRoots
				? env.CONTROLLER.getByName("default").listLiveCladefsCells()
				: Promise.resolve(undefined),
		]);
		return reply({
			...page,
			...(liveRoots !== undefined ? { liveRootsCount: liveRoots.length, liveRoots } : {}),
		});
	}

	if (request.method === "POST" && sub === "/orphans/retire") {
		let body: { cells?: unknown } = {};
		try {
			body = (await request.json()) as { cells?: unknown };
		} catch {
			return reply({ message: "invalid JSON body" }, 400);
		}
		if (!Array.isArray(body.cells) || body.cells.some((c) => typeof c !== "string")) {
			return reply({ message: "cells must be an array of '<tenant>/<cell>' strings" }, 400);
		}
		const res = await env.CONTROLLER.getByName("default").enqueueOrphanRetires(
			body.cells as string[],
		);
		return reply(res);
	}

	for (const [method, kind] of [
		["POST", "cell"],
		["GET", "dry-run"],
		["GET", "live"],
	] as const) {
		const match = new RegExp(`^/${kind}/([^/]+)/([^/]+)$`).exec(sub);
		if (request.method === method && match) {
			const [, tenant, cell] = match;
			if (!isValidCellSegments(tenant, cell)) {
				return reply({ message: "invalid cell id" }, 400);
			}
			const res = await callCollector(env, method, `/${kind}/${tenant}/${cell}`);
			if (kind === "cell" && res.ok) {
				const cellId = `${tenant}/${cell}`;
				const body = res.body as CollectResult;
				try {
					const stub = env.CONTROLLER.getByName("default");
					if (body.removed > 0) {
						await stub.deleteGcCellUsage(cellId);
					} else {
						const usage = await readCellUsage(env, cellId);
						if (usage.measuredUnixMs !== null) {
							await stub.upsertGcCellUsage([usage]);
						}
					}
				} catch (err) {
					console.warn(`gc: failed to sync cell ${cellId} usage to ControllerDO:`, err);
				}
			}
			return reply(res.body, res.ok ? 200 : res.status || 502);
		}
	}

	return reply({ message: "not found" }, 404);
}
