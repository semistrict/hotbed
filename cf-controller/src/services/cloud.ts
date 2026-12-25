// CloudService: workers on bare metal rented by the hour. Creating one rents
// a server whose first boot (cloud/bootstrap.ts) makes it a worker; the
// reconciler, run by the maintenance alarm, follows each server from the
// provider's install to its node joining, deletes the server of a node idle
// past its idle_destroy_after (or one that never came up), and retires the
// node once its server is gone.
import type { ServiceImpl } from "@connectrpc/connect";
import { create } from "@bufbuild/protobuf";
import {
	CladefsPeerTLSSchema,
	CladefsSecretsSchema,
	CloudNodeSchema,
	CloudNodeState,
	CloudOfferSchema,
	CloudSecretSchema,
	CloudService,
	DaemonLogLevel,
	ListCloudNodesResponseSchema,
	ListCloudOffersResponseSchema,
	ListCloudSecretsResponseSchema,
	OmittedCloudOfferSchema,
	RelayCloudRequestRequestSchema,
	RelayCloudRequestResponseSchema,
	ReportCloudBootResponseSchema,
	StampSchema,
	WorkerConfigSchema,
	WorkerVMConfigSchema,
	type CladefsPeerTLS,
	type CloudNode,
	type HeartbeatRequest,
	type ManagedArtifact,
	type Stamp,
} from "../gen/hotbed/v1/hotbed_pb.ts";
import { isOrgAdminCaller, sha256Hex, type CallerIdentity } from "../auth.ts";
import { renderBootstrap, type BootArtifact } from "../cloud/bootstrap.ts";
import { envGet, parseEnv, type EnvVars } from "../cloud/cladefs-secrets.ts";
import type { CloudFetch, CloudInstance, CloudProvider } from "../cloud/vultr.ts";
import { ORIGIN_KEY, getCaller } from "../connect-adapter.ts";
import type { ControllerContext } from "../context.ts";
import { parseDurationMs } from "../durations.ts";
import {
	ErrorCode,
	HotbedError,
	fromUnknownError,
	fromWorkerError,
	hotbedError,
} from "../errors.ts";
import { randomHex } from "../ids.ts";
import { LIVE_CLOUD_STATES } from "../store/cloud.ts";
import { formatOrgToken } from "../orgs.ts";
import { drainNode } from "./migration.ts";

/** The secrets cloud nodes are made with, and what each is. */
export const CLOUD_SECRETS: Record<string, string> = {
	vultr: "The Vultr API key (my.vultr.com → Account → API), allowed from any IP.",
	"cladefsd-env":
		"cladefsd's environment file: CLADEFSD_BUCKET, CLADEFSD_TOKEN and the bucket's AWS_* credentials (a host's /etc/cladefs/cladefsd.env).",
	"cladefs-master-key": "The cladefs master key file (a host's /etc/cladefs/master-key).",
	"ssh-authorized-keys":
		"Optional: public keys (authorized_keys lines) that may SSH in as root to cloud nodes made after it is set, keys only; without it no cloud node listens on port 22.",
	"cladefs-peer-ca":
		"Optional, with cladefs-peer-cert and cladefs-peer-key: the hosts' peer CA certificate (a host's /etc/cladefs/peer-tls/ca.crt). With all three, cloud nodes made after serve and fetch parts from peers on port 9185.",
	"cladefs-peer-cert":
		"Optional, with cladefs-peer-ca and cladefs-peer-key: a peer certificate that CA signed for cladefs-peer (a host's /etc/cladefs/peer-tls/peer.crt).",
	"cladefs-peer-key":
		"Optional, with cladefs-peer-ca and cladefs-peer-cert: that certificate's private key (a host's /etc/cladefs/peer-tls/peer.key).",
};

/** The secrets no cloud node is made without. */
const REQUIRED_CLOUD_SECRETS = ["vultr", "cladefsd-env", "cladefs-master-key"];

/** The secrets that, all three set, put cloud nodes in the cladefs peer mesh. */
export const PEER_TLS_CLOUD_SECRETS = ["cladefs-peer-ca", "cladefs-peer-cert", "cladefs-peer-key"];
/** The file under a host's peer-tls directory each peer secret is. */
const PEER_TLS_FILES: Record<string, string> = {
	"cladefs-peer-ca": "ca.crt",
	"cladefs-peer-cert": "peer.crt",
	"cladefs-peer-key": "peer.key",
};

/**
 * What cloud create takes when not told: the first of these in stock in its
 * region. The user picked the E-2388G (vbm-8c-132gb-v2) first, but its CPU
 * boots no VM (vultr.ts, unfitCpu).
 */
/** Reason recorded on the fleet node when cloud destroy drains it. */
const CLOUD_SHUTDOWN_DRAIN_REASON = "cloud node shutting down";

export const PREFERRED_CLOUD_PLANS = ["vbm-6c-32gb-amd"];
export const DEFAULT_CLOUD_REGION = "ewr";
export const DEFAULT_IDLE_DESTROY_AFTER = "30m";

/** How long a server may take, from its order, to join as a worker before it is failed. */
export const CLOUD_BOOT_TIMEOUT_MS = 60 * 60_000;
/** How long a failed server is kept for a look when its idle time is 0 (never). */
const DEFAULT_IDLE_DESTROY_MS = 30 * 60_000;
/** How long an order whose answer was lost is looked for before it is given up. */
const ORDER_UNCONFIRMED_MS = 15 * 60_000;
/** How often the provider is swept for strays while no cloud node is up. */
const SWEEP_EVERY_MS = 10 * 60_000;
/** How long a call relayed through a worker may take (the worker's own limit is 60s). */
const RELAY_TIMEOUT_MS = 90_000;
/** How long a deleted cloud node stays in cloud ls --all. */
const KEEP_DESTROYED_MS = 7 * 24 * 3_600_000;
/** How long the join token a server's first boot uses lives. */
const JOIN_TOKEN_TTL_MS = 2 * CLOUD_BOOT_TIMEOUT_MS;
const CLOUD_ARCH = "amd64";

/** Where machined (embedding cladefsd) serves, as the first boot sets it up. */
const CLADEFSD_CONTROL_SOCK = "/run/machined/machined.sock";
const CLADEFSD_VM_SOCK = "/run/machined/machined.sock";

export interface CloudDeps {
	/** The provider, given its API key. */
	provider(apiKey: string): CloudProvider;
}

function requireAdmin(caller: CallerIdentity, what: string): void {
	if (!isOrgAdminCaller(caller)) {
		throw hotbedError(
			ErrorCode.NotAuthorized,
			`only organization admins may ${what}: it rents servers on the organization's account`,
		);
	}
}

/** What a cloud node has cost, by the hour started, from its order to its deletion (or now). */
export function cloudCostUsd(n: CloudNode, nowMs: number): number {
	const from = Number(n.created?.at ?? 0n);
	const to = n.destroyed?.at ? Number(n.destroyed.at) : nowMs;
	if (!n.instanceId || to <= from) return 0;
	return Math.ceil((to - from) / 3_600_000) * n.hourlyUsd;
}

function artifact(what: string, a: ManagedArtifact | undefined): BootArtifact {
	if (!a || (!a.url && !a.path) || a.sha256.length !== 64) {
		throw hotbedError(
			ErrorCode.NotInitialized,
			`the organization's worker config names no ${what} for ${CLOUD_ARCH}: a cloud node installs the one it names`,
		).withSuggestion(`hotbed config show: set system.${what}.${CLOUD_ARCH} (url and sha256)`);
	}
	return { url: a.url, path: a.path, sha256: a.sha256 };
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

/** The plan cloud create takes in a region with these in stock, if any. */
export function defaultCloudPlan(inStock: readonly string[]): string {
	return PREFERRED_CLOUD_PLANS.find((p) => inStock.includes(p)) ?? "";
}

/** An idle_destroy_after in milliseconds: 0 (or empty) never. */
export function idleDestroyMs(raw: string): number {
	const s = raw.trim();
	return s === "0" ? 0 : parseDurationMs(s, "--idle-destroy-after", "30m, 2h, or 0 for never");
}

/** Validates and normalizes an explicit --idle-destroy-after value ("0m" -> "0", empty refused). */
function parseIdleDestroyAfter(raw: string): string {
	const s = raw.trim();
	if (!s) {
		throw hotbedError(
			ErrorCode.InvalidArgs,
			`invalid --idle-destroy-after "${raw}"`,
		).withSuggestion("use e.g. 30m, 2h, or 0 for never");
	}
	return idleDestroyMs(s) === 0 ? "0" : s;
}

/** Error message thrown by workerRelay when no non-cloud worker tunnel is connected yet. */
export const NO_RELAY_WORKER_MSG =
	"no worker is online to reach Vultr through: Vultr refuses the controller's own network (Cloudflare)";

/**
 * Grace window after ControllerDO cold start / deploy during which reconcile()
 * silently defers Vultr polling while waiting for non-cloud workers to reconnect
 * their WebSocket tunnels instead of logging a spurious ERROR on the first tick.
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

const relayTextEncoder = new TextEncoder();
const relayTextDecoder = new TextDecoder();

/**
 * A CloudFetch through an online worker that is no cloud node: Vultr
 * refuses the controller's own network (Cloudflare's). The worker sees the
 * call, the API key in it too, so a rented cloud node never relays one.
 * Prefers non-draining workers and fails over across online non-cloud relays
 * on WorkerUnreachable for safe idempotent methods (GET/HEAD/OPTIONS) so a
 * single worker restarting during a rolling upgrade does not break polls.
 */
export function workerRelay(ctrl: ControllerContext): CloudFetch {
	return async (method, url, headers, body) => {
		const cloudNodeIds = new Set(
			ctrl.store.cloud
				.list()
				.map((n) => n.nodeId)
				.filter(Boolean),
		);
		const relays = ctrl.store.fleet
			.list()
			.map((r) => ctrl.withOnline(r.node))
			.filter((n) => n.online && !cloudNodeIds.has(n.id) && ctrl.tunnel.isConnected(n.id))
			.sort(
				(a, b) =>
					Number(Boolean(a.draining)) - Number(Boolean(b.draining)) ||
					a.hostname.localeCompare(b.hostname),
			);
		if (relays.length === 0) {
			throw hotbedError(ErrorCode.ProviderFailed, NO_RELAY_WORKER_MSG, {
				retryable: true,
			}).withSuggestion("start a worker that is no cloud node (hotbed nodes), then try again");
		}
		const upperMethod = method.toUpperCase();
		const safeToFailover =
			upperMethod === "GET" || upperMethod === "HEAD" || upperMethod === "OPTIONS";
		const encodedBody = body === undefined ? new Uint8Array() : relayTextEncoder.encode(body);
		const candidates = safeToFailover ? relays : [relays[0]];
		let lastErr: unknown;
		for (const relay of candidates) {
			for (let attempt = 0; attempt < 2; attempt++) {
				try {
					const res = await ctrl.tunnel.callUnary(
						relay.id,
						relay.hostname,
						"/hotbed.v1.WorkspaceService/RelayCloudRequest",
						RelayCloudRequestRequestSchema,
						create(RelayCloudRequestRequestSchema, {
							method,
							url,
							headers,
							body: encodedBody,
						}),
						RelayCloudRequestResponseSchema,
						RELAY_TIMEOUT_MS,
					);
					return { status: res.status, text: relayTextDecoder.decode(res.body) };
				} catch (err) {
					const he = fromWorkerError(relay.hostname, err);
					lastErr = he;
					if (he.code !== ErrorCode.WorkerUnreachable) {
						throw err;
					}
					// If the relay's tunnel was replaced mid-GET ("<host> reconnected"),
					// retry once on the fresh tunnel if it is already connected again
					// before failing over or giving up.
					if (
						safeToFailover &&
						attempt === 0 &&
						he.message.includes("reconnected") &&
						ctrl.tunnel.isConnected(relay.id)
					) {
						continue;
					}
					break;
				}
			}
		}
		throw lastErr;
	};
}

/** Links the cloud node whose first boot authenticated with joinTokenId to the node it joined as. */
export function linkCloudNode(ctrl: ControllerContext, joinTokenId: string, nodeId: string): void {
	const n = ctrl.store.cloud.byJoinToken(joinTokenId);
	if (!n || n.state === CloudNodeState.DESTROYED || n.state === CloudNodeState.DESTROYING) return;
	n.nodeId = nodeId;
	n.detail = "joined; waiting for its worker to start";
	ctrl.store.cloud.save(n);
}

export interface CloudServiceBundle {
	impl: ServiceImpl<typeof CloudService>;
	/** One pass of the reconciler: the maintenance alarm's. */
	reconcile(): Promise<void>;
}

export function createCloudService(ctrl: ControllerContext, deps: CloudDeps): CloudServiceBundle {
	const secret = (name: string): string => ctrl.store.cloud.secret(name)?.value ?? "";
	/**
	 * The cluster's cladefs peer credentials, when all three secrets are set;
	 * undefined when none is. Some but not all set is a mistake no cloud node
	 * should be made with.
	 */
	const peerTLS = (): CladefsPeerTLS | undefined => {
		const [caCrt, peerCrt, peerKey] = PEER_TLS_CLOUD_SECRETS.map(secret);
		if (caCrt && peerCrt && peerKey) {
			return create(CladefsPeerTLSSchema, { caCrt, peerCrt, peerKey });
		}
		const unset = PEER_TLS_CLOUD_SECRETS.filter((name) => !secret(name));
		if (unset.length < PEER_TLS_CLOUD_SECRETS.length) {
			throw hotbedError(
				ErrorCode.NotInitialized,
				`the cladefs peer credentials are incomplete: ${unset.join(", ")} ${unset.length > 1 ? "are" : "is"} not set`,
			).withSuggestion(
				`${unset.map((m) => `hotbed cloud set-secret ${m} --file FILE`).join("; ")}, or remove the others (hotbed cloud rm-secret NAME)`,
			);
		}
		return undefined;
	};
	/** Every server of this cluster's carries it: the sweep deletes one no cloud node owns. */
	const tag = `hotbed-${ctrl.clusterId}`;
	const labelOf = (hostname: string) => `hotbed ${hostname}`;

	const provider = (): CloudProvider => {
		const key = secret("vultr");
		if (!key) {
			throw hotbedError(ErrorCode.NotInitialized, "no Vultr API key is set").withSuggestion(
				"hotbed cloud set-secret vultr --file - (Vultr: Account → API)",
			);
		}
		return deps.provider(key);
	};

	const withCost = (n: CloudNode): CloudNode => {
		n.costUsd = cloudCostUsd(n, ctrl.now());
		return n;
	};

	const stamp = (caller: CallerIdentity, sessionId: string, reason: string): Stamp =>
		ctrl.userStamp(caller, sessionId, reason).by;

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

	/** The node a cloud node joined as, and whether it is online. */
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
		n.detail = n.destroyed.reason || "its server is gone";
		ctrl.store.cloud.save(n);
	};

	/**
	 * One cloud node's next state, given the provider's servers: decided and
	 * saved at once, with nothing awaited between reading it and saving it.
	 * Returns what to do then: delete its server, or finish it.
	 */
	const step = (
		n: CloudNode,
		byId: Map<string, CloudInstance>,
		byLabel: Map<string, CloudInstance>,
		p: CloudProvider,
	): { remove?: string; finish?: boolean } => {
		const nowMs = ctrl.now();
		const createdAt = Number(n.created?.at ?? 0n);
		if (!n.instanceId) {
			// Its order's answer was lost: the server, if made, carries its label.
			const found = byLabel.get(labelOf(n.hostname));
			if (found) {
				n.instanceId = found.id;
			} else if (nowMs - createdAt > ORDER_UNCONFIRMED_MS) {
				if (!n.destroyed) n.destroyed = systemStamp(`${p.name} made no server for its order`);
				ctrl.store.cloud.save(n);
				return { finish: true };
			} else {
				return {};
			}
		}
		const inst = byId.get(n.instanceId);
		if (n.state === CloudNodeState.DESTROYING) {
			return inst ? { remove: inst.id } : { finish: true };
		}
		if (!inst) {
			if (!n.destroyed) n.destroyed = systemStamp("its server was deleted outside hotbed");
			ctrl.store.cloud.save(n);
			return { finish: true };
		}
		n.ip = inst.mainIp;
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
				if (n.state === CloudNodeState.CREATING) {
					if (inst.status === "active") {
						n.state = CloudNodeState.BOOTING;
						n.detail = "first boot";
					} else {
						n.detail = `${p.name}: ${inst.status}`;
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
						return { remove: inst.id };
					}
				}
				break;
			}
			case CloudNodeState.DRAINING: {
				if (activeDrains.has(n.hostname)) {
					// Explicit shutdown is actively migrating workspaces off this node
					// in this ControllerDO instance; do not auto-destroy while draining.
					n.lastWorkAt = BigInt(nowMs);
					break;
				}
				// Orphaned DRAINING left behind by an earlier ControllerDO restart
				// (#19928): return to READY without bumping lastWorkAt so idle
				// destruction proceeds normally.
				recoverOrphanedDrain(n, row, nowMs);
				if (online && n.nodeId && hasWork(ctrl, n.nodeId, row?.hb)) {
					n.lastWorkAt = BigInt(nowMs);
					break;
				}
				const idle = idleDestroyMs(n.idleDestroyAfter);
				const since = Number(n.lastWorkAt ?? n.readyAt ?? BigInt(createdAt));
				if (idle > 0 && nowMs - since >= idle) {
					markDestroying(
						n,
						systemStamp(
							online
								? `no work for ${n.idleDestroyAfter}`
								: `offline, no work for ${n.idleDestroyAfter}`,
						),
					);
					return { remove: inst.id };
				}
				break;
			}
			case CloudNodeState.READY: {
				// Only a worker online works: a dead one's last commands never end.
				if (online && n.nodeId && hasWork(ctrl, n.nodeId, row?.hb)) {
					n.lastWorkAt = BigInt(nowMs);
					break;
				}
				const idle = idleDestroyMs(n.idleDestroyAfter);
				const since = Number(n.lastWorkAt ?? n.readyAt ?? BigInt(createdAt));
				if (idle > 0 && nowMs - since >= idle) {
					markDestroying(
						n,
						systemStamp(
							online
								? `no work for ${n.idleDestroyAfter}`
								: `offline, no work for ${n.idleDestroyAfter}`,
						),
					);
					return { remove: inst.id };
				}
				break;
			}
		}
		ctrl.store.cloud.save(n);
		return {};
	};

	const startedAt = ctrl.now();
	/** Hostnames currently being drained inside an in-flight destroyCloudNode call in this DO instance. */
	const activeDrains = new Set<string>();
	const recoverOrphanedDrain = (
		n: CloudNode,
		row: ReturnType<typeof joinedRow>["row"],
		nowMs: number,
	): void => {
		n.state = CloudNodeState.READY;
		n.detail = "drain interrupted by controller restart; returned to ready";
		ctrl.store.cloud.save(n);
		if (row && row.node.draining && row.node.drainReason === CLOUD_SHUTDOWN_DRAIN_REASON) {
			ctrl.store.fleet.setDraining?.(row.node.id, false, "");
			ctrl.nodeChanges?.wake(row.node.hostname);
			ctrl.capacityChanges?.wake("*");
		}
		ctrl.store.daemonLogs.log(
			DaemonLogLevel.WARN,
			"recovered orphaned draining cloud node after controller restart",
			{ hostname: n.hostname, nodeId: n.nodeId },
			nowMs,
		);
	};
	const CLOUD_LAST_SWEEP_AT_META_KEY = "cloud_last_sweep_at";
	const storedLastSweep = Number(ctrl.store.meta?.get(CLOUD_LAST_SWEEP_AT_META_KEY) ?? "0");
	let lastSweepAt = Number.isFinite(storedLastSweep) && storedLastSweep > 0 ? storedLastSweep : 0;
	let relayOutageSince = 0;
	let relayWarnLoggedAt = 0;
	let lastRelayErrorAt = 0;
	const LAST_WORK_WRITE_MIN_INTERVAL_MS = 60_000;

	const reconcile = async (): Promise<void> => {
		const nowMs = ctrl.now();
		ctrl.store.cloud.pruneDestroyed(nowMs - KEEP_DESTROYED_MS);
		const liveNodes = ctrl.store.cloud.list(LIVE_CLOUD_STATES);
		if (!secret("vultr")) {
			if (liveNodes.length > 0) {
				throw hotbedError(
					ErrorCode.NotInitialized,
					"cloud nodes are up but no Vultr API key is set: none can be deleted",
				);
			}
			return;
		}
		// Skip external provider polling (worker-relayed HTTP to api.vultr.com)
		// between SWEEP_EVERY_MS sweeps when every live cloud node is already in
		// steady-state READY/DRAINING, online, has its instanceId, and has not
		// reached idleDestroyAfter. Still track lastWorkAt locally so idle timers
		// stay accurate without burning a multi-second Vultr poll every 15s.
		const sweepDue = lastSweepAt === 0 || nowMs - lastSweepAt >= SWEEP_EVERY_MS;
		let urgentProviderPoll = false;
		if (liveNodes.length > 0) {
			for (const n of liveNodes) {
				if (
					!n.instanceId ||
					(n.state !== CloudNodeState.READY && n.state !== CloudNodeState.DRAINING)
				) {
					urgentProviderPoll = true;
					break;
				}
				if (n.state === CloudNodeState.DRAINING) {
					if (activeDrains.has(n.hostname)) {
						const prev = Number(n.lastWorkAt ?? 0n);
						if (prev === 0 || nowMs - prev >= LAST_WORK_WRITE_MIN_INTERVAL_MS) {
							n.lastWorkAt = BigInt(nowMs);
							ctrl.store.cloud.save(n);
						}
						continue;
					}
					const { row } = joinedRow(n);
					recoverOrphanedDrain(n, row, nowMs);
				}
				const { row, online } = joinedRow(n);
				if (!online) {
					urgentProviderPoll = true;
					break;
				}
				const idle = idleDestroyMs(n.idleDestroyAfter);
				if (n.nodeId && hasWork(ctrl, n.nodeId, row?.hb)) {
					const minWriteInterval =
						idle > 0
							? Math.min(LAST_WORK_WRITE_MIN_INTERVAL_MS, Math.floor(idle / 4))
							: LAST_WORK_WRITE_MIN_INTERVAL_MS;
					const prev = Number(n.lastWorkAt ?? 0n);
					if (prev === 0 || nowMs - prev >= minWriteInterval) {
						n.lastWorkAt = BigInt(nowMs);
						ctrl.store.cloud.save(n);
					}
					continue;
				}
				const createdAt = Number(n.created?.at ?? 0n);
				const since = Number(n.lastWorkAt ?? n.readyAt ?? BigInt(createdAt));
				if (idle > 0 && nowMs - since >= idle) {
					urgentProviderPoll = true;
					break;
				}
			}
		}
		if (!sweepDue && !urgentProviderPoll) return;
		const p = provider();
		let servers: CloudInstance[];
		try {
			servers = await p.list(tag);
		} catch (err) {
			const isTransientRelayErr =
				(err instanceof HotbedError && err.code === ErrorCode.WorkerUnreachable) ||
				(err instanceof Error && err.message.includes(NO_RELAY_WORKER_MSG));
			if (isTransientRelayErr) {
				if (lastSweepAt === 0) {
					if (nowMs - startedAt < STARTUP_RELAY_GRACE_MS) {
						return;
					}
				} else {
					if (relayOutageSince === 0) {
						relayOutageSince = nowMs;
					}
					const graceMs = urgentProviderPoll
						? TRANSIENT_URGENT_RELAY_GRACE_MS
						: TRANSIENT_SWEEP_RELAY_GRACE_MS;
					if (nowMs - relayOutageSince < graceMs) {
						if (relayWarnLoggedAt === 0) {
							relayWarnLoggedAt = nowMs;
							ctrl.store.daemonLogs.log(
								DaemonLogLevel.WARN,
								"deferring cloud reconcile poll; no non-cloud relay reachable",
								{
									urgent: urgentProviderPoll,
									err: err instanceof Error ? err.message : String(err),
								},
								nowMs,
							);
						}
						return;
					}
					if (lastRelayErrorAt > 0 && nowMs - lastRelayErrorAt < RELAY_ERROR_INTERVAL_MS) {
						return;
					}
					lastRelayErrorAt = nowMs;
				}
			}
			throw err;
		}
		relayOutageSince = 0;
		relayWarnLoggedAt = 0;
		lastRelayErrorAt = 0;
		lastSweepAt = nowMs;
		ctrl.store.meta?.set(CLOUD_LAST_SWEEP_AT_META_KEY, String(nowMs));
		const byId = new Map(servers.map((s) => [s.id, s]));
		const byLabel = new Map(servers.map((s) => [s.label, s]));

		const removals = new Set<string>();
		const finishing: string[] = [];
		for (const n of ctrl.store.cloud.list(LIVE_CLOUD_STATES)) {
			const next = step(n, byId, byLabel, p);
			if (next.remove) removals.add(next.remove);
			if (next.finish) finishing.push(n.hostname);
		}
		// A server of this cluster's no cloud node owns (one whose order's
		// answer was lost and gave up on, one left by a restore): deleted.
		const owned = new Set(
			ctrl.store.cloud
				.list(LIVE_CLOUD_STATES)
				.flatMap((n) => [
					n.instanceId,
					n.instanceId ? "" : (byLabel.get(labelOf(n.hostname))?.id ?? ""),
				])
				.filter(Boolean),
		);
		const strays = servers.filter((s) => !owned.has(s.id) && !removals.has(s.id));
		for (const s of strays) {
			removals.add(s.id);
			ctrl.store.daemonLogs.log(
				DaemonLogLevel.WARN,
				"deleting a cloud server no cloud node owns",
				{ id: s.id, label: s.label },
				nowMs,
			);
		}

		const errors: string[] = [];
		for (const id of removals) {
			try {
				await p.destroy(id);
			} catch (err) {
				errors.push(`delete ${id}: ${err instanceof Error ? err.message : String(err)}`);
			}
		}
		for (const hostname of finishing) {
			try {
				await finish(hostname);
			} catch (err) {
				errors.push(`${hostname}: ${err instanceof Error ? err.message : String(err)}`);
			}
		}
		if (errors.length > 0) throw new Error(errors.join("; "));
	};

	/** A Vultr key may not change while servers it made run: no other key can delete them. */
	const refuseKeyChangeWhileLive = (what: string) => {
		if (ctrl.store.cloud.hasLive()) {
			throw hotbedError(
				ErrorCode.Conflict,
				`cloud nodes are up: ${what} the Vultr API key would leave their servers with no key that can delete them`,
			).withSuggestion("hotbed cloud ls; destroy them first (hotbed cloud destroy HOST)");
		}
	};

	/** The cloud node whose first boot this caller is, by its own join token. */
	const bootingNode = (caller: CallerIdentity, hostname: string): CloudNode => {
		const n = caller.joinTokenId ? ctrl.store.cloud.byJoinToken(caller.joinTokenId) : null;
		if (!n || n.hostname !== hostname) {
			throw hotbedError(
				ErrorCode.NotAuthorized,
				"only a cloud node's first boot calls this, with its own join token",
			);
		}
		return n;
	};

	const impl: ServiceImpl<typeof CloudService> = {
		async listCloudOffers(req) {
			const p = provider();
			const region = req.region.trim();
			const [offered, regionNames] = await Promise.all([p.offers(region), p.regionNames()]);
			const plans = offered.filter((o) => !o.unfit);
			const omitted = offered.filter((o) => Boolean(o.unfit));
			const defaultPlans: Record<string, string> = {};
			for (const r of new Set(plans.flatMap((o) => o.regions))) {
				const plan = defaultCloudPlan(plans.filter((o) => o.regions.includes(r)).map((o) => o.id));
				if (plan) defaultPlans[r] = plan;
			}
			const defaultHere = defaultPlans[region || DEFAULT_CLOUD_REGION] ?? "";
			return create(ListCloudOffersResponseSchema, {
				defaultRegion: DEFAULT_CLOUD_REGION,
				regionNames,
				defaultPlans,
				offers: plans.map((p) =>
					create(CloudOfferSchema, {
						plan: p.id,
						cpuModel: p.cpuModel,
						cores: p.cores,
						threads: p.threads,
						ramGib: p.ramMib / 1024,
						disks: p.disks,
						hourlyUsd: p.hourlyUsd,
						regions: p.regions,
						isDefault: p.id === defaultHere,
					}),
				),
				omitted: omitted.map((o) =>
					create(OmittedCloudOfferSchema, {
						plan: o.id,
						cpuModel: o.cpuModel,
						reason: o.unfit,
						regions: o.regions,
					}),
				),
			});
		},

		async createCloudNode(req, ctx) {
			const caller = getCaller(ctx.values);
			requireAdmin(caller, "make cloud nodes");
			const region = req.region.trim() || DEFAULT_CLOUD_REGION;
			const idle = req.idleDestroyAfter.trim()
				? parseIdleDestroyAfter(req.idleDestroyAfter)
				: DEFAULT_IDLE_DESTROY_AFTER;

			const missing = REQUIRED_CLOUD_SECRETS.filter((name) => !secret(name));
			if (missing.length > 0) {
				throw hotbedError(
					ErrorCode.NotInitialized,
					`cloud nodes need the secret${missing.length > 1 ? "s" : ""} ${missing.join(", ")}`,
				).withSuggestion(missing.map((m) => `hotbed cloud set-secret ${m} --file FILE`).join("; "));
			}
			const peerMesh = peerTLS() !== undefined;
			const build = ctrl.builds.buildFor("linux", CLOUD_ARCH);
			if (!build) {
				throw hotbedError(
					ErrorCode.NotInitialized,
					`the controller follows no hotbed build for linux/${CLOUD_ARCH}: a cloud node installs it`,
				).withSuggestion("wait for the controller to load the newest release, then try again");
			}
			const system = ctrl.store.workerConfigs.get("")?.system;
			const cladefsd = artifact("cladefsd", system?.cladefsd[CLOUD_ARCH]);
			const firecracker = artifact("firecracker", system?.firecracker[CLOUD_ARCH]);
			const origin = ctx.values.get(ORIGIN_KEY);
			if (!origin) {
				throw hotbedError(ErrorCode.Internal, "the request names no controller origin");
			}

			const p = provider();
			const inStock = await p.offers(region);
			const plan =
				req.plan.trim() ||
				defaultCloudPlan(inStock.map((o) => o.id)) ||
				PREFERRED_CLOUD_PLANS[PREFERRED_CLOUD_PLANS.length - 1];
			const stocked = inStock.find((o) => o.id === plan);
			if (stocked?.unfit) {
				throw hotbedError(
					ErrorCode.InvalidArgs,
					`${plan} can't run a cloud node: ${stocked.unfit}`,
				).withSuggestion(`hotbed cloud offers --region ${region} lists the plans that can`);
			}
			if (!stocked) {
				throw hotbedError(
					ErrorCode.ProviderFailed,
					`${p.name} has no ${plan} in stock in ${region}`,
				).withSuggestion(`hotbed cloud offers --region ${region} lists what is`);
			}

			let hostname = "";
			do {
				hostname = `${p.name}-${region}-${randomHex(2)}`;
			} while (
				ctrl.store.cloud.tryGet(hostname) ||
				ctrl.store.fleet.list().some((r) => r.node.hostname === hostname)
			);

			const nowMs = ctrl.now();
			const joinTokenId = `jt_${randomHex(8)}`;
			const joinToken = formatOrgToken("hbj", ctrl.orgId || caller.orgId);
			ctrl.store.tokens.putJoinToken({
				id: joinTokenId,
				tokenHash: await sha256Hex(joinToken),
				label: `cloud node ${hostname}`,
				createdBy: caller.login || caller.hostname,
				createdAt: nowMs,
				expiresAt: nowMs + JOIN_TOKEN_TTL_MS,
			});
			const userData = renderBootstrap({
				controller: origin,
				joinToken,
				hostname,
				cladefsd,
				firecracker,
				sshKeys: secret("ssh-authorized-keys"),
				peerMesh,
				peerSite: `${p.name}-${region}`,
			});
			// Recorded before it is ordered: an order whose answer is lost is
			// found by its label, and a server no node owns is swept.
			ctrl.store.cloud.add(
				create(CloudNodeSchema, {
					hostname,
					provider: p.name,
					plan,
					region,
					state: CloudNodeState.CREATING,
					detail: `ordering from ${p.name}`,
					hourlyUsd: stocked.hourlyUsd,
					idleDestroyAfter: idle,
					created: stamp(caller, req.sessionId, ""),
				}),
				joinTokenId,
			);
			let inst: CloudInstance;
			try {
				inst = await p.create({
					plan,
					region,
					hostname,
					label: labelOf(hostname),
					userData,
					tags: [tag],
				});
			} catch (err) {
				const he = fromUnknownError(err);
				const n = ctrl.store.cloud.get(hostname);
				if (he.retryable || !(err instanceof HotbedError)) {
					// It may have made one: the reconciler looks for it by its label.
					n.detail = `order unconfirmed (${he.message}): looking for its server`;
					ctrl.store.cloud.save(n);
					throw hotbedError(
						ErrorCode.ProviderFailed,
						`${p.name} did not confirm the order: ${he.message}`,
					).withSuggestion(
						`hotbed cloud ls shows whether ${hostname} came up; do not order again until it says`,
					);
				}
				revokeJoinToken(hostname);
				n.state = CloudNodeState.DESTROYED;
				n.destroyed = systemStamp(`${p.name} refused the order: ${he.message}`);
				n.detail = n.destroyed.reason;
				ctrl.store.cloud.save(n);
				throw err;
			}
			const n = ctrl.store.cloud.get(hostname);
			n.instanceId = inst.id;
			n.ip = inst.mainIp;
			if (n.state === CloudNodeState.CREATING) n.detail = `${p.name}: ${inst.status}`;
			ctrl.store.cloud.save(n);
			return withCost(n);
		},

		listCloudNodes(req) {
			const nodes = ctrl.store.cloud.list(req.all ? [] : LIVE_CLOUD_STATES).map(withCost);
			return create(ListCloudNodesResponseSchema, { nodes });
		},

		updateCloudNode(req, ctx) {
			const caller = getCaller(ctx.values);
			requireAdmin(caller, "update cloud nodes");
			const hostname = req.hostname.trim();
			const n = ctrl.store.cloud.get(hostname);
			if (
				n.state === CloudNodeState.DRAINING ||
				n.state === CloudNodeState.DESTROYING ||
				n.state === CloudNodeState.DESTROYED
			) {
				throw hotbedError(
					ErrorCode.Conflict,
					`${n.hostname} is ${CloudNodeState[n.state].toLowerCase()} and cannot be updated`,
				);
			}
			if (req.idleDestroyAfter === undefined) {
				throw hotbedError(
					ErrorCode.InvalidArgs,
					"nothing to update: pass --idle-destroy-after",
				).withSuggestion(
					`hotbed cloud update ${n.hostname} --idle-destroy-after 2h (or 0 for never)`,
				);
			}
			n.idleDestroyAfter = parseIdleDestroyAfter(req.idleDestroyAfter);
			ctrl.store.cloud.save(n);
			return withCost(n);
		},

		async destroyCloudNode(req, ctx) {
			const caller = getCaller(ctx.values);
			requireAdmin(caller, "delete cloud nodes");
			const hostname = req.hostname.trim();
			let n = ctrl.store.cloud.get(hostname);
			if (n.state === CloudNodeState.DESTROYED || n.state === CloudNodeState.DESTROYING) {
				return withCost(n);
			}
			const { row, online } = joinedRow(n);
			if (!req.force && n.nodeId) {
				const liveWs = ctrl.store.workspaces.liveOnNode(n.nodeId);
				if (liveWs.length > 0) {
					if (!row || !online) {
						throw hotbedError(
							ErrorCode.Conflict,
							`${n.hostname} is offline with ${liveWs.length} active workspace${liveWs.length === 1 ? "" : "s"}; cannot live-migrate them off before shutdown`,
						).withSuggestion(
							`wait for ${n.hostname} to come back online, or pass --force to destroy it immediately without migrating`,
						);
					}
					if (activeDrains.has(hostname)) {
						throw hotbedError(
							ErrorCode.Conflict,
							`${n.hostname} is already draining`,
						).withSuggestion(
							`wait for the active drain to finish, or pass --force to destroy immediately`,
						);
					}
					activeDrains.add(hostname);
					n.state = CloudNodeState.DRAINING;
					n.detail = `migrating ${liveWs.length} workspace${liveWs.length === 1 ? "" : "s"} off ${n.hostname}`;
					ctrl.store.cloud.save(n);

					let drained;
					try {
						drained = await drainNode(ctrl, row, {
							reason: CLOUD_SHUTDOWN_DRAIN_REASON,
							signal: ctx.signal,
						});
					} catch (err) {
						const cur = ctrl.store.cloud.get(hostname);
						if (cur.state === CloudNodeState.DRAINING) {
							cur.state = CloudNodeState.READY;
							cur.detail = `drain failed: ${fromUnknownError(err).message}`.slice(0, 2000);
							ctrl.store.cloud.save(cur);
						}
						if (row.node.id) {
							ctrl.store.fleet.setDraining?.(row.node.id, false, "");
							ctrl.nodeChanges?.wake(row.node.hostname);
							ctrl.capacityChanges?.wake("*");
						}
						throw err;
					} finally {
						activeDrains.delete(hostname);
					}
					n = ctrl.store.cloud.get(hostname);
					if (drained.failedCount > 0) {
						const failures = drained.workspaces
							.filter((w) => w.error)
							.map((w) => `${w.workspaceId}: ${w.error}`)
							.join("; ");
						n.state = CloudNodeState.READY;
						n.detail =
							`drain failed (${drained.failedCount} of ${drained.workspaces.length}): ${failures}`.slice(
								0,
								2000,
							);
						ctrl.store.cloud.save(n);
						throw hotbedError(
							ErrorCode.Conflict,
							`refused to destroy ${n.hostname}: failed to migrate ${drained.failedCount} workspace${drained.failedCount === 1 ? "" : "s"} (${failures})`,
						).withSuggestion(
							`bring a compatible target node online and retry \`hotbed cloud destroy ${n.hostname}\`, or pass --force to destroy without migrating`,
						);
					}
				} else if (row) {
					ctrl.store.fleet.setDraining(row.node.id, true, CLOUD_SHUTDOWN_DRAIN_REASON);
					ctrl.nodeChanges.wake(row.node.hostname);
					ctrl.capacityChanges.wake("*");
				}
			} else if (row) {
				ctrl.store.fleet.setDraining(row.node.id, true, CLOUD_SHUTDOWN_DRAIN_REASON);
				ctrl.nodeChanges.wake(row.node.hostname);
				ctrl.capacityChanges.wake("*");
			}
			const who = caller.login || caller.hostname || "someone";
			markDestroying(n, stamp(caller, req.sessionId, `deleted by ${who}`));
			if (n.instanceId) {
				try {
					await provider().destroy(n.instanceId);
				} catch (err) {
					// Recorded as destroying: the reconciler asks again until it is gone.
					const cur = ctrl.store.cloud.get(n.hostname);
					cur.detail = `${cur.detail} (${fromUnknownError(err).message}; asking again)`;
					ctrl.store.cloud.save(cur);
					return withCost(cur);
				}
			}
			return withCost(ctrl.store.cloud.get(n.hostname));
		},

		async putCloudSecret(req, ctx) {
			const caller = getCaller(ctx.values);
			requireAdmin(caller, "set cloud secrets");
			const name = req.name.trim();
			if (!(name in CLOUD_SECRETS)) {
				throw hotbedError(
					ErrorCode.InvalidArgs,
					`no cloud secret is called ${name}`,
				).withSuggestion(`it is one of ${Object.keys(CLOUD_SECRETS).join(", ")}`);
			}
			const value = name === "cladefs-master-key" ? req.value : req.value.trim();
			if (!value.trim()) {
				throw hotbedError(ErrorCode.InvalidArgs, `${name} is empty`).withSuggestion(
					`hotbed cloud set-secret ${name} --file FILE (- for stdin)`,
				);
			}
			if (name === "cladefsd-env") {
				let env: EnvVars;
				try {
					env = parseEnv(value);
				} catch (err) {
					throw hotbedError(
						ErrorCode.InvalidArgs,
						`cladefsd-env is no environment file: ${err instanceof Error ? err.message : String(err)}`,
					).withSuggestion("give it a host's /etc/cladefs/cladefsd.env");
				}
				for (const want of ["CLADEFSD_BUCKET", "CLADEFSD_TOKEN"]) {
					if (!envGet(env, want)) {
						throw hotbedError(
							ErrorCode.InvalidArgs,
							`cladefsd-env sets no ${want}: it is cladefsd's environment file, KEY=VALUE lines`,
						).withSuggestion("give it a host's /etc/cladefs/cladefsd.env");
					}
				}
			}
			if (name === "ssh-authorized-keys") {
				for (const line of value.split("\n").map((l) => l.trim())) {
					if (line && !line.startsWith("#") && !/^(ssh-|ecdsa-|sk-)\S+ \S+/.test(line)) {
						throw hotbedError(
							ErrorCode.InvalidArgs,
							`ssh-authorized-keys holds a line that is no public key: ${line.slice(0, 40)}…`,
						).withSuggestion("give it public keys, such as ~/.ssh/id_ed25519.pub");
					}
				}
			}
			if (PEER_TLS_CLOUD_SECRETS.includes(name)) {
				const want =
					name === "cladefs-peer-key"
						? /-----BEGIN [A-Z ]*PRIVATE KEY-----/
						: /-----BEGIN CERTIFICATE-----/;
				if (!want.test(value)) {
					throw hotbedError(
						ErrorCode.InvalidArgs,
						`${name} is no PEM ${name === "cladefs-peer-key" ? "private key" : "certificate"}`,
					).withSuggestion(`give it a host's /etc/cladefs/peer-tls/${PEER_TLS_FILES[name]}`);
				}
			}
			if (name === "vultr") {
				refuseKeyChangeWhileLive("replacing");
				// A key that does not work is refused now, not at the first create.
				await deps.provider(value).offers(DEFAULT_CLOUD_REGION);
			}
			const nowMs = ctrl.now();
			const by = caller.login || caller.hostname || "unknown";
			ctrl.store.cloud.putSecret({ name, value, updatedAt: nowMs, updatedBy: by });
			return create(CloudSecretSchema, {
				name,
				set: true,
				updatedAt: BigInt(nowMs),
				updatedBy: by,
				help: CLOUD_SECRETS[name],
			});
		},

		listCloudSecrets() {
			return create(ListCloudSecretsResponseSchema, {
				secrets: Object.entries(CLOUD_SECRETS).map(([name, help]) => {
					const s = ctrl.store.cloud.secret(name);
					return create(CloudSecretSchema, {
						name,
						set: Boolean(s),
						updatedAt: BigInt(s?.updatedAt ?? 0),
						updatedBy: s?.updatedBy ?? "",
						help,
					});
				}),
			});
		},

		deleteCloudSecret(req, ctx) {
			requireAdmin(getCaller(ctx.values), "remove cloud secrets");
			const name = req.name.trim();
			if (name === "vultr") refuseKeyChangeWhileLive("removing");
			if (!ctrl.store.cloud.deleteSecret(name)) {
				throw hotbedError(ErrorCode.NotFound, `no cloud secret ${name} is set`).withSuggestion(
					"hotbed cloud secrets lists them",
				);
			}
			return create(CloudSecretSchema, { name, set: false, help: CLOUD_SECRETS[name] ?? "" });
		},

		takeCloudBootSecrets(req, ctx) {
			const n = bootingNode(getCaller(ctx.values), req.hostname);
			// Until its worker joins: no workspace VM, which could read the
			// join token from the metadata service, has run on it yet.
			if (n.nodeId || (n.state !== CloudNodeState.CREATING && n.state !== CloudNodeState.BOOTING)) {
				throw hotbedError(
					ErrorCode.NotAuthorized,
					`${n.hostname} is past its first boot: its secrets are given only before its worker joins`,
				);
			}
			return create(CladefsSecretsSchema, {
				cladefsdEnv: secret("cladefsd-env"),
				masterKey: secret("cladefs-master-key"),
				peerTls: peerTLS(),
			});
		},

		reportCloudBoot(req, ctx) {
			const n = bootingNode(getCaller(ctx.values), req.hostname);
			if (n.state === CloudNodeState.DESTROYING || n.state === CloudNodeState.DESTROYED) {
				return create(ReportCloudBootResponseSchema);
			}
			if (req.cellRoot) {
				ctrl.store.workerConfigs.set(
					n.hostname,
					create(WorkerConfigSchema, {
						defaultRuntime: "vm",
						vm: create(WorkerVMConfigSchema, {
							enabled: true,
							defaultRuntime: true,
							cladefsControlSock: CLADEFSD_CONTROL_SOCK,
							cladefsVmSock: CLADEFSD_VM_SOCK,
							cellRoot: req.cellRoot,
							// Its worker reports addr + site in heartbeats, which scopes
							// intra-DC peers (Heartbeat's cladefsScopedPeers).
							cladefsPeerAddr: req.cladefsPeerAddr || undefined,
							cladefsPeerSite: req.cladefsPeerSite || undefined,
						}),
					}),
					{ replace: true, ifRevision: 0n, updatedBy: n.hostname, nowMs: ctrl.now() },
				);
			}
			if (n.state === CloudNodeState.CREATING) n.state = CloudNodeState.BOOTING;
			if (req.error) {
				n.state = CloudNodeState.FAILED;
				n.lastWorkAt = BigInt(ctrl.now());
				n.detail = `${req.step}: ${req.error}`.slice(0, 2000);
			} else if (n.state === CloudNodeState.BOOTING) {
				n.detail = req.step.slice(0, 200);
			}
			ctrl.store.cloud.save(n);
			return create(ReportCloudBootResponseSchema);
		},
	};

	return { impl, reconcile };
}
