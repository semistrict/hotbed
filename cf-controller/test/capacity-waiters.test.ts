import { describe, expect, it, vi } from "vite-plus/test";
import { CapacityWaiters, type CapacityWait } from "../src/capacity-waiters.ts";

function setup(priorities: Record<string, number> = {}) {
	const clock = { now: 1_000 };
	const freed = vi.fn();
	const waiters = new CapacityWaiters(
		() => clock.now,
		(id) => priorities[id] ?? 0,
		freed,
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

	it("matches architectures as scheduled CI asks", () => {
		const { waiters, wait } = setup();
		waiters.turn().wait(wait("owl", { arch: " AMD64 " }));
		expect(waiters.waitingFor("amd64")).toBe(true);
		expect(waiters.waitingFor("arm64")).toBe(false);
		expect(waiters.waitingFor("")).toBe(true);
	});
});
