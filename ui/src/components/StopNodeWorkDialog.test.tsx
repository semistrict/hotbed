import { create } from "@bufbuild/protobuf";
import { Code, ConnectError } from "@connectrpc/connect";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import type { ReactNode } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it, vi } from "vitest";
import { ErrorInfoSchema, NodeSchema } from "../api";

vi.mock("@/components/ui/alert-dialog", () => ({
  AlertDialog: ({ open, children }: { open?: boolean; children?: ReactNode }) => (open ? <div data-open="true">{children}</div> : null),
  AlertDialogContent: ({ children }: { children?: ReactNode }) => <div data-slot="content">{children}</div>,
  AlertDialogHeader: ({ children }: { children?: ReactNode }) => <div>{children}</div>,
  AlertDialogTitle: ({ children }: { children?: ReactNode }) => <h2>{children}</h2>,
  AlertDialogDescription: ({ children }: { children?: ReactNode }) => <p>{children}</p>,
  AlertDialogFooter: ({ children }: { children?: ReactNode }) => <div>{children}</div>,
  AlertDialogCancel: ({ children, disabled }: { children?: ReactNode; disabled?: boolean }) => (
    <button type="button" disabled={disabled}>
      {children}
    </button>
  ),
  AlertDialogAction: ({ children, disabled, className }: { children?: ReactNode; disabled?: boolean; className?: string }) => (
    <button type="button" data-action="confirm" disabled={disabled} className={className}>
      {children}
    </button>
  ),
}));

import { formatStopNodeWorkError, StopNodeWorkDialog } from "./StopNodeWorkDialog";

function renderDialog(node: ReturnType<typeof create<typeof NodeSchema>> | null, liveCount: number) {
  const qc = new QueryClient();
  return renderToStaticMarkup(
    <QueryClientProvider client={qc}>
      <StopNodeWorkDialog node={node} liveCount={liveCount} onOpenChange={vi.fn()} />
    </QueryClientProvider>,
  );
}

describe("StopNodeWorkDialog", () => {
  it("formats ConnectError details with suggestion", () => {
    const err = new ConnectError("failed to stop", Code.Unavailable, undefined, [
      { desc: ErrorInfoSchema, value: create(ErrorInfoSchema, { suggestion: "retry once worker reconnects" }) },
    ]);
    expect(formatStopNodeWorkError(err)).toContain("retry once worker reconnects");
  });

  it("renders nothing when closed", () => {
    expect(renderDialog(null, 0)).toBe("");
  });

  it("renders confirmation dialog and cordon option when open for an online node", () => {
    const node = create(NodeSchema, { id: "n1", hostname: "ubu1", online: true, draining: false });
    const html = renderDialog(node, 3);
    expect(html).toContain("Stop all work on ubu1?");
    expect(html).toContain("Also cordon ubu1 so no new work is placed here");
    const confirmBtn = html.match(/<button\b[^>]*data-action="confirm"[^>]*>/)?.[0] ?? "";
    expect(confirmBtn).not.toContain("disabled");
    expect(confirmBtn).toContain("bg-destructive");
  });

  it("hides cordon checkbox when node is already draining and disables confirm when offline", () => {
    const node = create(NodeSchema, { id: "n2", hostname: "old-box", online: false, draining: true });
    const html = renderDialog(node, 0);
    expect(html).not.toContain("Also cordon old-box");
    const confirmBtn = html.match(/<button\b[^>]*data-action="confirm"[^>]*>/)?.[0] ?? "";
    expect(confirmBtn).toContain("disabled");
  });
});
