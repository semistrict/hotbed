import { z } from "zod";
import { bouncerClient, type BouncerEnv } from "./bouncer.ts";
import { address } from "./store/d7.ts";

export const resource = "https://d7.semistrict.com/api/v1";
const id = z
	.string()
	.min(1)
	.refine((v) => v !== "." && v !== "..");
const thread = z.object({ id, environmentId: id, url: z.string(), activeRunId: id.nullish() });
const link = z.object({
	id,
	status: z.enum(["pending", "active", "revoked", "expired"]),
	organizationId: id.optional(),
	approvalUrl: z.string().optional(),
	notifications: z.boolean().default(false),
	launches: z.boolean().default(false),
	managementUrl: z.string().optional(),
});
const receipt = z.object({
	id,
	status: z.enum(["queued", "accepted", "cancelled", "failed"]),
	reason: z.string().optional(),
	validationRequired: z.boolean().optional(),
	threadId: id.optional(),
	environmentId: id.optional(),
});

export type D7Receipt = z.infer<typeof receipt>;
export type D7Notice = { kind: "notice"; mode: "queue"; text: string } & (
	| { event: "question" | "intervention"; wake: "idle" }
	| { event: "memory" | "agent"; wake: "running"; runId: string }
	| { event: "agent_message"; wake: "always" }
	| {
			event: "ci_failure";
			wake: "always";
			expiresAt: number;
			pullRequest: { url: string; headSha: string };
	  }
);
export type D7Launch = {
	threadId: string;
	environmentId: string;
	title: string;
	text: string;
	base: string;
};

export class D7Error extends Error {
	constructor(
		readonly status: number,
		readonly retryAfter = 0,
	) {
		super(`D7 request failed (HTTP ${status})`);
	}
	get temporary() {
		return this.status >= 500 || [401, 408, 429].includes(this.status);
	}
}

export class D7Api {
	constructor(
		private readonly proof: (org: string, signal: AbortSignal) => Promise<string>,
		private readonly request: typeof fetch = (input, init) => fetch(input, init),
	) {}
	async verify(org: string) {
		const verified = z.object({
			clientId: z.literal("https://hotbed.semistrict.com"),
			organizationId: z.literal(org),
		});
		verified.parse(await (await this.call(org, "/workload")).json());
	}
	private async call(
		org: string,
		path: string,
		method = "GET",
		grant = "",
		payload?: object,
		key = "",
	) {
		if (!org) throw new D7Error(403);
		for (let attempt = 0; ; attempt++) {
			const signal = AbortSignal.timeout(6000);
			const token = await this.proof(org, signal);
			const headers = new Headers({ Authorization: `Bearer ${token}` });
			if (grant) headers.set("D7-Link-Id", grant);
			if (key) headers.set("Idempotency-Key", key);
			if (payload) headers.set("Content-Type", "application/json");
			const res = await this.request(resource + path, {
				method,
				headers,
				redirect: "manual",
				signal,
				body: payload ? JSON.stringify(payload) : undefined,
			});
			if (res.status === 401 && !attempt) continue;
			if (!res.ok) {
				const retry = res.headers.get("retry-after") ?? "";
				throw new D7Error(res.status, Number(retry) * 1000 || Date.parse(retry) - Date.now() || 0);
			}
			return res;
		}
	}
	async connect(org: string) {
		const res = link.parse(await (await this.call(org, "/links", "POST", "", {})).json());
		const url = new URL(res.approvalUrl ?? "");
		if (
			res.status !== "pending" ||
			url.origin + url.pathname !==
				resource + "/links/" + encodeURIComponent(res.id) + "/approve" ||
			!url.searchParams.get("code")
		)
			throw new D7Error(502);
		return res;
	}
	async status(org: string, grant: string) {
		const result = link.parse(
			await (await this.call(org, "/links/" + encodeURIComponent(grant))).json(),
		);
		if (result.id !== grant || (result.status === "active" && !result.organizationId))
			throw new D7Error(502);
		if (result.status === "active") {
			const path = "/api/v1/links/" + encodeURIComponent(grant) + "/approve";
			const u = new URL(result.managementUrl || "https://d7.semistrict.com" + path);
			if (
				u.protocol !== "https:" ||
				!/^(?:[a-z0-9-]+\.)?d7\.semistrict\.com$/.test(u.host) ||
				u.username ||
				u.password ||
				u.pathname !== path ||
				u.search ||
				u.hash
			)
				throw new D7Error(502);
			result.managementUrl = u.href;
		}
		return result;
	}
	async revoke(org: string, grant: string) {
		await this.call(org, "/links/" + encodeURIComponent(grant), "DELETE");
	}
	private path(tid: string, env: string, messages = false) {
		return (
			"/threads/" +
			encodeURIComponent(id.parse(tid)) +
			(messages ? "/messages" : "") +
			(env ? "?environmentId=" + encodeURIComponent(env) : "")
		);
	}
	async resolve(org: string, grant: string, tid: string, env: string) {
		const res = thread.parse(
			await (await this.call(org, this.path(tid, env), "GET", grant)).json(),
		);
		const hint = address(res.url, res.id);
		if (!hint.d7 || hint.environment !== res.environmentId) throw new D7Error(502);
		return res;
	}
	async send(org: string, grant: string, tid: string, env: string, text: string, key: string) {
		const res = await this.call(
			org,
			this.path(tid, env, true),
			"POST",
			grant,
			{ kind: "notice", mode: "queue", wake: "always", text },
			key,
		);
		if (res.status !== 202) throw new D7Error(502);
		return receipt.parse(await res.json());
	}
	async notify(
		org: string,
		grant: string,
		body: D7Notice | D7Launch,
		tid: string,
		env: string,
		key: string,
	) {
		const path = "event" in body ? this.path(tid, env, true) : "/threads";
		const res = await this.call(org, path, "POST", grant, body, key);
		if (res.status !== 202) throw new D7Error(502);
		return receipt.parse(await res.json());
	}
	async delivery(
		org: string,
		grant: string,
		deliveryId: string,
		action: "status" | "validate" | "cancel" = "status",
	) {
		const res = receipt.parse(
			await (
				await this.call(
					org,
					"/deliveries/" +
						encodeURIComponent(id.parse(deliveryId)) +
						(action === "validate" ? "/validate" : ""),
					action === "cancel" ? "DELETE" : action === "validate" ? "POST" : "GET",
					grant,
				)
			).json(),
		);
		if (res.id !== deliveryId) throw new D7Error(502);
		return res;
	}
}

export function d7Api(env: BouncerEnv) {
	return new D7Api(
		async (organizationId, signal) =>
			(await bouncerClient(env).getWorkloadToken({ resource, organizationId, signal })).accessToken,
	);
}
