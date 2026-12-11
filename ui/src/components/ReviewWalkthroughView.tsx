import {
  AlertTriangle,
  Check,
  CheckCircle2,
  ChevronDown,
  ChevronRight,
  ChevronsDownUp,
  ChevronsUpDown,
  Circle,
  Columns2,
  Filter,
  GitCommitHorizontal,
  ListTree,
  MessageSquarePlus,
  Rows3,
  Sparkles,
} from "lucide-react";
import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Collapsible, CollapsibleContent, CollapsibleTrigger } from "@/components/ui/collapsible";
import {
  DiffFilterKind,
  WalkthroughStepKind,
  type DiffHunk,
  type Review,
  type ReviewWalkthrough,
} from "../api";
import { ago, shortSha } from "../lib/format";
import {
  pendingHunkComments,
  type NewPendingReviewComment,
  type PendingReviewComment,
} from "../lib/pendingReview";
import { commitUrl } from "../lib/reviews";
import {
  buildFileStepsIndex,
  buildHunkStepsIndex,
  findingsForHunk,
  formatCount,
  groupOtherHunksByCategory,
  noiseReductionPercent,
  splitPath,
  stepHunkDelta,
  stepKindLabel,
  stepSummaryStats,
  walkthroughComments,
  type OtherCategoryGroup,
} from "../lib/walkthrough";
import { DiffHunkView, InlineCommentComposer, PendingCommentCard, type DiffLayoutStyle } from "./DiffHunkView";
import { Markdown } from "./Markdown";
import { Card } from "./Panel";
import { StampLine } from "./StampLine";

const STEP_KIND_BADGE: Record<WalkthroughStepKind, string> = {
  [WalkthroughStepKind.UNSPECIFIED]: "border-border text-muted-foreground",
  [WalkthroughStepKind.CORE]: "border-primary/40 bg-ember-wash text-primary",
  [WalkthroughStepKind.SUPPORTING]: "border-frost/40 bg-frost-wash text-frost",
  [WalkthroughStepKind.TESTS]: "border-good/40 bg-good/10 text-good-ink",
  [WalkthroughStepKind.OTHER]: "border-border bg-muted/60 text-muted-foreground",
};

const CATEGORY_DOT: Record<DiffFilterKind, string> = {
  [DiffFilterKind.UNSPECIFIED]: "bg-muted-foreground/45",
  [DiffFilterKind.ESSENTIAL]: "bg-primary",
  [DiffFilterKind.GENERATED]: "bg-faint/55",
  [DiffFilterKind.BOILERPLATE]: "bg-warning/75",
  [DiffFilterKind.MOVED]: "bg-frost/75",
  [DiffFilterKind.IMPORTS]: "bg-muted-foreground/50",
};

const CATEGORY_BAR: Record<DiffFilterKind, string> = {
  [DiffFilterKind.UNSPECIFIED]: "bg-muted-foreground/35",
  [DiffFilterKind.ESSENTIAL]: "bg-primary",
  [DiffFilterKind.GENERATED]: "bg-faint/45",
  [DiffFilterKind.BOILERPLATE]: "bg-warning/65",
  [DiffFilterKind.MOVED]: "bg-frost/65",
  [DiffFilterKind.IMPORTS]: "bg-muted-foreground/45",
};

const CATEGORY_BADGE: Record<DiffFilterKind, string> = {
  [DiffFilterKind.UNSPECIFIED]: "border-border bg-muted/40 text-muted-foreground",
  [DiffFilterKind.ESSENTIAL]: "border-primary/40 bg-ember-wash text-primary",
  [DiffFilterKind.GENERATED]: "border-border bg-muted/55 text-muted-foreground",
  [DiffFilterKind.BOILERPLATE]: "border-warning/40 bg-warning/10 text-warning-ink",
  [DiffFilterKind.MOVED]: "border-frost/40 bg-frost-wash text-frost",
  [DiffFilterKind.IMPORTS]: "border-border bg-muted/40 text-muted-foreground",
};

function storageKey(reviewId: number, updatedAt: bigint) {
  return `hotbed:walkthrough:reviewed:${reviewId}:${String(updatedAt)}`;
}

function loadReviewedSteps(reviewId: number, updatedAt: bigint): Set<number> {
  try {
    const raw = localStorage.getItem(storageKey(reviewId, updatedAt));
    if (!raw) return new Set();
    const parsed = JSON.parse(raw);
    if (Array.isArray(parsed)) return new Set(parsed.filter((x): x is number => typeof x === "number"));
  } catch {
    // ignore storage errors
  }
  return new Set();
}

function saveReviewedSteps(reviewId: number, updatedAt: bigint, steps: ReadonlySet<number>) {
  try {
    localStorage.setItem(storageKey(reviewId, updatedAt), JSON.stringify([...steps]));
  } catch {
    // ignore storage errors
  }
}

export interface ReviewWalkthroughViewProps {
  review: Review;
  walkthrough: ReviewWalkthrough;
  activeStep: number;
  now: number;
  diffStyle: DiffLayoutStyle;
  pendingComments?: readonly PendingReviewComment[];
  onAddPending?: (input: NewPendingReviewComment) => void;
  onUpdatePending?: (id: string, text: string) => void;
  onDeletePending?: (id: string) => void;
  onDiffStyleChange: (next: DiffLayoutStyle) => void;
  onSelectStep: (stepIndex: number) => void;
  onJumpFinding: (findingId: number) => void;
  onOpenFiles: () => void;
}

export function ReviewWalkthroughView({
  review,
  walkthrough,
  activeStep,
  now,
  diffStyle,
  pendingComments = [],
  onAddPending,
  onUpdatePending,
  onDeletePending,
  onDiffStyleChange,
  onSelectStep,
  onJumpFinding,
  onOpenFiles,
}: ReviewWalkthroughViewProps) {
  // All set-aside categories start collapsed by default so reviewers see the
  // line-count breakdown at a glance before opting to inspect a category.
  const [expandedCategories, setExpandedCategories] = useState<ReadonlySet<DiffFilterKind>>(() => new Set());
  const [openStepComments, setOpenStepComments] = useState<ReadonlySet<number>>(() => new Set());
  const [reviewed, setReviewed] = useState<Set<number>>(() => loadReviewedSteps(review.id, review.walkthroughUpdatedAt));
  const [visibleStep, setVisibleStep] = useState<number>(() => activeStep || walkthrough.steps[0]?.index || 1);
  const lastScrolledActiveStep = useRef<number | null>(null);

  useEffect(() => {
    setReviewed(loadReviewedSteps(review.id, review.walkthroughUpdatedAt));
    setExpandedCategories(new Set());
    setOpenStepComments(new Set());
    lastScrolledActiveStep.current = null;
  }, [review.id, review.walkthroughUpdatedAt]);

  const hunkById = useMemo(() => new Map(walkthrough.hunks.map((h) => [h.id, h])), [walkthrough.hunks]);
  const langByPath = useMemo(() => new Map(walkthrough.files.map((f) => [f.path, f.language || "text"])), [walkthrough.files]);
  const fileSteps = useMemo(() => buildFileStepsIndex(walkthrough), [walkthrough]);
  const hunkSteps = useMemo(() => buildHunkStepsIndex(walkthrough), [walkthrough]);

  const narrativeSteps = useMemo(
    () => walkthrough.steps.filter((s) => s.kind !== WalkthroughStepKind.OTHER),
    [walkthrough.steps],
  );
  const otherStep = useMemo(
    () => walkthrough.steps.find((s) => s.kind === WalkthroughStepKind.OTHER),
    [walkthrough.steps],
  );
  const otherGroups = useMemo(
    () => groupOtherHunksByCategory(otherStep, hunkById, walkthrough.stats?.totalChangedLines),
    [otherStep, hunkById, walkthrough.stats?.totalChangedLines],
  );

  const scrollToElement = useCallback((id: string) => {
    if (typeof document === "undefined") return;
    requestAnimationFrame(() => {
      document.getElementById(id)?.scrollIntoView({ behavior: "smooth", block: "start" });
    });
  }, []);

  const scrollToStep = useCallback(
    (stepIndex: number) => {
      setVisibleStep(stepIndex);
      lastScrolledActiveStep.current = stepIndex;
      onSelectStep(stepIndex);
      scrollToElement(`step-${stepIndex}`);
    },
    [onSelectStep, scrollToElement],
  );

  // Scroll to a deep-linked or File-Tree-jumped ?step=N section (step > 1).
  useEffect(() => {
    if (!activeStep || activeStep <= 1) return;
    if (lastScrolledActiveStep.current === activeStep) return;
    lastScrolledActiveStep.current = activeStep;
    setVisibleStep(activeStep);
    scrollToElement(`step-${activeStep}`);
  }, [activeStep, scrollToElement]);

  // Scroll-spy: highlight whichever section the user is currently reading in the sticky outline.
  useEffect(() => {
    if (typeof document === "undefined" || typeof IntersectionObserver === "undefined") return;
    const elements = walkthrough.steps
      .map((s) => ({ index: s.index, el: document.getElementById(`step-${s.index}`) }))
      .filter((x): x is { index: number; el: HTMLElement } => x.el !== null);
    if (elements.length === 0) return;

    const intersecting = new Map<number, number>();
    const obs = new IntersectionObserver(
      (entries) => {
        for (const entry of entries) {
          const idx = Number(entry.target.getAttribute("data-step-index"));
          if (!Number.isFinite(idx)) continue;
          if (entry.isIntersecting) {
            intersecting.set(idx, entry.boundingClientRect.top);
          } else {
            intersecting.delete(idx);
          }
        }
        if (intersecting.size > 0) {
          const topMost = [...intersecting.entries()].sort((a, b) => a[1] - b[1])[0]![0];
          setVisibleStep(topMost);
        }
      },
      { rootMargin: "-8% 0px -65% 0px", threshold: 0 },
    );
    for (const { el } of elements) obs.observe(el);
    return () => obs.disconnect();
  }, [walkthrough.steps]);

  const toggleCategory = useCallback((kind: DiffFilterKind) => {
    setExpandedCategories((prev) => {
      const next = new Set(prev);
      if (next.has(kind)) next.delete(kind);
      else next.add(kind);
      return next;
    });
  }, []);

  const toggleStepComment = useCallback((stepIndex: number) => {
    setOpenStepComments((prev) => {
      const next = new Set(prev);
      if (next.has(stepIndex)) next.delete(stepIndex);
      else next.add(stepIndex);
      return next;
    });
  }, []);

  const jumpToOtherCategory = useCallback(
    (kind?: DiffFilterKind) => {
      if (!otherStep) return;
      setVisibleStep(otherStep.index);
      lastScrolledActiveStep.current = otherStep.index;
      onSelectStep(otherStep.index);
      if (kind !== undefined) {
        setExpandedCategories((prev) => {
          const next = new Set(prev);
          next.add(kind);
          return next;
        });
        scrollToElement(`other-cat-${kind}`);
      } else {
        scrollToElement(`step-${otherStep.index}`);
      }
    },
    [otherStep, onSelectStep, scrollToElement],
  );

  // Findings count per step so the sidebar badges where bugs live.
  const findingsCountByStep = useMemo(() => {
    const counts = new Map<number, number>();
    for (const step of walkthrough.steps) {
      const ids = new Set<number>();
      for (const sh of step.hunks) {
        const h = hunkById.get(sh.hunkId);
        if (!h) continue;
        const slice = sh.lineStart > 0 || sh.lineEnd > 0 ? { lineStart: sh.lineStart, lineEnd: sh.lineEnd } : undefined;
        for (const f of findingsForHunk(review.findings, h, slice)) {
          ids.add(f.id);
        }
      }
      counts.set(step.index, ids.size);
    }
    return counts;
  }, [walkthrough.steps, hunkById, review.findings]);

  const toggleReviewed = useCallback(
    (stepIndex: number) => {
      setReviewed((prev) => {
        const next = new Set(prev);
        if (next.has(stepIndex)) next.delete(stepIndex);
        else next.add(stepIndex);
        saveReviewedSteps(review.id, review.walkthroughUpdatedAt, next);
        return next;
      });
    },
    [review.id, review.walkthroughUpdatedAt],
  );

  const stats = walkthrough.stats;
  const noisePct = noiseReductionPercent(stats);
  const reviewedNarrativeCount = narrativeSteps.filter((s) => reviewed.has(s.index)).length;

  return (
    <div className="space-y-5">
      {/* Executive Overview & Signal-to-Noise Meter */}
      <Card>
        <div className="space-y-4">
          <div className="flex flex-wrap items-start justify-between gap-3">
            <div className="min-w-0 flex-1 space-y-1.5">
              <div className="flex flex-wrap items-center gap-2">
                <span className="eyebrow inline-flex items-center gap-1.5 text-primary">
                  <Sparkles className="size-3" />
                  PR Walkthrough
                </span>
                {noisePct > 0 && (
                  <Badge variant="outline" className="h-auto rounded-md border-primary/40 bg-ember-wash px-1.5 py-0.5 font-mono text-[10.5px] font-normal text-primary">
                    {noisePct}% noise set aside
                  </Badge>
                )}
                {walkthrough.authored && (
                  <span className="font-mono text-[10.5px] text-faint">
                    authored by <StampLine actor st={walkthrough.authored} now={now} /> ({ago(walkthrough.authored.at, now)})
                  </span>
                )}
              </div>
              {walkthrough.overview && (
                <Markdown className="text-[13.5px] leading-relaxed text-foreground">{walkthrough.overview}</Markdown>
              )}
            </div>

            <div className="flex flex-wrap items-center gap-2">
              <div className="inline-flex rounded-md border border-border bg-background/70 p-0.5 font-mono text-[10.5px]">
                <button
                  type="button"
                  onClick={() => onDiffStyleChange("unified")}
                  className={`inline-flex items-center gap-1 rounded px-2 py-0.5 transition-colors ${
                    diffStyle === "unified" ? "bg-muted text-foreground font-medium" : "text-muted-foreground hover:text-foreground"
                  }`}
                  title="Unified inline diff"
                >
                  <Rows3 className="size-3" />
                  Unified
                </button>
                <button
                  type="button"
                  onClick={() => onDiffStyleChange("split")}
                  className={`inline-flex items-center gap-1 rounded px-2 py-0.5 transition-colors ${
                    diffStyle === "split" ? "bg-muted text-foreground font-medium" : "text-muted-foreground hover:text-foreground"
                  }`}
                  title="Side-by-side split diff"
                >
                  <Columns2 className="size-3" />
                  Split
                </button>
              </div>
              <Button
                type="button"
                size="sm"
                variant="outline"
                onClick={onOpenFiles}
                className="h-7 gap-1.5 font-mono text-[11px]"
              >
                <ListTree className="size-3.5" />
                File tree
              </Button>
            </div>
          </div>

          {/* Signal-to-Noise Breakdown Bar */}
          {stats && stats.totalChangedLines > 0 && (
            <div className="space-y-1.5 rounded-lg border border-border/70 bg-background/50 px-3 py-2.5">
              <div className="flex flex-wrap items-center justify-between gap-2 font-mono text-[11px]">
                <span className="text-foreground">
                  <strong className="font-semibold text-primary num">{formatCount(stats.essentialChangedLines)}</strong> essential lines across{" "}
                  <strong className="font-semibold num">{narrativeSteps.length}</strong> step{narrativeSteps.length === 1 ? "" : "s"} ({stats.essentialHunks} hunks, {stats.essentialFiles} files)
                </span>
                <span className="text-muted-foreground num">
                  {stats.totalChangedLines - stats.essentialChangedLines > 0
                    ? `${formatCount(stats.totalChangedLines - stats.essentialChangedLines)} lines set aside`
                    : "all lines essential"}
                  {stats.foldedChangedLines > 0 ? ` · ${formatCount(stats.foldedChangedLines)} folded` : ""}
                </span>
              </div>
              <div className="flex h-1.5 w-full overflow-hidden rounded-full bg-muted">
                <div
                  className="bg-primary transition-all"
                  style={{ width: `${Math.max(2, Math.round((stats.essentialChangedLines / stats.totalChangedLines) * 100))}%` }}
                  title={`Essential: ${formatCount(stats.essentialChangedLines)} lines`}
                />
                {stats.boilerplateLines > 0 && (
                  <div
                    className={CATEGORY_BAR[DiffFilterKind.BOILERPLATE]}
                    style={{ width: `${Math.round((stats.boilerplateLines / stats.totalChangedLines) * 100)}%` }}
                    title={`Non-essential & boilerplate: ${formatCount(stats.boilerplateLines)} lines`}
                  />
                )}
                {stats.movedLines > 0 && (
                  <div
                    className={CATEGORY_BAR[DiffFilterKind.MOVED]}
                    style={{ width: `${Math.round((stats.movedLines / stats.totalChangedLines) * 100)}%` }}
                    title={`Moved code: ${formatCount(stats.movedLines)} lines`}
                  />
                )}
                {stats.importsLines > 0 && (
                  <div
                    className={CATEGORY_BAR[DiffFilterKind.IMPORTS]}
                    style={{ width: `${Math.round((stats.importsLines / stats.totalChangedLines) * 100)}%` }}
                    title={`Imports & includes: ${formatCount(stats.importsLines)} lines`}
                  />
                )}
                {stats.generatedLines > 0 && (
                  <div
                    className={CATEGORY_BAR[DiffFilterKind.GENERATED]}
                    style={{ width: `${Math.round((stats.generatedLines / stats.totalChangedLines) * 100)}%` }}
                    title={`Generated & lockfiles: ${formatCount(stats.generatedLines)} lines`}
                  />
                )}
              </div>
              <div className="flex flex-wrap items-center gap-x-4 gap-y-1 font-mono text-[10px] text-muted-foreground">
                <span className="inline-flex items-center gap-1">
                  <span className="size-2 rounded-full bg-primary" /> essential ({formatCount(stats.essentialChangedLines)})
                </span>
                {otherGroups.map((group) => (
                  <button
                    key={group.kind}
                    type="button"
                    onClick={() => jumpToOtherCategory(group.kind)}
                    className="inline-flex items-center gap-1 rounded px-1 -mx-1 hover:bg-muted/70 hover:text-foreground transition-colors"
                    title={`Inspect ${group.label} (${formatCount(group.changedLines)} lines across ${group.files.length} files)`}
                  >
                    <span className={`size-2 rounded-full ${CATEGORY_DOT[group.kind]}`} />
                    <span>
                      {group.shortLabel.toLowerCase()} ({formatCount(group.changedLines)})
                    </span>
                  </button>
                ))}
                {narrativeSteps.length > 0 && (
                  <span className="ml-auto text-good-ink">
                    {reviewedNarrativeCount}/{narrativeSteps.length} core steps reviewed
                  </span>
                )}
              </div>
            </div>
          )}
        </div>
      </Card>

      {/* Main Two-Column Walkthrough Stage */}
      <div className="grid gap-6 lg:grid-cols-[270px_minmax(0,1fr)] lg:items-start">
        {/* Left Sticky Table of Contents (Scroll-Spy Outline) */}
        <aside className="space-y-3 lg:sticky lg:top-4 lg:max-h-[calc(100vh-2rem)] lg:overflow-y-auto">
          <div className="rounded-xl border border-border bg-card p-3">
            <div className="mb-2 flex items-center justify-between">
              <span className="eyebrow">Outline ({narrativeSteps.length})</span>
            </div>

            <ol className="space-y-1">
              {narrativeSteps.map((step) => {
                const isActive = visibleStep === step.index;
                const isDone = reviewed.has(step.index);
                const sStats = stepSummaryStats(step, hunkById);
                const fCount = findingsCountByStep.get(step.index) ?? 0;

                return (
                  <li key={step.index}>
                    <button
                      type="button"
                      onClick={() => scrollToStep(step.index)}
                      className={`group flex w-full items-start gap-2 rounded-lg px-2.5 py-2 text-left transition-colors ${
                        isActive
                          ? "bg-ember-wash text-foreground ring-1 ring-primary/40"
                          : "hover:bg-muted/60 text-muted-foreground hover:text-foreground"
                      }`}
                    >
                      <span className="mt-0.5 shrink-0">
                        {isDone ? (
                          <CheckCircle2 className="size-3.5 text-good-ink" />
                        ) : (
                          <span
                            className={`inline-flex size-4 items-center justify-center rounded-full font-mono text-[10px] num ${
                              isActive ? "bg-primary text-primary-foreground font-semibold" : "bg-muted text-muted-foreground"
                            }`}
                          >
                            {step.index}
                          </span>
                        )}
                      </span>
                      <span className="min-w-0 flex-1">
                        <span className={`block text-[12.5px] leading-snug ${isActive ? "font-semibold text-foreground" : "font-medium"}`}>
                          {step.title}
                        </span>
                        <span className="mt-0.5 flex flex-wrap items-center gap-x-2 gap-y-0.5 font-mono text-[10px] text-faint num">
                          <span>{step.hunks.length}h</span>
                          {sStats.additions > 0 && <span className="text-good-ink">+{sStats.additions}</span>}
                          {sStats.deletions > 0 && <span className="text-critical">-{sStats.deletions}</span>}
                          {fCount > 0 && (
                            <span className="inline-flex items-center gap-0.5 text-critical">
                              <AlertTriangle className="size-2.5" />
                              {fCount}
                            </span>
                          )}
                        </span>
                      </span>
                    </button>
                  </li>
                );
              })}
            </ol>

            {/* Final "Other changes (non-essential)" set-aside section with at-a-glance category breakdown */}
            {otherStep && (
              <div className="mt-3 border-t border-border pt-2.5">
                <div className="eyebrow mb-1.5 flex items-center gap-1">
                  <Filter className="size-3" />
                  <span>Set aside</span>
                </div>
                {(() => {
                  const isActive = visibleStep === otherStep.index;
                  const sStats = stepSummaryStats(otherStep, hunkById);
                  const totalOtherLines = sStats.additions + sStats.deletions;
                  return (
                    <div className="space-y-1.5">
                      <button
                        type="button"
                        onClick={() => jumpToOtherCategory()}
                        className={`flex w-full items-start gap-2 rounded-lg px-2.5 py-2 text-left transition-colors ${
                          isActive
                            ? "bg-muted text-foreground ring-1 ring-border-strong"
                            : "hover:bg-muted/60 text-muted-foreground hover:text-foreground"
                        }`}
                      >
                        <Circle className="mt-0.5 size-3.5 shrink-0 text-faint" />
                        <span className="min-w-0 flex-1">
                          <span className="block text-[12px] font-medium leading-snug">{otherStep.title}</span>
                          <span className="mt-0.5 flex flex-wrap items-center gap-x-2 font-mono text-[10px] text-faint num">
                            <span>{formatCount(totalOtherLines)} lines</span>
                            <span>{otherStep.hunks.length}h</span>
                          </span>
                        </span>
                      </button>

                      {otherGroups.length > 0 && (
                        <ul className="space-y-0.5 pl-2">
                          {otherGroups.map((group) => (
                            <li key={group.kind}>
                              <button
                                type="button"
                                onClick={() => jumpToOtherCategory(group.kind)}
                                className="flex w-full items-center justify-between gap-2 rounded-md px-2 py-1 text-left font-mono text-[10.5px] text-muted-foreground transition-colors hover:bg-muted/60 hover:text-foreground"
                                title={`${group.label}: ${formatCount(group.changedLines)} lines across ${group.files.length} file${group.files.length === 1 ? "" : "s"}`}
                              >
                                <span className="inline-flex min-w-0 items-center gap-1.5 truncate">
                                  <span className={`size-1.5 shrink-0 rounded-full ${CATEGORY_DOT[group.kind]}`} />
                                  <span className="truncate">{group.shortLabel}</span>
                                </span>
                                <span className="shrink-0 text-faint num">
                                  {formatCount(group.changedLines)}L
                                </span>
                              </button>
                            </li>
                          ))}
                        </ul>
                      )}
                    </div>
                  );
                })()}
              </div>
            )}
          </div>
        </aside>

        {/* Right Continuous Walkthrough Diff Stream */}
        <div className="min-w-0 space-y-10">
          {walkthrough.steps.map((step) => {
            const isOther = step.kind === WalkthroughStepKind.OTHER;
            const isDone = reviewed.has(step.index);
            const sStats = stepSummaryStats(step, hunkById);
            const commitHref = step.commit ? commitUrl(review.repo, step.commit) : null;
            const stepCommentEvents = walkthroughComments(review.events, step.index);
            const stepPendingComments = pendingHunkComments(pendingComments, step.index);
            const stepCommentTotal = stepCommentEvents.length + stepPendingComments.length;
            const commentComposerOpen = openStepComments.has(step.index);
            const stepGroups = isOther
              ? groupOtherHunksByCategory(step, hunkById, walkthrough.stats?.totalChangedLines)
              : [];
            const allGroupsExpanded =
              stepGroups.length > 0 && stepGroups.every((g) => expandedCategories.has(g.kind));

            return (
              <section
                key={step.index}
                id={`step-${step.index}`}
                data-step-index={step.index}
                className="scroll-mt-6 space-y-4"
              >
                <Card>
                  <div className="space-y-3">
                    <div className="flex flex-wrap items-start justify-between gap-3">
                      <div className="space-y-1">
                        <div className="flex flex-wrap items-center gap-2 font-mono text-[11px]">
                          <span className="text-muted-foreground">
                            Step {step.index} of {walkthrough.steps.length}
                          </span>
                          <Badge variant="outline" className={`h-auto rounded px-1.5 py-0.5 font-mono text-[10px] font-normal ${STEP_KIND_BADGE[step.kind]}`}>
                            {stepKindLabel(step.kind)}
                          </Badge>
                          {step.commit && (
                            <span className="inline-flex items-center gap-1 text-faint">
                              <GitCommitHorizontal className="size-3.5" />
                              {commitHref ? (
                                <a href={commitHref} target="_blank" rel="noreferrer" className="text-frost hover:underline">
                                  {shortSha(step.commit)}
                                </a>
                              ) : (
                                shortSha(step.commit)
                              )}
                            </span>
                          )}
                          <span className="num">
                            {sStats.additions > 0 && <span className="text-good-ink">+{formatCount(sStats.additions)}</span>}
                            {sStats.additions > 0 && sStats.deletions > 0 && " "}
                            {sStats.deletions > 0 && <span className="text-critical">-{formatCount(sStats.deletions)}</span>}
                          </span>
                        </div>
                        <h2 className="display text-[22px] leading-snug font-semibold text-foreground sm:text-[26px]">
                          {step.title}
                        </h2>
                      </div>

                      <div className="flex flex-wrap items-center gap-2">
                        {isOther && stepGroups.length > 0 && (
                          <Button
                            type="button"
                            size="sm"
                            variant="outline"
                            onClick={() => {
                              if (allGroupsExpanded) {
                                setExpandedCategories(new Set());
                              } else {
                                setExpandedCategories(new Set(stepGroups.map((g) => g.kind)));
                              }
                            }}
                            className="h-8 gap-1.5 font-mono text-[11px]"
                          >
                            {allGroupsExpanded ? (
                              <>
                                <ChevronsDownUp className="size-3.5" />
                                Collapse all
                              </>
                            ) : (
                              <>
                                <ChevronsUpDown className="size-3.5" />
                                Expand all
                              </>
                            )}
                          </Button>
                        )}
                        <Button
                          type="button"
                          size="sm"
                          variant="ghost"
                          onClick={() => toggleStepComment(step.index)}
                          className="h-8 gap-1.5 font-mono text-[11px] text-muted-foreground hover:text-foreground"
                          title={`Comment on Step ${step.index}`}
                        >
                          <MessageSquarePlus className="size-3.5" />
                          {stepCommentTotal > 0 ? `${stepCommentTotal}` : "Comment"}
                        </Button>
                        <Button
                          type="button"
                          size="sm"
                          variant={isDone ? "default" : "outline"}
                          onClick={() => toggleReviewed(step.index)}
                          className={`h-8 gap-1.5 text-[12px] ${isDone ? "bg-good-ink text-white hover:bg-good-ink/90" : ""}`}
                        >
                          <Check className="size-3.5" />
                          {isDone ? "Reviewed" : "Mark reviewed"}
                        </Button>
                      </div>
                    </div>

                    {step.narrative && (
                      <Markdown className="text-[13.5px] leading-relaxed text-foreground/95">{step.narrative}</Markdown>
                    )}

                    {/* Files touched in this narrative step (for Other changes, files are summarized per category below) */}
                    {!isOther && sStats.files.length > 0 && (
                      <div className="flex flex-wrap items-center gap-1.5 border-t border-border/60 pt-2.5">
                        <span className="eyebrow mr-1">Hunks in:</span>
                        {sStats.files.map((p) => {
                          const { base } = splitPath(p);
                          const firstHunk = step.hunks.find((sh) => hunkById.get(sh.hunkId)?.path === p);
                          return (
                            <a
                              key={p}
                              href={firstHunk ? `#hunk-${firstHunk.hunkId}` : undefined}
                              title={p}
                              className="rounded-md border border-border bg-background/70 px-2 py-0.5 font-mono text-[10.5px] text-muted-foreground hover:border-primary/50 hover:text-foreground"
                            >
                              {base}
                            </a>
                          );
                        })}
                      </div>
                    )}

                    {/* At-a-glance category breakdown bar for set-aside changes */}
                    {isOther && stepGroups.length > 0 && (
                      <div className="space-y-2 border-t border-border/60 pt-3">
                        <div className="flex flex-wrap items-center justify-between gap-2 font-mono text-[11px] text-muted-foreground">
                          <span>
                            <strong className="font-semibold text-foreground num">
                              {formatCount(sStats.additions + sStats.deletions)}
                            </strong>{" "}
                            set-aside lines across {stepGroups.length} categor{stepGroups.length === 1 ? "y" : "ies"} — collapsed by default
                          </span>
                          <span>Click any category below to inspect</span>
                        </div>
                        <div className="flex h-2 w-full overflow-hidden rounded-full bg-muted">
                          {stepGroups.map((group) => (
                            <div
                              key={group.kind}
                              className={`${CATEGORY_BAR[group.kind]} transition-all`}
                              style={{ width: `${Math.max(2, group.percentOfOther)}%` }}
                              title={`${group.label}: ${formatCount(group.changedLines)} lines (${group.percentOfOther}% of set-aside)`}
                            />
                          ))}
                        </div>
                      </div>
                    )}
                  </div>
                </Card>

                {/* Hunks composing this step: grouped into collapsible categories for "Other changes", flat for narrative steps */}
                {isOther ? (
                  <div className="space-y-3">
                    {stepGroups.map((group) => (
                      <div key={group.kind} id={`other-cat-${group.kind}`} className="scroll-mt-6">
                        <OtherCategorySection
                          group={group}
                          open={expandedCategories.has(group.kind)}
                          onOpenChange={() => toggleCategory(group.kind)}
                          review={review}
                          stepIndex={step.index}
                          hunkById={hunkById}
                          langByPath={langByPath}
                          fileSteps={fileSteps}
                          hunkSteps={hunkSteps}
                          now={now}
                          diffStyle={diffStyle}
                          pendingComments={pendingComments}
                          onAddPending={onAddPending}
                          onUpdatePending={onUpdatePending}
                          onDeletePending={onDeletePending}
                          onJumpStep={scrollToStep}
                          onJumpFinding={onJumpFinding}
                        />
                      </div>
                    ))}
                  </div>
                ) : (
                  <div className="space-y-4">
                    {step.hunks.map((sh, idx) => {
                      const hunk = hunkById.get(sh.hunkId);
                      if (!hunk) return null;
                      return (
                        <DiffHunkView
                          key={`${step.index}-${sh.hunkId}-${sh.lineStart}-${idx}`}
                          reviewId={review.id}
                          hunk={hunk}
                          language={langByPath.get(hunk.path) ?? "text"}
                          stepHunk={sh}
                          stepIndex={step.index}
                          fileSteps={fileSteps.get(hunk.path) ?? []}
                          hunkSteps={hunkSteps}
                          findings={review.findings}
                          events={review.events}
                          pendingComments={pendingComments}
                          now={now}
                          defaultCollapsed={false}
                          diffStyle={diffStyle}
                          onAddPending={onAddPending}
                          onUpdatePending={onUpdatePending}
                          onDeletePending={onDeletePending}
                          onJumpStep={scrollToStep}
                          onJumpFinding={onJumpFinding}
                        />
                      );
                    })}
                  </div>
                )}

                {/* Step-level discussion (compact on continuous page: shown when comments exist or composer toggled open) */}
                {(stepCommentTotal > 0 || commentComposerOpen) && (
                  <Card title={`Comments on Step ${step.index}`} sub="Wakes the agent's T3 thread & hotbed poll">
                    <div className="space-y-3">
                      {stepCommentEvents.length > 0 && (
                        <ol className="space-y-2 border-l-2 border-border pl-3">
                          {stepCommentEvents.map((ev) => (
                            <li key={String(ev.seq)} className="space-y-0.5 text-[12.5px]">
                              {ev.by && (
                                <div className="text-[11px] text-muted-foreground">
                                  <StampLine actor st={ev.by} now={now} />
                                </div>
                              )}
                              <Markdown className="leading-relaxed text-foreground">{ev.text}</Markdown>
                            </li>
                          ))}
                        </ol>
                      )}
                      {stepPendingComments.length > 0 && (
                        <div className="space-y-2">
                          {stepPendingComments.map((pc) => (
                            <PendingCommentCard
                              key={pc.id}
                              comment={pc}
                              onUpdate={onUpdatePending}
                              onDelete={onDeletePending}
                            />
                          ))}
                        </div>
                      )}
                      {commentComposerOpen && (
                        <InlineCommentComposer
                          reviewId={review.id}
                          stepIndex={step.index}
                          hunkId=""
                          pendingCount={pendingComments.length}
                          onAddPending={
                            onAddPending
                              ? (text) =>
                                  onAddPending({
                                    text,
                                    walkthroughStep: step.index,
                                    hunkId: "",
                                    path: "",
                                    lineSide: "",
                                    startLine: 0,
                                    endLine: 0,
                                  })
                              : undefined
                          }
                          autoFocus
                          placeholder={`Ask a question or leave feedback on Step ${step.index}…`}
                          onCancel={() => toggleStepComment(step.index)}
                          onSubmitted={() => toggleStepComment(step.index)}
                        />
                      )}
                    </div>
                  </Card>
                )}
              </section>
            );
          })}
        </div>
      </div>
    </div>
  );
}

function OtherCategorySection({
  group,
  open,
  onOpenChange,
  review,
  stepIndex,
  hunkById,
  langByPath,
  fileSteps,
  hunkSteps,
  now,
  diffStyle,
  pendingComments = [],
  onAddPending,
  onUpdatePending,
  onDeletePending,
  onJumpStep,
  onJumpFinding,
}: {
  group: OtherCategoryGroup;
  open: boolean;
  onOpenChange: (open: boolean) => void;
  review: Review;
  stepIndex: number;
  hunkById: ReadonlyMap<string, DiffHunk>;
  langByPath: ReadonlyMap<string, string>;
  fileSteps: ReadonlyMap<string, readonly { readonly stepIndex: number; readonly stepTitle: string; readonly isOther: boolean }[]>;
  hunkSteps: ReadonlyMap<string, readonly { readonly stepIndex: number; readonly stepTitle: string; readonly isOther: boolean }[]>;
  now: number;
  diffStyle: DiffLayoutStyle;
  pendingComments?: readonly PendingReviewComment[];
  onAddPending?: (input: NewPendingReviewComment) => void;
  onUpdatePending?: (id: string, text: string) => void;
  onDeletePending?: (id: string) => void;
  onJumpStep: (stepIndex: number) => void;
  onJumpFinding: (findingId: number) => void;
}) {
  const findingCount = useMemo(() => {
    const ids = new Set<number>();
    for (const sh of group.hunks) {
      const h = hunkById.get(sh.hunkId);
      if (!h) continue;
      const slice = sh.lineStart > 0 || sh.lineEnd > 0 ? { lineStart: sh.lineStart, lineEnd: sh.lineEnd } : undefined;
      for (const f of findingsForHunk(review.findings, h, slice)) {
        ids.add(f.id);
      }
    }
    return ids.size;
  }, [group.hunks, hunkById, review.findings]);

  const previewFiles = group.files.slice(0, 4).map((p) => splitPath(p).base);
  const remainingFiles = Math.max(0, group.files.length - previewFiles.length);

  return (
    <Collapsible
      open={open}
      onOpenChange={onOpenChange}
      className="overflow-hidden rounded-xl border border-border bg-card shadow-xs"
    >
      <CollapsibleTrigger className="group block w-full cursor-pointer text-left transition-colors hover:bg-muted/35">
        <div className="space-y-2 px-4 py-3">
          <div className="flex flex-wrap items-center gap-x-2.5 gap-y-1.5">
            <span className="inline-flex items-center gap-2">
              {open ? (
                <ChevronDown className="size-4 text-muted-foreground" />
              ) : (
                <ChevronRight className="size-4 text-muted-foreground" />
              )}
              <span className={`size-2.5 shrink-0 rounded-full ${CATEGORY_DOT[group.kind]}`} />
              <span className="text-[14px] font-semibold text-foreground">{group.label}</span>
            </span>

            <Badge
              variant="outline"
              className={`h-auto rounded-md px-2 py-0.5 font-mono text-[11px] font-semibold num ${CATEGORY_BADGE[group.kind]}`}
            >
              {formatCount(group.changedLines)} line{group.changedLines === 1 ? "" : "s"}
              {group.percentOfTotal > 0 ? ` · ${group.percentOfTotal}% of diff` : ""}
            </Badge>

            {findingCount > 0 && (
              <Badge
                variant="outline"
                className="h-auto gap-1 rounded-md border-critical/40 bg-critical/10 px-1.5 py-0.5 font-mono text-[10px] font-normal text-critical"
              >
                <AlertTriangle className="size-3" />
                {findingCount} finding{findingCount === 1 ? "" : "s"}
              </Badge>
            )}

            <span className="flex flex-wrap items-center gap-x-2.5 font-mono text-[11px] text-muted-foreground sm:ml-auto num">
              <span>
                {group.hunks.length} hunk{group.hunks.length === 1 ? "" : "s"} · {group.files.length} file
                {group.files.length === 1 ? "" : "s"}
              </span>
              <span>
                {group.additions > 0 && <span className="text-good-ink">+{formatCount(group.additions)}</span>}
                {group.additions > 0 && group.deletions > 0 && " "}
                {group.deletions > 0 && <span className="text-critical">-{formatCount(group.deletions)}</span>}
              </span>
            </span>
          </div>

          <div className="flex flex-wrap items-center justify-between gap-2 pl-6 text-[12px] text-muted-foreground">
            <span>{group.description}</span>
            {previewFiles.length > 0 && (
              <span className="font-mono text-[10.5px] text-faint">
                {previewFiles.join(", ")}
                {remainingFiles > 0 ? ` +${remainingFiles} more` : ""}
              </span>
            )}
          </div>

          {/* Proportional weight bar inside the collapsed header */}
          <div className="pl-6">
            <div className="h-1 w-full overflow-hidden rounded-full bg-muted/80">
              <div
                className={`h-full rounded-full ${CATEGORY_BAR[group.kind]}`}
                style={{ width: `${Math.max(2, group.percentOfOther)}%` }}
              />
            </div>
          </div>
        </div>
      </CollapsibleTrigger>

      <CollapsibleContent>
        {open && (
          <div className="space-y-3 border-t border-border bg-background/40 p-3 sm:p-4">
            {group.hunks.map((sh, idx) => {
              const hunk = hunkById.get(sh.hunkId);
              if (!hunk) return null;
              const delta = stepHunkDelta(sh, hunk);
              const hunkLines = delta.additions + delta.deletions;
              // Generated hunks and very large hunks start collapsed inside the
              // expanded category so opening "Generated & lockfiles" shows a fast
              // per-file breakdown instead of rendering thousands of diff lines at once.
              const startCollapsed = group.kind === DiffFilterKind.GENERATED || hunkLines > 250;
              return (
                <DiffHunkView
                  key={`${stepIndex}-${group.kind}-${sh.hunkId}-${sh.lineStart}-${idx}`}
                  reviewId={review.id}
                  hunk={hunk}
                  language={langByPath.get(hunk.path) ?? "text"}
                  stepHunk={sh}
                  stepIndex={stepIndex}
                  fileSteps={fileSteps.get(hunk.path) ?? []}
                  hunkSteps={hunkSteps}
                  findings={review.findings}
                  events={review.events}
                  pendingComments={pendingComments}
                  now={now}
                  defaultCollapsed={startCollapsed}
                  diffStyle={diffStyle}
                  onAddPending={onAddPending}
                  onUpdatePending={onUpdatePending}
                  onDeletePending={onDeletePending}
                  onJumpStep={onJumpStep}
                  onJumpFinding={onJumpFinding}
                />
              );
            })}
          </div>
        )}
      </CollapsibleContent>
    </Collapsible>
  );
}
