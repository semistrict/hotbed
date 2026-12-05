import { describe, expect, it } from "vitest";
import {
	handleCIArtifactRoute,
	signCIArtifactToken,
	verifyCIArtifactToken,
} from "./ci-artifacts-route.ts";
import type { ControllerEnv } from "./controller-do.ts";

function makeMemoryR2(): R2Bucket {
	const objects = new Map<string, { body: Uint8Array; customMetadata?: Record<string, string> }>();
	const uploads = new Map<
		string,
		{ key: string; parts: Map<number, Uint8Array>; customMetadata?: Record<string, string> }
	>();
	let nextUpload = 1;

	return {
		async put(
			key: string,
			value: ReadableStream | ArrayBuffer | ArrayBufferView | string | null,
			opts?: R2PutOptions,
		) {
			const buf =
				value instanceof ReadableStream
					? new Uint8Array(await new Response(value).arrayBuffer())
					: typeof value === "string"
						? new TextEncoder().encode(value)
						: value instanceof ArrayBuffer
							? new Uint8Array(value)
							: value
								? new Uint8Array(value.buffer, value.byteOffset, value.byteLength)
								: new Uint8Array();
			objects.set(key, { body: buf, customMetadata: opts?.customMetadata });
			return { key, size: buf.byteLength, etag: `etag-${buf.byteLength}` } as R2Object;
		},
		async get(key: string) {
			const obj = objects.get(key);
			if (!obj) return null;
			return {
				key,
				size: obj.body.byteLength,
				etag: `etag-${obj.body.byteLength}`,
				httpMetadata: { contentType: "application/x-tar" },
				customMetadata: obj.customMetadata,
				body: new Response(obj.body).body,
				async arrayBuffer() {
					return obj.body.slice().buffer;
				},
			} as unknown as R2ObjectBody;
		},
		async createMultipartUpload(key: string, opts?: R2MultipartOptions) {
			const uploadId = `up-${nextUpload++}`;
			uploads.set(uploadId, { key, parts: new Map(), customMetadata: opts?.customMetadata });
			return { key, uploadId } as R2MultipartUpload;
		},
		resumeMultipartUpload(key: string, uploadId: string) {
			return {
				key,
				uploadId,
				async uploadPart(
					partNumber: number,
					value: ReadableStream | ArrayBuffer | ArrayBufferView | string,
				) {
					const u = uploads.get(uploadId);
					if (!u) throw new Error("missing upload");
					const buf =
						value instanceof ReadableStream
							? new Uint8Array(await new Response(value).arrayBuffer())
							: new Uint8Array(await new Response(value as BodyInit).arrayBuffer());
					u.parts.set(partNumber, buf);
					return { partNumber, etag: `part-${partNumber}` };
				},
				async complete(parts: R2UploadedPart[]) {
					const u = uploads.get(uploadId);
					if (!u) throw new Error("missing upload");
					const chunks = parts.map((p) => u.parts.get(p.partNumber) ?? new Uint8Array());
					const total = chunks.reduce((acc, c) => acc + c.byteLength, 0);
					const combined = new Uint8Array(total);
					let off = 0;
					for (const c of chunks) {
						combined.set(c, off);
						off += c.byteLength;
					}
					objects.set(key, { body: combined, customMetadata: u.customMetadata });
					uploads.delete(uploadId);
					return { key, size: total, etag: `mp-${total}` } as R2Object;
				},
				async abort() {
					uploads.delete(uploadId);
				},
			} as unknown as R2MultipartUpload;
		},
	} as unknown as R2Bucket;
}

describe("ci-artifacts-route", () => {
	const secret = "test-ci-artifact-secret";

	it("signs and scopes tokens strictly by clusterId, runId, and expiry", async () => {
		const now = Date.now();
		const token = await signCIArtifactToken(secret, "cluster1", "ci-abc", now + 60_000);
		expect(await verifyCIArtifactToken(secret, token, "cluster1", "ci-abc", now)).toBe(true);
		expect(await verifyCIArtifactToken(secret, token, "cluster2", "ci-abc", now)).toBe(false);
		expect(await verifyCIArtifactToken(secret, token, "cluster1", "ci-other", now)).toBe(false);
		expect(await verifyCIArtifactToken(secret, token, "cluster1", "ci-abc", now + 120_000)).toBe(
			false,
		);
		expect(await verifyCIArtifactToken("wrong-secret", token, "cluster1", "ci-abc", now)).toBe(
			false,
		);
	});

	it("supports single-shot PUT and GET with Bearer token isolation", async () => {
		const env = {
			GC_BUCKET: makeMemoryR2(),
			WORKOS_COOKIE_PASSWORD: secret,
		} as unknown as ControllerEnv;
		const token = await signCIArtifactToken(secret, "c1", "ci-123", Date.now() + 60_000);
		const url = new URL("https://hotbed.example.com/ci-artifacts/c1/ci-123/guest-artifacts");

		// Missing token rejected
		const unauth = await handleCIArtifactRoute(new Request(url, { method: "GET" }), url, env);
		expect(unauth?.status).toBe(401);

		// Missing artifact returns 404
		const missing = await handleCIArtifactRoute(
			new Request(url, { method: "GET", headers: { Authorization: `Bearer ${token}` } }),
			url,
			env,
		);
		expect(missing?.status).toBe(404);

		// PUT stores bytes, GET streams them back
		const payload = new TextEncoder().encode("tar-bytes-hello");
		const putRes = await handleCIArtifactRoute(
			new Request(url, {
				method: "PUT",
				headers: { Authorization: `Bearer ${token}` },
				body: payload,
			}),
			url,
			env,
		);
		expect(putRes?.status).toBe(201);

		const getRes = await handleCIArtifactRoute(
			new Request(url, { method: "GET", headers: { Authorization: `Bearer ${token}` } }),
			url,
			env,
		);
		expect(getRes?.status).toBe(200);
		expect(new TextDecoder().decode(await getRes!.arrayBuffer())).toBe("tar-bytes-hello");

		// Cross-run access with same token is rejected
		const otherUrl = new URL("https://hotbed.example.com/ci-artifacts/c1/ci-999/guest-artifacts");
		const cross = await handleCIArtifactRoute(
			new Request(otherUrl, { method: "GET", headers: { Authorization: `Bearer ${token}` } }),
			otherUrl,
			env,
		);
		expect(cross?.status).toBe(401);
	});

	it("supports multipart upload and GET round-trip", async () => {
		const env = {
			GC_BUCKET: makeMemoryR2(),
			WORKOS_COOKIE_PASSWORD: secret,
		} as unknown as ControllerEnv;
		const token = await signCIArtifactToken(secret, "c1", "ci-mp", Date.now() + 60_000);
		const base = "https://hotbed.example.com/ci-artifacts/c1/ci-mp/big-guest";
		const auth = { Authorization: `Bearer ${token}` };

		const startUrl = new URL(`${base}?uploads`);
		const startRes = await handleCIArtifactRoute(
			new Request(startUrl, { method: "POST", headers: auth }),
			startUrl,
			env,
		);
		expect(startRes?.status).toBe(201);
		const { uploadId } = (await startRes!.json()) as { uploadId: string };

		const p1Url = new URL(`${base}?uploadId=${encodeURIComponent(uploadId)}&partNumber=1`);
		const p1Res = await handleCIArtifactRoute(
			new Request(p1Url, { method: "PUT", headers: auth, body: "hello-" }),
			p1Url,
			env,
		);
		const p1 = (await p1Res!.json()) as { partNumber: number; etag: string };

		const p2Url = new URL(`${base}?uploadId=${encodeURIComponent(uploadId)}&partNumber=2`);
		const p2Res = await handleCIArtifactRoute(
			new Request(p2Url, { method: "PUT", headers: auth, body: "world" }),
			p2Url,
			env,
		);
		const p2 = (await p2Res!.json()) as { partNumber: number; etag: string };

		const doneUrl = new URL(`${base}?uploadId=${encodeURIComponent(uploadId)}`);
		const doneRes = await handleCIArtifactRoute(
			new Request(doneUrl, {
				method: "POST",
				headers: { ...auth, "Content-Type": "application/json" },
				body: JSON.stringify({ parts: [p1, p2] }),
			}),
			doneUrl,
			env,
		);
		expect(doneRes?.status).toBe(200);

		const getUrl = new URL(base);
		const getRes = await handleCIArtifactRoute(
			new Request(getUrl, { method: "GET", headers: auth }),
			getUrl,
			env,
		);
		expect(getRes?.status).toBe(200);
		expect(new TextDecoder().decode(await getRes!.arrayBuffer())).toBe("hello-world");
	});
});
