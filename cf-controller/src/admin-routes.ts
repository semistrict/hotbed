// /admin/* REST routes, served inside ControllerDO: minting worker tokens,
// and an organization's join tokens and personal API tokens.
import { sha256Hex, type CallerIdentity } from "./auth.ts";
import { decodePathSegment } from "./encoding.ts";
import { ErrorCode, fromUnknownError, type HotbedErrorCode } from "./errors.ts";
import { randomHex } from "./ids.ts";
import type { TokenStore } from "./store/tokens.ts";
import { formatOrgToken } from "./orgs.ts";

export interface AdminRouteDeps {
	tokens: TokenStore;
	/** The organization the controller is bound to ("" when not yet bound). */
	orgId(): string;
	now(): number;
	authenticate(request: Request): Promise<CallerIdentity>;
}

function fail(
	code: HotbedErrorCode,
	message: string,
	status: number,
	suggestion?: string,
): Response {
	return Response.json({ code, message, ...(suggestion ? { suggestion } : {}) }, { status });
}

async function jsonBody<T>(request: Request): Promise<T> {
	return (await request.json().catch(() => ({}))) as T;
}

/** ms from now, for a positive finite count of units of unitMs; null (never) otherwise. */
function expiry(nowMs: number, count: unknown, unitMs: number): number | null {
	if (typeof count !== "number" || !Number.isFinite(count) || count <= 0) return null;
	return nowMs + Math.round(count * unitMs);
}

/**
 * Serves pathname if it is an /admin/* route, or returns null. Each route
 * authenticates first; an error it throws answers 403 when it refuses the
 * caller, 500 otherwise.
 */
export async function handleAdminRoute(
	request: Request,
	pathname: string,
	deps: AdminRouteDeps,
): Promise<Response | null> {
	const route = matchRoute(pathname, request.method);
	if (!route) return null;
	try {
		const caller = await deps.authenticate(request);
		return await route(request, pathname, caller, deps);
	} catch (err) {
		const he = fromUnknownError(err);
		return Response.json(he.toJSON(), { status: he.code === ErrorCode.NotAuthorized ? 403 : 500 });
	}
}

type Route = (
	request: Request,
	pathname: string,
	caller: CallerIdentity,
	deps: AdminRouteDeps,
) => Promise<Response>;

function matchRoute(pathname: string, method: string): Route | null {
	if (pathname === "/admin/worker-token") return method === "POST" ? workerToken : null;
	for (const [prefix, route] of [
		["/admin/join-tokens", joinTokens],
		["/admin/api-tokens", apiTokens],
	] as const) {
		if (pathname === prefix || pathname.startsWith(`${prefix}/`)) return route;
	}
	return null;
}

const methodNotAllowed = () => new Response("Method Not Allowed", { status: 405 });

/** POST /admin/worker-token: a token pinned to one node, minted by an organization member. */
async function workerToken(
	request: Request,
	_pathname: string,
	caller: CallerIdentity,
	deps: AdminRouteDeps,
): Promise<Response> {
	if (caller.role !== "owner") {
		return fail(ErrorCode.NotAuthorized, "owner token required", 403);
	}
	if (caller.orgRole === "viewer") {
		return fail(
			ErrorCode.NotAuthorized,
			"viewer role is read-only and cannot mint worker tokens",
			403,
		);
	}
	const body = await jsonBody<{ nodeId?: string; hostname?: string }>(request);
	const nodeId = (body.nodeId ?? "").trim();
	const hostname = (body.hostname ?? "").trim();
	if (!nodeId || !hostname) {
		return fail(ErrorCode.InvalidArgs, "nodeId and hostname are required", 400);
	}
	const token = formatOrgToken("hbw", deps.orgId() || caller.orgId);
	deps.tokens.putWorkerToken(await sha256Hex(token), nodeId, hostname, deps.now());
	return Response.json(
		{ token, nodeId, hostname, orgId: deps.orgId() || undefined },
		{ status: 201 },
	);
}

/** GET/POST /admin/join-tokens, DELETE /admin/join-tokens/:id: an organization's worker join tokens. */
async function joinTokens(
	request: Request,
	pathname: string,
	caller: CallerIdentity,
	deps: AdminRouteDeps,
): Promise<Response> {
	if (caller.role !== "owner") {
		return fail(ErrorCode.NotAuthorized, "organization member authentication required", 403);
	}
	const collection = pathname === "/admin/join-tokens";
	if (collection && request.method === "GET") {
		return Response.json({
			orgId: deps.orgId() || undefined,
			tokens: deps.tokens.listJoinTokens(),
		});
	}
	if (collection && request.method === "POST") {
		if (caller.orgRole === "viewer") {
			return fail(
				ErrorCode.NotAuthorized,
				"viewer role is read-only and cannot mint join tokens",
				403,
			);
		}
		const body = await jsonBody<{ label?: string; expiresInHours?: number }>(request);
		const label = (body.label ?? "").trim().slice(0, 100);
		const nowMs = deps.now();
		const expiresAt = expiry(nowMs, body.expiresInHours, 3600_000);
		const id = `jt_${randomHex(8)}`;
		const token = formatOrgToken("hbj", deps.orgId() || caller.orgId);
		deps.tokens.putJoinToken({
			id,
			tokenHash: await sha256Hex(token),
			label,
			createdBy: caller.login,
			createdAt: nowMs,
			expiresAt,
		});
		return Response.json(
			{
				id,
				token,
				label,
				createdBy: caller.login,
				createdAt: nowMs,
				expiresAt,
				orgId: deps.orgId() || undefined,
			},
			{ status: 201 },
		);
	}
	if (!collection && request.method === "DELETE") {
		if (caller.orgRole === "viewer") {
			return fail(
				ErrorCode.NotAuthorized,
				"viewer role is read-only and cannot revoke join tokens",
				403,
			);
		}
		const id = decodePathSegment(pathname.slice("/admin/join-tokens/".length));
		if (id === null) {
			return fail(ErrorCode.InvalidArgs, "invalid join token id encoding", 400);
		}
		if (!id || !deps.tokens.revokeJoinToken(id, deps.now())) {
			return fail(ErrorCode.NotFound, `no join token ${id}`, 404);
		}
		return Response.json({ ok: true, id });
	}
	return methodNotAllowed();
}

/** GET/POST /admin/api-tokens, DELETE /admin/api-tokens/:id: personal API tokens; admins see and revoke everyone's. */
async function apiTokens(
	request: Request,
	pathname: string,
	caller: CallerIdentity,
	deps: AdminRouteDeps,
): Promise<Response> {
	if (caller.role !== "owner") {
		return fail(ErrorCode.NotAuthorized, "organization member authentication required", 403);
	}
	const isAdmin = caller.orgRole === "admin" || caller.orgRole === "owner" || !caller.userId;
	const collection = pathname === "/admin/api-tokens";
	if (collection && request.method === "GET") {
		return Response.json({
			orgId: deps.orgId() || undefined,
			tokens: deps.tokens.listApiTokens(isAdmin ? undefined : caller.userId),
		});
	}
	if (collection && request.method === "POST") {
		const body = await jsonBody<{ name?: string; expiresInDays?: number }>(request);
		const name = (body.name ?? "").trim().slice(0, 100);
		if (!name) {
			return fail(ErrorCode.InvalidArgs, "token name is required", 400);
		}
		const nowMs = deps.now();
		const expiresAt = expiry(nowMs, body.expiresInDays, 24 * 3600_000);
		const id = `at_${randomHex(8)}`;
		const token = formatOrgToken("hbu", deps.orgId() || caller.orgId);
		const row = {
			id,
			name,
			userId: caller.userId,
			login: caller.login,
			orgRole: caller.orgRole || "member",
			createdAt: nowMs,
			expiresAt,
		};
		deps.tokens.putApiToken({ ...row, tokenHash: await sha256Hex(token) });
		return Response.json({ ...row, token, orgId: deps.orgId() || undefined }, { status: 201 });
	}
	if (!collection && request.method === "DELETE") {
		const id = decodePathSegment(pathname.slice("/admin/api-tokens/".length));
		if (id === null) {
			return fail(ErrorCode.InvalidArgs, "invalid api token id encoding", 400);
		}
		const existing = id ? deps.tokens.getApiToken(id) : null;
		if (!existing) {
			return fail(ErrorCode.NotFound, `no api token ${id}`, 404);
		}
		if (!isAdmin && existing.userId !== caller.userId) {
			return fail(ErrorCode.NotAuthorized, "cannot revoke another user's API token", 403);
		}
		deps.tokens.revokeApiToken(id, deps.now());
		return Response.json({ ok: true, id });
	}
	return methodNotAllowed();
}
