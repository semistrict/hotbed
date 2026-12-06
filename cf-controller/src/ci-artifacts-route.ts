import { DEFAULT_CI_R2_PREFIX, DEFAULT_CI_TTL_DAYS } from "./ci-gc.ts";
import type { ControllerEnv } from "./controller-do.ts";

const SEGMENT_RE = /^[a-zA-Z0-9._-]{1,128}$/;
const TOKEN_PREFIX = "ci-art-v1";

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
