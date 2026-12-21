import { describe, expect, it } from "vitest";
import { hasActiveReviews, isCIRunDetailActive, isQuestionTerminal, questionListRefetchMs } from "@hotbed/core/viewmodels";
import { CloudNodeState, QuestionState, ReviewState } from "../api";
import { hasTransitionalCloudNode } from "./cloud";
import { isCIRunActive } from "../pages/CIRun";

describe("adaptive Cockpit polling predicates", () => {
  it("treats queued or running CI runs and jobs as active, and completed/cancelled runs as inactive", () => {
    for (const fn of [isCIRunActive, isCIRunDetailActive]) {
      expect(fn(undefined)).toBe(false);
      expect(fn({ run: { status: "queued" }, jobs: [] })).toBe(true);
      expect(fn({ run: { status: "running" }, jobs: [] })).toBe(true);
      expect(fn({ run: { status: "completed" }, jobs: [{ status: "completed" }] })).toBe(false);
      expect(fn({ run: { status: "completed" }, jobs: [{ status: "queued" }] })).toBe(true);
      expect(fn({ run: { status: "completed" }, jobs: [{ status: "running" }] })).toBe(true);
    }
  });

  it("slows polling for terminal question tabs and detail views", () => {
    expect(questionListRefetchMs("inbox")).toBe(3000);
    expect(questionListRefetchMs("outbox")).toBe(3000);
    expect(questionListRefetchMs("all")).toBe(3000);
    expect(questionListRefetchMs("handled")).toBe(15_000);
    expect(questionListRefetchMs("deleted")).toBe(15_000);

    expect(isQuestionTerminal(undefined)).toBe(false);
    expect(isQuestionTerminal(QuestionState.OPEN)).toBe(false);
    expect(isQuestionTerminal(QuestionState.ANSWERED)).toBe(false);
    expect(isQuestionTerminal(QuestionState.DISMISSED)).toBe(false);
    expect(isQuestionTerminal(QuestionState.HANDLED)).toBe(true);
    expect(isQuestionTerminal(QuestionState.DELETED)).toBe(true);
  });

  it("treats creating, booting, and destroying cloud nodes as transitional", () => {
    expect(hasTransitionalCloudNode(undefined)).toBe(false);
    expect(hasTransitionalCloudNode([])).toBe(false);
    expect(hasTransitionalCloudNode([{ state: CloudNodeState.READY }])).toBe(false);
    expect(hasTransitionalCloudNode([{ state: CloudNodeState.FAILED }, { state: CloudNodeState.DESTROYED }])).toBe(false);
    expect(hasTransitionalCloudNode([{ state: CloudNodeState.READY }, { state: CloudNodeState.CREATING }])).toBe(true);
    expect(hasTransitionalCloudNode([{ state: CloudNodeState.BOOTING }])).toBe(true);
    expect(hasTransitionalCloudNode([{ state: CloudNodeState.DESTROYING }])).toBe(true);
  });

  it("polls open reviews fast only while a review is requested or in progress", () => {
    expect(hasActiveReviews(undefined)).toBe(false);
    expect(hasActiveReviews([])).toBe(false);
    expect(hasActiveReviews([{ state: ReviewState.DONE }, { state: ReviewState.CLOSED }])).toBe(false);
    expect(hasActiveReviews([{ state: ReviewState.DONE }, { state: ReviewState.REQUESTED }])).toBe(true);
    expect(hasActiveReviews([{ state: ReviewState.IN_PROGRESS }])).toBe(true);
  });
});
