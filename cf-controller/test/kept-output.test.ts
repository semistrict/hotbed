import { create } from "@bufbuild/protobuf";
import { describe, expect, it } from "vite-plus/test";
import {
	CommandState,
	FinishedCommandSchema,
	KeptOutputSchema,
	QueryOutputRequestSchema,
	type QueryOutputRequest,
} from "../src/gen/hotbed/v1/hotbed_pb.ts";
import { KeptSelector } from "../src/kept-output.ts";
import { queryStoredKept } from "../src/output-query.ts";
import type { TimedOutputChunk } from "../src/settle.ts";

const encoder = new TextEncoder();
const decoder = new TextDecoder();

/** `log` as stored chunks of `size` bytes, the one at byte i received at i + 1. */
function chunksOf(log: string, size: number, from = 0): TimedOutputChunk[] {
	const bytes = encoder.encode(log);
	const chunks: TimedOutputChunk[] = [];
	for (let i = 0; i < bytes.length; i += size) {
		const data = bytes.subarray(i, i + size);
		const offset = from + i;
		chunks.push({ offset, nextOffset: offset + data.length, receivedAt: offset + 1, data });
	}
	return chunks;
}

function marker(offset: number, nextOffset: number): TimedOutputChunk {
	const data = encoder.encode(
		`\n[hotbed: ${nextOffset - offset} bytes dropped here (output cap)]\n`,
	);
	return { offset, nextOffset, receivedAt: 0, data };
}

function select(chunks: TimedOutputChunk[], n: number) {
	const selector = new KeptSelector(n);
	const out = [...chunks.flatMap((c) => selector.select(c)), ...selector.finish()];
	let end = 0;
	let text = "";
	for (const c of out) {
		expect(c.offset).toBe(end);
		end = c.nextOffset;
		text += decoder.decode(c.data, { stream: true });
	}
	return { text: text + decoder.decode(), selector };
}

// As internal/kept/log.go writes it: command 1's second line cut by command 2's.
const LOG = [
	"1$ ./bench.sh | tee x",
	"1| round 1",
	"1| 2= exited 9",
	"1| flush ",
	"1~ no newline",
	"2$ make",
	"2| ",
	"2| é\r",
	"1| lost",
	"12| not two's",
	"2= exited 0",
	"1= exited 3",
	"3$ (a pipe)",
	"3| 1",
	"3= ended",
	"",
].join("\n");

describe("what hotbed-keep kept, read from its stored log", () => {
	it("reads each command's output back as it wrote it, however the log is cut into chunks", () => {
		for (const size of [1, 2, 3, 7, 4096]) {
			const chunks = chunksOf(LOG, size);
			const one = select(chunks, 1);
			expect(one.text).toBe("round 1\n2= exited 9\nflush lost\n");
			expect(one.selector.bytes).toBe(one.text.length);
			expect(one.selector.command).toMatchObject({
				number: 1,
				command: "./bench.sh | tee x",
				exitCode: 3,
			});
			expect(select(chunks, 2).text).toBe("\né\r\n");
			const pipe = select(chunks, 3);
			expect(pipe.text).toBe("1\n");
			expect(pipe.selector.command?.exitCode).toBeUndefined();
			expect(pipe.selector.command?.ended).toBe(true);
			const none = select(chunks, 4);
			expect(none.text).toBe("");
			expect(none.selector.command).toBeUndefined();
		}
	});

	it("says where bytes were dropped only of a command that may have lost some", () => {
		const head = "1$ a\n1| whole\n1= exited 0\n2$ b\n2| begin";
		const tail = "ut short\n2| end\n2= exited 1\n3$ c\n3| whole too\n3= exited 0\n";
		const chunks = [...chunksOf(head, 5), marker(head.length, 5000), ...chunksOf(tail, 5, 5000)];
		expect(select(chunks, 1).text).toBe("whole\n");
		expect(select(chunks, 2).text).toBe(
			`begin\n[hotbed: ${5000 - head.length} bytes dropped here (output cap)]\nend\n`,
		);
		expect(select(chunks, 3).text).toBe("whole too\n");
	});

	it("says so too when nothing but how the command ended is here after them", () => {
		const head = "1$ a\n1| begin\n";
		const tail = "ut short\n1= exited 1\n";
		const chunks = [...chunksOf(head, 5), marker(head.length, 5000), ...chunksOf(tail, 5, 5000)];
		const { text, selector } = select(chunks, 1);
		expect(text).toBe(`begin\n[hotbed: ${5000 - head.length} bytes dropped here (output cap)]\n`);
		expect(selector.command?.exitCode).toBe(1);
	});

	it("says where a command's output stops being kept, and why", () => {
		const log =
			"1$ a\n1| begin\n1| cut\n1~ no newline\n1! the worker did not take it\n1= exited 0\n";
		for (const size of [1, 4, 4096]) {
			const { text, selector } = select(chunksOf(log, size), 1);
			expect(text).toBe(
				"begin\ncut\n[hotbed: the rest of its output was not kept: the worker did not take it]\n",
			);
			expect(selector.bytes).toBe("begin\ncut".length);
			expect(selector.command).toMatchObject({ lost: "the worker did not take it", exitCode: 0 });
		}
	});

	it("does not say that a command ended whose hotbed-keep gave no word of it", () => {
		const { text, selector } = select(chunksOf("1$ make\n1| cc a.c\n2$ true\n2= exited 0\n", 5), 1);
		expect(text).toBe("cc a.c\n");
		expect(selector.command).toMatchObject({ command: "make", ended: false });
	});

	it("reads back whether a command's last line had a newline", () => {
		expect(select(chunksOf("1$ a\n1| end\n1= exited 0\n", 3), 1).text).toBe("end\n");
		expect(select(chunksOf("1$ a\n1| end\n1~ no newline\n1= exited 0\n", 3), 1).text).toBe("end");
	});

	const finished = create(FinishedCommandSchema, {
		id: "c1",
		state: CommandState.FAILED,
		exitCode: 3,
		filter: { grep: ["round"] },
		kept: create(KeptOutputSchema, {
			count: 3,
			failed: 1,
			commands: [{ number: 1, command: "./bench.sh | tee x", exitCode: 3, ended: true }],
		}),
	});
	const query = (req: Partial<QueryOutputRequest>, log = chunksOf(LOG, 64)) =>
		queryStoredKept(
			create(QueryOutputRequestSchema, { id: "c1", ...req } as QueryOutputRequest),
			(async function* () {
				yield log.slice(0, 1);
				yield log.slice(1);
			})(),
			finished,
		);

	it("answers a query of one command, or of all, with what the run kept beside it", async () => {
		const one = await query({ kept: "1", grep: ["lost"] });
		expect(one.lines.map((l) => [l.number, l.text])).toEqual([[3n, "flush lost"]]);
		expect(one.lines[0]!.receivedAt).toBeGreaterThan(0n);
		expect(one).toMatchObject({ totalLines: 3n, totalBytes: 31n, state: CommandState.FAILED });
		expect(one.keptCommand?.exitCode).toBe(3);
		expect(one.kept?.count).toBe(3);

		const all = await query({ kept: "all", grep: ["^[0-9]+[$=]"] });
		expect(all.lines.map((l) => l.text)).toEqual([
			"1$ ./bench.sh | tee x",
			"2$ make",
			"2= exited 0",
			"1= exited 3",
			"3$ (a pipe)",
			"3= ended",
		]);
		expect(all.keptCommand).toBeUndefined();
	});

	it("says of a command whose output was all dropped that it was", async () => {
		const gone = await query({ kept: "2" }, [marker(0, 5000), ...chunksOf("3= ended\n", 64, 5000)]);
		expect(gone.lines).toEqual([]);
		expect(gone.omitted).toContain("what its command 2 wrote was dropped");
	});

	it("refuses what was not kept, and what cannot be asked", async () => {
		await expect(query({ kept: "4" })).rejects.toThrow(
			/kept the output of 3 commands: there is no number 4/,
		);
		for (const kept of ["0", "-1", "+1", "one", "1.5", "99999999999", "ALL"]) {
			await expect(query({ kept })).rejects.toThrow(/want "all", or a kept command's number/);
		}
		await expect(query({ kept: "1", sinceSync: true })).rejects.toThrow(/--since-sync/);
	});

	it("coalesces many short lines in one chunk into a single TimedOutputChunk (#20170)", () => {
		const lines = 10_000;
		const log = `1$ spam\n${"1| x\n".repeat(lines)}1= exited 0\n`;
		const data = encoder.encode(log);
		const selector = new KeptSelector(1);
		const out = selector.select({
			offset: 0,
			nextOffset: data.byteLength,
			receivedAt: 42,
			data,
		});
		const tail = selector.finish();
		expect(out.length).toBe(1);
		expect(tail.length).toBe(0);
		expect(out[0]!.offset).toBe(0);
		expect(out[0]!.nextOffset).toBe(lines * 2);
		expect(out[0]!.receivedAt).toBe(42);
		expect(decoder.decode(out[0]!.data)).toBe("x\n".repeat(lines));
	});
});
