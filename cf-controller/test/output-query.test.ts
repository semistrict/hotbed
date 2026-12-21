import { create, type MessageInitShape } from "@bufbuild/protobuf";
import { describe, expect, it } from "vite-plus/test";
import {
	CommandState,
	FinishedCommandSchema,
	QueryOutputRequestSchema,
} from "../src/gen/hotbed/v1/hotbed_pb.ts";
import { ErrorCode, HotbedError } from "../src/errors.ts";
import { queryStoredOutput, queryStoredOutputPages } from "../src/output-query.ts";
import type { TimedOutputChunk } from "../src/settle.ts";

const enc = new TextEncoder();

function chunksOf(text: string, receivedAt = 1_700_000_000_000): TimedOutputChunk[] {
	const data = enc.encode(text);
	return [{ offset: 0, nextOffset: data.byteLength, receivedAt, data }];
}

const finishedOk = create(FinishedCommandSchema, {
	state: CommandState.SUCCEEDED,
	exitCode: 0,
	reason: "",
});

describe("queryStoredOutput", () => {
	it("settles terminal redraws by default and preserves raw lines with raw=true", () => {
		const chunks = chunksOf("step 1\nloading 10%\rloading 100%\ndone\n");

		const settled = queryStoredOutput(
			create(QueryOutputRequestSchema, { id: "c1" }),
			chunks,
			finishedOk,
		);
		expect(settled.state).toBe(CommandState.SUCCEEDED);
		expect(settled.exitCode).toBe(0);
		expect(settled.totalLines).toBe(3n);
		expect(settled.nextLine).toBe(3n);
		expect(settled.lines.map((l) => [l.number, l.text])).toEqual([
			[1n, "step 1"],
			[2n, "loading 100%"],
			[3n, "done"],
		]);

		const raw = queryStoredOutput(
			create(QueryOutputRequestSchema, { id: "c1", raw: true }),
			chunks,
			finishedOk,
		);
		expect(raw.lines[1].text).toBe("loading 10%\rloading 100%");
	});

	it("supports from/to/after paging, head/tail, and omitted hints", () => {
		const text = Array.from({ length: 10 }, (_, i) => `line ${i + 1}`).join("\n") + "\n";
		const chunks = chunksOf(text);

		const head = queryStoredOutput(
			create(QueryOutputRequestSchema, { id: "c2", head: 3 }),
			chunks,
			finishedOk,
		);
		expect(head.lines.map((l) => l.text)).toEqual(["line 1", "line 2", "line 3"]);
		expect(head.omitted).toContain("showing lines 1–3 of the 10 in range; 7 not shown");

		const tail = queryStoredOutput(
			create(QueryOutputRequestSchema, { id: "c2", tail: 2 }),
			chunks,
			finishedOk,
		);
		expect(tail.lines.map((l) => l.text)).toEqual(["line 9", "line 10"]);

		const page = queryStoredOutput(
			create(QueryOutputRequestSchema, { id: "c2", from: 4n, to: 6n }),
			chunks,
			finishedOk,
		);
		expect(page.lines.map((l) => [l.number, l.text])).toEqual([
			[4n, "line 4"],
			[5n, "line 5"],
			[6n, "line 6"],
		]);
		expect(page.omitted).toBe("");

		const after = queryStoredOutput(
			create(QueryOutputRequestSchema, { id: "c2", after: 8n }),
			chunks,
			finishedOk,
		);
		expect(after.lines.map((l) => l.number)).toEqual([9n, 10n]);
	});

	it("supports grep, exclude, ignoreCase, context, and until/wait on finished logs", () => {
		const chunks = chunksOf("alpha\nWARN noise\nERROR real boom\ncontext after\nomega\n");

		const res = queryStoredOutput(
			create(QueryOutputRequestSchema, {
				id: "c3",
				grep: ["error"],
				exclude: ["noise"],
				ignoreCase: true,
				context: 1,
			}),
			chunks,
			finishedOk,
		);
		expect(res.matches).toBe(1n);
		// Line 2 ("WARN noise") is excluded even as context.
		expect(res.lines.map((l) => [l.number, l.text, l.match])).toEqual([
			[3n, "ERROR real boom", true],
			[4n, "context after", false],
		]);

		const matchedUntil = queryStoredOutput(
			create(QueryOutputRequestSchema, { id: "c3", until: "boom" }),
			chunks,
			finishedOk,
		);
		expect(matchedUntil.waited).toBe("matched");
		expect(matchedUntil.matches).toBe(1n);
		expect(matchedUntil.lines.map((l) => l.number)).toEqual([3n]);

		const endedUntil = queryStoredOutput(
			create(QueryOutputRequestSchema, { id: "c3", until: "never-seen" }),
			chunks,
			finishedOk,
		);
		expect(endedUntil.waited).toBe("ended");

		const waited = queryStoredOutput(
			create(QueryOutputRequestSchema, { id: "c3", wait: true }),
			chunks,
			finishedOk,
		);
		expect(waited.waited).toBe("ended");
	});

	it("rejects conflicting or invalid query arguments", () => {
		const chunks = chunksOf("ok\n");
		const bad = (req: MessageInitShape<typeof QueryOutputRequestSchema>) => {
			try {
				queryStoredOutput(create(QueryOutputRequestSchema, { id: "c4", ...req }), chunks);
				return null;
			} catch (err) {
				return err;
			}
		};
		const both = bad({ head: 5, tail: 5 });
		expect(both).toBeInstanceOf(HotbedError);
		expect((both as HotbedError).code).toBe(ErrorCode.InvalidArgs);

		const badRe = bad({ grep: ["[unclosed"] });
		expect(badRe).toBeInstanceOf(HotbedError);
		expect((badRe as HotbedError).code).toBe(ErrorCode.InvalidArgs);
	});

	it("handles streaming grep with context, overlapping windows, maxLines cap, and tail+context", () => {
		// 30 lines with matches at 3, 5, 10, 11, 20, 25 and excluded noise on line 4 and 24.
		const rawLines = Array.from({ length: 30 }, (_, idx) => {
			const n = idx + 1;
			if (n === 4 || n === 24) return `noise line ${n}`;
			if (n === 3 || n === 5 || n === 10 || n === 11 || n === 20 || n === 25) {
				return `HIT line ${n}`;
			}
			return `plain line ${n}`;
		});
		const chunks = chunksOf(`${rawLines.join("\n")}\n`);

		// Forward grep with head=1, context=2: match 5 falls within match 3's after-context
		// so it is emitted as non-match context (matching two-pass semantics), while line 4 is excluded.
		const headCtx = queryStoredOutput(
			create(QueryOutputRequestSchema, {
				id: "c5",
				grep: ["HIT"],
				exclude: ["noise"],
				head: 1,
				context: 2,
			}),
			chunks,
			finishedOk,
		);
		expect(headCtx.matches).toBe(6n);
		expect(headCtx.lines.map((l) => [Number(l.number), l.match])).toEqual([
			[1, false],
			[2, false],
			[3, true],
			[5, false],
		]);
		expect(headCtx.omitted).toContain("showing 1 of 6 matches (5 not shown");

		// Forward grep capped by maxLines mid-window reports omitted context/matches cleanly.
		const capped = queryStoredOutput(
			create(QueryOutputRequestSchema, {
				id: "c5",
				grep: ["HIT"],
				exclude: ["noise"],
				head: 4,
				context: 1,
				maxLines: 5,
			}),
			chunks,
			finishedOk,
		);
		expect(capped.matches).toBe(6n);
		expect(capped.lines.map((l) => [Number(l.number), l.match])).toEqual([
			[2, false],
			[3, true],
			[5, true],
			[6, false],
			[9, false],
		]);
		expect(capped.omitted).toContain("showing 2 of 6 matches (4 not shown");

		// Tail grep without context (single-pass ring).
		const tailNoCtx = queryStoredOutput(
			create(QueryOutputRequestSchema, {
				id: "c5",
				grep: ["HIT"],
				tail: 2,
			}),
			chunks,
			finishedOk,
		);
		expect(tailNoCtx.matches).toBe(6n);
		expect(tailNoCtx.lines.map((l) => [Number(l.number), l.match])).toEqual([
			[20, true],
			[25, true],
		]);
		expect(tailNoCtx.omitted).toContain("showing 2 of 6 matches (4 not shown");

		// Tail grep with context (two-pass streaming, excluded line 24 omitted).
		const tailCtx = queryStoredOutput(
			create(QueryOutputRequestSchema, {
				id: "c5",
				grep: ["HIT"],
				exclude: ["noise"],
				tail: 2,
				context: 1,
			}),
			chunks,
			finishedOk,
		);
		expect(tailCtx.matches).toBe(6n);
		expect(tailCtx.lines.map((l) => [Number(l.number), l.match])).toEqual([
			[19, false],
			[20, true],
			[21, false],
			[25, true],
			[26, false],
		]);
		expect(tailCtx.omitted).toContain("showing 2 of 6 matches (4 not shown");

		// Until + tail + context: matched switches to grep, unmatched falls back to plain tail.
		const untilTailMatch = queryStoredOutput(
			create(QueryOutputRequestSchema, {
				id: "c5",
				until: "HIT",
				exclude: ["noise"],
				tail: 1,
				context: 1,
			}),
			chunks,
			finishedOk,
		);
		expect(untilTailMatch.waited).toBe("matched");
		expect(untilTailMatch.matches).toBe(6n);
		expect(untilTailMatch.lines.map((l) => [Number(l.number), l.match])).toEqual([
			[25, true],
			[26, false],
		]);

		const untilTailMiss = queryStoredOutput(
			create(QueryOutputRequestSchema, {
				id: "c5",
				until: "NEVER_PRESENT",
				tail: 2,
				context: 1,
			}),
			chunks,
			finishedOk,
		);
		expect(untilTailMiss.waited).toBe("ended");
		expect(untilTailMiss.matches).toBeUndefined();
		expect(untilTailMiss.lines.map((l) => Number(l.number))).toEqual([29, 30]);

		// Overlapping tail+context windows (matches at 10, 11, 20, 25 with context=3 and maxLines cap):
		// verifies single-pass TailGrepCollector preserves deduplicated order, match flags,
		// excluded-line skipping, and maxLines cap semantics.
		const overlapTail = queryStoredOutput(
			create(QueryOutputRequestSchema, {
				id: "c5",
				grep: ["HIT"],
				exclude: ["noise"],
				tail: 4,
				context: 2,
			}),
			chunks,
			finishedOk,
		);
		expect(overlapTail.matches).toBe(6n);
		expect(overlapTail.lines.map((l) => [Number(l.number), l.match])).toEqual([
			[8, false],
			[9, false],
			[10, true],
			[11, true],
			[12, false],
			[13, false],
			[18, false],
			[19, false],
			[20, true],
			[21, false],
			[22, false],
			[23, false],
			[25, true],
			[26, false],
			[27, false],
		]);
		expect(overlapTail.omitted).toContain("showing 4 of 6 matches (2 not shown");

		const cappedTail = queryStoredOutput(
			create(QueryOutputRequestSchema, {
				id: "c5",
				grep: ["HIT"],
				exclude: ["noise"],
				tail: 4,
				context: 2,
				maxLines: 5,
			}),
			chunks,
			finishedOk,
		);
		expect(cappedTail.matches).toBe(6n);
		expect(cappedTail.lines.map((l) => [Number(l.number), l.match])).toEqual([
			[8, false],
			[9, false],
			[10, true],
			[11, true],
			[12, false],
		]);
		expect(cappedTail.omitted).toContain("showing 2 of 6 matches (4 not shown");
	});

	it("queryStoredOutputPages matches queryStoredOutput across paginated plain, redraw, and grep queries and validates args before pulling pages", async () => {
		const enc = new TextEncoder();
		const lines = Array.from({ length: 120 }, (_, i) => `row-${i + 1}\n`);
		lines[90] = "spinner 10%\rspinner 100% HIT\n";
		lines[91] = "\x1b[32mgreen HIT\x1b[0m\n";
		const allChunks: TimedOutputChunk[] = [];
		let off = 0;
		for (let i = 0; i < lines.length; i += 10) {
			const data = enc.encode(lines.slice(i, i + 10).join(""));
			allChunks.push({
				offset: off,
				nextOffset: off + data.byteLength,
				receivedAt: 1000 + i,
				data,
			});
			off += data.byteLength;
		}
		async function* asPages() {
			for (let i = 0; i < allChunks.length; i += 3) {
				yield allChunks.slice(i, i + 3);
			}
		}

		const req = create(QueryOutputRequestSchema, {
			id: "c-paged",
			grep: ["HIT"],
			context: 1,
		});
		const syncRes = queryStoredOutput(req, allChunks, finishedOk);
		const pagedRes = await queryStoredOutputPages(req, asPages(), finishedOk);
		expect(pagedRes).toEqual(syncRes);

		// Invalid args must reject before reading page 0.
		let pulled = 0;
		async function* spyPages() {
			pulled++;
			yield allChunks;
		}
		await expect(
			queryStoredOutputPages(
				create(QueryOutputRequestSchema, { id: "c-bad", head: 5, tail: 5 }),
				spyPages(),
				finishedOk,
			),
		).rejects.toThrow(/both ends/);
		expect(pulled).toBe(0);
	});
});
