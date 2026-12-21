import { useEffect, useState } from "react";
import { duration, hhmm } from "./format";

/** Formats a duration in milliseconds using Hotbed's standard duration formatter. */
export function durationMs(ms: number | bigint): string {
  const v = Number(ms);
  if (!Number.isFinite(v) || v < 0) return "—";
  return duration(v / 1000);
}

/**
 * Returns live elapsed ms for a running CI run/job (now - startedAt), or the
 * recorded durationMs once completed.
 */
export function liveElapsedMs(
  status: string,
  startedAt: number | bigint,
  recordedDurationMs: number | bigint,
  nowMs: number,
): number {
  const rec = Number(recordedDurationMs);
  const start = Number(startedAt);
  if (status === "running" && start > 0) {
    return Math.max(0, nowMs - start);
  }
  return Number.isFinite(rec) && rec > 0 ? rec : 0;
}

export interface ETAInfo {
  label: string;
  sub?: string;
  /** 0..1 progress fraction when an estimate is available, or null when unknown. */
  progress: number | null;
  over: boolean;
}

export function formatCIETA(opts: {
  status: string;
  elapsedMs: number;
  estimatedTotalMs: number;
  estimatedEndAt?: number;
  endedAt?: number;
  nowMs: number;
}): ETAInfo {
  const { status, elapsedMs, estimatedTotalMs, estimatedEndAt = 0, endedAt = 0, nowMs } = opts;
  if (status === "completed") {
    return {
      label: endedAt > 0 ? `ended ${hhmm(endedAt)}` : "completed",
      progress: 1,
      over: false,
    };
  }
  if (status === "queued") {
    return estimatedTotalMs > 0
      ? { label: `~${durationMs(estimatedTotalMs)} typ`, progress: 0, over: false }
      : { label: "queued", progress: null, over: false };
  }
  // Running
  if (estimatedEndAt > 0) {
    const rem = estimatedEndAt - nowMs;
    if (rem > 0) {
      const denom = Math.max(estimatedTotalMs, elapsedMs + rem);
      return {
        label: `~${durationMs(rem)} left`,
        sub: `≈${hhmm(estimatedEndAt)}`,
        progress: denom > 0 ? Math.min(0.99, elapsedMs / denom) : null,
        over: false,
      };
    }
    const overBy = Math.max(0, -rem);
    return {
      label: overBy >= 1000 ? `over est (+${durationMs(overBy)})` : "finishing soon",
      sub: estimatedTotalMs > 0 ? `typ ${durationMs(estimatedTotalMs)}` : undefined,
      progress: 1,
      over: overBy >= 1000,
    };
  }
  if (estimatedTotalMs > 0) {
    const rem = estimatedTotalMs - elapsedMs;
    if (rem > 0) {
      return {
        label: `~${durationMs(rem)} left`,
        sub: `≈${hhmm(nowMs + rem)}`,
        progress: Math.min(0.99, elapsedMs / estimatedTotalMs),
        over: false,
      };
    }
    const overBy = -rem;
    return {
      label: overBy >= 1000 ? `over est (+${durationMs(overBy)})` : "finishing soon",
      sub: `typ ${durationMs(estimatedTotalMs)}`,
      progress: 1,
      over: overBy >= 1000,
    };
  }
  return { label: "no baseline yet", progress: null, over: false };
}

interface VisibilityDoc {
  hidden?: boolean;
  addEventListener?: (type: string, listener: () => void) => void;
  removeEventListener?: (type: string, listener: () => void) => void;
}

/**
 * Ticks Date.now() every `intervalMs` while `active` is true, pausing while a
 * browser tab is hidden and snapping immediately when it becomes visible.
 */
export function useNow(active: boolean, intervalMs = 1000): number {
  const [now, setNow] = useState(() => Date.now());
  useEffect(() => {
    if (!active) return;
    const doc = (globalThis as { document?: VisibilityDoc }).document ?? null;
    let id: ReturnType<typeof globalThis.setInterval> | undefined;
    const start = () => {
      if (id !== undefined) return;
      setNow(Date.now());
      id = globalThis.setInterval(() => setNow(Date.now()), intervalMs);
    };
    const stop = () => {
      if (id === undefined) return;
      globalThis.clearInterval(id);
      id = undefined;
    };
    const onVisibility = () => {
      if (doc?.hidden) stop();
      else start();
    };
    if (!doc?.hidden) start();
    doc?.addEventListener?.("visibilitychange", onVisibility);
    return () => {
      stop();
      doc?.removeEventListener?.("visibilitychange", onVisibility);
    };
  }, [active, intervalMs]);
  return now;
}
