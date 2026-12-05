import { describe, expect, it } from "vitest";
import { buildPersistentAgentAvatar, resolvePersistentAgentAvatarSeed } from "./persistentAgentAvatar";

describe("persistentAgentAvatar", () => {
  it("generates deterministic SVG specs for a given seed", () => {
    const a = buildPersistentAgentAvatar("Storage Expert:thread-1");
    const b = buildPersistentAgentAvatar("Storage Expert:thread-1");
    const c = buildPersistentAgentAvatar("CI Watchdog:thread-2");
    expect(a).toEqual(b);
    expect(a.viewBox).toBe("0 0 32 32");
    expect(a.shapes.length).toBeGreaterThan(3);
    expect(a).not.toEqual(c);
  });

  it("resolves avatar seed consistently with Dockyard 7", () => {
    expect(
      resolvePersistentAgentAvatarSeed({
        id: 1,
        slug: "storage-expert",
        name: "Storage Expert",
        t3codeThreadId: "thread-abc",
        avatarSeed: "custom-seed",
      }),
    ).toBe("custom-seed");
    expect(
      resolvePersistentAgentAvatarSeed({
        id: 1,
        slug: "storage-expert",
        name: "Storage Expert",
        t3codeThreadId: "thread-abc",
      }),
    ).toBe("Storage Expert:thread-abc");
    expect(
      resolvePersistentAgentAvatarSeed({
        id: 7,
        slug: "helper",
        name: "Helper",
      }),
    ).toBe("Helper:7");
  });
});
