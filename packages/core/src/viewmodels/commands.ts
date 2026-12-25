import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useMemo } from "react";
import {
  COMMAND_STATE_FROM_SLUG,
  CommandState,
  useHotbedClients,
  type Command,
  type CommandStateSlug,
  type FinishedCommand,
} from "../api";
import { nodeName, useCommand, useSnapshot } from "../lib/data";
import { endedExit, endedHow } from "../lib/exit";
import { cmpBig, duration } from "../lib/format";
import { isLive } from "../lib/live";
import { searchLog } from "../lib/logsearch";
import { useScopedSnapshot } from "../lib/project";
import { d7Sandboxes, nonD7Commands, nonD7History } from "../lib/sandboxes";
import { clusterNow, compiled, failureRate, savings } from "../lib/stats";

export const COMMAND_STATE_FILTERS: readonly { id: CommandStateSlug | "live"; label: string }[] = [
  { id: "live", label: "all live" },
  { id: "running", label: "running" },
  { id: "queued", label: "queued" },
  { id: "parked", label: "parked" },
  { id: "paused", label: "paused" },
];

export const INITIAL_COMMAND_HISTORY = 20;
export const MAX_COMMAND_HISTORY = 200;

export function commandStateOrder(s: CommandState): number {
  switch (s) {
    case CommandState.RUNNING:
      return 0;
    case CommandState.PARKED:
      return 1;
    case CommandState.PAUSED:
      return 2;
    case CommandState.QUEUED:
      return 3;
    case CommandState.SUCCEEDED:
      return 4;
    case CommandState.FAILED:
      return 5;
    case CommandState.CANCELLED:
      return 6;
    default:
      return 7;
  }
}

export interface CommandsViewModelOptions {
  state?: CommandStateSlug | "live";
  node?: string;
  repo?: string;
  outcome?: "failed" | "succeeded";
  showAll?: boolean;
}

/** Shared view model for the Commands list + 24h history and stats (/commands). */
export function useCommandsViewModel(opts: CommandsViewModelOptions = {}) {
  const { data: s, isLoading, isError, error, refetch } = useScopedSnapshot();
  const state = opts.state ?? "live";
  const node = opts.node;
  const repo = opts.repo;
  const outcome = opts.outcome;
  const showAll = opts.showAll ?? false;

  const derived = useMemo(() => {
    if (!s) return null;
    const commands = nonD7Commands(s);
    const history = nonD7History(s);
    const d7LiveCount = d7Sandboxes(s).live.length;

    const now = clusterNow(s);
    const running = commands.filter((c) => c.state === CommandState.RUNNING).length;
    const waiting = commands.filter((c) => c.state === CommandState.QUEUED);
    const parked = commands.filter((c) => c.state === CommandState.PARKED || c.state === CommandState.PAUSED).length;
    const servers = commands.filter((c) => c.kind === "server" && c.state === CommandState.RUNNING).length;

    const live = commands
      .filter((c) => (state === "live" ? isLive(c) : c.state === COMMAND_STATE_FROM_SLUG[state]))
      .filter((c) => !node || c.nodeId === node)
      .filter((c) => !repo || c.repo === repo)
      .sort((a, b) => commandStateOrder(a.state) - commandStateOrder(b.state) || cmpBig(a.queuedAt, b.queuedAt));

    const scopedHistory = history.filter((c) => (!repo || c.repoId === repo) && (!node || c.nodeId === node));
    const outcomeState = outcome ? COMMAND_STATE_FROM_SLUG[outcome] : undefined;
    const ended = scopedHistory.filter((c) => outcomeState === undefined || c.state === outcomeState).reverse();
    const day = savings(scopedHistory);
    const times = compiled(scopedHistory).map((c) => c.seconds);

    const reserved = s.nodes.reduce((n, x) => n + Number(x.reservedMemoryBytes), 0);
    const limit = showAll ? MAX_COMMAND_HISTORY : INITIAL_COMMAND_HISTORY;
    const oomKills = node || repo ? scopedHistory.filter((c) => c.failure === "oom").length : (s.totals24h?.oomKills ?? 0);
    const repoFailureCols = s.repos
      .filter((r) => scopedHistory.some((c) => c.repoId === r.id))
      .map((r) => ({ key: r.id, label: r.id, values: [failureRate(scopedHistory.filter((c) => c.repoId === r.id)) * 100] }));
    const historyToggleLabel = showAll
      ? `show latest ${INITIAL_COMMAND_HISTORY}`
      : ended.length > MAX_COMMAND_HISTORY
        ? `show latest ${MAX_COMMAND_HISTORY}`
        : `show all ${ended.length}`;

    return {
      s,
      now,
      nowMs: Number(s.now),
      d7LiveCount,
      running,
      waiting,
      parked,
      servers,
      live,
      scopedHistory,
      ended,
      visibleEnded: ended.slice(0, limit),
      limit,
      day,
      times,
      reserved,
      oomKills,
      repoFailureCols,
      historyToggleLabel,
      queueP95Label: duration(s.hourly[s.hourly.length - 1]?.queueWaitP95Seconds ?? 0),
    };
  }, [s, state, node, repo, outcome, showAll]);

  return {
    snapshot: s,
    derived,
    state,
    isLoading,
    isError,
    error,
    refetch,
  };
}

export interface CommandDetailViewModelOptions {
  logTail?: number;
  logQuery?: string;
}

/** Shared view model for a single Command (/commands/:id): metadata, live logs, and pause/resume/stop/start controls. */
export function useCommandDetailViewModel(id: string, opts: CommandDetailViewModelOptions = {}) {
  const clients = useHotbedClients();
  const qc = useQueryClient();
  const { data: s, isLoading: snapshotLoading, isError: snapshotError, error: snapErr, refetch } = useSnapshot();
  const lookup = useCommand(id);
  const logTail = opts.logTail ?? 2000;
  const logQuery = opts.logQuery ?? "";

  const live: Command | null = lookup.state === "found" ? lookup.live : null;
  const done: FinishedCommand | null = lookup.state === "found" ? lookup.done : null;
  const detail: Command | null = lookup.state === "found" ? lookup.detail : null;
  const running = Boolean(live && isLive(live));
  const isLoading = snapshotLoading || lookup.state === "pending";
  const isError = snapshotError || lookup.state === "failed";
  const error = snapshotError ? snapErr : lookup.state === "failed" ? lookup.error : null;

  const log = useQuery({
    queryKey: ["log", id, logTail],
    queryFn: () => clients.workspaces.getLogLines({ id, tail: logTail }),
    enabled: Boolean(id && (live || done)),
    refetchInterval: running ? 1500 : false,
  });

  const invalidate = () => {
    void qc.invalidateQueries({ queryKey: ["snapshot"] });
    void qc.invalidateQueries({ queryKey: ["command-detail", id] });
    void qc.invalidateQueries({ queryKey: ["log", id] });
  };

  const stopMut = useMutation({
    mutationFn: (comment?: string) =>
      clients.workspaces.stopCommand({ id, comment: comment?.trim() ?? "", diagnose: false }),
    onSuccess: invalidate,
  });

  const pauseMut = useMutation({
    mutationFn: (comment?: string) =>
      clients.workspaces.pauseCommand({ id, comment: comment?.trim() ?? "", diagnose: false }),
    onSuccess: invalidate,
  });

  const resumeMut = useMutation({
    mutationFn: (comment?: string) => clients.workspaces.resumeCommand({ id, comment: comment?.trim() ?? "" }),
    onSuccess: invalidate,
  });

  const startMut = useMutation({
    mutationFn: (comment?: string) => clients.workspaces.startCommand({ id, comment: comment?.trim() ?? "" }),
    onSuccess: invalidate,
  });

  const lines = log.data?.lines ?? [];
  const matches = useMemo(() => (logQuery.trim() ? searchLog(lines, logQuery) : []), [lines, logQuery]);

  const summary = useMemo(() => {
    if (!s || (!live && !done)) return null;
    const now = Number(s.now);
    const started = live
      ? Number(live.startedAt ?? live.queuedAt)
      : Number(done?.endedAt ?? s.now) - (done?.seconds ?? 0) * 1000;
    const ended = live?.endedAt !== undefined ? Number(live.endedAt) : done ? Number(done.endedAt) : null;
    const seconds = Math.max(0, ((ended ?? now) - started) / 1000);
    const state = live?.state ?? done?.state ?? CommandState.SUCCEEDED;
    const nodeId = live?.nodeId ?? done?.nodeId ?? "";

    return {
      id,
      argv: live?.argv ?? detail?.argv ?? done?.argv ?? "",
      description: live?.description || done?.description || "",
      kind: live?.kind ?? done?.kind ?? "build",
      state,
      running,
      nodeId,
      nodeHost: nodeId ? nodeName(s, nodeId) : "",
      repo: done?.repoId || live?.repo || "",
      sessionId: live?.sessionId ?? done?.sessionId ?? "",
      workspaceId: live?.workspaceId ?? done?.workspaceId ?? "",
      startedAt: started,
      endedAt: ended,
      seconds,
      coldSeconds: live?.coldSeconds ?? done?.coldSeconds ?? null,
      progress: live?.progress ?? done?.progress ?? null,
      reason: live?.reason ?? done?.reason ?? "",
      exitLabel: done ? endedExit(done) : live?.exitCode !== undefined ? String(live.exitCode) : null,
      howLabel: done && done.state === CommandState.FAILED ? endedHow(done) : null,
      canStop: running,
      canPause: live?.state === CommandState.RUNNING && !live.ssh,
      canResume: live?.state === CommandState.PAUSED || live?.state === CommandState.PARKED,
      canStart: live?.state === CommandState.QUEUED,
    };
  }, [s, live, done, detail, id, running]);

  return {
    snapshot: s,
    live,
    done,
    found: Boolean(live || done),
    summary,
    lines,
    matches,
    log,
    stop: stopMut,
    pause: pauseMut,
    resume: resumeMut,
    start: startMut,
    isLoading,
    isError,
    error,
    refetch: () => Promise.all([refetch(), log.refetch()]),
  };
}
