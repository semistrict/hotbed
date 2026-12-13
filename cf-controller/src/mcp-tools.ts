import {
	ProtocolError,
	ProtocolErrorCode,
	type McpServer,
	type Tool,
} from "@modelcontextprotocol/server";
import catalog from "./gen/mcp-tools.json?raw";
import type { ConnectFetchDispatcher } from "./connect-adapter.ts";
import type { CallerIdentity } from "./auth.ts";

type ObjectValue = Record<string, unknown>;
interface Binding {
	path: string[];
	fallback?: unknown;
	words?: Record<string, number>;
	every?: string;
	on?: unknown;
	unless?: string;
}
interface Command {
	tool: Tool;
	procedure: string;
	fixed: ObjectValue;
	bindings: Record<string, Binding>;
}

const commands = new Map<string, Command>();
for (const entry of JSON.parse(catalog) as Command[]) commands.set(entry.tool.name, entry);

// Stdio binds a session to the process. A hosted MCP request is independent,
// so clients start a Hotbed session and supply its id on subsequent calls.
function sessionTool(
	action: "start" | "end",
	description: string,
	fields: string[],
	project?: string | null,
): Command {
	const name = "session_" + action;
	return {
		procedure: "/hotbed.v1.SessionService/" + (action === "start" ? "StartSession" : "EndSession"),
		fixed: project ? { project } : {},
		bindings: Object.fromEntries(fields.map((field) => [field, { path: [field] }])),
		tool: {
			name,
			description,
			inputSchema: {
				type: "object",
				properties: Object.fromEntries(fields.map((field) => [field, { type: "string" }])),
				required: project ? [] : [fields[0]],
				additionalProperties: false,
			},
		},
	};
}
function startSession(project: string | null) {
	return sessionTool(
		"start",
		"Start a Hotbed session for a project. Pass its id as session on subsequent tools.",
		["project", "agent", "model"],
		project,
	);
}
const endSession = sessionTool("end", "End a Hotbed session and release its workspaces.", ["id"]);
commands.set(endSession.tool.name, endSession);

export type Call = (procedure: string, input: ObjectValue) => Promise<ObjectValue>;

export function controllerCall(
	request: Request,
	dispatcher: ConnectFetchDispatcher,
	caller: CallerIdentity,
	build: number,
): Call {
	return async (procedure, input) => {
		const response = await dispatcher.handle(
			new Request(new URL(procedure, request.url), {
				method: "POST",
				headers: { "Content-Type": "application/json", "Connect-Protocol-Version": "1" },
				body: JSON.stringify(input),
				signal: request.signal,
			}),
			caller,
			build,
		);
		const result = await response.json<ObjectValue>();
		if (!response.ok)
			throw new Error(
				typeof result.message === "string" ? result.message : "Hotbed request failed",
			);
		return result;
	};
}

function bind({ tool, fixed, bindings }: Command, args: ObjectValue) {
	for (const field of Object.keys(args)) {
		if (!Object.hasOwn(bindings, field)) throw new Error("Unknown argument " + field);
	}
	for (const field of tool.inputSchema.required ?? []) {
		if (!Object.hasOwn(args, field)) throw new Error("Missing argument " + field);
	}
	const request = { ...fixed };
	for (const [key, { path, words, every, on, fallback, unless }] of Object.entries(bindings)) {
		let value = Object.hasOwn(args, key)
			? args[key]
			: unless && Object.hasOwn(args, unless)
				? undefined
				: fallback;
		if (value === undefined) continue;
		if (on !== undefined) {
			if (value === false) continue;
			if (value !== true) throw new Error("Expected a boolean for " + key);
			value = on;
		} else if (words) {
			const decode = (word: unknown) => {
				if (typeof word !== "string" || !Object.hasOwn(words, word))
					throw new Error("Invalid value for " + key);
				return words[word];
			};
			value = Array.isArray(value)
				? every && value.includes(every)
					? Object.values(words)
					: value.map(decode)
				: decode(value);
		}
		let target = request;
		for (const part of path.slice(0, -1)) target = (target[part] ??= {}) as ObjectValue;
		target[path[path.length - 1]] = value;
	}
	return request;
}

export function registerTools(mcp: McpServer, call: Call, project: string | null) {
	const start = startSession(project);
	mcp.server.registerCapabilities({ tools: {} });
	mcp.server.setRequestHandler("tools/list", () => ({
		tools: [start.tool, ...Array.from(commands.values(), ({ tool }) => tool)],
	}));
	mcp.server.setRequestHandler("tools/call", async ({ params }) => {
		const command = params.name === start.tool.name ? start : commands.get(params.name);
		if (!command) throw new ProtocolError(ProtocolErrorCode.InvalidParams, "Unknown Hotbed tool");
		try {
			const result = await call(command.procedure, bind(command, params.arguments ?? {}));
			return {
				content: [{ type: "text" as const, text: JSON.stringify(result) }],
				structuredContent: result,
			};
		} catch (error) {
			return {
				isError: true,
				content: [
					{
						type: "text" as const,
						text: error instanceof Error ? error.message : "Hotbed request failed",
					},
				],
			};
		}
	});
}
