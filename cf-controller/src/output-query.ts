import { clone, create } from "@bufbuild/protobuf";
import {
	CommandProgressSchema,
	CommandState,
	OutputFilterSchema,
	OutputLineSchema,
	OutputQuerySchema,
	type FinishedCommand,
	type OutputFilter,
	type OutputLine,
	type OutputQuery,
	type QueryOutputRequest,
} from "./gen/hotbed/v1/hotbed_pb.ts";
import { ErrorCode, hotbedError } from "./errors.ts";
import { forEachChunkLine, type TimedOutputChunk } from "./settle.ts";

const DEFAULT_MAX = 200;
const MAX_MAX = 5000;
const MAX_CONTEXT = 50;
const MAX_LINE_RUNES = 2000;

interface StoredLine {
	number: number;
	text: string;
	receivedAt: number;
}

function compilePatterns(
	patterns: readonly string[],
	ignoreCase: boolean,
	flag: string,
): RegExp | null {
	if (patterns.length === 0) return null;
	const combined = patterns.length === 1 ? patterns[0] : patterns.map((p) => `(?:${p})`).join("|");
	try {
		return new RegExp(combined, ignoreCase ? "i" : "");
	} catch (err) {
		throw hotbedError(
			ErrorCode.InvalidArgs,
			`invalid --${flag} pattern ${JSON.stringify(patterns.length === 1 ? patterns[0] : combined)}: ${err instanceof Error ? err.message : String(err)}`,
		).withSuggestion("it takes RE2 syntax (https://github.com/google/re2/wiki/Syntax)");
	}
}

function clipLine(s: string): string {
	if (s.length <= MAX_LINE_RUNES) return s;
	const runes = Array.from(s);
	if (runes.length <= MAX_LINE_RUNES) return s;
	return `${runes.slice(0, MAX_LINE_RUNES).join("")} …[+${runes.length - MAX_LINE_RUNES} characters]`;
}

function clipMatch(s: string, re: RegExp | null): string {
	if (s.length <= MAX_LINE_RUNES) return s;
	const runes = Array.from(s);
	if (runes.length <= MAX_LINE_RUNES) return s;
	if (!re) return clipLine(s);
	const m = re.exec(s);
	if (!m) return clipLine(s);
	const matchStartRune = Array.from(s.slice(0, m.index)).length;
	const matchEndRune = matchStartRune + Array.from(m[0]).length;
	if (matchEndRune <= MAX_LINE_RUNES) {
		return `${runes.slice(0, MAX_LINE_RUNES).join("")} …[+${runes.length - MAX_LINE_RUNES} characters]`;
	}
	let start = Math.max(0, matchStartRune - Math.floor(MAX_LINE_RUNES / 4));
	const end = Math.min(runes.length, start + MAX_LINE_RUNES);
	if (end - start < MAX_LINE_RUNES) {
		start = Math.max(0, end - MAX_LINE_RUNES);
	}
	let out = "";
	if (start > 0) out += `…[+${start} characters] `;
	out += runes.slice(start, end).join("");
	const rem = runes.length - end;
	if (rem > 0) out += ` …[+${rem} characters]`;
	return out;
}

/** Bounded FIFO ring retaining the newest `cap` items in O(1) per push. */
class BoundedRing<T> {
	private readonly items: T[] = [];
	private head = 0;

	constructor(private readonly cap: number) {}

	push(item: T): void {
		if (this.cap <= 0) return;
		if (this.items.length < this.cap) {
			this.items.push(item);
			return;
		}
		this.items[this.head] = item;
		this.head = this.head + 1 === this.cap ? 0 : this.head + 1;
	}

	clear(): void {
		if (this.items.length === 0) return;
		this.items.length = 0;
		this.head = 0;
	}

	forEach(fn: (item: T) => void): void {
		const n = this.items.length;
		for (let i = 0; i < n; i++) {
			const idx = this.head + i;
			fn(this.items[idx >= n ? idx - n : idx]!);
		}
	}

	toArray(): T[] {
		if (this.head === 0) return this.items.slice();
		return this.items.slice(this.head).concat(this.items.slice(0, this.head));
	}
}

class PlainCollector {
	private readonly want: number;
	private readonly fromEnd: boolean;
	private readonly take: number;
	private readonly headLines: StoredLine[] | null;
	private readonly tailRing: BoundedRing<StoredLine> | null;
	private keptCount = 0;

	constructor(
		private readonly defaultMax: number,
		reqHead: number,
		reqTail: number,
		hasRange: boolean,
	) {
		if (reqHead > 0) {
			this.want = reqHead;
			this.fromEnd = false;
		} else if (reqTail > 0) {
			this.want = reqTail;
			this.fromEnd = true;
		} else if (hasRange) {
			this.want = defaultMax;
			this.fromEnd = false;
		} else {
			this.want = defaultMax;
			this.fromEnd = true;
		}
		this.take = Math.min(this.want, defaultMax);
		this.headLines = this.fromEnd ? null : [];
		this.tailRing = this.fromEnd ? new BoundedRing<StoredLine>(this.take) : null;
	}

	feed(number: number, text: string, receivedAt: number): void {
		this.keptCount++;
		if (this.tailRing) {
			this.tailRing.push({ number, text, receivedAt });
		} else if (this.headLines!.length < this.take) {
			this.headLines!.push({ number, text, receivedAt });
		}
	}

	finish(): { outLines: OutputLine[]; omitted: string } {
		const picked = this.tailRing ? this.tailRing.toArray() : this.headLines!;
		const outLines = picked.map((l) =>
			create(OutputLineSchema, {
				number: BigInt(l.number),
				text: clipLine(l.text),
				match: false,
				receivedAt: BigInt(l.receivedAt),
			}),
		);
		let omitted = "";
		const left = this.keptCount - outLines.length;
		if (left > 0) {
			const capped = this.take === this.defaultMax && this.want >= this.defaultMax;
			const headMsg =
				outLines.length === 0
					? `${left} lines in range not shown`
					: `showing lines ${outLines[0]!.number}–${outLines[outLines.length - 1]!.number} of the ${this.keptCount} in range; ${left} not shown`;
			const capMsg = capped
				? ` (an answer holds at most ${this.defaultMax} lines: --max raises it up to ${MAX_MAX})`
				: "";
			omitted = `${headMsg}${capMsg}: page with --from/--to or --after, or find what matters with --grep`;
		}
		return { outLines, omitted };
	}
}

function formatGrepOmitted(
	shown: number,
	totalMatches: number,
	cut: boolean,
	defaultMax: number,
): string {
	const left = totalMatches - shown;
	if (left <= 0 && !cut) return "";
	return left > 0
		? `showing ${shown} of ${totalMatches} matches (${left} not shown; an answer holds at most ${defaultMax} lines: --max raises it up to ${MAX_MAX}): narrow with --from/--to, --after, or --head/--tail`
		: `some context lines were omitted (an answer holds at most ${defaultMax} lines: --max raises it up to ${MAX_MAX})`;
}

class ForwardGrepCollector {
	private readonly want: number;
	private readonly limit: number;
	private readonly beforeRing: BoundedRing<StoredLine> | null;
	private readonly outLines: OutputLine[] = [];
	private totalMatches = 0;
	private chosenCount = 0;
	private shownMatches = 0;
	private lastChosenNum = 0;
	private lastEmittedNum = 0;
	private cut = false;

	constructor(
		private readonly re: RegExp,
		private readonly defaultMax: number,
		private readonly context: number,
		reqHead: number,
	) {
		this.want = reqHead > 0 ? reqHead : 0;
		const take = Math.min(this.want, defaultMax);
		this.limit = take > 0 ? take : Math.max(1, Math.ceil(defaultMax / (2 * context + 1)));
		this.beforeRing = context > 0 ? new BoundedRing<StoredLine>(context) : null;
	}

	private emit(number: number, text: string, receivedAt: number, isMatch: boolean): void {
		if (this.outLines.length === this.defaultMax) {
			this.cut = true;
			return;
		}
		this.outLines.push(
			create(OutputLineSchema, {
				number: BigInt(number),
				text: isMatch ? clipMatch(text, this.re) : clipLine(text),
				match: isMatch,
				receivedAt: BigInt(receivedAt),
			}),
		);
		this.lastEmittedNum = number;
		if (isMatch) this.shownMatches++;
	}

	feed(number: number, text: string, receivedAt: number): void {
		if (this.re.test(text)) {
			this.totalMatches++;
			if (this.chosenCount < this.limit) {
				this.chosenCount++;
				if (this.beforeRing) {
					const minCtx = number - this.context;
					this.beforeRing.forEach((b) => {
						if (b.number >= minCtx && b.number > this.lastEmittedNum) {
							this.emit(b.number, b.text, b.receivedAt, false);
						}
					});
					this.beforeRing.clear();
				}
				this.emit(number, text, receivedAt, true);
				this.lastChosenNum = number;
			} else if (this.lastChosenNum > 0 && number <= this.lastChosenNum + this.context) {
				this.emit(number, text, receivedAt, false);
			}
			return;
		}
		if (this.lastChosenNum > 0 && number <= this.lastChosenNum + this.context) {
			this.emit(number, text, receivedAt, false);
		} else if (this.beforeRing && this.chosenCount < this.limit) {
			this.beforeRing.push({ number, text, receivedAt });
		}
	}

	finish(): { outLines: OutputLine[]; matches: bigint; omitted: string } {
		const cut = this.cut || (this.want > this.defaultMax && this.totalMatches > this.defaultMax);
		return {
			outLines: this.outLines,
			matches: BigInt(this.totalMatches),
			omitted: formatGrepOmitted(this.shownMatches, this.totalMatches, cut, this.defaultMax),
		};
	}
}

interface TailMatchEntry {
	before: StoredLine[];
	match: StoredLine;
	after: StoredLine[];
}

class TailGrepCollector {
	private readonly want: number;
	private readonly take: number;
	private readonly linesRing: BoundedRing<StoredLine> | null;
	private readonly matchRing: BoundedRing<TailMatchEntry> | null;
	private readonly beforeRing: BoundedRing<StoredLine> | null;
	private readonly pendingAfter: TailMatchEntry[] = [];
	private totalMatches = 0;

	constructor(
		private readonly re: RegExp,
		private readonly defaultMax: number,
		private readonly context: number,
		reqTail: number,
	) {
		this.want = reqTail;
		this.take = Math.min(reqTail, defaultMax);
		this.linesRing = context === 0 ? new BoundedRing<StoredLine>(this.take) : null;
		this.matchRing = context > 0 ? new BoundedRing<TailMatchEntry>(this.take) : null;
		this.beforeRing = context > 0 ? new BoundedRing<StoredLine>(context) : null;
	}

	feed(number: number, text: string, receivedAt: number): void {
		let line: StoredLine | null = null;
		if (this.pendingAfter.length > 0) {
			line = { number, text, receivedAt };
			let drop = 0;
			for (let i = 0; i < this.pendingAfter.length; i++) {
				const entry = this.pendingAfter[i]!;
				if (number <= entry.match.number + this.context) {
					entry.after.push(line);
				} else if (i === drop) {
					drop++;
				}
			}
			if (drop > 0) this.pendingAfter.splice(0, drop);
		}
		if (this.re.test(text)) {
			this.totalMatches++;
			line ??= { number, text, receivedAt };
			if (this.linesRing) {
				this.linesRing.push(line);
			} else {
				const before: StoredLine[] = [];
				const minCtx = number - this.context;
				this.beforeRing!.forEach((b) => {
					if (b.number >= minCtx) before.push(b);
				});
				const entry: TailMatchEntry = { before, match: line, after: [] };
				this.matchRing!.push(entry);
				this.pendingAfter.push(entry);
			}
		}
		if (this.beforeRing) {
			this.beforeRing.push(line ?? { number, text, receivedAt });
		}
	}

	finish(): { outLines: OutputLine[]; matches: bigint; omitted: string } {
		if (this.linesRing) {
			const picked = this.linesRing.toArray();
			const outLines = picked.map((l) =>
				create(OutputLineSchema, {
					number: BigInt(l.number),
					text: clipMatch(l.text, this.re),
					match: true,
					receivedAt: BigInt(l.receivedAt),
				}),
			);
			const cut = this.want > this.defaultMax && this.totalMatches > this.defaultMax;
			return {
				outLines,
				matches: BigInt(this.totalMatches),
				omitted: formatGrepOmitted(outLines.length, this.totalMatches, cut, this.defaultMax),
			};
		}
		const chosen = this.matchRing!.toArray();
		if (chosen.length === 0) {
			return { outLines: [], matches: BigInt(this.totalMatches), omitted: "" };
		}
		const isMatch = new Set<number>();
		for (const e of chosen) isMatch.add(e.match.number);
		const outLines: OutputLine[] = [];
		let cut = this.want > this.defaultMax && this.totalMatches > this.defaultMax;
		let shown = 0;
		let lastEmitted = 0;
		let full = false;
		const emitLine = (l: StoredLine): void => {
			if (full || l.number <= lastEmitted) return;
			if (outLines.length === this.defaultMax) {
				cut = true;
				full = true;
				return;
			}
			const m = isMatch.has(l.number);
			if (m) shown++;
			outLines.push(
				create(OutputLineSchema, {
					number: BigInt(l.number),
					text: m ? clipMatch(l.text, this.re) : clipLine(l.text),
					match: m,
					receivedAt: BigInt(l.receivedAt),
				}),
			);
			lastEmitted = l.number;
		};
		for (const e of chosen) {
			for (const b of e.before) emitLine(b);
			emitLine(e.match);
			for (const a of e.after) emitLine(a);
			if (full) break;
		}
		return {
			outLines,
			matches: BigInt(this.totalMatches),
			omitted: formatGrepOmitted(shown, this.totalMatches, cut, this.defaultMax),
		};
	}
}

function requestFilter(req: QueryOutputRequest): OutputFilter | undefined {
	if (
		req.grep.length === 0 &&
		req.exclude.length === 0 &&
		req.context === 0 &&
		req.head === 0 &&
		req.tail === 0
	) {
		return undefined;
	}
	return create(OutputFilterSchema, {
		grep: [...req.grep],
		exclude: [...req.exclude],
		ignoreCase: req.ignoreCase,
		context: req.context,
		head: req.head,
		tail: req.tail,
	});
}

function describeFilter(f: OutputFilter): string {
	const parts: string[] = [];
	for (const g of f.grep) parts.push(`--grep ${JSON.stringify(g)}`);
	for (const x of f.exclude) parts.push(`--exclude ${JSON.stringify(x)}`);
	if (f.ignoreCase) parts.push("-i");
	if (f.context > 0) parts.push(`-C ${f.context}`);
	if (f.head > 0) parts.push(`--head ${f.head}`);
	if (f.tail > 0) parts.push(`--tail ${f.tail}`);
	return parts.join(" ");
}

/**
 * Answers a QueryOutputRequest against finished output chunks stored in
 * CommandDO, matching internal/outq and internal/worker/output_query.go
 * semantics so `hotbed output` works even when the worker is offline,
 * destroyed, or has pruned its local log file.
 */
export function queryStoredOutput(
	req: QueryOutputRequest,
	chunks: TimedOutputChunk[],
	finished?: FinishedCommand,
): OutputQuery {
	if (req.timestamps) {
		throw hotbedError(ErrorCode.InvalidArgs, "timestamps is a client-only formatting option");
	}
	if (req.timeoutSeconds < 0) {
		throw hotbedError(
			ErrorCode.InvalidArgs,
			`--timeout ${req.timeoutSeconds}s may not be negative`,
		);
	}
	if (req.head > 0 && req.tail > 0) {
		throw hotbedError(ErrorCode.InvalidArgs, "--head and --tail ask for both ends: take one");
	}
	if (
		req.head < 0 ||
		req.tail < 0 ||
		req.context < 0 ||
		req.maxLines < 0 ||
		req.from < 0n ||
		req.to < 0n ||
		req.after < 0n
	) {
		throw hotbedError(ErrorCode.InvalidArgs, "counts and line numbers may not be negative");
	}
	if (req.to > 0n && req.from > req.to) {
		throw hotbedError(ErrorCode.InvalidArgs, `--from ${req.from} is past --to ${req.to}`);
	}
	if (req.context > MAX_CONTEXT) {
		throw hotbedError(ErrorCode.InvalidArgs, `--context ${req.context}: at most ${MAX_CONTEXT}`);
	}

	const filter = requestFilter(req);
	const grepRe = compilePatterns(req.grep, req.ignoreCase, "grep");
	const excludeRe = compilePatterns(req.exclude, req.ignoreCase, "exclude");
	const untilRe = req.until ? compilePatterns([req.until], req.ignoreCase, "until") : null;

	const totalBytes =
		chunks.length > 0
			? Math.max(
					chunks[chunks.length - 1]!.nextOffset,
					chunks.reduce((acc, c) => acc + c.data.byteLength, 0),
				)
			: 0;

	const from = Number(req.from);
	const to = Number(req.to);
	const after = Number(req.after);

	// Match internal/outq.FilterMax: never lower the line budget below DEFAULT_MAX
	// for small --head/--tail (which would clip --context lines around a match),
	// and expand the budget for large --head/--tail * (1 + 2*context) up to MAX_MAX.
	let filterMax = 0;
	if (filter && (filter.head > 0 || filter.tail > 0)) {
		let n = Math.max(filter.head, filter.tail);
		if (filter.grep.length > 0) {
			n *= 1 + 2 * filter.context;
		}
		filterMax = Math.min(Math.max(n, DEFAULT_MAX), MAX_MAX);
	}
	const defaultMax =
		req.maxLines > 0 ? Math.min(req.maxLines, MAX_MAX) : filterMax > 0 ? filterMax : DEFAULT_MAX;

	const inRange = (n: number): boolean => {
		if (from > 0 && n < from) return false;
		if (to > 0 && n > to) return false;
		if (n <= after) return false;
		return true;
	};

	const activeGrepRe = grepRe ?? untilRe;
	const needPlain = !grepRe;
	const plain = needPlain
		? new PlainCollector(defaultMax, req.head, req.tail, from > 0 || to > 0 || after > 0)
		: null;
	const forwardGrep =
		activeGrepRe && req.tail === 0
			? new ForwardGrepCollector(activeGrepRe, defaultMax, req.context, req.head)
			: null;
	const tailGrep =
		activeGrepRe && req.tail > 0
			? new TailGrepCollector(activeGrepRe, defaultMax, req.context, req.tail)
			: null;

	let total = 0;
	let inRangeAll = 0;
	let matchedUntil = false;
	forEachChunkLine(chunks, req.raw, (text, receivedAt) => {
		const n = ++total;
		if (untilRe && !matchedUntil && n > after && untilRe.test(text)) {
			matchedUntil = true;
		}
		if (!inRange(n)) return;
		inRangeAll++;
		if (excludeRe && excludeRe.test(text)) return;
		if (plain && !matchedUntil) {
			plain.feed(n, text, receivedAt);
		}
		if (forwardGrep) {
			forwardGrep.feed(n, text, receivedAt);
		} else if (tailGrep) {
			tailGrep.feed(n, text, receivedAt);
		}
	});

	let waited = "";
	if (untilRe) {
		waited = matchedUntil ? "matched" : "ended";
	} else if (req.wait) {
		waited = "ended";
	}

	let outLines: OutputLine[];
	let matches: bigint | undefined;
	let omitted: string;
	const useGrep = grepRe !== null || matchedUntil;
	if (useGrep) {
		const res = forwardGrep ? forwardGrep.finish() : tailGrep!.finish();
		outLines = res.outLines;
		matches = res.matches;
		omitted = res.omitted;
	} else {
		const res = plain!.finish();
		outLines = res.outLines;
		omitted = res.omitted;
	}

	if (filter && outLines.length === 0 && inRangeAll > 0 && !omitted) {
		const of =
			inRangeAll === total
				? `its ${total} lines`
				: `the ${inRangeAll} lines in range (${total} in all)`;
		omitted = `the filter ${describeFilter(filter)} matched none of ${of}: --unfiltered reads them all; --grep, --exclude, --head or --tail filters them differently`;
	}

	return create(OutputQuerySchema, {
		commandId: req.id,
		state: finished?.state ?? CommandState.UNSPECIFIED,
		exitCode: finished?.exitCode,
		totalLines: BigInt(total),
		totalBytes: BigInt(totalBytes),
		lines: outLines,
		matches,
		omitted,
		nextLine: BigInt(total),
		waited,
		progress: finished?.progress ? clone(CommandProgressSchema, finished.progress) : undefined,
		filter,
	});
}
