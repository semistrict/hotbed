import { create, type MessageInitShape } from "@bufbuild/protobuf";
import { describe, expect, it } from "vite-plus/test";
import {
	CommandState,
	FinishedCommandSchema,
	QueryOutputRequestSchema,
} from "../src/gen/hotbed/v1/hotbed_pb.ts";
import { ErrorCode, HotbedError } from "../src/errors.ts";
import { queryStoredOutput } from "../src/output-query.ts";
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
});
