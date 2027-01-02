import type { D7 } from "../d7.ts";
import { ConnectError, type ServiceImpl } from "@connectrpc/connect";
import { clone, create, toBinary } from "@bufbuild/protobuf";
import {
	BaseSchema,
	BaseState,
	CladefsCellSchema,
	CloudflareAuthStatusSchema,
	ClusterService,
	CladefsPeerEndpointSchema,
	CladefsSecretsSchema,
	CommandDiagnosticsSchema,
	CommandState,
	DaemonLogLevel,
	type CladefsCell,
	type CladefsStore,
	DeleteRepoResponseSchema,
	DeleteWorkerConfigResponseSchema,
	EnsureOSBaseImageResponseSchema,
	FreshenState,
	GetCommandDiagnosticsResponseSchema,
	GetFreshenResponseSchema,
	GetWorkerConfigResponseSchema,
	HeartbeatResponseSchema,
	HourBucketSchema,
	ImportOSBaseImageRequestSchema,
	ImportOSBaseImageResponseSchema,
	JoinResponseSchema,
	ListBasesResponseSchema,
	ListEventsResponseSchema,
	ListFreshensResponseSchema,
	ListNodesResponseSchema,
	ListPlacementsResponseSchema,
	ListProjectsResponseSchema,
	ListReposResponseSchema,
	ListStepsResponseSchema,
	NodeBaseSchema,
	NodeDetailSchema,
	NodeSystemUpgradeSchema,
	NodeUsageSchema,
	PushCommandOutputResponseSchema,
	PushDaemonLogsResponseSchema,
	PushEventsResponseSchema,
	RepoSchema,
	RepoSummarySchema,
	SaveCommandDiagnosticsResponseSchema,
	SaveCommandSampleResponseSchema,
	ListCommandSamplesResponseSchema,
	SnapshotSchema,
	StepOnNodeSchema,
	StepSchema,
	StepState,
	StepStatusSchema,
	StopCommandRequestSchema,
	StopNodeWorkResponseSchema,
	StopNodeWorkResultSchema,
	TotalsSchema,
	InstallSandboxImageRequestSchema,
	InstallSandboxImageResponseSchema,
	UpgradeSystemResponseSchema,
	WorkerConfigSchema,
	WorkerUpgradeSystemRequestSchema,
	type Base,
	type BaseFreshen,
	type ClusterEvent,
	type Command,
	type CommandDiagnostics,
	type FinishedCommand,
	type HeartbeatRequest,
	type HourBucket,
	type Node,
	type NodeSystemUpgrade,
	type PlacementDecision,
	type ProjectSteps,
	type Repo,
	type RepoSummary,
	type SharedBase,
	type Step,
	type Totals,
} from "../gen/hotbed/v1/hotbed_pb.ts";
import type { ReadonlyNodeView } from "../placement.ts";
import { isSupportedPlatform } from "../builds.ts";
import { isOrgAdminCaller, sha256Hex } from "../auth.ts";
import { keptLogId } from "../command-do.ts";
import { getCaller } from "../connect-adapter.ts";
import { doNameForOrg, formatOrgToken, type OrgEnv } from "../orgs.ts";
import { checkCloudHostname, linkCloudNode } from "./cloud.ts";
import { cladefsStoreMismatch } from "../cloud/cladefs-secrets.ts";
import {
	canonicalizeSharedBase,
	ensureRepoProject,
	hostingFor,
	projectsWithCounts,
	repoById,
} from "../project-scope.ts";
import {
	hydrateBaseView,
	hydrateCommandView,
	hydrateWorkspaceView,
	PROJECT_NAME_RE,
	REPO_ID_RE,
	STEP_NAME_RE,
	type ControllerContext,
} from "../context.ts";
import { setupStepsReminder } from "../reminders.ts";
import { ErrorCode, codeOf, hotbedError } from "../errors.ts";
import { parseSinceMs } from "../durations.ts";
import { buildFreshenSummary, isFreshenActive, quantile, withLiveState } from "../freshens.ts";
import { canonicalRemote, validateRepoURL } from "../gitops.ts";
import { parseBuildNumber } from "../version.ts";
import { stepHash } from "../ids.ts";
import { isCommandLive } from "../wakeups.ts";
import { cellKey } from "../store/cladefs.ts";
import { KEEP_PLACEMENTS_MS, type ForkRow } from "../store/index.ts";
import { combineSeries, dayHours, hourOf, SAMPLE_SECONDS, type R2Totals } from "../series.ts";
import { applyOrgCladefsTenant, assertNoTenantOverride } from "../worker-config.ts";
import {
	drainNode,
	hasOrphanedPendingMigrations,
	reconcilePendingMigrations,
} from "./migration.ts";
import type { ScheduleRunner } from "./schedules.ts";
import type { WorkspaceHelpers } from "./workspaces.ts";

function knownStepsForProject(nvs: readonly ReadonlyNodeView[], projectName: string): Step[] {
	let newest: ProjectSteps | undefined;
	for (const nv of nvs) {
		for (const ps of nv.projectSteps ?? []) {
			if (ps.project !== projectName) continue;
			if (!newest || ps.readAt > newest.readAt) {
				newest = ps;
			}
		}
	}
	return newest?.steps ?? [];
}

function mergeSteps(
	projSteps: Step[],
	knownSteps: Step[],
	checkoutRepo: string,
	reqSteps: Step[],
): Step[] {
	let extra: Step[];
	if (checkoutRepo) {
		const prefix = `${checkoutRepo}/`;
		const kept: Step[] = [];
		let inserted = false;
		for (const s of knownSteps) {
			if (s.name.startsWith(prefix)) {
				if (!inserted) {
					kept.push(...reqSteps);
					inserted = true;
				}
				continue;
			}
			kept.push(s);
		}
		if (!inserted) {
			kept.push(...reqSteps);
		}
		extra = kept;
	} else if (reqSteps.length > 0) {
		// Older CLI without checkout_repo: replace known steps sharing the same
		// repo prefix(es) so steps are not duplicated.
		const prefixes = new Set<string>();
		for (const s of reqSteps) {
			const slash = s.name.indexOf("/");
			if (slash > 0) prefixes.add(s.name.slice(0, slash + 1));
		}
		const kept: Step[] = [];
		let inserted = false;
		for (const s of knownSteps) {
			const slash = s.name.indexOf("/");
			const pfx = slash > 0 ? s.name.slice(0, slash + 1) : "";
			if (pfx && prefixes.has(pfx)) {
				if (!inserted) {
					kept.push(...reqSteps);
					inserted = true;
				}
				continue;
			}
			kept.push(s);
		}
		if (!inserted) {
			kept.push(...reqSteps);
		}
		extra = kept;
	} else {
		extra = knownSteps;
	}
	return [...projSteps, ...extra];
}

function findKnownStep(steps: Step[], name: string): Step | undefined {
	const exact = steps.find((s) => s.name === name);
	if (exact) return exact;
	const suffix = `/${name}`;
	const matches = steps.filter((s) => s.name.endsWith(suffix));
	return matches.length === 1 ? matches[0] : undefined;
}

const EVENTS_SHOWN = 80;
const PLACEMENTS_SHOWN = 100;
const HISTORY_SHOWN = 1000;
const ADMISSION_EVENTS_SHOWN = 500;
const ADMISSION_KINDS = ["hold", "unhold", "wait"];
const MAX_DIAGNOSTICS_RESPONSE_BYTES = 2 * 1024 * 1024;

const DEFAULT_FRESHEN_WINDOW_MS = 24 * 3600_000;
const DEFAULT_FRESHEN_LIMIT = 30;

// clusterCladefsStore is the store the cluster's cladefs secrets name, or
// undefined while it has none, or none that parse (logged: set-secret refuses
// those).
async function clusterCladefsStore(
	ctrl: ControllerContext,
	nowMs: number,
): Promise<CladefsStore | undefined> {
	try {
		return await ctrl.clusterCladefsStore();
	} catch (err) {
		ctrl.store.daemonLogs.log(
			DaemonLogLevel.ERROR,
			"the cluster's cladefs secrets name no store: nodes' cladefs daemons go unchecked",
			{ err: err instanceof Error ? err.message : String(err) },
			nowMs,
		);
		return undefined;
	}
}

// How long a project base nobody holds is kept, once a newer base replaced
// it: long enough for a node that was just handed it to fork it, and for a
// worker that heartbeats without its bases (upgrading, or its cladefs down) to
// hold them again.
const SHARED_BASE_RETIRE_GRACE_MS = 15 * 60_000;

// Whether a heartbeat says which shared-bucket bases its worker holds: one
// whose cladefs backend is up (it offers vm or cladefs) and is on the
// controller's build (an older one may not know held_bases, and an older
// Mac's machined kept its cells in a bucket of its own). Others keep the
// holds they last reported.
export function reportsHeldBases(req: HeartbeatRequest, wantBuild: number): boolean {
	if (!(req.resources?.runtimes ?? []).some((r) => r === "vm" || r === "cladefs")) return false;
	return wantBuild === 0 || parseBuildNumber(req.resources?.version ?? "") >= wantBuild;
}

function checkProjectName(name: string): void {
	if (!PROJECT_NAME_RE.test(name)) {
		throw hotbedError(
			ErrorCode.InvalidArgs,
			`project name "${name}" must be lowercase letters, digits and dashes, at most 40`,
		);
	}
}

function canonicalRemotes(repos: string[]): string[] {
	return repos.map((r) => {
		const c = canonicalRemote(r);
		if (!c) throw hotbedError(ErrorCode.InvalidArgs, `repo "${r}" is not a git remote`);
		return c;
	});
}

function summarizeRepo(repo: Repo, bases: Base[]): RepoSummary {
	const cleaned = repo.url.replace(/\/+$/, "");
	const parts = cleaned.split(/[/:]/).filter(Boolean);
	const rawName =
		parts.length >= 2 ? `${parts[parts.length - 2]}/${parts[parts.length - 1]}` : cleaned;
	const out = create(RepoSummarySchema, {
		id: repo.id,
		name: rawName.replace(/\.git$/, ""),
		remote: canonicalRemote(repo.url),
	});
	let cold: Base | undefined;
	let checkout: Base["repos"][number] | undefined;
	for (const b of bases) {
		if (!b.cold || (b.state !== BaseState.WARM && b.state !== BaseState.STALE)) continue;
		const r = b.repos.find((x) => x.repo === repo.id);
		if (r && (!cold || b.generation > cold.generation)) {
			cold = b;
			checkout = r;
		}
	}
	if (!cold || !checkout) return out;
	out.units = cold.units;
	out.coldBuildSeconds = cold.buildSeconds;
	if (checkout.toolchain.startsWith("rust")) out.language = "rust";
	else if (checkout.toolchain.startsWith("go")) out.language = "go";
	else if (checkout.toolchain.startsWith("node")) out.language = "typescript";
	return out;
}

function buildHourly(
	history: readonly FinishedCommand[],
	forks: ForkRow[],
	nowMs: number,
	hourlyR2: Map<number, { up: number; down: number }>,
): HourBucket[] {
	const dh = dayHours(nowMs);
	const idx = new Map<number, number>();
	const out = dh.map((h, i) => {
		idx.set(h, i);
		const r2 = hourlyR2.get(h);
		return create(HourBucketSchema, {
			hour: BigInt(h),
			uploadBytes: BigInt(Math.round(r2?.up ?? 0)),
			downloadBytes: BigInt(Math.round(r2?.down ?? 0)),
		});
	});
	const waits: number[][] = out.map(() => []);
	for (const c of history) {
		const i = idx.get(hourOf(Number(c.endedAt)));
		if (i === undefined) continue;
		const b = out[i];
		waits[i].push(c.queuedSeconds);
		b.parks += c.parks;
		if (c.coldSeconds === undefined || c.state === CommandState.CANCELLED) continue;
		b.builds++;
		b.spentSeconds += c.seconds;
		b.savedSeconds += Math.max(0, c.coldSeconds - c.seconds);
	}
	for (const f of forks) {
		const i = idx.get(hourOf(f.at));
		if (i !== undefined) out[i].forks++;
	}
	for (let i = 0; i < out.length; i++) {
		out[i].queueWaitP95Seconds = quantile(waits[i], 0.95);
	}
	return out;
}

function buildTotals(
	history: readonly FinishedCommand[],
	forks: ForkRow[],
	oom: number,
	r2Totals: R2Totals,
): Totals {
	const t = create(TotalsSchema, {
		oomKills: oom,
		forks: forks.length,
		r2UploadBytes: BigInt(Math.round(r2Totals.up)),
		r2DownloadBytes: BigInt(Math.round(r2Totals.down)),
		r2PutRequests: BigInt(Math.round(r2Totals.puts)),
		r2GetRequests: BigInt(Math.round(r2Totals.gets)),
		r2FailedRequests: BigInt(Math.round(r2Totals.fails)),
		r2CommitWaitSeconds: r2Totals.waitNs / 1e9,
		peerPartsGiven: BigInt(Math.round(r2Totals.peerGiven)),
		peerPartsServed: BigInt(Math.round(r2Totals.peerServed)),
		peerGivenBytes: BigInt(Math.round(r2Totals.peerGivenBytes)),
		peerServedBytes: BigInt(Math.round(r2Totals.peerServedBytes)),
	});
	for (const c of history) {
		t.parks += c.parks;
		if (c.coldSeconds === undefined || c.state === CommandState.CANCELLED) continue;
		t.builds++;
		t.savedSeconds += Math.max(0, c.coldSeconds - c.seconds);
	}
	const ms = forks.filter((f) => f.millis >= 0).map((f) => f.millis);
	t.medianForkMillis = BigInt(Math.round(quantile(ms, 0.5)));
	return t;
}

const MAX_R2_WIPE_ROUNDS = 400;

async function wipeR2Bucket(bucket: R2Bucket): Promise<{ deleted: number; complete: boolean }> {
	let deleted = 0;
	for (let round = 0; round < MAX_R2_WIPE_ROUNDS; round++) {
		const listed = await bucket.list({ limit: 1000 });
		if (listed.objects.length === 0) {
			return { deleted, complete: true };
		}
		const keys = listed.objects.map((o) => o.key);
		await bucket.delete(keys);
		deleted += keys.length;
		if (!listed.truncated) {
			return { deleted, complete: true };
		}
	}
	const check = await bucket.list({ limit: 1 });
	return { deleted, complete: check.objects.length === 0 };
}

function isDarwinNode(node: { resources?: { os?: string; kernel?: string } }): boolean {
	const os = node.resources?.os;
	if (os) return os === "darwin";
	return Boolean(node.resources?.kernel?.startsWith("Darwin"));
}

export function createClusterService(
	ctrl: ControllerContext,
	schedules: ScheduleRunner,
	workspaces: WorkspaceHelpers,
	gcBucket?: R2Bucket,
	d7?: D7,
	orgEnv: OrgEnv = {},
): ServiceImpl<typeof ClusterService> {
	function checkClusterId(callerHost: string, clusterId: string): void {
		if (clusterId !== ctrl.clusterId) {
			throw hotbedError(
				ErrorCode.ClusterMismatch,
				`${callerHost} joined cluster ${clusterId}, but this controller runs cluster ${ctrl.clusterId}`,
			).withSuggestion("join this cluster with a new state directory: hotbed join CONTROLLER DIR");
		}
	}

	const osBaseInFlight = new Map<string, Promise<CladefsCell>>();

	function mergeEvents(lists: ClusterEvent[][], limit: number): ClusterEvent[] {
		const merged: ClusterEvent[] = [];
		const seen = new Set<string>();
		for (const list of lists) {
			for (const ev of list) {
				const key = `${ev.nodeId}|${ev.at}|${ev.kind}|${ev.text}|${ev.ref?.type ?? ""}|${ev.ref?.id ?? ""}`;
				if (seen.has(key)) continue;
				seen.add(key);
				merged.push(ev);
			}
		}
		merged.sort((a, b) => {
			if (b.at !== a.at) return b.at > a.at ? 1 : -1;
			if (b.id !== a.id) return b.id > a.id ? 1 : -1;
			return a.nodeId < b.nodeId ? -1 : a.nodeId > b.nodeId ? 1 : 0;
		});
		return merged.length > limit ? merged.slice(0, limit) : merged;
	}

	async function filteredEvents(
		nodeId: string,
		kinds: string[],
		limit: number,
	): Promise<ClusterEvent[]> {
		const nodes = ctrl.store.fleet.list();
		const targetNodes = nodeId ? nodes.filter((r) => r.node.id === nodeId) : nodes;
		const workerLists = await Promise.all(
			targetNodes.map((r) =>
				ctrl.workers.recentEvents(r.node.id, r.node.hostname, { kinds, limit }),
			),
		);
		return mergeEvents(workerLists, limit);
	}

	/**
	 * What the snapshot shows of the workers, from their WorkerDOs: one call
	 * each for its part of the charts, its newest events and its log summary,
	 * which the WorkerDO keeps until its data changes.
	 */
	async function workerCockpits(nvs: readonly ReadonlyNodeView[], nowMs: number) {
		const admission = { kinds: ADMISSION_KINDS, limit: ADMISSION_EVENTS_SHOWN };
		const cockpits = await Promise.all(
			nvs.map((nv) =>
				ctrl.workers.cockpit(nv.node.id, nv.node.hostname, nowMs, EVENTS_SHOWN, admission),
			),
		);
		return {
			...combineSeries(new Map(nvs.map((nv, i) => [nv.node.id, cockpits[i].series])), nowMs),
			events: mergeEvents(
				cockpits.map((c) => c.events),
				EVENTS_SHOWN,
			),
			admissionEvents: mergeEvents(
				cockpits.map((c) => c.admissionEvents),
				ADMISSION_EVENTS_SHOWN,
			),
			logSummaries: new Map(nvs.map((nv, i) => [nv.node.id, cockpits[i].logs])),
		};
	}

	function filteredPlacements(nodeId: string, session: string, limit: number): PlacementDecision[] {
		const all = ctrl.store.fleet.placementsSince(ctrl.now() - KEEP_PLACEMENTS_MS);
		const out: PlacementDecision[] = [];
		for (const d of all) {
			if (out.length >= limit) break;
			const weighed = !nodeId || d.candidates.some((c) => c.nodeId === nodeId);
			if (weighed && (!session || d.sessionId === session)) {
				out.push(d);
			}
		}
		return out;
	}

	async function ensureCommandOrDiagnosticsExist(id: string): Promise<void> {
		if (await ctrl.commands.hasDiagnostics(id)) return;
		ctrl.store.commands.lookup(id);
	}

	return {
		connectD7: (_, ctx) => d7!.connect(getCaller(ctx.values)),
		getD7Link: (req, ctx) => d7!.status(getCaller(ctx.values), req.checkWorkload),
		disconnectD7: (_, ctx) => d7!.disconnect(getCaller(ctx.values)),
		resolveD7Thread: (req) => d7!.resolve(req.threadId, req.environmentId),
		async join(_req, ctx) {
			const caller = getCaller(ctx.values);
			const nowMs = ctrl.now();
			if (caller.joinTokenId) checkCloudHostname(ctrl, caller.joinTokenId, caller.hostname);
			const node = ctrl.store.fleet.join(caller.nodeId, caller.hostname, caller.login, nowMs);
			if (caller.joinTokenId) linkCloudNode(ctrl, caller.joinTokenId, node.id);
			let workerToken = "";
			if (caller.authMethod !== "worker-token") {
				const orgId = ctrl.orgId || caller.orgId;
				workerToken = formatOrgToken("hbw", orgId);
				const hash = await sha256Hex(workerToken);
				ctrl.store.tokens.putWorkerToken(hash, node.id, node.hostname, nowMs);
			}
			return create(JoinResponseSchema, {
				clusterId: ctrl.clusterId,
				node: ctrl.withOnline(node),
				workerToken,
			});
		},

		async pushEvents(req, ctx) {
			const caller = getCaller(ctx.values);
			checkClusterId(caller.hostname, req.clusterId);
			if (!ctrl.store.fleet.has(caller.nodeId)) {
				throw hotbedError(ErrorCode.NotJoined, `node ${caller.nodeId} has not joined this cluster`);
			}
			const nowMs = ctrl.now();
			const res = ctrl.store.nodeState.push(
				caller.nodeId,
				req,
				nowMs,
				ctrl.creatingWorkspacesSet(),
				caller.hostname,
			);
			// Persist per-command profiles/diagnostics to CommandDO and feed events
			// to WorkerDO in waitUntil (matching heartbeat's recordSample) so a single
			// wedged or slow CommandDO/WorkerDO never stalls PushEvents, never blocks
			// node.applied from advancing, and never drops session wakes or settlement.
			for (const ev of req.events) {
				if (ev.change.case !== "command") continue;
				const cc = ev.change.value;
				const cmd = cc.command;
				if (!cmd || cc.what === "forgotten") continue;
				if (cc.profile) {
					const commandId = cc.profile.commandId || cmd.id;
					ctrl.waitUntil(
						ctrl.commands
							.saveProfile(caller.nodeId, Number(cmd.endedAt ?? ev.at), cc.profile, nowMs)
							.catch((err) => {
								ctrl.store.daemonLogs.log(
									DaemonLogLevel.WARN,
									"save command profile",
									{
										node: caller.hostname,
										commandId,
										err: err instanceof Error ? err.message : String(err),
									},
									ctrl.now(),
								);
							}),
					);
				}
				if (cc.diagnostics) {
					const commandId = cc.diagnostics.commandId || cmd.id;
					ctrl.waitUntil(
						ctrl.commands
							.saveDiagnostics(caller.nodeId, cc.diagnostics, Number(ev.at))
							.catch((err) => {
								ctrl.store.daemonLogs.log(
									DaemonLogLevel.WARN,
									"save command diagnostics",
									{
										node: caller.hostname,
										commandId,
										err: err instanceof Error ? err.message : String(err),
									},
									ctrl.now(),
								);
							}),
					);
				}
			}
			if (res.feedEvents.length > 0) {
				ctrl.waitUntil(
					ctrl.workers.appendEvents(caller.nodeId, caller.hostname, res.feedEvents).catch((err) => {
						ctrl.store.daemonLogs.log(
							DaemonLogLevel.WARN,
							"append worker feed events",
							{
								node: caller.hostname,
								count: res.feedEvents.length,
								err: err instanceof Error ? err.message : String(err),
							},
							ctrl.now(),
						);
					}),
				);
			}
			ctrl.sessionWakes.wakeAll(res.sessions);
			if (res.sessions.size > 0) {
				ctrl.noteSessionsWork(res.sessions);
			}
			if (res.lost.length > 0) ctrl.loseRuns(res.lost);
			if (res.finished) {
				// Update scheduled-run outcomes synchronously in SQLite, then run async
				// workspace release / CI log archival in waitUntil so PushEvents never
				// stalls behind slow worker-tunnel or R2 I/O.
				const toEnd = ctrl.settleScheduleRunsSync();
				ctrl.waitUntil(ctrl.finishSettledRuns(toEnd));
			}
			if (res.finished || res.lost.length > 0) {
				ctrl.nodeChanges.wake(caller.hostname);
				ctrl.capacityChanges.wake("*");
			}
			return create(PushEventsResponseSchema, {
				applied: res.applied,
				checkpointNeeded: res.checkpointNeeded,
			});
		},

		async heartbeat(req, ctx) {
			const caller = getCaller(ctx.values);
			checkClusterId(caller.hostname, req.clusterId);
			const nowMs = ctrl.now();
			const cluster = await clusterCladefsStore(ctrl, nowMs);
			if (req.cladefsStore) {
				req.cladefsStore.mismatch = cluster ? cladefsStoreMismatch(req.cladefsStore, cluster) : "";
			}
			const sample = ctrl.store.fleet.beat(caller.nodeId, req, nowMs);
			// Record telemetry in waitUntil so a slow, cold-starting, or pruning
			// WorkerDO never stalls or fails a worker's heartbeat RPC.
			ctrl.waitUntil(
				ctrl.workers.recordSample(caller.nodeId, caller.hostname, sample).catch((err) => {
					ctrl.store.daemonLogs.log(
						DaemonLogLevel.WARN,
						"record worker heartbeat sample",
						{
							node: caller.hostname,
							err: err instanceof Error ? err.message : String(err),
						},
						ctrl.now(),
					);
				}),
			);
			// A node whose daemon is on another bucket holds and retires no
			// shared base: its cells are not the cluster's.
			const onClusterStore = !req.cladefsStore?.mismatch;
			const holdsBases = onClusterStore && reportsHeldBases(req, ctrl.follows(req.resources));
			if (holdsBases) {
				const canonHeld = req.heldBases.map((hb) => canonicalizeSharedBase(ctrl, hb));
				const recorded = ctrl.store.cladefs.recordHeldBases(
					caller.nodeId,
					req.resources?.arch ?? "",
					canonHeld,
					req.retiredBases,
					nowMs,
					ctrl.cladefsTenantId,
				);
				ctrl.store.snapshots.confirmRetired(req.retiredBases);
				ctrl.store.captures.confirmRetired(req.retiredBases);
				ctrl.store.falsim.confirmRetired(req.retiredBases);
				ctrl.store.cladefs.confirmOrphanRetired(req.retiredBases);
				for (const hb of canonHeld) {
					if (hb.cell && hb.cell.cell > 0n) {
						ctrl.store.captures.completeByCell(hb.cell.tenant, hb.cell.cell);
					}
				}
				for (const r of recorded) {
					ctrl.clearBaseCaptureForKey(r.project, r.arch, r.runtime, r.tenant);
				}
			}
			ctrl.nodeChanges.wake(caller.hostname);
			ctrl.capacityChanges.wake("*");
			if (!ctrl.tunnel.isConnected(caller.nodeId) && ctrl.tunnel.reconcileNode) {
				ctrl.waitUntil(
					ctrl.tunnel.reconcileNode(caller.nodeId).then(() => {
						if (hasOrphanedPendingMigrations(ctrl)) {
							return reconcilePendingMigrations(ctrl);
						}
					}),
				);
			} else if (hasOrphanedPendingMigrations(ctrl)) {
				ctrl.waitUntil(reconcilePendingMigrations(ctrl));
			}
			const { projects, release } = hostingFor(ctrl, caller.nodeId, caller.hostname);
			if (ctrl.builds.needsImmediateRefresh(nowMs)) {
				try {
					await ctrl.builds.ensureLoaded(nowMs);
				} catch (err) {
					ctrl.store.daemonLogs.log(
						DaemonLogLevel.WARN,
						"load controller build release metadata",
						{ err: err instanceof Error ? err.message : String(err) },
						nowMs,
					);
				}
			}
			const build = ctrl.builds.buildForNode(req.resources);
			const reqPeerAddr = req.cladefsPeerAddr.trim();
			const reqPeerSite = req.cladefsPeerSite.trim();
			const peerSet = new Set<string>();
			if (reqPeerAddr) {
				for (const nr of ctrl.store.fleet.list()) {
					const peerAddr = nr.hb?.cladefsPeerAddr?.trim();
					const peerSite = nr.hb?.cladefsPeerSite?.trim() ?? "";
					if (peerAddr && peerSite === reqPeerSite && ctrl.withOnline(nr.node).online) {
						peerSet.add(peerAddr);
					}
				}
			}
			const cladefsPeers = [...peerSet].sort();
			const cladefsScopedPeers = cladefsPeers.map((address) =>
				create(CladefsPeerEndpointSchema, { address, site: reqPeerSite }),
			);
			const decommissionIncarnations =
				req.cladefsPeerAddr || req.cladefsIncarnation > 0n
					? ctrl.store.cladefs.listPendingDecommissions(nowMs - 24 * 3600_000)
					: [];
			const workerConfig = applyOrgCladefsTenant(
				ctrl.store.workerConfigs.effective(caller.hostname, caller.nodeId),
				ctrl.cladefsTenantId,
				caller.hostname,
			);
			// Skip asking a worker to TakeCell+delete retired bucket cells while its
			// cladefs daemon is holding on memory or unreachable: those attempts
			// always fail with ResourceExhausted and add noisy backoff warnings.
			const retireBlockedByAdmission = (req.admission?.signals ?? []).some(
				(s) =>
					s.holding &&
					(s.name === "cladefs-memory" || s.name === "cladefsd" || s.name === "memory-pressure"),
			);
			const retirable =
				holdsBases && !retireBlockedByAdmission
					? [
							...ctrl.store.cladefs.basesToRetire(
								caller.nodeId,
								nowMs,
								SHARED_BASE_RETIRE_GRACE_MS,
							),
							...ctrl.store.snapshots.deletedCellsToRetire(ctrl.cladefsTenantId),
							...ctrl.store.captures.deletedCellsToRetire(ctrl.cladefsTenantId),
							...ctrl.store.falsim.deletedCellsToRetire(ctrl.cladefsTenantId),
							...ctrl.store.cladefs.orphanRetiresToDrain(ctrl.cladefsTenantId, 50),
						]
					: [];
			// A workspace's disk is kept by copying onto a new fork of the version it
			// is of (CladefsCell.forked_from): that cell stays while it is there.
			const forkedFrom =
				retirable.length > 0 ? ctrl.store.nodeState.workspaceOrigins() : new Set<string>();
			const retireBases = retirable.filter((c) => !forkedFrom.has(cellKey(c)));
			if (retireBases.length > 0) {
				const currentToken = ctrl.store.cladefs.currentFencingToken();
				for (const c of retireBases) {
					if (currentToken > c.fencingToken) {
						c.fencingToken = currentToken;
					}
				}
			}
			const adoptBases: SharedBase[] = [];
			const reqArch = req.resources?.arch ?? "";
			// Gate on onClusterStore (same bucket) rather than holdsBases so a worker
			// that is a build behind during a rollout still adopts a peer's base and
			// cancels its duplicate freshen instead of stalling its own upgrade.
			if (onClusterStore && reqArch) {
				const seenAdopt = new Set<string>();
				for (const b of ctrl.store.nodeState.buildingBases(caller.nodeId)) {
					if (b.state !== BaseState.BUILDING || !b.project) continue;
					const rt = b.runtime || "vm";
					if (rt !== "vm" && rt !== "cladefs") continue;
					const key = `${b.project}/${rt}`;
					if (seenAdopt.has(key)) continue;
					seenAdopt.add(key);
					const latest = ctrl.store.cladefs.latestSharedBaseWithMeta(
						b.project,
						reqArch,
						ctrl.cladefsTenantId,
						rt,
					);
					if (latest?.base.cell && latest.base.cell.cell > 0n) {
						const sb = latest.base;
						if (sb.capturedAt === 0n && latest.seenAt > 0) {
							sb.capturedAt = BigInt(latest.seenAt);
						}
						adoptBases.push(sb);
					}
				}
			}
			const cfCred = ctrl.store.cloudflareCredentials.resolve();
			const cloudflareAuth = cfCred
				? create(CloudflareAuthStatusSchema, {
						configured: true,
						credential: cfCred.cred.name,
						accountId: cfCred.cred.accountId,
						accountName: cfCred.cred.accountName,
					})
				: create(CloudflareAuthStatusSchema, { configured: false });
			return create(HeartbeatResponseSchema, {
				projects,
				release,
				build,
				cladefsPeers,
				cladefsScopedPeers,
				decommissionIncarnations,
				workerConfig,
				retireBases,
				cladefsSecretsDigest: cluster?.secretsDigest ?? "",
				cloudflareAuth,
				adoptBases,
				sessionPriorities: Object.fromEntries(ctrl.store.sessions.priorities()),
				keptRooms: ctrl.keptRooms(caller.nodeId),
			});
		},

		listNodes() {
			const rows = ctrl.store.fleet.list();
			return create(ListNodesResponseSchema, {
				clusterId: ctrl.clusterId,
				nodes: rows.map((r) => ctrl.withOnline(r.node)),
				controllerVersion: ctrl.builds.versionString(),
			});
		},

		async getBuild(req) {
			const nowMs = ctrl.now();
			if (ctrl.builds.needsImmediateRefresh(nowMs)) {
				try {
					await ctrl.builds.ensureLoaded(nowMs);
				} catch (err) {
					ctrl.store.daemonLogs.log(
						DaemonLogLevel.WARN,
						"load controller build release metadata",
						{ err: err instanceof Error ? err.message : String(err) },
						nowMs,
					);
				}
			}
			const b = ctrl.builds.buildFor(req.os, req.arch);
			if (b) return b;
			const cur = ctrl.builds.currentBuildNumber();
			if (cur > 0 && isSupportedPlatform(req.os, req.arch)) {
				throw hotbedError(
					ErrorCode.NotFound,
					`the controller runs build ${cur}, which it has not fetched yet`,
				).withSuggestion("try again in a few minutes");
			}
			if (cur > 0) {
				throw hotbedError(ErrorCode.NotFound, `no build is made for ${req.os}/${req.arch}`);
			}
			throw hotbedError(
				ErrorCode.NotFound,
				`the controller runs ${ctrl.builds.versionString()}, a build it doesn't keep: nothing to upgrade to`,
			).withSuggestion("configure UPDATES_REPO on the Cloudflare Worker to follow GitHub releases");
		},

		listRepos(req) {
			let repos = ctrl.store.projects.listRepos();
			if (req.project) {
				const p = ctrl.store.projects.get(req.project);
				repos = repos.filter((r) => p.repos.includes(canonicalRemote(r.url)));
			}
			return create(ListReposResponseSchema, { repos });
		},

		putRepo(req, ctx) {
			const caller = getCaller(ctx.values);
			const repoIn = req.repo;
			if (!repoIn || !REPO_ID_RE.test(repoIn.id)) {
				throw hotbedError(
					ErrorCode.InvalidArgs,
					`repo name "${repoIn?.id ?? ""}" must be lowercase letters, digits and dashes`,
				);
			}
			validateRepoURL(repoIn.url, ctrl.allowLocalRepos);
			if (req.project) ctrl.store.projects.get(req.project);
			const repo = clone(RepoSchema, repoIn);
			repo.createdAt = BigInt(ctrl.now());
			repo.reminder = undefined;
			ctrl.store.projects.putRepo(repo);

			let proj;
			if (req.project) {
				const remote = canonicalRemote(repo.url);
				proj = ctrl.store.projects.add(
					req.project,
					remote ? [remote] : [],
					ctrl.madeBy(caller, `for registered repo ${repo.id}`),
				);
			} else {
				proj = ensureRepoProject(ctrl, caller, repo.id, repo.url);
			}
			repo.reminder = setupStepsReminder(proj);
			return repo;
		},

		deleteRepo(req) {
			if (!ctrl.store.projects.deleteRepo(req.id)) {
				throw hotbedError(ErrorCode.NotFound, `no repo ${req.id}`);
			}
			return create(DeleteRepoResponseSchema);
		},

		rebuildProject(req) {
			return ctrl.store.projects.editSetup(req.name, ctrl.now(), (p) => {
				p.scratchEpoch += 1n;
			});
		},

		setProjectHosts(req) {
			const hosts = [...new Set(req.hosts)].sort();
			return ctrl.store.projects.editSetup(req.name, ctrl.now(), (p) => {
				p.hosts = hosts;
			});
		},

		async putStep(req, ctx) {
			const caller = getCaller(ctx.values);
			const st = req.step;
			if (!st || !STEP_NAME_RE.test(st.name) || st.name.length > 40) {
				throw hotbedError(
					ErrorCode.InvalidArgs,
					`step name "${st?.name ?? ""}" must be lowercase words joined by dashes`,
				);
			}
			if (!st.script.trim()) {
				throw hotbedError(ErrorCode.InvalidArgs, `step ${st.name} has no script`);
			}
			const hash = await stepHash(st.script);
			const step = create(StepSchema, {
				name: st.name,
				script: st.script,
				everyPull: st.everyPull,
				hash,
				updatedAt: BigInt(ctrl.now()),
				updatedBy: caller.hostname,
			});
			let before = 0n;
			const proj = ctrl.store.projects.editSetup(req.project, ctrl.now(), (p) => {
				if (req.ifRevision > 0n && p.setupRevision !== req.ifRevision) {
					throw hotbedError(
						ErrorCode.Conflict,
						`project ${p.name} setup is at revision ${p.setupRevision}, not ${req.ifRevision}`,
					).withSuggestion(`hotbed step ls -p ${p.name}`);
				}
				before = p.setupRevision;
				const at = p.steps.findIndex((o) => o.name === step.name);
				if (req.before === step.name) {
					throw hotbedError(ErrorCode.InvalidArgs, `step ${step.name} cannot go before itself`);
				}
				if (req.before) {
					if (at >= 0) p.steps.splice(at, 1);
					const beforeIdx = p.steps.findIndex((o) => o.name === req.before);
					if (beforeIdx < 0) {
						throw hotbedError(
							ErrorCode.NotFound,
							`project ${p.name} has no step ${req.before} to put ${step.name} before`,
						);
					}
					p.steps.splice(beforeIdx, 0, step);
				} else if (at >= 0) {
					p.steps[at] = step;
				} else {
					p.steps.push(step);
				}
			});
			if (req.triedIn) {
				// The step is saved either way; a workspace left behind runs it
				// again when next handed out.
				try {
					await workspaces.adoptSetup(req.triedIn, before, proj);
				} catch (err) {
					console.error(
						`step ${step.name}: workspace ${req.triedIn} tried it, but could not move to setup revision ${proj.setupRevision}: ${err instanceof Error ? err.message : String(err)}`,
					);
				}
			}
			return proj;
		},

		deleteStep(req) {
			return ctrl.store.projects.editSetup(req.project, ctrl.now(), (p) => {
				if (req.ifRevision > 0n && p.setupRevision !== req.ifRevision) {
					throw hotbedError(
						ErrorCode.Conflict,
						`project ${p.name} setup is at revision ${p.setupRevision}, not ${req.ifRevision}`,
					).withSuggestion(`hotbed step ls -p ${p.name}`);
				}
				const at = p.steps.findIndex((o) => o.name === req.name);
				if (at < 0) {
					const known = findKnownStep(knownStepsForProject(ctrl.readonlyViews(), p.name), req.name);
					if (known) {
						if (known.name.startsWith(".hotbed/")) {
							const short = known.name.slice(".hotbed/".length);
							throw hotbedError(
								ErrorCode.InvalidArgs,
								`step ${known.name} lives in the cluster config repo at projects/${p.name}/steps/${short}.sh, not on the controller`,
							).withSuggestion("remove that file from the cluster config repo and push");
						}
						const slash = known.name.indexOf("/");
						if (slash > 0) {
							const repo = known.name.slice(0, slash);
							const short = known.name.slice(slash + 1);
							throw hotbedError(
								ErrorCode.InvalidArgs,
								`step ${known.name} lives in ${repo}'s .hotbed/steps/${short}.sh, not on the controller`,
							).withSuggestion(`remove .hotbed/steps/${short}.sh in ${repo} and commit`);
						}
					}
					throw hotbedError(
						ErrorCode.NotFound,
						`project ${p.name} has no step ${req.name}`,
					).withSuggestion(`hotbed step ls -p ${p.name}`);
				}
				p.steps.splice(at, 1);
			});
		},

		listSteps(req) {
			const proj = ctrl.store.projects.get(req.project);
			const nvs = ctrl.readonlyViews();
			const nodes: Array<{ node: string; base?: Base }> = [];
			for (const nv of nvs) {
				if (proj.hosts.length > 0 && !proj.hosts.includes(nv.node.hostname)) continue;
				let newest: Base | undefined;
				for (const b of nv.bases) {
					if (
						b.project === proj.name &&
						b.state !== BaseState.BUILDING &&
						(!newest || b.generation > newest.generation)
					) {
						newest = b;
					}
				}
				nodes.push({ node: nv.node.hostname, base: newest });
			}
			// The project's own steps, then the config-repo and repo steps workers
			// read from the remotes, with a local checkout's steps replacing its
			// repo's when hotbed step ls was run inside one.
			const knownSteps = knownStepsForProject(nvs, proj.name);
			const allSteps = mergeSteps(proj.steps, knownSteps, req.checkoutRepo, req.steps);
			const steps = allSteps.map((step) =>
				create(StepStatusSchema, {
					step,
					nodes: nodes.map((n) => {
						const on = create(StepOnNodeSchema, {
							node: n.node,
							baseId: n.base?.id ?? "",
							state: StepState.PENDING,
						});
						for (const a of n.base?.steps ?? []) {
							if (a.name !== step.name || a.hash !== step.hash) continue;
							if (a.ok) {
								on.state = StepState.APPLIED;
								on.seconds = a.seconds;
							} else if (a.ran) {
								on.state = StepState.FAILED;
							}
						}
						return on;
					}),
				}),
			);
			return create(ListStepsResponseSchema, { steps });
		},

		addProject(req, ctx) {
			checkProjectName(req.name);
			const remotes = canonicalRemotes(req.repos);
			if (!req.shared) {
				for (const r of remotes) {
					const others = ctrl.store.projects
						.holding(r)
						.filter((p) => p.name !== req.name)
						.map((p) => p.name);
					if (others.length > 0) {
						throw hotbedError(
							ErrorCode.Conflict,
							`${r} is in project ${others.join(", ")} already: in a second project, every session starting in its checkouts would have to name its project (-p)`,
						).withSuggestion(
							`pass --shared to add it anyway, or take it out of the other first: hotbed project rm-repo ${others[0]} --repo ${r}`,
						);
					}
				}
			}
			const { by } = ctrl.userStamp(getCaller(ctx.values), req.sessionId, "");
			const p = ctrl.store.projects.add(req.name, remotes, by);
			p.reminder = setupStepsReminder(p);
			return p;
		},

		removeProjectRepos(req, ctx) {
			if (req.repos.length === 0) {
				throw hotbedError(
					ErrorCode.InvalidArgs,
					`name the repos to take out of project ${req.name}`,
				).withSuggestion("hotbed project rm-repo NAME --repo REMOTE");
			}
			const remotes = canonicalRemotes(req.repos);
			const { by } = ctrl.userStamp(getCaller(ctx.values), req.sessionId, "");
			return ctrl.store.projects.removeRepos(req.name, remotes, by);
		},

		renameProject(req, ctx) {
			const { by } = ctrl.userStamp(getCaller(ctx.values), req.sessionId, "");
			const p = ctrl.store.renameProject({
				name: req.name,
				newName: req.newName,
				repoId: req.repo,
				newRepoId: req.newRepo,
				newRepoUrl: req.repoUrl,
				noAlias: req.noAlias,
				mergeEmpty: req.mergeEmpty,
				by,
				allowLocalRepos: ctrl.allowLocalRepos,
			});
			const ps = projectsWithCounts(ctrl);
			const enriched = ps.find((x) => x.name === p.name) ?? p;
			enriched.history = ctrl.store.projects.history(enriched.name);
			return enriched;
		},

		listProjects() {
			return create(ListProjectsResponseSchema, { projects: projectsWithCounts(ctrl) });
		},

		getProject(req) {
			const canonical = ctrl.store.projects.get(req.name).name;
			const ps = projectsWithCounts(ctrl);
			const match = ps.find((p) => p.name === canonical);
			if (!match) {
				throw hotbedError(ErrorCode.NotFound, `no project ${req.name}`).withSuggestion(
					"hotbed project ls",
				);
			}
			match.history = ctrl.store.projects.history(req.name);
			return match;
		},

		listBases(req) {
			if (
				req.state !== BaseState.UNSPECIFIED &&
				req.state !== BaseState.BUILDING &&
				req.state !== BaseState.WARM &&
				req.state !== BaseState.STALE &&
				req.state !== BaseState.FAILED
			) {
				throw hotbedError(
					ErrorCode.InvalidArgs,
					`unknown base state ${String(req.state)}`,
				).withSuggestion("use one of: building, warm, stale, failed");
			}
			const target = req.project.trim();
			let matchProjects: Set<string> | null = null;
			if (target) {
				matchProjects = new Set<string>();
				try {
					const p = ctrl.store.projects.get(target);
					matchProjects.add(p.name);
				} catch (err) {
					if (codeOf(err) !== ErrorCode.NotFound) throw err;
					try {
						const r = repoById(ctrl, target);
						for (const hp of ctrl.store.projects.holding(canonicalRemote(r.url))) {
							matchProjects.add(hp.name);
						}
					} catch (rerr) {
						if (codeOf(rerr) !== ErrorCode.NotFound) throw rerr;
					}
				}
			}
			const nvs = ctrl.readonlyViews();
			if (target && matchProjects && matchProjects.size === 0) {
				if (nvs.some((nv) => nv.bases.some((b) => b.project === target))) {
					matchProjects.add(target);
				} else {
					throw hotbedError(ErrorCode.NotFound, `no project ${target}`).withSuggestion(
						"hotbed project ls",
					);
				}
			}
			let nodeId = "";
			if (req.node) {
				const found = nvs.find((nv) => nv.node.hostname === req.node || nv.node.id === req.node);
				if (!found) {
					throw hotbedError(ErrorCode.NotFound, `no node is called ${req.node}`).withSuggestion(
						"hotbed nodes lists the nodes",
					);
				}
				nodeId = found.node.id;
			}
			const bases = [];
			for (const nv of nvs) {
				if (nodeId && nv.node.id !== nodeId) continue;
				const hbBases = nv.online && nv.hb ? new Map(nv.hb.bases.map((u) => [u.id, u])) : null;
				for (const rawBase of nv.bases) {
					if (matchProjects && !matchProjects.has(rawBase.project)) continue;
					if (req.state !== BaseState.UNSPECIFIED && rawBase.state !== req.state) continue;
					const b = clone(BaseSchema, rawBase);
					const hbUsage = hbBases?.get(b.id);
					if (hbUsage) {
						b.sizeBytes = hbUsage.sizeBytes;
						if (b.state === BaseState.BUILDING) b.progress = hbUsage.progress;
					}
					let failedStep = "";
					if (b.state === BaseState.FAILED) {
						const st = b.steps.find((s) => s.ran && !s.ok);
						if (st) failedStep = st.name;
					}
					bases.push(create(NodeBaseSchema, { node: nv.node.hostname, base: b, failedStep }));
				}
			}
			bases.sort((a, b) => {
				const ap = a.base?.project ?? "";
				const bp = b.base?.project ?? "";
				if (ap !== bp) return ap < bp ? -1 : 1;
				if (a.node !== b.node) return a.node < b.node ? -1 : 1;
				const ag = a.base?.generation ?? 0;
				const bg = b.base?.generation ?? 0;
				if (bg !== ag) return bg - ag;
				const ai = a.base?.id ?? "";
				const bi = b.base?.id ?? "";
				return ai < bi ? -1 : ai > bi ? 1 : 0;
			});
			return create(ListBasesResponseSchema, { bases });
		},

		listFreshens(req) {
			const nowMs = ctrl.now();
			const sinceMs = parseSinceMs(req.since, nowMs, DEFAULT_FRESHEN_WINDOW_MS);
			const validStates = new Set<FreshenState>([
				FreshenState.UNSPECIFIED,
				FreshenState.QUEUED,
				FreshenState.RUNNING,
				FreshenState.PARKED,
				FreshenState.PAUSED,
				FreshenState.FINALIZING,
				FreshenState.SUCCEEDED,
				FreshenState.FAILED,
				FreshenState.CANCELLED,
				FreshenState.DROPPED,
			]);
			if (!validStates.has(req.state)) {
				throw hotbedError(
					ErrorCode.InvalidArgs,
					`unknown freshen state ${String(req.state)}`,
				).withSuggestion(
					"use one of: queued, running, parked, paused, finalizing, succeeded, failed, cancelled, dropped",
				);
			}
			const rt = req.runtime.trim().toLowerCase();
			if (rt && rt !== "vm" && rt !== "cladefs") {
				throw hotbedError(ErrorCode.InvalidArgs, `unknown runtime "${req.runtime}"`).withSuggestion(
					"use one of: vm, cladefs",
				);
			}

			const nvs = ctrl.readonlyViews();
			const target = req.project.trim();
			let matchProjects: Set<string> | null = null;
			if (target) {
				matchProjects = new Set<string>();
				try {
					const p = ctrl.store.projects.get(target);
					matchProjects.add(p.name);
				} catch (err) {
					if (codeOf(err) !== ErrorCode.NotFound) throw err;
					try {
						const r = repoById(ctrl, target);
						for (const hp of ctrl.store.projects.holding(canonicalRemote(r.url))) {
							matchProjects.add(hp.name);
						}
					} catch (rerr) {
						if (codeOf(rerr) !== ErrorCode.NotFound) throw rerr;
					}
				}
			}

			const hostLookup = (id: string): string => {
				try {
					return ctrl.store.fleet.get(id).node.hostname;
				} catch {
					return "";
				}
			};
			const all = withLiveState(ctrl.store.freshens.listReadonly(sinceMs), nvs, nowMs, hostLookup);

			let nodeId = "";
			if (req.node) {
				const found = nvs.find((nv) => nv.node.hostname === req.node || nv.node.id === req.node);
				if (found) {
					nodeId = found.node.id;
				} else {
					const historical = all.find((f) => f.node === req.node || f.nodeId === req.node);
					if (!historical) {
						throw hotbedError(ErrorCode.NotFound, `no node is called ${req.node}`).withSuggestion(
							"hotbed nodes lists the nodes",
						);
					}
					nodeId = historical.nodeId;
				}
			}

			if (target && matchProjects && matchProjects.size === 0) {
				if (all.some((f) => f.project === target)) {
					matchProjects.add(target);
				} else {
					throw hotbedError(ErrorCode.NotFound, `no project ${target}`).withSuggestion(
						"hotbed project ls",
					);
				}
			}

			const matched = all.filter((f) => {
				if (sinceMs > 0 && !isFreshenActive(f.state)) {
					const ts = Number(f.endedAt ?? f.createdAt);
					if (ts > 0 && ts < sinceMs) return false;
				}
				if (matchProjects && !matchProjects.has(f.project)) return false;
				if (nodeId && f.nodeId !== nodeId) return false;
				if (req.state !== FreshenState.UNSPECIFIED && f.state !== req.state) return false;
				if (req.active && !isFreshenActive(f.state)) return false;
				if (rt && f.runtime !== rt) return false;
				if (req.cold && !f.cold) return false;
				return true;
			});

			// Active freshens first (longest running/waiting first), then ended newest-first.
			matched.sort((a, b) => {
				const aAct = isFreshenActive(a.state) ? 1 : 0;
				const bAct = isFreshenActive(b.state) ? 1 : 0;
				if (bAct !== aAct) return bAct - aAct;
				if (aAct && bAct) {
					if (b.totalSeconds !== a.totalSeconds) return b.totalSeconds - a.totalSeconds;
				}
				if (b.createdAt !== a.createdAt) return b.createdAt > a.createdAt ? 1 : -1;
				return a.id < b.id ? -1 : a.id > b.id ? 1 : 0;
			});

			const summary = buildFreshenSummary(matched, sinceMs);
			const lim = req.limit === undefined ? DEFAULT_FRESHEN_LIMIT : req.limit;
			let items = matched;
			let more = 0;
			if (lim > 0 && matched.length > lim) {
				items = matched.slice(0, lim);
				more = matched.length - lim;
			}
			return create(ListFreshensResponseSchema, {
				summary,
				freshens: items,
				more,
				now: BigInt(nowMs),
			});
		},

		async getFreshen(req) {
			const id = req.id.trim();
			if (!id) {
				throw hotbedError(ErrorCode.InvalidArgs, "freshen command ID or base ID is required");
			}
			const nowMs = ctrl.now();
			const nvs = ctrl.readonlyViews();
			const hostLookup = (nid: string): string => {
				try {
					return ctrl.store.fleet.get(nid).node.hostname;
				} catch {
					return "";
				}
			};
			let nodeId = "";
			const byId = ctrl.store.freshens.get(id);
			let rawHits = byId ? [byId] : ctrl.store.freshens.ofBase(id);
			if (req.node) {
				const found = nvs.find((nv) => nv.node.hostname === req.node || nv.node.id === req.node);
				if (found) {
					nodeId = found.node.id;
				} else {
					const enriched = withLiveState(rawHits, nvs, nowMs, hostLookup);
					const historical = enriched.find((f) => f.node === req.node || f.nodeId === req.node);
					if (!historical) {
						throw hotbedError(ErrorCode.NotFound, `no node is called ${req.node}`).withSuggestion(
							"hotbed nodes lists the nodes",
						);
					}
					nodeId = historical.nodeId;
				}
			}
			const onNode = (f: BaseFreshen) => !nodeId || f.nodeId === nodeId;
			const hits = rawHits.filter(onNode);
			if (hits.length === 0) {
				throw hotbedError(ErrorCode.NotFound, `no base freshen ${id}`).withSuggestion(
					"hotbed freshen ls lists recent and active base freshens",
				);
			}
			const enrichedHits = withLiveState(hits, nvs, nowMs, hostLookup);
			if (enrichedHits.length > 1) {
				const nodes = [...new Set(enrichedHits.map((h) => h.node || h.nodeId))].sort();
				if (nodes.length > 1) {
					throw hotbedError(
						ErrorCode.Conflict,
						`base ${id} has freshens on multiple nodes (${nodes.join(", ")})`,
					).withSuggestion(`pass --node HOST, or use the freshen command ID (e.g. ${hits[0].id})`);
				}
			}
			const freshen = enrichedHits[0];
			const nv = nvs.find((v) => v.node.id === freshen.nodeId);
			const nodeAdmission =
				nv && nv.online && isFreshenActive(freshen.state) ? nv.node.admission : undefined;

			const hostById = new Map(nvs.map((v) => [v.node.id, v.node.hostname]));
			const host = freshen.node || hostById.get(freshen.nodeId) || "";
			const genPhrase =
				freshen.generation > 0 ? `base ${freshen.project} g${freshen.generation} ` : "";
			const candidates = await ctrl.workers.recentEvents(freshen.nodeId, host, { limit: 400 });
			const related: ClusterEvent[] = [];
			for (const ev of candidates) {
				const matches =
					(ev.ref?.id && (ev.ref.id === freshen.id || ev.ref.id === freshen.baseId)) ||
					(freshen.baseId && ev.text.includes(freshen.baseId)) ||
					(genPhrase && ev.text.includes(genPhrase));
				if (!matches) continue;
				ev.hostname = host;
				related.push(ev);
				if (related.length >= 40) break;
			}

			return create(GetFreshenResponseSchema, {
				freshen,
				nodeAdmission,
				relatedEvents: related,
			});
		},

		async getSnapshot() {
			const nowMs = ctrl.now();
			const dayMs = nowMs - 24 * 3600_000;
			const {
				events,
				admissionEvents,
				logSummaries,
				series,
				load,
				nodeHourly,
				hourlyR2,
				r2Totals,
				oom,
			} = await workerCockpits(ctrl.readonlyViews(), nowMs);
			const nvs = ctrl.readonlyViews();
			const repos = ctrl.store.projects.listRepos();
			const allHistory = ctrl.store.commands.snapshotHistorySince(dayMs);
			const history =
				allHistory.length > HISTORY_SHOWN
					? allHistory.slice(allHistory.length - HISTORY_SHOWN)
					: allHistory.slice();
			const forks = ctrl.store.workspaces.forksSince(dayMs);
			const sessions = ctrl.store.sessions.recent(dayMs, "", "");
			const scheds = schedules.allSchedules("");
			const memCounts = ctrl.store.memories.pendingCounts();
			const projects = projectsWithCounts(ctrl, memCounts);

			const sessIds: string[] = [];
			for (const nv of nvs) {
				for (const w of nv.workspaces) if (w.sessionId) sessIds.push(w.sessionId);
				if (nv.online) {
					for (const c of nv.commands) {
						if (c.sessionId && (c.kind !== "freshen" || isCommandLive(c.state))) {
							sessIds.push(c.sessionId);
						}
					}
				}
			}
			const sessProj = ctrl.store.sessions.projectsFor(sessIds);

			const nodes = [];
			const bases: Base[] = [];
			const workspaces = [];
			const commands: Command[] = [];
			for (const nv of nvs) {
				const node = nv.node;
				if (!nv.online) {
					node.usage = create(NodeUsageSchema);
					node.admission = undefined;
				}
				const logSum = logSummaries.get(node.id);
				if (logSum?.hasStreamedLogs) {
					node.daemonLogs = logSum.source;
				}
				nodes.push(node);
				const baseUsage =
					nv.online && nv.hb && nv.hb.bases.length > 0
						? new Map(nv.hb.bases.map((u) => [u.id, u]))
						: undefined;
				const wsUsage =
					nv.online && nv.hb && nv.hb.workspaces.length > 0
						? new Map(nv.hb.workspaces.map((u) => [u.id, u]))
						: undefined;
				const cmdUsage =
					nv.online && nv.hb && nv.hb.commands.length > 0
						? new Map(nv.hb.commands.map((u) => [u.id, u]))
						: undefined;
				for (const b of nv.bases) {
					bases.push(hydrateBaseView(b, nv, baseUsage));
				}
				for (const w of nv.workspaces) {
					workspaces.push(hydrateWorkspaceView(w, nv, sessProj.get(w.sessionId), wsUsage));
				}
				if (nv.online) {
					for (const c of nv.commands) {
						if (c.kind !== "freshen" || isCommandLive(c.state)) {
							commands.push(hydrateCommandView(c, nv, sessProj.get(c.sessionId), cmdUsage));
						}
					}
				}
			}
			commands.sort((a, b) => (a.queuedAt < b.queuedAt ? -1 : a.queuedAt > b.queuedAt ? 1 : 0));

			const placements = ctrl.store.fleet.placementsSince(dayMs, PLACEMENTS_SHOWN);

			const openQuestions = projects.reduce((sum, p) => sum + p.openQuestions, 0);
			const openBoardTasks = projects.reduce((sum, p) => sum + p.openBoardTasks, 0);
			const blockedBoardTasks = projects.reduce((sum, p) => sum + p.blockedBoardTasks, 0);

			const link = ctrl.store.d7.link();
			return create(SnapshotSchema, {
				d7LinkId: link.status === "active" ? link.id : "",
				clusterId: ctrl.clusterId,
				controller: ctrl.controllerName,
				now: BigInt(nowMs),
				sampleSeconds: SAMPLE_SECONDS,
				nodes,
				repos: repos.map((r) => summarizeRepo(r, bases)),
				bases,
				workspaces,
				commands,
				events,
				history,
				series,
				load,
				hourly: buildHourly(allHistory, forks, nowMs, hourlyR2),
				nodeHourly,
				totals24h: buildTotals(allHistory, forks, oom, r2Totals),
				sessions,
				schedules: scheds,
				openQuestions,
				projects,
				controllerLogs: ctrl.store.daemonLogs.summary(ctrl.controllerName, nowMs),
				placements,
				admissionEvents,
				pendingMemories: memCounts.total,
				globalPendingMemories: memCounts.global,
				openBoardTasks,
				blockedBoardTasks,
			});
		},

		async saveCommandDiagnostics(req, ctx) {
			const caller = getCaller(ctx.values);
			if (!ctrl.store.fleet.has(caller.nodeId)) {
				throw hotbedError(ErrorCode.NotJoined, `${caller.hostname} has not joined this cluster`);
			}
			const d = req.diagnostics;
			if (!d) throw hotbedError(ErrorCode.InvalidArgs, "diagnostics is required");
			const commandId = d.commandId.trim();
			if (!commandId) throw hotbedError(ErrorCode.InvalidArgs, "command ID is required");
			if (!d.intervention || d.intervention.seq <= 0) {
				throw hotbedError(ErrorCode.InvalidArgs, "intervention with positive seq is required");
			}
			assertWorkerOwnsCommand(ctrl, caller, commandId);
			await ctrl.commands.saveDiagnostics(caller.nodeId, d, ctrl.now());
			return create(SaveCommandDiagnosticsResponseSchema);
		},

		async saveCommandSample(req, ctx) {
			const caller = getCaller(ctx.values);
			if (!ctrl.store.fleet.has(caller.nodeId)) {
				throw hotbedError(ErrorCode.NotJoined, `${caller.hostname} has not joined this cluster`);
			}
			const s = req.sample;
			if (!s) throw hotbedError(ErrorCode.InvalidArgs, "sample is required");
			const commandId = s.commandId.trim();
			if (!commandId) throw hotbedError(ErrorCode.InvalidArgs, "command ID is required");
			if (s.seq <= 0)
				throw hotbedError(ErrorCode.InvalidArgs, "sample with positive seq is required");
			assertWorkerOwnsCommand(ctrl, caller, commandId);
			await ctrl.commands.saveSample(caller.nodeId, s, ctrl.now());
			return create(SaveCommandSampleResponseSchema);
		},

		async pushCommandOutput(req, ctx) {
			const caller = getCaller(ctx.values);
			if (!ctrl.store.fleet.has(caller.nodeId)) {
				throw hotbedError(ErrorCode.NotJoined, `${caller.hostname} has not joined this cluster`);
			}
			const commandId = req.commandId.trim();
			if (!commandId) throw hotbedError(ErrorCode.InvalidArgs, "command ID is required");
			assertWorkerOwnsCommand(ctrl, caller, commandId);
			let totalBytes = 0;
			for (const chunk of req.chunks) {
				if (chunk.offset < 0n || chunk.nextOffset < chunk.offset) {
					throw hotbedError(
						ErrorCode.InvalidArgs,
						`invalid chunk offsets [${chunk.offset}, ${chunk.nextOffset})`,
					);
				}
				totalBytes += chunk.data.byteLength;
			}
			if (totalBytes > 2 << 20) {
				throw hotbedError(
					ErrorCode.InvalidArgs,
					`pushCommandOutput batch too large (${totalBytes} bytes, max 2 MiB)`,
				);
			}
			const { ackedOffset } = await ctrl.commands.appendOutputChunks(
				req.kept ? keptLogId(commandId) : commandId,
				req.chunks,
				req.eof,
				ctrl.now(),
			);
			if (req.eof && !req.kept && ctrl.onRunsSettledFn) {
				// Wake CI settlement immediately when a finished command's final output
				// chunks + EOF land in CommandDO so archived logs and steps are never
				// captured before EOF (board 16078).
				ctrl.waitUntil(ctrl.onRunsSettledFn());
			}
			return create(PushCommandOutputResponseSchema, { ackedOffset: BigInt(ackedOffset) });
		},

		async pushDaemonLogs(req, ctx) {
			const caller = getCaller(ctx.values);
			if (req.clusterId) {
				checkClusterId(caller.hostname, req.clusterId);
			}
			if (!ctrl.store.fleet.has(caller.nodeId)) {
				throw hotbedError(ErrorCode.NotJoined, `${caller.hostname} has not joined this cluster`);
			}
			if (req.entries.length > 1000) {
				throw hotbedError(
					ErrorCode.InvalidArgs,
					`pushDaemonLogs batch too large (${req.entries.length} entries, max 1000)`,
				);
			}
			const { ackedSeq } = await ctrl.workers.appendLogs(
				caller.nodeId,
				caller.hostname,
				req.epoch,
				req.entries,
				ctrl.now(),
			);
			return create(PushDaemonLogsResponseSchema, { ackedSeq: BigInt(ackedSeq) });
		},

		getCladefsSecrets(req, ctx) {
			const caller = getCaller(ctx.values);
			// A worker's own token alone: not a join token (a cloud node's first
			// boot takes them with TakeCloudBootSecrets), nor a person's.
			if (caller.authMethod !== "worker-token") {
				throw hotbedError(
					ErrorCode.NotAuthorized,
					"the cladefs secrets are a worker's: only a joined worker's token may read them",
				);
			}
			checkClusterId(caller.hostname, req.clusterId);
			// Not a retired node's: its worker token outlives it, the bucket's
			// keys must not.
			if (!ctrl.store.fleet.isMember(caller.nodeId)) {
				throw hotbedError(
					ErrorCode.NotJoined,
					`${caller.hostname} is not a node of this cluster (never joined, or retired)`,
				);
			}
			const env = ctrl.store.cloud.secret("cladefsd-env")?.value ?? "";
			const masterKey = ctrl.store.cloud.secret("cladefs-master-key")?.value ?? "";
			if (!env || !masterKey) {
				throw hotbedError(
					ErrorCode.NotInitialized,
					"this cluster has no cladefs secrets for its nodes' cladefs daemons",
				).withSuggestion(
					"hotbed cloud set-secret cladefsd-env --file ENV and hotbed cloud set-secret cladefs-master-key --file KEY",
				);
			}
			return create(CladefsSecretsSchema, { cladefsdEnv: env, masterKey });
		},

		async ensureOSBaseImage(req, ctx) {
			const caller = getCaller(ctx.values);
			if (caller.authMethod !== "worker-token") {
				throw hotbedError(
					ErrorCode.NotAuthorized,
					"only a joined worker's token may request an OS base image",
				);
			}
			checkClusterId(caller.hostname, req.clusterId);
			if (!ctrl.store.fleet.isMember(caller.nodeId)) {
				throw hotbedError(
					ErrorCode.NotJoined,
					`${caller.hostname} is not a node of this cluster (never joined, or retired)`,
				);
			}
			const key = req.key.trim();
			const imageRef = req.imageRef.trim();
			const arch = req.arch.trim();
			if (!key || (arch !== "amd64" && arch !== "arm64")) {
				throw hotbedError(ErrorCode.InvalidArgs, "key and arch (amd64|arm64) are required");
			}
			const tenant = ctrl.cladefsTenantId ?? req.tenant;
			if (
				ctrl.cladefsTenantId !== null &&
				req.tenant !== 0n &&
				req.tenant !== ctrl.cladefsTenantId
			) {
				throw hotbedError(
					ErrorCode.NotAuthorized,
					`requested cladefs tenant ${req.tenant} does not match this org's tenant ${ctrl.cladefsTenantId}`,
				);
			}
			const metaPrefix = `os-base-image:${tenant.toString()}:`;
			const metaKey = `${metaPrefix}${key}`;

			const parseCachedCell = (raw: string | null): CladefsCell | null => {
				if (!raw) return null;
				try {
					const parsed = JSON.parse(raw) as {
						tenant?: string;
						cell?: string;
						version?: string;
						arch?: string;
						runtime?: string;
					};
					const cTenant = BigInt(parsed.tenant ?? "0");
					const cCell = BigInt(parsed.cell ?? "0");
					const cVer = BigInt(parsed.version ?? "0");
					if (cCell > 0n && cVer > 0n && (!parsed.arch || parsed.arch === arch)) {
						return create(CladefsCellSchema, {
							tenant: cTenant,
							cell: cCell,
							version: cVer,
							arch,
							runtime: parsed.runtime || "vm",
						});
					}
				} catch {
					// Corrupt cache entry: ignore.
				}
				return null;
			};

			if (req.publishCell) {
				const pub = req.publishCell;
				if (pub.cell <= 0n || pub.version <= 0n) {
					throw hotbedError(
						ErrorCode.InvalidArgs,
						"publish_cell requires positive cell and version",
					);
				}
				if (pub.tenant !== 0n && pub.tenant !== tenant) {
					throw hotbedError(
						ErrorCode.NotAuthorized,
						`published cladefs tenant ${pub.tenant} does not match this org's tenant ${tenant}`,
					);
				}
				if (!req.forceRebuild) {
					const existing = parseCachedCell(ctrl.store.meta.get(metaKey));
					if (existing) {
						return create(EnsureOSBaseImageResponseSchema, { cell: existing });
					}
				}
				const nowMs = ctrl.now();
				const runtime = pub.runtime.trim() || "vm";
				ctrl.store.meta.set(
					metaKey,
					JSON.stringify({
						tenant: tenant.toString(),
						cell: pub.cell.toString(),
						version: pub.version.toString(),
						arch,
						runtime,
						imageRef,
						createdAt: nowMs,
					}),
				);
				// Prune superseded provisioned OS base images (baseimg-*) for the same
				// tenant & arch so CladeFS R2 GC can collect replaced OS base cells
				// once no project base or workspace references them.
				if (key.startsWith("baseimg-")) {
					const imageSlot = (img: string) => {
						const trimmed = img.trim();
						const at = trimmed.indexOf("@");
						return at > 0 ? trimmed.slice(0, at) : trimmed;
					};
					const keepSlot = imageSlot(imageRef);
					const remaining: Array<{ key: string; createdAt: number }> = [];
					for (const row of ctrl.store.meta.listPrefix(metaPrefix)) {
						if (row.key === metaKey) continue;
						const suffix = row.key.slice(metaPrefix.length);
						if (!suffix.startsWith("baseimg-")) continue;
						try {
							const parsed = JSON.parse(row.value) as {
								arch?: string;
								imageRef?: string;
								createdAt?: number;
							};
							if (parsed.arch && parsed.arch !== arch) continue;
							if (keepSlot && parsed.imageRef && imageSlot(parsed.imageRef) === keepSlot) {
								ctrl.store.meta.delete(row.key);
								continue;
							}
							remaining.push({ key: row.key, createdAt: parsed.createdAt ?? 0 });
						} catch {
							ctrl.store.meta.delete(row.key);
						}
					}
					const maxExtraPerArch = 7; // keep newest 8 total including metaKey
					if (remaining.length > maxExtraPerArch) {
						remaining.sort((a, b) => a.createdAt - b.createdAt);
						for (const old of remaining.slice(0, remaining.length - maxExtraPerArch)) {
							ctrl.store.meta.delete(old.key);
						}
					}
				}
				return create(EnsureOSBaseImageResponseSchema, {
					cell: create(CladefsCellSchema, {
						tenant,
						cell: pub.cell,
						version: pub.version,
						arch,
						runtime,
					}),
				});
			}

			if (req.lookupOnly) {
				if (!req.forceRebuild) {
					const existing = parseCachedCell(ctrl.store.meta.get(metaKey));
					if (existing) {
						return create(EnsureOSBaseImageResponseSchema, { cell: existing });
					}
				}
				return create(EnsureOSBaseImageResponseSchema, {});
			}

			if (!imageRef || req.diskBytes <= 0n) {
				throw hotbedError(
					ErrorCode.InvalidArgs,
					"key, image_ref, arch (amd64|arm64), and positive disk_bytes are required",
				);
			}
			if (!req.forceRebuild) {
				const existing = parseCachedCell(ctrl.store.meta.get(metaKey));
				if (existing) {
					return create(EnsureOSBaseImageResponseSchema, { cell: existing });
				}
			}

			let pending = osBaseInFlight.get(metaKey);
			if (!pending) {
				const run = (async (): Promise<CladefsCell> => {
					const candidates = ctrl.store.fleet
						.list()
						.map((r) => ctrl.withOnline(r.node))
						.filter((n) => {
							if (!n.online || !ctrl.tunnel.isConnected(n.id)) return false;
							if (n.cladefsStore?.mismatch) return false;
							// A reserved node does this for itself alone.
							if (n.reserved && n.hostname !== caller.hostname) return false;
							const res = n.resources;
							const os = res?.os || (res?.kernel?.startsWith("Darwin") ? "darwin" : "linux");
							if (os !== "linux") return false;
							const runtimes = res?.runtimes ?? [];
							return runtimes.length === 0 || runtimes.includes("vm");
						})
						.sort((a, b) => {
							if (a.draining !== b.draining) return a.draining ? 1 : -1;
							return a.hostname.localeCompare(b.hostname);
						});
					if (candidates.length === 0) {
						throw hotbedError(
							ErrorCode.ProviderFailed,
							`no online Linux VM worker is available to format the XFS OS base image (${arch}) for ${caller.hostname}`,
							{ retryable: true },
						).withSuggestion(
							"ensure at least one Linux worker (or cloud node) is online, then retry",
						);
					}
					let lastErr: unknown;
					for (const worker of candidates) {
						try {
							const res = await ctrl.tunnel.callUnary(
								worker.id,
								worker.hostname,
								"/hotbed.v1.WorkspaceService/ImportOSBaseImage",
								ImportOSBaseImageRequestSchema,
								create(ImportOSBaseImageRequestSchema, {
									key,
									imageRef,
									arch,
									dnsServers: req.dnsServers,
									diskBytes: req.diskBytes,
									tenant,
								}),
								ImportOSBaseImageResponseSchema,
								300_000,
							);
							const cell = res.cell;
							if (!cell || cell.cell <= 0n || cell.version <= 0n) {
								lastErr = hotbedError(
									ErrorCode.ProviderFailed,
									`${worker.hostname} returned an empty OS base image cell`,
									{ retryable: true },
								);
								continue;
							}
							ctrl.store.meta.set(
								metaKey,
								JSON.stringify({
									tenant: cell.tenant.toString(),
									cell: cell.cell.toString(),
									version: cell.version.toString(),
									arch,
									createdAt: ctrl.now(),
								}),
							);
							return cell;
						} catch (err) {
							// Try the next online Linux worker (e.g. an older worker lacking
							// ImportOSBaseImage during a rolling deploy, or a transient failure).
							lastErr = err;
						}
					}
					if (lastErr instanceof ConnectError) throw lastErr;
					throw hotbedError(
						ErrorCode.ProviderFailed,
						`failed to format XFS OS base image (${arch}) on any Linux worker: ${String(lastErr)}`,
						{ retryable: true },
					);
				})();
				pending = run.finally(() => {
					if (osBaseInFlight.get(metaKey) === pending) {
						osBaseInFlight.delete(metaKey);
					}
				});
				osBaseInFlight.set(metaKey, pending);
			}
			const cell = await pending;
			return create(EnsureOSBaseImageResponseSchema, { cell });
		},

		async listCommandSamples(req) {
			if (!req.id.trim()) throw hotbedError(ErrorCode.InvalidArgs, "command ID is required");
			const samples = await ctrl.commands.listSamples(req.id);
			if (samples.length === 0) ctrl.store.commands.lookup(req.id);
			return create(ListCommandSamplesResponseSchema, { samples });
		},

		async getCommandSample(req) {
			if (!req.id.trim()) throw hotbedError(ErrorCode.InvalidArgs, "command ID is required");
			if (req.seq <= 0) throw hotbedError(ErrorCode.InvalidArgs, "seq must be positive");
			const s = await ctrl.commands.getSample(req.id, req.seq);
			if (s) return s;
			ctrl.store.commands.lookup(req.id);
			throw hotbedError(
				ErrorCode.NotFound,
				`command ${req.id} has no sample ${req.seq}`,
			).withSuggestion(`list its samples (hotbed samples ls ${req.id})`);
		},

		async getCommandDiagnostics(req) {
			if (!req.id.trim()) throw hotbedError(ErrorCode.InvalidArgs, "command ID is required");
			if (req.seq < 0) throw hotbedError(ErrorCode.InvalidArgs, "seq must be non-negative");
			if (req.afterSeq < 0)
				throw hotbedError(ErrorCode.InvalidArgs, "after_seq must be non-negative");
			if (req.seq > 0) {
				const d = await ctrl.commands.getDiagnostic(req.id, req.seq);
				if (d) return create(GetCommandDiagnosticsResponseSchema, { diagnostics: [d] });
				await ensureCommandOrDiagnosticsExist(req.id);
				return create(GetCommandDiagnosticsResponseSchema);
			}
			const ds = await ctrl.commands.listDiagnosticsAfter(req.id, req.afterSeq);
			if (ds.length === 0) {
				await ensureCommandOrDiagnosticsExist(req.id);
				return create(GetCommandDiagnosticsResponseSchema);
			}
			const page: CommandDiagnostics[] = [];
			let totalBytes = 0;
			let hasMore = false;
			for (const d of ds) {
				const sz = toBinary(CommandDiagnosticsSchema, d).byteLength;
				if (page.length > 0 && totalBytes + sz > MAX_DIAGNOSTICS_RESPONSE_BYTES) {
					hasMore = true;
					break;
				}
				page.push(d);
				totalBytes += sz;
			}
			return create(GetCommandDiagnosticsResponseSchema, {
				diagnostics: page,
				hasMore,
				nextAfterSeq:
					hasMore && page.length > 0 ? (page[page.length - 1].intervention?.seq ?? 0) : 0,
			});
		},

		async getNode(req) {
			const r = ctrl.findNodeByNameOrId(req.node);
			const n = ctrl.withOnline(r.node);
			if (!n.online) n.admission = undefined;
			const limit = req.limit || 30;
			return create(NodeDetailSchema, {
				node: n,
				events: await filteredEvents(n.id, ADMISSION_KINDS, limit),
				placements: filteredPlacements(n.id, "", limit),
			});
		},

		async retireNode(req) {
			const r = ctrl.findNodeByNameOrId(req.node);
			const n = ctrl.withOnline(r.node);
			if (n.online) {
				throw hotbedError(
					ErrorCode.Conflict,
					`${n.hostname} is online: only a node gone for good is retired`,
				).withSuggestion("stop its worker first: hotbed worker stop (or destroy) on its machine");
			}
			await ctrl.retireNode(r);
			return n;
		},

		async drainNode(req, ctx) {
			const caller = getCaller(ctx.values);
			if (caller.role === "worker" || caller.orgRole === "viewer") {
				throw hotbedError(ErrorCode.NotAuthorized, "workers and viewers cannot drain nodes");
			}
			const r = ctrl.findNodeByNameOrId(req.node.trim());
			return drainNode(ctrl, r, {
				to: req.to,
				reason: req.reason,
				noCordon: req.noCordon,
				signal: ctx.signal,
			});
		},

		uncordonNode(req, ctx) {
			const caller = getCaller(ctx.values);
			if (caller.role === "worker" || caller.orgRole === "viewer") {
				throw hotbedError(ErrorCode.NotAuthorized, "workers and viewers cannot uncordon nodes");
			}
			const r = ctrl.findNodeByNameOrId(req.node.trim());
			ctrl.store.fleet.setDraining(r.node.id, false, "");
			ctrl.nodeChanges.wake(r.node.hostname);
			ctrl.capacityChanges.wake("*");
			const updated = ctrl.store.fleet.get(r.node.id);
			return ctrl.withOnline(updated.node);
		},

		async stopNodeWork(req, ctx) {
			const caller = getCaller(ctx.values);
			if (caller.role === "worker" || caller.orgRole === "viewer") {
				throw hotbedError(ErrorCode.NotAuthorized, "workers and viewers cannot stop node work");
			}
			const r = ctrl.findNodeByNameOrId(req.node.trim());
			const comment = req.comment.trim();
			const reason = comment || `stopped all work on ${r.node.hostname}`;
			if (req.cordon) {
				ctrl.store.fleet.setDraining(r.node.id, true, reason);
				ctrl.nodeChanges.wake(r.node.hostname);
				ctrl.capacityChanges.wake("*");
			}
			const nv = ctrl.readonlyViews().find((v) => v.node.id === r.node.id);
			let nodeCommands: readonly Command[] = nv?.commands ?? [];
			if (nv?.online) {
				const liveMap = await ctrl.liveNodeCommands([nv], new Set([r.node.id]), "");
				const queried = liveMap.get(r.node.id);
				if (queried) {
					nodeCommands = queried;
				}
			}
			const seen = new Set<string>();
			const liveIds: string[] = [];
			for (const c of nodeCommands) {
				if (!c.id || seen.has(c.id) || !isCommandLive(c.state)) continue;
				seen.add(c.id);
				liveIds.push(c.id);
			}
			const results = await Promise.all(
				liveIds.map(async (id) => {
					try {
						await workspaces.stopCommandInternal(
							create(StopCommandRequestSchema, {
								id,
								comment,
								reason,
								internal: true,
							}),
						);
						return create(StopNodeWorkResultSchema, { commandId: id });
					} catch (err) {
						return create(StopNodeWorkResultSchema, {
							commandId: id,
							error: err instanceof Error ? err.message : String(err),
						});
					}
				}),
			);
			const stoppedCount = results.filter((x) => !x.error).length;
			const failedCount = results.length - stoppedCount;
			if (stoppedCount > 0) {
				ctrl.nodeChanges.wake(r.node.hostname);
				ctrl.capacityChanges.wake("*");
			}
			const updated = ctrl.store.fleet.get(r.node.id);
			return create(StopNodeWorkResponseSchema, {
				node: r.node.hostname,
				stoppedCount,
				failedCount,
				draining: updated.node.draining,
				commands: results,
			});
		},

		listPlacements(req) {
			const nodeId = req.node ? ctrl.findNodeByNameOrId(req.node).node.id : "";
			return create(ListPlacementsResponseSchema, {
				placements: filteredPlacements(nodeId, req.session, req.limit || 50),
			});
		},

		async listEvents(req) {
			const nodeId = req.node ? ctrl.findNodeByNameOrId(req.node).node.id : "";
			return create(ListEventsResponseSchema, {
				events: await filteredEvents(nodeId, req.kinds, req.limit || 100),
			});
		},

		getWorkerConfig(req, ctx) {
			const target = req.node.trim();
			const caller = getCaller(ctx.values);
			if (caller.role === "worker" && (target === "" || target !== caller.hostname)) {
				throw hotbedError(
					ErrorCode.NotAuthorized,
					`a worker may read only its own config (${caller.hostname}), not ${target || "every scope"}`,
				);
			}
			const defaults = applyOrgCladefsTenant(
				ctrl.store.workerConfigs.get("") ?? undefined,
				ctrl.cladefsTenantId,
				"",
			);
			if (!target) {
				const nodes = ctrl.store.workerConfigs.list().filter((c) => c.node !== "");
				return create(GetWorkerConfigResponseSchema, { defaults, nodes });
			}
			const override = ctrl.store.workerConfigs.get(target);
			const effective = applyOrgCladefsTenant(
				ctrl.store.workerConfigs.effective(target),
				ctrl.cladefsTenantId,
				target,
			);
			return create(GetWorkerConfigResponseSchema, {
				defaults,
				nodes: override ? [override] : [],
				effective,
			});
		},

		setWorkerConfig(req, ctx) {
			const caller = getCaller(ctx.values);
			if (!isOrgAdminCaller(caller)) {
				throw hotbedError(
					ErrorCode.NotAuthorized,
					caller.role === "worker"
						? "workers may not modify organization configuration"
						: "only organization admins may modify organization configuration",
				);
			}
			const scope = req.node.trim();
			const patch = req.config ?? create(WorkerConfigSchema);
			assertNoTenantOverride(patch, ctrl.cladefsTenantId);
			const configRepo = patch.controller?.configRepo;
			if (configRepo) {
				// As workers check every repo's URL (gitops.ValidateRepoURL): one
				// they refuse would fail every base build on every node.
				try {
					validateRepoURL(configRepo, ctrl.allowLocalRepos);
				} catch (e) {
					throw hotbedError(
						ErrorCode.InvalidArgs,
						`controller.config_repo is not a git URL workers can fetch: ${e instanceof Error ? e.message : String(e)}`,
					).withSuggestion("such as https://github.com/OWNER/.hotbed");
				}
			}
			const saved = ctrl.store.workerConfigs.set(scope, patch, {
				replace: req.replace,
				ifRevision: req.ifRevision,
				updatedBy: caller.hostname || caller.login || "unknown",
				nowMs: ctrl.now(),
			});
			return applyOrgCladefsTenant(saved, ctrl.cladefsTenantId, scope) ?? saved;
		},

		deleteWorkerConfig(req, ctx) {
			const caller = getCaller(ctx.values);
			if (!isOrgAdminCaller(caller)) {
				throw hotbedError(
					ErrorCode.NotAuthorized,
					caller.role === "worker"
						? "workers may not modify organization configuration"
						: "only organization admins may modify organization configuration",
				);
			}
			const target = req.node.trim();
			if (req.defaults && target) {
				throw hotbedError(ErrorCode.InvalidArgs, "pass a node name or --defaults, not both");
			}
			if (!req.defaults && !target) {
				throw hotbedError(
					ErrorCode.InvalidArgs,
					"pass a node name to remove its overrides, or --defaults to remove organization defaults",
				);
			}
			const scope = req.defaults ? "" : target;
			const deleted = ctrl.store.workerConfigs.delete(scope);
			if (!deleted) {
				const label = scope || "defaults";
				throw hotbedError(ErrorCode.NotFound, `no worker config set for ${label}`);
			}
			return create(DeleteWorkerConfigResponseSchema, { node: scope, deleted: true });
		},

		async installSandboxImage(req, ctx) {
			const caller = getCaller(ctx.values);
			if (!isOrgAdminCaller(caller) || doNameForOrg(ctrl.orgId, orgEnv) !== "default") {
				throw hotbedError(
					ErrorCode.NotAuthorized,
					"only default fleet admins may install sandbox images",
				);
			}
			const { alias, sha256 } = req;
			if (
				!req.node.trim() ||
				!/^[a-z0-9][a-z0-9._-]{0,63}$/.test(alias) ||
				!/^[a-f0-9]{64}$/.test(sha256)
			) {
				throw hotbedError(
					ErrorCode.InvalidArgs,
					"specify one node, a sandbox alias and a lowercase SHA-256",
				);
			}
			const node = ctrl.withOnline(ctrl.findNodeByNameOrId(req.node).node);
			if (!node.online || !ctrl.tunnel.isConnected(node.id)) {
				throw hotbedError(ErrorCode.WorkerUnreachable, node.hostname + " is offline");
			}
			if (!node.resources?.capabilities.includes("sandbox-install-v1")) {
				throw hotbedError(
					ErrorCode.PlatformNotSupported,
					node.hostname + " needs a Linux machined worker with sandbox-install-v1",
				);
			}
			// Bind before the first await. A lost acknowledgement can mean that
			// installation succeeded, so even a failed call cannot rebind the alias.
			const pin = "sandbox-image:" + alias;
			const previous = ctrl.store.meta.get(pin);
			if (previous && previous !== sha256) {
				throw hotbedError(
					ErrorCode.Conflict,
					"sandbox image alias already pinned to another digest; use a new alias",
				);
			}
			if (!previous) ctrl.store.meta.set(pin, sha256);
			ctrl.store.meta.set(
				"sandbox-grant:" + node.id + ":sandboxes/" + sha256 + "/" + alias + ".tar",
				"1",
			);
			const res = await ctrl.tunnel.callUnary(
				node.id,
				node.hostname,
				"/internal/install-sandbox-image",
				InstallSandboxImageRequestSchema,
				create(InstallSandboxImageRequestSchema, { node: node.id, alias, sha256 }),
				InstallSandboxImageResponseSchema,
				125_000,
				ctx.signal,
			);
			if (res.error || res.node !== node.id || res.alias !== alias || res.sha256 !== sha256) {
				throw hotbedError(
					ErrorCode.Internal,
					node.hostname + ": " + (res.error || "invalid image acknowledgement"),
				);
			}
			return create(InstallSandboxImageResponseSchema, { node: node.hostname, alias, sha256 });
		},

		async upgradeSystem(req, ctx) {
			const caller = getCaller(ctx.values);
			if (!isOrgAdminCaller(caller)) {
				throw hotbedError(
					ErrorCode.NotAuthorized,
					caller.role === "worker"
						? "workers may not trigger system upgrades"
						: "only organization admins may trigger system upgrades",
				);
			}
			if (req.stopOnly && req.wipeData) {
				throw hotbedError(ErrorCode.InvalidArgs, "--stop-only cannot be combined with --wipe-data");
			}
			const target = req.node.trim();
			const targets: Node[] = [];
			if (target) {
				const r = ctrl.findNodeByNameOrId(target);
				const n = ctrl.withOnline(r.node);
				if (!n.online) {
					throw hotbedError(
						ErrorCode.WorkerUnreachable,
						`${n.hostname} is offline; cannot run system upgrade`,
						{ retryable: true },
					);
				}
				targets.push(n);
			} else {
				const onlineNodes = ctrl.store.fleet
					.list()
					.map((r) => ctrl.withOnline(r.node))
					.filter((n) => n.online);
				onlineNodes.sort((a, b) => a.hostname.localeCompare(b.hostname));
				targets.push(...onlineNodes);
				if (targets.length === 0) {
					throw hotbedError(ErrorCode.WorkerUnreachable, "no online workers to upgrade", {
						retryable: true,
					});
				}
			}

			const buildWorkerReq = (
				node: (typeof targets)[number],
				opts: { force: boolean; dryRun: boolean; wipeLocalData: boolean; stopOnly: boolean },
			) => {
				const arch = node.resources?.arch || "";
				if (isDarwinNode(node)) {
					return {
						arch,
						skipped: create(NodeSystemUpgradeSchema, {
							node: node.hostname,
							arch,
							status: "skipped",
							error: "darwin worker machined is managed by hotbed daemon",
						}),
					};
				}
				const effective = ctrl.store.workerConfigs.effective(node.hostname, node.id);
				const sys = effective?.system;
				const vm = effective?.vm;
				const cladefsd = arch ? sys?.cladefsd[arch] : undefined;
				const firecracker = arch ? sys?.firecracker[arch] : undefined;
				const kernel = arch ? vm?.kernels[arch] : undefined;
				const falsim = arch ? sys?.falsim[arch] : undefined;
				const falsimKernel = arch ? sys?.falsimKernel[arch] : undefined;
				const falsimInitrd = arch ? sys?.falsimInitrd[arch] : undefined;
				const falsimBpfToolchain = arch ? sys?.falsimBpfToolchain[arch] : undefined;

				if (
					!cladefsd &&
					!firecracker &&
					!kernel &&
					!falsim &&
					!falsimKernel &&
					!falsimInitrd &&
					!falsimBpfToolchain &&
					!opts.force &&
					!opts.wipeLocalData
				) {
					return {
						arch,
						skipped: create(NodeSystemUpgradeSchema, {
							node: node.hostname,
							arch,
							status: "skipped",
							error: `no system/cladefs/falsim artifacts configured for ${arch || "unknown arch"}`,
						}),
					};
				}
				return {
					arch,
					workerReq: create(WorkerUpgradeSystemRequestSchema, {
						cladefsd,
						firecracker,
						kernel,
						falsim,
						falsimKernel,
						falsimInitrd,
						falsimBpfToolchain,
						cladefsdBin: sys?.cladefsdBin ?? "",
						cladefsdService: sys?.cladefsdService ?? "",
						firecrackerBin: sys?.firecrackerBin ?? vm?.firecrackerBin ?? "",
						falsimBin: sys?.falsimBin ?? "",
						force: opts.force,
						dryRun: opts.dryRun,
						wipeLocalData: opts.wipeLocalData,
						stopOnly: opts.stopOnly,
					}),
				};
			};

			const callWorkerUpgrade = async (
				node: (typeof targets)[number],
				arch: string,
				workerReq: ReturnType<typeof create<typeof WorkerUpgradeSystemRequestSchema>>,
			): Promise<NodeSystemUpgrade> => {
				const res = await ctrl.tunnel.callUnary(
					node.id,
					node.hostname,
					"/hotbed.v1.WorkspaceService/UpgradeSystem",
					WorkerUpgradeSystemRequestSchema,
					workerReq,
					NodeSystemUpgradeSchema,
					12 * 60_000,
					ctx.signal,
				);
				if (!res.node) res.node = node.hostname;
				if (!res.arch) res.arch = arch;
				if (res.status === "failed") {
					throw hotbedError(
						ErrorCode.Internal,
						`system upgrade failed on ${node.hostname}: ${res.error || "unknown error"}`,
					);
				}
				return res;
			};

			const recordUpgradeEvent = async (
				node: (typeof targets)[number],
				res: NodeSystemUpgrade,
				wiped: boolean,
			) => {
				const parts: string[] = [];
				if (res.cladefsdUpdated) {
					parts.push(`cladefsd=${res.cladefsdVersion || res.cladefsdSha256.slice(0, 12)}`);
				}
				if (res.firecrackerUpdated) {
					parts.push(`firecracker=${res.firecrackerVersion || res.firecrackerSha256.slice(0, 12)}`);
				}
				if (res.kernelUpdated) {
					parts.push(`kernel=${res.kernelVersion || res.kernelSha256.slice(0, 12)}`);
				}
				if (res.falsimUpdated) {
					parts.push(`falsim=${res.falsimVersion || res.falsimSha256.slice(0, 12)}`);
				}
				if (res.falsimKernelUpdated) {
					parts.push(
						`falsim-kernel=${res.falsimKernelVersion || res.falsimKernelSha256.slice(0, 12)}`,
					);
				}
				if (res.falsimInitrdUpdated) {
					parts.push(
						`falsim-initrd=${res.falsimInitrdVersion || res.falsimInitrdSha256.slice(0, 12)}`,
					);
				}
				if (res.falsimBpfToolchainUpdated) {
					parts.push(
						`falsim-bpf-toolchain=${res.falsimBpfToolchainVersion || res.falsimBpfToolchainSha256.slice(0, 12)}`,
					);
				}
				if (wiped) {
					parts.push("wiped cladefs data");
				}
				if (res.restartedCladefsd) {
					parts.push("restarted cladefsd");
				}
				ctrl.waitUntil(
					ctrl.workers
						.appendEvents(node.id, node.hostname, [
							{
								at: ctrl.now(),
								kind: "upgrade",
								text: `${node.hostname} system upgrade: ${parts.join(", ") || "complete"}`,
								refType: "",
								refId: "",
							},
						])
						.catch((err) => {
							ctrl.store.daemonLogs.log(
								DaemonLogLevel.WARN,
								"append upgrade feed event",
								{
									node: node.hostname,
									err: err instanceof Error ? err.message : String(err),
								},
								ctrl.now(),
							);
						}),
				);
			};

			// Cluster-wide breaking format upgrade with --wipe-data or --stop-only:
			//   Phase 0: pre-stage and SHA-verify artifacts on all online nodes (no disruption).
			//   Phase 1: stop machined, wipe local cladefs disks, and install binaries on all nodes in parallel.
			//   --stop-only stops here, preserving the R2 bucket and ControllerDO metadata for in-place conversion.
			//   Phase 2 (--wipe-data): wipe shared R2 cladefs bucket + ControllerDO cladefs metadata.
			//   Phase 3 (--wipe-data): start first node to format the empty bucket cleanly, then start remaining nodes.
			if ((req.wipeData || req.stopOnly) && !target && !req.dryRun) {
				const modeLabel = req.stopOnly ? "stop-only" : "wipe-data";
				const skippedResults: NodeSystemUpgrade[] = [];
				const active: Array<{ node: (typeof targets)[number]; arch: string }> = [];
				for (const node of targets) {
					const built = buildWorkerReq(node, {
						force: true,
						dryRun: true,
						wipeLocalData: true,
						stopOnly: false,
					});
					if (built.skipped) {
						skippedResults.push(built.skipped);
					} else {
						active.push({ node, arch: built.arch });
					}
				}
				if (active.length === 0) {
					return create(UpgradeSystemResponseSchema, { nodes: skippedResults });
				}

				// Phase 0: pre-stage artifacts on every node before stopping anything.
				await Promise.all(
					active.map(async ({ node, arch }) => {
						const built = buildWorkerReq(node, {
							force: true,
							dryRun: true,
							wipeLocalData: true,
							stopOnly: false,
						});
						if (!built.workerReq) return;
						try {
							await callWorkerUpgrade(node, arch, built.workerReq);
						} catch (err) {
							const msg = err instanceof Error ? err.message : String(err);
							throw hotbedError(
								ErrorCode.Internal,
								`${modeLabel} preflight failed on ${node.hostname} (no data wiped): ${msg}`,
							);
						}
					}),
				);

				// Phase 1: stop machined, wipe local disks, and install binaries on all nodes simultaneously.
				const phase1ByNode = new Map<string, NodeSystemUpgrade>();
				await Promise.all(
					active.map(async ({ node, arch }) => {
						const built = buildWorkerReq(node, {
							force: true,
							dryRun: false,
							wipeLocalData: true,
							stopOnly: true,
						});
						if (!built.workerReq) return;
						try {
							const res = await callWorkerUpgrade(node, arch, built.workerReq);
							phase1ByNode.set(node.id, res);
						} catch (err) {
							const msg = err instanceof Error ? err.message : String(err);
							throw hotbedError(
								ErrorCode.Internal,
								`${modeLabel} stop/wipe phase failed on ${node.hostname}: ${msg}`,
							);
						}
					}),
				);

				if (req.stopOnly) {
					const results: NodeSystemUpgrade[] = [...skippedResults];
					for (const { node } of active) {
						const res = phase1ByNode.get(node.id);
						if (!res) continue;
						results.push(res);
						if (res.status === "stopped") {
							await recordUpgradeEvent(node, res, true);
						}
					}
					return create(UpgradeSystemResponseSchema, { nodes: results });
				}

				// Phase 2: wipe shared R2 bucket and ControllerDO cladefs metadata while all nodes are stopped.
				if (gcBucket) {
					const wiped = await wipeR2Bucket(gcBucket);
					if (!wiped.complete) {
						throw hotbedError(
							ErrorCode.Internal,
							`wiped ${wiped.deleted} objects from R2 cladefs bucket, but objects remain (nodes kept stopped); re-run hotbed system upgrade --wipe-data to finish wiping and restart nodes`,
							{ retryable: true },
						);
					}
				}
				ctrl.store.wipeCladefsData();
				osBaseInFlight.clear();

				// Phase 3: start the first node alone so it formats the empty bucket cleanly,
				// then start the remaining nodes.
				const results: NodeSystemUpgrade[] = [...skippedResults];
				for (const { node, arch } of active) {
					const built = buildWorkerReq(node, {
						force: true,
						dryRun: false,
						wipeLocalData: false,
						stopOnly: false,
					});
					if (!built.workerReq) continue;
					try {
						const res = await callWorkerUpgrade(node, arch, built.workerReq);
						const p1 = phase1ByNode.get(node.id);
						if (p1) {
							res.cladefsdUpdated = res.cladefsdUpdated || p1.cladefsdUpdated;
							res.firecrackerUpdated = res.firecrackerUpdated || p1.firecrackerUpdated;
							res.kernelUpdated = res.kernelUpdated || p1.kernelUpdated;
							res.stoppedCommands += p1.stoppedCommands;
							res.closedShells += p1.closedShells;
							res.releasedWorkspaces += p1.releasedWorkspaces;
						}
						results.push(res);
						if (res.status === "upgraded") {
							await recordUpgradeEvent(node, res, true);
						}
					} catch (err) {
						const msg = err instanceof Error ? err.message : String(err);
						throw hotbedError(
							ErrorCode.Internal,
							`wipe-data restart phase failed on ${node.hostname} after ${results.length - skippedResults.length} node(s): ${msg}`,
						);
					}
				}
				return create(UpgradeSystemResponseSchema, { nodes: results });
			}

			const results: NodeSystemUpgrade[] = [];
			for (const node of targets) {
				const built = buildWorkerReq(node, {
					force: req.force || req.wipeData || req.stopOnly,
					dryRun: req.dryRun,
					wipeLocalData: req.wipeData || req.stopOnly,
					stopOnly: req.stopOnly,
				});
				if (built.skipped) {
					results.push(built.skipped);
					continue;
				}

				try {
					const res = await callWorkerUpgrade(node, built.arch, built.workerReq!);
					results.push(res);

					if (!req.dryRun && (res.status === "upgraded" || res.status === "stopped")) {
						await recordUpgradeEvent(node, res, req.wipeData || req.stopOnly);
					}
				} catch (err) {
					const msg = err instanceof Error ? err.message : String(err);
					if (targets.length === 1) {
						throw err;
					}
					throw hotbedError(
						ErrorCode.Internal,
						`rolling system upgrade stopped on ${node.hostname} after ${results.length} node(s): ${msg}`,
					);
				}
			}

			return create(UpgradeSystemResponseSchema, { nodes: results });
		},
	};
}

function assertWorkerOwnsCommand(
	ctrl: ControllerContext,
	caller: { nodeId: string; hostname: string },
	commandId: string,
): void {
	const ownerNode = ctrl.store.commands.ownerNode(commandId);
	if (!ownerNode) {
		throw hotbedError(ErrorCode.NotFound, `no command ${commandId}`, { retryable: true });
	}
	if (ownerNode !== caller.nodeId) {
		throw hotbedError(
			ErrorCode.NotAuthorized,
			`${caller.hostname} does not own command ${commandId}`,
		);
	}
}
