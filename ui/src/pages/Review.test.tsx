import { create } from "@bufbuild/protobuf";
import { QueryClient, QueryClientProvider, QueryObserver } from "@tanstack/react-query";
import type { ReactNode } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it, vi } from "vitest";
import {
  ReviewSchema,
  ReviewState,
  ReviewWalkthroughSchema,
  SnapshotSchema,
  WalkthroughStepSchema,
} from "../api";
import {
  keepPreviousForSameReview,
  ReviewPage,
  reviewQueryOptions,
  reviewWalkthroughQueryOptions,
} from "./Review";

let mockReviewId = "2";

vi.mock("@tanstack/react-router", () => ({
  Link: ({ children, className }: { children?: ReactNode; className?: string }) => (
    <a className={className}>{children}</a>
  ),
  useParams: () => ({ id: mockReviewId }),
  useSearch: () => ({}),
  useNavigate: () => vi.fn(),
}));

vi.mock("../lib/data", () => ({
  useSnapshot: () => ({ data: create(SnapshotSchema, { now: 1_700_000_000_000n }) }),
}));

describe("ReviewPage navigation does not show another review while loading", () => {
  it("drops previous review data when switching from /reviews/1 to /reviews/2", () => {
    const qc = new QueryClient({
      defaultOptions: { queries: { retry: false, retryOnMount: false } },
    });
    const r1 = create(ReviewSchema, { id: 1, title: "Review One", state: ReviewState.DONE });
    qc.setQueryData(["review", 1], r1);

    const observer = new QueryObserver(qc, {
      ...reviewQueryOptions(1),
      queryFn: () => new Promise<never>(() => {}),
    });
    expect(observer.getCurrentResult().data?.title).toBe("Review One");

    observer.setOptions({
      ...reviewQueryOptions(2),
      queryFn: () => new Promise<never>(() => {}),
    });
    const next = observer.getCurrentResult();
    expect(next.data).toBeUndefined();
    expect(next.isPlaceholderData).toBe(false);
    observer.destroy();
  });

  it("keeps walkthrough placeholder only for the same review across walkthroughUpdatedAt updates", () => {
    const qc = new QueryClient({
      defaultOptions: { queries: { retry: false, retryOnMount: false } },
    });
    const wt1 = create(ReviewWalkthroughSchema, {
      reviewId: 1,
      steps: [create(WalkthroughStepSchema, { index: 1, title: "Walkthrough One" })],
    });
    qc.setQueryData(["review-walkthrough", 1, "100"], wt1);

    expect(keepPreviousForSameReview(wt1, { queryKey: ["review-walkthrough", 1, "100"] }, 1)).toBe(wt1);
    expect(keepPreviousForSameReview(wt1, { queryKey: ["review-walkthrough", 1, "100"] }, 2)).toBeUndefined();

    const observer = new QueryObserver(qc, {
      ...reviewWalkthroughQueryOptions(1, 100n),
      queryFn: () => new Promise<never>(() => {}),
    });
    expect(observer.getCurrentResult().data?.steps[0]?.title).toBe("Walkthrough One");

    // Same review, newer walkthrough timestamp: keep previous walkthrough smoothly while refreshing.
    observer.setOptions({
      ...reviewWalkthroughQueryOptions(1, 200n),
      queryFn: () => new Promise<never>(() => {}),
    });
    expect(observer.getCurrentResult().data?.steps[0]?.title).toBe("Walkthrough One");
    expect(observer.getCurrentResult().isPlaceholderData).toBe(true);

    // Navigating to review 2 must never show review 1's walkthrough.
    observer.setOptions({
      ...reviewWalkthroughQueryOptions(2, 200n),
      queryFn: () => new Promise<never>(() => {}),
    });
    expect(observer.getCurrentResult().data).toBeUndefined();
    expect(observer.getCurrentResult().isPlaceholderData).toBe(false);
    observer.destroy();
  });

  it("renders a loading state for /reviews/2 when only review 1 is cached", () => {
    mockReviewId = "2";
    const qc = new QueryClient({
      defaultOptions: { queries: { retry: false, retryOnMount: false } },
    });
    qc.setQueryData(["review", 1], create(ReviewSchema, { id: 1, title: "Review One", state: ReviewState.DONE }));

    const html = renderToStaticMarkup(
      <QueryClientProvider client={qc}>
        <ReviewPage />
      </QueryClientProvider>,
    );
    expect(html).toContain("loading review 2…");
    expect(html).not.toContain("Review One");
  });
});
