import { create } from "@bufbuild/protobuf";
import { Code, ConnectError } from "@connectrpc/connect";
import { QueryClient, QueryClientProvider, QueryObserver } from "@tanstack/react-query";
import type { ReactNode } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it, vi } from "vitest";
import {
  CIJobSchema,
  CIRunDetailSchema,
  CIRunSchema,
  ListCIRunsResponseSchema,
  ListCIWorkflowsResponseSchema,
} from "../api";
import { keepPreviousForSameProfileTarget } from "../components/ContinuousProfilePanel";
import { CIPage } from "./CI";
import { CIRunPage, ciLogQueryKey, ciRunQueryOptions, keepPreviousForSameJob } from "./CIRun";

let mockSearch: { tab?: "dag" | "logs" | "blobs" | "annotations"; job?: string } = {};

vi.mock("@tanstack/react-router", () => ({
  Link: ({ children, className }: { children?: ReactNode; className?: string }) => (
    <a className={className}>{children}</a>
  ),
  useParams: () => ({ id: "ci-missing" }),
  useSearch: () => mockSearch,
  useNavigate: () => vi.fn(),
}));

vi.mock("../lib/project", () => ({
  useProject: () => ["hotbed", vi.fn()] as const,
}));

const NOW = 1_700_000_000_000;

function renderWithQuery(node: ReactNode, seed: (qc: QueryClient) => void) {
  const qc = new QueryClient({
    defaultOptions: { queries: { retry: false, retryOnMount: false } },
  });
  seed(qc);
  return renderToStaticMarkup(<QueryClientProvider client={qc}>{node}</QueryClientProvider>);
}

describe("CIRunPage and CIPage error/status rendering", () => {
  it("renders a clear error instead of eternal loading when getCIRun fails", () => {
    mockSearch = {};
    const html = renderWithQuery(<CIRunPage />, (qc) => {
      const q = qc.getQueryCache().build(qc, { queryKey: ["ci-run", "ci-missing"] });
      q.setState({
        ...q.state,
        status: "error",
        error: new ConnectError('CI run "ci-missing" not found', Code.NotFound),
        errorUpdatedAt: NOW,
        fetchStatus: "idle",
      });
    });
    expect(html).toContain("Cannot load CI run ci-missing:");
    expect(html).toContain("not found");
    expect(html).not.toContain("Loading CI run ci-missing");
  });

  it("shows Cancel for queued CI runs and surfaces job log fetch errors", () => {
    mockSearch = { tab: "logs", job: "ci-missing/build" };
    const html = renderWithQuery(<CIRunPage />, (qc) => {
      qc.setQueryData(
        ["ci-run", "ci-missing"],
        create(CIRunDetailSchema, {
          run: create(CIRunSchema, {
            id: "ci-missing",
            project: "hotbed",
            workflowName: "build",
            ref: "refs/heads/main",
            status: "queued",
          }),
          jobs: [
            create(CIJobSchema, {
              id: "ci-missing/build",
              runId: "ci-missing",
              jobKey: "build",
              name: "build",
              attempt: 1,
              status: "queued",
            }),
          ],
        }),
      );
      const logQ = qc.getQueryCache().build(qc, {
        queryKey: ciLogQueryKey("ci-missing", "ci-missing/build", 1, "queued", 512 * 1024),
      });
      logQ.setState({
        ...logQ.state,
        status: "error",
        error: new ConnectError("worker offline", Code.Unavailable),
        errorUpdatedAt: NOW,
        fetchStatus: "idle",
      });
    });
    expect(html).toContain("Cancel Run");
    expect(html).toContain("Could not load job log:");
    expect(html).toContain("worker offline");
  });

  it("surfaces listCIRuns query errors on CIPage", () => {
    const html = renderWithQuery(<CIPage />, (qc) => {
      qc.setQueryData(["ci-workflows", "hotbed"], create(ListCIWorkflowsResponseSchema, {}));
      const runsQ = qc.getQueryCache().build(qc, { queryKey: ["ci-runs", "hotbed"] });
      runsQ.setState({
        ...runsQ.state,
        status: "error",
        error: new ConnectError("controller overloaded", Code.Unavailable),
        errorUpdatedAt: NOW,
        fetchStatus: "idle",
      });
    });
    expect(html).toContain("Could not load CI runs:");
    expect(html).toContain("controller overloaded");
  });

  it("surfaces listCIWorkflows query errors on CIPage", () => {
    const html = renderWithQuery(<CIPage />, (qc) => {
      qc.setQueryData(["ci-runs", "hotbed"], create(ListCIRunsResponseSchema, {}));
      const wfQ = qc.getQueryCache().build(qc, { queryKey: ["ci-workflows", "hotbed"] });
      wfQ.setState({
        ...wfQ.state,
        status: "error",
        error: new ConnectError("permission denied", Code.PermissionDenied),
        errorUpdatedAt: NOW,
        fetchStatus: "idle",
      });
    });
    expect(html).toContain("Could not load CI workflows:");
    expect(html).toContain("permission denied");
  });

  it("drops previous CI run data when switching from /ci/run-1 to /ci/run-2", () => {
    const qc = new QueryClient({
      defaultOptions: { queries: { retry: false, retryOnMount: false } },
    });
    const run1 = create(CIRunDetailSchema, {
      run: create(CIRunSchema, { id: "run-1", project: "hotbed", workflowName: "build", status: "completed" }),
    });
    qc.setQueryData(["ci-run", "run-1"], run1);

    const observer = new QueryObserver(qc, {
      ...ciRunQueryOptions("run-1"),
      queryFn: () => new Promise<never>(() => {}),
    });
    expect(observer.getCurrentResult().data?.run?.id).toBe("run-1");

    observer.setOptions({
      ...ciRunQueryOptions("run-2"),
      queryFn: () => new Promise<never>(() => {}),
    });
    const next = observer.getCurrentResult();
    expect(next.data).toBeUndefined();
    expect(next.isPlaceholderData).toBe(false);
    observer.destroy();
  });

  it("scopes keepPreviousForSameJob and keepPreviousForSameProfileTarget to the same entity", () => {
    const logKey = ciLogQueryKey("run-1", "job-a", 1, "running", 512 * 1024);
    expect(keepPreviousForSameJob("log-a", { queryKey: logKey }, "job-a", "run-1")).toBe("log-a");
    expect(keepPreviousForSameJob("log-a", { queryKey: logKey }, "job-b", "run-1")).toBeUndefined();
    expect(keepPreviousForSameJob("log-a", { queryKey: logKey }, "job-a", "run-2")).toBeUndefined();

    const profKey = ["command-profile", "cmd-1", "alloc", "all", "", "all", 0] as const;
    expect(keepPreviousForSameProfileTarget("p1", { queryKey: profKey }, "command-profile", "cmd-1")).toBe("p1");
    expect(keepPreviousForSameProfileTarget("p1", { queryKey: profKey }, "command-profile", "cmd-2")).toBeUndefined();
    expect(keepPreviousForSameProfileTarget("p1", { queryKey: profKey }, "node-profile", "cmd-1")).toBeUndefined();
  });
});
