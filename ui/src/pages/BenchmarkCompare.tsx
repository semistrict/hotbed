import { useQuery } from "@tanstack/react-query";
import { Link, useNavigate, useSearch } from "@tanstack/react-router";
import { AlertTriangle, ArrowLeftRight } from "lucide-react";
import { useCallback, useMemo } from "react";
import { Alert, AlertDescription } from "@/components/ui/alert";
import { Badge } from "@/components/ui/badge";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table";
import { BenchmarkCompareVerdict, clients, projectScope, type BenchmarkSummary } from "../api";
import { FacetSelect, FilterBar, FilterBarEnd, SearchBox } from "../components/ListControls";
import { PageTitle } from "../components/PageTitle";
import { Card, Empty, StatTile } from "../components/Panel";
import { SessionLink } from "../components/SessionLink";
import {
  formatDeltaPct,
  formatMetricNumber,
  formatMetricValue,
  formatSpeedup,
  verdictStyle,
} from "../lib/benchmarks";
import { ago, shortSha } from "../lib/format";
import { useProject, useScopedSnapshot } from "../lib/project";

export interface BenchmarkCompareSearch {
  baseline?: string;
  candidate?: string;
  suite?: string;
  q?: string;
}

export function BenchmarkComparePage() {
  const { data: s } = useScopedSnapshot();
  const [project] = useProject();
  const search = useSearch({ from: "/benchmarks/compare" });
  const navigate = useNavigate({ from: "/benchmarks/compare" });

  const setSearch = useCallback(
    (next: Partial<BenchmarkCompareSearch>) =>
      void navigate({
        search: (prev) => ({ ...prev, ...next }),
        replace: true,
      }),
    [navigate],
  );

  const list = useQuery({
    queryKey: ["benchmarks-compare-picker", project],
    queryFn: () =>
      clients.benchmarks.listBenchmarks({
        scope: projectScope(project),
        limit: 200,
      }),
  });

  const baseline = search.baseline ?? "";
  const candidate = search.candidate ?? "";
  const canCompare = Boolean(baseline && candidate);

  const cmp = useQuery({
    queryKey: ["benchmark-compare", baseline, candidate],
    enabled: canCompare,
    queryFn: () =>
      clients.benchmarks.compareBenchmarks({
        baseline,
        candidate,
      }),
  });

  const runs = list.data?.benchmarks ?? [];
  const data = cmp.data;

  // Derive suite list from all matched & unmatched entries so switching suites
  // never hides the other suites from the dropdown or requires a re-fetch.
  const suites = useMemo(() => {
    if (!data) return [];
    const set = new Set<string>();
    for (const r of data.rows) if (r.suite) set.add(r.suite);
    for (const u of data.baselineOnly) if (u.suite) set.add(u.suite);
    for (const u of data.candidateOnly) if (u.suite) set.add(u.suite);
    return [...set].sort();
  }, [data]);

  const suiteFilter = search.suite ?? "";
  const suiteRows = useMemo(() => {
    if (!data) return [];
    return suiteFilter ? data.rows.filter((r) => r.suite === suiteFilter) : data.rows;
  }, [data, suiteFilter]);

  const suiteBaselineOnly = useMemo(() => {
    if (!data) return [];
    return suiteFilter ? data.baselineOnly.filter((u) => u.suite === suiteFilter) : data.baselineOnly;
  }, [data, suiteFilter]);

  const suiteCandidateOnly = useMemo(() => {
    if (!data) return [];
    return suiteFilter ? data.candidateOnly.filter((u) => u.suite === suiteFilter) : data.candidateOnly;
  }, [data, suiteFilter]);

  const q = (search.q ?? "").trim().toLowerCase();
  const filteredRows = useMemo(() => {
    return suiteRows.filter((r) => {
      if (!q) return true;
      return (
        r.suite.toLowerCase().includes(q) ||
        r.caseName.toLowerCase().includes(q) ||
        r.metric.toLowerCase().includes(q) ||
        r.unit.toLowerCase().includes(q)
      );
    });
  }, [suiteRows, q]);

  const counts = useMemo(() => {
    const out = { improved: 0, regressed: 0, noisy: 0, unchanged: 0, info: 0 };
    for (const r of suiteRows) {
      switch (r.verdict) {
        case BenchmarkCompareVerdict.IMPROVED:
          out.improved++;
          break;
        case BenchmarkCompareVerdict.REGRESSED:
          out.regressed++;
          break;
        case BenchmarkCompareVerdict.NOISY:
          out.noisy++;
          break;
        case BenchmarkCompareVerdict.UNCHANGED:
          out.unchanged++;
          break;
        default:
          out.info++;
          break;
      }
    }
    return out;
  }, [suiteRows]);

  if (!s) return null;
  const now = Number(s.now);

  return (
    <div className="space-y-6">
      <PageTitle
        title="Compare Benchmarks"
        sub="Side-by-side metric deltas, direction-aware speedups, sample spreads, and environment checks."
        right={
          <Link
            to="/benchmarks"
            className="inline-block rounded-lg border border-border px-3 py-1.5 font-mono text-[11.5px] text-muted-foreground hover:border-border-strong hover:text-foreground"
          >
            ← all benchmarks
          </Link>
        }
      />

      {/* Run selectors */}
      <Card>
        <div className="grid grid-cols-1 items-end gap-3 md:grid-cols-[1fr_auto_1fr]">
          <RunPicker
            label="Baseline"
            value={baseline}
            resolved={data?.baseline}
            runs={runs}
            onChange={(v) => setSearch({ baseline: v || undefined })}
          />
          <button
            type="button"
            disabled={!baseline && !candidate}
            onClick={() => setSearch({ baseline: candidate || undefined, candidate: baseline || undefined })}
            title="Swap baseline and candidate"
            className="inline-flex h-9 items-center justify-center gap-1.5 rounded-lg border border-border px-3 font-mono text-[11.5px] text-muted-foreground hover:border-border-strong hover:text-foreground disabled:opacity-40"
          >
            <ArrowLeftRight className="size-3.5" />
            Swap
          </button>
          <RunPicker
            label="Candidate"
            value={candidate}
            resolved={data?.candidate}
            runs={runs}
            onChange={(v) => setSearch({ candidate: v || undefined })}
          />
        </div>
      </Card>

      {!canCompare && (
        <Card>
          <Empty>Choose both a baseline and a candidate benchmark run above to compare them side by side.</Empty>
        </Card>
      )}

      {cmp.isError && (
        <div className="rounded-xl border border-critical/40 bg-card px-4 py-2.5 font-mono text-[11.5px] text-critical">
          Could not compare runs: {String(cmp.error)}
        </div>
      )}

      {canCompare && cmp.isPending && !data && (
        <div className="py-12 text-center font-mono text-[12px] text-muted-foreground">comparing runs…</div>
      )}

      {data && (
        <>
          {/* Side-by-side run summary */}
          <div className="grid grid-cols-1 gap-4 md:grid-cols-2">
            {data.baseline && <CompareRunBanner role="Baseline" run={data.baseline} now={now} />}
            {data.candidate && <CompareRunBanner role="Candidate" run={data.candidate} now={now} />}
          </div>

          {/* Comparability warnings */}
          {data.warnings.length > 0 && (
            <Alert className="border-warning/40 bg-warning/10">
              <AlertTriangle className="size-4 text-warning-ink" />
              <AlertDescription className="space-y-1 font-mono text-[11.5px] text-warning-ink">
                <div className="font-semibold">Comparability warnings ({data.warnings.length})</div>
                <ul className="list-disc pl-5">
                  {data.warnings.map((w, i) => (
                    <li key={i}>{w}</li>
                  ))}
                </ul>
              </AlertDescription>
            </Alert>
          )}

          {/* Summary stat tiles */}
          <div className="grid grid-cols-2 gap-3 sm:grid-cols-4">
            <StatTile label="Improved" value={counts.improved} tone="good" foot="past sample noise floor" />
            <StatTile label="Regressed" value={counts.regressed} tone={counts.regressed > 0 ? "ember" : "default"} foot="worse past noise floor" />
            <StatTile label="Noisy / unchanged" value={counts.noisy + counts.unchanged} foot={`${counts.noisy} within spread · ${counts.unchanged} flat`} />
            <StatTile
              label="Unmatched"
              value={suiteBaselineOnly.length + suiteCandidateOnly.length}
              foot={`${suiteBaselineOnly.length} base-only · ${suiteCandidateOnly.length} cand-only`}
            />
          </div>

          {/* Comparison table */}
          <Card title="Metric Comparison" sub={`${filteredRows.length} matched ${filteredRows.length === 1 ? "metric" : "metrics"}`}>
            <div className="mb-4">
              <FilterBar>
                <SearchBox value={search.q ?? ""} onChange={(v) => setSearch({ q: v || undefined })} placeholder="Filter suite, case, metric…" ariaLabel="Filter comparison rows" />
                <FilterBarEnd>
                  <FacetSelect label="suite" allLabel="all suites" value={search.suite} items={suites.map((v) => ({ value: v, label: v }))} onChange={(suite) => setSearch({ suite })} />
                </FilterBarEnd>
              </FilterBar>
            </div>
            {filteredRows.length === 0 ? (
              <Empty>No shared metrics match the current filter.</Empty>
            ) : (
              <div className="overflow-x-auto">
                <Table filterable={false} className="text-[12px]">
                  <TableHeader className="eyebrow">
                    <TableRow className="border-border hover:bg-transparent">
                      <TableHead className="h-auto px-2 py-2 font-normal text-muted-foreground">suite / case</TableHead>
                      <TableHead className="h-auto px-2 py-2 font-normal text-muted-foreground">metric</TableHead>
                      <TableHead className="h-auto px-2 py-2 font-normal text-muted-foreground">unit</TableHead>
                      <TableHead className="h-auto px-2 py-2 text-right font-normal text-muted-foreground">baseline</TableHead>
                      <TableHead className="h-auto px-2 py-2 text-right font-normal text-muted-foreground">candidate</TableHead>
                      <TableHead className="h-auto px-2 py-2 text-right font-normal text-muted-foreground">delta</TableHead>
                      <TableHead className="h-auto px-2 py-2 text-right font-normal text-muted-foreground">speedup</TableHead>
                      <TableHead className="h-auto px-2 py-2 text-right font-normal text-muted-foreground">spread</TableHead>
                      <TableHead className="h-auto px-2 py-2 font-normal text-muted-foreground">verdict</TableHead>
                    </TableRow>
                  </TableHeader>
                  <TableBody className="font-mono text-[11.5px]">
                    {filteredRows.map((r) => {
                      const st = verdictStyle(r.verdict);
                      return (
                        <TableRow key={`${r.suite}/${r.caseName}/${r.metric}`} className="border-border/60 hover:bg-muted/50">
                          <TableCell className="px-2 py-2 whitespace-normal">
                            <span className="text-faint">{r.suite} / </span>
                            <span className="text-foreground">{r.caseName}</span>
                          </TableCell>
                          <TableCell className="px-2 py-2 font-medium text-foreground">{r.metric}</TableCell>
                          <TableCell className="px-2 py-2 text-muted-foreground">{r.unit}</TableCell>
                          <TableCell className="num px-2 py-2 text-right text-muted-foreground">{formatMetricNumber(r.baselineValue)}</TableCell>
                          <TableCell className="num px-2 py-2 text-right font-semibold text-foreground">{formatMetricNumber(r.candidateValue)}</TableCell>
                          <TableCell className={`num px-2 py-2 text-right font-semibold ${st.valueClass}`}>{formatDeltaPct(r.deltaPct)}</TableCell>
                          <TableCell className={`num px-2 py-2 text-right font-semibold ${st.valueClass}`}>{formatSpeedup(r.speedup)}</TableCell>
                          <TableCell className="num px-2 py-2 text-right text-[10.5px] text-faint">
                            {r.baselineSpreadPct !== undefined ? `${r.baselineSpreadPct.toFixed(1)}%` : "—"} /{" "}
                            {r.candidateSpreadPct !== undefined ? `${r.candidateSpreadPct.toFixed(1)}%` : "—"}
                          </TableCell>
                          <TableCell className="px-2 py-2">
                            <span className={`inline-block rounded border px-1.5 py-px text-[10px] ${st.badgeClass}`}>{st.label}</span>
                          </TableCell>
                        </TableRow>
                      );
                    })}
                  </TableBody>
                </Table>
              </div>
            )}
          </Card>

          {/* Unmatched metrics */}
          {(suiteBaselineOnly.length > 0 || suiteCandidateOnly.length > 0) && (
            <div className="grid grid-cols-1 gap-4 lg:grid-cols-2">
              {suiteBaselineOnly.length > 0 && (
                <Card title={`Baseline only (${suiteBaselineOnly.length})`} sub="Present in baseline, absent from candidate">
                  <div className="space-y-1 font-mono text-[11px]">
                    {suiteBaselineOnly.map((u, i) => (
                      <div key={i} className="flex items-baseline justify-between gap-2 border-b border-border/40 py-1 last:border-0">
                        <span className="truncate text-muted-foreground">
                          {u.suite} / {u.caseName} / <span className="text-foreground">{u.metric}</span>
                        </span>
                        <span className="num shrink-0 text-faint">{formatMetricValue(u.value, u.unit)}</span>
                      </div>
                    ))}
                  </div>
                </Card>
              )}
              {suiteCandidateOnly.length > 0 && (
                <Card title={`Candidate only (${suiteCandidateOnly.length})`} sub="Newly present in candidate">
                  <div className="space-y-1 font-mono text-[11px]">
                    {suiteCandidateOnly.map((u, i) => (
                      <div key={i} className="flex items-baseline justify-between gap-2 border-b border-border/40 py-1 last:border-0">
                        <span className="truncate text-muted-foreground">
                          {u.suite} / {u.caseName} / <span className="text-foreground">{u.metric}</span>
                        </span>
                        <span className="num shrink-0 text-faint">{formatMetricValue(u.value, u.unit)}</span>
                      </div>
                    ))}
                  </div>
                </Card>
              )}
            </div>
          )}
        </>
      )}
    </div>
  );
}

function RunPicker({
  label,
  value,
  resolved,
  runs,
  onChange,
}: {
  label: string;
  value: string;
  resolved?: BenchmarkSummary;
  runs: readonly BenchmarkSummary[];
  onChange: (v: string) => void;
}) {
  // Support URLs referencing a slug or a run outside the current project's top 200.
  const effectiveValue = resolved ? String(resolved.id) : value;
  const options = useMemo(() => {
    if (!resolved || runs.some((r) => r.id === resolved.id)) return runs;
    return [resolved, ...runs];
  }, [resolved, runs]);

  return (
    <div className="space-y-1.5">
      <div className="eyebrow">{label}</div>
      <Select value={effectiveValue} onValueChange={(v) => onChange(v ?? "")}>
        <SelectTrigger className="w-full font-mono text-[12px]">
          <SelectValue placeholder={`Select ${label.toLowerCase()} run…`} />
        </SelectTrigger>
        <SelectContent>
          {options.map((r) => (
            <SelectItem key={r.id} value={String(r.id)} className="font-mono text-[11.5px]">
              #{r.id} · {r.slug} — {r.title}
            </SelectItem>
          ))}
        </SelectContent>
      </Select>
    </div>
  );
}

function CompareRunBanner({ role, run, now }: { role: string; run: BenchmarkSummary; now: number }) {
  return (
    <Card
      title={
        <div className="flex items-center gap-2">
          <Badge variant="outline" className="font-mono text-[10px]">
            {role}
          </Badge>
          <Link to="/benchmarks/$id" params={{ id: String(run.id) }} className="hover:text-primary">
            #{run.id} · {run.title}
          </Link>
        </div>
      }
      sub={run.slug}
    >
      <div className="flex flex-wrap items-center gap-x-3 gap-y-1 font-mono text-[11px] text-muted-foreground">
        {run.git?.branch && <span>{run.git.branch}</span>}
        {run.git?.commit && <span className="text-foreground">{shortSha(run.git.commit)}</span>}
        {run.git?.dirty && <span className="text-warning-ink">dirty</span>}
        {run.environment?.host && <span>host={run.environment.host}</span>}
        {run.environment?.isolatedBench && <span className="text-good-ink">isolated</span>}
        <SessionLink id={run.session?.sessionId ?? ""} />
        <span className="ml-auto text-faint">{ago(run.recordedAt, now)}</span>
      </div>
    </Card>
  );
}
