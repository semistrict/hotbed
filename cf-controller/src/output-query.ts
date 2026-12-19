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
import { chunksNeedSettle, GoUtf8Decoder, Screen, type TimedOutputChunk } from "./settle.ts";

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

function extractStoredLines(chunks: TimedOutputChunk[], raw: boolean): StoredLine[] {
	const lines: StoredLine[] = [];
	const decoder = new GoUtf8Decoder();
	const push = (text: string, ts: number) => {
		lines.push({ number: lines.length + 1, text, receivedAt: ts });
	};
	if (!raw && chunksNeedSettle(chunks)) {
		const screen = new Screen((line, ts) => push(line, ts));
		for (const c of chunks) {
			screen.write(decoder.decode(c.data), c.receivedAt);
		}
		screen.flush();
		return lines;
	}
	let cur = "";
	let curTs = 0;
	const feedPlain = (text: string, ts: number) => {
		let pos = 0;
		while (pos < text.length) {
			const nl = text.indexOf("\n", pos);
			if (nl === -1) {
				cur += text.slice(pos);
				if (ts > 0) curTs = ts;
				break;
			}
			cur += text.slice(pos, nl);
			if (ts > 0) curTs = ts;
			push(cur, curTs);
			cur = "";
			curTs = 0;
			pos = nl + 1;
		}
	};
	for (const c of chunks) {
		feedPlain(decoder.decode(c.data), c.receivedAt);
	}
	const tailText = decoder.flush();
	if (tailText) feedPlain(tailText, 0);
	if (cur.length > 0) {
		push(cur, curTs);
	}
	return lines;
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
	let grepRe = compilePatterns(req.grep, req.ignoreCase, "grep");
	const excludeRe = compilePatterns(req.exclude, req.ignoreCase, "exclude");
	const untilRe = req.until ? compilePatterns([req.until], req.ignoreCase, "until") : null;

	const allLines = extractStoredLines(chunks, req.raw);
	const total = allLines.length;
	const totalBytes =
		chunks.length > 0
			? Math.max(
					chunks[chunks.length - 1].nextOffset,
					chunks.reduce((acc, c) => acc + c.data.byteLength, 0),
				)
			: 0;

	const from = Number(req.from);
	const to = Number(req.to);
	const after = Number(req.after);

	let waited = "";
	if (untilRe) {
		const matchedUntil = allLines.some((l) => l.number > after && untilRe.test(l.text));
		waited = matchedUntil ? "matched" : "ended";
		if (matchedUntil && !grepRe) {
			grepRe = untilRe;
		}
	} else if (req.wait) {
		waited = "ended";
	}

	const defaultMax =
		req.maxLines > 0
			? Math.min(req.maxLines, MAX_MAX)
			: filter && (filter.head > 0 || filter.tail > 0)
				? Math.min(Math.max(filter.head, filter.tail), MAX_MAX)
				: DEFAULT_MAX;

	const inRange = (n: number): boolean => {
		if (from > 0 && n < from) return false;
		if (to > 0 && n > to) return false;
		if (n <= after) return false;
		return true;
	};
	const kept = (l: StoredLine): boolean =>
		inRange(l.number) && (!excludeRe || !excludeRe.test(l.text));

	let outLines: OutputLine[] = [];
	let matches: bigint | undefined;
	let inRangeAll = 0;
	let omitted = "";

	if (grepRe) {
		const want = req.head > 0 ? req.head : req.tail > 0 ? req.tail : 0;
		const fromEnd = req.tail > 0;
		const take = Math.min(want, defaultMax);
		const matchedNums: number[] = [];
		for (const l of allLines) {
			if (!inRange(l.number)) continue;
			inRangeAll++;
			if (!kept(l) || !grepRe.test(l.text)) continue;
			matchedNums.push(l.number);
		}
		const totalMatches = matchedNums.length;
		matches = BigInt(totalMatches);
		let chosen: number[];
		if (fromEnd) {
			chosen = matchedNums.slice(Math.max(0, matchedNums.length - take));
		} else if (take > 0) {
			chosen = matchedNums.slice(0, take);
		} else {
			const limit = Math.max(1, Math.ceil(defaultMax / (2 * req.context + 1)));
			chosen = matchedNums.slice(0, limit);
		}
		if (chosen.length > 0) {
			const isMatch = new Set(chosen);
			let ci = 0;
			let cut = want > defaultMax && totalMatches > defaultMax;
			for (const l of allLines) {
				while (ci < chosen.length && chosen[ci] + req.context < l.number) ci++;
				if (ci === chosen.length || l.number < chosen[ci] - req.context) continue;
				const m = isMatch.has(l.number);
				if (!kept(l)) continue;
				if (outLines.length === defaultMax) {
					cut = true;
					break;
				}
				outLines.push(
					create(OutputLineSchema, {
						number: BigInt(l.number),
						text: m ? clipMatch(l.text, grepRe) : clipLine(l.text),
						match: m,
						receivedAt: BigInt(l.receivedAt),
					}),
				);
			}
			const shown = outLines.filter((l) => l.match).length;
			const left = totalMatches - shown;
			if (left > 0 || cut) {
				omitted =
					left > 0
						? `showing ${shown} of ${totalMatches} matches (${left} not shown; an answer holds at most ${defaultMax} lines: --max raises it up to ${MAX_MAX}): narrow with --from/--to, --after, or --head/--tail`
						: `some context lines were omitted (an answer holds at most ${defaultMax} lines: --max raises it up to ${MAX_MAX})`;
			}
		}
	} else {
		let want = req.head;
		let fromEnd = false;
		if (req.head > 0) {
			// from start
		} else if (req.tail > 0) {
			want = req.tail;
			fromEnd = true;
		} else if (from > 0 || to > 0 || after > 0) {
			want = defaultMax;
		} else {
			want = defaultMax;
			fromEnd = true;
		}
		const take = Math.min(want, defaultMax);
		const keptLines: StoredLine[] = [];
		for (const l of allLines) {
			if (!inRange(l.number)) continue;
			inRangeAll++;
			if (excludeRe && excludeRe.test(l.text)) continue;
			keptLines.push(l);
		}
		const picked = fromEnd
			? keptLines.slice(Math.max(0, keptLines.length - take))
			: keptLines.slice(0, take);
		outLines = picked.map((l) =>
			create(OutputLineSchema, {
				number: BigInt(l.number),
				text: clipLine(l.text),
				match: false,
				receivedAt: BigInt(l.receivedAt),
			}),
		);
		const left = keptLines.length - outLines.length;
		if (left > 0) {
			const capped = take === defaultMax && want >= defaultMax;
			const headMsg =
				outLines.length === 0
					? `${left} lines in range not shown`
					: `showing lines ${outLines[0].number}–${outLines[outLines.length - 1].number} of the ${keptLines.length} in range; ${left} not shown`;
			const capMsg = capped
				? ` (an answer holds at most ${defaultMax} lines: --max raises it up to ${MAX_MAX})`
				: "";
			omitted = `${headMsg}${capMsg}: page with --from/--to or --after, or find what matters with --grep`;
		}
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
