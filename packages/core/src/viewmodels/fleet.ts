import { useMemo } from "react";
import { BaseState, CommandState, nodeAdmission, WorkspaceState, type Base, type Command, type Node, type Snapshot, type Workspace } from "../api";
import { useDrainNode, useNodeColorIndices, useRetireNode, useSnapshot, useUncordonNode } from "../lib/data";
import { clusterNow, storage } from "../lib/stats";

export interface NodeSummary {
  node: Node;
  colorIndex: number | null;
  online: boolean;
  arch: string;
  cpuBusy: number;
  cores: number;
  memBytes: number;
  memUsed: number;
  memRatio: number;
  swapBytes: number;
  swapUsed: number;
  swapRatio: number;
  diskTotal: number;
  diskFree: number;
  diskUsedRatio: number;
  psiMemory: number;
  activeCommands: Command[];
  buildingBases: Base[];
  warmBasesCount: number;
  activeWorkspacesCount: number;
  holding: boolean;
  holdingReason: string;
}

export function summarizeNode(s: Snapshot, n: Node, colorIndices: Map<string, number>): NodeSummary {
  const buildingBases = s.bases.filter((b) => b.nodeId === n.id && b.state === BaseState.BUILDING);
  const buildingCmdIds = new Set(buildingBases.map((b) => b.command).filter(Boolean));
  const activeCommands = s.commands.filter(
    (c) =>
      c.nodeId === n.id &&
      !buildingCmdIds.has(c.id) &&
      (c.state === CommandState.RUNNING ||
        c.state === CommandState.PARKED ||
        c.state === CommandState.PAUSED ||
        c.state === CommandState.QUEUED),
  );
  const res = n.resources;
  const usage = n.usage;
  const disk = n.disk;
  const memBytes = Number(res?.memoryBytes ?? 0n);
  const memUsed = Number(usage?.memoryUsedBytes ?? 0n);
  const swapBytes = Number(res?.swapBytes ?? 0n);
  const swapUsed = Number(usage?.swapUsedBytes ?? 0n);
  const diskFree = Number(disk?.freeBytes ?? 0n);
  const diskTotal = disk
    ? Number(disk.basesBytes + disk.forksExclusiveBytes + disk.otherBytes + disk.freeBytes)
    : 0;
  const admission = nodeAdmission(n);

  return {
    node: n,
    colorIndex: colorIndices.get(n.id) ?? null,
    online: n.online,
    arch: res?.arch ?? "",
    cpuBusy: usage?.cpuBusy ?? 0,
    cores: res?.cpus ?? 0,
    memBytes,
    memUsed,
    memRatio: memBytes > 0 ? memUsed / memBytes : 0,
    swapBytes,
    swapUsed,
    swapRatio: swapBytes > 0 ? swapUsed / swapBytes : 0,
    diskTotal,
    diskFree,
    diskUsedRatio: diskTotal > 0 ? Math.max(0, (diskTotal - diskFree) / diskTotal) : 0,
    psiMemory: usage?.memoryPressure ?? 0,
    activeCommands,
    buildingBases,
    warmBasesCount: s.bases.filter((b) => b.nodeId === n.id && b.state !== BaseState.STALE).length,
    activeWorkspacesCount: s.workspaces.filter((w) => w.nodeId === n.id && w.state !== WorkspaceState.RELEASED).length,
    holding: Boolean(admission?.holding),
    holdingReason: admission?.reason ?? "",
  };
}

export interface ProjectBaseRow {
  project: string;
  warm: number;
  building: Base[];
  failed: number;
  generation: number;
}

/** Shared view model for the Cluster overview screen (/cluster). */
export function useClusterViewModel() {
  const { data: s, isLoading, isError, error, refetch } = useSnapshot();
  const colorIndices = useNodeColorIndices(s?.nodes);

  const derived = useMemo(() => {
    if (!s) return null;
    const now = clusterNow(s);
    const store = storage(s);
    const arm64Count = s.nodes.filter((n) => n.resources?.arch === "arm64").length;
    const amd64Count = s.nodes.filter((n) => n.resources?.arch === "amd64").length;
    const baseRows: ProjectBaseRow[] = s.projects
      .map((p) => {
        const bases = s.bases.filter((b) => b.project === p.name && b.state !== BaseState.STALE);
        return {
          project: p.name,
          warm: bases.filter((b) => b.state === BaseState.WARM).length,
          building: bases.filter((b) => b.state === BaseState.BUILDING),
          failed: bases.filter((b) => b.state === BaseState.FAILED).length,
          generation: Math.max(0, ...bases.map((b) => b.generation)),
        };
      })
      .filter((row) => row.generation > 0);

    return {
      s,
      nowMs: Number(s.now),
      now,
      store,
      arm64Count,
      amd64Count,
      oomKills24h: s.totals24h?.oomKills ?? 0,
      parks24h: s.totals24h?.parks ?? 0,
      medianForkMillis: Number(s.totals24h?.medianForkMillis ?? 0n),
      forks24h: s.totals24h?.forks ?? 0,
      baseRows,
      recentEvents: s.events.slice(0, 20),
      nodes: s.nodes.map((n) => summarizeNode(s, n, colorIndices)),
    };
  }, [s, colorIndices]);

  return {
    snapshot: s,
    derived,
    colorIndices,
    isLoading,
    isError,
    error,
    refetch,
  };
}

/** Shared view model for the Nodes list (/nodes). */
export function useNodesViewModel() {
  const { data: s, isLoading, isError, error, refetch } = useSnapshot();
  const colorIndices = useNodeColorIndices(s?.nodes);
  const retire = useRetireNode();
  const drain = useDrainNode();
  const uncordon = useUncordonNode();

  const derived = useMemo(() => {
    if (!s) return null;
    const summaries = s.nodes.map((n) => summarizeNode(s, n, colorIndices));
    const onlineCount = summaries.filter((n) => n.online).length;
    const holdingNodes = summaries.filter((n) => n.holding);
    return {
      s,
      nowMs: Number(s.now),
      summaries,
      onlineCount,
      totalCount: summaries.length,
      holdingNodes,
    };
  }, [s, colorIndices]);

  return {
    snapshot: s,
    derived,
    colorIndices,
    retire,
    drain,
    uncordon,
    isLoading,
    isError,
    error,
    refetch,
  };
}

/** Shared view model for a single Node (/nodes/:hostname). */
export function useNodeDetailViewModel(hostname: string) {
  const { data: s, isLoading, isError, error, refetch } = useSnapshot();
  const colorIndices = useNodeColorIndices(s?.nodes);
  const drain = useDrainNode();
  const uncordon = useUncordonNode();
  const retire = useRetireNode();

  const detail = useMemo(() => {
    if (!s) return null;
    const node = s.nodes.find((n) => n.hostname === hostname || n.id === hostname);
    if (!node) return null;
    const summary = summarizeNode(s, node, colorIndices);
    const workspaces: Workspace[] = s.workspaces.filter(
      (w) => w.nodeId === node.id && w.state !== WorkspaceState.RELEASED,
    );
    const bases: Base[] = s.bases.filter((b) => b.nodeId === node.id && b.state !== BaseState.STALE);
    const recentHistory = s.history.filter((h) => h.nodeId === node.id).slice(-20).reverse();
    return {
      s,
      nowMs: Number(s.now),
      summary,
      node,
      workspaces,
      bases,
      recentHistory,
    };
  }, [s, hostname, colorIndices]);

  return {
    snapshot: s,
    detail,
    found: Boolean(detail),
    drain,
    uncordon,
    retire,
    isLoading,
    isError,
    error,
    refetch,
  };
}
