import { create } from "@bufbuild/protobuf";
import { isOrgAdminCaller, sha256Hex, type CallerIdentity } from "./auth.ts";
import { D7Error, type D7Api } from "./d7-api.ts";
import { ErrorCode, hotbedError } from "./errors.ts";
import {
	D7LinkSchema,
	D7ThreadSchema,
	type D7Link,
	type ReviewBridgeNotice,
} from "./gen/hotbed/v1/hotbed_pb.ts";
import type { D7Store } from "./store/d7.ts";

function admin(caller: CallerIdentity) {
	if (!isOrgAdminCaller(caller))
		throw hotbedError(ErrorCode.NotAuthorized, "Organization admin required");
}

export class D7 {
	private running = false;
	private nextRefresh = 0;
	private starting = false;
	constructor(
		private readonly store: D7Store,
		private readonly api: D7Api,
		private readonly org: () => string,
		private readonly now: () => number,
		private readonly legacy: (notice: ReviewBridgeNotice) => void,
		private readonly dispatch?: import("./d7-dispatch.ts").D7Dispatch,
	) {}

	private current(link: D7Link) {
		const live = this.store.link();
		return (
			live.id === link.id &&
			live.status === link.status &&
			!!this.org() &&
			this.org() === this.store.source()
		);
	}
	async connect(caller: CallerIdentity) {
		admin(caller);
		const org = this.org();
		if (
			!org ||
			caller.orgId !== org ||
			!["bouncer-token", "bouncer-cookie"].includes(caller.authMethod)
		)
			throw hotbedError(
				ErrorCode.NotAuthorized,
				"Sign in as a Bouncer organization admin to connect D7",
			);
		if (this.starting || ["active", "pending", "revoking"].includes(this.store.link().status))
			throw hotbedError(ErrorCode.Conflict, "Disconnect the existing D7 link first");
		this.starting = true;
		try {
			const proposal = await this.api.connect(org);
			const link = create(D7LinkSchema, proposal);
			this.store.save(link, org);
			return link;
		} catch {
			throw hotbedError(
				ErrorCode.ProviderFailed,
				"Could not start D7 approval. Check workload identity and D7 availability.",
			);
		} finally {
			this.starting = false;
		}
	}
	async status(caller: CallerIdentity, checkWorkload = false) {
		admin(caller);
		if (checkWorkload) {
			if (!this.org() || this.org() !== caller.orgId)
				throw hotbedError(ErrorCode.NotAuthorized, "A bound organization is required");
			try {
				await this.api.verify(this.org());
			} catch {
				throw hotbedError(
					ErrorCode.ProviderFailed,
					"D7 could not verify the Bouncer workload proof for this organization",
				);
			}
		}

		const link = this.store.link();
		if (["pending", "active"].includes(link.status)) {
			try {
				await this.refresh(link);
			} catch {
				return create(D7LinkSchema, {
					...this.store.link(),
					workloadVerified: checkWorkload,
					lastError: "Could not refresh D7 link. Check connectivity and organization permissions.",
				});
			}
		}
		return create(D7LinkSchema, {
			...this.store.link(),
			workloadVerified: checkWorkload,
			lastError: this.store.lastError(),
		});
	}
	async disconnect(caller: CallerIdentity) {
		admin(caller);
		const link = this.store.link();
		if (!link.id || ["expired", "revoked"].includes(link.status)) return link;
		if (!this.current(link))
			throw hotbedError(ErrorCode.NotAuthorized, "D7 link belongs to another organization");
		link.status = "revoking";
		this.store.save(link, this.org());
		try {
			await this.refresh(link);
		} catch {
			/* An alarm retries until D7 confirms. */
		}
		return this.store.link();
	}
	private async refresh(link: D7Link) {
		if (!this.current(link)) throw new D7Error(403);
		if (link.status === "revoking") {
			await this.api.revoke(this.org(), link.id);
			if (this.current(link))
				this.store.save(create(D7LinkSchema, { ...link, status: "revoked" }), this.org());
			return;
		}
		const remote = await this.api.status(this.org(), link.id);
		if (!this.current(link)) return;
		if (
			link.organizationId &&
			remote.status === "active" &&
			link.organizationId !== remote.organizationId
		)
			throw new D7Error(403);
		this.store.save(create(D7LinkSchema, remote), this.org());
	}

	async resolve(tid: string, environment: string) {
		const link = this.store.link();
		const target = this.store.target(tid);
		const fallback = (legacy: boolean) =>
			create(D7ThreadSchema, { id: tid, provider: legacy ? "legacy" : "unresolved" });
		if (link.status !== "active") return fallback(!target.known);
		if (!this.current(link)) return fallback(false);
		const hintEnv = environment || target.environment;
		try {
			let result;
			try {
				result = await this.api.resolve(this.org(), link.id, tid, hintEnv);
			} catch (e) {
				if (e instanceof D7Error && e.status === 404 && !environment && target.environment) {
					result = await this.api.resolve(this.org(), link.id, tid, "");
				} else {
					throw e;
				}
			}
			if (!this.current(link)) return fallback(false);
			if (!environment || environment === target.environment)
				this.store.remember(
					tid,
					result.id === tid ? result.environmentId : target.environment,
					link.id,
				);
			return create(D7ThreadSchema, { ...result, provider: "d7" });
		} catch (e) {
			return fallback(!target.known && e instanceof D7Error && e.status === 404);
		}
	}

	async drain() {
		if (this.running) return;
		this.running = true;
		try {
			const link = this.store.link();
			if (["pending", "revoking"].includes(link.status)) {
				try {
					await this.refresh(link);
				} catch {
					// Keep revocation local and retry on the next alarm, independently of fleet maintenance.
					return;
				}
			}
			if (link.status !== "active" || !this.current(link)) return;
			if (this.dispatch && this.now() >= this.nextRefresh) {
				this.nextRefresh = this.now() + 60000;
				try {
					await this.refresh(link);
				} catch {
					/* D7 enforces the current permissions on every call. */
				}
			}
			const until = Date.now() + 10000;
			for (let i = 0; i < 20 && Date.now() < until && this.current(link); i++) {
				const row = this.store.next(this.now());
				if (row) await this.process(link, row);
				if (!this.current(link)) break;
				const event = await this.dispatch?.step(link);
				if (!row && !event) break;
			}
		} finally {
			this.running = false;
		}
	}

	private async process(link: D7Link, row: NonNullable<ReturnType<D7Store["next"]>>) {
		if (link.id !== row.link || this.org() !== row.org) {
			this.store.finish(row.id, "cancelled", null, "Link changed");
			return;
		}
		try {
			if (!row.receipt && row.status !== "sending") {
				let result;
				let usedHint = Boolean(row.environment);
				try {
					result = await this.api.resolve(row.org, row.link, row.thread, row.environment);
				} catch (e) {
					let resolveErr: unknown = e;
					if (resolveErr instanceof D7Error && resolveErr.status === 404 && row.environment) {
						usedHint = false;
						try {
							result = await this.api.resolve(row.org, row.link, row.thread, "");
						} catch (e2) {
							resolveErr = e2;
						}
					}
					if (!result) {
						// A legacy address stays on the bridge only when D7 has no match.
						// Never reroute known D7 threads, denied lookups or uncertain sends.
						if (
							resolveErr instanceof D7Error &&
							resolveErr.status === 404 &&
							row.status === "unclassified" &&
							this.current(link) &&
							!this.store.target(row.thread).known
						) {
							this.legacy(this.store.legacy(row.id, row.batch, row.thread));
							return;
						}
						throw resolveErr;
					}
				}
				if (!this.current(link)) return;
				this.store.pin(
					row.id,
					row.thread,
					usedHint ? row.environment : result.environmentId,
					row.link,
					result,
				);
				row.destination = result.id;
				row.environment = result.environmentId;
				row.status = "sending";
			}
			const key =
				"hb:v1:" +
				(await sha256Hex(JSON.stringify([row.org, row.thread, "review_batch", row.batch])));
			if (!this.current(link)) return;
			const result = row.receipt
				? await this.api.delivery(row.org, row.link, row.receipt)
				: await this.api.send(row.org, row.link, row.destination, row.environment, row.text, key);
			if (!this.current(link)) return;
			this.store.finish(
				row.id,
				result.status,
				result.status === "queued" ? this.now() + 60000 : null,
				result.reason || "",
				result.id,
			);
		} catch (e) {
			const error = e instanceof D7Error ? e : undefined;
			const delay = Math.max(
				error?.retryAfter ?? 0,
				Math.min(300000, 2000 * 2 ** Math.min(row.attempts, 8)) * (0.5 + Math.random()),
			);
			const retry =
				!error || error.temporary || (error.status === 404 && row.status === "resolving");
			this.store.finish(
				row.id,
				retry ? row.status : "failed",
				retry ? this.now() + Math.ceil(delay) : null,
				error?.message ?? "D7 or Bouncer unavailable",
				row.receipt,
			);
		}
	}
}
