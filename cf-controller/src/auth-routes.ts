import { BouncerError, type BouncerClient, type BouncerUser } from "@bouncer/client";
import {
	authenticateRequest,
	checkSameOrigin,
	clearSessionCookie,
	getBearerToken,
	INTERNAL_AUTH_HEADER,
	INTERNAL_DEFAULT_DO_HEADER,
	INTERNAL_GLOBAL_ADMIN_HEADER,
	INTERNAL_ORG_HEADER,
	INTERNAL_ORIGIN_HEADER,
	makeSessionCookie,
	NOOP_TOKEN_LOOKUP,
	timingSafeStringEqual,
	type CallerIdentity,
} from "./auth.ts";
import {
	bouncerCaller,
	bouncerClient,
	bouncerLogin,
	isBouncerEnabled,
	isBouncerSessionToken,
	readBouncerSession,
	type BouncerSessionMode,
} from "./bouncer.ts";
import type { ControllerEnv } from "./controller-do.ts";
import { decodePathSegment } from "./encoding.ts";
import { ErrorCode, fromUnknownError, hotbedError, type HotbedError } from "./errors.ts";
import { canonicalOrgId, doNameForOrg, isValidOrgId, parseOrgScopedToken } from "./orgs.ts";
import { renderLoginPage, renderOrgsPage } from "./pages.ts";

// The edge's side of authentication: which ControllerDO a request goes to
// and who its caller is (resolveEdgeRouting), and the /auth routes. With
// Bouncer configured, @bouncer/client serves sign-in itself (see bouncer.ts);
// the routes here are Hotbed's own: who am I, organizations and their
// members, and the owner-token sign-in of a controller without Bouncer.

export interface EdgeAuthResult {
	doName: string;
	orgId: string;
	/** The caller the edge verified (a Bouncer session), or null for the ControllerDO to verify. */
	caller: CallerIdentity | null;
	/** Set-Cookie values to send back: a refreshed Bouncer session, or one that clears it. */
	setCookie: string[];
	/** A signed-in browser with no organization selected. */
	needsOrgSelection?: boolean;
	/** The caller administers the whole cluster (OWNER_TOKEN, or a Bouncer admin of the app). */
	globalAdmin?: boolean;
}

function defaultDoName(request: Request, url: URL, env: ControllerEnv): string {
	if (env.TEST_HARNESS === "1") {
		return (
			(request.headers.get("X-Hotbed-Test-DO") ?? url.searchParams.get("__do") ?? "").trim() ||
			"default"
		);
	}
	return "default";
}

/**
 * Resolves the ControllerDO a request goes to and, for a Bouncer session,
 * its caller. Hotbed's own tokens (OWNER_TOKEN, org-scoped hbw_/hbj_/hbu_,
 * JOIN_TOKEN) only route here: their ControllerDO verifies them. Throws for
 * a token-mode session that has ended or selects no organization, and for a
 * cross-site request with the session cookie.
 */
export async function resolveEdgeRouting(
	request: Request,
	url: URL,
	env: ControllerEnv,
	opts?: { allowTopLevelNavigate?: boolean; allowUnverifiedScopedRouting?: boolean },
): Promise<EdgeAuthResult> {
	const fallbackDo = defaultDoName(request, url, env);
	const unrouted: EdgeAuthResult = { doName: fallbackDo, orgId: "", caller: null, setCookie: [] };
	const toOrg = (rawOrgId: string): EdgeAuthResult => {
		const orgId = canonicalOrgId(rawOrgId, env);
		return { doName: doNameForOrg(orgId, env), orgId, caller: null, setCookie: [] };
	};
	const bearer = getBearerToken(request);
	const ownerToken = (env.OWNER_TOKEN ?? "").trim();
	const joinToken = (env.JOIN_TOKEN ?? "").trim();

	if (bearer) {
		// OWNER_TOKEN: the cluster's superadmin, optionally aimed at one organization.
		if (ownerToken && (await timingSafeStringEqual(bearer, ownerToken))) {
			const explicitOrg = (request.headers.get("X-Hotbed-Org-Id") ?? "").trim();
			if (explicitOrg && isValidOrgId(explicitOrg)) {
				const routed = toOrg(explicitOrg);
				return { ...routed, globalAdmin: routed.doName === "default" };
			}
			return { ...unrouted, globalAdmin: true };
		}
		const scoped = parseOrgScopedToken(bearer);
		if (scoped) {
			if (scoped.orgId && opts?.allowUnverifiedScopedRouting !== false) {
				return toOrg(scoped.orgId);
			}
			return unrouted;
		}
		if (joinToken && (await timingSafeStringEqual(bearer, joinToken))) {
			return unrouted;
		}
		if (isBouncerSessionToken(bearer) && isBouncerEnabled(env)) {
			return routeBouncerSession(request, env, bearer, fallbackDo, opts);
		}
		// Unknown bearer: the default ControllerDO answers it with the usual error.
		return unrouted;
	}
	if (isBouncerEnabled(env)) {
		return routeBouncerSession(request, env, "", fallbackDo, opts);
	}
	return unrouted;
}

async function routeBouncerSession(
	request: Request,
	env: ControllerEnv,
	bearer: string,
	fallbackDo: string,
	opts?: { allowTopLevelNavigate?: boolean },
): Promise<EdgeAuthResult> {
	const { result, mode } = await readBouncerSession(request, env, bearer);
	const { user, setCookie } = result;
	if (!user) {
		if (mode === "token") {
			throw hotbedError(
				ErrorCode.NotAuthorized,
				"this hotbed session has ended or needs refreshing",
			).withSuggestion("run `hotbed login`");
		}
		return { doName: fallbackDo, orgId: "", caller: null, setCookie };
	}
	if (mode === "cookie") {
		const csrfErr = checkSameOrigin(request, {
			allowTopLevelNavigate: opts?.allowTopLevelNavigate,
		});
		if (csrfErr) throw hotbedError(ErrorCode.NotAuthorized, csrfErr);
	}
	if (!user.orgId) {
		if (mode === "token") {
			throw noOrgError();
		}
		return { doName: fallbackDo, orgId: "", caller: null, setCookie, needsOrgSelection: true };
	}
	const caller = bouncerCaller(request, user, mode);
	return {
		doName: doNameForOrg(caller.orgId, env),
		orgId: caller.orgId,
		caller,
		setCookie,
		globalAdmin: user.isAdmin,
	};
}

function noOrgError(): HotbedError {
	return hotbedError(
		ErrorCode.NotAuthorized,
		"this session has no active organization selected",
	).withSuggestion(
		"select or create an organization: `hotbed org switch`, `hotbed org create`, or the Cockpit",
	);
}

/**
 * The caller of a request the edge serves itself (the Cockpit's assets,
 * /api/gc/*): the one routing verified (a Bouncer session), else the one
 * OWNER_TOKEN, Cloudflare Access or the owner's cookie admits. Throws when
 * none does. Tokens kept in a controller (API, worker and join tokens) are
 * verified there, never here.
 */
export function edgeCaller(
	request: Request,
	env: ControllerEnv,
	routing: EdgeAuthResult,
	opts: { allowTopLevelNavigate: boolean },
): Promise<CallerIdentity> {
	if (routing.caller) return Promise.resolve(routing.caller);
	return authenticateRequest(request, env, NOOP_TOKEN_LOOKUP, {
		...opts,
		orgId: routing.orgId || undefined,
	});
}

export function buildInternalAuthHeaders(
	request: Request,
	routing: EdgeAuthResult,
	canonicalOrigin = "",
): Headers {
	const headers = new Headers(request.headers);
	if (routing.orgId) {
		headers.set(INTERNAL_ORG_HEADER, routing.orgId);
	}
	if (routing.doName === "default") {
		headers.set(INTERNAL_DEFAULT_DO_HEADER, "1");
	}
	if (routing.caller) {
		headers.set(INTERNAL_AUTH_HEADER, JSON.stringify(routing.caller));
	}
	if (routing.globalAdmin) {
		headers.set(INTERNAL_GLOBAL_ADMIN_HEADER, "1");
	}
	if (canonicalOrigin) {
		headers.set(INTERNAL_ORIGIN_HEADER, canonicalOrigin);
	}
	return headers;
}

export function attachInternalAuth(
	request: Request,
	routing: EdgeAuthResult,
	canonicalOrigin = "",
): Request {
	return new Request(request, {
		headers: buildInternalAuthHeaders(request, routing, canonicalOrigin),
	});
}

export function withSetCookie(res: Response, cookies?: readonly string[]): Response {
	if (!cookies?.length || res.status === 101) return res;
	const headers = new Headers(res.headers);
	for (const cookie of cookies) headers.append("Set-Cookie", cookie);
	return new Response(res.body, {
		status: res.status,
		statusText: res.statusText,
		headers,
	});
}

// ---- /auth routes ------------------------------------------------------------

function wantsJson(req: Request): boolean {
	const accept = (req.headers.get("Accept") ?? "").toLowerCase();
	const ct = (req.headers.get("Content-Type") ?? "").toLowerCase();
	return accept.includes("application/json") || ct.includes("application/json");
}

async function readBodyParams(req: Request): Promise<Record<string, string>> {
	const ct = (req.headers.get("Content-Type") ?? "").toLowerCase();
	const out: Record<string, string> = {};
	if (ct.includes("application/json")) {
		const raw = (await req.json().catch(() => ({}))) as Record<string, unknown>;
		for (const [k, v] of Object.entries(raw)) {
			if (typeof v === "string") out[k] = v;
		}
		return out;
	}
	const form = await req.formData().catch(() => null);
	for (const [k, v] of form?.entries() ?? []) {
		if (typeof v === "string") out[k] = v;
	}
	return out;
}

export function isSafeReturnTo(raw: string | null | undefined): string {
	const trimmed = (raw ?? "").trim();
	if (!trimmed.startsWith("/") || trimmed.startsWith("//") || trimmed.startsWith("/\\")) {
		return "/";
	}
	return trimmed;
}

function html(body: string, status = 200): Response {
	return new Response(body, { status, headers: { "Content-Type": "text/html; charset=utf-8" } });
}

/** A Bouncer management API failure as a Hotbed error, with the HTTP status to answer. */
function fromBouncerError(err: unknown): { error: HotbedError; status: number } {
	if (!(err instanceof BouncerError)) {
		const error = fromUnknownError(err);
		return { error, status: statusFor(error) };
	}
	const status = err.status ?? 502;
	const code =
		status === 401 || status === 403
			? ErrorCode.NotAuthorized
			: status === 404
				? ErrorCode.NotFound
				: status === 409
					? ErrorCode.Conflict
					: status >= 400 && status < 500
						? ErrorCode.InvalidArgs
						: ErrorCode.Internal;
	return { error: hotbedError(code, err.message, { retryable: status >= 500 }), status };
}

function statusFor(he: HotbedError): number {
	switch (he.code) {
		case ErrorCode.NotAuthorized:
			return 401;
		case ErrorCode.InvalidArgs:
			return 400;
		case ErrorCode.NotFound:
			return 404;
		case ErrorCode.Conflict:
			return 409;
		default:
			return 500;
	}
}

function errorResponse(err: unknown, setCookie?: readonly string[]): Response {
	const { error, status } = fromBouncerError(err);
	return withSetCookie(Response.json(error.toJSON(), { status }), setCookie);
}

interface OrgView {
	id: string;
	name: string;
	role: string;
}

/** The organizations user is an active member of. */
async function listUserOrgs(client: BouncerClient, sub: string): Promise<OrgView[]> {
	const entries = await client.listOrgs({ actSub: sub });
	return entries
		.filter((e) => e.membership.status === "active")
		.map((e) => ({
			id: e.organization.id,
			name: e.organization.name,
			role: e.membership.role.slug,
		}))
		.sort((a, b) => a.name.localeCompare(b.name));
}

function userView(user: Pick<BouncerUser, "sub" | "username" | "name">) {
	return { id: user.sub, login: bouncerLogin(user), name: user.name || bouncerLogin(user) };
}

interface SignedInUser {
	user: BouncerUser;
	mode: BouncerSessionMode;
	setCookie: string[];
	client: BouncerClient;
}

/**
 * The Bouncer user signed in on request (a session cookie, or a token-mode
 * bearer), or null. A cookie-authenticated request that changes state must
 * come from the controller's own pages.
 */
async function signedInUser(
	request: Request,
	env: ControllerEnv,
	opts: { mutation: boolean },
): Promise<SignedInUser | null> {
	const bearer = getBearerToken(request);
	if (bearer && !isBouncerSessionToken(bearer)) return null;
	const { result, mode } = await readBouncerSession(request, env, bearer);
	if (!result.user) return null;
	if (mode === "cookie" && opts.mutation) {
		const csrfErr = checkSameOrigin(request);
		if (csrfErr) throw hotbedError(ErrorCode.NotAuthorized, csrfErr);
	}
	return { user: result.user, mode, setCookie: result.setCookie, client: bouncerClient(env) };
}

function signInRequired(): Response {
	return Response.json(
		hotbedError(ErrorCode.NotAuthorized, "sign-in required")
			.withSuggestion("run `hotbed login` or sign in at /auth/login")
			.toJSON(),
		{ status: 401 },
	);
}

/**
 * Serves /auth/* and /.well-known/bouncer.json, or returns null for a path
 * it does not serve.
 */
export async function handleAuthRoute(
	request: Request,
	url: URL,
	env: ControllerEnv,
): Promise<Response | null> {
	const pathname = url.pathname;
	const bouncerEnabled = isBouncerEnabled(env);
	if (bouncerEnabled) {
		const served = await bouncerClient(env).handleRequest(request);
		if (served) return served;
	}
	if (!pathname.startsWith("/auth/")) return null;

	if (pathname === "/auth/me" && request.method === "GET") {
		return authMe(request, url, env);
	}
	if (pathname === "/auth/check" && request.method === "GET") {
		return authCheck(request, url, env);
	}
	if (!bouncerEnabled) {
		return ownerTokenRoute(request, url, env);
	}
	if (pathname === "/auth/orgs" && request.method === "GET") {
		return orgsPage(request, url, env);
	}
	if (pathname.startsWith("/auth/org/")) {
		return orgRoute(request, url, env);
	}
	// Pre-Bouncer CLIs call /auth/cli/refresh and /auth/cli/device/{start,poll};
	// answer with a structured api.Error (which old postJSON renders directly)
	// instead of a bare 404 so users know to update and re-login (board 16654).
	if (pathname === "/auth/cli" || pathname.startsWith("/auth/cli/")) {
		return Response.json(
			{
				code: ErrorCode.NotAuthorized,
				message: "this hotbed CLI predates Bouncer sign-in",
				suggestion: "update hotbed (`hotbed upgrade` or reinstall) and run `hotbed login`",
			},
			{ status: 410 },
		);
	}
	return new Response("Not Found", { status: 404 });
}

/** /auth/login and /auth/logout of a controller without Bouncer: the owner token's cookie. */
async function ownerTokenRoute(request: Request, url: URL, env: ControllerEnv): Promise<Response> {
	const ownerToken = (env.OWNER_TOKEN ?? "").trim();
	const secure = url.protocol === "https:";
	if (url.pathname === "/auth/login") {
		if (request.method === "GET") {
			return html(renderLoginPage(undefined, isSafeReturnTo(url.searchParams.get("return_to"))));
		}
		if (request.method !== "POST") return new Response("Method Not Allowed", { status: 405 });
		const csrfErr = checkSameOrigin(request);
		if (csrfErr) {
			return Response.json({ code: ErrorCode.NotAuthorized, message: csrfErr }, { status: 403 });
		}
		const body = await readBodyParams(request);
		const returnTo = isSafeReturnTo(body.return_to ?? url.searchParams.get("return_to"));
		if (!ownerToken) {
			return html(
				renderLoginPage("OWNER_TOKEN is not configured on this controller.", returnTo),
				503,
			);
		}
		const submitted = (body.token ?? "").trim();
		if (!submitted || !(await timingSafeStringEqual(submitted, ownerToken))) {
			return html(renderLoginPage("Invalid owner token.", returnTo), 401);
		}
		return new Response(null, {
			status: 303,
			headers: { Location: returnTo, "Set-Cookie": await makeSessionCookie(ownerToken, secure) },
		});
	}
	if (url.pathname === "/auth/logout" && request.method === "POST") {
		const csrfErr = checkSameOrigin(request);
		if (csrfErr) {
			return Response.json({ code: ErrorCode.NotAuthorized, message: csrfErr }, { status: 403 });
		}
		return new Response(null, {
			status: 303,
			headers: { Location: "/auth/login", "Set-Cookie": clearSessionCookie(secure) },
		});
	}
	return new Response("Not Found", { status: 404 });
}

/** GET /auth/me: the signed-in user, their active organization, and the organizations they belong to. */
async function authMe(request: Request, url: URL, env: ControllerEnv): Promise<Response> {
	const orgsEnabled = isBouncerEnabled(env);
	const bearer = getBearerToken(request);
	const ownerToken = (env.OWNER_TOKEN ?? "").trim();
	const isOwnerBearer = Boolean(
		bearer && ownerToken && (await timingSafeStringEqual(bearer, ownerToken)),
	);

	if (orgsEnabled && !isOwnerBearer && (!bearer || isBouncerSessionToken(bearer))) {
		let signedIn: SignedInUser | null;
		try {
			signedIn = await signedInUser(request, env, { mutation: false });
		} catch (err) {
			return errorResponse(err);
		}
		if (signedIn) {
			const { user, mode, setCookie, client } = signedIn;
			try {
				return withSetCookie(
					Response.json({
						authenticated: true,
						authMethod: mode === "token" ? "bouncer-token" : "bouncer-cookie",
						orgsEnabled,
						user: userView(user),
						organization: user.orgId
							? { id: user.orgId, name: user.orgName || user.orgId, role: user.role }
							: null,
						organizations: await listUserOrgs(client, user.sub),
					}),
					setCookie,
				);
			} catch (err) {
				return errorResponse(err, setCookie);
			}
		}
		if (bearer) return signInRequired();
		// No Bouncer session: the owner's cookie or Cloudflare Access may still admit it below.
	}

	// A personal API token (hbu_<org>.<secret>), checked inside its ControllerDO.
	const scoped = bearer && !isOwnerBearer ? parseOrgScopedToken(bearer) : null;
	if (scoped && scoped.kind === "api") {
		const orgId = canonicalOrgId(scoped.orgId ?? "", env);
		const doName = orgId ? doNameForOrg(orgId, env) : defaultDoName(request, url, env);
		const info = await env.CONTROLLER.getByName(doName).checkApiToken({
			bearer,
			orgId,
			isDefaultDo: doName === "default",
		});
		if (!info.ok) {
			return Response.json(info.error, { status: info.status });
		}
		let organization: OrgView | null = null;
		let organizations: OrgView[] = [];
		if (orgId) {
			organization = { id: orgId, name: orgId, role: info.orgRole || "member" };
			if (orgsEnabled && info.userId) {
				try {
					organizations = await listUserOrgs(bouncerClient(env), info.userId);
					organization.name = organizations.find((o) => o.id === orgId)?.name ?? orgId;
				} catch {
					// The token itself is valid; leave the organization unnamed.
				}
			}
		}
		return Response.json({
			authenticated: true,
			authMethod: info.authMethod,
			orgsEnabled,
			user: { id: info.userId ?? "", login: info.login, name: info.login },
			organization,
			organizations,
		});
	}

	// OWNER_TOKEN, the owner's cookie, or Cloudflare Access.
	try {
		const caller = await authenticateRequest(request, env, NOOP_TOKEN_LOOKUP);
		if (caller.role !== "owner") {
			return new Response("Forbidden", { status: 403 });
		}
		return Response.json({
			authenticated: true,
			authMethod: caller.authMethod,
			orgsEnabled,
			user: { id: caller.userId, login: caller.login, name: caller.login },
			organization: caller.orgId
				? { id: caller.orgId, name: caller.orgId, role: caller.orgRole }
				: null,
			organizations: [],
		});
	} catch (err) {
		return Response.json(fromUnknownError(err).toJSON(), { status: 401 });
	}
}

/** GET /auth/check: whether the request's credentials admit an owner, and who. */
async function authCheck(request: Request, url: URL, env: ControllerEnv): Promise<Response> {
	let routing: EdgeAuthResult;
	try {
		routing = await resolveEdgeRouting(request, url, env);
	} catch (err) {
		return Response.json(fromUnknownError(err).toJSON(), { status: 401 });
	}
	if (routing.caller) {
		if (routing.caller.role !== "owner") {
			return new Response("Forbidden", { status: 403 });
		}
		return withSetCookie(
			Response.json({
				ok: true,
				login: routing.caller.login,
				userId: routing.caller.userId,
				orgId: routing.caller.orgId,
				orgRole: routing.caller.orgRole,
				authMethod: routing.caller.authMethod,
			}),
			routing.setCookie,
		);
	}
	if (routing.needsOrgSelection) {
		return withSetCookie(Response.json(noOrgError().toJSON(), { status: 401 }), routing.setCookie);
	}
	const rpcReq = new Request(request.url, {
		method: request.method,
		headers: buildInternalAuthHeaders(request, routing),
	});
	const doRes = await env.CONTROLLER.getByName(routing.doName).handleHttpRequest(rpcReq);
	return withSetCookie(doRes, routing.setCookie);
}

/** GET /auth/orgs: the page to choose or create an organization. */
async function orgsPage(request: Request, url: URL, env: ControllerEnv): Promise<Response> {
	const returnTo = isSafeReturnTo(url.searchParams.get("return_to"));
	const signedIn = await signedInUser(request, env, { mutation: false }).catch(() => null);
	if (!signedIn) {
		const login = new URL("/auth/login", url);
		login.searchParams.set("return_to", `/auth/orgs?return_to=${encodeURIComponent(returnTo)}`);
		return Response.redirect(login.toString(), 302);
	}
	const { user, client, setCookie } = signedIn;
	let organizations: OrgView[] = [];
	let error: string | undefined;
	try {
		organizations = await listUserOrgs(client, user.sub);
	} catch (err) {
		error = `Could not list your organizations: ${fromBouncerError(err).error.message}`;
	}
	return withSetCookie(
		html(renderOrgsPage({ login: bouncerLogin(user), organizations, error, returnTo })),
		setCookie,
	);
}

interface OrgCreateBody {
	name: string;
	/** Email domains whose people join the organization when they sign in. */
	domains: string[];
	/** The email of the organization's admin, when the caller sets it up for someone else. */
	admin: string;
	returnTo: string | undefined;
}

/** POST /auth/org/create's body: JSON (the CLI and the Cockpit) or a form (the /auth/orgs page). */
async function readOrgCreate(req: Request): Promise<OrgCreateBody> {
	const ct = (req.headers.get("Content-Type") ?? "").toLowerCase();
	if (ct.includes("application/json")) {
		const raw = (await req.json().catch(() => ({}))) as Record<string, unknown>;
		const str = (v: unknown) => (typeof v === "string" ? v.trim() : "");
		const list = Array.isArray(raw.domains) ? raw.domains : str(raw.domains).split(",");
		return {
			name: str(raw.name),
			domains: list.map(str).filter(Boolean),
			admin: str(raw.admin),
			returnTo: typeof raw.return_to === "string" ? raw.return_to : undefined,
		};
	}
	const form = await readBodyParams(req);
	return { name: (form.name ?? "").trim(), domains: [], admin: "", returnTo: form.return_to };
}

/**
 * POST /auth/org/create: a new organization. A user creates one for themselves and becomes its
 * admin: a browser's session moves into it, a token-mode client switches with /auth/switch-org.
 * With email domains or an admin, a cluster admin (OWNER_TOKEN, or a Bouncer admin of the app)
 * sets one up for others instead, created as the app: whoever signs in with an address at one of
 * its domains joins it (Bouncer's auto-join), and the admin's email, if given, administers it.
 */
async function createOrgRoute(request: Request, env: ControllerEnv): Promise<Response> {
	const body = await readOrgCreate(request);
	if (!body.name) {
		return errorResponse(hotbedError(ErrorCode.InvalidArgs, "organization name is required"));
	}
	const forOthers = body.domains.length > 0 || body.admin !== "";
	const bearer = getBearerToken(request);
	const ownerToken = (env.OWNER_TOKEN ?? "").trim();
	const isOwner = Boolean(
		bearer && ownerToken && (await timingSafeStringEqual(bearer, ownerToken)),
	);

	let signedIn: SignedInUser | null = null;
	if (!(forOthers && isOwner)) {
		try {
			signedIn = await signedInUser(request, env, { mutation: true });
		} catch (err) {
			return errorResponse(err);
		}
		if (!signedIn) return signInRequired();
	}
	const setCookie = signedIn?.setCookie ?? [];
	const client = signedIn?.client ?? bouncerClient(env);
	try {
		if (forOthers) {
			if (!isOwner && !signedIn?.user.isAdmin) {
				throw hotbedError(
					ErrorCode.NotAuthorized,
					"only the cluster's admins can set up an organization with email domains or for someone else",
				);
			}
			const org = await client.createOrg({
				name: body.name,
				domains: body.domains,
				auto_join_domains: body.domains.length > 0,
				...(body.admin ? { admin_email: body.admin } : {}),
			});
			return withSetCookie(
				Response.json(
					{
						organization: { id: org.id, name: org.name, role: "" },
						domains: org.domains,
						autoJoinDomains: org.auto_join_domains,
					},
					{ status: 201 },
				),
				setCookie,
			);
		}
		const { user, mode } = signedIn!;
		const org = await client.createOrg({ name: body.name }, { actSub: user.sub });
		const organization: OrgView = { id: org.id, name: org.name, role: "admin" };
		if (mode === "token") {
			return Response.json({ organization }, { status: 201 });
		}
		const switched = await client.switchOrganization(request, org.id);
		if (!wantsJson(request)) {
			return withSetCookie(
				new Response(null, { status: 303, headers: { Location: isSafeReturnTo(body.returnTo) } }),
				switched.setCookie,
			);
		}
		return withSetCookie(Response.json({ organization }, { status: 201 }), switched.setCookie);
	} catch (err) {
		return errorResponse(err, setCookie);
	}
}

/** The organization routes: create one, and list, invite and remove the active one's members. */
async function orgRoute(request: Request, url: URL, env: ControllerEnv): Promise<Response> {
	const pathname = url.pathname;
	if (pathname === "/auth/org/create" && request.method === "POST") {
		return createOrgRoute(request, env);
	}
	const mutation = request.method !== "GET";
	let signedIn: SignedInUser | null;
	try {
		signedIn = await signedInUser(request, env, { mutation });
	} catch (err) {
		return errorResponse(err);
	}
	if (!signedIn) return signInRequired();
	const { user, mode, client, setCookie } = signedIn;
	const actSub = user.sub;

	if (!user.orgId) {
		return withSetCookie(Response.json(noOrgError().toJSON(), { status: 400 }), setCookie);
	}
	const orgId = user.orgId;
	const isAdmin = user.role === "admin";
	const respond = async (fn: () => Promise<Response>): Promise<Response> => {
		try {
			return withSetCookie(await fn(), setCookie);
		} catch (err) {
			return errorResponse(err, setCookie);
		}
	};

	// GET /auth/org/members: the active organization's members, and its pending
	// invitations to its admins.
	if (pathname === "/auth/org/members" && request.method === "GET") {
		return respond(async () => {
			const [members, invitations] = await Promise.all([
				client.listOrgMembers(orgId, { actSub }),
				isAdmin ? client.listOrgInvitations(orgId, { actSub }) : Promise.resolve([]),
			]);
			return Response.json({
				organization: { id: orgId, name: user.orgName || orgId, role: user.role },
				members: members.map((m) => ({
					id: m.id,
					userId: m.user_sub ?? "",
					// Their Hotbed username, once they have signed in and picked one.
					login: m.username ?? "",
					role: m.role.slug,
					status: m.status,
					you: m.user_sub === user.sub,
					createdAt: m.created_at,
				})),
				invitations: invitations
					.filter((i) => i.state === "pending")
					.map((i) => ({
						id: i.id,
						hint: i.invited_hint,
						role: i.role_slug,
						state: i.state,
						expiresAt: i.expires_at,
						createdAt: i.created_at,
					})),
			});
		});
	}

	// POST /auth/org/invite: Bouncer emails the invitation (admins only, which Bouncer enforces).
	if (pathname === "/auth/org/invite" && request.method === "POST") {
		const body = await readBodyParams(request);
		const email = (body.email ?? "").trim();
		const role = (body.role ?? "").trim();
		if (!email) {
			return errorResponse(hotbedError(ErrorCode.InvalidArgs, "email is required"), setCookie);
		}
		return respond(async () => {
			const inv = await client.createOrgInvitation(
				orgId,
				{ email, ...(role ? { role_slug: role } : {}) },
				{ actSub },
			);
			return Response.json(
				{
					invitation: {
						id: inv.id,
						hint: inv.invited_hint,
						role: inv.role_slug,
						state: inv.state,
						expiresAt: inv.expires_at,
						createdAt: inv.created_at,
						acceptInvitationUrl: inv.accept_invitation_url,
					},
				},
				{ status: 201 },
			);
		});
	}

	// DELETE /auth/org/invitations/:id
	if (pathname.startsWith("/auth/org/invitations/") && request.method === "DELETE") {
		const invitationId = decodePathSegment(pathname.slice("/auth/org/invitations/".length));
		if (!invitationId) {
			return errorResponse(
				hotbedError(ErrorCode.InvalidArgs, "valid invitation id is required"),
				setCookie,
			);
		}
		return respond(async () => {
			await client.revokeOrgInvitation(orgId, invitationId, { actSub });
			return Response.json({ ok: true, id: invitationId });
		});
	}

	// DELETE /auth/org/members/:id: removes the member and revokes their API tokens.
	if (pathname.startsWith("/auth/org/members/") && request.method === "DELETE") {
		const memberId = decodePathSegment(pathname.slice("/auth/org/members/".length));
		if (!memberId) {
			return errorResponse(
				hotbedError(ErrorCode.InvalidArgs, "valid member id is required"),
				setCookie,
			);
		}
		return respond(async () => {
			const members = await client.listOrgMembers(orgId, { actSub });
			const member = members.find((m) => m.id === memberId);
			if (!member) {
				throw hotbedError(ErrorCode.NotFound, "member not found in this organization");
			}
			if (member.user_sub === user.sub) {
				throw hotbedError(ErrorCode.InvalidArgs, "cannot remove your own membership");
			}
			await client.removeOrgMember(orgId, memberId, { actSub });
			if (member.user_sub) {
				const revoked = await env.CONTROLLER.getByName(
					doNameForOrg(orgId, env),
				).revokeUserApiTokens({
					caller: bouncerCaller(request, user, mode),
					orgId,
					userId: member.user_sub,
				});
				if (!revoked.ok) {
					throw hotbedError(
						ErrorCode.Internal,
						`member removed, but revoking their API tokens failed (HTTP ${revoked.status}: ${revoked.message})`,
					);
				}
			}
			return Response.json({ ok: true, id: memberId });
		});
	}

	return withSetCookie(new Response("Not Found", { status: 404 }), setCookie);
}
