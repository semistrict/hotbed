import { useMutation, useQueryClient } from "@tanstack/react-query";
import {
  AlertTriangle,
  ArrowRightLeft,
  ChevronDown,
  ChevronRight,
  ChevronsUpDown,
  MessageSquarePlus,
  Sparkles,
} from "lucide-react";
import { useMemo, useState, type CSSProperties } from "react";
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
import type { Token } from "../lib/highlight";
import {
  applyHunkFolds,
  filterKindLabel,
  findingsForHunk,
  parseHunkRows,
  splitPath,
  stepHunkDelta,
  walkthroughComments,
  type FileStepRef,
} from "../lib/walkthrough";
import { useHighlighter } from "./CodeLines";
import { Markdown } from "./Markdown";
import { StampLine } from "./StampLine";

function tokenStyle(color?: string, fontStyle = 0): CSSProperties {
  return {
    ...(color ? { color } : {}),
    ...(fontStyle & 1 ? { fontStyle: "italic" } : {}),
    ...(fontStyle & 2 ? { fontWeight: 600 } : {}),
    ...(fontStyle & 4 ? { textDecoration: "underline" } : {}),
  };
}

const FILTER_BADGE_TONE: Record<DiffFilterKind, string> = {
  [DiffFilterKind.UNSPECIFIED]: "border-border text-muted-foreground",
  [DiffFilterKind.ESSENTIAL]: "border-primary/40 bg-ember-wash text-primary",
  [DiffFilterKind.IMPORTS]: "border-border text-muted-foreground bg-muted/40",
  [DiffFilterKind.GENERATED]: "border-border text-faint bg-muted/40",
  [DiffFilterKind.MOVED]: "border-frost/40 text-frost bg-frost-wash",
  [DiffFilterKind.BOILERPLATE]: "border-warning/40 text-warning-ink bg-warning/10",
};

const SEVERITY_BORDER: Record<FindingSeverity, string> = {
  [FindingSeverity.UNSPECIFIED]: "border-border",
  [FindingSeverity.IMPORTANT]: "border-critical/60 bg-critical/5",
  [FindingSeverity.PRE_EXISTING]: "border-warning/60 bg-warning/5",
  [FindingSeverity.NIT]: "border-border bg-muted/30",
};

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
  now: number;
  /** Start collapsed (used for noisy generated/imports hunks inside Other changes). */
  defaultCollapsed?: boolean;
  onJumpStep?: (stepIndex: number) => void;
  onJumpFinding?: (findingId: number) => void;
}

export function DiffHunkView({
  reviewId,
  hunk,
  language,
  stepHunk,
  stepIndex = 0,
  fileSteps = [],
  hunkSteps,
  findings,
  events,
  now,
  defaultCollapsed = false,
  onJumpStep,
  onJumpFinding,
}: DiffHunkViewProps) {
  const highlighter = useHighlighter();
  const [collapsed, setCollapsed] = useState(defaultCollapsed);
  const [showRaw, setShowRaw] = useState(false);
  const [expandedFolds, setExpandedFolds] = useState<ReadonlySet<string>>(() => new Set());
  const [commentOpen, setCommentOpen] = useState(false);

  const slice =
    stepHunk && (stepHunk.lineStart > 0 || stepHunk.lineEnd > 0)
      ? { lineStart: stepHunk.lineStart, lineEnd: stepHunk.lineEnd }
      : undefined;

  const rows = useMemo(() => parseHunkRows(hunk, slice), [hunk, slice?.lineStart, slice?.lineEnd]);
  const folds = stepHunk?.folds ?? [];
  const items = useMemo(
    () => applyHunkFolds(rows, folds, expandedFolds, showRaw),
    [rows, folds, expandedFolds, showRaw],
  );

  const highlightedBySliceIndex = useMemo(() => {
    const map = new Map<number, readonly Token[]>();
    if (rows.length === 0) return map;
    const joined = rows.map((r) => r.text).join("\n");
    const tokenized = highlighter ? highlighter.highlightLines(joined, language) : null;
    for (let i = 0; i < rows.length; i++) {
      const r = rows[i]!;
      map.set(r.sliceIndex, tokenized?.[i] ?? [{ content: r.text }]);
    }
    return map;
  }, [highlighter, rows, language]);

  const delta = useMemo(
    () => (stepHunk ? stepHunkDelta(stepHunk, hunk) : { additions: hunk.additions, deletions: hunk.deletions }),
    [stepHunk, hunk],
  );

  const matchedFindings = useMemo(
    () => findingsForHunk(findings, hunk, slice),
    [findings, hunk, slice?.lineStart, slice?.lineEnd],
  );

  const hunkComments = useMemo(
    () => walkthroughComments(events, stepIndex, hunk.id),
    [events, stepIndex, hunk.id],
  );

  const { dir, base } = splitPath(hunk.path);
  const otherStepsForFile = fileSteps.filter((s) => s.stepIndex !== stepIndex);
  const filterKind =
    stepHunk && stepHunk.filterKind !== DiffFilterKind.UNSPECIFIED ? stepHunk.filterKind : hunk.filterKind;
  const filterReason = stepHunk?.filterReason || hunk.filterReason;
  const showFilterBadge = filterKind !== DiffFilterKind.UNSPECIFIED && filterKind !== DiffFilterKind.ESSENTIAL;
  const hasFolds = folds.length > 0;

  return (
    <article
      id={`hunk-${hunk.id}`}
      className="overflow-hidden rounded-xl border border-border bg-card shadow-xs"
    >
      {/* Hunk Header */}
      <header className="flex flex-wrap items-center gap-x-2.5 gap-y-1.5 border-b border-border bg-muted/40 px-3 py-2">
        <button
          type="button"
          onClick={() => setCollapsed((v) => !v)}
          className="inline-flex items-center gap-1.5 text-left hover:text-primary"
          aria-expanded={!collapsed}
        >
          {collapsed ? <ChevronRight className="size-3.5 text-muted-foreground" /> : <ChevronDown className="size-3.5 text-muted-foreground" />}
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
          <Badge variant="outline" className="h-auto rounded px-1.5 py-0.5 font-mono text-[10px] font-normal text-primary border-primary/40 bg-ember-wash">
            slice L{slice.lineStart}–{slice.lineEnd}
          </Badge>
        )}

        {showFilterBadge && (
          <Badge variant="outline" className={`h-auto rounded px-1.5 py-0.5 font-mono text-[10px] font-normal ${FILTER_BADGE_TONE[filterKind]}`} title={filterReason || undefined}>
            {filterKindLabel(filterKind)}
            {filterReason ? ` · ${filterReason}` : ""}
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
              title="Toggle between meat.dev abridged reading diff and raw hunk"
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
            title="Comment on this hunk"
          >
            <MessageSquarePlus className="size-3" />
            {hunkComments.length > 0 ? `${hunkComments.length}` : "Comment"}
          </Button>
        </div>
      </header>

      {/* Move links bar (Devin Review / meat.dev move detection) */}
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

      {/* Unified diff lines */}
      {!collapsed && (
        <div className="overflow-x-auto bg-background/50">
          <table className="w-full border-collapse font-mono text-[11.5px] leading-[1.6]">
            <tbody>
              {items.map((item) => {
                if (item.type === "fold") {
                  return (
                    <tr key={`fold-${item.key}`} className="border-y border-border/60 bg-muted/45 hover:bg-muted/75">
                      <td colSpan={4} className="p-0">
                        <button
                          type="button"
                          onClick={() =>
                            setExpandedFolds((prev) => {
                              const next = new Set(prev);
                              next.add(item.key);
                              return next;
                            })
                          }
                          className="flex w-full items-center gap-2 px-3 py-1.5 text-left font-mono text-[11px] text-muted-foreground hover:text-foreground"
                        >
                          <ChevronsUpDown className="size-3.5 shrink-0 text-primary" />
                          <span>
                            ⋯ {item.rows.length} line{item.rows.length === 1 ? "" : "s"} abridged
                            {item.reason ? ` — ${item.reason}` : ""}
                          </span>
                          <span className="ml-auto text-[10px] text-faint">
                            {item.additions > 0 && <span className="text-good-ink">+{item.additions}</span>}
                            {item.additions > 0 && item.deletions > 0 && " "}
                            {item.deletions > 0 && <span className="text-critical">-{item.deletions}</span>}
                            {" · click to expand"}
                          </span>
                        </button>
                      </td>
                    </tr>
                  );
                }

                const { row } = item;
                const tokens = highlightedBySliceIndex.get(row.sliceIndex) ?? [{ content: row.text }];
                const rowClass =
                  row.kind === "add"
                    ? "bg-good/10"
                    : row.kind === "del"
                      ? "bg-critical/10"
                      : row.kind === "meta"
                        ? "bg-muted/30 text-faint italic"
                        : "";
                const gutterBorder =
                  row.kind === "add"
                    ? "border-l-2 border-good/70"
                    : row.kind === "del"
                      ? "border-l-2 border-critical/70"
                      : "border-l-2 border-transparent";
                const marker = row.kind === "add" ? "+" : row.kind === "del" ? "-" : row.kind === "meta" ? "" : " ";
                const markerClass =
                  row.kind === "add"
                    ? "text-good-ink font-semibold"
                    : row.kind === "del"
                      ? "text-critical font-semibold"
                      : "text-faint";

                return (
                  <tr key={row.bodyIndex} className={rowClass}>
                    <td className={`w-10 shrink-0 px-2 text-right text-[10px] text-faint select-none num ${gutterBorder}`}>
                      {row.oldLine ?? ""}
                    </td>
                    <td className="w-10 shrink-0 border-r border-border/50 px-2 text-right text-[10px] text-faint select-none num">
                      {row.newLine ?? ""}
                    </td>
                    <td className={`w-5 shrink-0 px-1.5 text-center select-none ${markerClass}`}>{marker}</td>
                    <td className="pr-3 whitespace-pre">
                      {tokens.length === 0 || (tokens.length === 1 && tokens[0]!.content === "")
                        ? " "
                        : tokens.map((t, i) => (
                            <span key={i} style={tokenStyle(t.color, t.fontStyle)}>
                              {t.content}
                            </span>
                          ))}
                    </td>
                  </tr>
                );
              })}
            </tbody>
          </table>
        </div>
      )}

      {/* Inline Findings anchored to this hunk (Bug Catcher integration) */}
      {matchedFindings.length > 0 && (
        <div className="space-y-2 border-t border-border bg-muted/20 p-3">
          {matchedFindings.map((f) => (
            <div
              key={f.id}
              className={`rounded-lg border-l-3 border border-border/70 px-3 py-2 text-[12.5px] ${SEVERITY_BORDER[f.severity]}`}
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
          ))}
        </div>
      )}

      {/* Inline Hunk Comments & Composer */}
      {(hunkComments.length > 0 || commentOpen) && (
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
          {commentOpen && (
            <InlineCommentComposer
              reviewId={reviewId}
              stepIndex={stepIndex}
              hunkId={hunk.id}
              placeholder={`Comment on ${base} (${hunk.id}) for the agent…`}
              onSubmitted={() => setCommentOpen(false)}
            />
          )}
        </div>
      )}
    </article>
  );
}

export function InlineCommentComposer({
  reviewId,
  stepIndex,
  hunkId,
  placeholder,
  onSubmitted,
}: {
  reviewId: number;
  stepIndex: number;
  hunkId: string;
  placeholder: string;
  onSubmitted?: () => void;
}) {
  const qc = useQueryClient();
  const [text, setText] = useState("");
  const send = useMutation({
    mutationFn: () =>
      clients.reviews.respond({
        reviewId,
        findingId: 0,
        quick: QuickResponse.UNSPECIFIED,
        text,
        actorKind: ActorKind.USER,
        walkthroughStep: stepIndex,
        hunkId,
      }),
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

  return (
    <div className="space-y-1.5">
      <Textarea
        rows={2}
        value={text}
        onChange={(e) => setText(e.target.value)}
        placeholder={placeholder}
        className="min-h-14 bg-background/80 text-[12px] placeholder:text-faint"
      />
      <div className="flex items-center gap-2">
        <Button
          type="button"
          size="sm"
          disabled={text.trim() === "" || send.isPending}
          onClick={() => send.mutate()}
          className="h-7 text-[11.5px]"
        >
          {send.isPending ? "Sending…" : "Send comment"}
        </Button>
        {send.error && <span className="font-mono text-[11px] text-critical">{String(send.error)}</span>}
      </div>
    </div>
  );
}
