import { clone, create } from "@bufbuild/protobuf";
import {
	FailureWatchSchema,
	ThreadLaunchSchema,
	ThreadLaunchState,
	type FailureWatch,
	type JobFailure,
	type ThreadLaunch,
} from "../gen/hotbed/v1/hotbed_pb.ts";
import { ErrorCode, hotbedError } from "../errors.ts";
import { big, str } from "../sql-values.ts";
import { marshal, unmarshal, type Row, type SqlKernel } from "./kernel.ts";

/** How many launches of each watch are kept. */
export const KEEP_LAUNCHES = 200;

/**
 * How long a daemon has to report a launch it claimed: past it, the daemon
 * died mid-start. Longer than the daemon gives `t3 thread start`.
 */
export const CLAIM_TIMEOUT_MS = 10 * 60_000;

/** The job a failure is of: a scheduled command, or a project's registered CI workflow. */
export type WatchedJob = { schedule: string } | { project: string; workflow: string };

const OPEN = `state IN (${ThreadLaunchState.PENDING}, ${ThreadLaunchState.STARTING})`;

function launchRow(row: Row): ThreadLaunch {
	const l = unmarshal(ThreadLaunchSchema, str(row.doc));
	l.id = big(row.id);
	return l;
}

/** Failure watches, and the launches their jobs' failures caused. */
export class FailureWatchStore {
	/** Told the host a new launch waits for. */
	private onQueued?: (host: string) => void;

	constructor(
		private readonly sql: SqlKernel,
		private readonly events: import("./d7-events.ts").D7Events,
		private readonly meta: import("./meta.ts").MetaStore,
	) {
		events.onDisabled = (link) => {
			for (const w of this.list()) {
				if (w.d7LinkId !== link) continue;
				for (const l of this.open(w.name, ThreadLaunchState.PENDING)) {
					l.state = ThreadLaunchState.FAILED;
					l.error = "D7 link disabled";
					l.endedAt = BigInt(Date.now());
					this.save(l);
				}
			}
		};
	}

	setOnQueued(fn: (host: string) => void): void {
		this.onQueued = fn;
	}

	put(w: FailureWatch): void {
		const stored = clone(FailureWatchSchema, w);
		stored.launches = [];
		const [schedule, workflow] =
			w.job.case === "schedule" ? [w.job.value, ""] : ["", w.job.value ?? ""];
		this.sql.tx(() => {
			this.sql.exec(
				`INSERT INTO failure_watches (name, schedule, project, workflow, doc)
				 VALUES (?, ?, ?, ?, ?)
				 ON CONFLICT (name) DO UPDATE SET schedule = excluded.schedule,
				   project = excluded.project, workflow = excluded.workflow, doc = excluded.doc`,
				w.name,
				schedule,
				w.project,
				workflow,
				marshal(FailureWatchSchema, stored),
			);
			this.events.invalidate("launch:" + w.name);
			// What still waits starts where the watch now says; or, once paused, nowhere.
			for (const l of this.open(w.name, ThreadLaunchState.PENDING)) {
				if (w.d7Thread || !l.host) {
					l.state = ThreadLaunchState.FAILED;
					l.error = "The watch changed before launch";
					l.endedAt = w.updatedAt;
					this.save(l);
					continue;
				}
				if (w.paused) {
					l.state = ThreadLaunchState.FAILED;
					l.error = "the watch was paused before a daemon took it";
					l.endedAt = w.updatedAt;
				}
				l.host = w.host;
				this.save(l);
			}
		});
	}

	get(name: string): FailureWatch {
		const row = this.sql.first("SELECT doc FROM failure_watches WHERE name = ?", name);
		if (!row) {
			throw hotbedError(ErrorCode.NotFound, `no failure watch ${name}`).withSuggestion(
				"hotbed on-failure ls",
			);
		}
		return unmarshal(FailureWatchSchema, str(row.doc));
	}

	tryGet(name: string): FailureWatch | undefined {
		const row = this.sql.first("SELECT doc FROM failure_watches WHERE name = ?", name);
		return row && unmarshal(FailureWatchSchema, str(row.doc));
	}

	list(): FailureWatch[] {
		return this.sql
			.rows("SELECT doc FROM failure_watches ORDER BY name")
			.map((r) => unmarshal(FailureWatchSchema, str(r.doc)));
	}

	/** Removes a watch, and by cascade its launches. */
	delete(name: string): boolean {
		return this.sql.tx(() => {
			this.events.invalidate("launch:" + name);
			return this.sql.exec("DELETE FROM failure_watches WHERE name = ?", name).rowsWritten > 0;
		});
	}

	launches(watch: string, limit: number): ThreadLaunch[] {
		return this.sql
			.rows(
				"SELECT id, doc FROM thread_launches WHERE watch = ? ORDER BY id DESC LIMIT ?",
				watch,
				limit,
			)
			.map(launchRow);
	}

	getLaunch(id: bigint): ThreadLaunch {
		const row = this.sql.first("SELECT id, doc FROM thread_launches WHERE id = ?", id);
		if (!row) throw hotbedError(ErrorCode.NotFound, `no thread launch ${id}`);
		return launchRow(row);
	}

	launchOfRun(watch: string, runId: string): ThreadLaunch | undefined {
		const row = this.sql.first(
			"SELECT id, doc FROM thread_launches WHERE watch = ? AND run_id = ?",
			watch,
			runId,
		);
		return row && launchRow(row);
	}

	/** Queues a launch for each watch of job that counts f's trigger; the run's first failure only. */
	recordFailure(job: WatchedJob, f: JobFailure): void {
		const rows =
			"schedule" in job
				? this.sql.rows("SELECT doc FROM failure_watches WHERE schedule = ?", job.schedule)
				: this.sql.rows(
						"SELECT doc FROM failure_watches WHERE project = ? AND workflow = ?",
						job.project,
						job.workflow,
					);
		for (const row of rows) {
			const w = unmarshal(FailureWatchSchema, str(row.doc));
			if (w.paused || !w.events.includes(f.event) || this.launchOfRun(w.name, f.runId)) continue;
			this.queue(w, f);
		}
	}

	/** Queues f's launch, whose run has none yet or one that failed or was superseded. */
	queue(w: FailureWatch, f: JobFailure): ThreadLaunch {
		const l = this.sql.tx(() => {
			// A laptop back after a week away needs one thread for its broken
			// nightly, not seven: the newest failure's, which names the others.
			for (const old of this.open(w.name, ThreadLaunchState.PENDING)) {
				old.state = ThreadLaunchState.SUPERSEDED;
				old.endedAt = f.at;
				this.save(old);
			}
			const stored = create(ThreadLaunchSchema, {
				watch: w.name,
				state: ThreadLaunchState.PENDING,
				failure: f,
				host: w.host,
				createdAt: f.at,
			});
			this.sql.exec("DELETE FROM thread_launches WHERE watch = ? AND run_id = ?", w.name, f.runId);
			stored.id = BigInt(
				this.sql.insert(
					"INSERT INTO thread_launches (watch, run_id, host, state, doc) VALUES (?, ?, ?, ?, ?)",
					w.name,
					f.runId,
					w.host,
					stored.state,
					marshal(ThreadLaunchSchema, stored),
				),
			);
			this.sql.exec(
				`DELETE FROM thread_launches WHERE watch = ? AND NOT (${OPEN}) AND id NOT IN (
				   SELECT id FROM thread_launches WHERE watch = ? ORDER BY id DESC LIMIT ?)`,
				w.name,
				w.name,
				KEEP_LAUNCHES,
			);
			if (
				w.d7Thread &&
				!this.events.launch(
					w,
					stored,
					this.launches(w.name, 51).slice(1),
					this.meta.get("public_origin") ?? "",
				)
			) {
				stored.state = ThreadLaunchState.FAILED;
				stored.error = "D7 launch permission unavailable";
				stored.endedAt = f.at;
				this.save(stored);
			}
			return stored;
		});
		if (!w.d7Thread) this.onQueued?.(w.host);
		return l;
	}

	/** Takes the oldest launch waiting for host, first failing those a dead daemon left claimed. */
	claim(host: string, nowMs: number): ThreadLaunch | undefined {
		if (!host) return;
		return this.sql.tx(() => {
			const stale = this.sql.rows(
				`SELECT id, doc FROM thread_launches INDEXED BY thread_launches_open
				 WHERE ${OPEN} AND host = ? AND state = ${ThreadLaunchState.STARTING} AND claimed_at < ?`,
				host,
				nowMs - CLAIM_TIMEOUT_MS,
			);
			for (const l of stale.map(launchRow)) {
				l.state = ThreadLaunchState.FAILED;
				l.error =
					"the daemon stopped while starting the thread, which may exist; hotbed on-failure launch tries again";
				l.endedAt = BigInt(nowMs);
				this.save(l);
			}
			const row = this.sql.first(
				`SELECT id, doc FROM thread_launches INDEXED BY thread_launches_open
				 WHERE ${OPEN} AND host = ? AND state = ${ThreadLaunchState.PENDING} ORDER BY id LIMIT 1`,
				host,
			);
			if (!row) return undefined;
			const l = launchRow(row);
			l.state = ThreadLaunchState.STARTING;
			l.claimedAt = BigInt(nowMs);
			this.save(l);
			return l;
		});
	}

	save(l: ThreadLaunch): void {
		this.sql.exec(
			"UPDATE thread_launches SET host = ?, state = ?, claimed_at = ?, doc = ? WHERE id = ?",
			l.host,
			l.state,
			l.claimedAt ?? null,
			marshal(ThreadLaunchSchema, l),
			l.id,
		);
	}

	private open(watch: string, state: ThreadLaunchState): ThreadLaunch[] {
		return this.sql
			.rows("SELECT id, doc FROM thread_launches WHERE watch = ? AND state = ?", watch, state)
			.map(launchRow);
	}
}
