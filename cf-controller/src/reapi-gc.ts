// R2 garbage collection for Hotbed's REAPI v2 CAS/Action Cache objects
// (oversized blobs and EROFS indexes under `_reapi/v2/`, plus cladefsd Packed
// CAS packs/manifests/AC entries under `_cas/`, both disjoint from Crockford
// base32 CladeFS cell prefixes).

export const DEFAULT_REAPI_R2_PREFIX = "_reapi/v2";
export const DEFAULT_PACKED_CAS_R2_PREFIX = "_cas";
export const DEFAULT_REAPI_TTL_DAYS = 14;
export const DEFAULT_REAPI_GC_MAX_OBJECTS = 5000;

export interface ReapiGcOptions {
	prefix?: string;
	maxAgeDays?: number;
	dryRun?: boolean;
	maxObjects?: number;
	nowMs?: number;
}

export interface ReapiGcResult {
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
 * Sweeps expired REAPI v2 CAS/Action Cache objects and cladefsd Packed CAS
 * (`_cas/`) pack/manifest/AC objects from R2 whose upload timestamp is older
 * than `maxAgeDays` days. Runs safely in bounded passes so a single cron
 * invocation or RPC never exceeds Cloudflare Worker CPU limits.
 */
export async function sweepReapiCache(
	bucket: R2Bucket | undefined,
	opts: ReapiGcOptions = {},
): Promise<ReapiGcResult> {
	const customPrefix = opts.prefix?.replace(/^\/+|\/+$/g, "") ?? "";
	const prefix = customPrefix || DEFAULT_REAPI_R2_PREFIX;
	const prefixes = customPrefix
		? [customPrefix]
		: [DEFAULT_REAPI_R2_PREFIX, DEFAULT_PACKED_CAS_R2_PREFIX];
	const maxAgeDays =
		opts.maxAgeDays && opts.maxAgeDays > 0 ? opts.maxAgeDays : DEFAULT_REAPI_TTL_DAYS;
	const dryRun = Boolean(opts.dryRun);
	const maxObjects =
		opts.maxObjects && opts.maxObjects > 0 ? opts.maxObjects : DEFAULT_REAPI_GC_MAX_OBJECTS;
	const nowMs = opts.nowMs ?? Date.now();
	const cutoffMs = nowMs - maxAgeDays * 86_400_000;

	const result: ReapiGcResult = {
		dryRun,
		prefix,
		maxAgeDays,
		scannedObjects: 0,
		scannedBytes: 0,
		deletedObjects: 0,
		deletedBytes: 0,
		truncated: false,
	};
	if (!bucket) {
		return result;
	}

	const toDelete: string[] = [];

	const flushDeletes = async () => {
		if (dryRun || toDelete.length === 0) {
			toDelete.length = 0;
			return;
		}
		// R2 delete accepts up to 1000 keys per batch call.
		for (let i = 0; i < toDelete.length; i += 1000) {
			await bucket.delete(toDelete.slice(i, i + 1000));
		}
		toDelete.length = 0;
	};

	for (const pfx of prefixes) {
		let cursor: string | undefined;
		const listPrefix = `${pfx}/`;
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
			});
			for (const obj of page.objects) {
				result.scannedObjects++;
				result.scannedBytes += obj.size;
				if (obj.uploaded.getTime() < cutoffMs) {
					result.deletedObjects++;
					result.deletedBytes += obj.size;
					if (!dryRun) {
						toDelete.push(obj.key);
					}
				}
			}
			if (toDelete.length >= 1000) {
				await flushDeletes();
			}
			if (!page.truncated || !page.cursor) {
				break;
			}
			cursor = page.cursor;
			if (result.scannedObjects >= maxObjects) {
				result.truncated = true;
				break;
			}
		}
		if (result.truncated) {
			break;
		}
	}

	await flushDeletes();
	return result;
}
