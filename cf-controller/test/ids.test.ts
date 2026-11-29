import { describe, expect, it } from "vitest";
import { commandSlug, newCommandId } from "../src/ids.ts";

describe("commandSlug & newCommandId", () => {
	it("slugifies descriptions consistently with Go worker.CommandSlug", () => {
		expect(commandSlug("")).toBe("");
		expect(commandSlug("   ")).toBe("");
		expect(commandSlug("!!!")).toBe("");
		expect(commandSlug("Run Integration Tests!")).toBe("run-integration-tests");
		expect(commandSlug("  Vite   Dev   Server (port 5173)  ")).toBe("vite-dev-server-port-5173");
		expect(commandSlug("cargo_nextest/full")).toBe("cargo-nextest-full");
		expect(commandSlug("run full end-to-end integration test suite across all packages")).toBe(
			"run-full-end-to-end-integration-test",
		);
		expect(commandSlug("a".repeat(60))).toBe("a".repeat(40));
	});

	it("generates slug-<6 base32> IDs when description is given and 8-char random IDs otherwise", () => {
		expect(newCommandId("Vite Dev Server")).toMatch(/^vite-dev-server-[a-z2-7]{6}$/);
		expect(newCommandId("")).toMatch(/^[a-z2-7]{8}$/);
		expect(newCommandId()).toMatch(/^[a-z2-7]{8}$/);
	});
});
