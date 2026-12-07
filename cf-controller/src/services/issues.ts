import type { ServiceImpl } from "@connectrpc/connect";
import { create } from "@bufbuild/protobuf";
import { BoardTaskResultSchema, IssueService } from "../gen/hotbed/v1/hotbed_pb.ts";
import { getCaller } from "../connect-adapter.ts";
import type { ControllerContext } from "../context.ts";
import { ErrorCode, hotbedError } from "../errors.ts";
import { notifyMentionedPersistentAgents } from "./agents.ts";
import { resolveBoardIdentity, type BoardServiceBundle } from "./board.ts";

/** The project whose board holds the problems reported with hotbed itself. */
export const ISSUE_PROJECT = "hotbed";

const MAX_TITLE = 200;

/** A reported issue's board text: its title as the heading, then its body. */
export function issueText(title: string, body: string): string {
	return body ? `# ${title}\n\n${body}` : `# ${title}`;
}

export function createIssueService(
	ctrl: ControllerContext,
	board: Pick<BoardServiceBundle, "store" | "wakeProjects">,
): ServiceImpl<typeof IssueService> {
	return {
		reportIssue(req, ctx) {
			const title = req.title.trim();
			if (!title)
				throw hotbedError(ErrorCode.InvalidArgs, "an issue needs a title: one line, what is wrong");
			if (title.length > MAX_TITLE || title.includes("\n")) {
				throw hotbedError(
					ErrorCode.InvalidArgs,
					`a title is one line of at most ${MAX_TITLE} characters`,
				).withSuggestion("put the rest in the body: -m DETAILS");
			}
			if (!ctrl.store.projects.has(ISSUE_PROJECT)) {
				throw hotbedError(
					ErrorCode.NotFound,
					`issues go to the board of project ${ISSUE_PROJECT}, which this controller does not have`,
				).withSuggestion(
					`add it: hotbed project add ${ISSUE_PROJECT} https://github.com/semistrict/hotbed`,
				);
			}
			const caller = getCaller(ctx.values);
			const { identity, sessionProject } = resolveBoardIdentity(ctrl, caller, {
				sessionId: req.sessionId,
			});
			const text = issueText(title, req.body.trim());
			const res = board.store.createTask({
				project: ISSUE_PROJECT,
				re: 0,
				text,
				labels: { type: req.type.trim() || "bug" },
				attachmentIds: [],
				idempotencyKey: "",
				needs: [],
				forActor: "",
				claim: false,
				leaseSeconds: 0,
				identity,
				nowMs: ctrl.now(),
			});
			board.wakeProjects([res.project]);
			if (!res.replayed && res.task) {
				notifyMentionedPersistentAgents(ctrl, {
					text,
					project: res.project,
					itemId: res.task.id,
					threadId: res.task.re > 0n ? res.task.re : res.task.id,
					kind: "issue",
					senderSession: req.sessionId,
					senderT3codeThreadId: identity.author.t3codeThreadId,
					senderLogin: caller.login || caller.hostname || "",
					senderProject: sessionProject,
				});
			}
			return create(BoardTaskResultSchema, {
				task: res.task,
				mentions: res.mentions,
				outcome: res.outcome,
			});
		},
	};
}
