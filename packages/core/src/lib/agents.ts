import { useQuery } from "@tanstack/react-query";
import { useMemo } from "react";
import { PersistentAgentOrder, PersistentAgentState, useHotbedClients, type PersistentAgent } from "../api";

export type AgentTab = "active" | "archived" | "all";

export const AGENT_TAB_STATES: Record<AgentTab, PersistentAgentState[]> = {
  active: [PersistentAgentState.ACTIVE],
  archived: [PersistentAgentState.ARCHIVED],
  all: [PersistentAgentState.ACTIVE, PersistentAgentState.ARCHIVED],
};

export function useActiveAgents() {
  const clients = useHotbedClients();
  return useQuery({
    queryKey: ["agents", "active-index"],
    queryFn: () =>
      clients.agents.listAgents({
        states: [PersistentAgentState.ACTIVE],
        order: PersistentAgentOrder.RANK,
      }),
    staleTime: 10_000,
    refetchInterval: 15_000,
  });
}

export function useActiveAgentsByThread(): Map<string, PersistentAgent> {
  const q = useActiveAgents();
  return useMemo(() => {
    const map = new Map<string, PersistentAgent>();
    for (const a of q.data?.agents ?? []) {
      if (a.t3codeThreadId) map.set(a.t3codeThreadId, a);
    }
    return map;
  }, [q.data]);
}
