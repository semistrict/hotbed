import { create } from "@bufbuild/protobuf";
import { ErrorCode, hotbedError } from "./errors.ts";
import {
	KeptCommandSchema,
	type KeptCommand,
	type KeptOutput,
	type QueryOutputRequest,
} from "./gen/hotbed/v1/hotbed_pb.ts";
import type { TimedOutputChunk } from "./settle.ts";

// What hotbed-keep kept of the commands inside a run is a log beside the
// run's own, each of its lines marked with its command's number. The worker
// writes and reads it (internal/kept/format.go has the format); this reads
// the copy stored here, once the worker cannot.

/** The number that asks for everything a run kept, as its log has it (kept.All). */
export const KEPT_ALL = 0;

const LF = 0x0a;
const SPACE = 0x20;
const ZERO = 0x30;
const NINE = 0x39;
const MARK_START = 0x24; // "$": the command, as it starts
const MARK_LINE = 0x7c; // "|": a line it wrote
const MARK_CUT = 0x7e; // "~": the line before has no newline
const MARK_LOST = 0x21; // "!": why the rest of what it wrote is not here
const MARK_END = 0x3d; // "=": how it ended
const MARKS = [MARK_START, MARK_LINE, MARK_CUT, MARK_LOST, MARK_END];

/** The longest a mark can be: ten digits, its kind and a space. */
const MAX_MARK = 12;
const MAX_NUMBER = 0x7fffffff;
/** Bounds what is read of a line that is not output; the worker writes far less. */
const MAX_NOTE = 2400;

/** Which of a run's kept commands `req` asks for: KEPT_ALL, or one's number. */
export function keptNumber(req: QueryOutputRequest): number {
	const n = req.kept === "all" ? KEPT_ALL : /^[0-9]{1,10}$/.test(req.kept) ? Number(req.kept) : -1;
	if (n < 0 || n > MAX_NUMBER || (n === KEPT_ALL && req.kept !== "all")) {
		throw hotbedError(
			ErrorCode.InvalidArgs,
			`--kept ${JSON.stringify(req.kept)}: want "all", or a kept command's number, from 1`,
		);
	}
	if (req.sinceSync) {
		throw hotbedError(
			ErrorCode.InvalidArgs,
			"--since-sync is of the run's own output, not of what it kept",
		).withSuggestion("read on from a line of it with --after");
	}
	return n;
}

/** Refuses a query of what command `id`, which kept `kept`, did not keep. */
export function checkKept(id: string, n: number, kept: KeptOutput | undefined): void {
	if (!kept || kept.count === 0) {
		throw hotbedError(
			ErrorCode.NotFound,
			`command ${id} kept no output of the commands inside it`,
		).withSuggestion(
			`read its own output: hotbed output ${id}; to keep all of a command that a pipe filters, put hotbed-keep before it in the script`,
		);
	}
	if (n > kept.count) {
		throw hotbedError(
			ErrorCode.NotFound,
			`command ${id} kept the output of ${kept.count} commands: there is no number ${n}`,
		).withSuggestion(`see which: hotbed output ${id} --kept all --grep '^[0-9]+[$=]'`);
	}
}

interface Mark {
	/** Whose line it starts; 0 for a line without a mark, whose start was dropped. */
	n: number;
	kind: number;
	length: number;
}

const NO_MARK: Mark = { n: 0, kind: 0, length: 0 };

/** The mark `b` starts with, or null while `b` is too short to tell. */
function parseMark(b: Uint8Array): Mark | null {
	let i = 0;
	let n = 0;
	while (i < b.length && b[i]! >= ZERO && b[i]! <= NINE) {
		n = n * 10 + b[i]! - ZERO;
		i++;
	}
	if (i > MAX_MARK - 2) return NO_MARK;
	if (i === b.length) return null;
	const kind = b[i]!;
	if (i === 0 || !MARKS.includes(kind)) return NO_MARK;
	if (i + 1 === b.length) return null;
	if (b[i + 1] !== SPACE || n === 0 || n > MAX_NUMBER) return NO_MARK;
	return { n, kind, length: i + 2 };
}

function concat(a: Uint8Array, b: Uint8Array): Uint8Array {
	const out = new Uint8Array(a.length + b.length);
	out.set(a);
	out.set(b, a.length);
	return out;
}

const EMPTY: Uint8Array = new Uint8Array(0);
const NEWLINE = Uint8Array.of(LF);
const DECODER = new TextDecoder();
const ENCODER = new TextEncoder();

/** At a line's start, in a line the command wrote, in another of its own, or in another's. */
type Selecting = "mark" | "passing" | "noting" | "skipping";

/**
 * Coalesces contiguous slices with the same receivedAt into one
 * TimedOutputChunk so a kept log full of short lines never allocates millions
 * of tiny chunk objects in the controller isolate (#20170).
 */
class ChunkCoalescer {
	readonly out: TimedOutputChunk[] = [];
	private parts: Uint8Array[] = [];
	private bytes = 0;
	private offset = 0;
	private receivedAt = 0;

	push(offset: number, data: Uint8Array, receivedAt: number): void {
		if (data.length === 0) return;
		if (
			this.parts.length > 0 &&
			(receivedAt !== this.receivedAt || offset !== this.offset + this.bytes)
		) {
			this.flush();
		}
		if (this.parts.length === 0) {
			this.offset = offset;
			this.receivedAt = receivedAt;
		}
		this.parts.push(data);
		this.bytes += data.length;
	}

	flush(): TimedOutputChunk[] {
		if (this.parts.length === 1) {
			const data = this.parts[0]!;
			this.out.push({
				offset: this.offset,
				nextOffset: this.offset + data.length,
				receivedAt: this.receivedAt,
				data,
			});
		} else if (this.parts.length > 1) {
			const merged = new Uint8Array(this.bytes);
			let pos = 0;
			for (const p of this.parts) {
				merged.set(p, pos);
				pos += p.length;
			}
			this.out.push({
				offset: this.offset,
				nextOffset: this.offset + merged.length,
				receivedAt: this.receivedAt,
				data: merged,
			});
		}
		this.parts = [];
		this.bytes = 0;
		return this.out;
	}
}

/**
 * Reads one kept command's output out of a kept log's chunks, fed to it in
 * order: what the command wrote, without the marks (kept.Selector).
 */
export class KeptSelector {
	/** The command as the log so far names it, if it holds any of it. */
	command: KeptCommand | undefined;
	/** How much of what the command wrote the log so far holds. */
	bytes = 0;

	private state: Selecting = "mark";
	/** The start of a line, until its mark can be told. */
	private pending = EMPTY;
	/** The rest of the command's line of another kind, until it ends. */
	private note = EMPTY;
	private noteKind = 0;
	/** The marker of bytes that are not here since the command's last line, which may have been its own. */
	private gap = "";
	/** Whether the last line passed on has no newline yet. */
	private open = false;
	/**
	 * When the newline that ended it in the log came, while that is still to be
	 * passed on: the command's own, unless the log's next line says it was cut.
	 */
	private heldAt: number | null = null;
	/** Where the next chunk passed on starts, in the command's own output. */
	private offset = 0;

	constructor(private readonly n: number) {}

	/** What `chunk` holds of the command's output, at that output's own offsets. */
	select(chunk: TimedOutputChunk): TimedOutputChunk[] {
		const out = new ChunkCoalescer();
		if (chunk.nextOffset - chunk.offset !== chunk.data.byteLength) {
			this.dropped(chunk.data);
			return out.flush();
		}
		let data = chunk.data;
		while (data.length > 0) {
			if (this.state === "mark") {
				const held = this.pending.length;
				const start = concat(this.pending, data.subarray(0, MAX_MARK - held));
				const mark = parseMark(start);
				if (mark === null) {
					this.pending = start;
					return out.flush(); // all of data, which a whole mark would not be
				}
				data = data.subarray(Math.max(0, mark.length - held));
				this.pending = EMPTY;
				this.begin(mark, out);
			}
			const lf = data.indexOf(LF);
			const line = lf < 0 ? data : data.subarray(0, lf);
			data = data.subarray(lf < 0 ? data.length : lf + 1);
			if (this.state === "passing") {
				if (line.length > 0) this.pass(out, line, chunk.receivedAt);
				this.open = true;
				this.heldAt = lf < 0 ? null : chunk.receivedAt;
			} else if (this.state === "noting" && this.note.length < MAX_NOTE) {
				this.note = concat(this.note, line.subarray(0, MAX_NOTE - this.note.length));
			}
			if (lf >= 0) this.endLine(out);
		}
		return out.flush();
	}

	/** The log's end: the marker of bytes dropped there that may have been the command's. */
	finish(): TimedOutputChunk[] {
		const out = new ChunkCoalescer();
		this.settle(out);
		if (this.command && !this.command.ended) this.passGap(out);
		return out.flush();
	}

	private pass(out: ChunkCoalescer, data: Uint8Array, receivedAt: number): void {
		this.bytes += data.length;
		this.put(out, data, receivedAt);
	}

	private put(out: ChunkCoalescer, data: Uint8Array, receivedAt: number): void {
		const offset = this.offset;
		this.offset += data.length;
		out.push(offset, data, receivedAt);
	}

	private settle(out: ChunkCoalescer): void {
		if (this.heldAt === null) return;
		this.pass(out, NEWLINE, this.heldAt);
		this.heldAt = null;
		this.open = false;
	}

	private passGap(out: ChunkCoalescer): void {
		if (!this.gap) return;
		this.put(out, ENCODER.encode(`${this.open ? "\n" : ""}${this.gap}\n`), 0);
		this.gap = "";
		this.open = false;
	}

	private begin(mark: Mark, out: ChunkCoalescer): void {
		// A line cut short has the log's newline, not the command's.
		if (mark.n === this.n && mark.kind === MARK_CUT) this.heldAt = null;
		this.settle(out);
		if (mark.n !== this.n || mark.kind === MARK_CUT) {
			this.state = "skipping";
			return;
		}
		this.command ??= create(KeptCommandSchema, { number: this.n });
		if (mark.kind === MARK_LINE) {
			this.state = "passing";
		} else {
			this.state = "noting";
			this.noteKind = mark.kind;
			this.note = EMPTY;
		}
		if (mark.kind === MARK_START) this.gap = ""; // dropped before it began
		this.passGap(out);
	}

	private endLine(out: ChunkCoalescer): void {
		const was = this.state;
		this.state = "mark";
		if (was !== "noting") return;
		const text = DECODER.decode(this.note);
		if (this.noteKind === MARK_START) {
			this.command!.command = text;
		} else if (this.noteKind === MARK_LOST) {
			this.command!.lost = text;
			this.gap = `[hotbed: the rest of its output was not kept: ${text}]`;
			this.passGap(out);
		} else {
			this.command!.ended = true;
			const code = /^exited (-?[0-9]+)$/.exec(text);
			if (code) this.command!.exitCode = Number(code[1]);
		}
	}

	private dropped(marker: Uint8Array): void {
		this.pending = EMPTY;
		if (!this.command?.ended) this.gap = DECODER.decode(marker).trim();
		this.state = "skipping"; // the next line may lack its start
	}
}

/** The pages of a kept log as `selector`'s command's output alone. */
export async function* keptPages(
	pages: AsyncIterable<readonly TimedOutputChunk[]>,
	selector: KeptSelector,
): AsyncGenerator<TimedOutputChunk[]> {
	for await (const page of pages) yield page.flatMap((c) => selector.select(c));
	yield selector.finish();
}
