import { describe, expect, it } from "vitest";
import { redirectSystemPath } from "../../app/+native-intent";

describe("iOS Universal Link native-intent routing", () => {
  it("routes universal links directly to matching Expo Router screens", () => {
    expect(redirectSystemPath({ path: "https://hotbed.semistrict.com/questions/715", initial: true })).toBe(
      "/questions/715",
    );
    expect(redirectSystemPath({ path: "https://hotbed.semistrict.com/board/12637", initial: false })).toBe(
      "/board/12637",
    );
    expect(redirectSystemPath({ path: "https://hotbed.semistrict.com/commands/cmd_1", initial: false })).toBe(
      "/commands/cmd_1",
    );
    expect(redirectSystemPath({ path: "https://hotbed.semistrict.com/sessions/noted-koala", initial: false })).toBe(
      "/sessions/noted-koala",
    );
    expect(redirectSystemPath({ path: "https://hotbed.semistrict.com/reviews/12", initial: false })).toBe(
      "/reviews/12",
    );
    expect(redirectSystemPath({ path: "https://hotbed.semistrict.com/ci/run-1?job=test", initial: false })).toBe(
      "/ci/run-1?job=test",
    );
    expect(redirectSystemPath({ path: "https://hotbed.semistrict.com/nodes/ubu1", initial: false })).toBe(
      "/nodes/ubu1",
    );
    expect(redirectSystemPath({ path: "hotbed://tasks?tab=blocked", initial: true })).toBe(
      "/(tabs)/board?view=tasks&tab=blocked",
    );
  });

  it("hands desktop-only routes off to /open-web", () => {
    expect(redirectSystemPath({ path: "https://hotbed.semistrict.com/admin-explorer", initial: true })).toBe(
      "/open-web?url=https%3A%2F%2Fhotbed.semistrict.com%2Fadmin-explorer&path=%2Fadmin-explorer",
    );
  });
});
