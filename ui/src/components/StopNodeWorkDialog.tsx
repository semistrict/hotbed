import { ConnectError } from "@connectrpc/connect";
import { useEffect, useState } from "react";
import { Alert, AlertDescription } from "@/components/ui/alert";
import {
  AlertDialog,
  AlertDialogAction,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
} from "@/components/ui/alert-dialog";
import { ErrorInfoSchema, type Node, type StopNodeWorkResponse } from "../api";
import { useStopNodeWork } from "../lib/data";

export function formatStopNodeWorkError(err: unknown): string {
  if (err instanceof ConnectError) {
    const info = err.findDetails(ErrorInfoSchema)[0];
    const msg = err.rawMessage || err.message;
    if (info?.suggestion) {
      return `${msg} — ${info.suggestion}`;
    }
    return msg;
  }
  return err instanceof Error ? err.message : String(err);
}

export interface StopNodeWorkDialogProps {
  node: Node | null;
  liveCount: number;
  onOpenChange: (open: boolean) => void;
  onStopped?: (res: StopNodeWorkResponse) => void;
}

export function StopNodeWorkDialog({ node, liveCount, onOpenChange, onStopped }: StopNodeWorkDialogProps) {
  const stopWork = useStopNodeWork();
  const [cordon, setCordon] = useState(false);
  const [partialError, setPartialError] = useState<string | null>(null);
  const nodeId = node?.id ?? null;

  useEffect(() => {
    stopWork.reset();
    setCordon(false);
    setPartialError(null);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [nodeId]);

  function handleOpenChange(open: boolean) {
    if (!open && stopWork.isPending) return;
    if (!open) {
      stopWork.reset();
      setPartialError(null);
    }
    onOpenChange(open);
  }

  function handleConfirm() {
    if (!node || !node.online || stopWork.isPending) return;
    setPartialError(null);
    stopWork.mutate(
      {
        node: node.hostname,
        comment: "stopped from cockpit",
        cordon,
      },
      {
        onSuccess: (res) => {
          if (res.failedCount > 0) {
            const failed = res.commands
              .filter((c) => c.error)
              .map((c) => `${c.commandId}: ${c.error}`)
              .join("; ");
            setPartialError(
              `Stopped ${res.stoppedCount} command(s), but ${res.failedCount} failed${failed ? `: ${failed}` : ""}`,
            );
            onStopped?.(res);
            return;
          }
          onOpenChange(false);
          onStopped?.(res);
        },
      },
    );
  }

  const errText = partialError ?? (stopWork.error ? formatStopNodeWorkError(stopWork.error) : null);

  return (
    <AlertDialog open={node !== null} onOpenChange={handleOpenChange}>
      <AlertDialogContent className="sm:max-w-md">
        {node && (
          <>
            <AlertDialogHeader>
              <AlertDialogTitle>Stop all work on {node.hostname}?</AlertDialogTitle>
              <AlertDialogDescription className="space-y-3">
                <span className="block">
                  Cancels{" "}
                  {liveCount > 0 ? (
                    <>
                      all <span className="font-mono text-foreground">{liveCount}</span> active{" "}
                      {liveCount === 1 ? "command" : "commands"}
                    </>
                  ) : (
                    "any active commands"
                  )}{" "}
                  (running, queued, parked, or paused) on{" "}
                  <span className="font-mono text-foreground">{node.hostname}</span> immediately so its VMs and
                  resources are freed.
                </span>
                {!node.draining && (
                  <label className="flex cursor-pointer items-center gap-2 text-[12px] text-foreground">
                    <input
                      type="checkbox"
                      checked={cordon}
                      disabled={stopWork.isPending}
                      onChange={(e) => setCordon(e.target.checked)}
                      className="size-3.5 rounded border-border accent-primary"
                    />
                    <span>Also cordon {node.hostname} so no new work is placed here</span>
                  </label>
                )}
              </AlertDialogDescription>
            </AlertDialogHeader>
            {errText && (
              <Alert variant="destructive" className="border-critical/40 font-mono text-[11px]">
                <AlertDescription className="text-[11px] text-critical">{errText}</AlertDescription>
              </Alert>
            )}
            <AlertDialogFooter>
              <AlertDialogCancel disabled={stopWork.isPending}>Cancel</AlertDialogCancel>
              <AlertDialogAction
                type="button"
                variant="destructive"
                disabled={stopWork.isPending || !node.online}
                onClick={handleConfirm}
                className="bg-destructive text-destructive-foreground hover:bg-destructive/90 dark:bg-destructive dark:hover:bg-destructive/90"
              >
                {stopWork.isPending ? "Stopping…" : "Stop all work"}
              </AlertDialogAction>
            </AlertDialogFooter>
          </>
        )}
      </AlertDialogContent>
    </AlertDialog>
  );
}
