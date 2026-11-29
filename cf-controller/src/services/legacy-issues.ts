// One-time move of IssueService's former issues table onto the board of
// ISSUE_PROJECT, which ControllerDO runs at startup. It deletes each row it
// moves, so it is a no-op once done. The next migration drops the table and
// this file with it.
import { create, fromJson, type JsonValue } from "@bufbuild/protobuf";
import {
	BoardReactionSchema,
	BoardTaskState,
	ImportBoardRequestSchema,
	ImportedBoardMessageSchema,
	ImportedBoardTaskSchema,
	StampSchema,
	type ImportedBoardMessage,
	type Stamp,
} from "../gen/hotbed/v1/hotbed_pb.ts";
import { fitBoardText, TASK_NOTE_MAX, type BoardStore } from "../board/store.ts";
import { str } from "../sql-values.ts";
import type { ControllerStore } from "../store/index.ts";
import { boardIdentity } from "./board.ts";
import { ISSUE_PROJECT, issueText } from "./issues.ts";

/** A former Issue as its protobuf JSON held it. */
interface LegacyIssue {
	id: number;
	title?: string;
	body?: string;
	state?: string;
	reported?: JsonValue;
	upvotes?: { by?: JsonValue; comment?: string }[];
	comments?: { by?: JsonValue; text?: string }[];
	archived?: JsonValue;
	project?: string;
}

const stamp = (v: JsonValue | undefined): Stamp =>
	fromJson(StampSchema, v ?? {}, { ignoreUnknownFields: true });

/**
 * Moves every row of the issues table to a task on ISSUE_PROJECT's board,
 * written as its reporter and dated as reported: its upvotes become 👍
 * reactions, their comments and its own comments replies in the order they
 * were made, and an archived one is completed
 * with the reason it was archived. Returns how many it moved; none when the
 * table is empty or the project does not exist, in which case it leaves the
 * rows for the next startup.
 */
export function moveIssuesToBoard(
	store: ControllerStore,
	board: BoardStore,
	nowMs: number,
): number {
	const sql = store.kernel;
	const tables = sql.exec("SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = 'issues'");
	if (tables.toArray().length === 0) return 0;
	const rows = sql.exec("SELECT id, doc FROM issues ORDER BY id").toArray();
	if (rows.length === 0) return 0;
	if (!store.projects.has(ISSUE_PROJECT)) {
		console.warn(
			`moveIssuesToBoard: ${rows.length} issues wait for project ${ISSUE_PROJECT} to move to its board`,
		);
		return 0;
	}
	const issues = rows.map((r) => ({
		...(JSON.parse(str(r.doc)) as LegacyIssue),
		id: Number(r.id),
	}));

	// An agent's stamp names its session, not the person it ran for: that is
	// the person its session was on the board as (actor user:LOGIN+SESSION),
	// else no one in particular (boardIdentity's "owner").
	const sessionLogin = (session: string): string => {
		const suffix = `+${session}`;
		const row = sql
			.exec(
				"SELECT id FROM board_actors WHERE session_id = ? AND id LIKE 'user:%' LIMIT 1",
				session,
			)
			.toArray()[0];
		const id = row ? str(row.id) : "";
		return id.endsWith(suffix) ? id.slice("user:".length, -suffix.length) : "";
	};
	const identityOf = (st: Stamp) =>
		boardIdentity({
			login: st.user || (st.session && sessionLogin(st.session)) || "",
			isAdmin: false,
			session: st.session
				? { id: st.session, model: st.model, t3codeThreadId: st.t3codeThreadId }
				: undefined,
		});

	const messages: ImportedBoardMessage[] = [];
	for (const issue of issues) {
		const rootId = `hotbed-issue:${issue.id}`;
		const reported = stamp(issue.reported);
		const reporter = identityOf(reported);
		const upvotes = (issue.upvotes ?? []).map((u) => ({
			by: stamp(u.by),
			comment: (u.comment ?? "").trim(),
		}));
		const voters = [...new Set(upvotes.map((u) => identityOf(u.by).actor.id))];
		const from = issue.project ? ` from project ${issue.project}` : "";
		const archived = issue.state === "ISSUE_STATE_ARCHIVED";
		messages.push(
			create(ImportedBoardMessageSchema, {
				externalId: rootId,
				project: ISSUE_PROJECT,
				text: fitBoardText(
					`${issueText((issue.title ?? "").trim(), (issue.body ?? "").trim())}\n\n---\nReported as hotbed issue #${issue.id}${from}.`,
				),
				labels: { type: "bug", issue: String(issue.id) },
				reactions:
					voters.length > 0
						? [create(BoardReactionSchema, { emoji: "thumbs_up", actors: voters })]
						: [],
				by: reporter.author,
				author: reporter.actor,
				createdAt: reported.at || BigInt(nowMs),
				task: create(ImportedBoardTaskSchema, {
					state: archived ? BoardTaskState.COMPLETED : BoardTaskState.READY,
					result: archived
						? (stamp(issue.archived).reason.trim() || "archived").slice(0, TASK_NOTE_MAX)
						: "",
				}),
			}),
		);
		const replies = [
			...upvotes.map((u, n) => ({
				key: `upvote:${n}`,
				by: u.by,
				text: u.comment && `+1: ${u.comment}`,
			})),
			...(issue.comments ?? []).map((c, n) => ({
				key: `comment:${n}`,
				by: stamp(c.by),
				text: (c.text ?? "").trim(),
			})),
		]
			.filter((r) => r.text)
			.sort((a, b) => Number(a.by.at - b.by.at));
		for (const r of replies) {
			const writer = identityOf(r.by);
			messages.push(
				create(ImportedBoardMessageSchema, {
					externalId: `${rootId}:${r.key}`,
					project: ISSUE_PROJECT,
					reExternalId: rootId,
					text: fitBoardText(r.text),
					by: writer.author,
					author: writer.actor,
					createdAt: r.by.at || BigInt(nowMs),
				}),
			);
		}
	}
	board.importBoard(create(ImportBoardRequestSchema, { messages }), nowMs, "hotbed-issues");
	sql.exec(
		`DELETE FROM issues WHERE id IN (${issues.map(() => "?").join(", ")})`,
		...issues.map((i) => i.id),
	);
	return issues.length;
}
