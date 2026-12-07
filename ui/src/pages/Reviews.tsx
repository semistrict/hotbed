import { keepPreviousData, useQuery } from "@tanstack/react-query";
import { Link, useNavigate, useSearch } from "@tanstack/react-router";
import { useCallback } from "react";
import { filterTableRows, Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table";
import { clients, projectScope, ReviewState, type Review, type Snapshot } from "../api";
import { SessionLink } from "../components/SessionLink";
import { ProjectTag } from "../components/ProjectTag";
import { FacetSelect, FilterBar, FilterBarEnd, FilterSummary, SearchBox, SegmentTabs, ShowMore, usePaged, facetCounts } from "../components/ListControls";
import { Card, Empty, StatTile } from "../components/Panel";
import { ago } from "../lib/format";
import { useProject, useScopedSnapshot } from "../lib/project";
import { remoteName } from "../lib/projects";
import { byStage, reviewerModels, reviewModels, REVIEWS_TAB_STATES, toResolve, versionLine, type ReviewsTab } from "../lib/reviews";
import { PageTitle } from "../components/PageTitle";

export interface ReviewsSearch {
  tab?: ReviewsTab;
  q?: string;
  model?: string;
}

const PAGE = 40;

export function ReviewsPage() {
  const { data: s } = useScopedSnapshot();
  if (!s) return null;
  return <Reviews s={s} />;
}

function Reviews({ s }: { s: Snapshot }) {
  const [project] = useProject();
  const search = useSearch({ from: "/reviews" });
  const navigate = useNavigate({ from: "/reviews" });
  const tab: ReviewsTab = search.tab ?? "open";
  const q = search.q ?? "";
  const setSearch = useCallback((next: Partial<ReviewsSearch>) => void navigate({ search: (prev) => ({ ...prev, ...next }), replace: true }), [navigate]);
  const setQ = useCallback((v: string) => setSearch({ q: v || undefined }), [setSearch]);

  // The open reviews are few and change by the second: the tiles and the open
  // tab follow them closely. The ended ones are most of the list and do not
  // change, so they are fetched only for a tab that shows them, and slowly.
  const open = useQuery({
    queryKey: ["reviews", project, "open"],
    queryFn: async () => (await clients.reviews.listReviews({ scope: projectScope(project), states: REVIEWS_TAB_STATES.open })).reviews,
    refetchInterval: 2000,
    placeholderData: (prev, prevQuery) => (prevQuery?.queryKey[1] === project ? prev : undefined),
  });
  const rest = useQuery({
    queryKey: ["reviews", project, tab],
    queryFn: async () => (await clients.reviews.listReviews({ scope: projectScope(project), states: REVIEWS_TAB_STATES[tab] })).reviews,
    enabled: tab !== "open",
    refetchInterval: 15_000,
    placeholderData: keepPreviousData,
  });
  const list = tab === "open" ? open : rest;
  const now = Number(s.now);
  const openReviews = open.data ?? [];
  const underWay = openReviews.filter((r) => r.state === ReviewState.REQUESTED || r.state === ReviewState.IN_PROGRESS);
  const toDecide = openReviews.filter((r) => toResolve(r) > 0);
  const reviews = tab === "open" ? byStage(openReviews) : (rest.data ?? []);

  const models = facetCounts(reviews.flatMap(reviewModels), (m) => m);
  const narrowed = search.model ? reviews.filter((r) => reviewModels(r).includes(search.model!)) : reviews;
  const filtered = filterTableRows(narrowed, q, reviewSearchText);
  const filtering = q !== "" || search.model !== undefined;
  const paged = usePaged(filtered, PAGE, `${project}|${tab}|${q}|${search.model}`);

  return (
    <div className="space-y-6">
      <PageTitle
        title="Reviews"
        sub={`Reviews of an exact version by reviewer agents, in ${project ?? "every project"}. The agent that asked decides each finding; respond to any of them, and it reads what you said.`}
      />
      <div className="grid grid-cols-2 gap-3 sm:grid-cols-4">
        <StatTile label="Under way" value={underWay.length} tone="ember" foot={`${underWay.filter((r) => r.state === ReviewState.REQUESTED).length} waiting for a reviewer`} />
        <StatTile label="To resolve" value={toDecide.length} foot="done, with findings undecided or accepted and not yet fixed" />
        <StatTile label="Important" value={openReviews.reduce((n, r) => n + r.important, 0)} foot="findings in open reviews" />
        <StatTile label="Responses" value={openReviews.reduce((n, r) => n + r.responses, 0)} foot="in open reviews, yours and the agents'" />
      </div>
      <FilterBar>
        <SegmentTabs
          ariaLabel="Reviews"
          value={tab}
          onChange={(v) => setSearch({ tab: v === "open" ? undefined : v })}
          items={[
            { value: "open", label: "Open", count: openReviews.length },
            { value: "closed", label: "Closed" },
            { value: "all", label: "All" },
          ]}
        />
        <SearchBox value={q} onChange={setQ} placeholder="Search title, repo, branch, session…" ariaLabel="Search reviews" />
        {filtering && <FilterSummary shown={filtered.length} total={reviews.length} onClear={() => setSearch({ q: undefined, model: undefined })} />}
        <FilterBarEnd>
          <FacetSelect label="model" allLabel="any model" value={search.model} items={models} onChange={(model) => setSearch({ model })} />
        </FilterBarEnd>
      </FilterBar>
      {list.isError && <div className="rounded-xl border border-critical/40 bg-card px-4 py-2.5 font-mono text-[11.5px] text-critical">Could not list the reviews: {String(list.error)}</div>}
      <Card>
        {!list.data && list.isPending ? (
          <div className="py-12 text-center font-mono text-[12px] text-muted-foreground">loading reviews…</div>
        ) : reviews.length === 0 ? (
          <Empty>{tab === "open" ? "No open reviews. An agent asks for one with hotbed review request." : "No reviews here yet."}</Empty>
        ) : filtered.length === 0 ? (
          <Empty>No reviews match these filters.</Empty>
        ) : (
          <>
            <ReviewTable reviews={paged.visible} now={now} showProject={project === null} />
            <ShowMore shown={paged.shown} total={paged.total} step={PAGE} onMore={paged.more} />
          </>
        )}
      </Card>
    </div>
  );
}

/** What a review's search matches: its title, where it is, its state and who worked on it. */
function reviewSearchText(r: Review): (string | number)[] {
  const st = REVIEW_STATE[r.state] ?? REVIEW_STATE[ReviewState.REQUESTED];
  return [
    `#${r.id}`,
    r.title,
    r.repo ? remoteName(r.repo) : "",
    r.repo,
    r.branch,
    r.base,
    r.head,
    versionLine(r),
    r.snapshotOf ? "uncommitted" : "",
    r.project,
    st.text,
    r.implementer?.session || r.requested?.session || "",
    ...reviewModels(r),
  ];
}

export const REVIEW_STATE: Record<ReviewState, { text: string; className: string }> = {
  [ReviewState.UNSPECIFIED]: { text: "◌ waiting for a reviewer", className: "text-muted-foreground" },
  [ReviewState.REQUESTED]: { text: "◌ waiting for a reviewer", className: "text-muted-foreground" },
  [ReviewState.IN_PROGRESS]: { text: "● reviewing", className: "text-primary" },
  [ReviewState.DONE]: { text: "✓ done", className: "text-good-ink" },
  [ReviewState.FAILED]: { text: "✕ failed", className: "text-critical" },
  [ReviewState.CANCELLED]: { text: "⊘ cancelled", className: "text-faint" },
  [ReviewState.CLOSED]: { text: "✓ closed", className: "text-muted-foreground" },
};

function ReviewTable({ reviews, now, showProject }: { reviews: Review[]; now: number; showProject: boolean }) {
  return (
    <>
      <div className="space-y-3 lg:hidden">
        {reviews.map((r) => {
          const st = REVIEW_STATE[r.state] ?? REVIEW_STATE[ReviewState.REQUESTED];
          return (
            <div key={r.id} className="rounded-xl border border-border/70 bg-background/40 p-3 font-mono text-[11px]">
              <div className="flex flex-wrap items-center gap-2">
                <span className="text-faint">#{r.id}</span>
                {showProject && <ProjectTag name={r.project} />}
                <span className={st.className}>{st.text}</span>
                {toResolve(r) > 0 && <span className="ml-auto text-primary"><OpenCounts r={r} /></span>}
              </div>
              <Link to="/reviews/$id" params={{ id: String(r.id) }} className="mt-1.5 block font-sans text-[14.5px] leading-snug font-medium text-foreground hover:text-primary">
                {r.title}
              </Link>
              <div className="mt-1 break-words text-[10.5px] text-muted-foreground" title={`${r.base}..${r.head}`}>
                {r.repo && <span className="text-foreground">{remoteName(r.repo)} </span>}
                {r.branch && <span>{r.branch} · </span>}
                {versionLine(r)}
                {r.snapshotOf && <span className="text-warning-ink"> · uncommitted</span>}
              </div>
              <div className="mt-2 flex flex-wrap items-center justify-between gap-2 border-t border-border/60 pt-2 text-[10.5px]">
                <SeverityCounts r={r} />
                <span className="text-muted-foreground">{r.responses} resp</span>
              </div>
              <div className="mt-1.5 text-[10.5px] text-muted-foreground">
                {r.requested && (
                  <span>
                    impl: {r.implementerModel || r.implementer?.model || "unknown"} <SessionLink id={r.implementer?.session || r.requested.session} empty={null} />{" "}
                    <span className="text-faint">{ago(r.requested.at, now)}</span>
                  </span>
                )}
                <div className="text-faint">
                  {(() => {
                    const models = reviewerModels(r);
                    return models.length > 0 ? `rev: ${models.join(", ")}` : "no reviewer yet";
                  })()}
                </div>
              </div>
            </div>
          );
        })}
      </div>

      <div className="hidden lg:block">
        <Table filterable={false} className="text-[12px]">
          <TableHeader className="eyebrow">
            <TableRow className="border-border hover:bg-transparent">
              {["review", ...(showProject ? ["project"] : []), "state", "findings", "to resolve", "responses", "implementer · reviewers"].map((h) => (
                <TableHead key={h} className="h-auto px-2 py-2 font-normal text-muted-foreground">
                  {h}
                </TableHead>
              ))}
            </TableRow>
          </TableHeader>
          <TableBody className="font-mono text-[11px]">
            {reviews.map((r) => {
              const st = REVIEW_STATE[r.state] ?? REVIEW_STATE[ReviewState.REQUESTED];
              const models = reviewerModels(r);
              return (
                <TableRow key={r.id} className="border-border/60 align-top hover:bg-muted/60">
                  <TableCell className="px-2 py-2.5 whitespace-normal">
                    <Link to="/reviews/$id" params={{ id: String(r.id) }} className="font-sans text-[14px] font-medium text-foreground hover:text-primary">
                      {r.title}
                    </Link>
                    <span className="ml-2 text-faint">#{r.id}</span>
                    <div className="mt-0.5 text-[10.5px] text-muted-foreground" title={`${r.base}..${r.head}`}>
                      {r.repo && <span className="text-foreground">{remoteName(r.repo)} </span>}
                      {r.branch && <span>{r.branch} · </span>}
                      {versionLine(r)}
                      {r.snapshotOf && <span className="text-warning-ink"> · uncommitted</span>}
                    </div>
                  </TableCell>
                  {showProject && (
                    <TableCell className="px-2 py-2.5">
                      <ProjectTag name={r.project} />
                    </TableCell>
                  )}
                  <TableCell className={`px-2 py-2.5 ${st.className}`}>{st.text}</TableCell>
                  <TableCell className="px-2 py-2.5">
                    <SeverityCounts r={r} stacked />
                  </TableCell>
                  <TableCell className={`px-2 py-2.5 ${toResolve(r) > 0 ? "text-primary" : "text-faint"}`}>{toResolve(r) > 0 ? <OpenCounts r={r} stacked /> : 0}</TableCell>
                  <TableCell className="px-2 py-2.5 text-muted-foreground">{r.responses}</TableCell>
                  <TableCell className="px-2 py-2.5 text-muted-foreground">
                    {r.requested && (
                      <div>
                        <span className="text-foreground">{r.implementerModel || r.implementer?.model || "unknown"}</span>{" "}
                        <SessionLink id={r.implementer?.session || r.requested.session} empty={null} />{" "}
                        <span className="text-faint">{ago(r.requested.at, now)}</span>
                      </div>
                    )}
                    <div className="text-faint">
                      {models.length > 0 ? `→ ${models.join(", ")}${r.reviewers.length > 1 ? ` (${r.reviewers.length})` : ""}` : "no reviewer yet"}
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

export function SeverityCounts({ r, stacked = false }: { r: Review; stacked?: boolean }) {
  const { important, preExisting, nits } = r;
  if (important + preExisting + nits === 0) {
    return <span className="text-faint">{r.state === ReviewState.DONE || r.state === ReviewState.CLOSED ? "none" : "—"}</span>;
  }
  return (
    <span className={stacked ? "flex flex-col" : "flex gap-2 font-mono text-[11px]"}>
      {important > 0 && <span className="text-critical">{important} important</span>}
      {preExisting > 0 && <span className="text-warning-ink">{preExisting} pre-existing</span>}
      {nits > 0 && <span className="text-muted-foreground">{nits} nit{nits > 1 ? "s" : ""}</span>}
    </span>
  );
}

/** A done review's findings still to resolve: undecided ("open") and accepted but not yet fixed. */
function OpenCounts({ r, stacked = false }: { r: Review; stacked?: boolean }) {
  return (
    <span className={stacked ? "flex flex-col" : "inline-flex gap-2"}>
      {r.open > 0 && <span>{r.open} open</span>}
      {r.accepted > 0 && <span title="accepted, not yet marked fixed, deferred or won't fix">{r.accepted} accepted</span>}
    </span>
  );
}
