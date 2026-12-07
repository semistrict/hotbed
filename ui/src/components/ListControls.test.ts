import { describe, expect, it } from "vitest";
import { facetCounts } from "./ListControls";

describe("facetCounts", () => {
  it("counts each value, most common first, skipping empty ones", () => {
    expect(facetCounts(["b", "a", "", "b"], (x) => x)).toEqual([
      { value: "b", label: "b", count: 2 },
      { value: "a", label: "a", count: 1 },
    ]);
  });
});
