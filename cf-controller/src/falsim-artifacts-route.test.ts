import { describe, expect, it } from "vitest";
import {
	handleFalsimArtifactRoute,
	signFalsimArtifactToken,
	verifyFalsimArtifactToken,
} from "./falsim-artifacts-route.ts";
import type { ControllerEnv } from "./controller-do.ts";

function fakeR2Bucket() {
	const objs = new Map<string, { body: Uint8Array; contentType: string }>();
	return {
		async put(
			key: string,
			stream: ReadableStream<Uint8Array>,
			opts?: { httpMetadata?: { contentType?: string } },
		) {
			const buf = new Uint8Array(await new Response(stream).arrayBuffer());
			objs.set(key, {
				body: buf,
				contentType: opts?.httpMetadata?.contentType ?? "application/octet-stream",
			});
			return { size: buf.byteLength };
		},
		async get(key: string) {
			const entry = objs.get(key);
			if (!entry) return null;
			return {
				size: entry.body.byteLength,
				httpMetadata: { contentType: entry.contentType },
				body: new Response(entry.body).body,
			};
		},
	} as unknown as R2Bucket;
}

describe("falsim-artifacts-route", () => {
	const secret = "test-falsim-secret";

	it("verifies run-scoped HMAC tokens and rejects mismatched runs or expired tokens", async () => {
		const now = 1_700_000_000_000;
		const tok = await signFalsimArtifactToken(secret, "fsim-1", now + 60_000);
		expect(await verifyFalsimArtifactToken(secret, tok, "fsim-1", now)).toBe(true);
		expect(await verifyFalsimArtifactToken(secret, tok, "fsim-2", now)).toBe(false);
		expect(await verifyFalsimArtifactToken(secret, tok, "fsim-1", now + 60_001)).toBe(false);
	});

	it("uploads and downloads artifacts scoped by runId", async () => {
		const env = {
			CI_ARTIFACT_SECRET: secret,
			GC_BUCKET: fakeR2Bucket(),
		} as unknown as ControllerEnv;
		const tok = await signFalsimArtifactToken(secret, "fsim-abc", Date.now() + 60_000);
		const url = new URL("https://hotbed.example.com/falsim-artifacts/fsim-abc/report.json");

		const unauth = await handleFalsimArtifactRoute(
			new Request(url, { method: "PUT", body: "{}" }),
			url,
			env,
		);
		expect(unauth?.status).toBe(401);

		const putRes = await handleFalsimArtifactRoute(
			new Request(url, {
				method: "PUT",
				headers: { Authorization: `Bearer ${tok}`, "Content-Type": "application/json" },
				body: JSON.stringify({ total_branches: 42 }),
			}),
			url,
			env,
		);
		expect(putRes?.status).toBe(200);

		const getRes = await handleFalsimArtifactRoute(
			new Request(url, {
				method: "GET",
				headers: { Authorization: `Bearer ${tok}` },
			}),
			url,
			env,
		);
		expect(getRes?.status).toBe(200);
		expect(await getRes?.text()).toBe(JSON.stringify({ total_branches: 42 }));
	});
});
