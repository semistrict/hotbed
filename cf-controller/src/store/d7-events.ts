import { create, toJson } from "@bufbuild/protobuf";
import {
	AgentBridgeNoticeSchema,
	AgentMessageBridgeNoticeSchema,
	CIFailureBridgeNoticeSchema,
	MemoryBridgeNoticeSchema,
	QuestionSchema,
	QuestionState,
	type AgentBridgeNotice,
	type AgentMessageBridgeNotice,
	type CIFailureBridgeNotice,
	type MemoryBridgeNotice,
	type Question,
	type FailureWatch,
	type ThreadLaunch,
} from "../gen/hotbed/v1/hotbed_pb.ts";
import type { InterventionBridgeNotice, QuestionBridgeDownMessage } from "../question-bridge.ts";
import { threadMessage, threadTitle } from "../job-failures.ts";
import { num, str } from "../sql-values.ts";
import type { D7Store } from "./d7.ts";
import { truncateUtf8, type SqlKernel, type Row } from "./kernel.ts";

export interface FailureRef {
	runId: string;
	jobId: string;
	attempt: number;
	url: string;
	headSha: string;
}
export type EventSpec = {
	text: string;
	legacy?: QuestionBridgeDownMessage;
	environment?: string;
	destination?: string;
	runId?: string;
	ready?: number;
	known?: boolean;
} & (
	| { event: "question"; questionId: number; revision: string }
	| { event: "intervention" | "memory" | "agent" | "agent_message" }
	| { event: "ci_failure"; failure: FailureRef; others?: FailureRef[]; expiresAt: number }
	| { event: "launch"; launchId: string; watch: string; title: string; base: string }
);

export function questionKey(q: Question) {
	return `question:${q.id}:${q.revision}`;
}
export function ciKey(c: CIFailureBridgeNotice) {
	return `ci:${c.runId}:${c.jobId}:${c.attempt}`;
}
function decode(r: Row) {
	return {
		id: num(r.id),
		key: str(r.event_key),
		thread: str(r.thread),
		link: str(r.link),
		org: str(r.org),
		spec: JSON.parse(str(r.spec)) as EventSpec,
		receipt: str(r.receipt),
		status: str(r.status),
		invalid: !!num(r.invalid),
		attempts: num(r.attempts),
	};
}
export type EventRow = ReturnType<typeof decode>;

export class D7Events {
	// Scheduling hints only. SQLite is authoritative across hibernation and rollback.
	fresh = false;
	captureRun = false;
	onDisabled?: (link: string) => void;
	constructor(
		private readonly sql: SqlKernel,
		private readonly owner: D7Store,
	) {}
	enabled() {
		const l = this.owner.link();
		return l.status === "active" && l.notifications;
	}
	hasWork() {
		// The snapshot alarm check must stay free of SQLite reads on unlinked organizations.
		if (this.owner.link().status !== "active") return false;
		return !!this.sql.first(
			"SELECT 1 FROM d7_events INDEXED BY d7_event_due WHERE due IS NOT NULL LIMIT 1",
		);
	}
	// Never decide again from today's grant when a daemon requests a snapshot.
	routed(key: string, thread: string) {
		if (!this.owner.link().id) return false;
		const r = this.sql.first(
			"SELECT status FROM d7_events WHERE event_key=? AND thread=?",
			key,
			thread,
		);
		return !!r && r.status !== "legacy";
	}
	invalidate(subject: string, thread?: string) {
		this.sql.exec(
			"UPDATE d7_events SET invalid=1,due=0 WHERE due IS NOT NULL AND invalid=0 AND subject=?" +
				(thread ? " AND thread=?" : ""),
			subject,
			...(thread ? [thread] : []),
		);
	}
	private enqueue(key: string, thread: string, spec: EventSpec, subject = key) {
		const link = this.owner.link();
		if (!thread || !link.id) return false;
		if (this.routed(key, thread)) return true;
		const target = this.owner.target(thread);
		if (
			link.status !== "active" ||
			!(spec.event === "launch" ? link.launches : link.notifications)
		) {
			if (!target.known || link.status === "active") return false;
			this.sql.exec(
				"INSERT OR IGNORE INTO d7_events(event_key,subject,thread,link,org,spec,status) VALUES (?,?,?,?,?,?,'cancelled')",
				key,
				subject,
				thread,
				link.id,
				this.owner.source(),
				"{}",
			);
			return true;
		}
		this.fresh = true;
		if (spec.event === "memory" || spec.event === "agent") this.captureRun = true;
		spec.environment ||= target.environment;
		spec.known = target.known || spec.event === "launch";
		spec.text = truncateUtf8(spec.text, 65533);
		return this.sql.tx(() => {
			if (this.sql.first("SELECT id FROM d7_events WHERE event_key=? AND thread=?", key, thread))
				return false;
			if (subject !== key && spec.event !== "ci_failure") this.invalidate(subject, thread);
			this.sql.exec(
				"INSERT INTO d7_events(event_key,subject,thread,link,org,spec,status,due) VALUES (?,?,?,?,?,?,'pending',?)",
				key,
				subject,
				thread,
				link.id,
				this.owner.source(),
				JSON.stringify(spec),
				spec.event === "memory" || spec.event === "agent" ? 0 : (spec.ready ?? 0),
			);
			return true;
		});
	}
	// Called by QuestionStore in the same transaction as the answer, before
	// session polling or websocket delivery. The asking session can have ended.
	question(q: Question, what: string) {
		if (!this.owner.link().id || what === "moved") return;
		const subject = "question:" + q.id;
		this.invalidate(subject);
		const dismissed = q.state === QuestionState.DISMISSED;
		if (!dismissed && (q.state !== QuestionState.ANSWERED || q.noAnswerWake)) return;
		const response = dismissed
			? q.dismissed?.reason
			: [...(q.answer?.picked ?? []), q.answer?.other, q.answer?.notes].filter(Boolean).join("\n");
		const text = [
			`[Hotbed] Question #${q.id} ${dismissed ? "dismissed" : "answered"}`,
			q.prompt?.question,
			response,
			`hotbed question get ${q.id}`,
			`After acting on this response, run hotbed question ack ${q.id}.`,
		]
			.filter(Boolean)
			.join("\n");
		this.enqueue(
			questionKey(q),
			q.t3codeThreadId,
			{
				event: "question",
				questionId: q.id,
				revision: String(q.revision),
				ready: Number(q.updatedAt) + 5000,
				text,
				legacy: {
					type: "update",
					event: dismissed ? "dismissed" : "answered",
					questions: [toJson(QuestionSchema, q)],
				},
			},
			subject,
		);
	}
	intervention(i: InterventionBridgeNotice) {
		return this.enqueue(`intervention:${i.commandId}:${i.seq}`, i.t3codeThreadId, {
			event: "intervention",
			ready: i.at + 5000,
			text: [
				`[Hotbed] Command ${i.commandId} in session ${i.sessionId} was ${i.kind === "pause" ? "paused" : "stopped"} by ${i.by}.`,
				i.argv,
				i.comment,
				i.diagnosed ? "The intervention was diagnosed." : "",
			]
				.filter(Boolean)
				.join("\n"),
			legacy: { type: "intervention", intervention: i },
		});
	}
	memory(n: MemoryBridgeNotice, now: number) {
		const m = n.memory!;
		return n.targets.filter(
			(t) =>
				!this.enqueue(
					`memory:${m.id}:${m.revision}:${n.event}`,
					t.t3codeThreadId,
					{
						event: "memory",
						ready: now + 5000,
						text: [
							`[Hotbed] Memory ${t.ref} ${n.event}.`,
							m.summary,
							n.reason,
							n.supersedesIds.length ? "Supersedes " + n.supersedesIds.join(", ") : "",
							`hotbed memory get ${t.ref}`,
						]
							.filter(Boolean)
							.join("\n"),
						legacy: {
							type: "memory",
							memory: toJson(
								MemoryBridgeNoticeSchema,
								create(MemoryBridgeNoticeSchema, { ...n, targets: [t] }),
							),
						},
					},
					`memory:${m.id}`,
				),
		);
	}
	agent(n: AgentBridgeNotice, now: number) {
		const a = n.agent!;
		return n.targets.filter(
			(t) =>
				!this.enqueue(
					`agent:${a.id}:${a.revision}:${n.event}:${t.isSelf ? "self" : "other"}`,
					t.t3codeThreadId,
					{
						event: "agent",
						ready: now + 5000,
						text: [
							`[Hotbed] ${t.isSelf ? "Your persistent identity" : "Agent"} @${a.slug} (${a.name}) ${n.event}.`,
							a.description,
							n.previousName && "Previous name: " + n.previousName,
							n.reason,
						]
							.filter(Boolean)
							.join("\n"),
						legacy: {
							type: "agent",
							agent: toJson(
								AgentBridgeNoticeSchema,
								create(AgentBridgeNoticeSchema, { ...n, targets: [t] }),
							),
						},
					},
					`agent:${a.id}`,
				),
		);
	}
	message(n: AgentMessageBridgeNotice) {
		const m = n.message!;
		return this.enqueue("msg:" + m.id, m.targetT3codeThreadId, {
			event: "agent_message",
			text: `[Hotbed] Message #${m.id} to @${n.agentSlug} from ${m.senderSession || m.senderLogin || "user"}\n\n${m.body}`,
			legacy: { type: "agent_message", agentMessage: toJson(AgentMessageBridgeNoticeSchema, n) },
		});
	}
	ci(n: CIFailureBridgeNotice, now: number) {
		const url = `https://${n.githubHost || "github.com"}/${n.githubRepo}/pull/${n.githubPrNumber}`;
		return n.candidateThreadIds.filter(
			(thread) =>
				!this.enqueue(
					ciKey(n),
					thread,
					{
						event: "ci_failure",
						ready: now + 30000,
						expiresAt: now + 300000,
						failure: { url, headSha: n.sha, jobId: n.jobId, runId: n.runId, attempt: n.attempt },
						text: `[Hotbed] ${n.workflowName} / ${n.jobName} failed (attempt ${n.attempt}).\n${url} at ${n.sha}\nhotbed ci log ${n.runId} --job-id ${n.jobId}`,
						legacy: {
							type: "ci_failure",
							ciFailure: toJson(
								CIFailureBridgeNoticeSchema,
								create(CIFailureBridgeNoticeSchema, { ...n, candidateThreadIds: [thread] }),
							),
						},
					},
					`ci:${n.runId}`,
				),
		);
	}
	launch(w: FailureWatch, l: ThreadLaunch, prior: ThreadLaunch[], origin: string) {
		const link = this.owner.link();
		if (w.d7LinkId !== link.id || !link.launches || link.status !== "active") return false;
		return this.enqueue(
			"launch:" + l.id,
			w.d7Thread,
			{
				event: "launch",
				environment: w.d7Environment,
				launchId: String(l.id),
				watch: w.name,
				title: threadTitle(w, l)
					.replace(/[\r\n]/g, " ")
					.slice(0, 200)
					.trim(),
				text: threadMessage(w, l, prior, origin),
				base: w.base,
			},
			"launch:" + w.name,
		);
	}
	groupFailures(r: EventRow, now: number, valid: (other: EventRow) => boolean) {
		const s = r.spec;
		if (s.event !== "ci_failure") return;
		const rows = this.sql.rows(
			"SELECT * FROM d7_events INDEXED BY d7_event_subject WHERE subject=? AND thread=? AND due IS NOT NULL AND status='pending' AND id>? ORDER BY id LIMIT 50",
			"ci:" + s.failure.runId,
			r.thread,
			r.id,
		);
		for (const child of rows.map(decode)) {
			const c = child.spec;
			if (
				c.event !== "ci_failure" ||
				child.link !== r.link ||
				c.failure.url !== s.failure.url ||
				c.failure.headSha !== s.failure.headSha ||
				c.expiresAt <= now ||
				!valid(child)
			)
				continue;
			const text = s.text + "\n\n" + c.text;
			if (truncateUtf8(text, 65533) !== text) break;
			(s.others ??= []).push(c.failure);
			s.text = text;
			this.save(child, "coalesced", null);
		}
	}
	markInvalid(id: number) {
		this.sql.exec("UPDATE d7_events SET invalid=1,due=0 WHERE id=? AND due IS NOT NULL", id);
	}
	next(now: number) {
		const r = this.sql.first(
			`SELECT * FROM d7_events d INDEXED BY d7_event_due WHERE due<=?
 AND (invalid=1 OR receipt!='' OR NOT EXISTS(SELECT 1 FROM d7_events p INDEXED BY d7_event_fifo WHERE p.thread=d.thread AND p.id<d.id AND p.due IS NOT NULL AND p.receipt='' AND p.invalid=0))
 ORDER BY due,id LIMIT 1`,
			now,
		);
		if (r) return decode(r);
	}
	invalid(id: number) {
		const r = this.sql.first("SELECT invalid FROM d7_events WHERE id=? AND due IS NOT NULL", id);
		return !r || !!num(r.invalid);
	}
	save(r: EventRow, status: string, due: number | null, reason = "") {
		this.sql.exec(
			"UPDATE d7_events SET status=?,spec=?,receipt=?,due=?,attempts=attempts+1,reason=? WHERE id=? AND due IS NOT NULL",
			status,
			due === null ? "{}" : JSON.stringify(r.spec),
			r.receipt,
			due,
			reason,
			r.id,
		);
	}
}
