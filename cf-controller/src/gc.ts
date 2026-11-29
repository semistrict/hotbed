import { isOrgAdminCaller } from "./auth.ts";
import { callCollector } from "./collector.ts";
import type { ControllerEnv } from "./controller-do.ts";
import { GC_BUCKET_NAME, GC_QUEUE_NAME, GC_SCHEDULE } from "./gc-schedule.ts";
import { isWorkOSEnabled } from "./workos.ts";
import { edgeCaller, resolveEdgeRouting, withSetCookie } from "./workos-routes.ts";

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
): Promise<{ ok: true; setCookie?: string } | { ok: false; response: Response }> {
	let setCookie: string | undefined;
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

		// Every WorkOS user has role "owner"; cluster GC (sweeping, deleting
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
		if (isWorkOSEnabled(env) && routing.doName !== "default" && !routing.globalAdmin) {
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
 * (collector.ts), without waking `ControllerDO`.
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
		// Healthy is whether the collector reads the bucket: every cell's usage, which a cell of
		// a bucket layout it cannot read fails.
		const usage = await callCollector(env, "GET", "/usage");
		const data = usage.body as Record<string, unknown>;
		if (!usage.ok) {
			return reply(
				{
					...where,
					healthy: false,
					cells: 0,
					measuredCells: 0,
					totalObjects: 0,
					totalBytes: 0,
					usage: [],
					error:
						typeof data?.error === "string"
							? data.error
							: `the collector's /usage answered HTTP ${usage.status}`,
				},
				502,
			);
		}
		return reply({
			...where,
			healthy: true,
			cells: Number(data.cells ?? 0),
			measuredCells: Number(data.measuredCells ?? 0),
			totalObjects: Number(data.totalObjects ?? 0),
			totalBytes: Number(data.totalBytes ?? 0),
			usage: Array.isArray(data.usage) ? data.usage : [],
		});
	}

	const forward = async (method: "GET" | "POST", path: string) => {
		const res = await callCollector(env, method, path);
		return reply(res.body, res.ok ? 200 : res.status || 502);
	};

	if (request.method === "POST" && sub === "/sweep") {
		return forward("POST", "/sweep");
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
			return forward(method, `/${kind}/${tenant}/${cell}`);
		}
	}

	return reply({ message: "not found" }, 404);
}
