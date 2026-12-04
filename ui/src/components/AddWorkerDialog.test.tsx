import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import type { ReactNode } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { workerSetupCommand } from "../lib/workerSetup";

vi.mock("@tanstack/react-router", () => ({
  Link: ({ children, to }: { children?: ReactNode; to: string }) => <a href={to}>{children}</a>,
}));

vi.mock("@/components/ui/dialog", () => ({
  Dialog: ({ open, children }: { open?: boolean; children?: ReactNode }) => (open ? <div data-open="true">{children}</div> : null),
  DialogContent: ({ children }: { children?: ReactNode }) => <div data-slot="content">{children}</div>,
  DialogHeader: ({ children }: { children?: ReactNode }) => <div>{children}</div>,
  DialogTitle: ({ children }: { children?: ReactNode }) => <h2>{children}</h2>,
  DialogDescription: ({ children }: { children?: ReactNode }) => <p>{children}</p>,
  DialogFooter: ({ children }: { children?: ReactNode }) => <div>{children}</div>,
}));

vi.mock("@/components/ui/tabs", () => ({
  Tabs: ({ children }: { children?: ReactNode }) => <div>{children}</div>,
  TabsList: ({ children }: { children?: ReactNode }) => <div>{children}</div>,
  TabsTrigger: ({ children, value }: { children?: ReactNode; value: string }) => (
    <button type="button" data-tab={value}>
      {children}
    </button>
  ),
}));

vi.mock("@/components/ui/checkbox", () => ({
  Checkbox: ({ id, checked }: { id?: string; checked?: boolean }) => (
    <input type="checkbox" id={id} defaultChecked={checked} />
  ),
}));

let mockCreateJoinState: {
  mutate: ReturnType<typeof vi.fn>;
  reset: ReturnType<typeof vi.fn>;
  isPending: boolean;
  error: Error | null;
} = {
  mutate: vi.fn(),
  reset: vi.fn(),
  isPending: false,
  error: null,
};

vi.mock("../lib/auth", async (importOriginal) => ({
  ...(await importOriginal<typeof import("../lib/auth")>()),
  useCreateJoinToken: () => mockCreateJoinState,
}));

import { AddWorkerDialog } from "./AddWorkerDialog";

beforeEach(() => {
  mockCreateJoinState = {
    mutate: vi.fn(),
    reset: vi.fn(),
    isPending: false,
    error: null,
  };
});

describe("workerSetupCommand", () => {
  it("builds Linux and macOS curl|bash commands with the join token", () => {
    expect(workerSetupCommand("https://hotbed.semistrict.com/", "hbj_abc123")).toBe(
      "curl -fsSL https://hotbed.semistrict.com/worker-setup.sh | sudo bash -s -- --token hbj_abc123",
    );
    expect(
      workerSetupCommand("https://hotbed.semistrict.com", "hbj_abc123", {
        os: "linux",
        formatUnusedDisks: true,
      }),
    ).toBe(
      "curl -fsSL https://hotbed.semistrict.com/worker-setup.sh | sudo bash -s -- --token hbj_abc123 --format-unused-disks",
    );
    expect(
      workerSetupCommand("https://hotbed.semistrict.com", "hbj_abc123", {
        os: "macos",
        formatUnusedDisks: true,
      }),
    ).toBe("curl -fsSL https://hotbed.semistrict.com/worker-setup.sh | bash -s -- --token hbj_abc123");
  });
});

describe("AddWorkerDialog", () => {
  function renderDialog(props: Partial<Parameters<typeof AddWorkerDialog>[0]> = {}) {
    const qc = new QueryClient();
    return renderToStaticMarkup(
      <QueryClientProvider client={qc}>
        <AddWorkerDialog
          open={true}
          onOpenChange={vi.fn()}
          origin="https://hotbed.semistrict.com"
          {...props}
        />
      </QueryClientProvider>,
    );
  }

  it("renders the copyable curl|sudo bash command with the minted join token", () => {
    const html = renderDialog({
      initialToken: {
        id: "jt_1",
        token: "hbj_live_secret_token",
        label: "worker-setup",
        createdBy: "ramon@echophase.com",
        createdAt: Date.now(),
        expiresAt: Date.now() + 86_400_000,
        revokedAt: null,
      },
    });
    expect(html).toContain("Add a worker node");
    expect(html).toContain(
      "curl -fsSL https://hotbed.semistrict.com/worker-setup.sh | sudo bash -s -- --token hbj_live_secret_token",
    );
    expect(html).toContain("Copy command");
    expect(html).toContain("Format unused raw disks as XFS for cladefs");
  });

  it("renders pending and error states cleanly", () => {
    mockCreateJoinState.isPending = true;
    const loadingHtml = renderDialog();
    expect(loadingHtml).toContain("Minting 24h join token");

    mockCreateJoinState.isPending = false;
    mockCreateJoinState.error = new Error("forbidden");
    const errHtml = renderDialog();
    expect(errHtml).toContain("forbidden");
  });

  it("renders nothing when closed", () => {
    expect(renderDialog({ open: false })).toBe("");
  });
});
