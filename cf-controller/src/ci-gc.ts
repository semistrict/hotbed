// R2 Object Store archival and TTL expiration for Hotbed CI logs, large job outputs,
// and artifacts stored under `_ci/` (disjoint from CladeFS Crockford base32 cell prefixes).

import { utf8SafePageLength } from "./settle.ts";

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

export class GzippedBodyTooLargeError extends Error {
	constructor(readonly maxBytes: number) {
		super(`decompressed body exceeds limit of ${maxBytes} bytes`);
		this.name = "GzippedBodyTooLargeError";
	}
}

/**
 * Pumps a gzipped ReadableStream or Uint8Array through DecompressionStream with
 * tight backpressure, invoking `onChunk(chunk)` for each decompressed chunk.
 * Returning `false` from `onChunk` (or throwing) stops early and guarantees
 * both the DecompressionStream and upstream R2 body are cancelled before
 * returning so Cloudflare Workers never warns about stalled response bodies.
 */
async function pumpDecompress(
	source: ReadableStream<Uint8Array> | Uint8Array,
	onChunk: (chunk: Uint8Array) => boolean,
): Promise<{ hitEof: boolean; stoppedEarly: boolean }> {
	const rawStream =
		source instanceof Uint8Array
			? new ReadableStream<Uint8Array>({
					start(controller) {
						controller.enqueue(source);
						controller.close();
					},
				})
			: source;

	const ds = new DecompressionStream("gzip") as unknown as TransformStream<Uint8Array, Uint8Array>;
	const rawReader = rawStream.getReader();
	const writer = ds.writable.getWriter();
	const reader = ds.readable.getReader();

	let stopPump = false;
	let pumpErr: unknown;
	const pump = (async () => {
		try {
			while (!stopPump) {
				const { done, value } = await rawReader.read();
				if (done) {
					if (!stopPump) await writer.close();
					return;
				}
				if (stopPump) return;
				if (value && value.byteLength > 0) {
					await writer.write(value);
				}
			}
		} catch (err) {
			if (!stopPump) {
				pumpErr = err;
				await writer.abort(err).catch(() => {});
			}
		}
	})();

	let hitEof = false;
	let stoppedEarly = false;

	try {
		for (;;) {
			const { done, value } = await reader.read();
			if (done) {
				hitEof = true;
				break;
			}
			if (!value || value.byteLength === 0) continue;
			if (!onChunk(value)) {
				stoppedEarly = true;
				break;
			}
		}
	} finally {
		stopPump = true;
		if (!hitEof) {
			await reader.cancel().catch(() => {});
			await rawReader.cancel().catch(() => {});
			await writer.abort().catch(() => {});
		}
		await pump;
		reader.releaseLock();
		rawReader.releaseLock();
		writer.releaseLock();
	}
	if (!stoppedEarly && pumpErr !== undefined) {
		throw pumpErr;
	}
	return { hitEof, stoppedEarly };
}

/**
 * Streams a gzipped R2 body through DecompressionStream into a single Uint8Array
 * without holding both the compressed and decompressed buffers in memory at once.
 * Cancels the upstream stream immediately and throws GzippedBodyTooLargeError if
 * the decompressed output exceeds `maxBytes`.
 */
export async function readGzippedR2Bytes(
	source: ReadableStream<Uint8Array> | Uint8Array,
	maxBytes: number,
): Promise<Uint8Array> {
	const parts: Uint8Array[] = [];
	let total = 0;
	await pumpDecompress(source, (value) => {
		total += value.byteLength;
		if (maxBytes > 0 && total > maxBytes) {
			throw new GzippedBodyTooLargeError(maxBytes);
		}
		parts.push(value.slice());
		return true;
	});
	const out = new Uint8Array(total);
	let off = 0;
	for (const p of parts) {
		out.set(p, off);
		off += p.byteLength;
	}
	return out;
}

/**
 * Streams a gzipped R2 body through DecompressionStream and extracts only the
 * UTF-8-safe page `[afterOff, afterOff + maxBytes)`. Keeps peak memory bounded
 * to `max(maxBytes, 4)` instead of inflating a full multi-MiB log, and cancels
 * the upstream stream early once the page is full whenever `knownTotalBytes` is
 * already known (from R2 customMetadata or `ci_jobs.log_bytes_raw`).
 */
export async function readGzippedR2Slice(
	source: ReadableStream<Uint8Array> | Uint8Array,
	afterOff: number,
	maxBytes: number,
	knownTotalBytes = 0,
): Promise<{
	slice: Uint8Array;
	start: number;
	totalBytes: number;
	eof: boolean;
}> {
	const startOff = Math.max(0, afterOff);
	if (knownTotalBytes > 0 && startOff >= knownTotalBytes) {
		if (!(source instanceof Uint8Array)) {
			await source.cancel().catch(() => {});
		}
		return {
			slice: new Uint8Array(0),
			start: knownTotalBytes,
			totalBytes: knownTotalBytes,
			eof: true,
		};
	}

	// Hold at least 4 bytes so a 2..4-byte UTF-8 sequence starting at startOff
	// completes intact even when maxBytes < 4 (#16599).
	const readBudget = Math.max(maxBytes, 4);
	let pos = 0;
	const parts: Uint8Array[] = [];
	let collected = 0;

	const { hitEof, stoppedEarly } = await pumpDecompress(source, (value) => {
		const chunkStart = pos;
		const chunkEnd = pos + value.byteLength;
		pos = chunkEnd;
		if (chunkEnd <= startOff) return true;
		if (collected < readBudget) {
			const relStart = Math.max(0, startOff - chunkStart);
			const need = readBudget - collected;
			const relEnd = Math.min(value.byteLength, relStart + need);
			const take = value.subarray(relStart, relEnd);
			parts.push(take.slice());
			collected += take.byteLength;
		}
		return !(collected >= readBudget && knownTotalBytes > 0);
	});

	const buf = new Uint8Array(collected);
	let off = 0;
	for (const p of parts) {
		buf.set(p, off);
		off += p.byteLength;
	}
	const totalBytes = stoppedEarly ? Math.max(knownTotalBytes, pos) : pos;
	const start = Math.min(startOff, totalBytes);
	const atEndOfStream = hitEof && start + collected >= totalBytes;
	const safeLen = utf8SafePageLength(buf, maxBytes, atEndOfStream);
	const slice = buf.subarray(0, safeLen);
	const eof = start + slice.byteLength >= totalBytes;
	return { slice, start, totalBytes, eof };
}

/**
 * Returns the last `tailLines` newline-delimited lines of `text`, preserving
 * whether `text` ended with a trailing newline.
 */
export function sliceTailLines(text: string, tailLines: number): string {
	if (tailLines <= 0 || text.length === 0) return "";
	const hasTrailingNewline = text.endsWith("\n");
	const body = hasTrailingNewline ? text.slice(0, -1) : text;
	const lines = body.split("\n");
	if (lines.length <= tailLines) return text;
	const kept = lines.slice(lines.length - tailLines).join("\n");
	return hasTrailingNewline ? `${kept}\n` : kept;
}

/**
 * Streams a gzipped R2 body through DecompressionStream, keeping only a bounded
 * rolling window of the last `maxBytes` bytes in memory, and returns the last
 * `tailLines` lines cleanly aligned on a UTF-8 character boundary.
 */
export async function readGzippedR2Tail(
	source: ReadableStream<Uint8Array> | Uint8Array,
	tailLines: number,
	maxBytes: number,
): Promise<{
	text: string;
	totalBytes: number;
	eof: boolean;
}> {
	const windowBudget = Math.max(maxBytes, 4);
	// Keep up to 3 extra bytes so advancing past a sliced multi-byte UTF-8
	// sequence at the front still leaves up to `maxBytes` intact.
	const keepBytes = windowBudget + 3;
	const chunks: Uint8Array[] = [];
	let buffered = 0;
	let totalBytes = 0;

	await pumpDecompress(source, (value) => {
		totalBytes += value.byteLength;
		if (value.byteLength >= keepBytes) {
			const tail = value.subarray(value.byteLength - keepBytes).slice();
			chunks.length = 0;
			chunks.push(tail);
			buffered = tail.byteLength;
			return true;
		}
		chunks.push(value.slice());
		buffered += value.byteLength;
		while (chunks.length > 1 && buffered - chunks[0]!.byteLength >= keepBytes) {
			buffered -= chunks.shift()!.byteLength;
		}
		return true;
	});

	if (buffered === 0) {
		return { text: "", totalBytes, eof: true };
	}
	const merged = new Uint8Array(buffered);
	let off = 0;
	for (const c of chunks) {
		merged.set(c, off);
		off += c.byteLength;
	}
	let startIdx = Math.max(0, merged.byteLength - maxBytes);
	const trimmedFront = totalBytes > merged.byteLength - startIdx;
	if (trimmedFront) {
		// Skip up to 3 leading UTF-8 continuation bytes (10xxxxxx) if the front
		// cut landed inside a multi-byte character.
		let skipped = 0;
		while (startIdx < merged.byteLength && skipped < 3 && (merged[startIdx]! & 0xc0) === 0x80) {
			startIdx++;
			skipped++;
		}
	}
	const decoded = new TextDecoder().decode(merged.subarray(startIdx));
	return {
		text: sliceTailLines(decoded, tailLines),
		totalBytes,
		eof: true,
	};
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
