import { create } from "@bufbuild/protobuf";
import { Code, ConnectError } from "@connectrpc/connect";
import { keepPreviousData, useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useMemo } from "react";
import {
  FinishedCommandSchema,
  useHotbedClients,
  type Command,
  type FinishedCommand,
  type Node,
  type Session,
  type Snapshot,
} from "../api";
import { cmpBig } from "./format";
import { isLive } from "./live";

const SLOTS = 8;

/** The whole cluster, refreshed every 3 seconds; the last answer stays while the next loads. */
export function useSnapshot(enabled = true, refetchIntervalMs = 3000) {
  const clients = useHotbedClients();
  return useQuery({
    queryKey: ["snapshot"],
    queryFn: () => clients.cluster.getSnapshot({}),
    enabled,
    refetchInterval: enabled ? refetchIntervalMs : false,
    placeholderData: keepPreviousData,
  });
}

/** What useSession found. */
export type SessionLookup =
  | { state: "pending" }
  | { state: "found"; s: Snapshot; session: Session; listed: boolean }
  | { state: "missing" }
  | { state: "failed"; error: unknown };

/**
 * A session by id, live or ended at any age. The snapshot lists the newest
 * (`listed`); GetSession, which keeps every session, answers for the rest,
 * mostly ended ones, which no longer change. A rare live one past the
 * snapshot's cap is asked again every few seconds. Only GetSession's NotFound
 * makes a session `missing`; any other error is `failed`.
 */
export function useSession(id: string): SessionLookup {
  const clients = useHotbedClients();
  const { data: s } = useSnapshot();
  const listed = s?.sessions.find((x) => x.id === id);
  const older = useQuery({
    queryKey: ["session", id],
    queryFn: () => clients.sessions.getSession({ id }),
    enabled: s !== undefined && listed === undefined && id !== "",
    staleTime: (q) => (q.state.data?.session?.endedAt !== undefined ? Infinity : 0),
    refetchInterval: (q) => (q.state.data !== undefined && q.state.data.session?.endedAt === undefined ? 3000 : false),
    retry: false,
  });
  if (s === undefined) return { state: "pending" };
  if (listed) return { state: "found", s, session: listed, listed: true };
  if (older.data?.session) return { state: "found", s, session: older.data.session, listed: false };
  if (id === "") return { state: "missing" };
  if (older.isError) return ConnectError.from(older.error).code === Code.NotFound ? { state: "missing" } : { state: "failed", error: older.error };
  return { state: "pending" };
}

/** Converts an archived Command returned by WorkspaceService.GetCommand into a FinishedCommand view. */
export function finishedFromCommand(cmd: Command): FinishedCommand {
  const endedAt = cmd.endedAt ?? cmd.startedAt ?? cmd.queuedAt;
  const startedAt = cmd.startedAt ?? cmd.queuedAt;
  const seconds = endedAt > startedAt ? Number(endedAt - startedAt) / 1000 : 0;
  const queuedSeconds = startedAt > cmd.queuedAt ? Number(startedAt - cmd.queuedAt) / 1000 : 0;
  return create(FinishedCommandSchema, {
    id: cmd.id,
    workspaceId: cmd.workspaceId,
    nodeId: cmd.nodeId,
    project: cmd.project,
    repoId: cmd.repo,
    argv: cmd.argv,
    description: cmd.description,
    kind: cmd.kind,
    state: cmd.state,
    endedAt,
    seconds,
    queuedSeconds,
    exitCode: cmd.exitCode,
    peakMemoryBytes: cmd.memoryBytes,
    coldSeconds: cmd.coldSeconds,
    reason: cmd.reason,
    sessionId: cmd.sessionId,
    bench: cmd.bench,
    runtime: cmd.runtime,
    rebuilt: cmd.rebuilt?.units,
    of: cmd.rebuilt?.of,
    parks: cmd.timeline.filter((e) => e.what === "parked").length,
    interventions: cmd.interventions,
    samples: cmd.samples,
    estimate: cmd.estimate,
    placement: cmd.placement,
    progress: cmd.progress,
    filter: cmd.filter,
    ssh: cmd.ssh,
    input: cmd.input,
  });
}

/** What useCommand found. */
export type CommandLookup =
  | { state: "pending" }
  | { state: "found"; s: Snapshot; live: Command | null; done: FinishedCommand | null; detail: Command | null }
  | { state: "missing" }
  | { state: "failed"; error: unknown };

/**
 * A command by id, live or ended at any age (up to the 30-day history window).
 * Live commands come directly from the snapshot. Ended commands in the 24h
 * snapshot render immediately while GetCommand fetches the full immutable
 * record once from ControllerDO SQLite (full untruncated argv and full
 * placement candidates); older commands beyond 24h are loaded via GetCommand
 * instead of 404ing.
 */
export function useCommand(id: string): CommandLookup {
  const clients = useHotbedClients();
  const { data: s } = useSnapshot();
  const live = s?.commands.find((c) => c.id === id) ?? null;
  const listedDone = s?.history.find((c) => c.id === id) ?? null;
  const full = useQuery({
    queryKey: ["command-detail", id],
    queryFn: () => clients.workspaces.getCommand({ id }),
    enabled: s !== undefined && live === null && id !== "",
    staleTime: (q) => (q.state.data && isLive(q.state.data) ? 0 : Infinity),
    refetchInterval: (q) => (q.state.data && isLive(q.state.data) ? 3000 : false),
    retry: false,
  });
  if (s === undefined) return { state: "pending" };
  if (live) return { state: "found", s, live, done: listedDone, detail: null };
  if (listedDone) return { state: "found", s, live: null, done: listedDone, detail: full.data ?? null };
  if (full.data) {
    if (isLive(full.data)) {
      return { state: "found", s, live: full.data, done: null, detail: full.data };
    }
    return { state: "found", s, live: null, done: finishedFromCommand(full.data), detail: full.data };
  }
  if (id === "") return { state: "missing" };
  if (full.isError) return ConnectError.from(full.error).code === Code.NotFound ? { state: "missing" } : { state: "failed", error: full.error };
  return { state: "pending" };
}

/** Retire an offline node so it leaves the cluster and cockpit while keeping its history. */
export function useRetireNode() {
  const clients = useHotbedClients();
  const qc = useQueryClient();
  return useMutation({
    mutationFn: (node: string) => clients.cluster.retireNode({ node }),
    onSuccess: async (retired) => {
      qc.setQueryData<Snapshot>(["snapshot"], (prev) =>
        prev
          ? {
              ...prev,
              nodes: prev.nodes.filter((n) => n.id !== retired.id && n.hostname !== retired.hostname),
            }
          : prev,
      );
      await qc.invalidateQueries({ queryKey: ["snapshot"] });
    },
  });
}

/** Cordon a node and live-migrate all active workspaces off it. */
export function useDrainNode() {
  const clients = useHotbedClients();
  const qc = useQueryClient();
  return useMutation({
    mutationFn: (req: { node: string; to?: string; reason?: string; noCordon?: boolean }) => clients.cluster.drainNode(req),
    onSuccess: async () => {
      await qc.invalidateQueries({ queryKey: ["snapshot"] });
    },
  });
}

/** Clear a node's draining/cordoned state so placement sends new work to it again. */
export function useUncordonNode() {
  const clients = useHotbedClients();
  const qc = useQueryClient();
  return useMutation({
    mutationFn: (node: string) => clients.cluster.uncordonNode({ node }),
    onSuccess: async () => {
      await qc.invalidateQueries({ queryKey: ["snapshot"] });
    },
  });
}

/** Stop all active (running, queued, parked, or paused) commands on a node. */
export function useStopNodeWork() {
  const clients = useHotbedClients();
  const qc = useQueryClient();
  return useMutation({
    mutationFn: (req: { node: string; comment?: string; cordon?: boolean }) => clients.cluster.stopNodeWork(req),
    onSuccess: async () => {
      await qc.invalidateQueries({ queryKey: ["snapshot"] });
    },
  });
}

/**
 * Each node's series slot index (0..7) by join order, so web (`var(--series-N)`)
 * and mobile (`palette.series[i]`) assign identical stable colors to nodes.
 */
export function useNodeColorIndices(nodes: Node[] | undefined): Map<string, number> {
  return useMemo(() => {
    const m = new Map<string, number>();
    const order = [...(nodes ?? [])].sort((a, b) => cmpBig(a.joinedAt, b.joinedAt) || a.id.localeCompare(b.id));
    order.slice(0, SLOTS).forEach((n, i) => m.set(n.id, i));
    return m;
  }, [nodes]);
}

/**
 * Each node's CSS series color, by the order nodes joined, so a node keeps its
 * color when others join, leave or are filtered out. Past eight nodes there
 * is no color: those nodes appear in tables, not as lines.
 */
export function useNodeColors(nodes: Node[] | undefined): Map<string, string> {
  const indices = useNodeColorIndices(nodes);
  return useMemo(() => {
    const m = new Map<string, string>();
    for (const [id, i] of indices) m.set(id, `var(--series-${i + 1})`);
    return m;
  }, [indices]);
}

export function nodeName(s: Snapshot, id: string): string {
  return s.nodes.find((n) => n.id === id)?.hostname ?? id;
}

export function repoName(s: Snapshot, id: string): string {
  return s.repos.find((r) => r.id === id)?.name ?? id;
}
