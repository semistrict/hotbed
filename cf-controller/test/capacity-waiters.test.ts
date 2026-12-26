import { describe, expect, it, vi } from "vite-plus/test";
import type { MetaKV } from "../src/builds.ts";
import { CapacityWaiters, type CapacityWait } from "../src/capacity-waiters.ts";

function setup(priorities: Record<string, number> = {}, memory?: MetaKV, now = 1_000) {
	const clock = { now };
	const freed = vi.fn();
	const waiters = new CapacityWaiters(
		() => clock.now,
		(id) => priorities[id] ?? 0,
		freed,
		memory,
	);
	const wait = (session: string, over: Partial<CapacityWait> = {}): CapacityWait => ({
		session,
		arch: "",
		hosts: ["a"],
		untilMs: clock.now + 10_000,
		...over,
	});
	return { clock, freed, priorities, waiters, wait };
}

describe("CapacityWaiters", () => {
	it("keeps a full node's room for the highest priority above the run's", () => {
		const { waiters, wait } = setup({ high: 10, urgent: 20, low: -10 });
		for (const s of ["low", "plain", "high", "urgent"]) waiters.turn().wait(wait(s));
		const urgent = { session: "urgent", priority: 20 };
		expect(waiters.keptFor("a", "plain")).toEqual(urgent);
		expect(waiters.keptFor("a", "high")).toEqual(urgent);
		expect(waiters.keptFor("a", "urgent")).toBeUndefined();
		expect(waiters.next("a")).toEqual(urgent);
		expect(waiters.keptFor("b", "plain")).toBeUndefined();
		expect(waiters.next("b")).toBeUndefined();
	});

	it("lets runs of one priority race, as before sessions had any", () => {
		const { waiters, wait } = setup({ low: -10 });
		waiters.turn().wait(wait("one"));
		expect(waiters.keptFor("a", "two")).toBeUndefined();
		expect(waiters.keptFor("a", "low")).toEqual({ session: "one", priority: 0 });
	});

	it("goes by the priority a waiting session has now", () => {
		const { priorities, waiters, wait } = setup();
		waiters.turn().wait(wait("elk"));
		expect(waiters.keptFor("a", "owl")).toBeUndefined();
		priorities.elk = 10;
		expect(waiters.keptFor("a", "owl")?.session).toBe("elk");
		// Nor does it yield to itself.
		expect(waiters.keptFor("a", "elk")).toBeUndefined();
	});

	it("keeps the place of a session's other run once one is placed", () => {
		const { waiters, wait } = setup({ elk: 10 });
		const [one, two] = [waiters.turn(), waiters.turn()];
		one.wait(wait("elk"));
		two.wait(wait("elk"));
		one.done("elk");
		expect(waiters.keptFor("a", "owl")?.session).toBe("elk");
		two.done("elk");
		expect(waiters.keptFor("a", "owl")).toBeUndefined();
	});

	it("keeps the session's place between a refusal and its retry, for a while", () => {
		const { clock, waiters, wait } = setup({ elk: 10 });
		const refused = waiters.turn();
		refused.wait(wait("elk"));
		refused.retry(wait("elk"));
		refused.end();
		expect(waiters.keptFor("a", "owl")?.session).toBe("elk");

		const again = waiters.turn();
		again.wait(wait("elk"));
		again.done("elk");
		expect(waiters.keptFor("a", "owl")).toBeUndefined();

		waiters.turn().retry(wait("elk"));
		clock.now += 10_000;
		expect(waiters.keptFor("a", "owl")).toBeUndefined();
		expect(waiters.waitingFor("")).toBe(false);
	});

	it("wakes the others only when room kept from them is freed", () => {
		const { freed, waiters, wait } = setup({ elk: 10 });
		const [raised, plain] = [waiters.turn(), waiters.turn()];
		raised.wait(wait("elk"));
		plain.wait(wait("owl"));
		plain.done("owl");
		expect(freed).not.toHaveBeenCalled();
		plain.wait(wait("owl"));
		raised.done("elk");
		expect(freed).toHaveBeenCalledOnce();
	});

	describe("across a controller's restart (#20327)", () => {
		function kv() {
			const values = new Map<string, string>();
			const set = vi.fn((key: string, value: string) => void values.set(key, value));
			return { get: (key: string) => values.get(key) ?? null, set };
		}
		const raised = () => ({ elk: 10 });

		it("keeps raised sessions' places for a while, whichever client is back first", () => {
			const memory = kv();
			const before = setup(raised(), memory);
			for (const host of ["a", "b"]) {
				before.waiters.turn().wait(before.wait("elk", { hosts: [host] }));
			}
			before.waiters.turn().wait(before.wait("owl", { hosts: ["c"] }));

			const back = setup(raised(), memory);
			expect(back.waiters.next("a")).toEqual({ session: "elk", priority: 10 });
			expect(back.waiters.keptFor("a", "elk")).toBeUndefined();
			expect(back.waiters.next("c")).toBeUndefined();
			// One is placed; the other's client is still to ask.
			const turn = back.waiters.turn();
			turn.wait(back.wait("elk"));
			turn.done("elk");
			expect(back.waiters.next("b")?.session).toBe("elk");

			back.clock.now += 29_999;
			expect(back.waiters.next("b")?.session).toBe("elk");
			back.clock.now += 1;
			expect(back.waiters.next("a")).toBeUndefined();
			expect(back.waiters.next("b")).toBeUndefined();
		});

		it("remembers no place that was given up", () => {
			const memory = kv();
			const before = setup(raised(), memory);
			const turn = before.waiters.turn();
			turn.wait(before.wait("elk"));
			turn.done("elk");
			expect(setup(raised(), memory).waiters.next("a")).toBeUndefined();
		});

		it("does not put off the end of a place with every restart", () => {
			const memory = kv();
			const before = setup(raised(), memory);
			before.waiters.turn().wait(before.wait("elk"));
			const start = before.clock.now;
			for (const [after, kept] of [
				[0, true],
				[25_000, true],
				[31_000, false],
			] as const) {
				const again = setup(raised(), memory, start + after);
				if (after > 0) expect(!!again.waiters.next("a")).toBe(kept);
			}
		});

		it("remembers the place of a session raised between a refusal and its retry", () => {
			const memory = kv();
			const before = setup({}, memory);
			before.waiters.turn().retry(before.wait("elk"));
			expect(setup(raised(), memory).waiters.next("a")).toBeUndefined();
			before.priorities.elk = 10;
			before.waiters.remember();
			expect(setup(raised(), memory).waiters.next("a")?.session).toBe("elk");
		});

		it("writes only when a raised session's place changes", () => {
			const memory = kv();
			const { waiters, wait } = setup(raised(), memory);
			const plain = waiters.turn();
			plain.wait(wait("owl"));
			plain.done("owl");
			expect(memory.set).not.toHaveBeenCalled();
			const turn = waiters.turn();
			for (let i = 0; i < 3; i++) turn.wait(wait("elk", { untilMs: 20_000 + i }));
			turn.retry(wait("elk"));
			expect(memory.set).toHaveBeenCalledOnce();
		});
	});

	it("matches architectures as scheduled CI asks", () => {
		const { waiters, wait } = setup();
		waiters.turn().wait(wait("owl", { arch: " AMD64 " }));
		expect(waiters.waitingFor("amd64")).toBe(true);
		expect(waiters.waitingFor("arm64")).toBe(false);
		expect(waiters.waitingFor("")).toBe(true);
	});
});
