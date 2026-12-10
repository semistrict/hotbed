import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useMemo } from "react";
import { CommandState, WorkspaceState, useHotbedClients, type Session, type Snapshot } from "../api";
import { useActiveAgentsByThread } from "../lib/agents";
import { facetCounts, filterSearchRows } from "../lib/board";
import { nodeName, useSession } from "../lib/data";
import { cmpBig } from "../lib/format";
import { isLive } from "../lib/live";
import { useScopedSnapshot } from "../lib/project";
import {
  commandRows,
  idleLeftMs,
  SESSION_STATUS_LABEL,
  sessionCommands,
  sessionState,
  sessionStatus,
  workspacesByNode,
  type SessionStatus,
} from "../lib/sessions";

export interface SessionsViewModelOptions {
  q?: string;
  status?: SessionStatus;
  agent?: string;
  model?: string;
}

export function sessionSearchText(s: Snapshot, x: Session): string[] {
  return [
    x.id,
    x.schedule,
    x.t3codeThreadId,
    x.project,
    SESSION_STATUS_LABEL[sessionStatus(s, x)],
    x.agent,
    x.model,
    ...x.workspaces.flatMap((w) => [w.id, nodeName(s, w.nodeId)]),
    x.endReason,
  ];
}

function sessionRank(s: Snapshot, x: Session): number {
  return sessionState(s, x) === "working" ? 0 : 1;
}

/** Shared view model for the Sessions list (/sessions). */
export function useSessionsViewModel(opts: SessionsViewModelOptions = {}) {
  const { data: s, isLoading, isError, error, refetch } = useScopedSnapshot();
  const agentsByThread = useActiveAgentsByThread();
  const q = opts.q ?? "";

  const derived = useMemo(() => {
    if (!s) return null;
    const now = Number(s.now);
    const live = s.sessions.filter((x) => x.endedAt === undefined);
    const ended = s.sessions
      .filter((x) => x.endedAt !== undefined)
      .sort((a, b) => cmpBig(b.endedAt ?? 0n, a.endedAt ?? 0n));
    const working = live.filter((x) => sessionState(s, x) === "working").length;
    const abandoned = ended.filter((x) => x.endReason.startsWith("abandoned")).length;
    const failedToday = s.history.filter((c) => c.state === CommandState.FAILED).length;

    const keep = (x: Session) =>
      (!opts.status || sessionStatus(s, x) === opts.status) &&
      (!opts.agent || x.agent === opts.agent) &&
      (!opts.model || x.model === opts.model);

    const shownLive = filterSearchRows(live.filter(keep), q, (x) => sessionSearchText(s, x)).sort(
      (a, b) => sessionRank(s, a) - sessionRank(s, b) || cmpBig(a.lastActiveAt, b.lastActiveAt),
    );
    const shownEnded = filterSearchRows(ended.filter(keep), q, (x) => sessionSearchText(s, x));
    const filtering = q !== "" || Boolean(opts.status || opts.agent || opts.model);

    const statuses = facetCounts(s.sessions, (x) => sessionStatus(s, x)).map((f) => ({
      ...f,
      value: f.value as SessionStatus,
      label: SESSION_STATUS_LABEL[f.value as SessionStatus],
    }));

    return {
      s,
      now,
      live,
      ended,
      shownLive,
      shownEnded,
      working,
      abandoned,
      failedToday,
      runningNow: s.commands.filter(isLive).length,
      activeWorkspaces: s.workspaces.filter((w) => w.state !== WorkspaceState.RELEASED).length,
      agentHosts: new Set(live.map((x) => x.agent)).size,
      filtering,
      statuses,
      agents: facetCounts(s.sessions, (x) => x.agent),
      models: facetCounts(s.sessions, (x) => x.model),
    };
  }, [s, q, opts.status, opts.agent, opts.model]);

  return {
    snapshot: s,
    derived,
    agentsByThread,
    isLoading,
    isError,
    error,
    refetch,
  };
}

/** Shared view model for a single Session (/sessions/:id). */
export function useSessionDetailViewModel(id: string) {
  const clients = useHotbedClients();
  const qc = useQueryClient();
  const found = useSession(id);
  const agentsByThread = useActiveAgentsByThread();

  const fromHistory = found.state === "found" && !found.listed && found.session.endedAt !== undefined;
  const history = useQuery({
    queryKey: ["session-commands", id],
    queryFn: () => clients.workspaces.listCommands({ sessionId: id, ended: true, limit: 0 }),
    enabled: fromHistory,
    staleTime: Infinity,
    retry: false,
  });

  const endMut = useMutation({
    mutationFn: () => clients.sessions.endSession({ id }),
    onSuccess: () => {
      void qc.invalidateQueries({ queryKey: ["snapshot"] });
      void qc.invalidateQueries({ queryKey: ["session", id] });
    },
  });

  const detail = useMemo(() => {
    if (found.state !== "found") return null;
    const { s, session } = found;
    const now = Number(s.now);
    const rows = fromHistory
      ? commandRows(history.data?.commands ?? [], now)
      : sessionCommands(s, id);
    const failed = rows.filter((r) => r.state === CommandState.FAILED).length;
    const live = rows.filter((r) => r.live).length;
    const saved = rows.reduce(
      (n, r) => n + (!r.live && r.coldSeconds !== null ? Math.max(0, r.coldSeconds - r.seconds) : 0),
      0,
    );
    const spent = rows.reduce((n, r) => n + r.seconds, 0);
    const lasted = ((session.endedAt !== undefined ? Number(session.endedAt) : now) - Number(session.startedAt)) / 1000;
    const status = sessionStatus(s, session);
    const persistentAgent = session.t3codeThreadId ? agentsByThread.get(session.t3codeThreadId) : undefined;

    return {
      s,
      session,
      now,
      status,
      statusLabel: SESSION_STATUS_LABEL[status],
      isLive: session.endedAt === undefined,
      idleLeftMs: session.endedAt === undefined ? idleLeftMs(session, now) : 0,
      workspacesByNode: workspacesByNode(session),
      rows,
      failed,
      liveCount: live,
      savedSeconds: saved,
      spentSeconds: spent,
      lastedSeconds: lasted,
      persistentAgent,
    };
  }, [found, fromHistory, history.data, id, agentsByThread]);

  return {
    lookup: found,
    fromHistory,
    history,
    detail,
    endSession: endMut,
  };
}
