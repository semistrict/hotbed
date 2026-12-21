// The cases of internal/settle's settle_test.go, so stored output the
// controller settles reads as the worker's live output does.
import { describe, expect, it } from "vite-plus/test";
import {
	extractLogLines,
	GoUtf8Decoder,
	MAX_COLS,
	Screen,
	utf8SafePageLength,
	WINDOW,
	type TimedOutputChunk,
} from "../src/settle.ts";

function chunksOf(...parts: (string | Uint8Array)[]): TimedOutputChunk[] {
	let offset = 0;
	return parts.map((p, i) => {
		const data = typeof p === "string" ? new TextEncoder().encode(p) : p;
		const c = { offset, nextOffset: offset + data.byteLength, receivedAt: 1000 + i, data };
		offset = c.nextOffset;
		return c;
	});
}

function lines(...parts: (string | Uint8Array)[]): string[] {
	const out: string[] = [];
	const screen = new Screen((line) => out.push(line));
	const decoder = new TextDecoder("utf-8");
	for (const p of parts) {
		const bytes = typeof p === "string" ? new TextEncoder().encode(p) : p;
		screen.write(decoder.decode(bytes, { stream: true }));
	}
	screen.flush();
	return out;
}

describe("settle, as internal/settle", () => {
	it.each([
		["plain log passes line for line", "one\ntwo\n\nfour\n", ["one", "two", "", "four"]],
		["no final newline", "one\ntwo", ["one", "two"]],
		["empty", "", []],
		["carriage-return progress keeps its last state", "  10%\r  55%\r 100% done\n", [" 100% done"]],
		[
			"a shorter redraw over a longer one needs an erase",
			"downloading 9999 KB\r\x1b[Kdone\n",
			["done"],
		],
		["without the erase the old tail stays", "abcdef\rXY\n", ["XYcdef"]],
		["colors go", "\x1b[1;31merror\x1b[0m: bad\n", ["error: bad"]],
		[
			"OSC titles and hyperlinks go",
			"\x1b]0;title\x07\x1b]8;;http://x\x1b\\link\x1b]8;;\x1b\\\n",
			["link"],
		],
		[
			"multi-line progress redrawn by cursor up",
			"a: 1%\nb: 1%\n\x1b[2Aa: 100%\n\x1b[Kb: 100%\n",
			["a: 100%", "b: 100%"],
		],
		[
			"cursor up then erase below clears the redrawn rows",
			"x\nprogress 1\nprogress 2\n\x1b[2A\x1b[Jfinal\n",
			["x", "final"],
		],
		["backspace spinner", "working |\b/\b-\b\\\bdone\n", ["working done"]],
		["tabs move to the next stop", "a\tb\n", ["a       b"]],
		["private modes change nothing seen", "\x1b[?25lhidden cursor\x1b[?25h\n", ["hidden cursor"]],
		["UTF-8 passes", "héllo → ✓\n", ["héllo → ✓"]],
		["column move", "abc\x1b[1GX\n", ["Xbc"]],
		["trailing spaces trim", "padded   \n", ["padded"]],
		["CSI 2K erases the row and keeps the column", "abcdef\x1b[2KXY\n", ["      XY"]],
		["a charset escape consumes its designator", "\x1b(Bplain\x1b)0\n", ["plain"]],
		["other control bytes print nothing", "a\x00b\x07c\x0ed\x7fe\n", ["abcde"]],
		["CSI E and F move between lines", "one\ntwo\n\x1b[2Funo\x1b[1Edos\n", ["uno", "dos"]],
		["CSI H positions on the screen", "one\ntwo\n\x1b[1;1HONE\x1b[2;4H!\n", ["ONE", "two!"]],
		["CSI P deletes characters", "abcdef\r\x1b[2Pxy\n", ["xyef"]],
		["CSI X erases characters", "abcdef\r\x1b[2X\n", ["  cdef"]],
		["CSI 1K erases to the cursor", "abcdef\x1b[3G\x1b[1K\n", ["   def"]],
		["CSI 1J erases above", "one\ntwo\n\x1b[1J\n", ["", "", ""]],
		["ESC 7 and ESC 8 save and restore the cursor", "ab\x1b7\ncd\x1b8X\n", ["abX", "cd"]],
	])("%s", (_name, input, want) => {
		expect(lines(input)).toEqual(want);
	});

	it("settles writes split anywhere, even inside an escape sequence or a rune, as one write", () => {
		const input = new TextEncoder().encode(
			"\x1b[1;32mok\x1b[0m héllo ✓\r\x1b[Kfinal ✓\n\x1b]0;t\x07next\n",
		);
		const want = lines(input);
		expect(want).toEqual(["final ✓", "next"]);
		for (let cut = 1; cut < input.length; cut++) {
			expect(lines(input.subarray(0, cut), input.subarray(cut)), `split at ${cut}`).toEqual(want);
		}
	});

	it("settles rows that scroll out of the window, past the reach of a cursor up", () => {
		let input = "";
		for (let i = 0; i < WINDOW + 10; i++) input += `line ${i}\n`;
		input += "progress 50%\x1b[999A\r\x1b[Kchanged\n";
		const got = lines(input);
		expect(got.slice(0, 11)).toEqual(Array.from({ length: 11 }, (_, i) => `line ${i}`));
		expect(got[11]).toBe("changed");
		expect(got.at(-1)).toBe("progress 50%");
	});

	it("bounds a row at MAX_COLS whatever moves the cursor or writes past it", () => {
		for (const input of [
			"\x1b[99999999Gx\n",
			"\x1b[1099511627776Gx\n",
			"\x1b[9223372036854775807Cx\n",
			`${"y".repeat(MAX_COLS + 100)}\n`,
			`\t${"\x1b[99999999Cz".repeat(3)}\n`,
		]) {
			const got = lines(input);
			expect(got).toHaveLength(1);
			// Columns are code points, as Go counts runes.
			expect(Array.from(got[0]).length).toBeLessThanOrEqual(MAX_COLS);
		}
		expect(lines("\x1b[99999999Gx\n")).toEqual([`${" ".repeat(MAX_COLS - 1)}x`]);
		// A parameter past int64 is no number at all, as strconv.Atoi says: column 1.
		expect(lines("abc\x1b[99999999999999999999Gx\n")).toEqual(["xbc"]);
	});

	it("leaves the log lines around a status line drawn with save and restore", () => {
		const got = lines(
			"one\ntwo\n",
			"\x1b7\x1b[50;1H\x1b[Kbuilding 3/9\x1b8",
			"three\n",
			"\x1b[s\x1b[50;1H\x1b[K\x1b[u",
		);
		while (got.length > 3 && got.at(-1) === "") got.pop();
		expect(got).toEqual(["one", "two", "three"]);
	});

	it("stamps each line with the receive time of the chunk that last wrote it", () => {
		const got = extractLogLines(chunksOf("a: 1%\nb: 1%\n", "\x1b[2Aa: 100%\n\n", "tail"), 0, 0);
		expect(got.lines).toEqual(["a: 100%", "b: 1%", "tail"]);
		expect(got.lineTimestamps).toEqual([1001, 1000, 1002]);
	});

	it("preserves long plain-text lines verbatim (matching worker GetLogLines) and replaces invalid UTF-8", () => {
		const bigA = `${"a".repeat(614400)}\n`;
		const bigB = new Uint8Array(614402);
		bigB.fill("b".charCodeAt(0), 0, 614400);
		bigB[614400] = 0xff;
		bigB[614401] = 0x0a;
		const got = extractLogLines(chunksOf("first\n", bigA, bigB), 3, 1 << 20);
		expect(got.cut).toBe(true);
		expect(got.lines).toEqual([`${"b".repeat(614400)}\ufffd`]);
	});
});

describe("utf8SafePageLength (#16599)", () => {
	const enc = (s: string) => new TextEncoder().encode(s);

	it("avoids splitting 2-, 3-, and 4-byte UTF-8 sequences across page boundaries", () => {
		const sample = "A€B🚀éZ";
		const bytes = enc(sample);
		for (const maxBytes of [1, 2, 3, 4, 5, 6, 8]) {
			let out = "";
			let pos = 0;
			let steps = 0;
			while (pos < bytes.byteLength && steps < 50) {
				const n = utf8SafePageLength(bytes.subarray(pos), maxBytes, true);
				expect(n).toBeGreaterThan(0);
				out += new TextDecoder().decode(bytes.subarray(pos, pos + n));
				pos += n;
				steps++;
			}
			expect(pos).toBe(bytes.byteLength);
			expect(out).toBe(sample);
			expect(out).not.toContain("\ufffd");
		}
	});

	it("waits on a trailing partial UTF-8 sequence before EOF, then flushes at EOF", () => {
		const partial = new Uint8Array([0x41, 0xe2, 0x82]); // "A" + 2 of 3 bytes of €
		expect(utf8SafePageLength(partial, 10, false)).toBe(1);
		expect(utf8SafePageLength(partial.subarray(1), 10, false)).toBe(0);
		expect(utf8SafePageLength(partial.subarray(1), 10, true)).toBe(2);
	});

	it("guarantees forward progress on invalid UTF-8 and overlong/surrogate bytes", () => {
		const invalid = new Uint8Array([
			0xff,
			0xfe,
			0x80, // invalid lead & stray continuation
			0xe0,
			0x80,
			0xaf, // overlong 3-byte prefix
			0xed,
			0xa0,
			0x80, // UTF-16 surrogate
			0xe2,
			0x41, // truncated 3-byte followed by 'A'
		]);
		for (const maxBytes of [1, 2, 3]) {
			let pos = 0;
			let steps = 0;
			while (pos < invalid.byteLength && steps < 50) {
				const n = utf8SafePageLength(invalid.subarray(pos), maxBytes, true);
				expect(n).toBeGreaterThan(0);
				pos += n;
				steps++;
			}
			expect(pos).toBe(invalid.byteLength);
		}
	});
});

describe("GoUtf8Decoder fast path and UTF-8 byte-budget parity", () => {
	it("preserves UTF-8 BOM, handles split multi-byte runes and empty chunks, and emits one U+FFFD per invalid byte", () => {
		// Leading BOM (EF BB BF) must be preserved as U+FEFF, not stripped by TextDecoder.
		const bom = new Uint8Array([0xef, 0xbb, 0xbf, 0x61, 0x62]);
		const d1 = new GoUtf8Decoder();
		expect(d1.decode(bom) + d1.flush()).toBe("\ufeffab");

		// Multi-byte UTF-8 split across chunks with an empty chunk in between.
		const sample = new TextEncoder().encode("alpha é € 🚀 omega");
		for (let cut = 1; cut < sample.length; cut++) {
			const d = new GoUtf8Decoder();
			const out =
				d.decode(sample.subarray(0, cut)) +
				d.decode(new Uint8Array(0)) +
				d.decode(sample.subarray(cut)) +
				d.flush();
			expect(out).toBe("alpha é € 🚀 omega");
		}

		// Invalid sequences: overlong 3-byte (E0 80 AF -> 3 U+FFFD), surrogate (ED A0 80 -> 3 U+FFFD),
		// truncated 3-byte before ASCII (E2 41 -> U+FFFD + 'A'), stray high bytes (FF FE -> 2 U+FFFD).
		const mixed = new Uint8Array([
			0x68,
			0x69,
			0x20, // "hi "
			0xe0,
			0x80,
			0xaf, // overlong
			0xed,
			0xa0,
			0x80, // surrogate
			0xe2,
			0x41, // truncated + 'A'
			0xff,
			0xfe, // invalid
			0x21, // "!"
		]);
		const d2 = new GoUtf8Decoder();
		expect(d2.decode(mixed) + d2.flush()).toBe(
			"hi \ufffd\ufffd\ufffd\ufffd\ufffd\ufffd\ufffdA\ufffd\ufffd!",
		);
	});

	it("truncates multi-byte UTF-8 lines by exact UTF-8 byte length", () => {
		// "🚀" is 4 UTF-8 bytes (+1 for newline = 5 bytes), "€" is 3 (+1 = 4), "é" is 2 (+1 = 3).
		// Keeping last two lines needs 4 + 5 = 9 bytes; keeping all three needs 12 bytes.
		const got9 = extractLogLines(chunksOf("é\n€\n🚀\n"), 10, 9);
		expect(got9.lines).toEqual(["€", "🚀"]);
		expect(got9.cut).toBe(true);

		const got12 = extractLogLines(chunksOf("é\n€\n🚀\n"), 10, 12);
		expect(got12.lines).toEqual(["é", "€", "🚀"]);
		expect(got12.cut).toBe(false);
	});

	it("handles surrogate pairs, overwrites, erases, CSI params, and WINDOW wrap-around cleanly", () => {
		// Non-BMP emoji mixed with mid-line overwrites, CSI P/X, and CSI 0/1/2K.
		expect(lines("a🚀b🚀c\r\x1b[2GX\n")).toEqual(["aXb🚀c"]);
		expect(lines("a🚀bcde\x1b[2G\x1b[2P\n")).toEqual(["acde"]);
		expect(lines("a🚀bcde\x1b[2G\x1b[2X\n")).toEqual(["a  cde"]);
		expect(lines("a🚀bcde\x1b[3G\x1b[1K\n")).toEqual(["   cde"]);
		expect(lines("a🚀bcde\x1b[2G\x1b[0K\n")).toEqual(["a"]);
		// CSI parameter edge cases matching Go's strconv.Atoi + MAX_COLS clamp.
		expect(lines("abc\x1b[+2GX\n")).toEqual(["aXc"]);
		expect(lines("abc\x1b[-0GX\n")).toEqual(["Xbc"]);
		expect(lines("abc\x1b[-2GX\n")).toEqual(["Xbc"]);
		expect(lines("abc\x1b[0000000000000000000002GX\n")).toEqual(["aXc"]);
		expect(lines("abc\x1b[9223372036854775808GX\n")).toEqual(["Xbc"]);
		expect(lines("\x1b[9223372036854775807Gx\n")).toEqual([`${" ".repeat(MAX_COLS - 1)}x`]);

		// Scroll well past multiple WINDOW cycles with cursor-up redraws and SGR colors.
		const total = WINDOW * 3 + 17;
		let input = "";
		for (let i = 0; i < total; i++) {
			input += `\x1b[32mline ${i}\x1b[0m\n`;
		}
		input += "\x1b[3A\x1b[Kredrawn-3\n\n\nfinal\n";
		const settled = lines(input);
		expect(settled).toHaveLength(total + 1);
		expect(settled[0]).toBe("line 0");
		expect(settled[total - 3]).toBe("redrawn-3");
		expect(settled[total - 2]).toBe(`line ${total - 2}`);
		expect(settled[total - 1]).toBe(`line ${total - 1}`);
		expect(settled[total]).toBe("final");

		// Bounded tail ring in extractLogLines across multiple wrap-arounds (plain and settled).
		const plainChunks = chunksOf(Array.from({ length: 150 }, (_, i) => `row-${i}\n`).join(""));
		const plainTail = extractLogLines(plainChunks, 7, 0);
		expect(plainTail.cut).toBe(false);
		expect(plainTail.lines).toEqual(Array.from({ length: 7 }, (_, i) => `row-${143 + i}`));

		const ansiChunks = chunksOf(
			Array.from({ length: 150 }, (_, i) => `\x1b[1;33mrow-${i}\x1b[0m\n`).join(""),
		);
		const ansiTail = extractLogLines(ansiChunks, 7, 0);
		expect(ansiTail.cut).toBe(false);
		expect(ansiTail.lines).toEqual(Array.from({ length: 7 }, (_, i) => `row-${143 + i}`));
	});
});
