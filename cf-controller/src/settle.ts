// A port of internal/settle (Go): what a program wrote to a terminal, turned
// into the lines a reader would see. Carriage-return redraws (progress bars,
// spinners) and cursor-up redraws (multi-line progress) collapse to their
// final state, erases erase, and colors and other escape sequences go. A
// plain log, one that never redraws, passes through line for line. The
// worker settles live output with the Go package and the controller settles
// stored output with this one, so the two must agree byte for byte.
//
// It is a small terminal emulator over a live window of the newest rows: a
// row that scrolls out of the window can no longer be redrawn, so it is
// settled and emitted. Nothing wraps; a row holds at most MAX_COLS code
// points, past which what is written to it is dropped, so hostile output
// cannot grow one row (and the isolate's memory) without end.

export interface TimedOutputChunk {
	offset: number;
	nextOffset: number;
	receivedAt: number;
	data: Uint8Array;
}

export interface ExtractedLogLines {
	lines: string[];
	lineTimestamps: number[];
	cut: boolean;
}

/**
 * How many of the newest rows a program can still redraw by moving the
 * cursor up: more than any multi-line progress display.
 */
export const WINDOW = 64;
/**
 * The height of the terminal a command runs in (guestd's): absolute
 * positions (CSI H) count from the top of its last SCREEN_ROWS rows.
 */
export const SCREEN_ROWS = 50;
/**
 * Bounds a row: a cursor moved past it, or text written past it, goes
 * nowhere.
 */
export const MAX_COLS = 1 << 16;

const INT64_MAX = (1n << 63n) - 1n;

const enum EscState {
	Ground,
	Escape, // after ESC
	CSI, // after ESC [
	OSC, // after ESC ]: to BEL or ESC \
	OSCEsc, // ESC inside an OSC, perhaps its ST
	Charset, // after ESC ( and the like: one more character
}

type Row = string[]; // one code point per column

function rowLine(r: Row): string {
	let end = r.length;
	while (end > 0 && r[end - 1] === " ") end--;
	return r.slice(0, end).join("");
}

/** A terminal emulator that emits each row once it settles. */
export class Screen {
	private rows: Row[] = [[]];
	private rowTs: number[] = [0]; // receive time (unix ms) of each row, 0 when unknown
	private row = 0; // the cursor's row, an index into rows
	private col = 0;
	private curTs = 0; // the receive time of the write executing

	// An escape sequence in progress across writes.
	private state = EscState.Ground;
	private params = "";

	// The cursor as saved (ESC 7, CSI s), its row an index into rows kept
	// current as rows settle; savedRow < 0 once that row has settled.
	private saved = false;
	private savedRow = 0;
	private savedCol = 0;

	constructor(private readonly emit: (line: string, ts: number) => void) {}

	/** Feeds text the program wrote, received at unix-ms ts (0 when unknown). */
	write(text: string, ts = 0): void {
		const prev = this.curTs;
		this.curTs = ts;
		for (const ch of text) this.char(ch);
		this.curTs = prev;
	}

	private char(ch: string): void {
		switch (this.state) {
			case EscState.Escape:
				this.escapeChar(ch);
				return;
			case EscState.CSI:
				this.csiChar(ch);
				return;
			case EscState.OSC:
				if (ch === "\x07") this.state = EscState.Ground;
				else if (ch === "\x1b") this.state = EscState.OSCEsc;
				return;
			case EscState.OSCEsc:
				// ESC \ ends it; any other ESC starts a new sequence.
				if (ch === "\\") {
					this.state = EscState.Ground;
				} else {
					this.state = EscState.Escape;
					this.escapeChar(ch);
				}
				return;
			case EscState.Charset:
				this.state = EscState.Ground;
				return;
		}
		const code = ch.codePointAt(0)!;
		if (ch === "\x1b") {
			this.state = EscState.Escape;
		} else if (ch === "\n") {
			// A newline starts the next line at its start, as a terminal turns
			// it into \r\n (onlcr) and as a log written to a file means.
			this.lineFeed();
			this.col = 0;
		} else if (ch === "\r") {
			this.col = 0;
		} else if (ch === "\b") {
			if (this.col > 0) this.col--;
		} else if (ch === "\t") {
			this.col = Math.min((Math.floor(this.col / 8) + 1) * 8, MAX_COLS);
		} else if (code < 0x20 || code === 0x7f) {
			// other controls (BEL, SI, SO, NUL) print nothing
		} else {
			this.put(ch);
		}
	}

	private escapeChar(ch: string): void {
		this.state = EscState.Ground;
		switch (ch) {
			case "[":
				this.state = EscState.CSI;
				this.params = "";
				return;
			case "]":
				this.state = EscState.OSC;
				return;
			case "(":
			case ")":
			case "*":
			case "+":
			case "#":
			case "%":
				this.state = EscState.Charset;
				return;
			case "7": // save the cursor
				this.save();
				return;
			case "8": // restore it
				this.restore();
				return;
			case "M": // reverse index: up a row
				this.up(1);
				return;
			case "E": // next line
				this.lineFeed();
				this.col = 0;
				return;
			case "D": // index: down a row
				this.lineFeed();
				return;
		}
		// ESC =, and the rest change nothing seen here
	}

	/** Parameter i of the CSI in progress, as Go's strconv.Atoi reads it. */
	private param(i: number, def: number): number {
		const p = this.params.split(";")[i];
		if (p === undefined || !/^[+-]?\d+$/.test(p)) return def;
		const v = BigInt(p);
		if (v < 0n || v > INT64_MAX) return def;
		if (v === 0n && def > 0) return def;
		return v > BigInt(MAX_COLS) ? MAX_COLS : Number(v);
	}

	private csiChar(ch: string): void {
		const code = ch.codePointAt(0)!;
		if (code >= 0x20 && code <= 0x3f) {
			// parameters and intermediates
			this.params += ch;
			return;
		}
		this.state = EscState.Ground;
		const lead = this.params[0];
		if (lead === "?" || lead === ">" || lead === "=") {
			return; // private modes: cursor visibility, alternate screens and the like
		}
		const n = (i: number, def: number) => this.param(i, def);
		switch (ch) {
			case "A": // cursor up
				this.up(n(0, 1));
				break;
			case "B":
			case "e": // cursor down
				this.down(n(0, 1));
				break;
			case "C":
			case "a": // cursor forward
				this.col = Math.min(this.col + n(0, 1), MAX_COLS);
				break;
			case "D": // cursor back
				this.col = Math.max(0, this.col - n(0, 1));
				break;
			case "E": // next line
				this.down(n(0, 1));
				this.col = 0;
				break;
			case "F": // previous line
				this.up(n(0, 1));
				this.col = 0;
				break;
			case "G":
			case "`": // column
				this.col = n(0, 1) - 1;
				break;
			case "H":
			case "f": {
				// position on the screen: its last SCREEN_ROWS rows
				const top = Math.max(0, this.rows.length - SCREEN_ROWS);
				this.row = top + Math.min(n(0, 1), SCREEN_ROWS) - 1;
				while (this.row >= this.rows.length) {
					this.rows.push([]);
					this.rowTs.push(0);
				}
				this.col = n(1, 1) - 1;
				break;
			}
			case "s":
				this.save();
				break;
			case "u":
				this.restore();
				break;
			case "K": // erase in line
				this.eraseLine(n(0, 0));
				break;
			case "J": // erase in display
				this.eraseDisplay(n(0, 0));
				break;
			case "P": {
				// delete characters
				const r = this.rows[this.row];
				if (this.col < r.length) {
					r.splice(this.col, Math.min(n(0, 1), r.length - this.col));
					this.touchRow(this.row);
				}
				break;
			}
			case "X": {
				// erase characters
				const r = this.rows[this.row];
				const end = Math.min(this.col + n(0, 1), r.length);
				for (let i = this.col; i < end; i++) r[i] = " ";
				this.touchRow(this.row);
				break;
			}
		}
		// m (colors), h and l (modes), r (scroll region), and the rest change
		// nothing seen here.
	}

	private touchRow(row: number): void {
		if (this.curTs > 0 && row >= 0 && row < this.rowTs.length) {
			this.rowTs[row] = this.curTs;
		}
	}

	private save(): void {
		this.saved = true;
		this.savedRow = this.row;
		this.savedCol = this.col;
	}

	private restore(): void {
		if (this.saved && this.savedRow >= 0) {
			this.row = this.savedRow;
			this.col = this.savedCol;
		}
	}

	private put(ch: string): void {
		if (this.col >= MAX_COLS) return;
		const r = this.rows[this.row];
		while (r.length < this.col) r.push(" ");
		r[this.col] = ch;
		this.touchRow(this.row);
		this.col++;
	}

	/**
	 * Moves the cursor down a row, adding one at the bottom, where the oldest
	 * row scrolls out of the window and settles.
	 */
	private lineFeed(): void {
		if (this.curTs > 0 && this.rowTs[this.row] === 0) {
			this.rowTs[this.row] = this.curTs;
		}
		this.row++;
		if (this.row === this.rows.length) {
			this.rows.push([]);
			this.rowTs.push(0);
			if (this.rows.length > WINDOW) {
				this.emit(rowLine(this.rows.shift()!), this.rowTs.shift()!);
				this.row--;
				this.savedRow--;
			}
		}
	}

	private up(k: number): void {
		this.row = Math.max(0, this.row - k);
	}

	private down(k: number): void {
		this.row = Math.min(this.rows.length - 1, this.row + k);
	}

	private eraseLine(mode: number): void {
		const r = this.rows[this.row];
		if (mode === 0) {
			if (this.col < r.length) r.length = this.col;
		} else if (mode === 1) {
			for (let i = 0; i <= this.col && i < r.length; i++) r[i] = " ";
		} else {
			this.rows[this.row] = []; // the cursor stays where it is
		}
		this.touchRow(this.row);
	}

	private eraseDisplay(mode: number): void {
		if (mode === 0) {
			this.eraseLine(0);
			for (let i = this.row + 1; i < this.rows.length; i++) {
				this.rows[i] = [];
				this.rowTs[i] = 0;
			}
		} else if (mode === 1) {
			for (let i = 0; i < this.row; i++) {
				this.rows[i] = [];
				this.rowTs[i] = 0;
			}
			this.eraseLine(1);
		} else {
			// A cleared screen keeps what scrolled before it: drop the window's
			// rows, as a reader of the log would not see them again.
			for (let i = 0; i < this.rows.length; i++) {
				this.rows[i] = [];
				this.rowTs[i] = 0;
			}
		}
	}

	private lastLiveRow(): number {
		let last = this.rows.length - 1;
		while (last > this.row && this.rows[last].length === 0) last--;
		if (last === this.row && this.rows[last].length === 0) last--;
		return last;
	}

	/** Emits the live window's rows, as the output ended: nothing can redraw them now. */
	flush(): void {
		const last = this.lastLiveRow();
		for (let i = 0; i <= last; i++) this.emit(rowLine(this.rows[i]), this.rowTs[i]);
		this.rows = [[]];
		this.rowTs = [0];
		this.row = 0;
		this.col = 0;
	}
}

const UTF8_FATAL_DECODER = new TextDecoder("utf-8", { fatal: true, ignoreBOM: true });

export function chunksNeedSettle(chunks: TimedOutputChunk[]): boolean {
	for (const c of chunks) {
		if (c.data.includes(0x1b) || c.data.includes(0x0d) || c.data.includes(0x08)) {
			return true;
		}
	}
	return false;
}

/** Exact UTF-8 byte length of a JS string without allocating a Uint8Array. */
function utf8ByteLength(s: string): number {
	let bytes = 0;
	for (let i = 0; i < s.length; i++) {
		const c = s.charCodeAt(i);
		if (c < 0x80) {
			bytes += 1;
		} else if (c < 0x800) {
			bytes += 2;
		} else if (c >= 0xd800 && c <= 0xdbff && i + 1 < s.length) {
			const next = s.charCodeAt(i + 1);
			if (next >= 0xdc00 && next <= 0xdfff) {
				bytes += 4;
				i++;
				continue;
			}
			bytes += 3;
		} else {
			bytes += 3;
		}
	}
	return bytes;
}

function utf8LeadLength(b0: number): number {
	if (b0 < 0x80) return 1;
	if (b0 >= 0xc2 && b0 <= 0xdf) return 2;
	if (b0 >= 0xe0 && b0 <= 0xef) return 3;
	if (b0 >= 0xf0 && b0 <= 0xf4) return 4;
	return 0;
}

function isValidUtf8Continuation(b0: number, pos: number, b: number): boolean {
	if (pos === 1) {
		if (b0 === 0xe0) return b >= 0xa0 && b <= 0xbf;
		if (b0 === 0xed) return b >= 0x80 && b <= 0x9f;
		if (b0 === 0xf0) return b >= 0x90 && b <= 0xbf;
		if (b0 === 0xf4) return b >= 0x80 && b <= 0x8f;
	}
	return (b & 0xc0) === 0x80;
}

/**
 * Returns a UTF-8-safe byte length for a page starting at byte 0 of `bytes`
 * targeting `maxBytes` bytes (#16599).
 *
 * - Never splits a valid multi-byte UTF-8 sequence across page boundaries.
 * - When `maxBytes` is smaller than a single valid 2–4 byte UTF-8 sequence at
 *   offset 0 (e.g. `maxBytes = 2` on `€`), extends the page to complete that
 *   single sequence if its continuation bytes are present in `bytes`,
 *   guaranteeing cursor progress without U+FFFD corruption.
 * - When `eof` is true and all remaining bytes fit in `limit`, returns `limit`
 *   so genuinely truncated trailing bytes at EOF still flush and terminate.
 */
export function utf8SafePageLength(bytes: Uint8Array, maxBytes: number, eof: boolean): number {
	if (bytes.byteLength === 0 || maxBytes <= 0) return 0;
	const limit = Math.min(bytes.byteLength, maxBytes);
	if (eof && limit === bytes.byteLength) return limit;

	// An incomplete valid UTF-8 sequence ending at `limit` has 1..3 bytes, so
	// its lead byte must lie within [limit - 3, limit - 1].
	const scanFloor = Math.max(0, limit - 3);
	for (let i = limit - 1; i >= scanFloor; i--) {
		const b = bytes[i]!;
		if ((b & 0xc0) === 0x80) continue;

		const expected = utf8LeadLength(b);
		const have = limit - i;
		if (expected <= have) return limit;

		for (let k = 1; k < have; k++) {
			if (!isValidUtf8Continuation(b, k, bytes[i + k]!)) return limit;
		}
		// bytes[i..limit) is a valid incomplete UTF-8 prefix.
		if (i > 0) return i;

		// Incomplete sequence starts at byte 0 (maxBytes < expected): check any
		// lookahead bytes in `bytes` past `limit`.
		const checkTo = Math.min(bytes.byteLength, expected);
		for (let k = have; k < checkTo; k++) {
			if (!isValidUtf8Continuation(b, k, bytes[k]!)) return limit;
		}
		if (bytes.byteLength >= expected) return expected;
		return eof ? limit : 0;
	}
	return limit;
}

/**
 * Streaming UTF-8 decoder matching Go's utf8.FullRune + utf8.DecodeRune
 * (board 14484): emits one U+FFFD per invalid byte rather than WHATWG
 * TextDecoder's one U+FFFD per maximal subpart, so stored controller output
 * settles identically to live worker output on binary/truncated UTF-8.
 */
export class GoUtf8Decoder {
	private partial: Uint8Array | null = null;

	decode(input: Uint8Array): string {
		if (input.length === 0) return "";
		let buf = input;
		if (this.partial && this.partial.length > 0) {
			const combined = new Uint8Array(this.partial.length + input.length);
			combined.set(this.partial, 0);
			combined.set(input, this.partial.length);
			buf = combined;
			this.partial = null;
		}
		// Fast path: valid complete UTF-8 (99.9%+ of build logs) decodes at
		// native SIMD speed and agrees byte-for-byte with Go's utf8.DecodeRune
		// (ignoreBOM preserves leading U+FEFF). Invalid bytes or trailing split
		// sequences throw and fall through to the exact Go byte-by-byte decoder.
		try {
			return UTF8_FATAL_DECODER.decode(buf);
		} catch {
			// Fall through to exact U+FFFD-per-invalid-byte decoding.
		}
		let out = "";
		let i = 0;
		const len = buf.length;
		while (i < len) {
			const b0 = buf[i]!;
			if (b0 < 0x80) {
				const runStart = i;
				i++;
				while (i < len && buf[i]! < 0x80) i++;
				out +=
					i - runStart === 1
						? String.fromCharCode(b0)
						: UTF8_FATAL_DECODER.decode(buf.subarray(runStart, i));
				continue;
			}
			if (b0 < 0xc2 || b0 > 0xf4) {
				out += "\ufffd";
				i++;
				continue;
			}
			if (b0 <= 0xdf) {
				if (len - i < 2) {
					this.partial = buf.slice(i);
					break;
				}
				const b1 = buf[i + 1]!;
				if ((b1 & 0xc0) !== 0x80) {
					out += "\ufffd";
					i++;
					continue;
				}
				out += String.fromCharCode(((b0 & 0x1f) << 6) | (b1 & 0x3f));
				i += 2;
				continue;
			}
			if (b0 <= 0xef) {
				if (len - i < 2) {
					this.partial = buf.slice(i);
					break;
				}
				const b1 = buf[i + 1]!;
				const lo = b0 === 0xe0 ? 0xa0 : 0x80;
				const hi = b0 === 0xed ? 0x9f : 0xbf;
				if (b1 < lo || b1 > hi) {
					out += "\ufffd";
					i++;
					continue;
				}
				if (len - i < 3) {
					this.partial = buf.slice(i);
					break;
				}
				const b2 = buf[i + 2]!;
				if ((b2 & 0xc0) !== 0x80) {
					out += "\ufffd";
					i++;
					continue;
				}
				out += String.fromCharCode(((b0 & 0x0f) << 12) | ((b1 & 0x3f) << 6) | (b2 & 0x3f));
				i += 3;
				continue;
			}
			// 4-byte sequence (0xF0..0xF4)
			if (len - i < 2) {
				this.partial = buf.slice(i);
				break;
			}
			const b1 = buf[i + 1]!;
			const lo = b0 === 0xf0 ? 0x90 : 0x80;
			const hi = b0 === 0xf4 ? 0x8f : 0xbf;
			if (b1 < lo || b1 > hi) {
				out += "\ufffd";
				i++;
				continue;
			}
			if (len - i < 3) {
				this.partial = buf.slice(i);
				break;
			}
			const b2 = buf[i + 2]!;
			if ((b2 & 0xc0) !== 0x80) {
				out += "\ufffd";
				i++;
				continue;
			}
			if (len - i < 4) {
				this.partial = buf.slice(i);
				break;
			}
			const b3 = buf[i + 3]!;
			if ((b3 & 0xc0) !== 0x80) {
				out += "\ufffd";
				i++;
				continue;
			}
			const cp = ((b0 & 0x07) << 18) | ((b1 & 0x3f) << 12) | ((b2 & 0x3f) << 6) | (b3 & 0x3f);
			out += String.fromCodePoint(cp);
			i += 4;
		}
		return out;
	}

	/** Emits one U+FFFD per trailing incomplete byte and clears the buffer. */
	flush(): string {
		if (!this.partial || this.partial.length === 0) return "";
		const n = this.partial.length;
		this.partial = null;
		return "\ufffd".repeat(n);
	}
}

/**
 * The settled lines of ordered output chunks, each with the receive time of
 * the chunk that last wrote it, keeping at most the last `tail` lines and
 * `maxBytes` bytes of them.
 *
 * Matches worker's GetLogLines: output containing ESC, CR, or BS is settled
 * through Screen (bounded at MAX_COLS); plain output that never redraws passes
 * through line for line, however long.
 */
export function extractLogLines(
	chunks: TimedOutputChunk[],
	tail: number,
	maxBytes: number,
	alreadyCut = false,
): ExtractedLogLines {
	const rawLines: string[] = [];
	const rawTimestamps: number[] = [];
	const decoder = new GoUtf8Decoder();
	if (chunksNeedSettle(chunks)) {
		const screen = new Screen((line, ts) => {
			rawLines.push(line);
			rawTimestamps.push(ts);
		});
		// Streaming throughout: a rune split across chunks joins up, and one
		// left incomplete at the end is dropped, as Go's Screen drops it.
		for (const c of chunks) {
			screen.write(decoder.decode(c.data), c.receivedAt);
		}
		screen.flush();
	} else {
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
				rawLines.push(cur);
				rawTimestamps.push(curTs);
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
			rawLines.push(cur);
			rawTimestamps.push(curTs);
		}
	}

	let startIdx = 0;
	if (tail > 0 && rawLines.length > tail) {
		startIdx = rawLines.length - tail;
	}
	let cut = alreadyCut;
	if (maxBytes > 0) {
		let used = 0;
		let keepFrom = rawLines.length;
		for (let i = rawLines.length - 1; i >= startIdx; i--) {
			const sz = utf8ByteLength(rawLines[i]) + 1;
			if (used + sz > maxBytes && keepFrom < rawLines.length) {
				cut = true;
				break;
			}
			used += sz;
			keepFrom = i;
		}
		if (keepFrom > startIdx) {
			startIdx = keepFrom;
			cut = true;
		}
	}

	return {
		lines: startIdx > 0 ? rawLines.slice(startIdx) : rawLines,
		lineTimestamps: startIdx > 0 ? rawTimestamps.slice(startIdx) : rawTimestamps,
		cut,
	};
}
