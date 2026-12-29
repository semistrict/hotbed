// iOS Universal Links (Apple App Site Association) and Android App Links
// served unauthenticated at /.well-known/ so mobile OS link verifiers can
// associate https://hotbed.semistrict.com cockpit URLs with the native app.

export interface UniversalLinksEnv {
	/**
	 * Comma-separated Apple App IDs (`<TEAM_ID>.<BUNDLE_ID>`, e.g.
	 * `ABCDE12345.com.semistrict.hotbed`) authorized for iOS Universal Links.
	 */
	IOS_APP_IDS?: string;
	/** Optional comma-separated SHA-256 signing cert fingerprints for Android App Links. */
	ANDROID_APP_PACKAGE?: string;
	ANDROID_SHA256_CERT_FINGERPRINTS?: string;
}

const AASA_PATHS = new Set([
	"/.well-known/apple-app-site-association",
	"/apple-app-site-association",
]);
const ASSETLINKS_PATH = "/.well-known/assetlinks.json";

/**
 * Paths the controller serves for auth, APIs, tunnels, or binary downloads
 * rather than cockpit pages: excluded from iOS Universal Links so Safari/OS
 * browser sign-in (/auth/*) and API calls never bounce back into the app.
 */
const EXCLUDED_COMPONENTS = [
	{ "/": "/auth/*", exclude: true, comment: "Keep Bouncer/owner sign-in flows in the browser" },
	{ "/": "/hotbed.v1.*", exclude: true, comment: "Connect-RPC API endpoints" },
	{ "/": "/ws/*", exclude: true, comment: "WebSocket tunnels and pipes" },
	{ "/": "/proxy/*", exclude: true, comment: "Workspace port proxy" },
	{ "/": "/api/*", exclude: true, comment: "Internal JSON APIs" },
	{ "/": "/admin/*", exclude: true, comment: "Admin endpoints" },
	{ "/": "/builds/*", exclude: true, comment: "Release binary downloads" },
	{ "/": "/artifacts/*", exclude: true, comment: "Managed artifact downloads" },
	{ "/": "/ci-artifacts/*", exclude: true, comment: "CI artifact downloads" },
	{ "/": "/falsim-artifacts/*", exclude: true, comment: "Falsim artifact downloads" },
	{ "/": "/webhooks/*", exclude: true, comment: "Webhook receivers" },
	{ "/": "/board/attachments/*", exclude: true, comment: "Board file attachments" },
	{ "/": "/assets/*", exclude: true, comment: "Static JS/CSS bundle assets" },
	{ "/": "/.well-known/*", exclude: true, comment: "Well-known metadata" },
	{ "/": "/healthz", exclude: true, comment: "Health check" },
	{ "/": "/worker-setup.sh", exclude: true, comment: "Worker bootstrap script" },
];

function parseCsv(raw: string | undefined): string[] {
	return (raw ?? "")
		.split(",")
		.map((s) => s.trim())
		.filter(Boolean);
}

export function buildAppleAppSiteAssociation(appIds: readonly string[]) {
	return {
		applinks: {
			details:
				appIds.length > 0
					? [
							{
								appIDs: [...appIds],
								components: [
									...EXCLUDED_COMPONENTS,
									{ "/": "/*", comment: "Hotbed cockpit views and deep links" },
								],
							},
						]
					: [],
		},
		webcredentials: {
			apps: [...appIds],
		},
	};
}

export function handleUniversalLinksRoute(
	request: Request,
	url: URL,
	env: UniversalLinksEnv,
): Response | null {
	if (request.method !== "GET" && request.method !== "HEAD") return null;

	if (AASA_PATHS.has(url.pathname)) {
		const appIds = parseCsv(env.IOS_APP_IDS);
		const body = JSON.stringify(buildAppleAppSiteAssociation(appIds), null, 2);
		return new Response(request.method === "HEAD" ? null : body, {
			status: 200,
			headers: {
				"Content-Type": "application/json; charset=utf-8",
				"Cache-Control": "public, max-age=3600",
			},
		});
	}

	if (url.pathname === ASSETLINKS_PATH) {
		const fingerprints = parseCsv(env.ANDROID_SHA256_CERT_FINGERPRINTS);
		const pkg =
			(env.ANDROID_APP_PACKAGE ?? "com.semistrict.hotbed").trim() || "com.semistrict.hotbed";
		const payload =
			fingerprints.length > 0
				? [
						{
							relation: ["delegate_permission/common.handle_all_urls"],
							target: {
								namespace: "android_app",
								package_name: pkg,
								sha256_cert_fingerprints: fingerprints,
							},
						},
					]
				: [];
		const body = JSON.stringify(payload, null, 2);
		return new Response(request.method === "HEAD" ? null : body, {
			status: 200,
			headers: {
				"Content-Type": "application/json; charset=utf-8",
				"Cache-Control": "public, max-age=3600",
			},
		});
	}

	return null;
}
