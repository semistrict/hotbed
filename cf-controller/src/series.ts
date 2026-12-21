import { create } from "@bufbuild/protobuf";
import {
	LoadSampleSchema,
	NodeHourSchema,
	NodeHoursSchema,
	SampleSchema,
	SamplesSchema,
	type LoadSample,
	type NodeHours,
	type Samples,
} from "./gen/hotbed/v1/hotbed_pb.ts";
import type { SampleRow } from "./store/fleet.ts";

/**
 * The cockpit's charts of the workers' heartbeat samples. Each node's part is
 * built from its own samples alone (nodeSeries), in its WorkerDO where those
 * samples live, and the parts are summed into the cluster's (combineSeries):
 * the controller never handles a day of every node's samples.
 */

/** How often a worker reports a heartbeat sample. */
export const SAMPLE_SECONDS = 5;
/** How far back the live charts reach. */
export const LIVE_WINDOW_MS = 15 * 60_000;

export function hourOf(ms: number): number {
	return Math.floor(ms / 3_600_000) * 3_600_000;
}

/** The 24 hours the hourly charts show, oldest first, ending with the current one. */
export function dayHours(nowMs: number): number[] {
	const cur = hourOf(nowMs);
	const out: number[] = [];
	for (let i = 0; i < 24; i++) {
		out.push(cur - (23 - i) * 3_600_000);
	}
	return out;
}

/** What the object store and peers moved: counter deltas summed. */
export interface R2Totals {
	up: number;
	down: number;
	puts: number;
	gets: number;
	fails: number;
	waitNs: number;
	// Parts got from the owning peer instead of R2, and served to peers,
	// and their bytes.
	peerGiven: number;
	peerServed: number;
	peerGivenBytes: number;
	peerServedBytes: number;
}

function zeroR2Totals(): R2Totals {
	return {
		up: 0,
		down: 0,
		puts: 0,
		gets: 0,
		fails: 0,
		waitNs: 0,
		peerGiven: 0,
		peerServed: 0,
		peerGivenBytes: 0,
		peerServedBytes: 0,
	};
}

function addR2Totals(into: R2Totals, d: R2Totals): void {
	into.up += d.up;
	into.down += d.down;
	into.puts += d.puts;
	into.gets += d.gets;
	into.fails += d.fails;
	into.waitNs += d.waitNs;
	into.peerGiven += d.peerGiven;
	into.peerServed += d.peerServed;
	into.peerGivenBytes += d.peerGivenBytes;
	into.peerServedBytes += d.peerServedBytes;
}

type NodeSample = Omit<SampleRow, "node">;

function hasObjectStoreCounters(s: NodeSample): boolean {
	return (
		s.r2Up > 0 ||
		s.r2Down > 0 ||
		s.r2Puts > 0 ||
		s.r2Gets > 0 ||
		s.r2Fails > 0 ||
		s.r2WaitNs > 0 ||
		s.peerGiven > 0 ||
		s.peerServed > 0 ||
		s.peerGivenBytes > 0 ||
		s.peerServedBytes > 0
	);
}

/** A counter's growth; one that went back (its daemon restarted) counts from zero. */
function counterDelta(curr: number, prev: number): number {
	return curr >= prev ? curr - prev : curr;
}

/** One live chart point: a sample, its counters as rates. */
export interface LivePoint {
	t: number;
	cpuBusy: number;
	memoryUsed: number;
	memoryPressure: number;
	cpuPressure: number;
	holding: boolean;
	uploadBytesPerSec: number;
	downloadBytesPerSec: number;
	commitWaitMsPerSec: number;
	peerPartsGivenPerSec: number;
	peerPartsServedPerSec: number;
	r2GetsPerSec: number;
	peerGivenBytesPerSec: number;
	peerServedBytesPerSec: number;
}

/** One node's sums over an hour of its samples. */
export interface HourAcc {
	hour: number;
	cpu: number;
	mem: number;
	held: number;
	n: number;
	r2Up: number;
	r2Down: number;
}

/**
 * One node's part of the charts, as plain data (it crosses Workers RPC from
 * the node's WorkerDO).
 */
export interface NodeSeries {
	/** Its samples in the live window, as chart points. */
	live: LivePoint[];
	/** Its load in each SAMPLE_SECONDS bucket of the live window: the bucket's last sample. */
	load: Array<{ t: number; running: number; queued: number; parked: number }>;
	/** Its hourly sums, oldest first. */
	hours: HourAcc[];
	/** What its object store and peers moved over all its samples. */
	r2: R2Totals;
	/** The OOM kills its samples count, across daemon restarts. */
	oom: number;
}

/** Pre-aggregated summary of one contiguous calendar hour of samples. */
export interface HourBlock {
	hour: number;
	start: number;
	end: number;
	cpu: number;
	mem: number;
	held: number;
	n: number;
	/** Object-store deltas strictly between samples inside this hour block. */
	internalR2Up: number;
	internalR2Down: number;
	internalR2: R2Totals;
	firstR2: NodeSample | undefined;
	lastR2: NodeSample | undefined;
	firstOom: number;
	lastOom: number;
	/** OOM counter deltas strictly between samples inside this hour block. */
	internalOomDelta: number;
}

function addSampleR2Delta(
	into: R2Totals,
	s: NodeSample,
	prev: NodeSample,
): { up: number; down: number } {
	const dUp = counterDelta(s.r2Up, prev.r2Up);
	const dDown = counterDelta(s.r2Down, prev.r2Down);
	into.up += dUp;
	into.down += dDown;
	into.puts += counterDelta(s.r2Puts, prev.r2Puts);
	into.gets += counterDelta(s.r2Gets, prev.r2Gets);
	into.fails += counterDelta(s.r2Fails, prev.r2Fails);
	into.waitNs += counterDelta(s.r2WaitNs, prev.r2WaitNs);
	into.peerGiven += counterDelta(s.peerGiven, prev.peerGiven);
	into.peerServed += counterDelta(s.peerServed, prev.peerServed);
	into.peerGivenBytes += counterDelta(s.peerGivenBytes, prev.peerGivenBytes);
	into.peerServedBytes += counterDelta(s.peerServedBytes, prev.peerServedBytes);
	return { up: dUp, down: dDown };
}

/** Appends a monotonically-ordered sample at `index` into `blocks` in O(1). */
export function appendSampleToHourBlocks(blocks: HourBlock[], s: NodeSample, index: number): void {
	const h = hourOf(s.t);
	const last = blocks.length > 0 ? blocks[blocks.length - 1] : undefined;
	if (last !== undefined && last.hour === h && last.end === index) {
		last.end = index + 1;
		last.cpu += s.cpu;
		last.mem += s.memory;
		if (s.holding) last.held++;
		last.n++;
		if (hasObjectStoreCounters(s)) {
			if (last.lastR2 !== undefined && s.t > last.lastR2.t) {
				const { up, down } = addSampleR2Delta(last.internalR2, s, last.lastR2);
				last.internalR2Up += up;
				last.internalR2Down += down;
			}
			if (last.firstR2 === undefined) last.firstR2 = s;
			last.lastR2 = s;
		}
		last.internalOomDelta += counterDelta(s.oom, last.lastOom);
		last.lastOom = s.oom;
		return;
	}
	const hasR2 = hasObjectStoreCounters(s);
	blocks.push({
		hour: h,
		start: index,
		end: index + 1,
		cpu: s.cpu,
		mem: s.memory,
		held: s.holding ? 1 : 0,
		n: 1,
		internalR2Up: 0,
		internalR2Down: 0,
		internalR2: zeroR2Totals(),
		firstR2: hasR2 ? s : undefined,
		lastR2: hasR2 ? s : undefined,
		firstOom: s.oom,
		lastOom: s.oom,
		internalOomDelta: 0,
	});
}

/** Builds per-hour summaries for `samples[startIdx..]`. */
export function buildHourBlocks(samples: readonly NodeSample[], startIdx = 0): HourBlock[] {
	const blocks: HourBlock[] = [];
	for (let i = startIdx; i < samples.length; i++) {
		appendSampleToHourBlocks(blocks, samples[i]!, i);
	}
	return blocks;
}

/** Drops leading hour blocks whose samples all precede `head`. */
export function dropHourBlocksBefore(blocks: HourBlock[], head: number): void {
	let drop = 0;
	while (drop < blocks.length && blocks[drop]!.end <= head) drop++;
	if (drop > 0) blocks.splice(0, drop);
}

function firstAtOrAfter(samples: readonly NodeSample[], t: number, lo: number): number {
	let hi = samples.length;
	while (lo < hi) {
		const mid = (lo + hi) >>> 1;
		if (samples[mid]!.t < t) lo = mid + 1;
		else hi = mid;
	}
	return lo;
}

/**
 * Builds the exact same NodeSeries as `nodeSeries(samples, nowMs, startIdx)`
 * using pre-aggregated per-hour blocks so interior full hours (up to 23h of 5s
 * samples) are merged in O(1) each instead of re-scanned on every cockpit poll.
 */
export function nodeSeriesFromBlocks(
	samples: readonly NodeSample[],
	blocks: readonly HourBlock[],
	nowMs: number,
	startIdx = 0,
): NodeSeries {
	const hours: HourAcc[] = [];
	const r2 = zeroR2Totals();
	let prevR2: NodeSample | undefined;
	let hasOom = false;
	let lastOom = 0;
	let oomTotal = 0;

	let firstBlockIdx = 0;
	while (firstBlockIdx < blocks.length && blocks[firstBlockIdx]!.end <= startIdx) {
		firstBlockIdx++;
	}

	for (let bi = firstBlockIdx; bi < blocks.length; bi++) {
		const b = blocks[bi]!;
		if (b.start < startIdx) {
			const acc: HourAcc = { hour: b.hour, cpu: 0, mem: 0, held: 0, n: 0, r2Up: 0, r2Down: 0 };
			for (let i = startIdx; i < b.end; i++) {
				const s = samples[i]!;
				if (hasObjectStoreCounters(s)) {
					if (prevR2 !== undefined && s.t > prevR2.t) {
						const { up, down } = addSampleR2Delta(r2, s, prevR2);
						acc.r2Up += up;
						acc.r2Down += down;
					}
					prevR2 = s;
				}
				acc.cpu += s.cpu;
				acc.mem += s.memory;
				if (s.holding) acc.held++;
				acc.n++;
				if (!hasOom) {
					hasOom = true;
					lastOom = s.oom;
				} else {
					oomTotal += counterDelta(s.oom, lastOom);
					lastOom = s.oom;
				}
			}
			if (acc.n > 0) hours.push(acc);
			continue;
		}

		let crossUp = 0;
		let crossDown = 0;
		if (b.firstR2 !== undefined) {
			if (prevR2 !== undefined && b.firstR2.t > prevR2.t) {
				const { up, down } = addSampleR2Delta(r2, b.firstR2, prevR2);
				crossUp = up;
				crossDown = down;
			}
			addR2Totals(r2, b.internalR2);
			prevR2 = b.lastR2;
		}
		if (!hasOom) {
			hasOom = true;
			oomTotal = b.internalOomDelta;
			lastOom = b.lastOom;
		} else {
			oomTotal += counterDelta(b.firstOom, lastOom) + b.internalOomDelta;
			lastOom = b.lastOom;
		}
		hours.push({
			hour: b.hour,
			cpu: b.cpu,
			mem: b.mem,
			held: b.held,
			n: b.n,
			r2Up: crossUp + b.internalR2Up,
			r2Down: crossDown + b.internalR2Down,
		});
	}

	const since = nowMs - LIVE_WINDOW_MS;
	const liveStart = firstAtOrAfter(samples, since, startIdx);
	let livePrevR2: NodeSample | undefined;
	if (liveStart > startIdx) {
		for (let bi = blocks.length - 1; bi >= firstBlockIdx; bi--) {
			const b = blocks[bi]!;
			if (b.start >= liveStart) continue;
			if (b.end <= liveStart) {
				if (b.start >= startIdx) {
					if (b.lastR2 !== undefined) {
						livePrevR2 = b.lastR2;
						break;
					}
					continue;
				}
				for (let i = b.end - 1; i >= startIdx; i--) {
					if (hasObjectStoreCounters(samples[i]!)) {
						livePrevR2 = samples[i]!;
						break;
					}
				}
				break;
			}
			const floor = Math.max(startIdx, b.start);
			for (let i = liveStart - 1; i >= floor; i--) {
				if (hasObjectStoreCounters(samples[i]!)) {
					livePrevR2 = samples[i]!;
					break;
				}
			}
			if (livePrevR2 !== undefined || floor === startIdx) break;
		}
	}

	const live: LivePoint[] = [];
	const loadByBucket = new Map<number, { running: number; queued: number; parked: number }>();
	for (let i = liveStart; i < samples.length; i++) {
		const s = samples[i]!;
		let dUp = 0;
		let dDown = 0;
		let dGets = 0;
		let dWaitNs = 0;
		let dPeerGiven = 0;
		let dPeerServed = 0;
		let dPeerGivenBytes = 0;
		let dPeerServedBytes = 0;
		let dtSec = SAMPLE_SECONDS;
		if (hasObjectStoreCounters(s)) {
			if (livePrevR2 !== undefined && s.t > livePrevR2.t) {
				dtSec = Math.max(1, (s.t - livePrevR2.t) / 1000);
				dUp = counterDelta(s.r2Up, livePrevR2.r2Up);
				dDown = counterDelta(s.r2Down, livePrevR2.r2Down);
				dGets = counterDelta(s.r2Gets, livePrevR2.r2Gets);
				dWaitNs = counterDelta(s.r2WaitNs, livePrevR2.r2WaitNs);
				dPeerGiven = counterDelta(s.peerGiven, livePrevR2.peerGiven);
				dPeerServed = counterDelta(s.peerServed, livePrevR2.peerServed);
				dPeerGivenBytes = counterDelta(s.peerGivenBytes, livePrevR2.peerGivenBytes);
				dPeerServedBytes = counterDelta(s.peerServedBytes, livePrevR2.peerServedBytes);
			}
			livePrevR2 = s;
		}
		live.push({
			t: s.t,
			cpuBusy: s.cpu,
			memoryUsed: s.memory,
			memoryPressure: s.psi,
			cpuPressure: s.cpuPsi,
			holding: s.holding,
			uploadBytesPerSec: dUp / dtSec,
			downloadBytesPerSec: dDown / dtSec,
			commitWaitMsPerSec: dWaitNs / 1e6 / dtSec,
			peerPartsGivenPerSec: dPeerGiven / dtSec,
			peerPartsServedPerSec: dPeerServed / dtSec,
			r2GetsPerSec: dGets / dtSec,
			peerGivenBytesPerSec: dPeerGivenBytes / dtSec,
			peerServedBytesPerSec: dPeerServedBytes / dtSec,
		});
		const bucket = Math.floor(s.t / (SAMPLE_SECONDS * 1000)) * (SAMPLE_SECONDS * 1000);
		loadByBucket.set(bucket, { running: s.running, queued: s.queued, parked: s.parked });
	}

	return {
		live,
		load: [...loadByBucket.entries()].map(([t, c]) => ({ t, ...c })),
		hours,
		r2,
		oom: oomTotal,
	};
}

/**
 * A node's part of the charts, from its samples (sorted by time) starting at
 * `startIdx` (default 0) since a day ago.
 */
export function nodeSeries(
	samples: readonly NodeSample[],
	nowMs: number,
	startIdx = 0,
): NodeSeries {
	const live: LivePoint[] = [];
	const loadByBucket = new Map<number, { running: number; queued: number; parked: number }>();
	const hours = new Map<number, HourAcc>();
	const r2 = zeroR2Totals();
	const since = nowMs - LIVE_WINDOW_MS;
	let prevR2: NodeSample | undefined;
	let firstOom: number | undefined;
	let lastOom: number | undefined;
	let lastHour = -1;
	let lastAcc: HourAcc | undefined;

	for (let i = startIdx; i < samples.length; i++) {
		const s = samples[i]!;
		let dUp = 0;
		let dDown = 0;
		let dGets = 0;
		let dWaitNs = 0;
		let dPeerGiven = 0;
		let dPeerServed = 0;
		let dPeerGivenBytes = 0;
		let dPeerServedBytes = 0;
		let dtSec = SAMPLE_SECONDS;
		if (hasObjectStoreCounters(s)) {
			if (prevR2 !== undefined && s.t > prevR2.t) {
				dtSec = Math.max(1, (s.t - prevR2.t) / 1000);
				dUp = counterDelta(s.r2Up, prevR2.r2Up);
				dDown = counterDelta(s.r2Down, prevR2.r2Down);
				const dPuts = counterDelta(s.r2Puts, prevR2.r2Puts);
				dGets = counterDelta(s.r2Gets, prevR2.r2Gets);
				const dFails = counterDelta(s.r2Fails, prevR2.r2Fails);
				dWaitNs = counterDelta(s.r2WaitNs, prevR2.r2WaitNs);
				dPeerGiven = counterDelta(s.peerGiven, prevR2.peerGiven);
				dPeerServed = counterDelta(s.peerServed, prevR2.peerServed);
				dPeerGivenBytes = counterDelta(s.peerGivenBytes, prevR2.peerGivenBytes);
				dPeerServedBytes = counterDelta(s.peerServedBytes, prevR2.peerServedBytes);
				r2.up += dUp;
				r2.down += dDown;
				r2.puts += dPuts;
				r2.gets += dGets;
				r2.fails += dFails;
				r2.waitNs += dWaitNs;
				r2.peerGiven += dPeerGiven;
				r2.peerServed += dPeerServed;
				r2.peerGivenBytes += dPeerGivenBytes;
				r2.peerServedBytes += dPeerServedBytes;
			}
			prevR2 = s;
		}

		if (s.t >= since) {
			live.push({
				t: s.t,
				cpuBusy: s.cpu,
				memoryUsed: s.memory,
				memoryPressure: s.psi,
				cpuPressure: s.cpuPsi,
				holding: s.holding,
				uploadBytesPerSec: dUp / dtSec,
				downloadBytesPerSec: dDown / dtSec,
				commitWaitMsPerSec: dWaitNs / 1e6 / dtSec,
				peerPartsGivenPerSec: dPeerGiven / dtSec,
				peerPartsServedPerSec: dPeerServed / dtSec,
				r2GetsPerSec: dGets / dtSec,
				peerGivenBytesPerSec: dPeerGivenBytes / dtSec,
				peerServedBytesPerSec: dPeerServedBytes / dtSec,
			});
			const b = Math.floor(s.t / (SAMPLE_SECONDS * 1000)) * (SAMPLE_SECONDS * 1000);
			loadByBucket.set(b, { running: s.running, queued: s.queued, parked: s.parked });
		}

		const h = hourOf(s.t);
		let acc: HourAcc;
		if (h === lastHour && lastAcc !== undefined) {
			acc = lastAcc;
		} else {
			let existing = hours.get(h);
			if (!existing) {
				existing = { hour: h, cpu: 0, mem: 0, held: 0, n: 0, r2Up: 0, r2Down: 0 };
				hours.set(h, existing);
			}
			acc = existing;
			lastHour = h;
			lastAcc = acc;
		}
		acc.cpu += s.cpu;
		acc.mem += s.memory;
		if (s.holding) acc.held++;
		acc.n++;
		acc.r2Up += dUp;
		acc.r2Down += dDown;

		// A daemon restart resets its OOM count: what it had counted stays counted.
		if (firstOom === undefined) firstOom = s.oom;
		if (lastOom !== undefined && s.oom < lastOom) firstOom -= lastOom;
		lastOom = s.oom;
	}

	return {
		live,
		load: [...loadByBucket.entries()].map(([t, c]) => ({ t, ...c })),
		hours: [...hours.values()],
		r2,
		oom: (lastOom ?? 0) - (firstOom ?? 0),
	};
}

/** The cluster's charts: its nodes' parts, by node id, summed. */
export function combineSeries(
	parts: Map<string, NodeSeries>,
	nowMs: number,
): {
	series: Record<string, Samples>;
	load: LoadSample[];
	nodeHourly: Record<string, NodeHours>;
	hourlyR2: Map<number, { up: number; down: number }>;
	r2Totals: R2Totals;
	oom: number;
} {
	const series: Record<string, Samples> = {};
	const loadByBucket = new Map<number, LoadSample>();
	const nodeHourly: Record<string, NodeHours> = {};
	const hourlyR2 = new Map<number, { up: number; down: number }>();
	const r2Totals = zeroR2Totals();
	let oom = 0;
	const dh = dayHours(nowMs);

	for (const [node, part] of parts) {
		if (part.live.length > 0) {
			series[node] = create(SamplesSchema, {
				samples: part.live.map((p) => create(SampleSchema, { ...p, t: BigInt(p.t) })),
			});
		}
		for (const l of part.load) {
			let ls = loadByBucket.get(l.t);
			if (!ls) {
				ls = create(LoadSampleSchema, { t: BigInt(l.t) });
				loadByBucket.set(l.t, ls);
			}
			ls.running += l.running;
			ls.queued += l.queued;
			ls.parked += l.parked;
		}
		if (part.hours.length > 0) {
			const byHour = new Map(part.hours.map((h) => [h.hour, h]));
			nodeHourly[node] = create(NodeHoursSchema, {
				hours: dh.map((h) => {
					const acc = byHour.get(h);
					return create(NodeHourSchema, {
						hour: BigInt(h),
						cpuBusy: acc ? acc.cpu / acc.n : 0,
						memoryUsed: acc ? acc.mem / acc.n : 0,
						holding: acc ? acc.held / acc.n : 0,
						uploadBytes: BigInt(Math.round(acc?.r2Up ?? 0)),
						downloadBytes: BigInt(Math.round(acc?.r2Down ?? 0)),
					});
				}),
			});
		}
		for (const h of part.hours) {
			if (h.r2Up <= 0 && h.r2Down <= 0) continue;
			let hr = hourlyR2.get(h.hour);
			if (!hr) {
				hr = { up: 0, down: 0 };
				hourlyR2.set(h.hour, hr);
			}
			hr.up += h.r2Up;
			hr.down += h.r2Down;
		}
		addR2Totals(r2Totals, part.r2);
		oom += part.oom;
	}

	const load = [...loadByBucket.values()].sort((a, b) => (a.t < b.t ? -1 : a.t > b.t ? 1 : 0));
	return { series, load, nodeHourly, hourlyR2, r2Totals, oom };
}

/** The cluster's charts from samples of any nodes, sorted by time. */
export function buildSeries(samples: SampleRow[], nowMs: number): ReturnType<typeof combineSeries> {
	const byNode = new Map<string, NodeSample[]>();
	for (const s of samples) {
		let list = byNode.get(s.node);
		if (!list) {
			list = [];
			byNode.set(s.node, list);
		}
		list.push(s);
	}
	const parts = new Map<string, NodeSeries>();
	for (const [node, list] of byNode) parts.set(node, nodeSeries(list, nowMs));
	return combineSeries(parts, nowMs);
}
