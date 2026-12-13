import { DEFAULT_CI_R2_PREFIX, DEFAULT_CI_TTL_DAYS } from "./ci-gc.ts";
import type { ControllerEnv } from "./controller-do.ts";

const SEGMENT_RE = /^[a-zA-Z0-9._-]{1,128}$/;
const CACHE_KEY_RE = /^[a-zA-Z0-9._-]{1,256}$/;
const TOKEN_PREFIX = "ci-art-v1";
const CACHE_TOKEN_PREFIX = "ci-cache-v1";

/** The HMAC key of run-scoped CI artifact tokens: the CI_ARTIFACT_SECRET secret. */
export function ciArtifactSigningSecret(env: {
	CI_ARTIFACT_SECRET?: string;
	TEST_HARNESS?: string;
}): string {
	return (
		(env.CI_ARTIFACT_SECRET ?? "").trim() ||
		(env.TEST_HARNESS === "1" ? "hotbed-ci-test-secret" : "")
	);
}

function toBase64Url(bytes: Uint8Array): string {
	let bin = "";
	for (const b of bytes) bin += String.fromCharCode(b);
	return btoa(bin).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");
}

function fromBase64Url(s: string): Uint8Array | null {
	if (!/^[A-Za-z0-9_-]+$/.test(s)) return null;
	const pad = s.length % 4 === 0 ? "" : "=".repeat(4 - (s.length % 4));
	try {
		const bin = atob(s.replace(/-/g, "+").replace(/_/g, "/") + pad);
		const out = new Uint8Array(bin.length);
		for (let i = 0; i < bin.length; i++) out[i] = bin.charCodeAt(i);
		return out;
	} catch {
		return null;
	}
}

async function importHmacKey(secret: string, usages: ("sign" | "verify")[]): Promise<CryptoKey> {
	return crypto.subtle.importKey(
		"raw",
		new TextEncoder().encode(secret),
		{ name: "HMAC", hash: "SHA-256" },
		false,
		usages,
	);
}

/**
 * Mints a run-scoped HMAC-SHA256 bearer token authorizing CI artifact
 * uploads and downloads for `(clusterId, runId)` until `expiresAtMs`.
 */
export async function signCIArtifactToken(
	secret: string,
	clusterId: string,
	runId: string,
	expiresAtMs: number,
): Promise<string> {
	const exp = Math.floor(expiresAtMs);
	const payload = `${TOKEN_PREFIX}:${clusterId}:${runId}:${exp}`;
	const key = await importHmacKey(secret, ["sign"]);
	const sig = new Uint8Array(
		await crypto.subtle.sign("HMAC", key, new TextEncoder().encode(payload)),
	);
	return `${exp}.${toBase64Url(sig)}`;
}

export async function verifyCIArtifactToken(
	secret: string,
	token: string,
	clusterId: string,
	runId: string,
	nowMs = Date.now(),
): Promise<boolean> {
	if (!secret || !token) return false;
	const dot = token.indexOf(".");
	if (dot <= 0) return false;
	const rawExp = token.slice(0, dot);
	const rawSig = token.slice(dot + 1);
	if (!/^\d+$/.test(rawExp)) return false;
	const exp = Number(rawExp);
	if (!Number.isSafeInteger(exp) || exp <= nowMs) return false;
	const sigBytes = fromBase64Url(rawSig);
	if (!sigBytes || sigBytes.byteLength !== 32) return false;
	const payload = `${TOKEN_PREFIX}:${clusterId}:${runId}:${exp}`;
	const key = await importHmacKey(secret, ["verify"]);
	return crypto.subtle.verify(
		"HMAC",
		key,
		sigBytes as unknown as BufferSource,
		new TextEncoder().encode(payload),
	);
}

/**
 * Mints a project- and trust-scoped HMAC-SHA256 bearer token authorizing CI
 * `actions/cache` reads (and writes when `writable` is true) for
 * `(clusterId, scope)` until `expiresAtMs`.
 */
export async function signCICacheToken(
	secret: string,
	clusterId: string,
	scope: string,
	writable: boolean,
	expiresAtMs: number,
): Promise<string> {
	const exp = Math.floor(expiresAtMs);
	const w = writable ? "1" : "0";
	const payload = `${CACHE_TOKEN_PREFIX}:${clusterId}:${scope}:${w}:${exp}`;
	const key = await importHmacKey(secret, ["sign"]);
	const sig = new Uint8Array(
		await crypto.subtle.sign("HMAC", key, new TextEncoder().encode(payload)),
	);
	return `${exp}.${w}.${toBase64Url(sig)}`;
}

export async function verifyCICacheToken(
	secret: string,
	token: string,
	clusterId: string,
	scope: string,
	nowMs = Date.now(),
): Promise<{ valid: boolean; writable: boolean }> {
	if (!secret || !token) return { valid: false, writable: false };
	const parts = token.split(".");
	if (parts.length !== 3) return { valid: false, writable: false };
	const [rawExp, rawWritable, rawSig] = parts;
	if (!/^\d+$/.test(rawExp) || (rawWritable !== "0" && rawWritable !== "1")) {
		return { valid: false, writable: false };
	}
	const exp = Number(rawExp);
	if (!Number.isSafeInteger(exp) || exp <= nowMs) return { valid: false, writable: false };
	const sigBytes = fromBase64Url(rawSig);
	if (!sigBytes || sigBytes.byteLength !== 32) return { valid: false, writable: false };
	const payload = `${CACHE_TOKEN_PREFIX}:${clusterId}:${scope}:${rawWritable}:${exp}`;
	const key = await importHmacKey(secret, ["verify"]);
	const ok = await crypto.subtle.verify(
		"HMAC",
		key,
		sigBytes as unknown as BufferSource,
		new TextEncoder().encode(payload),
	);
	return { valid: ok, writable: ok && rawWritable === "1" };
}

/**
 * Stateless Worker-edge route for cross-job CI artifacts stored in `GC_BUCKET`
 * under `_ci/{clusterId}/artifacts/{runId}/{name}.tar`.
 *
 * Scoped per CI run by an HMAC-SHA256 bearer token embedded in the job spec,
 * bypassing ControllerDO and streaming directly to/from R2 (with R2 multipart
 * upload for artifacts exceeding the 100 MiB single-request proxy limit).
 */
export async function handleCIArtifactRoute(
	request: Request,
	url: URL,
	env: ControllerEnv,
): Promise<Response | null> {
	const prefix = "/ci-artifacts/";
	if (!url.pathname.startsWith(prefix)) return null;

	const rest = url.pathname.slice(prefix.length);
	const parts = rest.split("/");
	if (parts.length !== 3) {
		return Response.json(
			{ message: "expected /ci-artifacts/{cluster}/{run}/{name}" },
			{ status: 400 },
		);
	}
	const [clusterId, runId, name] = parts;
	if (!SEGMENT_RE.test(clusterId) || !SEGMENT_RE.test(runId) || !SEGMENT_RE.test(name)) {
		return Response.json({ message: "invalid CI artifact path segment" }, { status: 400 });
	}

	const authHeader = request.headers.get("Authorization") ?? "";
	const token = authHeader.startsWith("Bearer ") ? authHeader.slice(7).trim() : "";
	const secret = ciArtifactSigningSecret(env);
	if (!(await verifyCIArtifactToken(secret, token, clusterId, runId))) {
		return Response.json({ message: "unauthorized CI artifact token" }, { status: 401 });
	}

	const bucket = env.GC_BUCKET;
	if (!bucket) {
		return Response.json(
			{ message: "GC_BUCKET is not configured on this controller" },
			{ status: 503 },
		);
	}

	const r2Key = `${DEFAULT_CI_R2_PREFIX}/${clusterId}/artifacts/${runId}/${name}.tar`;
	const expiresAt = String(Date.now() + DEFAULT_CI_TTL_DAYS * 86_400_000);
	const customMetadata = {
		kind: "artifact",
		runId,
		name,
		expiresAt,
	};
	const uploadId = url.searchParams.get("uploadId")?.trim() ?? "";

	// Download: GET /ci-artifacts/{clusterId}/{runId}/{name}
	if (request.method === "GET") {
		const obj = await bucket.get(r2Key);
		if (!obj) {
			return Response.json({ message: `artifact "${name}" not found` }, { status: 404 });
		}
		const headers = new Headers();
		headers.set("Content-Type", obj.httpMetadata?.contentType || "application/x-tar");
		headers.set("Content-Length", String(obj.size));
		return new Response(obj.body, { status: 200, headers });
	}

	// Multipart start: POST /ci-artifacts/{clusterId}/{runId}/{name}?uploads
	if (request.method === "POST" && url.searchParams.has("uploads")) {
		const upload = await bucket.createMultipartUpload(r2Key, {
			httpMetadata: { contentType: "application/x-tar" },
			customMetadata,
		});
		return Response.json({ ok: true, key: r2Key, uploadId: upload.uploadId }, { status: 201 });
	}

	// Multipart part upload: PUT /ci-artifacts/{clusterId}/{runId}/{name}?uploadId=ID&partNumber=N
	if (request.method === "PUT" && uploadId) {
		const rawPart = url.searchParams.get("partNumber") ?? "";
		if (!/^\d+$/.test(rawPart)) {
			return Response.json({ message: "partNumber must be a positive integer" }, { status: 400 });
		}
		const partNumber = Number(rawPart);
		if (!Number.isSafeInteger(partNumber) || partNumber < 1 || partNumber > 10000) {
			return Response.json({ message: "partNumber must be between 1 and 10000" }, { status: 400 });
		}
		if (!request.body) {
			return Response.json({ message: "empty part body" }, { status: 400 });
		}
		const upload = bucket.resumeMultipartUpload(r2Key, uploadId);
		const uploaded = await upload.uploadPart(partNumber, request.body);
		return Response.json({ ok: true, partNumber: uploaded.partNumber, etag: uploaded.etag });
	}

	// Multipart complete: POST /ci-artifacts/{clusterId}/{runId}/{name}?uploadId=ID
	if (request.method === "POST" && uploadId) {
		let parsed: { parts?: Array<{ partNumber?: unknown; etag?: unknown }> };
		try {
			parsed = (await request.json()) as {
				parts?: Array<{ partNumber?: unknown; etag?: unknown }>;
			};
		} catch {
			return Response.json({ message: "invalid JSON body" }, { status: 400 });
		}
		if (!Array.isArray(parsed.parts) || parsed.parts.length === 0) {
			return Response.json({ message: "parts array is required" }, { status: 400 });
		}
		const completedParts: R2UploadedPart[] = [];
		for (const p of parsed.parts) {
			if (
				typeof p.partNumber !== "number" ||
				!Number.isSafeInteger(p.partNumber) ||
				p.partNumber < 1 ||
				typeof p.etag !== "string" ||
				!p.etag
			) {
				return Response.json({ message: "invalid part entry in parts array" }, { status: 400 });
			}
			completedParts.push({ partNumber: p.partNumber, etag: p.etag });
		}
		completedParts.sort((a, b) => a.partNumber - b.partNumber);
		const upload = bucket.resumeMultipartUpload(r2Key, uploadId);
		const obj = await upload.complete(completedParts);
		return Response.json({ ok: true, key: r2Key, size: obj.size, etag: obj.etag });
	}

	// Multipart abort: DELETE /ci-artifacts/{clusterId}/{runId}/{name}?uploadId=ID
	if (request.method === "DELETE" && uploadId) {
		const upload = bucket.resumeMultipartUpload(r2Key, uploadId);
		await upload.abort();
		return Response.json({ ok: true, aborted: true });
	}

	// Single-shot upload: PUT /ci-artifacts/{clusterId}/{runId}/{name}
	if (request.method === "PUT") {
		if (!request.body) {
			return Response.json({ message: "empty request body" }, { status: 400 });
		}
		const obj = await bucket.put(r2Key, request.body, {
			httpMetadata: { contentType: "application/x-tar" },
			customMetadata,
		});
		return Response.json({ ok: true, key: r2Key, size: obj.size, etag: obj.etag }, { status: 201 });
	}

	return Response.json({ message: "method not allowed" }, { status: 405 });
}

/**
 * Stateless Worker-edge route for cross-workspace `actions/cache` entries
 * stored in `GC_BUCKET` under `_ci/{clusterId}/cache/{scope}/{key}.tar`.
 *
 * Scoped per project and trust level by an HMAC-SHA256 bearer token (fork PRs
 * receive a read-only token so they can restore caches without poisoning them).
 */
export async function handleCICacheRoute(
	request: Request,
	url: URL,
	env: ControllerEnv,
): Promise<Response | null> {
	const prefix = "/ci-cache/";
	if (!url.pathname.startsWith(prefix)) return null;

	const rest = url.pathname.slice(prefix.length);
	const parts = rest.split("/").filter((p) => p.length > 0);
	if (parts.length !== 2 && parts.length !== 3) {
		return Response.json(
			{ message: "expected /ci-cache/{cluster}/{scope}[/{key}]" },
			{ status: 400 },
		);
	}
	const [clusterId, scope, cacheKey] = parts;
	if (
		!SEGMENT_RE.test(clusterId) ||
		!SEGMENT_RE.test(scope) ||
		(cacheKey !== undefined && !CACHE_KEY_RE.test(cacheKey))
	) {
		return Response.json({ message: "invalid CI cache path segment" }, { status: 400 });
	}

	const authHeader = request.headers.get("Authorization") ?? "";
	const token = authHeader.startsWith("Bearer ") ? authHeader.slice(7).trim() : "";
	const secret = ciArtifactSigningSecret(env);
	const auth = await verifyCICacheToken(secret, token, clusterId, scope);
	if (!auth.valid) {
		return Response.json({ message: "unauthorized CI cache token" }, { status: 401 });
	}

	const bucket = env.GC_BUCKET;
	if (!bucket) {
		return Response.json(
			{ message: "GC_BUCKET is not configured on this controller" },
			{ status: 503 },
		);
	}

	const scopePrefix = `${DEFAULT_CI_R2_PREFIX}/${clusterId}/cache/${scope}/`;

	// Prefix restore: GET /ci-cache/{clusterId}/{scope}?prefix={safePrefix}
	if (request.method === "GET" && cacheKey === undefined) {
		const rawPrefix = (url.searchParams.get("prefix") ?? "").trim();
		if (!rawPrefix || !CACHE_KEY_RE.test(rawPrefix)) {
			return Response.json({ message: "valid prefix query parameter required" }, { status: 400 });
		}
		const page = await bucket.list({
			prefix: `${scopePrefix}${rawPrefix}`,
			limit: 100,
			include: ["customMetadata"],
		});
		const nowMs = Date.now();
		let best: R2Object | undefined;
		for (const obj of page.objects) {
			if (!obj.key.endsWith(".tar")) continue;
			const metaExp = Number(obj.customMetadata?.expiresAt ?? "0");
			if (metaExp > 0 && metaExp <= nowMs) continue;
			if (!best || obj.uploaded.getTime() > best.uploaded.getTime()) {
				best = obj;
			}
		}
		if (!best) {
			return Response.json({ message: `cache prefix "${rawPrefix}" not found` }, { status: 404 });
		}
		const obj = await bucket.get(best.key);
		if (!obj) {
			return Response.json({ message: `cache prefix "${rawPrefix}" not found` }, { status: 404 });
		}
		const matchedKey =
			obj.customMetadata?.rawKey || best.key.slice(scopePrefix.length).replace(/\.tar$/, "");
		const headers = new Headers();
		headers.set("Content-Type", obj.httpMetadata?.contentType || "application/x-tar");
		headers.set("Content-Length", String(obj.size));
		headers.set("X-Hotbed-Cache-Key", matchedKey);
		return new Response(obj.body, { status: 200, headers });
	}

	if (!cacheKey) {
		return Response.json({ message: "cache key path segment required" }, { status: 400 });
	}

	const r2Key = `${scopePrefix}${cacheKey}.tar`;

	// Exact restore: GET /ci-cache/{clusterId}/{scope}/{key}
	if (request.method === "GET") {
		const obj = await bucket.get(r2Key);
		if (!obj) {
			return Response.json({ message: `cache "${cacheKey}" not found` }, { status: 404 });
		}
		const metaExp = Number(obj.customMetadata?.expiresAt ?? "0");
		if (metaExp > 0 && metaExp <= Date.now()) {
			return Response.json({ message: `cache "${cacheKey}" expired` }, { status: 404 });
		}
		const headers = new Headers();
		headers.set("Content-Type", obj.httpMetadata?.contentType || "application/x-tar");
		headers.set("Content-Length", String(obj.size));
		headers.set("X-Hotbed-Cache-Key", obj.customMetadata?.rawKey || cacheKey);
		return new Response(obj.body, { status: 200, headers });
	}

	// All mutating methods require a writable cache token (blocks fork PR poisoning).
	if (!auth.writable) {
		return Response.json({ message: "CI cache token is read-only" }, { status: 403 });
	}

	const rawKeyHeader = (request.headers.get("X-Hotbed-Cache-Key") ?? "").trim().slice(0, 512);
	const expiresAt = String(Date.now() + DEFAULT_CI_TTL_DAYS * 86_400_000);
	const customMetadata = {
		kind: "cache",
		scope,
		key: cacheKey,
		rawKey: rawKeyHeader || cacheKey,
		expiresAt,
	};
	const uploadId = url.searchParams.get("uploadId")?.trim() ?? "";

	// Multipart start: POST /ci-cache/{clusterId}/{scope}/{key}?uploads
	if (request.method === "POST" && url.searchParams.has("uploads")) {
		const existing = await bucket.head(r2Key);
		if (existing) {
			return Response.json({ ok: true, key: r2Key, alreadyExists: true }, { status: 200 });
		}
		const upload = await bucket.createMultipartUpload(r2Key, {
			httpMetadata: { contentType: "application/x-tar" },
			customMetadata,
		});
		return Response.json({ ok: true, key: r2Key, uploadId: upload.uploadId }, { status: 201 });
	}

	// Multipart part upload: PUT /ci-cache/{clusterId}/{scope}/{key}?uploadId=ID&partNumber=N
	if (request.method === "PUT" && uploadId) {
		const rawPart = url.searchParams.get("partNumber") ?? "";
		if (!/^\d+$/.test(rawPart)) {
			return Response.json({ message: "partNumber must be a positive integer" }, { status: 400 });
		}
		const partNumber = Number(rawPart);
		if (!Number.isSafeInteger(partNumber) || partNumber < 1 || partNumber > 10000) {
			return Response.json({ message: "partNumber must be between 1 and 10000" }, { status: 400 });
		}
		if (!request.body) {
			return Response.json({ message: "empty part body" }, { status: 400 });
		}
		const upload = bucket.resumeMultipartUpload(r2Key, uploadId);
		const uploaded = await upload.uploadPart(partNumber, request.body);
		return Response.json({ ok: true, partNumber: uploaded.partNumber, etag: uploaded.etag });
	}

	// Multipart complete: POST /ci-cache/{clusterId}/{scope}/{key}?uploadId=ID
	if (request.method === "POST" && uploadId) {
		let parsed: { parts?: Array<{ partNumber?: unknown; etag?: unknown }> };
		try {
			parsed = (await request.json()) as {
				parts?: Array<{ partNumber?: unknown; etag?: unknown }>;
			};
		} catch {
			return Response.json({ message: "invalid JSON body" }, { status: 400 });
		}
		if (!Array.isArray(parsed.parts) || parsed.parts.length === 0) {
			return Response.json({ message: "parts array is required" }, { status: 400 });
		}
		const completedParts: R2UploadedPart[] = [];
		for (const p of parsed.parts) {
			if (
				typeof p.partNumber !== "number" ||
				!Number.isSafeInteger(p.partNumber) ||
				p.partNumber < 1 ||
				typeof p.etag !== "string" ||
				!p.etag
			) {
				return Response.json({ message: "invalid part entry in parts array" }, { status: 400 });
			}
			completedParts.push({ partNumber: p.partNumber, etag: p.etag });
		}
		completedParts.sort((a, b) => a.partNumber - b.partNumber);
		const upload = bucket.resumeMultipartUpload(r2Key, uploadId);
		const obj = await upload.complete(completedParts);
		return Response.json({ ok: true, key: r2Key, size: obj.size, etag: obj.etag });
	}

	// Multipart abort: DELETE /ci-cache/{clusterId}/{scope}/{key}?uploadId=ID
	if (request.method === "DELETE" && uploadId) {
		const upload = bucket.resumeMultipartUpload(r2Key, uploadId);
		await upload.abort();
		return Response.json({ ok: true, aborted: true });
	}

	// Single-shot upload: PUT /ci-cache/{clusterId}/{scope}/{key}
	if (request.method === "PUT") {
		if (!request.body) {
			return Response.json({ message: "empty request body" }, { status: 400 });
		}
		const existing = await bucket.head(r2Key);
		if (existing) {
			return Response.json({ ok: true, key: r2Key, alreadyExists: true }, { status: 200 });
		}
		const obj = await bucket.put(r2Key, request.body, {
			httpMetadata: { contentType: "application/x-tar" },
			customMetadata,
		});
		return Response.json({ ok: true, key: r2Key, size: obj.size, etag: obj.etag }, { status: 201 });
	}

	return Response.json({ message: "method not allowed" }, { status: 405 });
}
