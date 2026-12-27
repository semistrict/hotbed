import { useReviewSubmission } from "../lib/reviewSubmission";
import type { DiffLineAnnotation, SelectedLineRange } from "@pierre/diffs";
import { FileDiff } from "@pierre/diffs/react";
import { useMutation, useQueryClient } from "@tanstack/react-query";
import {
  AlertTriangle,
  ArrowRightLeft,
  ChevronDown,
  ChevronRight,
  MessageSquarePlus,
  Pencil,
  Sparkles,
  Trash2,
  X,
} from "lucide-react";
import { useCallback, useMemo, useState } from "react";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Textarea } from "@/components/ui/textarea";
import {
  ActorKind,
  DiffFilterKind,
  FindingDecision,
  FindingSeverity,
  QuickResponse,
  clients,
  type DiffHunk,
  type Finding,
  type ReviewEvent,
  type StepHunk,
} from "../api";
import {
  pendingHunkComments,
  pendingLineCommentsForHunk,
  type NewPendingReviewComment,
  type PendingReviewComment,
} from "../lib/pendingReview";
import {
  filterKindLabel,
  findingsForHunk,
  lineAnchoredComments,
  parseHunkFileDiff,
  resolveAnchorLineInHunk,
  splitPath,
  stepHunkDelta,
  walkthroughComments,
  type FileStepRef,
} from "../lib/walkthrough";
import { Markdown } from "./Markdown";
import { PIERRE_THEME, useCockpitThemeType } from "./PierreDiffProvider";
import { StampLine } from "./StampLine";

const FILTER_BADGE_TONE: Record<DiffFilterKind, string> = {
  [DiffFilterKind.UNSPECIFIED]: "border-border text-muted-foreground",
  [DiffFilterKind.ESSENTIAL]: "border-primary/40 bg-ember-wash text-primary",
  [DiffFilterKind.IMPORTS]: "border-border text-muted-foreground bg-muted/40",
  [DiffFilterKind.GENERATED]: "border-border text-faint bg-muted/40",
  [DiffFilterKind.MOVED]: "border-frost/40 text-frost bg-frost-wash",
  [DiffFilterKind.BOILERPLATE]: "border-warning/40 text-warning-ink bg-warning/10",
};

const SEVERITY_BORDER: Record<FindingSeverity, string> = {
  [FindingSeverity.UNSPECIFIED]: "border-border bg-card",
  [FindingSeverity.IMPORTANT]: "border-critical/60 bg-critical/5",
  [FindingSeverity.PRE_EXISTING]: "border-warning/60 bg-warning/5",
  [FindingSeverity.NIT]: "border-border bg-muted/30",
};

const PIERRE_UNSAFE_CSS = `
  :host {
    --diffs-font-family: "Martian Mono", ui-monospace, SFMono-Regular, Menlo, monospace;
    --diffs-font-size: 11.5px;
    --diffs-line-height: 1.65;
  }
`;

export type DiffLayoutStyle = "unified" | "split";

type DraftLineComment = {
  readonly side: "additions" | "deletions";
  readonly startLine: number;
  readonly endLine: number;
};

type DiffAnnotationData =
  | { readonly kind: "finding"; readonly finding: Finding }
  | { readonly kind: "comment"; readonly event: ReviewEvent }
  | { readonly kind: "pending"; readonly comment: PendingReviewComment }
  | { readonly kind: "composer"; readonly draft: DraftLineComment };

export interface DiffHunkViewProps {
  reviewId: number;
  hunk: DiffHunk;
  language: string;
  /** Present when rendered inside a walkthrough step. */
  stepHunk?: StepHunk;
  /** 1-based current step index (0 when rendered in Files view). */
  stepIndex?: number;
  /** Other steps that also touch this file (for cross-step orientation). */
  fileSteps?: readonly FileStepRef[];
  /** Lookup for jumping to a move peer hunk's step. */
  hunkSteps?: ReadonlyMap<string, readonly FileStepRef[]>;
  findings: readonly Finding[];
  events: readonly ReviewEvent[];
  pendingComments?: readonly PendingReviewComment[];
  now: number;
  /** Start collapsed (used for noisy generated/large hunks inside Other changes). */
  defaultCollapsed?: boolean;
  /** Unified or side-by-side split layout in @pierre/diffs. */
  diffStyle?: DiffLayoutStyle;
  onAddPending?: (input: NewPendingReviewComment) => void;
  onUpdatePending?: (id: string, text: string) => void;
  onDeletePending?: (id: string) => void;
  onJumpStep?: (stepIndex: number) => void;
  onJumpFinding?: (findingId: number) => void;
}

export function DiffHunkView({
  reviewId,
  hunk,
  stepHunk,
  stepIndex = 0,
  fileSteps = [],
  hunkSteps,
  findings,
  events,
  pendingComments = [],
  now,
  defaultCollapsed = false,
  diffStyle = "unified",
  onAddPending,
  onUpdatePending,
  onDeletePending,
  onJumpStep,
  onJumpFinding,
}: DiffHunkViewProps) {
  const themeType = useCockpitThemeType();
  const [collapsed, setCollapsed] = useState(defaultCollapsed);
  const [showRaw, setShowRaw] = useState(false);
  const [commentOpen, setCommentOpen] = useState(false);
  const [selectedLines, setSelectedLines] = useState<SelectedLineRange | null>(null);
  const [draftComment, setDraftComment] = useState<DraftLineComment | null>(null);

  const slice =
    stepHunk && (stepHunk.lineStart > 0 || stepHunk.lineEnd > 0)
      ? { lineStart: stepHunk.lineStart, lineEnd: stepHunk.lineEnd }
      : undefined;

  const folds = stepHunk?.folds ?? [];
  const hasFolds = folds.length > 0;

  const fileDiff = useMemo(
    () => parseHunkFileDiff(hunk, slice, folds, new Set(), showRaw),
    [hunk, slice?.lineStart, slice?.lineEnd, folds, showRaw],
  );

  const delta = useMemo(
    () => (stepHunk ? stepHunkDelta(stepHunk, hunk) : { additions: hunk.additions, deletions: hunk.deletions }),
    [stepHunk, hunk],
  );

  const matchedFindings = useMemo(
    () => findingsForHunk(findings, hunk, slice),
    [findings, hunk, slice?.lineStart, slice?.lineEnd],
  );

  const lineComments = useMemo(
    () => lineAnchoredComments(events, hunk, slice),
    [events, hunk, slice?.lineStart, slice?.lineEnd],
  );

  const hunkComments = useMemo(
    () => walkthroughComments(events, stepIndex, hunk.id),
    [events, stepIndex, hunk.id],
  );

  const pendingLine = useMemo(
    () => pendingLineCommentsForHunk(pendingComments, hunk, slice),
    [pendingComments, hunk, slice?.lineStart, slice?.lineEnd],
  );

  const pendingHunk = useMemo(
    () => pendingHunkComments(pendingComments, stepIndex, hunk.id),
    [pendingComments, stepIndex, hunk.id],
  );

  const totalCommentCount =
    lineComments.length + hunkComments.length + pendingLine.length + pendingHunk.length;

  const handleGutterUtilityClick = useCallback((range: SelectedLineRange) => {
    const startLine = Math.min(range.start, range.end);
    const endLine = Math.max(range.start, range.end);
    const side: "additions" | "deletions" = range.side === "deletions" ? "deletions" : "additions";
    setDraftComment({ side, startLine, endLine });
    setSelectedLines({ start: startLine, end: endLine, side, endSide: side });
  }, []);

  const lineAnnotations = useMemo<DiffLineAnnotation<DiffAnnotationData>[]>(() => {
    const out: DiffLineAnnotation<DiffAnnotationData>[] = [];

    for (const f of matchedFindings) {
      const loc = f.locations.find((l) => l.path === hunk.path || l.path === hunk.oldPath) ?? f.locations[0];
      const targetLine = loc ? (loc.endLine >= loc.startLine && loc.endLine > 0 ? loc.endLine : loc.startLine) : 0;
      const anchor = resolveAnchorLineInHunk(hunk, slice, "additions", targetLine);
      if (anchor) {
        out.push({
          side: anchor.side,
          lineNumber: anchor.lineNumber,
          metadata: { kind: "finding", finding: f },
        });
      }
    }

    for (const ev of lineComments) {
      const preferredSide: "additions" | "deletions" = ev.lineSide === "deletions" ? "deletions" : "additions";
      const targetLine = ev.endLine >= ev.startLine && ev.endLine > 0 ? ev.endLine : ev.startLine;
      const anchor = resolveAnchorLineInHunk(hunk, slice, preferredSide, targetLine);
      if (anchor) {
        out.push({
          side: anchor.side,
          lineNumber: anchor.lineNumber,
          metadata: { kind: "comment", event: ev },
        });
      }
    }

    for (const pc of pendingLine) {
      const preferredSide: "additions" | "deletions" =
        pc.lineSide === "deletions" ? "deletions" : "additions";
      const targetLine = pc.endLine >= pc.startLine && pc.endLine > 0 ? pc.endLine : pc.startLine;
      const anchor = resolveAnchorLineInHunk(hunk, slice, preferredSide, targetLine);
      if (anchor) {
        out.push({
          side: anchor.side,
          lineNumber: anchor.lineNumber,
          metadata: { kind: "pending", comment: pc },
        });
      }
    }

    if (draftComment) {
      out.push({
        side: draftComment.side,
        lineNumber: draftComment.endLine,
        metadata: { kind: "composer", draft: draftComment },
      });
    }

    return out;
  }, [matchedFindings, lineComments, pendingLine, draftComment, hunk, slice?.lineStart, slice?.lineEnd]);

  const diffOptions = useMemo(
    () => ({
      theme: PIERRE_THEME,
      themeType,
      diffStyle,
      diffIndicators: "classic" as const,
      lineDiffType: "word-alt" as const,
      overflow: "scroll" as const,
      disableFileHeader: true,
      enableGutterUtility: true,
      enableLineSelection: true,
      onGutterUtilityClick: handleGutterUtilityClick,
      onLineSelected: setSelectedLines,
      unsafeCSS: PIERRE_UNSAFE_CSS,
    }),
    [themeType, diffStyle, handleGutterUtilityClick],
  );

  const { dir, base } = splitPath(hunk.path);
  const otherStepsForFile = fileSteps.filter((s) => s.stepIndex !== stepIndex);
  const filterKind =
    stepHunk && stepHunk.filterKind !== DiffFilterKind.UNSPECIFIED ? stepHunk.filterKind : hunk.filterKind;
  const filterReason = stepHunk?.filterReason || hunk.filterReason;
  const showFilterBadge = filterKind !== DiffFilterKind.UNSPECIFIED && filterKind !== DiffFilterKind.ESSENTIAL;

  const renderAnnotation = useCallback(
    (annotation: DiffLineAnnotation<DiffAnnotationData>) => {
      const data = annotation.metadata;
      if (data.kind === "finding") {
        const f = data.finding;
        return (
          <div className="my-1.5 px-3 font-sans">
            <div
              className={`rounded-lg border border-border/70 border-l-3 px-3 py-2 text-[12.5px] shadow-xs ${SEVERITY_BORDER[f.severity]}`}
            >
              <div className="flex flex-wrap items-center gap-2">
                <AlertTriangle
                  className={`size-3.5 shrink-0 ${
                    f.severity === FindingSeverity.IMPORTANT
                      ? "text-critical"
                      : f.severity === FindingSeverity.PRE_EXISTING
                        ? "text-warning-ink"
                        : "text-muted-foreground"
                  }`}
                />
                <span className="font-mono text-[10.5px] text-faint">finding #{f.id}</span>
                <span className="font-semibold text-foreground">{f.title}</span>
                {f.decision !== FindingDecision.OPEN && f.decision !== FindingDecision.UNSPECIFIED && (
                  <Badge variant="outline" className="h-auto rounded px-1.5 py-0.5 font-mono text-[10px] font-normal">
                    {f.decision === FindingDecision.FIXED
                      ? "fixed"
                      : f.decision === FindingDecision.DEFERRED
                        ? "deferred"
                        : f.decision === FindingDecision.ACCEPTED
                          ? "accepted"
                          : f.decision === FindingDecision.INVALID
                            ? "invalid"
                            : f.decision === FindingDecision.WONT_FIX
                              ? "won't fix"
                              : "dismissed"}
                  </Badge>
                )}
                {onJumpFinding && (
                  <button
                    type="button"
                    onClick={() => onJumpFinding(f.id)}
                    className="ml-auto font-mono text-[10.5px] text-frost hover:underline"
                  >
                    triage finding →
                  </button>
                )}
              </div>
              <Markdown className="mt-1 text-[12px] leading-relaxed text-foreground/90">{f.summary}</Markdown>
            </div>
          </div>
        );
      }

      if (data.kind === "comment") {
        const ev = data.event;
        const lineLabel =
          ev.endLine > ev.startLine ? `L${ev.startLine}–${ev.endLine}` : `L${ev.startLine}`;
        return (
          <div className="my-1.5 px-3 font-sans">
            <div className="rounded-lg border border-primary/30 border-l-3 border-l-primary bg-card px-3 py-2 text-[12.5px] shadow-xs">
              <div className="flex flex-wrap items-center gap-2 text-[11px] text-muted-foreground">
                {ev.by && <StampLine actor st={ev.by} now={now} />}
                <span className="rounded bg-muted px-1.5 py-0.5 font-mono text-[10px] text-muted-foreground">
                  {lineLabel}
                  {ev.lineSide === "deletions" ? " (old)" : ""}
                </span>
              </div>
              <Markdown className="mt-1 leading-relaxed text-foreground">{ev.text}</Markdown>
            </div>
          </div>
        );
      }

      if (data.kind === "pending") {
        const pc = data.comment;
        const lineLabel =
          pc.endLine > pc.startLine ? `L${pc.startLine}–${pc.endLine}` : `L${pc.startLine}`;
        return (
          <div className="my-1.5 px-3 font-sans">
            <PendingCommentCard
              comment={pc}
              lineLabel={`${lineLabel}${pc.lineSide === "deletions" ? " (old)" : ""}`}
              onUpdate={onUpdatePending}
              onDelete={onDeletePending}
            />
          </div>
        );
      }

      const { draft } = data;
      const rangeLabel =
        draft.endLine > draft.startLine
          ? `${base}:${draft.startLine}–${draft.endLine}`
          : `${base}:${draft.startLine}`;
      return (
        <div className="my-1.5 px-3 font-sans">
          <div className="space-y-2 rounded-lg border border-primary/45 bg-card p-3 shadow-sm">
            <div className="flex items-center justify-between gap-2">
              <span className="font-mono text-[11px] text-foreground">
                Comment on <strong className="font-semibold text-primary">{rangeLabel}</strong>
                {draft.side === "deletions" ? " (old)" : ""}
                <span className="ml-2 text-[10px] text-faint">
                  {onAddPending ? "staged until Finish review" : "notify the thread and hotbed poll"}
                </span>
              </span>
              <button
                type="button"
                onClick={() => {
                  setDraftComment(null);
                  setSelectedLines(null);
                }}
                className="rounded p-0.5 text-muted-foreground hover:bg-muted hover:text-foreground"
                title="Cancel comment"
              >
                <X className="size-3.5" />
              </button>
            </div>
            <InlineCommentComposer
              reviewId={reviewId}
              stepIndex={stepIndex}
              hunkId={hunk.id}
              path={hunk.path}
              lineSide={draft.side}
              startLine={draft.startLine}
              endLine={draft.endLine}
              pendingCount={pendingComments.length}
              onAddPending={
                onAddPending
                  ? (text) =>
                      onAddPending({
                        text,
                        walkthroughStep: stepIndex,
                        hunkId: hunk.id,
                        path: hunk.path,
                        lineSide: draft.side,
                        startLine: draft.startLine,
                        endLine: draft.endLine,
                      })
                  : undefined
              }
              autoFocus
              placeholder={`Leave a comment on ${rangeLabel} for the agent…`}
              onCancel={() => {
                setDraftComment(null);
                setSelectedLines(null);
              }}
              onSubmitted={() => {
                setDraftComment(null);
                setSelectedLines(null);
              }}
            />
          </div>
        </div>
      );
    },
    [
      base,
      hunk.id,
      hunk.path,
      now,
      onAddPending,
      onDeletePending,
      onJumpFinding,
      onUpdatePending,
      pendingComments.length,
      reviewId,
      stepIndex,
    ],
  );

  return (
    <article id={`hunk-${hunk.id}`} className="overflow-hidden rounded-xl border border-border bg-card shadow-xs">
      {/* Hunk Header */}
      <header className="flex flex-wrap items-center gap-x-2.5 gap-y-1.5 border-b border-border bg-muted/40 px-3 py-2">
        <button
          type="button"
          onClick={() => setCollapsed((v) => !v)}
          className="inline-flex items-center gap-1.5 text-left hover:text-primary"
          aria-expanded={!collapsed}
        >
          {collapsed ? (
            <ChevronRight className="size-3.5 text-muted-foreground" />
          ) : (
            <ChevronDown className="size-3.5 text-muted-foreground" />
          )}
          <span className="font-mono text-[11.5px]">
            {dir && <span className="text-muted-foreground">{dir}</span>}
            <span className="font-semibold text-foreground">{base}</span>
          </span>
        </button>

        <span className="rounded bg-background/70 px-1.5 py-0.5 font-mono text-[10px] text-faint" title={`Hunk ${hunk.id}`}>
          {hunk.id}
        </span>

        <span className="font-mono text-[10.5px] text-muted-foreground">
          @@ -{hunk.oldStart},{hunk.oldCount} +{hunk.newStart},{hunk.newCount} @@
          {hunk.headerContext ? <span className="ml-1.5 text-faint">{hunk.headerContext}</span> : null}
        </span>

        {slice && (
          <Badge
            variant="outline"
            className="h-auto rounded border-primary/40 bg-ember-wash px-1.5 py-0.5 font-mono text-[10px] font-normal text-primary"
          >
            slice L{slice.lineStart}–{slice.lineEnd}
          </Badge>
        )}

        {showFilterBadge && (
          <Badge
            variant="outline"
            className={`h-auto rounded px-1.5 py-0.5 font-mono text-[10px] font-normal ${FILTER_BADGE_TONE[filterKind]}`}
            title={filterReason || undefined}
          >
            {filterKindLabel(filterKind)}
            {filterReason ? ` · ${filterReason}` : ""}
          </Badge>
        )}

        {collapsed && matchedFindings.length > 0 && (
          <Badge
            variant="outline"
            className="h-auto gap-1 rounded border-critical/40 bg-critical/10 px-1.5 py-0.5 font-mono text-[10px] font-normal text-critical"
          >
            <AlertTriangle className="size-2.5" />
            {matchedFindings.length}
          </Badge>
        )}

        <span className="font-mono text-[10.5px] num">
          {delta.additions > 0 && <span className="text-good-ink">+{delta.additions}</span>}
          {delta.additions > 0 && delta.deletions > 0 && " "}
          {delta.deletions > 0 && <span className="text-critical">-{delta.deletions}</span>}
        </span>

        <div className="flex flex-wrap items-center gap-1.5 sm:ml-auto">
          {otherStepsForFile.length > 0 && onJumpStep && (
            <span className="inline-flex flex-wrap items-center gap-1 font-mono text-[10px] text-faint">
              <span>{stepIndex > 0 ? "also in" : "in"}</span>
              {otherStepsForFile.map((s) => (
                <button
                  key={s.stepIndex}
                  type="button"
                  onClick={() => onJumpStep(s.stepIndex)}
                  title={s.stepTitle}
                  className="rounded border border-border bg-background/70 px-1.5 py-0.5 text-muted-foreground hover:border-primary/50 hover:text-primary"
                >
                  {s.isOther ? "other" : `S${s.stepIndex}`}
                </button>
              ))}
            </span>
          )}

          {hasFolds && (
            <Button
              type="button"
              size="sm"
              variant="outline"
              onClick={() => setShowRaw((v) => !v)}
              className="h-6 gap-1 px-2 font-mono text-[10px]"
              title="Toggle between abridged reading diff and raw hunk"
            >
              <Sparkles className="size-3" />
              {showRaw ? "Abridged" : "Raw hunk"}
            </Button>
          )}

          <Button
            type="button"
            size="sm"
            variant="ghost"
            onClick={() => setCommentOpen((v) => !v)}
            className="h-6 gap-1 px-2 font-mono text-[10px] text-muted-foreground hover:text-foreground"
            title="Add a hunk comment (or hover any line's + button to comment on specific lines)"
          >
            <MessageSquarePlus className="size-3" />
            {totalCommentCount > 0 ? `${totalCommentCount}` : "Comment"}
          </Button>
        </div>
      </header>

      {/* Move links bar (cross-hunk move detection) */}
      {hunk.moves.length > 0 && (
        <div className="flex flex-wrap items-center gap-2 border-b border-border/70 bg-frost-wash/50 px-3 py-1.5 font-mono text-[11px] text-frost">
          <ArrowRightLeft className="size-3.5 shrink-0" />
          {hunk.moves.map((mv, idx) => {
            const peerSteps = hunkSteps?.get(mv.peerHunkId) ?? [];
            const targetStep = peerSteps[0];
            return (
              <span key={idx} className="inline-flex items-center gap-1.5">
                <span>
                  moved {mv.direction} <span className="font-semibold">{mv.peerPath}</span>
                  {mv.peerStartLine > 0 ? `:${mv.peerStartLine}-${mv.peerEndLine}` : ""}
                </span>
                {targetStep && onJumpStep && (
                  <button
                    type="button"
                    onClick={() => onJumpStep(targetStep.stepIndex)}
                    className="rounded border border-frost/40 bg-background/60 px-1.5 py-0.5 text-[10px] hover:bg-frost-wash"
                  >
                    {targetStep.isOther ? "view in Other" : `Step ${targetStep.stepIndex}`}
                  </button>
                )}
              </span>
            );
          })}
        </div>
      )}

      {/* Per-hunk narrative note */}
      {stepHunk?.note && (
        <div className="border-b border-border/70 bg-ember-wash/40 px-3 py-2 text-[12.5px] leading-relaxed text-foreground">
          <Markdown>{stepHunk.note}</Markdown>
        </div>
      )}

      {/* @pierre/diffs interactive diff with built-in gutter commenting & inline annotations */}
      {!collapsed && fileDiff && (
        <div className="pierre-diff-host bg-background/40">
          <FileDiff<DiffAnnotationData>
            fileDiff={fileDiff}
            options={diffOptions}
            selectedLines={selectedLines}
            lineAnnotations={lineAnnotations}
            renderAnnotation={renderAnnotation}
          />
        </div>
      )}

      {/* Hunk-level Comments & Composer (for comments not anchored to a specific line) */}
      {(hunkComments.length > 0 || pendingHunk.length > 0 || commentOpen) && (
        <div className="space-y-2.5 border-t border-border bg-muted/25 px-3 py-2.5">
          {hunkComments.length > 0 && (
            <ol className="space-y-2 border-l-2 border-primary/40 pl-3">
              {hunkComments.map((ev) => (
                <li key={String(ev.seq)} className="space-y-0.5 text-[12px]">
                  {ev.by && (
                    <div className="text-[10.5px] text-muted-foreground">
                      <StampLine actor st={ev.by} now={now} />
                    </div>
                  )}
                  <Markdown className="leading-relaxed text-foreground">{ev.text}</Markdown>
                </li>
              ))}
            </ol>
          )}
          {pendingHunk.length > 0 && (
            <div className="space-y-2">
              {pendingHunk.map((pc) => (
                <PendingCommentCard
                  key={pc.id}
                  comment={pc}
                  onUpdate={onUpdatePending}
                  onDelete={onDeletePending}
                />
              ))}
            </div>
          )}
          {commentOpen && (
            <InlineCommentComposer
              reviewId={reviewId}
              stepIndex={stepIndex}
              hunkId={hunk.id}
              path={hunk.path}
              pendingCount={pendingComments.length}
              onAddPending={
                onAddPending
                  ? (text) =>
                      onAddPending({
                        text,
                        walkthroughStep: stepIndex,
                        hunkId: hunk.id,
                        path: hunk.path,
                        lineSide: "",
                        startLine: 0,
                        endLine: 0,
                      })
                  : undefined
              }
              placeholder={`Comment on ${base} (${hunk.id}) for the agent…`}
              onCancel={() => setCommentOpen(false)}
              onSubmitted={() => setCommentOpen(false)}
            />
          )}
        </div>
      )}
    </article>
  );
}

export function PendingCommentCard({
  comment,
  lineLabel,
  onUpdate,
  onDelete,
}: {
  comment: PendingReviewComment;
  lineLabel?: string;
  onUpdate?: (id: string, text: string) => void;
  onDelete?: (id: string) => void;
}) {
  const [editing, setEditing] = useState(false);
  const [draft, setDraft] = useState(comment.text);

  const saveEdit = () => {
    const trimmed = draft.trim();
    if (!trimmed) return;
    onUpdate?.(comment.id, trimmed);
    setEditing(false);
  };

  return (
    <div className="rounded-lg border border-warning/45 border-l-3 border-l-warning bg-warning/5 px-3 py-2 text-[12.5px] shadow-xs">
      <div className="flex flex-wrap items-center justify-between gap-2 text-[11px]">
        <div className="flex flex-wrap items-center gap-1.5">
          <Badge
            variant="outline"
            className="h-auto rounded border-warning/50 bg-warning/15 px-1.5 py-0.5 font-mono text-[10px] font-medium text-warning-ink"
          >
            Pending
          </Badge>
          {lineLabel && (
            <span className="rounded bg-muted px-1.5 py-0.5 font-mono text-[10px] text-muted-foreground">
              {lineLabel}
            </span>
          )}
          <span className="font-mono text-[10px] text-faint">not sent until Finish review</span>
        </div>
        {!editing && (
          <div className="flex items-center gap-1">
            {onUpdate && (
              <button
                type="button"
                onClick={() => {
                  setDraft(comment.text);
                  setEditing(true);
                }}
                className="rounded p-1 text-muted-foreground hover:bg-muted hover:text-foreground"
                title="Edit pending comment"
              >
                <Pencil className="size-3" />
              </button>
            )}
            {onDelete && (
              <button
                type="button"
                onClick={() => onDelete(comment.id)}
                className="rounded p-1 text-muted-foreground hover:bg-muted hover:text-critical"
                title="Remove pending comment"
              >
                <Trash2 className="size-3" />
              </button>
            )}
          </div>
        )}
      </div>
      {editing ? (
        <div className="mt-2 space-y-1.5">
          <Textarea
            rows={2}
            autoFocus
            value={draft}
            onChange={(e) => setDraft(e.target.value)}
            onKeyDown={(e) => {
              if ((e.metaKey || e.ctrlKey) && e.key === "Enter" && draft.trim() !== "") {
                e.preventDefault();
                saveEdit();
              } else if (e.key === "Escape") {
                setEditing(false);
              }
            }}
            className="min-h-14 bg-background/90 text-[12px]"
          />
          <div className="flex items-center gap-2">
            <Button type="button" size="sm" disabled={draft.trim() === ""} onClick={saveEdit} className="h-7 text-[11px]">
              Save
            </Button>
            <Button type="button" size="sm" variant="ghost" onClick={() => setEditing(false)} className="h-7 text-[11px]">
              Cancel
            </Button>
          </div>
        </div>
      ) : (
        <Markdown className="mt-1 leading-relaxed text-foreground">{comment.text}</Markdown>
      )}
    </div>
  );
}

export function InlineCommentComposer({
  reviewId,
  stepIndex,
  hunkId,
  path = "",
  lineSide = "",
  startLine = 0,
  endLine = 0,
  pendingCount = 0,
  onAddPending,
  autoFocus = false,
  placeholder,
  onCancel,
  onSubmitted,
}: {
  reviewId: number;
  stepIndex: number;
  hunkId: string;
  path?: string;
  lineSide?: "additions" | "deletions" | "";
  startLine?: number;
  endLine?: number;
  pendingCount?: number;
  onAddPending?: (text: string) => void;
  autoFocus?: boolean;
  placeholder: string;
  onCancel?: () => void;
  onSubmitted?: () => void;
}) {
  const qc = useQueryClient();
  const [text, setText] = useState("");
  const sendDraft = useReviewSubmission();
  const send = useMutation({
    mutationFn: () =>
      sendDraft({
        reviewId,
        findingId: 0,
        quick: QuickResponse.UNSPECIFIED,
        text,
        actorKind: ActorKind.USER,
        walkthroughStep: stepIndex,
        hunkId,
        path,
        lineSide,
        startLine,
        endLine,
      }, (request) => clients.reviews.respond(request)),
    onSuccess: () => {
      setText("");
      onSubmitted?.();
    },
    onSettled: () =>
      Promise.all([
        qc.invalidateQueries({ queryKey: ["review", reviewId] }),
        qc.invalidateQueries({ queryKey: ["reviews"] }),
      ]),
  });

  const handlePrimary = () => {
    const trimmed = text.trim();
    if (!trimmed) return;
    if (onAddPending) {
      onAddPending(trimmed);
      setText("");
      onSubmitted?.();
      return;
    }
    if (!send.isPending) send.mutate();
  };

  return (
    <div className="space-y-1.5">
      <Textarea
        rows={2}
        autoFocus={autoFocus}
        value={text}
        onChange={(e) => setText(e.target.value)}
        onKeyDown={(e) => {
          if ((e.metaKey || e.ctrlKey) && e.key === "Enter" && text.trim() !== "") {
            e.preventDefault();
            handlePrimary();
          }
        }}
        placeholder={placeholder}
        className="min-h-14 bg-background/80 text-[12px] placeholder:text-faint"
      />
      <div className="flex flex-wrap items-center gap-2">
        <Button
          type="button"
          size="sm"
          disabled={text.trim() === "" || send.isPending}
          onClick={handlePrimary}
          className="h-7 text-[11.5px]"
        >
          {onAddPending
            ? pendingCount > 0
              ? "Add review comment"
              : "Start a review"
            : send.isPending
              ? "Sending…"
              : "Send comment"}
        </Button>
        {onAddPending && (
          <Button
            type="button"
            size="sm"
            variant="outline"
            disabled={text.trim() === "" || send.isPending}
            onClick={() => send.mutate()}
            className="h-7 text-[11.5px]"
            title="Send as a standalone comment and notify the agent"
          >
            {send.isPending ? "Posting…" : "Post single comment"}
          </Button>
        )}
        {onCancel && (
          <Button type="button" size="sm" variant="ghost" onClick={onCancel} className="h-7 text-[11.5px]">
            Cancel
          </Button>
        )}
        <span className="hidden font-mono text-[10px] text-faint sm:inline">
          ⌘↵ {onAddPending ? "to add" : "to send"}
        </span>
        {send.error && <span className="font-mono text-[11px] text-critical">{String(send.error)}</span>}
      </div>
    </div>
  );
}
