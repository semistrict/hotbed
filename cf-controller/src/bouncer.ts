import {
	BouncerClient,
	BouncerError,
	type BouncerSessionResult,
	type BouncerUser,
} from "@bouncer/client";
import type { CallerIdentity } from "./auth.ts";
import { ErrorCode, hotbedError } from "./errors.ts";

// Hotbed's users sign in with Bouncer (bouncer.semistrict.com). The controller
// is a Bouncer web app: @bouncer/client serves /.well-known/bouncer.json and
// the sign-in routes under /auth (login, callback, logout, session, refresh,
// switch-org, device/start, device/poll), keeps the browser's session in a
// cookie, and gives the CLI the same session as a bearer token (token mode).
// Hotbed hand-rolls none of that; it only turns a session into a caller.

export interface BouncerEnv {
	/** The controller's Bouncer origin key seed (bqs_...): its only Bouncer secret. */
	BOUNCER_ORIGIN_SEED?: string;
	/** The controller's public origin, its Bouncer client_id (https://hotbed.semistrict.com). */
	BOUNCER_ORIGIN?: string;
	/** Comma-separated emails that administer the app on Bouncer (its waitlist) and the cluster. */
	BOUNCER_ADMINS?: string;
	/** Bouncer's issuer; tests point it at a fake. Default https://bouncer.semistrict.com. */
	BOUNCER_ISSUER?: string;
}

/** Path prefix of the SDK's routes. Hotbed's own /auth routes are the others under it. */
export const BOUNCER_BASE_PATH = "/auth";

/** The organization roles Hotbed knows, besides Bouncer's built-in admin and member. */
const HOTBED_ROLES: Record<string, string[]> = { viewer: [] };

export function isBouncerEnabled(env: BouncerEnv): boolean {
	return Boolean((env.BOUNCER_ORIGIN_SEED ?? "").trim() && (env.BOUNCER_ORIGIN ?? "").trim());
}

/**
 * The controller's canonical public origin (from BOUNCER_ORIGIN) when Bouncer
 * sign-in is enabled, normalized to `scheme://host[:port]` without trailing
 * slash. Empty when Bouncer is not enabled or BOUNCER_ORIGIN is invalid.
 */
export function canonicalBouncerOrigin(env: BouncerEnv): string {
	if (!isBouncerEnabled(env)) return "";
	const raw = (env.BOUNCER_ORIGIN ?? "").trim();
	try {
		const u = new URL(raw);
		if (u.protocol !== "https:" && u.protocol !== "http:") return "";
		return u.origin;
	} catch {
		return "";
	}
}

function bouncerAdmins(env: BouncerEnv): string[] {
	return (env.BOUNCER_ADMINS ?? "")
		.split(",")
		.map((email) => email.trim().toLowerCase())
		.filter(Boolean);
}

/**
 * The controller's Bouncer client. Every client in the isolate shares the
 * SDK's cache (discovery, JWKS, app token, sealed bouncer.json), so building
 * one per request costs nothing after the first.
 */
export function bouncerClient(env: BouncerEnv): BouncerClient {
	if (!isBouncerEnabled(env)) {
		throw hotbedError(
			ErrorCode.NotAuthorized,
			"Bouncer sign-in is not configured on this controller",
		).withSuggestion(
			"set the BOUNCER_ORIGIN_SEED secret and BOUNCER_ORIGIN on the hotbed-controller Worker",
		);
	}
	const issuer = (env.BOUNCER_ISSUER ?? "").trim();
	return new BouncerClient({
		origin: (env.BOUNCER_ORIGIN ?? "").trim(),
		originKey: { seed: (env.BOUNCER_ORIGIN_SEED ?? "").trim() },
		...(issuer ? { issuer } : {}),
		name: "Hotbed",
		// Invite-only: Bouncer queues new users until an admin approves them.
		waitlist: true,
		admins: bouncerAdmins(env),
		orgs: true,
		// Every organization is a cluster of its own: people create and join
		// them on purpose, never one per email domain behind their back.
		autoDomainOrgs: false,
		roles: HOTBED_ROLES,
		// Users are shown by a username unique within Hotbed: apps never see emails.
		requestUsername: true,
		// The hotbed CLI signs in with device login through the controller (token mode).
		nativeClients: true,
		offlineAccess: true,
		web: { basePath: BOUNCER_BASE_PATH, deviceLogin: true },
	});
}

export type BouncerSessionMode = "token" | "cookie";

/** Whether bearer is a Bouncer token-mode session (rather than one of Hotbed's own tokens). */
export function isBouncerSessionToken(bearer: string): boolean {
	return bearer.startsWith("bws1.");
}

/**
 * The Bouncer session a request carries: the token-mode session in bearer
 * when one is given (it may have come in X-Hotbed-Authorization, which the
 * SDK does not read), else the session cookie. Throws a retryable error when
 * Bouncer is unreachable and the session's claims have run out meanwhile.
 */
export async function readBouncerSession(
	request: Request,
	env: BouncerEnv,
	bearer: string,
): Promise<{ result: BouncerSessionResult; mode: BouncerSessionMode }> {
	const mode: BouncerSessionMode = bearer ? "token" : "cookie";
	let req = request;
	if (bearer) {
		const headers = new Headers(request.headers);
		headers.set("Authorization", `Bearer ${bearer}`);
		req = new Request(request.url, { method: request.method, headers });
	}
	try {
		return { result: await bouncerClient(env).getSession(req), mode };
	} catch (err) {
		if (err instanceof BouncerError || err instanceof TypeError) {
			throw hotbedError(ErrorCode.NotAuthorized, `Bouncer is unavailable: ${err.message}`, {
				retryable: true,
			});
		}
		throw err;
	}
}

/** The name Hotbed shows for user: their Hotbed username, else their pairwise sub. */
export function bouncerLogin(user: Pick<BouncerUser, "username" | "sub">): string {
	return user.username || user.sub;
}

/**
 * The caller a verified Bouncer session names: a member of its active
 * organization. A token-mode caller (the CLI, an agent) may name its node
 * in headers; a browser's may not.
 */
export function bouncerCaller(
	request: Request,
	user: BouncerUser,
	mode: BouncerSessionMode,
): CallerIdentity {
	const header = (name: string) => (request.headers.get(name) ?? "").trim();
	const login = bouncerLogin(user);
	return {
		role: "owner",
		nodeId: (mode === "token" && header("X-Hotbed-Node-Id")) || `user:${user.sub}`,
		hostname: header("X-Hotbed-Host") || login,
		login,
		userId: user.sub,
		orgId: user.orgId ?? "",
		orgRole: user.role || "member",
		authMethod: mode === "token" ? "bouncer-token" : "bouncer-cookie",
	};
}
