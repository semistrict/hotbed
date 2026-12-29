import type { ServiceImpl } from "@connectrpc/connect";
import { clone, create } from "@bufbuild/protobuf";
import {
	ActorKind,
	GetMemoriesResponseSchema,
	ListMemoriesResponseSchema,
	MemoryBridgeNoticeSchema,
	MemoryBridgeTargetSchema,
	MemoryContentSchema,
	MemoryProvenanceSchema,
	MemoryScope,
	MemoryService,
	MemoryState,
	MemoryStateSchema,
	type Memory,
	type MemoryBridgeNotice,
	type MemoryContent,
	type MemoryIndexEntry,
	type PersistentAgent,
	type Project,
	type Stamp,
} from "../gen/hotbed/v1/hotbed_pb.ts";
import { enumWord } from "../enums.ts";
import { getCaller } from "../connect-adapter.ts";
import { listedProject } from "../project-scope.ts";
import { inProject, type ControllerContext } from "../context.ts";
import { ErrorCode, hotbedError } from "../errors.ts";
import { canonicalRemote } from "../gitops.ts";
import { normalizeWhenFiles } from "../memory-filter.ts";
import { agentScopeKey } from "../store/memories.ts";
import { checkRevision, projectRepo } from "./project-items.ts";

const SLUG_RE = /^[a-z0-9][a-z0-9-]{0,63}$/;
const TAG_RE = /^[a-z0-9][a-z0-9-]{0,31}$/;
const MAX_TITLE_RUNES = 120;
const MAX_SUMMARY_RUNES = 280;
const MAX_BODY_BYTES = 64 * 1024;
const MAX_TAGS = 10;
const DIRTY_KEPT = 20;

function normalizeTags(raw: string[]): string[] {
	const out: string[] = [];
	const seen = new Set<string>();
	for (const t of raw) {
		const clean = t.trim().toLowerCase();
		if (!clean) continue;
		if (!TAG_RE.test(clean)) {
			throw hotbedError(
				ErrorCode.InvalidArgs,
				`tag "${t}" must be lowercase letters, digits and dashes (at most 32 characters)`,
			);
		}
		if (!seen.has(clean)) {
			seen.add(clean);
			out.push(clean);
		}
	}
	if (out.length > MAX_TAGS) {
		throw hotbedError(ErrorCode.InvalidArgs, `too many tags (${out.length}); at most ${MAX_TAGS}`);
	}
	return out;
}

function normalizeSupersedes(ids: number[]): number[] {
	const out: number[] = [];
	const seen = new Set<number>();
	for (const id of ids) {
		if (id <= 0) {
			throw hotbedError(ErrorCode.InvalidArgs, `invalid superseded memory ID ${id}`);
		}
		if (!seen.has(id)) {
			seen.add(id);
			out.push(id);
		}
	}
	return out;
}

// A memory is like a skill: the summary, which every session start lists,
// says when it applies; the body, read with `hotbed memory get`, is the
// memory itself. Both are required, so no memory spends every session's
// context on detail only some sessions need.
function validateContent(c?: MemoryContent): MemoryContent {
	if (!c) {
		throw hotbedError(ErrorCode.InvalidArgs, "memory content is required").withSuggestion(
			"pass --slug SLUG --summary SUMMARY --body BODY",
		);
	}
	const slug = c.slug.trim().toLowerCase();
	if (!SLUG_RE.test(slug)) {
		throw hotbedError(
			ErrorCode.InvalidArgs,
			`slug "${c.slug}" must be lowercase kebab-case (letters, digits, dashes; max 64 chars)`,
		).withSuggestion("e.g. --slug subagent-model-neon");
	}
	const title = c.title.trim();
	if (Array.from(title).length > MAX_TITLE_RUNES) {
		throw hotbedError(ErrorCode.InvalidArgs, `title is longer than ${MAX_TITLE_RUNES} characters`);
	}
	const summary = c.summary.trim();
	if (!summary) {
		throw hotbedError(
			ErrorCode.InvalidArgs,
			"summary is required: one line saying what the memory is about and when to read it",
		).withSuggestion('pass --summary "..."');
	}
	const summaryRunes = Array.from(summary).length;
	if (summaryRunes > MAX_SUMMARY_RUNES) {
		throw hotbedError(
			ErrorCode.InvalidArgs,
			`summary is ${summaryRunes} characters (max ${MAX_SUMMARY_RUNES})`,
		).withSuggestion(
			"keep the summary to one line saying when it applies, and put the rest in --body",
		);
	}
	const body = c.body.trim();
	if (!body) {
		throw hotbedError(
			ErrorCode.InvalidArgs,
			"body is required: the memory itself, read with `hotbed memory get` once its summary applies",
		).withSuggestion("pass --body TEXT or --body-file PATH (- for stdin)");
	}
	const bodyBytes = new TextEncoder().encode(body).byteLength;
	if (bodyBytes > MAX_BODY_BYTES) {
		throw hotbedError(
			ErrorCode.InvalidArgs,
			`body is ${bodyBytes} bytes (max ${MAX_BODY_BYTES} bytes)`,
		);
	}
	const tags = normalizeTags(c.tags);
	const whenFiles = normalizeWhenFiles(c.whenFiles);
	return create(MemoryContentSchema, { slug, title, summary, body, tags, whenFiles });
}

function mergeContent(
	base: MemoryContent,
	patch?: MemoryContent,
	opts?: {
		replaceContent?: boolean;
		clearTitle?: boolean;
		replaceTags?: boolean;
		replaceWhenFiles?: boolean;
	},
): MemoryContent {
	if (opts?.replaceContent) {
		return validateContent(patch);
	}
	const out = clone(MemoryContentSchema, base);
	if (patch) {
		if (patch.slug.trim()) out.slug = patch.slug;
		if (patch.title.trim()) out.title = patch.title;
		if (patch.summary.trim()) out.summary = patch.summary;
		if (patch.body.trim()) out.body = patch.body;
		if (patch.tags.length > 0) out.tags = normalizeTags(patch.tags);
		if (patch.whenFiles.length > 0) out.whenFiles = normalizeWhenFiles(patch.whenFiles);
	}
	if (opts?.clearTitle) out.title = "";
	if (opts?.replaceTags) out.tags = normalizeTags(patch?.tags ?? []);
	if (opts?.replaceWhenFiles) out.whenFiles = normalizeWhenFiles(patch?.whenFiles ?? []);
	return validateContent(out);
}

function checkMemoryRevision(m: Memory, want: bigint): void {
	checkRevision(m.revision, want, `memory #${m.id}`, `hotbed memory show ${m.id}`);
}

export function createMemoryService(ctrl: ControllerContext): ServiceImpl<typeof MemoryService> {
	/** Resolve the optional active project from explicit flag, session, or checkout remote. */
	function resolveOptionalProject(req: {
		project: string;
		sessionId: string;
		remote: string;
	}): string {
		if (req.project) {
			return ctrl.store.projects.get(req.project).name;
		}
		if (req.sessionId) {
			const sess = ctrl.store.sessions.get(req.sessionId);
			if (sess.project) return sess.project;
		}
		if (req.remote) {
			const remote = canonicalRemote(req.remote);
			if (remote) {
				const holding = ctrl.store.projects.holding(remote);
				if (holding.length === 1) return holding[0].name;
			}
		}
		return "";
	}

	function resolveCallerThreadId(t3codeThreadId: string, sessionId: string): string {
		const direct = t3codeThreadId.trim();
		if (direct) return direct;
		if (sessionId) {
			return ctrl.store.sessions.tryGet(sessionId)?.t3codeThreadId ?? "";
		}
		return "";
	}

	function resolveCallerAgent(t3codeThreadId: string, sessionId: string): PersistentAgent | null {
		const tid = resolveCallerThreadId(t3codeThreadId, sessionId);
		if (!tid) return null;
		return ctrl.store.agents.findActiveByT3CodeThread(tid);
	}

	function resolveAgentRef(
		rawRef: string,
		t3codeThreadId: string,
		sessionId: string,
	): PersistentAgent {
		const ref = rawRef.trim();
		if (!ref) {
			throw hotbedError(ErrorCode.InvalidArgs, "agent reference is empty").withSuggestion(
				"pass --agent self or --agent SLUG",
			);
		}
		if (ref.toLowerCase() === "self") {
			const self = resolveCallerAgent(t3codeThreadId, sessionId);
			if (!self) {
				throw hotbedError(
					ErrorCode.NotFound,
					"this T3 thread does not have an active persistent agent identity",
				).withSuggestion("run `hotbed agent set` first, or pass --agent SLUG");
			}
			return self;
		}
		const bareNum = ref.startsWith("#") ? ref.slice(1) : ref;
		if (/^\d+$/.test(bareNum)) {
			return ctrl.store.agents.get(Number(bareNum));
		}
		const bySlug = ctrl.store.agents.findAnyBySlug(ref.toLowerCase());
		if (bySlug) return bySlug;
		const byThread = ctrl.store.agents.findAnyByT3CodeThread(ref);
		if (byThread) return byThread;
		throw hotbedError(
			ErrorCode.NotFound,
			`no persistent agent matching "${rawRef}"`,
		).withSuggestion("hotbed agent ls");
	}

	function inAgent(item: Memory, callerAgent: PersistentAgent | null, by: Stamp): void {
		if (item.scope !== MemoryScope.AGENT) return;
		if (!by.session) return;
		if (callerAgent && callerAgent.id === item.agentId) return;
		const owner = item.agentSlug || `#${item.agentId}`;
		throw hotbedError(
			ErrorCode.Conflict,
			`memory #${item.id} belongs to persistent agent ${owner}; only that persistent agent or a user can modify it`,
		);
	}

	/** Resolve a reference ("12", "#12", "global/slug", "project/slug", "agent/slug", "agent:<agent>/slug", or bare "slug"). */
	function resolveRef(
		rawRef: string,
		activeProject: string,
		callerAgent: PersistentAgent | null,
	): Memory {
		const ref = rawRef.trim();
		if (!ref) {
			throw hotbedError(ErrorCode.InvalidArgs, "memory reference is empty");
		}
		const bareNum = ref.startsWith("#") ? ref.slice(1) : ref;
		if (/^\d+$/.test(bareNum)) {
			return ctrl.store.memories.get(Number(bareNum));
		}
		const slash = ref.indexOf("/");
		if (slash >= 0) {
			const scopePart = ref.slice(0, slash).trim().toLowerCase();
			const slugPart = ref
				.slice(slash + 1)
				.trim()
				.toLowerCase();
			if (!slugPart) {
				throw hotbedError(ErrorCode.InvalidArgs, `invalid memory reference "${rawRef}"`);
			}
			if (scopePart === "agent") {
				if (!callerAgent) {
					throw hotbedError(
						ErrorCode.NotFound,
						`no active persistent agent for this thread to resolve "${rawRef}"`,
					).withSuggestion(
						`pass agent:<agent-slug>/${slugPart} or run inside a persistent agent thread`,
					);
				}
				const found = ctrl.store.memories.findApprovedByScopeSlug(
					agentScopeKey(callerAgent.id),
					slugPart,
				);
				if (!found) {
					throw hotbedError(
						ErrorCode.NotFound,
						`no active memory "${slugPart}" in agent ${callerAgent.slug}`,
					).withSuggestion("hotbed memory ls --agent self");
				}
				return found;
			}
			if (scopePart.startsWith("agent:")) {
				const agentRef = scopePart.slice("agent:".length).trim();
				const agent = resolveAgentRef(agentRef, "", "");
				const found = ctrl.store.memories.findApprovedByScopeSlug(
					agentScopeKey(agent.id),
					slugPart,
				);
				if (!found) {
					throw hotbedError(
						ErrorCode.NotFound,
						`no active memory "${slugPart}" in agent ${agent.slug}`,
					).withSuggestion(`hotbed memory ls --agent ${agent.slug}`);
				}
				return found;
			}
			let scopeKey = scopePart === "global" ? "" : scopePart;
			if (scopeKey) scopeKey = ctrl.store.projects.get(scopeKey).name;
			const found = ctrl.store.memories.findApprovedByScopeSlug(scopeKey, slugPart);
			if (!found) {
				throw hotbedError(
					ErrorCode.NotFound,
					`no active memory "${slugPart}" in ${scopeKey ? `project ${scopeKey}` : "global"}`,
				).withSuggestion("hotbed memory ls");
			}
			return found;
		}
		const slug = ref.toLowerCase();
		if (callerAgent) {
			const inOwnAgent = ctrl.store.memories.findApprovedByScopeSlug(
				agentScopeKey(callerAgent.id),
				slug,
			);
			if (inOwnAgent) return inOwnAgent;
		}
		if (activeProject) {
			const inProj = ctrl.store.memories.findApprovedByScopeSlug(activeProject, slug);
			if (inProj) return inProj;
		}
		const inGlobal = ctrl.store.memories.findApprovedByScopeSlug("", slug);
		if (inGlobal) return inGlobal;

		const others = ctrl.store.memories.findApprovedBySlugAnyScope(slug);
		if (others.length > 0) {
			const hints = others
				.map((m) =>
					m.scope === MemoryScope.AGENT
						? `agent:${m.agentSlug || m.agentId}/${m.content?.slug ?? slug}`
						: `${m.project || "global"}/${m.content?.slug ?? slug}`,
				)
				.join(", ");
			throw hotbedError(
				ErrorCode.NotFound,
				`no active memory "${slug}" in ${activeProject ? `project ${activeProject} or global` : "global"}`,
			).withSuggestion(`found in another scope: ${hints}`);
		}
		throw hotbedError(ErrorCode.NotFound, `no active memory "${rawRef}"`).withSuggestion(
			"hotbed memory ls",
		);
	}

	function callerT3ThreadId(sessionId: string, explicitThreadId = ""): string {
		return resolveCallerThreadId(explicitThreadId, sessionId);
	}

	type MemoryBridgeEvent =
		| "created"
		| "promoted"
		| "moved"
		| "restored"
		| "archived"
		| "deleted"
		| "unscoped"
		| "superseded";

	/**
	 * Builds a MemoryBridgeNotice targeting every live T3-linked session whose
	 * current startup briefing includes `m` (respecting scope and startup
	 * count/byte caps), excluding the triggering thread. Call this BEFORE
	 * revoking/moving a memory so `startupEntryFor` reflects who saw it.
	 */
	function buildMemoryBridgeNotice(
		m: Memory,
		event: MemoryBridgeEvent,
		opts?: {
			authorThreadId?: string;
			excludeProject?: string;
			minStartedAt?: bigint;
			reason?: string;
			includeSupersedes?: boolean;
		},
	): MemoryBridgeNotice | null {
		if (
			!ctrl.questionBridge ||
			(ctrl.questionBridge.connectedCount() === 0 && !ctrl.store.d7.events.enabled())
		)
			return null;
		if (m.state !== MemoryState.APPROVED || !m.content) return null;

		const authorThreadId = opts?.authorThreadId?.trim() ?? "";
		const minStartedAt = opts?.minStartedAt;

		if (m.scope === MemoryScope.AGENT) {
			const agent = m.agentId > 0 ? ctrl.store.agents.tryGet(m.agentId) : null;
			if (!agent || !agent.t3codeThreadId) return null;
			if (authorThreadId && agent.t3codeThreadId === authorThreadId) return null;
			const live = ctrl.store.sessions
				.liveT3Sessions("")
				.filter(
					(s) =>
						s.t3codeThreadId === agent.t3codeThreadId &&
						(minStartedAt === undefined || s.startedAt >= minStartedAt),
				);
			if (live.length === 0) return null;
			const entry = ctrl.store.memories.agentStartupEntryFor(agent.id, m.id);
			if (!entry) return null;
			const slug = m.content.slug;
			const ambiguous =
				ctrl.store.memories.findApprovedByScopeSlug("", slug) !== null ||
				live.some(
					(s) => s.project && ctrl.store.memories.findApprovedByScopeSlug(s.project, slug) !== null,
				);
			const ref = ambiguous ? `agent:${agent.slug}/${slug}` : slug;
			return create(MemoryBridgeNoticeSchema, {
				memory: entry,
				targets: [create(MemoryBridgeTargetSchema, { t3codeThreadId: agent.t3codeThreadId, ref })],
				event,
				supersedesIds: opts?.includeSupersedes === false ? [] : m.supersedesIds,
				reason: opts?.reason?.trim() ?? "",
			});
		}

		const filterProject = m.scope === MemoryScope.PROJECT ? m.project : "";
		const live = ctrl.store.sessions.liveT3Sessions(filterProject);
		if (live.length === 0) return null;

		const excludeProject = opts?.excludeProject ?? "";

		const byProject = new Map<string, string[]>();
		for (const s of live) {
			if (!s.t3codeThreadId) continue;
			if (authorThreadId && s.t3codeThreadId === authorThreadId) continue;
			if (excludeProject && s.project === excludeProject) continue;
			if (minStartedAt !== undefined && s.startedAt < minStartedAt) continue;
			let list = byProject.get(s.project);
			if (!list) {
				list = [];
				byProject.set(s.project, list);
			}
			list.push(s.t3codeThreadId);
		}
		if (byProject.size === 0) return null;

		const slug = m.content.slug;
		const qualifiedRef = `${m.scope === MemoryScope.GLOBAL ? "global" : m.project}/${slug}`;
		const globalHasSameSlug =
			m.scope === MemoryScope.PROJECT &&
			ctrl.store.memories.findApprovedByScopeSlug("", slug) !== null;

		let entry: MemoryIndexEntry | undefined;
		const targetRefByThread = new Map<string, string>();
		for (const [proj, threadIds] of byProject) {
			const projEntry = ctrl.store.memories.startupEntryFor(proj, m.id);
			if (!projEntry) continue;
			if (!entry) entry = projEntry;

			const ambiguous =
				m.scope === MemoryScope.GLOBAL
					? ctrl.store.memories.findApprovedByScopeSlug(proj, slug) !== null
					: globalHasSameSlug;
			const ref = ambiguous ? qualifiedRef : slug;

			for (const tid of threadIds) {
				const existing = targetRefByThread.get(tid);
				if (!existing || (existing === slug && ref !== slug)) {
					targetRefByThread.set(tid, ref);
				}
			}
		}

		if (!entry || targetRefByThread.size === 0) return null;

		const targets = Array.from(targetRefByThread, ([t3codeThreadId, ref]) =>
			create(MemoryBridgeTargetSchema, { t3codeThreadId, ref }),
		);
		return create(MemoryBridgeNoticeSchema, {
			memory: entry,
			targets,
			event,
			supersedesIds: opts?.includeSupersedes === false ? [] : m.supersedesIds,
			reason: opts?.reason?.trim() ?? "",
		});
	}

	function notifyLiveT3Sessions(
		m: Memory,
		event: MemoryBridgeEvent,
		opts?: {
			authorThreadId?: string;
			excludeProject?: string;
			minStartedAt?: bigint;
			reason?: string;
		},
	): void {
		const notice = buildMemoryBridgeNotice(m, event, opts);
		if (notice) ctrl.questionBridge?.broadcastMemory(notice);
	}

	return {
		proposeMemory(req, ctx) {
			const caller = getCaller(ctx.values);
			const explicitScopes = [
				req.global ? "--global" : "",
				req.project ? "--project" : "",
				req.agent.trim() ? "--agent" : "",
			].filter(Boolean);
			if (explicitScopes.length > 1) {
				throw hotbedError(
					ErrorCode.InvalidArgs,
					`give at most one of ${explicitScopes.join(", ")}`,
				);
			}
			if (req.global && req.repo) {
				throw hotbedError(ErrorCode.InvalidArgs, "a global memory cannot be scoped to a repo");
			}
			if (req.agent.trim() && req.repo) {
				throw hotbedError(
					ErrorCode.InvalidArgs,
					"an agent-scoped memory cannot be scoped to a repo",
				);
			}
			const rationale = req.rationale.trim();
			const { by, project: sessProject } = ctrl.userStamp(caller, req.sessionId, rationale);
			const isAgentScoped = Boolean(req.agent.trim());
			if (isAgentScoped) {
				throw hotbedError(
					ErrorCode.PlatformNotSupported,
					"creating agent-scoped hotbed memories is disabled; persistent agents now use Dockyard 7 workstream notes and checkpoints",
				).withSuggestion(
					"store coordinator notes via d7_add_workstream_item (kind: note) and checkpoints via d7_save_coordinator_state; existing historical agent memories remain readable via `hotbed memory ls --agent SLUG` and `hotbed memory get`",
				);
			}
			if (by.actorKind === ActorKind.AGENT && !rationale) {
				throw hotbedError(
					ErrorCode.InvalidArgs,
					"give --rationale explaining why you are adding this memory and what triggered it",
				).withSuggestion('pass --rationale "..."');
			}

			let scope = MemoryScope.PROJECT;
			let targetProject: Project | null = null;
			let targetAgent: PersistentAgent | null = null;
			let repo = "";

			if (req.global) {
				scope = MemoryScope.GLOBAL;
			} else if (isAgentScoped) {
				scope = MemoryScope.AGENT;
				targetAgent = resolveAgentRef(req.agent, req.t3codeThreadId, req.sessionId);
			} else if (req.project) {
				// Named outright, any project: a session of one project often learns
				// what belongs to another (a cladefs session about hotbed, say).
				targetProject = ctrl.store.projects.get(req.project);
				repo = projectRepo(targetProject, req.repo, req.from?.remote ?? "");
			} else if (sessProject) {
				targetProject = sessProject;
				repo = projectRepo(targetProject, req.repo, req.from?.remote ?? "");
			} else {
				throw hotbedError(
					ErrorCode.InvalidArgs,
					"specify --global, -p PROJECT, or --agent REF when creating a memory outside a session",
				).withSuggestion("pass --global, -p PROJECT, --agent REF, or -s SESSION");
			}

			const content = validateContent(req.content);
			const supersedesIds = normalizeSupersedes(req.supersedesIds);

			let t3Thread = req.t3codeThreadId.trim();
			if (!t3Thread && req.sessionId) {
				const sess = ctrl.store.sessions.tryGet(req.sessionId);
				if (sess?.t3codeThreadId) t3Thread = sess.t3codeThreadId;
			}

			// A project's memory replaces only memories its project sees: global ones
			// and its own. An agent's memory replaces only that same agent's memories.
			// A global memory may replace any (consolidating upward).
			// If a project memory supersedes a global memory, sessions in OTHER
			// projects lose that global memory without receiving the replacement.
			const supersededGlobalRevocations: MemoryBridgeNotice[] = [];
			if (targetAgent) {
				for (const tid of supersedesIds) {
					const target = ctrl.store.memories.get(tid);
					if (target.scope !== MemoryScope.AGENT || target.agentId !== targetAgent.id) {
						throw hotbedError(
							ErrorCode.Conflict,
							`memory #${tid} is not scoped to persistent agent ${targetAgent.slug}: an agent-scoped memory can only supersede memories of the same agent`,
						);
					}
				}
			} else if (targetProject) {
				for (const tid of supersedesIds) {
					const target = ctrl.store.memories.get(tid);
					if (target.scope === MemoryScope.AGENT) {
						throw hotbedError(
							ErrorCode.Conflict,
							`memory #${tid} is scoped to persistent agent ${target.agentSlug || `#${target.agentId}`}: a project memory cannot supersede it`,
						);
					}
					if (target.scope === MemoryScope.PROJECT && target.project !== targetProject.name) {
						throw hotbedError(
							ErrorCode.Conflict,
							`memory #${tid} is project ${target.project}'s: a memory of project ${targetProject.name} cannot supersede it`,
						).withSuggestion(`save it for that project (-p ${target.project}) or as --global`);
					}
					if (target.scope === MemoryScope.GLOBAL && target.state === MemoryState.APPROVED) {
						const notice = buildMemoryBridgeNotice(target, "superseded", {
							authorThreadId: t3Thread,
							excludeProject: targetProject.name,
							includeSupersedes: false,
						});
						if (notice) supersededGlobalRevocations.push(notice);
					}
				}
			}

			const from = req.from;
			if (from && from.dirty.length > DIRTY_KEPT) {
				from.dirty = from.dirty.slice(0, DIRTY_KEPT);
			}
			const provenance = create(MemoryProvenanceSchema, {
				from,
				t3codeThreadId: t3Thread,
				model: req.model.trim(),
				rationale: req.rationale.trim(),
			});

			const created = ctrl.store.memories.propose({
				scope,
				project: targetProject?.name ?? "",
				agentId: targetAgent?.id ?? 0,
				agentSlug: targetAgent?.slug ?? "",
				repo,
				content,
				supersedesIds,
				provenance,
				by,
			});
			for (const revNotice of supersededGlobalRevocations) {
				if (revNotice.memory) {
					revNotice.memory.revision += 1n;
					revNotice.memory.updatedAt = by.at;
				}
				ctrl.questionBridge?.broadcastMemory(revNotice);
			}
			notifyLiveT3Sessions(created, "created", { authorThreadId: t3Thread });
			return created;
		},

		listMemories(req) {
			if (req.limit < 0) {
				throw hotbedError(ErrorCode.InvalidArgs, `limit ${req.limit}: give 0 for all, or how many`);
			}
			const explicitProject = req.projectScope.case === "project" ? req.projectScope.value : "";
			const allProjects = req.projectScope.case === "allProjects" && req.projectScope.value;
			const explicitAgentRef = req.agent.trim();
			if (explicitAgentRef) {
				if (req.scope === MemoryScope.GLOBAL || req.scope === MemoryScope.PROJECT) {
					throw hotbedError(
						ErrorCode.InvalidArgs,
						"cannot combine --agent with --scope global or --scope project",
					);
				}
				if (allProjects) {
					throw hotbedError(ErrorCode.InvalidArgs, "cannot combine --agent with --all-projects");
				}
			}
			if (req.scope === MemoryScope.GLOBAL && explicitProject) {
				throw hotbedError(ErrorCode.InvalidArgs, "cannot combine --scope global with --project");
			}
			if (req.scope === MemoryScope.AGENT && explicitProject) {
				throw hotbedError(ErrorCode.InvalidArgs, "cannot combine --scope agent with --project");
			}

			const explicitAgent = explicitAgentRef
				? resolveAgentRef(explicitAgentRef, req.t3codeThreadId, req.sessionId)
				: null;
			const selfAgent = resolveCallerAgent(req.t3codeThreadId, req.sessionId);

			let project = "";
			if (explicitAgent || req.scope === MemoryScope.GLOBAL || req.scope === MemoryScope.AGENT) {
				if (req.sessionId) ctrl.store.sessions.get(req.sessionId);
			} else {
				project = listedProject(ctrl, {
					scope: req.projectScope,
					sessionId: req.sessionId,
					remote: req.remote,
				});
			}
			const { memories, total } = ctrl.store.memories.list({
				states: req.states,
				scope: explicitAgent ? MemoryScope.AGENT : req.scope,
				project,
				allProjects,
				agentId: explicitAgent?.id,
				selfAgentId: selfAgent?.id,
				tag: req.tag,
				query: req.query,
				order: req.order,
				limit: req.limit,
				includeBody: false,
			});
			return create(ListMemoriesResponseSchema, {
				memories,
				total,
				budget: explicitAgent
					? ctrl.store.memories.agentStartupBudget(explicitAgent.id)
					: ctrl.store.memories.startupBudget(project),
			});
		},

		getMemories(req) {
			if (req.refs.length === 0) {
				throw hotbedError(
					ErrorCode.InvalidArgs,
					"name at least one memory ID or slug",
				).withSuggestion("hotbed memory ls");
			}
			const activeProject = resolveOptionalProject(req);
			const callerAgent = resolveCallerAgent(req.t3codeThreadId, req.sessionId);
			const memories: Memory[] = [];
			const seen = new Set<number>();
			for (const ref of req.refs) {
				const m = resolveRef(ref, activeProject, callerAgent);
				if (!seen.has(m.id)) {
					seen.add(m.id);
					// Justification / provenance rationale is pure metadata for humans and auditing,
					// not returned in context when reading memories.
					if (m.provenance) m.provenance.rationale = "";
					if (m.proposed) m.proposed.reason = "";
					memories.push(m);
				}
			}
			return create(GetMemoriesResponseSchema, { memories });
		},

		showMemory(req) {
			const activeProject = resolveOptionalProject(req);
			const callerAgent = resolveCallerAgent(req.t3codeThreadId, req.sessionId);
			const m = resolveRef(req.ref, activeProject, callerAgent);
			m.history = ctrl.store.memories.history(m.id);
			return m;
		},

		reviseMemory(req, ctx) {
			const explicitScopes = [
				req.global ? "--global" : "",
				req.project ? "--project" : "",
				req.agent.trim() ? "--agent" : "",
			].filter(Boolean);
			if (explicitScopes.length > 1) {
				throw hotbedError(
					ErrorCode.InvalidArgs,
					`give at most one of ${explicitScopes.join(", ")}`,
				);
			}
			if (req.global && req.repo !== undefined && req.repo.trim()) {
				throw hotbedError(ErrorCode.InvalidArgs, "a global memory cannot be scoped to a repo");
			}
			if (req.agent.trim() && req.repo !== undefined && req.repo.trim()) {
				throw hotbedError(
					ErrorCode.InvalidArgs,
					"an agent-scoped memory cannot be scoped to a repo",
				);
			}
			const { by, project } = ctrl.userStamp(getCaller(ctx.values), req.sessionId, "");
			const authorThreadId = callerT3ThreadId(req.sessionId, req.t3codeThreadId);
			const callerAgent = resolveCallerAgent(req.t3codeThreadId, req.sessionId);
			if (req.agent.trim()) {
				throw hotbedError(
					ErrorCode.PlatformNotSupported,
					"assigning a hotbed memory to a persistent agent scope is disabled; use Dockyard 7 workstream notes and checkpoints instead",
				).withSuggestion(
					"store coordinator notes via d7_add_workstream_item (kind: note) or move this memory to a project or global scope",
				);
			}
			const before: {
				scope: MemoryScope;
				project: string;
				agentId: number;
				whenFilesKey: string;
				revokeNotice: MemoryBridgeNotice | null;
			} = {
				scope: MemoryScope.UNSPECIFIED,
				project: "",
				agentId: 0,
				whenFilesKey: "",
				revokeNotice: null,
			};
			const mayChangeWhenFiles =
				req.replaceContent || req.replaceWhenFiles || (req.content?.whenFiles.length ?? 0) > 0;
			const updated = ctrl.store.memories.change(req.id, "edited", by, (item) => {
				if (item.scope === MemoryScope.PROJECT) {
					inProject("memory", item.id, item.project, project, by);
				} else if (item.scope === MemoryScope.AGENT) {
					inAgent(item, callerAgent, by);
				}
				checkMemoryRevision(item, req.ifRevision);

				before.scope = item.scope;
				before.project = item.project;
				before.agentId = item.agentId;
				before.whenFilesKey = (item.content?.whenFiles ?? []).join("\0");
				const wasNonGlobal = item.scope !== MemoryScope.GLOBAL;

				if (
					item.state === MemoryState.APPROVED &&
					(mayChangeWhenFiles || req.global || Boolean(req.project))
				) {
					before.revokeNotice = buildMemoryBridgeNotice(item, "unscoped", {
						authorThreadId,
						includeSupersedes: false,
					});
				}

				if (req.global) {
					item.scope = MemoryScope.GLOBAL;
					item.project = "";
					item.agentId = 0;
					item.agentSlug = "";
					item.repo = "";
				} else if (req.project) {
					const targetProj = ctrl.store.projects.get(req.project);
					const projectChanged =
						item.scope !== MemoryScope.PROJECT || item.project !== targetProj.name;
					item.scope = MemoryScope.PROJECT;
					item.project = targetProj.name;
					item.agentId = 0;
					item.agentSlug = "";
					if (req.repo !== undefined) {
						item.repo = req.repo.trim() ? projectRepo(targetProj, req.repo.trim(), "") : "";
					} else if (projectChanged && item.repo && !targetProj.repos.includes(item.repo)) {
						item.repo = "";
					}
				} else if (req.repo !== undefined) {
					if (item.scope === MemoryScope.GLOBAL || item.scope === MemoryScope.AGENT) {
						if (req.repo.trim()) {
							throw hotbedError(
								ErrorCode.InvalidArgs,
								`a ${item.scope === MemoryScope.AGENT ? "persistent-agent" : "global"} memory cannot be scoped to a repo`,
							);
						}
						item.repo = "";
					} else {
						const curProj = ctrl.store.projects.get(item.project);
						item.repo = req.repo.trim() ? projectRepo(curProj, req.repo.trim(), "") : "";
					}
				}

				item.content = mergeContent(item.content!, req.content, {
					replaceContent: req.replaceContent,
					clearTitle: req.clearTitle,
					replaceTags: req.replaceTags,
					replaceWhenFiles: req.replaceWhenFiles,
				});

				if (req.rationale !== undefined) {
					if (!item.provenance) item.provenance = create(MemoryProvenanceSchema);
					item.provenance.rationale = req.rationale.trim();
				}

				item.edited = by;
				if (wasNonGlobal && item.scope === MemoryScope.GLOBAL) {
					return "promoted";
				}
			});
			const afterWhenFilesKey = (updated.content?.whenFiles ?? []).join("\0");
			const visibilityChanged =
				before.scope !== updated.scope ||
				before.project !== updated.project ||
				before.agentId !== updated.agentId ||
				before.whenFilesKey !== afterWhenFilesKey;
			if (visibilityChanged) {
				const deliveryEvent: MemoryBridgeEvent =
					before.scope !== MemoryScope.GLOBAL && updated.scope === MemoryScope.GLOBAL
						? "promoted"
						: "moved";
				const afterNotice =
					updated.state === MemoryState.APPROVED
						? buildMemoryBridgeNotice(updated, deliveryEvent, { authorThreadId })
						: null;
				const beforeThreads = new Set(
					(before.revokeNotice?.targets ?? []).map((t) => t.t3codeThreadId),
				);
				const afterThreads = new Set((afterNotice?.targets ?? []).map((t) => t.t3codeThreadId));
				if (before.revokeNotice) {
					before.revokeNotice.targets = before.revokeNotice.targets.filter(
						(t) => !afterThreads.has(t.t3codeThreadId),
					);
					if (before.revokeNotice.targets.length > 0) {
						if (before.revokeNotice.memory) {
							before.revokeNotice.memory.revision = updated.revision;
							before.revokeNotice.memory.updatedAt = updated.updatedAt;
						}
						ctrl.questionBridge?.broadcastMemory(before.revokeNotice);
					}
				}
				if (afterNotice) {
					afterNotice.targets = afterNotice.targets.filter(
						(t) => !beforeThreads.has(t.t3codeThreadId),
					);
					if (afterNotice.targets.length > 0) {
						ctrl.questionBridge?.broadcastMemory(afterNotice);
					}
				}
			}
			return updated;
		},

		archiveMemory(req, ctx) {
			const reason = req.reason.trim();
			const { by, project } = ctrl.userStamp(getCaller(ctx.values), req.sessionId, reason);
			const authorThreadId = callerT3ThreadId(req.sessionId, req.t3codeThreadId);
			const callerAgent = resolveCallerAgent(req.t3codeThreadId, req.sessionId);
			const rev: { notice: MemoryBridgeNotice | null } = { notice: null };
			const archived = ctrl.store.memories.change(req.id, "archived", by, (item) => {
				if (item.scope === MemoryScope.PROJECT) {
					inProject("memory", item.id, item.project, project, by);
				} else if (item.scope === MemoryScope.AGENT) {
					inAgent(item, callerAgent, by);
				}
				if (item.scope !== MemoryScope.AGENT && by.actorKind === ActorKind.AGENT && !reason) {
					throw hotbedError(
						ErrorCode.InvalidArgs,
						"give --reason explaining why this memory is being archived",
					).withSuggestion('pass --reason "..."');
				}
				checkMemoryRevision(item, req.ifRevision);
				if (item.state !== MemoryState.APPROVED) {
					throw hotbedError(
						ErrorCode.Conflict,
						`memory #${item.id} is ${enumWord(MemoryStateSchema, item.state)}; only an active memory can be archived`,
					);
				}
				rev.notice = buildMemoryBridgeNotice(item, "archived", {
					authorThreadId,
					reason,
					includeSupersedes: false,
				});
				item.state = MemoryState.ARCHIVED;
				item.archived = by;
			});
			if (rev.notice) {
				if (rev.notice.memory) {
					rev.notice.memory.revision = archived.revision;
					rev.notice.memory.updatedAt = archived.updatedAt;
				}
				ctrl.questionBridge?.broadcastMemory(rev.notice);
			}
			return archived;
		},

		restoreMemory(req, ctx) {
			const { by, project } = ctrl.userStamp(getCaller(ctx.values), req.sessionId, "");
			const callerAgent = resolveCallerAgent(req.t3codeThreadId, req.sessionId);
			const before: { state: MemoryState; archivedAt: bigint } = {
				state: MemoryState.UNSPECIFIED,
				archivedAt: 0n,
			};
			const restored = ctrl.store.memories.change(req.id, "restored", by, (item) => {
				if (item.scope === MemoryScope.PROJECT) {
					inProject("memory", item.id, item.project, project, by);
				} else if (item.scope === MemoryScope.AGENT) {
					inAgent(item, callerAgent, by);
				}
				checkMemoryRevision(item, req.ifRevision);
				if (
					item.state !== MemoryState.ARCHIVED &&
					item.state !== MemoryState.REJECTED &&
					item.state !== MemoryState.WITHDRAWN
				) {
					throw hotbedError(
						ErrorCode.Conflict,
						`memory #${item.id} is ${enumWord(MemoryStateSchema, item.state)}; only archived, rejected, or withdrawn memories can be restored`,
					);
				}
				before.state = item.state;
				before.archivedAt = item.archived?.at ?? 0n;
				item.state = MemoryState.APPROVED;
				item.archived = undefined;
				item.decided = by;
			});
			notifyLiveT3Sessions(restored, "restored", {
				authorThreadId: callerT3ThreadId(req.sessionId, req.t3codeThreadId),
				minStartedAt:
					before.state === MemoryState.ARCHIVED && before.archivedAt > 0n
						? before.archivedAt
						: undefined,
			});
			return restored;
		},

		deleteMemory(req, ctx) {
			const { by, project } = ctrl.userStamp(getCaller(ctx.values), req.sessionId, "");
			const authorThreadId = callerT3ThreadId(req.sessionId, req.t3codeThreadId);
			const callerAgent = resolveCallerAgent(req.t3codeThreadId, req.sessionId);
			const rev: { notice: MemoryBridgeNotice | null } = { notice: null };
			const deleted = ctrl.store.memories.delete(req.id, (item) => {
				if (item.scope === MemoryScope.PROJECT) {
					inProject("memory", item.id, item.project, project, by);
				} else if (item.scope === MemoryScope.AGENT) {
					inAgent(item, callerAgent, by);
				}
				checkMemoryRevision(item, req.ifRevision);
				rev.notice = buildMemoryBridgeNotice(item, "deleted", {
					authorThreadId,
					includeSupersedes: false,
				});
			});
			if (rev.notice) {
				if (rev.notice.memory) {
					rev.notice.memory.updatedAt = by.at;
				}
				ctrl.questionBridge?.broadcastMemory(rev.notice);
			}
			return deleted;
		},

		moveMemory(req, ctx) {
			const { by, project } = ctrl.userStamp(getCaller(ctx.values), req.sessionId, "");
			const callerAgent = resolveCallerAgent(req.t3codeThreadId, req.sessionId);
			let place: { before?: number; first?: boolean } = {};
			if (req.place.case === "before") {
				if (req.place.value === req.id) {
					throw hotbedError(ErrorCode.InvalidArgs, `memory #${req.id} cannot go before itself`);
				}
				place = { before: req.place.value };
			} else if (req.place.case === "first") {
				place = { first: req.place.value };
			} else if (req.place.case !== "last" || !req.place.value) {
				throw hotbedError(
					ErrorCode.InvalidArgs,
					`say where memory #${req.id} goes: before another, first or last`,
				);
			}
			return ctrl.store.memories.move(req.id, place, by, (m, before) => {
				if (m.scope === MemoryScope.PROJECT) {
					inProject("memory", m.id, m.project, project, by);
				} else if (m.scope === MemoryScope.AGENT) {
					inAgent(m, callerAgent, by);
				}
				if (m.state !== MemoryState.APPROVED) {
					throw hotbedError(
						ErrorCode.Conflict,
						`memory #${m.id} is ${enumWord(MemoryStateSchema, m.state)}: only active memories can be moved`,
					);
				}
				if (before && before.state !== MemoryState.APPROVED) {
					throw hotbedError(
						ErrorCode.Conflict,
						`memory #${before.id} is ${enumWord(MemoryStateSchema, before.state)}: only active memories have a place in the order`,
					);
				}
			});
		},
	};
}
