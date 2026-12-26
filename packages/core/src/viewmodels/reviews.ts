import { keepPreviousData, useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useMemo } from "react";
import {
  ActorKind,
  projectScope,
  QuickResponse,
  ReviewState,
  useHotbedClients,
  type Review,
} from "../api";
import { facetCounts, filterSearchRows } from "../lib/board";
import { useSnapshot } from "../lib/data";
import { useProject, useScopedSnapshot } from "../lib/project";
import { remoteName } from "../lib/projects";
import {
  bySeverity,
  byStage,
  ended,
  reviewModels,
  REVIEWS_TAB_STATES,
  toResolve,
  versionLine,
  type ReviewsTab,
} from "../lib/reviews";

export const REVIEW_STATE_LABEL: Record<ReviewState, string> = {
  [ReviewState.UNSPECIFIED]: "waiting for a reviewer",
  [ReviewState.REQUESTED]: "waiting for a reviewer",
  [ReviewState.IN_PROGRESS]: "reviewing",
  [ReviewState.DONE]: "done",
  [ReviewState.FAILED]: "failed",
  [ReviewState.CANCELLED]: "cancelled",
  [ReviewState.CLOSED]: "closed",
};

export interface ReviewsViewModelOptions {
  tab?: ReviewsTab;
  q?: string;
  model?: string;
}

export function reviewSearchText(r: Review): string[] {
  return [
    `#${r.id}`,
    r.title,
    r.project,
    r.repo ? remoteName(r.repo) : "",
    r.repo,
    r.branch,
    r.base,
    r.head,
    versionLine(r),
    r.snapshotOf ? "uncommitted" : "",
    REVIEW_STATE_LABEL[r.state] ?? "",
    r.requested?.session ?? "",
    r.implementer?.session ?? "",
    ...reviewModels(r),
  ];
}

/** Whether any review is currently queued or actively being reviewed by an agent. */
export function hasActiveReviews(reviews: readonly Pick<Review, "state">[] | undefined): boolean {
  return Boolean(
    reviews?.some((r) => r.state === ReviewState.REQUESTED || r.state === ReviewState.IN_PROGRESS),
  );
}

/** Shared view model for the Reviews list (/reviews). */
export function useReviewsViewModel(opts: ReviewsViewModelOptions = {}) {
  const clients = useHotbedClients();
  const { data: s } = useScopedSnapshot();
  const [project] = useProject();

  const tab: ReviewsTab = opts.tab ?? "open";
  const q = opts.q ?? "";
  const model = opts.model;

  const open = useQuery({
    queryKey: ["reviews", project, "open"],
    queryFn: async () =>
      (
        await clients.reviews.listReviews({
          scope: projectScope(project),
          states: REVIEWS_TAB_STATES.open,
          limit: 500,
        })
      ).reviews,
    refetchInterval: (q) => (hasActiveReviews(q.state.data) ? 2500 : 10_000),
    placeholderData: (prev, prevQuery) => (prevQuery?.queryKey[1] === project ? prev : undefined),
  });

  const rest = useQuery({
    queryKey: ["reviews", project, tab],
    queryFn: async () =>
      (
        await clients.reviews.listReviews({
          scope: projectScope(project),
          states: REVIEWS_TAB_STATES[tab],
          limit: 200,
        })
      ).reviews,
    enabled: tab !== "open",
    refetchInterval: 15_000,
    placeholderData: keepPreviousData,
  });

  const list = tab === "open" ? open : rest;
  const openReviews = open.data ?? [];

  const derived = useMemo(() => {
    const underWay = openReviews.filter((r) => r.state === ReviewState.REQUESTED || r.state === ReviewState.IN_PROGRESS);
    const toDecide = openReviews.filter((r) => toResolve(r) > 0);
    const reviews = tab === "open" ? byStage(openReviews) : (rest.data ?? []);
    const models = facetCounts(reviews.flatMap(reviewModels), (m) => m);
    const narrowed = model ? reviews.filter((r) => reviewModels(r).includes(model)) : reviews;
    const filtered = filterSearchRows(narrowed, q, reviewSearchText);

    return {
      now: Number(s?.now ?? Date.now()),
      openReviews,
      underWay,
      waitingForReviewer: underWay.filter((r) => r.state === ReviewState.REQUESTED).length,
      toDecide,
      importantCount: openReviews.reduce((n, r) => n + r.important, 0),
      responsesCount: openReviews.reduce((n, r) => n + r.responses, 0),
      reviews,
      models,
      filtered,
      filtering: q !== "" || model !== undefined,
    };
  }, [s?.now, openReviews, rest.data, tab, model, q]);

  return {
    snapshot: s,
    project,
    tab,
    list,
    derived,
    refetch: () => Promise.all([open.refetch(), tab !== "open" ? rest.refetch() : Promise.resolve()]),
  };
}

/** Shared view model for a single Review (/reviews/:id), its severity-grouped findings, and responses. */
export function useReviewDetailViewModel(id: number) {
  const clients = useHotbedClients();
  const qc = useQueryClient();
  const { data: s } = useSnapshot();

  const query = useQuery({
    queryKey: ["review", id],
    queryFn: () => clients.reviews.getReview({ id }),
    enabled: Number.isFinite(id) && id > 0,
    refetchInterval: (q) => (q.state.data && ended(q.state.data.state) ? 30_000 : 2000),
  });

  const refresh = () => {
    void qc.invalidateQueries({ queryKey: ["review", id] });
    void qc.invalidateQueries({ queryKey: ["reviews"] });
  };

  const respondMut = useMutation({
    mutationFn: (input: { findingId?: number | null; quick?: QuickResponse; text?: string }) =>
      clients.reviews.respond({
        reviewId: id,
        findingId: input.findingId ?? 0,
        quick: input.quick ?? QuickResponse.UNSPECIFIED,
        text: input.text?.trim() ?? "",
        actorKind: ActorKind.USER,
      }),
    onSuccess: refresh,
  });

  const closeMut = useMutation({
    mutationFn: () => clients.reviews.closeReview({ id, actorKind: ActorKind.USER }),
    onSuccess: refresh,
  });

  const review = query.data ?? null;
  const groups = useMemo(() => (review ? bySeverity(review.findings) : []), [review]);

  return {
    snapshot: s,
    now: Number(s?.now ?? Date.now()),
    review,
    groups,
    query,
    respond: respondMut,
    close: closeMut,
    refetch: () => query.refetch(),
  };
}
