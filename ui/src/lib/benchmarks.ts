import {
  BenchmarkCompareVerdict,
  BenchmarkDirection,
  type BenchmarkCase,
  type BenchmarkMetric,
  type BenchmarkSummary,
} from "../api";

export function formatMetricNumber(v: number): string {
  if (!Number.isFinite(v)) return String(v);
  const abs = Math.abs(v);
  if (abs === 0) return "0";
  if (abs >= 1000) {
    return v.toLocaleString(undefined, { maximumFractionDigits: 1 });
  }
  if (abs >= 10) {
    return v.toLocaleString(undefined, { maximumFractionDigits: 2 });
  }
  if (abs >= 0.01) {
    return v.toLocaleString(undefined, { maximumFractionDigits: 3 });
  }
  return v.toExponential(2);
}

export function formatMetricValue(value: number, unit: string): string {
  return unit ? `${formatMetricNumber(value)} ${unit}` : formatMetricNumber(value);
}

export interface SampleStats {
  count: number;
  min: number;
  max: number;
  median: number;
  mean: number;
  spreadPct: number | null;
}

export function computeSampleStats(samples: readonly number[], summaryValue?: number): SampleStats | null {
  const finite = samples.filter(Number.isFinite);
  if (finite.length === 0) return null;
  const sorted = finite.sort((a, b) => a - b);
  const count = sorted.length;
  const min = sorted[0]!;
  const max = sorted[count - 1]!;
  const mid = Math.floor(count / 2);
  const median = count % 2 === 1 ? sorted[mid]! : (sorted[mid - 1]! + sorted[mid]!) / 2;
  const mean = sorted.reduce((acc, x) => acc + x, 0) / count;
  const denom = summaryValue !== undefined && Number.isFinite(summaryValue) ? Math.abs(summaryValue) : Math.abs(median);
  const spreadPct = count >= 2 && denom > 0 ? ((max - min) / denom) * 100 : null;
  return { count, min, max, median, mean, spreadPct };
}

export function metricSpreadPct(m: BenchmarkMetric): number | null {
  return computeSampleStats(m.samples, m.value)?.spreadPct ?? null;
}

export function directionLabel(dir: BenchmarkDirection): string {
  switch (dir) {
    case BenchmarkDirection.LOWER_IS_BETTER:
      return "lower is better";
    case BenchmarkDirection.HIGHER_IS_BETTER:
      return "higher is better";
    default:
      return "informational";
  }
}

export function directionArrow(dir: BenchmarkDirection): string {
  switch (dir) {
    case BenchmarkDirection.LOWER_IS_BETTER:
      return "↓";
    case BenchmarkDirection.HIGHER_IS_BETTER:
      return "↑";
    default:
      return "•";
  }
}

export function verdictStyle(verdict: BenchmarkCompareVerdict): {
  label: string;
  badgeClass: string;
  valueClass: string;
} {
  switch (verdict) {
    case BenchmarkCompareVerdict.IMPROVED:
      return {
        label: "improved",
        badgeClass: "border-good/40 bg-good-wash text-good-ink",
        valueClass: "text-good-ink",
      };
    case BenchmarkCompareVerdict.REGRESSED:
      return {
        label: "regressed",
        badgeClass: "border-critical/40 bg-critical/10 text-critical",
        valueClass: "text-critical",
      };
    case BenchmarkCompareVerdict.NOISY:
      return {
        label: "noisy",
        badgeClass: "border-warning/40 bg-warning/10 text-warning-ink",
        valueClass: "text-warning-ink",
      };
    case BenchmarkCompareVerdict.UNCHANGED:
      return {
        label: "unchanged",
        badgeClass: "border-border bg-muted/60 text-muted-foreground",
        valueClass: "text-muted-foreground",
      };
    default:
      return {
        label: "info",
        badgeClass: "border-border/60 bg-background/50 text-faint",
        valueClass: "text-muted-foreground",
      };
  }
}

export function formatDeltaPct(deltaPct: number | undefined): string {
  if (deltaPct === undefined || !Number.isFinite(deltaPct)) return "n/a";
  const sign = deltaPct > 0 ? "+" : "";
  return `${sign}${deltaPct.toFixed(1)}%`;
}

export function formatSpeedup(speedup: number | undefined): string {
  if (speedup === undefined || !Number.isFinite(speedup)) return "—";
  return `${speedup.toFixed(2)}×`;
}

export function groupCasesBySuite(cases: readonly BenchmarkCase[]): Array<{ suite: string; cases: BenchmarkCase[] }> {
  const map = new Map<string, BenchmarkCase[]>();
  for (const c of cases) {
    const list = map.get(c.suite);
    if (list) list.push(c);
    else map.set(c.suite, [c]);
  }
  return Array.from(map.entries()).map(([suite, list]) => ({ suite, cases: list }));
}

export function prettyExtraJson(raw: string): string | null {
  const trimmed = raw.trim();
  if (!trimmed) return null;
  try {
    return JSON.stringify(JSON.parse(trimmed), null, 2);
  } catch {
    return trimmed;
  }
}

export function distinctFacets(runs: readonly BenchmarkSummary[]): {
  kinds: string[];
  suites: string[];
  hosts: string[];
  branches: string[];
} {
  const kinds = new Set<string>();
  const suites = new Set<string>();
  const hosts = new Set<string>();
  const branches = new Set<string>();
  for (const r of runs) {
    if (r.kind) kinds.add(r.kind);
    for (const s of r.suites) if (s) suites.add(s);
    if (r.environment?.host) hosts.add(r.environment.host);
    if (r.git?.branch) branches.add(r.git.branch);
  }
  return {
    kinds: [...kinds].sort(),
    suites: [...suites].sort(),
    hosts: [...hosts].sort(),
    branches: [...branches].sort(),
  };
}
