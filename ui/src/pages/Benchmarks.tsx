import { useQuery } from "@tanstack/react-query";
import { Link, useNavigate, useSearch } from "@tanstack/react-router";
import { ArrowLeftRight, FileText, Gauge, GitBranch, ShieldCheck } from "lucide-react";
import { useCallback, useMemo, useState } from "react";
import { Badge } from "@/components/ui/badge";
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table";
import { clients, projectScope, type BenchmarkSummary } from "../api";
import { FacetSelect, FilterBar, FilterBarEnd, FilterSummary, SearchBox, ShowMore, usePaged } from "../components/ListControls";
import { PageTitle } from "../components/PageTitle";
import { Card, Empty, StatTile } from "../components/Panel";
import { ProjectTag } from "../components/ProjectTag";
import { SessionLink } from "../components/SessionLink";
import { distinctFacets, formatMetricValue } from "../lib/benchmarks";
import { ago, shortSha } from "../lib/format";
import { useProject, useScopedSnapshot } from "../lib/project";
import { remoteName } from "../lib/projects";

export interface BenchmarksSearch {
  q?: string;
  kind?: string;
  suite?: string;
  host?: string;
  branch?: string;
  isolated?: boolean;
}

const PAGE = 40;

export function BenchmarksPage() {
  const { data: s } = useScopedSnapshot();
  const [project] = useProject();
  const search = useSearch({ from: "/benchmarks" });
  const navigate = useNavigate({ from: "/benchmarks" });
  const [selected, setSelected] = useState<number[]>([]);

  const q = search.q ?? "";
  const filtering = Boolean(q || search.kind || search.suite || search.host || search.branch || search.isolated);
  const setSearch = useCallback(
    (next: Partial<BenchmarksSearch>) =>
      void navigate({
        search: (prev) => ({ ...prev, ...next }),
        replace: true,
      }),
    [navigate],
  );
  const setQ = useCallback((v: string) => setSearch({ q: v || undefined }), [setSearch]);

  const list = useQuery({
    queryKey: ["benchmarks", project, search.kind, search.suite, search.host, search.branch, search.isolated, q],
    queryFn: () =>
      clients.benchmarks.listBenchmarks({
        scope: projectScope(project),
        kind: search.kind ?? "",
        suite: search.suite ?? "",
        host: search.host ?? "",
        branch: search.branch ?? "",
        isolatedOnly: Boolean(search.isolated),
        query: q,
        limit: 200,
      }),
    refetchInterval: (q) => (q.state.status === "error" ? false : 15_000),
  });

  // Unfiltered facet source for dropdowns — only fetched when filters are active,
  // avoiding a duplicate identical RPC on the default unfiltered page load.
  const allForFacets = useQuery({
    queryKey: ["benchmarks-facets", project],
    enabled: filtering,
    queryFn: () =>
      clients.benchmarks.listBenchmarks({
        scope: projectScope(project),
        limit: 200,
      }),
    staleTime: 15_000,
  });

  const runs = list.data?.benchmarks ?? [];
  const facetSource = filtering ? (allForFacets.data?.benchmarks ?? runs) : runs;
  const facets = useMemo(() => distinctFacets(facetSource), [facetSource]);
  const paged = usePaged(runs, PAGE, `${project}|${q}|${search.kind}|${search.suite}|${search.host}|${search.branch}|${search.isolated}`);

  const stats = useMemo(() => {
    const suiteSet = new Set<string>();
    const hostSet = new Set<string>();
    let isolated = 0;
    for (const r of facetSource) {
      for (const st of r.suites) suiteSet.add(st);
      if (r.environment?.host) hostSet.add(r.environment.host);
      if (r.environment?.isolatedBench) isolated++;
    }
    return {
      total: facetSource.length,
      suites: suiteSet.size,
      isolated,
      hosts: hostSet.size,
    };
  }, [facetSource]);

  const toggleSelect = useCallback((id: number) => {
    setSelected((prev) => {
      if (prev.includes(id)) return prev.filter((x) => x !== id);
      if (prev.length >= 2) return [prev[1]!, id];
      return [...prev, id];
    });
  }, []);

  if (!s) return null;
  const now = Number(s.now);

  return (
    <div className="space-y-6">
      <PageTitle
        title="Benchmarks"
        sub={`Structured benchmark and profiling runs in ${project ?? "every project"}. Recorded via CLI (hotbed bench record); view and compare here.`}
        right={
          <div className="flex flex-wrap items-center gap-2">
            {selected.length === 2 && (
              <Link
                to="/benchmarks/compare"
                search={{ baseline: String(selected[0]), candidate: String(selected[1]) }}
                className="inline-flex items-center gap-1.5 rounded-lg bg-primary px-3 py-1.5 font-mono text-[11.5px] font-medium text-primary-foreground transition-opacity hover:opacity-90"
              >
                <ArrowLeftRight className="size-3.5" />
                Compare #{selected[0]} vs #{selected[1]}
              </Link>
            )}
            <Link
              to="/benchmarks/compare"
              className="inline-flex items-center gap-1.5 rounded-lg border border-border px-3 py-1.5 font-mono text-[11.5px] text-muted-foreground hover:border-border-strong hover:text-foreground"
            >
              <ArrowLeftRight className="size-3.5" />
              Compare runs
            </Link>
          </div>
        }
      />

      <div className="grid grid-cols-2 gap-3 sm:grid-cols-4">
        <StatTile label="Recorded runs" value={stats.total} tone="ember" foot={project ? `in ${project}` : "across all projects"} />
        <StatTile label="Suites" value={stats.suites} foot="distinct benchmark suites" />
        <StatTile label="Isolated (--bench)" value={stats.isolated} tone="good" foot="runs on reserved CPUs" />
        <StatTile label="Hosts" value={stats.hosts} foot="distinct measurement machines" />
      </div>

      <FilterBar>
        <SearchBox value={q} onChange={setQ} placeholder="Search title, slug, suite, metric, commit, prose…" ariaLabel="Search benchmarks" />
        {filtering && (
          <FilterSummary
            shown={runs.length}
            total={facetSource.length}
            onClear={() =>
              setSearch({
                q: undefined,
                kind: undefined,
                suite: undefined,
                host: undefined,
                branch: undefined,
                isolated: undefined,
              })
            }
          />
        )}
        <FilterBarEnd>
          <button
            type="button"
            onClick={() => setSearch({ isolated: search.isolated ? undefined : true })}
            className={`inline-flex h-8 items-center gap-1.5 rounded-lg border px-2.5 font-mono text-[11px] transition-colors ${
              search.isolated
                ? "border-good/50 bg-good-wash text-good-ink"
                : "border-border bg-card/70 text-muted-foreground hover:border-border-strong hover:text-foreground"
            }`}
          >
            <ShieldCheck className="size-3.5" />
            isolated only
          </button>
          <FacetSelect label="kind" allLabel="any kind" value={search.kind} items={facets.kinds.map((v) => ({ value: v, label: v }))} onChange={(kind) => setSearch({ kind })} />
          <FacetSelect label="suite" allLabel="any suite" value={search.suite} items={facets.suites.map((v) => ({ value: v, label: v }))} onChange={(suite) => setSearch({ suite })} />
          <FacetSelect label="host" allLabel="any host" value={search.host} items={facets.hosts.map((v) => ({ value: v, label: v }))} onChange={(host) => setSearch({ host })} />
          <FacetSelect label="branch" allLabel="any branch" value={search.branch} items={facets.branches.map((v) => ({ value: v, label: v }))} onChange={(branch) => setSearch({ branch })} />
        </FilterBarEnd>
      </FilterBar>

      {selected.length === 1 && (
        <div className="flex items-center justify-between rounded-xl border border-border bg-card/70 px-3.5 py-2 font-mono text-[11px] text-muted-foreground">
          <span>Selected #{selected[0]} as baseline — select one more run to compare side by side.</span>
          <button type="button" onClick={() => setSelected([])} className="text-foreground underline hover:text-primary">
            clear
          </button>
        </div>
      )}

      {list.isError && (
        <div className="rounded-xl border border-critical/40 bg-card px-4 py-2.5 font-mono text-[11.5px] text-critical">
          Could not list benchmark runs: {String(list.error)}
        </div>
      )}

      <Card>
        {!list.data && list.isPending ? (
          <div className="py-12 text-center font-mono text-[12px] text-muted-foreground">loading benchmarks…</div>
        ) : runs.length === 0 ? (
          <Empty>
            {filtering ? (
              "No benchmark runs match these filters."
            ) : (
              <div className="space-y-2">
                <p>No benchmark runs recorded yet.</p>
                <p className="font-mono text-[11px] text-muted-foreground">
                  Record one from the CLI: <code className="rounded bg-muted px-1.5 py-0.5 text-foreground">hotbed bench record --file run.json --description "..." --expectations "..." --interpretation "..."</code>
                </p>
              </div>
            )}
          </Empty>
        ) : (
          <>
            <BenchmarkList
              runs={paged.visible}
              now={now}
              showProject={project === null}
              selected={selected}
              onToggleSelect={toggleSelect}
            />
            <ShowMore shown={paged.shown} total={paged.total} step={PAGE} onMore={paged.more} />
          </>
        )}
      </Card>
    </div>
  );
}

function BenchmarkList({
  runs,
  now,
  showProject,
  selected,
  onToggleSelect,
}: {
  runs: BenchmarkSummary[];
  now: number;
  showProject: boolean;
  selected: number[];
  onToggleSelect: (id: number) => void;
}) {
  return (
    <>
      <div className="space-y-3 lg:hidden">
        {runs.map((r) => {
          const isSelected = selected.includes(r.id);
          return (
            <div key={r.id} className="rounded-xl border border-border/70 bg-background/40 p-3 font-mono text-[11px]">
              <div className="flex flex-wrap items-center gap-2">
                <input
                  type="checkbox"
                  checked={isSelected}
                  onChange={() => onToggleSelect(r.id)}
                  aria-label={`Select benchmark #${r.id} for comparison`}
                  className="size-3.5 accent-primary"
                />
                <span className="text-faint">#{r.id}</span>
                {showProject && <ProjectTag name={r.project} />}
                <Badge variant="outline" className="font-mono text-[10px]">
                  {r.kind}
                </Badge>
                {r.environment?.isolatedBench && (
                  <Badge variant="outline" className="border-good/40 bg-good-wash font-mono text-[10px] text-good-ink">
                    isolated
                  </Badge>
                )}
                <span className="ml-auto text-faint">{ago(r.recordedAt, now)}</span>
              </div>
              <Link
                to="/benchmarks/$id"
                params={{ id: String(r.id) }}
                className="mt-1.5 block font-sans text-[14.5px] leading-snug font-medium text-foreground hover:text-primary"
              >
                {r.title}
              </Link>
              <div className="mt-0.5 text-[10.5px] text-faint">{r.slug}</div>
              <GitLine r={r} />
              <div className="mt-2 flex flex-wrap items-center gap-2 text-[10.5px] text-muted-foreground">
                <span>
                  {r.caseCount} {r.caseCount === 1 ? "case" : "cases"} · {r.metricCount} {r.metricCount === 1 ? "metric" : "metrics"}
                </span>
                {r.environment?.host && <span>· {r.environment.host}</span>}
                {r.baselineId > 0 && (
                  <Link
                    to="/benchmarks/compare"
                    search={{ baseline: String(r.baselineId), candidate: String(r.id) }}
                    className="ml-auto text-primary hover:underline"
                  >
                    vs #{r.baselineId} →
                  </Link>
                )}
              </div>
            </div>
          );
        })}
      </div>

      <div className="hidden lg:block">
        <Table filterable={false} className="text-[12px]">
          <TableHeader className="eyebrow">
            <TableRow className="border-border hover:bg-transparent">
              <TableHead className="w-8 px-2 py-2" />
              {["benchmark", ...(showProject ? ["project"] : []), "git", "environment", "measurements", "session · recorded"].map((h) => (
                <TableHead key={h} className="h-auto px-2 py-2 font-normal text-muted-foreground">
                  {h}
                </TableHead>
              ))}
            </TableRow>
          </TableHeader>
          <TableBody className="font-mono text-[11px]">
            {runs.map((r) => {
              const isSelected = selected.includes(r.id);
              return (
                <TableRow key={r.id} className="border-border/60 align-top hover:bg-muted/60">
                  <TableCell className="px-2 py-2.5">
                    <input
                      type="checkbox"
                      checked={isSelected}
                      onChange={() => onToggleSelect(r.id)}
                      aria-label={`Select benchmark #${r.id} for comparison`}
                      className="mt-1 size-3.5 accent-primary"
                    />
                  </TableCell>
                  <TableCell className="max-w-[380px] px-2 py-2.5 whitespace-normal">
                    <div className="flex flex-wrap items-baseline gap-2">
                      <Link
                        to="/benchmarks/$id"
                        params={{ id: String(r.id) }}
                        className="font-sans text-[14px] font-medium text-foreground hover:text-primary"
                      >
                        {r.title}
                      </Link>
                      <span className="text-faint">#{r.id}</span>
                    </div>
                    <div className="mt-0.5 flex flex-wrap items-center gap-1.5 text-[10.5px] text-faint">
                      <span>{r.slug}</span>
                      <Badge variant="outline" className="h-4 px-1.5 font-mono text-[9.5px] font-normal">
                        {r.kind}
                      </Badge>
                      {(r.hasDescription || r.hasExpectations || r.hasInterpretation) && (
                        <span
                          className="inline-flex items-center gap-0.5 text-muted-foreground"
                          title={[
                            r.hasDescription && "description",
                            r.hasExpectations && "expectations",
                            r.hasInterpretation && "interpretation",
                          ]
                            .filter(Boolean)
                            .join(", ")}
                        >
                          <FileText className="size-3" />
                          {[r.hasDescription && "desc", r.hasExpectations && "exp", r.hasInterpretation && "interp"].filter(Boolean).join("·")}
                        </span>
                      )}
                    </div>
                    {r.tags.length > 0 && (
                      <div className="mt-1 flex flex-wrap gap-1">
                        {r.tags.slice(0, 6).map((t) => (
                          <span key={t} className="rounded bg-muted px-1.5 py-px text-[10px] text-muted-foreground">
                            {t}
                          </span>
                        ))}
                        {r.tags.length > 6 && <span className="text-[10px] text-faint">+{r.tags.length - 6}</span>}
                      </div>
                    )}
                  </TableCell>
                  {showProject && (
                    <TableCell className="px-2 py-2.5">
                      <ProjectTag name={r.project} />
                    </TableCell>
                  )}
                  <TableCell className="px-2 py-2.5 whitespace-normal">
                    <GitLine r={r} />
                  </TableCell>
                  <TableCell className="px-2 py-2.5 whitespace-normal text-muted-foreground">
                    {r.environment?.host ? (
                      <div>
                        <span className="text-foreground">{r.environment.host}</span>
                        {r.environment.isolatedBench && (
                          <span className="ml-1.5 rounded border border-good/40 bg-good-wash px-1 py-px text-[9.5px] text-good-ink">isolated</span>
                        )}
                      </div>
                    ) : (
                      <span className="text-faint">—</span>
                    )}
                    <div className="mt-0.5 text-[10.5px] text-faint">
                      {[r.environment?.os, r.environment?.arch, r.environment?.cpus ? `${r.environment.cpus}c` : ""].filter(Boolean).join(" · ")}
                    </div>
                  </TableCell>
                  <TableCell className="max-w-[260px] px-2 py-2.5 whitespace-normal">
                    <div className="flex items-center gap-1.5 text-foreground">
                      <Gauge className="size-3 text-muted-foreground" />
                      <span>
                        {r.caseCount} {r.caseCount === 1 ? "case" : "cases"} · {r.metricCount} {r.metricCount === 1 ? "metric" : "metrics"}
                      </span>
                    </div>
                    {r.headlineMetrics.length > 0 && (
                      <div className="mt-1 space-y-0.5 text-[10.5px] text-muted-foreground">
                        {r.headlineMetrics.slice(0, 2).map((hm, i) => (
                          <div key={i} className="truncate" title={`${hm.suite}/${hm.caseName}/${hm.name}`}>
                            <span className="text-faint">{hm.name}:</span>{" "}
                            <span className="text-foreground">{formatMetricValue(hm.value, hm.unit)}</span>
                          </div>
                        ))}
                      </div>
                    )}
                    {r.baselineId > 0 && (
                      <Link
                        to="/benchmarks/compare"
                        search={{ baseline: String(r.baselineId), candidate: String(r.id) }}
                        className="mt-1 inline-block text-[10.5px] text-primary hover:underline"
                      >
                        compare vs #{r.baselineId} →
                      </Link>
                    )}
                  </TableCell>
                  <TableCell className="px-2 py-2.5 whitespace-normal text-muted-foreground">
                    <div className="flex flex-wrap items-center gap-1.5">
                      <SessionLink id={r.session?.sessionId ?? ""} />
                      {r.session?.model && <span className="rounded bg-muted px-1 py-px text-[10px] text-foreground">{r.session.model}</span>}
                    </div>
                    <div className="mt-0.5 text-[10.5px] text-faint" title={new Date(Number(r.recordedAt)).toLocaleString()}>
                      {ago(r.recordedAt, now)}
                    </div>
                  </TableCell>
                </TableRow>
              );
            })}
          </TableBody>
        </Table>
      </div>
    </>
  );
}

function GitLine({ r }: { r: BenchmarkSummary }) {
  const g = r.git;
  if (!g || (!g.repo && !g.branch && !g.commit)) {
    return <span className="text-faint">—</span>;
  }
  return (
    <div className="space-y-0.5 text-[10.5px] text-muted-foreground">
      <div className="flex flex-wrap items-center gap-1">
        {g.repo && <span className="text-foreground">{remoteName(g.repo)}</span>}
        {g.branch && (
          <span className="inline-flex items-center gap-0.5">
            <GitBranch className="size-3 text-faint" />
            {g.branch}
          </span>
        )}
      </div>
      <div className="flex flex-wrap items-center gap-1.5 text-faint">
        {g.commit && <span className="text-foreground/85">{shortSha(g.commit)}</span>}
        {g.dirty && <span className="text-warning-ink">dirty{g.dirtyFiles > 0 ? ` (${g.dirtyFiles})` : ""}</span>}
        {g.pr > 0 && <span>PR #{g.pr}</span>}
        {g.boardTask > 0 && <span>board #{g.boardTask}</span>}
      </div>
    </div>
  );
}
