import type { ServiceImpl } from "@connectrpc/connect";
import { create } from "@bufbuild/protobuf";
import {
	AgentService,
	ListAgentMessagesResponseSchema,
	ListAgentsResponseSchema,
	type PersistentAgent,
} from "../gen/hotbed/v1/hotbed_pb.ts";
import type { ControllerContext } from "../context.ts";
import { ErrorCode, hotbedError } from "../errors.ts";

function persistentAgentsDisabledError() {
	return hotbedError(
		ErrorCode.PlatformNotSupported,
		"hotbed persistent agents are disabled; use Dockyard 7 persistent-agent workstreams instead",
	).withSuggestion(
		"publish a workstream with persistentAgent in Dockyard 7 (d7_create_workstream / d7_update_workstream) and assign its coordinator (d7_set_workstream_coordinator), or file tasks with d7_suggest_task / d7_add_workstream_item; historical Hotbed records stay readable via `hotbed agent ls`, `show`, and `messages`",
	);
}

export function createAgentService(ctrl: ControllerContext): ServiceImpl<typeof AgentService> {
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
	): PersistentAgent {
		const ref = rawRef.trim();
		if (!ref) {
			const tid = callerThreadId(callerT3ThreadId, sessionId);
			if (!tid) {
				throw hotbedError(
					ErrorCode.InvalidArgs,
					"specify an agent ID, slug, or T3 thread ID",
				).withSuggestion("hotbed agent ls");
			}
			const found = ctrl.store.agents.findAnyByT3CodeThread(tid);
			if (!found) {
				throw hotbedError(
					ErrorCode.NotFound,
					`this T3 thread (${tid}) does not have a historical persistent agent record`,
				).withSuggestion("hotbed agent ls");
			}
			return found;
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

	return {
		setAgent() {
			throw persistentAgentsDisabledError();
		},

		takeoverAgent() {
			throw persistentAgentsDisabledError();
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

		editAgent() {
			throw persistentAgentsDisabledError();
		},

		archiveAgent() {
			throw persistentAgentsDisabledError();
		},

		restoreAgent() {
			throw persistentAgentsDisabledError();
		},

		deleteAgent() {
			throw persistentAgentsDisabledError();
		},

		moveAgent() {
			throw persistentAgentsDisabledError();
		},

		sendAgentMessage() {
			throw persistentAgentsDisabledError();
		},

		listAgentMessages(req) {
			const agent = resolveRef(req.ref, req.callerT3codeThreadId, req.sessionId);
			const messages = ctrl.store.agents.listMessages(agent.id, req.limit || 50);
			return create(ListAgentMessagesResponseSchema, { messages });
		},
	};
}
