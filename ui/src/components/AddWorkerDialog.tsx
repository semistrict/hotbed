import { Link } from "@tanstack/react-router";
import { RefreshCw, Terminal } from "lucide-react";
import { useEffect, useRef, useState } from "react";
import { Alert, AlertDescription } from "@/components/ui/alert";
import { Button } from "@/components/ui/button";
import { Checkbox } from "@/components/ui/checkbox";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import { Label } from "@/components/ui/label";
import { Tabs, TabsList, TabsTrigger } from "@/components/ui/tabs";
import { useCreateJoinToken, type MintedJoinToken } from "../lib/auth";
import { workerSetupCommand, type WorkerSetupOS } from "../lib/workerSetup";
import { CopyButton } from "./CopyButton";

const DEFAULT_EXPIRY_HOURS = 24;

export interface AddWorkerDialogProps {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  /** Optional override for tests (defaults to window.location.origin). */
  origin?: string;
  /** Optional pre-minted token for deterministic SSR/unit tests. */
  initialToken?: MintedJoinToken | null;
}

export function AddWorkerDialog({ open, onOpenChange, origin: originProp, initialToken = null }: AddWorkerDialogProps) {
  const createJoinToken = useCreateJoinToken();
  const [minted, setMinted] = useState<MintedJoinToken | null>(initialToken);
  const [os, setOs] = useState<WorkerSetupOS>("linux");
  const [formatUnusedDisks, setFormatUnusedDisks] = useState(false);
  const requestedOpenRef = useRef(false);

  const origin =
    originProp ?? (typeof window !== "undefined" ? window.location.origin : "https://hotbed.semistrict.com");

  function mintToken() {
    createJoinToken.mutate(
      { label: "worker-setup", expiresInHours: DEFAULT_EXPIRY_HOURS },
      {
        onSuccess: (tok) => setMinted(tok),
      },
    );
  }

  useEffect(() => {
    if (!open) {
      requestedOpenRef.current = false;
      return;
    }
    if (minted || requestedOpenRef.current) return;
    requestedOpenRef.current = true;
    mintToken();
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [open]);

  function handleOpenChange(next: boolean) {
    if (!next) {
      setMinted(initialToken);
      createJoinToken.reset();
    }
    onOpenChange(next);
  }

  const command = minted ? workerSetupCommand(origin, minted.token, { os, formatUnusedDisks }) : "";

  return (
    <Dialog open={open} onOpenChange={handleOpenChange}>
      <DialogContent className="sm:max-w-xl">
        <DialogHeader>
          <DialogTitle className="flex items-center gap-2">
            <Terminal className="size-4 text-primary" />
            Add a worker node
          </DialogTitle>
          <DialogDescription>
            Run this command on a fresh Linux or macOS machine to install{" "}
            <span className="font-mono text-foreground">hotbed</span>, join this cluster, and enable automatic
            self-upgrades.
          </DialogDescription>
        </DialogHeader>

        <div className="space-y-4">
          <div className="flex flex-wrap items-center justify-between gap-2">
            <Tabs value={os} onValueChange={(v) => setOs(v as WorkerSetupOS)}>
              <TabsList>
                <TabsTrigger value="linux" className="px-3 font-mono text-[11.5px]">
                  Linux
                </TabsTrigger>
                <TabsTrigger value="macos" className="px-3 font-mono text-[11.5px]">
                  macOS
                </TabsTrigger>
              </TabsList>
            </Tabs>

            <Button
              type="button"
              variant="ghost"
              size="xs"
              disabled={createJoinToken.isPending}
              onClick={mintToken}
              className="gap-1.5 font-mono text-[11px] text-muted-foreground hover:text-foreground"
            >
              <RefreshCw className={`size-3 ${createJoinToken.isPending ? "animate-spin" : ""}`} />
              New token
            </Button>
          </div>

          {createJoinToken.error && (
            <Alert variant="destructive" className="border-critical/40 font-mono text-[11px]">
              <AlertDescription className="text-[11px] text-critical">
                {String(createJoinToken.error)}
              </AlertDescription>
            </Alert>
          )}

          <div className="rounded-xl border border-primary/40 bg-primary/5 p-3">
            <div className="flex flex-wrap items-center justify-between gap-2">
              <span className="font-mono text-[11px] font-medium text-primary">
                {createJoinToken.isPending && !minted
                  ? "Minting 24h join token…"
                  : "Includes a 24h join token — copy now"}
              </span>
              <CopyButton
                text={command}
                label="Copy command"
                className="shrink-0 border-primary/40 text-primary hover:bg-primary/10 hover:text-primary"
              />
            </div>
            <pre className="mt-2 max-w-full overflow-x-auto rounded-lg border border-border/70 bg-background/80 p-2.5 font-mono text-[11.5px] leading-relaxed text-foreground">
              {command || (createJoinToken.isPending ? "Minting join token…" : "Click 'New token' to generate a join command.")}
            </pre>
          </div>

          {os === "linux" && (
            <div className="flex items-start gap-2.5">
              <Checkbox
                id="add-worker-format-disks"
                checked={formatUnusedDisks}
                onCheckedChange={(checked) => setFormatUnusedDisks(Boolean(checked))}
                className="mt-0.5"
              />
              <Label htmlFor="add-worker-format-disks" className="flex flex-col items-start gap-0.5 text-[12px] font-normal leading-snug">
                <span className="text-foreground">Format unused raw disks as XFS for cladefs</span>
                <span className="font-mono text-[10.5px] text-muted-foreground">
                  Adds --format-unused-disks (mounts unformatted whole block devices under /mnt/cladefsN)
                </span>
              </Label>
            </div>
          )}

          <p className="font-mono text-[11px] text-muted-foreground">
            {os === "linux"
              ? "Run with sudo or directly as root. Automatically installs packages, cladefsd/machined, Firecracker, and systemd units."
              : "Run as your regular macOS user (without sudo). Installs the launchd worker service."}
            {" "}
            <Link to="/org" onClick={() => handleOpenChange(false)} className="text-primary underline-offset-4 hover:underline">
              Manage or revoke join tokens →
            </Link>
          </p>
        </div>

        <DialogFooter showCloseButton />
      </DialogContent>
    </Dialog>
  );
}
