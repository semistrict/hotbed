import { z } from "zod";
import { bouncerClient, type BouncerEnv } from "./bouncer.ts";
import { address } from "./store/d7.ts";

export const resource = "https://d7.semistrict.com/api/v1";
const id = z
	.string()
	.min(1)
	.refine((v) => v !== "." && v !== "..");
const thread = z.object({ id, environmentId: id, url: z.string() });
const link = z.object({
	id,
	status: z.enum(["pending", "active", "revoked", "expired"]),
	organizationId: id.optional(),
	approvalUrl: z.string().optional(),
});
const receipt = z.object({
	id,
	status: z.enum(["queued", "accepted", "cancelled", "failed"]),
	reason: z.string().optional(),
});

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
	async delivery(org: string, grant: string, deliveryId: string) {
		const res = receipt.parse(
			await (
				await this.call(org, "/deliveries/" + encodeURIComponent(deliveryId), "GET", grant)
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
