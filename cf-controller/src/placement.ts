import { clone, create } from "@bufbuild/protobuf";
import {
	BaseState,
	CommandState,
	CostPartSchema,
	HeartbeatRequestSchema,
	PlacementCandidateSchema,
	PlacementDecisionSchema,
	PlacementSchema,
	WorkspaceState,
	type Admission,
	type AdmissionSignal,
	type Base,
	type Command,
	type CostPart,
	type HeartbeatRequest,
	type Node,
	type Placement,
	type PlacementDecision,
	type ProjectSteps,
	type Workspace,
} from "./gen/hotbed/v1/hotbed_pb.ts";
import type { RoomKeptFor } from "./capacity-waiters.ts";
import { ErrorCode, HotbedError, hotbedError } from "./errors.ts";

const MOVE_COST = 0.3;
// Extra cost for creating a brand-new second workspace on another node when
// the session already holds an idle workspace elsewhere that cannot be
// auto-migrated here (e.g. >4 GiB cross-site cap or failed-move cooldown).
// Prevents abandoning an existing warm workspace on moderate CPU load (where
// dropping moveFrom previously dropped cost from ~1.35 down to 0.30) while
// still allowing spillover when the workspace's host is saturated, holding,
// full, or busy.
const FRAGMENT_WORKSPACE_COST = 0.65;
// Extra soft cost for moving an existing workspace between nodes far from each
// other (cladefs_peer_site, e.g. home-lan <-> vultr-ord), whose cells are copied
// over the WAN, so minor CPU noise does not bounce workspaces across it while
// genuinely overloaded/memory-full nodes still shed work cleanly.
const CROSS_SITE_MOVE_COST = 0.25;
// Maximum exclusive workspace size for implicit (non-`-w`) automatic cold
// migration. Larger workspaces (e.g. a 30 GiB Bazel/Chromium workspace) take
// minutes to copy and hit cladefs's 5m pre-copy deadline over WAN links, where
// forking a warm base on the target node takes seconds (#20731). Explicit `-w`
// and `hotbed workspace migrate` are not capped here.
export const AUTO_CROSS_SITE_MOVE_MAX_BYTES = 4n * 1024n * 1024n * 1024n;
export const AUTO_SAME_SITE_MOVE_MAX_BYTES = 8n * 1024n * 1024n * 1024n;
// Anti-ping-pong hysteresis applied for MIGRATION_COOLDOWN_MS after a workspace
// completes a migration so it does not bounce back and forth on every command.
export const MIGRATION_COOLDOWN_MS = 5 * 60_000;
// Cooldown after an automatic migration of a workspace to a specific target
// fails (e.g. pre-copy timeout or disconnect) so consecutive `hotbed run`s stay
// on the source node instead of repeatedly stalling on the same failing move (#20830).
export const FAILED_MIGRATION_COOLDOWN_MS = 10 * 60_000;
const RECENT_MIGRATION_COST = 0.45;
// Extra transfer-time cost per GiB of exclusive workspace data when moving
// automatically, so multi-GiB workspaces only move when the source is genuinely
// overloaded rather than on minor CPU fluctuations (#20830).
const MOVE_SIZE_SAME_SITE_COST_PER_GIB = 0.1;
const MOVE_SIZE_CROSS_SITE_COST_PER_GIB = 0.2;
const LARGE_MOVE_COST = 2;
const COLD_COST = 0.5;
const STALE_FRESHEN_COST = 2;
const DUPLICATE_COLD_BUILD_COST = 2.5;
const FULL_COST = 1;
const UNDERSIZED_MEMORY_COST = 3;
const MEMORY_HEADROOM_COST = 0.5;
const BROKEN_COST = 10;
const PRESSURE_COST = 1;
const HOLDING_COST = 1;
const RECONNECTING_COST = 5;
const SCARCE_ARCH_COST = 1.5;
// Mild preference for higher-core nodes when choosing where to place a run
// across heterogeneous hosts (e.g. 48-CPU vultr at 25% busy beats 8-CPU ubu2
// at 1% busy, while staying below MOVE_COST=0.30 on mid-size nodes like 16-CPU
// ubu1 and still letting ubu2 absorb overflow once the large host exceeds ~30%
// load).
const SMALL_NODE_COST = 0.35;
export const FULL_RAM_FRAC = 0.95; // mirrors internal/worker/engine.go fullAt
export const RACE_COST_MARGIN = 0.35;
// Baseline memory estimate for a VM workspace/job when the caller omitted
// --mem/--mem-low: fits solo on an 8 GiB host (e.g. ubu2) with zero penalty,
// while steering a second concurrent VM onto larger hosts instead of OOMing.
export const DEFAULT_VM_MEMORY_ESTIMATE_BYTES = 4n * 1024n * 1024n * 1024n;

export interface ArchPreference {
	arch: string;
	cpus: number;
	archCpus: Map<string, number>;
}

/**
 * When a placement asks for no specific --arch and multiple architectures fit,
 * prefers the architecture with strictly more total online CPU capacity so
 * arch-agnostic runs default to the abundant pool instead of consuming scarce
 * architecture capacity (e.g. defaulting to arm64 over a single amd64 host).
 */
export function preferredArchFor(fit: Candidate[], p?: Placement): ArchPreference | undefined {
	if (p?.arch || p?.node) return undefined;
	const archCpus = new Map<string, number>();
	for (const c of fit) {
		if (!c.tunnelConnected) continue;
		const arch = c.view.hb?.resources?.arch ?? "";
		if (!arch) continue;
		archCpus.set(arch, (archCpus.get(arch) ?? 0) + Math.max(c.cpus, 0));
	}
	if (archCpus.size < 2) return undefined;
	let bestArch = "";
	let bestCpus = -1;
	let tied = false;
	for (const [arch, cpus] of archCpus) {
		if (cpus > bestCpus) {
			bestArch = arch;
			bestCpus = cpus;
			tied = false;
		} else if (cpus === bestCpus) {
			tied = true;
		}
	}
	if (tied || bestCpus <= 0) return undefined;
	return { arch: bestArch, cpus: bestCpus, archCpus };
}

function maxFitCpus(fit: Candidate[]): number {
	let best = 0;
	for (const c of fit) {
		if (!c.tunnelConnected) continue;
		if (c.cpus > best) best = c.cpus;
	}
	return best;
}

export interface NodeRow {
	node: Node;
	hb?: HeartbeatRequest;
}

export interface NodeView extends NodeRow {
	online: boolean;
	/** Whether the node currently holds an open /ws/worker reverse-RPC tunnel (defaults true when omitted). */
	tunnelConnected?: boolean;
	bases: Base[];
	workspaces: Workspace[];
	commands: Command[];
	projectSteps?: ProjectSteps[];
}

export interface ReadonlyNodeView extends NodeRow {
	online: boolean;
	tunnelConnected?: boolean;
	readonly bases: readonly Base[];
	readonly workspaces: readonly Workspace[];
	readonly commands: readonly Command[];
	readonly projectSteps?: readonly ProjectSteps[];
}

export interface MovableWorkspace {
	wsId: string;
	sourceNodeId: string;
	sourceHost: string;
	arch: string;
	os: string;
	runtime: "vm" | "cladefs";
	/** Its node's cladefsPeerSite (empty when unspecified). */
	sourceSite: string;
	/** Exclusive bytes held by this workspace's disk cell (0 when unknown). */
	exclusiveBytes?: bigint;
	/** True when the caller explicitly named this workspace (`-w`), bypassing automatic size caps. */
	explicit?: boolean;
	/** True when this workspace completed a migration within MIGRATION_COOLDOWN_MS. */
	recentlyMoved?: boolean;
	/** Target node IDs whose automatic migration for this workspace recently failed. */
	failedTargets?: ReadonlySet<string>;
}

/**
 * Whether `nv` is a node that `m` could move to, as far as it can be told of
 * one that is offline or out of reach for the moment too (#20288).
 */
export function canReceiveMove(nv: ReadonlyNodeView, m: MovableWorkspace): boolean {
	if (nv.node.id === m.sourceNodeId || nv.hb?.cladefsStore?.mismatch) return false;
	const res = nv.hb?.resources ?? nv.node.resources;
	if (
		res === undefined ||
		res.arch !== m.arch ||
		(m.os && res.os && res.os !== m.os) ||
		!res.runtimes.includes(m.runtime) ||
		!res.capabilities.includes("move")
	) {
		return false;
	}
	if (!m.explicit && m.failedTargets?.has(nv.node.id)) {
		return false;
	}
	if (!m.explicit && (m.exclusiveBytes ?? 0n) > 0n) {
		const sourceSite = m.sourceSite.trim();
		const targetSite = nv.hb?.cladefsPeerSite?.trim() ?? "";
		const crossSite = Boolean(sourceSite && targetSite && sourceSite !== targetSite);
		const maxBytes = crossSite ? AUTO_CROSS_SITE_MOVE_MAX_BYTES : AUTO_SAME_SITE_MOVE_MAX_BYTES;
		if (m.exclusiveBytes! > maxBytes) return false;
	}
	return true;
}

export interface Candidate {
	view: ReadonlyNodeView;
	host: string;
	mine: string;
	mineState?: WorkspaceState;
	/** True when this session's workspace on this node already has a live command. */
	mineBusy?: boolean;
	/**
	 * True when choosing this node (with !mine and !moveFrom) would fork a
	 * brand-new second workspace while the session already holds an idle
	 * workspace elsewhere, discarding incremental caches and untracked outputs.
	 */
	fragmentsSession?: boolean;
	/**
	 * Set when choosing this node will cold-migrate an existing idle CladeFS
	 * workspace of the session from another same-arch node instead of creating a
	 * brand-new empty workspace.
	 */
	moveFrom?: MovableWorkspace;
	warm: boolean;
	/**
	 * True when this node has an older local warm base but a newer freshen of
	 * the project failed, so new workspaces forked here will have to re-run
	 * missing setup steps (board #10478, #17067).
	 */
	freshenFailed?: boolean;
	/** True when this node is already running a cold base build for the project. */
	coldBuilding?: boolean;
	/**
	 * True when another online node of the same arch/runtime is already running
	 * a cold base build for the project and this node has no newer warm base, so
	 * sending a new workspace here would kick off a duplicate cold build.
	 */
	duplicateColdBuild?: boolean;
	broken: boolean;
	tunnelConnected: boolean;
	cpus: number;
	cpuBusy: number;
	/**
	 * Effective CPUs committed on this node across live commands, controller-side
	 * pending workspace claims, and measured host CPU utilization. Populated by
	 * buildCandidates; undefined on synthetic unit-test candidates.
	 */
	committedCpus?: number;
	running?: number;
	queued: number;
	parked: number;
	ram: bigint;
	free: bigint;
	pressure: number;
	admission?: Admission;
	/**
	 * The disk a new workspace may take on the node, as it says
	 * (HeartbeatRequest.disk_room_bytes); undefined while it has not measured
	 * its disk, or predates saying so.
	 */
	diskRoom?: bigint;
	/** The waiting run of a higher session priority that the node's next room is kept for. */
	keptFor?: RoomKeptFor;
}

/** Whether the node holds new work on signal name (an admission signal's). */
function candidateHoldsOn(c: Candidate, name: string): boolean {
	if (!c.admission?.holding) return false;
	return c.admission.signals.some((s) => s.holding && s.name === name);
}

/** The disk a run's new workspace on the node is expected to need; 0 in the session's own. */
function candidateDiskNeed(c: Candidate, p?: Placement): bigint {
	return c.mine ? 0n : (p?.diskEstimateBytes ?? 0n);
}

/** Whether the node lacks the disk the run's new workspace is expected to need. */
function candidateDiskShort(c: Candidate, p?: Placement): boolean {
	const need = candidateDiskNeed(c, p);
	return need > 0n && c.diskRoom !== undefined && c.diskRoom < need;
}

/**
 * Usable memory headroom on c before projected utilization crosses
 * FULL_RAM_FRAC (95%, mirroring worker admission's fullAt ceiling).
 */
function candidateMemoryRoom(c: Candidate): bigint {
	if (c.ram <= 0n) return c.free;
	const ceiling = BigInt(Math.floor(Number(c.ram) * FULL_RAM_FRAC));
	const committed = c.ram > c.free ? c.ram - c.free : 0n;
	const room = ceiling - committed;
	if (room <= 0n) return 0n;
	return room < c.free ? room : c.free;
}

/**
 * Whether the node lacks memory for a new workspace right now: RAM is full, or
 * adding the run's memory need would push projected utilization past
 * FULL_RAM_FRAC while work is active (or while another fit node is large enough
 * to hold the requested estimate under FULL_RAM_FRAC). An idle node that is the
 * only fit host for an oversized estimate is not marked short, so it can still
 * admit the run solo rather than waiting forever.
 */
function candidateMemoryShort(c: Candidate, p: Placement | undefined, fit: Candidate[]): boolean {
	if (c.ram > 0n) {
		if (c.free <= 0n) return true;
		const used = c.view.hb?.usage?.memoryUsedBytes ?? 0n;
		if (Number(used) >= Number(c.ram) * FULL_RAM_FRAC) return true;
	}
	const need = candidateMemoryNeed(c, p);
	const room = candidateMemoryRoom(c);
	if (need <= 0n || need <= room) return false;
	// Only an estimate that genuinely exceeds this node's FULL_RAM_FRAC ceiling
	// may run solo past the ceiling when idle; a node that could fit the run
	// under FULL_RAM_FRAC but lacks free memory right now is simply short.
	if (c.ram <= 0n || Number(need) <= Number(c.ram) * FULL_RAM_FRAC) return true;
	const hasActiveWork = (c.running ?? 0) > 0 || c.queued > 0 || c.parked > 0;
	if (hasActiveWork) return true;
	return anotherWorkerFits(c, p, fit);
}

// An oversized estimate can run alone only if no other worker can
// accommodate it under the normal ceiling.
function anotherWorkerFits(c: Candidate, p: Placement | undefined, fit: Candidate[]): boolean {
	const memLow = p?.memoryLowBytes ?? 0n;
	const rawNeed = memLow > 0n ? memLow : (p?.memoryEstimateBytes ?? 0n);
	return (
		rawNeed > 0n &&
		fit.some(
			(other) =>
				other !== c && (other.ram === 0n || Number(other.ram) * FULL_RAM_FRAC >= Number(rawNeed)),
		)
	);
}

/**
 * Whether the node fits the run once enough of the work there ends: it is large
 * enough (or can run an oversized estimate solo once idle because no other fit
 * node holds it under FULL_RAM_FRAC), and lacks neither disk nor a working
 * cladefsd, which waiting for work to end does not give it.
 */
function candidateCouldFit(c: Candidate, p: Placement | undefined, fit: Candidate[]): boolean {
	return (
		!candidateDiskShort(c, p) &&
		!candidateHoldsOn(c, "disk-free") &&
		!candidateHoldsOn(c, "cladefs-disk") &&
		!candidateHoldsOn(c, "cladefsd") &&
		(c.ram <= 0n ||
			Number(candidateMemoryNeed(c, p)) <= Number(c.ram) * FULL_RAM_FRAC ||
			!anotherWorkerFits(c, p, fit))
	);
}

/**
 * Whether the node lacks, for long, what a new workspace needs: its cladefs
 * daemon refuses new cells while host memory is full, it is holding on memory
 * (full swap, memory reservation exhaustion, or memory PSI) or short of the
 * run's memory, its cladefsd cannot reach its bucket or does not answer
 * (cladefsd, issue 55), or it is short of disk. None passes in the minutes the
 * run would wait there: other workspaces or commands must end first, or someone
 * must restart cladefsd. Such a node is never given a new workspace to wait on;
 * the run waits at the controller instead, where any node that frees up can
 * take it.
 */
function candidateLacksRoomToFork(
	c: Candidate,
	p: Placement | undefined,
	fit: Candidate[],
): boolean {
	if (c.mine) return false;
	return (
		candidateHoldsOn(c, "cladefs-memory") ||
		candidateHoldsOn(c, "memory-reserved") ||
		candidateHoldsOn(c, "memory-pressure") ||
		candidateHoldsOn(c, "cladefsd") ||
		candidateHoldsOn(c, "disk-free") ||
		candidateHoldsOn(c, "cladefs-disk") ||
		candidateDiskShort(c, p) ||
		candidateMemoryShort(c, p, fit)
	);
}

/** The node's cladefsd signal while it holds: its cladefsd cannot do its job. */
function candidateCladefsdFailing(c: Candidate): AdmissionSignal | undefined {
	if (!c.admission?.holding) return undefined;
	return c.admission.signals.find((s) => s.holding && s.name === "cladefsd");
}

function candidateHolds(c: Candidate, p?: Placement): boolean {
	if (!c.admission?.holding) return false;
	for (const s of c.admission.signals) {
		if (s.holding && (s.name !== "cpu-pressure" || !p?.bench)) {
			return true;
		}
	}
	return false;
}

function candidateMemoryNeed(c: Candidate, p?: Placement): bigint {
	const memLow = p?.memoryLowBytes ?? 0n;
	if (memLow > 0n) return memLow;
	const memEst = p?.memoryEstimateBytes ?? 0n;
	if (memEst > 0n) {
		return c.ram > 0n && memEst > c.ram ? c.ram : memEst;
	}
	return 0n;
}

export function candidateHasCapacity(c: Candidate, p?: Placement, fit: Candidate[] = []): boolean {
	return c.tunnelConnected && !c.mineBusy && !c.keptFor && candidateHasRoom(c, p, fit);
}

/** Whether the node itself has room for the run now, whoever may take it. */
function candidateHasRoom(c: Candidate, p?: Placement, fit: Candidate[] = []): boolean {
	if (candidateHolds(c, p)) return false;
	if (c.parked > 0) return false;
	if (candidateMemoryShort(c, p, fit)) return false;
	if (candidateDiskShort(c, p)) return false;
	return true;
}

export function candidateParts(
	c: Candidate,
	p?: Placement,
	archPref?: ArchPreference,
	maxCpus = 0,
): CostPart[] {
	const out: CostPart[] = [
		create(CostPartSchema, {
			name: "cpu-busy",
			value: c.cpuBusy,
			detail: `${Math.round(c.cpuBusy * 100)}% of ${c.cpus} CPUs busy`,
		}),
		create(CostPartSchema, {
			name: "queued",
			value: c.queued / Math.max(c.cpus, 1),
			detail: `${c.queued} queued on ${c.cpus} CPUs`,
		}),
		create(CostPartSchema, {
			name: "cpu-pressure",
			value: (c.pressure / 100) * PRESSURE_COST,
			detail: `CPU pressure ${Math.round(c.pressure)}%`,
		}),
	];
	const add = (name: string, value: number, detail: string) => {
		out.push(create(CostPartSchema, { name, value, detail }));
	};
	const running = c.running ?? 0;
	if (running > 0) {
		add("running", running / Math.max(c.cpus, 1), `${running} running on ${c.cpus} CPUs`);
	}
	if (candidateHolds(c, p)) {
		add("holding", HOLDING_COST, `it holds new work: ${c.admission?.reason ?? ""}`);
	}
	// A hold that lifts by itself (CPU, memory) is worth waiting behind; a
	// cladefsd that cannot reach its bucket or answer may stay so until
	// someone restarts it, so it ranks with a node whose base failed.
	const cladefsd = candidateCladefsdFailing(c);
	if (cladefsd) {
		add("cladefsd", BROKEN_COST, `its cladefsd cannot do its job: ${cladefsd.detail}`);
	}
	if (c.parked > 0) {
		add(
			"parked",
			HOLDING_COST + c.parked / Math.max(c.cpus, 1),
			`${c.parked} command(s) held beside a measurement`,
		);
	}
	const memLow = p?.memoryLowBytes ?? 0n;
	const memEst = p?.memoryEstimateBytes ?? 0n;
	const rawNeed = memLow > 0n ? memLow : memEst;
	const need = candidateMemoryNeed(c, p);
	const room = candidateMemoryRoom(c);
	if (c.ram > 0n && rawNeed > 0n && rawNeed > c.ram) {
		add(
			"memory",
			UNDERSIZED_MEMORY_COST,
			`only ${c.ram} bytes of RAM on this node, less than the ${rawNeed} bytes estimated`,
		);
	} else if (need > room || (c.ram > 0n && room <= 0n)) {
		const avail = room > 0n ? room : 0n;
		const what =
			memLow > 0n
				? `the ${memLow} bytes guaranteed do not fit in the ${avail} usable free now`
				: need > 0n
					? `the ${need} bytes estimated do not fit in the ${avail} usable free now`
					: `no memory headroom free now (${c.free > 0n ? c.free : 0n} of ${c.ram} bytes)`;
		add("memory", FULL_COST, what);
	} else if (need > 0n && c.free > 0n && need * 2n > c.free) {
		const share = Number(need) / Number(c.free);
		add(
			"memory-headroom",
			share * MEMORY_HEADROOM_COST,
			`the ${need} bytes expected take ${Math.round(share * 100)}% of the ${c.free} free now`,
		);
	}
	if (candidateDiskShort(c, p)) {
		add(
			"disk",
			FULL_COST,
			`the ${candidateDiskNeed(c, p)} bytes of disk a new workspace of the project is expected to need do not fit in the ${c.diskRoom} it has room for`,
		);
	}
	if (!c.tunnelConnected) {
		add(
			"tunnel-reconnecting",
			RECONNECTING_COST,
			"its controller WebSocket tunnel is reconnecting",
		);
	}
	if (c.mineBusy) {
		add(
			"workspace-busy",
			HOLDING_COST,
			"the session's workspace here already has a live command running",
		);
	}
	if (!c.mine) {
		if (c.moveFrom) {
			add(
				"move",
				MOVE_COST,
				`will move workspace ${c.moveFrom.wsId} from ${c.moveFrom.sourceHost}`,
			);
			const sourceSite = c.moveFrom.sourceSite.trim();
			const targetSite = c.view.hb?.cladefsPeerSite?.trim() ?? "";
			const crossSite = Boolean(sourceSite && targetSite && sourceSite !== targetSite);
			if (crossSite) {
				add(
					"cross-site",
					CROSS_SITE_MOVE_COST,
					`moves across sites (${sourceSite} -> ${targetSite})`,
				);
			}
			const exclBytes = c.moveFrom.exclusiveBytes ?? 0n;
			if (exclBytes > 0n) {
				const maxBytes = crossSite ? AUTO_CROSS_SITE_MOVE_MAX_BYTES : AUTO_SAME_SITE_MOVE_MAX_BYTES;
				const gib = Number(exclBytes) / (1024 * 1024 * 1024);
				if (exclBytes > maxBytes) {
					add(
						"large-move",
						LARGE_MOVE_COST,
						`workspace ${c.moveFrom.wsId} has ${gib.toFixed(1)} GiB of exclusive data to transfer`,
					);
				} else {
					const sizeCost = Math.min(
						LARGE_MOVE_COST,
						gib *
							(crossSite ? MOVE_SIZE_CROSS_SITE_COST_PER_GIB : MOVE_SIZE_SAME_SITE_COST_PER_GIB),
					);
					if (sizeCost >= 0.05) {
						add(
							"move-size",
							sizeCost,
							`workspace ${c.moveFrom.wsId} has ${gib.toFixed(1)} GiB of exclusive data to transfer`,
						);
					}
				}
			}
			if (c.moveFrom.recentlyMoved) {
				add(
					"recent-move",
					RECENT_MIGRATION_COST,
					`workspace ${c.moveFrom.wsId} was moved recently`,
				);
			}
		} else {
			add("move", MOVE_COST, "the session has no workspace here");
			if (c.fragmentsSession) {
				add(
					"workspace-fragment",
					FRAGMENT_WORKSPACE_COST,
					"session already has an idle workspace on another node; forking a second workspace drops its caches",
				);
			}
			if (!c.warm) {
				add("cold", COLD_COST, "no warm base of the project here");
			}
			if (c.freshenFailed) {
				add(
					"stale-freshen",
					STALE_FRESHEN_COST,
					"its newest base freshen of the project failed; its warm base is stale",
				);
			}
			if (c.duplicateColdBuild) {
				add(
					"duplicate-cold-build",
					DUPLICATE_COLD_BUILD_COST,
					"another node of this arch is already running a cold base build of the project",
				);
			}
			if (c.broken) {
				add("broken", BROKEN_COST, "its newest base of the project failed");
			}
		}
	}
	const nodeArch = c.view.hb?.resources?.arch ?? "";
	if (archPref && nodeArch && nodeArch !== archPref.arch) {
		const myCpus = archPref.archCpus.get(nodeArch) ?? c.cpus;
		// Only penalize an arch that is genuinely scarce (< 75% of the largest
		// arch's online CPU capacity), avoiding a sharp +1.5 flip when two
		// arches have nearly equal capacity (e.g. 24 vs 26 CPUs).
		if (myCpus * 4 < archPref.cpus * 3) {
			add(
				"arch-capacity",
				SCARCE_ARCH_COST,
				`${nodeArch} has less cluster capacity than ${archPref.arch} (${myCpus} vs ${archPref.cpus} CPUs)`,
			);
		}
	}
	if (maxCpus > 0 && c.cpus > 0 && c.cpus * 2 <= maxCpus) {
		add(
			"cpu-capacity",
			SMALL_NODE_COST * (1 - c.cpus / maxCpus),
			`${c.cpus} CPUs vs ${maxCpus} on largest fit node`,
		);
	}
	return out;
}

export function candidateCost(
	c: Candidate,
	p?: Placement,
	archPref?: ArchPreference,
	maxCpus = 0,
): number {
	return candidateParts(c, p, archPref, maxCpus).reduce((sum, part) => sum + part.value, 0);
}

// Host KVM only boots the outer VM. The VMM must also expose nested virtualization.
export function supportsGuestKvm(view: Pick<NodeView, "hb"> | undefined): boolean {
	return view?.hb?.resources?.capabilities.includes("vm-kvm") ?? false;
}

export function candidateUnfit(
	c: Candidate,
	p: Placement | undefined,
	hosts: string[],
	requiredCapability?: string,
): string {
	if (!c.view.online || !c.view.hb) {
		return `${c.host} is offline`;
	}
	if (c.view.node.draining) {
		return c.view.node.drainReason
			? `${c.host} is draining (${c.view.node.drainReason})`
			: `${c.host} is draining`;
	}
	if (hosts.length > 0 && !hosts.includes(c.host)) {
		return `${c.host} keeps no bases of the project`;
	}
	// Even of a session with a workspace there: a run that did not ask for the
	// node must not keep it, and what it costs, up.
	if (c.view.node.reserved && p?.node !== c.host) {
		return `${c.host} takes only the runs that name it (--node ${c.host})`;
	}
	if (requiredCapability) {
		const caps = c.view.hb.resources?.capabilities ?? [];
		if (!caps.includes(requiredCapability)) {
			return `${c.host} does not support ${requiredCapability} yet (worker upgrade pending)`;
		}
	}
	// Each reason a node can't take the run ends with the requirement that
	// excludes it, so a caller can tell which to loosen.
	const reqOS = p?.os ?? "";
	const nodeOS = c.view.hb.resources?.os ?? "";
	if (reqOS && nodeOS !== reqOS) {
		return `${c.host} is ${nodeOS || "unknown OS"}, not ${reqOS} (--os)`;
	}
	const reqArch = p?.arch ?? "";
	const nodeArch = c.view.hb.resources?.arch ?? "";
	if (reqArch && nodeArch !== reqArch) {
		return `${c.host} is ${nodeArch}, not ${reqArch} (--arch)`;
	}
	if (p?.kvm && (p.runtime !== "vm" || !supportsGuestKvm(c.view))) {
		return `${c.host} does not offer /dev/kvm in a workspace VM (--kvm)`;
	}
	const benchCpus = cpuCount(c.view.hb.resources?.benchCpus ?? "");
	if (p?.bench && benchCpus === 0) {
		return `${c.host} has no measurement CPUs (--bench)`;
	}
	const reqRuntime = p?.runtime ?? "";
	if (reqRuntime && reqRuntime !== "vm" && reqRuntime !== "cladefs" && reqRuntime !== "host") {
		return `unknown runtime "${reqRuntime}" (want vm, cladefs, or host) (--runtime)`;
	}
	const runtimes: string[] = (c.view.hb.resources?.runtimes ?? []).filter(
		(r) => r === "vm" || r === "cladefs" || r === "host",
	);
	if (runtimes.length === 0) {
		return `${c.host} has no available runtimes`;
	}
	// Its workspaces' cells would be in a bucket no other node reads.
	const mismatch = c.view.hb.cladefsStore?.mismatch ?? "";
	if (mismatch && reqRuntime !== "host") {
		return `${c.host} is not on the cluster's cladefs bucket: ${mismatch}`;
	}
	// A measurement runs in either runtime: a VM's on the measurement CPUs
	// as a host command's does.
	if (reqRuntime && !runtimes.includes(reqRuntime)) {
		return `${c.host} offers the ${runtimes.join(" and ")} runtime, not ${reqRuntime} (--runtime)`;
	}
	const memLow = p?.memoryLowBytes ?? 0n;
	if (memLow > c.ram) {
		return `${c.host} has ${c.ram} bytes of RAM, less than the ${memLow} guaranteed (--mem-low)`;
	}
	const memEst = p?.memoryEstimateBytes ?? 0n;
	if (c.ram > 0n && memEst > c.ram) {
		return `${c.host} has ${formatMemBytes(c.ram)} of RAM, less than the ${formatMemBytes(memEst)} requested (--mem)`;
	}
	const vmCpus = p?.vmCpus ?? 0;
	if (p?.bench && vmCpus > benchCpus) {
		return `${c.host} has ${benchCpus} measurement CPUs, fewer than the ${vmCpus} its VM asks, a vCPU on each (--bench --vm-cpus)`;
	}
	if (vmCpus > c.cpus) {
		return `${c.host} has ${c.cpus} CPUs, fewer than the ${vmCpus} its VM asks (--vm-cpus)`;
	}
	const vmMem = p?.vmMemoryBytes ?? 0n;
	if (vmMem > c.ram) {
		return `${c.host} has ${c.ram} bytes of RAM, less than the ${vmMem} its VM asks (--vm-mem)`;
	}
	return "";
}

/** cpuCount is how many CPUs a cpulist (4-7,12-15) names. */
export function cpuCount(list: string): number {
	let n = 0;
	for (const part of list.split(",")) {
		if (!part.trim()) continue;
		const [lo, hi] = part.split("-").map((x) => Number.parseInt(x, 10));
		n += hi === undefined ? 1 : hi - lo + 1;
	}
	return n;
}

/**
 * Whether nv satisfies placement requirements p once online (ignores current
 * online/tunnel/free-RAM state, checking static node capabilities, arch/os,
 * runtime, RAM/CPU ceilings, project hosts, reserved, and draining).
 */
export function nodeFitsOnline(
	nv: ReadonlyNodeView,
	p: Placement | undefined,
	hosts: string[],
	requiredCapability?: string,
): boolean {
	const res = nv.hb?.resources ?? nv.node.resources;
	const synth: Candidate = {
		view: {
			...nv,
			online: true,
			hb: nv.hb ?? create(HeartbeatRequestSchema, { resources: res }),
		},
		host: nv.node.hostname,
		mine: "",
		mineBusy: false,
		warm: false,
		coldBuilding: false,
		broken: false,
		tunnelConnected: true,
		cpus: res?.cpus ?? 0,
		cpuBusy: 0,
		queued: 0,
		parked: 0,
		ram: res?.memoryBytes ?? 0n,
		free: res?.memoryBytes ?? 0n,
		pressure: 0,
	};
	return candidateUnfit(synth, p, hosts, requiredCapability) === "";
}

function fitsOnline(
	c: Candidate,
	p: Placement | undefined,
	hosts: string[],
	requiredCapability?: string,
): boolean {
	const res = c.view.hb?.resources ?? c.view.node.resources;
	const synth: Candidate = {
		...c,
		cpus: c.cpus || (res?.cpus ?? 0),
		ram: c.ram || (res?.memoryBytes ?? 0n),
		view: {
			...c.view,
			online: true,
			hb: c.view.hb ?? create(HeartbeatRequestSchema, { resources: res }),
		},
	};
	return candidateUnfit(synth, p, hosts, requiredCapability) === "";
}

export interface PendingNodeResources {
	memoryBytes: bigint;
	diskBytes: bigint;
	/** Committed vCPUs for in-flight workspace claims whose commands have not yet appeared. */
	vcpus?: number;
	count: number;
	/** Workspaces already counted in this pending summary (deduplicated against nv.workspaces). */
	workspaceIds?: ReadonlySet<string>;
}

/**
 * Duration after command start during which an unbounded (vmCpus === 0)
 * running command is conservatively charged its full node CPU footprint in
 * committedCpus before live heartbeat cpuCores settles (#20846).
 */
export const COMMAND_CPU_WARMUP_MS = 90_000;

/**
 * True when a workspace is actively syncing a repo checkout (reason `"syncing <repo>"`),
 * excluding base R2 uploads on PREPARING workspaces (`"syncing base <id> to R2"`).
 */
export function isWorkspaceSyncingCheckout(w: Pick<Workspace, "state" | "reason">): boolean {
	if (w.state !== WorkspaceState.IDLE && w.state !== WorkspaceState.ACTIVE) return false;
	const r = w.reason ?? "";
	return r.startsWith("syncing ") && !r.startsWith("syncing base ");
}

// A failed base whose setup step ran and exited non-zero (not due to an OOM,
// host/VM failure, disk exhaustion, or timeout) reflects the project's commit
// or setup steps for that (arch, runtime), not a fault on the node that ran it.
function isDeterministicStepFailure(b: Base | undefined): boolean {
	if (!b || b.state !== BaseState.FAILED) return false;
	if (!b.steps.some((s) => s.ran && !s.ok)) return false;
	const reason = (b.failureReason ?? "").toLowerCase();
	if (!reason) return true;
	return !(
		reason.includes("oom") ||
		reason.includes("signal 9") ||
		reason.includes("sigkill") ||
		reason.includes("exited 137") ||
		reason.includes("no space left") ||
		reason.includes("enospc") ||
		reason.includes("time limit") ||
		reason.includes("its vm ended") ||
		reason.includes("its vm stopped") ||
		reason.includes("firecracker exited") ||
		reason.includes("cladefsd") ||
		reason.includes("guestd")
	);
}

// A building base is required (not an optional background commit-only freshen)
// when it is cold, has a workspace blocked in PREPARING waiting on it, or its
// live freshen command runs at non-negative priority (optional freshens run at
// priority -10). Sibling nodes with the same (arch, runtime) and only an older
// warm base would have to run the same required build if placed on.
function isRequiredBaseBuild(b: Base, nv: ReadonlyNodeView): boolean {
	if (b.cold) return true;
	if (nv.workspaces.some((w) => w.state === WorkspaceState.PREPARING && w.baseId === b.id)) {
		return true;
	}
	if (b.command) {
		const cmd = nv.commands.find((c) => c.id === b.command);
		if (
			cmd &&
			(cmd.state === CommandState.QUEUED ||
				cmd.state === CommandState.RUNNING ||
				cmd.state === CommandState.PARKED ||
				cmd.state === CommandState.PAUSED)
		) {
			return (cmd.limits?.priority ?? 0) >= 0;
		}
	}
	return false;
}

export function buildCandidates(
	nvs: readonly ReadonlyNodeView[],
	project: string,
	mine: ReadonlyMap<string, Pick<Workspace, "id" | "state">>,
	sharedWarm?: (arch: string, runtimes: string[], os: string) => boolean,
	projectScratchEpoch = 0n,
	pendingByNode?: ReadonlyMap<string, PendingNodeResources>,
	movable?: readonly MovableWorkspace[],
	/**
	 * Whether the node starts the run before queued command cmd, which then
	 * neither takes room it could have nor counts as work it waits behind.
	 */
	goesBefore: (cmd: Command) => boolean = () => false,
	nowMs = Date.now(),
): Candidate[] {
	// Track active required base builds (cold or required incremental setup-step
	// freshens) per (arch, runtime) across healthy online nodes so sibling nodes
	// don't look "warm" via an obsolete shared base and kick off duplicate builds
	// while one is already in flight.
	const activeRequiredBuilds = new Map<string, { nodeIds: Set<string>; minCreatedAt: bigint }>();
	for (const nv of nvs) {
		if (!nv.online || nv.tunnelConnected === false) continue;
		const res = nv.hb?.resources;
		const arch = res?.arch ?? "";
		if (!arch) continue;
		const nodeRuntimes = (res?.runtimes ?? []).filter((r) => r === "vm" || r === "cladefs");
		for (const b of nv.bases) {
			if (b.project !== project || b.state !== BaseState.BUILDING) continue;
			if (!isRequiredBaseBuild(b, nv)) continue;
			const rt = b.runtime || nodeRuntimes[0] || "";
			if (!rt) continue;
			const key = `${arch}/${rt}`;
			const cur = activeRequiredBuilds.get(key);
			const createdAt = b.createdAt ?? 0n;
			if (!cur) {
				activeRequiredBuilds.set(key, { nodeIds: new Set([nv.node.id]), minCreatedAt: createdAt });
			} else {
				cur.nodeIds.add(nv.node.id);
				if (createdAt > 0n && (cur.minCreatedAt === 0n || createdAt < cur.minCreatedAt)) {
					cur.minCreatedAt = createdAt;
				}
			}
		}
	}

	const out: Candidate[] = [];
	const warmArchRuntimes = new Set<string>();
	const stepFailedArchRuntimes = new Set<string>();
	const baseMeta: {
		arch: string;
		nodeRuntimes: string[];
		deterministicStepFailure: boolean;
	}[] = [];
	for (const nv of nvs) {
		const res = nv.hb?.resources;
		const arch = res?.arch ?? "";
		const nodeRuntimes = (res?.runtimes ?? []).filter((r) => r === "vm" || r === "cladefs");

		// Map held base IDs -> scratchEpoch reported in the node's heartbeat so a
		// node holding only a pre-rebuild (scratchEpoch < projectScratchEpoch)
		// local base is NOT scored as warm (which otherwise sends runs to cold
		// nodes only to lose the hedged race and cancel a cold freshen every time).
		const heldEpochs = new Map<string, bigint>();
		let anyHeldCurrentEpoch = false;
		for (const hb of nv.hb?.heldBases ?? []) {
			const cell = hb.cell;
			if (!cell || cell.project !== project || !cell.baseId) continue;
			heldEpochs.set(cell.baseId, hb.scratchEpoch);
			if (hb.scratchEpoch >= projectScratchEpoch) anyHeldCurrentEpoch = true;
		}

		let localWarm = false;
		let localWarmBuiltAt = 0n;
		let localWarmGen = 0;
		let coldBuilding = false;
		let requiredBuilding = false;
		let newest: Base | undefined;
		for (const b of nv.bases) {
			if (b.project !== project) continue;
			if (b.state === BaseState.WARM) {
				let staleEpoch = false;
				if (projectScratchEpoch > 0n) {
					const ep = heldEpochs.get(b.id);
					if (ep !== undefined) {
						staleEpoch = ep < projectScratchEpoch;
					} else if (heldEpochs.size > 0 && !anyHeldCurrentEpoch) {
						staleEpoch = true;
					}
				}
				if (!staleEpoch) {
					localWarm = true;
					if ((b.builtAt ?? 0n) > localWarmBuiltAt) localWarmBuiltAt = b.builtAt ?? 0n;
					if (b.generation > localWarmGen) localWarmGen = b.generation;
				}
			}
			if (b.state === BaseState.BUILDING) {
				if (b.cold) coldBuilding = true;
				if (isRequiredBaseBuild(b, nv)) requiredBuilding = true;
			}
			if (!newest || b.generation > newest.generation) newest = b;
		}
		let otherRequiredBuildAt: bigint | undefined;
		if (!requiredBuilding && arch && nodeRuntimes.length > 0) {
			for (const rt of nodeRuntimes) {
				const entry = activeRequiredBuilds.get(`${arch}/${rt}`);
				if (entry && !entry.nodeIds.has(nv.node.id)) {
					otherRequiredBuildAt = entry.minCreatedAt;
					break;
				}
			}
		}
		const hasNewerLocalWarm =
			localWarm &&
			otherRequiredBuildAt !== undefined &&
			localWarmBuiltAt > 0n &&
			localWarmBuiltAt >= otherRequiredBuildAt;
		const duplicateColdBuild = otherRequiredBuildAt !== undefined && !hasNewerLocalWarm;
		let warm = localWarm && !requiredBuilding && !duplicateColdBuild;
		if (
			!warm &&
			!requiredBuilding &&
			!duplicateColdBuild &&
			sharedWarm &&
			nodeRuntimes.length > 0 &&
			sharedWarm(arch, nodeRuntimes, res?.os ?? "")
		) {
			warm = true;
		}
		const deterministicStepFailure = !warm && !coldBuilding && isDeterministicStepFailure(newest);
		if (nv.online && nv.tunnelConnected !== false && arch && nodeRuntimes.length > 0) {
			if (warm) {
				for (const rt of nodeRuntimes) warmArchRuntimes.add(`${arch}/${rt}`);
			} else if (deterministicStepFailure) {
				for (const rt of nodeRuntimes) stepFailedArchRuntimes.add(`${arch}/${rt}`);
			}
		}
		baseMeta.push({ arch, nodeRuntimes, deterministicStepFailure });
		const broken = !warm && !coldBuilding && !!newest && newest.state === BaseState.FAILED;
		const freshenFailed =
			localWarm &&
			!coldBuilding &&
			!duplicateColdBuild &&
			!!newest &&
			newest.state === BaseState.FAILED &&
			newest.generation > localWarmGen;

		let cpus = 0;
		let cpuBusy = 0;
		let pressure = 0;
		let admission: Admission | undefined;
		let ram = 0n;
		let free = 0n;
		let diskRoom: bigint | undefined;

		const held = mine.get(nv.node.id);
		const mineId = held?.id ?? "";
		let mineBusy = false;
		let running = 0;
		let queued = 0;
		let parked = 0;
		let knownRunningMem = 0n;
		let queuedMem = 0n;
		const isVMNode = nodeRuntimes.includes("vm");
		const vmFloor = isVMNode ? DEFAULT_VM_MEMORY_ESTIMATE_BYTES : 0n;
		const accountedWorkspaces = new Set<string>();
		const hbCmdMem =
			nv.online && nv.hb && nv.hb.commands.length > 0
				? new Map(nv.hb.commands.map((u) => [u.id, u.memoryBytes]))
				: undefined;
		const hbCmdCpu =
			nv.online && nv.hb && nv.hb.commands.length > 0
				? new Map(nv.hb.commands.map((u) => [u.id, u.cpuCores]))
				: undefined;
		const nodeCpus = nv.hb?.resources?.cpus ?? 0;
		let cmdCommittedCpus = 0;
		for (const cmd of nv.commands) {
			const memLow = cmd.limits?.memoryLowBytes ?? 0n;
			const cmdMem = hbCmdMem?.get(cmd.id) ?? cmd.memoryBytes;
			if (cmd.state === CommandState.RUNNING) {
				running++;
				if (cmd.workspaceId) accountedWorkspaces.add(cmd.workspaceId);
				let need = memLow > cmdMem ? memLow : cmdMem;
				if (vmFloor > need) need = vmFloor;
				if (need > 0n) knownRunningMem += need;
				if (nodeCpus > 0) {
					if (cmd.vmCpus > 0) {
						cmdCommittedCpus += Math.min(cmd.vmCpus, nodeCpus);
					} else {
						const liveCpu = hbCmdCpu?.get(cmd.id);
						const startedAt = Number(cmd.startedAt ?? 0n);
						const warming =
							liveCpu === undefined || startedAt <= 0 || nowMs - startedAt < COMMAND_CPU_WARMUP_MS;
						cmdCommittedCpus += warming ? nodeCpus : Math.max(0, liveCpu);
					}
				}
			} else if (cmd.state === CommandState.QUEUED) {
				if (cmd.workspaceId) accountedWorkspaces.add(cmd.workspaceId);
				if (!goesBefore(cmd)) {
					queued++;
					queuedMem += memLow > 0n ? memLow : vmFloor;
					if (nodeCpus > 0) {
						cmdCommittedCpus += cmd.vmCpus > 0 ? Math.min(cmd.vmCpus, nodeCpus) : nodeCpus;
					}
				}
			} else if (cmd.state === CommandState.PARKED) {
				parked++;
				if (cmd.workspaceId) accountedWorkspaces.add(cmd.workspaceId);
				let need = memLow > cmdMem ? memLow : cmdMem;
				if (vmFloor > need) need = vmFloor;
				if (need > 0n) knownRunningMem += need;
				if (nodeCpus > 0) {
					cmdCommittedCpus += cmd.vmCpus > 0 ? Math.min(cmd.vmCpus, nodeCpus) : nodeCpus;
				}
			}
			if (
				mineId &&
				cmd.workspaceId === mineId &&
				(cmd.state === CommandState.RUNNING ||
					cmd.state === CommandState.QUEUED ||
					cmd.state === CommandState.PARKED ||
					cmd.state === CommandState.PAUSED)
			) {
				mineBusy = true;
			}
		}

		const pending = pendingByNode?.get(nv.node.id);
		if (pending && pending.count > 0) {
			queued += pending.count;
			if (pending.vcpus && pending.vcpus > 0) {
				cmdCommittedCpus += pending.vcpus;
			}
			if (pending.workspaceIds) {
				for (const wsId of pending.workspaceIds) accountedWorkspaces.add(wsId);
			}
		}
		// Account for workspaces actively syncing a checkout (which boot their VM and
		// precede RunCommand) when not already covered by a live command or controller
		// pending claim, so concurrent placements spread onto idle siblings instead of
		// stacking a second VM onto a node mid-sync (#19275).
		for (const ws of nv.workspaces) {
			if (!isWorkspaceSyncingCheckout(ws) || accountedWorkspaces.has(ws.id)) continue;
			queued++;
			queuedMem += vmFloor;
			if (nodeCpus > 0) {
				cmdCommittedCpus += Math.min(nodeCpus, 16);
			}
			accountedWorkspaces.add(ws.id);
		}
		let committedCpus: number | undefined;
		if (nv.hb) {
			cpus = nv.hb.resources?.cpus ?? 0;
			cpuBusy = nv.hb.usage?.cpuBusy ?? 0;
			pressure = nv.hb.usage?.cpuPressure ?? 0;
			if (cpus > 0) {
				committedCpus = Math.max(cpuBusy * cpus, cmdCommittedCpus);
			}
			admission = nv.hb.admission;
			ram = nv.hb.resources?.memoryBytes ?? 0n;
			const used = nv.hb.usage?.memoryUsedBytes ?? 0n;
			const reserved =
				nv.hb.reservedMemoryBytes > knownRunningMem ? nv.hb.reservedMemoryBytes : knownRunningMem;
			// Account for queued commands and controller-side in-flight workspace claims on
			// top of running/used memory so concurrent CI/scheduled bursts spill onto idle
			// siblings instead of packing past the node's memory limit before the next
			// heartbeat (boards #16856, #17013).
			const pendingMem = pending?.memoryBytes ?? 0n;
			const committed = (used > reserved ? used : reserved) + queuedMem + pendingMem;
			free = ram > committed ? ram - committed : 0n;
			const pendingDisk = pending?.diskBytes ?? 0n;
			const rawDiskRoom = nv.hb.diskRoomBytes;
			diskRoom =
				rawDiskRoom !== undefined && pendingDisk > 0n
					? rawDiskRoom > pendingDisk
						? rawDiskRoom - pendingDisk
						: 0n
					: rawDiskRoom;
		}

		let moveFrom: MovableWorkspace | undefined;
		if (!mineId && movable && movable.length > 0) {
			// Populate moveFrom based on structural compatibility even when a target
			// node is momentarily offline or reconnecting its tunnel so placement
			// waits/retries transiently instead of permanently refusing against a
			// too-small source node (#20288). candidateUnfit and pickFromFit still
			// prevent picking offline or tunnel-disconnected targets.
			moveFrom = movable.find((m) => canReceiveMove(nv, m));
		}

		out.push({
			view: nv,
			host: nv.node.hostname,
			mine: mineId,
			mineState: held?.state,
			mineBusy,
			moveFrom,
			warm,
			freshenFailed,
			coldBuilding,
			duplicateColdBuild,
			broken,
			tunnelConnected: nv.tunnelConnected !== false,
			cpus,
			cpuBusy,
			committedCpus,
			running,
			queued,
			parked,
			ram,
			free,
			pressure,
			admission,
			diskRoom,
		});
	}

	// Reconcile `broken` for deterministic setup-step failures (#19034):
	// penalizing only the node that discovered a broken commit/step cascades
	// duplicate cold builds down to smaller peers (48c/167G -> 16c/18G -> 8c/8G)
	// and even routes the first post-fix build to the smallest node. When no
	// sibling of the same (arch, runtime) is warm, clear `broken` if every arch
	// is cold (so the largest node stays preferred and hits its local backoff
	// until the commit changes), or mark all cold peers of the failing arch
	// equally `broken` when another arch is warm (so unconstrained runs wait for
	// the warm arch while --arch runs still pick the largest peer).
	const anyOnlineWarm = warmArchRuntimes.size > 0;
	for (let i = 0; i < out.length; i++) {
		const c = out[i];
		const meta = baseMeta[i];
		if (c.warm || c.coldBuilding || !meta.arch || meta.nodeRuntimes.length === 0) continue;
		const hasWarmPeer = meta.nodeRuntimes.some((rt) => warmArchRuntimes.has(`${meta.arch}/${rt}`));
		if (hasWarmPeer) continue;
		const archHasStepFailure = meta.nodeRuntimes.some((rt) =>
			stepFailedArchRuntimes.has(`${meta.arch}/${rt}`),
		);
		if (!archHasStepFailure) continue;
		if (meta.deterministicStepFailure) {
			c.broken = anyOnlineWarm;
		} else if (!c.broken && anyOnlineWarm) {
			c.broken = true;
		}
	}
	return out;
}

function markSessionFragmentation(fit: Candidate[]): void {
	let anyIdleMine = false;
	const idleMineArches = new Set<string>();
	for (const c of fit) {
		if (!c.mine || c.mineBusy || c.mineState === WorkspaceState.PREPARING || !c.tunnelConnected) {
			continue;
		}
		anyIdleMine = true;
		const arch = c.view.hb?.resources?.arch ?? "";
		if (arch) idleMineArches.add(arch);
	}
	for (const c of fit) {
		if (!anyIdleMine || c.mine || c.moveFrom) {
			c.fragmentsSession = false;
			continue;
		}
		const arch = c.view.hb?.resources?.arch ?? "";
		// Penalize creating a second fresh workspace whenever another node holds
		// an idle same-arch workspace, or whenever this node is warm (cold cross-arch
		// nodes already incur COLD_COST).
		c.fragmentsSession = (arch !== "" && idleMineArches.has(arch)) || c.warm;
	}
}

export function rankCandidates(
	cs: Candidate[],
	p?: Placement,
	archPref?: ArchPreference,
	maxCpus = 0,
): Candidate[] {
	markSessionFragmentation(cs);
	return [...cs].sort((a, b) => {
		const ca = candidateCost(a, p, archPref, maxCpus);
		const cb = candidateCost(b, p, archPref, maxCpus);
		if (ca !== cb) return ca < cb ? -1 : 1;
		if (a.free !== b.free) return a.free > b.free ? -1 : 1;
		return a.host < b.host ? -1 : a.host > b.host ? 1 : 0;
	});
}

function refusal(
	scope: Candidate[],
	p: Placement | undefined,
	hosts: string[],
	stuck: boolean,
	requiredCapability?: string,
): HotbedError {
	const why = scope.map((c) => candidateUnfit(c, p, hosts, requiredCapability));
	let code: HotbedError["code"] = ErrorCode.InvalidArgs;
	let retryable = false;
	let message = `no node can take the run: ${why.join("; ")}`;
	let suggestion = p?.node
		? "hotbed nodes lists the nodes, their architectures and whether they are online; drop --node to let the controller pick, or loosen --arch or resource requirements"
		: "hotbed nodes lists the nodes, their architectures and whether they are online; loosen --arch or resource requirements";
	if (scope.length === 0) {
		message = "the cluster has no nodes";
	} else if (stuck) {
		message = `the run syncs no checkout, so it runs only in the session's workspace of the repo, and no node with one can take it: ${why.join("; ")}`;
		suggestion =
			"run it from a checkout of the repo, which it then syncs wherever it goes, or hotbed workspace release the workspace to start over elsewhere";
	}
	if (
		scope.length === 0 ||
		scope.some((c) => !c.view.online && fitsOnline(c, p, hosts, requiredCapability))
	) {
		code = ErrorCode.WorkerUnreachable;
		retryable = true;
	}
	return hotbedError(code, message, { suggestion, retryable });
}

export interface ChooseResult {
	chosen?: Candidate;
	/** Eligible second host to race workspace creation against when creating a new workspace. */
	runnerUp?: Candidate;
	/** True when runnerUp is close enough in cost to race from t=0 rather than hedging. */
	raceImmediate?: boolean;
	/** True when multiple fit nodes exist, waitForCapacity is set, and all are currently saturated. */
	allBusy?: boolean;
	busyHosts?: string[];
	/** Per-node explanation of why each eligible (and ruled-out) node cannot admit the run now. */
	busyReasons?: string[];
	/**
	 * Of busyHosts, those that place the run once enough of the work there
	 * ends. The others are too small for it, wait for more than that (disk,
	 * their cladefsd), or have the session's own workspace, which is busy.
	 */
	fullHosts?: string[];
	why: string;
	err?: HotbedError;
}

function formatMemBytes(bytes: bigint): string {
	if (bytes <= 0n) return "0 B";
	const gib = 1024 * 1024 * 1024;
	const mib = 1024 * 1024;
	const n = Number(bytes);
	if (n >= gib) return `${(n / gib).toFixed(1)} GiB`;
	if (n >= mib) return `${Math.round(n / mib)} MiB`;
	return `${bytes} B`;
}

function candidateBusyReason(c: Candidate, p: Placement | undefined, fit: Candidate[]): string {
	const reasons: string[] = [];
	if (!c.tunnelConnected) {
		reasons.push("tunnel disconnected");
	}
	if (c.mineBusy) {
		reasons.push("session workspace is busy");
	}
	if (c.keptFor) {
		reasons.push(
			`its next room is for session ${c.keptFor.session}, which has a higher priority (${c.keptFor.priority})`,
		);
	}
	if (c.admission?.holding) {
		for (const s of c.admission.signals) {
			if (s.holding && (s.name !== "cpu-pressure" || !p?.bench)) {
				reasons.push(s.detail ? `holding on ${s.name} (${s.detail})` : `holding on ${s.name}`);
			}
		}
	}
	if (c.parked > 0) {
		reasons.push(`${c.parked} parked for memory`);
	}
	if (candidateMemoryShort(c, p, fit)) {
		const need = candidateMemoryNeed(c, p);
		const room = candidateMemoryRoom(c);
		if (need > 0n) {
			reasons.push(
				`needs ${formatMemBytes(need)} memory, ${formatMemBytes(room)} usable free of ${formatMemBytes(c.ram)}`,
			);
		} else {
			reasons.push(`RAM full (${formatMemBytes(c.ram)})`);
		}
	}
	if (candidateDiskShort(c, p)) {
		const need = candidateDiskNeed(c, p);
		reasons.push(`needs ${formatMemBytes(need)} disk, ${formatMemBytes(c.diskRoom ?? 0n)} free`);
	}
	if (reasons.length === 0 && c.free <= 0n && c.ram > 0n) {
		reasons.push(`RAM full (${formatMemBytes(c.ram)})`);
	}
	return reasons.length > 0 ? reasons.join("; ") : "currently full";
}

function everyNodeBusy(
	ranked: Candidate[],
	p: Placement | undefined,
	fit: Candidate[],
): ChooseResult {
	return {
		allBusy: true,
		busyHosts: ranked.map((c) => c.host),
		busyReasons: ranked.map((c) => `${c.host}: ${candidateBusyReason(c, p, fit)}`),
		fullHosts: ranked
			.filter((c) => !c.mineBusy && !candidateHasRoom(c, p, fit) && candidateCouldFit(c, p, ranked))
			.map((c) => c.host),
		why: "",
	};
}

function hasReadyWorkspace(c: Candidate): boolean {
	return c.mineState === WorkspaceState.IDLE || c.mineState === WorkspaceState.ACTIVE;
}

// Reusing a prepared workspace or moving an existing CladeFS workspace requires
// no base fork on this node.
function healthyForPlacement(c: Candidate): boolean {
	return hasReadyWorkspace(c) || Boolean(c.moveFrom) || (!c.broken && !c.duplicateColdBuild);
}

function pickFromFit(
	fit: Candidate[],
	p: Placement | undefined,
	why: string,
	pinned: boolean,
	waitForCapacity: boolean,
	archPref?: ArchPreference,
	maxCpus = 0,
): ChooseResult {
	const ranked = rankCandidates(fit, p, archPref, maxCpus);
	let withCap = ranked.filter((c) => candidateHasCapacity(c, p, fit));
	if (!pinned && waitForCapacity && withCap.length > 0) {
		const healthy = withCap.filter(healthyForPlacement);
		if (healthy.length > 0) {
			withCap = healthy;
		} else if (ranked.some(healthyForPlacement)) {
			// Only broken or duplicate-cold-build nodes have capacity right now,
			// while healthy nodes exist: wait briefly for a healthy node to free up
			// instead of immediately jumping onto a broken/duplicate cold build.
			withCap = [];
		}
	}
	if (withCap.length > 0) {
		const primary = withCap[0];
		// A preparing workspace may be waiting on a base build for hours (#10884).
		// Keep it as a fallback, but don't give it locality over runnable work.
		// withCap already respects pins, no-sync locality and resource requirements.
		if (primary.mineState === WorkspaceState.PREPARING) {
			const ready =
				withCap.find(hasReadyWorkspace) ??
				withCap.find(
					(c) => !c.mine && c.warm && !c.broken && !c.duplicateColdBuild && !c.freshenFailed,
				);
			if (ready)
				return {
					chosen: ready,
					why: ready.mine
						? "the session has a ready workspace here"
						: "a warm base is available while the session's workspace is preparing",
				};
		}
		let runnerUp: Candidate | undefined;
		let raceImmediate = false;
		if (!pinned && !primary.mine && !primary.moveFrom) {
			runnerUp = withCap
				.slice(1)
				.find((c) => !c.mine && !c.moveFrom && c.tunnelConnected && !c.duplicateColdBuild);
			if (runnerUp) {
				raceImmediate =
					candidateCost(runnerUp, p, archPref, maxCpus) -
						candidateCost(primary, p, archPref, maxCpus) <=
					RACE_COST_MARGIN;
			}
		}
		return { chosen: primary, runnerUp, raceImmediate, why };
	}
	if (!pinned && waitForCapacity) return everyNodeBusy(ranked, p, fit);
	// Even on a single fit node (pinned) or a detached run (!waitForCapacity),
	// a run whose new workspace a node lacks room for for long (its disk, its
	// memory/swap, or its cladefs daemon's host memory, bucket or answers) does
	// not go there to wait out the queue limit: it goes to one that only lacks
	// room for now (e.g. CPU pressure), or, if every fit node lacks it, waits at
	// the controller until any frees up. Nor does it go to a node whose next
	// room is kept for another run: that node's own queue knows nothing of runs
	// waiting at the controller, and would give it the room.
	const forkable = ranked.filter(
		(c) =>
			(!waitForCapacity || c.tunnelConnected) && !c.keptFor && !candidateLacksRoomToFork(c, p, fit),
	);
	if (forkable.length === 0) return everyNodeBusy(ranked, p, fit);
	return { chosen: forkable[0], why };
}

// CI backs off independently of the worker queue. Remember a memory wait
// across attempts so repeated small launches cannot consume every opening
// on a worker a job fits (#18925, #18973). Never reserve for offline or
// impossible placements. Expire abandoned attempts even if cancellation
// bypasses normal retry cleanup.
export class CIMemoryQueue {
	private waits = new Map<
		string,
		{ node: string; since: number; last: number; bytes: bigint; sessionId: string }
	>();
	constructor(private readonly priorityOf: (sessionId: string) => number = () => 0) {}
	forget(id: string) {
		this.waits.delete(id);
	}

	select(id: string, now: number, fit: Candidate[], p?: Placement, sessionId = "") {
		for (const [key, w] of this.waits) {
			// Longer than the controller's two-minute maximum retry backoff.
			if (now - w.last > 3 * 60_000) this.forget(key);
		}
		// Reserve only one worker, preferring the smallest that can actually
		// admit this request. Leave larger workers free for less flexible jobs.
		// Keep the target stable across retries, even as available memory changes.
		const prev = this.waits.get(id);
		const targets = fit.filter(
			(c) =>
				c.tunnelConnected &&
				!c.mine &&
				c.ram > 0n &&
				candidateMemoryNeed(c, p) > 0n &&
				candidateCouldFit(c, p, fit),
		);
		const target =
			targets.find((c) => c.view.node.id === prev?.node) ??
			targets.sort((a, b) => Number(a.ram - b.ram) || a.host.localeCompare(b.host))[0];
		if (target && (prev || candidateMemoryShort(target, p, fit))) {
			this.waits.set(id, {
				node: target.view.node.id,
				bytes: candidateMemoryNeed(target, p),
				since: prev?.since ?? now,
				last: now,
				sessionId,
			});
		} else this.forget(id);

		// Order waiting CI jobs by their asking session's live priority (#20245):
		// a higher-priority waiting job reserves its node immediately against
		// lower-priority jobs; equal-priority jobs keep the 5-minute FIFO
		// starvation guard; lower-priority jobs never block higher-priority ones.
		const myPriority = this.priorityOf(sessionId);
		const owners = new Map<
			string,
			{ id: string; bytes: bigint; priority: number; since: number }
		>();
		for (const [key, w] of this.waits) {
			const wPriority = this.priorityOf(w.sessionId);
			if (wPriority < myPriority) continue;
			if (wPriority === myPriority && now - w.since < 5 * 60_000) continue;
			const cur = owners.get(w.node);
			if (!cur || wPriority > cur.priority || (wPriority === cur.priority && w.since < cur.since)) {
				owners.set(w.node, { id: key, bytes: w.bytes, priority: wPriority, since: w.since });
			}
		}
		const reasons: string[] = [];
		const available = fit.filter((c) => {
			const owner = owners.get(c.view.node.id);
			if (!owner || owner.id === id) return true;
			const need = candidateMemoryNeed(c, p);
			if (need > 0n && candidateMemoryRoom(c) >= owner.bytes + need) return true;
			reasons.push(
				owner.priority > myPriority
					? `${c.host}: reserving memory for waiting CI job ${owner.id} (priority ${owner.priority})`
					: `${c.host}: reserving memory for waiting CI job ${owner.id}`,
			);
			return false;
		});
		return { available, reasons };
	}
}
export interface CIPlacementWait {
	queue: CIMemoryQueue;
	jobId: string;
	now: number;
	/** True for cron-triggered background workflows (`event === "schedule"`). */
	scheduled?: boolean;
	/** Asking session whose live priority this CI job inherits ("" for scheduled/webhook CI). */
	sessionId?: string;
	/**
	 * Upper bound on default VM vCPUs when the job did not request an explicit
	 * vmCpus (e.g. 16 for scheduled or multi-job matrix CI on 48-CPU hosts so
	 * parallel shards don't each spawn 48 workers and thrash the node, #20846).
	 */
	maxDefaultVmCpus?: number;
}

/** Share of host CPUs reserved for interactive work and system daemons against scheduled CI (#20846). */
export const SCHEDULED_CI_CPU_HEADROOM_FRAC = 0.25;

/** vCPUs this CI job will occupy on candidate c. */
export function ciJobVcpus(c: Candidate, p?: Placement, ci?: CIPlacementWait): number {
	if (c.cpus <= 0) return 0;
	if ((p?.vmCpus ?? 0) > 0) return Math.min(p!.vmCpus, c.cpus);
	if ((ci?.maxDefaultVmCpus ?? 0) > 0) return Math.min(ci!.maxDefaultVmCpus!, c.cpus);
	return c.cpus;
}

/**
 * Prevents CI job bursts (such as 20-shard nightly madsim-soak matrices) from
 * oversubscribing a high-RAM node's CPUs before reactive CPU PSI holds kick in
 * (#20846). Scheduled CI keeps 25% of host CPUs free for interactive headroom
 * (allowing one solo job on an idle node so 16-CPU peers like ubu1 can run a
 * single shard); non-scheduled CI caps at 100% of physical CPUs (allowing an
 * unbounded solo PR job on a lightly loaded node under 50% committed).
 */
function filterCICpuCapacity(
	available: Candidate[],
	p: Placement | undefined,
	ci: CIPlacementWait,
): { available: Candidate[]; reasons: string[] } {
	const kept: Candidate[] = [];
	const reasons: string[] = [];
	for (const c of available) {
		if (c.cpus <= 0 || c.committedCpus === undefined) {
			kept.push(c);
			continue;
		}
		const committed = c.committedCpus;
		const need = ciJobVcpus(c, p, ci);
		if (need <= 0) {
			kept.push(c);
			continue;
		}
		if (ci.scheduled) {
			const budget = Math.floor(c.cpus * (1 - SCHEDULED_CI_CPU_HEADROOM_FRAC));
			if (committed + need <= budget || (committed < 1 && need <= c.cpus)) {
				kept.push(c);
				continue;
			}
			const capLabel = budget > 0 ? budget : c.cpus;
			reasons.push(
				`${c.host}: reserving CPU headroom from scheduled CI (${Math.round(committed)}/${capLabel} CPUs committed, needs ${need})`,
			);
			continue;
		}
		const unboundedFullHost =
			(p?.vmCpus ?? 0) === 0 && !(ci.maxDefaultVmCpus && ci.maxDefaultVmCpus < c.cpus);
		if (committed + need <= c.cpus || (unboundedFullHost && committed < c.cpus * 0.5)) {
			kept.push(c);
			continue;
		}
		reasons.push(
			`${c.host}: CPU capacity committed for CI (${Math.round(committed)}/${c.cpus} CPUs committed, needs ${need})`,
		);
	}
	return { available: kept, reasons };
}

/**
 * Minimum usable RAM kept free on at least one eligible node when admitting
 * cron-triggered (`event === "schedule"`) background CI jobs so multi-hour
 * nightly workflows cannot pack every node to 0 B free and starve interactive
 * runs or urgent PR checks (#19101, #19191). Each node also keeps at least 25%
 * of its own RAM free from scheduled CI (no fixed cap) so large nodes like
 * 168 GiB workers absorb post-launch VM RSS growth without overbooking.
 */
export const SCHEDULED_CI_INTERACTIVE_HEADROOM_MAX = 12n << 30n;
const SCHEDULED_CI_INTERACTIVE_HEADROOM_FRAC = 0.25;

function scheduledNodeHeadroom(ram: bigint): bigint {
	if (ram <= 0n) return 0n;
	return BigInt(Math.floor(Number(ram) * SCHEDULED_CI_INTERACTIVE_HEADROOM_FRAC));
}

function scheduledClusterHeadroom(allFit: Candidate[]): bigint {
	let maxRam = 0n;
	for (const c of allFit) {
		if (c.ram > maxRam) maxRam = c.ram;
	}
	const frac = scheduledNodeHeadroom(maxRam);
	if (frac <= 0n) return 0n;
	return frac < SCHEDULED_CI_INTERACTIVE_HEADROOM_MAX
		? frac
		: SCHEDULED_CI_INTERACTIVE_HEADROOM_MAX;
}

function nodePreservesInteractiveHeadroom(c: Candidate, room: bigint, headroom: bigint): boolean {
	return c.tunnelConnected && !candidateHolds(c) && c.parked === 0 && room >= headroom;
}

function filterScheduledInteractiveHeadroom(
	available: Candidate[],
	allFit: Candidate[],
	p: Placement | undefined,
): { available: Candidate[]; reasons: string[] } {
	const clusterHeadroom = scheduledClusterHeadroom(allFit);
	if (clusterHeadroom <= 0n) return { available, reasons: [] };

	const kept: Candidate[] = [];
	const reasons: string[] = [];
	for (const c of available) {
		const need = candidateMemoryNeed(c, p);
		const roomAfter = candidateMemoryRoom(c) - need;
		// Every node keeps at least 25% of its own RAM free from scheduled CI so
		// post-launch VM RSS growth cannot overbook the host (#19191). On VM nodes
		// in a multi-node cluster, floor that at one default interactive VM slot
		// (4 GiB) so scheduled jobs cannot spill onto an 8 GiB sibling like ubu2
		// and consume its only interactive VM slot; single-node clusters keep 25%.
		const isVMNode = c.view.hb?.resources?.runtimes.includes("vm") ?? false;
		let nodeHeadroom = scheduledNodeHeadroom(c.ram);
		if (allFit.length > 1 && isVMNode && nodeHeadroom < DEFAULT_VM_MEMORY_ESTIMATE_BYTES) {
			nodeHeadroom = DEFAULT_VM_MEMORY_ESTIMATE_BYTES;
		}
		const anotherHasClusterHeadroom = allFit.some(
			(other) =>
				other !== c &&
				nodePreservesInteractiveHeadroom(other, candidateMemoryRoom(other), clusterHeadroom),
		);
		// When no other node holds the cluster interactive floor, this node holds that too.
		const requiredHeadroom =
			anotherHasClusterHeadroom || nodeHeadroom >= clusterHeadroom ? nodeHeadroom : clusterHeadroom;
		if (nodePreservesInteractiveHeadroom(c, roomAfter, requiredHeadroom)) {
			kept.push(c);
			continue;
		}
		// Never deadlock a tiny solo-node cluster when an oversized scheduled job
		// cannot fit alongside the headroom even on an idle node.
		if (allFit.length === 1 && c.running === 0 && c.ram > 0n && c.ram < need + requiredHeadroom) {
			kept.push(c);
			continue;
		}
		reasons.push(
			`${c.host}: reserving ${formatMemBytes(requiredHeadroom)} interactive headroom from scheduled CI`,
		);
	}
	return { available: kept, reasons };
}

export function chooseCandidate(
	cs: Candidate[],
	p: Placement | undefined,
	hosts: string[],
	syncs: boolean,
	opts?: { waitForCapacity?: boolean; requiredCapability?: string; ciWait?: CIPlacementWait },
): ChooseResult {
	const waitForCapacity = Boolean(opts?.waitForCapacity);
	const reqCap = opts?.requiredCapability;
	let scope = cs;
	if (p?.node) {
		scope = cs.filter((c) => c.host === p.node);
		if (scope.length === 0) {
			return {
				why: "",
				err: hotbedError(ErrorCode.InvalidArgs, `no node is called ${p.node}`).withSuggestion(
					"hotbed nodes lists the nodes; prefer leaving --node unset so the controller picks",
				),
			};
		}
	}
	const fits = (c: Candidate) => candidateUnfit(c, p, hosts, reqCap) === "";
	const allFit = scope.filter(fits);
	const archPref = preferredArchFor(allFit, p);
	const maxCpus = maxFitCpus(allFit);
	const heldOrMovable = scope.filter((c) => c.mine !== "" || Boolean(c.moveFrom));
	if (!syncs && heldOrMovable.length > 0) {
		const fit = heldOrMovable.filter(fits);
		if (fit.length > 0) {
			return pickFromFit(
				fit,
				p,
				"the run syncs no checkout, so it keeps the session's workspace",
				Boolean(p?.node) || fit.length <= 1,
				waitForCapacity,
				archPref,
				maxCpus,
			);
		}
		const away = heldOrMovable.filter((c) => !c.view.online && fitsOnline(c, p, hosts, reqCap));
		if (away.length > 0) {
			return { why: "", err: refusal(away, p, hosts, true, reqCap) };
		}
	}
	if (allFit.length === 0) {
		opts?.ciWait?.queue.forget(opts.ciWait.jobId);
		return { why: "", err: refusal(scope, p, hosts, false, reqCap) };
	}
	const ci = opts?.ciWait;
	const { available: queuedAvailable, reasons: queueReasons } = ci
		? ci.queue.select(ci.jobId, ci.now, allFit, p, ci.sessionId ?? "")
		: { available: allFit, reasons: [] };
	if (!queuedAvailable.length)
		return {
			allBusy: true,
			why: "",
			busyHosts: allFit.map((c) => c.host),
			busyReasons: queueReasons,
		};
	let available = queuedAvailable;
	const reasons = [...queueReasons];
	if (ci?.scheduled) {
		const headroomFiltered = filterScheduledInteractiveHeadroom(queuedAvailable, allFit, p);
		available = headroomFiltered.available;
		reasons.push(...headroomFiltered.reasons);
		if (!available.length) {
			// A scheduled job held back for interactive headroom must not reserve
			// a node in CIMemoryQueue against PR CI jobs.
			ci.queue.forget(ci.jobId);
			return {
				allBusy: true,
				why: "",
				busyHosts: allFit.map((c) => c.host),
				busyReasons: reasons,
			};
		}
	}
	if (ci) {
		const cpuFiltered = filterCICpuCapacity(available, p, ci);
		available = cpuFiltered.available;
		reasons.push(...cpuFiltered.reasons);
		if (!available.length) {
			// A CI job held back for per-node CPU capacity must not hold a memory
			// reservation in CIMemoryQueue against jobs that fit elsewhere.
			ci.queue.forget(ci.jobId);
			return {
				allBusy: true,
				why: "",
				busyHosts: allFit.map((c) => c.host),
				busyReasons: reasons,
			};
		}
	}
	const res = pickFromFit(
		available,
		p,
		p?.node ? "the node asked for" : "the least costly node",
		Boolean(p?.node) || available.length <= 1,
		waitForCapacity,
		archPref,
		maxCpus,
	);
	if (ci && res.chosen) ci.queue.forget(ci.jobId);
	if (res.allBusy) {
		const unfitReasons = scope
			.filter((c) => !allFit.includes(c))
			.map((c) => candidateUnfit(c, p, hosts, reqCap))
			.filter(Boolean);
		unfitReasons.push(...reasons);
		if (unfitReasons.length > 0) {
			res.busyReasons = [...(res.busyReasons ?? []), ...unfitReasons];
		}
	}
	return res;
}

export function buildPlacementDecision(
	cs: Candidate[],
	p: Placement | undefined,
	hosts: string[],
	chosen: Candidate | undefined,
	why: string,
	err: HotbedError | undefined,
	opts?: { noSync?: boolean; throwaway?: boolean; requiredCapability?: string },
): PlacementDecision {
	const reqCap = opts?.requiredCapability;
	const fitForDecision = cs.filter(
		(c) => (!p?.node || c.host === p.node) && candidateUnfit(c, p, hosts, reqCap) === "",
	);
	markSessionFragmentation(fitForDecision);
	const archPref = preferredArchFor(fitForDecision, p);
	const maxCpus = maxFitCpus(fitForDecision);
	const d = create(PlacementDecisionSchema, {
		nodeId: err ? "" : (chosen?.view.node.id ?? ""),
		hostname: err ? "" : (chosen?.host ?? ""),
		reason: err ? err.message : why,
		candidates: [],
		request: p ? clone(PlacementSchema, p) : create(PlacementSchema),
		noSync: Boolean(opts?.noSync),
		throwaway: Boolean(opts?.throwaway),
	});
	for (const c of cs) {
		const unfit =
			p?.node && c.host !== p.node
				? `the run asked for ${p.node} (--node)`
				: candidateUnfit(c, p, hosts, reqCap);
		const pc = create(PlacementCandidateSchema, {
			nodeId: c.view.node.id,
			hostname: c.host,
			mine: c.mine !== "",
			chosen: !err && c.view.node.id === d.nodeId,
			unfit,
		});
		if (!unfit) {
			pc.parts = candidateParts(c, p, archPref, maxCpus);
			pc.cost = candidateCost(c, p, archPref, maxCpus);
		}
		d.candidates.push(pc);
	}
	return d;
}

export interface MigrationTargetOptions {
	sourceNodeId: string;
	runtime: string;
	arch: string;
	os?: string;
	cpuVendor?: string;
	cpuFingerprint?: string;
	/**
	 * Optional source portable template fingerprint used only during preflight
	 * (before PrepareWorkspaceMigration inspects the live VM's exact machined
	 * cpu_fingerprint): a target matches preflight if it matches either the
	 * source's raw host fingerprint or its portable template fingerprint.
	 */
	cpuTemplateFingerprint?: string;
	live: boolean;
	residentBytes?: bigint;
	diskBytes?: bigint;
	targetNode?: string;
	/**
	 * Capabilities the workspace's commands need of the node they move to,
	 * beyond moving it: "output-filter" for a command run with a filter,
	 * which an older worker would drop (capabilitiesCommandsNeed).
	 */
	requiredCapabilities?: string[];
}

/**
 * Returns the portable machined CPU fingerprint a Linux worker supports when
 * it advertises a canonical cpuTemplate (matching machined's cpu_template.rs):
 *   - amd64: "linux-x86_64:vendor_id=<cpuVendor>:template=<cpuTemplate>"
 *   - arm64: "linux-aarch64:template=<cpuTemplate>"
 */
export function nodeTemplateFingerprint(res?: {
	os?: string;
	arch?: string;
	cpuVendor?: string;
	cpuTemplate?: string;
}): string {
	const tpl = res?.cpuTemplate ?? "";
	if (!tpl) return "";
	if (res?.os && res.os !== "linux") return "";
	if (res?.arch === "amd64") {
		const vendor = res.cpuVendor ?? "";
		return vendor ? `linux-x86_64:vendor_id=${vendor}:template=${tpl}` : "";
	}
	if (res?.arch === "arm64") {
		return `linux-aarch64:template=${tpl}`;
	}
	return "";
}

export function migrationTargetUnfit(nv: ReadonlyNodeView, opts: MigrationTargetOptions): string {
	const host = nv.node.hostname || nv.node.id;
	if (nv.node.id === opts.sourceNodeId) {
		return `${host} is the source node`;
	}
	if (!nv.online || !nv.hb) {
		return `${host} is offline`;
	}
	if (nv.tunnelConnected === false) {
		return `${host}'s controller tunnel is disconnected`;
	}
	if (nv.node.draining) {
		return nv.node.drainReason
			? `${host} is draining (${nv.node.drainReason})`
			: `${host} is draining`;
	}
	const named = (opts.targetNode ?? "").trim();
	if (nv.node.reserved && named !== nv.node.hostname && named !== nv.node.id) {
		return `${host} takes only the workspaces sent to it by name (--to ${host})`;
	}
	const mismatch = nv.hb.cladefsStore?.mismatch ?? "";
	if (mismatch) {
		return `${host} is not on the cluster's cladefs bucket: ${mismatch}`;
	}
	const res = nv.hb.resources;
	const wantRuntime = opts.runtime || "vm";
	const runtimes: string[] = (res?.runtimes ?? []).filter((r) => r === "vm" || r === "cladefs");
	if (!runtimes.includes(wantRuntime)) {
		return `${host} offers ${runtimes.join("/") || "no"} runtime, not ${wantRuntime}`;
	}
	const nodeArch = res?.arch ?? "";
	if (opts.arch && nodeArch !== opts.arch) {
		return `${host} is ${nodeArch || "unknown"}, not ${opts.arch}`;
	}
	if (opts.os) {
		const nodeOS = res?.os ?? "";
		if (nodeOS && nodeOS !== opts.os) {
			return `${host} runs ${nodeOS}, not ${opts.os}`;
		}
	}
	const caps = res?.capabilities ?? [];
	if (!caps.includes(opts.live ? "move-running" : "move")) {
		return `${host} does not support workspace migration yet (worker upgrade pending)`;
	}
	if (!nv.hb.cladefsIncarnation) {
		return `${host} does not say that its cladefsd runs`;
	}
	for (const cap of opts.requiredCapabilities ?? []) {
		if (!caps.includes(cap)) {
			return `${host} does not support ${cap}, which the workspace's commands need, yet (worker upgrade pending)`;
		}
	}
	if (opts.live && opts.cpuFingerprint) {
		const targetRawFp = res?.cpuFingerprint ?? "";
		const targetTplFp = nodeTemplateFingerprint(res);
		const wantFp = opts.cpuFingerprint;
		if (wantFp.includes(":template=")) {
			if (targetTplFp) {
				if (targetTplFp !== wantFp) {
					return `${host} supports CPU template ${targetTplFp}, incompatible with ${wantFp}`;
				}
			} else if (targetRawFp) {
				return `${host} has no portable CPU template compatible with ${wantFp}`;
			}
		} else if (targetRawFp && targetRawFp !== wantFp) {
			const preflightTemplateMatch =
				opts.cpuTemplateFingerprint !== undefined &&
				opts.cpuTemplateFingerprint !== "" &&
				targetTplFp === opts.cpuTemplateFingerprint;
			if (!preflightTemplateMatch) {
				return `${host} has CPU fingerprint ${targetRawFp}, incompatible with ${wantFp}`;
			}
		}
	}
	if (opts.live && opts.cpuVendor) {
		const targetVendor = res?.cpuVendor ?? "";
		if (targetVendor && targetVendor !== opts.cpuVendor) {
			return `${host} has CPU vendor ${targetVendor}, not ${opts.cpuVendor}`;
		}
	}
	const ram = res?.memoryBytes ?? 0n;
	const resident = opts.residentBytes ?? 0n;
	if (opts.live && resident > 0n && ram > 0n && ram < resident) {
		return `${host} has ${ram} bytes of RAM, less than the ${resident} bytes resident in the VM`;
	}
	const diskNeed = opts.diskBytes ?? 0n;
	const hardHold = nv.hb.admission?.signals.find(
		(s) =>
			s.holding && (s.name === "cladefsd" || s.name === "disk-free" || s.name === "cladefs-disk"),
	);
	if (hardHold) {
		return `${host} is holding on ${hardHold.name}${hardHold.detail ? `: ${hardHold.detail}` : ""}`;
	}
	const diskFree = nv.hb.disk?.freeBytes ?? 0n;
	if (diskNeed > 0n && diskFree > 0n && diskFree < diskNeed) {
		return `${host} has ${diskFree} bytes of free disk, less than the ${diskNeed} bytes needed`;
	}
	return "";
}

function migrationTargetScore(nv: ReadonlyNodeView, opts: MigrationTargetOptions): number {
	const res = nv.hb?.resources;
	const cpus = Math.max(res?.cpus ?? 1, 1);
	const cpuBusy = nv.hb?.usage?.cpuBusy ?? 0;
	const running = nv.commands.filter((c) => c.state === CommandState.RUNNING).length;
	let score = cpuBusy + running / cpus;
	if (nv.hb?.admission?.holding) score += HOLDING_COST;
	const ram = res?.memoryBytes ?? 0n;
	const used = nv.hb?.usage?.memoryUsedBytes ?? 0n;
	const reserved = nv.hb?.reservedMemoryBytes ?? 0n;
	const free = ram - (used > reserved ? used : reserved);
	if ((opts.residentBytes ?? 0n) > 0n && free < (opts.residentBytes ?? 0n)) {
		score += FULL_COST;
	}
	const diskNeed = opts.diskBytes ?? 0n;
	if (diskNeed > 0n && nv.hb?.diskRoomBytes !== undefined && nv.hb.diskRoomBytes < diskNeed) {
		score += FULL_COST;
	}
	return score;
}

export function chooseMigrationTarget<T extends ReadonlyNodeView>(
	views: readonly T[],
	opts: MigrationTargetOptions,
): T {
	const wantTarget = (opts.targetNode ?? "").trim();
	if (wantTarget) {
		const match = views.find((v) => v.node.hostname === wantTarget || v.node.id === wantTarget);
		if (!match) {
			throw hotbedError(ErrorCode.NotFound, `no node is called ${wantTarget}`).withSuggestion(
				"hotbed nodes lists the available nodes",
			);
		}
		if (match.node.id === opts.sourceNodeId) {
			throw hotbedError(
				ErrorCode.InvalidArgs,
				`workspace is already on ${match.node.hostname}`,
			).withSuggestion(
				"pass a different target node with --to, or omit --to to let the controller pick",
			);
		}
		const unfit = migrationTargetUnfit(match, opts);
		if (unfit) {
			throw hotbedError(
				ErrorCode.Conflict,
				`cannot migrate to ${match.node.hostname}: ${unfit}`,
			).withSuggestion(
				"pick another compatible node with --to, or bring one online (hotbed nodes)",
			);
		}
		return match;
	}

	const others = views.filter((v) => v.node.id !== opts.sourceNodeId);
	if (others.length === 0) {
		throw hotbedError(
			ErrorCode.Conflict,
			"no other node in the cluster can receive migrated workspaces",
		).withSuggestion("bring another compatible node online before migrating or draining");
	}
	const fit: T[] = [];
	const reasons: string[] = [];
	for (const nv of others) {
		const unfit = migrationTargetUnfit(nv, opts);
		if (!unfit) {
			fit.push(nv);
		} else {
			reasons.push(unfit);
		}
	}
	if (fit.length === 0) {
		throw hotbedError(
			ErrorCode.Conflict,
			`no compatible node can receive this workspace: ${reasons.join("; ")}`,
		).withSuggestion(
			"ensure another compatible, non-draining node is online and upgraded (hotbed nodes)",
		);
	}
	fit.sort((a, b) => {
		const sa = migrationTargetScore(a, opts);
		const sb = migrationTargetScore(b, opts);
		if (sa !== sb) return sa < sb ? -1 : 1;
		return a.node.hostname.localeCompare(b.node.hostname);
	});
	return fit[0];
}
