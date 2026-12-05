// R2 Object Store archival and TTL expiration for Hotbed CI logs, large job outputs,
// and artifacts stored under `_ci/` (disjoint from CladeFS Crockford base32 cell prefixes
// and `_reapi/v2` / `_cas`).

export const DEFAULT_CI_R2_PREFIX = "_ci";
export const DEFAULT_CI_TTL_DAYS = 14;
export const DEFAULT_CI_GC_MAX_OBJECTS = 5000;
export const CI_OUTPUT_INLINE_MAX_BYTES = 4096;
export const CI_R2_OUTPUT_PREFIX = "r2://";

export interface CIGcOptions {
	prefix?: string;
	maxAgeDays?: number;
	dryRun?: boolean;
	maxObjects?: number;
	nowMs?: number;
}

export interface CIGcResult {
	dryRun: boolean;
	prefix: string;
	maxAgeDays: number;
	scannedObjects: number;
	scannedBytes: number;
	deletedObjects: number;
	deletedBytes: number;
	truncated: boolean;
}

/**
 * Compresses bytes using Cloudflare Workers' native Web Streams gzip compressor.
 */
export async function gzipBytes(input: Uint8Array): Promise<Uint8Array> {
	const cs = new CompressionStream("gzip");
	const writer = cs.writable.getWriter();
	const writePromise = writer.write(input as unknown as BufferSource).then(() => writer.close());
	const out = new Uint8Array(await new Response(cs.readable).arrayBuffer());
	await writePromise;
	return out;
}

/**
 * Decompresses gzipped bytes from R2 without keeping local disk copies.
 */
export async function gunzipBytes(input: Uint8Array): Promise<Uint8Array> {
	const ds = new DecompressionStream("gzip");
	const writer = ds.writable.getWriter();
	const writePromise = writer.write(input as unknown as BufferSource).then(() => writer.close());
	const out = new Uint8Array(await new Response(ds.readable).arrayBuffer());
	await writePromise;
	return out;
}

/**
 * Sweeps expired CI logs, large outputs, and artifacts under `_ci/` in R2.
 * Honors custom `expiresAt` R2 metadata when present, falling back to `uploaded + maxAgeDays`.
 */
export async function sweepCIObjects(
	bucket: R2Bucket | undefined,
	opts: CIGcOptions = {},
): Promise<CIGcResult> {
	const prefix = (opts.prefix?.replace(/^\/+|\/+$/g, "") ?? "") || DEFAULT_CI_R2_PREFIX;
	const maxAgeDays = opts.maxAgeDays && opts.maxAgeDays > 0 ? opts.maxAgeDays : DEFAULT_CI_TTL_DAYS;
	const dryRun = Boolean(opts.dryRun);
	const maxObjects =
		opts.maxObjects && opts.maxObjects > 0 ? opts.maxObjects : DEFAULT_CI_GC_MAX_OBJECTS;
	const nowMs = opts.nowMs ?? Date.now();
	const cutoffMs = nowMs - maxAgeDays * 86_400_000;

	const result: CIGcResult = {
		dryRun,
		prefix,
		maxAgeDays,
		scannedObjects: 0,
		scannedBytes: 0,
		deletedObjects: 0,
		deletedBytes: 0,
		truncated: false,
	};
	if (!bucket) return result;

	const toDelete: string[] = [];
	const flushDeletes = async () => {
		if (dryRun || toDelete.length === 0) {
			toDelete.length = 0;
			return;
		}
		for (let i = 0; i < toDelete.length; i += 1000) {
			await bucket.delete(toDelete.slice(i, i + 1000));
		}
		toDelete.length = 0;
	};

	let cursor: string | undefined;
	const listPrefix = `${prefix}/`;
	for (;;) {
		const remaining = maxObjects - result.scannedObjects;
		if (remaining <= 0) {
			result.truncated = true;
			break;
		}
		const page = await bucket.list({
			prefix: listPrefix,
			limit: Math.min(1000, remaining),
			cursor,
			include: ["customMetadata"],
		});
		for (const obj of page.objects) {
			result.scannedObjects++;
			result.scannedBytes += obj.size;
			const metaExp = Number(obj.customMetadata?.expiresAt ?? "0");
			const expired = metaExp > 0 ? metaExp <= nowMs : obj.uploaded.getTime() < cutoffMs;
			if (expired) {
				result.deletedObjects++;
				result.deletedBytes += obj.size;
				if (!dryRun) toDelete.push(obj.key);
			}
		}
		if (toDelete.length >= 1000) await flushDeletes();
		if (!page.truncated || !page.cursor) break;
		cursor = page.cursor;
		if (result.scannedObjects >= maxObjects) {
			result.truncated = true;
			break;
		}
	}

	await flushDeletes();
	return result;
}
