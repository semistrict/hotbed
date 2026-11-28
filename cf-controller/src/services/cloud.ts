// CloudService: workers on bare metal rented by the hour. Creating one rents
// a server whose first boot (cloud/bootstrap.ts) makes it a worker; the
// reconciler, run by the maintenance alarm, follows each server from the
// provider's install to its node joining, deletes the server of a node idle
// past its idle_destroy_after (or one that never came up), and retires the
// node once its server is gone.
import type { ServiceImpl } from "@connectrpc/connect";
import { create } from "@bufbuild/protobuf";
import {
	CloudNodeSchema,
	CloudNodeState,
	CloudOfferSchema,
	CloudSecretSchema,
	CloudService,
	CommandState,
	ListCloudNodesResponseSchema,
	ListCloudOffersResponseSchema,
	ListCloudSecretsResponseSchema,
	ReportCloudBootResponseSchema,
	StampSchema,
	WorkerConfigSchema,
	WorkerVMConfigSchema,
	WorkspaceState,
	BaseState,
	type CloudNode,
	type ManagedArtifact,
	type Stamp,
} from "../gen/hotbed/v1/hotbed_pb.ts";
import { isOrgAdminCaller, sha256Hex, type CallerIdentity } from "../auth.ts";
import { renderBootstrap, type BootArtifact } from "../cloud/bootstrap.ts";
import type { CloudProvider } from "../cloud/vultr.ts";
import { ORIGIN_KEY, getCaller } from "../connect-adapter.ts";
import type { ControllerContext } from "../context.ts";
import { parseDurationMs } from "../durations.ts";
import { ErrorCode, hotbedError } from "../errors.ts";
import { randomHex } from "../ids.ts";
import { LIVE_CLOUD_STATES } from "../store/cloud.ts";
import { formatOrgToken } from "../workos.ts";

/** The secrets cloud nodes are made with, and what each is. */
export const CLOUD_SECRETS: Record<string, string> = {
	vultr: "The Vultr API key (my.vultr.com → Account → API), allowed from any IP.",
	"cladefsd-env":
		"cladefsd's environment file: CLADEFSD_BUCKET, CLADEFSD_TOKEN and the bucket's AWS_* credentials (a host's /etc/cladefs/cladefsd.env).",
	"cladefs-master-key": "The cladefs master key file (a host's /etc/cladefs/master-key).",
};

/**
 * What cloud create takes when not told: the first of these in stock in its
 * region (the user's picks: the E-2388G, else the EPYC 4245P).
 */
export const PREFERRED_CLOUD_PLANS = ["vbm-8c-132gb-v2", "vbm-6c-32gb-amd"];
export const DEFAULT_CLOUD_REGION = "ewr";
export const DEFAULT_IDLE_DESTROY_AFTER = "30m";

/** How long a server may take, from its order, to join as a worker before it is failed. */
export const CLOUD_BOOT_TIMEOUT_MS = 60 * 60_000;
/** How long a deleted cloud node stays in cloud ls --all. */
const KEEP_DESTROYED_MS = 7 * 24 * 3_600_000;
/** How long the join token a server's first boot uses lives. */
const JOIN_TOKEN_TTL_MS = 2 * CLOUD_BOOT_TIMEOUT_MS;
const CLOUD_ARCH = "amd64";

/** Where its cladefsd serves, as the first boot sets it up. */
const CLADEFSD_CONTROL_SOCK = "/run/cladefsd/control.sock";
const CLADEFSD_VM_SOCK = "/run/cladefsd/vm.sock";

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

/** The cloud node work keeps: commands, workspaces in use or being made, bases building, sessions. */
function hasWork(ctrl: ControllerContext, nodeId: string): boolean {
	const v = ctrl.store.nodeState.view(nodeId);
	const live = [
		CommandState.QUEUED,
		CommandState.RUNNING,
		CommandState.PARKED,
		CommandState.PAUSED,
	];
	if (v.commands.some((c) => live.includes(c.state))) return true;
	if (
		v.workspaces.some(
			(w) => w.state === WorkspaceState.ACTIVE || w.state === WorkspaceState.PREPARING,
		)
	) {
		return true;
	}
	if (v.bases.some((b) => b.state === BaseState.BUILDING)) return true;
	const row = ctrl.store.fleet.list().find((r) => r.node.id === nodeId);
	return (row?.hb?.activeSessions.length ?? 0) > 0;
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

	/** Deletes its server (the reconciler sees it gone and retires its node). */
	const destroy = async (n: CloudNode, by: Stamp): Promise<CloudNode> => {
		if (n.instanceId) await provider().destroy(n.instanceId);
		const jt = ctrl.store.cloud.joinTokenOf(n.hostname);
		if (jt) ctrl.store.tokens.revokeJoinToken(jt, ctrl.now());
		n.state = n.instanceId ? CloudNodeState.DESTROYING : CloudNodeState.DESTROYED;
		n.destroyed = by;
		n.detail = by.reason;
		ctrl.store.cloud.save(n);
		return n;
	};

	const systemStamp = (reason: string): Stamp =>
		create(StampSchema, { at: BigInt(ctrl.now()), host: "controller", reason });

	/** Its server is gone: its node goes too, with its VM config. */
	const finish = async (n: CloudNode): Promise<boolean> => {
		if (n.nodeId) {
			const row = ctrl.store.fleet.list().find((r) => r.node.id === n.nodeId);
			if (row) {
				if (ctrl.withOnline(row.node).online) return false; // its last heartbeat is still fresh
				await ctrl.retireNode(row);
			}
		}
		ctrl.store.workerConfigs.delete(n.hostname);
		n.state = CloudNodeState.DESTROYED;
		n.detail = n.destroyed?.reason || "its server is gone";
		ctrl.store.cloud.save(n);
		return true;
	};

	const reconcileOne = async (n: CloudNode, p: CloudProvider): Promise<void> => {
		const nowMs = ctrl.now();
		const createdAt = Number(n.created?.at ?? 0n);
		switch (n.state) {
			case CloudNodeState.CREATING:
			case CloudNodeState.BOOTING: {
				if (n.state === CloudNodeState.CREATING) {
					const inst = await p.get(n.instanceId);
					if (!inst) {
						n.state = CloudNodeState.DESTROYED;
						n.destroyed = systemStamp("its server was deleted outside hotbed");
						n.detail = n.destroyed.reason;
						ctrl.store.cloud.save(n);
						return;
					}
					n.ip = inst.mainIp;
					if (inst.status === "active") {
						n.state = CloudNodeState.BOOTING;
						n.detail = "first boot";
					} else {
						n.detail = `${p.name}: ${inst.status}`;
					}
				}
				const row = n.nodeId
					? ctrl.store.fleet.list().find((r) => r.node.id === n.nodeId)
					: undefined;
				if (row && ctrl.withOnline(row.node).online) {
					n.state = CloudNodeState.READY;
					n.readyAt = BigInt(nowMs);
					n.lastWorkAt = BigInt(nowMs);
					n.detail = "";
					const jt = ctrl.store.cloud.joinTokenOf(n.hostname);
					if (jt) ctrl.store.tokens.revokeJoinToken(jt, nowMs);
				} else if (nowMs - createdAt > CLOUD_BOOT_TIMEOUT_MS) {
					n.state = CloudNodeState.FAILED;
					n.lastWorkAt = BigInt(nowMs);
					n.detail = `not a worker ${CLOUD_BOOT_TIMEOUT_MS / 60_000}m after its order (last: ${n.detail || "nothing"})`;
				}
				ctrl.store.cloud.save(n);
				return;
			}
			case CloudNodeState.READY:
			case CloudNodeState.FAILED: {
				if (n.state === CloudNodeState.READY && n.nodeId && hasWork(ctrl, n.nodeId)) {
					n.lastWorkAt = BigInt(nowMs);
					ctrl.store.cloud.save(n);
					return;
				}
				const idle = idleDestroyMs(n.idleDestroyAfter);
				const since = Number(n.lastWorkAt ?? n.readyAt ?? BigInt(createdAt));
				if (idle > 0 && nowMs - since >= idle) {
					const why =
						n.state === CloudNodeState.FAILED
							? `failed (${n.detail}); deleted after ${n.idleDestroyAfter} kept for a look`
							: `no work for ${n.idleDestroyAfter}`;
					await destroy(n, systemStamp(why));
				}
				return;
			}
			case CloudNodeState.DESTROYING: {
				const inst = await p.get(n.instanceId);
				if (inst) {
					await p.destroy(n.instanceId);
					n.detail = `${n.destroyed?.reason ?? ""} (${p.name}: deleting)`.trim();
					ctrl.store.cloud.save(n);
					return;
				}
				await finish(n);
				return;
			}
		}
	};

	const reconcile = async (): Promise<void> => {
		ctrl.store.cloud.pruneDestroyed(ctrl.now() - KEEP_DESTROYED_MS);
		const nodes = ctrl.store.cloud.list(LIVE_CLOUD_STATES);
		if (nodes.length === 0) return;
		const p = provider();
		const errors: string[] = [];
		for (const n of nodes) {
			try {
				await reconcileOne(n, p);
			} catch (err) {
				errors.push(`${n.hostname}: ${err instanceof Error ? err.message : String(err)}`);
			}
		}
		if (errors.length > 0) throw new Error(errors.join("; "));
	};

	const impl: ServiceImpl<typeof CloudService> = {
		async listCloudOffers(req) {
			const p = provider();
			const region = req.region.trim();
			const [plans, regionNames] = await Promise.all([p.offers(region), p.regionNames()]);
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
			});
		},

		async createCloudNode(req, ctx) {
			const caller = getCaller(ctx.values);
			requireAdmin(caller, "make cloud nodes");
			const region = req.region.trim() || DEFAULT_CLOUD_REGION;
			const idle = req.idleDestroyAfter.trim() || DEFAULT_IDLE_DESTROY_AFTER;
			idleDestroyMs(idle);

			const missing = Object.keys(CLOUD_SECRETS).filter((name) => !secret(name));
			if (missing.length > 0) {
				throw hotbedError(
					ErrorCode.NotInitialized,
					`cloud nodes need the secret${missing.length > 1 ? "s" : ""} ${missing.join(", ")}`,
				).withSuggestion(missing.map((m) => `hotbed cloud set-secret ${m} --file FILE`).join("; "));
			}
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
				hotbed: { url: build.downloadUrl, path: build.path, sha256: build.sha256 },
				cladefsd,
				firecracker,
				cladefsdEnv: secret("cladefsd-env"),
				masterKey: secret("cladefs-master-key"),
			});
			let inst;
			try {
				inst = await p.create({
					plan,
					region,
					hostname,
					label: `hotbed ${hostname}`,
					userData,
					tags: ["hotbed"],
				});
			} catch (err) {
				ctrl.store.tokens.revokeJoinToken(joinTokenId, ctrl.now());
				throw err;
			}
			const n = create(CloudNodeSchema, {
				hostname,
				provider: p.name,
				plan,
				region,
				state: CloudNodeState.CREATING,
				detail: `${p.name}: ${inst.status}`,
				instanceId: inst.id,
				ip: inst.mainIp,
				hourlyUsd: stocked.hourlyUsd,
				idleDestroyAfter: idle,
				created: stamp(caller, req.sessionId, ""),
			});
			ctrl.store.cloud.add(n, joinTokenId);
			return withCost(n);
		},

		listCloudNodes(req) {
			const nodes = ctrl.store.cloud.list(req.all ? [] : LIVE_CLOUD_STATES).map(withCost);
			return create(ListCloudNodesResponseSchema, { nodes });
		},

		async destroyCloudNode(req, ctx) {
			const caller = getCaller(ctx.values);
			requireAdmin(caller, "delete cloud nodes");
			const n = ctrl.store.cloud.get(req.hostname.trim());
			if (n.state === CloudNodeState.DESTROYED || n.state === CloudNodeState.DESTROYING) {
				return withCost(n);
			}
			const who = caller.login || caller.hostname || "someone";
			return withCost(await destroy(n, stamp(caller, req.sessionId, `deleted by ${who}`)));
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
				const keys = value
					.split("\n")
					.map((l) => l.trim())
					.filter((l) => l && !l.startsWith("#"))
					.map((l) => l.split("=", 1)[0]);
				for (const want of ["CLADEFSD_BUCKET", "CLADEFSD_TOKEN"]) {
					if (!keys.includes(want)) {
						throw hotbedError(
							ErrorCode.InvalidArgs,
							`cladefsd-env sets no ${want}: it is cladefsd's environment file, KEY=VALUE lines`,
						).withSuggestion("give it a host's /etc/cladefs/cladefsd.env");
					}
				}
			}
			if (name === "vultr") {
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
			if (!ctrl.store.cloud.deleteSecret(name)) {
				throw hotbedError(ErrorCode.NotFound, `no cloud secret ${name} is set`).withSuggestion(
					"hotbed cloud secrets lists them",
				);
			}
			return create(CloudSecretSchema, { name, set: false, help: CLOUD_SECRETS[name] ?? "" });
		},

		reportCloudBoot(req, ctx) {
			const caller = getCaller(ctx.values);
			const n = caller.joinTokenId ? ctrl.store.cloud.byJoinToken(caller.joinTokenId) : null;
			if (!n || n.hostname !== req.hostname) {
				throw hotbedError(
					ErrorCode.NotAuthorized,
					"only a cloud node's first boot reports on it, with its own join token",
				);
			}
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
