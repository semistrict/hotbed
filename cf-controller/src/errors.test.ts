import { describe, expect, it } from "vite-plus/test";
import { isRetryableDurableObjectError } from "./errors.ts";

describe("isRetryableDurableObjectError", () => {
	it("recognizes retryable, overloaded, reset, and network-lost DO errors", () => {
		expect(
			isRetryableDurableObjectError(Object.assign(new Error("boom"), { retryable: true })),
		).toBe(true);
		expect(
			isRetryableDurableObjectError(Object.assign(new Error("busy"), { overloaded: true })),
		).toBe(true);
		expect(
			isRetryableDurableObjectError(
				new Error("Durable Object reset because its code was updated."),
			),
		).toBe(true);
		expect(isRetryableDurableObjectError(new Error("Network connection lost."))).toBe(true);
		expect(isRetryableDurableObjectError(new Error("invalid argument"))).toBe(false);
		expect(isRetryableDurableObjectError(null)).toBe(false);
	});
});
