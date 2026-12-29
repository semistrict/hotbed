import { ciArtifactSigningSecret } from "./ci-artifacts-route.ts";
import type { ControllerEnv } from "./controller-do.ts";

const SEGMENT_RE = /^[a-zA-Z0-9._-]{1,128}$/;
const TOKEN_PREFIX = "falsim-art-v1";
const FALSIM_R2_PREFIX = "falsim-artifacts";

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

/**
 * Handles run-scoped HMAC-authenticated uploads and downloads at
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
	const key = `${FALSIM_R2_PREFIX}/${runId}/${name}`;

	if (request.method === "PUT") {
		if (!request.body) {
			return Response.json({ message: "empty body" }, { status: 400 });
		}
		const contentType = request.headers.get("Content-Type") || "application/octet-stream";
		const obj = await bucket.put(key, request.body, {
			httpMetadata: { contentType },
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
