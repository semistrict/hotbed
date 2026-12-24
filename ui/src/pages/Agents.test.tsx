import { create } from "@bufbuild/protobuf";
import { Code, ConnectError } from "@connectrpc/connect";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import type { ReactNode } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it, vi } from "vitest";
import {
  PersistentAgentSchema,
  PersistentAgentState,
  SnapshotSchema,
} from "../api";
import { AgentDetailPage } from "./Agents";
import { BoardThreadPage } from "./Board";

let mockParamId = "hotbed-fixer";

vi.mock("@tanstack/react-router", () => ({
  Link: ({ children, className }: { children?: ReactNode; className?: string }) => (
    <a className={className}>{children}</a>
  ),
  useParams: () => ({ id: mockParamId }),
  useSearch: () => ({}),
  useNavigate: () => vi.fn(),
}));

vi.mock("../lib/project", () => ({
  useProject: () => ["hotbed", vi.fn()] as const,
  useScopedSnapshot: () => ({
    data: create(SnapshotSchema, { now: BigInt(1_700_000_000_000) }),
  }),
}));

const NOW = 1_700_000_000_000;

function renderWithQuery(node: ReactNode, seed: (qc: QueryClient) => void) {
  const qc = new QueryClient({
    defaultOptions: { queries: { retry: false, retryOnMount: false } },
  });
  qc.setQueryData(["snapshot"], create(SnapshotSchema, { now: BigInt(NOW) }));
  seed(qc);
  return renderToStaticMarkup(<QueryClientProvider client={qc}>{node}</QueryClientProvider>);
}

describe("AgentDetailPage and BoardThreadPage error handling", () => {
  it("renders agent memories and messages load errors instead of empty placeholders", () => {
    mockParamId = "hotbed-fixer";
    const html = renderWithQuery(<AgentDetailPage />, (qc) => {
      qc.setQueryData(
        ["agent", "hotbed-fixer"],
        create(PersistentAgentSchema, {
          id: 7,
          name: "Hotbed Fixer",
          slug: "hotbed-fixer",
          description: "Keeps the fleet healthy",
          state: PersistentAgentState.ACTIVE,
          revision: 3n,
        }),
      );
      const memQ = qc.getQueryCache().build(qc, { queryKey: ["agent-memories", "hotbed-fixer"] });
      memQ.setState({
        ...memQ.state,
        status: "error",
        error: new ConnectError("memory store unavailable", Code.Unavailable),
        errorUpdatedAt: NOW,
        fetchStatus: "idle",
      });
      const msgQ = qc.getQueryCache().build(qc, { queryKey: ["agent-messages", "hotbed-fixer"] });
      msgQ.setState({
        ...msgQ.state,
        status: "error",
        error: new ConnectError("message log unavailable", Code.Unavailable),
        errorUpdatedAt: NOW,
        fetchStatus: "idle",
      });
    });

    expect(html).toContain("Hotbed Fixer");
    expect(html).toContain("Could not load agent memories:");
    expect(html).toContain("memory store unavailable");
    expect(html).toContain("Could not load recent messages:");
    expect(html).toContain("message log unavailable");
    expect(html).not.toContain("No agent-scoped memories yet");
    expect(html).not.toContain("No messages sent through Hotbed yet");
  });

  it("renders a clean error instead of throwing SyntaxError on non-numeric board thread IDs", () => {
    mockParamId = "not-a-number";
    const html = renderWithQuery(<BoardThreadPage />, () => {});
    expect(html).toContain("Invalid board thread ID");
    expect(html).toContain("not-a-number");
  });

  it("renders a thread load error when getBoardThread fails", () => {
    mockParamId = "42";
    const html = renderWithQuery(<BoardThreadPage />, (qc) => {
      const q = qc.getQueryCache().build(qc, { queryKey: ["board", "thread", "42"] });
      q.setState({
        ...q.state,
        status: "error",
        error: new ConnectError("board message #42 not found", Code.NotFound),
        errorUpdatedAt: NOW,
        fetchStatus: "idle",
      });
    });
    expect(html).toContain("Could not load thread #42:");
    expect(html).toContain("board message #42 not found");
  });
});
