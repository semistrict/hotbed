import { isOrgAdminCaller } from "./auth.ts";
import { normalizeArtifactKey } from "./builds.ts";
import type { ControllerEnv } from "./controller-do.ts";
import { isWorkOSEnabled } from "./workos.ts";
import { edgeCaller, resolveEdgeRouting, withSetCookie } from "./workos-routes.ts";

async function authorizeArtifactWrite(
	request: Request,
	url: URL,
	env: ControllerEnv,
): Promise<{ ok: true; setCookie?: string } | { ok: false; response: Response }> {
	let setCookie: string | undefined;
	try {
		const routing = await resolveEdgeRouting(request, url, env, {
			allowTopLevelNavigate: false,
		});
		setCookie = routing.setCookie;
		if (routing.needsOrgSelection) {
			return {
				ok: false,
				response: withSetCookie(
					Response.json({ message: "organization selection required" }, { status: 403 }),
					setCookie,
				),
			};
		}
		const caller = await edgeCaller(request, env, routing, { allowTopLevelNavigate: false });
		if (!isOrgAdminCaller(caller)) {
			return {
				ok: false,
				response: withSetCookie(
					Response.json(
						{ message: "uploading managed artifacts is restricted to organization admins" },
						{ status: 403 },
					),
					setCookie,
				),
			};
		}
		if (isWorkOSEnabled(env) && routing.doName !== "default" && !routing.globalAdmin) {
			return {
				ok: false,
				response: withSetCookie(
					Response.json(
						{ message: "uploading managed artifacts is restricted to the default organization" },
						{ status: 403 },
					),
					setCookie,
				),
			};
		}
		return { ok: true, setCookie };
	} catch (err) {
		const msg = err instanceof Error ? err.message : "authentication required";
		return {
			ok: false,
			response: withSetCookie(Response.json({ message: msg }, { status: 401 }), setCookie),
		};
	}
}

/**
 * Handles admin-authenticated writes to `/artifacts/{key}` directly at the
 * Worker edge against `BUILDS_BUCKET` (no DO wakeup, supports R2 multipart
 * uploads so >100 MiB binaries such as machined-linux-amd64 upload cleanly
 * without hitting Cloudflare API 100 MiB proxy limits).
 *
 * Protocol:
 * - Single-shot (< 100 MiB):
 *     PUT  /artifacts/{key}                         -> streams body into R2
 * - Multipart (any size):
 *     POST /artifacts/{key}?uploads                 -> { uploadId, key }
 *     PUT  /artifacts/{key}?uploadId=ID&partNumber=N -> { partNumber, etag }
 *     POST /artifacts/{key}?uploadId=ID             -> body { parts: [{ partNumber, etag }] } -> completes upload
 *     DELETE /artifacts/{key}?uploadId=ID           -> aborts upload
 */
export async function handleArtifactWriteRoute(
	request: Request,
	url: URL,
	env: ControllerEnv,
): Promise<Response | null> {
	if (!url.pathname.startsWith("/artifacts/")) return null;
	if (request.method === "GET" || request.method === "HEAD") return null;

	const auth = await authorizeArtifactWrite(request, url, env);
	if (!auth.ok) return auth.response;

	const key = normalizeArtifactKey(url.pathname.slice("/artifacts/".length));
	if (!key) {
		return withSetCookie(
			Response.json({ message: "invalid artifact path" }, { status: 400 }),
			auth.setCookie,
		);
	}
	const bucket = env.BUILDS_BUCKET;
	if (!bucket) {
		return withSetCookie(
			Response.json(
				{ message: "BUILDS_BUCKET is not configured on this controller" },
				{ status: 503 },
			),
			auth.setCookie,
		);
	}

	const r2Key = `artifacts/${key}`;
	const uploadId = url.searchParams.get("uploadId")?.trim() ?? "";

	// Multipart start: POST /artifacts/{key}?uploads
	if (request.method === "POST" && url.searchParams.has("uploads")) {
		const upload = await bucket.createMultipartUpload(r2Key, {
			httpMetadata: { contentType: "application/octet-stream" },
		});
		return withSetCookie(
			Response.json({ ok: true, key, uploadId: upload.uploadId }, { status: 201 }),
			auth.setCookie,
		);
	}

	// Multipart part upload: PUT /artifacts/{key}?uploadId=ID&partNumber=N
	if (request.method === "PUT" && uploadId) {
		const rawPart = url.searchParams.get("partNumber") ?? "";
		if (!/^\d+$/.test(rawPart)) {
			return withSetCookie(
				Response.json({ message: "partNumber must be a positive integer" }, { status: 400 }),
				auth.setCookie,
			);
		}
		const partNumber = Number(rawPart);
		if (!Number.isSafeInteger(partNumber) || partNumber < 1 || partNumber > 10000) {
			return withSetCookie(
				Response.json({ message: "partNumber must be between 1 and 10000" }, { status: 400 }),
				auth.setCookie,
			);
		}
		if (!request.body) {
			return withSetCookie(
				Response.json({ message: "empty part body" }, { status: 400 }),
				auth.setCookie,
			);
		}
		const upload = bucket.resumeMultipartUpload(r2Key, uploadId);
		const uploaded = await upload.uploadPart(partNumber, request.body);
		return withSetCookie(
			Response.json({ ok: true, partNumber: uploaded.partNumber, etag: uploaded.etag }),
			auth.setCookie,
		);
	}

	// Multipart complete: POST /artifacts/{key}?uploadId=ID
	if (request.method === "POST" && uploadId) {
		let parsed: { parts?: Array<{ partNumber?: unknown; etag?: unknown }> };
		try {
			parsed = (await request.json()) as {
				parts?: Array<{ partNumber?: unknown; etag?: unknown }>;
			};
		} catch {
			return withSetCookie(
				Response.json({ message: "invalid JSON body" }, { status: 400 }),
				auth.setCookie,
			);
		}
		const rawParts = parsed.parts;
		if (!Array.isArray(rawParts) || rawParts.length === 0) {
			return withSetCookie(
				Response.json({ message: "parts array is required" }, { status: 400 }),
				auth.setCookie,
			);
		}
		const parts: R2UploadedPart[] = [];
		for (const p of rawParts) {
			if (typeof p.partNumber !== "number" || typeof p.etag !== "string" || !p.etag) {
				return withSetCookie(
					Response.json(
						{ message: "each part requires numeric partNumber and non-empty etag" },
						{ status: 400 },
					),
					auth.setCookie,
				);
			}
			parts.push({ partNumber: p.partNumber, etag: p.etag });
		}
		const upload = bucket.resumeMultipartUpload(r2Key, uploadId);
		const obj = await upload.complete(parts);
		return withSetCookie(
			Response.json({ ok: true, key, size: obj.size, etag: obj.httpEtag }),
			auth.setCookie,
		);
	}

	// Multipart abort: DELETE /artifacts/{key}?uploadId=ID
	if (request.method === "DELETE" && uploadId) {
		const upload = bucket.resumeMultipartUpload(r2Key, uploadId);
		await upload.abort();
		return withSetCookie(Response.json({ ok: true, aborted: true, key }), auth.setCookie);
	}

	// Single-shot upload: PUT /artifacts/{key}
	if (request.method === "PUT") {
		if (!request.body) {
			return withSetCookie(
				Response.json({ message: "empty request body" }, { status: 400 }),
				auth.setCookie,
			);
		}
		const obj = await bucket.put(r2Key, request.body, {
			httpMetadata: { contentType: "application/octet-stream" },
		});
		return withSetCookie(
			Response.json({ ok: true, key, size: obj.size, etag: obj.httpEtag }, { status: 201 }),
			auth.setCookie,
		);
	}

	return withSetCookie(
		new Response("Method Not Allowed", {
			status: 405,
			headers: { Allow: "GET, HEAD, PUT, POST, DELETE" },
		}),
		auth.setCookie,
	);
}
