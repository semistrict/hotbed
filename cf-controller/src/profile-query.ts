import { create, toBinary } from "@bufbuild/protobuf";
import {
	CommandProfileSchema,
	FoldedStackSchema,
	ProfileBucketSchema,
	ProfileFrameSchema,
	ProfileFunctionSchema,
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

/**
 * Applies GetProfileRequest filters (query, frameType, comm, fromMs, toMs, limit)
 * to a persisted CommandProfile stored in controller SQLite.
 * Mirrors internal/profiler.QueryProfile, frame for frame.
 */
export function queryProfile(raw: CommandProfile, req: GetProfileRequest): CommandProfile {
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

/**
 * Mirrors Go's flame.CondenseStacks: folds rare stack tails into the frame
 * `rare` (`[rare stacks]`) so every caller keeps its share of samples and at
 * most ~limit stacks remain.
 */
function condenseStacks(
	stacks: FoldedStack[],
	limit: number,
	rare: number,
): { stacks: FoldedStack[]; origToOut: number[] } {
	if (stacks.length === 0) return { stacks: [], origToOut: [] };
	const cap = Math.max(limit, 1);
	interface Item {
		frames: number[];
		comm: string;
		leafType: string;
		samples: bigint;
		pos: number;
	}
	let cur: Item[] = stacks.map((st, i) => ({
		frames: st.frames,
		comm: st.comm,
		leafType: st.leafType,
		samples: st.samples,
		pos: i,
	}));
	const origToCur = stacks.map((_, i) => i);
	let total = 0;
	for (const st of stacks) total += Number(st.samples);

	const keyOf = (frames: number[], comm: string, leafType: string) =>
		`${frames.join(",")}\0${comm}\0${leafType}`;

	let least = 0.5;
	for (;;) {
		cur.sort((a, b) => {
			const fc = compareFrames(a.frames, b.frames);
			if (fc !== 0) return fc;
			if (a.comm !== b.comm) return a.comm < b.comm ? -1 : 1;
			return a.leafType < b.leafType ? -1 : a.leafType > b.leafType ? 1 : 0;
		});
		const stepMap = new Int32Array(cur.length);
		const nextCur: Item[] = [];
		// Iterative worklist (no call-stack recursion) so arbitrarily deep
		// stacks can never hit V8's Maximum call stack size exceeded (#20268).
		const work: Array<{ lo: number; hi: number; at: number }> = [{ lo: 0, hi: cur.length, at: 0 }];
		while (work.length > 0) {
			const { lo, hi, at } = work.pop()!;
			let cutIdx: Map<string, number> | undefined;
			let i = lo;
			while (i < hi) {
				const first = cur[i]!;
				if (first.frames.length === at) {
					const outIdx = nextCur.length;
					let samples = first.samples;
					stepMap[first.pos] = outIdx;
					let j = i + 1;
					while (
						j < hi &&
						cur[j]!.frames.length === at &&
						cur[j]!.comm === first.comm &&
						cur[j]!.leafType === first.leafType
					) {
						samples += cur[j]!.samples;
						stepMap[cur[j]!.pos] = outIdx;
						j++;
					}
					nextCur.push({
						frames: first.frames,
						comm: first.comm,
						leafType: first.leafType,
						samples,
						pos: outIdx,
					});
					i = j;
					continue;
				}
				const next = first.frames[at]!;
				let j = i;
				let samples = 0n;
				while (j < hi && cur[j]!.frames.length > at && cur[j]!.frames[at] === next) {
					samples += cur[j]!.samples;
					j++;
				}
				if (Number(samples) >= least && next !== rare) {
					work.push({ lo: i, hi: j, at: at + 1 });
					i = j;
					continue;
				}
				if (!cutIdx) cutIdx = new Map();
				const cutFrames = [...first.frames.slice(0, at), rare];
				for (let k = i; k < j; k++) {
					const st = cur[k]!;
					const comm = at > 0 ? st.comm : "";
					const key = keyOf(cutFrames, comm, st.leafType);
					let outIdx = cutIdx.get(key);
					if (outIdx === undefined) {
						outIdx = nextCur.length;
						cutIdx.set(key, outIdx);
						nextCur.push({
							frames: cutFrames,
							comm,
							leafType: st.leafType,
							samples: 0n,
							pos: outIdx,
						});
					}
					nextCur[outIdx]!.samples += st.samples;
					stepMap[st.pos] = outIdx;
				}
				i = j;
			}
		}
		for (let i = 0; i < origToCur.length; i++) {
			origToCur[i] = stepMap[origToCur[i]!]!;
		}
		cur = nextCur;
		if (cur.length <= cap || least > total) break;
		least = Math.max(2 * least, total / (4 * cap));
	}

	const entries = cur.map((it, curIdx) => ({
		curIdx,
		stack: create(FoldedStackSchema, {
			frames: it.frames,
			samples: it.samples,
			leafType: it.leafType,
			comm: it.comm,
		}),
	}));
	entries.sort((a, b) => {
		if (a.stack.samples !== b.stack.samples) return a.stack.samples > b.stack.samples ? -1 : 1;
		const fc = compareFrames(a.stack.frames, b.stack.frames);
		if (fc !== 0) return fc;
		if (a.stack.comm !== b.stack.comm) return a.stack.comm < b.stack.comm ? -1 : 1;
		return a.stack.leafType < b.stack.leafType ? -1 : a.stack.leafType > b.stack.leafType ? 1 : 0;
	});
	const curToFinal = new Int32Array(cur.length);
	const outStacks = entries.map((e, i) => {
		curToFinal[e.curIdx] = i;
		return e.stack;
	});
	const origToOut = origToCur.map((cIdx) => curToFinal[cIdx]!);
	return { stacks: outStacks, origToOut };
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
