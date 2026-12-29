import { ciArtifactSigningSecret } from "./ci-artifacts-route.ts";
import type { ControllerEnv } from "./controller-do.ts";

const SEGMENT_RE = /^[a-zA-Z0-9._-]{1,128}$/;
const TOKEN_PREFIX = "falsim-art-v1";
const FALSIM_R2_PREFIX = "falsim-artifacts";
const FALSIM_STAGING_PREFIX = "_falsim_staging";
const STAGING_TTL_MS = 24 * 60 * 60 * 1000;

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

/** Mints a run-scoped HMAC-SHA256 bearer token for `/falsim-artifacts/{runId}/{name}`. */
export async function signFalsimArtifactToken(
	secret: string,
	runId: string,
	expiresAtMs: number,
): Promise<string> {
	const exp = Math.floor(expiresAtMs);
	const payload = `${TOKEN_PREFIX}:${runId}:${exp}`;
	const key = await importHmacKey(secret, ["sign"]);
	const sig = new Uint8Array(
		await crypto.subtle.sign("HMAC", key, new TextEncoder().encode(payload)),
	);
	return `${exp}.${toBase64Url(sig)}`;
}

export async function verifyFalsimArtifactToken(
	secret: string,
	token: string,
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
	const payload = `${TOKEN_PREFIX}:${runId}:${exp}`;
	const key = await importHmacKey(secret, ["verify"]);
	return crypto.subtle.verify(
		"HMAC",
		key,
		sigBytes as unknown as BufferSource,
		new TextEncoder().encode(payload),
	);
}

export function falsimArtifactR2Key(runId: string, name: string): string {
	const prefix = runId.startsWith("rootfs-") ? FALSIM_STAGING_PREFIX : FALSIM_R2_PREFIX;
	return `${prefix}/${runId}/${name}`;
}

/**
 * Handles run-scoped HMAC-authenticated uploads (single PUT and R2 multipart
 * for payloads > 100 MiB), downloads, and staging deletes at
 * `/falsim-artifacts/{runId}/{name}` backed by R2 (`GC_BUCKET`).
 */
export async function handleFalsimArtifactRoute(
	request: Request,
	url: URL,
	env: ControllerEnv,
): Promise<Response | null> {
	const prefix = "/falsim-artifacts/";
	if (!url.pathname.startsWith(prefix)) return null;
	const parts = url.pathname.slice(prefix.length).split("/").filter(Boolean);
	if (parts.length !== 2) {
		return Response.json({ message: "expected /falsim-artifacts/{runId}/{name}" }, { status: 400 });
	}
	const [runId, name] = parts;
	if (!SEGMENT_RE.test(runId) || !SEGMENT_RE.test(name)) {
		return Response.json({ message: "invalid runId or artifact name" }, { status: 400 });
	}
	const secret = ciArtifactSigningSecret(env);
	const auth = request.headers.get("Authorization") ?? "";
	const token = auth.startsWith("Bearer ") ? auth.slice(7).trim() : "";
	if (!(await verifyFalsimArtifactToken(secret, token, runId))) {
		return Response.json({ message: "invalid or expired falsim artifact token" }, { status: 401 });
	}
	const bucket = env.GC_BUCKET;
	if (!bucket) {
		return Response.json({ message: "GC_BUCKET is not configured" }, { status: 503 });
	}
	const key = falsimArtifactR2Key(runId, name);
	const isStaging = runId.startsWith("rootfs-");
	const customMetadata: Record<string, string> = isStaging
		? { kind: "falsim-rootfs-staging", expiresAt: String(Date.now() + STAGING_TTL_MS) }
		: { kind: "falsim-artifact", runId, name };

	const action = url.searchParams.get("action") ?? "";
	const uploadId = url.searchParams.get("uploadId") ?? "";

	// R2 multipart upload protocol (bypasses Cloudflare's 100 MiB single-request limit).
	if (request.method === "POST" && action === "create") {
		const contentType = request.headers.get("Content-Type") || "application/octet-stream";
		const mp = await bucket.createMultipartUpload(key, {
			httpMetadata: { contentType },
			customMetadata,
		});
		return Response.json({ ok: true, uploadId: mp.uploadId, key }, { status: 200 });
	}

	if (request.method === "PUT" && uploadId) {
		const partNum = Number(url.searchParams.get("partNumber"));
		if (!Number.isInteger(partNum) || partNum < 1 || partNum > 10_000) {
			return Response.json({ message: "invalid partNumber" }, { status: 400 });
		}
		if (!request.body) {
			return Response.json({ message: "empty part body" }, { status: 400 });
		}
		const mp = bucket.resumeMultipartUpload(key, uploadId);
		const uploaded = await mp.uploadPart(partNum, request.body);
		return Response.json(
			{ ok: true, partNumber: uploaded.partNumber, etag: uploaded.etag },
			{ status: 200 },
		);
	}

	if (request.method === "POST" && action === "complete" && uploadId) {
		const body = (await request.json()) as {
			parts?: Array<{ partNumber: number; etag: string }>;
		};
		if (!Array.isArray(body?.parts) || body.parts.length === 0) {
			return Response.json({ message: "parts array is required" }, { status: 400 });
		}
		const mp = bucket.resumeMultipartUpload(key, uploadId);
		const obj = await mp.complete(body.parts);
		return Response.json({ ok: true, key, size: obj.size }, { status: 200 });
	}

	if (request.method === "DELETE") {
		if (uploadId) {
			const mp = bucket.resumeMultipartUpload(key, uploadId);
			await mp.abort();
			return Response.json({ ok: true, aborted: true }, { status: 200 });
		}
		await bucket.delete(key);
		return Response.json({ ok: true, deleted: true }, { status: 200 });
	}

	if (request.method === "PUT") {
		if (!request.body) {
			return Response.json({ message: "empty body" }, { status: 400 });
		}
		const contentType = request.headers.get("Content-Type") || "application/octet-stream";
		const obj = await bucket.put(key, request.body, {
			httpMetadata: { contentType },
			customMetadata,
		});
		return Response.json({ ok: true, key, size: obj?.size ?? 0 }, { status: 200 });
	}

	if (request.method === "GET" || request.method === "HEAD") {
		const obj = await bucket.get(key);
		if (!obj) {
			return Response.json({ message: "artifact not found" }, { status: 404 });
		}
		const headers = new Headers();
		headers.set("Content-Type", obj.httpMetadata?.contentType || "application/octet-stream");
		headers.set("Content-Length", String(obj.size));
		if (request.method === "HEAD") {
			return new Response(null, { status: 200, headers });
		}
		return new Response(obj.body, { status: 200, headers });
	}

	return Response.json({ message: "method not allowed" }, { status: 405 });
}

/**
 * Deletes expired temporary Falsim rootfs staging payloads (`_falsim_staging/*`)
 * from `GC_BUCKET` during the controller's scheduled GC sweep.
 */
export async function sweepFalsimStagingObjects(
	bucket: R2Bucket | undefined,
	nowMs = Date.now(),
): Promise<number> {
	if (!bucket) return 0;
	let deleted = 0;
	let cursor: string | undefined;
	do {
		const list = await bucket.list({
			prefix: `${FALSIM_STAGING_PREFIX}/`,
			cursor,
			include: ["customMetadata"],
			limit: 500,
		});
		const expiredKeys: string[] = [];
		for (const obj of list.objects) {
			const rawExp = obj.customMetadata?.expiresAt;
			const exp = rawExp ? Number(rawExp) : obj.uploaded.getTime() + STAGING_TTL_MS;
			if (Number.isFinite(exp) && exp <= nowMs) {
				expiredKeys.push(obj.key);
			}
		}
		if (expiredKeys.length > 0) {
			await bucket.delete(expiredKeys);
			deleted += expiredKeys.length;
		}
		cursor = list.truncated ? list.cursor : undefined;
	} while (cursor);
	return deleted;
}
