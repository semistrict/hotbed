import { clone, create } from "@bufbuild/protobuf";
import {
	CommandProgressSchema,
	CommandState,
	KeptOutputSchema,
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
import { checkKept, KEPT_ALL, keptNumber, keptPages, KeptSelector } from "./kept-output.ts";
import { ChunkLineScanner, forEachChunkLine, type TimedOutputChunk } from "./settle.ts";

const DEFAULT_MAX = 200;
const MAX_MAX = 5000;
const MAX_CONTEXT = 50;
const MAX_LINE_RUNES = 2000;

interface StoredLine {
	number: number;
	text: string;
	receivedAt: number;
}

/** Refuses counts no filter can apply (outq.Query.Check). */
export function checkFilterCounts(f: { head: number; tail: number; context: number }): void {
	if (f.head > 0 && f.tail > 0) {
		throw hotbedError(ErrorCode.InvalidArgs, "--head and --tail ask for both ends: take one");
	}
	if (f.head < 0 || f.tail < 0 || f.context < 0) {
		throw hotbedError(ErrorCode.InvalidArgs, "counts and line numbers may not be negative");
	}
	if (f.context > MAX_CONTEXT) {
		throw hotbedError(ErrorCode.InvalidArgs, `--context ${f.context}: at most ${MAX_CONTEXT}`);
	}
}

function compilePatterns(
	patterns: readonly string[],
	ignoreCase: boolean,
	flag: string,
): RegExp | null {
	if (patterns.length === 0) return null;
	for (const p of patterns) {
		if (p === "") {
			throw hotbedError(
				ErrorCode.InvalidArgs,
				`--${flag} is empty: an empty pattern matches every line`,
			).withSuggestion("it takes RE2 syntax (https://github.com/google/re2/wiki/Syntax)");
		}
	}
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

/** Whether f filters nothing: undefined, or no pattern and no count (mirrors outq.FilterEmpty). */
export function isFilterEmpty(f: OutputFilter | undefined): boolean {
	return (
		!f ||
		(f.grep.length === 0 &&
			f.exclude.length === 0 &&
			f.context === 0 &&
			f.head === 0 &&
			f.tail === 0)
	);
}

/**
 * The filter req gives of its own: undefined when it gives none (ignore_case
 * alone filters nothing: it widens what does). Mirrors internal/worker.requestFilter.
 */
export function requestFilter(req: QueryOutputRequest): OutputFilter | undefined {
	const f = create(OutputFilterSchema, {
		grep: [...req.grep],
		exclude: [...req.exclude],
		ignoreCase: req.ignoreCase,
		context: req.context,
		head: req.head,
		tail: req.tail,
	});
	return isFilterEmpty(f) ? undefined : f;
}

/**
 * The filter that answers req of a command whose run gave run (undefined for
 * none or for queries exempt from the run's filter, such as --kept): req's own,
 * else, unless req is unfiltered or raw (its output as written, all of it),
 * the run's with ignore_case widened by req's. Mirrors internal/worker.appliedFilter.
 */
export function appliedFilter(
	req: QueryOutputRequest,
	run?: OutputFilter,
): OutputFilter | undefined {
	const own = requestFilter(req);
	if (own) return own;
	if (req.unfiltered || req.raw || isFilterEmpty(run)) {
		return undefined;
	}
	const f = clone(OutputFilterSchema, run!);
	f.ignoreCase = f.ignoreCase || req.ignoreCase;
	return f;
}

function shellQuote(s: string): string {
	return `'${s.replaceAll("'", "'\\''")}'`;
}

/** f as the flags that give it (mirrors internal/outq.DescribeFilter); empty for an empty f. */
export function describeFilter(f: OutputFilter | undefined): string {
	if (isFilterEmpty(f)) return "";
	const parts: string[] = [];
	for (const g of f!.grep) parts.push(`--grep ${shellQuote(g)}`);
	for (const x of f!.exclude) parts.push(`--exclude ${shellQuote(x)}`);
	if (f!.ignoreCase) parts.push("-i");
	if (f!.context !== 0) parts.push(`--context ${f!.context}`);
	if (f!.head !== 0) parts.push(`--head ${f!.head}`);
	if (f!.tail !== 0) parts.push(`--tail ${f!.tail}`);
	return parts.join(" ");
}

/**
 * Note naming which filter an OutputQuery applied beside the run's own
 * (mirrors internal/apicmd.OutputFilterNote); empty when neither has one.
 */
export function outputFilterNote(applied?: OutputFilter, run?: OutputFilter): string {
	const a = describeFilter(applied);
	const r = describeFilter(run);
	if (a && !r) return `filter: ${a}`;
	if (a && a === r) return `filter: ${a} (the run's; --unfiltered for all)`;
	if (a) return `filter: ${a} (the run's: ${r})`;
	if (r) return `unfiltered (the run's filter: ${r})`;
	return "";
}

export interface StoredOutputOptions {
	/**
	 * Whether to apply `finished.filter` as the default run filter (and report
	 * it in `OutputQuery.runFilter`). Pass `false` for queries whose target is
	 * exempt from the run's filter (such as `--kept`). Defaults to `true`.
	 */
	applyRunFilter?: boolean;
}

class StoredOutputQueryState {
	readonly filter: OutputFilter | undefined;
	readonly runFilter: OutputFilter | undefined;
	readonly grepRe: RegExp | null;
	readonly excludeRe: RegExp | null;
	readonly untilRe: RegExp | null;
	private readonly from: number;
	private readonly to: number;
	private readonly after: number;
	private readonly plain: PlainCollector | null;
	private readonly forwardGrep: ForwardGrepCollector | null;
	private readonly tailGrep: TailGrepCollector | null;
	private total = 0;
	private inRangeAll = 0;
	private matchedUntil = false;
	private chunkBytesSum = 0;
	private lastNextOffset = 0;

	constructor(
		private readonly req: QueryOutputRequest,
		finished?: FinishedCommand,
		opts?: StoredOutputOptions,
	) {
		if (req.timestamps) {
			throw hotbedError(ErrorCode.InvalidArgs, "timestamps is a client-only formatting option");
		}
		if (req.timeoutSeconds < 0) {
			throw hotbedError(
				ErrorCode.InvalidArgs,
				`--timeout ${req.timeoutSeconds}s may not be negative`,
			);
		}
		checkFilterCounts(req);
		if (req.maxLines < 0 || req.from < 0n || req.to < 0n || req.after < 0n) {
			throw hotbedError(ErrorCode.InvalidArgs, "counts and line numbers may not be negative");
		}
		if (req.to > 0n && req.from > req.to) {
			throw hotbedError(ErrorCode.InvalidArgs, `--from ${req.from} is past --to ${req.to}`);
		}

		this.runFilter =
			opts?.applyRunFilter === false || isFilterEmpty(finished?.filter)
				? undefined
				: clone(OutputFilterSchema, finished!.filter!);
		this.filter = appliedFilter(req, this.runFilter);
		if (this.filter) {
			checkFilterCounts(this.filter);
		}
		const filterIgnoreCase = this.filter?.ignoreCase ?? false;
		const filterHead = this.filter?.head ?? 0;
		const filterTail = this.filter?.tail ?? 0;
		const filterContext = this.filter?.context ?? 0;
		this.grepRe = compilePatterns(this.filter?.grep ?? [], filterIgnoreCase, "grep");
		this.excludeRe = compilePatterns(this.filter?.exclude ?? [], filterIgnoreCase, "exclude");
		this.untilRe = req.until ? compilePatterns([req.until], req.ignoreCase, "until") : null;

		this.from = Number(req.from);
		this.to = Number(req.to);
		this.after = Number(req.after);

		// Match internal/outq.FilterMax: never lower the line budget below DEFAULT_MAX
		// for small --head/--tail (which would clip --context lines around a match),
		// and expand the budget for large --head/--tail * (1 + 2*context) up to MAX_MAX.
		let filterMax = 0;
		if (this.filter && (filterHead > 0 || filterTail > 0)) {
			let n = Math.max(filterHead, filterTail);
			if (this.filter.grep.length > 0) {
				n *= 1 + 2 * filterContext;
			}
			filterMax = Math.min(Math.max(n, DEFAULT_MAX), MAX_MAX);
		}
		const defaultMax =
			req.maxLines > 0 ? Math.min(req.maxLines, MAX_MAX) : filterMax > 0 ? filterMax : DEFAULT_MAX;

		const activeGrepRe = this.grepRe ?? this.untilRe;
		this.plain = !this.grepRe
			? new PlainCollector(
					defaultMax,
					filterHead,
					filterTail,
					this.from > 0 || this.to > 0 || this.after > 0,
				)
			: null;
		this.forwardGrep =
			activeGrepRe && filterTail === 0
				? new ForwardGrepCollector(activeGrepRe, defaultMax, filterContext, filterHead)
				: null;
		this.tailGrep =
			activeGrepRe && filterTail > 0
				? new TailGrepCollector(activeGrepRe, defaultMax, filterContext, filterTail)
				: null;
	}

	noteChunk(c: TimedOutputChunk): void {
		this.chunkBytesSum += c.data.byteLength;
		if (c.nextOffset > this.lastNextOffset) {
			this.lastNextOffset = c.nextOffset;
		}
	}

	onLine = (text: string, receivedAt: number): void => {
		const n = ++this.total;
		if (this.untilRe && !this.matchedUntil && n > this.after && this.untilRe.test(text)) {
			this.matchedUntil = true;
		}
		if (this.from > 0 && n < this.from) return;
		if (this.to > 0 && n > this.to) return;
		if (n <= this.after) return;
		this.inRangeAll++;
		if (this.excludeRe && this.excludeRe.test(text)) return;
		if (this.plain && !this.matchedUntil) {
			this.plain.feed(n, text, receivedAt);
		}
		if (this.forwardGrep) {
			this.forwardGrep.feed(n, text, receivedAt);
		} else if (this.tailGrep) {
			this.tailGrep.feed(n, text, receivedAt);
		}
	};

	finish(finished?: FinishedCommand): OutputQuery {
		const totalBytes = Math.max(this.lastNextOffset, this.chunkBytesSum);
		let waited = "";
		if (this.untilRe) {
			waited = this.matchedUntil ? "matched" : "ended";
		} else if (this.req.wait) {
			waited = "ended";
		}

		let outLines: OutputLine[];
		let matches: bigint | undefined;
		let omitted: string;
		const useGrep = this.grepRe !== null || this.matchedUntil;
		if (useGrep) {
			const res = this.forwardGrep ? this.forwardGrep.finish() : this.tailGrep!.finish();
			outLines = res.outLines;
			matches = res.matches;
			omitted = res.omitted;
		} else {
			const res = this.plain!.finish();
			outLines = res.outLines;
			omitted = res.omitted;
		}

		if (this.filter && outLines.length === 0 && this.inRangeAll > 0 && !omitted) {
			const of =
				this.inRangeAll === this.total
					? `its ${this.total} lines`
					: `the ${this.inRangeAll} lines in range (${this.total} in all)`;
			omitted = `the filter ${describeFilter(this.filter)} matched none of ${of}: --unfiltered reads them all; --grep, --exclude, --head or --tail filters them differently`;
		}

		return create(OutputQuerySchema, {
			commandId: this.req.id,
			state: finished?.state ?? CommandState.UNSPECIFIED,
			exitCode: finished?.exitCode,
			totalLines: BigInt(this.total),
			totalBytes: BigInt(totalBytes),
			lines: outLines,
			matches,
			omitted,
			nextLine: BigInt(this.total),
			waited,
			progress: finished?.progress ? clone(CommandProgressSchema, finished.progress) : undefined,
			filter: this.filter,
			runFilter: this.runFilter,
			kept: finished?.kept ? clone(KeptOutputSchema, finished.kept) : undefined,
		});
	}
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
	opts?: StoredOutputOptions,
): OutputQuery {
	const state = new StoredOutputQueryState(req, finished, opts);
	for (const c of chunks) state.noteChunk(c);
	forEachChunkLine(chunks, req.raw, state.onLine);
	return state.finish(finished);
}

/**
 * Streaming variant of `queryStoredOutput` that consumes paginated `CommandDO`
 * chunk pages one at a time so multi-MiB logs never buffer up to 32 MiB inside
 * ControllerDO's Workers isolate. Validates `req` before pulling the first page.
 */
export async function queryStoredOutputPages(
	req: QueryOutputRequest,
	pages: AsyncIterable<readonly TimedOutputChunk[]>,
	finished?: FinishedCommand,
	opts?: StoredOutputOptions,
): Promise<OutputQuery> {
	const state = new StoredOutputQueryState(req, finished, opts);
	const scanner = new ChunkLineScanner(req.raw, state.onLine);
	for await (const page of pages) {
		for (const c of page) {
			state.noteChunk(c);
			scanner.push(c);
		}
	}
	scanner.flush();
	return state.finish(finished);
}

/**
 * Answers a query of what `finished` kept of the commands inside it
 * (QueryOutputRequest.kept) from its stored kept log, `pages`.
 */
export async function queryStoredKept(
	req: QueryOutputRequest,
	pages: AsyncIterable<readonly TimedOutputChunk[]>,
	finished: FinishedCommand,
): Promise<OutputQuery> {
	const n = keptNumber(req);
	checkKept(req.id, n, finished.kept);
	const opts = { applyRunFilter: false };
	if (n === KEPT_ALL) return queryStoredOutputPages(req, pages, finished, opts);
	const selector = new KeptSelector(n);
	const out = await queryStoredOutputPages(req, keptPages(pages, selector), finished, opts);
	out.keptCommand = selector.command;
	out.totalBytes = BigInt(selector.bytes);
	if (!selector.command) {
		out.omitted = `what its command ${n} wrote was dropped: a kept log over its limit loses its middle`;
	}
	return out;
}
