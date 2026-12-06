import { focusManager } from "@tanstack/react-query";

/** How long the cockpit goes without the viewer's input before it stops polling. */
export const IDLE_AFTER_MS = 10 * 60_000;

/** What counts as the viewer being there. */
const INPUT_EVENTS = ["pointerdown", "pointermove", "keydown", "wheel", "touchstart", "focus"];

/** Where the viewer's input and the tab's visibility are heard. */
export interface IdleSurface {
  win: EventTarget;
  doc: EventTarget & { visibilityState: DocumentVisibilityState };
}

/**
 * Has TanStack Query take the cockpit as unfocused while its tab is hidden
 * (as it does by default) and also once the viewer has done nothing in it
 * for idleAfterMs. Unfocused, every refetchInterval skips its fetches: a tab
 * left open polled the controller every second all night, and each poll
 * costs it reads. The viewer's next input focuses it again, and what went
 * stale refetches at once.
 */
export function pauseWhenIdle(
  idleAfterMs = IDLE_AFTER_MS,
  surface: IdleSurface = { win: window, doc: document },
): void {
  focusManager.setEventListener((setFocused) => {
    let lastInput = Date.now();
    let idle = false;
    let timer: ReturnType<typeof setTimeout> | undefined;
    const visible = () => surface.doc.visibilityState !== "hidden";
    const publish = () => setFocused(visible() && !idle);
    // One timer, re-armed for what is left when it fires: input only stamps
    // its time (pointermove comes many times a second).
    const check = () => {
      const left = lastInput + idleAfterMs - Date.now();
      if (left > 0) {
        timer = setTimeout(check, left);
        return;
      }
      timer = undefined;
      idle = true;
      publish();
    };
    const onInput = () => {
      lastInput = Date.now();
      if (timer === undefined) timer = setTimeout(check, idleAfterMs);
      if (idle) {
        idle = false;
        publish();
      }
    };
    const onVisibility = () => {
      if (visible()) {
        // Coming back to the tab is the viewer being there.
        lastInput = Date.now();
        if (timer === undefined) timer = setTimeout(check, idleAfterMs);
        idle = false;
      }
      publish();
    };
    for (const e of INPUT_EVENTS) surface.win.addEventListener(e, onInput, { passive: true });
    surface.doc.addEventListener("visibilitychange", onVisibility);
    timer = setTimeout(check, idleAfterMs);
    return () => {
      for (const e of INPUT_EVENTS) surface.win.removeEventListener(e, onInput);
      surface.doc.removeEventListener("visibilitychange", onVisibility);
      clearTimeout(timer);
    };
  });
}
