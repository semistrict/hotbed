import { create, toBinary } from "@bufbuild/protobuf";
import {
	CommandProfileSchema,
	FoldedStackSchema,
	ProfileBucketSchema,
	ProfileFrameSchema,
	ProfileFunctionSchema,
	ProfileKind,
	type CommandProfile,
	type FoldedStack,
	type GetProfileRequest,
	type ProfileBucket,
	type ProfileFrame,
	type ProfileFunction,
} from "./gen/hotbed/v1/hotbed_pb.ts";

const NO_TOP_FRAME = 0xffffffff;
const MAX_SNAPSHOT_FUNCS = 200;
const MAX_PROFILE_BYTES = 1 << 20;
const RARE_FRAME_NAME = "[rare stacks]";
const RARE_FRAME_TYPE = "unknown";

function isRareFrame(f: ProfileFrame | undefined): boolean {
	return f !== undefined && f.name === RARE_FRAME_NAME && f.frameType === RARE_FRAME_TYPE;
}

/**
 * A frame as flamegraphs name it, as Go's flame.Label: a `;` would split the
 * folded stack, and a kernel frame ends in `_[k]` (what `--query _[k]` finds).
 */
export function frameLabel(f: ProfileFrame): string {
	let name = f.name.replaceAll(";", ":");
	if (name === "") name = "[unknown]";
	if (f.frameType === "kernel" && !name.endsWith("_[k]")) name += "_[k]";
	return name;
}

/**
 * What makes two frames one function, as Go's flame.Table keys them, so a
 * finished command's frame table matches the worker's live one.
 */
function frameKey(f: ProfileFrame): string {
	return `${f.name}\0${f.frameType}`;
}

function compareFrames(a: number[], b: number[]): number {
	const len = Math.min(a.length, b.length);
	for (let i = 0; i < len; i++) {
		if (a[i] !== b[i]) return a[i] - b[i];
	}
	return a.length - b.length;
}

interface IndexedStack {
	rawIdx: number;
	stack: FoldedStack;
}

/** As internal/profiler's noWaits. */
const NO_WAITS = "no waits were sampled for this command";

/**
 * Whether `p`, the reply to `req`, is of the kind that asked for: a worker too
 * old to know of kinds answers with its CPU profile whatever was asked. Mirrors
 * internal/profiler.IsKind.
 */
export function isProfileKind(p: CommandProfile, req: GetProfileRequest): boolean {
	return (p.kind === ProfileKind.WAIT) === (req.kind === ProfileKind.WAIT);
}

/**
 * Applies GetProfileRequest filters (query, frameType, comm, fromMs, toMs, limit)
 * to a persisted CommandProfile stored in controller SQLite.
 * Mirrors internal/profiler.QueryProfile, frame for frame.
 */
export function queryProfile(raw: CommandProfile, req: GetProfileRequest): CommandProfile {
	if (req.kind === ProfileKind.WAIT && raw.kind !== ProfileKind.WAIT) {
		if (!raw.waits) {
			return create(CommandProfileSchema, {
				commandId: raw.commandId,
				kind: req.kind,
				profiler: raw.profiler,
				statusNote: NO_WAITS,
			});
		}
		raw = raw.waits;
	}
	const q = req.query.trim().toLowerCase();
	const ftFilter = req.frameType.trim().toLowerCase();
	const commFilter = req.comm.trim();
	const fromMs = req.fromMs;
	const toMs = req.toMs;
	const limit = req.limit > 0 ? req.limit : 200;

	const buckets: ProfileBucket[] = [];
	let bucketSamples = 0n;
	let bucketKernel = 0n;
	let bucketUser = 0n;
	let hasBucketStacks = false;
	for (const b of raw.buckets) {
		if (b.stackIndexes.length > 0 && b.stackSamples.length > 0) {
			hasBucketStacks = true;
		}
		if (fromMs > 0n && b.t + b.durationMs <= fromMs) continue;
		if (toMs > 0n && b.t > toMs) continue;
		buckets.push(b);
		bucketSamples += b.samples;
		bucketKernel += b.kernelSamples;
		bucketUser += b.userSamples;
	}

	let candidates: IndexedStack[] = [];
	if ((fromMs > 0n || toMs > 0n) && hasBucketStacks) {
		const windowCounts = new Map<number, bigint>();
		for (const b of buckets) {
			const m = Math.min(b.stackIndexes.length, b.stackSamples.length);
			for (let i = 0; i < m; i++) {
				const idx = b.stackIndexes[i];
				const cnt = b.stackSamples[i];
				if (idx < raw.stacks.length && cnt > 0n) {
					windowCounts.set(idx, (windowCounts.get(idx) ?? 0n) + cnt);
				}
			}
		}
		for (let rawIdx = 0; rawIdx < raw.stacks.length; rawIdx++) {
			const cnt = windowCounts.get(rawIdx) ?? 0n;
			if (cnt > 0n) {
				const st = raw.stacks[rawIdx];
				candidates.push({
					rawIdx,
					stack: create(FoldedStackSchema, {
						frames: [...st.frames],
						samples: cnt,
						leafType: st.leafType,
						comm: st.comm,
					}),
				});
			}
		}
	} else if ((fromMs > 0n || toMs > 0n) && raw.buckets.length > 0 && buckets.length === 0) {
		candidates = [];
	} else {
		candidates = raw.stacks.map((stack, rawIdx) => ({ rawIdx, stack }));
	}

	const queried =
		q !== ""
			? raw.frames.map(
					(f) => frameLabel(f).toLowerCase().includes(q) || f.module.toLowerCase().includes(q),
				)
			: null;
	const typed =
		ftFilter !== "" ? raw.frames.map((f) => f.frameType.toLowerCase() === ftFilter) : null;
	const anyFrame = (st: FoldedStack, take: boolean[]) =>
		st.frames.some((id) => id < take.length && take[id]);

	const matchedStacks: IndexedStack[] = [];
	let matchedSamples = 0n;
	let matchedKernel = 0n;
	let matchedUser = 0n;
	const fns = new Map<number, { self: bigint; total: bigint; lastGen: number }>();
	let stackGen = 0;

	for (const cand of candidates) {
		const st = cand.stack;
		if (commFilter !== "" && st.comm !== commFilter) continue;
		if (typed !== null && st.leafType.toLowerCase() !== ftFilter && !anyFrame(st, typed)) continue;
		if (queried !== null && !anyFrame(st, queried) && !st.comm.toLowerCase().includes(q)) continue;

		matchedStacks.push(cand);
		matchedSamples += st.samples;
		if (st.leafType === "kernel") {
			matchedKernel += st.samples;
		} else {
			matchedUser += st.samples;
		}
		stackGen++;
		const lastIdx = st.frames.length - 1;
		for (let i = 0; i <= lastIdx; i++) {
			const id = st.frames[i]!;
			let fa = fns.get(id);
			if (!fa) {
				fa = { self: 0n, total: 0n, lastGen: 0 };
				fns.set(id, fa);
			}
			if (fa.lastGen !== stackGen) {
				fa.lastGen = stackGen;
				fa.total += st.samples;
			}
			if (i === lastIdx) {
				fa.self += st.samples;
			}
		}
	}

	matchedStacks.sort((a, b) => {
		if (a.stack.samples !== b.stack.samples) return a.stack.samples > b.stack.samples ? -1 : 1;
		const fc = compareFrames(a.stack.frames, b.stack.frames);
		if (fc !== 0) return fc;
		if (a.stack.comm !== b.stack.comm) return a.stack.comm < b.stack.comm ? -1 : 1;
		return a.stack.leafType < b.stack.leafType ? -1 : a.stack.leafType > b.stack.leafType ? 1 : 0;
	});

	const denom = Number(matchedSamples);
	const topFns: ProfileFunction[] = [];
	for (const [id, fa] of fns.entries()) {
		if (isRareFrame(raw.frames[id])) continue;
		topFns.push(
			create(ProfileFunctionSchema, {
				frame: id,
				selfSamples: fa.self,
				totalSamples: fa.total,
				selfPct: denom > 0 ? (100 * Number(fa.self)) / denom : 0,
				totalPct: denom > 0 ? (100 * Number(fa.total)) / denom : 0,
			}),
		);
	}
	topFns.sort((a, b) => {
		if (a.selfSamples !== b.selfSamples) return a.selfSamples > b.selfSamples ? -1 : 1;
		if (a.totalSamples !== b.totalSamples) return a.totalSamples > b.totalSamples ? -1 : 1;
		const na = raw.frames[a.frame]?.name ?? "";
		const nb = raw.frames[b.frame]?.name ?? "";
		if (na !== nb) return na < nb ? -1 : 1;
		return a.frame - b.frame;
	});
	const trimmedFns = topFns.slice(0, Math.min(topFns.length, limit, MAX_SNAPSHOT_FUNCS));

	const out = create(CommandProfileSchema, {
		commandId: raw.commandId,
		kind: raw.kind,
		node: raw.node,
		profiler: raw.profiler,
		live: false,
		active: raw.active,
		statusNote: raw.statusNote,
		sampleHz: raw.sampleHz,
		startedAt: raw.startedAt,
		updatedAt: raw.updatedAt,
		totalSamples: raw.totalSamples,
		matchedSamples,
		kernelSamples: matchedKernel,
		userSamples: matchedUser,
		comms: [...raw.comms],
		frameTypes: [...raw.frameTypes],
	});
	if (
		(fromMs > 0n || toMs > 0n) &&
		q === "" &&
		ftFilter === "" &&
		commFilter === "" &&
		bucketSamples > 0n
	) {
		out.matchedSamples = bucketSamples;
		out.kernelSamples = bucketKernel;
		out.userSamples = bucketUser;
	}

	if (matchedStacks.length <= limit) {
		keepTop(out, raw.frames, matchedStacks, trimmedFns, buckets);
		if (
			matchedStacks.length === 0 ||
			profileSizeUpperBound(out) <= MAX_PROFILE_BYTES ||
			toBinary(CommandProfileSchema, out).byteLength <= MAX_PROFILE_BYTES
		) {
			return out;
		}
	}

	let frames = raw.frames;
	let rare = frames.findIndex((f) => isRareFrame(f));
	if (rare < 0) {
		rare = frames.length;
		frames = [
			...frames,
			create(ProfileFrameSchema, { name: RARE_FRAME_NAME, frameType: RARE_FRAME_TYPE }),
		];
	}
	const rawStacks = matchedStacks.map((ms) => ms.stack);
	let n =
		matchedStacks.length <= limit
			? Math.max(Math.floor(matchedStacks.length / 2), 1)
			: Math.min(limit, matchedStacks.length);
	for (; ; n = Math.max(Math.floor(n / 2), 1)) {
		const { stacks: condensed, origToOut } = condenseStacks(rawStacks, n, rare);
		const kept: IndexedStack[] = condensed.map((stack, i) => ({ rawIdx: i, stack }));
		const oldToNew = new Map<number, number>();
		for (let i = 0; i < matchedStacks.length; i++) {
			oldToNew.set(matchedStacks[i]!.rawIdx, origToOut[i]!);
		}
		keepTop(out, frames, kept, trimmedFns, buckets, oldToNew);
		if (
			n <= 1 ||
			profileSizeUpperBound(out) <= MAX_PROFILE_BYTES ||
			toBinary(CommandProfileSchema, out).byteLength <= MAX_PROFILE_BYTES
		) {
			return out;
		}
	}
}

/** As condenseNamed in Go's internal/flame/condense.go. */
const CONDENSE_NAMED = 8;

/** Where stacks that began alike part, or end: after `at` frames. */
interface Cut {
	at: number;
	/** Whether those cut here are kept apart by process. */
	comms: boolean;
	/** How many stacks cut here are of each kind; each kind is left one stack. */
	kinds: Map<string, number>;
}

/** The stacks from lo to before hi, cut at `from`, alike for one frame more. */
interface Branch {
	from: Cut;
	lo: number;
	hi: number;
	samples: number;
}

/**
 * Mirrors Go's flame.CondenseStacks: cuts rare stacks short where they part
 * from the common ones, ending them in the frame `rare` (`[rare stacks]`), so
 * every caller keeps its share of samples and at most `limit` stacks remain.
 * It follows the branches with most samples for as long as there is room.
 * origToOut is the index of the stack that each of `stacks` became part of.
 */
function condenseStacks(
	stacks: FoldedStack[],
	limit: number,
	rare: number,
): { stacks: FoldedStack[]; origToOut: number[] } {
	const cap = Math.max(limit, 1);
	const order = stacks.map((_, i) => i);
	order.sort((a, b) => compareStacks(stacks[a]!, stacks[b]!));
	const sorted = order.map((i) => stacks[i]!);

	const kindOf = (st: FoldedStack, comms: boolean) => `${st.leafType}\0${comms ? st.comm : ""}`;
	const kindsOf = (lo: number, hi: number, comms: boolean) => {
		const kinds = new Map<string, number>();
		for (let i = lo; i < hi; i++) {
			const kind = kindOf(sorted[i]!, comms);
			kinds.set(kind, (kinds.get(kind) ?? 0) + 1);
		}
		return kinds;
	};
	// Ends of [lo, hi) whose stacks are the same whole, which are one stack.
	const wholes = (lo: number, hi: number) => {
		let n = 0;
		for (let i = lo; i < hi; i++) {
			if (i === lo || compareStacks(sorted[i - 1]!, sorted[i]!) !== 0) n++;
		}
		return n;
	};

	/** Where each of sorted is cut; undefined for one that is whole. */
	const cutAt: (Cut | undefined)[] = Array.from({ length: sorted.length });
	/** The branches that may be followed, the one to follow first last. */
	const next: Branch[] = [];
	const before = (a: Branch, b: Branch) =>
		a.samples > b.samples || (a.samples === b.samples && a.lo < b.lo);
	const push = (b: Branch) => {
		let lo = 0;
		let hi = next.length;
		while (lo < hi) {
			const mid = (lo + hi) >> 1;
			if (before(next[mid]!, b)) hi = mid;
			else lo = mid + 1;
		}
		next.splice(lo, 0, b);
	};
	const branch = (from: Cut, lo: number, hi: number) => {
		let i = lo;
		while (i < hi && sorted[i]!.frames.length === from.at) i++; // they end here
		while (i < hi) {
			const b: Branch = { from, lo: i, hi: i, samples: 0 };
			const frame = sorted[i]!.frames[from.at]!;
			while (b.hi < hi && sorted[b.hi]!.frames[from.at] === frame) {
				b.samples += Number(sorted[b.hi]!.samples);
				cutAt[b.hi++] = from;
			}
			i = b.hi;
			if (frame !== rare && b.samples >= 0.5) push(b);
		}
	};

	const root: Cut = { at: 0, comms: false, kinds: kindsOf(0, sorted.length, false) };
	let count = root.kinds.size;
	const follow = (b: Branch) => {
		const at = b.from.at + 1;
		let ended = b.lo;
		while (ended < b.hi && sorted[ended]!.frames.length === at) ended++;
		const gone = kindsOf(b.lo, b.hi, b.from.comms);
		let freed = 0;
		for (const [kind, n] of gone) if (b.from.kinds.get(kind) === n) freed++;
		for (const comms of [true, false]) {
			const to: Cut = { at, comms, kinds: kindsOf(ended, b.hi, comms) };
			const more = wholes(b.lo, ended) + to.kinds.size - freed;
			if (more > 0 && count + more > cap) continue;
			count += more;
			for (const [kind, n] of gone) {
				const left = b.from.kinds.get(kind)! - n;
				if (left === 0) b.from.kinds.delete(kind);
				else b.from.kinds.set(kind, left);
			}
			for (let i = b.lo; i < ended; i++) cutAt[i] = undefined;
			branch(to, b.lo, b.hi);
			return;
		}
	};
	branch(root, 0, sorted.length);
	const named = Math.min(Math.floor(cap / CONDENSE_NAMED), next.length);
	for (const b of next.splice(next.length - named, named).reverse()) follow(b);
	for (let b = next.pop(); b; b = next.pop()) follow(b);

	const out = new Map<string, FoldedStack>();
	const became = sorted.map((st, i) => {
		const cut = cutAt[i];
		const frames = cut ? [...st.frames.slice(0, cut.at), rare] : st.frames;
		const comm = cut && !cut.comms ? "" : st.comm;
		const key = `${frames.join(",")}\0${comm}\0${st.leafType}`;
		let into = out.get(key);
		if (!into) {
			into = create(FoldedStackSchema, { frames, samples: 0n, leafType: st.leafType, comm });
			out.set(key, into);
		}
		into.samples += st.samples;
		return into;
	});
	const condensed = [...out.values()].sort((a, b) =>
		a.samples !== b.samples ? (a.samples > b.samples ? -1 : 1) : compareStacks(a, b),
	);
	const index = new Map(condensed.map((st, i) => [st, i]));
	const origToOut: number[] = Array.from({ length: stacks.length });
	order.forEach((orig, i) => (origToOut[orig] = index.get(became[i]!)!));
	return { stacks: condensed, origToOut };
}

/** As Go's flame sorts stacks: by frames, then process, then type of leaf. */
function compareStacks(a: FoldedStack, b: FoldedStack): number {
	const fc = compareFrames(a.frames, b.frames);
	if (fc !== 0) return fc;
	if (a.comm !== b.comm) return a.comm < b.comm ? -1 : 1;
	return a.leafType < b.leafType ? -1 : a.leafType > b.leafType ? 1 : 0;
}

/**
 * Conservative upper bound on the protobuf binary size of `p` (each UTF-16 code
 * unit encodes to at most 3 UTF-8 bytes; uint32 varints <= 5 bytes; int64
 * varints <= 10 bytes). Lets typical small profiles skip a throwaway
 * `toBinary()` pass while falling back to exact measurement whenever the bound
 * exceeds `MAX_PROFILE_BYTES`.
 */
export function profileSizeUpperBound(p: CommandProfile): number {
	let n =
		128 +
		3 * (p.commandId.length + p.profiler.length + p.statusNote.length + p.node.length) +
		64 * p.topFunctions.length;
	for (const c of p.comms) n += 10 + 3 * c.length;
	for (const ft of p.frameTypes) n += 10 + 3 * ft.length;
	for (const f of p.frames) {
		n += 40 + 3 * (f.name.length + f.module.length + f.frameType.length + f.sourceFile.length);
	}
	for (const s of p.stacks) {
		n += 40 + 5 * s.frames.length + 3 * (s.leafType.length + s.comm.length);
	}
	for (const b of p.buckets) {
		n += 80 + 5 * b.stackIndexes.length + 10 * b.stackSamples.length;
	}
	return n;
}

function keepTop(
	out: CommandProfile,
	from: ProfileFrame[],
	stacks: IndexedStack[],
	fns: ProfileFunction[],
	buckets: ProfileBucket[],
	oldToNewMap?: Map<number, number>,
): void {
	const frameMap = new Map<string, number>();
	const frames: ProfileFrame[] = [];
	const idRemap = new Int32Array(from.length).fill(-1);
	const internId = (oldId: number): number => {
		if (oldId >= from.length) return oldId;
		const cached = idRemap[oldId]!;
		if (cached >= 0) return cached;
		const f = from[oldId]!;
		const k = frameKey(f);
		let id = frameMap.get(k);
		if (id === undefined) {
			id = frames.length;
			frameMap.set(k, id);
			frames.push(
				create(ProfileFrameSchema, {
					name: f.name,
					module: f.module,
					frameType: f.frameType,
					sourceFile: f.sourceFile,
					sourceLine: f.sourceLine,
				}),
			);
		}
		idRemap[oldId] = id;
		return id;
	};

	const oldToNew = oldToNewMap ?? new Map<number, number>();
	out.stacks = stacks.map((e, i) => {
		if (!oldToNewMap) oldToNew.set(e.rawIdx, i);
		return create(FoldedStackSchema, {
			frames: e.stack.frames.map(internId),
			samples: e.stack.samples,
			leafType: e.stack.leafType,
			comm: e.stack.comm,
		});
	});
	out.topFunctions = fns.map((fn) =>
		create(ProfileFunctionSchema, {
			frame: internId(fn.frame),
			selfSamples: fn.selfSamples,
			totalSamples: fn.totalSamples,
			selfPct: fn.selfPct,
			totalPct: fn.totalPct,
		}),
	);
	out.buckets = buckets.map((b) => {
		const nb = create(ProfileBucketSchema, {
			t: b.t,
			samples: b.samples,
			kernelSamples: b.kernelSamples,
			userSamples: b.userSamples,
			topFrame: NO_TOP_FRAME,
			durationMs: b.durationMs,
		});
		if (b.topFrame !== NO_TOP_FRAME && b.topFrame < from.length) {
			nb.topFrame = internId(b.topFrame);
		}
		const m = Math.min(b.stackIndexes.length, b.stackSamples.length);
		if (m > 0 && oldToNew.size > 0) {
			const merged = new Map<number, bigint>();
			for (let j = 0; j < m; j++) {
				const newIdx = oldToNew.get(b.stackIndexes[j]!);
				const cnt = b.stackSamples[j]!;
				if (newIdx !== undefined && cnt > 0n) {
					merged.set(newIdx, (merged.get(newIdx) ?? 0n) + cnt);
				}
			}
			const refs = [...merged.entries()].sort((a, b) => a[0] - b[0]);
			nb.stackIndexes = refs.map(([idx]) => idx);
			nb.stackSamples = refs.map(([, samples]) => samples);
		}
		return nb;
	});
	out.frames = frames;
}
