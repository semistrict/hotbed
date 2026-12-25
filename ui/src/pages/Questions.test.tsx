import { create } from "@bufbuild/protobuf";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import type { ReactNode } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it, vi } from "vitest";
import { QuestionSchema, QuestionState, SnapshotSchema } from "../api";
import { takesAnswer } from "../lib/questions";
import { QuestionDetailPage } from "./Questions";

vi.mock("@tanstack/react-router", () => ({
  Link: ({ children }: { children?: ReactNode }) => <a>{children}</a>,
  useParams: () => ({ id: "797" }),
  useSearch: () => ({}),
  useNavigate: () => vi.fn(),
}));

const NOW = 1_700_000_000_000;
const stamp = { at: BigInt(NOW - 60_000) };

/** The page of a single-choice question in `state`, responded to as that state implies. */
function pageIn(state: QuestionState): string {
  const answered = state === QuestionState.ANSWERED || state === QuestionState.HANDLED;
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  qc.setQueryData(["snapshot"], create(SnapshotSchema, { now: BigInt(NOW) }));
  qc.setQueryData(
    ["questions", "one", "797"],
    create(QuestionSchema, {
      id: 797,
      state,
      prompt: {
        header: "Mac VM tests",
        question: "May I run the VM tests?",
        options: [
          { label: "Yes, run both", description: "Runs them now", recommended: true },
          { label: "No, leave it", description: "Waits for another machine" },
        ],
      },
      answer: answered ? { picked: ["Yes, run both"] } : undefined,
      answered: answered ? stamp : undefined,
      dismissed: state === QuestionState.DISMISSED ? { ...stamp, reason: "not now" } : undefined,
      handled: state === QuestionState.HANDLED ? stamp : undefined,
    }),
  );
  return renderToStaticMarkup(
    <QueryClientProvider client={qc}>
      <QuestionDetailPage />
    </QueryClientProvider>,
  );
}

const FORM = 'role="radiogroup"';

describe("a question's card", () => {
  it("offers its options while it is open", () => {
    const html = pageIn(QuestionState.OPEN);
    expect(html).toContain(FORM);
    expect(html).toContain("No, leave it");
    expect(html).not.toContain("change answer");
  });

  it("replaces the options with the answer once one is sent, and says an agent has yet to read it", () => {
    const html = pageIn(QuestionState.ANSWERED);
    expect(html).not.toContain(FORM);
    expect(html).not.toContain("No, leave it");
    expect(html).toContain("Yes, run both");
    expect(html).toContain("waiting for an agent to read it");
    expect(html).toContain("change answer");
  });

  it("replaces the options with the dismissal", () => {
    const html = pageIn(QuestionState.DISMISSED);
    expect(html).not.toContain(FORM);
    expect(html).toContain("not now");
    expect(html).toContain("answer instead");
  });

  it("no longer lets the answer change once an agent handled it", () => {
    const html = pageIn(QuestionState.HANDLED);
    expect(html).not.toContain(FORM);
    expect(html).toContain("Yes, run both");
    expect(html).not.toContain("waiting for an agent to read it");
    expect(html).not.toContain("change answer");
  });
});

describe("takesAnswer", () => {
  it("shows the form for an open question, and for a response in the outbox only while changing it", () => {
    const shown = (changing: boolean) =>
      [QuestionState.OPEN, QuestionState.ANSWERED, QuestionState.DISMISSED, QuestionState.HANDLED, QuestionState.DELETED].filter((s) => takesAnswer(s, changing));
    expect(shown(false)).toEqual([QuestionState.OPEN]);
    expect(shown(true)).toEqual([QuestionState.OPEN, QuestionState.ANSWERED, QuestionState.DISMISSED]);
  });
});
