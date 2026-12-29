import type { ServiceImpl } from "@connectrpc/connect";
import type { IssueService } from "../gen/hotbed/v1/hotbed_pb.ts";
import type { ControllerContext } from "../context.ts";
import { ErrorCode, hotbedError } from "../errors.ts";
import type { BoardServiceBundle } from "./board.ts";

/** The project whose board historically held problems reported with hotbed itself. */
export const ISSUE_PROJECT = "hotbed";

/** The Dockyard 7 workstream replacing new issues on the hotbed board. */
export const HOTBED_FIXER_WORKSTREAM_ID = "ws_AT5apX6ZJq0C2Su1";

export function hotbedBoardClosedError() {
	return hotbedError(
		ErrorCode.PlatformNotSupported,
		"the hotbed board is closed to new issues; add tasks to the Hotbed Fixer workstream instead",
	).withSuggestion(
		`add a task to the Hotbed Fixer workstream (${HOTBED_FIXER_WORKSTREAM_ID}) in Dockyard 7 (d7_add_workstream_item or d7_suggest_task); existing hotbed board threads remain open for reading, replies, and settlement`,
	);
}

/** Rejects creating new top-level threads, tasks, or schedules on the closed hotbed board. */
export function assertBoardOpenForNewIssues(project: string, re = 0): void {
	if (re === 0 && project === ISSUE_PROJECT) {
		throw hotbedBoardClosedError();
	}
}

/** A reported issue's board text: its title as the heading, then its body. */
export function issueText(title: string, body: string): string {
	return body ? `# ${title}\n\n${body}` : `# ${title}`;
}

export function createIssueService(
	_ctrl: ControllerContext,
	_board: Pick<BoardServiceBundle, "store" | "wakeProjects">,
): ServiceImpl<typeof IssueService> {
	return {
		reportIssue() {
			throw hotbedBoardClosedError();
		},
	};
}
