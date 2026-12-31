import { z } from "zod";
import type { ControllerEnv } from "./controller-do.ts";
import { doNameForOrg } from "./orgs.ts";
import {
	workerTunnelDoName,
	INTERNAL_TUNNEL_AUTHORIZED_HEADER,
	INTERNAL_TUNNEL_HOST_HEADER,
	INTERNAL_TUNNEL_NODE_ID_HEADER,
} from "./worker-tunnel-do.ts";

const principal = z.object({
	org: z.string().regex(/^[A-Za-z0-9_-]{1,128}$/),
	owner: z.string().regex(/^[A-Za-z0-9_-]{1,64}$/),
	images: z.array(z.string()),
});
const route =
	/^\/v1\/sandboxes\/([0-9a-f]{32})\/(?:(create|inspect|stop|renew|migrate|exec)|ports\/([1-9]\d{0,4})(\/.*)?)$/;

async function readControl(request: Request) {
	const reader = request.body?.getReader();
	if (!reader) return "";
	const decoder = new TextDecoder("utf-8", { fatal: true, ignoreBOM: false });
	let body = "",
		size = 0;
	for (;;) {
		const { value, done } = await reader.read();
		if (done) return body + decoder.decode();
		size += value.length;
		if (size > 256 * 1024) {
			await reader.cancel();
			return null;
		}
		body += decoder.decode(value, { stream: true });
	}
}

export async function sandboxRoute(
	request: Request,
	url: URL,
	env: ControllerEnv,
): Promise<Response> {
	const fail = (status: number) =>
		new Response(null, {
			status,
			headers: {
				"Cache-Control": "no-store",
				...(status === 410 ? { "X-Sandbox-State": "gone" } : {}),
			},
		});
	const key = request.headers.get("X-Sandbox-Key") ?? "";
	if (!/^[0-9a-f]{64}$/.test(key) || !env.SANDBOX_CLIENTS) return fail(403);
	try {
		const hash = await crypto.subtle.digest("SHA-256", new TextEncoder().encode(key));
		const digest = Array.from(new Uint8Array(hash), (b) => b.toString(16).padStart(2, "0")).join(
			"",
		);
		const auth = principal.safeParse(JSON.parse(env.SANDBOX_CLIENTS)[digest]);
		if (!auth.success) return fail(403);
		const caller = auth.data;
		const match = route.exec(url.pathname);
		if (!match) return fail(400);
		const [, id, control, num, path] = match;
		const op = control ?? "ports",
			port = Number(num ?? 0);
		const ws = request.headers.get("Upgrade")?.toLowerCase() === "websocket";
		if (op !== "ports" && (ws || request.method !== (op === "inspect" ? "GET" : "POST")))
			return fail(405);
		if (port > 65535 || port === 80) return fail(400);
		const body = op === "ports" || op === "exec" ? "" : await readControl(request);
		if (body === null) return fail(413);
		const controller = env.CONTROLLER.getByName(doNameForOrg(caller.org, env));
		const result = await controller.sandbox({ caller, id, port, op, body });
		if (result.status !== 200) return fail(result.status);
		if (!result.route)
			return Response.json(
				{ id, state: result.state, expiresAt: result.expiresAt },
				{ headers: { "Cache-Control": "no-store" } },
			);
		const { node, name, cluster } = result.route;
		const target = env.WORKER_TUNNEL.getByName(workerTunnelDoName(cluster, node));
		const headers = new Headers(request.headers);
		const keys = Array.from(headers.keys());
		for (const k of keys) {
			if (k.toLowerCase().startsWith("x-sandbox-") || k.toLowerCase().startsWith("x-hotbed-"))
				headers.delete(k);
		}
		headers.delete("host");
		headers.delete("authorization");
		headers.set(INTERNAL_TUNNEL_AUTHORIZED_HEADER, "1");
		headers.set(INTERNAL_TUNNEL_NODE_ID_HEADER, node);
		headers.set(INTERNAL_TUNNEL_HOST_HEADER, node);
		// Construct the destination from the verified lease. No caller-selected
		// authority, control port, control method or management path.
		const suffix = op === "exec" ? "80/exec" : String(port) + (path ?? "/") + url.search;
		const upstream = new Request(url.origin + "/proxy/" + name + "/" + suffix, {
			method: request.method,
			headers,
			body: request.body,
			redirect: "manual",
		});
		const res = ws ? await target.fetch(upstream) : await target.handleProxyHttpRequest(upstream);
		const out = new Headers(res.headers);
		out.delete("X-Sandbox-State");
		out.delete("X-Sandbox-Key");
		out.delete("Set-Cookie");
		out.set("Cache-Control", "no-store");
		return new Response(res.body, { status: res.status, headers: out, webSocket: res.webSocket });
	} catch {
		return fail(503);
	}
}
