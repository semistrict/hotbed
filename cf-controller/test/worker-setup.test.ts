import { env } from "cloudflare:test";
import { describe, expect, it } from "vite-plus/test";
import { bakedPublicBuilds } from "../src/builds.ts";
import type { ControllerEnv } from "../src/controller-do.ts";
import worker from "../src/index.ts";
import { renderWorkerSetupScript } from "../src/worker-setup-script.ts";

const AMD64_SHA = "a".repeat(64);
const ARM64_SHA = "b".repeat(64);
const DARWIN_SHA = "c".repeat(64);

const SAMPLE_SUMS = [
	`${AMD64_SHA}  hotbed-linux-amd64`,
	`${ARM64_SHA}  hotbed-linux-arm64`,
	`${DARWIN_SHA}  hotbed-darwin-arm64`,
].join("\n");

describe("GET /worker-setup.sh", () => {
	it("serves an unauthenticated bootstrap script with baked public release URLs and SHA-256s", async () => {
		const testEnv: ControllerEnv = {
			...(env as unknown as ControllerEnv),
			OWNER_TOKEN: "secret-owner-token",
			UPDATES_REPO: "semistrict/hotbed",
			CONTROLLER_BUILD_NUMBER: "510",
			CONTROLLER_BUILD_SHA256SUMS: SAMPLE_SUMS,
		};

		const res = await worker.fetch(
			new Request("https://hotbed.example.com/worker-setup.sh"),
			testEnv,
		);
		expect(res.status).toBe(200);
		expect(res.headers.get("Content-Type")).toContain("text/x-shellscript");
		expect(res.headers.get("Cache-Control")).toBe("no-store");

		const body = await res.text();
		expect(body).toContain("#!/usr/bin/env bash");
		expect(body).toContain("local CTRL='https://hotbed.example.com'");
		expect(body).toContain(
			"https://github.com/semistrict/hotbed/releases/download/build-510/hotbed-linux-amd64",
		);
		expect(body).toContain(AMD64_SHA);
		expect(body).toContain(ARM64_SHA);
		expect(body).toContain(DARWIN_SHA);
		expect(body).toContain('exec "$BIN" worker setup "$CTRL" "$@"');
		expect(body).not.toContain("secret-owner-token");
	});

	it("prefers authenticated GetBuild when GITHUB_TOKEN is set and --token is passed, while keeping baked fallback for public repos", async () => {
		const manifest = bakedPublicBuilds({
			UPDATES_REPO: "semistrict/hotbed",
			GITHUB_TOKEN: "ghp_private",
			CONTROLLER_BUILD_NUMBER: "510",
			CONTROLLER_BUILD_SHA256SUMS: SAMPLE_SUMS,
		});
		expect(manifest.preferAuthProxy).toBe(true);
		expect(manifest.assets["linux-amd64"]?.sha256).toBe(AMD64_SHA);

		const testEnv: ControllerEnv = {
			...(env as unknown as ControllerEnv),
			UPDATES_REPO: "semistrict/hotbed",
			GITHUB_TOKEN: "ghp_private",
			CONTROLLER_BUILD_NUMBER: "510",
			CONTROLLER_BUILD_SHA256SUMS: SAMPLE_SUMS,
		};
		const res = await worker.fetch(
			new Request("https://hotbed.example.com/worker-setup.sh"),
			testEnv,
		);
		expect(res.status).toBe(200);
		const body = await res.text();
		expect(body).toContain("local PREFER_AUTH_BUILD=1");
		expect(body).toContain(AMD64_SHA);
		expect(body).toContain("/hotbed.v1.ClusterService/GetBuild");
		expect(body).not.toContain("ghp_private");
	});

	it("omits baked URLs when no compiled build checksums exist", async () => {
		const testEnv: ControllerEnv = {
			...(env as unknown as ControllerEnv),
			UPDATES_REPO: "semistrict/hotbed",
			CONTROLLER_BUILD_NUMBER: "0",
			CONTROLLER_BUILD_SHA256SUMS: "",
		};
		const res = await worker.fetch(
			new Request("https://hotbed.example.com/worker-setup.sh"),
			testEnv,
		);
		expect(res.status).toBe(200);
		const body = await res.text();
		expect(body).not.toContain(AMD64_SHA);
		expect(body).toContain("/hotbed.v1.ClusterService/GetBuild");
	});

	it("supports HEAD and rejects non-GET/HEAD methods with 405", async () => {
		const testEnv = env as unknown as ControllerEnv;
		const headRes = await worker.fetch(
			new Request("https://hotbed.example.com/worker-setup.sh", { method: "HEAD" }),
			testEnv,
		);
		expect(headRes.status).toBe(200);
		expect(await headRes.text()).toBe("");

		const postRes = await worker.fetch(
			new Request("https://hotbed.example.com/worker-setup.sh", { method: "POST" }),
			testEnv,
		);
		expect(postRes.status).toBe(405);
		expect(postRes.headers.get("Allow")).toBe("GET, HEAD");
	});

	it("serves R2-backed /builds/public/ URLs when BUILDS_BUCKET is bound and UPDATES_REPO is unset", async () => {
		const testEnv: ControllerEnv = {
			...(env as unknown as ControllerEnv),
			UPDATES_REPO: "",
			GITHUB_TOKEN: "",
			CONTROLLER_BUILD_NUMBER: "510",
			CONTROLLER_BUILD_SHA256SUMS: SAMPLE_SUMS,
		};
		const bytes = new TextEncoder().encode("r2-hotbed-linux-amd64-binary");
		await testEnv.BUILDS_BUCKET!.put("builds/510/hotbed-linux-amd64", bytes);

		const scriptRes = await worker.fetch(
			new Request("https://hotbed.example.com/worker-setup.sh"),
			testEnv,
		);
		expect(scriptRes.status).toBe(200);
		const body = await scriptRes.text();
		expect(body).toContain("local PREFER_AUTH_BUILD=1");
		expect(body).toContain("https://hotbed.example.com/builds/public/510/hotbed-linux-amd64");
		expect(body).not.toContain("github.com");

		const headRes = await worker.fetch(
			new Request("https://hotbed.example.com/builds/public/510/hotbed-linux-amd64", {
				method: "HEAD",
			}),
			testEnv,
		);
		expect(headRes.status).toBe(200);
		expect(headRes.headers.get("Content-Length")).toBe(String(bytes.byteLength));
		expect(headRes.headers.get("ETag")).toBe(`"${AMD64_SHA}"`);

		const getRes = await worker.fetch(
			new Request("https://hotbed.example.com/builds/public/510/hotbed-linux-amd64"),
			testEnv,
		);
		expect(getRes.status).toBe(200);
		expect(await getRes.text()).toBe("r2-hotbed-linux-amd64-binary");

		// Wrong build number or non-platform asset is rejected with 404.
		const wrongBuild = await worker.fetch(
			new Request("https://hotbed.example.com/builds/public/509/hotbed-linux-amd64"),
			testEnv,
		);
		expect(wrongBuild.status).toBe(404);
		const guestdRes = await worker.fetch(
			new Request("https://hotbed.example.com/builds/public/510/hotbed-guestd-linux-amd64"),
			testEnv,
		);
		expect(guestdRes.status).toBe(404);
	});

	it("rejects invalid controller origins in renderWorkerSetupScript", () => {
		expect(() =>
			renderWorkerSetupScript({
				controller: "https://example.com;rm -rf /",
				buildNumber: 1,
				assets: {},
			}),
		).toThrow(/invalid controller origin/);
	});
});
