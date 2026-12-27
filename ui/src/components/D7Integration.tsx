import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { clients } from "../api";
import { Button } from "@/components/ui/button";
import { Card } from "./Panel";

export function D7Integration({ orgId }: { orgId: string }) {
  const qc = useQueryClient();
  const queryKey = ["d7-link", orgId];
  const link = useQuery({
    queryKey,
    queryFn: () => clients.cluster.getD7Link({}),
    refetchInterval: ({ state }) => ["pending", "revoking"].includes(state.data?.status ?? "") ? 5000 : false,
    retry: false,
  });
  const change = useMutation({
    mutationFn: (connect: boolean) => connect ? clients.cluster.connectD7({}) : clients.cluster.disconnectD7({}),
    onSuccess: ({ approvalUrl: _, ...result }) => qc.setQueryData(queryKey, result),
    gcTime: 0,
  });
  const { status, id, organizationId, notifications, launches, managementUrl, lastError } = link.data ?? {};
  const approval = change.data?.id === id && change.data?.approvalUrl;
  const error = change.error?.message || link.error?.message || lastError;
  const connected = status === "active";
  const pending = status === "pending";
  return (
    <Card title="D7 Cloud" sub="Send reviews and notifications to linked D7 threads. Queued events can start an agent run when the desktop reconnects.">
      <div className="flex flex-wrap items-center gap-3">
        <span className="text-sm">
          {connected ? `Connected to ${organizationId}` : pending ? "Waiting for D7 approval" : status === "revoking" ? "Waiting for D7 to confirm disconnection" : status === "expired" ? "Approval expired" : status ? "Disconnected" : "Checking connection…"}
        </span>
        {connected && managementUrl && (!notifications || !launches) && (
          <Button nativeButton={false} render={<a href={managementUrl} target="_blank" rel="noreferrer" />}>Review permissions in D7 ↗</Button>
        )}
        {pending && approval && <Button nativeButton={false} render={<a href={approval} target="_blank" rel="noreferrer" />}>Approve in D7 ↗</Button>}
        {status && status !== "revoking" && (
          <Button variant={pending || connected ? "outline" : "default"} disabled={change.isPending} onClick={() => change.mutate(!connected && !pending)}>
            {pending ? "Cancel request" : connected ? "Disconnect D7" : "Connect D7"}
          </Button>
        )}
        <Button variant="ghost" disabled={link.isFetching || change.isPending} onClick={() => void link.refetch()}>Refresh</Button>
      </div>
      {connected && (
        <p className="mt-2 text-sm">
          Reviews enabled · Notifications {notifications ? "enabled" : "off"} · Failure launches {launches ? "enabled" : "off"}
          {!notifications && " Enable notifications in D7 to receive answers, dismissals, messages, interventions, memory and agent updates, and CI failures."}
        </p>
      )}
      {pending && !approval && <p className="mt-2 text-sm">Only the administrator who started this request can open the approval link. Cancel and reconnect if the link was lost.</p>}
      {error && <p role="alert" className="mt-2 text-sm text-destructive">{error}</p>}
    </Card>
  );
}
