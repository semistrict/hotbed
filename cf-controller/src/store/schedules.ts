import {
	ScheduledCommandSchema,
	ScheduledRunSchema,
	type ScheduledCommand,
	type ScheduledRun,
} from "../gen/hotbed/v1/hotbed_pb.ts";
import { big, num, str } from "../sql-values.ts";
import { ErrorCode, hotbedError } from "../errors.ts";
import { clone } from "@bufbuild/protobuf";
import { marshal, unmarshal, optBig, type Row, type SqlKernel } from "./kernel.ts";
import type { ProjectStore } from "./projects.ts";

/** How many finished runs of each schedule are kept. */
export const KEEP_RUNS = 200;

function runRow(row: Row): ScheduledRun {
	const r = unmarshal(ScheduledRunSchema, str(row.doc));
	r.id = big(row.id);
	return r;
}

/** Scheduled commands and their runs. */
export class ScheduleStore {
	private countByProjectCache: Map<string, number> | null = null;
	private hasActiveCache: boolean | null = null;
	private listAllCache: ScheduledCommand[] | null = null;
	private recentRunsAllCache: {
		perSchedule: number;
		bySchedule: Map<string, ScheduledRun[]>;
	} | null = null;
	private allLiveRunsCache: ScheduledRun[] | null = null;

	/** Told of each run once, when it ends, whichever caller ended it. */
	private onRunEnded?: (run: ScheduledRun) => void;

	constructor(
		private readonly sql: SqlKernel,
		private readonly projects: ProjectStore,
		private readonly onScheduleRunChanged?: () => void,
	) {
		this.sql.onRollback(() => {
			this.invalidateAll();
		});
	}

	setOnRunEnded(fn: (run: ScheduledRun) => void): void {
		this.onRunEnded = fn;
	}

	private invalidateAll(): void {
		this.countByProjectCache = null;
		this.hasActiveCache = null;
		this.listAllCache = null;
		this.recentRunsAllCache = null;
		this.allLiveRunsCache = null;
	}

	countByProject(): Map<string, number> {
		if (!this.countByProjectCache) {
			const out = new Map<string, number>();
			for (const r of this.sql
				.exec(
					"SELECT p.name, COUNT(*) AS cnt FROM schedules s JOIN projects p ON p.id = s.project_id GROUP BY p.name",
				)
				.toArray()) {
				out.set(str(r.name), num(r.cnt));
			}
			this.countByProjectCache = out;
		}
		return new Map(this.countByProjectCache);
	}

	put(sc: ScheduledCommand): void {
		const pid = this.projects.idByName(sc.project);
		const stored = clone(ScheduledCommandSchema, sc);
		stored.project = "";
		stored.nextAt = undefined;
		stored.runs = [];
		stored.reminder = undefined;
		this.sql.exec(
			`INSERT INTO schedules (name, project_id, doc, next_at)
			 VALUES (?, ?, ?, ?)
			 ON CONFLICT (name) DO UPDATE SET project_id = excluded.project_id, doc = excluded.doc, next_at = excluded.next_at`,
			sc.name,
			pid,
			marshal(ScheduledCommandSchema, stored),
			sc.nextAt !== undefined ? Number(sc.nextAt) : null,
		);
		this.countByProjectCache = null;
		this.hasActiveCache = null;
		this.listAllCache = null;
		this.recentRunsAllCache = null;
	}

	get(name: string): ScheduledCommand {
		const sc = this.tryGet(name);
		if (!sc) {
			throw hotbedError(ErrorCode.NotFound, `no scheduled command ${name}`).withSuggestion(
				"hotbed schedule ls",
			);
		}
		return sc;
	}

	tryGet(name: string): ScheduledCommand | undefined {
		if (this.listAllCache !== null) {
			const found = this.listAllCache.find((sc) => sc.name === name);
			return found && clone(ScheduledCommandSchema, found);
		}
		const rows = this.sql
			.exec(
				"SELECT s.doc, s.next_at, p.name AS project FROM schedules s JOIN projects p ON p.id = s.project_id WHERE s.name = ?",
				name,
			)
			.toArray();
		if (rows.length === 0) return undefined;
		const sc = unmarshal(ScheduledCommandSchema, str(rows[0].doc));
		sc.project = str(rows[0].project);
		sc.nextAt = optBig(rows[0].next_at);
		return sc;
	}

	hasActive(): boolean {
		if (this.hasActiveCache === null) {
			if (this.listAllCache !== null) {
				this.hasActiveCache = this.listAllCache.some((sc) => sc.nextAt !== undefined);
			} else {
				this.hasActiveCache =
					this.sql.exec("SELECT 1 FROM schedules WHERE next_at IS NOT NULL LIMIT 1").toArray()
						.length > 0;
			}
		}
		return this.hasActiveCache;
	}

	listDue(nowMs: number): ScheduledCommand[] {
		return this.list("").filter((sc) => sc.nextAt !== undefined && Number(sc.nextAt) <= nowMs);
	}

	private ensureListAll(): ScheduledCommand[] {
		if (!this.listAllCache) {
			this.listAllCache = this.sql
				.exec(
					`SELECT s.doc, s.next_at, p.name AS project
					 FROM schedules s JOIN projects p ON p.id = s.project_id
					 ORDER BY s.name`,
				)
				.toArray()
				.map((r) => {
					const sc = unmarshal(ScheduledCommandSchema, str(r.doc));
					sc.project = str(r.project);
					sc.nextAt = optBig(r.next_at);
					return sc;
				});
		}
		return this.listAllCache;
	}

	list(project: string): ScheduledCommand[] {
		const all = this.ensureListAll();
		const items = project ? all.filter((sc) => sc.project === project) : all;
		return items.map((sc) => clone(ScheduledCommandSchema, sc));
	}

	delete(name: string): boolean {
		const deleted = this.sql.exec("DELETE FROM schedules WHERE name = ?", name).rowsWritten > 0;
		if (deleted) {
			this.invalidateAll();
			this.onScheduleRunChanged?.();
		}
		return deleted;
	}

	setNextAt(name: string, nextAt: bigint | undefined): void {
		this.sql.exec(
			"UPDATE schedules SET next_at = ? WHERE name = ?",
			nextAt !== undefined ? Number(nextAt) : null,
			name,
		);
		if (this.listAllCache !== null) {
			for (const sc of this.listAllCache) {
				if (sc.name === name) {
					sc.nextAt = nextAt;
					break;
				}
			}
			this.hasActiveCache = this.listAllCache.some((sc) => sc.nextAt !== undefined);
		} else {
			this.hasActiveCache = null;
		}
	}

	addRun(run: ScheduledRun): ScheduledRun {
		const stored = clone(ScheduledRunSchema, run);
		stored.id = 0n;
		const id = this.sql.insert(
			"INSERT INTO schedule_runs (schedule, session_id, command_id, ended_at, doc) VALUES (?, ?, ?, ?, ?)",
			run.schedule,
			run.sessionId,
			run.commandId,
			run.endedAt !== undefined ? Number(run.endedAt) : null,
			marshal(ScheduledRunSchema, stored),
		);
		run.id = BigInt(id);
		this.recentRunsAllCache = null;
		this.allLiveRunsCache = null;
		this.onScheduleRunChanged?.();
		if (run.endedAt !== undefined) this.onRunEnded?.(run);
		return run;
	}

	updateLiveRun(run: ScheduledRun): boolean {
		const stored = clone(ScheduledRunSchema, run);
		stored.id = 0n;
		const res = this.sql.exec(
			"UPDATE schedule_runs SET session_id = ?, command_id = ?, ended_at = ?, doc = ? WHERE id = ? AND ended_at IS NULL",
			run.sessionId,
			run.commandId,
			run.endedAt !== undefined ? Number(run.endedAt) : null,
			marshal(ScheduledRunSchema, stored),
			run.id,
		);
		if (res.rowsWritten > 0) {
			this.recentRunsAllCache = null;
			this.allLiveRunsCache = null;
			this.onScheduleRunChanged?.();
			if (run.endedAt !== undefined) this.onRunEnded?.(run);
		}
		return res.rowsWritten > 0;
	}

	getRun(id: bigint): ScheduledRun {
		const rows = this.sql
			.exec("SELECT id, doc FROM schedule_runs WHERE id = ?", Number(id))
			.toArray();
		if (rows.length === 0) throw hotbedError(ErrorCode.NotFound, `no scheduled run ${id}`);
		return runRow(rows[0]);
	}

	private ensureAllLiveRuns(): ScheduledRun[] {
		if (!this.allLiveRunsCache) {
			this.allLiveRunsCache = this.sql
				.exec(
					"SELECT id, doc FROM schedule_runs INDEXED BY schedule_runs_live WHERE ended_at IS NULL ORDER BY id",
				)
				.toArray()
				.map(runRow);
		}
		return this.allLiveRunsCache;
	}

	liveRun(schedule: string): ScheduledRun | null {
		const live = this.ensureAllLiveRuns();
		for (let i = live.length - 1; i >= 0; i--) {
			if (live[i].schedule === schedule) {
				return clone(ScheduledRunSchema, live[i]);
			}
		}
		return null;
	}

	allLiveRuns(): ScheduledRun[] {
		return this.ensureAllLiveRuns().map((r) => clone(ScheduledRunSchema, r));
	}

	liveRunsOfSession(sessionId: string): ScheduledRun[] {
		const out: ScheduledRun[] = [];
		for (const r of this.ensureAllLiveRuns()) {
			if (r.sessionId === sessionId) {
				out.push(clone(ScheduledRunSchema, r));
			}
		}
		return out;
	}

	runs(schedule: string, limit: number): ScheduledRun[] {
		return this.sql
			.exec(
				"SELECT id, doc FROM schedule_runs WHERE schedule = ? ORDER BY id DESC LIMIT ?",
				schedule,
				limit,
			)
			.toArray()
			.map(runRow);
	}

	recentRuns(project: string, perSchedule: number): Map<string, ScheduledRun[]> {
		const schedules = this.ensureListAll();
		if (!this.recentRunsAllCache || this.recentRunsAllCache.perSchedule !== perSchedule) {
			const bySchedule = new Map<string, ScheduledRun[]>();
			if (perSchedule > 0) {
				// Per-schedule index seek on schedule_runs_schedule (schedule, id) reads only
				// `perSchedule` newest runs per schedule instead of scanning up to KEEP_RUNS
				// historical rows per schedule with a ROW_NUMBER() window sort.
				for (const sc of schedules) {
					const rows = this.sql
						.exec(
							"SELECT id, doc FROM schedule_runs INDEXED BY schedule_runs_schedule WHERE schedule = ? ORDER BY id DESC LIMIT ?",
							sc.name,
							perSchedule,
						)
						.toArray();
					if (rows.length > 0) {
						bySchedule.set(sc.name, rows.map(runRow));
					}
				}
			}
			this.recentRunsAllCache = { perSchedule, bySchedule };
		}
		const copy = new Map<string, ScheduledRun[]>();
		if (!project) {
			for (const [sched, list] of this.recentRunsAllCache.bySchedule) {
				copy.set(
					sched,
					list.map((r) => clone(ScheduledRunSchema, r)),
				);
			}
			return copy;
		}
		for (const sc of schedules) {
			if (sc.project !== project) continue;
			const list = this.recentRunsAllCache.bySchedule.get(sc.name);
			if (list) {
				copy.set(
					sc.name,
					list.map((r) => clone(ScheduledRunSchema, r)),
				);
			}
		}
		return copy;
	}

	/** Drops finished runs past each schedule's newest KEEP_RUNS, and those of deleted schedules. */
	prune(): void {
		const liveSchedules = new Set(this.ensureListAll().map((sc) => sc.name));
		// Covering index scan on schedule_runs_schedule instead of scanning every run
		// row with a correlated `ORDER BY id DESC LIMIT KEEP_RUNS` subquery per row.
		const runSchedules = this.sql
			.rows("SELECT DISTINCT schedule FROM schedule_runs INDEXED BY schedule_runs_schedule")
			.map((r) => str(r.schedule));
		let deleted = 0;
		for (const sched of runSchedules) {
			if (!liveSchedules.has(sched)) {
				deleted += this.sql.exec(
					"DELETE FROM schedule_runs WHERE schedule = ? AND ended_at IS NOT NULL",
					sched,
				).rowsWritten;
				continue;
			}
			const cutoff = this.sql.first(
				"SELECT id FROM schedule_runs INDEXED BY schedule_runs_schedule WHERE schedule = ? ORDER BY id DESC LIMIT 1 OFFSET ?",
				sched,
				KEEP_RUNS,
			);
			if (cutoff) {
				deleted += this.sql.exec(
					"DELETE FROM schedule_runs WHERE schedule = ? AND id <= ? AND ended_at IS NOT NULL",
					sched,
					num(cutoff.id),
				).rowsWritten;
			}
		}
		if (deleted > 0) {
			this.recentRunsAllCache = null;
			this.allLiveRunsCache = null;
			this.onScheduleRunChanged?.();
		}
	}
}
