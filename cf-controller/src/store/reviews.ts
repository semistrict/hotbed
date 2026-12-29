import {
	ActorKind,
	FindingDecision,
	FindingSchema,
	FindingSeverity,
	QuickResponse,
	QuickResponseSchema,
	ReviewBatchSchema,
	ReviewBridgeNoticeSchema,
	ReviewEventSchema,
	ReviewerSchema,
	ReviewerState,
	ReviewSchema,
	ReviewState,
	ReviewStateSchema,
	ReviewUpdate_What,
	ReviewUpdateSchema,
	ReviewVerdict,
	ReviewWalkthroughSchema,
	SessionEventSchema,
	StampSchema,
	type Finding,
	type Review,
	type ReviewBatch,
	type ReviewBridgeNotice,
	type ReviewEvent,
	type ReviewWalkthrough,
	type Stamp,
} from "../gen/hotbed/v1/hotbed_pb.ts";
import { enumFromName, enumName } from "../enums.ts";
import { big, num, str } from "../sql-values.ts";
import { ErrorCode, hotbedError } from "../errors.ts";
import { firstLine } from "../encoding.ts";
import { create, clone } from "@bufbuild/protobuf";
import { idChunks, marshal, unmarshal, type SqlKernel } from "./kernel.ts";
import type { ProjectStore } from "./projects.ts";
import type { D7Store } from "./d7.ts";
import type { SessionStore } from "./sessions.ts";

const stateName = (s: ReviewState): string => enumName(ReviewStateSchema, s);

// Cloudflare Durable Object SQLite rows cap at 2 MiB; leave headroom for UTF-8
// encoding and JSON overhead.
const MAX_WALKTHROUGH_DOC_BYTES = 1_500_000;

// Cap ListReviews responses safely below Connect's 4 MiB message limit even
// when callers pass limit=0 across all projects.
export const MAX_LIST_REVIEWS_BYTES = 3 * 1024 * 1024;
const DEFAULT_UNBOUNDED_REVIEWS_LIMIT = 1000;
const utf8Encoder = new TextEncoder();

/**
 * A finding still to resolve: undecided, or accepted and not yet fixed (or
 * deferred, won't fix...). The WHERE of the review_findings_unresolved
 * partial index, word for word (src/db/schema.ts), so INDEXED BY can name it.
 */
const UNRESOLVED_FINDING = `CASE WHEN json_valid(f.doc) THEN COALESCE(json_extract(f.doc, '$.decision'), 'FINDING_DECISION_OPEN') ELSE '' END IN ('FINDING_DECISION_OPEN', 'FINDING_DECISION_UNSPECIFIED', 'FINDING_DECISION_ACCEPTED')`;

/** Whether a finding still needs its implementer: undecided, or accepted and not yet resolved. */
export function isUnresolved(f: Finding): boolean {
	return (
		f.decision === FindingDecision.OPEN ||
		f.decision === FindingDecision.UNSPECIFIED ||
		f.decision === FindingDecision.ACCEPTED
	);
}

/** A done review its requester has yet to finish with, and the findings it has to resolve. */
export interface UnresolvedReview {
	review: Review;
	open: number[];
	accepted: number[];
}

function isUserStamp(by?: Stamp): boolean {
	if (!by) return true;
	if (by.actorKind === ActorKind.USER) return true;
	if (by.actorKind === ActorKind.AGENT) return false;
	return !by.session;
}

function reviewResponseOn(about: string, e: ReviewEvent): string {
	const who = isUserStamp(e.by) ? "the user" : e.by?.session || "an agent";
	const parts: string[] = [];
	if (e.quick !== QuickResponse.UNSPECIFIED) {
		const word =
			e.quick === QuickResponse.VERIFY
				? "verify"
				: e.quick === QuickResponse.FIX_IF_VERIFIED
					? "fix if verified"
					: e.quick === QuickResponse.FILE_ISSUE
						? "file issue"
						: "won't fix";
		parts.push(word);
	}
	const trimmed = e.text.trim();
	if (trimmed) parts.push(JSON.stringify(trimmed));
	return `${who} on ${about}: ${parts.join("; ")}`;
}

function responseTargetLabel(r: Review, f: Finding | null, e: ReviewEvent): string {
	if (f) return `finding ${f.id} (${f.title}) of review ${r.id}`;
	if (e.path) {
		let loc = e.path;
		if (e.startLine > 0) {
			loc += e.endLine > e.startLine ? `:${e.startLine}-${e.endLine}` : `:${e.startLine}`;
		}
		const ctxParts: string[] = [];
		if (e.lineSide === "deletions") ctxParts.push("old");
		if (e.walkthroughStep > 0) ctxParts.push(`step ${e.walkthroughStep}`);
		if (e.hunkId) ctxParts.push(e.hunkId);
		const ctx = ctxParts.length > 0 ? ` (${ctxParts.join(", ")})` : "";
		return `${loc}${ctx} of review ${r.id}`;
	}
	if (e.hunkId)
		return `walkthrough step ${e.walkthroughStep || "?"} (${e.hunkId}) of review ${r.id}`;
	if (e.walkthroughStep > 0) return `walkthrough step ${e.walkthroughStep} of review ${r.id}`;
	return `review ${r.id}`;
}

interface Submission {
	key: string;
	request: string;
}

/** Code reviews, their findings and their event log, telling the requesting session of changes. */
export class ReviewStore {
	private countsCache: { active: Map<string, number>; toDecide: Map<string, number> } | null = null;

	constructor(
		private readonly sql: SqlKernel,
		private readonly projects: ProjectStore,
		private readonly sessions: SessionStore,
		private readonly d7: D7Store,
	) {
		this.sql.onRollback(() => {
			this.countsCache = null;
		});
	}

	add(project: string, r: Review): Review {
		return this.sql.tx(() => {
			const pid = this.projects.idByName(project);
			const reqAt = r.requested?.at ?? 0n;
			r.id = this.sql.insert(
				"INSERT INTO reviews (project_id, state, requested_by, requested_at, updated_at, doc) VALUES (?, ?, ?, ?, ?, '')",
				pid,
				stateName(r.state),
				r.requested?.session ?? "",
				reqAt,
				reqAt,
			);
			r.project = project;
			r.updatedAt = reqAt;
			this.save(r, "requested", r.requested!);
			return r;
		});
	}

	private tellRequester(
		session: string,
		at: bigint,
		what: ReviewUpdate_What,
		reviewId: number,
		detail: string,
		response?: ReviewEvent,
		batch?: ReviewBatch,
	): void {
		this.sessions.tell(
			session,
			at,
			create(SessionEventSchema, {
				detail,
				event: {
					case: "review",
					value: create(ReviewUpdateSchema, {
						what,
						reviewId,
						...(response ? { response: clone(ReviewEventSchema, response) } : {}),
						...(batch ? { batch: clone(ReviewBatchSchema, batch) } : {}),
					}),
				},
			}),
		);
	}

	private resolveNotificationTargets(
		r: Review,
		authorSession: string,
	): { threadIds: string[]; sessions: string[] } {
		const threadIds = new Set<string>();
		const sessionCandidates = new Set<string>();
		const targets = new Set<string>();

		const requester = r.requested?.session ?? "";
		if (requester) {
			sessionCandidates.add(requester);
			if (requester !== authorSession) targets.add(requester);
		}
		if (r.requested?.t3codeThreadId) threadIds.add(r.requested.t3codeThreadId);
		if (r.implementer?.t3codeThreadId) threadIds.add(r.implementer.t3codeThreadId);
		if (r.implementer?.session) sessionCandidates.add(r.implementer.session);

		const wtRow = this.sql.first("SELECT doc FROM review_walkthroughs WHERE review_id = ?", r.id);
		if (wtRow) {
			try {
				const wt = unmarshal(ReviewWalkthroughSchema, str(wtRow.doc));
				if (wt.authored?.t3codeThreadId) threadIds.add(wt.authored.t3codeThreadId);
				if (wt.authored?.session) {
					sessionCandidates.add(wt.authored.session);
					if (wt.authored.session !== authorSession) {
						const authoredSess = this.sessions.tryGet(wt.authored.session);
						if (authoredSess && authoredSess.endedAt === undefined) {
							targets.add(wt.authored.session);
						}
					}
				}
			} catch {
				// ignore malformed walkthrough doc when resolving notification recipients
			}
		}

		// Fall back to looking up the session's bound T3 Code thread via SessionStore's
		// cache when the stamp itself did not record t3codeThreadId.
		for (const sid of sessionCandidates) {
			const sess = this.sessions.tryGet(sid);
			if (sess?.t3codeThreadId) {
				threadIds.add(sess.t3codeThreadId);
			}
		}

		for (const tid of threadIds) {
			for (const sid of this.sessions.liveIdsInThread(tid, 10)) {
				if (sid !== authorSession) targets.add(sid);
			}
		}

		return { threadIds: [...threadIds], sessions: [...targets] };
	}

	private persistBridgeBatch(
		r: Review,
		verdict: ReviewVerdict,
		body: string,
		by: Stamp | undefined,
		comments: ReviewEvent[],
		threadIds: string[],
		publicOrigin: string,
	): { batch: ReviewBatch; notice: ReviewBridgeNotice } {
		const at = by?.at ?? 0n;
		const cleanOrigin = publicOrigin.replace(/\/+$/, "");
		const cockpitUrl = cleanOrigin ? `${cleanOrigin}/reviews/${r.id}` : "";
		const batch = create(ReviewBatchSchema, {
			reviewId: r.id,
			verdict,
			body,
			by: by ? clone(StampSchema, by) : undefined,
			comments: comments.map((c) => clone(ReviewEventSchema, c)),
			t3codeThreadId: threadIds[0] ?? "",
			reviewTitle: r.title,
			project: r.project,
			cockpitUrl,
		});
		const notice = create(ReviewBridgeNoticeSchema, {
			batch,
			targetT3codeThreadIds: threadIds,
		});
		const batchId = this.sql.insert(
			"INSERT INTO review_batches (review_id, created_at, doc) VALUES (?, ?, '')",
			r.id,
			at,
		);
		batch.id = BigInt(batchId);
		notice.targetT3codeThreadIds = this.d7.route(batch, threadIds);
		this.sql.exec(
			"UPDATE review_batches SET doc = ? WHERE id = ?",
			marshal(ReviewBridgeNoticeSchema, notice),
			batchId,
		);
		return { batch, notice };
	}

	private normalizeLegacy(r: Review): void {
		if (r.reviewers.length === 0 && r.started) {
			const state =
				r.state === ReviewState.DONE || r.state === ReviewState.CLOSED
					? ReviewerState.DONE
					: r.state === ReviewState.FAILED
						? ReviewerState.FAILED
						: ReviewerState.IN_PROGRESS;
			r.reviewers.push(
				create(ReviewerSchema, {
					id: 1,
					model: r.model,
					session: r.started.session,
					t3codeThreadId: r.started.t3codeThreadId,
					state,
					started: r.started,
					ended: r.ended,
					summary: r.summary,
					report: r.report,
				}),
			);
		}
	}

	get(id: number, withDetail: boolean): Review {
		const row = this.sql.first(
			"SELECT r.id, p.name AS project, r.doc FROM reviews r JOIN projects p ON p.id = r.project_id WHERE r.id = ?",
			id,
		);
		if (!row) throw hotbedError(ErrorCode.NotFound, `no review ${id}`);
		const r = unmarshal(ReviewSchema, str(row.doc));
		r.id = num(row.id);
		r.project = str(row.project);
		this.normalizeLegacy(r);
		this.attachCountsAndDetails(r, withDetail);
		return r;
	}

	list(
		project: string,
		states: ReviewState[],
		limit: number,
		opts?: {
			maxBytes?: number;
			t3codeThreadId?: string;
			repo?: string;
			branch?: string;
			includeFindings?: boolean;
		},
	): Review[] {
		let projectId: number | undefined;
		if (project) {
			projectId = this.projects.tryIdByName(project);
			if (projectId === undefined) return [];
		}
		const stateNames = [...new Set(states.map(stateName))];
		const fetchLimit = limit > 0 ? limit : DEFAULT_UNBOUNDED_REVIEWS_LIMIT;
		const maxBytes = opts?.maxBytes && opts.maxBytes > 0 ? opts.maxBytes : MAX_LIST_REVIEWS_BYTES;
		const threadId = opts?.t3codeThreadId?.trim() ?? "";
		const repo = opts?.repo?.trim() ?? "";
		const branch = opts?.branch?.trim() ?? "";

		// Phase 1: select the newest candidate IDs strictly from covering
		// indexes so SQLite never scans historical review docs or builds a
		// temp B-tree sort.
		let pickedIds: number[];
		if (threadId) {
			const candidateIds = new Set<number>();
			for (const row of this.sql.exec(
				"SELECT review_id FROM review_threads WHERE t3code_thread_id = ?",
				threadId,
			)) {
				candidateIds.add(num(row.review_id));
			}
			const sessionIds = this.sessions.idsInThread(threadId, 50);
			for (const chunk of idChunks(sessionIds)) {
				for (const row of this.sql.exec(
					`SELECT r.id FROM reviews r INDEXED BY reviews_requester
					 WHERE r.requested_by IN (${chunk.ph})`,
					...chunk.ids,
				)) {
					candidateIds.add(num(row.id));
				}
			}
			if (candidateIds.size === 0) return [];
			const matched: Array<{ id: number; requestedAt: number }> = [];
			for (const chunk of idChunks([...candidateIds])) {
				const where = [`r.id IN (${chunk.ph})`];
				const params: (string | number | bigint | Uint8Array | null)[] = [...chunk.ids];
				if (projectId !== undefined) {
					where.push("r.project_id = ?");
					params.push(projectId);
				}
				if (stateNames.length > 0) {
					where.push(`r.state IN (${stateNames.map(() => "?").join(", ")})`);
					params.push(...stateNames);
				}
				if (repo) {
					where.push("r.repo = ?");
					params.push(repo);
				}
				if (branch) {
					where.push("r.branch = ?");
					params.push(branch);
				}
				for (const row of this.sql.exec(
					`SELECT r.id, r.requested_at FROM reviews r WHERE ${where.join(" AND ")}`,
					...params,
				)) {
					matched.push({ id: num(row.id), requestedAt: num(row.requested_at) });
				}
			}
			matched.sort((a, b) => b.requestedAt - a.requestedAt || b.id - a.id);
			pickedIds = matched.slice(0, fetchLimit).map((c) => c.id);
		} else if (repo || branch) {
			pickedIds = [];
			const where: string[] = [];
			const params: (string | number | bigint | Uint8Array | null)[] = [];
			if (repo) {
				where.push("r.repo = ?");
				params.push(repo);
			}
			if (branch) {
				where.push("r.branch = ?");
				params.push(branch);
			}
			if (projectId !== undefined) {
				where.push("r.project_id = ?");
				params.push(projectId);
			}
			if (stateNames.length > 0) {
				where.push(`r.state IN (${stateNames.map(() => "?").join(", ")})`);
				params.push(...stateNames);
			}
			params.push(fetchLimit);
			const indexedBy = repo ? " INDEXED BY reviews_repo_branch_requested_at" : "";
			for (const row of this.sql.exec(
				`SELECT r.id FROM reviews r${indexedBy}
				 WHERE ${where.join(" AND ")}
				 ORDER BY r.requested_at DESC, r.id DESC LIMIT ?`,
				...params,
			)) {
				pickedIds.push(num(row.id));
			}
		} else if (stateNames.length === 0) {
			pickedIds = [];
			const cur =
				projectId !== undefined
					? this.sql.exec(
							`SELECT r.id FROM reviews r INDEXED BY reviews_project_requested_at
							 WHERE r.project_id = ?
							 ORDER BY r.requested_at DESC, r.id DESC LIMIT ?`,
							projectId,
							fetchLimit,
						)
					: this.sql.exec(
							`SELECT r.id FROM reviews r INDEXED BY reviews_requested_at
							 ORDER BY r.requested_at DESC, r.id DESC LIMIT ?`,
							fetchLimit,
						);
			for (const row of cur) pickedIds.push(num(row.id));
		} else if (stateNames.length === 1) {
			pickedIds = [];
			const st = stateNames[0]!;
			const cur =
				projectId !== undefined
					? this.sql.exec(
							`SELECT r.id FROM reviews r INDEXED BY reviews_project_state_requested_at
							 WHERE r.project_id = ? AND r.state = ?
							 ORDER BY r.requested_at DESC, r.id DESC LIMIT ?`,
							projectId,
							st,
							fetchLimit,
						)
					: this.sql.exec(
							`SELECT r.id FROM reviews r INDEXED BY reviews_state_requested_at
							 WHERE r.state = ?
							 ORDER BY r.requested_at DESC, r.id DESC LIMIT ?`,
							st,
							fetchLimit,
						);
			for (const row of cur) pickedIds.push(num(row.id));
		} else {
			const candidates: Array<{ id: number; requestedAt: number }> = [];
			for (const st of stateNames) {
				const cur =
					projectId !== undefined
						? this.sql.exec(
								`SELECT r.id, r.requested_at FROM reviews r INDEXED BY reviews_project_state_requested_at
								 WHERE r.project_id = ? AND r.state = ?
								 ORDER BY r.requested_at DESC, r.id DESC LIMIT ?`,
								projectId,
								st,
								fetchLimit,
							)
						: this.sql.exec(
								`SELECT r.id, r.requested_at FROM reviews r INDEXED BY reviews_state_requested_at
								 WHERE r.state = ?
								 ORDER BY r.requested_at DESC, r.id DESC LIMIT ?`,
								st,
								fetchLimit,
							);
				for (const row of cur) {
					candidates.push({ id: num(row.id), requestedAt: num(row.requested_at) });
				}
			}
			candidates.sort((a, b) => b.requestedAt - a.requestedAt || b.id - a.id);
			pickedIds = candidates.slice(0, fetchLimit).map((c) => c.id);
		}

		if (pickedIds.length === 0) return [];

		// Phase 2: hydrate only the picked IDs, stripping report and instructions
		// (only GetReview returns full review reports/instructions), and stop
		// before exceeding Connect's 4 MiB message limit.
		const reviews: Review[] = [];
		let totalBytes = 0;
		let capped = false;
		for (const chunk of idChunks(pickedIds)) {
			if (capped) break;
			const hydrated = new Map<number, { project: string; doc: string }>();
			for (const row of this.sql.exec(
				`SELECT r.id, p.name AS project,
				        CASE WHEN json_valid(r.doc)
				             THEN json_remove(r.doc, '$.report', '$.instructions')
				             ELSE r.doc END AS doc
				 FROM reviews r JOIN projects p ON p.id = r.project_id
				 WHERE r.id IN (${chunk.ph})`,
				...chunk.ids,
			)) {
				hydrated.set(num(row.id), { project: str(row.project), doc: str(row.doc) });
			}
			for (const id of chunk.ids) {
				const h = hydrated.get(id);
				if (!h) continue;
				const r = unmarshal(ReviewSchema, h.doc);
				r.id = id;
				r.project = h.project;
				this.normalizeLegacy(r);
				r.report = "";
				r.instructions = "";
				let removedReportBytes = 0;
				for (const rv of r.reviewers) {
					if (rv.report) {
						removedReportBytes += utf8Encoder.encode(rv.report).byteLength;
						rv.report = "";
					}
				}
				const estBytes =
					Math.max(256, utf8Encoder.encode(h.doc).byteLength - removedReportBytes) + 256;
				if (reviews.length > 0 && totalBytes + estBytes > maxBytes) {
					capped = true;
					break;
				}
				totalBytes += estBytes;
				reviews.push(r);
			}
		}
		this.attachCountsBatch(reviews);
		if (opts?.includeFindings) {
			this.attachCompactFindingsBatch(reviews, Math.max(0, maxBytes - totalBytes));
		}
		return reviews;
	}

	/**
	 * 1-based review round for this requester session on the same (project, repo, base),
	 * excluding cancelled reviews. Returns 0 when the review has no base (--whole) or no
	 * requesting session.
	 */
	roundNumber(r: Review): number {
		const session = r.requested?.session ?? "";
		if (!session || !r.base) return 0;
		const row = this.sql
			.exec(
				`SELECT COUNT(*) AS cnt
				 FROM reviews r INDEXED BY reviews_requester
				 WHERE r.requested_by = ?
				   AND r.project_id = (SELECT id FROM projects WHERE name = ?)
				   AND r.state != ?
				   AND r.id <= ?
				   AND COALESCE(json_extract(r.doc, '$.repo'), '') = ?
				   AND COALESCE(json_extract(r.doc, '$.base'), '') = ?`,
				session,
				r.project,
				stateName(ReviewState.CANCELLED),
				r.id,
				r.repo,
				r.base,
			)
			.one();
		return num(row.cnt);
	}

	counts(): { active: Map<string, number>; toDecide: Map<string, number> } {
		if (!this.countsCache) {
			const active = new Map<string, number>();
			const toDecide = new Map<string, number>();
			for (const r of this.sql.exec(
				`SELECT p.name, COUNT(*) AS cnt
				 FROM projects p
				 CROSS JOIN reviews r INDEXED BY reviews_project ON r.project_id = p.id
				 WHERE r.state IN (?, ?)
				 GROUP BY p.name`,
				stateName(ReviewState.REQUESTED),
				stateName(ReviewState.IN_PROGRESS),
			)) {
				active.set(str(r.name), num(r.cnt));
			}
			// From the unresolved findings (their partial index, which INDEXED BY
			// names so a WHERE that drifts from it fails) to their reviews: not every
			// finished review's every finding, each time the snapshot asks (CROSS
			// JOIN keeps SQLite to that order).
			for (const r of this.sql.exec(
				`SELECT p.name, COUNT(DISTINCT r.id) AS cnt
				 FROM review_findings f INDEXED BY review_findings_unresolved
				 CROSS JOIN reviews r ON r.id = f.review_id
				 JOIN projects p ON p.id = r.project_id
				 WHERE ${UNRESOLVED_FINDING}
				   AND r.state = ?
				 GROUP BY p.name`,
				stateName(ReviewState.DONE),
			)) {
				toDecide.set(str(r.name), num(r.cnt));
			}
			this.countsCache = { active, toDecide };
		}
		return {
			active: new Map(this.countsCache.active),
			toDecide: new Map(this.countsCache.toDecide),
		};
	}

	/**
	 * The done reviews any of these sessions requested that still have findings
	 * to resolve, oldest first, at most limit: what session start and poll
	 * remind the requester of. Reads the sessions' done reviews (their index)
	 * and, of each, only its unresolved findings (theirs).
	 */
	unresolvedFor(sessionIds: readonly string[], limit: number): UnresolvedReview[] {
		const ids = [...new Set(sessionIds.filter(Boolean))];
		if (ids.length === 0 || limit <= 0) return [];
		const doneState = stateName(ReviewState.DONE);
		const byId = new Map<number, { project: string; doc: string }>();
		for (const chunk of idChunks(ids)) {
			for (const row of this.sql.exec(
				`SELECT r.id, p.name AS project, r.doc FROM reviews r INDEXED BY reviews_requester
				 JOIN projects p ON p.id = r.project_id
				 WHERE r.requested_by IN (${chunk.ph}) AND r.state = ?
				   AND EXISTS (SELECT 1 FROM review_findings f INDEXED BY review_findings_unresolved
				               WHERE f.review_id = r.id AND ${UNRESOLVED_FINDING})
				 ORDER BY r.id LIMIT ?`,
				...chunk.ids,
				doneState,
				limit,
			)) {
				byId.set(num(row.id), { project: str(row.project), doc: str(row.doc) });
			}
		}
		const picked = [...byId.entries()].sort((a, b) => a[0] - b[0]).slice(0, limit);
		return picked.map(([id, row]) => {
			const review = unmarshal(ReviewSchema, row.doc);
			review.id = id;
			review.project = row.project;
			const open: number[] = [];
			const accepted: number[] = [];
			for (const fr of this.sql.exec(
				`SELECT f.id, f.doc FROM review_findings f INDEXED BY review_findings_unresolved
				 WHERE f.review_id = ? AND ${UNRESOLVED_FINDING} ORDER BY f.id`,
				review.id,
			)) {
				const f = unmarshal(FindingSchema, str(fr.doc));
				(f.decision === FindingDecision.ACCEPTED ? accepted : open).push(num(fr.id));
			}
			return { review, open, accepted };
		});
	}

	change(
		id: number,
		what: string,
		by: Stamp,
		edit: (r: Review) => {
			reviewerId?: number;
			stamp?: Stamp;
			notify?: { what: ReviewUpdate_What; detail: string } | null;
		} | void,
	): Review {
		return this.sql.tx(() => {
			const r = this.get(id, false);
			const res = edit(r) ?? {};
			const stamp = res.stamp ?? by;
			const reviewerId = res.reviewerId ?? 0;
			r.updatedAt = stamp.at;
			this.save(r, what, stamp, reviewerId);
			if (res.notify !== undefined) {
				if (res.notify) {
					this.tellRequester(
						r.requested?.session ?? "",
						stamp.at,
						res.notify.what,
						r.id,
						res.notify.detail,
					);
				}
			} else if (what === "finished" || what === "failed") {
				const word = what === "finished" ? "is done" : "failed";
				let line = `review ${r.id} (${r.title}) ${word}`;
				if (r.summary) line += `: ${firstLine(r.summary)}`;
				const w = what === "finished" ? ReviewUpdate_What.FINISHED : ReviewUpdate_What.FAILED;
				this.tellRequester(r.requested?.session ?? "", stamp.at, w, r.id, line);
			}
			return r;
		});
	}

	addFindings(
		reviewId: number,
		by: Stamp,
		check: (r: Review) => { reviewerId: number; stamp: Stamp },
		findings: Finding[],
		report: string,
	): Finding[] {
		return this.sql.tx(() => {
			const r = this.get(reviewId, false);
			const { reviewerId, stamp } = check(r);
			const rv = r.reviewers.find((x) => x.id === reviewerId);
			const hadFindingsErr = Boolean(rv?.lastFindingsError);
			if (rv && hadFindingsErr) rv.lastFindingsError = "";
			if (report) {
				r.report = report;
				if (rv) rv.report = report;
				r.updatedAt = stamp.at;
				this.save(r, "reported", stamp, reviewerId);
			} else if (hadFindingsErr) {
				r.updatedAt = stamp.at;
				this.writeDoc(r);
			}
			if (findings.length === 0) {
				this.insertEvent(
					create(ReviewEventSchema, { reviewId, what: "found none", by: stamp, reviewerId }),
					"",
				);
			}
			for (const f of findings) {
				f.id = this.sql.insert(
					"INSERT INTO review_findings (review_id, doc) VALUES (?, '')",
					reviewId,
				);
				f.reviewId = reviewId;
				f.reviewerId = reviewerId;
				f.found = stamp;
				f.decision = FindingDecision.OPEN;
				this.saveFinding(f, "found", stamp, reviewerId);
			}
			this.sql.exec(
				"UPDATE reviews SET updated_at = MAX(updated_at, ?) WHERE id = ?",
				stamp.at,
				reviewId,
			);
			return findings;
		});
	}

	/**
	 * Records a rejected findings submission on the matching active reviewer so a
	 * chained `finish` cannot silently close the review clean over lost findings (#17604).
	 * Best-effort: returns without throwing if the review or active reviewer cannot be resolved.
	 */
	recordFindingsError(
		reviewId: number,
		resolve: (r: Review) => { reviewerId: number; stamp: Stamp },
		errorMessage: string,
	): void {
		try {
			this.sql.tx(() => {
				const r = this.get(reviewId, false);
				const { reviewerId, stamp } = resolve(r);
				const rv = r.reviewers.find((x) => x.id === reviewerId);
				if (!rv) return;
				rv.lastFindingsError = errorMessage;
				r.updatedAt = stamp.at;
				this.writeDoc(r);
			});
		} catch {
			// Never mask the original validation error when review/reviewer lookup fails.
		}
	}

	changeFindings(
		reviewId: number,
		findingIds: number[],
		what: string,
		by: Stamp,
		edit: (r: Review, f: Finding) => Stamp | void,
	): Finding[] {
		return this.sql.tx(() => {
			const r = this.get(reviewId, false);
			const out: Finding[] = [];
			let lastAt = by.at;
			for (const fid of findingIds) {
				const f = this.getFinding(reviewId, fid);
				const stamp = edit(r, f) ?? by;
				lastAt = stamp.at;
				this.saveFinding(f, what, stamp, 0);
				out.push(f);
			}
			this.sql.exec(
				"UPDATE reviews SET updated_at = MAX(updated_at, ?) WHERE id = ?",
				lastAt,
				reviewId,
			);
			return out;
		});
	}

	close(
		id: number,
		by: Stamp,
		edit: (
			r: Review,
			findings: Finding[],
			saveFinding: (f: Finding, what: string, stamp: Stamp, eventText?: string) => void,
		) => { stamp?: Stamp } | void,
	): Review {
		return this.sql.tx(() => {
			const r = this.get(id, true);
			const res =
				edit(r, r.findings, (f, what, stamp, eventText) => {
					this.saveFinding(f, what, stamp, 0, eventText);
				}) ?? {};
			const stamp = res.stamp ?? by;
			r.updatedAt = stamp.at;
			this.save(r, "closed", stamp);
			return r;
		});
	}

	private replay(submission?: Submission) {
		if (!submission) return;
		const prior = this.sql.first(
			"SELECT request,response FROM review_submissions WHERE key=?",
			submission.key,
		);
		if (!prior) return;
		if (prior.request !== submission.request)
			throw hotbedError(ErrorCode.Conflict, "Submission ID already used with different content");
		return str(prior.response);
	}
	private record(submission: Submission | undefined, response: string) {
		if (submission)
			this.sql.exec(
				"INSERT INTO review_submissions(key,request,response) VALUES (?,?,?)",
				submission.key,
				submission.request,
				response,
			);
	}

	addResponse(
		e: ReviewEvent,
		afterSeq: bigint,
		publicOrigin: string,
		check: (r: Review, f: Finding | null) => void,
		submission?: Submission,
	): { event: ReviewEvent; notifiedSessions: string[]; bridgeNotice?: ReviewBridgeNotice } {
		return this.sql.tx(() => {
			const prior = this.replay(submission);
			if (prior) return { event: unmarshal(ReviewEventSchema, prior), notifiedSessions: [] };
			const r = this.get(e.reviewId, false);
			const f = e.findingId !== 0 ? this.getFinding(r.id, e.findingId) : null;
			check(r, f);
			if (afterSeq > 0n) {
				const newer = this.sql.first(
					"SELECT seq FROM review_events WHERE review_id = ? AND seq > ? ORDER BY seq DESC LIMIT 1",
					r.id,
					afterSeq,
				);
				if (newer) {
					const latest = big(newer.seq);
					throw hotbedError(
						ErrorCode.Conflict,
						`review ${r.id} has newer events (latest is ${latest}, not ${afterSeq})`,
					).withSuggestion(`hotbed review responses ${r.id}`);
				}
			}
			const about = responseTargetLabel(r, f, e);
			e.what = "responded";
			e.seq = this.insertEvent(e, "");
			this.sql.exec(
				"UPDATE reviews SET updated_at = MAX(updated_at, ?) WHERE id = ?",
				e.by?.at ?? 0n,
				r.id,
			);

			const authorSession = e.by?.session ?? "";
			const { threadIds, sessions: notifiedSessions } = this.resolveNotificationTargets(
				r,
				authorSession,
			);

			let bridgeNotice: ReviewBridgeNotice | undefined;
			if (isUserStamp(e.by) && threadIds.length > 0) {
				const persisted = this.persistBridgeBatch(
					r,
					ReviewVerdict.COMMENT,
					"",
					e.by,
					[e],
					threadIds,
					publicOrigin,
				);
				bridgeNotice = persisted.notice;
			}

			const detail = reviewResponseOn(about, e);
			for (const sid of notifiedSessions) {
				this.tellRequester(sid, e.by?.at ?? 0n, ReviewUpdate_What.RESPONDED, r.id, detail, e);
			}
			if (submission) this.record(submission, marshal(ReviewEventSchema, e));
			return { event: e, notifiedSessions, bridgeNotice };
		});
	}

	submitReviewBatch(
		reviewId: number,
		verdict: ReviewVerdict,
		body: string,
		comments: ReviewEvent[],
		by: Stamp,
		publicOrigin: string,
		check: (r: Review, getFinding: (id: number) => Finding) => Stamp,
		submission?: Submission,
	): { batch: ReviewBatch; notice?: ReviewBridgeNotice; notifiedSessions: string[] } {
		return this.sql.tx(() => {
			const prior = this.replay(submission);
			if (prior) return { batch: unmarshal(ReviewBatchSchema, prior), notifiedSessions: [] };
			const r = this.get(reviewId, false);
			const stamp = check(r, (fid) => this.getFinding(r.id, fid));
			const at = stamp.at;

			const savedComments: ReviewEvent[] = [];
			for (const ce of comments) {
				ce.reviewId = r.id;
				ce.what = "responded";
				ce.by = stamp;
				ce.seq = this.insertEvent(ce, "");
				savedComments.push(ce);
			}

			const trimmedBody = body.trim();
			const verdictPrefix =
				verdict === ReviewVerdict.APPROVE
					? "[Approved]"
					: verdict === ReviewVerdict.REQUEST_CHANGES
						? "[Request changes]"
						: "";
			if (trimmedBody || verdictPrefix) {
				const summaryText = verdictPrefix
					? trimmedBody
						? `${verdictPrefix} ${trimmedBody}`
						: verdictPrefix
					: trimmedBody;
				const topEv = create(ReviewEventSchema, {
					reviewId: r.id,
					what: "responded",
					by: stamp,
					text: summaryText,
				});
				topEv.seq = this.insertEvent(topEv, "");
			}

			this.sql.exec("UPDATE reviews SET updated_at = MAX(updated_at, ?) WHERE id = ?", at, r.id);

			const authorSession = stamp.session ?? "";
			const { threadIds, sessions: notifiedSessions } = this.resolveNotificationTargets(
				r,
				authorSession,
			);
			const senderThread = isUserStamp(stamp) ? "" : (stamp.t3codeThreadId ?? "");
			const targetThreads = senderThread
				? threadIds.filter((tid) => tid !== senderThread)
				: threadIds;

			const { batch, notice } = this.persistBridgeBatch(
				r,
				verdict,
				trimmedBody,
				stamp,
				savedComments,
				targetThreads,
				publicOrigin,
			);

			const who = isUserStamp(stamp) ? "the user" : stamp.session || "an agent";
			const verdictWord =
				verdict === ReviewVerdict.APPROVE
					? "approved"
					: verdict === ReviewVerdict.REQUEST_CHANGES
						? "requested changes on"
						: "commented on";
			const parts: string[] = [];
			if (savedComments.length > 0) {
				parts.push(
					`${savedComments.length} inline comment${savedComments.length === 1 ? "" : "s"}`,
				);
			}
			if (trimmedBody) {
				parts.push(JSON.stringify(trimmedBody));
			}
			const suffix = parts.length > 0 ? `: ${parts.join("; ")}` : "";
			const detail = `${who} ${verdictWord} review ${r.id}${suffix}`;

			for (const sid of notifiedSessions) {
				this.tellRequester(sid, at, ReviewUpdate_What.RESPONDED, r.id, detail, undefined, batch);
			}
			if (submission) this.record(submission, marshal(ReviewBatchSchema, batch));
			return { batch, notice, notifiedSessions };
		});
	}

	recentBatchesForBridge(sinceMs: number, limit = 50): ReviewBridgeNotice[] {
		const out: ReviewBridgeNotice[] = [];
		for (const row of this.sql.exec(
			"SELECT id, doc FROM review_batches WHERE created_at >= ? ORDER BY created_at DESC, id DESC LIMIT ?",
			BigInt(Math.max(0, Math.floor(sinceMs))),
			limit,
		)) {
			try {
				const notice = unmarshal(ReviewBridgeNoticeSchema, str(row.doc));
				if (notice.batch && notice.targetT3codeThreadIds.length > 0) {
					if (notice.batch.id === 0n) notice.batch.id = big(row.id);
					out.push(notice);
				}
			} catch {
				// ignore malformed persisted bridge batch
			}
		}
		out.reverse();
		return out;
	}

	getWalkthrough(reviewId: number): ReviewWalkthrough {
		// Verify the review exists so missing review vs missing walkthrough have
		// distinct, actionable error messages.
		const rev = this.sql.first("SELECT id FROM reviews WHERE id = ?", reviewId);
		if (!rev) throw hotbedError(ErrorCode.NotFound, `no review ${reviewId}`);
		const row = this.sql.first("SELECT doc FROM review_walkthroughs WHERE review_id = ?", reviewId);
		if (!row) {
			throw hotbedError(
				ErrorCode.NotFound,
				`review ${reviewId} has no walkthrough yet`,
			).withSuggestion(
				`hotbed review walkthrough ${reviewId} --from-commits (or --from-diff / --plan-file FILE)`,
			);
		}
		const wt = unmarshal(ReviewWalkthroughSchema, str(row.doc));
		wt.reviewId = reviewId;
		return wt;
	}

	setWalkthrough(
		reviewId: number,
		walkthrough: ReviewWalkthrough,
		by: Stamp,
		check: (r: Review) => Stamp | void,
	): ReviewWalkthrough {
		return this.sql.tx(() => {
			const r = this.get(reviewId, false);
			const stamp = check(r) ?? by;
			const stored = clone(ReviewWalkthroughSchema, walkthrough);
			stored.reviewId = reviewId;
			stored.authored = stamp;
			stored.cockpitUrl = "";
			const doc = marshal(ReviewWalkthroughSchema, stored);
			if (new TextEncoder().encode(doc).byteLength > MAX_WALKTHROUGH_DOC_BYTES) {
				throw hotbedError(
					ErrorCode.InvalidArgs,
					`walkthrough for review ${reviewId} exceeds the ${(MAX_WALKTHROUGH_DOC_BYTES / 1_000_000).toFixed(1)} MB storage limit`,
				).withSuggestion("exclude or summarize large generated files, or narrow the diff range");
			}
			this.sql.exec(
				`INSERT INTO review_walkthroughs (review_id, updated_at, doc) VALUES (?, ?, ?)
				 ON CONFLICT(review_id) DO UPDATE SET updated_at = excluded.updated_at, doc = excluded.doc`,
				reviewId,
				stamp.at,
				doc,
			);
			r.walkthroughUpdatedAt = stamp.at;
			r.walkthroughSteps = stored.steps.length;
			r.updatedAt = stamp.at;
			const eventStamp = clone(StampSchema, stamp);
			const st = stored.stats;
			eventStamp.reason = st
				? `${stored.steps.length} steps (${st.essentialChangedLines}/${st.totalChangedLines} essential lines)`
				: `${stored.steps.length} steps`;
			this.save(r, "walkthrough", eventStamp);
			return stored;
		});
	}

	eventsAfter(reviewId: number, afterSeq: bigint): ReviewEvent[] {
		const out: ReviewEvent[] = [];
		for (const row of this.sql.exec(
			"SELECT seq, finding_id, what, at, session, host, quick, text, by_doc, reviewer_id, walkthrough_step, hunk_id, path, line_side, start_line, end_line FROM review_events WHERE review_id = ? AND seq > ? ORDER BY seq",
			reviewId,
			afterSeq,
		)) {
			const byDoc = str(row.by_doc);
			let by: Stamp;
			if (byDoc) {
				by = unmarshal(StampSchema, byDoc);
			} else {
				const session = str(row.session);
				by = create(StampSchema, {
					at: big(row.at),
					session,
					host: str(row.host),
					actorKind: session ? ActorKind.AGENT : ActorKind.USER,
				});
			}
			out.push(
				create(ReviewEventSchema, {
					seq: big(row.seq),
					reviewId,
					findingId: num(row.finding_id),
					what: str(row.what),
					by,
					quick: enumFromName(QuickResponseSchema, str(row.quick)),
					text: str(row.text),
					reviewerId: num(row.reviewer_id),
					walkthroughStep: num(row.walkthrough_step),
					hunkId: str(row.hunk_id),
					path: str(row.path),
					lineSide: str(row.line_side),
					startLine: num(row.start_line),
					endLine: num(row.end_line),
				}),
			);
		}
		return out;
	}

	private getFinding(reviewId: number, fid: number): Finding {
		const row = this.sql.first(
			"SELECT id, doc FROM review_findings WHERE review_id = ? AND id = ?",
			reviewId,
			fid,
		);
		if (!row) {
			const existingIds: number[] = [];
			for (const fr of this.sql.exec(
				"SELECT id FROM review_findings WHERE review_id = ? ORDER BY id LIMIT 20",
				reviewId,
			)) {
				existingIds.push(num(fr.id));
			}
			const suggestion =
				existingIds.length > 0
					? `finding IDs on review ${reviewId}: ${existingIds.join(", ")} (or run \`hotbed review show ${reviewId}\`)`
					: `review ${reviewId} has no findings yet (\`hotbed review show ${reviewId}\`)`;
			throw hotbedError(
				ErrorCode.NotFound,
				`review ${reviewId} has no finding ${fid}`,
			).withSuggestion(suggestion);
		}
		const f = unmarshal(FindingSchema, str(row.doc));
		f.id = num(row.id);
		f.reviewId = reviewId;
		return f;
	}

	/**
	 * Attaches finding and response counts to a list of reviews in two chunked
	 * SQLite aggregate queries instead of streaming every Finding row across FFI.
	 */
	private attachCountsBatch(reviews: Review[]): void {
		if (reviews.length === 0) return;
		const byId = new Map<number, Review>();
		const reviewerCounts = new Map<number, Map<number, number>>();
		for (const r of reviews) {
			r.important = 0;
			r.preExisting = 0;
			r.nits = 0;
			r.open = 0;
			r.accepted = 0;
			r.responses = 0;
			for (const rv of r.reviewers) rv.findingsCount = 0;
			byId.set(r.id, r);
		}
		for (const chunk of idChunks([...byId.keys()])) {
			for (const fr of this.sql.exec(
				`SELECT review_id,
				        COALESCE(json_extract(doc, '$.reviewerId'), json_extract(doc, '$.reviewer_id'), 0) AS reviewer_id,
				        COUNT(*) AS total,
				        SUM(CASE WHEN json_extract(doc, '$.severity') IN ('FINDING_SEVERITY_IMPORTANT', 1) THEN 1 ELSE 0 END) AS important,
				        SUM(CASE WHEN json_extract(doc, '$.severity') IN ('FINDING_SEVERITY_PRE_EXISTING', 2) THEN 1 ELSE 0 END) AS pre_existing,
				        SUM(CASE WHEN json_extract(doc, '$.severity') IN ('FINDING_SEVERITY_NIT', 3) THEN 1 ELSE 0 END) AS nits,
				        SUM(CASE WHEN COALESCE(json_extract(doc, '$.decision'), '') IN ('', 'FINDING_DECISION_OPEN', 'FINDING_DECISION_UNSPECIFIED', 0, 1) THEN 1 ELSE 0 END) AS open_cnt,
				        SUM(CASE WHEN json_extract(doc, '$.decision') IN ('FINDING_DECISION_ACCEPTED', 2) THEN 1 ELSE 0 END) AS accepted_cnt
				 FROM review_findings
				 WHERE review_id IN (${chunk.ph})
				 GROUP BY review_id, reviewer_id`,
				...chunk.ids,
			)) {
				const r = byId.get(num(fr.review_id));
				if (!r) continue;
				r.important += num(fr.important);
				r.preExisting += num(fr.pre_existing);
				r.nits += num(fr.nits);
				r.open += num(fr.open_cnt);
				r.accepted += num(fr.accepted_cnt);
				const rvid = num(fr.reviewer_id) || (r.reviewers.length === 1 ? r.reviewers[0].id : 0);
				if (rvid > 0) {
					let m = reviewerCounts.get(r.id);
					if (!m) {
						m = new Map<number, number>();
						reviewerCounts.set(r.id, m);
					}
					m.set(rvid, (m.get(rvid) ?? 0) + num(fr.total));
				}
			}
			for (const er of this.sql.exec(
				`SELECT review_id, COUNT(*) AS cnt
				 FROM review_events INDEXED BY review_events_responded
				 WHERE review_id IN (${chunk.ph}) AND what = 'responded'
				 GROUP BY review_id`,
				...chunk.ids,
			)) {
				const r = byId.get(num(er.review_id));
				if (r) r.responses = num(er.cnt);
			}
		}
		for (const [id, m] of reviewerCounts) {
			const r = byId.get(id);
			if (!r) continue;
			for (const rv of r.reviewers) {
				rv.findingsCount = m.get(rv.id) ?? 0;
			}
		}
	}

	private attachCountsAndDetails(r: Review, withDetail: boolean): void {
		const findings: Finding[] = [];
		let important = 0;
		let preExisting = 0;
		let nits = 0;
		let open = 0;
		let accepted = 0;
		const byReviewer = new Map<number, number>();
		for (const fr of this.sql.exec(
			"SELECT id, doc FROM review_findings WHERE review_id = ? ORDER BY id",
			r.id,
		)) {
			const f = unmarshal(FindingSchema, str(fr.doc));
			f.id = num(fr.id);
			f.reviewId = r.id;
			if (f.severity === FindingSeverity.IMPORTANT) important++;
			else if (f.severity === FindingSeverity.PRE_EXISTING) preExisting++;
			else if (f.severity === FindingSeverity.NIT) nits++;
			if (f.decision === FindingDecision.OPEN || f.decision === FindingDecision.UNSPECIFIED) open++;
			else if (f.decision === FindingDecision.ACCEPTED) accepted++;
			const rvid = f.reviewerId || (r.reviewers.length === 1 ? r.reviewers[0].id : 0);
			if (rvid > 0) {
				byReviewer.set(rvid, (byReviewer.get(rvid) ?? 0) + 1);
			}
			findings.push(f);
		}
		for (const rv of r.reviewers) {
			rv.findingsCount = byReviewer.get(rv.id) ?? 0;
		}
		const events = this.eventsAfter(r.id, 0n);
		let responses = 0;
		const byFinding = new Map<number, ReviewEvent[]>();
		for (const ev of events) {
			if (ev.what === "responded") {
				responses++;
				if (ev.findingId !== 0) {
					let arr = byFinding.get(ev.findingId);
					if (!arr) {
						arr = [];
						byFinding.set(ev.findingId, arr);
					}
					arr.push(ev);
				}
			}
		}
		r.important = important;
		r.preExisting = preExisting;
		r.nits = nits;
		r.open = open;
		r.accepted = accepted;
		r.responses = responses;
		if (withDetail) {
			for (const f of findings) {
				const fResps = byFinding.get(f.id) ?? [];
				f.responses = fResps.length;
				for (const ev of fResps) {
					if (ev.quick !== QuickResponse.UNSPECIFIED) {
						f.quick = ev.quick;
						f.quickBy = ev.by;
					}
				}
			}
			r.findings = findings;
			r.events = events;
		}
	}

	private attachCompactFindingsBatch(reviews: Review[], maxBytes: number): void {
		if (reviews.length === 0 || maxBytes <= 0) return;
		const byId = new Map<number, Review>();
		for (const r of reviews) {
			r.findings = [];
			byId.set(r.id, r);
		}
		let usedBytes = 0;
		let capped = false;
		for (const chunk of idChunks([...byId.keys()])) {
			if (capped) break;
			for (const fr of this.sql.exec(
				`SELECT id, review_id, doc FROM review_findings
				 WHERE review_id IN (${chunk.ph})
				 ORDER BY review_id, id`,
				...chunk.ids,
			)) {
				const r = byId.get(num(fr.review_id));
				if (!r) continue;
				const f = unmarshal(FindingSchema, str(fr.doc));
				f.id = num(fr.id);
				f.reviewId = r.id;
				f.failureScenario = "";
				for (const loc of f.locations) loc.excerpt = "";
				if (f.fix) {
					for (const loc of f.fix.locations) loc.excerpt = "";
				}
				const estBytes =
					128 +
					utf8Encoder.encode(f.title).byteLength +
					utf8Encoder.encode(f.summary).byteLength +
					utf8Encoder.encode(f.decided?.reason ?? "").byteLength +
					f.locations.length * 64;
				if (usedBytes + estBytes > maxBytes) {
					capped = true;
					break;
				}
				usedBytes += estBytes;
				r.findings.push(f);
			}
		}
	}

	private writeDoc(r: Review): string {
		const stored = clone(ReviewSchema, r);
		stored.project = "";
		stored.findings = [];
		stored.events = [];
		stored.important = 0;
		stored.preExisting = 0;
		stored.nits = 0;
		stored.open = 0;
		stored.accepted = 0;
		stored.responses = 0;
		stored.reminder = undefined;
		for (const rv of stored.reviewers) rv.findingsCount = 0;
		const doc = marshal(ReviewSchema, stored);
		this.sql.exec(
			"UPDATE reviews SET state = ?, updated_at = ?, repo = ?, branch = ?, doc = ? WHERE id = ?",
			stateName(r.state),
			r.updatedAt,
			r.repo,
			r.branch,
			doc,
			r.id,
		);
		const threadIds = new Set<string>();
		if (r.requested?.t3codeThreadId) threadIds.add(r.requested.t3codeThreadId);
		if (r.implementer?.t3codeThreadId) threadIds.add(r.implementer.t3codeThreadId);
		if (r.started?.t3codeThreadId) threadIds.add(r.started.t3codeThreadId);
		for (const rv of r.reviewers) {
			if (rv.t3codeThreadId) threadIds.add(rv.t3codeThreadId);
		}
		this.sql.exec("DELETE FROM review_threads WHERE review_id = ?", r.id);
		for (const tid of threadIds) {
			this.sql.exec(
				"INSERT OR IGNORE INTO review_threads (t3code_thread_id, review_id) VALUES (?, ?)",
				tid,
				r.id,
			);
		}
		this.countsCache = null;
		return doc;
	}

	private save(r: Review, what: string, by: Stamp, reviewerId = 0): void {
		const doc = this.writeDoc(r);
		this.insertEvent(
			create(ReviewEventSchema, { reviewId: r.id, what, by, text: by.reason, reviewerId }),
			doc,
		);
	}

	private saveFinding(
		f: Finding,
		what: string,
		by: Stamp,
		reviewerId = 0,
		eventText?: string,
	): void {
		const stored = clone(FindingSchema, f);
		stored.responses = 0;
		stored.quickBy = undefined;
		const doc = marshal(FindingSchema, stored);
		this.sql.exec("UPDATE review_findings SET doc = ? WHERE id = ?", doc, f.id);
		this.countsCache = null;
		this.insertEvent(
			create(ReviewEventSchema, {
				reviewId: f.reviewId,
				findingId: f.id,
				what,
				by,
				text: eventText ?? by.reason,
				reviewerId,
			}),
			doc,
		);
	}

	private insertEvent(e: ReviewEvent, doc: string): bigint {
		const byDoc = e.by ? marshal(StampSchema, e.by) : "";
		const seq = this.sql.insert(
			"INSERT INTO review_events (review_id, finding_id, what, at, session, host, quick, text, doc, by_doc, reviewer_id, walkthrough_step, hunk_id, path, line_side, start_line, end_line) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)",
			e.reviewId,
			e.findingId,
			e.what,
			e.by?.at ?? 0n,
			e.by?.session ?? "",
			e.by?.host ?? "",
			enumName(QuickResponseSchema, e.quick),
			e.text,
			doc,
			byDoc,
			e.reviewerId,
			e.walkthroughStep,
			e.hunkId,
			e.path,
			e.lineSide,
			e.startLine,
			e.endLine,
		);
		return BigInt(seq);
	}
}
