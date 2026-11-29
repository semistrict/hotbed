import { describe, expect, it } from "vitest";
import { commandSlug, newCommandId } from "../src/ids.ts";

describe("commandSlug & newCommandId", () => {
	it("slugifies descriptions consistently with Go worker.CommandSlug", () => {
		expect(commandSlug("")).toBe("");
		expect(commandSlug("   ")).toBe("");
		expect(commandSlug("!!!")).toBe("");
		expect(commandSlug("Run Tests!")).toBe("run-tests");
		expect(commandSlug("Run Integration Tests!")).toBe("run-integration");
		expect(commandSlug("  Vite   Dev   Server (port 5173)  ")).toBe("vite-dev-server");
		expect(commandSlug("cargo_nextest/full")).toBe("cargo-nextest");
		expect(commandSlug("run full end-to-end integration test suite across all packages")).toBe(
			"run-full-end-to",
		);
		expect(commandSlug("a".repeat(60))).toBe("a".repeat(16));
	});

	it("generates slug-<4 base32> IDs when description is given and 8-char random IDs otherwise", () => {
		expect(newCommandId("Vite Dev Server")).toMatch(/^vite-dev-server-[a-z2-7]{4}$/);
		expect(newCommandId("")).toMatch(/^[a-z2-7]{8}$/);
		expect(newCommandId()).toMatch(/^[a-z2-7]{8}$/);
	});
});
