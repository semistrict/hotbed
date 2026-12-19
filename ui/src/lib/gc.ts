import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { fetchJson } from "./http";

export interface GcKindUsage {
  objects: number;
  bytes: number;
}

export interface GcCellUsage {
  tenant: string;
  cell: string;
  measuredUnixMs: number | null;
  objects: number | null;
  bytes: number | null;
  kinds: Record<string, GcKindUsage> | null;
}

export interface GcStatusResponse {
  // Whether the controller's collector reads the bucket.
  healthy: boolean;
  // Whether scheduled daily sweeps are paused via OrgControllerConfig.gc_sweep_paused.
  paused?: boolean;
  bucket: string;
  queue: string;
  schedule: string;
  cells: number;
  measuredCells: number;
  totalObjects: number;
  totalBytes: number;
  usage: GcCellUsage[];
  error?: string;
}

export interface GcSweepResponse {
  enqueued: number;
  sweepStartedMs: number;
  shreddedTenants: string[];
}

export interface GcDoomedEntry {
  key: string;
  kind: string;
  size: number;
}

export interface GcDryRunResponse {
  cell: string;
  doomed: GcDoomedEntry[];
  doomedBytes: number;
  retired: string[];
  fenced: boolean;
}

export interface GcCollectCellResponse {
  cell: string;
  deleted: number;
  deletedBytes: number;
  retired: number;
  skipped: number;
  removed: number;
  left?: "held" | "swept";
}

export function useGcStatus(pollFast = false) {
  return useQuery({
    queryKey: ["gc-status"],
    queryFn: () => fetchJson<GcStatusResponse>("/api/gc/status"),
    refetchInterval: pollFast ? 4_000 : 60_000,
    staleTime: pollFast ? 2_000 : 30_000,
    retry: false,
  });
}

export function useTriggerGcSweep() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: () => fetchJson<GcSweepResponse>("/api/gc/sweep", { method: "POST" }),
    onSuccess: () => {
      void qc.invalidateQueries({ queryKey: ["gc-status"] });
    },
  });
}

export function useGcDryRunCell() {
  return useMutation({
    mutationFn: (cell: string) => fetchJson<GcDryRunResponse>(`/api/gc/dry-run/${cell}`),
  });
}

export function useGcCollectCell() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: (cell: string) =>
      fetchJson<GcCollectCellResponse>(`/api/gc/cell/${cell}`, { method: "POST" }),
    onSuccess: () => {
      void qc.invalidateQueries({ queryKey: ["gc-status"] });
    },
  });
}

export interface GcKindSummary {
  kind: string;
  objects: number;
  bytes: number;
}

/** Aggregates per-kind object and byte counts across all measured cells, sorted by bytes desc. */
export function summarizeGcKinds(usage: readonly GcCellUsage[]): GcKindSummary[] {
  const map = new Map<string, GcKindSummary>();
  for (const u of usage) {
    if (!u.kinds) continue;
    for (const [kind, sum] of Object.entries(u.kinds)) {
      const prev = map.get(kind);
      if (prev) {
        prev.objects += sum.objects;
        prev.bytes += sum.bytes;
      } else {
        map.set(kind, { kind, objects: sum.objects, bytes: sum.bytes });
      }
    }
  }
  return [...map.values()].sort((a, b) => b.bytes - a.bytes || b.objects - a.objects);
}

export const DEFAULT_GC_SCHEDULE = "0 4 * * *";

// Returns the next UTC cron boundary strictly after `nowMs` for daily (`M H * * *`)
// or N-hour (`M */N * * *`) UTC schedules, defaulting to daily 04:00 UTC.
export function nextGcCronMs(schedule: string | undefined, nowMs: number): number {
  const parts = (schedule ?? DEFAULT_GC_SCHEDULE).trim().split(/\s+/);
  let minute = 0;
  let hours: number[] = [4];
  if (parts.length === 5) {
    const [minPart, hourPart, dom, mon, dow] = parts;
    if (minPart !== undefined && hourPart !== undefined && dom === "*" && mon === "*" && dow === "*") {
      const parsedMin = Number(minPart);
      if (Number.isInteger(parsedMin) && parsedMin >= 0 && parsedMin <= 59) {
        if (hourPart.startsWith("*/")) {
          const step = Number(hourPart.slice(2));
          if (Number.isInteger(step) && step >= 1 && step <= 24) {
            minute = parsedMin;
            hours = [];
            for (let h = 0; h < 24; h += step) hours.push(h);
          }
        } else {
          const parsedHour = Number(hourPart);
          if (Number.isInteger(parsedHour) && parsedHour >= 0 && parsedHour <= 23) {
            minute = parsedMin;
            hours = [parsedHour];
          }
        }
      }
    }
  }
  const d = new Date(nowMs);
  const year = d.getUTCFullYear();
  const month = d.getUTCMonth();
  const day = d.getUTCDate();
  for (let dayOffset = 0; dayOffset <= 1; dayOffset++) {
    for (const h of hours) {
      const candidate = Date.UTC(year, month, day + dayOffset, h, minute, 0, 0);
      if (candidate > nowMs) return candidate;
    }
  }
  return Date.UTC(year, month, day + 1, hours[0] ?? 4, minute, 0, 0);
}

export type GcCellSort = "bytes" | "objects" | "unmeasured" | "oldest";

export function sortGcCells(usage: readonly GcCellUsage[], sort: GcCellSort, filter: string): GcCellUsage[] {
  const q = filter.trim().toLowerCase();
  const filtered = q ? usage.filter((u) => u.cell.toLowerCase().includes(q)) : [...usage];
  filtered.sort((a, b) => {
    if (sort === "unmeasured") {
      const am = a.measuredUnixMs === null ? 0 : 1;
      const bm = b.measuredUnixMs === null ? 0 : 1;
      if (am !== bm) return am - bm;
      return (b.bytes ?? -1) - (a.bytes ?? -1) || a.cell.localeCompare(b.cell);
    }
    if (sort === "oldest") {
      const at = a.measuredUnixMs ?? Number.MAX_SAFE_INTEGER;
      const bt = b.measuredUnixMs ?? Number.MAX_SAFE_INTEGER;
      if (at !== bt) return at - bt;
      return a.cell.localeCompare(b.cell);
    }
    if (sort === "objects") {
      return (b.objects ?? -1) - (a.objects ?? -1) || (b.bytes ?? -1) - (a.bytes ?? -1);
    }
    return (b.bytes ?? -1) - (a.bytes ?? -1) || (b.objects ?? -1) - (a.objects ?? -1) || a.cell.localeCompare(b.cell);
  });
  return filtered;
}
