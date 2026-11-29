import { env, runInDurableObject } from "cloudflare:test";
import { describe, expect, it } from "vite-plus/test";
import { create } from "@bufbuild/protobuf";
import { BoardTaskState, StampSchema } from "../src/gen/hotbed/v1/hotbed_pb.ts";
import { boardIdentity, type BoardServiceBundle } from "../src/services/board.ts";
import type { ControllerEnv } from "../src/controller-do.ts";
import { moveIssuesToBoard } from "../src/services/legacy-issues.ts";
import { num } from "../src/sql-values.ts";
import type { ControllerStore } from "../src/store/index.ts";

const inController = <T>(
	name: string,
	fn: (store: ControllerStore, board: BoardServiceBundle) => T,
) =>
	runInDurableObject((env as unknown as ControllerEnv).CONTROLLER.getByName(name), (instance) => {
		const { store, boardSvc } = instance as unknown as {
			store: ControllerStore;
			boardSvc: BoardServiceBundle;
		};
		return fn(store, boardSvc);
	});

/** A former issue row, as IssueService stored it. */
function legacy(store: ControllerStore, issue: Record<string, unknown>): number {
	return store.kernel.insert(
		"INSERT INTO issues (state, votes, updated_at, doc) VALUES (?, 1, 1, ?)",
		issue.state === "ISSUE_STATE_ARCHIVED" ? "archived" : "open",
		JSON.stringify(issue),
	);
}

const addHotbed = (store: ControllerStore) =>
	store.projects.add("hotbed", [], create(StampSchema, { at: 1n, host: "test" }));

describe("moving the former issues table onto the hotbed board", () => {
	it("makes each issue a task written by its reporter, its upvotes 👍s and replies, and empties the table", async () => {
		const out = await inController("legacy-issues", (store, board) => {
			addHotbed(store);
			// honest-crow was on the board as a person whose login holds a +.
			board.store.upsertActor(
				boardIdentity({
					login: "ramon+hb@echophase.com",
					isAdmin: false,
					session: { id: "honest-crow", model: "", t3codeThreadId: "" },
				}).actor,
				1,
			);
			const open = legacy(store, {
				title: "Workspace VM boots with 1 vCPU",
				body: "nproc printed 1",
				state: "ISSUE_STATE_OPEN",
				project: "cladefs",
				reported: { at: "1000", session: "honest-crow", model: "claude-opus-5-5" },
				upvotes: [
					{
						by: { at: "2000", host: "mbp", user: "ramon@echophase.com" },
						comment: "again on pt-soak",
					},
					{ by: { at: "3000", session: "sly-fox" } },
				],
				comments: [
					{ by: { at: "1500", session: "sly-fox" }, text: "found: vCPUs offlined at boot" },
					{ by: { at: "3500", session: "honest-crow" }, text: "fixed in 0f2bd998" },
				],
			});
			const archived = legacy(store, {
				title: "pause --diagnose fails with EOF",
				state: "ISSUE_STATE_ARCHIVED",
				reported: { at: "4000", host: "mbp", user: "ramon@echophase.com" },
				archived: { at: "5000", user: "ramon@echophase.com", reason: "fixed in 5a9531ef" },
			});
			const moved = moveIssuesToBoard(store, board.store, 9000);
			const again = moveIssuesToBoard(store, board.store, 9000);
			// Had the controller stopped between moving a row and deleting it,
			// the next start skips what it moved, and deletes it.
			store.kernel.exec(
				"INSERT INTO issues (id, state, votes, updated_at, doc) VALUES (?, 'open', 1, 1, ?)",
				archived,
				JSON.stringify({ title: "pause --diagnose fails with EOF", state: "ISSUE_STATE_OPEN" }),
			);
			const recovered = moveIssuesToBoard(store, board.store, 9000);
			const left = num(store.kernel.first("SELECT COUNT(*) AS n FROM issues")?.n);
			const tasks = board.store.listTasks(
				{
					projectId: store.projects.idByName("hotbed"),
					states: [],
					includeAll: true,
					labels: [],
					by: "",
					owner: "",
					forActor: "",
					needs: 0,
					after: 0,
					limit: 100,
					latest: false,
				},
				9000,
			).tasks;
			const byIssue = (id: number) => tasks.find((t) => t.message?.labels.issue === String(id))!;
			const thread = board.store.getThread({
				id: Number(byIssue(open).message!.id),
				afterId: 0,
				labels: [],
				limit: 100,
			});
			return {
				moved,
				again,
				recovered,
				left,
				tasks: tasks.length,
				open: byIssue(open),
				archived: byIssue(archived),
				thread,
			};
		});
		expect([out.moved, out.again, out.recovered, out.left, out.tasks]).toEqual([2, 0, 1, 0, 2]);

		const open = out.open.message!;
		expect(open.text).toBe(
			"# Workspace VM boots with 1 vCPU\n\nnproc printed 1\n\n---\nReported as hotbed issue #1 from project cladefs.",
		);
		expect(open.labels).toEqual({ type: "bug", issue: "1", "board.task": "ready" });
		expect(open.task?.state).toBe(BoardTaskState.READY);
		expect(open.createdAt).toBe(1000n);
		// Its reporter was an agent with no person on its stamp: the person is
		// the one its session was on the board as; for a session never on the
		// board (sly-fox), no one in particular.
		expect(open.by?.actor).toBe("user:ramon+hb@echophase.com+honest-crow");
		expect(open.by?.model).toBe("claude-opus-5-5");
		expect(open.reactions.map((r) => [r.emoji, r.actors])).toEqual([
			["thumbs_up", ["user:ramon@echophase.com", "user:owner+sly-fox"]],
		]);
		expect(out.open.replies).toBe(3);
		expect(out.thread.replies.map((r) => [r.by?.actor, r.text])).toEqual([
			["user:owner+sly-fox", "found: vCPUs offlined at boot"],
			["user:ramon@echophase.com", "+1: again on pt-soak"],
			["user:ramon+hb@echophase.com+honest-crow", "fixed in 0f2bd998"],
		]);

		const archived = out.archived.message!;
		expect(archived.task?.state).toBe(BoardTaskState.COMPLETED);
		expect(archived.task?.result).toBe("fixed in 5a9531ef");
		expect(archived.text).toBe(
			"# pause --diagnose fails with EOF\n\n---\nReported as hotbed issue #2.",
		);
	});

	it("leaves the issues for a later start while there is no hotbed project", async () => {
		const out = await inController("legacy-issues-no-project", (store, board) => {
			legacy(store, { title: "x", state: "ISSUE_STATE_OPEN", reported: { at: "1", host: "h" } });
			const before = moveIssuesToBoard(store, board.store, 9000);
			addHotbed(store);
			const after = moveIssuesToBoard(store, board.store, 9000);
			return { before, after };
		});
		expect(out).toEqual({ before: 0, after: 1 });
	});
});
