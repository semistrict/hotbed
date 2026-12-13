import { describe, expect, it } from "vitest";
import { handleSyncBundleRoute, syncBundleR2Key } from "./sync-bundles-route.ts";

function makeMemoryR2(): R2Bucket {
	const store = new Map<string, { data: Uint8Array; customMetadata?: Record<string, string> }>();
	const uploads = new Map<
		string,
		{ key: string; customMetadata?: Record<string, string>; parts: Map<number, Uint8Array> }
	>();
	let nextUpload = 1;

	return {
		async put(
			key: string,
			value: ReadableStream | ArrayBuffer | Uint8Array | string,
			opts?: R2PutOptions,
		) {
			const bytes =
				value instanceof Uint8Array
					? value
					: value instanceof ArrayBuffer
						? new Uint8Array(value)
						: typeof value === "string"
							? new TextEncoder().encode(value)
							: new Uint8Array(await new Response(value).arrayBuffer());
			store.set(key, { data: bytes, customMetadata: opts?.customMetadata });
			return { key, size: bytes.byteLength, etag: `etag-${bytes.byteLength}` } as R2Object;
		},
		async get(key: string) {
			const entry = store.get(key);
			if (!entry) return null;
			return {
				key,
				size: entry.data.byteLength,
				etag: `etag-${entry.data.byteLength}`,
				customMetadata: entry.customMetadata,
				body: new ReadableStream({
					start(ctrl) {
						ctrl.enqueue(entry.data);
						ctrl.close();
					},
				}),
				async arrayBuffer() {
					return entry.data.buffer.slice(
						entry.data.byteOffset,
						entry.data.byteOffset + entry.data.byteLength,
					);
				},
			} as unknown as R2ObjectBody;
		},
		async delete(key: string | string[]) {
			for (const k of Array.isArray(key) ? key : [key]) store.delete(k);
		},
		async createMultipartUpload(key: string, opts?: R2MultipartOptions) {
			const uploadId = `up-${nextUpload++}`;
			uploads.set(uploadId, { key, customMetadata: opts?.customMetadata, parts: new Map() });
			return { key, uploadId } as unknown as R2MultipartUpload;
		},
		resumeMultipartUpload(key: string, uploadId: string) {
			const rec = uploads.get(uploadId);
			if (!rec || rec.key !== key) throw new Error(`unknown upload ${uploadId}`);
			return {
				key,
				uploadId,
				async uploadPart(partNumber: number, value: ReadableStream | ArrayBuffer | Uint8Array) {
					const bytes =
						value instanceof Uint8Array
							? value
							: value instanceof ArrayBuffer
								? new Uint8Array(value)
								: new Uint8Array(await new Response(value).arrayBuffer());
					rec.parts.set(partNumber, bytes);
					return { partNumber, etag: `etag-p${partNumber}` };
				},
				async complete(parts: R2UploadedPart[]) {
					const ordered = parts.map((p) => {
						const b = rec.parts.get(p.partNumber);
						if (!b) throw new Error(`missing part ${p.partNumber}`);
						return b;
					});
					const total = ordered.reduce((s, b) => s + b.byteLength, 0);
					const joined = new Uint8Array(total);
					let off = 0;
					for (const b of ordered) {
						joined.set(b, off);
						off += b.byteLength;
					}
					store.set(key, { data: joined, customMetadata: rec.customMetadata });
					uploads.delete(uploadId);
					return { key, size: joined.byteLength, etag: `etag-mp-${total}` } as R2Object;
				},
				async abort() {
					uploads.delete(uploadId);
				},
			} as unknown as R2MultipartUpload;
		},
	} as unknown as R2Bucket;
}

describe("handleSyncBundleRoute", () => {
	it("supports multipart upload round-trip with expiresAt metadata", async () => {
		const bucket = makeMemoryR2();
		const now = 1_700_000_000_000;
		const id = "sync-abcdef0123456789";
		const base = `https://hotbed.test/sync-bundles/${id}`;

		const startRes = await handleSyncBundleRoute(
			new Request(`${base}?uploads`, { method: "POST" }),
			new URL(`${base}?uploads`),
			bucket,
			"cluster-1",
			now,
		);
		expect(startRes.status).toBe(200);
		const { uploadId } = (await startRes.json()) as { uploadId: string };
		expect(uploadId).toBeTruthy();

		const p1 = new TextEncoder().encode("part-one-bytes-");
		const p2 = new TextEncoder().encode("part-two-bytes");
		const r1 = await handleSyncBundleRoute(
			new Request(`${base}?uploadId=${uploadId}&partNumber=1`, { method: "PUT", body: p1 }),
			new URL(`${base}?uploadId=${uploadId}&partNumber=1`),
			bucket,
			"cluster-1",
			now,
		);
		expect(r1.status).toBe(200);
		const part1 = (await r1.json()) as { partNumber: number; etag: string };

		const r2 = await handleSyncBundleRoute(
			new Request(`${base}?uploadId=${uploadId}&partNumber=2`, { method: "PUT", body: p2 }),
			new URL(`${base}?uploadId=${uploadId}&partNumber=2`),
			bucket,
			"cluster-1",
			now,
		);
		expect(r2.status).toBe(200);
		const part2 = (await r2.json()) as { partNumber: number; etag: string };

		const compRes = await handleSyncBundleRoute(
			new Request(`${base}?uploadId=${uploadId}`, {
				method: "POST",
				headers: { "Content-Type": "application/json" },
				body: JSON.stringify({ parts: [part2, part1] }),
			}),
			new URL(`${base}?uploadId=${uploadId}`),
			bucket,
			"cluster-1",
			now,
		);
		expect(compRes.status).toBe(200);

		const obj = await bucket.get(syncBundleR2Key("cluster-1", id));
		expect(obj).not.toBeNull();
		const got = new TextDecoder().decode(await obj!.arrayBuffer());
		expect(got).toBe("part-one-bytes-part-two-bytes");
		expect(Number(obj!.customMetadata?.expiresAt)).toBe(now + 24 * 3600_000);
	});

	it("rejects invalid bundle IDs and missing bucket", async () => {
		const bucket = makeMemoryR2();
		const bad = await handleSyncBundleRoute(
			new Request("https://hotbed.test/sync-bundles/short?uploads", { method: "POST" }),
			new URL("https://hotbed.test/sync-bundles/short?uploads"),
			bucket,
			"cluster-1",
			0,
		);
		expect(bad.status).toBe(400);

		const noBucket = await handleSyncBundleRoute(
			new Request("https://hotbed.test/sync-bundles/sync-abcdef0123456789?uploads", {
				method: "POST",
			}),
			new URL("https://hotbed.test/sync-bundles/sync-abcdef0123456789?uploads"),
			undefined,
			"cluster-1",
			0,
		);
		expect(noBucket.status).toBe(503);
	});
});
