import type { Command, CommandProgress, CommandState, FinishedCommand, Session, SessionWorkspace, Snapshot } from "../api";
import { isLive } from "./live";

/** A session nothing touches for this long is abandoned and ends (the controller's sessionIdle). */
export const SESSION_IDLE_MS = 60 * 60 * 1000;

/** working: a command runs or waits; idle: live, nothing running; ended. */
export type SessionState = "working" | "idle" | "ended";

export function sessionState(s: Snapshot, session: Session): SessionState {
  if (session.endedAt !== undefined) return "ended";
  return s.commands.some((c) => c.sessionId === session.id && isLive(c)) ? "working" : "idle";
}

/** A session's priority as `hotbed session priority` takes it: its word, or its number when it has none. */
export function priorityLabel(priority: number): string {
  return { [-10]: "low", 0: "normal", 10: "high", 20: "urgent" }[priority] ?? String(priority);
}

/** How long until an untouched live session is abandoned, in ms; 0 once it is due. */
export function idleLeftMs(session: Session, now: number | bigint): number {
  return Math.max(0, Number(session.lastActiveAt) + SESSION_IDLE_MS - Number(now));
}

/**
 * How a session stands, finely enough to filter the sessions page by: live
 * ones working or idle, ended ones by how they ended (abandoned after an idle
 * hour, at the end of a scheduled run, or by their agent).
 */
export type SessionStatus = "working" | "idle" | "abandoned" | "scheduled" | "ended";

export const SESSION_STATUS_LABEL: Record<SessionStatus, string> = {
  working: "working",
  idle: "idle",
  abandoned: "abandoned",
  scheduled: "scheduled run ended",
  ended: "ended by its agent",
};

export function sessionStatus(s: Snapshot, session: Session): SessionStatus {
  if (session.endedAt === undefined) return sessionState(s, session) === "working" ? "working" : "idle";
  if (session.endReason.startsWith("abandoned")) return "abandoned";
  return session.schedule ? "scheduled" : "ended";
}

/** The workspaces a session had on one node: those it still holds, and how many it released. */
export interface NodeWorkspaces {
  nodeId: string;
  live: SessionWorkspace[];
  released: number;
}

/**
 * A session's workspaces by node, nodes it still holds a workspace on first,
 * each in the order the session first used it. A long session forks many
 * workspaces over its life, nearly all released; listed one by one they bury
 * the few it holds.
 */
export function workspacesByNode(session: Session): NodeWorkspaces[] {
  const byNode = new Map<string, NodeWorkspaces>();
  for (const w of session.workspaces) {
    let g = byNode.get(w.nodeId);
    if (!g) {
      g = { nodeId: w.nodeId, live: [], released: 0 };
      byNode.set(w.nodeId, g);
    }
    if (w.releasedAt === undefined) g.live.push(w);
    else g.released++;
  }
  const groups = [...byNode.values()];
  return [...groups.filter((g) => g.live.length > 0), ...groups.filter((g) => g.live.length === 0)];
}

/** One command of a session, live or finished, as its timeline lists it. */
export interface SessionCommand {
  id: string;
  state: CommandState;
  kind: string;
  description: string;
  argv: string;
  args?: string[];
  /** The script piped into it (`hotbed shell < script`). */
  input: string;
  repoId: string;
  nodeId: string;
  workspaceId: string;
  /** When it started (or was queued, while it waits). */
  at: number;
  /** How long it ran; for a live command, so far. */
  seconds: number;
  exitCode: number | null;
  failure: string;
  coldSeconds: number | null;
  /** Why it waits or sleeps, while live. */
  reason: string;
  progress?: CommandProgress;
  url: string;
  bench: boolean;
  live: boolean;
}

/**
 * Every command of a session the cockpit knows, newest first: the live ones
 * and those that ended in the last day. A command that just ended can be in
 * both lists; its finished record wins.
 */
export function sessionCommands(s: Snapshot, sessionId: string): SessionCommand[] {
  const now = Number(s.now);
  const done = new Map<string, FinishedCommand>();
  for (const f of s.history) if (f.sessionId === sessionId) done.set(f.id, f);
  const rows: SessionCommand[] = [...done.values()].map((f) => ({
    id: f.id,
    state: f.state,
    kind: f.kind,
    description: f.description,
    argv: f.argv,
    input: f.input,
    repoId: f.repoId,
    nodeId: f.nodeId,
    workspaceId: f.workspaceId,
    at: Number(f.endedAt) - f.seconds * 1000,
    seconds: f.seconds,
    exitCode: f.exitCode ?? null,
    failure: f.failure,
    coldSeconds: f.coldSeconds ?? null,
    reason: "",
    progress: f.progress,
    url: "",
    bench: f.bench,
    live: false,
  }));
  for (const c of s.commands) {
    if (c.sessionId !== sessionId || done.has(c.id)) continue;
    rows.push(fromCommand(c, now));
  }
  return rows.sort((a, b) => b.at - a.at);
}

/** A session's commands as ListCommands gives them (from history), newest first. */
export function commandRows(commands: Command[], now: number): SessionCommand[] {
  return commands.map((c) => fromCommand(c, now)).sort((a, b) => b.at - a.at);
}

function fromCommand(c: Command, now: number): SessionCommand {
  const at = Number(c.startedAt ?? c.queuedAt);
  const end = c.endedAt !== undefined ? Number(c.endedAt) : now;
  return {
    id: c.id,
    state: c.state,
    kind: c.kind,
    description: c.description,
    argv: c.argv,
    args: c.args,
    input: c.input,
    repoId: c.repo,
    nodeId: c.nodeId,
    workspaceId: c.workspaceId,
    at,
    seconds: (end - at) / 1000,
    exitCode: c.exitCode ?? null,
    failure: "",
    coldSeconds: c.coldSeconds ?? null,
    reason: c.reason,
    progress: c.progress,
    url: c.url,
    bench: c.bench,
    live: isLive(c),
  };
}
