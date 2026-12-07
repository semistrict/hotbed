import {
  FindingDecision,
  FindingSeverity,
  QuickResponse,
  ReviewState,
  type Finding,
  type Location,
  type Review,
  type Reviewer,
  type ReviewEvent,
} from "../api";
import { shortSha } from "./format";

export const SEVERITIES: { severity: FindingSeverity; label: string; hint: string }[] = [
  { severity: FindingSeverity.IMPORTANT, label: "Important", hint: "bugs the change adds or makes worse" },
  { severity: FindingSeverity.PRE_EXISTING, label: "Pre-existing", hint: "bugs outside the diff that were already there" },
  { severity: FindingSeverity.NIT, label: "Nits", hint: "minor issues" },
];

/** The findings under each severity that has any, worst first; undecided ones first within each. */
export function bySeverity(findings: Finding[]): { severity: FindingSeverity; findings: Finding[] }[] {
  return SEVERITIES.map(({ severity }) => ({
    severity,
    findings: findings
      .filter((f) => (f.severity === FindingSeverity.UNSPECIFIED ? FindingSeverity.NIT : f.severity) === severity)
      .sort(
        (a, b) =>
          Number(a.decision !== FindingDecision.OPEN && a.decision !== FindingDecision.UNSPECIFIED) -
            Number(b.decision !== FindingDecision.OPEN && b.decision !== FindingDecision.UNSPECIFIED) || a.id - b.id,
      ),
  })).filter((g) => g.findings.length > 0);
}

/** The responses to a finding, or to the review as a whole (0 / null), oldest first. */
export function thread(events: ReviewEvent[], findingId: number | null): ReviewEvent[] {
  const target = findingId ?? 0;
  return events.filter((e) => e.what === "responded" && e.findingId === target);
}

/** An excerpt's lines, numbered from the location's first line when it has one. */
export function numbered(l: Location): { n: number | null; text: string }[] {
  if (l.excerpt === "") return [];
  return l.excerpt
    .replace(/\n$/, "")
    .split("\n")
    .map((text, i) => ({ n: l.startLine > 0 ? l.startLine + i : null, text }));
}

/** Where a location points: path, path:12, path:12-18. */
export function where(l: Location): string {
  if (l.startLine === 0) return l.path;
  return l.endLine > l.startLine ? `${l.path}:${l.startLine}-${l.endLine}` : `${l.path}:${l.startLine}`;
}

/** A commit's page on its forge, when the repo (a canonical remote) is on GitHub; null otherwise. */
export function commitUrl(repo: string | null | undefined, commit: string): string | null {
  return repo?.startsWith("github.com/") ? `https://${repo}/commit/${commit}` : null;
}

/** Whether a finding is handled: fixed, or deferred and already filed as a board issue. */
export function handled(f: Finding): boolean {
  return f.decision === FindingDecision.FIXED || (f.decision === FindingDecision.DEFERRED && f.boardTaskId > 0n);
}

/** The version reviewed in a line: 8d708783..6cb0ca1f, or 6cb0ca1f for the whole tree. */
export function versionLine(r: Review): string {
  return r.base ? `${shortSha(r.base)}..${shortSha(r.head)}` : `${shortSha(r.head)} (whole tree)`;
}

export function ended(st: ReviewState): boolean {
  return st === ReviewState.DONE || st === ReviewState.FAILED || st === ReviewState.CANCELLED || st === ReviewState.CLOSED;
}

export const QUICKS: { quick: QuickResponse; label: string; hint: string }[] = [
  { quick: QuickResponse.VERIFY, label: "Verify", hint: "Check that it is real" },
  { quick: QuickResponse.FIX_IF_VERIFIED, label: "Fix if verified", hint: "Check it, and fix it if it is real" },
  { quick: QuickResponse.FILE_ISSUE, label: "File issue", hint: "Defer and submit as a board issue when the review closes" },
  { quick: QuickResponse.WONT_FIX, label: "Won't fix", hint: "Leave it" },
];

export function quickLabel(q: QuickResponse): string {
  return QUICKS.find((x) => x.quick === q)?.label ?? "";
}

/** Distinct reviewer models recorded on a review, in start order. */
export function reviewerModels(r: Review): string[] {
  const seen = new Set<string>();
  const out: string[] = [];
  for (const rv of r.reviewers) {
    const m = rv.model.trim();
    if (m && !seen.has(m)) {
      seen.add(m);
      out.push(m);
    }
  }
  if (out.length === 0 && r.model.trim()) {
    for (const part of r.model.split(",")) {
      const m = part.trim();
      if (m && !seen.has(m)) {
        seen.add(m);
        out.push(m);
      }
    }
  }
  return out;
}

/** The Reviewer entry that reported a finding, if known. */
export function findingReviewer(r: Review, f: Finding): Reviewer | undefined {
  if (f.reviewerId > 0) {
    return r.reviewers.find((x) => x.id === f.reviewerId);
  }
  if (r.reviewers.length === 1) {
    return r.reviewers[0];
  }
  return undefined;
}

/** The slices the reviews page lists: still open (not yet closed), ended, or every one. */
export type ReviewsTab = "open" | "closed" | "all";
export const REVIEWS_TABS: readonly ReviewsTab[] = ["open", "closed", "all"];

/** The states each tab asks ListReviews for; none for every state. */
export const REVIEWS_TAB_STATES: Record<ReviewsTab, ReviewState[]> = {
  open: [ReviewState.REQUESTED, ReviewState.IN_PROGRESS, ReviewState.DONE],
  closed: [ReviewState.CLOSED, ReviewState.FAILED, ReviewState.CANCELLED],
  all: [],
};

/** Findings a done review still waits on: undecided, or accepted and not yet resolved. */
export function toResolve(r: Review): number {
  return r.state === ReviewState.DONE ? r.open + r.accepted : 0;
}

/**
 * Where an open review stands for the person reading the list, most in need
 * of them first: findings to resolve (undecided, or accepted and never marked
 * fixed), being reviewed, waiting for a reviewer, done with nothing left (it
 * closes by itself, so only briefly); ended for the rest.
 */
export function reviewStage(r: Review): 0 | 1 | 2 | 3 | 4 {
  switch (r.state) {
    case ReviewState.DONE:
      return toResolve(r) > 0 ? 0 : 3;
    case ReviewState.IN_PROGRESS:
      return 1;
    case ReviewState.REQUESTED:
    case ReviewState.UNSPECIFIED:
      return 2;
    default:
      return 4;
  }
}

/** Reviews in the order the open tab lists them: by stage, then newest first. */
export function byStage(reviews: readonly Review[]): Review[] {
  return [...reviews].sort((a, b) => reviewStage(a) - reviewStage(b) || b.id - a.id);
}

/** Every model a review names, implementer's and reviewers', for the model facet. */
export function reviewModels(r: Review): string[] {
  const impl = (r.implementerModel || r.implementer?.model || "").trim();
  return [...new Set([...(impl ? [impl] : []), ...reviewerModels(r)])];
}
