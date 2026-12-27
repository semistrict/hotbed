import type { ServiceImpl } from "@connectrpc/connect";
import { create } from "@bufbuild/protobuf";
import {
	AgentBridgeNoticeSchema,
	AgentBridgeTargetSchema,
	AgentMessageBridgeNoticeSchema,
	AgentMessageUpdateSchema,
	AgentService,
	ListAgentMessagesResponseSchema,
	ListAgentsResponseSchema,
	PersistentAgentState,
	SendAgentMessageResponseSchema,
	SessionEventSchema,
	type AgentBridgeNotice,
	type PersistentAgent,
	type PersistentAgentMessage,
} from "../gen/hotbed/v1/hotbed_pb.ts";
import { extractMentions } from "../board/mentions.ts";
import { getCaller } from "../connect-adapter.ts";
import { validateT3CodeThread, type ControllerContext } from "../context.ts";
import { ErrorCode, hotbedError } from "../errors.ts";
import { canonicalRemote } from "../gitops.ts";
import { toAgentIndexEntry } from "../store/agents.ts";
import { sessionEndedError } from "../store/index.ts";
import { checkRevision } from "./project-items.ts";

const SLUG_RE = /^[a-z0-9][a-z0-9-]{0,63}$/;
const MAX_NAME_RUNES = 80;
const MAX_DESCRIPTION_RUNES = 1_000;
const MAX_AVATAR_SEED_RUNES = 128;
const MAX_MESSAGE_BYTES = 64 * 1024;

function validateName(raw: string): string {
	const name = raw.trim();
	if (!name) {
		throw hotbedError(ErrorCode.InvalidArgs, "agent --name is required").withSuggestion(
			'pass --name "Storage Expert"',
		);
	}
	const runes = Array.from(name).length;
	if (runes > MAX_NAME_RUNES) {
		throw hotbedError(
			ErrorCode.InvalidArgs,
			`agent name is ${runes} characters (max ${MAX_NAME_RUNES})`,
		);
	}
	return name;
}

function validateDescription(raw: string): string {
	const description = raw.trim();
	if (!description) {
		throw hotbedError(
			ErrorCode.InvalidArgs,
			"agent --description is required (say what this agent owns and when to contact it)",
		).withSuggestion('pass --description "..."');
	}
	const runes = Array.from(description).length;
	if (runes > MAX_DESCRIPTION_RUNES) {
		throw hotbedError(
			ErrorCode.InvalidArgs,
			`agent description is ${runes} characters (max ${MAX_DESCRIPTION_RUNES})`,
		);
	}
	return description;
}

function validateSlug(raw: string): string {
	const slug = raw.trim().toLowerCase();
	if (!SLUG_RE.test(slug)) {
		throw hotbedError(
			ErrorCode.InvalidArgs,
			`slug "${raw}" must be lowercase kebab-case (letters, digits, dashes; max 64 chars)`,
		).withSuggestion("e.g. --slug storage-expert");
	}
	return slug;
}

function validateAvatarSeed(raw: string): string {
	const seed = raw.trim();
	const runes = Array.from(seed).length;
	if (runes > MAX_AVATAR_SEED_RUNES) {
		throw hotbedError(
			ErrorCode.InvalidArgs,
			`avatar seed is ${runes} characters (max ${MAX_AVATAR_SEED_RUNES})`,
		);
	}
	return seed;
}

function slugifyName(name: string): string {
	const base = name
		.trim()
		.toLowerCase()
		.replace(/[^a-z0-9]+/g, "-")
		.replace(/^-+|-+$/g, "")
		.slice(0, 56)
		.replace(/-+$/g, "");
	return base || "agent";
}

function checkAgentRevision(a: PersistentAgent, want: bigint): void {
	checkRevision(a.revision, want, `persistent agent #${a.id}`, `hotbed agent show ${a.id}`);
}

function retitleThreadReminder(
	agent: PersistentAgent,
	opts?: { takeover?: boolean; renameOnly?: boolean; agentMemoryCount?: number },
): string {
	const retitle = `Immediately retitle this T3 Code thread to identify itself as this persistent agent: call \`t3_thread_update\` with \`action: "rename"\` and \`title: ${JSON.stringify(agent.name)}\` (omit \`threadId\` for this thread).`;
	if (opts?.renameOnly) {
		return retitle;
	}
	const memoryDirective =
		'Use persistent agent-scoped memory AGGRESSIVELY to persist your domain knowledge, mental models, file/symbol pointers, debugging findings, decisions, and ongoing state across compactions and takeovers: `hotbed memory add --agent self --slug SLUG --summary "when to read" --body "..."` (MCP: `memory_add` with `agent: "self"`).';
	if (opts?.takeover) {
		const parts = [retitle];
		if (opts.agentMemoryCount && opts.agentMemoryCount > 0) {
			parts.push(
				`You have ${opts.agentMemoryCount} saved agent-scoped ${opts.agentMemoryCount === 1 ? "memory" : "memories"} — immediately inspect them with \`hotbed memory ls --agent self\` and read relevant ones with \`hotbed memory get SLUG\`.`,
			);
		}
		if (agent.previousT3codeThreadId) {
			parts.push(
				`To catch up on prior context, inspect previous thread \`${agent.previousT3codeThreadId}\` with \`t3_thread_read\` and check \`hotbed agent messages\`.`,
			);
		}
		parts.push(memoryDirective);
		return parts.join(" ");
	}
	return `${retitle} ${memoryDirective}`;
}

export function createAgentService(ctrl: ControllerContext): ServiceImpl<typeof AgentService> {
	function resolveOptionalProject(opts: {
		global?: boolean;
		project?: string;
		sessionId?: string;
		remote?: string;
	}): string {
		if (opts.global) return "";
		if (opts.project?.trim()) {
			return ctrl.store.projects.get(opts.project.trim()).name;
		}
		if (opts.sessionId) {
			const sess = ctrl.store.sessions.tryGet(opts.sessionId);
			if (sess?.project) return sess.project;
		}
		if (opts.remote) {
			const remote = canonicalRemote(opts.remote);
			if (remote) {
				const holding = ctrl.store.projects.holding(remote);
				if (holding.length === 1) return holding[0].name;
			}
		}
		return "";
	}

	function callerThreadId(explicitThreadId: string, sessionId: string): string {
		const direct = explicitThreadId.trim();
		if (direct) return direct;
		if (sessionId) {
			return ctrl.store.sessions.tryGet(sessionId)?.t3codeThreadId ?? "";
		}
		return "";
	}

	/** Resolve ref ("#12", "12", slug, or t3code_thread_id), or current T3 thread if empty. */
	function resolveRef(
		rawRef: string,
		callerT3ThreadId: string,
		sessionId: string,
		opts?: { activeOnly?: boolean },
	): PersistentAgent {
		const ref = rawRef.trim();
		if (!ref) {
			const tid = callerThreadId(callerT3ThreadId, sessionId);
			if (!tid) {
				throw hotbedError(
					ErrorCode.InvalidArgs,
					"specify an agent ID, slug, or T3 thread ID (or run inside a T3 Code thread that has a persistent identity)",
				).withSuggestion("hotbed agent ls");
			}
			const found = opts?.activeOnly
				? ctrl.store.agents.findActiveByT3CodeThread(tid)
				: ctrl.store.agents.findAnyByT3CodeThread(tid);
			if (!found) {
				throw hotbedError(
					ErrorCode.NotFound,
					`this T3 thread (${tid}) does not have ${opts?.activeOnly ? "an active " : "a "}persistent agent identity`,
				).withSuggestion("hotbed agent set --name ... --description ...");
			}
			return found;
		}

		const bareNum = ref.startsWith("#") ? ref.slice(1) : ref;
		if (/^\d+$/.test(bareNum)) {
			const found = ctrl.store.agents.get(Number(bareNum));
			if (opts?.activeOnly && found.state !== PersistentAgentState.ACTIVE) {
				throw hotbedError(
					ErrorCode.Conflict,
					`persistent agent #${found.id} (${found.slug}) is archived`,
				).withSuggestion(`hotbed agent restore ${found.id}`);
			}
			return found;
		}

		const slugLower = ref.toLowerCase();
		const bySlug = ctrl.store.agents.findAnyBySlug(slugLower);
		if (bySlug) {
			if (opts?.activeOnly && bySlug.state !== PersistentAgentState.ACTIVE) {
				throw hotbedError(
					ErrorCode.Conflict,
					`persistent agent #${bySlug.id} (${bySlug.slug}) is archived`,
				).withSuggestion(`hotbed agent restore ${bySlug.id}`);
			}
			return bySlug;
		}

		const byThread = ctrl.store.agents.findAnyByT3CodeThread(ref);
		if (byThread) {
			if (opts?.activeOnly && byThread.state !== PersistentAgentState.ACTIVE) {
				throw hotbedError(
					ErrorCode.Conflict,
					`persistent agent #${byThread.id} (${byThread.slug}) is archived`,
				).withSuggestion(`hotbed agent restore ${byThread.id}`);
			}
			return byThread;
		}

		throw hotbedError(
			ErrorCode.NotFound,
			`no ${opts?.activeOnly ? "active " : ""}persistent agent matching "${rawRef}"`,
		).withSuggestion("hotbed agent ls");
	}

	function uniqueAutoSlug(name: string): string {
		const base = slugifyName(name);
		if (!ctrl.store.agents.findActiveBySlug(base)) return base;
		for (let i = 2; i < 1000; i++) {
			const cand = `${base}-${i}`;
			if (!ctrl.store.agents.findActiveBySlug(cand)) return cand;
		}
		throw hotbedError(
			ErrorCode.Conflict,
			`could not derive a free slug for "${name}"`,
		).withSuggestion("pass --slug SLUG explicitly");
	}

	type AgentBridgeEvent =
		| "created"
		| "updated"
		| "restored"
		| "archived"
		| "deleted"
		| "taken_over";

	function requireT3Session(opts: {
		sessionId: string;
		t3codeThreadId: string;
		t3codeThreadUrl: string;
	}) {
		const sid = opts.sessionId.trim();
		if (!sid) {
			throw hotbedError(
				ErrorCode.InvalidArgs,
				"persistent agents can only be created or taken over from inside a T3 Code session (name the session making the change)",
			).withSuggestion("run inside T3 Code with an active hotbed session (`hotbed session start`)");
		}
		const sess = ctrl.store.sessions.get(sid);
		if (sess.endedAt !== undefined) {
			throw sessionEndedError(sess.id, sess.endReason);
		}
		const reqTid = opts.t3codeThreadId.trim();
		if (reqTid && sess.t3codeThreadId && reqTid !== sess.t3codeThreadId) {
			throw hotbedError(
				ErrorCode.InvalidArgs,
				`T3CODE_THREAD_ID (${reqTid}) does not match session ${sess.id}'s T3 thread (${sess.t3codeThreadId})`,
			);
		}
		const threadId = reqTid || sess.t3codeThreadId;
		if (!threadId) {
			throw hotbedError(
				ErrorCode.InvalidArgs,
				"persistent agents can only be created or taken over from inside a T3 Code session (missing T3CODE_THREAD_ID)",
			).withSuggestion("run this command from a T3 Code thread");
		}
		const threadUrl = opts.t3codeThreadUrl.trim() || sess.t3codeThreadUrl;
		const t3 = validateT3CodeThread(threadId, threadUrl);
		return { sess, t3 };
	}

	function buildAgentBridgeNotice(
		agent: PersistentAgent,
		event: AgentBridgeEvent,
		opts?: {
			authorThreadId?: string;
			excludeThreadIds?: Set<string>;
			previousName?: string;
			reason?: string;
			overrideThreadId?: string;
			onlyTargets?: Set<string>;
		},
	): AgentBridgeNotice | null {
		if (
			!ctrl.questionBridge ||
			(ctrl.questionBridge.connectedCount() === 0 && !ctrl.store.d7.events.enabled())
		)
			return null;
		const live = ctrl.store.sessions.liveT3Sessions("");
		if (live.length === 0) return null;

		const agentThreadId = opts?.overrideThreadId ?? agent.t3codeThreadId;
		const authorThreadId = opts?.authorThreadId?.trim() ?? "";

		const seen = new Set<string>();
		const targets = [];
		for (const s of live) {
			const tid = s.t3codeThreadId;
			if (!tid || seen.has(tid)) continue;
			if (opts?.onlyTargets && !opts.onlyTargets.has(tid)) continue;
			if (opts?.excludeThreadIds?.has(tid)) continue;
			// Skip notifying the caller thread about its own mutation (it got the RPC response),
			// UNLESS the mutation was triggered from outside (cockpit/another thread) targeting self.
			if (authorThreadId && tid === authorThreadId) continue;
			seen.add(tid);
			targets.push(
				create(AgentBridgeTargetSchema, {
					t3codeThreadId: tid,
					isSelf: Boolean(agentThreadId && tid === agentThreadId),
				}),
			);
		}
		if (targets.length === 0) return null;

		const entry = toAgentIndexEntry(agent);
		if (opts?.overrideThreadId !== undefined) {
			entry.t3codeThreadId = opts.overrideThreadId;
		}
		return create(AgentBridgeNoticeSchema, {
			agent: entry,
			targets,
			event,
			previousName: opts?.previousName ?? "",
			reason: opts?.reason?.trim() ?? "",
		});
	}

	function broadcastAgentChange(
		agent: PersistentAgent,
		event: AgentBridgeEvent,
		opts?: {
			authorThreadId?: string;
			excludeThreadIds?: Set<string>;
			previousName?: string;
			reason?: string;
			overrideThreadId?: string;
			onlyTargets?: Set<string>;
		},
	): void {
		const notice = buildAgentBridgeNotice(agent, event, opts);
		if (notice) ctrl.questionBridge?.broadcastAgent(notice);
	}

	return {
		setAgent(req, ctx) {
			const caller = getCaller(ctx.values);
			if (req.global && req.project.trim()) {
				throw hotbedError(ErrorCode.InvalidArgs, "give either --global or --project, not both");
			}
			const { sess, t3 } = requireT3Session({
				sessionId: req.sessionId,
				t3codeThreadId: req.t3codeThreadId,
				t3codeThreadUrl: req.t3codeThreadUrl,
			});
			const { by } = ctrl.userStamp(caller, sess.id, req.rationale.trim());
			const authorThreadId = t3.id;

			// Upsert if this T3 Code thread already has an active persistent agent identity.
			const existing = ctrl.store.agents.findActiveByT3CodeThread(t3.id);
			if (existing) {
				const prevName = existing.name;
				const updated = ctrl.store.agents.change(existing.id, "edited", by, (a) => {
					if (req.name.trim()) a.name = validateName(req.name);
					if (req.description.trim()) a.description = validateDescription(req.description);
					if (req.slug.trim()) a.slug = validateSlug(req.slug);
					if (req.avatarSeed.trim()) a.avatarSeed = validateAvatarSeed(req.avatarSeed);
					if (req.global) {
						a.project = "";
					} else if (req.project.trim()) {
						a.project = ctrl.store.projects.get(req.project.trim()).name;
					}
					if (t3.url) a.t3codeThreadUrl = t3.url;
					a.sessionId = sess.id;
					a.edited = by;
				});
				broadcastAgentChange(updated, "updated", {
					authorThreadId,
					previousName: prevName,
				});
				updated.reminder = retitleThreadReminder(updated);
				return updated;
			}

			const name = validateName(req.name);
			const description = validateDescription(req.description);
			const slug = req.slug.trim() ? validateSlug(req.slug) : uniqueAutoSlug(name);
			const avatarSeed = req.avatarSeed.trim() ? validateAvatarSeed(req.avatarSeed) : "";
			const project = resolveOptionalProject({
				global: req.global,
				project: req.project,
				sessionId: sess.id,
				remote: req.remote,
			});

			const created = ctrl.store.agents.create({
				slug,
				name,
				description,
				avatarSeed,
				project,
				t3codeThreadId: t3.id,
				t3codeThreadUrl: t3.url,
				sessionId: sess.id,
				by,
			});
			broadcastAgentChange(created, "created", { authorThreadId });
			created.reminder = retitleThreadReminder(created);
			return created;
		},

		takeoverAgent(req, ctx) {
			const caller = getCaller(ctx.values);
			const { sess, t3 } = requireT3Session({
				sessionId: req.sessionId,
				t3codeThreadId: req.t3codeThreadId,
				t3codeThreadUrl: req.t3codeThreadUrl,
			});
			const reason = req.reason.trim();
			const { by } = ctrl.userStamp(caller, sess.id, reason);
			const target = resolveRef(req.ref, "", sess.id);

			const callerExisting = ctrl.store.agents.findActiveByT3CodeThread(t3.id);
			if (callerExisting && callerExisting.id !== target.id) {
				throw hotbedError(
					ErrorCode.Conflict,
					`this T3 Code thread is already active persistent agent #${callerExisting.id} (${callerExisting.slug})`,
				).withSuggestion(`archive it first (hotbed agent clear) before taking over ${target.slug}`);
			}

			const prevThreadId = target.t3codeThreadId;
			const prevName = target.name;
			const wasActive = target.state === PersistentAgentState.ACTIVE;
			const rebindingDifferentThread = Boolean(prevThreadId && prevThreadId !== t3.id);

			const taken = ctrl.store.agents.change(target.id, "takeover", by, (a) => {
				checkAgentRevision(a, req.ifRevision);
				// Preserve the visual avatar across handoffs if no explicit avatarSeed was set.
				if (!a.avatarSeed && rebindingDifferentThread) {
					a.avatarSeed = `${a.name}:${prevThreadId}`.slice(0, MAX_AVATAR_SEED_RUNES);
				}
				if (rebindingDifferentThread) {
					a.previousT3codeThreadId = prevThreadId;
				}
				a.t3codeThreadId = t3.id;
				a.t3codeThreadUrl = t3.url;
				a.sessionId = sess.id;
				if (a.state !== PersistentAgentState.ACTIVE) {
					a.state = PersistentAgentState.ACTIVE;
					a.rank = ctrl.store.agents.topActiveRank();
					a.archived = undefined;
				}
				a.edited = by;
			});

			if (wasActive && rebindingDifferentThread) {
				broadcastAgentChange(taken, "taken_over", {
					authorThreadId: t3.id,
					previousName: prevName,
					reason,
					overrideThreadId: prevThreadId,
					onlyTargets: new Set([prevThreadId]),
				});
			}
			broadcastAgentChange(taken, wasActive ? "updated" : "restored", {
				authorThreadId: t3.id,
				excludeThreadIds: rebindingDifferentThread ? new Set([prevThreadId]) : undefined,
				previousName: prevName,
			});
			const agentMemoryCount = ctrl.store.memories.countApprovedForAgent(taken.id);
			taken.reminder = retitleThreadReminder(taken, { takeover: true, agentMemoryCount });
			return taken;
		},

		listAgents(req) {
			let project = req.project.trim();
			if (project) project = ctrl.store.projects.get(project).name;
			const { agents, total } = ctrl.store.agents.list({
				states: req.states,
				project: project || undefined,
				query: req.query,
				order: req.order,
				limit: req.limit,
			});
			return create(ListAgentsResponseSchema, { agents, total });
		},

		showAgent(req) {
			const a = resolveRef(req.ref, req.t3codeThreadId, req.sessionId);
			a.history = ctrl.store.agents.history(a.id);
			return a;
		},

		editAgent(req, ctx) {
			const caller = getCaller(ctx.values);
			if (req.global && req.project.trim()) {
				throw hotbedError(ErrorCode.InvalidArgs, "give either --global or --project, not both");
			}
			const { by } = ctrl.userStamp(caller, req.sessionId, req.rationale.trim());
			const target = resolveRef(req.ref, req.callerT3codeThreadId, req.sessionId);
			const prevName = target.name;
			const authorThreadId = callerThreadId(req.callerT3codeThreadId, req.sessionId);

			const updated = ctrl.store.agents.change(target.id, "edited", by, (a) => {
				checkAgentRevision(a, req.ifRevision);
				if (req.name !== undefined) a.name = validateName(req.name);
				if (req.description !== undefined) a.description = validateDescription(req.description);
				if (req.slug !== undefined) a.slug = validateSlug(req.slug);
				if (req.clearAvatarSeed) {
					a.avatarSeed = "";
				} else if (req.avatarSeed !== undefined) {
					a.avatarSeed = validateAvatarSeed(req.avatarSeed);
				}
				if (req.global) {
					a.project = "";
				} else if (req.project.trim()) {
					a.project = ctrl.store.projects.get(req.project.trim()).name;
				}
				a.edited = by;
			});

			if (updated.state === PersistentAgentState.ACTIVE) {
				broadcastAgentChange(updated, "updated", {
					authorThreadId,
					previousName: prevName,
				});
				if (
					authorThreadId &&
					updated.t3codeThreadId === authorThreadId &&
					updated.name !== prevName
				) {
					updated.reminder = retitleThreadReminder(updated, { renameOnly: true });
				}
			}
			return updated;
		},

		archiveAgent(req, ctx) {
			const caller = getCaller(ctx.values);
			const reason = req.reason.trim();
			const { by } = ctrl.userStamp(caller, req.sessionId, reason);
			const target = resolveRef(req.ref, req.callerT3codeThreadId, req.sessionId);
			const prevName = target.name;
			const authorThreadId = callerThreadId(req.callerT3codeThreadId, req.sessionId);

			const archived = ctrl.store.agents.change(target.id, "archived", by, (a) => {
				checkAgentRevision(a, req.ifRevision);
				if (a.state !== PersistentAgentState.ACTIVE) {
					throw hotbedError(
						ErrorCode.Conflict,
						`persistent agent #${a.id} (${a.slug}) is already archived`,
					);
				}
				a.state = PersistentAgentState.ARCHIVED;
				a.archived = by;
			});
			broadcastAgentChange(archived, "archived", {
				authorThreadId,
				previousName: prevName,
				reason,
			});
			return archived;
		},

		restoreAgent(req, ctx) {
			const caller = getCaller(ctx.values);
			const { by } = ctrl.userStamp(caller, req.sessionId, "");
			const target = resolveRef(req.ref, "", req.sessionId);
			const authorThreadId = callerThreadId("", req.sessionId);

			const restored = ctrl.store.agents.change(target.id, "restored", by, (a) => {
				checkAgentRevision(a, req.ifRevision);
				if (a.state !== PersistentAgentState.ARCHIVED) {
					throw hotbedError(
						ErrorCode.Conflict,
						`persistent agent #${a.id} (${a.slug}) is already active`,
					);
				}
				a.state = PersistentAgentState.ACTIVE;
				a.rank = ctrl.store.agents.topActiveRank();
				a.archived = undefined;
			});
			broadcastAgentChange(restored, "restored", { authorThreadId });
			return restored;
		},

		deleteAgent(req, ctx) {
			const caller = getCaller(ctx.values);
			const target = resolveRef(req.ref, "", req.sessionId);
			const wasActive = target.state === PersistentAgentState.ACTIVE;
			const prevName = target.name;
			const authorThreadId = callerThreadId("", req.sessionId);
			// Ensure caller identity is stamped/validated even for deletes.
			ctrl.userStamp(caller, req.sessionId, "");

			const removed = ctrl.store.agents.delete(target.id, (a) => {
				checkAgentRevision(a, req.ifRevision);
			});
			if (wasActive) {
				broadcastAgentChange(removed, "deleted", {
					authorThreadId,
					previousName: prevName,
				});
			}
			return removed;
		},

		moveAgent(req, ctx) {
			const caller = getCaller(ctx.values);
			const { by } = ctrl.userStamp(caller, req.sessionId, "");
			const place =
				req.place.case === "before"
					? { before: req.place.value }
					: req.place.case === "first" && req.place.value
						? { first: true }
						: {};
			return ctrl.store.agents.move(req.id, place, by, (a, before) => {
				if (a.state !== PersistentAgentState.ACTIVE) {
					throw hotbedError(
						ErrorCode.Conflict,
						`only active persistent agents can be reordered (#${a.id} is archived)`,
					);
				}
				if (before && before.state !== PersistentAgentState.ACTIVE) {
					throw hotbedError(
						ErrorCode.Conflict,
						`target persistent agent #${before.id} is not active`,
					);
				}
			});
		},

		sendAgentMessage(req, ctx) {
			const caller = getCaller(ctx.values);
			const body = req.body.trim();
			if (!body) {
				throw hotbedError(ErrorCode.InvalidArgs, "message text is required");
			}
			const bodyBytes = new TextEncoder().encode(body).byteLength;
			if (bodyBytes > MAX_MESSAGE_BYTES) {
				throw hotbedError(
					ErrorCode.InvalidArgs,
					`message is ${bodyBytes} bytes (max ${MAX_MESSAGE_BYTES} bytes)`,
				);
			}

			const agent = resolveRef(req.ref, "", req.sessionId, { activeOnly: true });
			const sess = req.sessionId ? ctrl.store.sessions.tryGet(req.sessionId) : undefined;
			const senderThreadId = req.senderT3codeThreadId.trim() || sess?.t3codeThreadId || "";
			const senderProject = sess?.project ?? "";
			const { message: msg, delivery } = deliverAgentMessage(ctrl, {
				agent,
				body,
				senderSession: req.sessionId,
				senderT3codeThreadId: senderThreadId,
				senderLogin: caller.login || caller.hostname || "",
				senderProject,
			});

			return create(SendAgentMessageResponseSchema, {
				message: msg,
				agentSlug: agent.slug,
				agentName: agent.name,
				t3codeThreadId: agent.t3codeThreadId,
				t3codeThreadUrl: agent.t3codeThreadUrl,
				delivery,
			});
		},

		listAgentMessages(req) {
			const agent = resolveRef(req.ref, req.callerT3codeThreadId, req.sessionId);
			const messages = ctrl.store.agents.listMessages(agent.id, req.limit || 50);
			return create(ListAgentMessagesResponseSchema, { messages });
		},
	};
}

export function deliverAgentMessage(
	ctrl: ControllerContext,
	opts: {
		agent: PersistentAgent;
		body: string;
		senderSession?: string;
		senderT3codeThreadId?: string;
		senderLogin?: string;
		senderProject?: string;
		nowMs?: number;
	},
): { message: PersistentAgentMessage; delivery: string } {
	const { agent, body } = opts;
	const createdAt = BigInt(opts.nowMs ?? ctrl.now());
	const senderSession = opts.senderSession ?? "";
	// Store the message and pin its route together, before a daemon can replay it.
	const { msg, notice, direct } = ctrl.store.kernel.tx(() => {
		const msg = ctrl.store.agents.addMessage({
			agentId: agent.id,
			targetT3codeThreadId: agent.t3codeThreadId,
			senderSession,
			senderT3codeThreadId: opts.senderT3codeThreadId ?? "",
			senderLogin: opts.senderLogin ?? "",
			senderProject: opts.senderProject ?? "",
			body,
			createdAt,
		});

		const notice = create(AgentMessageBridgeNoticeSchema, {
			message: msg,
			agentSlug: agent.slug,
			agentName: agent.name,
		});
		return { msg, notice, direct: ctrl.store.d7.events.message(notice) };
	});
	const bridged = !!agent.t3codeThreadId && !direct && !!ctrl.questionBridge?.connectedCount();
	if (bridged) ctrl.questionBridge!.broadcastAgentMessage(notice);
	// Also emit a SessionEvent to any live session backing this persistent agent so
	// non-T3 agents polling `hotbed poll` receive the message immediately.
	const targetSessionIds = new Set<string>();
	if (agent.t3codeThreadId) {
		for (const s of ctrl.store.sessions.liveT3Sessions("")) {
			if (s.t3codeThreadId === agent.t3codeThreadId) {
				targetSessionIds.add(s.id);
			}
		}
	}
	if (agent.sessionId) {
		const s = ctrl.store.sessions.tryGet(agent.sessionId);
		if (s && s.endedAt === undefined) {
			targetSessionIds.add(s.id);
		}
	}
	let deliveredToSession = false;
	const senderLabel = senderSession || msg.senderLogin || "user";
	const preview = body.length > 140 ? `${body.slice(0, 137)}...` : body;
	for (const sid of targetSessionIds) {
		if (
			ctrl.store.sessions.tell(
				sid,
				createdAt,
				create(SessionEventSchema, {
					event: {
						case: "agentMessage",
						value: create(AgentMessageUpdateSchema, {
							message: msg,
							agentSlug: agent.slug,
							agentName: agent.name,
						}),
					},
					detail: `message #${msg.id} to @${agent.slug} from ${senderLabel}: ${preview}`,
				}),
			)
		) {
			ctrl.sessionWakes.wake(sid);
			deliveredToSession = true;
		}
	}

	const delivery =
		bridged && deliveredToSession
			? "bridged+session"
			: bridged
				? "bridged"
				: deliveredToSession
					? "session"
					: "queued";

	return { message: msg, delivery };
}

const MAX_BOARD_MENTION_SNIPPET_CHARS = 1500;

/**
 * Wake active persistent agents mentioned by `@<slug>` in a board post/reply/task/issue
 * (or targeted by `forActor` on a task), and—for new tasks/issues—any active
 * persistent agent scoped to that project. Skips self-authored items and
 * delivers at most one notification per agent.
 */
export function notifyMentionedPersistentAgents(
	ctrl: ControllerContext,
	opts: {
		text: string;
		forActor?: string;
		project: string;
		itemId: bigint | number;
		threadId: bigint | number;
		kind: "message" | "reply" | "task" | "issue";
		notifyProjectAgents?: boolean;
		senderSession?: string;
		senderT3codeThreadId?: string;
		senderLogin?: string;
		senderProject?: string;
		nowMs?: number;
	},
): void {
	const slugs = new Set<string>();
	for (const token of extractMentions(opts.text)) {
		if (token.kind === "handle" && !token.handle.includes("/")) {
			slugs.add(token.handle.toLowerCase());
		}
	}
	if (opts.forActor) {
		const normalized = opts.forActor.trim().replace(/^@+/, "").toLowerCase();
		if (normalized && !normalized.includes("/")) {
			slugs.add(normalized);
		}
	}
	const notifyProject = opts.notifyProjectAgents ?? (opts.kind === "task" || opts.kind === "issue");
	if (slugs.size === 0 && !notifyProject) return;

	const { agents: activeAgents } = ctrl.store.agents.list({
		states: [PersistentAgentState.ACTIVE],
	});
	const trimmed = opts.text.trim();
	const snippet =
		trimmed.length > MAX_BOARD_MENTION_SNIPPET_CHARS
			? `${trimmed.slice(0, MAX_BOARD_MENTION_SNIPPET_CHARS - 3)}...`
			: trimmed;
	const itemId = String(opts.itemId);
	const threadId = String(opts.threadId || opts.itemId);
	const location =
		threadId !== itemId
			? `project ${opts.project}, ${opts.kind} #${itemId} in thread #${threadId}`
			: `project ${opts.project}, ${opts.kind} #${itemId}`;

	for (const agent of activeAgents) {
		const mentioned = slugs.has(agent.slug.toLowerCase());
		const projectMatch = notifyProject && Boolean(opts.project) && agent.project === opts.project;
		if (!mentioned && !projectMatch) continue;
		if (
			opts.senderT3codeThreadId &&
			agent.t3codeThreadId &&
			opts.senderT3codeThreadId === agent.t3codeThreadId
		) {
			continue;
		}
		if (opts.senderSession && agent.sessionId && opts.senderSession === agent.sessionId) {
			continue;
		}
		const heading = mentioned
			? `Mentioned on board (${location}):`
			: `New ${opts.kind} on board (${location}):`;
		const body = [
			heading,
			"",
			snippet,
			"",
			`Inspect: \`hotbed board read ${threadId}\``,
			`Reply: \`hotbed board reply ${threadId} "..."\``,
		].join("\n");
		deliverAgentMessage(ctrl, {
			agent,
			body,
			senderSession: opts.senderSession,
			senderT3codeThreadId: opts.senderT3codeThreadId,
			senderLogin: opts.senderLogin,
			senderProject: opts.senderProject,
			nowMs: opts.nowMs,
		});
	}
}
