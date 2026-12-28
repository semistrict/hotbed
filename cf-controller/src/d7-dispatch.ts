import { sha256Hex } from "./auth.ts";
import { D7Error, type D7Api, type D7Launch, type D7Notice, type D7Receipt } from "./d7-api.ts";
import { QuestionState, ThreadLaunchState, type D7Link } from "./gen/hotbed/v1/hotbed_pb.ts";
import type { QuestionBridgeDownMessage } from "./question-bridge.ts";
import type { EventRow, EventSpec, FailureRef } from "./store/d7-events.ts";
import type { ControllerStore } from "./store/index.ts";

function payload(s: EventSpec): D7Notice | D7Launch {
	const common = { kind: "notice", mode: "queue", text: s.text } as const;
	switch (s.event) {
		case "question":
		case "intervention":
			return { ...common, event: s.event, wake: "idle" };
		case "agent_message":
			return { ...common, event: s.event, wake: "always" };
		case "agent":
		case "memory":
			return { ...common, event: s.event, wake: "running", runId: s.runId! };
		case "ci_failure":
			return {
				...common,
				event: s.event,
				wake: "always",
				expiresAt: s.expiresAt,
				pullRequest: { url: s.failure.url, headSha: s.failure.headSha },
			};
		case "launch":
			return {
				threadId: s.destination!,
				environmentId: s.environment!,
				title: s.title,
				base: s.base,
				text: s.text,
			};
	}
}

export class D7Dispatch {
	constructor(
		private readonly store: ControllerStore,
		private readonly api: D7Api,
		private readonly now: () => number,
		private readonly legacy: (frame: QuestionBridgeDownMessage) => void,
		private readonly openHead: (f: FailureRef) => Promise<boolean>,
	) {}
	private get events() {
		return this.store.d7.events;
	}
	private valid(r: EventRow) {
		const s = r.spec;
		if (r.invalid || this.events.invalid(r.id)) return false;
		if (s.event === "question") {
			const q = this.store.questions.get(s.questionId);
			return (
				q.t3codeThreadId === r.thread &&
				String(q.revision) === s.revision &&
				(q.state === QuestionState.DISMISSED ||
					(q.state === QuestionState.ANSWERED && !q.noAnswerWake))
			);
		}
		if (s.event === "launch") {
			const w = this.store.failureWatches.tryGet(s.watch);
			if (!w || w.paused || w.d7Thread !== r.thread || w.d7LinkId !== r.link) return false;
			const l = this.store.failureWatches.launches(s.watch, 1)[0];
			if (!l || String(l.id) !== s.launchId || l.state !== ThreadLaunchState.PENDING) return false;
			if (w.job.case === "workflow" && l.failure?.sha) {
				const run = this.store.ci.tryGetRun(l.failure.runId);
				return !!run && run.sha === l.failure.sha && run.conclusion === "failure";
			}
			return true;
		}
		if (s.event === "ci_failure") {
			return (
				s.expiresAt > this.now() &&
				[s.failure, ...(s.others ?? [])].every((f) => this.store.ci.currentFailure(f))
			);
		}
		return true;
	}
	private async settle(r: EventRow, result: D7Receipt) {
		const s = r.spec;
		if (s.event === "launch" && result.status !== "queued") {
			const l = this.store.failureWatches.launches(s.watch, 1)[0];
			if (l && String(l.id) === s.launchId && l.state === ThreadLaunchState.PENDING) {
				if (result.status === "accepted") {
					if (!result.threadId || !result.environmentId) throw new D7Error(502);
					l.threadId = result.threadId;
					// Acceptance is final. Failure to resolve a newly created thread's URL
					// must never make the same run eligible for a second launch.
					try {
						const t = await this.api.resolve(r.org, r.link, l.threadId, result.environmentId);
						l.threadUrl = t.url;
					} catch {
						l.error = "D7 accepted the launch but its thread URL is unavailable";
					}
					if (this.events.invalid(r.id)) return this.events.save(r, "accepted", null);
					l.state = ThreadLaunchState.STARTED;
				} else {
					l.error = result.reason || "D7 " + result.status;
					l.state = ThreadLaunchState.FAILED;
				}
				l.endedAt = BigInt(this.now());
				this.store.failureWatches.save(l);
			}
		}
		this.events.save(
			r,
			result.status,
			result.status === "queued" ? this.now() + 5000 : null,
			result.reason,
		);
	}
	async step(link: D7Link) {
		const r = this.events.next(this.now());
		if (!r) return false;
		const s = r.spec;
		if (link.id !== r.link || this.store.d7.source() !== r.org) {
			this.events.save(r, "cancelled", null, "Link changed");
			return true;
		}
		try {
			if (r.status === "pending") {
				if (!this.valid(r)) {
					await this.settle(r, { id: "", status: "cancelled" });
					return true;
				}
				let target;
				let usedHint = Boolean(s.environment);
				try {
					target = await this.api.resolve(r.org, r.link, r.thread, s.environment || "");
				} catch (e) {
					let resolveErr: unknown = e;
					// A stored session URL or binding can carry a legacy T3 Code
					// environment ID (https://app.t3.codes/threads/<old-env>/<tid>) or
					// a pre-migration environment after the host moves to D7. Retry
					// once without the environment hint before treating the thread as
					// legacy or unresolved.
					if (
						resolveErr instanceof D7Error &&
						resolveErr.status === 404 &&
						s.environment &&
						s.event !== "launch"
					) {
						usedHint = false;
						try {
							target = await this.api.resolve(r.org, r.link, r.thread, "");
						} catch (e2) {
							resolveErr = e2;
						}
					}
					if (!target) {
						if (
							resolveErr instanceof D7Error &&
							resolveErr.status === 404 &&
							!s.known &&
							s.legacy &&
							!this.store.d7.target(r.thread).known &&
							this.valid(r)
						) {
							this.events.save(r, "legacy", null);
							this.legacy(s.legacy);
							return true;
						}
						throw resolveErr;
					}
				}
				if (!this.valid(r)) {
					await this.settle(r, { id: "", status: "cancelled" });
					return true;
				}
				this.store.d7.remember(
					r.thread,
					target.id === r.thread || !usedHint ? target.environmentId : s.environment || "",
					r.link,
				);
				if (s.event === "memory" || s.event === "agent") {
					if (
						(!s.runId && this.now() > s.ready! + 5000) ||
						!target.activeRunId ||
						(s.runId && s.runId !== target.activeRunId)
					) {
						this.events.save(r, "cancelled", null, "Run ended or changed");
						return true;
					}
					s.runId = target.activeRunId;
					if (s.ready! > this.now()) {
						this.events.save(r, "pending", s.ready!);
						return true;
					}
				}
				// No legacy route is possible once D7 has resolved this address.
				delete s.legacy;
				s.environment = target.environmentId;
				s.destination = target.id;
				const key = await this.key(r);
				if (!this.valid(r)) {
					await this.settle(r, { id: "", status: "cancelled" });
					return true;
				}
				// Freeze the address and payload before a POST can escape. On lost
				// responses replay even an invalidated send to recover its receipt.
				this.store.kernel.tx(() => {
					if (s.event === "ci_failure")
						this.events.groupFailures(r, this.now(), (other) => this.valid(other));
					r.status = "sending";
					this.events.save(r, "sending", this.now());
				});
				const result = await this.api.notify(
					r.org,
					r.link,
					payload(s),
					target.id,
					target.environmentId,
					key,
				);
				await this.confirm(r, result);
			} else if (!r.receipt) {
				const result = await this.api.notify(
					r.org,
					r.link,
					payload(s),
					s.destination!,
					s.environment!,
					await this.key(r),
				);
				await this.confirm(r, result);
			} else if (!this.valid(r)) {
				await this.cancel(r);
			} else await this.confirm(r, await this.api.delivery(r.org, r.link, r.receipt));
		} catch (e) {
			const err = e instanceof D7Error ? e : undefined;
			const retry =
				!err ||
				err.temporary ||
				(err.status === 404 && s.known && s.event !== "launch" && r.status === "pending") ||
				(!!r.receipt && err.status === 409);
			const reason = err?.message || "D7 or source check unavailable";
			if (retry) {
				const delay = Math.max(
					err?.retryAfter ?? 0,
					Math.min(r.receipt ? 5000 : 60000, 1000 * 2 ** Math.min(7, r.attempts)) *
						(0.5 + Math.random()),
				);
				const changed = !r.invalid && this.events.invalid(r.id);
				this.events.save(r, r.status, changed ? 0 : this.now() + Math.ceil(delay), reason);
			} else await this.settle(r, { id: r.receipt, status: "failed", reason });
		}
		return true;
	}
	private async key(r: EventRow) {
		return "hb:v1:" + (await sha256Hex(JSON.stringify([r.org, r.thread, r.key])));
	}
	private async cancel(r: EventRow) {
		const result = await this.api.delivery(r.org, r.link, r.receipt, "cancel").catch((e) => {
			if (e instanceof D7Error && e.status === 409)
				return this.api.delivery(r.org, r.link, r.receipt);
			throw e;
		});
		await this.settle(r, result);
	}
	private async confirm(r: EventRow, result: D7Receipt) {
		r.receipt = result.id;
		if (result.status === "queued") {
			r.status = "queued";
			this.events.save(r, r.status, this.now() + 5000);
			if (!this.valid(r)) return this.cancel(r);
			if (result.validationRequired) {
				if (r.spec.event === "ci_failure" && !(await this.openHead(r.spec.failure))) {
					this.events.markInvalid(r.id);
					r.invalid = true;
					return this.cancel(r);
				}
				if (!this.valid(r)) return this.cancel(r);
				result = await this.api.delivery(r.org, r.link, r.receipt, "validate");
				if (result.status === "queued" && !this.valid(r)) return this.cancel(r);
			}
		}
		await this.settle(r, result);
	}
}
