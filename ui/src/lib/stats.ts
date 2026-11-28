import { CommandState, WorkspaceState, type FinishedCommand, type Snapshot } from "../api";

/** Builds and tests: the commands a warm base speeds up. */
export function compiled(h: FinishedCommand[]): (FinishedCommand & { coldSeconds: number })[] {
  return h.filter(
    (c): c is FinishedCommand & { coldSeconds: number } => c.coldSeconds !== undefined && c.state !== CommandState.CANCELLED,
  );
}

export interface ClusterNow {
  online: number;
  nodes: number;
  cores: number;
  coresBusy: number;
  memory: number;
  memoryUsed: number;
  swapUsed: number;
  running: number;
  queued: number;
  parked: number;
  servers: number;
}

export function clusterNow(s: Snapshot): ClusterNow {
  const on = s.nodes.filter((n) => n.online);
  const count = (state: CommandState) => s.commands.filter((c) => c.state === state).length;
  return {
    online: on.length,
    nodes: s.nodes.length,
    cores: on.reduce((n, x) => n + (x.resources?.cpus ?? 0), 0),
    coresBusy: on.reduce((n, x) => n + (x.resources?.cpus ?? 0) * (x.usage?.cpuBusy ?? 0), 0),
    memory: on.reduce((n, x) => n + Number(x.resources?.memoryBytes ?? 0n), 0),
    memoryUsed: on.reduce((n, x) => n + Number(x.usage?.memoryUsedBytes ?? 0n), 0),
    swapUsed: on.reduce((n, x) => n + Number(x.usage?.swapUsedBytes ?? 0n), 0),
    running: count(CommandState.RUNNING),
    queued: count(CommandState.QUEUED),
    parked: count(CommandState.PARKED) + count(CommandState.PAUSED), // frozen, either way
    servers: s.commands.filter((c) => c.kind === "server" && c.state === CommandState.RUNNING).length,
  };
}

/** What the window's builds cost, and what they would have cost from nothing. */
export function savings(h: FinishedCommand[]) {
  const c = compiled(h);
  const spent = c.reduce((n, x) => n + x.seconds, 0);
  const cold = c.reduce((n, x) => n + x.coldSeconds, 0);
  return { builds: c.length, spent, cold, saved: Math.max(0, cold - spent), ratio: spent > 0 ? cold / spent : 0 };
}

/** Live workspaces' size if each were a full copy, against the blocks they really take. */
export function storage(s: Snapshot) {
  const live = s.workspaces.filter((w) => w.state !== WorkspaceState.RELEASED);
  const asCopies = live.reduce((n, w) => n + Number(w.sharedBytes) + Number(w.exclusiveBytes), 0);
  const on = s.nodes;
  const bases = on.reduce((n, x) => n + Number(x.disk?.basesBytes ?? 0n), 0);
  const forks = on.reduce((n, x) => n + Number(x.disk?.forksExclusiveBytes ?? 0n), 0);
  const other = on.reduce((n, x) => n + Number(x.disk?.otherBytes ?? 0n), 0);
  const free = on.reduce((n, x) => n + Number(x.disk?.freeBytes ?? 0n), 0);
  return { workspaces: live.length, asCopies, actual: bases + forks, bases, forks, other, free };
}

export function failureRate(h: FinishedCommand[]): number {
  const done = h.filter((c) => c.state !== CommandState.CANCELLED);
  return done.length ? done.filter((c) => c.state === CommandState.FAILED).length / done.length : 0;
}
