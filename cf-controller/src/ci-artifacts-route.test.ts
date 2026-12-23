import { describe, expect, it } from "vitest";
import {
	handleCIArtifactRoute,
	handleCICacheRoute,
	signCIArtifactReadToken,
	signCIArtifactToken,
	signCICacheToken,
	verifyCIArtifactToken,
	verifyCIArtifactTokenAccess,
	verifyCICacheToken,
} from "./ci-artifacts-route.ts";
import type { ControllerEnv } from "./controller-do.ts";

function makeMemoryR2(): R2Bucket {
	const objects = new Map<
		string,
		{ body: Uint8Array; uploaded: Date; customMetadata?: Record<string, string> }
	>();
	const uploads = new Map<
		string,
		{ key: string; parts: Map<number, Uint8Array>; customMetadata?: Record<string, string> }
	>();
	let nextUpload = 1;
	let clockMs = 1_700_000_000_000;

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
			clockMs += 1000;
			objects.set(key, {
				body: buf,
				uploaded: new Date(clockMs),
				customMetadata: opts?.customMetadata,
			});
			return { key, size: buf.byteLength, etag: `etag-${buf.byteLength}` } as R2Object;
		},
		async head(key: string) {
			const obj = objects.get(key);
			if (!obj) return null;
			return {
				key,
				size: obj.body.byteLength,
				etag: `etag-${obj.body.byteLength}`,
				uploaded: obj.uploaded,
				customMetadata: obj.customMetadata,
			} as unknown as R2Object;
		},
		async list(opts?: R2ListOptions) {
			const prefix = opts?.prefix ?? "";
			const matched: R2Object[] = [];
			for (const [key, obj] of objects) {
				if (!key.startsWith(prefix)) continue;
				matched.push({
					key,
					size: obj.body.byteLength,
					etag: `etag-${obj.body.byteLength}`,
					uploaded: obj.uploaded,
					customMetadata: obj.customMetadata,
				} as unknown as R2Object);
			}
			return { objects: matched, truncated: false } as unknown as R2Objects;
		},
		async get(key: string) {
			const obj = objects.get(key);
			if (!obj) return null;
			return {
				key,
				size: obj.body.byteLength,
				etag: `etag-${obj.body.byteLength}`,
				uploaded: obj.uploaded,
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
					clockMs += 1000;
					objects.set(key, {
						body: combined,
						uploaded: new Date(clockMs),
						customMetadata: u.customMetadata,
					});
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
			CI_ARTIFACT_SECRET: secret,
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

		// Read-only artifact token allows GET but refuses PUT/POST/DELETE with 403.
		const roToken = await signCIArtifactReadToken(secret, "c1", "ci-123", Date.now() + 60_000);
		expect(await verifyCIArtifactTokenAccess(secret, roToken, "c1", "ci-123")).toEqual({
			valid: true,
			writable: false,
		});
		const roGet = await handleCIArtifactRoute(
			new Request(url, { method: "GET", headers: { Authorization: `Bearer ${roToken}` } }),
			url,
			env,
		);
		expect(roGet?.status).toBe(200);
		expect(new TextDecoder().decode(await roGet!.arrayBuffer())).toBe("tar-bytes-hello");
		const roPut = await handleCIArtifactRoute(
			new Request(url, {
				method: "PUT",
				headers: { Authorization: `Bearer ${roToken}` },
				body: "overwrite",
			}),
			url,
			env,
		);
		expect(roPut?.status).toBe(403);
	});

	it("supports multipart upload and GET round-trip", async () => {
		const env = {
			GC_BUCKET: makeMemoryR2(),
			CI_ARTIFACT_SECRET: secret,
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

	it("enforces project & fork trust isolation, exact hits, and newest prefix restore-keys on /ci-cache/ (board #17261)", async () => {
		const bucket = makeMemoryR2();
		const secret = "cache-test-secret";
		const env = { GC_BUCKET: bucket, CI_ARTIFACT_SECRET: secret } as unknown as ControllerEnv;

		const rwTok = await signCICacheToken(
			secret,
			"c1",
			"cladefs-trusted",
			true,
			Date.now() + 60_000,
		);
		const roTok = await signCICacheToken(
			secret,
			"c1",
			"cladefs-trusted",
			false,
			Date.now() + 60_000,
		);
		const otherProjTok = await signCICacheToken(
			secret,
			"c1",
			"hotbed-trusted",
			true,
			Date.now() + 60_000,
		);

		expect(await verifyCICacheToken(secret, rwTok, "c1", "cladefs-trusted")).toEqual({
			valid: true,
			writable: true,
		});
		expect(await verifyCICacheToken(secret, roTok, "c1", "cladefs-trusted")).toEqual({
			valid: true,
			writable: false,
		});

		const keyOld = "bazel-disk-v2-Linux-X64-unit-core-1111111111111111";
		const keyNew = "bazel-disk-v2-Linux-X64-unit-core-2222222222222222";
		const base = "https://hotbed.example.com/ci-cache/c1/cladefs-trusted";

		// Trusted run saves two keys sharing a prefix.
		for (const [k, body] of [
			[keyOld, "old-bazel-cache"],
			[keyNew, "new-bazel-cache"],
		]) {
			const u = new URL(`${base}/${k}`);
			const res = await handleCICacheRoute(
				new Request(u, {
					method: "PUT",
					headers: { Authorization: `Bearer ${rwTok}`, "X-Hotbed-Cache-Key": k },
					body,
				}),
				u,
				env,
			);
			expect(res?.status).toBe(201);
		}

		// Duplicate PUT is immutable and returns 200 alreadyExists.
		const dupUrl = new URL(`${base}/${keyOld}`);
		const dupRes = await handleCICacheRoute(
			new Request(dupUrl, {
				method: "PUT",
				headers: { Authorization: `Bearer ${rwTok}` },
				body: "overwrite-attempt",
			}),
			dupUrl,
			env,
		);
		expect(dupRes?.status).toBe(200);
		expect(await dupRes!.json()).toMatchObject({ ok: true, alreadyExists: true });

		// Exact GET returns original bytes and X-Hotbed-Cache-Key header.
		const exactRes = await handleCICacheRoute(
			new Request(dupUrl, { method: "GET", headers: { Authorization: `Bearer ${roTok}` } }),
			dupUrl,
			env,
		);
		expect(exactRes?.status).toBe(200);
		expect(exactRes?.headers.get("X-Hotbed-Cache-Key")).toBe(keyOld);
		expect(new TextDecoder().decode(await exactRes!.arrayBuffer())).toBe("old-bazel-cache");

		// Prefix restore-keys returns the newest uploaded entry.
		const prefixUrl = new URL(`${base}?prefix=bazel-disk-v2-Linux-X64-unit-core-`);
		const prefixRes = await handleCICacheRoute(
			new Request(prefixUrl, { method: "GET", headers: { Authorization: `Bearer ${roTok}` } }),
			prefixUrl,
			env,
		);
		expect(prefixRes?.status).toBe(200);
		expect(prefixRes?.headers.get("X-Hotbed-Cache-Key")).toBe(keyNew);
		expect(new TextDecoder().decode(await prefixRes!.arrayBuffer())).toBe("new-bazel-cache");

		// Fork PR read-only token cannot write/poison cache (403).
		const poisonUrl = new URL(`${base}/bazel-disk-v2-poison`);
		const poisonRes = await handleCICacheRoute(
			new Request(poisonUrl, {
				method: "PUT",
				headers: { Authorization: `Bearer ${roTok}` },
				body: "poison",
			}),
			poisonUrl,
			env,
		);
		expect(poisonRes?.status).toBe(403);

		// Cross-project token is rejected (401).
		const crossRes = await handleCICacheRoute(
			new Request(dupUrl, { method: "GET", headers: { Authorization: `Bearer ${otherProjTok}` } }),
			dupUrl,
			env,
		);
		expect(crossRes?.status).toBe(401);
	});

	it("returns structured 502 JSON instead of throwing when R2 multipart uploadPart fails", async () => {
		const failingR2 = {
			resumeMultipartUpload: () => ({
				uploadPart: async () => {
					throw new Error("R2 internal error 10001");
				},
			}),
		} as unknown as R2Bucket;
		const env = {
			GC_BUCKET: failingR2,
			CI_ARTIFACT_SECRET: secret,
		} as unknown as ControllerEnv;
		const rwTok = await signCICacheToken(secret, "c1", "cladefs", true, Date.now() + 60_000);
		const url = new URL(
			"https://hotbed.example.com/ci-cache/c1/cladefs/bazel-disk-v3?uploadId=up-1&partNumber=19",
		);
		const res = await handleCICacheRoute(
			new Request(url, {
				method: "PUT",
				headers: { Authorization: `Bearer ${rwTok}` },
				body: "chunk-bytes",
			}),
			url,
			env,
		);
		expect(res?.status).toBe(502);
		const body = (await res?.json()) as { message: string };
		expect(body.message).toContain("R2 internal error 10001");
	});
});
