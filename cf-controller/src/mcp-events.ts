import {
	createMcpHandler,
	McpServer,
	ProtocolError,
	ProtocolErrorCode,
	type ServerExtension,
} from "@modelcontextprotocol/server";
import { skillExtension } from "./mcp-skills.ts";
import { registerTools, type Call, type RecordCall } from "./mcp-tools.ts";
import { z } from "zod";
import type { QuestionStore } from "./store/questions.ts";

const ANSWER = "question.answered";
const questionId = z.int32().positive();
const input = z.strictObject({ questionId });
const payload = z.object({
	questionId,
	revision: z.string(),
	answer: z
		.object({ picked: z.array(z.string()), other: z.string(), notes: z.string() })
		.optional(),
	answerOmitted: z
		.literal(true)
		.describe("Large answer. Read this revision with question show.")
		.optional(),
});
const descriptor = {
	name: ANSWER,
	description:
		"An answer or correction to one Hotbed question. Use maxAgeMs to include recent answers.",
	delivery: ["poll"],
	inputSchema: z.toJSONSchema(input),
	payloadSchema: z.toJSONSchema(payload),
};
const listParams = z.object({ cursor: z.null().optional() });
const pollParams = z.object({
	name: z.string(),
	arguments: input,
	cursor: z.string().max(4096).nullish(),
	maxAgeMs: z.int().nonnegative().optional(),
	maxEvents: z.int().positive().default(20),
});

function poll(
	questions: QuestionStore,
	org: string,
	now: number,
	params: z.output<typeof pollParams>,
) {
	const {
		cursor,
		maxAgeMs,
		maxEvents,
		arguments: { questionId: qid },
	} = params;
	const prefix = ANSWER + ":" + org + ":" + qid + ":";
	let after = 0;
	if (cursor != null) {
		if (!cursor.startsWith(prefix))
			throw new ProtocolError(
				ProtocolErrorCode.InvalidParams,
				"Cursor does not belong to this question",
			);
		const position = cursor.slice(prefix.length);
		after = Number(position);
		if (
			!Number.isSafeInteger(after) ||
			after < 0 ||
			String(after) !== position ||
			after > questions.answerPosition(qid)
		)
			throw new ProtocolError(ProtocolErrorCode.InvalidParams, "Invalid answer cursor");
	}
	// A null cursor starts at the current end. A replay starts just before the
	// window. Only the durable sequence orders answers made in the same millisecond.
	let truncated = false;
	if (maxAgeMs !== undefined) {
		const boundary = questions.answerPosition(qid, now - maxAgeMs);
		truncated = cursor != null && after < boundary;
		after = Math.max(after, boundary);
	} else if (cursor == null) {
		after = questions.answerPosition(qid);
	}

	const limit = Math.min(20, maxEvents);
	const rows = questions.answersAfter(qid, after, limit + 1);
	const events = rows.slice(0, limit).map(({ seq, at, question }) => {
		const { picked, other, notes } = question.answer!;
		const answer = { picked, other, notes };
		// Stay below the client's 1 MiB page limit even for 20 large free-text answers.
		const content =
			new TextEncoder().encode(JSON.stringify(answer)).length > 48_000
				? { answerOmitted: true as const }
				: { answer };
		return {
			eventId: prefix + seq,
			name: ANSWER,
			timestamp: new Date(at).toISOString(),
			data: { questionId: qid, revision: String(question.revision), ...content } satisfies z.output<
				typeof payload
			>,
		};
	});
	return {
		events,
		cursor: events.at(-1)?.eventId ?? prefix + after,
		hasMore: rows.length > limit,
		truncated,
		nextPollMs: 5000,
	};
}

/** Stateless HTTP MCP. The controller holds history, never a subscription or a delivery target. */
export async function handleMcp(
	request: Request,
	questions: QuestionStore,
	org: string,
	now: () => number,
	call: Call,
	record: RecordCall,
): Promise<Response> {
	if (
		request.headers.has("Origin") &&
		request.headers.get("Origin") !== new URL(request.url).origin
	)
		return new Response(null, { status: 403 });

	let headerMismatch = false;
	const events: ServerExtension = {
		id: "io.modelcontextprotocol/events",
		setup(ctx) {
			ctx.setRequestHandler("events/list", { params: listParams }, () => ({
				events: [descriptor],
			}));
			ctx.setRequestHandler("events/poll", { params: pollParams }, (params) => {
				// The SDK checks Mcp-Name for core methods. Extensions own their routing headers.
				if (request.headers.get("Mcp-Name") !== params.name) {
					headerMismatch = true;
					throw new ProtocolError(-32020, "Mcp-Name must match the event name");
				}
				if (params.name !== ANSWER)
					throw new ProtocolError(-32023, "Unknown event", { kind: "event" });
				return poll(questions, org, now(), params);
			});
		},
	};
	const handler = createMcpHandler(
		() => {
			const project = new URL(request.url).searchParams.get("project")?.trim() || null;
			const skills = skillExtension(call, project);
			const server = new McpServer(
				{ name: "hotbed", version: "1.0.0" },
				{ extensions: [events, skills] },
			);
			registerTools(server, call, project, now, record);
			return server;
		},
		{ legacy: "stateless", maxRequestBodySize: 24 * 1024 * 1024 },
	);
	const response = await handler.fetch(request);
	const headers = new Headers(response.headers);
	headers.set("Cache-Control", "no-store");
	return new Response(response.body, { status: headerMismatch ? 400 : response.status, headers });
}
