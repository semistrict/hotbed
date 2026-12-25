// The cloud nodes' reconciler, run by the maintenance alarm: it follows each
// server from the provider's install to its node joining, and deletes the
// server of a node that never came up, is idle past its idle_destroy_after,
// or has reached its delete_at; it retires the node once its server is gone,
// and deletes any server of this cluster's that no cloud node owns. Each
// provider is a pass of its own, and each region of one that is asked region by
// region: one that is slow or can't be reached holds up no other's deletions.
import { create } from "@bufbuild/protobuf";
import type { CloudInstance, CloudProvider } from "../cloud/provider.ts";
import {
	CLOUD_POLICIES,
	CLOUD_PROVIDER_NAMES,
	isCloudProviderName,
	type CloudPolicy,
	type CloudProviderName,
} from "../cloud/policies.ts";
import { NO_RELAY_WORKER_MSG } from "../cloud/relay.ts";
import type { ControllerContext } from "../context.ts";
import { parseDurationMs } from "../durations.ts";
import { ErrorCode, HotbedError, hotbedError } from "../errors.ts";
import {
	CloudNodeState,
	DaemonLogLevel,
	StampSchema,
	type CloudNode,
	type HeartbeatRequest,
	type Stamp,
} from "../gen/hotbed/v1/hotbed_pb.ts";
import { LIVE_CLOUD_STATES } from "../store/cloud.ts";

/** How long a server may take, from its order, to join as a worker before it is failed. */
export const CLOUD_BOOT_TIMEOUT_MS = 60 * 60_000;
/** Reason recorded on the fleet node when cloud destroy drains it. */
export const CLOUD_SHUTDOWN_DRAIN_REASON = "cloud node shutting down";
/** How long a failed server is kept for a look when its idle time is 0 (never). */
const DEFAULT_IDLE_DESTROY_MS = 30 * 60_000;
/** How often a provider is swept for strays while none of its nodes needs it sooner. */
const SWEEP_EVERY_MS = 10 * 60_000;
/** How long a deleted cloud node stays in cloud ls --all. */
const KEEP_DESTROYED_MS = 7 * 24 * 3_600_000;
const LAST_WORK_WRITE_MIN_INTERVAL_MS = 60_000;

/**
 * Grace window after ControllerDO cold start / deploy during which a relayed
 * provider's pass is silently deferred while non-cloud workers reconnect
 * their WebSocket tunnels, instead of logging a spurious ERROR on the first tick.
 */
const STARTUP_RELAY_GRACE_MS = 60_000;
/**
 * Post-startup grace window for transient home-LAN / relay outages: routine
 * 10-minute stray sweeps (when all live cloud nodes are healthy and online)
 * wait up to 5 minutes with a single WARN; urgent polls (booting, destroying,
 * offline, or past-idle nodes) escalate to ERROR after 60s.
 */
const TRANSIENT_SWEEP_RELAY_GRACE_MS = 5 * 60_000;
const TRANSIENT_URGENT_RELAY_GRACE_MS = 60_000;
/** Minimum interval between repeated escalated relay-outage ERRORs. */
const RELAY_ERROR_INTERVAL_MS = 60_000;

/** An idle_destroy_after in milliseconds: 0 (or empty) never. */
export function idleDestroyMs(raw: string): number {
	const s = raw.trim();
	return s === "0" ? 0 : parseDurationMs(s, "--idle-destroy-after", "30m, 2h, or 0 for never");
}

/** The policy of a cloud node's provider. */
export function policyOf(n: CloudNode): CloudPolicy {
	if (!isCloudProviderName(n.provider)) {
		throw hotbedError(
			ErrorCode.Internal,
			`cloud node ${n.hostname} is of an unknown provider "${n.provider}"`,
		);
	}
	return CLOUD_POLICIES[n.provider];
}

/** The label a cloud node's server carries, by which one whose order's answer was lost is found. */
export function cloudLabel(hostname: string): string {
	return `hotbed ${hostname}`;
}

/**
 * What keeps a cloud node's server: anything in flight there, as its last
 * heartbeat counts it (activity: commands, shells, base builds, freshens,
 * forks, captures), or as the controller knows of it (commands, workspaces in
 * use or being made, bases building). Checked on every pass, so its idle
 * time restarts for as long as anything runs there, not only when new work
 * comes: a node once went for "no work for 30m" while it spent 15m
 * provisioning a base image no list showed.
 */
export function hasWork(ctrl: ControllerContext, nodeId: string, hb?: HeartbeatRequest): boolean {
	const a = hb?.activity;
	if (a && a.commands + a.shells + a.bases + a.freshens + a.forks + a.captures > 0) {
		return true;
	}
	return ctrl.store.nodeState.hasActiveWork(nodeId);
}

function messageOf(err: unknown): string {
	return err instanceof Error ? err.message : String(err);
}

/** Throws what went wrong, if anything did: a lone error as it is. */
function throwAll(errors: readonly unknown[]): void {
	if (errors.length === 0) return;
	if (errors.length === 1 && errors[0] instanceof Error) throw errors[0];
	throw new Error(errors.map(messageOf).join("; "));
}

export interface CloudReconciler {
	/** One pass over every provider. */
	reconcile: () => Promise<void>;
	/** The hostnames whose drain a cloud destroy now in flight waits on: a DRAINING node not here has none. */
	activeDrains: Set<string>;
	/** Records that n's server is to be deleted; the caller then asks its provider. */
	markDestroying: (n: CloudNode, by: Stamp) => void;
	revokeJoinToken: (hostname: string) => void;
	/** The node a cloud node joined as, and whether it is online. */
	joinedRow: (n: CloudNode) => {
		row: ReturnType<ControllerContext["store"]["fleet"]["list"]>[number] | undefined;
		online: boolean;
	};
	systemStamp: (reason: string) => Stamp;
}

export function createCloudReconciler(
	ctrl: ControllerContext,
	/** Every server of this cluster's carries it: the sweep deletes one no cloud node owns. */
	tag: string,
	/** The provider, or null when its secret is not set. */
	providerFor: (policy: CloudPolicy) => CloudProvider | null,
): CloudReconciler {
	const systemStamp = (reason: string): Stamp =>
		create(StampSchema, { at: BigInt(ctrl.now()), host: "controller", reason });

	const revokeJoinToken = (hostname: string) => {
		const jt = ctrl.store.cloud.joinTokenOf(hostname);
		if (jt) ctrl.store.tokens.revokeJoinToken(jt, ctrl.now());
	};

	/**
	 * Records that its server is to be deleted, before any call to the
	 * provider: a delete that fails is asked again by every reconcile until
	 * the server is gone.
	 */
	const markDestroying = (n: CloudNode, by: Stamp): void => {
		revokeJoinToken(n.hostname);
		n.state = CloudNodeState.DESTROYING;
		n.destroyed = by;
		n.detail = by.reason;
		ctrl.store.cloud.save(n);
	};

	const joinedRow = (n: CloudNode) => {
		const row = n.nodeId ? ctrl.store.fleet.list().find((r) => r.node.id === n.nodeId) : undefined;
		return { row, online: row ? ctrl.withOnline(row.node).online : false };
	};

	/** Its server is gone: it is destroyed, once its node (if any) is offline and retired. */
	const finish = async (hostname: string): Promise<void> => {
		const { row, online } = joinedRow(ctrl.store.cloud.get(hostname));
		if (online) return; // its last heartbeat is still fresh: the next pass retires it
		if (row) await ctrl.retireNode(row);
		const n = ctrl.store.cloud.get(hostname);
		if (n.state === CloudNodeState.DESTROYED) return;
		ctrl.store.workerConfigs.delete(n.hostname);
		if (!n.destroyed) n.destroyed = systemStamp("its server was deleted outside hotbed");
		n.state = CloudNodeState.DESTROYED;
		n.endedAt = BigInt(ctrl.now());
		n.detail = n.destroyed.reason || "its server is gone";
		ctrl.store.cloud.save(n);
	};

	const activeDrains = new Set<string>();

	/**
	 * Puts a node whose drain a controller restart cut short (#19928) back to
	 * READY, its last_work_at as it was, so that its idle time ends as ever.
	 */
	const recoverOrphanedDrain = (n: CloudNode): void => {
		n.state = CloudNodeState.READY;
		n.detail = "drain interrupted by controller restart; returned to ready";
		ctrl.store.cloud.save(n);
		const { row } = joinedRow(n);
		if (row && row.node.draining && row.node.drainReason === CLOUD_SHUTDOWN_DRAIN_REASON) {
			ctrl.store.fleet.setDraining(row.node.id, false, "");
			ctrl.nodeChanges.wake(row.node.hostname);
			ctrl.capacityChanges.wake("*");
		}
		ctrl.store.daemonLogs.log(
			DaemonLogLevel.WARN,
			"recovered orphaned draining cloud node after controller restart",
			{ hostname: n.hostname, nodeId: n.nodeId },
			ctrl.now(),
		);
	};

	const pastDeleteAt = (n: CloudNode, nowMs: number): boolean =>
		n.deleteAt !== undefined && nowMs >= Number(n.deleteAt);

	const idleSinceMs = (n: CloudNode): number =>
		Number(n.lastWorkAt ?? n.readyAt ?? n.created?.at ?? 0n);

	/**
	 * The server made for n's order, among these: by the order's own ID where
	 * the provider keeps it, as anyone may change a label.
	 */
	const serverOrderedBy = (
		n: CloudNode,
		servers: readonly CloudInstance[],
	): CloudInstance | undefined => {
		const orderId = ctrl.store.cloud.joinTokenOf(n.hostname);
		const label = cloudLabel(n.hostname);
		return servers.find((s) => (s.orderId ? s.orderId === orderId : s.label === label));
	};

	/** The servers of a node's region, as one list call found them. */
	interface Listing {
		servers: readonly CloudInstance[];
		/** Whether they could be listed at all: if not, servers is empty. */
		listed: boolean;
		/** The servers known of as the call began: only these are missing if it did not list them. */
		asked: ReadonlySet<string>;
		/** The nodes whose overdue order made no server: the provider was asked after it by its own ID. */
		unmade: ReadonlySet<string>;
	}

	/**
	 * One cloud node's next state, given the provider's servers: decided and
	 * saved at once, with nothing awaited between reading it and saving it.
	 * Returns what to do then: delete its server, or finish it.
	 */
	const step = (
		n: CloudNode,
		policy: CloudPolicy,
		{ servers, listed, asked, unmade }: Listing,
	): { remove?: { id: string; region: string }; finish?: boolean } => {
		const nowMs = ctrl.now();
		const createdAt = Number(n.created?.at ?? 0n);
		if (!n.instanceId) {
			// Its order's answer was lost: the server, if made, is still known by it.
			const found = serverOrderedBy(n, servers);
			if (found) {
				n.instanceId = found.id;
				ctrl.store.cloud.save(n);
			} else if (unmade.has(n.hostname)) {
				if (!n.destroyed) n.destroyed = systemStamp(`${policy.name} made no server for its order`);
				ctrl.store.cloud.save(n);
				return { finish: true };
			} else {
				return {};
			}
		}
		const server = { id: n.instanceId, region: n.region };
		const inst = servers.find((s) => s.id === n.instanceId);
		const gone = inst ? inst.gone : policy.absentIsGone && listed && asked.has(n.instanceId);
		if (n.state !== CloudNodeState.DESTROYING && !gone && pastDeleteAt(n, nowMs)) {
			// Whatever runs on it, and whatever state it is in.
			markDestroying(n, systemStamp("reached its --max-lifetime"));
			return { remove: server };
		}
		if (n.state === CloudNodeState.DESTROYING) {
			return gone ? { finish: true } : { remove: server };
		}
		if (gone) {
			if (!n.destroyed) n.destroyed = systemStamp("its server was deleted outside hotbed");
			ctrl.store.cloud.save(n);
			return { finish: true };
		}
		// One not listed (just ordered, or its region can't be asked) has its
		// time limits all the same.
		if (inst) n.ip = inst.mainIp;
		const { row, online } = joinedRow(n);
		switch (n.state) {
			case CloudNodeState.CREATING:
			case CloudNodeState.BOOTING:
			case CloudNodeState.FAILED: {
				if (online && row) {
					// It came up (late, for one failed at the boot timeout): a node like any other.
					n.state = CloudNodeState.READY;
					n.readyAt = BigInt(nowMs);
					n.lastWorkAt = BigInt(nowMs);
					n.detail = "";
					revokeJoinToken(n.hostname);
					break;
				}
				if (inst && n.state === CloudNodeState.CREATING) {
					if (inst.installed) {
						n.state = CloudNodeState.BOOTING;
						n.detail = "first boot";
					} else {
						n.detail = `${policy.name}: ${inst.status}`;
					}
				}
				if (n.state !== CloudNodeState.FAILED && nowMs - createdAt > CLOUD_BOOT_TIMEOUT_MS) {
					n.state = CloudNodeState.FAILED;
					n.lastWorkAt = BigInt(nowMs);
					n.detail = `not a worker ${CLOUD_BOOT_TIMEOUT_MS / 60_000}m after its order (last: ${n.detail || "nothing"})`;
				}
				if (n.state === CloudNodeState.FAILED) {
					// A failed server is kept for a look, never for good.
					const keep = idleDestroyMs(n.idleDestroyAfter) || DEFAULT_IDLE_DESTROY_MS;
					if (nowMs - Number(n.lastWorkAt ?? BigInt(createdAt)) >= keep) {
						markDestroying(
							n,
							systemStamp(`failed (${n.detail}); deleted after ${keep / 60_000}m kept for a look`),
						);
						return { remove: server };
					}
				}
				break;
			}
			case CloudNodeState.DRAINING: {
				// Explicit shutdown is actively migrating workspaces off this node
				// (activeDrains); do not auto-destroy or mark failed meanwhile.
				n.lastWorkAt = BigInt(nowMs);
				break;
			}
			case CloudNodeState.READY: {
				// Only a worker online works: a dead one's last commands never end.
				if (online && n.nodeId && hasWork(ctrl, n.nodeId, row?.hb)) {
					n.lastWorkAt = BigInt(nowMs);
					break;
				}
				const idle = idleDestroyMs(n.idleDestroyAfter);
				if (idle > 0 && nowMs - idleSinceMs(n) >= idle) {
					markDestroying(
						n,
						systemStamp(
							online
								? `no work for ${n.idleDestroyAfter}`
								: `offline, no work for ${n.idleDestroyAfter}`,
						),
					);
					return { remove: server };
				}
				break;
			}
		}
		ctrl.store.cloud.save(n);
		return {};
	};

	/**
	 * Whether a node needs its provider asked now, rather than at the next
	 * sweep: any but one steadily READY or DRAINING, online, and within its
	 * idle time and lifetime. Such a one's last_work_at is kept here, so idle
	 * timers stay accurate without a poll every 15s.
	 */
	const needsProvider = (n: CloudNode, nowMs: number): boolean => {
		if (
			!n.instanceId ||
			(n.state !== CloudNodeState.READY && n.state !== CloudNodeState.DRAINING) ||
			pastDeleteAt(n, nowMs)
		) {
			return true;
		}
		const worked = (minWriteInterval: number) => {
			const prev = Number(n.lastWorkAt ?? 0n);
			if (prev === 0 || nowMs - prev >= minWriteInterval) {
				n.lastWorkAt = BigInt(nowMs);
				ctrl.store.cloud.save(n);
			}
		};
		if (n.state === CloudNodeState.DRAINING) {
			worked(LAST_WORK_WRITE_MIN_INTERVAL_MS);
			return false;
		}
		const { row, online } = joinedRow(n);
		if (!online) return true;
		const idle = idleDestroyMs(n.idleDestroyAfter);
		if (n.nodeId && hasWork(ctrl, n.nodeId, row?.hb)) {
			worked(
				idle > 0
					? Math.min(LAST_WORK_WRITE_MIN_INTERVAL_MS, Math.floor(idle / 4))
					: LAST_WORK_WRITE_MIN_INTERVAL_MS,
			);
			return false;
		}
		return idle > 0 && nowMs - idleSinceMs(n) >= idle;
	};

	const startedAt = ctrl.now();

	/** When a provider was last listed, kept over restarts, and how its relay is doing. */
	class Sweeps {
		private readonly metaKey: string;
		lastAt: number;
		private outageSince = 0;
		private warnLoggedAt = 0;
		private lastErrorAt = 0;

		constructor(private readonly policy: CloudPolicy) {
			this.metaKey =
				policy.name === "vultr" ? "cloud_last_sweep_at" : `cloud_last_sweep_at:${policy.name}`;
			const stored = Number(ctrl.store.meta?.get(this.metaKey) ?? "0");
			this.lastAt = Number.isFinite(stored) && stored > 0 ? stored : 0;
		}

		done(nowMs: number): void {
			this.outageSince = 0;
			this.warnLoggedAt = 0;
			this.lastErrorAt = 0;
			this.lastAt = nowMs;
			ctrl.store.meta?.set(this.metaKey, String(nowMs));
		}

		/** Whether a failed listing is a brief outage of the workers it goes through, to wait out quietly. */
		excuses(err: unknown, urgent: boolean, nowMs: number): boolean {
			const relayDown =
				this.policy.relayed &&
				((err instanceof HotbedError && err.code === ErrorCode.WorkerUnreachable) ||
					(err instanceof Error && err.message.includes(NO_RELAY_WORKER_MSG)));
			if (!relayDown) return false;
			if (this.lastAt === 0) return nowMs - startedAt < STARTUP_RELAY_GRACE_MS;
			if (this.outageSince === 0) this.outageSince = nowMs;
			const graceMs = urgent ? TRANSIENT_URGENT_RELAY_GRACE_MS : TRANSIENT_SWEEP_RELAY_GRACE_MS;
			if (nowMs - this.outageSince < graceMs) {
				if (this.warnLoggedAt === 0) {
					this.warnLoggedAt = nowMs;
					ctrl.store.daemonLogs.log(
						DaemonLogLevel.WARN,
						"deferring cloud reconcile poll; no non-cloud relay reachable",
						{ urgent, err: err instanceof Error ? err.message : String(err) },
						nowMs,
					);
				}
				return true;
			}
			if (this.lastErrorAt > 0 && nowMs - this.lastErrorAt < RELAY_ERROR_INTERVAL_MS) return true;
			this.lastErrorAt = nowMs;
			return false;
		}
	}
	const sweeps = Object.fromEntries(
		CLOUD_PROVIDER_NAMES.map((name) => [name, new Sweeps(CLOUD_POLICIES[name])]),
	) as Record<CloudProviderName, Sweeps>;

	/**
	 * One pass over a provider's servers in region, or everywhere ("").
	 * Returns what went wrong; what could be done was done all the same.
	 */
	const reconcileRegion = async (
		policy: CloudPolicy,
		p: CloudProvider,
		region: string,
		live: () => CloudNode[],
		/** Whether a failed listing is waited out quietly. */
		excuses: (err: unknown) => boolean,
	): Promise<{ listed: boolean; errors: unknown[] }> => {
		const nowMs = ctrl.now();
		const here = () => live().filter((n) => !region || n.region === region);
		const asked = new Set(
			here()
				.map((n) => n.instanceId)
				.filter(Boolean),
		);
		const errors: unknown[] = [];
		let servers: CloudInstance[] = [];
		let listed = true;
		const unmade = new Set<string>();
		try {
			servers = await p.list(tag, region);
			// An order to be given up is first asked after by its own ID: a server
			// that lost its tag is in no list, and would run on unseen.
			for (const n of here()) {
				const overdue = nowMs - Number(n.created?.at ?? 0n) > policy.orderUnconfirmedMs;
				if (n.instanceId || !overdue || serverOrderedBy(n, servers)) continue;
				const made = await p.findOrder(ctrl.store.cloud.joinTokenOf(n.hostname), region);
				if (made) servers = [...servers, made];
				else unmade.add(n.hostname);
			}
		} catch (err) {
			if (excuses(err)) return { listed: false, errors: [] };
			listed = false;
			errors.push(err);
		}

		const removals = new Map<string, { id: string; region: string; hostname?: string }>();
		const finishing: string[] = [];
		for (const n of here()) {
			const next = step(n, policy, { servers, listed, asked, unmade });
			if (next.remove) removals.set(next.remove.id, { ...next.remove, hostname: n.hostname });
			if (next.finish) finishing.push(n.hostname);
		}
		// A server of this cluster's no cloud node owns (one whose order's
		// answer was lost and gave up on, one left by a restore): deleted.
		const owned = new Set(
			here().map((n) => n.instanceId || (serverOrderedBy(n, servers)?.id ?? "")),
		);
		for (const s of servers) {
			if (s.gone || owned.has(s.id) || removals.has(s.id)) continue;
			removals.set(s.id, { id: s.id, region: s.region });
			ctrl.store.daemonLogs.log(
				DaemonLogLevel.WARN,
				"deleting a cloud server no cloud node owns",
				{ id: s.id, label: s.label },
				nowMs,
			);
		}

		// All at once: one the provider is slow to answer for delays no other.
		await Promise.all(
			[...removals.values()].map(async ({ hostname, ...server }) => {
				try {
					const unknown = await p.destroy(server);
					if (unknown && hostname && !policy.absentIsGone) {
						const orderedAt = Number(ctrl.store.cloud.get(hostname).created?.at ?? 0n);
						if (nowMs - orderedAt >= policy.unknownAfterMs) finishing.push(hostname);
					}
				} catch (err) {
					errors.push(`delete ${server.id}: ${messageOf(err)}`);
				}
			}),
		);
		for (const hostname of finishing) {
			try {
				await finish(hostname);
			} catch (err) {
				errors.push(`${hostname}: ${messageOf(err)}`);
			}
		}
		return { listed, errors };
	};

	const reconcileProvider = async (policy: CloudPolicy): Promise<void> => {
		const nowMs = ctrl.now();
		const live = () =>
			ctrl.store.cloud.list(LIVE_CLOUD_STATES).filter((n) => n.provider === policy.name);
		const p = providerFor(policy);
		if (!p) {
			if (live().length > 0) {
				throw hotbedError(
					ErrorCode.NotInitialized,
					`cloud nodes are up but no ${policy.credentials} is set: none can be deleted`,
				);
			}
			return;
		}
		for (const n of live()) {
			if (n.state === CloudNodeState.DRAINING && !activeDrains.has(n.hostname)) {
				recoverOrphanedDrain(n);
			}
		}
		const sweep = sweeps[policy.name];
		// Every node is looked at, as looking keeps its last_work_at.
		const urgent = live().filter((n) => needsProvider(n, nowMs)).length > 0;
		const sweepDue = sweep.lastAt === 0 || nowMs - sweep.lastAt >= SWEEP_EVERY_MS;
		if (!sweepDue && !urgent) return;
		// A live node's region too, should it no longer be one of the provider's.
		const regions =
			p.regions.length > 0 ? [...new Set([...p.regions, ...live().map((n) => n.region)])] : [""];
		const passes = await Promise.all(
			regions.map((region) =>
				reconcileRegion(policy, p, region, live, (err) => sweep.excuses(err, urgent, nowMs)),
			),
		);
		if (passes.every((r) => r.listed)) sweep.done(nowMs);
		throwAll(passes.flatMap((r) => r.errors));
	};

	const reconcile = async (): Promise<void> => {
		ctrl.store.cloud.pruneDestroyed(ctrl.now() - KEEP_DESTROYED_MS);
		const passes = await Promise.allSettled(
			CLOUD_PROVIDER_NAMES.map((name) => reconcileProvider(CLOUD_POLICIES[name])),
		);
		throwAll(passes.filter((r) => r.status === "rejected").map((r) => r.reason as unknown));
	};

	return { reconcile, activeDrains, markDestroying, revokeJoinToken, joinedRow, systemStamp };
}
