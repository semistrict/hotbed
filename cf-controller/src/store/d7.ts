import { D7Events } from "./d7-events.ts";
import { create } from "@bufbuild/protobuf";
import { enumWord } from "../enums.ts";
import {
	D7LinkSchema,
	QuickResponseSchema,
	ReviewBridgeNoticeSchema,
	ReviewVerdictSchema,
	type D7Link,
	type ReviewBatch,
	type ReviewBridgeNotice,
} from "../gen/hotbed/v1/hotbed_pb.ts";
import { num, str } from "../sql-values.ts";
import { marshal, truncateUtf8, unmarshal, type SqlKernel } from "./kernel.ts";
import type { MetaStore } from "./meta.ts";

export function reviewText(batch: ReviewBatch): string {
	const lines = [
		`[Hotbed] Review #${batch.reviewId} — ${enumWord(ReviewVerdictSchema, batch.verdict)} — ${batch.reviewTitle}`,
		batch.cockpitUrl,
		batch.body,
	];
	for (const c of batch.comments) {
		const anchor = [
			c.findingId && `finding #${c.findingId}`,
			c.walkthroughStep && `step ${c.walkthroughStep}`,
			c.hunkId,
			c.path,
			c.lineSide,
			c.startLine && (c.endLine > c.startLine ? `${c.startLine}-${c.endLine}` : c.startLine),
		]
			.filter(Boolean)
			.join(" ");
		lines.push(
			[anchor, c.quick && enumWord(QuickResponseSchema, c.quick), c.text]
				.filter(Boolean)
				.join(" — "),
		);
	}
	return truncateUtf8(lines.filter(Boolean).join("\n\n"), 65533);
}

// Stored links are hints only. Never send credentials or a notice to their origins.
export function address(url: string, thread: string) {
	try {
		const u = new URL(url);
		const d7 =
			u.protocol === "https:" &&
			(u.hostname === "d7.semistrict.com" || u.hostname.endsWith(".d7.semistrict.com"));
		const match = /^\/(?:threads\/)?([^/]+)\/([^/]+)\/?$/.exec(u.pathname);
		if (
			match &&
			(d7 || u.origin === "https://app.t3.codes") &&
			decodeURIComponent(match[2]!) === thread
		)
			return { d7, environment: decodeURIComponent(match[1]!) };
		return { d7, environment: "" };
	} catch {
		return { d7: false, environment: "" };
	}
}

export class D7Store {
	readonly events: D7Events;
	constructor(
		private readonly sql: SqlKernel,
		private readonly meta: MetaStore,
	) {
		this.events = new D7Events(this.sql, this);
	}
	link(): D7Link {
		const value = this.meta.get("d7_link");
		return value
			? unmarshal(D7LinkSchema, value)
			: create(D7LinkSchema, { status: "disconnected" });
	}
	save(link: D7Link, org: string) {
		this.sql.tx(() => {
			this.meta.set(
				"d7_link",
				marshal(D7LinkSchema, create(D7LinkSchema, { ...link, approvalUrl: "" })),
			);
			this.meta.set("d7_source", org);
			if (["revoking", "revoked", "expired"].includes(link.status)) {
				this.events.onDisabled?.(link.id);
				this.sql.exec(
					"UPDATE d7_events SET due=NULL,spec='{}',status='cancelled',reason='Link disabled' WHERE due IS NOT NULL AND link=?",
					link.id,
				);
				this.sql.exec(
					"UPDATE d7_deliveries SET due=NULL,status='cancelled',reason='Link disabled' WHERE due IS NOT NULL AND link=?",
					link.id,
				);
			}
		});
	}
	source() {
		return this.meta.get("d7_source") ?? "";
	}
	target(thread: string) {
		const bound = this.sql.first("SELECT link,environment FROM d7_bindings WHERE thread=?", thread);
		const recent = this.sql.first(
			"SELECT t3code_thread_url FROM sessions INDEXED BY sessions_t3code_thread_id WHERE t3code_thread_id=? AND t3code_thread_id!='' ORDER BY last_active_at DESC LIMIT 1",
			thread,
		);
		const hint = address(str(recent?.t3code_thread_url), thread);
		return { known: !!bound || hint.d7, environment: str(bound?.environment) || hint.environment };
	}
	remember(thread: string, environment: string, link: string) {
		this.sql.exec(
			"INSERT OR REPLACE INTO d7_bindings(thread,environment,link) VALUES(?,?,?)",
			thread,
			environment,
			link,
		);
	}

	// A handoff can replace both IDs. Freeze the resolved pair for retries,
	// while future lookups of the original ID still start at its own environment.
	pin(
		id: number,
		thread: string,
		hint: string,
		link: string,
		result: { id: string; environmentId: string },
	) {
		this.sql.tx(() => {
			this.sql.exec(
				"UPDATE d7_deliveries SET destination=?,environment=?,status='sending' WHERE id=?",
				result.id,
				result.environmentId,
				id,
			);
			this.remember(thread, result.id === thread ? result.environmentId : hint, link);
		});
	}

	// Called inside persistBridgeBatch. Only legacy targets go into the replay
	// document. Neither a reconnect nor a later unlink may change that decision.
	route(batch: ReviewBatch, targets: string[]) {
		const link = this.link();
		if (!link.id) return targets;
		const legacy: string[] = [];
		for (const thread of targets) {
			const target = this.target(thread);
			if (link.status !== "active") {
				if (!target.known) legacy.push(thread);
				continue;
			}
			this.sql.exec(
				"INSERT INTO d7_deliveries(batch_id,thread,environment,link,org,message,status,due) VALUES(?,?,?,?,?,?,?,0)",
				batch.id,
				thread,
				target.environment,
				link.id,
				this.source(),
				reviewText(batch),
				target.known ? "resolving" : "unclassified",
			);
		}
		return legacy;
	}
	hasWork() {
		const link = this.link();
		if (!link.id) return false;
		return (
			["pending", "revoking"].includes(link.status) ||
			this.events.hasWork() ||
			!!this.sql.first("SELECT 1 FROM d7_deliveries WHERE due IS NOT NULL LIMIT 1")
		);
	}
	lastError() {
		return (
			str(
				this.sql.first(
					"SELECT reason FROM d7_events WHERE status='failed' AND link=? ORDER BY id DESC LIMIT 1",
					this.link().id,
				)?.reason,
			) ||
			str(
				this.sql.first(
					"SELECT reason FROM d7_deliveries WHERE status='failed' AND link=? ORDER BY id DESC LIMIT 1",
					this.link().id,
				)?.reason,
			)
		);
	}
	next(now: number) {
		// Preserve order up to durable D7 enqueue. Receipt polling must not hold
		// later submissions behind a sleeping desktop.
		const row = this.sql.first(
			`SELECT * FROM d7_deliveries d INDEXED BY d7_due WHERE due<=?
    AND (receipt!='' OR NOT EXISTS(SELECT 1 FROM d7_deliveries p INDEXED BY d7_fifo
     WHERE p.thread=d.thread AND p.id<d.id AND p.due IS NOT NULL AND p.receipt=''))
    ORDER BY due,id LIMIT 1`,
			now,
		);
		if (!row) return;
		return {
			id: num(row.id),
			batch: num(row.batch_id),
			thread: str(row.thread),
			environment: str(row.environment),
			destination: str(row.destination),
			link: str(row.link),
			org: str(row.org),
			text: str(row.message),
			status: str(row.status),
			receipt: str(row.receipt),
			attempts: num(row.attempts),
		};
	}
	finish(id: number, status: string, due: number | null, reason = "", receipt = "") {
		this.sql.exec(
			"UPDATE d7_deliveries SET status=?,due=?,reason=?,receipt=?,attempts=attempts+1 WHERE id=? AND due IS NOT NULL",
			status,
			due,
			reason,
			receipt,
			id,
		);
	}
	// Only an unclassified, never-submitted legacy address may take this route.
	legacy(id: number, batch: number, thread: string): ReviewBridgeNotice {
		return this.sql.tx(() => {
			const row = this.sql.first("SELECT doc FROM review_batches WHERE id=?", batch);
			const notice = unmarshal(ReviewBridgeNoticeSchema, str(row?.doc));
			notice.targetT3codeThreadIds.push(thread);
			this.sql.exec(
				"UPDATE review_batches SET doc=? WHERE id=?",
				marshal(ReviewBridgeNoticeSchema, notice),
				batch,
			);
			this.finish(id, "legacy", null);
			notice.targetT3codeThreadIds = [thread];
			return notice;
		});
	}
}
