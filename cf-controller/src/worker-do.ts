import { DurableObject } from "cloudflare:workers";
import { create } from "@bufbuild/protobuf";
import {
	ClusterEventSchema,
	DaemonLogEntrySchema,
	DaemonLogLevel,
	DaemonLogSourceSchema,
	EventRefSchema,
	type ClusterEvent,
	type DaemonLogEntry,
	type DaemonLogSource,
} from "./gen/hotbed/v1/hotbed_pb.ts";
import {
	executeReadOnlySqlRpc,
	inspectDoSchema,
	type DoSchemaInfo,
	type DoSqlRpcResult,
	type SqlParamValue,
} from "./do-sql.ts";
import { big, num, str } from "./sql-values.ts";
import { KEEP_DAEMON_LOGS_MS } from "./store/daemon-logs.ts";
import { KEEP_SAMPLES_MS, type SampleRow } from "./store/fleet.ts";
import {
	appendSampleToHourBlocks,
	buildHourBlocks,
	dropHourBlocksBefore,
	nodeSeriesFromBlocks,
	SAMPLE_SECONDS,
	type HourBlock,
	type NodeSeries,
} from "./series.ts";

/** How long INFO-level streamed slog entries are kept in each WorkerDO. */
export const KEEP_WORKER_INFO_LOGS_MS = 48 * 3600_000;
/** Hard row caps so a chatty worker can never exhaust its WorkerDO SQLite quota. */
const MAX_INFO_LOG_ROWS = 100_000;
const MAX_WARN_ERROR_LOG_ROWS = 50_000;
/** Rows per multi-value INSERT in worker_logs (12 * 7 = 84 <= 100 DO SQLite param limit). */
const WORKER_LOG_INSERT_BATCH = 12;
/** Rows per multi-value INSERT in worker_events (18 * 5 = 90 <= 100 DO SQLite param limit). */
const WORKER_EVENT_INSERT_BATCH = 18;
const META_INFO_LOG_COUNT_UPPER = "info_log_count_upper";
const META_OTHER_LOG_COUNT_UPPER = "other_log_count_upper";

/** Known non-INFO DaemonLogLevel values (< DaemonLogLevel.INFO). */
const NON_INFO_LOW_LEVELS = [
	DaemonLogLevel.UNSPECIFIED,
	DaemonLogLevel.WARN,
	DaemonLogLevel.ERROR,
] as const;

export interface LogPruneCaps {
	info?: number;
	other?: number;
}
/** How many cluster/feed events each worker keeps in its own WorkerDO. */
export const KEEP_WORKER_EVENTS = 5_000;
/** Periodic background cleanup interval inside each WorkerDO. */
const MAINTENANCE_INTERVAL_MS = 6 * 3600_000;

export interface WorkerLogRecord {
	at: number;
	level: number;
	msg: string;
	attrsJson: string;
	sourceLoc: string;
	seq: number;
}

export interface WorkerLogSummaryDTO {
	hasStreamedLogs: boolean;
	errors24h: number;
	warns24h: number;
	lastAt: number;
	diskBytes: number;
}

/** One heartbeat sample, as this worker's WorkerDO keeps it. */
export type WorkerSample = Omit<SampleRow, "node">;

const SAMPLE_COLUMNS = `t, cpu, memory, psi, cpu_psi, holding, running, queued, parked, oom,
	r2_up, r2_down, r2_puts, r2_gets, r2_fails, r2_wait_ns,
	peer_given, peer_served, peer_given_bytes, peer_served_bytes`;

function toWorkerSample(r: Record<string, SqlStorageValue>): WorkerSample {
	return {
		t: num(r.t),
		cpu: num(r.cpu),
		memory: num(r.memory),
		psi: num(r.psi),
		cpuPsi: num(r.cpu_psi),
		holding: num(r.holding) !== 0,
		running: num(r.running),
		queued: num(r.queued),
		parked: num(r.parked),
		oom: num(r.oom),
		r2Up: num(r.r2_up),
		r2Down: num(r.r2_down),
		r2Puts: num(r.r2_puts),
		r2Gets: num(r.r2_gets),
		r2Fails: num(r.r2_fails),
		r2WaitNs: num(r.r2_wait_ns),
		peerGiven: num(r.peer_given),
		peerServed: num(r.peer_served),
		peerGivenBytes: num(r.peer_given_bytes),
		peerServedBytes: num(r.peer_served_bytes),
	};
}

/** The index of the first sample at or after t in samples[lo..] sorted by t. */
function firstSampleAtOrAfter(samples: WorkerSample[], t: number, lo = 0): number {
	let hi = samples.length;
	while (lo < hi) {
		const mid = (lo + hi) >>> 1;
		if (samples[mid]!.t < t) lo = mid + 1;
		else hi = mid;
	}
	return lo;
}

export interface WorkerLogQueryResultDTO {
	hasStreamedLogs: boolean;
	entries: WorkerLogRecord[];
	summary: WorkerLogSummaryDTO;
	truncated: boolean;
}

/**
 * What a cockpit snapshot shows of one worker: its part of the charts, its
 * newest events and its log summary.
 */
export interface WorkerCockpitDTO {
	series: NodeSeries;
	events: WorkerEventRecord[];
	admissionEvents: WorkerEventRecord[];
	logSummary: WorkerLogSummaryDTO;
}

export interface WorkerEventRecord {
	id?: number;
	at: number;
	kind: string;
	text: string;
	refType: string;
	refId: string;
}

/**
 * Deterministic Durable Object name for a worker, scoped to the owning
 * organization/cluster so two orgs can never collide on a node ID.
 */
export function workerDoName(clusterId: string, nodeId: string): string {
	return `worker:${clusterId}:${nodeId}`;
}

function createSchema(sql: SqlStorage): void {
	sql.exec(`
		CREATE TABLE IF NOT EXISTS worker_meta (
			key TEXT PRIMARY KEY,
			value TEXT NOT NULL
		);
		CREATE TABLE IF NOT EXISTS worker_logs (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			at INTEGER NOT NULL,
			level INTEGER NOT NULL,
			msg TEXT NOT NULL,
			attrs_json TEXT NOT NULL DEFAULT '',
			source_loc TEXT NOT NULL DEFAULT '',
			epoch TEXT NOT NULL DEFAULT '',
			seq INTEGER NOT NULL DEFAULT 0
		);
		CREATE UNIQUE INDEX IF NOT EXISTS worker_logs_epoch_seq
			ON worker_logs (epoch, seq) WHERE seq > 0;
		CREATE INDEX IF NOT EXISTS worker_logs_at
			ON worker_logs (at DESC, id DESC);
		CREATE INDEX IF NOT EXISTS worker_logs_level_at
			ON worker_logs (level, at DESC, id DESC);
		CREATE TABLE IF NOT EXISTS worker_samples (
			t INTEGER PRIMARY KEY,
			cpu REAL NOT NULL,
			memory REAL NOT NULL,
			psi REAL NOT NULL,
			cpu_psi REAL NOT NULL DEFAULT 0,
			holding INTEGER NOT NULL DEFAULT 0,
			running INTEGER NOT NULL,
			queued INTEGER NOT NULL,
			parked INTEGER NOT NULL,
			oom INTEGER NOT NULL,
			r2_up INTEGER NOT NULL DEFAULT 0,
			r2_down INTEGER NOT NULL DEFAULT 0,
			r2_puts INTEGER NOT NULL DEFAULT 0,
			r2_gets INTEGER NOT NULL DEFAULT 0,
			r2_fails INTEGER NOT NULL DEFAULT 0,
			r2_wait_ns INTEGER NOT NULL DEFAULT 0,
			peer_given INTEGER NOT NULL DEFAULT 0,
			peer_served INTEGER NOT NULL DEFAULT 0,
			peer_given_bytes INTEGER NOT NULL DEFAULT 0,
			peer_served_bytes INTEGER NOT NULL DEFAULT 0
		);
		CREATE TABLE IF NOT EXISTS worker_events (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			at INTEGER NOT NULL,
			kind TEXT NOT NULL,
			text TEXT NOT NULL,
			ref_type TEXT NOT NULL DEFAULT '',
			ref_id TEXT NOT NULL DEFAULT ''
		);
		CREATE INDEX IF NOT EXISTS worker_events_at
			ON worker_events (at DESC, id DESC);
		CREATE INDEX IF NOT EXISTS worker_events_kind_at
			ON worker_events (kind, at DESC, id DESC);
	`);
}

/**
 * Per-org, per-worker SQLite Durable Object holding high-volume worker-scoped
 * data outside the main ControllerDO:
 *   - Streamed worker slog records (INFO, WARN, ERROR)
 *   - 5-second heartbeat telemetry samples (CPU, memory, PSI, R2/peer counters)
 *   - Per-worker cluster/feed events (admit, wait, hold, fork, base capture, upgrade)
 *
 * Accessed strictly via typed Cloudflare Workers RPC (no HTTP fetch handler).
 * Each WorkerDO prunes its own tables on a periodic DO alarm.
 */
export class WorkerDO extends DurableObject<Env> {
	private schemaReady = false;
	private readonly existingTables = new Set<string>();
	private insertsSincePrune = 0;
	private alarmScheduledUntil = 0;
	/**
	 * worker_meta as last read or written, so a write that would not change a
	 * value (the node's id and hostname, on every sample) is skipped.
	 */
	private readonly metaSeen = new Map<string, string>();
	/**
	 * This worker's kept samples (KEEP_SAMPLES_MS of them, one every 5s), by
	 * time: read from SQLite once a wake, then kept as they are recorded and
	 * pruned. The cockpit reads a day of them on every snapshot; served from
	 * SQLite each time, that was some 17k rows read per worker per snapshot.
	 */
	private samples: WorkerSample[] | null = null;
	/** Logical head index into `samples`; lazily compacted so 5s pruning never shifts 17k elements. */
	private samplesHead = 0;
	/** Pre-aggregated per-hour summaries aligned to `samples[samplesHead..]` for O(1) heartbeat updates. */
	private seriesBlocks: HourBlock[] | null = null;
	/** Independent versions so heartbeat samples do not bust events/logSummary caches. */
	private samplesVersion = 0;
	private eventsVersion = 0;
	private logsVersion = 0;
	/**
	 * The last cockpit answer and its independently memoized sub-parts: until a
	 * part's own data changes (or its time bucket rolls), cockpit polls reuse it
	 * without re-scanning samples or querying SQLite.
	 */
	private cockpitMemo: { key: string; value: WorkerCockpitDTO } | null = null;
	private seriesMemo: { key: string; value: NodeSeries } | null = null;
	private eventsMemo: { key: string; value: WorkerEventRecord[] } | null = null;
	private admissionEventsMemo: { key: string; value: WorkerEventRecord[] } | null = null;
	private logSummaryMemo: {
		key: string;
		minuteBucket: number;
		hasWarnOrErr: boolean;
		value: WorkerLogSummaryDTO;
	} | null = null;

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
		const rows = this.ctx.storage.sql
			.exec("SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = ?", name)
			.toArray();
		if (rows.length > 0) {
			this.existingTables.add(name);
			return true;
		}
		return false;
	}

	private getMeta(key: string): string | null {
		const seen = this.metaSeen.get(key);
		if (seen !== undefined) return seen;
		if (!this.hasTable("worker_meta")) return null;
		const rows = this.ctx.storage.sql
			.exec("SELECT value FROM worker_meta WHERE key = ?", key)
			.toArray();
		if (rows.length === 0) return null;
		const value = str(rows[0].value);
		this.metaSeen.set(key, value);
		return value;
	}

	private setMeta(key: string, value: string): void {
		if (this.getMeta(key) === value) return;
		this.sql.exec(
			`INSERT INTO worker_meta (key, value) VALUES (?, ?)
			 ON CONFLICT (key) DO UPDATE SET value = excluded.value`,
			key,
			value,
		);
		this.metaSeen.set(key, value);
	}

	/**
	 * Runs fn in a SQLite transaction. One that fails is rolled back, and with
	 * it what this instance remembers of what it wrote.
	 */
	private transaction(fn: () => void): void {
		try {
			this.ctx.storage.transactionSync(fn);
		} catch (err) {
			// The rollback may have taken the schema the first write created.
			this.schemaReady = false;
			this.existingTables.clear();
			this.metaSeen.clear();
			this.samples = null;
			this.samplesHead = 0;
			this.seriesBlocks = null;
			this.cockpitMemo = null;
			this.seriesMemo = null;
			this.eventsMemo = null;
			this.admissionEventsMemo = null;
			this.logSummaryMemo = null;
			this.samplesVersion++;
			this.eventsVersion++;
			this.logsVersion++;
			throw err;
		}
	}

	/** Wipes this worker's storage, and what this instance remembers of it. */
	private async deleteAll(): Promise<void> {
		await this.ctx.storage.deleteAll();
		this.schemaReady = false;
		this.existingTables.clear();
		this.metaSeen.clear();
		this.samples = null;
		this.samplesHead = 0;
		this.seriesBlocks = null;
		this.cockpitMemo = null;
		this.seriesMemo = null;
		this.eventsMemo = null;
		this.admissionEventsMemo = null;
		this.logSummaryMemo = null;
		this.samplesVersion++;
		this.eventsVersion++;
		this.logsVersion++;
	}

	private keptSamples(): WorkerSample[] {
		if (this.samples === null) {
			const samples: WorkerSample[] = [];
			if (this.hasTable("worker_samples")) {
				for (const r of this.ctx.storage.sql.exec(
					`SELECT ${SAMPLE_COLUMNS} FROM worker_samples WHERE t >= ? ORDER BY t`,
					Date.now() - KEEP_SAMPLES_MS,
				)) {
					samples.push(toWorkerSample(r));
				}
			}
			this.samples = samples;
			this.samplesHead = 0;
			this.seriesBlocks = null;
		}
		return this.samples;
	}

	/** Drops kept samples older than the cutoff, as pruning drops their rows. */
	private forgetSamplesBefore(cutoffMs: number): void {
		if (this.samples === null || this.samplesHead >= this.samples.length) return;
		if (this.samples[this.samplesHead]!.t >= cutoffMs) return;
		const keep = firstSampleAtOrAfter(this.samples, cutoffMs, this.samplesHead);
		if (keep >= this.samples.length) {
			this.samples = [];
			this.samplesHead = 0;
			this.seriesBlocks = this.seriesBlocks !== null ? [] : null;
			return;
		}
		this.samplesHead = keep;
		if (this.samplesHead >= 512) {
			this.samples = this.samples.slice(this.samplesHead);
			this.samplesHead = 0;
			this.seriesBlocks = null;
		} else if (this.seriesBlocks !== null) {
			dropHourBlocksBefore(this.seriesBlocks, this.samplesHead);
		}
	}

	private async ensureAlarm(): Promise<void> {
		const now = Date.now();
		if (this.alarmScheduledUntil > now) {
			return;
		}
		const desired = now + MAINTENANCE_INTERVAL_MS;
		const existing = await this.ctx.storage.getAlarm();
		if (existing !== null && existing > now && existing <= desired + 60_000) {
			this.alarmScheduledUntil = existing;
			return;
		}
		await this.ctx.storage.setAlarm(desired);
		this.alarmScheduledUntil = desired;
	}

	private readLogSummary(nowMs: number): { value: WorkerLogSummaryDTO; hasWarnOrErr: boolean } {
		const hasStreamedLogs = this.getMeta("has_streamed_logs") === "1";
		if (!hasStreamedLogs || !this.hasTable("worker_logs")) {
			return {
				hasWarnOrErr: false,
				value: {
					hasStreamedLogs: false,
					errors24h: 0,
					warns24h: 0,
					lastAt: 0,
					diskBytes: 0,
				},
			};
		}
		// Each figure is read off an index (worker_logs_level_at, worker_logs_at),
		// touching only the rows it counts: the log holds up to 150k entries.
		const sql = this.ctx.storage.sql;
		const since = nowMs - 24 * 3600_000;
		const countSince = (level: DaemonLogLevel) =>
			num(
				sql
					.exec(
						"SELECT COUNT(*) AS n FROM worker_logs INDEXED BY worker_logs_level_at WHERE level = ? AND at >= ?",
						level,
						since,
					)
					.one().n,
			);
		const newestAt = (level?: DaemonLogLevel) => {
			const rows =
				level === undefined
					? sql
							.exec(
								"SELECT at FROM worker_logs INDEXED BY worker_logs_at ORDER BY at DESC, id DESC LIMIT 1",
							)
							.toArray()
					: sql
							.exec(
								"SELECT at FROM worker_logs INDEXED BY worker_logs_level_at WHERE level = ? ORDER BY at DESC, id DESC LIMIT 1",
								level,
							)
							.toArray();
			return rows.length > 0 ? num(rows[0].at) : 0;
		};
		const lastWarnOrErr = Math.max(newestAt(DaemonLogLevel.WARN), newestAt(DaemonLogLevel.ERROR));
		return {
			hasWarnOrErr: lastWarnOrErr > 0,
			value: {
				hasStreamedLogs: true,
				errors24h: countSince(DaemonLogLevel.ERROR),
				warns24h: countSince(DaemonLogLevel.WARN),
				lastAt: lastWarnOrErr > 0 ? lastWarnOrErr : newestAt(),
				diskBytes: sql.databaseSize,
			},
		};
	}

	private cachedLogSummary(nowMs: number): WorkerLogSummaryDTO {
		const minuteBucket = Math.floor(nowMs / 60_000);
		const key = `${this.logsVersion}:${minuteBucket}`;
		if (this.logSummaryMemo?.key === key) {
			return { ...this.logSummaryMemo.value };
		}
		const { value, hasWarnOrErr } = this.readLogSummary(nowMs);
		this.logSummaryMemo = { key, minuteBucket, hasWarnOrErr, value };
		return { ...value };
	}

	async appendLogs(params: {
		nodeId: string;
		host: string;
		epoch: string;
		entries: WorkerLogRecord[];
		nowMs?: number;
	}): Promise<{ ackedSeq: number }> {
		const nowMs = params.nowMs ?? Date.now();
		let ackedSeq = 0;
		let logsChanged = false;
		let batchOther = 0;
		let maxBatchAt = 0;
		let pruned = false;
		this.transaction(() => {
			if (params.nodeId) this.setMeta("node_id", params.nodeId);
			if (params.host) this.setMeta("hostname", params.host);
			if (this.getMeta("has_streamed_logs") !== "1") {
				this.setMeta("has_streamed_logs", "1");
				this.setMeta(META_INFO_LOG_COUNT_UPPER, "0");
				this.setMeta(META_OTHER_LOG_COUNT_UPPER, "0");
				logsChanged = true;
			}
			let batchInfo = 0;
			// Batch multi-row INSERT OR IGNORE ... RETURNING level, at so 1,000-entry
			// PushDaemonLogs payloads execute ~84 statements instead of 1,000 while
			// still ignoring duplicates on worker_logs_epoch_seq (and avoiding
			// rowsWritten, which AUTOINCREMENT's sqlite_sequence inflates on ignores).
			for (let i = 0; i < params.entries.length; i += WORKER_LOG_INSERT_BATCH) {
				const batchEnd = Math.min(i + WORKER_LOG_INSERT_BATCH, params.entries.length);
				const placeholders: string[] = [];
				const values: SqlStorageValue[] = [];
				for (let k = i; k < batchEnd; k++) {
					const e = params.entries[k]!;
					const at = e.at > 0 ? e.at : nowMs;
					placeholders.push("(?, ?, ?, ?, ?, ?, ?)");
					values.push(at, e.level, e.msg, e.attrsJson, e.sourceLoc, params.epoch, e.seq);
					if (e.seq > ackedSeq) ackedSeq = e.seq;
				}
				const insertedRows = this.sql
					.exec(
						`INSERT OR IGNORE INTO worker_logs (at, level, msg, attrs_json, source_loc, epoch, seq)
						 VALUES ${placeholders.join(", ")}
						 RETURNING level, at`,
						...values,
					)
					.toArray();
				for (const row of insertedRows) {
					if (num(row.level) === DaemonLogLevel.INFO) batchInfo++;
					else batchOther++;
					const at = num(row.at);
					if (at > maxBatchAt) maxBatchAt = at;
					logsChanged = true;
				}
			}
			this.bumpLogCountUpper(META_INFO_LOG_COUNT_UPPER, batchInfo);
			this.bumpLogCountUpper(META_OTHER_LOG_COUNT_UPPER, batchOther);
			if (params.epoch && ackedSeq === 0) {
				const row = this.sql
					.exec(
						`SELECT COALESCE(MAX(seq), 0) AS s
						 FROM worker_logs INDEXED BY worker_logs_epoch_seq
						 WHERE epoch = ? AND seq > 0`,
						params.epoch,
					)
					.one();
				ackedSeq = num(row.s);
			}
			const insertedCount = batchInfo + batchOther;
			this.insertsSincePrune += insertedCount;
			if (this.insertsSincePrune >= 2000) {
				this.insertsSincePrune = 0;
				this.pruneLogsLocked(nowMs);
				pruned = true;
				logsChanged = true;
			}
		});
		if (logsChanged) {
			this.logsVersion++;
			this.cockpitMemo = null;
			if (
				batchOther === 0 &&
				!pruned &&
				this.logSummaryMemo !== null &&
				this.logSummaryMemo.value.hasStreamedLogs
			) {
				// Pure-INFO batch leaves errors24h/warns24h untouched; update diskBytes
				// and (if no WARN/ERROR exists) lastAt in place to skip SQLite COUNTs.
				const prev = this.logSummaryMemo.value;
				this.logSummaryMemo = {
					key: `${this.logsVersion}:${this.logSummaryMemo.minuteBucket}`,
					minuteBucket: this.logSummaryMemo.minuteBucket,
					hasWarnOrErr: this.logSummaryMemo.hasWarnOrErr,
					value: {
						...prev,
						lastAt: this.logSummaryMemo.hasWarnOrErr
							? prev.lastAt
							: Math.max(prev.lastAt, maxBatchAt),
						diskBytes: this.ctx.storage.sql.databaseSize,
					},
				};
			} else {
				this.logSummaryMemo = null;
			}
		}
		await this.ensureAlarm();
		return { ackedSeq };
	}

	queryLogs(params: {
		level: number;
		includeInfo: boolean;
		query: string;
		fromMs: number;
		toMs: number;
		limit: number;
		nowMs?: number;
	}): WorkerLogQueryResultDTO {
		const nowMs = params.nowMs ?? Date.now();
		const summary = this.cachedLogSummary(nowMs);
		if (!summary.hasStreamedLogs || !this.hasTable("worker_logs")) {
			return { hasStreamedLogs: false, entries: [], summary, truncated: false };
		}

		const baseClauses: string[] = [];
		const baseBind: unknown[] = [];
		if (params.fromMs > 0) {
			baseClauses.push("at >= ?");
			baseBind.push(params.fromMs);
		}
		if (params.toMs > 0) {
			baseClauses.push("at <= ?");
			baseBind.push(params.toMs);
		}
		const qLower = params.query.trim().toLowerCase();
		if (qLower) {
			baseClauses.push(
				"(instr(lower(msg), ?) > 0 OR instr(lower(attrs_json), ?) > 0 OR instr(lower(source_loc), ?) > 0)",
			);
			baseBind.push(qLower, qLower, qLower);
		}

		const queryForLevel = (level?: DaemonLogLevel) => {
			const clauses = level !== undefined ? ["level = ?", ...baseClauses] : baseClauses;
			const bind = level !== undefined ? [level, ...baseBind] : baseBind;
			const where = clauses.length > 0 ? `WHERE ${clauses.join(" AND ")}` : "";
			const indexHint =
				level !== undefined ? "INDEXED BY worker_logs_level_at" : "INDEXED BY worker_logs_at";
			return this.ctx.storage.sql
				.exec(
					`SELECT id, at, level, msg, attrs_json, source_loc, seq
					 FROM worker_logs ${indexHint} ${where}
					 ORDER BY at DESC, id DESC
					 LIMIT ?`,
					...bind,
					params.limit + 1,
				)
				.toArray();
		};

		let rows: Array<Record<string, SqlStorageValue>>;
		if (params.level !== DaemonLogLevel.UNSPECIFIED) {
			rows = queryForLevel(params.level);
		} else if (!params.includeInfo) {
			// Query WARN and ERROR separately through worker_logs_level_at so SQLite
			// never scans up to 100k INFO rows or builds a temp B-tree to merge them.
			const warns = queryForLevel(DaemonLogLevel.WARN);
			const errors = queryForLevel(DaemonLogLevel.ERROR);
			rows = [...warns, ...errors].sort((a, b) => num(b.at) - num(a.at) || num(b.id) - num(a.id));
		} else {
			rows = queryForLevel();
		}

		const entries: WorkerLogRecord[] = [];
		let truncated = false;
		for (const r of rows) {
			if (entries.length >= params.limit) {
				truncated = true;
				break;
			}
			entries.push({
				at: num(r.at),
				level: num(r.level),
				msg: str(r.msg),
				attrsJson: str(r.attrs_json),
				sourceLoc: str(r.source_loc),
				seq: num(r.seq),
			});
		}
		return { hasStreamedLogs: true, entries, summary, truncated };
	}

	cockpit(params: {
		nowMs: number;
		eventLimit: number;
		admissionKinds?: string[];
		admissionLimit?: number;
	}): WorkerCockpitDTO {
		const sampleBucket = Math.floor(params.nowMs / (SAMPLE_SECONDS * 1000));
		const admissionKinds = (params.admissionKinds ?? []).filter(Boolean);
		const admissionLimit =
			admissionKinds.length > 0 && (params.admissionLimit ?? 0) > 0
				? Math.max(1, params.admissionLimit!)
				: 0;
		const admissionSpec = admissionLimit > 0 ? `${admissionKinds.join(",")}:${admissionLimit}` : "";
		const key = `${this.samplesVersion}:${this.eventsVersion}:${this.logsVersion}:${sampleBucket}:${params.eventLimit}:${admissionSpec}`;
		if (this.cockpitMemo?.key === key) return this.cockpitMemo.value;

		const eventsKey = `${this.eventsVersion}:${params.eventLimit}`;
		let events: WorkerEventRecord[];
		if (this.eventsMemo?.key === eventsKey) {
			events = this.eventsMemo.value;
		} else {
			events = this.recentEvents({ limit: params.eventLimit });
			this.eventsMemo = { key: eventsKey, value: events };
		}

		let admissionEvents: WorkerEventRecord[];
		if (admissionLimit === 0) {
			admissionEvents = [];
		} else {
			const admKey = `${this.eventsVersion}:${admissionSpec}`;
			if (this.admissionEventsMemo?.key === admKey) {
				admissionEvents = this.admissionEventsMemo.value;
			} else {
				admissionEvents = this.recentEvents({ kinds: admissionKinds, limit: admissionLimit });
				this.admissionEventsMemo = { key: admKey, value: admissionEvents };
			}
		}

		const logSummary = this.cachedLogSummary(params.nowMs);

		const seriesKey = `${this.samplesVersion}:${sampleBucket}`;
		let series: NodeSeries;
		if (this.seriesMemo?.key === seriesKey) {
			series = this.seriesMemo.value;
		} else {
			const kept = this.keptSamples();
			if (this.seriesBlocks === null) {
				this.seriesBlocks = buildHourBlocks(kept, this.samplesHead);
			}
			const startIdx = firstSampleAtOrAfter(kept, params.nowMs - 24 * 3600_000, this.samplesHead);
			series = nodeSeriesFromBlocks(kept, this.seriesBlocks, params.nowMs, startIdx);
			this.seriesMemo = { key: seriesKey, value: series };
		}

		const value: WorkerCockpitDTO = {
			series,
			events,
			admissionEvents,
			logSummary,
		};
		this.cockpitMemo = { key, value };
		return value;
	}

	async recordSample(params: {
		nodeId: string;
		host: string;
		sample: WorkerSample;
		nowMs?: number;
	}): Promise<void> {
		const s = params.sample;
		this.transaction(() => {
			if (params.nodeId) this.setMeta("node_id", params.nodeId);
			if (params.host) this.setMeta("hostname", params.host);
			this.sql.exec(
				`INSERT OR REPLACE INTO worker_samples (${SAMPLE_COLUMNS})
				 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				s.t,
				s.cpu,
				s.memory,
				s.psi,
				s.cpuPsi,
				s.holding ? 1 : 0,
				s.running,
				s.queued,
				s.parked,
				s.oom,
				s.r2Up,
				s.r2Down,
				s.r2Puts,
				s.r2Gets,
				s.r2Fails,
				s.r2WaitNs,
				s.peerGiven,
				s.peerServed,
				s.peerGivenBytes,
				s.peerServedBytes,
			);
		});
		if (this.samples !== null) {
			const n = this.samples.length;
			if (n === this.samplesHead || s.t > this.samples[n - 1]!.t) {
				// Common monotonic heartbeat path: O(1) append without binary search or splice.
				const copy = { ...s };
				this.samples.push(copy);
				if (this.seriesBlocks !== null) {
					appendSampleToHourBlocks(this.seriesBlocks, copy, n);
				}
			} else {
				// As INSERT OR REPLACE keys them: one sample per t.
				const at = firstSampleAtOrAfter(this.samples, s.t, this.samplesHead);
				if (this.samples[at]?.t === s.t) this.samples[at] = { ...s };
				else this.samples.splice(at, 0, { ...s });
				this.seriesBlocks = null;
			}
			this.forgetSamplesBefore(Date.now() - KEEP_SAMPLES_MS);
		}
		this.samplesVersion++;
		this.seriesMemo = null;
		this.cockpitMemo = null;
		await this.ensureAlarm();
	}

	async appendEvents(params: {
		nodeId: string;
		host: string;
		events: WorkerEventRecord[];
	}): Promise<void> {
		if (params.events.length === 0) return;
		this.transaction(() => {
			if (params.nodeId) this.setMeta("node_id", params.nodeId);
			if (params.host) this.setMeta("hostname", params.host);
			for (let i = 0; i < params.events.length; i += WORKER_EVENT_INSERT_BATCH) {
				const batchEnd = Math.min(i + WORKER_EVENT_INSERT_BATCH, params.events.length);
				const placeholders: string[] = [];
				const values: SqlStorageValue[] = [];
				for (let k = i; k < batchEnd; k++) {
					const ev = params.events[k]!;
					placeholders.push("(?, ?, ?, ?, ?)");
					values.push(ev.at, ev.kind, ev.text, ev.refType, ev.refId);
				}
				this.sql.exec(
					`INSERT INTO worker_events (at, kind, text, ref_type, ref_id)
					 VALUES ${placeholders.join(", ")}`,
					...values,
				);
			}
		});
		this.eventsVersion++;
		this.eventsMemo = null;
		this.admissionEventsMemo = null;
		this.cockpitMemo = null;
		await this.ensureAlarm();
	}

	recentEvents(params: { kinds?: string[]; limit: number }): WorkerEventRecord[] {
		if (!this.hasTable("worker_events")) return [];
		const kinds = [...new Set((params.kinds ?? []).filter(Boolean))];
		const limit = Math.max(1, params.limit);
		let rows: Array<Record<string, SqlStorageValue>>;
		if (kinds.length > 0) {
			// Query each kind independently through worker_events_kind_at so SQLite
			// never scans up to 5k unrelated events or builds a temp B-tree for IN.
			const perKind: Array<Record<string, SqlStorageValue>> = [];
			for (const kind of kinds) {
				perKind.push(
					...this.ctx.storage.sql
						.exec(
							`SELECT id, at, kind, text, ref_type, ref_id
							 FROM worker_events INDEXED BY worker_events_kind_at
							 WHERE kind = ?
							 ORDER BY at DESC, id DESC
							 LIMIT ?`,
							kind,
							limit,
						)
						.toArray(),
				);
			}
			rows =
				kinds.length === 1
					? perKind
					: perKind.sort((a, b) => num(b.at) - num(a.at) || num(b.id) - num(a.id)).slice(0, limit);
		} else {
			rows = this.ctx.storage.sql
				.exec(
					`SELECT id, at, kind, text, ref_type, ref_id
					 FROM worker_events INDEXED BY worker_events_at
					 ORDER BY at DESC, id DESC
					 LIMIT ?`,
					limit,
				)
				.toArray();
		}
		return rows.map((r) => ({
			id: num(r.id),
			at: num(r.at),
			kind: str(r.kind),
			text: str(r.text),
			refType: str(r.ref_type),
			refId: str(r.ref_id),
		}));
	}

	async markRetired(atMs: number): Promise<void> {
		if (!this.hasTable("worker_meta")) return;
		this.setMeta("retired_at", String(atMs));
		await this.ensureAlarm();
	}

	private getLogCountUpper(key: string): number | null {
		const raw = this.getMeta(key);
		if (raw === null) return null;
		const n = Number(raw);
		return Number.isFinite(n) && n >= 0 ? n : null;
	}

	private setLogCountUpper(key: string, count: number): void {
		this.setMeta(key, String(Math.max(0, Math.floor(count))));
	}

	private bumpLogCountUpper(key: string, delta: number): void {
		if (delta === 0) return;
		const cur = this.getLogCountUpper(key);
		if (cur === null) return;
		this.setLogCountUpper(key, cur + delta);
	}

	private exactInfoLogCount(): number {
		return num(
			this.sql
				.exec(
					"SELECT COUNT(*) AS n FROM worker_logs INDEXED BY worker_logs_level_at WHERE level = ?",
					DaemonLogLevel.INFO,
				)
				.one().n,
		);
	}

	private exactOtherLogCount(): number {
		// Split around INFO into two pinned covering-index seeks on worker_logs_level_at
		// so SQLite never scans up to 100k INFO rows.
		const low = num(
			this.sql
				.exec(
					"SELECT COUNT(*) AS n FROM worker_logs INDEXED BY worker_logs_level_at WHERE level < ?",
					DaemonLogLevel.INFO,
				)
				.one().n,
		);
		const high = num(
			this.sql
				.exec(
					"SELECT COUNT(*) AS n FROM worker_logs INDEXED BY worker_logs_level_at WHERE level > ?",
					DaemonLogLevel.INFO,
				)
				.one().n,
		);
		return low + high;
	}

	private pruneLogsLocked(nowMs: number, caps?: LogPruneCaps): void {
		if (!this.hasTable("worker_logs")) return;
		const infoCap = caps?.info ?? MAX_INFO_LOG_ROWS;
		const otherCap = caps?.other ?? MAX_WARN_ERROR_LOG_ROWS;

		this.sql.exec(
			"DELETE FROM worker_logs INDEXED BY worker_logs_level_at WHERE level = ? AND at < ?",
			DaemonLogLevel.INFO,
			nowMs - KEEP_WORKER_INFO_LOGS_MS,
		);
		const expiredInfo = num(this.sql.exec("SELECT changes() AS n").one().n);
		if (expiredInfo > 0) this.bumpLogCountUpper(META_INFO_LOG_COUNT_UPPER, -expiredInfo);

		// Split around INFO so SQLite uses worker_logs_level_at (level IN (...) / level > ?)
		// and never scans up to 100k unexpired INFO rows.
		const otherCutoff = nowMs - KEEP_DAEMON_LOGS_MS;
		this.sql.exec(
			"DELETE FROM worker_logs INDEXED BY worker_logs_level_at WHERE level IN (?, ?, ?) AND at < ?",
			...NON_INFO_LOW_LEVELS,
			otherCutoff,
		);
		let expiredOther = num(this.sql.exec("SELECT changes() AS n").one().n);
		this.sql.exec(
			"DELETE FROM worker_logs INDEXED BY worker_logs_level_at WHERE level > ? AND at < ?",
			DaemonLogLevel.INFO,
			otherCutoff,
		);
		expiredOther += num(this.sql.exec("SELECT changes() AS n").one().n);
		if (expiredOther > 0) this.bumpLogCountUpper(META_OTHER_LOG_COUNT_UPPER, -expiredOther);

		let infoUpper = this.getLogCountUpper(META_INFO_LOG_COUNT_UPPER);
		if (infoUpper === null) {
			infoUpper = this.exactInfoLogCount();
			this.setLogCountUpper(META_INFO_LOG_COUNT_UPPER, infoUpper);
		}
		if (infoUpper > infoCap) {
			const cut = this.sql
				.exec(
					`SELECT at, id FROM worker_logs INDEXED BY worker_logs_level_at
					 WHERE level = ?
					 ORDER BY at DESC, id DESC
					 LIMIT 1 OFFSET ?`,
					DaemonLogLevel.INFO,
					infoCap,
				)
				.toArray();
			if (cut.length > 0) {
				const cutAt = num(cut[0].at);
				const cutId = num(cut[0].id);
				// Leading `at <= ?` lets SQLite range-seek worker_logs_level_at(level, at DESC, id DESC)
				// directly to rows at or before cutAt instead of scanning all kept INFO rows.
				this.sql.exec(
					`DELETE FROM worker_logs INDEXED BY worker_logs_level_at
					 WHERE level = ?
					   AND at <= ?
					   AND (at < ? OR id <= ?)`,
					DaemonLogLevel.INFO,
					cutAt,
					cutAt,
					cutId,
				);
				this.setLogCountUpper(META_INFO_LOG_COUNT_UPPER, infoCap);
			} else {
				// Upper bound was inflated by INSERT OR IGNORE duplicates; re-sync exact count.
				this.setLogCountUpper(META_INFO_LOG_COUNT_UPPER, this.exactInfoLogCount());
			}
		}

		let otherUpper = this.getLogCountUpper(META_OTHER_LOG_COUNT_UPPER);
		if (otherUpper === null) {
			otherUpper = this.exactOtherLogCount();
			this.setLogCountUpper(META_OTHER_LOG_COUNT_UPPER, otherUpper);
		}
		if (otherUpper > otherCap) {
			const cut = this.sql
				.exec(
					`SELECT at, id FROM (
					   SELECT at, id FROM worker_logs INDEXED BY worker_logs_level_at WHERE level < ?
					   UNION ALL
					   SELECT at, id FROM worker_logs INDEXED BY worker_logs_level_at WHERE level > ?
					 )
					 ORDER BY at DESC, id DESC
					 LIMIT 1 OFFSET ?`,
					DaemonLogLevel.INFO,
					DaemonLogLevel.INFO,
					otherCap,
				)
				.toArray();
			if (cut.length > 0) {
				const cutAt = num(cut[0].at);
				const cutId = num(cut[0].id);
				this.sql.exec(
					`DELETE FROM worker_logs INDEXED BY worker_logs_level_at
					 WHERE level IN (?, ?, ?)
					   AND at <= ?
					   AND (at < ? OR id <= ?)`,
					...NON_INFO_LOW_LEVELS,
					cutAt,
					cutAt,
					cutId,
				);
				this.sql.exec(
					`DELETE FROM worker_logs INDEXED BY worker_logs_level_at
					 WHERE level > ?
					   AND at <= ?
					   AND (at < ? OR id <= ?)`,
					DaemonLogLevel.INFO,
					cutAt,
					cutAt,
					cutId,
				);
				this.setLogCountUpper(META_OTHER_LOG_COUNT_UPPER, otherCap);
			} else {
				this.setLogCountUpper(META_OTHER_LOG_COUNT_UPPER, this.exactOtherLogCount());
			}
		}
	}

	pruneNow(nowMs = Date.now(), caps?: LogPruneCaps): void {
		if (!this.hasTable("worker_meta")) return;
		this.forgetSamplesBefore(nowMs - KEEP_SAMPLES_MS);
		this.transaction(() => {
			this.pruneLogsLocked(nowMs, caps);
			if (this.hasTable("worker_samples")) {
				this.sql.exec("DELETE FROM worker_samples WHERE t < ?", nowMs - KEEP_SAMPLES_MS);
			}
			if (this.hasTable("worker_events")) {
				this.sql.exec(
					`DELETE FROM worker_events
					 WHERE id <= (SELECT COALESCE(MAX(id), 0) FROM worker_events) - ?`,
					KEEP_WORKER_EVENTS,
				);
			}
		});
		this.samplesVersion++;
		this.eventsVersion++;
		this.logsVersion++;
		this.cockpitMemo = null;
		this.seriesMemo = null;
		this.eventsMemo = null;
		this.admissionEventsMemo = null;
		this.logSummaryMemo = null;
	}

	override async alarm(): Promise<void> {
		const nowMs = Date.now();
		this.alarmScheduledUntil = 0;
		this.pruneNow(nowMs);
		const retiredAt = num(this.getMeta("retired_at") ?? 0);
		if (retiredAt > 0 && nowMs - retiredAt >= KEEP_DAEMON_LOGS_MS) {
			await this.deleteAll();
			return;
		}
		const hasAnyData =
			(this.hasTable("worker_logs") &&
				this.ctx.storage.sql.exec("SELECT 1 FROM worker_logs LIMIT 1").toArray().length > 0) ||
			(this.hasTable("worker_samples") &&
				this.ctx.storage.sql.exec("SELECT 1 FROM worker_samples LIMIT 1").toArray().length > 0) ||
			(this.hasTable("worker_events") &&
				this.ctx.storage.sql.exec("SELECT 1 FROM worker_events LIMIT 1").toArray().length > 0);
		if (hasAnyData || retiredAt > 0) {
			const next = nowMs + MAINTENANCE_INTERVAL_MS;
			await this.ctx.storage.setAlarm(next);
			this.alarmScheduledUntil = next;
		}
	}

	/**
	 * Read-only SQL query executed via typed Workers RPC by the Admin Agent.
	 * Uses `this.ctx.storage.sql` directly so inspecting a nonexistent WorkerDO
	 * does not materialize empty tables.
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
	 * Does not materialize empty tables on nonexistent WorkerDOs.
	 */
	adminInspectSchema(): Promise<DoSchemaInfo> {
		return inspectDoSchema(this.ctx.storage.sql, this.ctx.storage);
	}
}

export interface WorkerLogQueryResult {
	hasStreamedLogs: boolean;
	entries: DaemonLogEntry[];
	source: DaemonLogSource;
	truncated: boolean;
}

function toClusterEvents(
	nodeId: string,
	hostname: string,
	rows: WorkerEventRecord[],
): ClusterEvent[] {
	return rows.map((r) =>
		create(ClusterEventSchema, {
			id: big(r.id ?? 0),
			at: BigInt(r.at),
			kind: r.kind,
			nodeId,
			hostname,
			text: r.text,
			ref:
				r.refType || r.refId ? create(EventRefSchema, { type: r.refType, id: r.refId }) : undefined,
		}),
	);
}

function dtoToLogSource(host: string, dto: WorkerLogSummaryDTO): DaemonLogSource {
	return create(DaemonLogSourceSchema, {
		source: host,
		role: "worker",
		host,
		reachable: true,
		errors24h: dto.errors24h,
		warns24h: dto.warns24h,
		lastAt: dto.lastAt > 0 ? BigInt(dto.lastAt) : undefined,
		diskBytes: BigInt(dto.diskBytes),
		files: 1,
		maxAgeDays: 14,
	});
}

/**
 * Typed client used by ControllerDO services to read/write per-worker data in
 * each worker's dedicated SQLite WorkerDO via Workers RPC.
 *
 * Always creates a fresh stub per RPC call and never caches in-flight Promises.
 */
export class WorkerStoreClient {
	private readonly ns: DurableObjectNamespace<WorkerDO>;
	private readonly clusterId: string;

	constructor(ns: DurableObjectNamespace<WorkerDO>, clusterId: string) {
		this.ns = ns;
		this.clusterId = clusterId;
	}

	private stub(nodeId: string): DurableObjectStub<WorkerDO> {
		return this.ns.getByName(workerDoName(this.clusterId, nodeId));
	}

	async appendLogs(
		nodeId: string,
		host: string,
		epoch: string,
		entries: DaemonLogEntry[],
		nowMs = Date.now(),
	): Promise<{ ackedSeq: number }> {
		const mapped: WorkerLogRecord[] = entries.map((e) => ({
			at: Number(e.at),
			level: e.level,
			msg: e.msg,
			attrsJson: e.attrsJson,
			sourceLoc: e.sourceLoc,
			seq: Number(e.seq),
		}));
		return this.stub(nodeId).appendLogs({ nodeId, host, epoch, entries: mapped, nowMs });
	}

	async queryLogs(
		nodeId: string,
		host: string,
		params: {
			level: DaemonLogLevel;
			includeInfo: boolean;
			query: string;
			fromMs: number;
			toMs: number;
			limit: number;
			nowMs: number;
		},
	): Promise<WorkerLogQueryResult> {
		const res = await this.stub(nodeId).queryLogs({
			level: params.level,
			includeInfo: params.includeInfo,
			query: params.query,
			fromMs: params.fromMs,
			toMs: params.toMs,
			limit: params.limit,
			nowMs: params.nowMs,
		});
		return {
			hasStreamedLogs: res.hasStreamedLogs,
			entries: res.entries.map((e) =>
				create(DaemonLogEntrySchema, {
					at: BigInt(e.at),
					level: e.level as DaemonLogLevel,
					source: host,
					role: "worker",
					host,
					msg: e.msg,
					attrsJson: e.attrsJson,
					sourceLoc: e.sourceLoc,
					seq: BigInt(e.seq),
				}),
			),
			source: dtoToLogSource(host, res.summary),
			truncated: res.truncated,
		};
	}

	async recordSample(nodeId: string, host: string, sample: SampleRow): Promise<void> {
		const { node: _node, ...rest } = sample;
		await this.stub(nodeId).recordSample({ nodeId, host, sample: rest, nowMs: sample.t });
	}

	/** What a cockpit snapshot shows of the worker. */
	async cockpit(
		nodeId: string,
		hostname: string,
		nowMs: number,
		eventLimit: number,
		admission?: { kinds: string[]; limit: number },
	): Promise<{
		series: NodeSeries;
		events: ClusterEvent[];
		admissionEvents: ClusterEvent[];
		logs: { hasStreamedLogs: boolean; source: DaemonLogSource };
	}> {
		const res = await this.stub(nodeId).cockpit({
			nowMs,
			eventLimit,
			admissionKinds: admission?.kinds,
			admissionLimit: admission?.limit,
		});
		return {
			series: res.series,
			events: toClusterEvents(nodeId, hostname, res.events),
			admissionEvents: toClusterEvents(nodeId, hostname, res.admissionEvents ?? []),
			logs: {
				hasStreamedLogs: res.logSummary.hasStreamedLogs,
				source: dtoToLogSource(hostname, res.logSummary),
			},
		};
	}

	async appendEvents(nodeId: string, host: string, events: WorkerEventRecord[]): Promise<void> {
		if (events.length === 0) return;
		await this.stub(nodeId).appendEvents({ nodeId, host, events });
	}

	async recentEvents(
		nodeId: string,
		hostname: string,
		opts: { kinds?: string[]; limit: number },
	): Promise<ClusterEvent[]> {
		return toClusterEvents(nodeId, hostname, await this.stub(nodeId).recentEvents(opts));
	}

	async markRetired(nodeId: string, atMs: number): Promise<void> {
		await this.stub(nodeId).markRetired(atMs);
	}
}
