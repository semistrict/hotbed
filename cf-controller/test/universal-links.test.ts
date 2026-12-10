import { env } from "cloudflare:test";
import { describe, expect, it } from "vite-plus/test";
import type { ControllerEnv } from "../src/controller-do.ts";
import worker from "../src/index.ts";

describe("iOS Universal Links (AASA) and Android App Links", () => {
	it("serves /.well-known/apple-app-site-association unauthenticated with configured IOS_APP_IDS", async () => {
		const testEnv: ControllerEnv = {
			...(env as unknown as ControllerEnv),
			OWNER_TOKEN: "secret-owner-token",
			IOS_APP_IDS: "TEAM123456.com.semistrict.hotbed",
		};
		const res = await worker.fetch(
			new Request("https://hotbed.semistrict.com/.well-known/apple-app-site-association"),
			testEnv,
		);
		expect(res.status).toBe(200);
		expect(res.headers.get("Content-Type")).toContain("application/json");
		const doc = (await res.json()) as {
			applinks: {
				details: Array<{ appIDs: string[]; components: Array<Record<string, unknown>> }>;
			};
			webcredentials: { apps: string[] };
		};
		expect(doc.applinks.details).toHaveLength(1);
		expect(doc.applinks.details[0]?.appIDs).toEqual(["TEAM123456.com.semistrict.hotbed"]);
		expect(doc.webcredentials.apps).toEqual(["TEAM123456.com.semistrict.hotbed"]);
		const components = doc.applinks.details[0]?.components ?? [];
		expect(components.some((c) => c["/"] === "/auth/*" && c.exclude === true)).toBe(true);
		expect(components.some((c) => c["/"] === "/hotbed.v1.*" && c.exclude === true)).toBe(true);
		expect(components.some((c) => c["/"] === "/*" && c.exclude === undefined)).toBe(true);
	});

	it("also serves /apple-app-site-association and handles empty IOS_APP_IDS safely", async () => {
		const testEnv: ControllerEnv = {
			...(env as unknown as ControllerEnv),
			OWNER_TOKEN: "secret-owner-token",
			IOS_APP_IDS: "",
		};
		const res = await worker.fetch(
			new Request("https://hotbed.semistrict.com/apple-app-site-association"),
			testEnv,
		);
		expect(res.status).toBe(200);
		const doc = (await res.json()) as { applinks: { details: unknown[] } };
		expect(doc.applinks.details).toEqual([]);
	});

	it("serves /.well-known/assetlinks.json for Android App Links", async () => {
		const testEnv: ControllerEnv = {
			...(env as unknown as ControllerEnv),
			ANDROID_SHA256_CERT_FINGERPRINTS: "AA:BB:CC",
		};
		const res = await worker.fetch(
			new Request("https://hotbed.semistrict.com/.well-known/assetlinks.json"),
			testEnv,
		);
		expect(res.status).toBe(200);
		const doc = (await res.json()) as Array<{
			target: { package_name: string; sha256_cert_fingerprints: string[] };
		}>;
		expect(doc).toHaveLength(1);
		expect(doc[0]?.target.package_name).toBe("com.semistrict.hotbed");
		expect(doc[0]?.target.sha256_cert_fingerprints).toEqual(["AA:BB:CC"]);
	});
});
