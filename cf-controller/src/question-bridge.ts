import { ciKey, questionKey, type D7Events } from "./store/d7-events.ts";
import { clone, toJson, type JsonValue } from "@bufbuild/protobuf";
import {
	AgentBridgeNoticeSchema,
	CIFailureBridgeNoticeSchema,
	type CIFailureBridgeNotice,
	AgentMessageBridgeNoticeSchema,
	MemoryBridgeNoticeSchema,
	QuestionSchema,
	QuestionState,
	ReviewBridgeNoticeSchema,
	type AgentBridgeNotice,
	type AgentMessageBridgeNotice,
	type MemoryBridgeNotice,
	type Question,
	type ReviewBridgeNotice,
} from "./gen/hotbed/v1/hotbed_pb.ts";

export const QUESTION_BRIDGE_TAG = "question-bridge";

/**
 * Attachment persisted across Durable Object WebSocket hibernation for
 * outbound question-bridge clients (`/ws/questions`).
 */
export interface QuestionBridgeAttachment {
	kind: "question-bridge";
	hostname: string;
	login: string;
	connectedAt: number;
}

export type QuestionBridgeEvent =
	| "answered"
	| "dismissed"
	| "handled"
	| "reopened"
	| "revised"
	| "deleted";

export interface InterventionBridgeNotice {
	commandId: string;
	seq: number;
	kind: "stop" | "pause";
	sessionId: string;
	t3codeThreadId: string;
	argv: string;
	by: string;
	comment: string;
	diagnosed: boolean;
	at: number;
}

export type QuestionBridgeDownMessage =
	| {
			type: "snapshot";
			questions: JsonValue[];
			agentMessages?: JsonValue[];
			reviewBatches?: JsonValue[];
			ciFailures?: JsonValue[];
	  }
	| {
			type: "update";
			event: QuestionBridgeEvent;
			questions: JsonValue[];
	  }
	| {
			type: "intervention";
			intervention: InterventionBridgeNotice;
	  }
	| {
			type: "memory";
			memory: JsonValue;
	  }
	| {
			type: "agent";
			agent: JsonValue;
	  }
	| {
			type: "agent_message";
			agentMessage: JsonValue;
	  }
	| { type: "ci_failure"; ciFailure: JsonValue }
	// A thread launch waits for host's daemon, which claims it (ClaimThreadLaunch).
	| { type: "thread_launch"; host: string }
	| {
			type: "review";
			review: JsonValue;
	  };

interface QuestionBridgeUpMessage {
	type?: string;
}

function isOutboxState(state: QuestionState): boolean {
	return state === QuestionState.ANSWERED || state === QuestionState.DISMISSED;
}

function serializeQuestion(q: Question): JsonValue {
	// An answer can replace a dismissal already queued by a daemon. An id-only
	// update evicts it from old and new daemons without scheduling another wake.
	if (q.noAnswerWake && q.state === QuestionState.ANSWERED) return { id: q.id };
	const copy = clone(QuestionSchema, q);
	copy.history = [];
	copy.reminder = undefined;
	return toJson(QuestionSchema, copy);
}

/**
 * Manages persistent outbound bridge WebSocket connections (`/ws/questions`)
 * inside ControllerDO using Cloudflare's WebSocket Hibernation API so idle
 * sockets survive DO hibernation without billing or waking until a question
 * actually mutates.
 */
export class QuestionBridgeHub {
	private readonly ctx: DurableObjectState;

	constructor(
		ctx: DurableObjectState,
		private readonly events?: D7Events,
		private readonly now: () => number = Date.now,
	) {
		this.ctx = ctx;
	}

	/** Accepts an upgraded WebSocket and immediately pushes the current T3 outbox snapshot. */
	accept(
		ws: WebSocket,
		attachment: QuestionBridgeAttachment,
		initialQuestions: Question[],
		initialAgentMessages: AgentMessageBridgeNotice[] = [],
		initialReviewBatches: ReviewBridgeNotice[] = [],
		ciFailures: CIFailureBridgeNotice[] = [],
	): void {
		this.ctx.acceptWebSocket(ws, [QUESTION_BRIDGE_TAG]);
		ws.serializeAttachment(attachment);
		this.sendSnapshot(ws, initialQuestions, initialAgentMessages, initialReviewBatches, ciFailures);
	}

	/** Reports whether ws belongs to the question bridge rather than the worker tunnel. */
	isBridgeSocket(ws: WebSocket): boolean {
		try {
			return this.ctx.getTags(ws).includes(QUESTION_BRIDGE_TAG);
		} catch {
			// Fall back to attachment inspection if tags are unavailable.
		}
		const meta = ws.deserializeAttachment() as { kind?: string } | null;
		return meta?.kind === "question-bridge";
	}

	connectedCount(): number {
		let count = 0;
		for (const ws of this.ctx.getWebSockets(QUESTION_BRIDGE_TAG)) {
			if (ws.readyState === WebSocket.OPEN) {
				count += 1;
			}
		}
		return count;
	}

	sendSnapshot(
		ws: WebSocket,
		questions: Question[],
		agentMessages: AgentMessageBridgeNotice[] = [],
		reviewBatches: ReviewBridgeNotice[] = [],
		ciFailures: CIFailureBridgeNotice[] = [],
	): void {
		if (ws.readyState !== WebSocket.OPEN) return;
		const filtered = questions.filter(
			(q) =>
				Boolean(q.t3codeThreadId) &&
				isOutboxState(q.state) &&
				!this.events?.routed(questionKey(q), q.t3codeThreadId) &&
				!(q.noAnswerWake && q.state === QuestionState.ANSWERED),
		);
		const filteredMsgs = agentMessages.filter(
			({ message: m }) =>
				m?.targetT3codeThreadId && !this.events?.routed("msg:" + m.id, m.targetT3codeThreadId),
		);
		if (this.events)
			ciFailures = ciFailures
				.map((f) => ({
					...f,
					candidateThreadIds: f.candidateThreadIds.filter((t) => !this.events!.routed(ciKey(f), t)),
				}))
				.filter((f) => f.candidateThreadIds.length);
		const filteredReviews = reviewBatches.filter(
			(rb) => Boolean(rb.batch) && rb.targetT3codeThreadIds.length > 0,
		);
		const frame: QuestionBridgeDownMessage = {
			type: "snapshot",
			questions: filtered.map(serializeQuestion),
			...(ciFailures.length
				? { ciFailures: ciFailures.map((f) => toJson(CIFailureBridgeNoticeSchema, f)) }
				: {}),
			...(filteredMsgs.length > 0
				? {
						agentMessages: filteredMsgs.map((m) => toJson(AgentMessageBridgeNoticeSchema, m)),
					}
				: {}),
			...(filteredReviews.length > 0
				? {
						reviewBatches: filteredReviews.map((rb) => toJson(ReviewBridgeNoticeSchema, rb)),
					}
				: {}),
		};
		try {
			ws.send(JSON.stringify(frame));
		} catch {
			// Ignore broken socket; close handler will clean up.
		}
	}

	/** Pushes question state mutations for T3-associated questions to all connected bridges. */
	broadcastUpdate(event: QuestionBridgeEvent, questions: Question[]): void {
		const relevant = questions.filter((q) => Boolean(q.t3codeThreadId));
		if (relevant.length === 0) return;
		this.broadcast({
			type: "update",
			event,
			questions: relevant.map((q) =>
				this.events?.routed(questionKey(q), q.t3codeThreadId) ? { id: q.id } : serializeQuestion(q),
			),
		});
	}

	/** Pushes an external command intervention (stop/pause by a user or another session) to all connected bridges. */
	broadcastIntervention(intervention: InterventionBridgeNotice): void {
		if (!intervention.t3codeThreadId || this.events?.intervention(intervention)) return;
		this.broadcast({
			type: "intervention",
			intervention,
		});
	}

	/** Pushes a newly deliverable memory to all connected bridges so running T3 threads are notified. */
	broadcastMemory(notice: MemoryBridgeNotice): void {
		if (!notice.memory || notice.targets.length === 0) return;
		if (this.events) notice = { ...notice, targets: this.events.memory(notice, this.now()) };
		if (!notice.targets.length) return;
		this.broadcast({
			type: "memory",
			memory: toJson(MemoryBridgeNoticeSchema, notice),
		});
	}

	/** Pushes a persistent agent roster update to all connected bridges so running T3 threads stay current. */
	broadcastAgent(notice: AgentBridgeNotice): void {
		if (!notice.agent || notice.targets.length === 0) return;
		if (this.events) notice = { ...notice, targets: this.events.agent(notice, this.now()) };
		if (!notice.targets.length) return;
		this.broadcast({
			type: "agent",
			agent: toJson(AgentBridgeNoticeSchema, notice),
		});
	}

	/** Pushes a direct message for a persistent agent to all connected bridges so the owning host delivers it. */
	broadcastAgentMessage(notice: AgentMessageBridgeNotice): void {
		if (
			!notice.message?.targetT3codeThreadId ||
			this.events?.routed("msg:" + notice.message.id, notice.message.targetT3codeThreadId)
		)
			return;
		this.broadcast({
			type: "agent_message",
			agentMessage: toJson(AgentMessageBridgeNoticeSchema, notice),
		});
	}

	/** Pushes a submitted PR review batch (or standalone user review comment) to all connected bridges so the owning T3 Code thread wakes up immediately. */
	broadcastReview(notice: ReviewBridgeNotice): void {
		if (!notice.batch || notice.targetT3codeThreadIds.length === 0) return;
		this.broadcast({ type: "review", review: toJson(ReviewBridgeNoticeSchema, notice) });
	}

	broadcastCIFailure(notice: CIFailureBridgeNotice): void {
		if (this.events) notice = { ...notice, candidateThreadIds: this.events.ci(notice, this.now()) };
		if (!notice.candidateThreadIds.length) return;
		this.broadcast({ type: "ci_failure", ciFailure: toJson(CIFailureBridgeNoticeSchema, notice) });
	}

	/** Tells host's daemon a thread launch waits for it; one not connected claims when it connects. */
	broadcastThreadLaunch(host: string): void {
		this.broadcast({ type: "thread_launch", host });
	}

	broadcast(frame: QuestionBridgeDownMessage): void {
		const sockets = this.ctx.getWebSockets(QUESTION_BRIDGE_TAG);
		if (!sockets.length) return;
		const payload = JSON.stringify(frame);
		for (const ws of sockets) {
			if (ws.readyState !== WebSocket.OPEN) continue;
			try {
				ws.send(payload);
			} catch {
				// Ignore broken socket so remaining bridges still receive the update.
			}
		}
	}

	handleMessage(
		ws: WebSocket,
		message: string | ArrayBuffer,
		snapshotFn: () => Question[],
		agentMessagesFn?: () => AgentMessageBridgeNotice[],
		reviewBatchesFn?: () => ReviewBridgeNotice[],
		ciFailuresFn?: () => CIFailureBridgeNotice[],
	): void {
		const text =
			typeof message === "string" ? message : new TextDecoder().decode(new Uint8Array(message));
		if (text === "ping") {
			try {
				ws.send("pong");
			} catch {
				// ignore
			}
			return;
		}
		let msg: QuestionBridgeUpMessage;
		try {
			msg = JSON.parse(text) as QuestionBridgeUpMessage;
		} catch {
			return;
		}
		if (msg.type === "resync") {
			this.sendSnapshot(
				ws,
				snapshotFn(),
				agentMessagesFn ? agentMessagesFn() : [],
				reviewBatchesFn ? reviewBatchesFn() : [],
				ciFailuresFn?.(),
			);
		}
	}

	handleClose(_ws: WebSocket, _code: number, _reason: string): void {
		// Hibernating sockets are tracked by ctx.getWebSockets(QUESTION_BRIDGE_TAG).
	}
}
