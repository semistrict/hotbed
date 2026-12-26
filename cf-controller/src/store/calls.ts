import { clone, create } from "@bufbuild/protobuf";
import {
	CallGrouping,
	CallOutcome,
	CallSummarySchema,
	SessionCallSchema,
	SummarizeCallsResponseSchema,
	type CallSummary,
	type SessionCall,
	type SummarizeCallsResponse,
} from "../gen/hotbed/v1/hotbed_pb.ts";
import { durationStats } from "../freshens.ts";
import { num, str } from "../sql-values.ts";
import { KEEP_HISTORY_MS } from "./commands.ts";
import { marshal, truncateUtf8, unmarshal, type SqlKernel } from "./kernel.ts";

/** Max UTF-8 bytes kept of an error's message, and of any other text of a call. */
const MAX_TEXT_BYTES = 300;
/** How many flags of a call are kept. */
const MAX_FLAGS = 50;

/** Which calls are meant; an empty field is any. */
export interface CallFilter {
	project: string;
	session: string;
	command: string;
	outcome: CallOutcome;
	sinceMs: number;
}

/** What each grouping counts calls by, of session_calls c, sessions s and projects p. */
const GROUP_KEY: Record<Exclude<CallGrouping, CallGrouping.UNSPECIFIED>, string> = {
	[CallGrouping.COMMAND]: "c.command",
	[CallGrouping.SESSION]: "c.session_id",
	[CallGrouping.MODEL]: "s.model",
	[CallGrouping.PROJECT]: "p.name",
	[CallGrouping.BUILD]: "c.build",
	[CallGrouping.ERROR]: "c.error_code",
};

function buildCallQuery(
	f: CallFilter,
	opts: { needSession: boolean; needProject: boolean; indexHint?: string },
): { from: string; where: string; args: unknown[] } {
	const clauses = ["c.started_at >= ?"];
	const args: unknown[] = [f.sinceMs];
	const only = (column: string, value: unknown) => {
		if (!value) return;
		clauses.push(`${column} = ?`);
		args.push(value);
	};
	only("c.session_id", f.session);
	only("c.command", f.command);
	only("c.outcome", f.outcome);

	const joinSession = opts.needSession || opts.needProject || f.project !== "";
	const parts = [`FROM session_calls c${opts.indexHint ?? ""}`];
	if (joinSession) {
		parts.push("JOIN sessions s ON s.id = c.session_id");
	}
	if (opts.needProject) {
		parts.push("JOIN projects p ON p.id = s.project_id");
		only("p.name", f.project);
	} else if (f.project) {
		clauses.push("s.project_id = (SELECT id FROM projects WHERE name = ?)");
		args.push(f.project);
	}
	return { from: parts.join(" "), where: `WHERE ${clauses.join(" AND ")}`, args };
}

function selectCallIndex(f: CallFilter): string {
	if (f.session) return " INDEXED BY session_calls_session";
	if (f.command) return " INDEXED BY session_calls_command_started";
	if (f.outcome) return " INDEXED BY session_calls_outcome_started";
	return " INDEXED BY session_calls_started";
}

function compareCallsNewestFirst(a: SessionCall, b: SessionCall): number {
	if (a.startedAt !== b.startedAt) return a.startedAt > b.startedAt ? -1 : 1;
	return a.id < b.id ? -1 : a.id > b.id ? 1 : 0;
}

/** Calls counted so far, and how long each that ended took. */
class Tally {
	private readonly outcomes = new Map<CallOutcome, number>();
	private readonly sessions = new Set<string>();
	private readonly seconds: number[] = [];
	calls = 0;

	add(outcome: CallOutcome, session: string, seconds: number | null): void {
		this.calls++;
		this.outcomes.set(outcome, (this.outcomes.get(outcome) ?? 0) + 1);
		this.sessions.add(session);
		if (seconds !== null) this.seconds.push(seconds);
	}

	summary(key: string): CallSummary {
		const ended = (o: CallOutcome) => this.outcomes.get(o) ?? 0;
		return create(CallSummarySchema, {
			key,
			calls: this.calls,
			sessions: this.sessions.size,
			ok: ended(CallOutcome.OK),
			commandFailed: ended(CallOutcome.COMMAND_FAILED),
			errors: ended(CallOutcome.ERROR),
			interrupted: ended(CallOutcome.INTERRUPTED),
			killed: ended(CallOutcome.KILLED),
			duration: durationStats(this.seconds),
		});
	}
}

/** The hotbed commands and MCP tool calls sessions made, for as long as command history. */
export class CallStore {
	constructor(private readonly sql: SqlKernel) {}

	/** Keeps `calls`, but for those kept already and those of no session here. */
	add(calls: SessionCall[]): void {
		this.sql.tx(() => {
			for (const given of calls) {
				const c = clone(SessionCallSchema, given);
				c.project = "";
				c.command = truncateUtf8(c.command, MAX_TEXT_BYTES);
				c.flags = c.flags.slice(0, MAX_FLAGS).map((f) => truncateUtf8(f, MAX_TEXT_BYTES));
				c.errorCode = truncateUtf8(c.errorCode, MAX_TEXT_BYTES);
				c.error = truncateUtf8(c.error, MAX_TEXT_BYTES);
				this.sql.exec(
					`INSERT INTO session_calls
					   (id, session_id, started_at, ended_at, command, outcome, error_code, build, doc)
					 SELECT ?, id, ?, ?, ?, ?, ?, ?, ? FROM sessions WHERE id = ?
					 ON CONFLICT (id) DO NOTHING`,
					c.id,
					c.startedAt,
					c.endedAt ?? null,
					c.command,
					c.outcome,
					c.errorCode,
					c.build,
					marshal(SessionCallSchema, c),
					c.sessionId,
				);
			}
		});
	}

	/** The newest `limit` calls, and how many older ones match. */
	list(filter: CallFilter, limit: number): { calls: SessionCall[]; more: number } {
		if (limit <= 0) return { calls: [], more: 0 };
		// Stream directly off the most selective (prefix, started_at) index in
		// started_at DESC order so SQLite never builds a TEMP B-TREE over the full
		// window; tie-break same-millisecond rows by id ASC in JS.
		const indexHint = selectCallIndex(filter);
		const q = buildCallQuery(filter, {
			needSession: true,
			needProject: filter.project === "",
			indexHint,
		});
		const projectCol = filter.project === "" ? "p.name AS project" : "? AS project";
		const selectArgs = filter.project === "" ? q.args : [filter.project, ...q.args];
		const calls: SessionCall[] = [];
		const seen = new Set<string>();
		for (const r of this.sql.exec(
			`SELECT c.doc, ${projectCol} ${q.from} ${q.where} ORDER BY c.started_at DESC LIMIT ?`,
			...selectArgs,
			limit,
		)) {
			const c = unmarshal(SessionCallSchema, str(r.doc));
			c.project = str(r.project);
			calls.push(c);
			seen.add(c.id);
		}
		if (calls.length < limit) {
			calls.sort(compareCallsNewestFirst);
			return { calls, more: 0 };
		}
		// Include any extra rows sharing the boundary started_at millisecond so
		// (started_at DESC, id ASC) tie-breaking stays exact without sorting all rows.
		const boundaryMs = calls[calls.length - 1]!.startedAt;
		const tieWhere = `${q.where} AND c.started_at = ?`;
		for (const r of this.sql.exec(
			`SELECT c.doc, ${projectCol} ${q.from} ${tieWhere}`,
			...selectArgs,
			boundaryMs,
		)) {
			const c = unmarshal(SessionCallSchema, str(r.doc));
			if (seen.has(c.id)) continue;
			c.project = str(r.project);
			calls.push(c);
			seen.add(c.id);
		}
		calls.sort(compareCallsNewestFirst);
		if (calls.length > limit) {
			calls.length = limit;
		}
		const countQ = buildCallQuery(filter, {
			needSession: false,
			needProject: false,
			indexHint,
		});
		const total = this.sql
			.exec(`SELECT COUNT(*) AS n ${countQ.from} ${countQ.where}`, ...countQ.args)
			.one().n;
		return { calls, more: Math.max(0, num(total) - calls.length) };
	}

	/** Counts calls by what they have in common, the most first. */
	summarize(
		filter: CallFilter,
		by: Exclude<CallGrouping, CallGrouping.UNSPECIFIED>,
	): SummarizeCallsResponse {
		const needProject = by === CallGrouping.PROJECT;
		const needSession = by === CallGrouping.MODEL;
		const indexHint = selectCallIndex(filter);
		const q = buildCallQuery(filter, { needSession, needProject, indexHint });
		const groups = new Map<string, Tally>();
		const total = new Tally();
		// A row at a time, and never its doc: there may be a month of them.
		for (const r of this.sql.exec(
			`SELECT ${GROUP_KEY[by]} AS key, c.session_id, c.outcome,
			   (c.ended_at - c.started_at) / 1000.0 AS seconds ${q.from} ${q.where}`,
			...q.args,
		)) {
			const key = str(r.key);
			let group = groups.get(key);
			if (!group) groups.set(key, (group = new Tally()));
			const seconds = r.seconds === null ? null : num(r.seconds);
			const outcome = num(r.outcome);
			const session = str(r.session_id);
			group.add(outcome, session, seconds);
			total.add(outcome, session, seconds);
		}
		return create(SummarizeCallsResponseSchema, {
			groups: [...groups]
				.sort(([a, x], [b, y]) => y.calls - x.calls || (a < b ? -1 : 1))
				.map(([key, t]) => t.summary(key)),
			total: total.summary(""),
		});
	}

	prune(nowMs: number): void {
		this.sql.exec("DELETE FROM session_calls WHERE started_at < ?", nowMs - KEEP_HISTORY_MS);
	}
}
