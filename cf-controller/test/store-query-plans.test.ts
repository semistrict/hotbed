import { env, runInDurableObject } from "cloudflare:test";
import { create } from "@bufbuild/protobuf";
import { describe, expect, it } from "vite-plus/test";
import { BoardStore } from "../src/board/store.ts";
import type { ControllerEnv } from "../src/controller-do.ts";
import {
	AnswerSchema,
	BoardActorKind,
	BoardActorSchema,
	BoardAuthorSchema,
	BoardLabelFilterSchema,
	BoardTaskState,
	CladefsCellSchema,
	CloudNodeSchema,
	CloudNodeState,
	DaemonLogLevel,
	FindingDecision,
	FindingSchema,
	FindingSeverity,
	FinishedCommandSchema,
	GitCredentialSchema,
	MemoryContentSchema,
	MemoryScope,
	PersistentAgentState,
	PromptSchema,
	QuestionOrder,
	QuestionState,
	QuickResponse,
	ReviewEventSchema,
	ReviewerSchema,
	ReviewerState,
	ReviewSchema,
	ReviewState,
	ScheduledCommandSchema,
	ScheduledRunSchema,
	SessionEventSchema,
	SharedBaseSchema,
	SkillFileMetaSchema,
	SkillScope,
	StampSchema,
	WorkspaceCaptureSchema,
} from "../src/gen/hotbed/v1/hotbed_pb.ts";
import { str } from "../src/sql-values.ts";
import { reviewRequestReminder, reviewStartReminder } from "../src/reminders.ts";
import type { ControllerStore } from "../src/store/index.ts";
import { KEEP_RUNS } from "../src/store/schedules.ts";

const inController = <T>(fn: (store: ControllerStore) => T) =>
	runInDurableObject(
		(env as unknown as ControllerEnv).CONTROLLER.getByName("query-plans-test"),
		(instance) => fn((instance as unknown as { store: ControllerStore }).store),
	);

describe("ControllerStore SQLite query plans and batched review counts", () => {
	it("uses partial and composite indexes for workspace, history, session, review, and question lookups", async () => {
		const plans = await inController((store) => {
			const planOf = (sql: string, ...args: unknown[]) =>
				store.kernel
					.rows(`EXPLAIN QUERY PLAN ${sql}`, ...args)
					.map((r) => str(r.detail))
					.join(" | ");

			return {
				liveOnNode: planOf(
					"SELECT id FROM workspaces WHERE node_id = ? AND released_at IS NULL ORDER BY created_at, id",
					"node-1",
				),
				historyBySession: planOf(
					`SELECT h.doc FROM history h LEFT JOIN projects p ON p.id = h.project_id
					 WHERE h.session_id = ? ORDER BY h.ended_at DESC LIMIT 50`,
					"sess-1",
				),
				historyByProject: planOf(
					`SELECT h.doc FROM history h LEFT JOIN projects p ON p.id = h.project_id
					 WHERE h.project_id = (SELECT id FROM projects WHERE name = ?) ORDER BY h.ended_at DESC LIMIT 50`,
					"hotbed",
				),
				sessionsByThread: planOf(
					`SELECT s.id FROM sessions s JOIN projects p ON p.id = s.project_id
					 WHERE (s.ended_at IS NULL OR s.ended_at >= ?) AND s.t3code_thread_id = ? AND s.t3code_thread_id != ''
					 ORDER BY s.last_active_at DESC LIMIT 500`,
					1000,
					"thread-1",
				),
				reviewsByProject: planOf(
					`SELECT r.id FROM reviews r JOIN projects p ON p.id = r.project_id
					 WHERE r.project_id = (SELECT id FROM projects WHERE name = ?) AND r.state IN (?)
					 ORDER BY r.requested_at DESC, r.id DESC LIMIT 50`,
					"hotbed",
					"REVIEW_STATE_REVIEWED",
				),
				questionsByProject: planOf(
					`SELECT q.id FROM questions q JOIN projects p ON p.id = q.project_id
					 WHERE q.state IN (?) AND q.project_id = (SELECT id FROM projects WHERE name = ?)
					 ORDER BY q.asked_at DESC, q.id DESC LIMIT 50`,
					"QUESTION_STATE_OPEN",
					"hotbed",
				),
				daemonLogsSummary24h: planOf(
					`SELECT SUM(CASE WHEN level = ? THEN 1 ELSE 0 END) AS errs,
					        SUM(CASE WHEN level = ? THEN 1 ELSE 0 END) AS warns
					 FROM daemon_logs WHERE at >= ?`,
					4,
					3,
					1000,
				),
				daemonLogsMaxAt: planOf("SELECT MAX(at) AS last_at FROM daemon_logs"),
				ciRunsByDelivery: planOf(
					`SELECT id FROM ci_runs WHERE github_delivery_id = ? AND github_delivery_id != '' LIMIT 1`,
					"del-1",
				),
				ciJobsByCheckRun: planOf(
					`SELECT id FROM ci_jobs WHERE github_check_run_id = ? AND github_check_run_id != '' LIMIT 1`,
					"chk-1",
				),
				boardTaskLeases: planOf(
					`SELECT id, project_id, doc FROM board_messages INDEXED BY board_messages_task_lease
					 WHERE task_state = 'claimed' AND task_lease_until IS NOT NULL AND task_lease_until <= ?`,
					1000,
				),
				boardSchedulesDue: planOf(
					`SELECT id, doc FROM board_schedules INDEXED BY board_schedules_due
					 WHERE state = 'pending' AND next_at IS NOT NULL AND next_at <= ? ORDER BY next_at ASC, id ASC`,
					1000,
				),
				boardIdempotency: planOf(
					`SELECT doc FROM board_messages INDEXED BY board_messages_idempotency
					 WHERE idempotency_key IS NOT NULL AND idempotency_key = ?`,
					"k-1",
				),
				boardExternalId: planOf(
					`SELECT id FROM board_messages INDEXED BY board_messages_external_id
					 WHERE external_id IS NOT NULL AND external_id = ?`,
					"ext-1",
				),
				scheduleRunsLive: planOf(
					`SELECT id, doc FROM schedule_runs INDEXED BY schedule_runs_live WHERE ended_at IS NULL ORDER BY id`,
				),
				activeReviewsByProject: planOf(
					`SELECT p.name, COUNT(*) AS cnt
					 FROM projects p
					 CROSS JOIN reviews r INDEXED BY reviews_project ON r.project_id = p.id
					 WHERE r.state IN (?, ?)
					 GROUP BY p.name`,
					"REVIEW_STATE_REQUESTED",
					"REVIEW_STATE_IN_PROGRESS",
				),
				activeAgentBySlug: planOf(
					`SELECT a.id FROM persistent_agents a INDEXED BY persistent_agents_active_slug
					 WHERE a.state = 'PERSISTENT_AGENT_STATE_ACTIVE' AND a.slug = ?`,
					"hotbed-fixer",
				),
				activeAgentByThread: planOf(
					`SELECT a.id FROM persistent_agents a INDEXED BY persistent_agents_active_t3code_thread
					 WHERE a.state = 'PERSISTENT_AGENT_STATE_ACTIVE' AND a.t3code_thread_id != '' AND a.t3code_thread_id = ?`,
					"thread-1",
				),
				diskEstimate: planOf(
					`SELECT w.disk_peak_bytes AS peak
					 FROM workspaces w INDEXED BY workspaces_released_disk
					 CROSS JOIN sessions s ON s.id = w.session_id
					 CROSS JOIN projects p ON p.id = s.project_id
					 WHERE p.name = ? AND w.released_at IS NOT NULL AND w.disk_peak_bytes > 0
					 ORDER BY w.released_at DESC LIMIT 7`,
					"hotbed",
				),
				recentCompletedRunDurations: planOf(
					`SELECT conclusion, duration_ms FROM ci_runs
					 WHERE project = ? AND workflow_name = ? AND status = 'completed' AND duration_ms > 0
					 ORDER BY created_at DESC LIMIT 20`,
					"hotbed",
					"build",
				),
				recentCompletedJobCommandIds: planOf(
					`SELECT j.name, j.command_id, j.node_id, j.error_msg
					 FROM ci_jobs j INDEXED BY ci_jobs_key_completed_ended
					 CROSS JOIN ci_runs r ON r.id = j.run_id
					 WHERE j.job_key = ? AND j.status = 'completed' AND j.command_id != ''
					   AND r.project = ? AND r.workflow_name = ?
					 ORDER BY j.ended_at DESC LIMIT 10`,
					"test",
					"hotbed",
					"build",
				),
				listRunsAll: planOf("SELECT id FROM ci_runs ORDER BY created_at DESC LIMIT 50"),
				pruneFreshens: planOf(
					"DELETE FROM base_freshens WHERE created_at < ? AND ended_at IS NOT NULL AND ended_at < ?",
					1000,
					1000,
				),
				pruneCommands: planOf(
					`DELETE FROM commands WHERE created_at < ?
					 AND NOT EXISTS (SELECT 1 FROM node_state n WHERE n.kind = 'command' AND n.id = commands.id)
					 AND NOT EXISTS (SELECT 1 FROM history h WHERE h.id = commands.id)
					 AND NOT EXISTS (SELECT 1 FROM base_freshens f WHERE f.id = commands.id)`,
					1000,
				),
				pruneCIBlobs: planOf(
					`DELETE FROM ci_blobs
					 WHERE object_key IN (
					   SELECT object_key FROM ci_blobs INDEXED BY ci_blobs_expiry
					   WHERE expires_at > 0 AND expires_at <= ?
					   ORDER BY expires_at ASC LIMIT 500
					 )`,
					1000,
				),
				pruneCIRuns: planOf(
					`SELECT id, status FROM ci_runs INDEXED BY ci_runs_created
					 WHERE created_at < ? ORDER BY created_at ASC LIMIT 200`,
					1000,
				),
				pruneCISkips: planOf(
					`DELETE FROM ci_job_skips
					 WHERE id IN (
					   SELECT id FROM ci_job_skips INDEXED BY ci_job_skips_project_created
					   WHERE project = ? AND created_at < ? ORDER BY created_at ASC LIMIT 200
					 )`,
					"hotbed",
					1000,
				),
				boardThreadsAll: planOf(
					`SELECT r.id, r.doc, r.replies_count, r.last_activity_at, l.doc AS last_doc
					 FROM board_messages r
					 LEFT JOIN board_messages l ON l.id = r.last_activity_id AND r.last_activity_id != r.id
					 WHERE r.re IS NULL
					 ORDER BY r.last_activity_at DESC, r.id DESC LIMIT 51`,
				),
				boardThreadsAllBefore: planOf(
					`SELECT r.id, r.doc, r.replies_count, r.last_activity_at, l.doc AS last_doc
					 FROM board_messages r
					 LEFT JOIN board_messages l ON l.id = r.last_activity_id AND r.last_activity_id != r.id
					 WHERE r.re IS NULL AND (r.last_activity_at < ? OR (r.last_activity_at = ? AND r.id < ?))
					 ORDER BY r.last_activity_at DESC, r.id DESC LIMIT 51`,
					1000,
					1000,
					50,
				),
				boardTasksCompletedAll: planOf(
					`SELECT r.id, r.doc, r.replies_count, l.doc AS last_doc
					 FROM board_messages r INDEXED BY board_messages_tasks_activity
					 LEFT JOIN board_messages l ON l.id = r.last_activity_id AND r.last_activity_id != r.id
					 WHERE r.re IS NULL AND r.has_task = 1 AND r.deleted = 0 AND r.task_state = ?
					 ORDER BY r.last_activity_at DESC, r.id DESC LIMIT 400`,
					"completed",
				),
				boardTasksCompletedProject: planOf(
					`SELECT r.id, r.doc, r.replies_count, l.doc AS last_doc
					 FROM board_messages r INDEXED BY board_messages_project_tasks_activity
					 LEFT JOIN board_messages l ON l.id = r.last_activity_id AND r.last_activity_id != r.id
					 WHERE r.re IS NULL AND r.has_task = 1 AND r.deleted = 0 AND r.project_id = ? AND r.task_state = ?
					 ORDER BY r.last_activity_at DESC, r.id DESC LIMIT 400`,
					1,
					"completed",
				),
				boardTasksAllLatest: planOf(
					`SELECT r.id, r.doc, r.replies_count, l.doc AS last_doc
					 FROM board_messages r
					 LEFT JOIN board_messages l ON l.id = r.last_activity_id AND r.last_activity_id != r.id
					 WHERE r.re IS NULL AND r.has_task = 1 AND r.deleted = 0
					 ORDER BY r.last_activity_at DESC, r.id DESC LIMIT 400`,
				),
				boardTasksReadyAll: planOf(
					`SELECT r.id FROM board_messages r INDEXED BY board_messages_tasks_state_id
					 WHERE r.re IS NULL AND r.has_task = 1 AND r.deleted = 0 AND r.task_state = 'ready'
					 ORDER BY r.id ASC LIMIT 50`,
				),
				boardTasksReadyProject: planOf(
					`SELECT r.id FROM board_messages r INDEXED BY board_messages_tasks
					 WHERE r.re IS NULL AND r.has_task = 1 AND r.deleted = 0 AND r.project_id = ? AND r.task_state = 'ready'
					 ORDER BY r.id ASC LIMIT 50`,
					1,
				),
				boardTasksLapsedLease: planOf(
					`SELECT r.id FROM board_messages r INDEXED BY board_messages_task_lease
					 WHERE r.re IS NULL AND r.has_task = 1 AND r.deleted = 0 AND r.project_id = ? AND r.task_state = 'claimed' AND r.task_lease_until IS NOT NULL AND r.task_lease_until <= ?
					 ORDER BY r.id ASC LIMIT 50`,
					1,
					1000,
				),
				boardActorsByProject: planOf(
					`SELECT a.doc FROM board_actors a
					 WHERE EXISTS (
					   SELECT 1 FROM board_messages m INDEXED BY board_messages_project_by_actor
					   WHERE m.project_id = ? AND m.by_actor = a.id
					 )
					 ORDER BY a.handle_lower ASC`,
					1,
				),
				boardTasksAllProjectId: planOf(
					`SELECT r.id, r.doc, r.replies_count, l.doc AS last_doc
					 FROM board_messages r INDEXED BY board_messages_project_all_tasks_id
					 LEFT JOIN board_messages l ON l.id = r.last_activity_id AND r.last_activity_id != r.id
					 WHERE r.re IS NULL AND r.has_task = 1 AND r.deleted = 0 AND r.project_id = ?
					 ORDER BY r.id ASC LIMIT 50`,
					1,
				),
				boardTasksAllProjectLatest: planOf(
					`SELECT r.id, r.doc, r.replies_count, l.doc AS last_doc
					 FROM board_messages r INDEXED BY board_messages_project_all_tasks_activity
					 LEFT JOIN board_messages l ON l.id = r.last_activity_id AND r.last_activity_id != r.id
					 WHERE r.re IS NULL AND r.has_task = 1 AND r.deleted = 0 AND r.project_id = ?
					 ORDER BY r.last_activity_at DESC, r.id DESC LIMIT 50`,
					1,
				),
				reviewsListAll: planOf(
					`SELECT r.id FROM reviews r INDEXED BY reviews_requested_at
					 ORDER BY r.requested_at DESC, r.id DESC LIMIT 50`,
				),
				reviewsListByProject: planOf(
					`SELECT r.id FROM reviews r INDEXED BY reviews_project_requested_at
					 WHERE r.project_id = ?
					 ORDER BY r.requested_at DESC, r.id DESC LIMIT 50`,
					1,
				),
				reviewsListByState: planOf(
					`SELECT r.id, r.requested_at FROM reviews r INDEXED BY reviews_state_requested_at
					 WHERE r.state = ?
					 ORDER BY r.requested_at DESC, r.id DESC LIMIT 50`,
					"REVIEW_STATE_CLOSED",
				),
				reviewsListByProjectState: planOf(
					`SELECT r.id, r.requested_at FROM reviews r INDEXED BY reviews_project_state_requested_at
					 WHERE r.project_id = ? AND r.state = ?
					 ORDER BY r.requested_at DESC, r.id DESC LIMIT 50`,
					1,
					"REVIEW_STATE_CLOSED",
				),
				reviewEventsRespondedBatch: planOf(
					`SELECT review_id, COUNT(*) AS cnt
					 FROM review_events INDEXED BY review_events_responded
					 WHERE review_id IN (?, ?, ?) AND what = 'responded'
					 GROUP BY review_id`,
					1,
					2,
					3,
				),
			};
		});

		expect(plans.liveOnNode).toContain("workspaces_live_node");
		expect(plans.historyBySession).toContain("history_session");
		expect(plans.historyByProject).toContain("history_project");
		expect(plans.sessionsByThread).toContain("sessions_t3code_thread_id");
		expect(plans.reviewsByProject).toContain("reviews_project");
		expect(plans.questionsByProject).toContain("questions_project");
		expect(plans.daemonLogsSummary24h).toContain("daemon_logs_at");
		expect(plans.daemonLogsMaxAt).toContain("daemon_logs_at");
		expect(plans.ciRunsByDelivery).toContain("ci_runs_github_delivery");
		expect(plans.ciJobsByCheckRun).toContain("ci_jobs_github_check_run");
		expect(plans.boardTaskLeases).toContain("board_messages_task_lease");
		expect(plans.boardSchedulesDue).toContain("board_schedules_due");
		expect(plans.boardIdempotency).toContain("board_messages_idempotency");
		expect(plans.boardExternalId).toContain("board_messages_external_id");
		expect(plans.scheduleRunsLive).toContain("schedule_runs_live");
		expect(plans.activeReviewsByProject).toContain("reviews_project");
		expect(plans.activeAgentBySlug).toContain("persistent_agents_active_slug");
		expect(plans.activeAgentByThread).toContain("persistent_agents_active_t3code_thread");
		expect(plans.diskEstimate).toContain("workspaces_released_disk");
		expect(plans.diskEstimate).not.toContain("TEMP B-TREE");
		expect(plans.recentCompletedRunDurations).toContain("ci_runs_project_workflow_completed");
		expect(plans.recentCompletedRunDurations).not.toContain("TEMP B-TREE");
		expect(plans.recentCompletedJobCommandIds).toContain("ci_jobs_key_completed_ended");
		expect(plans.recentCompletedJobCommandIds).not.toContain("TEMP B-TREE");
		expect(plans.listRunsAll).toContain("ci_runs_created");
		expect(plans.listRunsAll).not.toContain("TEMP B-TREE");
		expect(plans.pruneFreshens).toContain("base_freshens_ended");
		expect(plans.pruneFreshens).not.toContain("SCAN");
		expect(plans.pruneCommands).toContain("commands_created");
		expect(plans.pruneCommands).toContain("node_state_kind_id");
		expect(plans.pruneCommands).not.toContain("LIST SUBQUERY");
		expect(plans.pruneCommands).not.toContain("SCAN");
		expect(plans.pruneCIBlobs).toContain("ci_blobs_expiry");
		expect(plans.pruneCIBlobs).not.toContain("SCAN");
		expect(plans.pruneCIRuns).toContain("ci_runs_created");
		expect(plans.pruneCIRuns).not.toContain("SCAN");
		expect(plans.pruneCISkips).toContain("ci_job_skips_project_created");
		expect(plans.pruneCISkips).not.toContain("SCAN");
		expect(plans.boardThreadsAll).toContain("board_messages_roots_activity");
		expect(plans.boardThreadsAll).not.toContain("TEMP B-TREE");
		expect(plans.boardThreadsAllBefore).toContain("board_messages_roots_activity");
		expect(plans.boardThreadsAllBefore).not.toContain("TEMP B-TREE");
		expect(plans.boardTasksCompletedAll).toContain("board_messages_tasks_activity");
		expect(plans.boardTasksCompletedAll).not.toContain("TEMP B-TREE");
		expect(plans.boardTasksCompletedProject).toContain("board_messages_project_tasks_activity");
		expect(plans.boardTasksCompletedProject).not.toContain("TEMP B-TREE");
		expect(plans.boardTasksAllLatest).toContain("board_messages_roots_activity");
		expect(plans.boardTasksAllLatest).not.toContain("TEMP B-TREE");
		expect(plans.boardTasksReadyAll).toContain("board_messages_tasks_state_id");
		expect(plans.boardTasksReadyAll).not.toContain("TEMP B-TREE");
		expect(plans.boardTasksReadyProject).toContain("board_messages_tasks");
		expect(plans.boardTasksReadyProject).not.toContain("TEMP B-TREE");
		expect(plans.boardTasksLapsedLease).toContain("board_messages_task_lease");
		expect(plans.boardActorsByProject).toContain("COVERING INDEX board_messages_project_by_actor");
		expect(plans.boardActorsByProject).not.toContain("TEMP B-TREE");
		expect(plans.boardTasksAllProjectId).toContain("board_messages_project_all_tasks_id");
		expect(plans.boardTasksAllProjectId).not.toContain("TEMP B-TREE");
		expect(plans.boardTasksAllProjectLatest).toContain("board_messages_project_all_tasks_activity");
		expect(plans.boardTasksAllProjectLatest).not.toContain("TEMP B-TREE");
		expect(plans.reviewsListAll).toContain("COVERING INDEX reviews_requested_at");
		expect(plans.reviewsListAll).not.toContain("TEMP B-TREE");
		expect(plans.reviewsListByProject).toContain("COVERING INDEX reviews_project_requested_at");
		expect(plans.reviewsListByProject).not.toContain("TEMP B-TREE");
		expect(plans.reviewsListByState).toContain("COVERING INDEX reviews_state_requested_at");
		expect(plans.reviewsListByState).not.toContain("TEMP B-TREE");
		expect(plans.reviewsListByProjectState).toContain(
			"COVERING INDEX reviews_project_state_requested_at",
		);
		expect(plans.reviewsListByProjectState).not.toContain("TEMP B-TREE");
		expect(plans.reviewEventsRespondedBatch).toContain("COVERING INDEX review_events_responded");
		expect(plans.reviewEventsRespondedBatch).not.toContain("TEMP B-TREE");
	});

	it("ReviewStore.list batched counts match ReviewStore.get across single- and multi-reviewer reviews", async () => {
		const res = await inController((store) => {
			const now = 1_700_000_000_000;
			const stamp = (session: string, offset = 0) =>
				create(StampSchema, { at: BigInt(now + offset), session, host: "test-host" });
			store.projects.add("alpha", [], stamp("init"));

			const r1 = store.reviews.add(
				"alpha",
				create(ReviewSchema, {
					title: "Single reviewer",
					state: ReviewState.IN_PROGRESS,
					requested: stamp("req-1", 1),
					updatedAt: BigInt(now + 1),
					reviewers: [
						create(ReviewerSchema, {
							id: 1,
							state: ReviewerState.IN_PROGRESS,
							started: stamp("rev-1", 2),
						}),
					],
				}),
			);
			const added1 = store.reviews.addFindings(
				r1.id,
				stamp("rev-1", 3),
				() => ({ reviewerId: 1, stamp: stamp("rev-1", 3) }),
				[
					create(FindingSchema, {
						severity: FindingSeverity.IMPORTANT,
						decision: FindingDecision.OPEN,
						title: "Bug",
						reviewerId: 1,
					}),
					create(FindingSchema, {
						severity: FindingSeverity.NIT,
						decision: FindingDecision.ACCEPTED,
						title: "Style",
						reviewerId: 0, // legacy single-reviewer finding with unset reviewerId
					}),
					create(FindingSchema, {
						severity: FindingSeverity.PRE_EXISTING,
						decision: FindingDecision.FIXED,
						title: "Old",
						reviewerId: 1,
					}),
				],
				"",
			);
			store.reviews.changeFindings(
				r1.id,
				[added1[1].id],
				"accepted",
				stamp("req-1", 4),
				(_r, f) => {
					f.decision = FindingDecision.ACCEPTED;
				},
			);
			store.reviews.changeFindings(r1.id, [added1[2].id], "fixed", stamp("req-1", 4), (_r, f) => {
				f.decision = FindingDecision.FIXED;
			});
			store.reviews.addResponse(
				create(ReviewEventSchema, {
					reviewId: r1.id,
					findingId: added1[0].id,
					what: "responded",
					quick: QuickResponse.UNSPECIFIED,
					text: "looks right",
					by: stamp("req-1", 5),
				}),
				0n,
				"https://hotbed.example",
				() => {},
			);
			store.reviews.addResponse(
				create(ReviewEventSchema, {
					reviewId: r1.id,
					findingId: added1[1].id,
					what: "responded",
					quick: QuickResponse.VERIFY,
					text: "will fix",
					by: stamp("req-1", 6),
				}),
				0n,
				"https://hotbed.example",
				() => {},
			);

			const r2 = store.reviews.add(
				"alpha",
				create(ReviewSchema, {
					title: "Two reviewers",
					state: ReviewState.IN_PROGRESS,
					requested: stamp("req-2", 10),
					updatedAt: BigInt(now + 10),
					reviewers: [
						create(ReviewerSchema, {
							id: 1,
							state: ReviewerState.IN_PROGRESS,
							started: stamp("rev-2a", 11),
						}),
						create(ReviewerSchema, {
							id: 2,
							state: ReviewerState.IN_PROGRESS,
							started: stamp("rev-2b", 12),
						}),
					],
				}),
			);
			store.reviews.addFindings(
				r2.id,
				stamp("rev-2a", 13),
				() => ({ reviewerId: 1, stamp: stamp("rev-2a", 13) }),
				[
					create(FindingSchema, {
						severity: FindingSeverity.IMPORTANT,
						decision: FindingDecision.OPEN,
						title: "A1",
						reviewerId: 1,
					}),
				],
				"",
			);
			store.reviews.addFindings(
				r2.id,
				stamp("rev-2b", 14),
				() => ({ reviewerId: 2, stamp: stamp("rev-2b", 14) }),
				[
					create(FindingSchema, {
						severity: FindingSeverity.NIT,
						decision: FindingDecision.OPEN,
						title: "B1",
						reviewerId: 2,
					}),
				],
				"",
			);

			const listed = store.reviews.list("alpha", [], 10);
			const byId = new Map(listed.map((r) => [r.id, r]));
			const got1 = store.reviews.get(r1.id, true);
			const got2 = store.reviews.get(r2.id, true);
			const pick = (r: typeof got1) => ({
				important: r.important,
				preExisting: r.preExisting,
				nits: r.nits,
				open: r.open,
				accepted: r.accepted,
				responses: r.responses,
				reviewerFindings: r.reviewers.map((rv) => rv.findingsCount),
			});
			let missingFindingSuggestion = "";
			try {
				store.reviews.changeFindings(r1.id, [999_999], "fixed", stamp("req-1", 15), () => {});
			} catch (err) {
				missingFindingSuggestion = (err as { suggestion?: string }).suggestion ?? "";
			}
			return {
				list1: pick(byId.get(r1.id)!),
				get1: pick(got1),
				list2: pick(byId.get(r2.id)!),
				get2: pick(got2),
				r1Id: r1.id,
				r1FindingIds: added1.map((f) => f.id),
				missingFindingSuggestion,
			};
		});

		expect(res.list1).toEqual(res.get1);
		expect(res.missingFindingSuggestion).toContain(
			`finding IDs on review ${res.r1Id}: ${res.r1FindingIds.join(", ")}`,
		);
		expect(res.list1).toEqual({
			important: 1,
			preExisting: 1,
			nits: 1,
			open: 1,
			accepted: 1,
			responses: 2,
			reviewerFindings: [3],
		});
		expect(res.list2).toEqual(res.get2);
		expect(res.list2).toEqual({
			important: 1,
			preExisting: 0,
			nits: 1,
			open: 2,
			accepted: 0,
			responses: 0,
			reviewerFindings: [1, 1],
		});
	});

	it("CIStore caches duration samples with rollback invalidation and aggregates listRunJobCounts in SQL", async () => {
		const res = await runInDurableObject(
			(env as unknown as ControllerEnv).CONTROLLER.getByName("ci-store-cache-test"),
			(instance, state) => {
				const store = (instance as unknown as { store: ControllerStore }).store;
				const mkRun = (id: string, createdAt: number, durationMs: number) => {
					store.ci.insertRun({
						id,
						project: "hotbed",
						repo: "hotbed",
						workflowName: "CI",
						workflowFile: ".github/workflows/ci.yml",
						workflowYaml: "name: CI\n",
						ref: "refs/heads/main",
						sha: "a".repeat(40),
						event: "push",
						actor: "ramon",
						status: "completed",
						conclusion: "success",
						startedAt: createdAt,
						endedAt: createdAt + durationMs,
						durationMs,
						createdAt,
					});
				};
				mkRun("ci-r1", 1000, 10_000);
				mkRun("ci-r2", 2000, 20_000);
				store.ci.upsertJob({
					id: "ci-r1/test",
					runId: "ci-r1",
					jobKey: "test",
					name: "test",
					status: "completed",
					conclusion: "success",
					durationMs: 9_000,
				});
				store.ci.upsertJob({
					id: "ci-r1/lint",
					runId: "ci-r1",
					jobKey: "lint",
					name: "lint",
					status: "completed",
					conclusion: "skipped",
					durationMs: 0,
				});
				store.ci.upsertJob({
					id: "ci-r2/test",
					runId: "ci-r2",
					jobKey: "test",
					name: "test",
					status: "completed",
					conclusion: "failure",
					reusedFromJobId: "ci-r1/test",
					durationMs: 18_000,
				});

				// Warm caches
				const runs1 = store.ci.recentCompletedRunDurations("hotbed", "CI");
				const jobs1 = store.ci.recentCompletedJobDurations("hotbed", "CI");

				// Repeat calls (including excludeRunId) must hit cache with 0 SQLite rows read.
				let rowsRead = 0;
				const origExec = state.storage.sql.exec.bind(state.storage.sql);
				state.storage.sql.exec = ((query: string, ...bindings: unknown[]) => {
					const cur = origExec(query, ...bindings);
					rowsRead += cur.rowsRead;
					return cur;
				}) as typeof state.storage.sql.exec;
				const runsExcluded = store.ci.recentCompletedRunDurations("hotbed", "CI", "ci-r2");
				const jobsExcluded = store.ci.recentCompletedJobDurations("hotbed", "CI", "ci-r2");
				state.storage.sql.exec = origExec;

				// Rollback invalidates cache cleanly
				try {
					store.kernel.tx(() => {
						mkRun("ci-r3", 3000, 30_000);
						expect(store.ci.recentCompletedRunDurations("hotbed", "CI").length).toBe(3);
						throw new Error("rollback");
					});
				} catch {
					// expected
				}
				const runsAfterRollback = store.ci.recentCompletedRunDurations("hotbed", "CI");
				const counts = store.ci.listRunJobCounts(["ci-r1", "ci-r2", "ci-missing"]);
				const batch = store.ci.getRunsBatch(["ci-r1", "ci-r2", "ci-missing"]);
				return {
					runs1,
					jobs1,
					rowsRead,
					runsExcluded,
					jobsExcluded,
					runsAfterRollbackCount: runsAfterRollback.length,
					c1: counts.get("ci-r1"),
					c2: counts.get("ci-r2"),
					cMissing: counts.has("ci-missing"),
					batchIds: [...batch.keys()].sort(),
				};
			},
		);

		expect(res.rowsRead).toBe(0);
		expect(res.runs1.map((r) => r.durationMs)).toEqual([20_000, 10_000]);
		expect(res.runsExcluded.map((r) => r.durationMs)).toEqual([10_000]);
		expect(res.jobs1.map((j) => j.durationMs)).toEqual([18_000, 9_000]);
		expect(res.jobsExcluded.map((j) => j.durationMs)).toEqual([9_000]);
		expect(res.runsAfterRollbackCount).toBe(2);
		expect(res.c1).toEqual({
			total: 2,
			completed: 2,
			running: 0,
			failed: 0,
			reused: 0,
			skipped: 1,
		});
		expect(res.c2).toEqual({
			total: 1,
			completed: 1,
			running: 0,
			failed: 1,
			reused: 1,
			skipped: 0,
		});
		expect(res.cMissing).toBe(false);
		expect(res.batchIds).toEqual(["ci-r1", "ci-r2"]);
	});

	it("SessionStore.recent avoids cache thrashing between GetSnapshot and live/filtered ListSessions, and GitCredentialStore caches reads with rollback invalidation", async () => {
		const res = await runInDurableObject(
			(env as unknown as ControllerEnv).CONTROLLER.getByName("session-recent-and-gitcred-cache"),
			(instance, state) => {
				const store = (instance as unknown as { store: ControllerStore }).store;
				const now = 1_700_000_000_000;
				const dayMs = now - 24 * 3600_000;
				const stamp = create(StampSchema, { at: BigInt(now), host: "test" });
				store.projects.add("alpha", [], stamp);
				store.projects.add("beta", [], stamp);
				store.sessions.start("s-live-a", "agent", "alpha", { id: "t-a", url: "" }, now - 5_000);
				store.sessions.start("s-ended-a", "agent", "alpha", { id: "t-a", url: "" }, now - 60_000);
				store.sessions.endAndWorkspaces("s-ended-a", "done", now - 30_000);
				store.sessions.start("s-live-b", "agent", "beta", { id: "t-b", url: "" }, now - 4_000);

				store.gitCredentials.put(
					create(GitCredentialSchema, { name: "gh-main", host: "github.com" }),
					{ token: "tok-1" },
				);

				// Warm SessionStore.recent (as GetSnapshot does) and GitCredentialStore.
				const snap1 = store.sessions.recent(dayMs, "", "");
				const creds1 = store.gitCredentials.byHost("github.com");

				let rowsRead = 0;
				const origExec = state.storage.sql.exec.bind(state.storage.sql);
				state.storage.sql.exec = ((query: string, ...bindings: unknown[]) => {
					const cur = origExec(query, ...bindings);
					rowsRead += cur.rowsRead;
					return cur;
				}) as typeof state.storage.sql.exec;
				// Live-only ListSessions (since = now + 1), project-filtered, thread-filtered,
				// followed by GetSnapshot (since = dayMs) must ALL hit cache with 0 SQLite reads.
				const liveAll = store.sessions.recent(now + 1, "", "");
				const alphaAll = store.sessions.recent(dayMs, "alpha", "");
				const threadA = store.sessions.recent(dayMs, "", "t-a");
				const snap2 = store.sessions.recent(dayMs, "", "");
				const credsList = store.gitCredentials.list();
				const credsHost = store.gitCredentials.byHost("github.com");
				state.storage.sql.exec = origExec;

				// Rollback invalidates GitCredentialStore cache cleanly.
				try {
					store.kernel.tx(() => {
						store.gitCredentials.delete("gh-main");
						expect(store.gitCredentials.list()).toHaveLength(0);
						throw new Error("rollback");
					});
				} catch {
					// expected
				}
				const credsAfterRollback = store.gitCredentials.byHost("github.com");
				return {
					rowsRead,
					snap1Ids: snap1.map((s) => s.id).sort(),
					liveAllIds: liveAll.map((s) => s.id).sort(),
					alphaAllIds: alphaAll.map((s) => s.id).sort(),
					threadAIds: threadA.map((s) => s.id).sort(),
					snap2Ids: snap2.map((s) => s.id).sort(),
					creds1Len: creds1.length,
					credsListLen: credsList.length,
					credsHostToken: credsHost[0]?.secret.token,
					credsAfterRollbackToken: credsAfterRollback[0]?.secret.token,
				};
			},
		);

		expect(res.rowsRead).toBe(0);
		expect(res.snap1Ids).toEqual(["s-ended-a", "s-live-a", "s-live-b"]);
		expect(res.liveAllIds).toEqual(["s-live-a", "s-live-b"]);
		expect(res.alphaAllIds).toEqual(["s-ended-a", "s-live-a"]);
		expect(res.threadAIds).toEqual(["s-ended-a", "s-live-a"]);
		expect(res.snap2Ids).toEqual(["s-ended-a", "s-live-a", "s-live-b"]);
		expect(res.creds1Len).toBe(1);
		expect(res.credsListLen).toBe(1);
		expect(res.credsHostToken).toBe("tok-1");
		expect(res.credsAfterRollbackToken).toBe("tok-1");
	});

	it("AgentStore, SkillStore, and MemoryStore cache startup briefings with rollback/cross-store invalidation and batch SkillStore.readAllFiles", async () => {
		const res = await runInDurableObject(
			(env as unknown as ControllerEnv).CONTROLLER.getByName("start-session-briefing-caches"),
			(instance, state) => {
				const store = (instance as unknown as { store: ControllerStore }).store;
				const now = 1_700_000_000_000;
				const stamp = create(StampSchema, { at: BigInt(now), host: "test", session: "s-init" });
				store.projects.add("alpha", [], stamp);

				const agent = store.agents.create({
					slug: "fixer",
					name: "Hotbed Fixer",
					description: "Fixes fleet issues",
					avatarSeed: "seed-1",
					project: "alpha",
					t3codeThreadId: "thread-fixer",
					t3codeThreadUrl: "https://t3.example/thread-fixer",
					sessionId: "s-init",
					by: stamp,
				});

				store.memories.propose({
					scope: MemoryScope.PROJECT,
					project: "alpha",
					repo: "alpha",
					content: create(MemoryContentSchema, {
						slug: "proj-rule",
						summary: "Project rule summary",
						body: "Project rule body",
					}),
					supersedesIds: [],
					by: stamp,
				});
				store.memories.propose({
					scope: MemoryScope.AGENT,
					project: "",
					agentId: agent.id,
					agentSlug: agent.slug,
					repo: "",
					content: create(MemoryContentSchema, {
						slug: "agent-note",
						summary: "Agent private note",
						body: "Agent private body",
					}),
					supersedesIds: [],
					by: stamp,
				});

				const enc = new TextEncoder();
				const skill = store.skills.put({
					scope: SkillScope.PROJECT,
					project: "alpha",
					repo: "",
					name: "deploy-skill",
					description: "Deploy workflow",
					frontmatterJson: JSON.stringify({ compatibility: "linux" }),
					files: [
						{
							meta: create(SkillFileMetaSchema, {
								path: "SKILL.md",
								size: BigInt(enc.encode("# Skill").byteLength),
								mimeType: "text/markdown",
							}),
							content: enc.encode("# Skill"),
						},
						{
							meta: create(SkillFileMetaSchema, {
								path: "scripts/run.sh",
								size: BigInt(enc.encode("#!/bin/sh\necho ok\n").byteLength),
								mimeType: "text/x-shellscript",
							}),
							content: enc.encode("#!/bin/sh\necho ok\n"),
						},
						{
							meta: create(SkillFileMetaSchema, {
								path: "references/notes.md",
								size: BigInt(enc.encode("notes").byteLength),
								mimeType: "text/markdown",
							}),
							content: enc.encode("notes"),
						},
					],
					tags: ["ops"],
					ifRevision: 0n,
					by: stamp,
				});

				// Warm all startup briefing caches
				store.agents.findActiveByT3CodeThread("thread-fixer");
				store.agents.briefing("thread-fixer");
				store.skills.briefing("alpha");
				store.memories.briefing("alpha", agent.id);

				let cachedRowsRead = 0;
				let cachedSqlCalls = 0;
				const origExec = state.storage.sql.exec.bind(state.storage.sql);
				state.storage.sql.exec = ((query: string, ...bindings: unknown[]) => {
					cachedSqlCalls++;
					const cur = origExec(query, ...bindings);
					cachedRowsRead += cur.rowsRead;
					return cur;
				}) as typeof state.storage.sql.exec;

				const foundSlug = store.agents.findActiveBySlug("fixer");
				const foundThread = store.agents.findActiveByT3CodeThread("thread-fixer");
				const agentBriefing = store.agents.briefing("thread-fixer");
				const skillBriefing = store.skills.briefing("alpha");
				const memBriefing = store.memories.briefing("alpha", agent.id);
				const budget = store.memories.startupBudget("alpha");
				const agentBudget = store.memories.agentStartupBudget(agent.id);
				// Mutate returned copies to verify defensive cloning
				if (foundSlug) foundSlug.name = "MUTATED";
				if (skillBriefing.skills[0]) skillBriefing.skills[0].name = "MUTATED";
				if (memBriefing.entries[0]) memBriefing.entries[0].slug = "MUTATED";
				const afterMutateAgent = store.agents.findActiveBySlug("fixer");
				const afterMutateSkill = store.skills.briefing("alpha");
				const afterMutateMem = store.memories.briefing("alpha", agent.id);

				let readAllSqlCalls = 0;
				state.storage.sql.exec = ((query: string, ...bindings: unknown[]) => {
					readAllSqlCalls++;
					return origExec(query, ...bindings);
				}) as typeof state.storage.sql.exec;
				const allFiles = store.skills.readAllFiles(skill.id);
				state.storage.sql.exec = origExec;

				// Renaming agent slug invalidates BOTH AgentStore and MemoryStore agentSlug caches.
				store.agents.change(agent.id, "renamed", stamp, (a) => {
					a.slug = "fixer-v2";
				});
				const renamedAgent = store.agents.findActiveBySlug("fixer-v2");
				const oldSlugAgent = store.agents.findActiveBySlug("fixer");
				const memAfterRename = store.memories.briefing("alpha", agent.id);

				// Rollback restores pre-tx cached view cleanly.
				try {
					store.kernel.tx(() => {
						store.skills.delete(skill.id, () => {});
						expect(store.skills.briefing("alpha").skills).toHaveLength(0);
						throw new Error("rollback");
					});
				} catch {
					// expected
				}
				const skillAfterRollback = store.skills.briefing("alpha");

				return {
					cachedRowsRead,
					cachedSqlCalls,
					foundThreadId: foundThread?.id ?? 0,
					agentBriefingSelfSlug: agentBriefing.self?.slug ?? "",
					budgetCount: budget.count,
					agentBudgetCount: agentBudget.count,
					afterMutateAgentName: afterMutateAgent?.name ?? "",
					afterMutateSkillName: afterMutateSkill.skills[0]?.name ?? "",
					afterMutateMemSlug: afterMutateMem.entries[0]?.slug ?? "",
					readAllSqlCalls,
					allFilePaths: allFiles.map((f) => f.path),
					allFileContents: allFiles.map((f) => new TextDecoder().decode(f.content)),
					renamedSlug: renamedAgent?.slug ?? "",
					oldSlugFound: oldSlugAgent !== null,
					memAgentSlugAfterRename: memAfterRename.agentEntries[0]?.agentSlug ?? "",
					skillCountAfterRollback: skillAfterRollback.skills.length,
				};
			},
		);

		expect(res.cachedRowsRead).toBe(0);
		expect(res.cachedSqlCalls).toBe(0);
		expect(res.foundThreadId).toBeGreaterThan(0);
		expect(res.agentBriefingSelfSlug).toBe("fixer");
		expect(res.budgetCount).toBe(1);
		expect(res.agentBudgetCount).toBe(1);
		expect(res.afterMutateAgentName).toBe("Hotbed Fixer");
		expect(res.afterMutateSkillName).toBe("deploy-skill");
		expect(res.afterMutateMemSlug).toBe("proj-rule");
		expect(res.readAllSqlCalls).toBe(2);
		expect(res.allFilePaths).toEqual(["SKILL.md", "references/notes.md", "scripts/run.sh"]);
		expect(res.allFileContents).toEqual(["# Skill", "notes", "#!/bin/sh\necho ok\n"]);
		expect(res.renamedSlug).toBe("fixer-v2");
		expect(res.oldSlugFound).toBe(false);
		expect(res.memAgentSlugAfterRename).toBe("fixer-v2");
		expect(res.skillCountAfterRollback).toBe(1);
	});

	it("caches ProjectStore.idByName, TokenStore.findApiToken, and CloudStore.tryGet, and skips redundant COUNT(*) in QuestionStore/AgentStore list", async () => {
		const res = await runInDurableObject(
			(env as unknown as ControllerEnv).CONTROLLER.getByName("hot-lookup-caches-test"),
			(instance, state) => {
				const store = (instance as unknown as { store: ControllerStore }).store;
				const now = 1_700_000_000_000;
				const stamp = create(StampSchema, { at: BigInt(now), host: "test", session: "s-1" });
				store.projects.add("alpha", [], stamp);
				store.projects.add("beta", [], stamp);

				store.tokens.putApiToken({
					id: "tok-1",
					tokenHash: "hash-1",
					name: "cli",
					userId: "u-1",
					login: "ramon",
					orgRole: "owner",
					createdAt: now,
					expiresAt: now + 300_000,
				});
				// First lookup writes initial last_used_at.
				const firstTok = store.tokens.findApiToken("hash-1", now);

				store.cloud.add(
					create(CloudNodeSchema, {
						hostname: "vultr-1",
						state: CloudNodeState.READY,
						nodeId: "n-1",
						created: stamp,
					}),
					"jt-1",
				);
				// Warm CloudStore.nodesCache.
				store.cloud.list();

				store.questions.add(
					"alpha",
					"",
					[
						create(PromptSchema, { header: "Q1", question: "First?" }),
						create(PromptSchema, { header: "Q2", question: "Second?" }),
					],
					null,
					stamp,
				);
				store.agents.create({
					slug: "a1",
					name: "Agent 1",
					description: "desc",
					avatarSeed: "s1",
					project: "alpha",
					t3codeThreadId: "t1",
					t3codeThreadUrl: "",
					sessionId: "s-1",
					by: stamp,
				});
				store.agents.create({
					slug: "a2",
					name: "Agent 2",
					description: "desc",
					avatarSeed: "s2",
					project: "alpha",
					t3codeThreadId: "t2",
					t3codeThreadUrl: "",
					sessionId: "s-1",
					by: stamp,
				});

				// Warm ProjectStore cache.
				store.projects.list();

				let cacheSqlCalls = 0;
				const origExec = state.storage.sql.exec.bind(state.storage.sql);
				state.storage.sql.exec = ((query: string, ...bindings: unknown[]) => {
					cacheSqlCalls++;
					return origExec(query, ...bindings);
				}) as typeof state.storage.sql.exec;
				const pidAlpha = store.projects.idByName("alpha");
				const pidBeta = store.projects.idByName("beta");
				const cachedTok = store.tokens.findApiToken("hash-1", now + 10_000);
				const cachedCloud = store.cloud.tryGet("vultr-1");
				const missingCloud = store.cloud.tryGet("missing");

				// QuestionStore.list and AgentStore.list without hitting limit: 1 SQL call each.
				let qShortCalls = 0;
				state.storage.sql.exec = ((query: string, ...bindings: unknown[]) => {
					qShortCalls++;
					return origExec(query, ...bindings);
				}) as typeof state.storage.sql.exec;
				const qShort = store.questions.list({
					states: [],
					order: QuestionOrder.NEWEST,
					project: "alpha",
					askedBy: "",
					t3codeThreadId: "",
					limit: 10,
				});

				let qCappedCalls = 0;
				state.storage.sql.exec = ((query: string, ...bindings: unknown[]) => {
					qCappedCalls++;
					return origExec(query, ...bindings);
				}) as typeof state.storage.sql.exec;
				const qCapped = store.questions.list({
					states: [],
					order: QuestionOrder.NEWEST,
					project: "alpha",
					askedBy: "",
					t3codeThreadId: "",
					limit: 1,
				});

				let aShortCalls = 0;
				state.storage.sql.exec = ((query: string, ...bindings: unknown[]) => {
					aShortCalls++;
					return origExec(query, ...bindings);
				}) as typeof state.storage.sql.exec;
				const aShort = store.agents.list({ project: "alpha", limit: 10 });

				let aCappedCalls = 0;
				state.storage.sql.exec = ((query: string, ...bindings: unknown[]) => {
					aCappedCalls++;
					return origExec(query, ...bindings);
				}) as typeof state.storage.sql.exec;
				const aCapped = store.agents.list({ project: "alpha", limit: 1 });
				state.storage.sql.exec = origExec;

				// Revoking API token evicts cache; rollback restores cache cleanly.
				try {
					store.kernel.tx(() => {
						store.tokens.revokeApiToken("tok-1", now + 20_000);
						expect(store.tokens.findApiToken("hash-1", now + 20_000)).toBeNull();
						throw new Error("rollback");
					});
				} catch {
					// expected
				}
				const tokAfterRollback = store.tokens.findApiToken("hash-1", now + 20_000);
				// Expired token returns null and evicts cache.
				const tokExpired = store.tokens.findApiToken("hash-1", now + 300_001);

				return {
					cacheSqlCalls,
					pidAlpha,
					pidBeta,
					firstTokId: firstTok?.id ?? "",
					cachedTokId: cachedTok?.id ?? "",
					cachedCloudHost: cachedCloud?.hostname ?? "",
					missingCloudIsNull: missingCloud === null,
					qShortCalls,
					qShortTotal: qShort.total,
					qCappedCalls,
					qCappedTotal: qCapped.total,
					aShortCalls,
					aShortTotal: aShort.total,
					aCappedCalls,
					aCappedTotal: aCapped.total,
					tokAfterRollbackId: tokAfterRollback?.id ?? "",
					tokExpiredIsNull: tokExpired === null,
				};
			},
		);

		expect(res.cacheSqlCalls).toBe(0);
		expect(res.pidAlpha).toBeGreaterThan(0);
		expect(res.pidBeta).toBeGreaterThan(res.pidAlpha);
		expect(res.firstTokId).toBe("tok-1");
		expect(res.cachedTokId).toBe("tok-1");
		expect(res.cachedCloudHost).toBe("vultr-1");
		expect(res.missingCloudIsNull).toBe(true);
		expect(res.qShortCalls).toBe(1);
		expect(res.qShortTotal).toBe(2);
		expect(res.qCappedCalls).toBe(2);
		expect(res.qCappedTotal).toBe(2);
		expect(res.aShortCalls).toBe(1);
		expect(res.aShortTotal).toBe(2);
		expect(res.aCappedCalls).toBe(2);
		expect(res.aCappedTotal).toBe(2);
		expect(res.tokAfterRollbackId).toBe("tok-1");
		expect(res.tokExpiredIsNull).toBe(true);
	});

	it("caches active shared_bases lookups in CladefsStore and reuses cached DaemonLogStore.summary in query()", async () => {
		const res = await runInDurableObject(
			(env as unknown as ControllerEnv).CONTROLLER.getByName("cladefs-daemonlog-cache-test"),
			(instance, state) => {
				const store = (instance as unknown as { store: ControllerStore }).store;
				const now = 1_700_000_000_000;
				const baseV1 = create(SharedBaseSchema, {
					cell: create(CladefsCellSchema, {
						tenant: 10n,
						cell: 101n,
						version: 1n,
						project: "hotbed",
						arch: "amd64",
						runtime: "vm",
					}),
					scratchEpoch: 2n,
				});
				const baseV2 = create(SharedBaseSchema, {
					cell: create(CladefsCellSchema, {
						tenant: 10n,
						cell: 102n,
						version: 2n,
						project: "hotbed",
						arch: "amd64",
						runtime: "vm",
					}),
					scratchEpoch: 3n,
				});
				const baseCladefs = create(SharedBaseSchema, {
					cell: create(CladefsCellSchema, {
						tenant: 10n,
						cell: 201n,
						version: 1n,
						project: "hotbed",
						arch: "amd64",
						runtime: "cladefs",
					}),
					scratchEpoch: 1n,
				});

				store.cladefs.recordHeldBases("node-1", "amd64", [baseV1, baseCladefs], [], now, 10n);
				store.daemonLogs.log(DaemonLogLevel.WARN, "first warn", {}, now);

				// Warm both caches.
				const warmed = store.cladefs.latestSharedBaseWithMeta("hotbed", "amd64", 10n, "vm");
				// Mutate caller's copy to verify defensive cloning protects cached entry.
				if (warmed) warmed.base.capturedAt = 999n;
				const warmedSummary = store.daemonLogs.summary("ctrl", now);
				warmedSummary.warns24h = 999;

				let cachedCladefsCalls = 0;
				const origExec = state.storage.sql.exec.bind(state.storage.sql);
				state.storage.sql.exec = ((query: string, ...bindings: unknown[]) => {
					cachedCladefsCalls++;
					return origExec(query, ...bindings);
				}) as typeof state.storage.sql.exec;
				const hasVmEpoch2 = store.cladefs.hasSharedBase("hotbed", "amd64", 10n, "vm", 2n);
				const hasVmEpoch3 = store.cladefs.hasSharedBase("hotbed", "amd64", 10n, "vm", 3n);
				const hasOtherTenant = store.cladefs.hasSharedBase("hotbed", "amd64", 99n, "vm", 0n);
				const latestVm = store.cladefs.latestSharedBase("hotbed", "amd64", 10n, "vm");
				const latestCladefs = store.cladefs.latestSharedBaseWithMeta(
					"hotbed",
					"amd64",
					10n,
					"cladefs",
				);

				// DaemonLogStore.query() should run only 1 SQL query (the entry list) when summary is warm.
				let daemonQueryCalls = 0;
				state.storage.sql.exec = ((query: string, ...bindings: unknown[]) => {
					daemonQueryCalls++;
					return origExec(query, ...bindings);
				}) as typeof state.storage.sql.exec;
				const queried = store.daemonLogs.query(
					"ctrl",
					DaemonLogLevel.UNSPECIFIED,
					"",
					0,
					0,
					10,
					now + 1000,
				);
				state.storage.sql.exec = origExec;

				// Recording a newly captured base invalidates latestBasesCache; rollback restores old view.
				try {
					store.kernel.tx(() => {
						store.cladefs.recordCapturedBase("node-1", "amd64", baseV2, now + 5000, 10n);
						expect(store.cladefs.latestSharedBase("hotbed", "amd64", 10n, "vm")?.cell?.cell).toBe(
							102n,
						);
						throw new Error("rollback");
					});
				} catch {
					// expected
				}
				const cellAfterRollback = store.cladefs.latestSharedBase("hotbed", "amd64", 10n, "vm")?.cell
					?.cell;

				store.cladefs.recordCapturedBase("node-1", "amd64", baseV2, now + 6000, 10n);
				const cellAfterCommit = store.cladefs.latestSharedBase("hotbed", "amd64", 10n, "vm")?.cell
					?.cell;
				const hasVmEpoch3AfterCommit = store.cladefs.hasSharedBase(
					"hotbed",
					"amd64",
					10n,
					"vm",
					3n,
				);

				// Logging another daemon event invalidates cached summary.
				store.daemonLogs.log(DaemonLogLevel.ERROR, "second err", {}, now + 2000);
				const queriedAfterLog = store.daemonLogs.query(
					"ctrl",
					DaemonLogLevel.UNSPECIFIED,
					"",
					0,
					0,
					10,
					now + 2000,
				);

				return {
					cachedCladefsCalls,
					hasVmEpoch2,
					hasVmEpoch3,
					hasOtherTenant,
					latestVmCell: latestVm?.cell?.cell ?? 0n,
					latestVmCapturedAt: latestVm?.capturedAt ?? -1n,
					latestCladefsCell: latestCladefs?.base.cell?.cell ?? 0n,
					daemonQueryCalls,
					queriedWarns24h: queried.sources[0]?.warns24h ?? -1,
					queriedErrors24h: queried.sources[0]?.errors24h ?? -1,
					cellAfterRollback: cellAfterRollback ?? 0n,
					cellAfterCommit: cellAfterCommit ?? 0n,
					hasVmEpoch3AfterCommit,
					afterLogWarns24h: queriedAfterLog.sources[0]?.warns24h ?? -1,
					afterLogErrors24h: queriedAfterLog.sources[0]?.errors24h ?? -1,
				};
			},
		);

		expect(res.cachedCladefsCalls).toBe(0);
		expect(res.hasVmEpoch2).toBe(true);
		expect(res.hasVmEpoch3).toBe(false);
		expect(res.hasOtherTenant).toBe(false);
		expect(res.latestVmCell).toBe(101n);
		expect(res.latestVmCapturedAt).toBe(0n);
		expect(res.latestCladefsCell).toBe(201n);
		expect(res.daemonQueryCalls).toBe(1);
		expect(res.queriedWarns24h).toBe(1);
		expect(res.queriedErrors24h).toBe(0);
		expect(res.cellAfterRollback).toBe(101n);
		expect(res.cellAfterCommit).toBe(102n);
		expect(res.hasVmEpoch3AfterCommit).toBe(true);
		expect(res.afterLogWarns24h).toBe(1);
		expect(res.afterLogErrors24h).toBe(1);
	});

	it("CIStore.prune drops old completed runs, their jobs/attempts/blobs/status reports, expired blobs, and stale skips while protecting active and workflow last_run_id runs", async () => {
		const res = await runInDurableObject(
			(env as unknown as ControllerEnv).CONTROLLER.getByName("ci-prune-test"),
			(instance) => {
				const store = (instance as unknown as { store: ControllerStore }).store;
				const now = 1_800_000_000_000;
				const oldAt = now - 31 * 24 * 3600_000;
				const recentAt = now - 2 * 24 * 3600_000;
				const stamp = create(StampSchema, { at: BigInt(now), session: "s", host: "h" });
				store.projects.add("hotbed", [], stamp);

				const insertRunWithJob = (id: string, status: string, createdAt: number) => {
					store.ci.insertRun({
						id,
						project: "hotbed",
						repo: "hotbed",
						workflowName: "build",
						workflowFile: ".github/workflows/build.yml",
						workflowYaml: "name: build\n",
						ref: "refs/heads/main",
						sha: "a".repeat(40),
						event: "push",
						actor: "ramon",
						status,
						conclusion: status === "completed" ? "success" : "",
						createdAt,
						startedAt: createdAt,
						endedAt: status === "completed" ? createdAt + 1000 : 0,
						durationMs: status === "completed" ? 1000 : 0,
					});
					store.ci.upsertJob({
						id: `${id}/test`,
						runId: id,
						jobKey: "test",
						name: "test",
						attempt: 1,
						layer: 0,
						status,
						conclusion: status === "completed" ? "success" : "",
						runsOn: "ubuntu-latest",
						startedAt: createdAt,
						endedAt: status === "completed" ? createdAt + 1000 : 0,
						durationMs: status === "completed" ? 1000 : 0,
					});
					if (status === "completed") {
						store.ci.updateJob(`${id}/test`, { status: "completed", conclusion: "success" });
					}
					store.ci.saveStatusReport({
						scope: `scope:${id}`,
						runId: id,
						createdAt,
						dueAt: 0,
						sent: "[]",
						failures: 0,
					});
					store.ci.upsertBlob({
						objectKey: `_ci/c/logs/${id}.gz`,
						kind: "log",
						runId: id,
						jobId: `${id}/test`,
						name: "log",
						bucket: "hotbed-cladefs",
						bytesRaw: 100,
						bytesStored: 50,
						createdAt,
						expiresAt: createdAt + 60 * 24 * 3600_000,
					});
				};

				insertRunWithJob("ci-old-done", "completed", oldAt);
				insertRunWithJob("ci-old-protected", "completed", oldAt);
				insertRunWithJob("ci-old-running", "running", oldAt);
				insertRunWithJob("ci-recent-done", "completed", recentAt);

				// Protect ci-old-protected via ci_workflows.lastRunId.
				store.ci.upsertWorkflow({
					id: "hotbed/build",
					project: "hotbed",
					name: "build",
					repo: "hotbed",
					workflowName: "build",
					workflowFile: ".github/workflows/build.yml",
					workflowYaml: "name: build\n",
					createdAt: oldAt,
					updatedAt: oldAt,
				});
				store.ci.updateWorkflow("hotbed/build", { lastRunId: "ci-old-protected" });

				// An expired blob attached to the recent run should still be pruned by expiresAt.
				store.ci.upsertBlob({
					objectKey: "_ci/c/logs/expired.gz",
					kind: "log",
					runId: "ci-recent-done",
					jobId: "ci-recent-done/test",
					name: "expired",
					bucket: "hotbed-cladefs",
					bytesRaw: 10,
					bytesStored: 5,
					createdAt: recentAt,
					expiresAt: now - 1000,
				});

				// Old vs recent CI job skips.
				store.ci.insertSkip({
					id: "skip-old",
					project: "hotbed",
					repo: "hotbed",
					sha: "b".repeat(40),
					reason: "old",
					createdAt: oldAt,
				});
				store.ci.insertSkip({
					id: "skip-recent",
					project: "hotbed",
					repo: "hotbed",
					sha: "c".repeat(40),
					reason: "recent",
					createdAt: recentAt,
				});

				store.prune(now);

				return {
					oldDoneRun: Boolean(store.ci.tryGetRun("ci-old-done")),
					oldDoneJobs: store.ci.listJobs("ci-old-done").length,
					oldDoneBlobs: store.ci.listRunBlobs("ci-old-done").length,
					oldDoneReport: Boolean(store.ci.statusReport("scope:ci-old-done")),
					oldDoneAttempts: store.kernel.rows(
						"SELECT id FROM ci_attempts WHERE job_id = ?",
						"ci-old-done/test",
					).length,
					protectedRun: Boolean(store.ci.tryGetRun("ci-old-protected")),
					runningRun: Boolean(store.ci.tryGetRun("ci-old-running")),
					recentRun: Boolean(store.ci.tryGetRun("ci-recent-done")),
					expiredBlob: Boolean(store.ci.getBlobByKey("_ci/c/logs/expired.gz")),
					recentBlob: Boolean(store.ci.getBlobByKey("_ci/c/logs/ci-recent-done.gz")),
					oldSkip: Boolean(store.ci.tryGetSkip("skip-old")),
					recentSkip: Boolean(store.ci.tryGetSkip("skip-recent")),
				};
			},
		);

		expect(res).toEqual({
			oldDoneRun: false,
			oldDoneJobs: 0,
			oldDoneBlobs: 0,
			oldDoneReport: false,
			oldDoneAttempts: 0,
			protectedRun: true,
			runningRun: true,
			recentRun: true,
			expiredBlob: false,
			recentBlob: true,
			oldSkip: false,
			recentSkip: true,
		});
	});

	it("QuestionStore.list with limit=1 returns exact total via indexed questions count without unnecessary joins", async () => {
		const res = await runInDurableObject(
			(env as unknown as ControllerEnv).CONTROLLER.getByName("query-plan-qcount"),
			(instance) => {
				const { store } = instance as unknown as { store: ControllerStore };
				const now = 1_700_000_000_000;
				const stamp = create(StampSchema, { at: BigInt(now), session: "s1", host: "h1" });
				store.projects.add("alpha", [], stamp);
				store.questions.add(
					"alpha",
					"",
					[0, 1, 2, 3].map((i) =>
						create(PromptSchema, { header: `Q${i}`, question: `Question ${i}?` }),
					),
					null,
					stamp,
				);
				const listed = store.questions.list({
					states: [QuestionState.OPEN],
					order: QuestionOrder.NEWEST,
					project: "alpha",
					askedBy: "",
					t3codeThreadId: "",
					limit: 1,
				});
				const plan = store.kernel
					.rows(
						"EXPLAIN QUERY PLAN SELECT COUNT(*) AS total FROM questions q WHERE q.state IN (?) AND q.project_id = ?",
						"QUESTION_STATE_OPEN",
						store.projects.idByName("alpha"),
					)
					.map((r) => str(r.detail));
				return { returned: listed.questions.length, total: listed.total, plan };
			},
		);
		expect(res.returned).toBe(1);
		expect(res.total).toBe(4);
		expect(res.plan.join(" | ")).not.toContain("SCAN q");
	});

	it("SessionStore.prune reaps old empty CI capacity-wait sessions using covering indexes", async () => {
		const res = await runInDurableObject(
			(env as unknown as ControllerEnv).CONTROLLER.getByName("query-plan-session-prune"),
			(instance) => {
				const { store } = instance as unknown as { store: ControllerStore };
				const now = 1_750_000_000_000;
				const oldAt = now - 2 * 3600_000;
				const recentAt = now - 10 * 60_000;
				const stamp = create(StampSchema, { at: BigInt(oldAt), session: "s1", host: "h1" });
				store.projects.add("cladefs", [], stamp);

				// 1. Old empty capacity-wait session -> pruned.
				store.sessions.start("ci-old-empty", "ci:Nightly/a", "cladefs", { id: "", url: "" }, oldAt);
				store.sessions.endAndWorkspaces("ci-old-empty", "CI job waiting for capacity", oldAt);

				// 2. Recent (< 1h) empty capacity-wait session -> kept.
				store.sessions.start(
					"ci-recent-empty",
					"ci:Nightly/b",
					"cladefs",
					{ id: "", url: "" },
					recentAt,
				);
				store.sessions.endAndWorkspaces("ci-recent-empty", "CI job waiting for capacity", recentAt);

				// 3. Old capacity-wait session that owns a workspace -> kept.
				store.sessions.start("ci-old-ws", "ci:Nightly/c", "cladefs", { id: "", url: "" }, oldAt);
				store.workspaces.addLive("ws-kept", "ci-old-ws", "n1", "ci:Nightly/c", oldAt);
				store.sessions.endAndWorkspaces("ci-old-ws", "CI job waiting for capacity", oldAt);

				// 4. Old normal completed session -> kept.
				store.sessions.start("ci-old-done", "ci:Nightly/d", "cladefs", { id: "", url: "" }, oldAt);
				store.sessions.endAndWorkspaces("ci-old-done", "CI job completed", oldAt);

				const plan = store.kernel
					.rows(
						`EXPLAIN QUERY PLAN
						 SELECT s.id FROM sessions s INDEXED BY sessions_cap_wait_ended
						 WHERE s.ended_at IS NOT NULL
						   AND s.ended_at < ?
						   AND s.end_reason = 'CI job waiting for capacity'
						   AND NOT EXISTS (SELECT 1 FROM workspaces w WHERE w.session_id = s.id)
						   AND NOT EXISTS (SELECT 1 FROM commands c WHERE c.session_id = s.id)
						   AND NOT EXISTS (SELECT 1 FROM session_events e WHERE e.session_id = s.id)
						   AND NOT EXISTS (SELECT 1 FROM history h WHERE h.session_id = s.id)
						 LIMIT 5000`,
						now - 3600_000,
					)
					.map((r) => str(r.detail));

				store.sessions.prune(now);

				return {
					oldEmpty: Boolean(store.sessions.tryGet("ci-old-empty")),
					recentEmpty: Boolean(store.sessions.tryGet("ci-recent-empty")),
					oldWithWs: Boolean(store.sessions.tryGet("ci-old-ws")),
					oldDone: Boolean(store.sessions.tryGet("ci-old-done")),
					plan,
				};
			},
		);
		expect(res.oldEmpty).toBe(false);
		expect(res.recentEmpty).toBe(true);
		expect(res.oldWithWs).toBe(true);
		expect(res.oldDone).toBe(true);
		expect(res.plan.join(" | ")).not.toContain("SCAN s");
		expect(res.plan.join(" | ")).toContain("sessions_cap_wait_ended");
	});

	it("SessionStore.prune advances session_events high-water mark and MetaStore.prune uses PK range seeks", async () => {
		const res = await runInDurableObject(
			(env as unknown as ControllerEnv).CONTROLLER.getByName("query-plan-prune-hwm-and-meta"),
			(instance) => {
				const { store } = instance as unknown as { store: ControllerStore };
				const dayMs = 86_400_000;
				const t0 = 1_760_000_000_000;
				const stamp = create(StampSchema, { at: BigInt(t0), session: "s1", host: "h1" });
				store.projects.add("hotbed", [], stamp);

				// Session 1 ends at t0; session 2 ends at t0 + 2d.
				store.sessions.start("s-older", "a", "hotbed", { id: "", url: "" }, t0);
				store.sessions.tell(
					"s-older",
					BigInt(t0),
					create(SessionEventSchema, { at: BigInt(t0), detail: "old" }),
				);
				store.sessions.endAndWorkspaces("s-older", "ended", t0);

				store.sessions.start("s-newer", "a", "hotbed", { id: "", url: "" }, t0 + 2 * dayMs);
				store.sessions.tell(
					"s-newer",
					BigInt(t0 + 2 * dayMs),
					create(SessionEventSchema, { at: BigInt(t0 + 2 * dayMs), detail: "new" }),
				);
				store.sessions.endAndWorkspaces("s-newer", "ended", t0 + 2 * dayMs);

				// First prune at t0 + 31d sweeps s-older events and records cutoff = t0 + 1d.
				store.sessions.prune(t0 + 31 * dayMs);
				const afterFirst = {
					olderEvents: store.kernel.rows(
						"SELECT seq FROM session_events WHERE session_id = 's-older'",
					).length,
					newerEvents: store.kernel.rows(
						"SELECT seq FROM session_events WHERE session_id = 's-newer'",
					).length,
					hwm1: store.meta.get("session_events_pruned_before"),
				};

				// Second prune at t0 + 33d sweeps s-newer events and advances cutoff to t0 + 3d.
				store.sessions.prune(t0 + 33 * dayMs);
				const afterSecond = {
					newerEvents: store.kernel.rows(
						"SELECT seq FROM session_events WHERE session_id = 's-newer'",
					).length,
					hwm2: store.meta.get("session_events_pruned_before"),
				};

				const metaHandoffPlan = store.kernel
					.rows(
						`EXPLAIN QUERY PLAN
						 SELECT key FROM kv_meta
						 WHERE key >= 'cli_handoff:' AND key < 'cli_handoff;' AND CAST(value AS INTEGER) < ?`,
						t0,
					)
					.map((r) => str(r.detail));
				const metaDevicePlan = store.kernel
					.rows(
						`EXPLAIN QUERY PLAN
						 SELECT key, value FROM kv_meta
						 WHERE key >= 'cli_device:' AND key < 'cli_device;'`,
					)
					.map((r) => str(r.detail));

				store.meta.set("cli_handoff:expired", String(t0 - 1000));
				store.meta.set("cli_handoff:live", String(t0 + 60_000));
				store.meta.set("cli_device:expired", JSON.stringify({ exp: t0 - 1000, userCode: "OLD1" }));
				store.meta.set("cli_device_code:OLD1", "expired");
				store.meta.set("cli_device:live", JSON.stringify({ exp: t0 + 60_000, userCode: "NEW1" }));
				store.meta.set("cli_device_code:NEW1", "live");
				store.meta.set("unrelated_key", "keep");

				store.meta.prune(t0);

				return {
					afterFirst,
					afterSecond,
					metaHandoffPlan,
					metaDevicePlan,
					metaAfter: {
						handoffExpired: store.meta.get("cli_handoff:expired"),
						handoffLive: store.meta.get("cli_handoff:live"),
						deviceExpired: store.meta.get("cli_device:expired"),
						deviceCodeExpired: store.meta.get("cli_device_code:OLD1"),
						deviceLive: store.meta.get("cli_device:live"),
						deviceCodeLive: store.meta.get("cli_device_code:NEW1"),
						unrelated: store.meta.get("unrelated_key"),
					},
				};
			},
		);

		expect(res.afterFirst.olderEvents).toBe(0);
		expect(res.afterFirst.newerEvents).toBe(1);
		expect(res.afterFirst.hwm1).toBe(String(1_760_000_000_000 + 86_400_000));
		expect(res.afterSecond.newerEvents).toBe(0);
		expect(res.afterSecond.hwm2).toBe(String(1_760_000_000_000 + 3 * 86_400_000));
		expect(res.metaHandoffPlan.join(" | ")).not.toContain("SCAN kv_meta");
		expect(res.metaDevicePlan.join(" | ")).not.toContain("SCAN kv_meta");
		expect(res.metaAfter).toEqual({
			handoffExpired: null,
			handoffLive: String(1_760_000_000_000 + 60_000),
			deviceExpired: null,
			deviceCodeExpired: null,
			deviceLive: JSON.stringify({ exp: 1_760_000_000_000 + 60_000, userCode: "NEW1" }),
			deviceCodeLive: "live",
			unrelated: "keep",
		});
	});

	it("SessionStore.recent(sinceMs, project) seeks both ended_at ranges on sessions_project and FreshenStore.list avoids full table scan", async () => {
		const res = await runInDurableObject(
			(env as unknown as ControllerEnv).CONTROLLER.getByName("query-plan-recent-and-freshens"),
			(instance) => {
				const { store } = instance as unknown as { store: ControllerStore };
				const now = 1_760_000_000_000;
				const oldAt = now - 7 * 86_400_000;
				const recentAt = now - 60_000;
				const sinceMs = now - 86_400_000;
				const stamp = create(StampSchema, { at: BigInt(oldAt), session: "s1", host: "h1" });
				store.projects.add("cladefs", [], stamp);
				store.projects.add("hotbed", [], stamp);

				store.sessions.start("s-old", "a", "cladefs", { id: "", url: "" }, oldAt);
				store.sessions.endAndWorkspaces("s-old", "ended", oldAt);
				store.sessions.start("s-recent", "a", "cladefs", { id: "", url: "" }, recentAt);
				store.sessions.endAndWorkspaces("s-recent", "ended", recentAt);
				store.sessions.start("s-live", "a", "cladefs", { id: "", url: "" }, oldAt);
				store.sessions.start("s-other", "a", "hotbed", { id: "", url: "" }, recentAt);

				const pid = store.projects.idByName("cladefs");
				const sessPlan = store.kernel
					.rows(
						`EXPLAIN QUERY PLAN
						 SELECT s.id, s.agent, ? AS project, s.t3code_thread_id, s.t3code_thread_url, s.model, s.started_at, s.last_active_at, s.ended_at, s.end_reason
						 FROM (
						   SELECT id, agent, t3code_thread_id, t3code_thread_url, model, started_at, last_active_at, ended_at, end_reason
						   FROM sessions INDEXED BY sessions_project
						   WHERE project_id = ? AND ended_at IS NULL
						   UNION ALL
						   SELECT id, agent, t3code_thread_id, t3code_thread_url, model, started_at, last_active_at, ended_at, end_reason
						   FROM sessions INDEXED BY sessions_project
						   WHERE project_id = ? AND ended_at >= ?
						 ) s
						 ORDER BY s.last_active_at DESC
						 LIMIT 500`,
						"cladefs",
						pid,
						pid,
						sinceMs,
					)
					.map((r) => str(r.detail));

				const recentIds = store.sessions.recent(sinceMs, "cladefs", "").map((s) => s.id);
				const missingProject = store.sessions.recent(sinceMs, "no-such-project", "");

				const freshenPlan = store.kernel
					.rows(
						`EXPLAIN QUERY PLAN
						 SELECT doc FROM (
						   SELECT created_at, doc FROM base_freshens INDEXED BY base_freshens_ended
						   WHERE ended_at IS NULL
						   UNION ALL
						   SELECT created_at, doc FROM base_freshens INDEXED BY base_freshens_ended
						   WHERE ended_at >= ?
						   UNION ALL
						   SELECT created_at, doc FROM base_freshens INDEXED BY base_freshens_created
						   WHERE created_at >= ? AND ended_at IS NOT NULL AND ended_at < ?
						 )
						 ORDER BY created_at DESC`,
						sinceMs,
						sinceMs,
						sinceMs,
					)
					.map((r) => str(r.detail));

				return { sessPlan, recentIds, missingProject: missingProject.length, freshenPlan };
			},
		);
		expect(res.recentIds).toEqual(["s-recent", "s-live"]);
		expect(res.missingProject).toBe(0);
		expect(res.sessPlan.join(" | ")).toContain("sessions_project (project_id=? AND ended_at=?)");
		expect(res.sessPlan.join(" | ")).toContain("sessions_project (project_id=? AND ended_at>?)");
		expect(res.freshenPlan.join(" | ")).not.toContain("SCAN base_freshens");
		expect(res.freshenPlan.join(" | ")).toContain("base_freshens_ended (ended_at=?)");
		expect(res.freshenPlan.join(" | ")).toContain("base_freshens_ended (ended_at>?)");
		expect(res.freshenPlan.join(" | ")).toContain("base_freshens_created (created_at>?)");
	});

	it("ScheduleStore.prune, os-base-image kv_meta lookup, and CIStore.pruneExpiredBlobs avoid full scans and preserve live/no-expiry rows", async () => {
		const res = await runInDurableObject(
			(env as unknown as ControllerEnv).CONTROLLER.getByName("query-plan-sched-osimg-blobs"),
			(instance) => {
				const { store } = instance as unknown as { store: ControllerStore };
				const now = 1_760_000_000_000;
				const stamp = create(StampSchema, { at: BigInt(now), session: "s1", host: "h1" });
				store.projects.add("hotbed", [], stamp);

				store.schedules.put(
					create(ScheduledCommandSchema, {
						name: "nightly",
						project: "hotbed",
						cron: "0 3 * * *",
						nextAt: BigInt(now + 60_000),
					}),
				);
				// Insert an older still-live run plus KEEP_RUNS + 5 finished runs.
				const liveRun = create(ScheduledRunSchema, {
					schedule: "nightly",
					sessionId: "s-live",
					startedAt: BigInt(now),
				});
				store.schedules.addRun(liveRun);
				const liveRunId = Number(liveRun.id);
				for (let i = 0; i < KEEP_RUNS + 5; i++) {
					const r = create(ScheduledRunSchema, {
						schedule: "nightly",
						sessionId: `s-${i}`,
						startedAt: BigInt(now + i + 1),
						endedAt: BigInt(now + i + 2),
					});
					store.schedules.addRun(r);
				}

				// Insert runs for a deleted schedule (one finished, one still live).
				const deletedFinished = create(ScheduledRunSchema, {
					schedule: "removed",
					sessionId: "s-del-done",
					startedAt: BigInt(now),
					endedAt: BigInt(now + 1),
				});
				store.schedules.addRun(deletedFinished);
				const deletedLive = create(ScheduledRunSchema, {
					schedule: "removed",
					sessionId: "s-del-live",
					startedAt: BigInt(now + 2),
				});
				store.schedules.addRun(deletedLive);

				const schedDistinctPlan = store.kernel
					.rows("EXPLAIN QUERY PLAN SELECT DISTINCT schedule FROM schedule_runs")
					.map((r) => str(r.detail));
				const schedCutoffPlan = store.kernel
					.rows(
						"EXPLAIN QUERY PLAN SELECT id FROM schedule_runs INDEXED BY schedule_runs_schedule WHERE schedule = ? ORDER BY id DESC LIMIT 1 OFFSET ?",
						"nightly",
						KEEP_RUNS,
					)
					.map((r) => str(r.detail));
				const osBaseImagePlan = store.kernel
					.rows(
						"EXPLAIN QUERY PLAN SELECT value FROM kv_meta WHERE key >= 'os-base-image:' AND key < 'os-base-image;'",
					)
					.map((r) => str(r.detail));

				store.schedules.prune();

				const nightlyCount = store.kernel.rows(
					"SELECT id FROM schedule_runs WHERE schedule = 'nightly'",
				).length;
				const liveStillPresent =
					store.kernel.first("SELECT id FROM schedule_runs WHERE id = ?", liveRunId) !== undefined;
				const removedRemaining = store.kernel
					.rows("SELECT id, ended_at FROM schedule_runs WHERE schedule = 'removed'")
					.map((r) => ({ id: Number(r.id), live: r.ended_at === null }));

				// Verify CIStore.pruneExpiredBlobs skips expiresAt === 0 while removing expired rows.
				store.ci.upsertBlob({
					objectKey: "_ci/c/logs/r1/never-expires.log.gz",
					kind: "log",
					runId: "r1",
					jobId: "r1/j1",
					name: "attempt-1",
					bucket: "b",
					bytesRaw: 10,
					bytesStored: 5,
					contentType: "application/gzip",
					createdAt: now - 10_000,
					expiresAt: 0,
				});
				store.ci.upsertBlob({
					objectKey: "_ci/c/logs/r1/expired.log.gz",
					kind: "log",
					runId: "r1",
					jobId: "r1/j2",
					name: "attempt-1",
					bucket: "b",
					bytesRaw: 10,
					bytesStored: 5,
					contentType: "application/gzip",
					createdAt: now - 10_000,
					expiresAt: now - 1,
				});
				store.ci.upsertBlob({
					objectKey: "_ci/c/logs/r1/fresh.log.gz",
					kind: "log",
					runId: "r1",
					jobId: "r1/j3",
					name: "attempt-1",
					bucket: "b",
					bytesRaw: 10,
					bytesStored: 5,
					contentType: "application/gzip",
					createdAt: now - 1000,
					expiresAt: now + 60_000,
				});
				const prunedBlobs = store.ci.pruneExpiredBlobs(now).map((b) => b.objectKey);
				const remainingBlobs = store.ci.listRunBlobs("r1").map((b) => b.objectKey);

				return {
					schedDistinctPlan,
					schedCutoffPlan,
					osBaseImagePlan,
					nightlyCount,
					liveStillPresent,
					removedRemaining,
					prunedBlobs,
					remainingBlobs,
				};
			},
		);

		expect(res.schedDistinctPlan.join(" | ")).toContain(
			"USING COVERING INDEX schedule_runs_schedule",
		);
		expect(res.schedCutoffPlan.join(" | ")).toContain("schedule_runs_schedule (schedule=?)");
		expect(res.osBaseImagePlan.join(" | ")).not.toContain("SCAN kv_meta");
		// Kept newest KEEP_RUNS finished runs + the 1 older in-flight run.
		expect(res.nightlyCount).toBe(KEEP_RUNS + 1);
		expect(res.liveStillPresent).toBe(true);
		expect(res.removedRemaining).toEqual([{ id: expect.any(Number), live: true }]);
		expect(res.prunedBlobs).toEqual(["_ci/c/logs/r1/expired.log.gz"]);
		expect(res.remainingBlobs.sort()).toEqual([
			"_ci/c/logs/r1/fresh.log.gz",
			"_ci/c/logs/r1/never-expires.log.gz",
		]);
	});

	it("uses indexes for BenchmarkStore slug, baseline, commit prefix, branch, and host lookups", async () => {
		const plans = await inController((store) => {
			const planOf = (sql: string, ...args: unknown[]) =>
				store.kernel
					.rows(`EXPLAIN QUERY PLAN ${sql}`, ...args)
					.map((r) => str(r.detail))
					.join(" | ");

			return {
				bySlug: planOf(
					`SELECT b.id FROM benchmarks b JOIN projects p ON p.id = b.project_id
					 WHERE b.slug = ? ORDER BY b.recorded_at DESC, b.id DESC LIMIT 2`,
					"2026-12-20-pgbench",
				),
				byBaseline: planOf(
					`SELECT b.id FROM benchmarks b JOIN projects p ON p.id = b.project_id
					 WHERE b.baseline_id IS NOT NULL AND b.baseline_id = ?`,
					1,
				),
				byProjectCommit: planOf(
					`SELECT b.id FROM benchmarks b JOIN projects p ON p.id = b.project_id
					 WHERE b.project_id = ? AND b.git_commit != '' AND b.git_commit >= ? AND b.git_commit < ?
					 ORDER BY b.recorded_at DESC, b.id DESC LIMIT 50`,
					1,
					"deadbeef",
					"deadbeeg",
				),
				byProjectBranch: planOf(
					`SELECT b.id FROM benchmarks b JOIN projects p ON p.id = b.project_id
					 WHERE b.project_id = ? AND b.git_branch != '' AND b.git_branch = ?
					 ORDER BY b.recorded_at DESC, b.id DESC LIMIT 50`,
					1,
					"main",
				),
				byProjectHost: planOf(
					`SELECT b.id FROM benchmarks b JOIN projects p ON p.id = b.project_id
					 WHERE b.project_id = ? AND b.env_host != '' AND b.env_host = ?
					 ORDER BY b.recorded_at DESC, b.id DESC LIMIT 50`,
					1,
					"vultr-ord-b92f",
				),
			};
		});

		expect(plans.bySlug).toMatch(/USING (COVERING )?INDEX benchmarks_slug/);
		expect(plans.bySlug).not.toContain("USE TEMP B-TREE");
		expect(plans.byBaseline).toMatch(/USING (COVERING )?INDEX benchmarks_baseline/);
		expect(plans.byProjectCommit).toMatch(/USING (COVERING )?INDEX benchmarks_commit/);
		expect(plans.byProjectBranch).toMatch(/USING (COVERING )?INDEX benchmarks_branch/);
		expect(plans.byProjectBranch).not.toContain("USE TEMP B-TREE");
		expect(plans.byProjectHost).toMatch(/USING (COVERING )?INDEX benchmarks_host/);
		expect(plans.byProjectHost).not.toContain("USE TEMP B-TREE");
	});

	it("uses ci_runs_project_sha and range bounds for CIStore SHA/skip lookups and treats LIKE wildcards literally", async () => {
		const res = await runInDurableObject(
			(env as unknown as ControllerEnv).CONTROLLER.getByName("ci-sha-plan-test"),
			(instance) => {
				const store = (instance as unknown as { store: ControllerStore }).store;
				const planOf = (sql: string, ...args: unknown[]) =>
					store.kernel
						.rows(`EXPLAIN QUERY PLAN ${sql}`, ...args)
						.map((r) => str(r.detail))
						.join(" | ");

				const plans = {
					activeCleanRun: planOf(
						`SELECT id FROM ci_runs
						 WHERE project = ? AND sha != '' AND sha = ? AND status = 'running' AND clean = 1
						 ORDER BY created_at DESC LIMIT 10`,
						"hotbed",
						"deadbeefdeadbeefdeadbeefdeadbeefdeadbeef",
					),
					listRunsPrefix: planOf(
						`SELECT id FROM ci_runs
						 WHERE project = ? AND sha != '' AND sha >= ? AND sha < ?
						 ORDER BY created_at DESC LIMIT 50`,
						"hotbed",
						"deadbeef",
						"deadbeeg",
					),
					listSkipsPrefix: planOf(
						`SELECT id FROM ci_job_skips
						 WHERE project = ? AND ((sha >= ? AND sha < ?) OR (tree_sha >= ? AND tree_sha < ?))
						 ORDER BY created_at DESC LIMIT 50`,
						"hotbed",
						"deadbeef",
						"deadbeeg",
						"deadbeef",
						"deadbeeg",
					),
				};

				const now = Date.now();
				const sha = "deadbeef0123456789abcdef0123456789abcdef";
				const tree = "cafebabe0123456789abcdef0123456789abcdef";
				store.ci.insertRun({
					id: "ci-sha-1",
					project: "hotbed",
					repo: "github.com/semistrict/hotbed",
					workflowName: "build",
					workflowFile: ".github/workflows/build.yml",
					workflowYaml: "name: build\non: push\njobs: {}",
					ref: "refs/heads/main",
					sha,
					treeSha: tree,
					status: "running",
					clean: 1,
					createdAt: now,
				});
				store.ci.insertSkip({
					id: "skip-sha-1",
					project: "hotbed",
					repo: "github.com/semistrict/hotbed",
					sha,
					treeSha: tree,
					workflowName: "build",
					allJobs: 1,
					jobSelectorsJson: "[]",
					reason: "test",
					actor: "agent",
					sessionId: "",
					t3codeThreadId: "",
					createdAt: now,
				});

				return {
					plans,
					activeUpper: store.ci.findActiveCleanRunForSHA(
						"hotbed",
						"github.com/semistrict/hotbed",
						"build",
						sha.toUpperCase(),
					)?.id,
					runsByPrefix: store.ci.listRuns("hotbed", 50, "DEADBEEF").map((r) => r.id),
					runsByExact: store.ci.listRuns("hotbed", 50, sha).map((r) => r.id),
					runsByWildcard: store.ci.listRuns("hotbed", 50, "%").map((r) => r.id),
					runsByUnderscore: store.ci.listRuns("hotbed", 50, "dead_eef").map((r) => r.id),
					skipsByShaPrefix: store.ci.listSkips("hotbed", 50, "DEADBEEF").map((s) => s.id),
					skipsByTreePrefix: store.ci.listSkips("hotbed", 50, "CAFEBABE").map((s) => s.id),
					skipsByWildcard: store.ci.listSkips("hotbed", 50, "%").map((s) => s.id),
				};
			},
		);

		expect(res.plans.activeCleanRun).toMatch(/USING (COVERING )?INDEX ci_runs_project_sha/);
		expect(res.plans.activeCleanRun).not.toContain("USE TEMP B-TREE");
		expect(res.plans.listRunsPrefix).toMatch(/USING (COVERING )?INDEX ci_runs_project_sha/);
		expect(res.plans.listSkipsPrefix).toMatch(/USING (COVERING )?INDEX ci_job_skips_project_/);
		expect(res.plans.listSkipsPrefix).not.toContain("SCAN");
		expect(res.plans.listSkipsPrefix).not.toContain("USE TEMP B-TREE");

		expect(res.activeUpper).toBe("ci-sha-1");
		expect(res.runsByPrefix).toEqual(["ci-sha-1"]);
		expect(res.runsByExact).toEqual(["ci-sha-1"]);
		expect(res.runsByWildcard).toEqual([]);
		expect(res.runsByUnderscore).toEqual([]);
		expect(res.skipsByShaPrefix).toEqual(["skip-sha-1"]);
		expect(res.skipsByTreePrefix).toEqual(["skip-sha-1"]);
		expect(res.skipsByWildcard).toEqual([]);
	});

	it("avoids TEMP B-TREE on review_batches replay and serves ProjectStore.holding / stepsSince(current) from cache", async () => {
		const res = await runInDurableObject(
			(env as unknown as ControllerEnv).CONTROLLER.getByName("review-project-opt-test"),
			(instance, state) => {
				const store = (instance as unknown as { store: ControllerStore }).store;
				const reviewBatchPlan = store.kernel
					.rows(
						`EXPLAIN QUERY PLAN SELECT id, doc FROM review_batches
						 WHERE created_at >= ? ORDER BY created_at DESC, id DESC LIMIT ?`,
						1000,
						50,
					)
					.map((r) => str(r.detail))
					.join(" | ");

				const now = 1_700_000_000_000;
				const stamp = create(StampSchema, { at: BigInt(now) });
				store.projects.add("alpha", ["github.com/o/shared", "github.com/o/alpha"], stamp);
				store.projects.add("beta", ["github.com/o/shared"], stamp);
				const updated = store.projects.editSetup("alpha", now + 1, (p) => {
					p.hosts = ["ubu1"];
				});

				// Warm projects cache, then measure SQLite reads for holding() and stepsSince(current).
				expect(store.projects.has("alpha")).toBe(true);
				let reads = 0;
				const origExec = state.storage.sql.exec.bind(state.storage.sql);
				state.storage.sql.exec = ((query: string, ...bindings: unknown[]) => {
					const cur = origExec(query, ...bindings);
					reads += cur.rowsRead;
					return cur;
				}) as typeof state.storage.sql.exec;
				try {
					const sharedHolders = store.projects.holding("github.com/o/shared").map((p) => p.name);
					const alphaHolders = store.projects.holding("github.com/o/alpha").map((p) => p.name);
					const noneHolders = store.projects.holding("github.com/o/missing").map((p) => p.name);
					const currentDelta = store.projects.stepsSince(updated, updated.setupRevision);
					return {
						reviewBatchPlan,
						reads,
						sharedHolders,
						alphaHolders,
						noneHolders,
						currentDelta,
					};
				} finally {
					state.storage.sql.exec = origExec;
				}
			},
		);

		expect(res.reviewBatchPlan).toMatch(/USING (COVERING )?INDEX review_batches_created_at/);
		expect(res.reviewBatchPlan).not.toContain("USE TEMP B-TREE");
		expect(res.reads).toBe(0);
		expect(res.sharedHolders).toEqual(["alpha", "beta"]);
		expect(res.alphaHolders).toEqual(["alpha"]);
		expect(res.noneHolders).toEqual([]);
		expect(res.currentDelta).toEqual([]);
	});

	it("uses board_actors_handle for resolveByTarget, skips full actor scans in settleTextMentions, and short-circuits inherited root labels", async () => {
		const res = await runInDurableObject(
			(env as unknown as ControllerEnv).CONTROLLER.getByName("board-store-opt-test"),
			(instance, state) => {
				const store = (instance as unknown as { store: ControllerStore }).store;
				const board = new BoardStore(state.storage, store.projects);
				const now = 1_700_000_000_000;
				const stamp = create(StampSchema, { at: BigInt(now) });
				store.projects.add("boardopt", [], stamp);
				const projectId = store.projects.idByName("boardopt");

				const resolvePlan = store.kernel
					.rows(
						`EXPLAIN QUERY PLAN
						 SELECT id, handle_lower, doc FROM board_actors WHERE handle_lower = ?
						 UNION ALL
						 SELECT id, handle_lower, '' AS doc FROM board_actors WHERE handle_lower >= ? AND handle_lower < ?`,
						"alice",
						"alice/",
						"alice0",
					)
					.map((r) => str(r.detail))
					.join(" | ");

				const mkIdentity = (
					id: string,
					principal: string,
					handle: string,
					kind: BoardActorKind,
				) => ({
					isAdmin: true,
					author: create(BoardAuthorSchema, { actor: id, principal }),
					actor: create(BoardActorSchema, { id, kind, handle, name: handle, verified: true }),
				});

				const alice = mkIdentity("user:alice", "user:alice", "alice", BoardActorKind.PERSON);
				const aliceBot = mkIdentity(
					"user:alice+bot",
					"user:alice",
					"alice/bot",
					BoardActorKind.AGENT,
				);
				const bobBot = mkIdentity("user:bob+bot", "user:bob", "bob/bot", BoardActorKind.AGENT);
				board.upsertActor(alice.actor, now);
				board.upsertActor(aliceBot.actor, now);
				board.upsertActor(bobBot.actor, now);
				for (let i = 0; i < 60; i++) {
					const h = `noise-${String(i).padStart(2, "0")}`;
					board.upsertActor(
						create(BoardActorSchema, {
							id: `user:${h}`,
							kind: BoardActorKind.PERSON,
							handle: h,
							name: h,
							verified: true,
						}),
						now,
					);
				}

				const measureActorReads = <T>(
					fn: () => T,
				): { value: T; actorSelects: number; actorRows: number; eventMaxReads: number } => {
					let actorSelects = 0;
					let actorRows = 0;
					let eventMaxReads = 0;
					const origExec = state.storage.sql.exec.bind(state.storage.sql);
					state.storage.sql.exec = ((query: string, ...bindings: unknown[]) => {
						const cur = origExec(query, ...bindings);
						if (/SELECT\b[\s\S]*\bFROM\s+board_actors\b/i.test(query)) {
							actorSelects++;
							actorRows += cur.rowsRead;
						}
						if (/MAX\(seq\)/i.test(query)) {
							eventMaxReads++;
						}
						return cur;
					}) as typeof state.storage.sql.exec;
					try {
						return { value: fn(), actorSelects, actorRows, eventMaxReads };
					} finally {
						state.storage.sql.exec = origExec;
					}
				};

				const emailPost = measureActorReads(() =>
					board.postMessage({
						project: "boardopt",
						re: 0,
						text: "contact alice@example.com or `@alice`",
						labels: { kind: "bug" },
						attachmentIds: [],
						idempotencyKey: "",
						afterId: 0,
						identity: alice,
						nowMs: now + 1,
					}),
				);

				const exactMentionPost = measureActorReads(() =>
					board.postMessage({
						project: "boardopt",
						re: 0,
						text: "ping @alice and @alice/bot",
						labels: {},
						attachmentIds: [],
						idempotencyKey: "",
						afterId: 0,
						identity: aliceBot,
						nowMs: now + 2,
					}),
				);

				const partialMentionPost = board.postMessage({
					project: "boardopt",
					re: 0,
					text: "who is @bot ?",
					labels: {},
					attachmentIds: [],
					idempotencyKey: "",
					afterId: 0,
					identity: bobBot,
					nowMs: now + 3,
				});

				// Replies under root with label kind=bug: one plain, one with sev=high.
				const rootId = Number(emailPost.value.message.id);
				board.postMessage({
					project: "boardopt",
					re: rootId,
					text: "plain reply",
					labels: {},
					attachmentIds: [],
					idempotencyKey: "",
					afterId: 0,
					identity: aliceBot,
					nowMs: now + 4,
				});
				board.postMessage({
					project: "boardopt",
					re: rootId,
					text: "sev reply",
					labels: { sev: "high" },
					attachmentIds: [],
					idempotencyKey: "",
					afterId: 0,
					identity: bobBot,
					nowMs: now + 5,
				});

				const byAlice = measureActorReads(() =>
					board.listThreads({
						projectId,
						labels: [],
						by: "alice",
						mentions: "",
						callerActorId: "",
						callerHandle: "",
						text: "",
						after: 0,
						before: "",
						limit: 20,
					}),
				);
				const mentionsAlice = board.listThreads({
					projectId,
					labels: [],
					by: "",
					mentions: "alice",
					callerActorId: "",
					callerHandle: "",
					text: "",
					after: 0,
					before: "",
					limit: 20,
				});

				const inheritedThread = board.getThread({
					id: rootId,
					afterId: 0,
					labels: [create(BoardLabelFilterSchema, { key: "kind", values: ["bug"] })],
					limit: 20,
				});
				const replyOnlyThread = board.getThread({
					id: rootId,
					afterId: 0,
					labels: [create(BoardLabelFilterSchema, { key: "sev", values: ["high"] })],
					limit: 20,
				});

				const cursorBeforeInvalidate = byAlice.value.cursor;
				board.invalidateCaches();
				const cursorAfterInvalidate = board.listThreads({
					projectId,
					labels: [],
					by: "",
					mentions: "",
					callerActorId: "",
					callerHandle: "",
					text: "",
					after: 0,
					before: "",
					limit: 1,
				}).cursor;

				return {
					resolvePlan,
					emailActorSelects: emailPost.actorSelects,
					exactMentionText: exactMentionPost.value.message.text,
					exactMentionActorRows: exactMentionPost.actorRows,
					partialCandidates: partialMentionPost.mentions[0]?.candidates.map((c) => c.handle) ?? [],
					byAliceActorRows: byAlice.actorRows,
					byAliceEventMaxReads: byAlice.eventMaxReads,
					byAliceThreadCount: byAlice.value.threads.length,
					mentionsAliceThreadIds: mentionsAlice.threads.map((t) => Number(t.message?.id)),
					exactMentionThreadId: Number(exactMentionPost.value.message.id),
					inheritedReplyCount: inheritedThread.replies.length,
					replyOnlyReplyCount: replyOnlyThread.replies.length,
					cursorMatches:
						cursorBeforeInvalidate === cursorAfterInvalidate && cursorBeforeInvalidate > 0n,
				};
			},
		);

		expect(res.resolvePlan).toMatch(/USING INDEX board_actors_handle/);
		expect(res.resolvePlan).not.toContain("SCAN board_actors");
		expect(res.emailActorSelects).toBe(0);
		expect(res.exactMentionText).toBe("ping @[user:alice] and @[user:alice+bot]");
		expect(res.exactMentionActorRows).toBeLessThanOrEqual(4);
		expect(res.partialCandidates).toEqual(["alice/bot", "bob/bot"]);
		expect(res.byAliceActorRows).toBeLessThanOrEqual(4);
		expect(res.byAliceEventMaxReads).toBe(0);
		expect(res.byAliceThreadCount).toBe(2);
		expect(res.mentionsAliceThreadIds).toContain(res.exactMentionThreadId);
		expect(res.inheritedReplyCount).toBe(2);
		expect(res.replyOnlyReplyCount).toBe(1);
		expect(res.cursorMatches).toBe(true);
	});

	it("serves active AgentStore/MemoryStore lookups from cache and skips redundant COUNT(*) below limit", async () => {
		const res = await runInDurableObject(
			(env as unknown as ControllerEnv).CONTROLLER.getByName("store-cache-count-opt-test"),
			(instance, state) => {
				const store = (instance as unknown as { store: ControllerStore }).store;
				const now = 1_700_000_000_000;
				const stamp = create(StampSchema, { at: BigInt(now) });
				store.projects.add("optproj", [], stamp);

				const active = store.agents.create({
					slug: "active-fixer",
					name: "Active Fixer",
					description: "active agent",
					avatarSeed: "",
					project: "optproj",
					t3codeThreadId: "thread-active",
					t3codeThreadUrl: "",
					sessionId: "",
					by: stamp,
				});
				const archived = store.agents.create({
					slug: "old-fixer",
					name: "Old Fixer",
					description: "archived agent",
					avatarSeed: "",
					project: "optproj",
					t3codeThreadId: "thread-archived",
					t3codeThreadUrl: "",
					sessionId: "",
					by: stamp,
				});
				store.agents.change(archived.id, "archived", stamp, (a) => {
					a.state = PersistentAgentState.ARCHIVED;
					a.archived = stamp;
				});

				store.memories.propose({
					scope: MemoryScope.AGENT,
					project: "",
					agentId: active.id,
					agentSlug: active.slug,
					repo: "",
					content: create(MemoryContentSchema, {
						slug: "agent-note",
						summary: "summary",
						body: "body",
					}),
					supersedesIds: [],
					by: stamp,
				});

				// Warm caches once before counting SQLite reads.
				expect(store.agents.findActiveBySlug("active-fixer")?.id).toBe(active.id);
				expect(store.memories.agentStartupBudget(active.id).count).toBe(1);

				// Create 2 sessions on the same T3 thread and 2 finished commands.
				store.sessions.start("sess-a", "agent", "optproj", { id: "thread-search", url: "" }, now);
				store.sessions.start(
					"sess-b",
					"agent",
					"optproj",
					{ id: "thread-search", url: "" },
					now + 1,
				);
				store.commands.addHistory(
					"n1",
					create(FinishedCommandSchema, {
						id: "cmd-1",
						sessionId: "sess-a",
						endedAt: BigInt(now + 10),
					}),
				);
				store.commands.addHistory(
					"n1",
					create(FinishedCommandSchema, {
						id: "cmd-2",
						sessionId: "sess-a",
						endedAt: BigInt(now + 20),
					}),
				);

				const measure = <T>(fn: () => T): { value: T; reads: number; countQueries: number } => {
					let reads = 0;
					let countQueries = 0;
					const origExec = state.storage.sql.exec.bind(state.storage.sql);
					state.storage.sql.exec = ((query: string, ...bindings: unknown[]) => {
						const cur = origExec(query, ...bindings);
						reads += cur.rowsRead;
						if (/SELECT\s+COUNT\(\*\)/i.test(query)) countQueries++;
						return cur;
					}) as typeof state.storage.sql.exec;
					try {
						return { value: fn(), reads, countQueries };
					} finally {
						state.storage.sql.exec = origExec;
					}
				};

				const cachedAgentReads = measure(() => ({
					byId: store.agents.tryGet(active.id)?.slug,
					bySlug: store.agents.findAnyBySlug("active-fixer")?.id,
					byThread: store.agents.findAnyByT3CodeThread("thread-active")?.id,
					memCount: store.memories.countApprovedForAgent(active.id),
				}));

				// Archived agent still resolves cleanly via SQLite fallback.
				const archivedById = store.agents.tryGet(archived.id)?.slug;
				const archivedBySlug = store.agents.findAnyBySlug("old-fixer")?.id;
				const archivedByThread = store.agents.findAnyByT3CodeThread("thread-archived")?.id;

				const histUnderLimit = measure(() =>
					store.commands.historyMatching({ project: "", session: "sess-a", match: "" }, 10),
				);
				const histAtLimit = measure(() =>
					store.commands.historyMatching({ project: "", session: "sess-a", match: "" }, 1),
				);
				const sessUnderLimit = measure(() =>
					store.sessions.searchByT3CodeThread("thread-search", "", false, 10),
				);
				const sessAtLimit = measure(() =>
					store.sessions.searchByT3CodeThread("thread-search", "", false, 1),
				);

				return {
					activeId: active.id,
					archivedId: archived.id,
					cachedAgentReads,
					archivedById,
					archivedBySlug,
					archivedByThread,
					histUnderLimit,
					histAtLimit,
					sessUnderLimit,
					sessAtLimit,
				};
			},
		);

		expect(res.cachedAgentReads.reads).toBe(0);
		expect(res.cachedAgentReads.value).toEqual({
			byId: "active-fixer",
			bySlug: res.activeId,
			byThread: res.activeId,
			memCount: 1,
		});
		expect(res.archivedById).toBe("old-fixer");
		expect(res.archivedBySlug).toBe(res.archivedId);
		expect(res.archivedByThread).toBe(res.archivedId);

		expect(res.histUnderLimit.countQueries).toBe(0);
		expect(res.histUnderLimit.value.total).toBe(2);
		expect(res.histUnderLimit.value.items.length).toBe(2);
		expect(res.histAtLimit.countQueries).toBe(1);
		expect(res.histAtLimit.value.total).toBe(2);
		expect(res.histAtLimit.value.items.length).toBe(1);

		expect(res.sessUnderLimit.countQueries).toBe(0);
		expect(res.sessUnderLimit.value.total).toBe(2);
		expect(res.sessUnderLimit.value.sessions.length).toBe(2);
		expect(res.sessAtLimit.countQueries).toBe(1);
		expect(res.sessAtLimit.value.total).toBe(2);
		expect(res.sessAtLimit.value.sessions.length).toBe(1);
	});

	it("pins sessions_ended, reviews_requester, and workspaces_created to avoid historical scans and TEMP B-TREE sorts", async () => {
		const res = await runInDurableObject(
			(env as unknown as ControllerEnv).CONTROLLER.getByName("session-review-fork-plans-test"),
			(instance, state) => {
				const store = (instance as unknown as { store: ControllerStore }).store;
				const now = 1_700_000_000_000;
				const stamp = create(StampSchema, { at: BigInt(now) });
				store.projects.add("planproj", [], stamp);

				const planOf = (sql: string, ...args: unknown[]) =>
					store.kernel
						.rows(`EXPLAIN QUERY PLAN ${sql}`, ...args)
						.map((r) => str(r.detail))
						.join(" | ");

				const plans = {
					recentAll: planOf(
						`SELECT s.id, s.agent, p.name AS project, s.t3code_thread_id, s.t3code_thread_url, s.model, s.started_at, s.last_active_at, s.ended_at, s.end_reason
						 FROM (
						   SELECT id, agent, project_id, t3code_thread_id, t3code_thread_url, model, started_at, last_active_at, ended_at, end_reason
						   FROM sessions INDEXED BY sessions_ended
						   WHERE ended_at IS NULL
						   UNION ALL
						   SELECT id, agent, project_id, t3code_thread_id, t3code_thread_url, model, started_at, last_active_at, ended_at, end_reason
						   FROM sessions INDEXED BY sessions_ended
						   WHERE ended_at >= ?
						 ) s
						 JOIN projects p ON p.id = s.project_id
						 ORDER BY s.last_active_at DESC
						 LIMIT 500`,
						now - 86_400_000,
					),
					liveT3: planOf(
						`SELECT s.id, p.name AS project, s.t3code_thread_id, s.started_at, s.last_active_at
						 FROM sessions s INDEXED BY sessions_ended
						 JOIN projects p ON p.id = s.project_id
						 WHERE s.ended_at IS NULL AND s.t3code_thread_id != ''
						 ORDER BY s.last_active_at DESC, s.id ASC`,
					),
					roundNumber: planOf(
						`SELECT COUNT(*) AS cnt
						 FROM reviews r INDEXED BY reviews_requester
						 WHERE r.requested_by = ?
						   AND r.project_id = (SELECT id FROM projects WHERE name = ?)
						   AND r.state != ?
						   AND r.id <= ?
						   AND COALESCE(json_extract(r.doc, '$.repo'), '') = ?
						   AND COALESCE(json_extract(r.doc, '$.base'), '') = ?`,
						"sess-live",
						"planproj",
						"REVIEW_STATE_CANCELLED",
						10,
						"hotbed",
						"abc",
					),
					forksSince: planOf(
						"SELECT id, created_at, COALESCE(fork_millis, -1) AS fm FROM workspaces WHERE created_at >= ? ORDER BY created_at",
						now - 86_400_000,
					),
				};

				// Seed 100 old ended T3 sessions + 1 live T3 session + 1 recently ended session.
				const oldTime = now - 10 * 86_400_000;
				for (let i = 0; i < 100; i++) {
					const sid = `sess-old-${String(i).padStart(3, "0")}`;
					store.sessions.start(
						sid,
						"agent",
						"planproj",
						{ id: `t3-old-${i}`, url: "" },
						oldTime + i,
					);
					store.sessions.endAndWorkspaces(sid, "done", oldTime + 1000 + i);
				}
				store.sessions.start(
					"sess-live",
					"agent",
					"planproj",
					{ id: "t3-live", url: "" },
					now - 100,
				);
				store.sessions.start("sess-recent", "agent", "planproj", { id: "", url: "" }, now - 50);
				store.sessions.endAndWorkspaces("sess-recent", "done", now - 10);

				// Force cold read of recent() and liveT3Sessions() and count rowsRead on sessions.
				(store.sessions as unknown as { recentCache: unknown; liveT3Cache: unknown }).recentCache =
					null;
				(store.sessions as unknown as { recentCache: unknown; liveT3Cache: unknown }).liveT3Cache =
					null;

				const measureReads = <T>(fn: () => T): { value: T; reads: number } => {
					let reads = 0;
					const origExec = state.storage.sql.exec.bind(state.storage.sql);
					state.storage.sql.exec = ((query: string, ...bindings: unknown[]) => {
						const cur = origExec(query, ...bindings);
						reads += cur.rowsRead;
						return cur;
					}) as typeof state.storage.sql.exec;
					try {
						return { value: fn(), reads };
					} finally {
						state.storage.sql.exec = origExec;
					}
				};

				const recentRes = measureReads(() => store.sessions.recent(now - 86_400_000, "", ""));
				const liveT3Res = measureReads(() => store.sessions.liveT3Sessions());

				return {
					plans,
					recentIds: recentRes.value.map((s) => s.id),
					recentReads: recentRes.reads,
					liveT3Ids: liveT3Res.value.map((s) => s.id),
					liveT3Reads: liveT3Res.reads,
				};
			},
		);

		expect(res.plans.recentAll).toContain("USING INDEX sessions_ended");
		expect(res.plans.recentAll).not.toContain("SCAN sessions");
		expect(res.plans.liveT3).toContain("USING INDEX sessions_ended");
		expect(res.plans.liveT3).not.toContain("sessions_t3code_thread_id");
		expect(res.plans.roundNumber).toContain("USING INDEX reviews_requester");
		expect(res.plans.roundNumber).not.toContain("SCAN reviews");
		expect(res.plans.forksSince).toContain("USING INDEX workspaces_created");
		expect(res.plans.forksSince).not.toContain("USE TEMP B-TREE");

		// Must read only the ~2 live/recent sessions, NOT the 100 old ended sessions.
		expect(res.recentIds.sort()).toEqual(["sess-live", "sess-recent"]);
		expect(res.recentReads).toBeLessThan(20);
		expect(res.liveT3Ids).toEqual(["sess-live"]);
		expect(res.liveT3Reads).toBeLessThan(10);
	});

	it("avoids historical scans in QuestionStore, ScheduleStore.recentRuns, CaptureStore, and cold CladefsStore heartbeats", async () => {
		const res = await runInDurableObject(
			(env as unknown as ControllerEnv).CONTROLLER.getByName("q-sched-cap-cladefs-plans-test"),
			(instance, state) => {
				const store = (instance as unknown as { store: ControllerStore }).store;
				const now = 1_750_000_000_000;
				const stamp = (session: string, offset = 0) =>
					create(StampSchema, { at: BigInt(now + offset), session, host: "test-host" });

				const measure = <T>(fn: () => T): { value: T; reads: number; writes: number } => {
					let reads = 0;
					let writes = 0;
					const origExec = state.storage.sql.exec.bind(state.storage.sql);
					state.storage.sql.exec = ((query: string, ...bindings: unknown[]) => {
						const cur = origExec(query, ...bindings);
						reads += cur.rowsRead;
						writes += cur.rowsWritten;
						return cur;
					}) as typeof state.storage.sql.exec;
					try {
						return { value: fn(), reads, writes };
					} finally {
						state.storage.sql.exec = origExec;
					}
				};

				const planOf = (sql: string, ...args: unknown[]) =>
					store.kernel
						.rows(`EXPLAIN QUERY PLAN ${sql}`, ...args)
						.map((r) => str(r.detail))
						.join(" | ");

				store.projects.add("proj-q1", [], stamp("init"));
				store.projects.add("proj-q2", [], stamp("init"));

				// 1. QuestionStore: 120 HANDLED questions + 2 ANSWERED T3 outbox + 1 OPEN.
				for (let i = 0; i < 120; i++) {
					const proj = i % 2 === 0 ? "proj-q1" : "proj-q2";
					store.questions.add(
						proj,
						"repo",
						[create(PromptSchema, { header: `h-${i}`, question: `q-${i}` })],
						[create(AnswerSchema, { picked: ["yes"] })],
						stamp("sess-handled", i),
					);
				}
				const [qOpen] = store.questions.add(
					"proj-q1",
					"repo",
					[create(PromptSchema, { header: "open", question: "open?" })],
					null,
					stamp("sess-open", 200),
					undefined,
					"t3-open",
				);
				const [qAns1] = store.questions.add(
					"proj-q1",
					"repo",
					[create(PromptSchema, { header: "ans1", question: "ans1?" })],
					null,
					stamp("sess-ans1", 201),
					undefined,
					"t3-ans1",
				);
				const [qAns2] = store.questions.add(
					"proj-q2",
					"repo",
					[create(PromptSchema, { header: "ans2", question: "ans2?" })],
					null,
					stamp("sess-ans2", 202),
					undefined,
					"t3-ans2",
				);
				store.questions.change(qAns1.id, "answered", stamp("user", 203), (q) => {
					q.state = QuestionState.ANSWERED;
					q.answer = create(AnswerSchema, { picked: ["A"] });
					q.answered = stamp("user", 203);
				});
				store.questions.change(qAns2.id, "answered", stamp("user", 204), (q) => {
					q.state = QuestionState.ANSWERED;
					q.answer = create(AnswerSchema, { picked: ["B"] });
					q.answered = stamp("user", 204);
				});

				const qPlans = {
					t3Outbox: planOf(
						`SELECT q.id, q.rank, p.name AS project, q.doc,
						        q.t3code_thread_id AS q_t3code_thread_id,
						        COALESCE(s.t3code_thread_id, '') AS s_t3code_thread_id
						 FROM projects p
						 CROSS JOIN questions q INDEXED BY questions_project ON q.project_id = p.id
						 LEFT JOIN sessions s ON s.id = q.asked_by
						 WHERE q.state IN (?, ?)
						   AND COALESCE(NULLIF(q.t3code_thread_id, ''), COALESCE(s.t3code_thread_id, '')) != ''
						 ORDER BY q.updated_at ASC, q.id ASC`,
						"QUESTION_STATE_ANSWERED",
						"QUESTION_STATE_DISMISSED",
					),
					pendingByProject: planOf(
						`SELECT p.name, q.state, COUNT(*) AS n
						 FROM projects p
						 CROSS JOIN questions q INDEXED BY questions_project ON q.project_id = p.id
						 WHERE q.state IN (?, ?, ?)
						 GROUP BY p.name, q.state`,
						"QUESTION_STATE_OPEN",
						"QUESTION_STATE_ANSWERED",
						"QUESTION_STATE_DISMISSED",
					),
				};

				const outboxRes = measure(() => store.questions.t3Outbox());
				const openListRes = measure(() =>
					store.questions.list({
						states: [QuestionState.OPEN],
						order: QuestionOrder.RANK,
						project: "",
						askedBy: "",
						t3codeThreadId: "",
						limit: 50,
					}),
				);
				const pendingRes = measure(() => store.questions.pendingByProject());

				// 2. ScheduleStore: 2 schedules × 80 historical runs (160 rows), perSchedule = 5.
				store.schedules.put(
					create(ScheduledCommandSchema, {
						name: "sched-a",
						project: "proj-q1",
						cron: "0 * * * *",
						nextAt: BigInt(now + 60_000),
					}),
				);
				store.schedules.put(
					create(ScheduledCommandSchema, {
						name: "sched-b",
						project: "proj-q2",
						cron: "0 * * * *",
						nextAt: BigInt(now + 120_000),
					}),
				);
				for (let i = 0; i < 80; i++) {
					store.schedules.addRun(
						create(ScheduledRunSchema, {
							schedule: "sched-a",
							commandId: `a-${i}`,
							endedAt: BigInt(now + i),
						}),
					);
					store.schedules.addRun(
						create(ScheduledRunSchema, {
							schedule: "sched-b",
							commandId: `b-${i}`,
							endedAt: BigInt(now + i),
						}),
					);
				}
				store.schedules.list(""); // warm listAllCache
				const schedColdAll = measure(() => store.schedules.recentRuns("", 5));
				const schedWarmProj = measure(() => store.schedules.recentRuns("proj-q1", 5));
				store.schedules.setNextAt("sched-a", BigInt(now + 999_000));
				const schedAfterSetNext = measure(() => ({
					list: store.schedules.list("proj-q1"),
					active: store.schedules.hasActive(),
				}));

				// 3. CaptureStore: empty table populates hasActive=false on first check, then zero reads.
				store.captures.pruneAbandoned(now);
				const capEmptySteady = measure(() => ({
					pruned: store.captures.pruneAbandoned(now),
					listed: store.captures.list(),
					byCell: store.captures.completeByCell(0n, 999n),
					byWs: store.captures.completeByWorkspace("ws-none"),
					unalloc: store.captures.removeUnallocated("cap-none"),
				}));
				store.captures.put(
					create(WorkspaceCaptureSchema, {
						id: "cap-1",
						project: "proj-q1",
						workspaceId: "ws-cap",
						cell: create(CladefsCellSchema, { tenant: 0n, cell: 55n, version: 1n }),
						createdAt: BigInt(now),
						updatedAt: BigInt(now),
					}),
				);
				const capActiveListed = store.captures.list().map((c) => c.id);
				const capCompleted = store.captures.completeByWorkspace("ws-cap");
				store.captures.pruneAbandoned(now); // re-observes empty table
				const capAfterCompleteSteady = measure(() => store.captures.pruneAbandoned(now));

				// 4. CladefsStore: cold-start 2nd worker with unchanged holders skips UPDATE shared_bases.
				store.fleet.join("node-1", "n1", "user", now);
				store.fleet.join("node-2", "n2", "user", now);
				const base = create(SharedBaseSchema, {
					cell: create(CladefsCellSchema, {
						project: "proj-q1",
						arch: "amd64",
						runtime: "vm",
						tenant: 1n,
						cell: 1001n,
						version: 1n,
					}),
				});
				store.cladefs.recordHeldBases("node-1", "amd64", [base], [], now, 1n);
				store.cladefs.recordHeldBases("node-2", "amd64", [base], [], now, 1n);
				// Simulate cold DO restart.
				const cladefsInternals = store.cladefs as unknown as {
					heldByNode: Map<string, Set<string>>;
					knownCells: Set<string>;
					retiredNodesReassigned: boolean;
				};
				cladefsInternals.heldByNode.clear();
				cladefsInternals.knownCells.clear();
				cladefsInternals.retiredNodesReassigned = false;
				// First worker reconciles retired nodes; warm retireCandidatesCache.
				store.cladefs.recordHeldBases("node-1", "amd64", [base], [], now + 5_000, 1n);
				store.cladefs.basesToRetire("node-1", now + 5_000, 60_000);
				// Second worker's first heartbeat with unchanged holders must write 0 rows
				// and leave retireCandidatesCache warm.
				const cladefsSecondNode = measure(() =>
					store.cladefs.recordHeldBases("node-2", "amd64", [base], [], now + 5_000, 1n),
				);
				const cladefsRetireAfterSecond = measure(() =>
					store.cladefs.basesToRetire("node-2", now + 5_000, 60_000),
				);

				return {
					qPlans,
					qOpenId: qOpen.id,
					qAnsIds: [qAns1.id, qAns2.id],
					outboxIds: outboxRes.value.map((q) => q.id),
					outboxReads: outboxRes.reads,
					openListIds: openListRes.value.questions.map((q) => q.id),
					openListReads: openListRes.reads,
					pendingReads: pendingRes.reads,
					pendingQ1: pendingRes.value.get("proj-q1"),
					pendingQ2: pendingRes.value.get("proj-q2"),
					schedColdReads: schedColdAll.reads,
					schedColdA: schedColdAll.value.get("sched-a")?.map((r) => r.commandId),
					schedColdB: schedColdAll.value.get("sched-b")?.map((r) => r.commandId),
					schedWarmProjReads: schedWarmProj.reads,
					schedWarmProjKeys: [...schedWarmProj.value.keys()],
					schedAfterSetNextReads: schedAfterSetNext.reads,
					schedAfterSetNextAt: schedAfterSetNext.value.list[0]?.nextAt,
					schedAfterSetNextActive: schedAfterSetNext.value.active,
					capEmptySteady,
					capActiveListed,
					capCompleted,
					capAfterCompleteReads: capAfterCompleteSteady.reads,
					cladefsSecondNodeWrites: cladefsSecondNode.writes,
					cladefsRetireReads: cladefsRetireAfterSecond.reads,
				};
			},
		);

		expect(res.qPlans.t3Outbox).toContain("USING INDEX questions_project");
		expect(res.qPlans.t3Outbox).not.toContain("SCAN questions");
		expect(res.qPlans.pendingByProject).toContain("USING COVERING INDEX questions_project");
		expect(res.qPlans.pendingByProject).not.toContain("SCAN questions");
		expect(res.outboxIds).toEqual(res.qAnsIds);
		expect(res.outboxReads).toBeLessThan(25);
		expect(res.openListIds).toEqual([res.qOpenId]);
		expect(res.openListReads).toBeLessThan(25);
		expect(res.pendingReads).toBeLessThan(25);
		expect(res.pendingQ1).toEqual({ open: 1, outbox: 1 });
		expect(res.pendingQ2).toEqual({ open: 0, outbox: 1 });

		expect(res.schedColdReads).toBeLessThan(25);
		expect(res.schedColdA).toEqual(["a-79", "a-78", "a-77", "a-76", "a-75"]);
		expect(res.schedColdB).toEqual(["b-79", "b-78", "b-77", "b-76", "b-75"]);
		expect(res.schedWarmProjReads).toBe(0);
		expect(res.schedWarmProjKeys).toEqual(["sched-a"]);
		expect(res.schedAfterSetNextReads).toBe(0);
		expect(res.schedAfterSetNextAt).toBe(BigInt(1_750_000_000_000 + 999_000));
		expect(res.schedAfterSetNextActive).toBe(true);

		expect(res.capEmptySteady.reads).toBe(0);
		expect(res.capEmptySteady.writes).toBe(0);
		expect(res.capActiveListed).toEqual(["cap-1"]);
		expect(res.capCompleted).toBe(true);
		expect(res.capAfterCompleteReads).toBe(0);

		expect(res.cladefsSecondNodeWrites).toBe(0);
		expect(res.cladefsRetireReads).toBe(0);
	});

	it("BoardStore.listTasks and claimNextReadyTask stream per-state indexes without scanning large open backlogs", async () => {
		const res = await runInDurableObject(
			(env as unknown as ControllerEnv).CONTROLLER.getByName("board-task-scaling-test"),
			(instance, state) => {
				const store = (instance as unknown as { store: ControllerStore }).store;
				const board = new BoardStore(state.storage, store.projects);
				const now = 1_760_000_000_000;
				const stamp = create(StampSchema, { at: BigInt(now), session: "init", host: "test" });
				store.projects.add("backlog", [], stamp);
				const projectId = store.projects.idByName("backlog");

				const owner = {
					isAdmin: true,
					author: create(BoardAuthorSchema, {
						actor: "user:alice+sess-owner",
						principal: "user:alice",
						profile: "sess-owner",
						sessionId: "sess-owner",
					}),
					actor: create(BoardActorSchema, {
						id: "user:alice+sess-owner",
						kind: BoardActorKind.AGENT,
						handle: "alice/sess-owner",
						name: "sess-owner",
						viaName: "alice",
						sessionId: "sess-owner",
						verified: true,
					}),
				};
				const worker = {
					isAdmin: false,
					author: create(BoardAuthorSchema, {
						actor: "user:alice+sess-worker",
						principal: "user:alice",
						profile: "sess-worker",
						sessionId: "sess-worker",
					}),
					actor: create(BoardActorSchema, {
						id: "user:alice+sess-worker",
						kind: BoardActorKind.AGENT,
						handle: "alice/sess-worker",
						name: "sess-worker",
						viaName: "alice",
						sessionId: "sess-worker",
						verified: true,
					}),
				};

				const readyIds: number[] = [];
				for (let i = 0; i < 160; i++) {
					const created = board.createTask({
						project: "backlog",
						re: 0,
						text: `ready task #${i} ${"x".repeat(200)}`,
						labels: {},
						attachmentIds: [],
						idempotencyKey: "",
						needs: [],
						forActor: "",
						claim: false,
						leaseSeconds: 0,
						identity: owner,
						nowMs: now + i * 10,
					});
					readyIds.push(Number(created.task.id));
				}

				// One waiting task depending on the first ready task, one blocked task,
				// one active claimed task, and one lapsed claimed task assigned to worker.
				const waiting = board.createTask({
					project: "backlog",
					re: 0,
					text: "waiting task",
					labels: {},
					attachmentIds: [],
					idempotencyKey: "",
					needs: [readyIds[0]!],
					forActor: "",
					claim: false,
					leaseSeconds: 0,
					identity: owner,
					nowMs: now + 5_000,
				});
				const blocked = board.createTask({
					project: "backlog",
					re: 0,
					text: "blocked task",
					labels: {},
					attachmentIds: [],
					idempotencyKey: "",
					needs: [],
					forActor: "",
					claim: false,
					leaseSeconds: 0,
					identity: owner,
					nowMs: now + 5_010,
				});
				board.blockTask({
					id: Number(blocked.task.id),
					kind: "hold",
					reason: "waiting on review",
					epoch: 0,
					identity: owner,
					nowMs: now + 5_020,
				});
				const activeClaim = board.createTask({
					project: "backlog",
					re: 0,
					text: "active claimed task",
					labels: {},
					attachmentIds: [],
					idempotencyKey: "",
					needs: [],
					forActor: "",
					claim: true,
					leaseSeconds: 600,
					identity: owner,
					nowMs: now + 5_030,
				});
				const lapsedForWorker = board.createTask({
					project: "backlog",
					re: 0,
					text: "lapsed claimed task for worker",
					labels: {},
					attachmentIds: [],
					idempotencyKey: "",
					needs: [],
					forActor: worker.actor.id,
					claim: true,
					leaseSeconds: 30,
					identity: worker,
					nowMs: now + 5_040,
				});
				// Reply to the earliest ready task so its last_activity_at jumps to the very end.
				board.postMessage({
					project: "backlog",
					re: readyIds[0]!,
					text: "fresh reply on oldest task",
					labels: {},
					attachmentIds: [],
					idempotencyKey: "",
					afterId: 0,
					identity: owner,
					nowMs: now + 60_000,
				});

				// Advance past lapsedForWorker's 30s lease (now + 5_040 + 30_000 = now + 35_040)
				// while keeping activeClaim's 600s lease active.
				const checkNow = now + 70_000;

				const measureReads = <T>(fn: () => T): { value: T; reads: number } => {
					let reads = 0;
					const origExec = state.storage.sql.exec.bind(state.storage.sql);
					const wrapped = ((query: string, ...args: unknown[]) => {
						const cur = origExec(query, ...args);
						let counted = false;
						const countOnce = () => {
							if (!counted) {
								counted = true;
								reads += cur.rowsRead;
							}
						};
						return new Proxy(cur, {
							get(target, prop, receiver) {
								if (prop === Symbol.iterator) {
									return function* () {
										try {
											for (const row of target) {
												yield row;
											}
										} finally {
											countOnce();
										}
									};
								}
								if (prop === "toArray" || prop === "one" || prop === "raw") {
									return (...callArgs: unknown[]) => {
										const out = (
											Reflect.get(target, prop, receiver) as (...a: unknown[]) => unknown
										).apply(target, callArgs);
										countOnce();
										return out;
									};
								}
								return Reflect.get(target, prop, receiver);
							},
						});
					}) as typeof state.storage.sql.exec;
					state.storage.sql.exec = wrapped;
					try {
						return { value: fn(), reads };
					} finally {
						state.storage.sql.exec = origExec;
					}
				};

				const baseOpts = {
					projectId,
					includeAll: false,
					labels: [],
					by: "",
					owner: "",
					forActor: "",
					needs: 0,
					after: 0,
				};

				// 1. Default open list (4 states) with limit=10 must stay O(limit), not scan all 164 open rows.
				const open10 = measureReads(() =>
					board.listTasks({ ...baseOpts, states: [], limit: 10, latest: false }, checkNow),
				);
				// 2. Latest open list (limit=5) must put the freshly-replied oldest task last (most recent).
				const latest5 = measureReads(() =>
					board.listTasks({ ...baseOpts, states: [], limit: 5, latest: true }, checkNow),
				);
				// 3. --state ready includes lapsedForWorker (presented as READY) and excludes activeClaim.
				const readyOnly = measureReads(() =>
					board.listTasks(
						{ ...baseOpts, states: [BoardTaskState.READY], limit: 200, latest: false },
						checkNow,
					),
				);
				// 4. --state claimed includes activeClaim and excludes lapsedForWorker.
				const claimedOnly = measureReads(() =>
					board.listTasks(
						{ ...baseOpts, states: [BoardTaskState.CLAIMED], limit: 50, latest: false },
						checkNow,
					),
				);
				// 5. Batch hydration >90 IDs stays under Cloudflare DO's 100-param limit and keeps order.
				const open120 = board.listTasks(
					{ ...baseOpts, states: [], limit: 120, latest: false },
					checkNow,
				);
				// 6. claimNextReadyTask prefers lapsed task assigned to worker over older pool tasks.
				const claimedMine = board.claimNextReadyTask({
					projectId,
					labels: [],
					fromOwners: [],
					leaseSeconds: 600,
					identity: worker,
					nowMs: checkNow,
				});
				// 7. Next claimNextReadyTask picks oldest pool task without scanning/unmarshaling all 160 docs.
				const claimedPool = measureReads(() =>
					board.claimNextReadyTask({
						projectId,
						labels: [],
						fromOwners: [],
						leaseSeconds: 600,
						identity: worker,
						nowMs: checkNow,
					}),
				);

				return {
					readyIds,
					waitingId: Number(waiting.task.id),
					blockedId: Number(blocked.task.id),
					activeClaimId: Number(activeClaim.task.id),
					lapsedId: Number(lapsedForWorker.task.id),
					open10Ids: open10.value.tasks.map((t) => Number(t.message!.id)),
					open10Cursor: Number(open10.value.cursor),
					open10Reads: open10.reads,
					open10FirstLastReply: open10.value.tasks[0]?.last?.text ?? "",
					latest5Ids: latest5.value.tasks.map((t) => Number(t.message!.id)),
					latest5Reads: latest5.reads,
					readyOnlyIds: readyOnly.value.tasks.map((t) => Number(t.message!.id)),
					readyOnlyLapsedState: readyOnly.value.tasks.find(
						(t) => Number(t.message!.id) === Number(lapsedForWorker.task.id),
					)?.message?.task?.state,
					claimedOnlyIds: claimedOnly.value.tasks.map((t) => Number(t.message!.id)),
					open120Count: open120.tasks.length,
					open120Sorted: open120.tasks.every(
						(t, i) => i === 0 || Number(t.message!.id) > Number(open120.tasks[i - 1]!.message!.id),
					),
					claimedMineId: claimedMine ? Number(claimedMine.task.id) : 0,
					claimedPoolId: claimedPool.value ? Number(claimedPool.value.task.id) : 0,
				};
			},
		);

		expect(res.open10Ids).toEqual(res.readyIds.slice(0, 10));
		expect(res.open10Cursor).toBe(res.readyIds[9]);
		expect(res.open10FirstLastReply).toBe("fresh reply on oldest task");
		// Per-state index streams read ~10 ready + 1 waiting + 1 blocked + 2 claimed + 10 hydrated + 10 last_doc << 164*2.
		expect(res.open10Reads).toBeLessThan(80);
		expect(res.latest5Reads).toBeLessThan(80);
		expect(res.latest5Ids).toEqual([
			res.waitingId,
			res.blockedId,
			res.activeClaimId,
			res.lapsedId,
			res.readyIds[0],
		]);
		expect(res.readyOnlyIds).toContain(res.lapsedId);
		expect(res.readyOnlyIds).not.toContain(res.activeClaimId);
		expect(res.readyOnlyLapsedState).toBe(BoardTaskState.READY);
		expect(res.claimedOnlyIds).toEqual([res.activeClaimId]);
		expect(res.open120Count).toBe(120);
		expect(res.open120Sorted).toBe(true);
		expect(res.claimedMineId).toBe(res.lapsedId);
		expect(res.claimedPoolId).toBe(res.readyIds[0]);

		// Review reminders explicitly name short_summary's 60-char cap and nested locations shape.
		const sampleReview = create(ReviewSchema, { id: 42, base: "aaa", head: "bbb" });
		const reqRem = reviewRequestReminder(sampleReview);
		const startRem = reviewStartReminder(sampleReview);
		expect(reqRem).toContain("short_summary` <= 60 chars");
		expect(reqRem).toContain("locations: [{path, start_line, end_line, excerpt}]");
		expect(startRem).toContain("short_summary` <= 60 chars");
		expect(startRem).toContain("locations: [{path, start_line, end_line, excerpt}]");
	});

	it("chunks ReviewStore.unresolvedFor and BoardStore.listActors past 100 SQL params and explains lease bounds", async () => {
		const res = await runInDurableObject(
			(env as unknown as ControllerEnv).CONTROLLER.getByName("chunked-in-and-lease-bounds"),
			(instance, state) => {
				const store = (instance as unknown as { store: ControllerStore }).store;
				const board = new BoardStore(state.storage, store.projects);
				const now = 1_790_000_000_000;
				const stamp = (session: string, offset = 0) =>
					create(StampSchema, { at: BigInt(now + offset), session, host: "test-host" });
				store.projects.add("chunk-proj", [], stamp("init"));

				// Create 120 session IDs; place done reviews with unresolved findings on sessions
				// in both chunk 1 (index 5, index 40) and chunk 2 (index 95, index 115), inserted
				// out of session-array order so chunk merge must sort by r.id ASC.
				const sessionIds = Array.from(
					{ length: 120 },
					(_, i) => `sess-${String(i).padStart(3, "0")}`,
				);
				const addDoneUnresolved = (sess: string, offset: number, decision: FindingDecision) => {
					const r = store.reviews.add(
						"chunk-proj",
						create(ReviewSchema, {
							title: `rev-${sess}`,
							state: ReviewState.DONE,
							requested: stamp(sess, offset),
							updatedAt: BigInt(now + offset),
						}),
					);
					const added = store.reviews.addFindings(
						r.id,
						stamp("rev", offset + 1),
						() => ({ reviewerId: 1, stamp: stamp("rev", offset + 1) }),
						[
							create(FindingSchema, {
								severity: FindingSeverity.IMPORTANT,
								decision: FindingDecision.OPEN,
								title: "Finding",
								reviewerId: 1,
							}),
						],
						"",
					);
					if (decision === FindingDecision.ACCEPTED) {
						store.reviews.changeFindings(
							r.id,
							[added[0].id],
							"accepted",
							stamp(sess, offset + 2),
							(_r, f) => {
								f.decision = FindingDecision.ACCEPTED;
							},
						);
					}
					return r.id;
				};

				const idChunk2First = addDoneUnresolved(sessionIds[115]!, 10, FindingDecision.OPEN);
				const idChunk1First = addDoneUnresolved(sessionIds[5]!, 20, FindingDecision.ACCEPTED);
				const idChunk2Second = addDoneUnresolved(sessionIds[95]!, 30, FindingDecision.OPEN);
				const idChunk1Second = addDoneUnresolved(sessionIds[40]!, 40, FindingDecision.OPEN);

				const allUnresolved = store.reviews.unresolvedFor(sessionIds, 10);
				const topTwo = store.reviews.unresolvedFor(sessionIds, 2);

				// Upsert 100 actors so listActors(null, ids) spans two 90-ID chunks; pass a duplicate
				// across the chunk boundary to confirm deduplication and handle_lower ASC ordering.
				const actorIds: string[] = [];
				for (let i = 0; i < 100; i++) {
					const id = `actor-${String(i).padStart(3, "0")}`;
					const handle = `h-${String(99 - i).padStart(3, "0")}`;
					actorIds.push(id);
					board.upsertActor(
						create(BoardActorSchema, {
							id,
							kind: BoardActorKind.AGENT,
							handle,
							name: handle,
						}),
						now + i,
					);
				}
				const listedActors = board.listActors(null, [...actorIds, actorIds[0]!, actorIds[95]!]);

				// Out-of-bounds lease errors should state the valid 30s–1h range and give a suggestion.
				let tooLongErr = "";
				let tooLongSuggestion = "";
				let tooShortErr = "";
				const identity = {
					isAdmin: false,
					author: create(BoardAuthorSchema, {
						actor: actorIds[0]!,
						principal: "user:alice",
						profile: "h-099",
						sessionId: "sess-000",
					}),
					actor: create(BoardActorSchema, {
						id: actorIds[0]!,
						kind: BoardActorKind.AGENT,
						handle: "h-099",
						name: "h-099",
						viaName: "alice",
						sessionId: "sess-000",
						verified: true,
					}),
				};
				try {
					board.createTask({
						project: "chunk-proj",
						re: 0,
						text: "long lease",
						labels: {},
						attachmentIds: [],
						idempotencyKey: "",
						needs: [],
						forActor: "",
						claim: true,
						leaseSeconds: 7200,
						identity,
						nowMs: now,
					});
				} catch (err) {
					tooLongErr = err instanceof Error ? err.message : String(err);
					tooLongSuggestion = (err as { suggestion?: string })?.suggestion ?? "";
				}
				try {
					board.createTask({
						project: "chunk-proj",
						re: 0,
						text: "short lease",
						labels: {},
						attachmentIds: [],
						idempotencyKey: "",
						needs: [],
						forActor: "",
						claim: true,
						leaseSeconds: 10,
						identity,
						nowMs: now,
					});
				} catch (err) {
					tooShortErr = err instanceof Error ? err.message : String(err);
				}

				return {
					expectedOrder: [idChunk2First, idChunk1First, idChunk2Second, idChunk1Second],
					allUnresolvedIds: allUnresolved.map((u) => u.review.id),
					allUnresolvedAcceptedLens: allUnresolved.map((u) => u.accepted.length),
					allUnresolvedOpenLens: allUnresolved.map((u) => u.open.length),
					topTwoIds: topTwo.map((u) => u.review.id),
					actorCount: listedActors.actors.length,
					firstHandle: listedActors.actors[0]?.handle ?? "",
					lastHandle: listedActors.actors[listedActors.actors.length - 1]?.handle ?? "",
					actorsSorted: listedActors.actors.every(
						(a, i) => i === 0 || a.handle > listedActors.actors[i - 1]!.handle,
					),
					tooLongErr,
					tooLongSuggestion,
					tooShortErr,
				};
			},
		);

		expect(res.allUnresolvedIds).toEqual(res.expectedOrder);
		expect(res.allUnresolvedAcceptedLens).toEqual([0, 1, 0, 0]);
		expect(res.allUnresolvedOpenLens).toEqual([1, 0, 1, 1]);
		expect(res.topTwoIds).toEqual(res.expectedOrder.slice(0, 2));
		expect(res.actorCount).toBe(100);
		expect(res.firstHandle).toBe("h-000");
		expect(res.lastHandle).toBe("h-099");
		expect(res.actorsSorted).toBe(true);
		expect(res.tooLongErr).toContain("30s–1h, got 7200s");
		expect(res.tooLongSuggestion).toContain("--lease 1h");
		expect(res.tooShortErr).toContain("30s–1h, got 10s");
	});

	it("BoardStore.listActors(projectId) and listTasks(projectId, includeAll) read bounded rows without heap scans or temp sorts", async () => {
		const stub = (env as unknown as ControllerEnv).CONTROLLER.getByName(
			`board-idx-reads-${crypto.randomUUID().slice(0, 6)}`,
		);
		const res = await runInDurableObject(stub, (instance, state) => {
			const store = (instance as unknown as { store: ControllerStore }).store;
			const board = new BoardStore(state.storage, store.projects);
			const now = 1_798_000_000_000;
			const stamp = create(StampSchema, { at: BigInt(now), host: "test" });
			store.projects.add("p-idx", [], stamp);
			store.projects.add("p-other", [], stamp);
			const pIdx = store.projects.idByName("p-idx");

			const makeIdentity = (id: string, handle: string) => ({
				isAdmin: false,
				actor: create(BoardActorSchema, { id, handle, name: handle, kind: BoardActorKind.AGENT }),
				author: create(BoardAuthorSchema, {
					actor: id,
					principal: id,
					profile: handle,
					sessionId: "",
				}),
				principalId: id,
				sessionId: "",
			});
			const actorA = makeIdentity("a:alpha", "alpha");
			const actorB = makeIdentity("a:beta", "beta");

			// Seed 250 completed tasks + 250 non-task posts in p-idx and noise in p-other.
			const taskIds: number[] = [];
			for (let i = 0; i < 250; i++) {
				const created = board.createTask({
					project: "p-idx",
					re: 0,
					text: `task ${i}`,
					labels: {},
					attachmentIds: [],
					idempotencyKey: "",
					needs: [],
					forActor: "",
					claim: false,
					leaseSeconds: 600,
					identity: actorA,
					nowMs: now + i * 10,
				});
				taskIds.push(Number(created.task.id));
				board.postMessage({
					project: "p-idx",
					re: 0,
					text: `note ${i}`,
					labels: {},
					attachmentIds: [],
					idempotencyKey: "",
					afterId: 0,
					identity: actorA,
					nowMs: now + i * 10 + 1,
				});
				board.postMessage({
					project: "p-other",
					re: 0,
					text: `other ${i}`,
					labels: {},
					attachmentIds: [],
					idempotencyKey: "",
					afterId: 0,
					identity: actorB,
					nowMs: now + i * 10 + 2,
				});
			}

			const measureReads = <T>(fn: () => T): { rowsRead: number; out: T } => {
				const sql = state.storage.sql;
				const origExec = sql.exec.bind(sql);
				const cursors: SqlStorageCursor<Record<string, SqlStorageValue>>[] = [];
				sql.exec = ((query: string, ...bindings: unknown[]) => {
					const c = origExec(query, ...bindings);
					cursors.push(c);
					return c;
				}) as typeof sql.exec;
				try {
					const out = fn();
					return { rowsRead: cursors.reduce((n, c) => n + c.rowsRead, 0), out };
				} finally {
					sql.exec = origExec;
				}
			};

			const actorsMeasured = measureReads(() => board.listActors(pIdx, []));
			const allByIdMeasured = measureReads(() =>
				board.listTasks(
					{
						projectId: pIdx,
						states: [],
						includeAll: true,
						labels: [],
						by: "",
						owner: "",
						forActor: "",
						needs: 0,
						after: 0,
						limit: 10,
						latest: false,
					},
					now + 10_000,
				),
			);
			const allLatestMeasured = measureReads(() =>
				board.listTasks(
					{
						projectId: pIdx,
						states: [],
						includeAll: true,
						labels: [],
						by: "",
						owner: "",
						forActor: "",
						needs: 0,
						after: 0,
						limit: 10,
						latest: true,
					},
					now + 10_000,
				),
			);

			return {
				actorHandles: actorsMeasured.out.actors.map((a) => a.handle),
				actorsRowsRead: actorsMeasured.rowsRead,
				allByIdIds: allByIdMeasured.out.tasks.map((t) => Number(t.message!.id)),
				allByIdRowsRead: allByIdMeasured.rowsRead,
				allLatestIds: allLatestMeasured.out.tasks.map((t) => Number(t.message!.id)),
				allLatestRowsRead: allLatestMeasured.rowsRead,
				firstTenTaskIds: taskIds.slice(0, 10),
				lastTenTaskIds: taskIds.slice(-10),
			};
		});

		expect(res.actorHandles).toEqual(["alpha"]);
		// 2 actors + 1 covering index probe each + cursor lookup << 750 messages.
		expect(res.actorsRowsRead).toBeLessThan(20);
		expect(res.allByIdIds).toEqual(res.firstTenTaskIds);
		expect(res.allByIdRowsRead).toBeLessThan(35);
		expect(res.allLatestIds).toEqual(res.lastTenTaskIds);
		expect(res.allLatestRowsRead).toBeLessThan(35);
	});

	it("ReviewStore.list streams newest-first via covering indexes, strips instructions/reports, and enforces maxBytes", async () => {
		const res = await runInDurableObject(
			(env as unknown as ControllerEnv).CONTROLLER.getByName("reviews-list-index-test"),
			(instance, state) => {
				const store = (instance as unknown as { store: ControllerStore }).store;
				const baseNow = 1_750_000_000_000;
				const stamp = (offset: number) =>
					create(StampSchema, { at: BigInt(baseNow + offset), session: "rev-bench", host: "h" });
				store.projects.add("rev-proj-a", [], stamp(0));
				store.projects.add("rev-proj-b", [], stamp(1));

				const bigInstructions = "I".repeat(3000);
				const bigReport = "R".repeat(4000);
				const createdA: number[] = [];
				const createdAllOpen: number[] = [];
				for (let i = 0; i < 200; i++) {
					const proj = i % 2 === 0 ? "rev-proj-a" : "rev-proj-b";
					const revState =
						i % 3 === 0
							? ReviewState.DONE
							: i % 3 === 1
								? ReviewState.CLOSED
								: ReviewState.IN_PROGRESS;
					const added = store.reviews.add(
						proj,
						create(ReviewSchema, {
							title: `review-${i}`,
							state: revState,
							instructions: bigInstructions,
							report: bigReport,
							requested: stamp(100 + i * 10),
							reviewers: [
								create(ReviewerSchema, {
									id: 1,
									model: "test-model",
									state: ReviewerState.DONE,
									report: bigReport,
								}),
							],
						}),
					);
					if (proj === "rev-proj-a") createdA.push(added.id);
					if (revState === ReviewState.DONE || revState === ReviewState.IN_PROGRESS) {
						createdAllOpen.push(added.id);
					}
				}

				const measureReads = <T>(fn: () => T): { rowsRead: number; out: T } => {
					const sql = state.storage.sql;
					const origExec = sql.exec.bind(sql);
					const cursors: SqlStorageCursor<Record<string, SqlStorageValue>>[] = [];
					sql.exec = ((q: string, ...args: unknown[]) => {
						const c = origExec(q, ...args);
						cursors.push(c);
						return c;
					}) as typeof sql.exec;
					try {
						const out = fn();
						return { rowsRead: cursors.reduce((n, c) => n + c.rowsRead, 0), out };
					} finally {
						sql.exec = origExec;
					}
				};

				const top5Project = measureReads(() => store.reviews.list("rev-proj-a", [], 5));
				const top8MultiState = measureReads(() =>
					store.reviews.list("", [ReviewState.DONE, ReviewState.IN_PROGRESS], 8),
				);
				const capped = store.reviews.list("", [], 0, { maxBytes: 4000 });
				const fullOne = store.reviews.get(createdA[createdA.length - 1]!, true);

				return {
					top5Ids: top5Project.out.map((r) => r.id),
					wantTop5A: createdA.slice(-5).reverse(),
					top5RowsRead: top5Project.rowsRead,
					top5Stripped: top5Project.out.every(
						(r) =>
							r.report === "" &&
							r.instructions === "" &&
							r.reviewers.every((rv) => rv.report === ""),
					),
					top8Ids: top8MultiState.out.map((r) => r.id),
					wantTop8Open: createdAllOpen.slice(-8).reverse(),
					top8RowsRead: top8MultiState.rowsRead,
					cappedCount: capped.length,
					cappedNewestId: capped[0]?.id,
					fullInstructionsLen: fullOne.instructions.length,
					fullReportLen: fullOne.reviewers[0]?.report.length ?? 0,
				};
			},
		);

		expect(res.top5Ids).toEqual(res.wantTop5A);
		expect(res.top5Stripped).toBe(true);
		// O(limit): 5 index rows + 5 hydrated rows + project/count batch probes << 200 reviews.
		expect(res.top5RowsRead).toBeLessThan(60);
		expect(res.top8Ids).toEqual(res.wantTop8Open);
		expect(res.top8RowsRead).toBeLessThan(100);
		// maxBytes=4000 caps well below 200 reviews while returning at least 1 newest review.
		expect(res.cappedCount).toBeGreaterThanOrEqual(1);
		expect(res.cappedCount).toBeLessThan(15);
		expect(res.fullInstructionsLen).toBe(3000);
		expect(res.fullReportLen).toBe(4000);
	});
});
