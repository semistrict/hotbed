import { DurableObject } from "cloudflare:workers";
import { create, fromBinary, fromJsonString, toBinary, toJsonString } from "@bufbuild/protobuf";
import {
	CommandDiagnosticsSchema,
	CommandLogSchema,
	CommandProfileSchema,
	CommandSampleSchema,
	type CommandDiagnostics,
	type CommandLog,
	type CommandOutputChunk,
	type CommandProfile,
	type CommandSample,
} from "./gen/hotbed/v1/hotbed_pb.ts";
import { extractLogLines, type TimedOutputChunk } from "./settle.ts";
import {
	executeReadOnlySqlRpc,
	inspectDoSchema,
	type DoSchemaInfo,
	type DoSqlRpcResult,
	type SqlParamValue,
} from "./do-sql.ts";
import { firstRow, num, str } from "./sql-values.ts";
import { KEEP_HISTORY_MS } from "./store/index.ts";

// Bounded per-CommandDO output storage: keep up to 32 MiB total (2 MiB head + 30 MiB tail)
// so a runaway command can never exhaust a Durable Object's SQLite quota.
const MAX_STORED_OUTPUT_BYTES = 32 << 20;
// Cloudflare Workers DO RPC limits serialized return values to 32 MiB. A full
// 32 MiB stored log + chunk metadata serializes to ~34.3 MiB, so cap each
// single RPC page at 16 MiB and paginate in CommandStore.readOutputChunks.
export const MAX_RPC_OUTPUT_BYTES = 16 << 20;
const KEEP_HEAD_OUTPUT_BYTES = 2 << 20;
const KEEP_TAIL_OUTPUT_BYTES = 28 << 20;
const DEFAULT_LOG_LINES_MAX_BYTES = 1 << 20;
/** Maximum coalesced single-row payload when merging same-timestamp chunks. */
const MAX_COALESCED_CHUNK_BYTES = 256 << 10;
/** Rows per multi-value INSERT in command_output_chunks (20 * 4 = 80 <= 100 DO SQLite param limit). */
const OUTPUT_CHUNK_INSERT_BATCH = 20;
/** How many of a command's activity samples are kept: its newest. */
const MAX_COMMAND_SAMPLES = 32;
/**
 * How far past the wanted expiry a write pushes the stored one: within the
 * 30-day retention an hour is nothing, and it spares every output push of
 * the next hour rewriting the expiry and its alarm.
 */
const EXPIRY_SLACK_MS = 3600_000;
const TEXT_ENCODER = new TextEncoder();

export interface StoredOutputLog {
	tail: number;
	cut: boolean;
	doc: Uint8Array;
}

export interface CommandOutputCache {
	tail: number;
	cut: boolean;
	log: CommandLog;
}

export interface CommandOutputStreamRead {
	chunks: TimedOutputChunk[];
	eof: boolean;
	hasOutput: boolean;
	hasMore?: boolean;
}

export interface CommandOutputLinesResult {
	lines: string[];
	lineTimestamps: number[];
	cut: boolean;
	eof: boolean;
	hasOutput: boolean;
}

function toUint8Array(raw: SqlStorageValue | undefined): Uint8Array | null {
	if (raw instanceof ArrayBuffer) return new Uint8Array(raw);
	return null;
}

/**
 * Deterministic Durable Object name for a command, scoped to the owning
 * cluster/organization so two orgs can never collide on a command ID.
 */
export function commandDoName(clusterId: string, commandId: string): string {
	return `cmd:${clusterId}:${commandId}`;
}

/**
 * The ID that command `commandId`'s kept log (KeptOutput) is stored under: a
 * log like the command's own, in a Durable Object of its own, so neither
 * takes the other's room.
 */
export function keptLogId(commandId: string): string {
	return `${commandId}:kept`;
}

function createSchema(sql: SqlStorage): void {
	sql.exec(`
		CREATE TABLE IF NOT EXISTS command_meta (
			key TEXT PRIMARY KEY,
			value TEXT NOT NULL
		);
		CREATE TABLE IF NOT EXISTS command_profile (
			id INTEGER PRIMARY KEY CHECK (id = 1),
			node_id TEXT NOT NULL,
			ended_at INTEGER NOT NULL,
			doc BLOB NOT NULL
		);
		CREATE TABLE IF NOT EXISTS command_diagnostics (
			seq INTEGER PRIMARY KEY,
			node_id TEXT NOT NULL,
			created_at INTEGER NOT NULL,
			doc TEXT NOT NULL
		);
		CREATE TABLE IF NOT EXISTS command_samples (
			seq INTEGER PRIMARY KEY,
			node_id TEXT NOT NULL,
			created_at INTEGER NOT NULL,
			meta TEXT NOT NULL,
			doc BLOB NOT NULL
		);
		CREATE TABLE IF NOT EXISTS command_output (
			id INTEGER PRIMARY KEY CHECK (id = 1),
			tail INTEGER NOT NULL,
			cut INTEGER NOT NULL,
			updated_at INTEGER NOT NULL,
			doc BLOB NOT NULL
		);
		CREATE TABLE IF NOT EXISTS command_output_chunks (
			offset INTEGER PRIMARY KEY,
			next_offset INTEGER NOT NULL,
			received_at INTEGER NOT NULL,
			data BLOB NOT NULL
		);
	`);
}

/**
 * Per-command SQLite Durable Object storing heavy per-command data outside the
 * main ControllerDO: continuous eBPF profile, intervention diagnostics, kept
 * activity samples, and cached ended command output.
 *
 * Accessed strictly via typed Cloudflare Workers RPC (no HTTP fetch handler).
 * Each instance schedules its own DO alarm to deleteAll() after KEEP_HISTORY_MS.
 */
export class CommandDO extends DurableObject<Env> {
	private schemaReady = false;
	private readonly existingTables = new Set<string>();
	/** command_meta as last read or written (null caches absence when table exists). */
	private readonly metaCache = new Map<string, string | null>();
	private cachedExpiresAt = 0;
	/** Highest stored next_offset in command_output_chunks, once known. */
	private cachedEnd: number | null = null;
	/** Whether command_output_chunks holds at least one row, once known. */
	private hasOutputChunks: boolean | null = null;
	/** Bumped whenever stored output chunks or output_eof change. */
	private outputVersion = 0;
	/** Memoized getOutputLines() answer while outputVersion is unchanged. */
	private outputLinesMemo: {
		version: number;
		tail: number;
		maxBytes: number;
		result: CommandOutputLinesResult;
	} | null = null;

	/**
	 * The command's SQLite, its tables created on first write: after a cold
	 * start, and again after deleteAll() (clear, expiry) wiped them while this
	 * instance stays alive. Read-only methods check hasTable() and use
	 * this.ctx.storage.sql directly so querying an expired or nonexistent
	 * CommandDO never materializes empty tables on disk.
	 */
	private get sql(): SqlStorage {
		const sql = this.ctx.storage.sql;
		if (!this.schemaReady) {
			createSchema(sql);
			this.schemaReady = true;
		}
		return sql;
	}

	private hasTable(name: string): boolean {
		if (this.schemaReady || this.existingTables.has(name)) return true;
		if (
			firstRow(
				this.ctx.storage.sql,
				"SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = ?",
				name,
			) !== undefined
		) {
			this.existingTables.add(name);
			return true;
		}
		return false;
	}

	private resetCache(): void {
		this.schemaReady = false;
		this.existingTables.clear();
		this.metaCache.clear();
		this.cachedExpiresAt = 0;
		this.cachedEnd = null;
		this.hasOutputChunks = null;
		this.outputVersion++;
		this.outputLinesMemo = null;
	}

	/**
	 * Runs fn in a SQLite transaction. One that fails is rolled back, and with
	 * it what this instance remembers of what it wrote.
	 */
	private transaction(fn: () => void): void {
		try {
			this.ctx.storage.transactionSync(fn);
		} catch (err) {
			this.resetCache();
			throw err;
		}
	}

	private async deleteAll(): Promise<void> {
		await this.ctx.storage.deleteAll();
		this.resetCache();
	}

	private getMeta(key: string): string | null {
		const cached = this.metaCache.get(key);
		if (cached !== undefined) return cached;
		if (!this.hasTable("command_meta")) return null;
		const row = firstRow(this.ctx.storage.sql, "SELECT value FROM command_meta WHERE key = ?", key);
		const value = row ? str(row.value) : null;
		this.metaCache.set(key, value);
		return value;
	}

	private setMeta(key: string, value: string): void {
		if (this.metaCache.get(key) === value) return;
		this.sql.exec(
			`INSERT INTO command_meta (key, value) VALUES (?, ?)
			 ON CONFLICT (key) DO UPDATE SET value = excluded.value`,
			key,
			value,
		);
		this.metaCache.set(key, value);
	}

	private async scheduleExpiry(nowMs: number, ttlMs = KEEP_HISTORY_MS): Promise<void> {
		const desired = Math.max(Date.now(), nowMs) + ttlMs;
		if (this.cachedExpiresAt >= desired) return;
		const current = num(this.getMeta("expires_at") ?? 0);
		// The alarm was set when current was stored (clear() drops both).
		if (current >= desired) {
			this.cachedExpiresAt = current;
			return;
		}
		// Pushed out a slack further than wanted, so the writes of the next
		// while find it far enough already.
		const next = desired + EXPIRY_SLACK_MS;
		this.setMeta("expires_at", String(next));
		this.cachedExpiresAt = next;
		const alarm = await this.ctx.storage.getAlarm();
		if (alarm === null || alarm < next) {
			await this.ctx.storage.setAlarm(next);
		}
	}

	async expireNowForTest(): Promise<void> {
		const past = Date.now() - 1000;
		this.setMeta("expires_at", String(past));
		this.cachedExpiresAt = 0;
		await this.ctx.storage.setAlarm(past);
	}

	/** Simulates DO hibernation/cold start in tests that mutate SQLite directly. */
	resetCacheForTest(): void {
		this.resetCache();
	}

	async saveProfile(params: {
		nodeId: string;
		endedAtMs: number;
		doc: Uint8Array;
		nowMs?: number;
	}): Promise<void> {
		this.sql.exec(
			`INSERT INTO command_profile (id, node_id, ended_at, doc) VALUES (1, ?, ?, ?)
			 ON CONFLICT (id) DO UPDATE SET node_id = excluded.node_id, ended_at = excluded.ended_at, doc = excluded.doc`,
			params.nodeId,
			params.endedAtMs,
			params.doc,
		);
		await this.scheduleExpiry(params.nowMs ?? params.endedAtMs ?? Date.now());
	}

	getProfile(): Uint8Array | null {
		if (!this.hasTable("command_profile")) return null;
		const row = firstRow(this.ctx.storage.sql, "SELECT doc FROM command_profile WHERE id = 1");
		if (!row) return null;
		return toUint8Array(row.doc);
	}

	async saveDiagnostics(params: {
		nodeId: string;
		seq: number;
		createdAtMs: number;
		doc: string;
		nowMs?: number;
	}): Promise<void> {
		this.sql.exec(
			`INSERT INTO command_diagnostics (seq, node_id, created_at, doc) VALUES (?, ?, ?, ?)
			 ON CONFLICT (seq) DO UPDATE SET node_id = excluded.node_id, created_at = excluded.created_at, doc = excluded.doc`,
			params.seq,
			params.nodeId,
			params.createdAtMs,
			params.doc,
		);
		await this.scheduleExpiry(params.nowMs ?? params.createdAtMs ?? Date.now());
	}

	getDiagnostic(seq: number): string | null {
		if (!this.hasTable("command_diagnostics")) return null;
		const row = firstRow(
			this.ctx.storage.sql,
			"SELECT doc FROM command_diagnostics WHERE seq = ?",
			seq,
		);
		return row ? str(row.doc) : null;
	}

	listDiagnosticsAfter(afterSeq: number): string[] {
		if (!this.hasTable("command_diagnostics")) return [];
		const out: string[] = [];
		for (const r of this.ctx.storage.sql.exec(
			"SELECT doc FROM command_diagnostics WHERE seq > ? ORDER BY seq",
			afterSeq,
		)) {
			out.push(str(r.doc));
		}
		return out;
	}

	hasDiagnostics(): boolean {
		if (!this.hasTable("command_diagnostics")) return false;
		return (
			firstRow(this.ctx.storage.sql, "SELECT 1 FROM command_diagnostics LIMIT 1") !== undefined
		);
	}

	async saveSample(params: {
		nodeId: string;
		seq: number;
		createdAtMs: number;
		meta: string;
		doc: Uint8Array;
		maxSamples?: number;
		nowMs?: number;
	}): Promise<void> {
		const maxSamples = params.maxSamples ?? MAX_COMMAND_SAMPLES;
		this.transaction(() => {
			this.sql.exec(
				`INSERT INTO command_samples (seq, node_id, created_at, meta, doc) VALUES (?, ?, ?, ?, ?)
				 ON CONFLICT (seq) DO UPDATE SET node_id = excluded.node_id, created_at = excluded.created_at, meta = excluded.meta, doc = excluded.doc`,
				params.seq,
				params.nodeId,
				params.createdAtMs,
				params.meta,
				params.doc,
			);
			this.sql.exec("DELETE FROM command_samples WHERE seq <= ?", params.seq - maxSamples);
		});
		await this.scheduleExpiry(params.nowMs ?? params.createdAtMs ?? Date.now());
	}

	listSamples(): string[] {
		if (!this.hasTable("command_samples")) return [];
		const out: string[] = [];
		for (const r of this.ctx.storage.sql.exec("SELECT meta FROM command_samples ORDER BY seq")) {
			out.push(str(r.meta));
		}
		return out;
	}

	getSample(seq: number): Uint8Array | null {
		if (!this.hasTable("command_samples")) return null;
		const row = firstRow(
			this.ctx.storage.sql,
			"SELECT doc FROM command_samples WHERE seq = ?",
			seq,
		);
		if (!row) return null;
		return toUint8Array(row.doc);
	}

	async saveOutputLog(params: {
		tail: number;
		cut: boolean;
		doc: Uint8Array;
		nowMs?: number;
	}): Promise<void> {
		const nowMs = params.nowMs ?? Date.now();
		this.sql.exec(
			`INSERT INTO command_output (id, tail, cut, updated_at, doc) VALUES (1, ?, ?, ?, ?)
			 ON CONFLICT (id) DO UPDATE SET tail = excluded.tail, cut = excluded.cut, updated_at = excluded.updated_at, doc = excluded.doc`,
			params.tail,
			params.cut ? 1 : 0,
			nowMs,
			params.doc,
		);
		await this.scheduleExpiry(nowMs);
	}

	getOutputLog(): StoredOutputLog | null {
		if (!this.hasTable("command_output")) return null;
		const row = firstRow(
			this.ctx.storage.sql,
			"SELECT tail, cut, doc FROM command_output WHERE id = 1",
		);
		if (!row) return null;
		const doc = toUint8Array(row.doc);
		if (!doc) return null;
		return {
			tail: num(row.tail),
			cut: num(row.cut) !== 0,
			doc,
		};
	}

	async appendOutputChunks(params: {
		chunks: TimedOutputChunk[];
		eof: boolean;
		nowMs?: number;
	}): Promise<{ ackedOffset: number }> {
		const nowMs = params.nowMs ?? Date.now();
		let ackedOffset = 0;
		let outputChanged = false;
		this.transaction(() => {
			// The log is kept as bytes, pushed in order: of each chunk only
			// what lies past the end already stored is new. A push stored
			// whose answer was lost is pushed again from the same offset,
			// its chunks not cut where they were before (a live command's
			// bytes wait for their timestamp; once it ended they all go), so
			// a chunk keyed by its offset alone would lose or repeat bytes.
			// Ensure tables exist before mutating chunks/meta.
			const sql = this.sql;
			let contig = this.getMeta("output_contiguous");
			if (contig === null) {
				if (!this.hasAnyOutputChunk()) {
					this.setMeta("output_contiguous", "1");
					contig = "1";
				}
			}
			let end = this.storedOutputEnd(contig === null ? undefined : contig === "1");
			const keptBytes = this.getMeta("output_bytes");
			let bytes =
				keptBytes !== null
					? num(keptBytes)
					: num(
							sql
								.exec("SELECT COALESCE(SUM(LENGTH(data)), 0) AS total FROM command_output_chunks")
								.one().total,
						);
			let insertedAny = false;
			let endUnknown = false;
			const pending: TimedOutputChunk[] = [];
			for (const c of params.chunks) {
				if (c.offset < 0 || c.nextOffset < c.offset) continue;
				if (c.data.byteLength === 0 && c.nextOffset === c.offset) continue;
				if (c.nextOffset <= end) continue;
				let { offset, data } = c;
				if (offset < end) {
					// A dropped-bytes marker stands for its whole range: it
					// goes as it is, from the end. Plain bytes go from there.
					if (c.nextOffset - c.offset === c.data.byteLength) {
						data = c.data.subarray(end - c.offset);
					}
					offset = end;
				}
				pending.push({ offset, nextOffset: c.nextOffset, receivedAt: c.receivedAt, data });
				end = c.nextOffset;
			}
			// Coalesce runs of adjacent plain chunks sharing the same receive
			// timestamp (up to MAX_COALESCED_CHUNK_BYTES) in a single allocation
			// per run so rapid same-ms writes occupy one SQLite row instead of many.
			const coalesced: TimedOutputChunk[] = [];
			for (let i = 0; i < pending.length;) {
				const first = pending[i]!;
				let j = i + 1;
				let runBytes = first.data.byteLength;
				let runEnd = first.nextOffset;
				const firstPlain = first.nextOffset - first.offset === first.data.byteLength;
				if (firstPlain) {
					while (j < pending.length) {
						const cur = pending[j]!;
						if (
							cur.receivedAt !== first.receivedAt ||
							cur.offset !== runEnd ||
							cur.nextOffset - cur.offset !== cur.data.byteLength ||
							runBytes + cur.data.byteLength > MAX_COALESCED_CHUNK_BYTES
						) {
							break;
						}
						runBytes += cur.data.byteLength;
						runEnd = cur.nextOffset;
						j++;
					}
				}
				if (j === i + 1) {
					coalesced.push(first);
				} else {
					const merged = new Uint8Array(runBytes);
					let pos = 0;
					for (let k = i; k < j; k++) {
						const d = pending[k]!.data;
						merged.set(d, pos);
						pos += d.byteLength;
					}
					coalesced.push({
						offset: first.offset,
						nextOffset: runEnd,
						receivedAt: first.receivedAt,
						data: merged,
					});
				}
				i = j;
			}
			for (let i = 0; i < coalesced.length; i += OUTPUT_CHUNK_INSERT_BATCH) {
				const batchEnd = Math.min(i + OUTPUT_CHUNK_INSERT_BATCH, coalesced.length);
				const batchLen = batchEnd - i;
				const placeholders: string[] = [];
				const values: unknown[] = [];
				let batchBytes = 0;
				for (let k = i; k < batchEnd; k++) {
					const row = coalesced[k]!;
					placeholders.push("(?, ?, ?, ?)");
					values.push(row.offset, row.nextOffset, row.receivedAt, row.data);
					batchBytes += row.data.byteLength;
				}
				const inserted = sql.exec(
					`INSERT OR IGNORE INTO command_output_chunks (offset, next_offset, received_at, data)
					 VALUES ${placeholders.join(", ")}`,
					...values,
				).rowsWritten;
				if (inserted === batchLen) {
					bytes += batchBytes;
					insertedAny = true;
					this.hasOutputChunks = true;
				} else {
					if (inserted > 0) {
						insertedAny = true;
						this.hasOutputChunks = true;
					}
					endUnknown = true;
				}
			}
			if (endUnknown) {
				bytes = num(
					sql
						.exec("SELECT COALESCE(SUM(LENGTH(data)), 0) AS total FROM command_output_chunks")
						.one().total,
				);
			}
			this.cachedEnd = endUnknown ? null : end;
			let eofChanged = false;
			if (params.eof && this.getMeta("output_eof") !== "1") {
				this.setMeta("output_eof", "1");
				eofChanged = true;
			}
			let compacted = false;
			if (bytes > MAX_STORED_OUTPUT_BYTES) {
				bytes = this.compactOutputChunksLocked(bytes);
				compacted = true;
			}
			if (insertedAny || compacted || keptBytes === null) {
				this.setMeta("output_bytes", String(bytes));
			}
			outputChanged = insertedAny || compacted || eofChanged;
			ackedOffset = end;
			if (params.eof && ackedOffset > 0) {
				const prev = num(this.getMeta("output_acked_offset") ?? 0);
				if (ackedOffset > prev) {
					this.setMeta("output_acked_offset", String(ackedOffset));
				} else {
					ackedOffset = prev;
				}
			}
		});
		if (outputChanged) {
			this.outputVersion++;
			this.outputLinesMemo = null;
		}
		await this.scheduleExpiry(nowMs);
		return { ackedOffset };
	}

	// Stored chunks are contiguous runs in offset order, each starting at
	// or after where the one before ended (appendOutputChunks stores only
	// what lies past the end; compaction swaps a run for one marker over
	// the same range). So next_offset rises with offset, the rowid, and
	// the reads below seek by it instead of scanning the log, which holds
	// up to 32 MiB in tens of thousands of chunks. A log begun before
	// pushes stored only what lay past the end (5b0afba1) may hold chunks
	// that overlap: output_contiguous says which a log is, "1" from its
	// first push since, and for an older log once a scan checked it ("0"
	// keeps an overlapping one on the scanning reads it always had).
	private contiguous(): boolean {
		const known = this.getMeta("output_contiguous");
		if (known !== null) return known === "1";
		const overlaps =
			firstRow(
				this.sql,
				`SELECT 1 FROM (
				   SELECT offset, LAG(next_offset) OVER (ORDER BY offset) AS prev_end
				   FROM command_output_chunks
				 ) WHERE offset < prev_end LIMIT 1`,
			) !== undefined;
		this.setMeta("output_contiguous", overlaps ? "0" : "1");
		return !overlaps;
	}

	private hasAnyOutputChunk(): boolean {
		if (this.hasOutputChunks !== null) return this.hasOutputChunks;
		if (!this.hasTable("command_output_chunks")) return false;
		const anyRow =
			firstRow(this.ctx.storage.sql, "SELECT 1 FROM command_output_chunks LIMIT 1") !== undefined;
		this.hasOutputChunks = anyRow;
		return anyRow;
	}

	/** Where the stored output ends: the offset the next pushed byte has. */
	private storedOutputEnd(contiguous?: boolean): number {
		if (this.cachedEnd !== null) return this.cachedEnd;
		if (!this.hasTable("command_output_chunks")) return 0;
		const isContig = contiguous ?? this.contiguous();
		const row = isContig
			? firstRow(
					this.ctx.storage.sql,
					"SELECT next_offset AS end FROM command_output_chunks ORDER BY offset DESC LIMIT 1",
				)
			: firstRow(this.ctx.storage.sql, "SELECT MAX(next_offset) AS end FROM command_output_chunks");
		const end = row ? num(row.end) : 0;
		this.cachedEnd = end;
		if (end > 0) {
			this.hasOutputChunks = true;
		} else if (isContig && !row) {
			this.hasOutputChunks = false;
		}
		return end;
	}

	/** Drops the log's middle for a marker; returns the bytes left stored. */
	private compactOutputChunksLocked(total: number): number {
		// Stream chunks in ascending offset order and stop as soon as the dropped
		// middle brings the remaining tail down to <= KEEP_TAIL_OUTPUT_BYTES:
		// reads only the ~2 MiB head + ~2 MiB dropped middle instead of loading
		// all 32 MiB of chunk rows into memory.
		const rows = this.sql.exec(
			"SELECT offset, next_offset, LENGTH(data) AS sz FROM command_output_chunks ORDER BY offset",
		);
		let headBytes = 0;
		let headCount = 0;
		let dropFromOffset = -1;
		let dropToOffset = -1;
		let droppedNextOffset = 0;
		let droppedStored = 0;
		let dropCount = 0;
		let remaining = total;

		// Keep 1-row lookahead so the final row is never dropped (tail keeps >= 1 row).
		let cur = rows.next();
		while (!cur.done) {
			const next = rows.next();
			const offset = num(cur.value.offset);
			const nextOffset = num(cur.value.next_offset);
			const sz = num(cur.value.sz);

			if (dropCount === 0 && (headCount === 0 || headBytes + sz <= KEEP_HEAD_OUTPUT_BYTES)) {
				headBytes += sz;
				headCount++;
				remaining -= sz;
				cur = next;
				continue;
			}
			if (next.done || remaining <= KEEP_TAIL_OUTPUT_BYTES) {
				break;
			}
			if (dropCount === 0) {
				dropFromOffset = offset;
			}
			dropToOffset = offset;
			droppedNextOffset = nextOffset;
			droppedStored += sz;
			dropCount++;
			remaining -= sz;
			cur = next;
		}
		if (dropCount === 0) return total;

		const droppedBytes = Math.max(0, droppedNextOffset - dropFromOffset);
		this.sql.exec(
			"DELETE FROM command_output_chunks WHERE offset >= ? AND offset <= ?",
			dropFromOffset,
			dropToOffset,
		);
		const marker = TEXT_ENCODER.encode(
			`\n[hotbed: ${droppedBytes} bytes dropped here (output cap)]\n`,
		);
		this.sql.exec(
			`INSERT OR REPLACE INTO command_output_chunks (offset, next_offset, received_at, data)
			 VALUES (?, ?, 0, ?)`,
			dropFromOffset,
			droppedNextOffset,
			marker,
		);
		this.setMeta("output_cut", "1");
		return total - droppedStored + marker.byteLength;
	}

	/** Whether any output is stored, and whether its end (EOF) has come. */
	outputStatus(): { eof: boolean; hasOutput: boolean } {
		if (!this.hasTable("command_output_chunks")) return { eof: false, hasOutput: false };
		const eof = this.getMeta("output_eof") === "1";
		if (eof) return { eof: true, hasOutput: true };
		return { eof: false, hasOutput: this.hasAnyOutputChunk() };
	}

	/**
	 * The stored chunks holding bytes past afterOffset, in order; with
	 * maxBytes, only until they hold that many (the last may cross it).
	 * eof says no bytes lie past the chunks returned, nor will: the output
	 * ended and the read was not stopped short of its end.
	 */
	readOutputChunks(afterOffset = 0, maxBytes = 0): CommandOutputStreamRead {
		const { eof, hasOutput } = this.outputStatus();
		if (!hasOutput) return { chunks: [], eof: false, hasOutput: false };
		if (this.cachedEnd !== null && afterOffset >= this.cachedEnd) {
			return { chunks: [], eof, hasOutput: true, hasMore: false };
		}
		// From the chunk holding afterOffset (the last starting at or before
		// it), else the first after it. The cursor reads rows as the loop
		// asks: stopping at maxBytes leaves the rest of the log unread.
		const isContig = this.contiguous();
		const rows = isContig
			? this.ctx.storage.sql.exec(
					`SELECT offset, next_offset, received_at, data FROM command_output_chunks
					 WHERE offset >= COALESCE(
					   (SELECT offset FROM command_output_chunks WHERE offset <= ? ORDER BY offset DESC LIMIT 1), 0)
					   AND next_offset > ?
					 ORDER BY offset`,
					afterOffset,
					afterOffset,
				)
			: this.ctx.storage.sql.exec(
					"SELECT offset, next_offset, received_at, data FROM command_output_chunks WHERE next_offset > ? ORDER BY offset",
					afterOffset,
				);
		const rpcBudget =
			maxBytes > 0 ? Math.min(maxBytes, MAX_RPC_OUTPUT_BYTES) : MAX_RPC_OUTPUT_BYTES;
		const chunks: TimedOutputChunk[] = [];
		let rpcBytes = 0;
		let unreadBytes = 0;
		for (let r = rows.next(); !r.done; r = rows.next()) {
			const data = toUint8Array(r.value.data);
			if (!data) continue;
			if (chunks.length > 0 && rpcBytes + data.byteLength > MAX_RPC_OUTPUT_BYTES) {
				// Current row would cross the per-RPC cap: stop before it so the
				// caller can paginate from the last returned chunk's nextOffset.
				return { chunks, eof: false, hasOutput: true, hasMore: true };
			}
			const offset = num(r.value.offset);
			const nextOffset = num(r.value.next_offset);
			chunks.push({
				offset,
				nextOffset,
				receivedAt: num(r.value.received_at),
				data,
			});
			rpcBytes += data.byteLength;
			unreadBytes +=
				offset < afterOffset && nextOffset - offset === data.byteLength
					? Math.max(0, data.byteLength - (afterOffset - offset))
					: data.byteLength;
			if (unreadBytes >= rpcBudget) {
				// Stopped at the budget: only peek the next row when eof is true
				// or we hit the per-RPC cap (so CommandStoreClient knows whether
				// to paginate), avoiding an extra row read on bounded live reads.
				const hitRpcCap = maxBytes === 0 || maxBytes > MAX_RPC_OUTPUT_BYTES;
				const hasMore = eof || hitRpcCap ? rows.next().done !== true : true;
				return { chunks, eof: eof && !hasMore, hasOutput: true, hasMore };
			}
		}
		if (chunks.length > 0 && isContig) {
			this.cachedEnd = chunks[chunks.length - 1]!.nextOffset;
		}
		return { chunks, eof, hasOutput: true, hasMore: false };
	}

	getOutputLines(tail = 2000, maxBytes = DEFAULT_LOG_LINES_MAX_BYTES): CommandOutputLinesResult {
		if (
			this.outputLinesMemo &&
			this.outputLinesMemo.version === this.outputVersion &&
			this.outputLinesMemo.tail === tail &&
			this.outputLinesMemo.maxBytes === maxBytes
		) {
			return this.outputLinesMemo.result;
		}
		const { eof, hasOutput } = this.outputStatus();
		if (!hasOutput) {
			return { lines: [], lineTimestamps: [], cut: false, eof: false, hasOutput: false };
		}
		const alreadyCut = this.getMeta("output_cut") === "1";

		// Read from the tail so a huge stored log never blows up DO memory.
		const readBudget = Math.max(maxBytes * 2, 2 << 20);
		// The cursor reads rows as the loop asks: stopping at the budget leaves
		// the older rest of the log unread.
		const rows = this.ctx.storage.sql.exec(
			"SELECT offset, next_offset, received_at, data FROM command_output_chunks ORDER BY offset DESC",
		);
		const picked: TimedOutputChunk[] = [];
		let totalBytes = 0;
		let trimmedEarly = false;
		for (const r of rows) {
			const data = toUint8Array(r.data);
			if (!data) continue;
			if (picked.length > 0 && totalBytes + data.byteLength > readBudget) {
				trimmedEarly = true;
				break;
			}
			totalBytes += data.byteLength;
			picked.push({
				offset: num(r.offset),
				nextOffset: num(r.next_offset),
				receivedAt: num(r.received_at),
				data,
			});
		}
		picked.reverse();
		const extracted = extractLogLines(picked, tail, maxBytes, alreadyCut || trimmedEarly);
		const result: CommandOutputLinesResult = {
			lines: extracted.lines,
			lineTimestamps: extracted.lineTimestamps,
			cut: extracted.cut,
			eof,
			hasOutput: true,
		};
		this.outputLinesMemo = { version: this.outputVersion, tail, maxBytes, result };
		return result;
	}

	async clear(): Promise<void> {
		await this.ctx.storage.deleteAlarm();
		await this.deleteAll();
	}

	override async alarm(): Promise<void> {
		if (!this.hasTable("command_meta")) {
			await this.deleteAll();
			return;
		}
		const expiresAt = num(this.getMeta("expires_at") ?? 0);
		if (expiresAt > 0 && Date.now() < expiresAt) {
			await this.ctx.storage.setAlarm(expiresAt);
			return;
		}
		await this.deleteAll();
	}

	/**
	 * Read-only SQL query executed via typed Workers RPC by the Admin Agent.
	 * Uses `this.ctx.storage.sql` directly instead of `this.sql` so inspecting
	 * a nonexistent or expired CommandDO does not materialize empty tables.
	 */
	adminQuerySql(
		query: string,
		params: SqlParamValue[] = [],
		opts?: { maxRows?: number },
	): DoSqlRpcResult {
		return executeReadOnlySqlRpc(this.ctx.storage.sql, query, params, opts);
	}

	/**
	 * Schema inspection executed via typed Workers RPC by the Admin Agent.
	 * Does not materialize empty tables on nonexistent/expired CommandDOs.
	 */
	adminInspectSchema(): Promise<DoSchemaInfo> {
		return inspectDoSchema(this.ctx.storage.sql, this.ctx.storage);
	}
}

/**
 * Typed client used by ControllerDO services to read/write per-command data in
 * each command's dedicated SQLite CommandDO via Workers RPC.
 *
 * Always creates a fresh stub per RPC call and never caches in-flight Promises.
 */
export class CommandStoreClient {
	private readonly ns: DurableObjectNamespace<CommandDO>;
	private readonly clusterId: string;

	constructor(ns: DurableObjectNamespace<CommandDO>, clusterId: string) {
		this.ns = ns;
		this.clusterId = clusterId;
	}

	private stub(commandId: string): DurableObjectStub<CommandDO> {
		return this.ns.getByName(commandDoName(this.clusterId, commandId));
	}

	async saveProfile(
		nodeId: string,
		endedAtMs: number,
		profile: CommandProfile,
		nowMs?: number,
	): Promise<void> {
		await this.stub(profile.commandId).saveProfile({
			nodeId,
			endedAtMs,
			doc: toBinary(CommandProfileSchema, profile),
			nowMs,
		});
	}

	async getProfile(commandId: string): Promise<CommandProfile | null> {
		const raw = await this.stub(commandId).getProfile();
		if (!raw) return null;
		return fromBinary(CommandProfileSchema, raw);
	}

	async saveDiagnostics(nodeId: string, d: CommandDiagnostics, nowMs = Date.now()): Promise<void> {
		const seq = d.intervention?.seq ?? 0;
		const createdAtMs = Number(d.intervention?.by?.at || BigInt(nowMs));
		await this.stub(d.commandId).saveDiagnostics({
			nodeId,
			seq,
			createdAtMs,
			doc: toJsonString(CommandDiagnosticsSchema, d),
			nowMs,
		});
	}

	async getDiagnostic(commandId: string, seq: number): Promise<CommandDiagnostics | null> {
		const raw = await this.stub(commandId).getDiagnostic(seq);
		return raw !== null
			? fromJsonString(CommandDiagnosticsSchema, raw, { ignoreUnknownFields: true })
			: null;
	}

	async listDiagnosticsAfter(commandId: string, afterSeq: number): Promise<CommandDiagnostics[]> {
		const raws = await this.stub(commandId).listDiagnosticsAfter(afterSeq);
		return raws.map((r) =>
			fromJsonString(CommandDiagnosticsSchema, r, { ignoreUnknownFields: true }),
		);
	}

	async hasDiagnostics(commandId: string): Promise<boolean> {
		return this.stub(commandId).hasDiagnostics();
	}

	async saveSample(nodeId: string, sample: CommandSample, nowMs = Date.now()): Promise<void> {
		const meta = create(CommandSampleSchema, { ...sample, sample: undefined });
		await this.stub(sample.commandId).saveSample({
			nodeId,
			seq: sample.seq,
			createdAtMs: Number(sample.by?.at || BigInt(nowMs)),
			meta: toJsonString(CommandSampleSchema, meta),
			doc: toBinary(CommandSampleSchema, sample),
			maxSamples: MAX_COMMAND_SAMPLES,
			nowMs,
		});
	}

	async listSamples(commandId: string): Promise<CommandSample[]> {
		const raws = await this.stub(commandId).listSamples();
		return raws.map((r) => fromJsonString(CommandSampleSchema, r, { ignoreUnknownFields: true }));
	}

	async getSample(commandId: string, seq: number): Promise<CommandSample | null> {
		const raw = await this.stub(commandId).getSample(seq);
		if (!raw) return null;
		return fromBinary(CommandSampleSchema, raw);
	}

	async saveOutputLog(
		commandId: string,
		tail: number,
		log: CommandLog,
		nowMs = Date.now(),
	): Promise<void> {
		await this.stub(commandId).saveOutputLog({
			tail,
			cut: log.cut,
			doc: toBinary(CommandLogSchema, log),
			nowMs,
		});
	}

	async getOutputLog(commandId: string): Promise<CommandOutputCache | null> {
		const stored = await this.stub(commandId).getOutputLog();
		if (!stored) return null;
		return {
			tail: stored.tail,
			cut: stored.cut,
			log: fromBinary(CommandLogSchema, stored.doc),
		};
	}

	async appendOutputChunks(
		commandId: string,
		chunks: CommandOutputChunk[],
		eof: boolean,
		nowMs = Date.now(),
	): Promise<{ ackedOffset: number }> {
		const mapped: TimedOutputChunk[] = chunks.map((c) => ({
			offset: Number(c.offset),
			nextOffset: Number(c.nextOffset),
			receivedAt: Number(c.receivedAt),
			data: c.data,
		}));
		return this.stub(commandId).appendOutputChunks({ chunks: mapped, eof, nowMs });
	}

	async readOutputChunks(
		commandId: string,
		afterOffset = 0,
		maxBytes = 0,
	): Promise<CommandOutputStreamRead> {
		const stub = this.stub(commandId);
		if (maxBytes > 0 && maxBytes <= MAX_RPC_OUTPUT_BYTES) {
			return stub.readOutputChunks(afterOffset, maxBytes);
		}
		const allChunks: TimedOutputChunk[] = [];
		let cursor = afterOffset;
		let totalBytes = 0;
		let hasOutput = false;
		let eof = false;
		for (;;) {
			const pageBudget =
				maxBytes > 0 ? Math.min(maxBytes - totalBytes, MAX_RPC_OUTPUT_BYTES) : MAX_RPC_OUTPUT_BYTES;
			const page = await stub.readOutputChunks(cursor, pageBudget);
			if (!page.hasOutput) {
				return hasOutput ? { chunks: allChunks, eof, hasOutput: true, hasMore: false } : page;
			}
			hasOutput = true;
			eof = page.eof;
			if (page.chunks.length === 0) {
				return { chunks: allChunks, eof, hasOutput: true, hasMore: false };
			}
			for (const c of page.chunks) {
				allChunks.push(c);
				totalBytes += c.data.byteLength;
			}
			const lastNext = page.chunks[page.chunks.length - 1]!.nextOffset;
			if (!page.hasMore || eof || lastNext <= cursor || (maxBytes > 0 && totalBytes >= maxBytes)) {
				return {
					chunks: allChunks,
					eof,
					hasOutput: true,
					hasMore: Boolean(page.hasMore) && maxBytes > 0 && totalBytes >= maxBytes,
				};
			}
			cursor = lastNext;
		}
	}

	async outputStatus(commandId: string): Promise<{ eof: boolean; hasOutput: boolean }> {
		return this.stub(commandId).outputStatus();
	}

	async getOutputLines(
		commandId: string,
		tail = 2000,
		maxBytes = DEFAULT_LOG_LINES_MAX_BYTES,
	): Promise<CommandOutputLinesResult> {
		return this.stub(commandId).getOutputLines(tail, maxBytes);
	}
}
