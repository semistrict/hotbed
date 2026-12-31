// CloudService: workers on rented servers. Creating one rents a server whose
// first boot (cloud/bootstrap.ts) makes it a worker; the reconciler
// (cloud-reconcile.ts) follows it from there to its deletion.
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
	CloudSSHKeyResultSchema,
	InstallCloudSSHKeyRequestSchema,
	ListCloudNodesResponseSchema,
	ListCloudOffersResponseSchema,
	ListCloudSecretsResponseSchema,
	OmittedCloudOfferSchema,
	ReportCloudBootResponseSchema,
	UnavailableCloudProviderSchema,
	WorkerConfigSchema,
	WorkerVMConfigSchema,
	type CladefsPeerTLS,
	type CloudNode,
	type ManagedArtifact,
	type Stamp,
} from "../gen/hotbed/v1/hotbed_pb.ts";
import { isOrgAdminCaller, sha256Hex, type CallerIdentity } from "../auth.ts";
import { renderBootstrap, type BootArtifact } from "../cloud/bootstrap.ts";
import { envGet, parseEnv, type EnvVars } from "../cloud/cladefs-secrets.ts";
import {
	CLOUD_POLICIES,
	CLOUD_PROVIDER_NAMES,
	isCloudProviderName,
	type CloudPolicy,
	type CloudProviderName,
} from "../cloud/policies.ts";
import type { CloudInstance, CloudProvider } from "../cloud/provider.ts";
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
import {
	CLOUD_BOOT_TIMEOUT_MS,
	CLOUD_SHUTDOWN_DRAIN_REASON,
	cloudLabel,
	createCloudReconciler,
	idleDestroyMs,
	policyOf,
} from "./cloud-reconcile.ts";
import { drainNode } from "./migration.ts";

const SSH_KEYS = "ssh-authorized-keys";

// Store only the key identity. A comment is neither part of the identity
// nor something to copy to every future server. The SSH wire format has
// two length-prefixed strings, the algorithm name and 32 public bytes.
function ed25519Key(input: string): string {
	const match = /^[ \t]*ssh-ed25519[ \t]+([A-Za-z0-9+/]{68})(?:[ \t]+[^\r\n\0]*)?(?:\r?\n)?$/.exec(
		input,
	);
	if (!match || !atob(match[1]).startsWith("\x00\x00\x00\x0bssh-ed25519\x00\x00\x00\x20")) {
		throw hotbedError(
			ErrorCode.InvalidArgs,
			"expected one OpenSSH Ed25519 public key",
		).withSuggestion("use --file ~/.ssh/id_ed25519.pub");
	}
	return "ssh-ed25519 " + match[1];
}

function hasSSHKey(keys: string, key: string): boolean {
	return keys.split("\n").some(
		(line) =>
			line
				.trim()
				.split(/[ \t]+/, 2)
				.join(" ") === key,
	);
}

/** The secrets cloud nodes are made with, and what each is. */
export const CLOUD_SECRETS: Record<string, string> = {
	...Object.fromEntries(
		CLOUD_PROVIDER_NAMES.map((name) => [
			CLOUD_POLICIES[name].secret,
			CLOUD_POLICIES[name].secretHelp,
		]),
	),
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

/** The secrets no cloud node is made without, besides its provider's. */
const REQUIRED_CLOUD_SECRETS = ["cladefsd-env", "cladefs-master-key"];

/** The secrets that, all three set, put cloud nodes in the cladefs peer mesh. */
export const PEER_TLS_CLOUD_SECRETS = ["cladefs-peer-ca", "cladefs-peer-cert", "cladefs-peer-key"];
/** The file under a host's peer-tls directory each peer secret is. */
const PEER_TLS_FILES: Record<string, string> = {
	"cladefs-peer-ca": "ca.crt",
	"cladefs-peer-cert": "peer.crt",
	"cladefs-peer-key": "peer.key",
};

export const DEFAULT_IDLE_DESTROY_AFTER = "30m";

/**
 * How long after its deadline a server that can shuts itself down: later
 * than the controller deletes it, which says why and retires its node.
 */
const POWER_OFF_GRACE_MS = 10 * 60_000;
/** How long the join token a server's first boot uses lives. */
const JOIN_TOKEN_TTL_MS = 2 * CLOUD_BOOT_TIMEOUT_MS;
const CLOUD_ARCH = "amd64";

/** Where machined (embedding cladefsd) serves, as the first boot sets it up. */
const CLADEFSD_CONTROL_SOCK = "/run/machined/machined.sock";
const CLADEFSD_VM_SOCK = "/run/machined/machined.sock";

export interface CloudDeps {
	/** The provider, given its secret. */
	provider(name: CloudProviderName, secret: string): CloudProvider;
}

function requireAdmin(caller: CallerIdentity, what: string): void {
	if (!isOrgAdminCaller(caller)) {
		throw hotbedError(
			ErrorCode.NotAuthorized,
			`only organization admins may ${what}: it rents servers on the organization's account`,
		);
	}
}

/** What a cloud node has cost, by its provider's billing step, from its order to its end (or now). */
export function cloudCostUsd(n: CloudNode, nowMs: number): number {
	const from = Number(n.created?.at ?? 0n);
	// Until its server is gone, not until its deletion was first asked for.
	const ended = n.endedAt ?? (n.state === CloudNodeState.DESTROYED ? n.destroyed?.at : undefined);
	const to = ended ? Number(ended) : nowMs;
	if (!n.instanceId || to <= from) return 0;
	const step = policyOf(n).billingStepMs;
	return ((Math.ceil((to - from) / step) * step) / 3_600_000) * n.hourlyUsd;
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

/** The plan cloud create takes of these, if any. */
export function defaultCloudPlan(policy: CloudPolicy, plans: readonly string[]): string {
	return policy.preferredPlans.find((p) => plans.includes(p)) ?? "";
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

/** A --max-lifetime in milliseconds, 0 for no limit, which a provider may refuse. */
function parseMaxLifetimeMs(raw: string, policy: CloudPolicy): number {
	const s = raw.trim() || policy.defaultMaxLifetime;
	const capMs = policy.maxLifetimeCapMs;
	const ms =
		s === "0"
			? 0
			: parseDurationMs(s, "--max-lifetime", capMs > 0 ? "2h, 4h" : "4h, or 0 for no limit");
	if (capMs > 0 && (ms === 0 || ms > capMs)) {
		throw hotbedError(
			ErrorCode.InvalidArgs,
			`--max-lifetime ${s} on ${policy.title}: a server there has to have a limit, of at most ${capMs / 3_600_000}h`,
		).withSuggestion(`leave it out for ${policy.defaultMaxLifetime}`);
	}
	return ms;
}

/**
 * Refuses a cloud node's server that joins under another name than its own:
 * its config is kept, and runs name it, by that one.
 */
export function checkCloudHostname(
	ctrl: ControllerContext,
	joinTokenId: string,
	hostname: string,
): void {
	const n = ctrl.store.cloud.byJoinToken(joinTokenId);
	if (!n || n.hostname === hostname) return;
	throw hotbedError(
		ErrorCode.InvalidArgs,
		`cloud node ${n.hostname}'s server joins as ${hostname}: its host name is not the one it was made with`,
	).withSuggestion(`hostnamectl set-hostname ${n.hostname}`);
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
	const tag = `hotbed-${ctrl.clusterId}`;

	const providerFor = (policy: CloudPolicy): CloudProvider | null => {
		const value = secret(policy.secret);
		return value ? deps.provider(policy.name, value) : null;
	};
	const provider = (policy: CloudPolicy): CloudProvider => {
		const p = providerFor(policy);
		if (!p) {
			throw hotbedError(ErrorCode.NotInitialized, `no ${policy.credentials} is set`).withSuggestion(
				`hotbed cloud set-secret ${policy.secret} --file - (${policy.secretSource})`,
			);
		}
		return p;
	};
	/** The provider a request names, or by default the first. */
	const policyNamed = (name: string): CloudPolicy => {
		const wanted = name.trim() || CLOUD_PROVIDER_NAMES[0];
		if (!isCloudProviderName(wanted)) {
			throw hotbedError(
				ErrorCode.InvalidArgs,
				`no cloud provider is called ${wanted}`,
			).withSuggestion(`it is one of ${CLOUD_PROVIDER_NAMES.join(", ")}`);
		}
		return CLOUD_POLICIES[wanted];
	};

	const { reconcile, activeDrains, markDestroying, revokeJoinToken, joinedRow, systemStamp } =
		createCloudReconciler(ctrl, tag, providerFor);

	const withCost = (n: CloudNode): CloudNode => {
		n.costUsd = cloudCostUsd(n, ctrl.now());
		return n;
	};

	const stamp = (caller: CallerIdentity, sessionId: string, reason: string): Stamp =>
		ctrl.userStamp(caller, sessionId, reason).by;

	/** Credentials may not change while servers they made run: others may not be able to delete them. */
	const refuseKeyChangeWhileLive = (policy: CloudPolicy, what: string) => {
		const live = ctrl.store.cloud.list(LIVE_CLOUD_STATES);
		if (live.some((n) => n.provider === policy.name)) {
			throw hotbedError(
				ErrorCode.Conflict,
				`cloud nodes are up: ${what} the ${policy.credentials} would leave their servers with no key that can delete them`,
			).withSuggestion("hotbed cloud ls; destroy them first (hotbed cloud destroy HOST)");
		}
	};
	const policyOfSecret = (name: string): CloudPolicy | undefined =>
		CLOUD_PROVIDER_NAMES.map((p) => CLOUD_POLICIES[p]).find((p) => p.secret === name);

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
			const region = req.region.trim();
			// Each provider whose secret is set, unless one is named.
			const set = CLOUD_PROVIDER_NAMES.map((name) => CLOUD_POLICIES[name]).filter((policy) =>
				secret(policy.secret),
			);
			const policies = req.provider.trim() || set.length === 0 ? [policyNamed(req.provider)] : set;
			const defaultPlans: Record<string, string> = {};
			const asked = await Promise.allSettled(
				policies.map(async (policy) => {
					const p = provider(policy);
					const [offered, regionNames] = await Promise.all([p.offers(region), p.regionNames()]);
					const plans = offered.filter((o) => !o.unfit);
					for (const r of new Set(plans.flatMap((o) => o.regions))) {
						const plan = defaultCloudPlan(
							policy,
							plans.filter((o) => o.regions.includes(r)).map((o) => o.id),
						);
						if (plan) defaultPlans[r] = plan;
					}
					const defaultHere = defaultPlans[region || policy.defaultRegion] ?? "";
					return {
						policy,
						regionNames,
						offers: plans.map((o) =>
							create(CloudOfferSchema, {
								provider: policy.name,
								plan: o.id,
								cpuModel: o.cpuModel,
								cores: o.cores,
								threads: o.threads,
								ramGib: o.ramMib / 1024,
								disks: o.disks,
								hourlyUsd: o.hourlyUsd,
								regions: o.regions,
								isDefault: o.id === defaultHere,
								reserved: policy.reserved,
								defaultMaxLifetime: policy.defaultMaxLifetime,
							}),
						),
						omitted: offered
							.filter((o) => Boolean(o.unfit))
							.map((o) =>
								create(OmittedCloudOfferSchema, {
									provider: policy.name,
									plan: o.id,
									cpuModel: o.cpuModel,
									reason: o.unfit,
									regions: o.regions,
								}),
							),
					};
				}),
			);
			const listed = asked.flatMap((r) => (r.status === "fulfilled" ? [r.value] : []));
			const failed = asked.flatMap((r, i) =>
				r.status === "rejected"
					? [{ provider: policies[i].name, reason: r.reason as unknown }]
					: [],
			);
			// One that can't be asked hides no other's plans; none at all is an error.
			if (listed.length === 0) throw failed[0].reason;
			return create(ListCloudOffersResponseSchema, {
				defaultRegions: Object.fromEntries(
					listed.map(({ policy }) => [policy.name, policy.defaultRegion]),
				),
				regionNames: Object.assign({}, ...listed.map((l) => l.regionNames)) as Record<
					string,
					string
				>,
				defaultPlans,
				offers: listed.flatMap((l) => l.offers).sort((a, b) => a.hourlyUsd - b.hourlyUsd),
				omitted: listed.flatMap((l) => l.omitted),
				unavailable: failed.map(({ provider, reason }) =>
					create(UnavailableCloudProviderSchema, {
						provider,
						error: fromUnknownError(reason).message,
					}),
				),
			});
		},

		async createCloudNode(req, ctx) {
			const caller = getCaller(ctx.values);
			requireAdmin(caller, "make cloud nodes");
			const policy = policyNamed(req.provider);
			const region = req.region.trim() || policy.defaultRegion;
			const idle = req.idleDestroyAfter.trim()
				? parseIdleDestroyAfter(req.idleDestroyAfter)
				: DEFAULT_IDLE_DESTROY_AFTER;
			const maxLifetimeMs = parseMaxLifetimeMs(req.maxLifetime, policy);

			const missing = [policy.secret, ...REQUIRED_CLOUD_SECRETS].filter((name) => !secret(name));
			if (missing.length > 0) {
				throw hotbedError(
					ErrorCode.NotInitialized,
					`cloud nodes need the secret${missing.length > 1 ? "s" : ""} ${missing.join(", ")}`,
				).withSuggestion(missing.map((m) => `hotbed cloud set-secret ${m} --file FILE`).join("; "));
			}
			const peerMesh = peerTLS() !== undefined && policy.peerMesh;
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

			const orderedWith = secret(policy.secret);
			const p = provider(policy);
			const inStock = await p.offers(region);
			const plan =
				req.plan.trim() ||
				defaultCloudPlan(
					policy,
					inStock.map((o) => o.id),
				) ||
				policy.preferredPlans[0];
			const stocked = inStock.find((o) => o.id === plan);
			if (stocked?.unfit) {
				throw hotbedError(
					ErrorCode.InvalidArgs,
					`${plan} can't run a cloud node: ${stocked.unfit}`,
				).withSuggestion(
					`hotbed cloud offers --provider ${policy.name} --region ${region} lists the plans that can`,
				);
			}
			if (!stocked) {
				throw hotbedError(
					ErrorCode.ProviderFailed,
					`${policy.name} has no ${plan} in stock in ${region}`,
				).withSuggestion(
					`hotbed cloud offers --provider ${policy.name} --region ${region} lists what is`,
				);
			}

			let hostname = "";
			do {
				hostname = `${policy.name}-${region}-${randomHex(2)}`;
			} while (
				ctrl.store.cloud.tryGet(hostname) ||
				ctrl.store.fleet.list().some((r) => r.node.hostname === hostname)
			);

			const created = stamp(caller, req.sessionId, "");
			const nowMs = Number(created.at);
			const deleteAt = maxLifetimeMs > 0 ? nowMs + maxLifetimeMs : 0;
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
				peerSite: `${policy.name}-${region}`,
				kernelPackage: policy.kernelPackage,
				cellsOnRootDisk: policy.cellsOnRootDisk,
				powerOffAtMs: deleteAt && policy.shutdownDeletes ? deleteAt + POWER_OFF_GRACE_MS : 0,
			});
			// Nothing is awaited from here to the node's record, which then keeps
			// the key from changing: no server is ordered with a key that is gone.
			if (secret(policy.secret) !== orderedWith) {
				ctrl.store.tokens.revokeJoinToken(joinTokenId, nowMs);
				throw hotbedError(
					ErrorCode.Conflict,
					`the ${policy.credentials} changed meanwhile: nothing was ordered`,
				).withSuggestion("run it again");
			}
			// Recorded before it is ordered: an order whose answer is lost is
			// found by its label, and a server no node owns is swept.
			ctrl.store.cloud.add(
				create(CloudNodeSchema, {
					hostname,
					provider: policy.name,
					plan,
					region,
					state: CloudNodeState.CREATING,
					detail: `ordering from ${policy.name}`,
					hourlyUsd: stocked.hourlyUsd,
					idleDestroyAfter: idle,
					deleteAt: deleteAt ? BigInt(deleteAt) : undefined,
					reserved: policy.reserved,
					created,
				}),
				joinTokenId,
			);
			let inst: CloudInstance;
			try {
				inst = await p.create({
					plan,
					region,
					hostname,
					label: cloudLabel(hostname),
					userData,
					tag,
					orderId: joinTokenId,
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
						`${policy.name} did not confirm the order: ${he.message}`,
					).withSuggestion(
						`hotbed cloud ls shows whether ${hostname} came up; do not order again until it says`,
					);
				}
				revokeJoinToken(hostname);
				n.state = CloudNodeState.DESTROYED;
				n.destroyed = systemStamp(`${policy.name} refused the order: ${he.message}`);
				n.detail = n.destroyed.reason;
				ctrl.store.cloud.save(n);
				throw err;
			}
			const n = ctrl.store.cloud.get(hostname);
			n.instanceId = inst.id;
			n.ip = inst.mainIp;
			if (n.state === CloudNodeState.CREATING) n.detail = `${policy.name}: ${inst.status}`;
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
							ctrl.store.fleet.setDraining(row.node.id, false, "");
							ctrl.nodeChanges.wake(row.node.hostname);
							ctrl.capacityChanges.wake("*");
						}
						throw err;
					} finally {
						activeDrains.delete(hostname);
					}
					n = ctrl.store.cloud.get(hostname);
					// Meanwhile it reached its lifetime, or its server went: that stands.
					if (n.state !== CloudNodeState.DRAINING) return withCost(n);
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
					await provider(policyOf(n)).destroy({ id: n.instanceId, region: n.region });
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
			const keyOf = policyOfSecret(name);
			if (keyOf) {
				refuseKeyChangeWhileLive(keyOf, "replacing");
				// A key that does not work is refused now, not at the first create.
				await deps.provider(keyOf.name, value).verify(tag);
				// A node may have been ordered with the old one meanwhile.
				refuseKeyChangeWhileLive(keyOf, "replacing");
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

		ensureCloudSSHKey(req, ctx) {
			const caller = getCaller(ctx.values);
			requireAdmin(caller, "authorize cloud SSH keys");
			const key = ed25519Key(req.publicKey);
			// No await between read and write in this organization's ControllerDO.
			const current = secret(SSH_KEYS);
			const added = !hasSSHKey(current, key);
			if (added) {
				ctrl.store.cloud.putSecret({
					name: SSH_KEYS,
					value: current ? current + "\n" + key : key,
					updatedAt: ctrl.now(),
					updatedBy: caller.login || caller.hostname || "unknown",
				});
			}
			return create(CloudSSHKeyResultSchema, { added });
		},

		async authorizeCloudSSH(req, ctx) {
			const caller = getCaller(ctx.values);
			requireAdmin(caller, "authorize cloud SSH keys");
			const publicKey = ed25519Key(req.publicKey);
			if (!hasSSHKey(secret(SSH_KEYS), publicKey)) {
				throw hotbedError(
					ErrorCode.NotAuthorized,
					"this key is not approved for cloud nodes",
				).withSuggestion("use hotbed cloud ensure-ssh-key first");
			}
			const n = ctrl.store.cloud.get(req.hostname);
			const row = ctrl.store.fleet.tryGetActive(n.nodeId);
			if (
				n.state !== CloudNodeState.READY ||
				!n.instanceId ||
				!n.nodeId ||
				!row ||
				row.node.hostname !== n.hostname ||
				row.node.draining
			) {
				throw hotbedError(ErrorCode.Conflict, "expected a ready managed cloud node");
			}
			try {
				return await ctrl.tunnel.callUnary(
					n.nodeId,
					n.hostname,
					"/hotbed.v1.WorkspaceService/InstallCloudSSHKey",
					InstallCloudSSHKeyRequestSchema,
					create(InstallCloudSSHKeyRequestSchema, {
						nodeId: n.nodeId,
						hostname: n.hostname,
						publicKey,
						actor: caller.login || caller.hostname || "unknown",
					}),
					CloudSSHKeyResultSchema,
					15_000,
				);
			} catch (err) {
				throw fromWorkerError(n.hostname, err);
			}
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
			const keyOf = policyOfSecret(name);
			if (keyOf) refuseKeyChangeWhileLive(keyOf, "removing");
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
				// Only to a node whose daemon peers can reach.
				peerTls: policyOf(n).peerMesh ? peerTLS() : undefined,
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
							nestedKvm: policyOf(n).nestedKvm || undefined,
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
