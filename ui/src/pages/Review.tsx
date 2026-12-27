import { useReviewSubmission } from "../lib/reviewSubmission";
import { queryOptions, useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Link, useNavigate, useParams, useSearch } from "@tanstack/react-router";
import { ChevronRightIcon, FileCode2, Flag, Sparkles } from "lucide-react";
import { useCallback, useEffect, useState } from "react";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Collapsible, CollapsibleContent, CollapsibleTrigger } from "@/components/ui/collapsible";
import { Textarea } from "@/components/ui/textarea";
import {
  ActorKind,
  clients,
  FindingDecision,
  FindingSeverity,
  FindingVerdict,
  QuickResponse,
  ReviewerState,
  ReviewState,
  type Finding,
  type Location,
  type Review,
  type ReviewBatch,
  type Reviewer,
  type ReviewEvent,
  type ReviewWalkthrough,
  type Snapshot,
} from "../api";
import { CopyButton } from "../components/CopyButton";
import type { DiffLayoutStyle } from "../components/DiffHunkView";
import { Markdown } from "../components/Markdown";
import { PierreDiffProvider } from "../components/PierreDiffProvider";
import { ProjectTag } from "../components/ProjectTag";
import { ReviewFilesView } from "../components/ReviewFilesView";
import {
  FinishReviewButton,
  FinishReviewDialog,
  PendingReviewDock,
  SubmittedReviewBanner,
} from "../components/ReviewSubmitBar";
import { ReviewWalkthroughView } from "../components/ReviewWalkthroughView";
import { SessionLink } from "../components/SessionLink";
import { StampLine } from "../components/StampLine";
import { T3ThreadTag } from "../components/T3ThreadTag";
import { Card, Empty } from "../components/Panel";
import { useSnapshot } from "../lib/data";
import { ago, shortSha } from "../lib/format";
import {
  createPendingComment,
  loadPendingComments,
  savePendingComments,
  type NewPendingReviewComment,
  type PendingReviewComment,
} from "../lib/pendingReview";
import { remoteName } from "../lib/projects";
import { actorSummary, isUserActor } from "../lib/stamps";
import {
  bySeverity,
  commitUrl,
  ended,
  findingReviewer,
  handled,
  numbered,
  QUICKS,
  quickLabel,
  SEVERITIES,
  thread,
  where,
} from "../lib/reviews";
import { REVIEW_STATE, SeverityCounts } from "./Reviews";

export type ReviewViewMode = "walkthrough" | "files" | "findings";

export interface ReviewSearch {
  view?: ReviewViewMode;
  step?: number;
  file?: string;
}

export function keepPreviousForSameReview<T>(
  prev: T | undefined,
  prevQuery: { queryKey: readonly unknown[] } | undefined,
  reviewId: number,
): T | undefined {
  return prevQuery?.queryKey[1] === reviewId ? prev : undefined;
}

export function reviewQueryOptions(reviewId: number) {
  return queryOptions({
    queryKey: ["review", reviewId] as const,
    queryFn: () => clients.reviews.getReview({ id: reviewId }),
    refetchInterval: (q) => (q.state.status === "error" ? false : q.state.data && ended(q.state.data.state) ? 30_000 : 2000),
  });
}

export function reviewWalkthroughQueryOptions(reviewId: number, walkthroughUpdatedAt: bigint) {
  return queryOptions({
    queryKey: ["review-walkthrough", reviewId, String(walkthroughUpdatedAt)] as const,
    queryFn: () => clients.reviews.getWalkthrough({ reviewId }),
    enabled: walkthroughUpdatedAt > 0n,
    placeholderData: (prev, prevQuery) => keepPreviousForSameReview(prev, prevQuery, reviewId),
  });
}

export function ReviewPage() {
  const { id } = useParams({ from: "/reviews/$id" });
  const search = useSearch({ from: "/reviews/$id" });
  const navigate = useNavigate({ from: "/reviews/$id" });
  const { data: s } = useSnapshot();
  const reviewId = Number(id);
  const review = useQuery(reviewQueryOptions(reviewId));
  const walkthroughUpdatedAt = review.data?.walkthroughUpdatedAt ?? 0n;
  const walkthrough = useQuery(reviewWalkthroughQueryOptions(reviewId, walkthroughUpdatedAt));

  const setSearch = useCallback(
    (next: Partial<ReviewSearch>) => void navigate({ search: (prev) => ({ ...prev, ...next }), replace: true }),
    [navigate],
  );

  if (!s) return null;
  if (review.isError) return <div className="rounded-xl border border-critical/40 bg-card p-6 font-mono text-[12px] text-critical">{String(review.error)}</div>;
  if (!review.data) return <div className="py-24 text-center font-mono text-[12px] text-muted-foreground">loading review {id}…</div>;
  return (
    <ReviewView
      s={s}
      r={review.data}
      walkthrough={walkthroughUpdatedAt > 0n ? walkthrough.data : undefined}
      walkthroughLoading={walkthroughUpdatedAt > 0n && walkthrough.isPending && !walkthrough.data}
      walkthroughError={walkthroughUpdatedAt > 0n && walkthrough.isError ? walkthrough.error : undefined}
      search={search}
      onSearch={setSearch}
    />
  );
}

const REVIEWER_STATE: Record<ReviewerState, { text: string; className: string }> = {
  [ReviewerState.UNSPECIFIED]: { text: "◌ unknown", className: "text-muted-foreground" },
  [ReviewerState.IN_PROGRESS]: { text: "● reviewing", className: "text-primary" },
  [ReviewerState.DONE]: { text: "✓ done", className: "text-good-ink" },
  [ReviewerState.FAILED]: { text: "✕ failed", className: "text-critical" },
};

function ReviewView({
  s,
  r,
  walkthrough,
  walkthroughLoading,
  walkthroughError,
  search,
  onSearch,
}: {
  s: Snapshot;
  r: Review;
  walkthrough?: ReviewWalkthrough;
  walkthroughLoading: boolean;
  walkthroughError?: unknown;
  search: ReviewSearch;
  onSearch: (next: Partial<ReviewSearch>) => void;
}) {
  const now = Number(s.now);
  const groups = bySeverity(r.findings);
  const state = REVIEW_STATE[r.state] ?? REVIEW_STATE[ReviewState.REQUESTED];
  const implStamp = r.implementer ?? r.requested;
  const implModel = r.implementerModel || implStamp?.model || "";
  const separateRequester = r.implementer && r.requested && r.implementer.session !== r.requested.session;
  const hasWalkthrough = r.walkthroughUpdatedAt > 0n;
  const activeView: ReviewViewMode = search.view ?? (hasWalkthrough ? "walkthrough" : "findings");
  const activeStep = search.step ?? 1;

  const jumpToFinding = useCallback(
    (findingId: number) => {
      onSearch({ view: "findings" });
      requestAnimationFrame(() => {
        document.getElementById(`finding-${findingId}`)?.scrollIntoView({ behavior: "smooth", block: "start" });
      });
    },
    [onSearch],
  );

  const [diffStyle, setDiffStyle] = useState<DiffLayoutStyle>("unified");
  const [pendingComments, setPendingComments] = useState<PendingReviewComment[]>(() =>
    loadPendingComments(r.id),
  );
  const [finishOpen, setFinishOpen] = useState(false);
  const [lastSubmittedBatch, setLastSubmittedBatch] = useState<ReviewBatch | null>(null);

  useEffect(() => {
    setPendingComments(loadPendingComments(r.id));
    setFinishOpen(false);
    setLastSubmittedBatch(null);
  }, [r.id]);

  const addPendingComment = useCallback(
    (input: NewPendingReviewComment) => {
      setPendingComments((prev) => {
        const next = [...prev, createPendingComment(input)];
        savePendingComments(r.id, next);
        return next;
      });
    },
    [r.id],
  );

  const updatePendingComment = useCallback(
    (commentId: string, text: string) => {
      setPendingComments((prev) => {
        const next = prev.map((c) => (c.id === commentId ? { ...c, text } : c));
        savePendingComments(r.id, next);
        return next;
      });
    },
    [r.id],
  );

  const deletePendingComment = useCallback(
    (commentId: string) => {
      setPendingComments((prev) => {
        const next = prev.filter((c) => c.id !== commentId);
        savePendingComments(r.id, next);
        return next;
      });
    },
    [r.id],
  );

  const discardPendingComments = useCallback(() => {
    setPendingComments([]);
    savePendingComments(r.id, []);
  }, [r.id]);

  const jumpToStep = useCallback(
    (stepIndex: number) => {
      onSearch({ view: "walkthrough", step: stepIndex });
    },
    [onSearch],
  );

  const jumpToPendingComment = useCallback(
    (comment: PendingReviewComment) => {
      if (comment.walkthroughStep > 0) {
        onSearch({ view: "walkthrough", step: comment.walkthroughStep });
        requestAnimationFrame(() => {
          const targetId = comment.hunkId ? `hunk-${comment.hunkId}` : `step-${comment.walkthroughStep}`;
          document.getElementById(targetId)?.scrollIntoView({ behavior: "smooth", block: "center" });
        });
        return;
      }
      if (comment.path) {
        onSearch({ view: "files", file: comment.path });
      }
    },
    [onSearch],
  );

  return (
    <div className="space-y-6">
      <nav className="rise font-mono text-[11px] text-muted-foreground">
        <Link to="/reviews" className="hover:text-primary">
          Reviews
        </Link>{" "}
        / #{r.id}
      </nav>
      <header className="rise space-y-2">
        <div className="flex flex-wrap items-center gap-3">
          <ProjectTag name={r.project} />
          <span className={`font-mono text-[11px] ${state.className}`}>{state.text}</span>
          <SeverityCounts r={r} />
          {hasWalkthrough && (
            <Badge variant="outline" className="h-auto rounded-md border-primary/40 bg-ember-wash px-1.5 py-0.5 font-mono text-[10.5px] font-normal text-primary">
              walkthrough · {r.walkthroughSteps} step{r.walkthroughSteps === 1 ? "" : "s"}
            </Badge>
          )}
        </div>
        <h1 className="display text-[26px] leading-tight font-semibold text-balance sm:text-[34px] lg:text-[38px]">{r.title}</h1>
      </header>

      {/* Primary View Switcher: Walkthrough (Guide View) · Files (File Tree) · Findings */}
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div role="tablist" aria-label="Review view" className="inline-flex rounded-xl border border-border bg-card p-1 font-mono text-[11.5px]">
          <button
            type="button"
            role="tab"
            aria-selected={activeView === "walkthrough"}
            onClick={() => onSearch({ view: "walkthrough" })}
            className={`inline-flex items-center gap-1.5 rounded-lg px-3 py-1.5 transition-colors ${
              activeView === "walkthrough" ? "bg-ember-wash text-primary font-semibold" : "text-muted-foreground hover:text-foreground"
            }`}
          >
            <Sparkles className="size-3.5" />
            <span>Walkthrough</span>
            {r.walkthroughSteps > 0 && <span className="text-[10px] opacity-80">({r.walkthroughSteps})</span>}
          </button>
          <button
            type="button"
            role="tab"
            aria-selected={activeView === "files"}
            onClick={() => onSearch({ view: "files" })}
            className={`inline-flex items-center gap-1.5 rounded-lg px-3 py-1.5 transition-colors ${
              activeView === "files" ? "bg-ember-wash text-primary font-semibold" : "text-muted-foreground hover:text-foreground"
            }`}
          >
            <FileCode2 className="size-3.5" />
            <span>Files</span>
            {walkthrough && <span className="text-[10px] opacity-80">({walkthrough.files.length})</span>}
          </button>
          <button
            type="button"
            role="tab"
            aria-selected={activeView === "findings"}
            onClick={() => onSearch({ view: "findings" })}
            className={`inline-flex items-center gap-1.5 rounded-lg px-3 py-1.5 transition-colors ${
              activeView === "findings" ? "bg-ember-wash text-primary font-semibold" : "text-muted-foreground hover:text-foreground"
            }`}
          >
            <Flag className="size-3.5" />
            <span>Findings</span>
            <span className="text-[10px] opacity-80">({r.findings.length})</span>
          </button>
        </div>

        <FinishReviewButton
          pendingCount={pendingComments.length}
          onClick={() => setFinishOpen(true)}
        />
      </div>

      {lastSubmittedBatch && (
        <SubmittedReviewBanner
          batch={lastSubmittedBatch}
          onDismiss={() => setLastSubmittedBatch(null)}
        />
      )}

      {activeView === "walkthrough" ? (
        walkthrough ? (
          <PierreDiffProvider>
            <ReviewWalkthroughView
              review={r}
              walkthrough={walkthrough}
              activeStep={activeStep}
              now={now}
              diffStyle={diffStyle}
              pendingComments={pendingComments}
              onAddPending={addPendingComment}
              onUpdatePending={updatePendingComment}
              onDeletePending={deletePendingComment}
              onDiffStyleChange={setDiffStyle}
              onSelectStep={jumpToStep}
              onJumpFinding={jumpToFinding}
              onOpenFiles={() => onSearch({ view: "files" })}
            />
          </PierreDiffProvider>
        ) : walkthroughLoading ? (
          <Card>
            <div className="py-12 text-center font-mono text-[12px] text-muted-foreground">loading PR walkthrough…</div>
          </Card>
        ) : walkthroughError ? (
          <div className="rounded-xl border border-critical/40 bg-card p-6 font-mono text-[12px] text-critical">{String(walkthroughError)}</div>
        ) : (
          <WalkthroughEmptyState reviewId={r.id} />
        )
      ) : activeView === "files" ? (
        walkthrough ? (
          <PierreDiffProvider>
            <ReviewFilesView
              review={r}
              walkthrough={walkthrough}
              selectedFile={search.file}
              now={now}
              diffStyle={diffStyle}
              pendingComments={pendingComments}
              onAddPending={addPendingComment}
              onUpdatePending={updatePendingComment}
              onDeletePending={deletePendingComment}
              onDiffStyleChange={setDiffStyle}
              onSelectFile={(file) => onSearch({ view: "files", file })}
              onJumpStep={jumpToStep}
              onJumpFinding={jumpToFinding}
            />
          </PierreDiffProvider>
        ) : walkthroughLoading ? (
          <Card>
            <div className="py-12 text-center font-mono text-[12px] text-muted-foreground">loading diff files…</div>
          </Card>
        ) : (
          <WalkthroughEmptyState reviewId={r.id} />
        )
      ) : null}

      <FinishReviewDialog
        review={r}
        open={finishOpen}
        pendingComments={pendingComments}
        onClose={() => setFinishOpen(false)}
        onRemovePending={deletePendingComment}
        onDiscardAll={discardPendingComments}
        onJumpToComment={jumpToPendingComment}
        onSubmitted={(batch) => {
          discardPendingComments();
          setLastSubmittedBatch(batch);
        }}
      />

      {!finishOpen && (
        <PendingReviewDock
          pendingCount={pendingComments.length}
          onOpenFinish={() => setFinishOpen(true)}
        />
      )}

      <Card>
        <dl className="grid gap-x-8 gap-y-3 text-[12px] sm:grid-cols-2 lg:grid-cols-4">
          <Fact label="version">
            <span className="font-mono" title={`${r.base || "(whole tree)"}..${r.head}`}>
              {r.repo && <span className="text-foreground">{remoteName(r.repo)} </span>}
              {r.branch && <span className="text-muted-foreground">{r.branch} · </span>}
              {r.base ? (
                <>
                  {shortSha(r.base)}..{shortSha(r.head)}
                </>
              ) : (
                <>{shortSha(r.head)}, the whole tree</>
              )}
            </span>
            {r.snapshotOf && <div className="mt-0.5 text-[11px] text-warning-ink">uncommitted changes on {shortSha(r.snapshotOf)}, as a snapshot commit</div>}
          </Fact>
          <Fact label="implementer">
            {implStamp ? (
              <div className="space-y-1">
                {implModel ? (
                  <div>
                    <ModelPill model={implModel} />
                  </div>
                ) : null}
                <StampLine actor st={implStamp} now={now} hideModel={implModel !== ""} />
              </div>
            ) : (
              <span className="text-faint">—</span>
            )}
          </Fact>
          {separateRequester && r.requested && (
            <Fact label="asked by">
              <StampLine actor st={r.requested} now={now} />
            </Fact>
          )}
          <Fact label={r.state === ReviewState.DONE || r.state === ReviewState.CLOSED ? "finished" : r.state === ReviewState.FAILED ? "failed" : r.state === ReviewState.CANCELLED ? "cancelled" : "ended"}>
            {r.ended ? <StampLine actor st={r.ended} now={now} /> : <span className="text-faint">not yet</span>}
          </Fact>
          {r.closed && (
            <Fact label="closed">
              <StampLine actor st={r.closed} now={now} />
            </Fact>
          )}
        </dl>

        {r.state === ReviewState.DONE && <CloseReviewBar r={r} />}

        <div className="mt-4 border-t border-border pt-3">
          <div className="eyebrow">reviewers ({r.reviewers.length})</div>
          {r.reviewers.length === 0 ? (
            <div className="mt-1.5 text-[12px] text-faint">No reviewers have started yet.</div>
          ) : (
            <div className="mt-2 space-y-2.5">
              {r.reviewers.map((rv) => (
                <ReviewerRow key={rv.id} rv={rv} now={now} />
              ))}
            </div>
          )}
        </div>

        {r.instructions && <Prose label="asked to look at" text={r.instructions} />}
        {r.summary && (r.reviewers.length === 0 || r.state === ReviewState.FAILED || r.state === ReviewState.CANCELLED) && (
          <Prose
            label={
              r.state === ReviewState.FAILED
                ? "why it failed"
                : r.state === ReviewState.CANCELLED
                  ? "why it was cancelled"
                  : "the reviewer's summary"
            }
            text={r.summary}
          />
        )}
        {r.reviewers.length === 0 && r.report && <Report text={r.report} />}
      </Card>

      {activeView === "findings" && (
        r.findings.length === 0 ? (
          <Card>
            <Empty>
              {r.state === ReviewState.DONE || r.state === ReviewState.CLOSED
                ? "The reviewer found nothing."
                : ended(r.state)
                  ? "No findings."
                  : "No findings yet; the page follows the review as it goes."}
            </Empty>
          </Card>
        ) : (
          groups.map((g) => {
            const sev = SEVERITIES.find((x) => x.severity === g.severity);
            return (
              <section key={g.severity} className="space-y-3">
                <h2 className="rise flex items-baseline gap-2">
                  <span className={`display text-[22px] font-medium ${SEVERITY_TONE[g.severity]}`}>{sev?.label}</span>
                  <span className="font-mono text-[11px] text-muted-foreground">
                    {g.findings.length} · {sev?.hint}
                  </span>
                </h2>
                {g.findings.map((f, i) => (
                  <FindingCard key={f.id} r={r} f={f} now={now} delay={40 * Math.min(i, 6)} />
                ))}
              </section>
            );
          })
        )
      )}

      <Card title="On the review as a whole" sub="Comments for the implementer">
        <Thread events={thread(r.events, null)} now={now} />
        <Respond reviewId={r.id} findingId={null} />
      </Card>
      <Timeline r={r} now={now} />
    </div>
  );
}

function WalkthroughEmptyState({ reviewId }: { reviewId: number }) {
  const fromCommits = `hotbed review walkthrough ${reviewId} --from-commits`;
  const fromDiff = `hotbed review walkthrough ${reviewId} --from-diff`;
  const fromPlan = `hotbed review walkthrough ${reviewId} --plan-file plan.json`;

  return (
    <Card
      title="No PR walkthrough attached yet"
      sub="Organize this review's immutable diff into hunk-based narrative steps with automatic noise filtering."
    >
      <div className="space-y-3 text-[12.5px] text-muted-foreground">
        <p>
          Attach a walkthrough from the checkout holding this review&apos;s pinned commits. Imports, generated files, lockfiles, and exact
          moved blocks are separated automatically into the final <strong className="text-foreground">Other changes</strong> step so 100% of
          the diff remains auditable without drowning the story.
        </p>
        <div className="space-y-2">
          {[
            { label: "One step per commit + Other changes", cmd: fromCommits },
            { label: "Auto-filtered diff baseline + hunk IDs", cmd: fromDiff },
            { label: "Custom hunk-level narrative plan", cmd: fromPlan },
          ].map((item) => (
            <div key={item.cmd} className="flex flex-wrap items-center justify-between gap-2 rounded-lg border border-border bg-background/60 px-3 py-2">
              <div className="min-w-0">
                <div className="eyebrow">{item.label}</div>
                <code className="mt-0.5 block font-mono text-[11.5px] text-foreground break-all">{item.cmd}</code>
              </div>
              <CopyButton text={item.cmd} />
            </div>
          ))}
        </div>
      </div>
    </Card>
  );
}

function ReviewerRow({ rv, now }: { rv: Reviewer; now: number }) {
  const st = REVIEWER_STATE[rv.state] ?? REVIEWER_STATE[ReviewerState.IN_PROGRESS];
  return (
    <div className="rounded-lg border border-border/70 bg-background/40 px-3 py-2 text-[12px]">
      <div className="flex flex-wrap items-center gap-x-2.5 gap-y-1">
        <span className="font-mono text-[10.5px] text-faint">#{rv.id}</span>
        <ModelPill model={rv.model || "unknown"} />
        {rv.subagent && (
          <span className="rounded border border-border px-1.5 py-0.5 font-mono text-[10px] text-muted-foreground" title="sub-agent">
            {rv.subagent}
          </span>
        )}
        <span className={`font-mono text-[11px] ${st.className}`}>{st.text}</span>
        <span className="font-mono text-[10.5px] text-muted-foreground">
          {rv.findingsCount} finding{rv.findingsCount === 1 ? "" : "s"}
        </span>
        <span className="font-mono text-[10.5px] text-muted-foreground sm:ml-auto">
          <SessionLink id={rv.session} empty={null} />
          {!rv.session && rv.t3codeThreadId && <T3ThreadTag id={rv.t3codeThreadId} className="ml-1.5 text-faint" />}
          {rv.started && <span className="ml-1.5 text-faint">started {ago(rv.started.at, now)}</span>}
          {rv.ended && <span className="ml-1.5 text-faint">· ended {ago(rv.ended.at, now)}</span>}
        </span>
      </div>
      {rv.summary && <Markdown className="mt-1.5 text-[12.5px] leading-relaxed text-foreground">{rv.summary}</Markdown>}
      {rv.report && <Report text={rv.report} label={`reviewer #${rv.id} report (${rv.model || "unknown"})`} />}
    </div>
  );
}

function ModelPill({ model }: { model: string }) {
  return <span className="rounded-md border border-border-strong bg-muted/60 px-1.5 py-0.5 font-mono text-[11px] text-foreground">{model}</span>;
}

const SEVERITY_TONE: Record<FindingSeverity, string> = {
  [FindingSeverity.UNSPECIFIED]: "text-muted-foreground",
  [FindingSeverity.IMPORTANT]: "text-critical",
  [FindingSeverity.PRE_EXISTING]: "text-warning-ink",
  [FindingSeverity.NIT]: "text-muted-foreground",
};

function Fact({ label, children }: { label: string; children: React.ReactNode }) {
  return (
    <div>
      <dt className="eyebrow">{label}</dt>
      <dd className="mt-1 text-muted-foreground">{children}</dd>
    </div>
  );
}

function Prose({ label, text }: { label: string; text: string }) {
  return (
    <div className="mt-4 border-t border-border pt-3">
      <div className="eyebrow">{label}</div>
      <Markdown className="mt-1.5 text-[13px] leading-relaxed text-foreground">{text}</Markdown>
    </div>
  );
}

/** The reviewer's whole report, which its findings came from: folded, as the findings below are what to act on. */
function Report({ text, label = "the reviewer's report" }: { text: string; label?: string }) {
  return (
    <Collapsible className="mt-2.5 border-t border-border/60 pt-2">
      <CollapsibleTrigger className="eyebrow group inline-flex cursor-pointer items-center gap-1 hover:text-foreground">
        <ChevronRightIcon className="size-3 transition-transform group-data-panel-open:rotate-90" />
        <span>{label}</span>
      </CollapsibleTrigger>
      <CollapsibleContent>
        <Markdown className="mt-1.5 text-[13px] leading-relaxed text-foreground">{text}</Markdown>
      </CollapsibleContent>
    </Collapsible>
  );
}

const DECISION: Record<FindingDecision, { text: string; className: string }> = {
  [FindingDecision.UNSPECIFIED]: { text: "undecided", className: "text-muted-foreground border-border" },
  [FindingDecision.OPEN]: { text: "undecided", className: "text-muted-foreground border-border" },
  [FindingDecision.ACCEPTED]: { text: "✓ accepted", className: "text-good-ink border-good/40" },
  [FindingDecision.DISMISSED]: { text: "⊘ dismissed", className: "text-faint border-border" },
  [FindingDecision.WONT_FIX]: { text: "⊘ won't fix", className: "text-warning-ink border-warning/40" },
  [FindingDecision.DEFERRED]: { text: "↗ deferred", className: "text-frost border-frost/40 bg-frost/10" },
  [FindingDecision.FIXED]: { text: "✓ fixed", className: "text-good-ink border-good/40 bg-good/10" },
  [FindingDecision.INVALID]: { text: "✗ invalid", className: "text-faint border-border" },
};

function CloseReviewBar({ r }: { r: Review }) {
  const qc = useQueryClient();
  const unresolved = r.findings.filter(
    (f) => f.decision === FindingDecision.OPEN || f.decision === FindingDecision.UNSPECIFIED || f.decision === FindingDecision.ACCEPTED,
  );
  const deferredCount = r.findings.filter((f) => f.decision === FindingDecision.DEFERRED).length;
  const close = useMutation({
    mutationFn: () => clients.reviews.closeReview({ id: r.id, actorKind: ActorKind.USER }),
    onSettled: () =>
      Promise.all([
        qc.invalidateQueries({ queryKey: ["review", r.id] }),
        qc.invalidateQueries({ queryKey: ["reviews"] }),
        qc.invalidateQueries({ queryKey: ["board"] }),
        qc.invalidateQueries({ queryKey: ["snapshot"] }),
      ]),
  });
  return (
    <div className="mt-4 flex flex-wrap items-center gap-3 border-t border-border pt-3">
      <Button
        type="button"
        size="sm"
        variant={unresolved.length === 0 ? "default" : "outline"}
        disabled={unresolved.length > 0 || close.isPending}
        onClick={() => close.mutate()}
        className="text-[12px]"
      >
        {close.isPending
          ? "Closing…"
          : deferredCount > 0
            ? `Close review & file ${deferredCount} board issue${deferredCount === 1 ? "" : "s"}`
            : "Close review"}
      </Button>
      {unresolved.length > 0 && (
        <span className="font-mono text-[11px] text-muted-foreground">
          {unresolved.length} finding{unresolved.length === 1 ? "" : "s"} still undecided or accepted; the review closes by itself once none is
        </span>
      )}
      {close.error && <span className="font-mono text-[11px] text-critical">{String(close.error)}</span>}
    </div>
  );
}

function FindingCard({ r, f, now, delay }: { r: Review; f: Finding; now: number; delay: number }) {
  const decision = DECISION[f.decision] ?? DECISION[FindingDecision.OPEN];
  const reviewer = findingReviewer(r, f);
  const foundModel = f.found?.model || reviewer?.model || "";
  const foundSubagent = f.found?.subagent || reviewer?.subagent || "";

  return (
    <Card delay={delay} className={f.decision === FindingDecision.DISMISSED || f.decision === FindingDecision.INVALID || f.decision === FindingDecision.WONT_FIX ? "opacity-80" : ""}>
      <div className="space-y-3" id={`finding-${f.id}`}>
        <header className="flex flex-wrap items-baseline gap-x-2.5 gap-y-1">
          <span className="font-mono text-[10.5px] text-faint">#{f.id}</span>
          <h3 className="text-[15px] font-semibold text-foreground">{f.title}</h3>
          {f.category && <span className="font-mono text-[10px] tracking-wider text-faint uppercase">{f.category}</span>}
          {f.verdict !== FindingVerdict.UNSPECIFIED && (
            <span className={`font-mono text-[10.5px] ${f.verdict === FindingVerdict.CONFIRMED ? "text-critical" : "text-warning-ink"}`}>
              {f.verdict === FindingVerdict.CONFIRMED ? "confirmed" : "plausible"}
            </span>
          )}
          {foundModel && (
            <span
              className="rounded border border-border bg-muted/40 px-1.5 py-0.5 font-mono text-[10px] text-muted-foreground"
              title={`reported by ${actorSummary(f.found)}`}
            >
              by {foundModel}
              {foundSubagent ? ` (${foundSubagent})` : ""}
            </span>
          )}
          <Badge
            variant="outline"
            className={`h-auto shrink-0 rounded-md px-1.5 py-0.5 font-mono text-[10.5px] font-normal sm:ml-auto ${decision.className}`}
            title={f.decided ? `${actorSummary(f.decided)}${f.decided.reason ? `: ${f.decided.reason}` : ""}` : "The implementer has not decided"}
          >
            {decision.text}
            {f.decided && (
              <span className="ml-1 text-faint">
                ({isUserActor(f.decided) ? "user" : f.decided.model || (f.decided.session ? <SessionLink id={f.decided.session} /> : "agent")})
              </span>
            )}
          </Badge>
        </header>
        {f.decided?.reason && (
          <div className="space-y-1 rounded-lg border border-border/70 bg-muted/30 px-3 py-2 text-[12.5px]">
            <div className="eyebrow">decision note</div>
            <Markdown className="leading-relaxed text-foreground/90">{f.decided.reason}</Markdown>
          </div>
        )}
        <Markdown className="text-[13px] leading-relaxed text-foreground">{f.summary}</Markdown>
        {f.failureScenario && (
          <div className="space-y-1 rounded-lg border-l-2 border-critical/50 bg-muted/40 px-3 py-2 text-[12.5px]">
            <div className="eyebrow">when it fails</div>
            <Markdown className="leading-relaxed text-foreground">{f.failureScenario}</Markdown>
          </div>
        )}
        {f.locations.map((l, i) => (
          <Excerpt key={i} l={l} />
        ))}
        {f.fix && <FixNote r={r} f={f} now={now} />}
        {f.evidence && <Evidence f={f} now={now} />}
        {(f.decision === FindingDecision.DEFERRED || f.boardTaskId > 0n) && <DeferredNote f={f} />}
        {f.quick !== QuickResponse.UNSPECIFIED && (
          <div className="flex flex-wrap items-center gap-2 rounded-lg border border-border/70 bg-muted/30 px-2.5 py-1.5 text-[11.5px]">
            <span className="rounded-md bg-ember-wash px-1.5 py-0.5 font-mono text-[10.5px] text-primary">{quickLabel(f.quick)}</span>
            <span className="text-muted-foreground">
              selected by {f.quickBy ? <StampLine actor st={f.quickBy} now={now} /> : <span className="font-mono text-faint">unknown</span>}
            </span>
          </div>
        )}
        <Thread events={thread(r.events, f.id)} now={now} />
        {handled(f) ? null : <Respond reviewId={r.id} findingId={f.id} latest={f.quick} />}
      </div>
    </Card>
  );
}

/** How a finding was fixed: the commit, where, and the fixing agent's notes. It is handled: nothing more to say to it. */
function FixNote({ r, f, now }: { r: Review; f: Finding; now: number }) {
  if (!f.fix) return null;
  const url = commitUrl(r.repo, f.fix.commit);
  return (
    <div className="space-y-1.5 rounded-lg border border-good/40 bg-good/5 px-3 py-2 text-[12.5px]">
      <div className="flex flex-wrap items-baseline gap-x-2">
        <span className="eyebrow">fixed in</span>
        {url ? (
          <a href={url} target="_blank" rel="noreferrer" className="font-mono text-frost hover:underline" title={f.fix.commit}>
            {shortSha(f.fix.commit)}
          </a>
        ) : (
          <span className="font-mono text-foreground" title={f.fix.commit}>
            {shortSha(f.fix.commit)}
          </span>
        )}
        {f.decided && (
          <span className="text-muted-foreground">
            by <StampLine actor st={f.decided} now={now} />
          </span>
        )}
      </div>
      {f.fix.locations.length > 0 && (
        <div className="flex flex-wrap gap-1.5 font-mono text-[11px] text-muted-foreground">
          {f.fix.locations.map((l, i) => (
            <span key={i} className="rounded bg-muted/60 px-1.5 py-0.5">
              {where(l)}
            </span>
          ))}
        </div>
      )}
      {f.fix.notes && <Markdown className="text-[12.5px] leading-relaxed text-foreground">{f.fix.notes}</Markdown>}
    </div>
  );
}

/** Why a finding is not a real defect. The user can still respond below to dispute it. */
function Evidence({ f, now }: { f: Finding; now: number }) {
  return (
    <div className="space-y-1.5 rounded-lg border border-border bg-muted/30 px-3 py-2 text-[12.5px]">
      <div className="flex flex-wrap items-baseline gap-x-2">
        <span className="eyebrow">invalid — evidence</span>
        {f.decided && (
          <span className="text-muted-foreground">
            by <StampLine actor st={f.decided} now={now} />
          </span>
        )}
      </div>
      <Markdown className="text-[12.5px] leading-relaxed text-foreground">{f.evidence}</Markdown>
    </div>
  );
}

/** A finding deferred out of this diff: queued until close, then linked to its normal board issue. */
function DeferredNote({ f }: { f: Finding }) {
  if (f.boardTaskId > 0n) {
    return (
      <div className="flex flex-wrap items-baseline gap-x-2 rounded-lg border border-frost/40 bg-frost/5 px-3 py-2 text-[12.5px]">
        <span className="eyebrow">board issue</span>
        <Link to="/board/$id" params={{ id: String(f.boardTaskId) }} className="font-mono font-medium text-frost hover:underline">
          #{String(f.boardTaskId)}
        </Link>
        <span className="text-muted-foreground">submitted when this review closed</span>
      </div>
    );
  }
  return (
    <div className="rounded-lg border border-border/70 bg-muted/30 px-3 py-2 text-[12px] text-muted-foreground">
      Deferred — will be submitted as a normal board issue when this review is closed.
    </div>
  );
}

function Excerpt({ l }: { l: Location }) {
  const lines = numbered(l);
  return (
    <figure className="overflow-hidden rounded-lg border border-border">
      <figcaption className="border-b border-border bg-muted/50 px-3 py-1 font-mono text-[11px] text-muted-foreground">{where(l)}</figcaption>
      {lines.length > 0 && (
        <pre className="overflow-x-auto bg-background/50 py-1.5 font-mono text-[11.5px] leading-relaxed">
          {lines.map((line, i) => (
            <div key={i} className="flex">
              {line.n !== null && <span className="w-9 shrink-0 pr-2.5 text-right text-faint select-none sm:w-12 sm:pr-3">{line.n}</span>}
              <span className={`pr-3 whitespace-pre ${line.n === null ? "pl-3" : ""}`}>{line.text}</span>
            </div>
          ))}
        </pre>
      )}
    </figure>
  );
}

function Thread({ events, now }: { events: ReviewEvent[]; now: number }) {
  if (events.length === 0) return null;
  return (
    <ol className="space-y-2 border-l-2 border-border pl-3">
      {events.map((e) => (
        <li key={String(e.seq)} className="space-y-1 text-[12.5px]">
          <div className="flex flex-wrap items-center gap-1.5 text-[11px] text-muted-foreground">
            {e.by && <StampLine actor st={e.by} now={now} />}
            {(e.walkthroughStep > 0 || e.hunkId) && (
              <span className="rounded border border-border bg-muted/50 px-1.5 py-0.5 font-mono text-[10px] text-muted-foreground">
                {e.walkthroughStep > 0 ? `Step ${e.walkthroughStep}` : "Walkthrough"}
                {e.hunkId ? ` · ${e.hunkId}` : ""}
              </span>
            )}
          </div>
          {e.quick !== QuickResponse.UNSPECIFIED && (
            <div>
              <span className="rounded-md bg-ember-wash px-1.5 py-0.5 font-mono text-[10.5px] text-primary">{quickLabel(e.quick)}</span>
            </div>
          )}
          {e.text && <Markdown className="leading-relaxed text-foreground">{e.text}</Markdown>}
        </li>
      ))}
    </ol>
  );
}

/**
 * The user's response: a quick response, sent at once with whatever comment
 * is written, or a comment alone. On the review as a whole, only comments.
 */
function Respond({ reviewId, findingId, latest = QuickResponse.UNSPECIFIED }: { reviewId: number; findingId: number | null; latest?: QuickResponse }) {
  const qc = useQueryClient();
  const [text, setText] = useState("");
  const sendDraft = useReviewSubmission();
  const send = useMutation({
    mutationFn: (quick: QuickResponse) => sendDraft({ reviewId, findingId: findingId ?? 0, quick, text, actorKind: ActorKind.USER }, (request) => clients.reviews.respond(request)),
    onSuccess: () => setText(""),
    onSettled: () => Promise.all([qc.invalidateQueries({ queryKey: ["review", reviewId] }), qc.invalidateQueries({ queryKey: ["reviews"] })]),
  });
  return (
    <div className="space-y-2">
      <Textarea
        rows={2}
        value={text}
        onChange={(e) => setText(e.target.value)}
        placeholder={findingId === null ? "Comment on the review" : "Comment for the agent (optional with a quick response)"}
        aria-label={findingId === null ? "Comment on the review" : `Comment on finding ${findingId}`}
        className="min-h-14 bg-background/60 text-[12.5px] placeholder:text-faint"
      />
      <div className="flex flex-wrap items-center gap-2">
        {findingId !== null &&
          QUICKS.map((q) => {
            const duplicate = latest === q.quick && text.trim() === "";
            const sendingThis = send.isPending && send.variables === q.quick;
            return (
              <Button
                key={q.quick}
                type="button"
                variant="outline"
                size="sm"
                disabled={send.isPending || duplicate}
                onClick={() => {
                  if (!duplicate) send.mutate(q.quick);
                }}
                title={duplicate ? "Already selected; add a comment to send again" : q.hint}
                className={`text-[12px] ${latest === q.quick ? "border-primary/60 bg-ember-wash text-primary hover:bg-ember-wash" : "border-border text-foreground"}`}
              >
                {sendingThis ? "Sending…" : q.label}
              </Button>
            );
          })}
        <Button
          type="button"
          size="sm"
          disabled={text.trim() === "" || send.isPending}
          onClick={() => send.mutate(QuickResponse.UNSPECIFIED)}
          className="text-[12.5px]"
        >
          {send.isPending && send.variables === QuickResponse.UNSPECIFIED ? "Sending…" : "Comment"}
        </Button>
        {send.error && <span className="font-mono text-[11px] text-critical">{String(send.error)}</span>}
      </div>
    </div>
  );
}

/** Every event, oldest first. */
function Timeline({ r, now }: { r: Review; now: number }) {
  return (
    <Collapsible>
      <CollapsibleTrigger className="group inline-flex cursor-pointer items-center gap-1 font-mono text-[11px] text-faint hover:text-foreground">
        <ChevronRightIcon className="size-3 transition-transform group-data-panel-open:rotate-90" />
        <span>history: {r.events.length} events</span>
      </CollapsibleTrigger>
      <CollapsibleContent>
        <ol className="mt-2 space-y-1 border-l border-border pl-3">
          {r.events.map((e) => (
            <li key={String(e.seq)} className="text-[11.5px] text-muted-foreground">
              <span className="font-mono text-[11px] text-foreground">{e.what}</span>
              {e.reviewerId !== 0 && <span className="font-mono text-faint"> rev#{e.reviewerId}</span>}
              {e.findingId !== 0 && <span className="font-mono text-faint"> #{e.findingId}</span>}
              {(e.walkthroughStep > 0 || e.hunkId || e.path) && (
                <span className="font-mono text-faint">
                  {" "}
                  {e.path
                    ? `${e.path}${e.startLine > 0 ? `:${e.startLine}${e.endLine > e.startLine ? `-${e.endLine}` : ""}` : ""}`
                    : e.walkthroughStep > 0
                      ? `step#${e.walkthroughStep}`
                      : "walkthrough"}
                  {e.hunkId ? ` (${e.hunkId})` : ""}
                </span>
              )}{" "}
              {e.by && (
                <>
                  by <StampLine actor st={e.by} now={now} />
                </>
              )}
              {e.quick !== QuickResponse.UNSPECIFIED && <span>: {quickLabel(e.quick)}</span>}
              {e.text && <span className="text-foreground">: {e.text}</span>}
            </li>
          ))}
        </ol>
      </CollapsibleContent>
    </Collapsible>
  );
}
