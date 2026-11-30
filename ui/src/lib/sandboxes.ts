import {
  CommandState,
  WorkspaceState,
  type Command,
  type FinishedCommand,
  type Session,
  type Snapshot,
  type Workspace,
} from "../api";
import { cmpBig } from "./format";
import { isLive } from "./live";
import { idleLeftMs } from "./sessions";

const D7_SESSION_PREFIX = "dy7-";
const D7_AGENTS = new Set(["dockyard7", "dockyard"]);

export function isD7SessionId(sessionId: string): boolean {
  return sessionId.startsWith(D7_SESSION_PREFIX);
}

export function isD7Agent(agent: string): boolean {
  return D7_AGENTS.has(agent);
}

export function isD7Session(session: Pick<Session, "id" | "agent">): boolean {
  return isD7SessionId(session.id) || isD7Agent(session.agent);
}

export function isD7Workspace(ws: Pick<Workspace, "sessionId" | "agent">): boolean {
  return isD7SessionId(ws.sessionId) || isD7Agent(ws.agent);
}

export function d7SessionIds(s: Snapshot): Set<string> {
  const ids = new Set<string>();
  for (const sess of s.sessions) {
    if (isD7Session(sess)) ids.add(sess.id);
  }
  for (const ws of s.workspaces) {
    if (isD7Workspace(ws) && ws.sessionId) ids.add(ws.sessionId);
  }
  for (const cmd of s.commands) {
    if (isD7SessionId(cmd.sessionId)) ids.add(cmd.sessionId);
  }
  for (const h of s.history) {
    if (isD7SessionId(h.sessionId)) ids.add(h.sessionId);
  }
  return ids;
}

export function isD7Command(
  cmd: Pick<Command, "sessionId"> | Pick<FinishedCommand, "sessionId">,
  knownD7Sessions?: ReadonlySet<string>,
): boolean {
  if (!cmd.sessionId) return false;
  return isD7SessionId(cmd.sessionId) || Boolean(knownD7Sessions?.has(cmd.sessionId));
}

export function nonD7Commands(s: Snapshot): Command[] {
  const ids = d7SessionIds(s);
  return s.commands.filter((c) => !isD7Command(c, ids));
}

export function nonD7History(s: Snapshot): FinishedCommand[] {
  const ids = d7SessionIds(s);
  return s.history.filter((c) => !isD7Command(c, ids));
}

export interface D7Sandbox {
  sessionId: string;
  session?: Session;
  project: string;
  agent: string;
  live: boolean;
  workspaces: Workspace[];
  activeWorkspace?: Workspace;
  liveCommands: Command[];
  serverCommand?: Command;
  endedCommands: number;
  failedCommands: number;
  cpuCores: number;
  memoryBytes: bigint;
  swapBytes: bigint;
  diskBytes: bigint;
  startedAt: bigint;
  lastActiveAt: bigint;
  endedAt?: bigint;
  endReason: string;
  /** Milliseconds left before hotbed's idle session timeout reaps this sandbox (null if ended or unknown). */
  idleLeftMs: number | null;
}

export function d7Sandboxes(s: Snapshot): { live: D7Sandbox[]; ended: D7Sandbox[] } {
  const now = Number(s.now);
  const ids = d7SessionIds(s);

  const sessionById = new Map<string, Session>();
  for (const sess of s.sessions) {
    if (ids.has(sess.id)) sessionById.set(sess.id, sess);
  }

  const wsBySession = new Map<string, Workspace[]>();
  for (const ws of s.workspaces) {
    if (!ids.has(ws.sessionId)) continue;
    const list = wsBySession.get(ws.sessionId);
    if (list) list.push(ws);
    else wsBySession.set(ws.sessionId, [ws]);
  }

  const liveCmdsBySession = new Map<string, Command[]>();
  for (const cmd of s.commands) {
    if (!ids.has(cmd.sessionId) || !isLive(cmd)) continue;
    const list = liveCmdsBySession.get(cmd.sessionId);
    if (list) list.push(cmd);
    else liveCmdsBySession.set(cmd.sessionId, [cmd]);
  }

  const endedStats = new Map<string, { total: number; failed: number }>();
  for (const h of s.history) {
    if (!ids.has(h.sessionId)) continue;
    const cur = endedStats.get(h.sessionId) ?? { total: 0, failed: 0 };
    cur.total += 1;
    if (h.state === CommandState.FAILED) cur.failed += 1;
    endedStats.set(h.sessionId, cur);
  }

  const live: D7Sandbox[] = [];
  const ended: D7Sandbox[] = [];

  for (const sessionId of ids) {
    const session = sessionById.get(sessionId);
    const workspaces = wsBySession.get(sessionId) ?? [];
    const liveCommands = liveCmdsBySession.get(sessionId) ?? [];
    const stats = endedStats.get(sessionId) ?? { total: 0, failed: 0 };

    const activeWorkspace = workspaces.find((w) => w.state !== WorkspaceState.RELEASED) ?? workspaces[0];
    const serverCommand =
      liveCommands.find((c) => c.kind === "server" && c.state === CommandState.RUNNING) ??
      liveCommands.find((c) => c.kind === "server");

    const isSandboxLive =
      (session !== undefined ? session.endedAt === undefined : false) ||
      liveCommands.length > 0 ||
      workspaces.some((w) => w.state !== WorkspaceState.RELEASED);

    let cpuCores = 0;
    let memoryBytes = 0n;
    let swapBytes = 0n;
    for (const c of liveCommands) {
      cpuCores += c.cpuCores;
      memoryBytes += c.memoryBytes;
      swapBytes += c.swapBytes;
    }

    let diskBytes = 0n;
    for (const w of workspaces) {
      if (w.state !== WorkspaceState.RELEASED) {
        diskBytes += w.exclusiveBytes;
      }
    }

    const project = session?.project || activeWorkspace?.project || liveCommands[0]?.project || "";
    const agent = session?.agent || activeWorkspace?.agent || "dockyard7";
    const startedAt = session?.startedAt ?? activeWorkspace?.createdAt ?? liveCommands[0]?.queuedAt ?? 0n;
    const lastActiveAt = session?.lastActiveAt ?? activeWorkspace?.lastActiveAt ?? liveCommands[0]?.startedAt ?? startedAt;
    const endedAt = isSandboxLive ? undefined : session?.endedAt;
    const endReason = session?.endReason ?? "";

    const item: D7Sandbox = {
      sessionId,
      session,
      project,
      agent,
      live: isSandboxLive,
      workspaces,
      activeWorkspace,
      liveCommands,
      serverCommand,
      endedCommands: stats.total,
      failedCommands: stats.failed,
      cpuCores,
      memoryBytes,
      swapBytes,
      diskBytes,
      startedAt,
      lastActiveAt,
      endedAt,
      endReason,
      idleLeftMs: isSandboxLive && session ? idleLeftMs(session, now) : null,
    };

    if (isSandboxLive) live.push(item);
    else ended.push(item);
  }

  // Live: running server / live commands first, then most recently active.
  live.sort(
    (a, b) =>
      Number(b.liveCommands.length > 0) - Number(a.liveCommands.length > 0) ||
      cmpBig(b.lastActiveAt, a.lastActiveAt) ||
      a.sessionId.localeCompare(b.sessionId),
  );
  // Ended: most recently ended first.
  ended.sort(
    (a, b) =>
      cmpBig(b.endedAt ?? b.lastActiveAt, a.endedAt ?? a.lastActiveAt) ||
      a.sessionId.localeCompare(b.sessionId),
  );

  return { live, ended };
}
