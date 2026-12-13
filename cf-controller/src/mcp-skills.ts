/// <reference types="vite/client" />
import {
	ProtocolError,
	ProtocolErrorCode,
	type ServerExtension,
	type Resource,
} from "@modelcontextprotocol/server";
import { fromJson, type JsonValue } from "@bufbuild/protobuf";
import { z } from "zod";
import {
	ListSkillsResponseSchema,
	GetSkillResponseSchema,
	SkillSchema,
	type Skill,
} from "./gen/hotbed/v1/hotbed_pb.ts";
import { base64Encode } from "@bufbuild/protobuf/wire";
import {
	isBinaryBytes,
	parseSimpleFrontmatter,
	sha256Digest,
	inferMimeType,
} from "./services/skills.ts";
import type { Call } from "./mcp-tools.ts";

const markdown = import.meta.glob<string>(
	["../../skills/*/SKILL.md", "../../skills/*/references/**/*.md"],
	{ eager: true, query: "?raw", import: "default" },
);
const files = new Map(
	Object.entries(markdown).map(([path, text]) => [
		path.replace("../../skills/", "skill://builtin/"),
		text,
	]),
);
const index = "/SKILL.md";
const cache = { ttlMs: 30000, cacheScope: "private" as const };
const pageParams = z.object({ cursor: z.string().optional() });
const uriParams = z.object({ uri: z.string() });

function page<T>(items: T[], cursor?: string) {
	const offset = cursor ? Number(cursor.slice(7)) : 0;
	if (
		cursor &&
		(!Number.isSafeInteger(offset) ||
			offset < 0 ||
			offset > items.length ||
			cursor !== "offset:" + offset)
	)
		throw new ProtocolError(ProtocolErrorCode.InvalidParams, "Invalid cursor");
	return {
		items: items.slice(offset, offset + 100),
		nextCursor: offset + 100 < items.length ? "offset:" + (offset + 100) : undefined,
	};
}

function missing(): never {
	throw new ProtocolError(-32002, "Unknown skill resource");
}
function manifest(skill: Skill) {
	const root = skill.uri.slice(0, -index.length);
	const frontmatter = skill.frontmatterJson
		? (JSON.parse(skill.frontmatterJson) as Record<string, JsonValue>)
		: { name: skill.name, description: skill.description };
	return {
		uri: skill.uri,
		frontmatter,
		resources: skill.files.map((f) => ({
			uri: root + "/" + f.path,
			digest: f.digest,
			size: Number(f.size),
		})),
	};
}

let builtins: ReturnType<typeof manifest>[] | undefined;
async function builtinSkills() {
	if (builtins) return builtins;
	const result: ReturnType<typeof manifest>[] = [];
	for (const [uri, text] of files) {
		if (!uri.endsWith(index)) continue;
		const root = uri.slice(0, -index.length) + "/";
		const resources = [];
		for (const [path, body] of files) {
			if (!path.startsWith(root)) continue;
			const bytes = new TextEncoder().encode(body);
			resources.push({ uri: path, digest: await sha256Digest(bytes), size: bytes.length });
		}
		result.push({
			uri,
			frontmatter: parseSimpleFrontmatter(text) as Record<string, JsonValue>,
			resources,
		});
	}
	return (builtins = result);
}

export function skillExtension(call: Call, project: string | null): ServerExtension {
	async function list() {
		const stored = await call(
			"/hotbed.v1.SkillService/ListSkills",
			project ? { project } : { scope: "SKILL_SCOPE_GLOBAL" },
		);
		const { skills } = fromJson(ListSkillsResponseSchema, stored as JsonValue);
		return [...skills.map(manifest), ...(await builtinSkills())];
	}
	function visible(uri: string) {
		return (
			uri.startsWith("skill://global/") ||
			Boolean(project && uri.startsWith("skill://" + project + "/"))
		);
	}
	async function get(uri: string) {
		if (uri.startsWith("skill://builtin/"))
			return (await builtinSkills()).find((s) => s.uri === uri) ?? missing();
		if (!uri.endsWith(index) || !visible(uri)) return missing();
		const response = await call("/hotbed.v1.SkillService/ShowSkill", { ref: uri });
		return manifest(fromJson(SkillSchema, response as JsonValue));
	}
	async function read(uri: string) {
		const text = files.get(uri);
		if (text !== undefined) return { uri, text, mimeType: "text/markdown" };
		const match = /^(skill:\/\/[^/]+\/[^/]+)\/(.+)$/.exec(uri);
		if (!match || match[1].startsWith("skill://builtin/")) return missing();
		const ref = match[1] + index;
		const path = match[2];
		if (!visible(ref)) return missing();
		const response = await call("/hotbed.v1.SkillService/GetSkill", { ref, path });
		const [file] = fromJson(GetSkillResponseSchema, response as JsonValue).files;
		if (!file) return missing();
		const mimeType = file.mimeType;
		return isBinaryBytes(file.content)
			? { uri, mimeType, blob: base64Encode(file.content) }
			: { uri, mimeType, text: new TextDecoder().decode(file.content) };
	}
	return {
		id: "io.modelcontextprotocol/skills",
		setup(ctx) {
			ctx.capability({ directoryRead: true });
			ctx.setRequestHandler("skills/list", { params: pageParams }, async ({ cursor }) => {
				const { items: skills, nextCursor } = page(await list(), cursor);
				return { ...cache, skills, nextCursor };
			});
			ctx.setRequestHandler("skills/get", { params: uriParams }, async ({ uri }) => ({
				...cache,
				skill: await get(uri),
			}));
			ctx.setRequestHandler(
				"resources/directory/read",
				{ params: uriParams.extend(pageParams.shape) },
				async ({ uri, cursor }) => {
					const root = /^skill:\/\/[^/]+\/[^/]+/.exec(uri)?.[0];
					if (!root) return missing();
					const children = new Map<string, Resource>();
					const prefix = uri.replace(/\/$/, "") + "/";
					for (const file of (await get(root + index)).resources) {
						if (!file.uri.startsWith(prefix)) continue;
						const [name, child] = file.uri.slice(prefix.length).split("/");
						children.set(
							name,
							child
								? { uri: prefix + name, name, mimeType: "inode/directory" }
								: { ...file, name, mimeType: inferMimeType(name, false) },
						);
					}
					if (!children.size) return missing();
					const { items: resources, nextCursor } = page([...children.values()], cursor);
					return { ...cache, resources, nextCursor };
				},
			);
			const server = ctx.mcp.server;
			server.registerCapabilities({ resources: {} });
			server.setRequestHandler("resources/templates/list", () => ({
				resourceTemplates: [
					{ name: "Hotbed Skill File", uriTemplate: "skill://{scope}/{name}/{+path}" },
				],
			}));
			server.setRequestHandler("resources/list", async ({ params }) => {
				const { items, nextCursor } = page(await list(), params?.cursor);
				return {
					resources: items.map(({ uri, frontmatter }) => ({
						uri,
						name: typeof frontmatter.name === "string" ? frontmatter.name : uri,
						description:
							typeof frontmatter.description === "string" ? frontmatter.description : undefined,
						mimeType: "text/markdown",
					})),
					nextCursor,
				};
			});
			server.setRequestHandler("resources/read", async ({ params }) => ({
				contents: [await read(params.uri)],
			}));
		},
	};
}
