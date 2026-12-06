import { focusManager } from "@tanstack/react-query";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { pauseWhenIdle, type IdleSurface } from "./idle";

function surface(): IdleSurface {
  const doc = Object.assign(new EventTarget(), { visibilityState: "visible" as DocumentVisibilityState });
  return { win: new EventTarget(), doc };
}

beforeEach(() => {
  vi.useFakeTimers();
});

afterEach(() => {
  // Back to a listener that never decides, so other tests see the default.
  focusManager.setEventListener(() => () => {});
  focusManager.setFocused(undefined);
  vi.useRealTimers();
});

// TanStack Query skips every refetchInterval tick while focusManager says
// unfocused, and refetches what went stale when it says focused again (its
// observers start no intervals outside a browser, so the focus is what is
// tested here).
it("unfocuses the cockpit once the viewer has been idle, and focuses it again on their input", async () => {
  const s = surface();
  pauseWhenIdle(10_000, s);
  const changes: boolean[] = [];
  const unsubscribe = focusManager.subscribe((focused) => changes.push(focused));
  try {
    await vi.advanceTimersByTimeAsync(9_999);
    expect(focusManager.isFocused()).toBe(true);
    expect(changes).toEqual([]);

    await vi.advanceTimersByTimeAsync(1);
    expect(focusManager.isFocused()).toBe(false);
    await vi.advanceTimersByTimeAsync(60_000);
    expect(changes).toEqual([false]);

    s.win.dispatchEvent(new Event("pointermove"));
    expect(focusManager.isFocused()).toBe(true);
    expect(changes).toEqual([false, true]);
    // Input while there changes nothing.
    s.win.dispatchEvent(new Event("pointermove"));
    expect(changes).toEqual([false, true]);
  } finally {
    unsubscribe();
  }
});

it("counts idleness from the viewer's last input, and a hidden tab as unfocused", async () => {
  const s = surface();
  pauseWhenIdle(10_000, s);
  await vi.advanceTimersByTimeAsync(6_000);
  s.win.dispatchEvent(new Event("keydown"));
  await vi.advanceTimersByTimeAsync(9_999);
  expect(focusManager.isFocused()).toBe(true);
  await vi.advanceTimersByTimeAsync(1);
  expect(focusManager.isFocused()).toBe(false);

  // Coming back to the tab wakes it; hiding it unfocuses it at once.
  s.doc.visibilityState = "hidden";
  s.doc.dispatchEvent(new Event("visibilitychange"));
  expect(focusManager.isFocused()).toBe(false);
  s.doc.visibilityState = "visible";
  s.doc.dispatchEvent(new Event("visibilitychange"));
  expect(focusManager.isFocused()).toBe(true);
  s.doc.visibilityState = "hidden";
  s.doc.dispatchEvent(new Event("visibilitychange"));
  expect(focusManager.isFocused()).toBe(false);
});
