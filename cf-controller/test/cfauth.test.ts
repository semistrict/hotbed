import { env, runInDurableObject, SELF } from "cloudflare:test";
import { create } from "@bufbuild/protobuf";
import { createClient, type Interceptor } from "@connectrpc/connect";
import { createFetchClient } from "@connectrpc/connect/protocol";
import { createTransport } from "@connectrpc/connect/protocol-connect";
import { afterEach, describe, expect, it, vi } from "vite-plus/test";
import type { ControllerEnv } from "../src/controller-do.ts";
import {
	CloudflareAuthService,
	CloudflareCredentialSchema,
} from "../src/gen/hotbed/v1/hotbed_pb.ts";
import type { ControllerStore } from "../src/store/index.ts";

const CF_API = "https://mock-cf-api.test/client/v4";
const CF_OAUTH = "https://mock-cf-oauth.test";

function cfAuthClient() {
	const auth: Interceptor = (next) => async (req) => {
		req.header.set("Authorization", "Bearer test-owner-secret");
		return next(req);
	};
	return createClient(
		CloudflareAuthService,
		createTransport({
			httpClient: createFetchClient((input, init) => SELF.fetch(input, init)),
			baseUrl: "https://controller.test",
			useBinaryFormat: true,
			interceptors: [auth],
			sendCompression: null,
			acceptCompression: [],
			compressMinBytes: 0,
			readMaxBytes: 0xffffffff,
			writeMaxBytes: 0xffffffff,
		}),
	);
}

describe("Cloudflare auth and streaming /cf-api proxy", () => {
	afterEach(() => {
		vi.restoreAllMocks();
	});

	it("stores tokens write-only, proxies Connect API and streaming binary /cf-api requests, and blocks admin SQL access", async () => {
		const client = cfAuthClient();
		const putRes = await client.putCloudflareCredential({
			name: "cloudflare",
			token: "cf-super-secret-token",
			accountId: "acc0123456789abcdef0123456789abc",
			accountName: "Test Org",
			email: "ops@example.com",
			apiUrl: CF_API,
		});
		expect(putRes.name).toBe("cloudflare");
		expect(putRes.accountId).toBe("acc0123456789abcdef0123456789abc");

		const listed = await client.listCloudflareCredentials({});
		expect(listed.credentials.map((c) => c.name)).toContain("cloudflare");
		expect(
			JSON.stringify(listed, (_, v) => (typeof v === "bigint" ? v.toString() : v)),
		).not.toContain("cf-super-secret-token");

		// Admin Explorer SQL must refuse querying cloudflare_credentials.
		const controller = (env as unknown as ControllerEnv).CONTROLLER.getByName("default");
		const sqlRes = await controller.adminQuerySql("SELECT * FROM cloudflare_credentials");
		expect(sqlRes.ok).toBe(false);

		const seen: Array<{
			method: string;
			url: string;
			auth: string;
			contentType: string;
			body: Uint8Array;
		}> = [];
		const origFetch = globalThis.fetch;
		vi.spyOn(globalThis, "fetch").mockImplementation(async (input, init) => {
			const url =
				typeof input === "string" ? input : input instanceof URL ? input.toString() : input.url;
			if (!url.startsWith(CF_API)) return origFetch(input, init);
			const headers = new Headers(
				init?.headers ?? (input instanceof Request ? input.headers : undefined),
			);
			const bodyBytes = init?.body
				? new Uint8Array(await new Response(init.body).arrayBuffer())
				: new Uint8Array(0);
			seen.push({
				method: init?.method ?? (input instanceof Request ? input.method : "GET"),
				url,
				auth: headers.get("Authorization") ?? "",
				contentType: headers.get("Content-Type") ?? "",
				body: bodyBytes,
			});
			return new Response(JSON.stringify({ success: true, result: { ok: true } }), {
				status: 200,
				headers: {
					"Content-Type": "application/json",
					"Set-Cookie": "cf_secret=dropme",
				},
			});
		});

		// 1. Connect RPC proxy (`hotbed auth cf api`)
		const apiRes = await client.proxyCloudflareAPI({
			path: "/accounts",
			headers: ["Authorization: Bearer spoofed"],
		});
		expect(apiRes.statusCode).toBe(200);
		expect(seen[0].auth).toBe("Bearer cf-super-secret-token");
		expect(seen[0].url).toBe(`${CF_API}/accounts`);

		// 2. Streaming HTTP /cf-api proxy with binary multipart payload (e.g. Worker + .wasm)
		const binaryMultipart = new Uint8Array([
			...new TextEncoder().encode("--bnd\r\nContent-Type: application/wasm\r\n\r\n"),
			0x00,
			0x61,
			0x73,
			0x6d,
			0x01,
			0x00,
			0x00,
			0x00,
			...new TextEncoder().encode("\r\n--bnd--\r\n"),
		]);
		const proxyRes = await SELF.fetch(
			"https://controller.test/cf-api/accounts/acc0123456789abcdef0123456789abc/workers/scripts/app/versions?include=metadata",
			{
				method: "POST",
				headers: {
					Authorization: "Bearer test-owner-secret",
					"Content-Type": "multipart/form-data; boundary=bnd",
					Cookie: "guest=dropme",
				},
				body: binaryMultipart,
			},
		);
		expect(proxyRes.status).toBe(200);
		expect(proxyRes.headers.get("Set-Cookie")).toBeNull();
		expect(seen[1].method).toBe("POST");
		expect(seen[1].url).toBe(
			`${CF_API}/accounts/acc0123456789abcdef0123456789abc/workers/scripts/app/versions?include=metadata`,
		);
		expect(seen[1].auth).toBe("Bearer cf-super-secret-token");
		expect(seen[1].contentType).toBe("multipart/form-data; boundary=bnd");
		expect(seen[1].body).toEqual(binaryMultipart);

		// 3. Delete credential -> /cf-api proxy returns 404.
		await client.deleteCloudflareCredential({ name: "cloudflare" });
		const missingRes = await SELF.fetch("https://controller.test/cf-api/accounts", {
			headers: { Authorization: "Bearer test-owner-secret" },
		});
		expect(missingRes.status).toBe(404);
	});

	it("refreshes expiring Cloudflare OAuth tokens safely under concurrent races", async () => {
		const controller = (env as unknown as ControllerEnv).CONTROLLER.getByName("default");
		const inController = <T>(fn: (store: ControllerStore) => T) =>
			runInDurableObject(controller, (instance) =>
				fn((instance as unknown as { store: ControllerStore }).store),
			);
		const tokenIn = (store: ControllerStore) =>
			store.cloudflareCredentials.get("cf-oauth-race")?.secret.token;
		const store = await inController((store) => {
			store.cloudflareCredentials.put(
				create(CloudflareCredentialSchema, {
					name: "cf-oauth-race",
					accountId: "acc-race",
					apiUrl: CF_API,
					oauthUrl: CF_OAUTH,
					refreshable: true,
				}),
				{ token: "cf_old", refreshToken: "cfr_old", tokenExpiresAt: Date.now() - 1000 },
			);
			return store;
		});

		const refreshes: string[] = [];
		const apiAuths: string[] = [];
		let bothArrived!: () => void;
		const arrived = new Promise<void>((r) => (bothArrived = r));
		let answered = 0;
		const origFetch = globalThis.fetch;
		vi.spyOn(globalThis, "fetch").mockImplementation(async (input, init) => {
			const url =
				typeof input === "string" ? input : input instanceof URL ? input.toString() : input.url;
			if (url.startsWith(CF_OAUTH)) {
				refreshes.push(
					new URLSearchParams(typeof init?.body === "string" ? init.body : "").get(
						"refresh_token",
					) ?? "",
				);
				if (refreshes.length === 2) bothArrived();
				await arrived;
				if (answered++ === 0) {
					return Response.json({
						access_token: "cf_new",
						refresh_token: "cfr_new",
						expires_in: 3600,
					});
				}
				for (let i = 0; i < 1000 && tokenIn(store) !== "cf_new"; i++) {
					await new Promise((r) => setTimeout(r, 0));
				}
				return Response.json(
					{ error: "invalid_grant", error_description: "already used" },
					{ status: 400 },
				);
			}
			if (url.startsWith(CF_API)) {
				const headers = new Headers(init?.headers);
				apiAuths.push(headers.get("Authorization") ?? "");
				return Response.json({ success: true, result: [] });
			}
			return origFetch(input, init);
		});

		const client = cfAuthClient();
		const [a, b] = await Promise.all([
			client.proxyCloudflareAPI({ path: "/accounts", credential: "cf-oauth-race" }),
			client.proxyCloudflareAPI({ path: "/accounts", credential: "cf-oauth-race" }),
		]);
		expect([a.statusCode, b.statusCode]).toEqual([200, 200]);
		expect(refreshes).toEqual(["cfr_old", "cfr_old"]);
		expect(apiAuths).toEqual(["Bearer cf_new", "Bearer cf_new"]);
		expect(await inController(tokenIn)).toBe("cf_new");

		await client.deleteCloudflareCredential({ name: "cf-oauth-race" });
	});
});
