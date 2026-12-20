import { keepPreviousData, useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import {
  clients,
  CloudNodeState,
  type CreateCloudNodeRequestSchema,
  type MessageInitShape,
  type PutCloudSecretRequestSchema,
  type UpdateCloudNodeRequestSchema,
} from "../api";

export function hasTransitionalCloudNode(nodes?: ReadonlyArray<{ state: CloudNodeState }>): boolean {
  return (nodes ?? []).some(
    (n) => n.state === CloudNodeState.CREATING || n.state === CloudNodeState.BOOTING || n.state === CloudNodeState.DESTROYING,
  );
}

/** Cloud nodes that exist (being made, up, being deleted or failed), polled faster while provisioning/destroying. */
export function useCloudNodes() {
  return useQuery({
    queryKey: ["cloud-nodes"],
    queryFn: async () => (await clients.cloud.listCloudNodes({})).nodes,
    refetchInterval: (q) => (hasTransitionalCloudNode(q.state.data) ? 5000 : 30_000),
    placeholderData: keepPreviousData,
  });
}

/** What the provider has in stock in region; asked only while the create dialog is open. */
export function useCloudOffers(region: string, enabled: boolean) {
  return useQuery({
    queryKey: ["cloud-offers", region],
    queryFn: () => clients.cloud.listCloudOffers({ region }),
    enabled,
    staleTime: 60_000,
    placeholderData: keepPreviousData,
  });
}

export function useCreateCloudNode() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: (req: MessageInitShape<typeof CreateCloudNodeRequestSchema>) => clients.cloud.createCloudNode(req),
    onSuccess: async () => {
      await qc.invalidateQueries({ queryKey: ["cloud-nodes"] });
    },
  });
}

export function useUpdateCloudNode() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: (req: MessageInitShape<typeof UpdateCloudNodeRequestSchema>) => clients.cloud.updateCloudNode(req),
    onSuccess: async () => {
      await qc.invalidateQueries({ queryKey: ["cloud-nodes"] });
    },
  });
}

export function useDestroyCloudNode() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: (arg: string | { hostname: string; force?: boolean }) => {
      const req = typeof arg === "string" ? { hostname: arg } : { hostname: arg.hostname, force: Boolean(arg.force) };
      return clients.cloud.destroyCloudNode(req);
    },
    onSuccess: async () => {
      await qc.invalidateQueries({ queryKey: ["cloud-nodes"] });
      await qc.invalidateQueries({ queryKey: ["snapshot"] });
    },
  });
}

export function useCloudSecrets() {
  return useQuery({
    queryKey: ["cloud-secrets"],
    queryFn: async () => (await clients.cloud.listCloudSecrets({})).secrets,
  });
}

export function usePutCloudSecret() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: (req: MessageInitShape<typeof PutCloudSecretRequestSchema>) => clients.cloud.putCloudSecret(req),
    onSuccess: async () => {
      await qc.invalidateQueries({ queryKey: ["cloud-secrets"] });
    },
  });
}

export function useDeleteCloudSecret() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: (name: string) => clients.cloud.deleteCloudSecret({ name }),
    onSuccess: async () => {
      await qc.invalidateQueries({ queryKey: ["cloud-secrets"] });
    },
  });
}

/** A cloud node's state in a word: creating, booting, ready, destroying, destroyed, failed. */
export function cloudStateLabel(st: CloudNodeState): string {
  return (CloudNodeState[st] ?? "unknown").toLowerCase();
}

export function usd(v: number, digits = 2): string {
  return `$${v.toFixed(digits)}`;
}
