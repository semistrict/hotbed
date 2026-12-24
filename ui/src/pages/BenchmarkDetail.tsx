import { useQuery } from "@tanstack/react-query";
import { Link, useNavigate, useParams, useSearch } from "@tanstack/react-router";
import { ArrowLeftRight, ChevronRight, Cpu, ExternalLink, FileCode2, GitBranch, GitCommitHorizontal, ShieldCheck, Terminal } from "lucide-react";
import { useCallback, useMemo, useState } from "react";
import { Badge } from "@/components/ui/badge";
import { Collapsible, CollapsibleContent, CollapsibleTrigger } from "@/components/ui/collapsible";
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table";
import {
  clients,
  type BenchmarkCase,
  type BenchmarkHistogram,
  type BenchmarkHotspot,
  type BenchmarkMetric,
  type BenchmarkPhase,
  type BenchmarkRun,
  type BenchmarkSeries,
} from "../api";
import { CopyButton } from "../components/CopyButton";
import { FilterBar, SearchBox, SegmentTabs } from "../components/ListControls";
import { Markdown } from "../components/Markdown";
import { PageTitle } from "../components/PageTitle";
import { Card, Empty, MetricTile } from "../components/Panel";
import { ProjectTag } from "../components/ProjectTag";
import { SessionLink } from "../components/SessionLink";
import { T3Mark } from "../components/T3Mark";
import {
  computeSampleStats,
  directionArrow,
  directionLabel,
  formatMetricNumber,
  formatMetricValue,
  groupCasesBySuite,
  prettyExtraJson,
} from "../lib/benchmarks";
import { ago, bytes, shortSha } from "../lib/format";
import { useScopedSnapshot } from "../lib/project";

export interface BenchmarkDetailSearch {
  suite?: string;
  q?: string;
}

export function BenchmarkDetailPage() {
  const { id } = useParams({ from: "/benchmarks/$id" });
  const search = useSearch({ from: "/benchmarks/$id" });
  const navigate = useNavigate({ from: "/benchmarks/$id" });
  const { data: s } = useScopedSnapshot();

  const detail = useQuery({
    queryKey: ["benchmark", id],
    queryFn: () => clients.benchmarks.getBenchmark({ ref: id }),
    refetchInterval: (q) => (q.state.status === "error" ? false : 15_000),
  });

  const setSearch = useCallback(
    (next: Partial<BenchmarkDetailSearch>) =>
      void navigate({
        search: (prev) => ({ ...prev, ...next }),
        replace: true,
      }),
    [navigate],
  );

  if (!s) return null;
  const now = Number(s.now);
  const run = detail.data;

  return (
    <div className="space-y-6">
      <PageTitle
        title={run ? run.title : `Benchmark #${id}`}
        sub={
          run
            ? `${run.slug} · #${run.id} · recorded ${ago(run.recordedAt, now)}`
            : detail.isError
              ? "Failed to load benchmark run"
              : "Loading recorded benchmark run…"
        }
        right={
          <div className="flex flex-wrap items-center gap-2">
            {run && run.baselineId > 0 && (
              <Link
                to="/benchmarks/compare"
                search={{ baseline: String(run.baselineId), candidate: String(run.id) }}
                className="inline-flex items-center gap-1.5 rounded-lg bg-primary px-3 py-1.5 font-mono text-[11.5px] font-medium text-primary-foreground transition-opacity hover:opacity-90"
              >
                <ArrowLeftRight className="size-3.5" />
                Compare vs baseline (#{run.baselineId})
              </Link>
            )}
            {run && (
              <Link
                to="/benchmarks/compare"
                search={{ baseline: String(run.id) }}
                className="inline-flex items-center gap-1.5 rounded-lg border border-border px-3 py-1.5 font-mono text-[11.5px] text-muted-foreground hover:border-border-strong hover:text-foreground"
              >
                <ArrowLeftRight className="size-3.5" />
                Compare with…
              </Link>
            )}
            <Link
              to="/benchmarks"
              className="inline-block rounded-lg border border-border px-3 py-1.5 font-mono text-[11.5px] text-muted-foreground hover:border-border-strong hover:text-foreground"
            >
              ← all benchmarks
            </Link>
          </div>
        }
      />

      {detail.isError && (
        <div className="rounded-xl border border-critical/40 bg-card px-4 py-2.5 font-mono text-[11.5px] text-critical">
          Could not load benchmark #{id}: {String(detail.error)}
        </div>
      )}
      {detail.isPending && !run && (
        <div className="py-16 text-center font-mono text-[12px] text-muted-foreground">loading benchmark #{id}…</div>
      )}
      {run && (
        <BenchmarkDetailBody
          run={run}
          now={now}
          suiteFilter={search.suite}
          query={search.q ?? ""}
          onSuiteChange={(suite) => setSearch({ suite })}
          onQueryChange={(q) => setSearch({ q: q || undefined })}
        />
      )}
    </div>
  );
}

function BenchmarkDetailBody({
  run,
  now,
  suiteFilter,
  query,
  onSuiteChange,
  onQueryChange,
}: {
  run: BenchmarkRun;
  now: number;
  suiteFilter?: string;
  query: string;
  onSuiteChange: (suite: string | undefined) => void;
  onQueryChange: (q: string) => void;
}) {
  const suites = useMemo(() => {
    const seen = new Set<string>();
    const out: string[] = [];
    for (const c of run.cases) {
      if (c.suite && !seen.has(c.suite)) {
        seen.add(c.suite);
        out.push(c.suite);
      }
    }
    return out;
  }, [run.cases]);

  const filteredCases = useMemo(() => {
    const ql = query.trim().toLowerCase();
    return run.cases.filter((c) => {
      if (suiteFilter && c.suite !== suiteFilter) return false;
      if (!ql) return true;
      if (c.suite.toLowerCase().includes(ql) || c.name.toLowerCase().includes(ql) || c.description.toLowerCase().includes(ql)) {
        return true;
      }
      if (c.metrics.some((m) => m.name.toLowerCase().includes(ql) || m.unit.toLowerCase().includes(ql))) return true;
      if (c.parameters.some((p) => p.key.toLowerCase().includes(ql) || p.value.toLowerCase().includes(ql))) return true;
      return false;
    });
  }, [run.cases, suiteFilter, query]);

  const grouped = useMemo(() => groupCasesBySuite(filteredCases), [filteredCases]);
  const totalMetrics = useMemo(() => run.cases.reduce((acc, c) => acc + c.metrics.length, 0), [run.cases]);
  const runExtra = useMemo(() => prettyExtraJson(run.extraJson), [run.extraJson]);

  return (
    <div className="space-y-6">
      {/* Header badge strip */}
      <div className="flex flex-wrap items-center gap-2 font-mono text-[11px]">
        <ProjectTag name={run.project} />
        <Badge variant="outline" className="font-mono text-[10.5px]">
          {run.kind}
        </Badge>
        {run.environment?.isolatedBench && (
          <Badge variant="outline" className="border-good/40 bg-good-wash font-mono text-[10.5px] text-good-ink">
            <ShieldCheck className="mr-1 size-3" />
            isolated (--bench)
          </Badge>
        )}
        {run.baselineId > 0 ? (
          <Link
            to="/benchmarks/$id"
            params={{ id: String(run.baselineId) }}
            className="rounded-md border border-border px-2 py-0.5 text-muted-foreground hover:border-primary/50 hover:text-primary"
          >
            baseline: #{run.baselineId} {run.baselineSlug && `(${run.baselineSlug})`}
          </Link>
        ) : run.baselineRef ? (
          <span className="rounded-md border border-border/60 px-2 py-0.5 text-faint">baseline: {run.baselineRef}</span>
        ) : null}
        {run.tags.map((t) => (
          <span key={t} className="rounded bg-muted px-1.5 py-0.5 text-[10.5px] text-muted-foreground">
            #{t}
          </span>
        ))}
        <span className="ml-auto text-faint" title={run.recordedAt > 0n ? new Date(Number(run.recordedAt)).toLocaleString() : undefined}>
          {run.recordedAt > 0n ? `${new Date(Number(run.recordedAt)).toISOString()} · ` : ""}
          {run.cases.length} {run.cases.length === 1 ? "case" : "cases"} · {totalMetrics}{" "}
          {totalMetrics === 1 ? "metric" : "metrics"}
        </span>
      </div>

      {/* Freeform Prose Sections: Description, Expectations, Result Interpretation, Notes */}
      {(run.description || run.expectations || run.interpretation || run.notes) && (
        <div className="grid grid-cols-1 gap-4 lg:grid-cols-2">
          {run.description && (
            <Card title="Description" sub="What was benchmarked, workload setup, and methodology">
              <Markdown className="text-[13.5px] leading-relaxed text-foreground/90">{run.description}</Markdown>
            </Card>
          )}
          {run.expectations && (
            <Card title="Expectations" sub="Hypotheses, target budgets, and expected outcomes">
              <Markdown className="text-[13.5px] leading-relaxed text-foreground/90">{run.expectations}</Markdown>
            </Card>
          )}
          {run.interpretation && (
            <Card
              title="Result Interpretation"
              sub="Analysis, takeaways, anomalies, and conclusions"
              className={run.description && run.expectations && !run.notes ? "lg:col-span-2" : ""}
            >
              <Markdown className="text-[13.5px] leading-relaxed text-foreground/90">{run.interpretation}</Markdown>
            </Card>
          )}
          {run.notes && (
            <Card title="Notes" sub="Additional methodology notes and caveats">
              <Markdown className="text-[13.5px] leading-relaxed text-foreground/90">{run.notes}</Markdown>
            </Card>
          )}
        </div>
      )}

      {/* Full Provenance Grid: Session, Git Repository, Environment & Command */}
      <div className="grid grid-cols-1 gap-4 xl:grid-cols-3">
        <SessionProvenanceCard run={run} now={now} />
        <GitProvenanceCard run={run} />
        <EnvironmentCard run={run} />
      </div>

      {/* Cases & Structured Measurements */}
      <Card
        title="Measurements"
        sub={`${filteredCases.length} of ${run.cases.length} cases across ${suites.length} ${suites.length === 1 ? "suite" : "suites"}`}
      >
        <div className="mb-4">
          <FilterBar>
            {suites.length > 1 && (
              <SegmentTabs
                ariaLabel="Suites"
                value={suiteFilter ?? "__all__"}
                onChange={(v) => onSuiteChange(v === "__all__" ? undefined : v)}
                items={[
                  { value: "__all__", label: "All suites", count: run.cases.length },
                  ...suites.map((st) => ({
                    value: st,
                    label: st,
                    count: run.cases.filter((c) => c.suite === st).length,
                  })),
                ]}
              />
            )}
            <SearchBox value={query} onChange={onQueryChange} placeholder="Filter cases, metrics, parameters…" ariaLabel="Filter benchmark cases" />
          </FilterBar>
        </div>

        {grouped.length === 0 ? (
          <Empty>No cases match the current filter.</Empty>
        ) : (
          <div className="space-y-6">
            {grouped.map(({ suite, cases }) => (
              <div key={suite} className="space-y-3">
                <div className="flex items-center gap-2 border-b border-border pb-1.5">
                  <span className="eyebrow text-foreground">{suite}</span>
                  <span className="font-mono text-[10.5px] text-faint">
                    {cases.length} {cases.length === 1 ? "case" : "cases"}
                  </span>
                </div>
                <div className="space-y-4">
                  {cases.map((c) => (
                    <CaseSection key={`${c.suite}/${c.name}`} benchCase={c} />
                  ))}
                </div>
              </div>
            ))}
          </div>
        )}
      </Card>

      {runExtra && (
        <ExtraJsonBlock title="Run extra metadata (extra_json)" jsonText={runExtra} />
      )}
    </div>
  );
}

function SessionProvenanceCard({ run, now }: { run: BenchmarkRun; now: number }) {
  const sess = run.session;
  return (
    <Card
      title={
        <span className="inline-flex items-center gap-1.5">
          <Terminal className="size-3.5 text-muted-foreground" />
          Session
        </span>
      }
      sub="Recording session and actor provenance"
    >
      {!sess ? (
        <p className="font-mono text-[11.5px] text-faint">No session details recorded.</p>
      ) : (
        <dl className="space-y-2 font-mono text-[11.5px]">
          <ProvRow label="session">
            <SessionLink id={sess.sessionId} />
            {sess.schedule && <span className="ml-2 text-faint">schedule: {sess.schedule}</span>}
          </ProvRow>
          {(sess.agent || sess.model) && (
            <ProvRow label="agent / model">
              <span className="text-foreground">{sess.agent || "—"}</span>
              {sess.model && <span className="ml-1.5 rounded bg-muted px-1.5 py-px text-[10.5px] text-foreground">{sess.model}</span>}
              {sess.subagent && <span className="ml-1 text-muted-foreground">({sess.subagent})</span>}
            </ProvRow>
          )}
          {sess.user && (
            <ProvRow label="user">
              <span className="text-foreground">{sess.user}</span>
            </ProvRow>
          )}
          {sess.t3codeThreadId && (
            <ProvRow label="T3 thread">
              {sess.t3codeThreadUrl ? (
                <a
                  href={sess.t3codeThreadUrl}
                  target="_blank"
                  rel="noreferrer"
                  className="inline-flex items-center gap-1 text-frost hover:underline"
                >
                  <T3Mark className="text-[13px]" />
                  <span className="truncate">{sess.t3codeThreadId}</span>
                  <ExternalLink className="size-3 shrink-0" />
                </a>
              ) : (
                <span className="inline-flex items-center gap-1 text-muted-foreground">
                  <T3Mark className="text-[13px]" />
                  <span className="truncate">{sess.t3codeThreadId}</span>
                </span>
              )}
            </ProvRow>
          )}
          {sess.startedAt > 0n && (
            <ProvRow label="started">
              <span title={new Date(Number(sess.startedAt)).toLocaleString()}>{ago(sess.startedAt, now)}</span>
            </ProvRow>
          )}
          {sess.workspaceIds.length > 0 && (
            <ProvRow label="workspaces">
              <div className="flex flex-wrap gap-1">
                {sess.workspaceIds.map((wid) => (
                  <Link
                    key={wid}
                    to="/workspaces/$id"
                    params={{ id: wid }}
                    className="rounded border border-border px-1.5 py-px text-[10.5px] text-muted-foreground hover:border-primary/50 hover:text-primary"
                  >
                    {wid}
                  </Link>
                ))}
              </div>
            </ProvRow>
          )}
          {sess.commandIds.length > 0 && (
            <ProvRow label="commands">
              <div className="flex flex-wrap gap-1">
                {sess.commandIds.slice(0, 8).map((cid) => (
                  <Link
                    key={cid}
                    to="/commands/$id"
                    params={{ id: cid }}
                    className="rounded border border-border px-1.5 py-px text-[10.5px] text-muted-foreground hover:border-primary/50 hover:text-primary"
                  >
                    {cid}
                  </Link>
                ))}
                {sess.commandIds.length > 8 && <span className="text-faint">+{sess.commandIds.length - 8} more</span>}
              </div>
            </ProvRow>
          )}
        </dl>
      )}
    </Card>
  );
}

function GitProvenanceCard({ run }: { run: BenchmarkRun }) {
  const g = run.git;
  const [showDirty, setShowDirty] = useState(false);

  return (
    <Card
      title={
        <span className="inline-flex items-center gap-1.5">
          <GitBranch className="size-3.5 text-muted-foreground" />
          Git Repository
        </span>
      }
      sub="Exact source revision, branch, and worktree state"
    >
      {!g || (!g.repo && !g.commit && !g.branch && !g.dir) ? (
        <p className="font-mono text-[11.5px] text-faint">No git provenance recorded.</p>
      ) : (
        <dl className="space-y-2 font-mono text-[11.5px]">
          {g.repo && (
            <ProvRow label="repo">
              <span className="break-all text-foreground">{g.repo}</span>
            </ProvRow>
          )}
          {g.branch && (
            <ProvRow label="branch">
              <span className="text-foreground">{g.branch}</span>
              {(g.ahead > 0 || g.behind > 0) && (
                <span className="ml-2 text-faint">
                  +{g.ahead} / -{g.behind} vs {g.baseRef || "base"}
                </span>
              )}
            </ProvRow>
          )}
          {g.commit && (
            <ProvRow label="commit">
              <div className="flex flex-wrap items-center gap-1.5">
                <span className="inline-flex items-center gap-1 text-foreground" title={g.commit}>
                  <GitCommitHorizontal className="size-3 text-faint" />
                  {shortSha(g.commit)}
                </span>
                <CopyButton text={g.commit} label="SHA" />
                {g.describe && g.describe !== shortSha(g.commit) && <span className="text-faint">({g.describe})</span>}
              </div>
              {g.commitSubject && <div className="mt-0.5 font-sans text-[12px] text-muted-foreground">{g.commitSubject}</div>}
              {g.commitAuthor && (
                <div className="mt-0.5 text-[10.5px] text-faint">
                  {g.commitAuthor}
                  {g.commitAt > 0n && ` · ${new Date(Number(g.commitAt)).toLocaleDateString()}`}
                </div>
              )}
            </ProvRow>
          )}
          {g.treeSha && (
            <ProvRow label="tree">
              <span className="text-muted-foreground" title={g.treeSha}>
                {shortSha(g.treeSha)}
              </span>
            </ProvRow>
          )}
          {g.baseCommit && (
            <ProvRow label="merge-base">
              <span className="text-muted-foreground" title={g.baseCommit}>
                {shortSha(g.baseCommit)} {g.baseRef && <span className="text-faint">({g.baseRef})</span>}
              </span>
            </ProvRow>
          )}
          <ProvRow label="worktree">
            {g.dirty ? (
              <span className="text-warning-ink">dirty{g.dirtyFiles > 0 ? ` (${g.dirtyFiles} changed files)` : ""}</span>
            ) : (
              <span className="text-good-ink">clean</span>
            )}
          </ProvRow>
          {(g.pr > 0 || g.boardTask > 0) && (
            <ProvRow label="links">
              <div className="flex flex-wrap gap-2">
                {g.pr > 0 && <span className="rounded border border-border px-1.5 py-px text-foreground">PR #{g.pr}</span>}
                {g.boardTask > 0 && (
                  <Link
                    to="/board/$id"
                    params={{ id: String(g.boardTask) }}
                    className="rounded border border-border px-1.5 py-px text-frost hover:border-frost/60"
                  >
                    board #{g.boardTask}
                  </Link>
                )}
              </div>
            </ProvRow>
          )}
          {g.dir && (
            <ProvRow label="checkout">
              <span className="break-all text-[10.5px] text-faint">{g.dir}</span>
            </ProvRow>
          )}
          {(g.dirtyPaths.length > 0 || g.diffStat) && (
            <div className="pt-1">
              <Collapsible open={showDirty} onOpenChange={setShowDirty}>
                <CollapsibleTrigger className="inline-flex items-center gap-1 text-[10.5px] text-warning-ink hover:underline">
                  <ChevronRight className={`size-3 transition-transform ${showDirty ? "rotate-90" : ""}`} />
                  {showDirty ? "Hide uncommitted changes" : `Show uncommitted changes (${g.dirtyPaths.length || g.dirtyFiles})`}
                </CollapsibleTrigger>
                <CollapsibleContent className="mt-2 space-y-2">
                  {g.dirtyPaths.length > 0 && (
                    <pre className="max-h-40 overflow-auto rounded-lg border border-border bg-muted/40 p-2 text-[10.5px] leading-snug text-muted-foreground">
                      {g.dirtyPaths.join("\n")}
                    </pre>
                  )}
                  {g.diffStat && (
                    <pre className="max-h-40 overflow-auto rounded-lg border border-border bg-muted/40 p-2 text-[10.5px] leading-snug text-muted-foreground">
                      {g.diffStat}
                    </pre>
                  )}
                </CollapsibleContent>
              </Collapsible>
            </div>
          )}
        </dl>
      )}
    </Card>
  );
}

function EnvironmentCard({ run }: { run: BenchmarkRun }) {
  const env = run.environment;
  const envExtra = useMemo(() => prettyExtraJson(env?.extraJson ?? ""), [env?.extraJson]);

  return (
    <Card
      title={
        <span className="inline-flex items-center gap-1.5">
          <Cpu className="size-3.5 text-muted-foreground" />
          Environment &amp; Command
        </span>
      }
      sub="Hardware, OS, build config, and reproducible command"
    >
      <dl className="space-y-2 font-mono text-[11.5px]">
        {env?.host && (
          <ProvRow label="host">
            <span className="text-foreground">{env.host}</span>
            {env.isolatedBench && (
              <span className="ml-1.5 rounded border border-good/40 bg-good-wash px-1 py-px text-[10px] text-good-ink">isolated</span>
            )}
          </ProvRow>
        )}
        {(env?.os || env?.arch || env?.kernel) && (
          <ProvRow label="platform">
            <span className="text-foreground">{[env.os, env.arch].filter(Boolean).join(" / ") || "—"}</span>
            {env.kernel && <div className="mt-0.5 text-[10.5px] text-faint">kernel: {env.kernel}</div>}
          </ProvRow>
        )}
        {(env?.cpuModel || (env?.cpus ?? 0) > 0 || (env?.memoryBytes ?? 0n) > 0n) && (
          <ProvRow label="hardware">
            <span className="text-foreground">{[env?.cpuModel, env?.cpus ? `${env.cpus} CPUs` : "", env?.memoryBytes ? bytes(env.memoryBytes) : ""].filter(Boolean).join(" · ")}</span>
          </ProvRow>
        )}
        {env?.filesystem && (
          <ProvRow label="filesystem">
            <span className="break-words text-muted-foreground">{env.filesystem}</span>
          </ProvRow>
        )}
        {env?.buildConfig && (
          <ProvRow label="build">
            <span className="break-words text-muted-foreground">{env.buildConfig}</span>
          </ProvRow>
        )}
        {run.commandId && (
          <ProvRow label="hotbed cmd">
            <Link to="/commands/$id" params={{ id: run.commandId }} className="text-frost hover:underline">
              {run.commandId}
            </Link>
          </ProvRow>
        )}
        {run.ciRunId && (
          <ProvRow label="CI run">
            {run.ciRunId.startsWith("http") ? (
              <a href={run.ciRunId} target="_blank" rel="noreferrer" className="break-all text-frost hover:underline">
                {run.ciRunId}
              </a>
            ) : (
              <Link to="/ci/$id" params={{ id: run.ciRunId }} className="text-frost hover:underline">
                {run.ciRunId}
              </Link>
            )}
          </ProvRow>
        )}
        {run.command && (
          <div className="pt-1">
            <div className="mb-1 flex items-center justify-between">
              <span className="text-[10px] tracking-wide text-faint uppercase">command</span>
              <CopyButton text={run.command} label="Copy" />
            </div>
            <pre className="max-h-36 overflow-auto rounded-lg border border-border bg-muted/40 p-2 text-[10.5px] leading-relaxed whitespace-pre-wrap break-all text-foreground/90">
              {run.command}
            </pre>
          </div>
        )}
        {envExtra && <ExtraJsonBlock title="Environment extra_json" jsonText={envExtra} compact />}
      </dl>
    </Card>
  );
}

function ProvRow({ label, children }: { label: string; children: React.ReactNode }) {
  return (
    <div className="grid grid-cols-[88px_1fr] items-baseline gap-2">
      <dt className="truncate text-[10.5px] text-faint">{label}</dt>
      <dd className="min-w-0 text-muted-foreground">{children}</dd>
    </div>
  );
}

function CaseSection({ benchCase: c }: { benchCase: BenchmarkCase }) {
  const caseExtra = useMemo(() => prettyExtraJson(c.extraJson), [c.extraJson]);

  return (
    <div className="rounded-xl border border-border/80 bg-background/40 p-3.5 sm:p-4">
      <div className="flex flex-wrap items-baseline justify-between gap-2">
        <div className="min-w-0">
          <h4 className="font-mono text-[13px] font-semibold text-foreground">{c.name}</h4>
          {c.description && <p className="mt-0.5 text-[12px] text-muted-foreground">{c.description}</p>}
        </div>
        {c.parameters.length > 0 && (
          <div className="flex flex-wrap gap-1 font-mono text-[10.5px]">
            {c.parameters.map((p) => (
              <span key={p.key} className="rounded border border-border/70 bg-muted/50 px-1.5 py-px text-muted-foreground">
                <span className="text-faint">{p.key}=</span>
                <span className="text-foreground">{p.value}</span>
              </span>
            ))}
          </div>
        )}
      </div>

      {/* Scalar Metrics Table */}
      {c.metrics.length > 0 && (
        <div className="mt-3 overflow-x-auto">
          <Table filterable={false} className="text-[12px]">
            <TableHeader className="eyebrow">
              <TableRow className="border-border/70 hover:bg-transparent">
                <TableHead className="h-auto px-2 py-1.5 font-normal text-muted-foreground">metric</TableHead>
                <TableHead className="h-auto px-2 py-1.5 text-right font-normal text-muted-foreground">value</TableHead>
                <TableHead className="h-auto px-2 py-1.5 font-normal text-muted-foreground">unit</TableHead>
                <TableHead className="h-auto px-2 py-1.5 font-normal text-muted-foreground">direction</TableHead>
                <TableHead className="h-auto px-2 py-1.5 font-normal text-muted-foreground">samples &amp; spread</TableHead>
                <TableHead className="h-auto px-2 py-1.5 font-normal text-muted-foreground">expectation</TableHead>
              </TableRow>
            </TableHeader>
            <TableBody className="font-mono text-[11.5px]">
              {c.metrics.map((m) => (
                <MetricRow key={m.name} metric={m} />
              ))}
            </TableBody>
          </Table>
        </div>
      )}

      {/* Phase Breakdown */}
      {c.breakdown.length > 0 && <BreakdownView phases={c.breakdown} />}

      {/* Profiler Hotspots */}
      {c.hotspots.length > 0 && <HotspotsView hotspots={c.hotspots} />}

      {/* Histograms */}
      {c.histograms.length > 0 && (
        <div className="mt-4 space-y-3">
          {c.histograms.map((h, i) => (
            <HistogramView key={`${h.name}-${i}`} hist={h} />
          ))}
        </div>
      )}

      {/* Series / Curves */}
      {c.series.length > 0 && (
        <div className="mt-4 grid grid-cols-1 gap-3 lg:grid-cols-2">
          {c.series.map((ser, i) => (
            <SeriesView key={`${ser.name}-${i}`} series={ser} />
          ))}
        </div>
      )}

      {/* Counters */}
      {c.counters.length > 0 && (
        <div className="mt-4">
          <div className="eyebrow mb-2 text-[10px]">Counters</div>
          <div className="grid grid-cols-2 gap-2 sm:grid-cols-3 lg:grid-cols-4">
            {c.counters.map((ct, i) => (
              <MetricTile key={`${ct.name}-${i}`} label={ct.name} value={formatMetricValue(ct.value, ct.unit)} />
            ))}
          </div>
        </div>
      )}

      {caseExtra && (
        <div className="mt-3">
          <ExtraJsonBlock title="Case extra_json" jsonText={caseExtra} compact />
        </div>
      )}
    </div>
  );
}

function MetricRow({ metric: m }: { metric: BenchmarkMetric }) {
  const stats = computeSampleStats(m.samples, m.value);
  const exp = m.expected;

  return (
    <TableRow className="border-border/50 hover:bg-muted/40">
      <TableCell className="px-2 py-1.5 font-medium text-foreground">
        {m.name}
        {m.summaryStat && <span className="ml-1.5 text-[10px] text-faint">({m.summaryStat})</span>}
      </TableCell>
      <TableCell className="num px-2 py-1.5 text-right font-semibold text-foreground">{formatMetricNumber(m.value)}</TableCell>
      <TableCell className="px-2 py-1.5 text-muted-foreground">{m.unit}</TableCell>
      <TableCell className="px-2 py-1.5 text-[10.5px] text-faint">
        {directionArrow(m.direction)} {directionLabel(m.direction)}
      </TableCell>
      <TableCell className="px-2 py-1.5">
        {stats ? (
          <div className="flex flex-wrap items-center gap-2">
            <SampleRangeSpark samples={m.samples} value={m.value} min={stats.min} max={stats.max} />
            <span
              className="text-[10.5px] text-muted-foreground"
              title={`samples: [${m.samples.map((x) => formatMetricNumber(x)).join(", ")}]`}
            >
              n={stats.count} · [{formatMetricNumber(stats.min)}..{formatMetricNumber(stats.max)}]
              {stats.spreadPct !== null && (
                <span className={stats.spreadPct > 20 ? "ml-1 text-warning-ink" : "ml-1 text-faint"}>
                  ({stats.spreadPct.toFixed(1)}% spread)
                </span>
              )}
            </span>
          </div>
        ) : (
          <span className="text-faint">—</span>
        )}
      </TableCell>
      <TableCell className="px-2 py-1.5 text-[10.5px]">
        {exp ? (
          <div className="flex flex-wrap items-center gap-1.5">
            {exp.passed !== undefined && (
              <span
                className={`rounded border px-1 py-px text-[10px] ${
                  exp.passed
                    ? "border-good/40 bg-good-wash text-good-ink"
                    : "border-critical/40 bg-critical/10 text-critical"
                }`}
              >
                {exp.passed ? "pass" : "fail"}
              </span>
            )}
            {exp.target !== undefined && <span className="text-muted-foreground">target {formatMetricNumber(exp.target)}</span>}
            {exp.min !== undefined && <span className="text-muted-foreground">min {formatMetricNumber(exp.min)}</span>}
            {exp.max !== undefined && <span className="text-muted-foreground">max {formatMetricNumber(exp.max)}</span>}
            {exp.gatePct !== undefined && <span className="text-faint">gate ±{exp.gatePct}%</span>}
            {exp.note && <span className="text-faint">{exp.note}</span>}
          </div>
        ) : (
          <span className="text-faint">—</span>
        )}
      </TableCell>
    </TableRow>
  );
}

/** Tiny inline range plot showing individual repeat samples + summary marker. */
function SampleRangeSpark({
  samples,
  value,
  min,
  max,
}: {
  samples: readonly number[];
  value: number;
  min: number;
  max: number;
}) {
  const lo = Number.isFinite(value) ? Math.min(min, value) : min;
  const hi = Number.isFinite(value) ? Math.max(max, value) : max;
  const span = hi - lo;
  const pct = (x: number) => (span > 0 ? ((x - lo) / span) * 100 : 50);
  return (
    <div className="relative h-3 w-16 shrink-0 rounded bg-muted/70" aria-hidden="true">
      <div className="absolute top-1/2 right-1 left-1 h-px bg-border-strong" />
      {samples.filter(Number.isFinite).map((s, i) => (
        <span
          key={i}
          className="absolute top-1/2 size-1.5 -translate-x-1/2 -translate-y-1/2 rounded-full bg-muted-foreground/70"
          style={{ left: `${8 + pct(s) * 0.84}%` }}
        />
      ))}
      {Number.isFinite(value) && (
        <span
          className="absolute top-0.5 bottom-0.5 w-0.5 -translate-x-1/2 rounded bg-primary"
          style={{ left: `${8 + pct(value) * 0.84}%` }}
        />
      )}
    </div>
  );
}

function BreakdownView({ phases }: { phases: readonly BenchmarkPhase[] }) {
  const maxMean = Math.max(...phases.map((p) => p.meanUs), 1e-9);
  return (
    <div className="mt-4">
      <div className="eyebrow mb-2 text-[10px]">Phase Breakdown</div>
      <div className="space-y-1.5 font-mono text-[11px]">
        {phases.map((p, i) => {
          const width = Math.max(2, (p.meanUs / maxMean) * 100);
          return (
            <div key={`${p.phase}-${i}`} className="grid grid-cols-[160px_1fr_auto] items-center gap-3">
              <span className="truncate text-foreground" title={p.phase}>
                {p.phase}
              </span>
              <div className="h-2.5 overflow-hidden rounded bg-muted/70">
                <div className="h-full rounded bg-primary/80" style={{ width: `${width}%` }} />
              </div>
              <span className="num whitespace-nowrap text-muted-foreground">
                {formatMetricNumber(p.meanUs)} µs
                {p.p99Us !== undefined && <span className="ml-1.5 text-faint">p99 {formatMetricNumber(p.p99Us)}</span>}
                {p.sharePct !== undefined && <span className="ml-1.5 text-foreground">({p.sharePct.toFixed(1)}%)</span>}
              </span>
            </div>
          );
        })}
      </div>
    </div>
  );
}

function HotspotsView({ hotspots }: { hotspots: readonly BenchmarkHotspot[] }) {
  const maxPct = Math.max(...hotspots.map((h) => h.selfPct), 1);
  return (
    <div className="mt-4">
      <div className="eyebrow mb-2 text-[10px]">Profiler Hotspots</div>
      <div className="space-y-1.5 font-mono text-[11px]">
        {hotspots.map((h, i) => {
          const width = Math.max(2, (h.selfPct / maxPct) * 100);
          return (
            <div key={`${h.symbol}-${i}`} className="grid grid-cols-[minmax(140px,2fr)_minmax(80px,1fr)_auto] items-center gap-3">
              <span className="truncate text-foreground" title={h.symbol}>
                {h.symbol}
              </span>
              <div className="h-2 overflow-hidden rounded bg-muted/70">
                <div className="h-full rounded bg-frost/80" style={{ width: `${width}%` }} />
              </div>
              <span className="num whitespace-nowrap text-muted-foreground">
                {h.selfPct.toFixed(1)}%
                {h.inclusivePct !== undefined && <span className="ml-1.5 text-faint">incl {h.inclusivePct.toFixed(1)}%</span>}
                {h.metric && <span className="ml-1.5 text-faint">[{h.metric}]</span>}
              </span>
            </div>
          );
        })}
      </div>
    </div>
  );
}

function HistogramView({ hist }: { hist: BenchmarkHistogram }) {
  const maxCount = Math.max(...hist.buckets.map((b) => Number(b.count)), 1);
  return (
    <div>
      <div className="eyebrow mb-1.5 text-[10px]">
        Histogram: {hist.name} {hist.unit && <span className="text-faint">({hist.unit})</span>}
      </div>
      <div className="space-y-1 font-mono text-[10.5px]">
        {hist.buckets.map((b, i) => {
          const count = Number(b.count);
          const width = Math.max(count > 0 ? 2 : 0, (count / maxCount) * 100);
          const label = b.label || (b.le !== undefined ? `≤ ${formatMetricNumber(b.le)}` : "+Inf");
          return (
            <div key={i} className="grid grid-cols-[110px_1fr_72px] items-center gap-2">
              <span className="truncate text-right text-muted-foreground">{label}</span>
              <div className="h-2 overflow-hidden rounded bg-muted/70">
                <div className="h-full rounded bg-primary/75" style={{ width: `${width}%` }} />
              </div>
              <span className="num text-right text-foreground">{count.toLocaleString()}</span>
            </div>
          );
        })}
      </div>
    </div>
  );
}

function SeriesView({ series }: { series: BenchmarkSeries }) {
  const pts = series.points.filter((p) => Number.isFinite(p.x) && Number.isFinite(p.y));
  if (pts.length === 0) return null;
  const xs = pts.map((p) => p.x);
  const ys = pts.map((p) => p.y);
  const minX = Math.min(...xs);
  const maxX = Math.max(...xs);
  const minY = Math.min(...ys);
  const maxY = Math.max(...ys);

  const w = 360;
  const h = 110;
  const padX = 8;
  const padY = 10;
  const coords = pts.map((p) => ({
    x: maxX === minX ? w / 2 : padX + ((p.x - minX) / (maxX - minX)) * (w - padX * 2),
    y: maxY === minY ? h / 2 : h - padY - ((p.y - minY) / (maxY - minY)) * (h - padY * 2),
  }));
  const poly = coords.map((c) => `${c.x.toFixed(1)},${c.y.toFixed(1)}`).join(" ");

  return (
    <div className="rounded-lg border border-border/70 bg-card/50 p-3">
      <div className="mb-1.5 flex items-baseline justify-between gap-2 font-mono text-[11px]">
        <span className="font-medium text-foreground">{series.name}</span>
        <span className="text-[10px] text-faint">
          {pts.length} pts · y: [{formatMetricNumber(minY)}..{formatMetricNumber(maxY)}] {series.yUnit}
        </span>
      </div>
      <svg viewBox={`0 0 ${w} ${h}`} className="h-28 w-full overflow-visible">
        {coords.length >= 2 && (
          <polyline fill="none" stroke="currentColor" strokeWidth="2" className="text-primary" points={poly} />
        )}
        {coords.length <= 32 &&
          coords.map((c, i) => (
            <circle key={i} cx={c.x.toFixed(1)} cy={c.y.toFixed(1)} r={coords.length === 1 ? 3.5 : 2.5} fill="currentColor" className="text-primary" />
          ))}
      </svg>
      <div className="mt-1 flex justify-between font-mono text-[10px] text-faint">
        <span>
          {formatMetricNumber(minX)} {series.xUnit}
        </span>
        <span>{series.xLabel}</span>
        <span>
          {formatMetricNumber(maxX)} {series.xUnit}
        </span>
      </div>
    </div>
  );
}

function ExtraJsonBlock({ title, jsonText, compact = false }: { title: string; jsonText: string; compact?: boolean }) {
  const [open, setOpen] = useState(false);
  return (
    <Collapsible open={open} onOpenChange={setOpen} className={compact ? "" : "rounded-xl border border-border bg-card/60 px-4 py-3"}>
      <CollapsibleTrigger className="inline-flex items-center gap-1.5 font-mono text-[11px] text-muted-foreground hover:text-foreground">
        <ChevronRight className={`size-3.5 transition-transform ${open ? "rotate-90" : ""}`} />
        <FileCode2 className="size-3.5" />
        {title}
      </CollapsibleTrigger>
      <CollapsibleContent className="mt-2">
        <pre className="max-h-80 overflow-auto rounded-lg border border-border bg-muted/40 p-3 font-mono text-[11px] leading-relaxed text-foreground/90">
          {jsonText}
        </pre>
      </CollapsibleContent>
    </Collapsible>
  );
}
