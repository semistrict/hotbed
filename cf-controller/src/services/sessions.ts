import type { ServiceImpl } from "@connectrpc/connect";
import { create } from "@bufbuild/protobuf";
import {
	CallGrouping,
	CallOutcome,
	CommandUpdate_What,
	GetSessionResponseSchema,
	ListCallsResponseSchema,
	ListSessionsResponseSchema,
	QuestionUpdate_What,
	RecordCallsResponseSchema,
	ReviewUpdate_What,
	SearchSessionsResponseSchema,
	SessionEventsSchema,
	SessionService,
	WorkspaceState,
	WorkspaceUpdate_What,
	type Command,
	type ListCallsRequest,
	type Session,
	type SessionEvent,
	type SessionEvents,
	type SummarizeCallsRequest,
	type Workspace,
} from "../gen/hotbed/v1/hotbed_pb.ts";
import { getCaller } from "../connect-adapter.ts";
import { parseSinceMs } from "../durations.ts";
import { listedProject, sessionProject } from "../project-scope.ts";
import {
	MAX_WAIT_MS,
	STREAM_KEEPALIVE_MS,
	effectiveSessionIdleMs,
	hydrateCommandView,
	hydrateWorkspaceView,
	validateT3CodeThread,
	validateT3CodeThreadId,
	type ControllerContext,
} from "../context.ts";
import type { T3CodeThread } from "../store/sessions.ts";
import {
	benchCommandCompletedReminder,
	MEMORY_FAILURE_REMINDER,
	MEMORY_FEEDBACK_REMINDER,
	MEMORY_SESSION_END_REMINDER,
	persistentAgentSessionEndReminder,
	sessionStartReminder,
	UNRESOLVED_REVIEWS_SHOWN,
	unresolvedReviewsReminder,
} from "../reminders.ts";
import { ErrorCode, codeOf, hotbedError } from "../errors.ts";
import { waitAtMost } from "../waits.ts";
import { canonicalRemote } from "../gitops.ts";
import { generatePetname } from "../ids.ts";
import { isCommandLive } from "../wakeups.ts";

/** How many of a T3 Code thread's sessions the reviews reminder follows the thread across. */
const THREAD_SESSIONS = 20;

/** Reminders joined one after another, leaving out the absent; undefined when none is left. */
function joinReminders(...parts: (string | undefined)[]): string | undefined {
	const present = parts.filter((p): p is string => Boolean(p));
	return present.length > 0 ? present.join("\n\n") : undefined;
}

const SESSION_NAME_RE = /^[a-z][a-z0-9]*(-[a-z0-9]+)+$/;
const DEFAULT_SESSION_SEARCH_LIMIT = 50;
const DEFAULT_CALLS_LISTED = 50;
const MAX_CALLS_LISTED = 1000;
const DAY_MS = 24 * 3600_000;
/** The range of a priority, a command's as a session's (the worker's minPriority and maxPriority). */
const MAX_PRIORITY = 100;

function pollMemoryReminder(events: SessionEvent[]): string | undefined {
	let sawFailure = false;
	let sawFeedback = false;
	for (const ev of events) {
		switch (ev.event.case) {
			case "command": {
				const c = ev.event.value;
				if (
					(c.what === CommandUpdate_What.EXITED && c.exitCode !== 0) ||
					c.what === CommandUpdate_What.CANCELLED ||
					c.what === CommandUpdate_What.ISOLATION_LOST
				) {
					sawFailure = true;
				}
				break;
			}
			case "workspace":
				if (ev.event.value.what === WorkspaceUpdate_What.FAILED) sawFailure = true;
				break;
			case "question":
				if (ev.event.value.what === QuestionUpdate_What.ANSWERED) sawFeedback = true;
				break;
			case "review": {
				const w = ev.event.value.what;
				if (w === ReviewUpdate_What.FAILED) sawFailure = true;
				else if (w === ReviewUpdate_What.FINISHED || w === ReviewUpdate_What.RESPONDED) {
					sawFeedback = true;
				}
				break;
			}
		}
	}
	if (sawFailure) return MEMORY_FAILURE_REMINDER;
	if (sawFeedback) return MEMORY_FEEDBACK_REMINDER;
	return undefined;
}

function pollBenchReminder(ctrl: ControllerContext, events: SessionEvent[]): string | undefined {
	const seen = new Set<string>();
	const ids: string[] = [];
	for (const ev of events) {
		if (ev.event.case !== "command") continue;
		const c = ev.event.value;
		if (c.what !== CommandUpdate_What.EXITED || c.exitCode !== 0 || !c.commandId) continue;
		if (seen.has(c.commandId)) continue;
		seen.add(c.commandId);
		const live = ctrl.store.commands.view(c.commandId);
		const isBench = live
			? live.cmd.bench
			: (ctrl.store.commands.finished(c.commandId)?.bench ?? false);
		if (isBench) {
			ids.push(c.commandId);
		}
	}
	return benchCommandCompletedReminder(ids);
}

export function createSessionService(ctrl: ControllerContext): ServiceImpl<typeof SessionService> {
	/**
	 * The reminder of done reviews this session, or another session of its
	 * T3 Code thread, requested and has yet to finish with.
	 */
	function unresolvedReviews(sessionId: string, t3codeThreadId: string): string | undefined {
		const ids = [sessionId, ...ctrl.store.sessions.idsInThread(t3codeThreadId, THREAD_SESSIONS)];
		return unresolvedReviewsReminder(
			ctrl.store.reviews.unresolvedFor(ids, UNRESOLVED_REVIEWS_SHOWN),
		);
	}

	/** The calls a request means; `windowMs` is how far back when it does not say. */
	function callFilter(req: ListCallsRequest | SummarizeCallsRequest, windowMs: number) {
		if (req.bySession) ctrl.store.sessions.get(req.bySession);
		// A session named is of one project, whichever it is.
		const anyProject = req.bySession && req.scope.case !== "project";
		return {
			project: anyProject ? "" : listedProject(ctrl, req),
			session: req.bySession,
			command: req.command.trim(),
			sinceMs: parseSinceMs(req.since, ctrl.now(), windowMs),
		};
	}

	async function resumeSession(
		id: string,
		project: string,
		t3codeThread: T3CodeThread,
		model: string,
	): Promise<Session> {
		return ctrl.withSessionLock(id, () => {
			const sess = ctrl.store.sessions.get(id);
			if (project && project !== sess.project) {
				throw hotbedError(
					ErrorCode.Conflict,
					`session ${sess.id} works on project ${sess.project}, not ${project}`,
				).withSuggestion("resume it without naming a project, or start another session");
			}
			ctrl.store.sessions.adoptT3CodeThread(sess.id, t3codeThread);
			if (model && !sess.model) {
				ctrl.store.sessions.setModelIfEmpty(sess.id, model);
			}
			if (sess.endedAt !== undefined) {
				ctrl.store.sessions.resume(sess.id, ctrl.now());
				ctrl.sessionWakes.wake(sess.id);
			}
			return ctrl.store.sessions.live(sess.id, ctrl.now());
		});
	}

	function sessionState(id: string, after: bigint): { res: SessionEvents; hasMore: boolean } {
		const sess = ctrl.store.sessions.get(id);
		const { events, hasMore } = ctrl.store.sessions.eventsPageAfter(id, after);
		const cursor = events.length > 0 ? events[events.length - 1].seq : after;
		const live = ctrl.store.nodeState.liveCommandCountForSession(id);
		return {
			res: create(SessionEventsSchema, {
				events,
				cursor,
				live,
				ended: sess.endedAt !== undefined,
				endReason: sess.endReason,
			}),
			hasMore,
		};
	}

	return {
		async startSession(req, ctx) {
			const caller = getCaller(ctx.values);
			const agent = req.agent || caller.hostname;
			const t3codeThread = validateT3CodeThread(req.t3codeThreadId, req.t3codeThreadUrl);
			const model = req.model.trim();

			if (req.id && (!SESSION_NAME_RE.test(req.id) || req.id.length > 48)) {
				throw hotbedError(
					ErrorCode.InvalidArgs,
					`session name "${req.id}" must look like adjective-noun: lowercase words joined by dashes`,
				);
			}
			if (req.resume && !req.id) {
				throw hotbedError(ErrorCode.InvalidArgs, "say which session to resume");
			}
			if (req.id && ctrl.store.sessions.tryGet(req.id)) {
				if (!req.resume) {
					throw hotbedError(ErrorCode.Conflict, `a session called ${req.id} exists`).withSuggestion(
						"pick another name, or leave it out for a random one",
					);
				}
				const resumed = await resumeSession(req.id, req.project, t3codeThread, model);
				const proj = ctrl.store.projects.get(resumed.project);
				if (req.repoFiles) {
					const remote =
						canonicalRemote(req.remote) || (proj.repos.length === 1 ? proj.repos[0] : "");
					if (remote) {
						ctrl.store.projects.updateRepoFingerprint({ remote }, req.repoFiles);
					}
				}
				const selfAgent = resumed.t3codeThreadId
					? ctrl.store.agents.findActiveByT3CodeThread(resumed.t3codeThreadId)
					: null;
				resumed.reminder = joinReminders(
					sessionStartReminder(proj, selfAgent?.slug),
					unresolvedReviews(resumed.id, resumed.t3codeThreadId),
				);
				if (!req.omitMemories) {
					resumed.memories = ctrl.store.memories.briefing(resumed.project, selfAgent?.id ?? 0);
				}
				if (!req.omitSkills) {
					resumed.skills = ctrl.store.skills.briefing(resumed.project);
				}
				if (!req.omitAgents) {
					resumed.agents = ctrl.store.agents.briefing(resumed.t3codeThreadId);
				}
				return resumed;
			}

			const { project } = sessionProject(ctrl, caller, req.project, canonicalRemote(req.remote));
			if (req.repoFiles) {
				const remote =
					canonicalRemote(req.remote) || (project.repos.length === 1 ? project.repos[0] : "");
				if (remote) {
					ctrl.store.projects.updateRepoFingerprint({ remote }, req.repoFiles);
				}
			}
			let sess: Session | null = null;
			if (req.id) {
				sess = ctrl.store.sessions.start(
					req.id,
					agent,
					project.name,
					t3codeThread,
					ctrl.now(),
					model,
				);
			} else {
				for (let i = 0; i < 20; i++) {
					try {
						sess = ctrl.store.sessions.start(
							generatePetname(),
							agent,
							project.name,
							t3codeThread,
							ctrl.now(),
							model,
						);
						break;
					} catch (err) {
						if (codeOf(err) !== ErrorCode.Conflict) throw err;
					}
				}
				if (!sess) {
					throw hotbedError(ErrorCode.Conflict, "could not find a free session name");
				}
			}
			const selfAgent = sess.t3codeThreadId
				? ctrl.store.agents.findActiveByT3CodeThread(sess.t3codeThreadId)
				: null;
			sess.reminder = joinReminders(
				sessionStartReminder(project, selfAgent?.slug),
				unresolvedReviews(sess.id, sess.t3codeThreadId),
			);
			if (!req.omitMemories) {
				sess.memories = ctrl.store.memories.briefing(project.name, selfAgent?.id ?? 0);
			}
			if (!req.omitSkills) {
				sess.skills = ctrl.store.skills.briefing(project.name);
			}
			if (!req.omitAgents) {
				sess.agents = ctrl.store.agents.briefing(sess.t3codeThreadId);
			}
			return sess;
		},

		async getSession(req) {
			let id = req.id.trim();
			const tid = validateT3CodeThreadId(req.t3codeThreadId);
			if (id && tid) {
				throw hotbedError(ErrorCode.InvalidArgs, "give either id or t3code_thread_id, not both");
			}
			if (!id && !tid) {
				throw hotbedError(ErrorCode.InvalidArgs, "session id or t3code_thread_id is required");
			}
			let sess: Session;
			if (tid) {
				const { sessions } = ctrl.store.sessions.searchByT3CodeThread(tid, "", false, 1);
				if (sessions.length === 0) {
					throw hotbedError(
						ErrorCode.NotFound,
						`no session for T3 Code thread ${tid}`,
					).withSuggestion("start one with hotbed session start");
				}
				sess = sessions[0];
				id = sess.id;
			} else {
				sess = ctrl.store.sessions.get(id);
			}

			const nvs = ctrl.readonlyViews();
			const nodeHosts: Record<string, string> = {};
			const wsTargetNodes = new Set<string>();
			const cmdTargetNodes = new Set<string>();
			for (const sw of sess.workspaces) {
				if (sw.releasedAt === undefined) {
					wsTargetNodes.add(sw.nodeId);
					cmdTargetNodes.add(sw.nodeId);
				}
			}
			for (const nv of nvs) {
				nodeHosts[nv.node.id] = nv.node.hostname;
				for (const ws of nv.workspaces) {
					if (ws.sessionId === id && ws.state !== WorkspaceState.RELEASED) {
						wsTargetNodes.add(nv.node.id);
						cmdTargetNodes.add(nv.node.id);
					}
				}
				for (const c of nv.commands) {
					if (c.sessionId === id && c.kind !== "freshen" && isCommandLive(c.state)) {
						cmdTargetNodes.add(nv.node.id);
					}
				}
			}

			// A workspace still being created when the nodes are asked may be
			// missing from their answer and made by the time it arrives: only
			// one made before the question can be judged by it.
			const creatingBefore = ctrl.creatingWorkspacesSet();
			const [liveCmds, liveWSByNode] = await Promise.all([
				cmdTargetNodes.size > 0
					? ctrl.liveNodeCommands(nvs, cmdTargetNodes, id)
					: Promise.resolve(new Map<string, Command[]>()),
				wsTargetNodes.size > 0
					? ctrl.liveNodeWorkspaces(nvs, wsTargetNodes)
					: Promise.resolve(new Map<string, Workspace[]>()),
			]);

			let reconciled = false;
			for (const sw of sess.workspaces) {
				if (sw.releasedAt !== undefined || creatingBefore.has(sw.id) || ctrl.creatingWS.has(sw.id))
					continue;
				const nodeWS = liveWSByNode.get(sw.nodeId);
				if (!nodeWS) continue;
				const found = nodeWS.find((ws) => ws.id === sw.id);
				if (!found) {
					ctrl.store.workspaces.reconcileMissing(
						sw.id,
						ctrl.now(),
						`its node ${nodeHosts[sw.nodeId] || sw.nodeId} no longer has it (session ${id} status)`,
					);
					reconciled = true;
				} else if (found.state === WorkspaceState.RELEASED) {
					ctrl.store.workspaces.release(sw.id, ctrl.now(), "its node reported it released");
					reconciled = true;
				}
			}
			if (reconciled) {
				sess = ctrl.store.sessions.get(id);
			}

			const releasedWS = new Set(
				sess.workspaces.filter((sw) => sw.releasedAt !== undefined).map((sw) => sw.id),
			);
			const wsList: Workspace[] = [];
			const cmdList: Command[] = [];
			for (const nv of nvs) {
				const liveWss = liveWSByNode.get(nv.node.id);
				const wss = liveWss ?? nv.workspaces;
				for (const ws of wss) {
					if (
						ws.state !== WorkspaceState.RELEASED &&
						!releasedWS.has(ws.id) &&
						ws.sessionId === id
					) {
						if (liveWss) {
							if (!ws.project) ws.project = sess.project;
							wsList.push(ws);
						} else {
							wsList.push(hydrateWorkspaceView(ws, nv, sess.project || ws.project));
						}
					}
				}
				const liveNodeCmds = liveCmds.get(nv.node.id);
				const cmds = liveNodeCmds ?? nv.commands;
				for (const c of cmds) {
					if (c.kind !== "freshen" && c.sessionId === id) {
						cmdList.push(liveNodeCmds ? c : hydrateCommandView(c, nv, sess.project || c.project));
					}
				}
			}
			wsList.sort((a, b) => Number(a.createdAt - b.createdAt));
			cmdList.sort((a, b) => {
				if (a.queuedAt !== b.queuedAt) return a.queuedAt < b.queuedAt ? -1 : 1;
				return a.id < b.id ? -1 : a.id > b.id ? 1 : 0;
			});

			const effectiveIdle = effectiveSessionIdleMs({
				baseIdleMs: ctrl.sessionIdleMs(),
				lastActiveAtMs: Number(sess.lastActiveAt),
				workspaces: wsList,
				commands: cmdList,
			});

			return create(GetSessionResponseSchema, {
				session: sess,
				workspaces: wsList,
				commands: cmdList,
				now: BigInt(ctrl.now()),
				idleTimeoutSeconds: BigInt(Math.round(effectiveIdle / 1000)),
				nodeHosts,
			});
		},

		listSessions(req) {
			const tid = validateT3CodeThreadId(req.t3codeThreadId);
			let project = "";
			if (
				!tid ||
				req.scope.case === "allProjects" ||
				req.scope.case === "project" ||
				req.sessionId ||
				req.remote
			) {
				project = listedProject(ctrl, req);
			}
			const since = req.ended ? ctrl.now() - 24 * 3600_000 : ctrl.now() + 1;
			return create(ListSessionsResponseSchema, {
				sessions: ctrl.store.sessions.recent(since, project, tid),
			});
		},

		searchSessions(req) {
			const tid = validateT3CodeThreadId(req.t3codeThreadId);
			if (!tid) {
				throw hotbedError(ErrorCode.InvalidArgs, "t3code_thread_id is required").withSuggestion(
					"pass a T3 Code thread ID: hotbed session search THREAD_ID",
				);
			}
			let project = req.project.trim();
			if (project) project = ctrl.store.projects.get(project).name;
			let limit = DEFAULT_SESSION_SEARCH_LIMIT;
			if (req.limit !== undefined) {
				if (req.limit < 0) {
					throw hotbedError(ErrorCode.InvalidArgs, "limit must be non-negative");
				}
				limit = req.limit;
			}
			const { sessions, total } = ctrl.store.sessions.searchByT3CodeThread(
				tid,
				project,
				req.liveOnly,
				limit,
			);
			return create(SearchSessionsResponseSchema, {
				sessions,
				more: Math.max(0, total - sessions.length),
			});
		},

		recordCalls(req) {
			for (const c of req.calls) {
				if (!c.id || !c.sessionId || c.startedAt <= 0n || !c.outcome) {
					throw hotbedError(
						ErrorCode.InvalidArgs,
						"a call needs an id, a session, when it started and how it ended",
					);
				}
			}
			ctrl.store.calls.add(req.calls);
			return create(RecordCallsResponseSchema);
		},

		listCalls(req) {
			if (req.limit < 0) throw hotbedError(ErrorCode.InvalidArgs, "limit must be non-negative");
			return create(
				ListCallsResponseSchema,
				ctrl.store.calls.list(
					{ ...callFilter(req, DAY_MS), outcome: req.outcome },
					Math.min(req.limit || DEFAULT_CALLS_LISTED, MAX_CALLS_LISTED),
				),
			);
		},

		summarizeCalls(req) {
			const by = req.by || CallGrouping.COMMAND;
			// Only a call that ended in an error has one to be counted by.
			const outcome = by === CallGrouping.ERROR ? CallOutcome.ERROR : CallOutcome.UNSPECIFIED;
			return ctrl.store.calls.summarize({ ...callFilter(req, 7 * DAY_MS), outcome }, by);
		},

		async endSession(req) {
			const sess = await ctrl.endSession(req.id, "ended by its agent", true);
			const selfAgent = sess.t3codeThreadId
				? ctrl.store.agents.findActiveByT3CodeThread(sess.t3codeThreadId)
				: null;
			sess.reminder = selfAgent
				? persistentAgentSessionEndReminder(selfAgent.slug)
				: MEMORY_SESSION_END_REMINDER;
			return sess;
		},

		async setSessionPriority(req) {
			if (Math.abs(req.priority) > MAX_PRIORITY) {
				throw hotbedError(
					ErrorCode.InvalidArgs,
					`priority ${req.priority} out of range [-${MAX_PRIORITY}, ${MAX_PRIORITY}]`,
				).withSuggestion(
					"pass low (-10), normal (0), high (10), urgent (20), or an integer from -100 to 100",
				);
			}
			return ctrl.withSessionLock(req.id, () => {
				const sess = ctrl.store.sessions.live(req.id, ctrl.now());
				const approval = req.approval.trim();
				// Back up to 0 is no one's place but its own.
				if (req.priority > Math.max(sess.priority, 0) && !approval) {
					throw hotbedError(
						ErrorCode.InvalidArgs,
						`raising session ${sess.id}'s priority puts its work ahead of everyone else's, which takes the user's approval`,
					).withSuggestion(
						"ask the user and wait for their yes; then say how they approved it, in their words: hotbed session priority LEVEL --approved 'THEIR WORDS'",
					);
				}
				ctrl.store.sessions.setPriority(
					sess.id,
					req.priority,
					req.priority > 0 ? approval || sess.priorityApproval : "",
				);
				ctrl.capacityWaiters.remember();
				// Runs that wait at the controller go by it at once, workers from
				// their next heartbeat.
				ctrl.capacityChanges.wake("*");
				ctrl.onSessionPriorityChangedFn?.(sess.id, req.priority);
				return ctrl.store.sessions.get(sess.id);
			});
		},

		async *watchSession(req, ctx) {
			ctrl.store.sessions.live(req.sessionId, ctrl.now());
			const waitMs =
				req.timeoutSeconds > 0 && req.timeoutSeconds * 1000 < MAX_WAIT_MS
					? req.timeoutSeconds * 1000
					: MAX_WAIT_MS;
			const deadline = Date.now() + waitMs;
			let after = req.after;
			// When it last sent the session: with nothing new for
			// STREAM_KEEPALIVE_MS, it sends it again as it stands, so its
			// client can tell a quiet watch from one a deploy cut off.
			let sentAt = 0;

			while (!ctx.signal.aborted) {
				const waiter = ctrl.sessionWakes.wait(req.sessionId);
				try {
					const { res, hasMore } = sessionState(req.sessionId, after);
					if (res.events.length > 0 || res.ended || Date.now() - sentAt >= STREAM_KEEPALIVE_MS) {
						yield res;
						sentAt = Date.now();
						after = res.cursor;
					}
					if (hasMore) continue;
					if (res.ended) return;
					const remaining = deadline - Date.now();
					if (remaining <= 0) return;
					await waitAtMost(
						waiter.promise,
						Math.min(remaining, sentAt + STREAM_KEEPALIVE_MS - Date.now()),
						ctx.signal,
					);
				} finally {
					waiter.cancel();
				}
			}
		},

		async poll(req, ctx) {
			if (!req.sessionId) {
				throw hotbedError(
					ErrorCode.InvalidArgs,
					"name the session to poll: its events are what happened to its commands, questions and reviews",
				).withSuggestion("pass -s SESSION, set HOTBED_SESSION, or run `hotbed session start`");
			}
			const polled = ctrl.store.sessions.live(req.sessionId, ctrl.now());
			// Read when the poll answers, not while it waits: a review settled
			// meanwhile drops out.
			const reviewsDue = () => unresolvedReviews(polled.id, polled.t3codeThreadId);
			const waitMs =
				req.timeoutSeconds > 0 && req.timeoutSeconds * 1000 < MAX_WAIT_MS
					? req.timeoutSeconds * 1000
					: MAX_WAIT_MS;
			const deadline = Date.now() + waitMs;

			while (!ctx.signal.aborted) {
				const waiter = ctrl.sessionWakes.wait(req.sessionId);
				try {
					const { res } = sessionState(req.sessionId, req.after);
					if (res.events.length > 0 || res.ended || deadline - Date.now() <= 0) {
						res.reminder = joinReminders(
							pollBenchReminder(ctrl, res.events),
							pollMemoryReminder(res.events),
							reviewsDue(),
						);
						return res;
					}
					const remaining = deadline - Date.now();
					await waitAtMost(waiter.promise, remaining, ctx.signal);
				} finally {
					waiter.cancel();
				}
			}
			const { res: finalRes } = sessionState(req.sessionId, req.after);
			finalRes.reminder = joinReminders(
				pollBenchReminder(ctrl, finalRes.events),
				pollMemoryReminder(finalRes.events),
				reviewsDue(),
			);
			return finalRes;
		},
	};
}
