import type { ServiceImpl } from "@connectrpc/connect";
import { create } from "@bufbuild/protobuf";
import {
	CloudflareAuthService,
	CloudflareAuthStatusSchema,
	CloudflareCredentialSchema,
	CloudflareLoginChallengeSchema,
	DeleteCloudflareCredentialResponseSchema,
	ListCloudflareCredentialsResponseSchema,
	ProxyCloudflareAPIResponseSchema,
	type CloudflareAuthStatus,
} from "../gen/hotbed/v1/hotbed_pb.ts";
import { isOrgAdminCaller, type CallerIdentity } from "../auth.ts";
import { getCaller } from "../connect-adapter.ts";
import { REPO_ID_RE, type ControllerContext } from "../context.ts";
import { ErrorCode, hotbedError } from "../errors.ts";
import { randomHex } from "../ids.ts";
import type { StoredCloudflareCredential } from "../store/index.ts";

// Public OAuth2 client ID used by Cloudflare's official `cf` CLI for RFC 8628
// Device Authorization Flow against https://dash.cloudflare.com/oauth2.
const DEFAULT_CLOUDFLARE_CLIENT_ID = "cbca97e7-c331-4cdd-8fd8-e25a451b98bf";
const DEFAULT_CLOUDFLARE_API_BASE = "https://api.cloudflare.com/client/v4";
const DEFAULT_CLOUDFLARE_OAUTH_BASE = "https://dash.cloudflare.com";
const OAUTH_REFRESH_LEAD_MS = 5 * 60_000;
const MAX_PROXY_RESPONSE_BYTES = 16 * 1024 * 1024;
const PENDING_CF_LOGINS_META_KEY = "pending_cloudflare_logins";

const DEFAULT_CLOUDFLARE_SCOPES = [
	"account:read",
	"user:read",
	"workers:read",
	"workers:write",
	"workers_scripts:write",
	"workers_kv:write",
	"workers_routes:write",
	"workers_tail:read",
	"workers_deployments:read",
	"workers_observability:read",
	"workers_observability:write",
	"containers:write",
	"d1:write",
	"pages:read",
	"pages:write",
	"zone:read",
	"dns_records:read",
	"dns_records:edit",
	"offline_access",
];

const HOP_BY_HOP_HEADERS = new Set([
	"connection",
	"keep-alive",
	"proxy-authenticate",
	"proxy-authorization",
	"te",
	"trailers",
	"transfer-encoding",
	"upgrade",
]);

interface PendingCloudflareLogin {
	name: string;
	accountId: string;
	clientId: string;
	deviceCode: string;
	intervalMs: number;
	expiresAt: number;
	apiUrl: string;
	oauthUrl: string;
	scopes: string[];
}

function validateOptionalURL(raw: string, field: string): string {
	const s = raw.trim().replace(/\/+$/, "");
	if (!s) return "";
	let u: URL;
	try {
		u = new URL(s);
	} catch {
		throw hotbedError(
			ErrorCode.InvalidArgs,
			`${field} "${raw}" must be an http:// or https:// URL`,
		);
	}
	if ((u.protocol !== "https:" && u.protocol !== "http:") || !u.host) {
		throw hotbedError(
			ErrorCode.InvalidArgs,
			`${field} "${raw}" must be an http:// or https:// URL`,
		);
	}
	return s;
}

function cloudflareAPIBase(override: string): string {
	return override ? override.replace(/\/+$/, "") : DEFAULT_CLOUDFLARE_API_BASE;
}

function cloudflareOAuthBase(override: string): string {
	return override ? override.replace(/\/+$/, "") : DEFAULT_CLOUDFLARE_OAUTH_BASE;
}

async function readJsonObject<T extends Record<string, unknown>>(
	res: Response,
	label: string,
	errorCode: (typeof ErrorCode)[keyof typeof ErrorCode] = ErrorCode.Internal,
): Promise<T> {
	const text = await res.text();
	try {
		const parsed = JSON.parse(text) as unknown;
		if (parsed && typeof parsed === "object" && !Array.isArray(parsed)) {
			return parsed as T;
		}
	} catch {
		// fall through to structured error
	}
	const snippet = text.trim().slice(0, 120);
	throw hotbedError(
		errorCode,
		`${label}: unexpected non-JSON response (HTTP ${res.status})${snippet ? `: ${snippet}` : ""}`,
	);
}

async function readBodyCapped(resp: Response, maxBytes: number): Promise<Uint8Array> {
	if (!resp.body) return new Uint8Array(0);
	const reader = resp.body.getReader();
	const chunks: Uint8Array[] = [];
	let total = 0;
	try {
		while (total < maxBytes) {
			const { done, value } = await reader.read();
			if (done) break;
			if (!value || value.byteLength === 0) continue;
			const remaining = maxBytes - total;
			if (value.byteLength >= remaining) {
				chunks.push(value.subarray(0, remaining));
				total += remaining;
				await reader.cancel();
				break;
			}
			chunks.push(value);
			total += value.byteLength;
		}
	} finally {
		reader.releaseLock();
	}
	const out = new Uint8Array(total);
	let offset = 0;
	for (const c of chunks) {
		out.set(c, offset);
		offset += c.byteLength;
	}
	return out;
}

export interface CloudflareAuthServiceBundle {
	impl: ServiceImpl<typeof CloudflareAuthService>;
	handleHTTPProxy: (request: Request, caller: CallerIdentity) => Promise<Response>;
	status: () => CloudflareAuthStatus;
}

export function createCloudflareAuthService(ctrl: ControllerContext): CloudflareAuthServiceBundle {
	function loadPendingLogins(nowMs: number): Record<string, PendingCloudflareLogin> {
		const raw = ctrl.store.meta.get(PENDING_CF_LOGINS_META_KEY);
		if (!raw) return {};
		try {
			const parsed = JSON.parse(raw) as Record<string, PendingCloudflareLogin>;
			const out: Record<string, PendingCloudflareLogin> = {};
			for (const [id, p] of Object.entries(parsed)) {
				if (p && typeof p.expiresAt === "number" && nowMs <= p.expiresAt) {
					out[id] = p;
				}
			}
			return out;
		} catch {
			return {};
		}
	}

	function savePendingLogins(map: Record<string, PendingCloudflareLogin>): void {
		ctrl.store.meta.set(PENDING_CF_LOGINS_META_KEY, JSON.stringify(map));
	}

	function deletePendingLogin(loginId: string, nowMs: number): void {
		const map = loadPendingLogins(nowMs);
		if (loginId in map) {
			delete map[loginId];
			savePendingLogins(map);
		}
	}

	function resolveCredential(name?: string): StoredCloudflareCredential {
		const stored = ctrl.store.cloudflareCredentials.resolve(name);
		if (stored) return stored;
		const trimmed = (name ?? "").trim();
		throw hotbedError(
			ErrorCode.NotFound,
			trimmed
				? `no Cloudflare credential named "${trimmed}" configured`
				: "no Cloudflare credential configured on the controller",
		).withSuggestion(
			"run `hotbed auth cf login` or `hotbed auth cf set cloudflare --token-file - --account-id <ID>`",
		);
	}

	function usableToken(name: string): { token: string; expiresAt: number } | null {
		const stored = ctrl.store.cloudflareCredentials.get(name);
		if (!stored) return null;
		const nowMs = ctrl.now();
		if (!stored.secret.refreshToken || !stored.secret.tokenExpiresAt) {
			return { token: stored.secret.token, expiresAt: 0 };
		}
		if (stored.secret.tokenExpiresAt > nowMs + OAUTH_REFRESH_LEAD_MS) {
			return { token: stored.secret.token, expiresAt: stored.secret.tokenExpiresAt };
		}
		return null;
	}

	async function refreshOAuthToken(
		stored: StoredCloudflareCredential,
	): Promise<{ token: string; expiresAt: number }> {
		const refreshToken = stored.secret.refreshToken;
		if (!refreshToken) {
			throw hotbedError(
				ErrorCode.Internal,
				`Cloudflare credential ${stored.cred.name} has no refresh token`,
			);
		}
		const oauthBase = cloudflareOAuthBase(stored.cred.oauthUrl);
		const clientId = stored.secret.clientId || DEFAULT_CLOUDFLARE_CLIENT_ID;
		const form = new URLSearchParams({
			client_id: clientId,
			grant_type: "refresh_token",
			refresh_token: refreshToken,
		});
		const res = await fetch(`${oauthBase}/oauth2/token`, {
			method: "POST",
			headers: {
				Accept: "application/json",
				"Content-Type": "application/x-www-form-urlencoded",
			},
			body: form.toString(),
		});
		const data = await readJsonObject<{
			access_token?: string;
			refresh_token?: string;
			expires_in?: number;
			scope?: string;
			error?: string;
			error_description?: string;
		}>(res, `refresh Cloudflare OAuth token for ${stored.cred.name}`, ErrorCode.NotAuthorized);
		if (!res.ok || data.error || !data.access_token) {
			throw hotbedError(
				ErrorCode.NotAuthorized,
				`refresh Cloudflare OAuth token for ${stored.cred.name}: ${data.error_description || data.error || `HTTP ${res.status}`}`,
			).withSuggestion("re-authenticate on the controller with: hotbed auth cf login");
		}
		const refreshedNow = ctrl.now();
		const exp = data.expires_in ? refreshedNow + data.expires_in * 1000 : 0;
		stored.secret.token = data.access_token;
		stored.secret.refreshToken = data.refresh_token || refreshToken;
		stored.secret.tokenExpiresAt = exp;
		if (data.scope) {
			stored.secret.scopes = data.scope.split(/\s+/).filter(Boolean);
		}
		stored.cred.expiresAt = BigInt(exp);
		stored.cred.refreshable = Boolean(stored.secret.refreshToken);
		stored.cred.updatedAt = BigInt(refreshedNow);
		ctrl.store.cloudflareCredentials.put(stored.cred, stored.secret);
		return { token: stored.secret.token, expiresAt: exp };
	}

	async function freshToken(
		stored: StoredCloudflareCredential,
	): Promise<{ token: string; expiresAt: number }> {
		const current = usableToken(stored.cred.name);
		if (current) return current;
		try {
			return await refreshOAuthToken(stored);
		} catch (err) {
			const refreshedElsewhere = usableToken(stored.cred.name);
			if (refreshedElsewhere) return refreshedElsewhere;
			throw err;
		}
	}

	async function fetchProfileMetadata(
		apiBase: string,
		token: string,
		explicitAccountId: string,
	): Promise<{ email: string; accountId: string; accountName: string }> {
		const headers = {
			Accept: "application/json",
			Authorization: `Bearer ${token}`,
			"User-Agent": "hotbed-cf-controller",
		};
		let email = "";
		try {
			const userRes = await fetch(`${apiBase}/user`, { headers });
			if (userRes.ok) {
				const body = (await userRes.json()) as { result?: { email?: string } };
				if (typeof body.result?.email === "string") {
					email = body.result.email.trim();
				}
			}
		} catch {
			// Optional enrichment; proceed without email if token lacks user:read.
		}

		let accountId = explicitAccountId.trim();
		let accountName = "";
		try {
			const accRes = await fetch(`${apiBase}/accounts?per_page=50`, { headers });
			if (accRes.ok) {
				const body = (await accRes.json()) as {
					result?: Array<{ id?: string; name?: string }>;
				};
				const accounts = Array.isArray(body.result) ? body.result : [];
				if (accountId) {
					const matched = accounts.find((a) => a.id === accountId);
					if (matched?.name) accountName = matched.name;
				} else if (accounts.length === 1 && accounts[0].id) {
					accountId = accounts[0].id;
					accountName = accounts[0].name ?? "";
				}
			}
		} catch {
			// Optional enrichment; accountId can still be passed explicitly.
		}
		return { email, accountId, accountName };
	}

	const impl: ServiceImpl<typeof CloudflareAuthService> = {
		async startCloudflareLogin(req, ctx) {
			const caller = getCaller(ctx.values);
			if (!isOrgAdminCaller(caller)) {
				throw hotbedError(
					ErrorCode.NotAuthorized,
					"only organization admins may manage organization Cloudflare credentials",
				);
			}
			const name = req.name.trim() || "cloudflare";
			if (!REPO_ID_RE.test(name)) {
				throw hotbedError(
					ErrorCode.InvalidArgs,
					`credential name "${name}" must be lowercase letters, digits and dashes`,
				);
			}
			const accountId = req.accountId.trim();
			const apiUrl = validateOptionalURL(req.apiUrl, "api_url");
			const oauthUrl = validateOptionalURL(req.oauthUrl, "oauth_url");
			const clientId = req.clientId.trim() || DEFAULT_CLOUDFLARE_CLIENT_ID;
			const oauthBase = cloudflareOAuthBase(oauthUrl);

			const rawScopes = req.scopes.length > 0 ? req.scopes : DEFAULT_CLOUDFLARE_SCOPES;
			const scopes = Array.from(
				new Set([...rawScopes.map((s) => s.trim()).filter(Boolean), "offline_access"]),
			);

			const form = new URLSearchParams({
				client_id: clientId,
				scope: scopes.join(" "),
			});
			const res = await fetch(`${oauthBase}/oauth2/device/auth`, {
				method: "POST",
				headers: {
					Accept: "application/json",
					"Content-Type": "application/x-www-form-urlencoded",
				},
				body: form.toString(),
			});
			const data = await readJsonObject<{
				device_code?: string;
				user_code?: string;
				verification_uri?: string;
				verification_uri_complete?: string;
				expires_in?: number;
				interval?: number;
				error?: string;
				error_description?: string;
			}>(res, "start Cloudflare OAuth device flow");
			if (!res.ok || data.error || !data.device_code || !data.user_code) {
				throw hotbedError(
					ErrorCode.Internal,
					`start Cloudflare OAuth device flow: ${data.error_description || data.error || `HTTP ${res.status}`}`,
				);
			}
			const nowMs = ctrl.now();
			const pending = loadPendingLogins(nowMs);
			const loginId = randomHex(12);
			const expiresIn = data.expires_in ?? 600;
			const interval = Math.max(data.interval ?? 5, 1);
			pending[loginId] = {
				name,
				accountId,
				clientId,
				deviceCode: data.device_code,
				intervalMs: interval * 1000,
				expiresAt: nowMs + expiresIn * 1000,
				apiUrl,
				oauthUrl,
				scopes,
			};
			savePendingLogins(pending);
			return create(CloudflareLoginChallengeSchema, {
				loginId,
				userCode: data.user_code,
				verificationUri: data.verification_uri ?? `${oauthBase}/oauth2/device`,
				verificationUriComplete: data.verification_uri_complete ?? "",
				expiresIn,
				interval,
			});
		},

		async completeCloudflareLogin(req, ctx) {
			const caller = getCaller(ctx.values);
			if (!isOrgAdminCaller(caller)) {
				throw hotbedError(
					ErrorCode.NotAuthorized,
					"only organization admins may manage organization Cloudflare credentials",
				);
			}
			const loginId = req.loginId.trim();
			if (!loginId) {
				throw hotbedError(ErrorCode.InvalidArgs, "login_id is required").withSuggestion(
					"run `hotbed auth cf login` or pass --login-id from `hotbed auth cf login-start`",
				);
			}
			const pending = loadPendingLogins(ctrl.now())[loginId];
			if (!pending) {
				throw hotbedError(
					ErrorCode.NotFound,
					`no pending Cloudflare login "${loginId}" (it may have expired or already completed)`,
				).withSuggestion("run `hotbed auth cf login` to start a new login");
			}

			const oauthBase = cloudflareOAuthBase(pending.oauthUrl);
			let intervalMs = pending.intervalMs;
			let tokenData: {
				access_token?: string;
				refresh_token?: string;
				expires_in?: number;
				scope?: string;
			} | null = null;

			while (ctrl.now() < pending.expiresAt) {
				if (ctx.signal.aborted) {
					throw hotbedError(ErrorCode.Internal, "login canceled");
				}
				const form = new URLSearchParams({
					client_id: pending.clientId,
					device_code: pending.deviceCode,
					grant_type: "urn:ietf:params:oauth:grant-type:device_code",
				});
				const res = await fetch(`${oauthBase}/oauth2/token`, {
					method: "POST",
					headers: {
						Accept: "application/json",
						"Content-Type": "application/x-www-form-urlencoded",
					},
					body: form.toString(),
				});
				const data = await readJsonObject<{
					access_token?: string;
					refresh_token?: string;
					expires_in?: number;
					scope?: string;
					error?: string;
					error_description?: string;
				}>(res, "poll Cloudflare OAuth device flow", ErrorCode.NotAuthorized);
				if (data.access_token) {
					tokenData = data;
					break;
				}
				if (data.error === "authorization_pending") {
					await new Promise((r) => setTimeout(r, intervalMs));
					continue;
				}
				if (data.error === "slow_down") {
					intervalMs += 5000;
					await new Promise((r) => setTimeout(r, intervalMs));
					continue;
				}
				deletePendingLogin(loginId, ctrl.now());
				throw hotbedError(
					ErrorCode.NotAuthorized,
					data.error_description || data.error || "Cloudflare OAuth device flow failed",
				);
			}

			deletePendingLogin(loginId, ctrl.now());

			if (!tokenData?.access_token) {
				throw hotbedError(ErrorCode.NotAuthorized, "Cloudflare OAuth login expired");
			}

			const apiBase = cloudflareAPIBase(pending.apiUrl);
			const profile = await fetchProfileMetadata(
				apiBase,
				tokenData.access_token,
				pending.accountId,
			);
			const nowMs = ctrl.now();
			const exp = tokenData.expires_in ? nowMs + tokenData.expires_in * 1000 : 0;
			const scopes = tokenData.scope
				? tokenData.scope.split(/\s+/).filter(Boolean)
				: pending.scopes;

			const cred = create(CloudflareCredentialSchema, {
				name: pending.name,
				accountId: profile.accountId,
				accountName: profile.accountName,
				email: profile.email,
				apiUrl: pending.apiUrl,
				oauthUrl: pending.oauthUrl,
				refreshable: Boolean(tokenData.refresh_token),
				expiresAt: BigInt(exp),
				updatedAt: BigInt(nowMs),
				updatedBy: caller.hostname,
			});
			ctrl.store.cloudflareCredentials.put(cred, {
				token: tokenData.access_token,
				refreshToken: tokenData.refresh_token,
				clientId: pending.clientId,
				tokenExpiresAt: exp,
				scopes,
			});
			return cred;
		},

		putCloudflareCredential(req, ctx) {
			const caller = getCaller(ctx.values);
			if (!isOrgAdminCaller(caller)) {
				throw hotbedError(
					ErrorCode.NotAuthorized,
					"only organization admins may manage organization Cloudflare credentials",
				);
			}
			const name = req.name.trim() || "cloudflare";
			if (!REPO_ID_RE.test(name)) {
				throw hotbedError(
					ErrorCode.InvalidArgs,
					`credential name "${req.name}" must be lowercase letters, digits and dashes`,
				);
			}
			const apiUrl = validateOptionalURL(req.apiUrl, "api_url");
			const token = req.token.trim();
			if (!token) {
				throw hotbedError(
					ErrorCode.InvalidArgs,
					"token is required (--token or --token-file -)",
				).withSuggestion(
					"use `hotbed auth cf login` for interactive OAuth login, or `printf '%s' \"$TOKEN\" | hotbed auth cf set cloudflare --token-file - --account-id <ID>`",
				);
			}
			if (/[\r\n\0]/.test(token)) {
				throw hotbedError(
					ErrorCode.InvalidArgs,
					"token must be a single line with no control characters",
				);
			}
			const cred = create(CloudflareCredentialSchema, {
				name,
				accountId: req.accountId.trim(),
				accountName: req.accountName.trim(),
				email: req.email.trim(),
				apiUrl,
				updatedAt: BigInt(ctrl.now()),
				updatedBy: caller.hostname,
			});
			ctrl.store.cloudflareCredentials.put(cred, { token });
			return cred;
		},

		listCloudflareCredentials() {
			return create(ListCloudflareCredentialsResponseSchema, {
				credentials: ctrl.store.cloudflareCredentials.list(),
			});
		},

		deleteCloudflareCredential(req, ctx) {
			const caller = getCaller(ctx.values);
			if (!isOrgAdminCaller(caller)) {
				throw hotbedError(
					ErrorCode.NotAuthorized,
					"only organization admins may manage organization Cloudflare credentials",
				);
			}
			const name = req.name.trim();
			if (!name) throw hotbedError(ErrorCode.InvalidArgs, "credential name is required");
			if (!ctrl.store.cloudflareCredentials.delete(name)) {
				throw hotbedError(ErrorCode.NotFound, `no Cloudflare credential "${name}"`).withSuggestion(
					"hotbed auth cf ls",
				);
			}
			return create(DeleteCloudflareCredentialResponseSchema, { name });
		},

		async proxyCloudflareAPI(req) {
			const path = req.path.trim();
			if (!path.startsWith("/") || path.startsWith("//") || path.includes("://")) {
				throw hotbedError(
					ErrorCode.InvalidArgs,
					`Cloudflare API path "${req.path}" must start with a single / (e.g. /accounts or /user/tokens/verify)`,
				);
			}
			const method = (req.method.trim() || (req.body ? "POST" : "GET")).toUpperCase();
			if (!["GET", "HEAD", "POST", "PUT", "PATCH", "DELETE"].includes(method)) {
				throw hotbedError(ErrorCode.InvalidArgs, `unsupported HTTP method "${method}"`);
			}
			const stored = resolveCredential(req.credential);
			const { token } = await freshToken(stored);

			const target = `${cloudflareAPIBase(stored.cred.apiUrl)}${path}`;
			const headers = new Headers();
			let hasAccept = false;
			let hasContentType = false;
			for (const h of req.headers) {
				const colon = h.indexOf(":");
				if (colon < 0) {
					throw hotbedError(ErrorCode.InvalidArgs, `header "${h}" must be "Key: Value"`);
				}
				const k = h.slice(0, colon).trim();
				const v = h.slice(colon + 1).trim();
				const low = k.toLowerCase();
				if (!low || ["authorization", "cookie", "host", "content-length"].includes(low)) continue;
				if (low === "accept") hasAccept = true;
				if (low === "content-type") hasContentType = true;
				headers.append(k, v);
			}
			if (!hasAccept) headers.set("Accept", "application/json");
			if (!hasContentType && req.body) headers.set("Content-Type", "application/json");
			headers.set("Authorization", `Bearer ${token}`);
			headers.set("User-Agent", "hotbed-cf-controller");

			const resp = await fetch(target, {
				method,
				headers,
				body: req.body && method !== "GET" && method !== "HEAD" ? req.body : undefined,
			});
			const capped = await readBodyCapped(resp, MAX_PROXY_RESPONSE_BYTES);
			const outHeaders: string[] = [];
			resp.headers.forEach((v, k) => {
				const low = k.toLowerCase();
				if (low === "set-cookie" || low === "authorization") return;
				outHeaders.push(`${k}: ${v}`);
			});
			outHeaders.sort();
			return create(ProxyCloudflareAPIResponseSchema, {
				statusCode: resp.status,
				headers: outHeaders,
				body: new TextDecoder().decode(capped),
			});
		},
	};

	async function handleHTTPProxy(request: Request, caller: CallerIdentity): Promise<Response> {
		const method = request.method.toUpperCase();
		if (caller.orgRole === "viewer" && method !== "GET" && method !== "HEAD") {
			return Response.json(
				{
					success: false,
					errors: [
						{
							code: 403,
							message: "viewer role is read-only and cannot mutate Cloudflare resources",
						},
					],
					messages: [],
					result: null,
				},
				{ status: 403 },
			);
		}

		const url = new URL(request.url);
		const subpath = url.pathname.slice("/cf-api".length);
		if (!subpath.startsWith("/") || subpath.startsWith("//") || subpath.includes("://")) {
			return Response.json(
				{
					success: false,
					errors: [{ code: 400, message: `invalid Cloudflare API proxy path "${subpath}"` }],
					messages: [],
					result: null,
				},
				{ status: 400 },
			);
		}

		const credName = (request.headers.get("X-Hotbed-Cloudflare-Credential") ?? "").trim();
		let stored: StoredCloudflareCredential;
		let token: string;
		try {
			stored = resolveCredential(credName);
			({ token } = await freshToken(stored));
		} catch (err) {
			const msg = err instanceof Error ? err.message : String(err);
			const status = msg.includes("no Cloudflare credential") ? 404 : 401;
			return Response.json(
				{
					success: false,
					errors: [{ code: status, message: `hotbed-cf-auth: ${msg}` }],
					messages: [],
					result: null,
				},
				{ status },
			);
		}

		const target = `${cloudflareAPIBase(stored.cred.apiUrl)}${subpath}${url.search}`;
		const outHeaders = new Headers();
		request.headers.forEach((v, k) => {
			const low = k.toLowerCase();
			if (
				HOP_BY_HOP_HEADERS.has(low) ||
				low === "host" ||
				low === "authorization" ||
				low === "cookie" ||
				low === "content-length" ||
				low.startsWith("x-hotbed-")
			) {
				return;
			}
			outHeaders.append(k, v);
		});
		outHeaders.set("Authorization", `Bearer ${token}`);
		if (!outHeaders.has("User-Agent")) {
			outHeaders.set("User-Agent", "hotbed-cf-controller");
		}

		const upstream = await fetch(target, {
			method,
			headers: outHeaders,
			body: method === "GET" || method === "HEAD" ? undefined : request.body,
		});

		const respHeaders = new Headers();
		upstream.headers.forEach((v, k) => {
			const low = k.toLowerCase();
			if (
				HOP_BY_HOP_HEADERS.has(low) ||
				low === "set-cookie" ||
				low === "authorization" ||
				low === "content-encoding" ||
				low === "content-length"
			) {
				return;
			}
			respHeaders.append(k, v);
		});
		return new Response(method === "HEAD" ? null : upstream.body, {
			status: upstream.status,
			statusText: upstream.statusText,
			headers: respHeaders,
		});
	}

	function status(): CloudflareAuthStatus {
		const stored = ctrl.store.cloudflareCredentials.resolve();
		if (!stored) {
			return create(CloudflareAuthStatusSchema, { configured: false });
		}
		return create(CloudflareAuthStatusSchema, {
			configured: true,
			credential: stored.cred.name,
			accountId: stored.cred.accountId,
			accountName: stored.cred.accountName,
		});
	}

	return { impl, handleHTTPProxy, status };
}
