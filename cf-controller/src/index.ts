import { sandboxRoute } from "./sandbox-route.ts";
import { WELL_KNOWN_BOUNCER_PATH } from "@bouncer/client";
import { handleAdminAgentRoute } from "./admin-agent-routes.ts";
import { handleArtifactWriteRoute } from "./artifacts.ts";
import { stripInternalAuthHeaders } from "./auth.ts";
import { canonicalBouncerOrigin } from "./bouncer.ts";
import { servePublicBuildAsset } from "./builds.ts";
import { handleCIArtifactRoute, handleCICacheRoute } from "./ci-artifacts-route.ts";
import { handleFalsimArtifactRoute, sweepFalsimStagingObjects } from "./falsim-artifacts-route.ts";
import { type CellMessage, collectCells, sweepBucket } from "./collector.ts";
import { CommandDO } from "./command-do.ts";
import {
	ControllerDO,
	type ControllerEnv,
	type EdgeAuthRequestInfo,
	type EdgeErrorResponseDTO,
} from "./controller-do.ts";
import {
	connectErrorResponse,
	ErrorCode,
	fromUnknownError,
	hotbedError,
	isRetryableDurableObjectError,
} from "./errors.ts";
import { handleGcRoute } from "./gc.ts";
import { sweepCIObjects } from "./ci-gc.ts";
import { doNameForOrg, isValidOrgId } from "./orgs.ts";
import { TenantRegistryDO } from "./tenant-registry-do.ts";
import { WorkerDO } from "./worker-do.ts";
import {
	INTERNAL_TUNNEL_AUTHORIZED_HEADER,
	INTERNAL_TUNNEL_CONNECTED_AT_HEADER,
	INTERNAL_TUNNEL_CONTROLLER_DO_HEADER,
	INTERNAL_TUNNEL_HOST_HEADER,
	INTERNAL_TUNNEL_NODE_ID_HEADER,
	INTERNAL_TUNNEL_RECONNECT_WAIT_MS_HEADER,
	WorkerTunnelDO,
	workerTunnelDoName,
} from "./worker-tunnel-do.ts";
import { handleWorkerSetupScript } from "./worker-setup-script.ts";
import { resolveUiMode, withVary } from "./mobile-web.ts";
import { handleUniversalLinksRoute } from "./universal-links.ts";
import {
	attachInternalAuth,
	buildInternalAuthHeaders,
	type EdgeAuthResult,
	edgeCaller,
	handleAuthRoute,
	resolveEdgeRouting,
	withSetCookie,
} from "./auth-routes.ts";

export { CommandDO, ControllerDO, TenantRegistryDO, WorkerDO, WorkerTunnelDO };

const DO_PREFIXES = [
	"/hotbed.v1.",
	"/ws/",
	"/proxy/",
	"/cf-api/",
	"/builds/",
	"/artifacts/",
	"/admin/",
	"/board/attachments/",
	"/sync-bundles/",
];

const STATIC_ASSET_EXT_RE =
	/\.(?:js|mjs|cjs|css|map|svg|png|jpe?g|gif|webp|avif|ico|woff2?|ttf|otf|eot|json|txt|xml|webmanifest|wasm)$/i;

function isControllerRoute(pathname: string, testHarness: boolean): boolean {
	if (pathname === "/healthz" || pathname === "/mcp") return true;
	if (testHarness && pathname.startsWith("/__test/")) return true;
	return DO_PREFIXES.some((p) => pathname.startsWith(p));
}

function acceptsHtml(req: Request): boolean {
	const accept = (req.headers.get("Accept") ?? "").toLowerCase();
	return accept.includes("text/html") || accept.includes("*/*");
}

function isSpaFallbackCandidate(request: Request, pathname: string): boolean {
	if (request.method !== "GET" && request.method !== "HEAD") return false;
	if (pathname.startsWith("/assets/") || pathname.startsWith("/_expo/")) return false;
	if (STATIC_ASSET_EXT_RE.test(pathname)) return false;
	return true;
}

/**
 * Redirects browser GET/HEAD navigations that hit a non-canonical host (such as
 * `*.workers.dev`) to `BOUNCER_ORIGIN` so Bouncer session/state cookies always
 * live on the canonical custom domain and never trigger an `invalid_state` loop
 * (#20754).
 */
function canonicalBrowserRedirect(request: Request, url: URL, env: ControllerEnv): Response | null {
	if (request.method !== "GET" && request.method !== "HEAD") return null;
	if (request.headers.has("Authorization")) return null;
	const canonical = canonicalBouncerOrigin(env);
	if (!canonical || url.origin === canonical) return null;
	return Response.redirect(`${canonical}${url.pathname}${url.search}`, 302);
}

const UI_VARY_HEADERS = ["User-Agent", "Sec-CH-UA-Mobile", "Cookie"] as const;

/**
 * Public documentation routes and the static bundle assets needed to render
 * them without signing in. Every API route and every other cockpit route
 * remains authenticated below.
 */
function isPublicDocsAsset(request: Request, pathname: string): boolean {
	if (request.method !== "GET" && request.method !== "HEAD") return false;
	return (
		pathname === "/docs" ||
		pathname.startsWith("/docs/") ||
		pathname.startsWith("/assets/") ||
		pathname === "/favicon.svg" ||
		pathname === "/favicon.ico"
	);
}

async function fetchMobileIndexAsset(
	assets: Fetcher,
	request: Request,
	url: URL,
): Promise<Response | null> {
	const mobileRoot = new URL("/mobile/", url);
	const rootRes = await assets.fetch(new Request(mobileRoot.toString(), request));
	if (rootRes.status !== 404) {
		return rootRes;
	}
	const mobileIndex = new URL("/mobile/index.html", url);
	const indexRes = await assets.fetch(new Request(mobileIndex.toString(), request));
	if (indexRes.status !== 404) {
		return indexRes;
	}
	return null;
}

/**
 * Fetches static assets with SPA deep-link fallback.
 *
 * Cloudflare Workers Static Assets defaults to `html_handling: "auto-trailing-slash"`,
 * which responds to `/index.html` with a `307 Temporary Redirect` to `/`. Fetching `/`
 * directly returns `200 OK` with `index.html` so deep links stay at their requested URL
 * instead of redirecting browsers back to the root `/` page.
 *
 * When `preferMobile` is true and the request is an SPA navigation, serves the bundled
 * React Native Web shell from `/mobile/` (falling back to desktop `/` if mobile assets
 * are not bundled in the current environment).
 */
async function fetchCockpitAsset(
	assets: Fetcher,
	request: Request,
	url: URL,
	preferMobile = false,
): Promise<Response> {
	const isSpaNav = isSpaFallbackCandidate(request, url.pathname);
	if (preferMobile && isSpaNav) {
		const mobileRes = await fetchMobileIndexAsset(assets, request, url);
		if (mobileRes) {
			return withVary(mobileRes, UI_VARY_HEADERS);
		}
	}

	const assetRes = await assets.fetch(request);
	if (assetRes.status !== 404 || !isSpaNav) {
		return isSpaNav ? withVary(assetRes, UI_VARY_HEADERS) : assetRes;
	}
	const rootUrl = new URL("/", url);
	const rootRes = await assets.fetch(new Request(rootUrl.toString(), request));
	if (rootRes.status !== 404) {
		return withVary(rootRes, UI_VARY_HEADERS);
	}
	// Fallback for environments configured with html_handling: "none".
	const indexUrl = new URL("/index.html", url);
	const indexRes = await assets.fetch(new Request(indexUrl.toString(), request));
	return withVary(indexRes, UI_VARY_HEADERS);
}

function sanitizeIncomingRequest(request: Request): Request {
	let hasInternal = false;
	for (const key of request.headers.keys()) {
		if (key.toLowerCase().startsWith("x-hotbed-internal-")) {
			hasInternal = true;
			break;
		}
	}
	if (!hasInternal) return request;
	const headers = new Headers(request.headers);
	stripInternalAuthHeaders(headers);
	return new Request(request, { headers });
}

function stripRequestSignal(req: Request): Request {
	return new Request(req.url, {
		method: req.method,
		headers: req.headers,
		body: req.method === "GET" || req.method === "HEAD" ? undefined : req.body,
		redirect: req.redirect,
	});
}

function extractAuthRequestInfo(req: Request, routing: EdgeAuthResult): EdgeAuthRequestInfo {
	// Build headers directly without `new Request(req, ...)` so `req.body` stays undisturbed
	// for `/proxy/*` forwarding to WorkerTunnelDO.
	return {
		url: req.url,
		method: req.method,
		headers: [...buildInternalAuthHeaders(req, routing).entries()],
	};
}

function responseFromErrorDTO(dto: EdgeErrorResponseDTO): Response {
	const headers = new Headers();
	if (dto.contentType) headers.set("Content-Type", dto.contentType);
	return new Response(dto.body, { status: dto.status, headers });
}

function buildTunnelRequest(
	request: Request,
	extraHeaders: Record<string, string>,
	stripSignal: boolean,
): Request {
	const headers = new Headers(request.headers);
	for (const [k, v] of Object.entries(extraHeaders)) {
		headers.set(k, v);
	}
	if (!stripSignal) {
		return new Request(request, { headers });
	}
	return new Request(request.url, {
		method: request.method,
		headers,
		body: request.method === "GET" || request.method === "HEAD" ? undefined : request.body,
		redirect: request.redirect,
	});
}

const MAX_GITHUB_WEBHOOK_BYTES = 5 * 1024 * 1024;
const WEBHOOK_ID_RE = /^[a-zA-Z0-9._-]{4,64}$/;

async function handleGitHubWebhookRoute(
	request: Request,
	url: URL,
	env: ControllerEnv,
	testHarness: boolean,
): Promise<Response> {
	if (request.method !== "POST") {
		return Response.json({ ok: false, error: "method not allowed" }, { status: 405 });
	}
	const rest = url.pathname.slice("/webhooks/github/".length);
	const parts = rest.split("/").filter(Boolean);
	if (parts.length !== 2) {
		return Response.json(
			{ ok: false, error: "expected /webhooks/github/{org}/{webhookId}" },
			{ status: 404 },
		);
	}
	const orgSegment = decodeURIComponent(parts[0]);
	const webhookId = decodeURIComponent(parts[1]);
	if (!WEBHOOK_ID_RE.test(webhookId)) {
		return Response.json({ ok: false, error: "invalid webhook id" }, { status: 400 });
	}
	let doName: string;
	if (testHarness) {
		const testOverride = (
			request.headers.get("X-Hotbed-Test-DO") ??
			url.searchParams.get("__do") ??
			""
		).trim();
		if (testOverride) {
			doName = testOverride;
		} else if (orgSegment === "default") {
			doName = "default";
		} else if (isValidOrgId(orgSegment)) {
			doName = doNameForOrg(orgSegment, env);
		} else {
			return Response.json({ ok: false, error: "invalid organization segment" }, { status: 400 });
		}
	} else if (orgSegment === "default") {
		doName = "default";
	} else if (isValidOrgId(orgSegment)) {
		doName = doNameForOrg(orgSegment, env);
	} else {
		return Response.json({ ok: false, error: "invalid organization segment" }, { status: 400 });
	}

	const rawBuf = await request.arrayBuffer();
	if (rawBuf.byteLength > MAX_GITHUB_WEBHOOK_BYTES) {
		return Response.json({ ok: false, error: "webhook payload too large" }, { status: 413 });
	}
	const body = new TextDecoder().decode(rawBuf);
	const res = await env.CONTROLLER.getByName(doName).handleGitHubWebhook(webhookId, {
		event: request.headers.get("X-GitHub-Event") ?? "",
		deliveryId: request.headers.get("X-GitHub-Delivery") ?? "",
		signature256: request.headers.get("X-Hub-Signature-256") ?? "",
		body,
		origin: url.origin,
	});
	return new Response(res.bodyJson, {
		status: res.status,
		headers: { "Content-Type": "application/json" },
	});
}

export default {
	async fetch(rawRequest: Request, env: ControllerEnv, ctx?: ExecutionContext): Promise<Response> {
		// Strip any untrusted client-supplied X-Hotbed-Internal-* headers before routing.
		const request = sanitizeIncomingRequest(rawRequest);
		const url = new URL(request.url);
		const testHarness = env.TEST_HARNESS === "1";

		if (url.pathname.startsWith("/v1/sandboxes/")) return sandboxRoute(request, url, env);
		// 1. Local test harness control endpoints bypass auth routing.
		if (testHarness && url.pathname.startsWith("/__test/")) {
			const doName =
				(request.headers.get("X-Hotbed-Test-DO") ?? url.searchParams.get("__do") ?? "").trim() ||
				"default";
			return env.CONTROLLER.getByName(doName).handleHttpRequest(stripRequestSignal(request));
		}

		// 1.5. Public worker setup bootstrap script (`curl -fsSL <origin>/worker-setup.sh | sudo bash`),
		// its edge-served R2 binary downloads (`/builds/public/{build}/{asset}`), and
		// mobile Universal Links metadata (`/.well-known/apple-app-site-association`).
		const universalLinksRes = handleUniversalLinksRoute(request, url, env);
		if (universalLinksRes) return universalLinksRes;
		if (url.pathname === "/worker-setup.sh") {
			return handleWorkerSetupScript(request, url, env);
		}
		if (url.pathname.startsWith("/builds/public/")) {
			const parts = url.pathname.slice("/builds/public/".length).split("/");
			if (parts.length !== 2 || !/^\d+$/.test(parts[0]) || !parts[1]) {
				return new Response("Not Found", { status: 404 });
			}
			return servePublicBuildAsset(Number(parts[0]), parts[1], env, request.method);
		}

		// 2. Sign-in (Bouncer's routes and /.well-known/bouncer.json), who-am-I, and
		// organization management.
		if (
			url.pathname === "/auth/login" ||
			url.pathname === "/auth/orgs" ||
			url.pathname === "/auth/callback"
		) {
			const redir = canonicalBrowserRedirect(request, url, env);
			if (redir) return redir;
		}
		if (url.pathname.startsWith("/auth/") || url.pathname === WELL_KNOWN_BOUNCER_PATH) {
			const authRes = await handleAuthRoute(request, url, env);
			if (authRes) return authRes;
		}

		// 2.5. CladeFS garbage-collector proxy routes for the Cockpit Cluster page.
		if (url.pathname.startsWith("/api/gc/")) {
			const gcRes = await handleGcRoute(request, url, env);
			if (gcRes) return gcRes;
		}

		// 2.6. Admin Explorer (org-scoped read-only DO SQL/schema, health, and tenant GC routes).
		if (url.pathname.startsWith("/api/admin-agent/")) {
			const adminRes = await handleAdminAgentRoute(request, url, env);
			if (adminRes) return adminRes;
		}

		// 2.7. Admin-authenticated R2 managed artifact uploads (single PUT + multipart).
		if (url.pathname.startsWith("/artifacts/")) {
			const artWriteRes = await handleArtifactWriteRoute(request, url, env);
			if (artWriteRes) return artWriteRes;
		}

		// 2.8. Run-scoped HMAC-authenticated cross-job CI artifact transfer (/ci-artifacts/...)
		// and project/trust-scoped CI actions/cache (/ci-cache/...).
		if (url.pathname.startsWith("/ci-artifacts/")) {
			const ciArtRes = await handleCIArtifactRoute(request, url, env);
			if (ciArtRes) return ciArtRes;
		}
		if (url.pathname.startsWith("/ci-cache/")) {
			const ciCacheRes = await handleCICacheRoute(request, url, env);
			if (ciCacheRes) return ciCacheRes;
		}
		if (url.pathname.startsWith("/falsim-artifacts/")) {
			const falsimArtRes = await handleFalsimArtifactRoute(request, url, env);
			if (falsimArtRes) return falsimArtRes;
		}

		// 2.9. HMAC-SHA256 authenticated GitHub CI webhooks (/webhooks/github/{org}/{webhookId}).
		if (url.pathname.startsWith("/webhooks/github/")) {
			return handleGitHubWebhookRoute(request, url, env, testHarness);
		}

		// 3. Controller API, worker WebSocket tunnel, build downloads, admin endpoints, /healthz.
		if (isControllerRoute(url.pathname, testHarness)) {
			// /healthz is unauthenticated: never route it to an arbitrary org DO based on an
			// unverified Bearer hbu_<org>.* prefix (which would leak that org's clusterId/orgId).
			const allowUnverifiedScopedRouting = url.pathname !== "/healthz";
			let routing;
			try {
				routing = await resolveEdgeRouting(request, url, env, {
					allowUnverifiedScopedRouting,
				});
			} catch (err) {
				const he = fromUnknownError(err);
				if (url.pathname.startsWith("/hotbed.v1.")) {
					return connectErrorResponse(he);
				}
				return Response.json(he.toJSON(), { status: 403 });
			}
			if (routing.needsOrgSelection) {
				const he = fromUnknownError(
					new Error("no active organization selected; choose or create an organization first"),
				);
				const res = url.pathname.startsWith("/hotbed.v1.")
					? connectErrorResponse(he)
					: Response.json(he.toJSON(), { status: 403 });
				return withSetCookie(res, routing.setCookie);
			}
			const stub = env.CONTROLLER.getByName(routing.doName);
			if (url.pathname === "/healthz" && request.method === "GET") {
				const health = await stub.getHealth();
				return withSetCookie(Response.json(health), routing.setCookie);
			}
			// Worker tunnel (/ws/worker), workspace port proxy (/proxy/*), and byte pipes
			// (/ws/pipe) terminate on each worker's dedicated lightweight WorkerTunnelDO so
			// interactive terminal frames never share ControllerDO's event loop or SQLite.
			if (url.pathname === "/ws/worker") {
				if ((request.headers.get("Upgrade") ?? "").toLowerCase() !== "websocket") {
					return withSetCookie(
						new Response("Expected Upgrade: websocket", { status: 426 }),
						routing.setCookie,
					);
				}
				const auth = await stub.authorizeWorkerTunnel(extractAuthRequestInfo(request, routing));
				if (!auth.ok) {
					return withSetCookie(responseFromErrorDTO(auth), routing.setCookie);
				}
				const tunnelStub = env.WORKER_TUNNEL.getByName(
					workerTunnelDoName(auth.clusterId, auth.nodeId),
				);
				const tunnelReq = buildTunnelRequest(
					request,
					{
						[INTERNAL_TUNNEL_AUTHORIZED_HEADER]: "1",
						[INTERNAL_TUNNEL_NODE_ID_HEADER]: auth.nodeId,
						[INTERNAL_TUNNEL_HOST_HEADER]: auth.hostname,
						[INTERNAL_TUNNEL_CONTROLLER_DO_HEADER]: routing.doName,
						[INTERNAL_TUNNEL_CONNECTED_AT_HEADER]: String(auth.connectedAt),
					},
					false,
				);
				return withSetCookie(await tunnelStub.fetch(tunnelReq), routing.setCookie);
			}

			if (url.pathname.startsWith("/proxy/")) {
				const target = await stub.resolveProxyTarget(extractAuthRequestInfo(request, routing));
				if (!target.ok) {
					return withSetCookie(responseFromErrorDTO(target), routing.setCookie);
				}
				const isProxyWs = (request.headers.get("Upgrade") ?? "").toLowerCase() === "websocket";
				const tunnelStub = env.WORKER_TUNNEL.getByName(
					workerTunnelDoName(target.clusterId, target.nodeId),
				);
				const tunnelReq = buildTunnelRequest(
					request,
					{
						[INTERNAL_TUNNEL_AUTHORIZED_HEADER]: "1",
						[INTERNAL_TUNNEL_NODE_ID_HEADER]: target.nodeId,
						[INTERNAL_TUNNEL_HOST_HEADER]: target.host,
						[INTERNAL_TUNNEL_RECONNECT_WAIT_MS_HEADER]: String(target.reconnectWaitMs),
					},
					!isProxyWs,
				);
				const res = isProxyWs
					? await tunnelStub.fetch(tunnelReq)
					: await tunnelStub.handleProxyHttpRequest(tunnelReq);
				return withSetCookie(res, routing.setCookie);
			}

			if (url.pathname === "/ws/pipe") {
				if ((request.headers.get("Upgrade") ?? "").toLowerCase() !== "websocket") {
					return withSetCookie(
						new Response("Expected Upgrade: websocket", { status: 426 }),
						routing.setCookie,
					);
				}
				const target = await stub.resolvePipeTarget(extractAuthRequestInfo(request, routing));
				if (!target.ok) {
					return withSetCookie(responseFromErrorDTO(target), routing.setCookie);
				}
				const tunnelStub = env.WORKER_TUNNEL.getByName(
					workerTunnelDoName(target.clusterId, target.nodeId),
				);
				const tunnelReq = buildTunnelRequest(
					request,
					{
						[INTERNAL_TUNNEL_AUTHORIZED_HEADER]: "1",
						[INTERNAL_TUNNEL_NODE_ID_HEADER]: target.nodeId,
						[INTERNAL_TUNNEL_HOST_HEADER]: target.host,
						[INTERNAL_TUNNEL_RECONNECT_WAIT_MS_HEADER]: String(target.reconnectWaitMs),
					},
					false,
				);
				return withSetCookie(await tunnelStub.fetch(tunnelReq), routing.setCookie);
			}

			// WebSocket upgrades (status 101 with webSocket pair) must use stub.fetch()
			// per Cloudflare Workers runtime; all other routes use typed Workers RPC.
			// Because Workers RPC cannot transfer request.signal across DO boundaries
			// (stripRequestSignal), forward client disconnect on ConnectRPC calls via
			// cancelHttpRequest so long-running RPCs like Sync abort promptly.
			const canonicalOrigin = canonicalBouncerOrigin(env);
			const fwd = attachInternalAuth(request, routing, canonicalOrigin);
			const isWsUpgrade = url.pathname === "/ws/questions";
			const edgeSignal = rawRequest.signal;
			const cancelId =
				!isWsUpgrade && url.pathname.startsWith("/hotbed.v1.") && edgeSignal
					? crypto.randomUUID()
					: undefined;
			const onEdgeAbort = cancelId
				? () => {
						const p = Promise.resolve()
							.then(() => stub.cancelHttpRequest(cancelId))
							.catch(() => {});
						if (ctx) {
							ctx.waitUntil(p);
						}
					}
				: undefined;
			if (cancelId && onEdgeAbort) {
				if (edgeSignal.aborted) {
					return withSetCookie(
						connectErrorResponse(hotbedError(ErrorCode.Internal, "request canceled")),
						routing.setCookie,
					);
				}
				edgeSignal.addEventListener("abort", onEdgeAbort, { once: true });
			}
			let res: Response;
			try {
				res = isWsUpgrade
					? await stub.fetch(fwd)
					: await stub.handleHttpRequest(stripRequestSignal(fwd), cancelId);
			} catch (err) {
				if (url.pathname.startsWith("/hotbed.v1.") && isRetryableDurableObjectError(err)) {
					const msg = err instanceof Error ? err.message : String(err);
					console.warn("ControllerDO transient RPC error:", url.pathname, msg);
					return withSetCookie(
						connectErrorResponse(
							hotbedError(ErrorCode.ControllerUnreachable, `controller restarted: ${msg}`, {
								retryable: true,
							}),
						),
						routing.setCookie,
					);
				}
				console.error("ControllerDO unexpected RPC error:", url.pathname, err);
				throw err;
			} finally {
				if (edgeSignal && onEdgeAbort) {
					edgeSignal.removeEventListener("abort", onEdgeAbort);
				}
			}
			if (canonicalOrigin && res.status !== 101 && !res.headers.has("Hotbed-Origin")) {
				const headers = new Headers(res.headers);
				headers.set("Hotbed-Origin", canonicalOrigin);
				res = new Response(res.body, {
					status: res.status,
					statusText: res.statusText,
					headers,
				});
			}
			return withSetCookie(res, routing.setCookie);
		}

		// 3.4. Canonicalize non-canonical browser Cockpit/docs requests (e.g.
		// *.workers.dev) to BOUNCER_ORIGIN before auth or asset serving (#20754).
		if (isSpaFallbackCandidate(request, url.pathname) || acceptsHtml(request)) {
			const redir = canonicalBrowserRedirect(request, url, env);
			if (redir) return redir;
		}

		// 3.5. Public documentation (/docs) and static bundle assets (/assets/*, favicon)
		// render without requiring sign-in or waking ControllerDO.
		if (env.ASSETS && isPublicDocsAsset(request, url.pathname)) {
			return fetchCockpitAsset(env.ASSETS, request, url);
		}

		// 4. Gate Cockpit UI static assets at the edge without waking ControllerDO.
		let authed = false;
		let needsOrgSelection = false;
		let setCookie: string[] = [];
		try {
			const routing = await resolveEdgeRouting(request, url, env, {
				allowTopLevelNavigate: true,
			});
			setCookie = routing.setCookie;
			needsOrgSelection = Boolean(routing.needsOrgSelection);
			if (!needsOrgSelection) {
				const caller = await edgeCaller(request, env, routing, { allowTopLevelNavigate: true });
				authed = caller.role === "owner";
			}
		} catch {
			authed = false;
		}

		if (needsOrgSelection) {
			if (request.method === "GET" && acceptsHtml(request)) {
				const orgsUrl = new URL("/auth/orgs", url);
				if (url.pathname !== "/" || url.search) {
					orgsUrl.searchParams.set("return_to", `${url.pathname}${url.search}`);
				}
				const res = Response.redirect(orgsUrl.toString(), 302);
				return withSetCookie(res, setCookie);
			}
			return withSetCookie(
				new Response("Organization selection required", { status: 403 }),
				setCookie,
			);
		}

		if (!authed) {
			// setCookie clears a Bouncer session that has ended.
			if (request.method === "GET" && acceptsHtml(request)) {
				const loginUrl = new URL("/auth/login", url);
				if (url.pathname !== "/" || url.search) {
					loginUrl.searchParams.set("return_to", `${url.pathname}${url.search}`);
				}
				return withSetCookie(Response.redirect(loginUrl.toString(), 302), setCookie);
			}
			return withSetCookie(new Response("Authentication required", { status: 401 }), setCookie);
		}

		if (env.ASSETS) {
			const uiDecision = resolveUiMode(request, url);
			const assetRes = await fetchCockpitAsset(
				env.ASSETS,
				request,
				url,
				uiDecision.mode === "mobile",
			);
			const cookies = uiDecision.setCookie ? [...setCookie, uiDecision.setCookie] : setCookie;
			return withSetCookie(assetRes, cookies);
		}

		return withSetCookie(
			Response.json({
				service: "hotbed-controller",
				runtime: "cloudflare-workers-durable-object",
				hint: "Cockpit static assets are not bundled; API is served at /hotbed.v1.* and worker tunnel at /ws/worker.",
			}),
			setCookie,
		);
	},

	// The controller's only cron trigger: the bucket collector's sweep (collector.ts)
	// and CI R2 object TTL cleanup.
	async scheduled(_controller: ScheduledController, env: ControllerEnv): Promise<void> {
		const paused = await env.CONTROLLER.getByName("default").isGcSweepPaused();
		if (paused) {
			console.warn("cladefs bucket GC sweep skipped: gc_sweep_paused is set");
		} else {
			await sweepBucket(env);
		}
		await sweepCIObjects(env.GC_BUCKET);
		await sweepFalsimStagingObjects(env.GC_BUCKET);
	},

	// The only queue the controller consumes: the sweep's, a cell a message.
	async queue(batch: MessageBatch<CellMessage>, env: ControllerEnv): Promise<void> {
		await collectCells(batch, env);
	},
} satisfies ExportedHandler<ControllerEnv, CellMessage>;
