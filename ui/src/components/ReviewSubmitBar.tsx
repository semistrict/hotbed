import { useReviewSubmission } from "../lib/reviewSubmission";
import { useMutation, useQueryClient } from "@tanstack/react-query";
import {
  CheckCircle2,
  ExternalLink,
  MessageSquare,
  Send,
  Trash2,
  X,
  XCircle,
} from "lucide-react";
import { useEffect, useState } from "react";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Textarea } from "@/components/ui/textarea";
import {
  ActorKind,
  QuickResponse,
  ReviewVerdict,
  clients,
  type Review,
  type ReviewBatch,
} from "../api";
import { formatPendingAnchor, type PendingReviewComment } from "../lib/pendingReview";
import { T3ThreadTag } from "./T3ThreadTag";

const VERDICT_OPTIONS: readonly {
  readonly value: ReviewVerdict;
  readonly label: string;
  readonly description: string;
  readonly activeClass: string;
  readonly icon: "comment" | "changes" | "approve";
}[] = [
  {
    value: ReviewVerdict.COMMENT,
    label: "Comment",
    description: "General feedback without explicit approval",
    activeClass: "border-primary/50 bg-ember-wash text-primary",
    icon: "comment",
  },
  {
    value: ReviewVerdict.REQUEST_CHANGES,
    label: "Request changes",
    description: "Ask the agent to address these comments",
    activeClass: "border-critical/50 bg-critical/10 text-critical",
    icon: "changes",
  },
  {
    value: ReviewVerdict.APPROVE,
    label: "Approve",
    description: "Looks good to land",
    activeClass: "border-good/50 bg-good/10 text-good-ink",
    icon: "approve",
  },
];

export function FinishReviewButton({
  pendingCount,
  onClick,
}: {
  pendingCount: number;
  onClick: () => void;
}) {
  return (
    <Button
      type="button"
      size="sm"
      variant={pendingCount > 0 ? "default" : "outline"}
      onClick={onClick}
      className="h-9 gap-2 rounded-xl px-3.5 font-mono text-[11.5px] shadow-xs"
    >
      <Send className="size-3.5" />
      <span>Finish review</span>
      {pendingCount > 0 && (
        <span className="inline-flex min-w-5 items-center justify-center rounded-full bg-background/20 px-1.5 py-0.5 text-[10.5px] font-semibold num">
          {pendingCount}
        </span>
      )}
    </Button>
  );
}

export function PendingReviewDock({
  pendingCount,
  onOpenFinish,
}: {
  pendingCount: number;
  onOpenFinish: () => void;
}) {
  if (pendingCount <= 0) return null;
  return (
    <div className="pointer-events-none fixed inset-x-0 bottom-4 z-40 flex justify-center px-4">
      <div className="pointer-events-auto flex items-center gap-3 rounded-full border border-primary/40 bg-card/95 py-2 pr-2 pl-4 shadow-lg backdrop-blur-md">
        <span className="inline-flex items-center gap-2 font-mono text-[12px] text-foreground">
          <span className="size-2 animate-pulse rounded-full bg-primary" />
          <strong className="font-semibold num">{pendingCount}</strong> pending{" "}
          {pendingCount === 1 ? "comment" : "comments"}
        </span>
        <Button
          type="button"
          size="sm"
          onClick={onOpenFinish}
          className="h-8 gap-1.5 rounded-full px-3.5 font-mono text-[11.5px]"
        >
          <Send className="size-3.5" />
          Finish review
        </Button>
      </div>
    </div>
  );
}

export function SubmittedReviewBanner({
  batch,
  onDismiss,
}: {
  batch: ReviewBatch;
  onDismiss: () => void;
}) {
  const verdictText =
    batch.verdict === ReviewVerdict.APPROVE
      ? "Approved"
      : batch.verdict === ReviewVerdict.REQUEST_CHANGES
        ? "Requested changes"
        : "Submitted review";
  return (
    <div className="flex flex-wrap items-center justify-between gap-2 rounded-xl border border-good/40 bg-good/10 px-4 py-2.5 text-[12.5px] text-good-ink">
      <div className="flex flex-wrap items-center gap-2">
        <CheckCircle2 className="size-4 shrink-0" />
        <span className="font-medium">
          {verdictText}
          {batch.comments.length > 0
            ? ` with ${batch.comments.length} inline comment${batch.comments.length === 1 ? "" : "s"}`
            : ""}
          .
        </span>
        <span className="font-mono text-[11px] opacity-85">
          {batch.t3codeThreadId
            ? "Recorded for thread delivery and hotbed poll."
            : "Delivered to hotbed poll."}
        </span>
      </div>
      <button
        type="button"
        onClick={onDismiss}
        className="rounded p-1 hover:bg-good/15"
        aria-label="Dismiss notification"
      >
        <X className="size-3.5" />
      </button>
    </div>
  );
}

export function FinishReviewDialog({
  review,
  open,
  pendingComments,
  onClose,
  onRemovePending,
  onDiscardAll,
  onJumpToComment,
  onSubmitted,
}: {
  review: Review;
  open: boolean;
  pendingComments: readonly PendingReviewComment[];
  onClose: () => void;
  onRemovePending: (id: string) => void;
  onDiscardAll: () => void;
  onJumpToComment: (comment: PendingReviewComment) => void;
  onSubmitted: (batch: ReviewBatch) => void;
}) {
  const qc = useQueryClient();
  const [body, setBody] = useState("");
  const [verdict, setVerdict] = useState<ReviewVerdict>(ReviewVerdict.COMMENT);

  useEffect(() => {
    if (!open) return;
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key === "Escape") onClose();
    };
    window.addEventListener("keydown", onKeyDown);
    return () => window.removeEventListener("keydown", onKeyDown);
  }, [open, onClose]);

  const sendDraft = useReviewSubmission();
  const submit = useMutation({
    mutationFn: () =>
      sendDraft({
        reviewId: review.id,
        verdict,
        body: body.trim(),
        actorKind: ActorKind.USER,
        comments: pendingComments.map((c) => ({
          findingId: 0,
          quick: QuickResponse.UNSPECIFIED,
          text: c.text,
          walkthroughStep: c.walkthroughStep,
          hunkId: c.hunkId,
          path: c.path,
          lineSide: c.lineSide,
          startLine: c.startLine,
          endLine: c.endLine,
        })),
      }, (request) => clients.reviews.submitReviewComments(request)),
    onSuccess: (batch) => {
      setBody("");
      setVerdict(ReviewVerdict.COMMENT);
      onSubmitted(batch);
      onClose();
    },
    onSettled: () =>
      Promise.all([
        qc.invalidateQueries({ queryKey: ["review", review.id] }),
        qc.invalidateQueries({ queryKey: ["reviews"] }),
      ]),
  });

  if (!open) return null;

  const canSubmit =
    !submit.isPending &&
    (body.trim() !== "" || pendingComments.length > 0 || verdict !== ReviewVerdict.COMMENT);

  const owningThreadId =
    review.requested?.t3codeThreadId || review.implementer?.t3codeThreadId || "";

  return (
    <div
      className="fixed inset-0 z-50 flex items-center justify-center bg-black/55 p-4 backdrop-blur-xs"
      role="dialog"
      aria-modal="true"
      aria-labelledby="finish-review-title"
      onClick={(e) => {
        if (e.target === e.currentTarget) onClose();
      }}
    >
      <div className="flex max-h-[88vh] w-full max-w-xl flex-col overflow-hidden rounded-2xl border border-border bg-card shadow-2xl">
        {/* Header */}
        <header className="flex items-start justify-between gap-3 border-b border-border px-5 py-4">
          <div className="space-y-1">
            <h2 id="finish-review-title" className="display text-[19px] font-semibold text-foreground">
              Finish your review
            </h2>
            <div className="flex flex-wrap items-center gap-2 font-mono text-[11px] text-muted-foreground">
              <span>Review #{review.id}</span>
              <span>·</span>
              {owningThreadId ? (
                <span className="inline-flex items-center gap-1.5">
                  <span>Notify thread</span>
                  <T3ThreadTag id={owningThreadId} />
                  <span>&amp; hotbed poll</span>
                </span>
              ) : (
                <span>Delivered via hotbed poll</span>
              )}
            </div>
          </div>
          <button
            type="button"
            onClick={onClose}
            className="rounded-lg p-1.5 text-muted-foreground hover:bg-muted hover:text-foreground"
            aria-label="Close review dialog"
          >
            <X className="size-4" />
          </button>
        </header>

        {/* Body */}
        <div className="flex-1 space-y-4 overflow-y-auto px-5 py-4">
          {/* Pending inline comments preview */}
          <div className="space-y-2">
            <div className="flex items-center justify-between gap-2">
              <span className="eyebrow">
                Pending comments ({pendingComments.length})
              </span>
              {pendingComments.length > 0 && (
                <button
                  type="button"
                  onClick={onDiscardAll}
                  className="font-mono text-[10.5px] text-muted-foreground hover:text-critical"
                >
                  Discard all
                </button>
              )}
            </div>
            {pendingComments.length === 0 ? (
              <div className="rounded-lg border border-dashed border-border bg-muted/20 px-3 py-2.5 text-[12px] text-muted-foreground">
                No inline comments staged yet. Hover any diff line and click{" "}
                <strong className="font-mono text-foreground">+</strong> to add comments to this review,
                or submit an overall review comment below.
              </div>
            ) : (
              <ul className="max-h-52 space-y-1.5 overflow-y-auto pr-1">
                {pendingComments.map((c) => (
                  <li
                    key={c.id}
                    className="flex items-start justify-between gap-2 rounded-lg border border-border/80 bg-background/60 px-3 py-2 text-[12px]"
                  >
                    <div className="min-w-0 flex-1 space-y-0.5">
                      <div className="flex flex-wrap items-center gap-1.5">
                        <Badge
                          variant="outline"
                          className="h-auto rounded border-primary/40 bg-ember-wash px-1.5 py-0.5 font-mono text-[10px] font-normal text-primary"
                        >
                          {formatPendingAnchor(c)}
                        </Badge>
                        {c.walkthroughStep > 0 && c.path && (
                          <span className="font-mono text-[10px] text-faint">
                            step {c.walkthroughStep}
                          </span>
                        )}
                      </div>
                      <p className="line-clamp-2 whitespace-pre-wrap text-[12px] text-foreground/90">
                        {c.text}
                      </p>
                    </div>
                    <div className="flex shrink-0 items-center gap-1">
                      <button
                        type="button"
                        onClick={() => {
                          onClose();
                          onJumpToComment(c);
                        }}
                        className="rounded p-1 text-muted-foreground hover:bg-muted hover:text-foreground"
                        title="Jump to comment"
                      >
                        <ExternalLink className="size-3.5" />
                      </button>
                      <button
                        type="button"
                        onClick={() => onRemovePending(c.id)}
                        className="rounded p-1 text-muted-foreground hover:bg-muted hover:text-critical"
                        title="Remove pending comment"
                      >
                        <Trash2 className="size-3.5" />
                      </button>
                    </div>
                  </li>
                ))}
              </ul>
            )}
          </div>

          {/* Overall review comment */}
          <div className="space-y-1.5">
            <label htmlFor="finish-review-body" className="eyebrow block">
              Overall comment
            </label>
            <Textarea
              id="finish-review-body"
              rows={3}
              autoFocus
              value={body}
              onChange={(e) => setBody(e.target.value)}
              onKeyDown={(e) => {
                if ((e.metaKey || e.ctrlKey) && e.key === "Enter" && canSubmit) {
                  e.preventDefault();
                  submit.mutate();
                }
              }}
              placeholder={
                pendingComments.length > 0
                  ? "Optional summary comment tying your inline comments together…"
                  : "Leave an overall review comment for the agent…"
              }
              className="min-h-20 bg-background/80 text-[12.5px] placeholder:text-faint"
            />
          </div>

          {/* Verdict selector */}
          <div className="space-y-1.5">
            <span className="eyebrow block">Review decision</span>
            <div className="grid gap-2 sm:grid-cols-3">
              {VERDICT_OPTIONS.map((opt) => {
                const active = verdict === opt.value;
                return (
                  <button
                    key={opt.value}
                    type="button"
                    onClick={() => setVerdict(opt.value)}
                    aria-pressed={active}
                    className={`flex flex-col items-start gap-1 rounded-xl border p-2.5 text-left transition-colors ${
                      active
                        ? opt.activeClass
                        : "border-border bg-background/50 text-muted-foreground hover:border-border-strong hover:text-foreground"
                    }`}
                  >
                    <span className="inline-flex items-center gap-1.5 text-[12px] font-semibold">
                      {opt.icon === "comment" ? (
                        <MessageSquare className="size-3.5" />
                      ) : opt.icon === "changes" ? (
                        <XCircle className="size-3.5" />
                      ) : (
                        <CheckCircle2 className="size-3.5" />
                      )}
                      {opt.label}
                    </span>
                    <span className="text-[10.5px] leading-snug opacity-80">{opt.description}</span>
                  </button>
                );
              })}
            </div>
          </div>

          {submit.error && (
            <div className="rounded-lg border border-critical/40 bg-critical/10 px-3 py-2 font-mono text-[11.5px] text-critical">
              {String(submit.error)}
            </div>
          )}
        </div>

        {/* Footer */}
        <footer className="flex flex-wrap items-center justify-between gap-2 border-t border-border bg-muted/25 px-5 py-3">
          <span className="font-mono text-[10.5px] text-faint">
            ⌘↵ to submit · wakes agent thread immediately
          </span>
          <div className="flex items-center gap-2">
            <Button type="button" size="sm" variant="ghost" onClick={onClose}>
              Cancel
            </Button>
            <Button
              type="button"
              size="sm"
              disabled={!canSubmit}
              onClick={() => submit.mutate()}
              className="gap-1.5"
            >
              <Send className="size-3.5" />
              {submit.isPending
                ? "Submitting…"
                : pendingComments.length > 0
                  ? `Submit review (${pendingComments.length})`
                  : "Submit review"}
            </Button>
          </div>
        </footer>
      </div>
    </div>
  );
}
