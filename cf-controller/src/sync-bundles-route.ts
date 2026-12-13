import { DEFAULT_CI_R2_PREFIX } from "./ci-gc.ts";
import { ErrorCode } from "./errors.ts";

export const SAFE_SYNC_BUNDLE_ID_RE = /^[a-zA-Z0-9._-]{8,128}$/;
const SYNC_BUNDLE_TTL_MS = 24 * 3600_000;

export function syncBundleR2Key(clusterId: string, bundleId: string): string {
	const safeCluster = clusterId.replace(/[^a-zA-Z0-9._-]/g, "_") || "default";
	return `${DEFAULT_CI_R2_PREFIX}/${safeCluster}/sync-bundles/${bundleId}`;
}

/**
 * Authenticated R2 staging route for large workspace sync bundles that exceed
 * Cloudflare Workers' 100 MiB single-request body limit (`/sync-bundles/{id}`).
 * Supports single-shot PUT and R2 multipart upload (`?uploads`, `?uploadId=...`).
 * Staged objects are stored under `_ci/{clusterId}/sync-bundles/{id}` and deleted
 * by `WorkspaceService/Sync` immediately after streaming to the worker (with a
 * 24h `expiresAt` TTL swept by `sweepCIObjects` if a client crashes mid-upload).
 */
export async function handleSyncBundleRoute(
	request: Request,
	url: URL,
	bucket: R2Bucket | undefined,
	clusterId: string,
	nowMs: number,
): Promise<Response> {
	const prefix = "/sync-bundles/";
	const rawId = url.pathname.slice(prefix.length);
	if (!rawId || rawId.includes("/") || !SAFE_SYNC_BUNDLE_ID_RE.test(rawId)) {
		return Response.json(
			{ code: ErrorCode.InvalidArgs, message: "invalid sync bundle ID" },
			{ status: 400 },
		);
	}
	if (!bucket) {
		return Response.json(
			{ code: ErrorCode.Conflict, message: "R2 staging bucket is not configured" },
			{ status: 503 },
		);
	}
	const r2Key = syncBundleR2Key(clusterId, rawId);
	const expiresAt = String(nowMs + SYNC_BUNDLE_TTL_MS);

	// Multipart start: POST /sync-bundles/{id}?uploads
	if (request.method === "POST" && url.searchParams.has("uploads")) {
		const up = await bucket.createMultipartUpload(r2Key, {
			httpMetadata: { contentType: "application/octet-stream" },
			customMetadata: { expiresAt },
		});
		return Response.json({ uploadId: up.uploadId, key: r2Key });
	}

	// Multipart part upload: PUT /sync-bundles/{id}?uploadId=ID&partNumber=N
	if (request.method === "PUT" && url.searchParams.has("uploadId")) {
		const uploadId = url.searchParams.get("uploadId") ?? "";
		const partNum = Number(url.searchParams.get("partNumber"));
		if (!uploadId || !Number.isInteger(partNum) || partNum < 1 || partNum > 10000) {
			return Response.json(
				{ code: ErrorCode.InvalidArgs, message: "invalid uploadId or partNumber" },
				{ status: 400 },
			);
		}
		if (!request.body) {
			return Response.json(
				{ code: ErrorCode.InvalidArgs, message: "missing request body" },
				{ status: 400 },
			);
		}
		const up = bucket.resumeMultipartUpload(r2Key, uploadId);
		const part = await up.uploadPart(partNum, request.body);
		return Response.json({ partNumber: part.partNumber, etag: part.etag });
	}

	// Multipart complete: POST /sync-bundles/{id}?uploadId=ID
	if (request.method === "POST" && url.searchParams.has("uploadId")) {
		const uploadId = url.searchParams.get("uploadId") ?? "";
		if (!uploadId) {
			return Response.json(
				{ code: ErrorCode.InvalidArgs, message: "missing uploadId" },
				{ status: 400 },
			);
		}
		const body = (await request.json().catch(() => null)) as {
			parts?: Array<{ partNumber: number; etag: string }>;
		} | null;
		if (!body || !Array.isArray(body.parts) || body.parts.length === 0) {
			return Response.json(
				{ code: ErrorCode.InvalidArgs, message: "parts array is required" },
				{ status: 400 },
			);
		}
		const completedParts: R2UploadedPart[] = [];
		for (const p of body.parts) {
			if (
				!Number.isInteger(p.partNumber) ||
				p.partNumber < 1 ||
				typeof p.etag !== "string" ||
				!p.etag
			) {
				return Response.json(
					{ code: ErrorCode.InvalidArgs, message: "invalid part entry" },
					{ status: 400 },
				);
			}
			completedParts.push({ partNumber: p.partNumber, etag: p.etag });
		}
		completedParts.sort((a, b) => a.partNumber - b.partNumber);
		const up = bucket.resumeMultipartUpload(r2Key, uploadId);
		const obj = await up.complete(completedParts);
		return Response.json({ ok: true, key: r2Key, size: obj.size, etag: obj.etag });
	}

	// Multipart abort: DELETE /sync-bundles/{id}?uploadId=ID
	if (request.method === "DELETE" && url.searchParams.has("uploadId")) {
		const uploadId = url.searchParams.get("uploadId") ?? "";
		if (!uploadId) {
			return Response.json(
				{ code: ErrorCode.InvalidArgs, message: "missing uploadId" },
				{ status: 400 },
			);
		}
		const up = bucket.resumeMultipartUpload(r2Key, uploadId);
		await up.abort();
		return Response.json({ ok: true });
	}

	// Single-shot upload: PUT /sync-bundles/{id}
	if (request.method === "PUT") {
		if (!request.body) {
			return Response.json(
				{ code: ErrorCode.InvalidArgs, message: "missing request body" },
				{ status: 400 },
			);
		}
		const obj = await bucket.put(r2Key, request.body, {
			httpMetadata: { contentType: "application/octet-stream" },
			customMetadata: { expiresAt },
		});
		return Response.json({ ok: true, key: r2Key, size: obj?.size ?? 0, etag: obj?.etag ?? "" });
	}

	return Response.json(
		{ code: ErrorCode.InvalidArgs, message: "unsupported method on /sync-bundles/" },
		{ status: 405 },
	);
}
