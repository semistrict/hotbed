/**
 * Mobile browser detection and desktop/mobile cockpit selection for the
 * React Native Web build bundled alongside the desktop UI in `env.ASSETS`.
 */

export type CockpitUiMode = "mobile" | "desktop";

export interface UiModeDecision {
	mode: CockpitUiMode;
	setCookie?: string;
}

export const UI_PREF_COOKIE = "hotbed_ui";

const MOBILE_UA_RE =
	/\b(?:iPhone|iPod|BlackBerry|IEMobile|Opera Mini|webOS|Windows Phone)\b|Android.*Mobile/i;
const TABLET_UA_RE = /\biPad\b/i;

function readCookie(cookieHeader: string | null, name: string): string | null {
	if (!cookieHeader) return null;
	for (const part of cookieHeader.split(";")) {
		const idx = part.indexOf("=");
		if (idx <= 0) continue;
		const key = part.slice(0, idx).trim();
		if (key === name) {
			return decodeURIComponent(part.slice(idx + 1).trim());
		}
	}
	return null;
}

function formatPrefCookie(value: string, url: URL, maxAge: number): string {
	const secure = url.protocol === "https:" ? "; Secure" : "";
	return `${UI_PREF_COOKIE}=${value}; Path=/; Max-Age=${maxAge}; SameSite=Lax${secure}`;
}

/**
 * Returns true when the incoming request looks like a phone browser
 * (Client Hint `Sec-CH-UA-Mobile: ?1` or mobile phone User-Agent).
 * Tablets (iPad) and desktop browsers default to the desktop cockpit.
 */
export function isMobileBrowserRequest(request: Request): boolean {
	const chMobile = (request.headers.get("Sec-CH-UA-Mobile") ?? "").trim();
	if (chMobile === "?1") return true;
	if (chMobile === "?0") return false;

	const ua = request.headers.get("User-Agent") ?? "";
	if (!ua || TABLET_UA_RE.test(ua)) return false;
	return MOBILE_UA_RE.test(ua);
}

/**
 * Resolves whether to serve the React Native Web mobile cockpit or the desktop
 * cockpit, honoring explicit `?ui=mobile|desktop|auto` overrides and persisted
 * `hotbed_ui` cookie preferences.
 */
export function resolveUiMode(request: Request, url: URL): UiModeDecision {
	const queryOverride = (url.searchParams.get("ui") ?? "").trim().toLowerCase();
	if (queryOverride === "mobile" || queryOverride === "desktop") {
		return {
			mode: queryOverride,
			setCookie: formatPrefCookie(queryOverride, url, 60 * 60 * 24 * 30),
		};
	}
	if (queryOverride === "auto") {
		return {
			mode: isMobileBrowserRequest(request) ? "mobile" : "desktop",
			setCookie: formatPrefCookie("", url, 0),
		};
	}

	const saved = readCookie(request.headers.get("Cookie"), UI_PREF_COOKIE);
	if (saved === "mobile" || saved === "desktop") {
		return { mode: saved };
	}

	return { mode: isMobileBrowserRequest(request) ? "mobile" : "desktop" };
}

/** Clones a response adding Vary tokens without clobbering existing headers. */
export function withVary(res: Response, tokens: readonly string[]): Response {
	const headers = new Headers(res.headers);
	const existing = (headers.get("Vary") ?? "")
		.split(",")
		.map((s) => s.trim())
		.filter(Boolean);
	const seen = new Set(existing.map((s) => s.toLowerCase()));
	for (const token of tokens) {
		if (!seen.has(token.toLowerCase())) {
			existing.push(token);
			seen.add(token.toLowerCase());
		}
	}
	headers.set("Vary", existing.join(", "));
	return new Response(res.body, {
		status: res.status,
		statusText: res.statusText,
		headers,
	});
}
