import {
  AlertTriangle,
  ArrowLeft,
  ArrowRight,
  Check,
  CheckCircle2,
  Circle,
  Filter,
  GitCommitHorizontal,
  Layers,
  ListTree,
  Sparkles,
} from "lucide-react";
import { useCallback, useEffect, useMemo, useState } from "react";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import {
  DiffFilterKind,
  WalkthroughStepKind,
  type DiffHunk,
  type Review,
  type ReviewWalkthrough,
  type WalkthroughStep,
} from "../api";
import { ago, shortSha } from "../lib/format";
import { commitUrl } from "../lib/reviews";
import {
  buildFileStepsIndex,
  buildHunkStepsIndex,
  filterKindLabel,
  findingsForHunk,
  meatReductionPercent,
  splitPath,
  stepKindLabel,
  stepSummaryStats,
  walkthroughComments,
} from "../lib/walkthrough";
import { DiffHunkView, InlineCommentComposer } from "./DiffHunkView";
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
  onSelectStep: (stepIndex: number) => void;
  onJumpFinding: (findingId: number) => void;
  onOpenFiles: () => void;
}

export function ReviewWalkthroughView({
  review,
  walkthrough,
  activeStep,
  now,
  onSelectStep,
  onJumpFinding,
  onOpenFiles,
}: ReviewWalkthroughViewProps) {
  const [readAll, setReadAll] = useState(false);
  const [otherCategory, setOtherCategory] = useState<DiffFilterKind | "all">("all");
  const [reviewed, setReviewed] = useState<Set<number>>(() => loadReviewedSteps(review.id, review.walkthroughUpdatedAt));

  useEffect(() => {
    setReviewed(loadReviewedSteps(review.id, review.walkthroughUpdatedAt));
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

  const currentStep = useMemo(() => {
    return walkthrough.steps.find((s) => s.index === activeStep) ?? walkthrough.steps[0];
  }, [walkthrough.steps, activeStep]);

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

  const markReviewedAndNext = useCallback(
    (step: WalkthroughStep) => {
      setReviewed((prev) => {
        const next = new Set(prev);
        next.add(step.index);
        saveReviewedSteps(review.id, review.walkthroughUpdatedAt, next);
        return next;
      });
      const pos = walkthrough.steps.findIndex((s) => s.index === step.index);
      if (pos >= 0 && pos + 1 < walkthrough.steps.length) {
        onSelectStep(walkthrough.steps[pos + 1]!.index);
      }
    },
    [review.id, review.walkthroughUpdatedAt, walkthrough.steps, onSelectStep],
  );

  // Keyboard navigation (←/→ for prev/next step, m to toggle reviewed) when not typing in an input.
  useEffect(() => {
    if (readAll || !currentStep) return;
    const onKeyDown = (e: KeyboardEvent) => {
      const target = e.target as HTMLElement | null;
      if (target && (target.tagName === "INPUT" || target.tagName === "TEXTAREA" || target.isContentEditable)) {
        return;
      }
      if (e.metaKey || e.ctrlKey || e.altKey) return;
      const pos = walkthrough.steps.findIndex((s) => s.index === currentStep.index);
      if (e.key === "ArrowRight" && pos >= 0 && pos + 1 < walkthrough.steps.length) {
        e.preventDefault();
        onSelectStep(walkthrough.steps[pos + 1]!.index);
      } else if (e.key === "ArrowLeft" && pos > 0) {
        e.preventDefault();
        onSelectStep(walkthrough.steps[pos - 1]!.index);
      } else if (e.key === "m") {
        e.preventDefault();
        toggleReviewed(currentStep.index);
      }
    };
    window.addEventListener("keydown", onKeyDown);
    return () => window.removeEventListener("keydown", onKeyDown);
  }, [readAll, currentStep, walkthrough.steps, onSelectStep, toggleReviewed]);

  const stats = walkthrough.stats;
  const noisePct = meatReductionPercent(stats);
  const reviewedNarrativeCount = narrativeSteps.filter((s) => reviewed.has(s.index)).length;

  const visibleSteps = readAll ? walkthrough.steps : currentStep ? [currentStep] : [];

  return (
    <div className="space-y-5">
      {/* Executive Overview & Meat.dev Noise Reduction Meter */}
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
              <Button
                type="button"
                size="sm"
                variant={readAll ? "default" : "outline"}
                onClick={() => setReadAll((v) => !v)}
                className="h-7 gap-1.5 font-mono text-[11px]"
              >
                <Layers className="size-3.5" />
                {readAll ? "All steps" : "Step by step"}
              </Button>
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

          {/* Meat.dev Signal-to-Noise Breakdown Bar */}
          {stats && stats.totalChangedLines > 0 && (
            <div className="space-y-1.5 rounded-lg border border-border/70 bg-background/50 px-3 py-2.5">
              <div className="flex flex-wrap items-center justify-between gap-2 font-mono text-[11px]">
                <span className="text-foreground">
                  <strong className="font-semibold text-primary num">{stats.essentialChangedLines}</strong> essential lines across{" "}
                  <strong className="font-semibold num">{narrativeSteps.length}</strong> step{narrativeSteps.length === 1 ? "" : "s"} ({stats.essentialHunks} hunks, {stats.essentialFiles} files)
                </span>
                <span className="text-muted-foreground num">
                  {stats.totalChangedLines - stats.essentialChangedLines > 0
                    ? `${stats.totalChangedLines - stats.essentialChangedLines} non-essential lines in Other`
                    : "all lines essential"}
                  {stats.foldedChangedLines > 0 ? ` · ${stats.foldedChangedLines} folded` : ""}
                </span>
              </div>
              <div className="flex h-1.5 w-full overflow-hidden rounded-full bg-muted">
                <div
                  className="bg-primary transition-all"
                  style={{ width: `${Math.max(2, Math.round((stats.essentialChangedLines / stats.totalChangedLines) * 100))}%` }}
                  title={`Essential: ${stats.essentialChangedLines} lines`}
                />
                {stats.boilerplateLines > 0 && (
                  <div
                    className="bg-warning/70"
                    style={{ width: `${Math.round((stats.boilerplateLines / stats.totalChangedLines) * 100)}%` }}
                    title={`Non-essential / boilerplate: ${stats.boilerplateLines} lines`}
                  />
                )}
                {stats.movedLines > 0 && (
                  <div
                    className="bg-frost/70"
                    style={{ width: `${Math.round((stats.movedLines / stats.totalChangedLines) * 100)}%` }}
                    title={`Moved code: ${stats.movedLines} lines`}
                  />
                )}
                {stats.importsLines > 0 && (
                  <div
                    className="bg-muted-foreground/45"
                    style={{ width: `${Math.round((stats.importsLines / stats.totalChangedLines) * 100)}%` }}
                    title={`Imports: ${stats.importsLines} lines`}
                  />
                )}
                {stats.generatedLines > 0 && (
                  <div
                    className="bg-faint/40"
                    style={{ width: `${Math.round((stats.generatedLines / stats.totalChangedLines) * 100)}%` }}
                    title={`Generated / lockfiles: ${stats.generatedLines} lines`}
                  />
                )}
              </div>
              <div className="flex flex-wrap items-center gap-x-4 gap-y-1 font-mono text-[10px] text-muted-foreground">
                <span className="inline-flex items-center gap-1">
                  <span className="size-2 rounded-full bg-primary" /> essential ({stats.essentialChangedLines})
                </span>
                {stats.boilerplateLines > 0 && (
                  <span className="inline-flex items-center gap-1">
                    <span className="size-2 rounded-full bg-warning/70" /> non-essential ({stats.boilerplateLines})
                  </span>
                )}
                {stats.movedLines > 0 && (
                  <span className="inline-flex items-center gap-1">
                    <span className="size-2 rounded-full bg-frost/70" /> moved ({stats.movedLines})
                  </span>
                )}
                {stats.importsLines > 0 && (
                  <span className="inline-flex items-center gap-1">
                    <span className="size-2 rounded-full bg-muted-foreground/45" /> imports ({stats.importsLines})
                  </span>
                )}
                {stats.generatedLines > 0 && (
                  <span className="inline-flex items-center gap-1">
                    <span className="size-2 rounded-full bg-faint/40" /> generated ({stats.generatedLines})
                  </span>
                )}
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
        {/* Left Sticky Step Navigator (Virtual Commit Stack) */}
        <aside className="space-y-3 lg:sticky lg:top-4">
          <div className="rounded-xl border border-border bg-card p-3">
            <div className="mb-2 flex items-center justify-between">
              <span className="eyebrow">Story steps ({narrativeSteps.length})</span>
              {!readAll && (
                <span className="hidden font-mono text-[9.5px] text-faint lg:inline" title="Use Left/Right arrows to step, M to mark reviewed">
                  ←/→ · m
                </span>
              )}
            </div>

            <ol className="space-y-1">
              {narrativeSteps.map((step) => {
                const isActive = !readAll && currentStep?.index === step.index;
                const isDone = reviewed.has(step.index);
                const sStats = stepSummaryStats(step, hunkById);
                const fCount = findingsCountByStep.get(step.index) ?? 0;

                return (
                  <li key={step.index}>
                    <button
                      type="button"
                      onClick={() => {
                        setReadAll(false);
                        onSelectStep(step.index);
                      }}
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

            {/* Final meat.dev "Other changes (non-essential)" step */}
            {otherStep && (
              <div className="mt-3 border-t border-border pt-2.5">
                <div className="eyebrow mb-1.5 flex items-center gap-1">
                  <Filter className="size-3" />
                  <span>Set aside (meat.dev)</span>
                </div>
                {(() => {
                  const isActive = !readAll && currentStep?.index === otherStep.index;
                  const sStats = stepSummaryStats(otherStep, hunkById);
                  return (
                    <button
                      type="button"
                      onClick={() => {
                        setReadAll(false);
                        onSelectStep(otherStep.index);
                      }}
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
                          <span>{otherStep.hunks.length} hunks</span>
                          {sStats.additions > 0 && <span>+{sStats.additions}</span>}
                          {sStats.deletions > 0 && <span>-{sStats.deletions}</span>}
                        </span>
                      </span>
                    </button>
                  );
                })()}
              </div>
            )}
          </div>
        </aside>

        {/* Right Walkthrough Content Pane */}
        <div className="min-w-0 space-y-8">
          {visibleSteps.map((step) => {
            const isOther = step.kind === WalkthroughStepKind.OTHER;
            const isDone = reviewed.has(step.index);
            const sStats = stepSummaryStats(step, hunkById);
            const stepPos = walkthrough.steps.findIndex((s) => s.index === step.index);
            const prevStep = stepPos > 0 ? walkthrough.steps[stepPos - 1] : undefined;
            const nextStep = stepPos >= 0 && stepPos + 1 < walkthrough.steps.length ? walkthrough.steps[stepPos + 1] : undefined;
            const commitHref = step.commit ? commitUrl(review.repo, step.commit) : null;
            const stepCommentEvents = walkthroughComments(review.events, step.index);

            const displayedHunks = isOther && otherCategory !== "all"
              ? step.hunks.filter((sh) => {
                  const h = hunkById.get(sh.hunkId);
                  const fk = sh.filterKind !== DiffFilterKind.UNSPECIFIED ? sh.filterKind : h?.filterKind ?? DiffFilterKind.BOILERPLATE;
                  return fk === otherCategory;
                })
              : step.hunks;

            return (
              <section key={step.index} className="space-y-4">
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
                            {sStats.additions > 0 && <span className="text-good-ink">+{sStats.additions}</span>}
                            {sStats.additions > 0 && sStats.deletions > 0 && " "}
                            {sStats.deletions > 0 && <span className="text-critical">-{sStats.deletions}</span>}
                          </span>
                        </div>
                        <h2 className="display text-[22px] leading-snug font-semibold text-foreground sm:text-[26px]">
                          {step.title}
                        </h2>
                      </div>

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

                    {step.narrative && (
                      <Markdown className="text-[13.5px] leading-relaxed text-foreground/95">{step.narrative}</Markdown>
                    )}

                    {/* Files touched in this step */}
                    {sStats.files.length > 0 && (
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

                    {/* Category filter pills inside the final "Other changes" step */}
                    {isOther && (
                      <OtherCategoryFilter
                        hunks={step.hunks}
                        hunkById={hunkById}
                        value={otherCategory}
                        onChange={setOtherCategory}
                      />
                    )}
                  </div>
                </Card>

                {/* Hunks composing this step */}
                <div className="space-y-4">
                  {displayedHunks.map((sh, idx) => {
                    const hunk = hunkById.get(sh.hunkId);
                    if (!hunk) return null;
                    const fk = sh.filterKind !== DiffFilterKind.UNSPECIFIED ? sh.filterKind : hunk.filterKind;
                    const startCollapsed =
                      isOther && (fk === DiffFilterKind.GENERATED || fk === DiffFilterKind.IMPORTS);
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
                        now={now}
                        defaultCollapsed={startCollapsed}
                        onJumpStep={(idxTarget) => {
                          setReadAll(false);
                          onSelectStep(idxTarget);
                        }}
                        onJumpFinding={onJumpFinding}
                      />
                    );
                  })}
                </div>

                {/* Step-level discussion */}
                <Card title={`Comments on Step ${step.index}`} sub="Delivered to the implementer via hotbed poll">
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
                    <InlineCommentComposer
                      reviewId={review.id}
                      stepIndex={step.index}
                      hunkId=""
                      placeholder={`Ask a question or leave feedback on Step ${step.index}…`}
                    />
                  </div>
                </Card>

                {/* Step Footer Navigation (when in step-by-step focus mode) */}
                {!readAll && (
                  <div className="flex flex-wrap items-center justify-between gap-3 rounded-xl border border-border bg-card px-4 py-3">
                    {prevStep ? (
                      <Button
                        type="button"
                        variant="outline"
                        size="sm"
                        onClick={() => onSelectStep(prevStep.index)}
                        className="gap-1.5 text-[12px]"
                      >
                        <ArrowLeft className="size-3.5" />
                        <span>
                          {prevStep.index}. {prevStep.title}
                        </span>
                      </Button>
                    ) : (
                      <span className="font-mono text-[11px] text-faint">Start of walkthrough</span>
                    )}

                    {nextStep ? (
                      <Button
                        type="button"
                        size="sm"
                        onClick={() => markReviewedAndNext(step)}
                        className="gap-1.5 text-[12px]"
                      >
                        <span>
                          {isDone ? "Next:" : "Reviewed & Next:"}{" "}
                          {nextStep.kind === WalkthroughStepKind.OTHER
                            ? "Other changes"
                            : `${nextStep.index}. ${nextStep.title}`}
                        </span>
                        <ArrowRight className="size-3.5" />
                      </Button>
                    ) : (
                      <Button
                        type="button"
                        size="sm"
                        variant={isDone ? "outline" : "default"}
                        onClick={() => toggleReviewed(step.index)}
                        className="gap-1.5 text-[12px]"
                      >
                        <Check className="size-3.5" />
                        {isDone ? "Walkthrough reviewed" : "Mark final step reviewed"}
                      </Button>
                    )}
                  </div>
                )}
              </section>
            );
          })}
        </div>
      </div>
    </div>
  );
}

function OtherCategoryFilter({
  hunks,
  hunkById,
  value,
  onChange,
}: {
  hunks: WalkthroughStep["hunks"];
  hunkById: ReadonlyMap<string, DiffHunk>;
  value: DiffFilterKind | "all";
  onChange: (next: DiffFilterKind | "all") => void;
}) {
  const counts = useMemo(() => {
    const map = new Map<DiffFilterKind, number>();
    for (const sh of hunks) {
      const h = hunkById.get(sh.hunkId);
      const fk = sh.filterKind !== DiffFilterKind.UNSPECIFIED ? sh.filterKind : h?.filterKind ?? DiffFilterKind.BOILERPLATE;
      map.set(fk, (map.get(fk) ?? 0) + 1);
    }
    return map;
  }, [hunks, hunkById]);

  const categories: DiffFilterKind[] = [
    DiffFilterKind.BOILERPLATE,
    DiffFilterKind.MOVED,
    DiffFilterKind.IMPORTS,
    DiffFilterKind.GENERATED,
  ].filter((k) => (counts.get(k) ?? 0) > 0);

  if (categories.length <= 1) return null;

  return (
    <div className="flex flex-wrap items-center gap-1.5 border-t border-border/60 pt-2.5 font-mono text-[10.5px]">
      <button
        type="button"
        onClick={() => onChange("all")}
        className={`rounded-md border px-2 py-0.5 ${
          value === "all" ? "border-primary/50 bg-ember-wash text-primary" : "border-border text-muted-foreground hover:text-foreground"
        }`}
      >
        all ({hunks.length})
      </button>
      {categories.map((cat) => (
        <button
          key={cat}
          type="button"
          onClick={() => onChange(cat)}
          className={`rounded-md border px-2 py-0.5 ${
            value === cat ? "border-primary/50 bg-ember-wash text-primary" : "border-border text-muted-foreground hover:text-foreground"
          }`}
        >
          {filterKindLabel(cat)} ({counts.get(cat) ?? 0})
        </button>
      ))}
    </div>
  );
}
