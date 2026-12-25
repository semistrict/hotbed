import { create } from "@bufbuild/protobuf";
import { env, runDurableObjectAlarm, runInDurableObject } from "cloudflare:test";
import { describe, expect, it, vi } from "vite-plus/test";
import type { ControllerDO, ControllerEnv } from "../src/controller-do.ts";
import { StampSchema, type Stamp } from "../src/gen/hotbed/v1/hotbed_pb.ts";
import { handleTestHarness, TestOverrides, type TestHarnessHost } from "../src/test-harness.ts";

describe("test harness", () => {
	it("pauses the maintenance alarm when a test asks, so a moved clock never races it", async () => {
		const overrides = new TestOverrides();
		const host = {
			overrides,
			runtime: () => ({ ctrl: { clusterId: "c1" } }),
		} as unknown as TestHarnessHost;
		const post = (body: unknown) =>
			handleTestHarness(
				host,
				new Request("https://controller.test/__test/config", {
					method: "POST",
					body: JSON.stringify(body),
				}),
				new URL("https://controller.test/__test/config"),
			);
		expect(await (await post({ maintenanceAlarm: false })).json()).toEqual({
			ok: true,
			clusterId: "c1",
		});
		expect(overrides.maintenancePaused).toBe(true);

		const stub = (env as unknown as ControllerEnv).CONTROLLER.getByName("harness-alarm");
		const ran = await runInDurableObject(stub, async (instance: ControllerDO, state) => {
			const internals = instance as unknown as { test: TestOverrides };
			internals.test.maintenancePaused = true;
			await state.storage.setAlarm(Date.now());
			return vi.spyOn(instance, "runMaintenance");
		});
		await runDurableObjectAlarm(stub);
		expect(ran).not.toHaveBeenCalled();

		await post({ maintenanceAlarm: true });
		expect(overrides.maintenancePaused).toBe(false);
	});

	it("memoizes ensureAlarm across repeated calls while still shortening idle alarms on active work", async () => {
		const stub = (env as unknown as ControllerEnv).CONTROLLER.getByName("alarm-memoize");
		await runInDurableObject(stub, async (instance: ControllerDO, state) => {
			const internals = instance as unknown as {
				ensureAlarm: () => Promise<void>;
				store: {
					projects: {
						add: (name: string, remotes: string[], by: Stamp) => void;
					};
					sessions: {
						start: (
							id: string,
							agent: string,
							project: string,
							t3: { id: string; url: string },
							nowMs: number,
						) => void;
						hasLive: () => boolean;
					};
				};
			};
			expect(internals.store.sessions.hasLive()).toBe(false);

			const getAlarmSpy = vi.spyOn(state.storage, "getAlarm");
			const setAlarmSpy = vi.spyOn(state.storage, "setAlarm");

			// Start a live session so desiredAlarmDelayMs returns ACTIVE_ALARM_MS (15s).
			internals.store.projects.add(
				"demo",
				[],
				create(StampSchema, { at: BigInt(Date.now()), session: "test" }),
			);
			internals.store.sessions.start("sess-1", "agent", "demo", { id: "", url: "" }, Date.now());
			expect(internals.store.sessions.hasLive()).toBe(true);

			// First call queries storage and sets the active alarm; concurrent + subsequent
			// calls hit the in-memory fast path without touching DO storage.
			await Promise.all([
				internals.ensureAlarm(),
				internals.ensureAlarm(),
				internals.ensureAlarm(),
			]);
			expect(getAlarmSpy).toHaveBeenCalledTimes(1);
			expect(setAlarmSpy).toHaveBeenCalledTimes(1);

			await internals.ensureAlarm();
			await internals.ensureAlarm();
			expect(getAlarmSpy).toHaveBeenCalledTimes(1);
			expect(setAlarmSpy).toHaveBeenCalledTimes(1);
		});
	});

	it("keeps an alarm while a cloud provider's secret is set, so strays are swept with no node left", async () => {
		const stub = (env as unknown as ControllerEnv).CONTROLLER.getByName("alarm-cloud");
		await runInDurableObject(stub, async (instance: ControllerDO) => {
			const internals = instance as unknown as {
				desiredAlarmDelayMs: () => number | null;
				builds: { needsBackgroundRefresh: () => boolean };
				store: {
					cloud: {
						putSecret: (row: {
							name: string;
							value: string;
							updatedAt: number;
							updatedBy: string;
						}) => void;
						deleteSecret: (name: string) => boolean;
					};
				};
			};
			vi.spyOn(internals.builds, "needsBackgroundRefresh").mockReturnValue(false);
			expect(internals.desiredAlarmDelayMs()).toBeNull();
			internals.store.cloud.putSecret({ name: "aws", value: "k", updatedAt: 1, updatedBy: "t" });
			expect(internals.desiredAlarmDelayMs()).toBe(60_000);
			internals.store.cloud.deleteSecret("aws");
			expect(internals.desiredAlarmDelayMs()).toBeNull();
		});
	});
});
