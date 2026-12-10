import { env } from "cloudflare:test";
import { describe, expect, it } from "vite-plus/test";
import type { ControllerEnv } from "../src/controller-do.ts";
import worker from "../src/index.ts";

const OWNER_TOKEN = "test-owner-token-secret";

const IPHONE_UA =
	"Mozilla/5.0 (iPhone; CPU iPhone OS 18_3 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.3 Mobile/15E148 Safari/604.1";
const ANDROID_MOBILE_UA =
	"Mozilla/5.0 (Linux; Android 15; Pixel 9) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/133.0.0.0 Mobile Safari/537.36";
const IPAD_UA =
	"Mozilla/5.0 (iPad; CPU OS 18_3 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.3 Mobile/15E148 Safari/604.1";
const DESKTOP_UA =
	"Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/133.0.0.0 Safari/537.36";

function makeDualUiAssets(includeMobile = true): Fetcher {
	return {
		async fetch(input: RequestInfo | URL): Promise<Response> {
			const reqUrl =
				typeof input === "string" ? input : input instanceof URL ? input.toString() : input.url;
			const { pathname } = new URL(reqUrl);
			if (pathname === "/") {
				return new Response("<!doctype html><html><body>desktop-cockpit</body></html>", {
					status: 200,
					headers: { "Content-Type": "text/html; charset=utf-8" },
				});
			}
			if (includeMobile && pathname === "/mobile/") {
				return new Response("<!doctype html><html><body>mobile-rn-web</body></html>", {
					status: 200,
					headers: { "Content-Type": "text/html; charset=utf-8" },
				});
			}
			if (includeMobile && pathname === "/_expo/static/js/web/entry.js") {
				return new Response("console.log('rn-web');", {
					status: 200,
					headers: { "Content-Type": "application/javascript" },
				});
			}
			return new Response("Not Found", { status: 404 });
		},
	} as unknown as Fetcher;
}

function makeTestEnv(assets: Fetcher): ControllerEnv {
	return {
		...(env as unknown as ControllerEnv),
		OWNER_TOKEN,
		ASSETS: assets,
	};
}

async function loginCookie(testEnv: ControllerEnv): Promise<string> {
	const res = await worker.fetch(
		new Request("https://controller.test/auth/login", {
			method: "POST",
			headers: { "Content-Type": "application/x-www-form-urlencoded" },
			body: new URLSearchParams({ token: OWNER_TOKEN }).toString(),
		}),
		testEnv,
	);
	return (res.headers.get("Set-Cookie") ?? "").split(";")[0];
}

describe("Mobile React Native Web default routing", () => {
	it("serves the React Native Web SPA by default to mobile browsers on / and deep links", async () => {
		const testEnv = makeTestEnv(makeDualUiAssets(true));
		const cookie = await loginCookie(testEnv);

		for (const ua of [IPHONE_UA, ANDROID_MOBILE_UA]) {
			for (const path of ["/", "/questions", "/board/42", "/runs", "/fleet"]) {
				const res = await worker.fetch(
					new Request(`https://controller.test${path}`, {
						headers: {
							Cookie: cookie,
							Accept: "text/html",
							"User-Agent": ua,
						},
					}),
					testEnv,
				);
				expect(res.status, `${path} for ${ua}`).toBe(200);
				expect(await res.text()).toContain("mobile-rn-web");
				expect(res.headers.get("Vary")).toContain("User-Agent");
			}
		}

		// Sec-CH-UA-Mobile: ?1 also selects mobile UI even without a mobile User-Agent.
		const chRes = await worker.fetch(
			new Request("https://controller.test/", {
				headers: {
					Cookie: cookie,
					Accept: "text/html",
					"Sec-CH-UA-Mobile": "?1",
				},
			}),
			testEnv,
		);
		expect(chRes.status).toBe(200);
		expect(await chRes.text()).toContain("mobile-rn-web");
	});

	it("serves the desktop SPA by default to desktop browsers and iPads", async () => {
		const testEnv = makeTestEnv(makeDualUiAssets(true));
		const cookie = await loginCookie(testEnv);

		for (const ua of [DESKTOP_UA, IPAD_UA]) {
			const res = await worker.fetch(
				new Request("https://controller.test/", {
					headers: { Cookie: cookie, Accept: "text/html", "User-Agent": ua },
				}),
				testEnv,
			);
			expect(res.status).toBe(200);
			expect(await res.text()).toContain("desktop-cockpit");
		}
	});

	it("supports ?ui=desktop, ?ui=mobile, and ?ui=auto overrides persisted via cookie", async () => {
		const testEnv = makeTestEnv(makeDualUiAssets(true));
		const authCookie = await loginCookie(testEnv);

		// Mobile browser switches to desktop via ?ui=desktop.
		const toDesktop = await worker.fetch(
			new Request("https://controller.test/?ui=desktop", {
				headers: { Cookie: authCookie, Accept: "text/html", "User-Agent": IPHONE_UA },
			}),
			testEnv,
		);
		expect(toDesktop.status).toBe(200);
		expect(await toDesktop.text()).toContain("desktop-cockpit");
		const prefCookie = toDesktop.headers.getSetCookie().find((c) => c.startsWith("hotbed_ui="));
		expect(prefCookie).toContain("hotbed_ui=desktop");

		// Subsequent mobile requests carrying the cookie keep desktop UI.
		const keptDesktop = await worker.fetch(
			new Request("https://controller.test/cluster", {
				headers: {
					Cookie: `${authCookie}; hotbed_ui=desktop`,
					Accept: "text/html",
					"User-Agent": IPHONE_UA,
				},
			}),
			testEnv,
		);
		expect(keptDesktop.status).toBe(200);
		expect(await keptDesktop.text()).toContain("desktop-cockpit");

		// ?ui=auto clears the cookie and restores mobile default on iPhone.
		const backAuto = await worker.fetch(
			new Request("https://controller.test/?ui=auto", {
				headers: {
					Cookie: `${authCookie}; hotbed_ui=desktop`,
					Accept: "text/html",
					"User-Agent": IPHONE_UA,
				},
			}),
			testEnv,
		);
		expect(backAuto.status).toBe(200);
		expect(await backAuto.text()).toContain("mobile-rn-web");
		const clearedCookie = backAuto.headers.getSetCookie().find((c) => c.startsWith("hotbed_ui="));
		expect(clearedCookie).toContain("Max-Age=0");

		// Desktop browser can opt into mobile via ?ui=mobile.
		const desktopToMobile = await worker.fetch(
			new Request("https://controller.test/?ui=mobile", {
				headers: { Cookie: authCookie, Accept: "text/html", "User-Agent": DESKTOP_UA },
			}),
			testEnv,
		);
		expect(desktopToMobile.status).toBe(200);
		expect(await desktopToMobile.text()).toContain("mobile-rn-web");
	});

	it("serves /_expo/* assets directly and returns 404 for missing /_expo/* files", async () => {
		const testEnv = makeTestEnv(makeDualUiAssets(true));
		const cookie = await loginCookie(testEnv);

		const okRes = await worker.fetch(
			new Request("https://controller.test/_expo/static/js/web/entry.js", {
				headers: { Cookie: cookie, "User-Agent": IPHONE_UA },
			}),
			testEnv,
		);
		expect(okRes.status).toBe(200);
		expect(await okRes.text()).toContain("rn-web");

		const missingRes = await worker.fetch(
			new Request("https://controller.test/_expo/static/js/web/missing.js", {
				headers: { Cookie: cookie, "User-Agent": IPHONE_UA },
			}),
			testEnv,
		);
		expect(missingRes.status).toBe(404);
	});

	it("keeps unauthenticated mobile browsers gated behind /auth/login and falls back to desktop if mobile assets are absent", async () => {
		const withMobileEnv = makeTestEnv(makeDualUiAssets(true));
		const unauth = await worker.fetch(
			new Request("https://controller.test/questions", {
				headers: { Accept: "text/html", "User-Agent": IPHONE_UA },
			}),
			withMobileEnv,
		);
		expect(unauth.status).toBe(302);
		expect(unauth.headers.get("Location")).toBe(
			"https://controller.test/auth/login?return_to=%2Fquestions",
		);

		const withoutMobileEnv = makeTestEnv(makeDualUiAssets(false));
		const cookie = await loginCookie(withoutMobileEnv);
		const fallback = await worker.fetch(
			new Request("https://controller.test/", {
				headers: { Cookie: cookie, Accept: "text/html", "User-Agent": IPHONE_UA },
			}),
			withoutMobileEnv,
		);
		expect(fallback.status).toBe(200);
		expect(await fallback.text()).toContain("desktop-cockpit");
	});
});
