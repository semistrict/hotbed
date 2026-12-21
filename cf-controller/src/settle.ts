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
const WINDOW_MASK = WINDOW - 1;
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

const INT64_MAX_STR = "9223372036854775807";

const enum EscState {
	Ground,
	Escape, // after ESC
	CSI, // after ESC [
	OSC, // after ESC ]: to BEL or ESC \
	OSCEsc, // ESC inside an OSC, perhaps its ST
	Charset, // after ESC ( and the like: one more character
}

// A row is stored as a plain string whenever every code point on it is a
// non-surrogate BMP character (so string.length === column count). Only rows
// that receive a surrogate code point (e.g. emoji) materialize a code-point
// array so column indexing stays exact without allocating per-character arrays
// for typical build logs.
type Row = string | string[];

function rowLine(r: Row): string {
	if (typeof r === "string") {
		let end = r.length;
		while (end > 0 && r.charCodeAt(end - 1) === 0x20) end--;
		return end === r.length ? r : r.slice(0, end);
	}
	let end = r.length;
	while (end > 0 && r[end - 1] === " ") end--;
	if (end === 0) return "";
	return end === r.length ? r.join("") : r.slice(0, end).join("");
}

/** Parses the i-th ';'-delimited CSI parameter matching Go's strconv.Atoi + MAX_COLS clamp. */
function parseCsiParam(params: string, index: number, def: number): number {
	const len = params.length;
	let start = 0;
	for (let field = 0; field < index; field++) {
		const sep = params.indexOf(";", start);
		if (sep === -1) return def;
		start = sep + 1;
	}
	let end = params.indexOf(";", start);
	if (end === -1) end = len;
	if (start === end) return def;

	let p = start;
	let neg = false;
	const first = params.charCodeAt(p);
	if (first === 0x2d) {
		// '-'
		neg = true;
		p++;
	} else if (first === 0x2b) {
		// '+'
		p++;
	}
	if (p === end) return def;

	let sigStart = -1;
	for (let k = p; k < end; k++) {
		const c = params.charCodeAt(k);
		if (c < 0x30 || c > 0x39) return def;
		if (sigStart === -1 && c !== 0x30) sigStart = k;
	}
	if (sigStart === -1) {
		// All zeros (including "-0", "+0", "000"): value is 0.
		return def > 0 ? def : 0;
	}
	if (neg) return def;

	const sigLen = end - sigStart;
	if (sigLen > 19) return def;
	if (sigLen === 19) {
		return params.slice(sigStart, end) > INT64_MAX_STR ? def : MAX_COLS;
	}
	if (sigLen > 5) return MAX_COLS;

	let v = 0;
	for (let k = sigStart; k < end; k++) {
		v = v * 10 + (params.charCodeAt(k) - 0x30);
	}
	return v > MAX_COLS ? MAX_COLS : v;
}

/** A terminal emulator that emits each row once it settles. */
export class Screen {
	// Circular buffer of WINDOW rows: logical row i lives at (head + i) & WINDOW_MASK.
	private readonly rows: Row[];
	private readonly rowTs = new Float64Array(WINDOW); // receive time (unix ms) of each row, 0 when unknown
	private head = 0;
	private count = 1;
	private row = 0; // the cursor's logical row in [0, count)
	private col = 0;
	private curTs = 0; // the receive time of the write executing

	// An escape sequence in progress across writes.
	private state = EscState.Ground;
	private params = "";

	// The cursor as saved (ESC 7, CSI s), its logical row kept current as rows
	// settle; savedRow < 0 once that row has settled.
	private saved = false;
	private savedRow = 0;
	private savedCol = 0;

	constructor(private readonly emit: (line: string, ts: number) => void) {
		this.rows = Array.from<unknown, Row>({ length: WINDOW }, () => "");
	}

	/** Feeds text the program wrote, received at unix-ms ts (0 when unknown). */
	write(text: string, ts = 0): void {
		const prev = this.curTs;
		this.curTs = ts;
		const len = text.length;
		let i = 0;
		while (i < len) {
			if (this.state === EscState.Ground) {
				const c0 = text.charCodeAt(i);
				// Fast path: contiguous span of printable non-surrogate BMP chars.
				if (c0 >= 0x20 && c0 !== 0x7f && (c0 < 0xd800 || c0 > 0xdfff)) {
					const start = i;
					i++;
					while (i < len) {
						const c = text.charCodeAt(i);
						if (c < 0x20 || c === 0x7f || (c >= 0xd800 && c <= 0xdfff)) break;
						i++;
					}
					this.putSpan(text, start, i);
					continue;
				}
				if (c0 === 0x0a) {
					// A newline starts the next line at its start, as a terminal turns
					// it into \r\n (onlcr) and as a log written to a file means.
					this.lineFeed();
					this.col = 0;
					i++;
					continue;
				}
				if (c0 === 0x1b) {
					// Fast path for complete CSI sequences within this write (especially SGR \x1b[...m).
					if (i + 1 < len && text.charCodeAt(i + 1) === 0x5b) {
						let j = i + 2;
						while (j < len) {
							const cc = text.charCodeAt(j);
							if (cc < 0x20 || cc > 0x3f) break;
							j++;
						}
						if (j < len) {
							const finalCode = text.charCodeAt(j);
							if (finalCode < 0xd800 || finalCode > 0xdfff) {
								if (
									finalCode === 0x6d || // 'm' (SGR colors)
									(j > i + 2 &&
										(text.charCodeAt(i + 2) === 0x3f ||
											text.charCodeAt(i + 2) === 0x3e ||
											text.charCodeAt(i + 2) === 0x3d))
								) {
									i = j + 1;
									continue;
								}
								this.params = j > i + 2 ? text.slice(i + 2, j) : "";
								this.applyCsi(finalCode);
								i = j + 1;
								continue;
							}
						}
					}
					this.state = EscState.Escape;
					i++;
					continue;
				}
				if (c0 === 0x0d) {
					this.col = 0;
					i++;
					continue;
				}
				if (c0 === 0x08) {
					if (this.col > 0) this.col--;
					i++;
					continue;
				}
				if (c0 === 0x09) {
					this.col = Math.min(((this.col >> 3) + 1) << 3, MAX_COLS);
					i++;
					continue;
				}
				if (c0 < 0x20 || c0 === 0x7f) {
					// other controls (BEL, SI, SO, NUL) print nothing
					i++;
					continue;
				}
				// Surrogate code unit (0xd800..0xdfff): match `for (const ch of text)`.
				if (c0 >= 0xd800 && c0 <= 0xdbff && i + 1 < len) {
					const c1 = text.charCodeAt(i + 1);
					if (c1 >= 0xdc00 && c1 <= 0xdfff) {
						this.putCodePoint(text.slice(i, i + 2));
						i += 2;
						continue;
					}
				}
				this.putCodePoint(text[i]!);
				i++;
				continue;
			}

			if (this.state === EscState.OSC) {
				while (i < len) {
					const c = text.charCodeAt(i);
					if (c === 0x07) {
						this.state = EscState.Ground;
						i++;
						break;
					}
					if (c === 0x1b) {
						this.state = EscState.OSCEsc;
						i++;
						break;
					}
					i++;
				}
				continue;
			}

			if (this.state === EscState.CSI) {
				const start = i;
				while (i < len) {
					const c = text.charCodeAt(i);
					if (c < 0x20 || c > 0x3f) break;
					i++;
				}
				if (i > start) this.params += text.slice(start, i);
				if (i < len) {
					const c = text.charCodeAt(i);
					i += this.codePointUnits(text, i, len);
					this.finishCsi(c);
				}
				continue;
			}

			const c = text.charCodeAt(i);
			i += this.codePointUnits(text, i, len);
			if (this.state === EscState.Escape) {
				this.escapeChar(c);
			} else if (this.state === EscState.OSCEsc) {
				// ESC \ ends it; any other ESC starts a new sequence.
				if (c === 0x5c) {
					this.state = EscState.Ground;
				} else {
					this.state = EscState.Escape;
					this.escapeChar(c);
				}
			} else {
				// EscState.Charset
				this.state = EscState.Ground;
			}
		}
		this.curTs = prev;
	}

	private codePointUnits(text: string, i: number, len: number): number {
		const c0 = text.charCodeAt(i);
		if (c0 >= 0xd800 && c0 <= 0xdbff && i + 1 < len) {
			const c1 = text.charCodeAt(i + 1);
			if (c1 >= 0xdc00 && c1 <= 0xdfff) return 2;
		}
		return 1;
	}

	private slotOf(logicalRow: number): number {
		return (this.head + logicalRow) & WINDOW_MASK;
	}

	private ensureCells(logicalRow: number): string[] {
		const slot = this.slotOf(logicalRow);
		const r = this.rows[slot]!;
		if (typeof r !== "string") return r;
		const arr: string[] = [];
		for (let k = 0; k < r.length; k++) arr.push(r[k]!);
		this.rows[slot] = arr;
		return arr;
	}

	private escapeChar(code: number): void {
		this.state = EscState.Ground;
		switch (code) {
			case 0x5b: // '['
				this.state = EscState.CSI;
				this.params = "";
				return;
			case 0x5d: // ']'
				this.state = EscState.OSC;
				return;
			case 0x28: // '('
			case 0x29: // ')'
			case 0x2a: // '*'
			case 0x2b: // '+'
			case 0x23: // '#'
			case 0x25: // '%'
				this.state = EscState.Charset;
				return;
			case 0x37: // '7': save the cursor
				this.save();
				return;
			case 0x38: // '8': restore it
				this.restore();
				return;
			case 0x4d: // 'M': reverse index: up a row
				this.up(1);
				return;
			case 0x45: // 'E': next line
				this.lineFeed();
				this.col = 0;
				return;
			case 0x44: // 'D': index: down a row
				this.lineFeed();
				return;
		}
		// ESC =, and the rest change nothing seen here
	}

	private param(i: number, def: number): number {
		return parseCsiParam(this.params, i, def);
	}

	private finishCsi(finalCode: number): void {
		this.state = EscState.Ground;
		const lead = this.params.charCodeAt(0);
		if (lead === 0x3f || lead === 0x3e || lead === 0x3d) {
			return; // private modes: cursor visibility, alternate screens and the like
		}
		this.applyCsi(finalCode);
	}

	private applyCsi(finalCode: number): void {
		switch (finalCode) {
			case 0x41: // 'A': cursor up
				this.up(this.param(0, 1));
				break;
			case 0x42: // 'B'
			case 0x65: // 'e': cursor down
				this.down(this.param(0, 1));
				break;
			case 0x43: // 'C'
			case 0x61: // 'a': cursor forward
				this.col = Math.min(this.col + this.param(0, 1), MAX_COLS);
				break;
			case 0x44: // 'D': cursor back
				this.col = Math.max(0, this.col - this.param(0, 1));
				break;
			case 0x45: // 'E': next line
				this.down(this.param(0, 1));
				this.col = 0;
				break;
			case 0x46: // 'F': previous line
				this.up(this.param(0, 1));
				this.col = 0;
				break;
			case 0x47: // 'G'
			case 0x60: // '`': column
				this.col = this.param(0, 1) - 1;
				break;
			case 0x48: // 'H'
			case 0x66: {
				// 'f': position on the screen: its last SCREEN_ROWS rows
				const top = Math.max(0, this.count - SCREEN_ROWS);
				this.row = top + Math.min(this.param(0, 1), SCREEN_ROWS) - 1;
				while (this.row >= this.count) {
					const s = this.slotOf(this.count);
					this.rows[s] = "";
					this.rowTs[s] = 0;
					this.count++;
				}
				this.col = this.param(1, 1) - 1;
				break;
			}
			case 0x73: // 's'
				this.save();
				break;
			case 0x75: // 'u'
				this.restore();
				break;
			case 0x4b: // 'K': erase in line
				this.eraseLine(this.param(0, 0));
				break;
			case 0x4a: // 'J': erase in display
				this.eraseDisplay(this.param(0, 0));
				break;
			case 0x50: {
				// 'P': delete characters
				const slot = this.slotOf(this.row);
				const r = this.rows[slot]!;
				if (this.col < r.length) {
					const del = Math.min(this.param(0, 1), r.length - this.col);
					if (typeof r === "string") {
						this.rows[slot] = r.slice(0, this.col) + r.slice(this.col + del);
					} else {
						r.splice(this.col, del);
					}
					this.touchRow(this.row);
				}
				break;
			}
			case 0x58: {
				// 'X': erase characters
				const slot = this.slotOf(this.row);
				const r = this.rows[slot]!;
				const end = Math.min(this.col + this.param(0, 1), r.length);
				if (this.col < end) {
					if (typeof r === "string") {
						this.rows[slot] = r.slice(0, this.col) + " ".repeat(end - this.col) + r.slice(end);
					} else {
						for (let k = this.col; k < end; k++) r[k] = " ";
					}
				}
				this.touchRow(this.row);
				break;
			}
		}
		// m (colors), h and l (modes), r (scroll region), and the rest change
		// nothing seen here.
	}

	private touchRow(row: number): void {
		if (this.curTs > 0 && row >= 0 && row < this.count) {
			this.rowTs[this.slotOf(row)] = this.curTs;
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

	private putSpan(text: string, start: number, end: number): void {
		if (this.col >= MAX_COLS || start >= end) return;
		const len = Math.min(end - start, MAX_COLS - this.col);
		const slot = this.slotOf(this.row);
		const r = this.rows[slot]!;
		if (typeof r !== "string") {
			while (r.length < this.col) r.push(" ");
			for (let k = 0; k < len; k++) {
				r[this.col + k] = text[start + k]!;
			}
			this.touchRow(this.row);
			this.col += len;
			return;
		}
		const slice = start === 0 && len === text.length ? text : text.slice(start, start + len);
		if (this.col === r.length) {
			this.rows[slot] = r.length === 0 ? slice : r + slice;
		} else if (this.col > r.length) {
			const pad = " ".repeat(this.col - r.length);
			this.rows[slot] = r.length === 0 ? pad + slice : r + pad + slice;
		} else {
			const tailStart = this.col + len;
			if (this.col === 0 && tailStart >= r.length) {
				this.rows[slot] = slice;
			} else if (tailStart >= r.length) {
				this.rows[slot] = r.slice(0, this.col) + slice;
			} else {
				this.rows[slot] = r.slice(0, this.col) + slice + r.slice(tailStart);
			}
		}
		this.touchRow(this.row);
		this.col += len;
	}

	private putCodePoint(ch: string): void {
		if (this.col >= MAX_COLS) return;
		const r = this.ensureCells(this.row);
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
		const curSlot = this.slotOf(this.row);
		if (this.curTs > 0 && this.rowTs[curSlot] === 0) {
			this.rowTs[curSlot] = this.curTs;
		}
		this.row++;
		if (this.row === this.count) {
			if (this.count < WINDOW) {
				const s = this.slotOf(this.count);
				this.rows[s] = "";
				this.rowTs[s] = 0;
				this.count++;
			} else {
				const oldest = this.head;
				this.emit(rowLine(this.rows[oldest]!), this.rowTs[oldest]!);
				this.rows[oldest] = "";
				this.rowTs[oldest] = 0;
				this.head = (oldest + 1) & WINDOW_MASK;
				this.row--;
				this.savedRow--;
			}
		}
	}

	private up(k: number): void {
		this.row = Math.max(0, this.row - k);
	}

	private down(k: number): void {
		this.row = Math.min(this.count - 1, this.row + k);
	}

	private eraseLine(mode: number): void {
		const slot = this.slotOf(this.row);
		const r = this.rows[slot]!;
		if (mode === 0) {
			if (this.col < r.length) {
				if (typeof r === "string") {
					this.rows[slot] = r.slice(0, this.col);
				} else {
					r.length = this.col;
				}
			}
		} else if (mode === 1) {
			const end = Math.min(this.col + 1, r.length);
			if (end > 0) {
				if (typeof r === "string") {
					this.rows[slot] = " ".repeat(end) + r.slice(end);
				} else {
					for (let k = 0; k < end; k++) r[k] = " ";
				}
			}
		} else {
			this.rows[slot] = ""; // the cursor stays where it is
		}
		this.touchRow(this.row);
	}

	private eraseDisplay(mode: number): void {
		if (mode === 0) {
			this.eraseLine(0);
			for (let i = this.row + 1; i < this.count; i++) {
				const s = this.slotOf(i);
				this.rows[s] = "";
				this.rowTs[s] = 0;
			}
		} else if (mode === 1) {
			for (let i = 0; i < this.row; i++) {
				const s = this.slotOf(i);
				this.rows[s] = "";
				this.rowTs[s] = 0;
			}
			this.eraseLine(1);
		} else {
			// A cleared screen keeps what scrolled before it: drop the window's
			// rows, as a reader of the log would not see them again.
			for (let i = 0; i < this.count; i++) {
				const s = this.slotOf(i);
				this.rows[s] = "";
				this.rowTs[s] = 0;
			}
		}
	}

	private lastLiveRow(): number {
		let last = this.count - 1;
		while (last > this.row && this.rows[this.slotOf(last)]!.length === 0) last--;
		if (last === this.row && this.rows[this.slotOf(last)]!.length === 0) last--;
		return last;
	}

	/** Emits the live window's rows, as the output ended: nothing can redraw them now. */
	flush(): void {
		const last = this.lastLiveRow();
		for (let i = 0; i <= last; i++) {
			const s = this.slotOf(i);
			this.emit(rowLine(this.rows[s]!), this.rowTs[s]!);
		}
		for (let i = 0; i < this.count; i++) {
			const s = this.slotOf(i);
			this.rows[s] = "";
			this.rowTs[s] = 0;
		}
		this.head = 0;
		this.count = 1;
		this.row = 0;
		this.col = 0;
	}
}

const UTF8_FATAL_DECODER = new TextDecoder("utf-8", { fatal: true, ignoreBOM: true });

export function chunkNeedsSettle(data: Uint8Array): boolean {
	return data.includes(0x1b) || data.includes(0x0d) || data.includes(0x08);
}

export function chunksNeedSettle(chunks: TimedOutputChunk[]): boolean {
	for (const c of chunks) {
		if (chunkNeedsSettle(c.data)) {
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
 * Streams lines out of ordered output chunks, settling terminal redraws unless
 * `raw` is true (or no chunk contains ESC, CR, or BS).
 */
export function forEachChunkLine(
	chunks: TimedOutputChunk[],
	raw: boolean,
	emit: (line: string, ts: number) => void,
): void {
	const decoder = new GoUtf8Decoder();
	if (!raw && chunksNeedSettle(chunks)) {
		const screen = new Screen(emit);
		// Streaming throughout: a rune split across chunks joins up, and one
		// left incomplete at the end is dropped, as Go's Screen drops it.
		for (const c of chunks) {
			screen.write(decoder.decode(c.data), c.receivedAt);
		}
		screen.flush();
		return;
	}
	let cur = "";
	let curTs = 0;
	const feedPlain = (text: string, ts: number) => {
		let pos = 0;
		while (pos < text.length) {
			const nl = text.indexOf("\n", pos);
			if (nl === -1) {
				cur = cur.length === 0 ? text.slice(pos) : cur + text.slice(pos);
				if (ts > 0) curTs = ts;
				break;
			}
			const line = cur.length === 0 ? text.slice(pos, nl) : cur + text.slice(pos, nl);
			if (ts > 0) curTs = ts;
			emit(line, curTs);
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
		emit(cur, curTs);
	}
}

/**
 * Stateful streaming line scanner across paginated output chunks.
 * Holds at most `WINDOW` lines in RAM so multi-page CommandDO reads never
 * buffer a full 32 MiB log while still settling terminal redraws (ESC/CR/BS)
 * across the live `WINDOW` rows if control sequences appear mid-stream.
 */
export class ChunkLineScanner {
	private readonly decoder = new GoUtf8Decoder();
	private screen: Screen | null = null;
	private readonly pending: Array<{ text: string; ts: number }> = [];
	private pendingHead = 0;
	private cur = "";
	private curTs = 0;

	constructor(
		private readonly raw: boolean,
		private readonly emit: (line: string, ts: number) => void,
	) {}

	private pushPlainLine(text: string, ts: number): void {
		if (this.raw) {
			this.emit(text, ts);
			return;
		}
		if (this.pending.length < WINDOW) {
			this.pending.push({ text, ts });
			return;
		}
		const oldest = this.pending[this.pendingHead]!;
		this.emit(oldest.text, oldest.ts);
		this.pending[this.pendingHead] = { text, ts };
		this.pendingHead = (this.pendingHead + 1) & WINDOW_MASK;
	}

	private feedPlain(text: string, ts: number): void {
		let pos = 0;
		while (pos < text.length) {
			const nl = text.indexOf("\n", pos);
			if (nl === -1) {
				this.cur = this.cur.length === 0 ? text.slice(pos) : this.cur + text.slice(pos);
				if (ts > 0) this.curTs = ts;
				break;
			}
			const line = this.cur.length === 0 ? text.slice(pos, nl) : this.cur + text.slice(pos, nl);
			if (ts > 0) this.curTs = ts;
			this.pushPlainLine(line, this.curTs);
			this.cur = "";
			this.curTs = 0;
			pos = nl + 1;
		}
	}

	private switchToScreen(): Screen {
		const screen = new Screen(this.emit);
		const n = this.pending.length;
		for (let i = 0; i < n; i++) {
			const idx = (this.pendingHead + i) % n;
			const p = this.pending[idx]!;
			screen.write(`${p.text}\n`, p.ts);
		}
		this.pending.length = 0;
		this.pendingHead = 0;
		if (this.cur.length > 0) {
			screen.write(this.cur, this.curTs);
			this.cur = "";
			this.curTs = 0;
		}
		this.screen = screen;
		return screen;
	}

	push(chunk: TimedOutputChunk): void {
		const decoded = this.decoder.decode(chunk.data);
		if (this.screen) {
			this.screen.write(decoded, chunk.receivedAt);
			return;
		}
		if (!this.raw && chunkNeedsSettle(chunk.data)) {
			const screen = this.switchToScreen();
			screen.write(decoded, chunk.receivedAt);
			return;
		}
		this.feedPlain(decoded, chunk.receivedAt);
	}

	flush(): void {
		if (this.screen) {
			this.screen.flush();
			return;
		}
		const tailText = this.decoder.flush();
		if (tailText) this.feedPlain(tailText, 0);
		const n = this.pending.length;
		for (let i = 0; i < n; i++) {
			const idx = (this.pendingHead + i) % n;
			const p = this.pending[idx]!;
			this.emit(p.text, p.ts);
		}
		this.pending.length = 0;
		this.pendingHead = 0;
		if (this.cur.length > 0) {
			this.emit(this.cur, this.curTs);
			this.cur = "";
			this.curTs = 0;
		}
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
	let rawLines: string[];
	let rawTimestamps: number[];
	if (tail > 0) {
		// Keep only the newest `tail` lines in a bounded ring so large logs
		// do not retain every earlier line in isolate memory (and small logs
		// do not pre-allocate `tail` slots).
		const ringLines: string[] = [];
		const ringTs: number[] = [];
		let ringHead = 0;
		forEachChunkLine(chunks, false, (line, ts) => {
			if (ringLines.length < tail) {
				ringLines.push(line);
				ringTs.push(ts);
			} else {
				ringLines[ringHead] = line;
				ringTs[ringHead] = ts;
				ringHead = ringHead + 1 === tail ? 0 : ringHead + 1;
			}
		});
		if (ringHead === 0) {
			rawLines = ringLines;
			rawTimestamps = ringTs;
		} else {
			rawLines = ringLines.slice(ringHead).concat(ringLines.slice(0, ringHead));
			rawTimestamps = ringTs.slice(ringHead).concat(ringTs.slice(0, ringHead));
		}
	} else {
		rawLines = [];
		rawTimestamps = [];
		forEachChunkLine(chunks, false, (line, ts) => {
			rawLines.push(line);
			rawTimestamps.push(ts);
		});
	}

	let startIdx = 0;
	let cut = alreadyCut;
	if (maxBytes > 0) {
		let used = 0;
		let keepFrom = rawLines.length;
		for (let i = rawLines.length - 1; i >= startIdx; i--) {
			const sz = utf8ByteLength(rawLines[i]!) + 1;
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
