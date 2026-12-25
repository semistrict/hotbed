import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useMemo } from "react";
import {
  BoardTaskState,
  projectScope,
  useHotbedClients,
  type BoardThreadSummary,
} from "../api";
import {
  filterSearchRows,
  parseLabelFilters,
  parseLabelInput,
  parseTaskNeeds,
  DEFAULT_TASKS_TAB,
  TASKS_TABS,
  taskSearchText,
  type TasksTab,
} from "../lib/board";
import { useSnapshot } from "../lib/data";
import { useProject } from "../lib/project";

export interface BoardViewModelOptions {
  q?: string;
  label?: string;
  by?: string;
  limit?: number;
}

/**
 * `ListBoardThreads` returns pages in chronological (oldest-first) order so
 * CLI output tails naturally; UI lists display newest activity first.
 */
export function orderBoardThreadsForDisplay(threads: readonly BoardThreadSummary[]): BoardThreadSummary[] {
  return [...threads].reverse();
}

/**
 * `ListBoardTasks({ latest: true })` returns the newest N tasks reversed back
 * into chronological order for CLI tailing; UI lists on latest tabs show the
 * newest tasks at the top while queue tabs (`open`, `ready`, …) keep FIFO order.
 */
export function orderBoardTasksForDisplay(tasks: readonly BoardThreadSummary[], latest: boolean): BoardThreadSummary[] {
  return latest ? [...tasks].reverse() : [...tasks];
}

/** Matches `BoardStore.reopenTask`, which only transitions `FAILED` tasks back to `READY`. */
export function canReopenBoardTask(state: BoardTaskState): boolean {
  return state === BoardTaskState.FAILED;
}

/** Closed-state archive tabs change infrequently; back off polling vs live queue tabs. */
export function tasksRefetchIntervalMs(tab: TasksTab): number {
  return tab === "completed" || tab === "failed" || tab === "canceled" ? 15_000 : 4000;
}

/** Shared view model for the Board threads list + posting new threads/tasks. */
export function useBoardViewModel(opts: BoardViewModelOptions = {}) {
  const clients = useHotbedClients();
  const [selectedProject] = useProject();
  const snap = useSnapshot();
  const qc = useQueryClient();

  const q = opts.q ?? "";
  const label = opts.label ?? "";
  const by = opts.by ?? "";
  const limit = opts.limit ?? 50;
  const projects = snap.data?.projects ?? [];

  const threadsQuery = useQuery({
    queryKey: ["board", "threads", selectedProject, q, label, by, limit],
    queryFn: () =>
      clients.board.listBoardThreads({
        scope: projectScope(selectedProject),
        text: q,
        labels: parseLabelFilters(label),
        by,
        limit,
      }),
    refetchInterval: 4000,
  });

  const refresh = () => {
    void qc.invalidateQueries({ queryKey: ["board"] });
    void qc.invalidateQueries({ queryKey: ["snapshot"] });
  };

  const postMut = useMutation<
    unknown,
    Error,
    {
      project: string;
      text: string;
      labels?: string;
      asTask?: boolean;
      forActor?: string;
      needs?: string;
      attachments?: string[];
    }
  >({
    mutationFn: async (input) => {
      const parsedLabels = input.labels ? parseLabelInput(input.labels) : {};
      if (input.asTask) {
        return clients.board.createBoardTask({
          project: input.project,
          text: input.text,
          labels: parsedLabels,
          forActor: (input.forActor ?? "").trim(),
          needs: input.needs ? parseTaskNeeds(input.needs) : [],
          attachmentIds: input.attachments ?? [],
        });
      }
      return clients.board.postBoardMessage({
        project: input.project,
        text: input.text,
        labels: parsedLabels,
        attachmentIds: input.attachments ?? [],
      });
    },
    onSuccess: refresh,
  });

  const threads = useMemo(
    () => orderBoardThreadsForDisplay(threadsQuery.data?.threads ?? []),
    [threadsQuery.data?.threads],
  );

  return {
    selectedProject,
    projects,
    now: Number(snap.data?.now ?? Date.now()),
    threads,
    query: threadsQuery,
    post: postMut,
    refetch: () => threadsQuery.refetch(),
  };
}

/** Shared view model for a single Board thread (/board/:id), its messages, reactions, and task actions. */
export function useBoardThreadViewModel(rawId: string | bigint | null | undefined) {
  const clients = useHotbedClients();
  const snap = useSnapshot();
  const qc = useQueryClient();

  const msgId = useMemo(() => {
    if (typeof rawId === "bigint") return rawId > 0n ? rawId : null;
    if (typeof rawId === "string" && /^\d+$/.test(rawId.trim())) {
      const n = BigInt(rawId.trim());
      return n > 0n ? n : null;
    }
    return null;
  }, [rawId]);

  const query = useQuery({
    queryKey: ["board", "thread", msgId ? msgId.toString() : ""],
    queryFn: () => clients.board.getBoardThread({ id: msgId! }),
    enabled: msgId !== null,
    refetchInterval: 3000,
  });

  const refresh = () => {
    void qc.invalidateQueries({ queryKey: ["board"] });
    void qc.invalidateQueries({ queryKey: ["snapshot"] });
  };

  const rootId = query.data?.message?.id ?? msgId;

  const replyMut = useMutation({
    mutationFn: (input: { text: string; labels?: string; attachments?: string[] }) =>
      clients.board.postBoardMessage({
        re: rootId!,
        text: input.text,
        labels: input.labels ? parseLabelInput(input.labels) : {},
        attachmentIds: input.attachments ?? [],
      }),
    onSuccess: refresh,
  });

  const reactMut = useMutation({
    mutationFn: (input: { id: bigint; emoji: string; remove?: boolean }) =>
      clients.board.reactBoardMessage({ id: input.id, emoji: input.emoji, remove: input.remove }),
    onSuccess: refresh,
  });

  const editMut = useMutation({
    mutationFn: (input: { id: bigint; text: string; ifRevision: bigint }) =>
      clients.board.editBoardMessage({ id: input.id, text: input.text, ifRevision: input.ifRevision }),
    onSuccess: refresh,
  });

  const deleteMut = useMutation({
    mutationFn: (id: bigint) => clients.board.deleteBoardMessage({ id }),
    onSuccess: refresh,
  });

  const convertToTaskMut = useMutation({
    mutationFn: () => clients.board.createBoardTask({ re: rootId! }),
    onSuccess: refresh,
  });

  const unblockTaskMut = useMutation({
    mutationFn: () => clients.board.unblockBoardTask({ id: rootId! }),
    onSuccess: refresh,
  });

  const reopenTaskMut = useMutation({
    mutationFn: () => clients.board.reopenBoardTask({ id: rootId! }),
    onSuccess: refresh,
  });

  const blockTaskMut = useMutation({
    mutationFn: (reason?: string) =>
      clients.board.blockBoardTask({ id: rootId!, reason: reason?.trim() || "held in app" }),
    onSuccess: refresh,
  });

  const cancelTaskMut = useMutation({
    mutationFn: (reason?: string) =>
      clients.board.cancelBoardTask({ id: rootId!, reason: reason?.trim() || "canceled in app" }),
    onSuccess: refresh,
  });

  const root = query.data?.message ?? null;
  return {
    msgId,
    now: Number(snap.data?.now ?? Date.now()),
    thread: query.data ?? null,
    root,
    replies: query.data?.replies ?? [],
    schedules: query.data?.schedules ?? [],
    task: root?.task ?? null,
    project: root?.project ?? "",
    query,
    reply: replyMut,
    react: reactMut,
    editMessage: editMut,
    deleteMessage: deleteMut,
    convertToTask: convertToTaskMut,
    unblockTask: unblockTaskMut,
    reopenTask: reopenTaskMut,
    blockTask: blockTaskMut,
    cancelTask: cancelTaskMut,
    refetch: () => query.refetch(),
  };
}

export interface TasksViewModelOptions {
  tab?: TasksTab;
  q?: string;
  limit?: number;
}

/** Shared view model for the Tasks DAG queue (/tasks). */
export function useTasksViewModel(opts: TasksViewModelOptions = {}) {
  const clients = useHotbedClients();
  const [selectedProject] = useProject();
  const snap = useSnapshot();
  const qc = useQueryClient();

  const tab: TasksTab = opts.tab ?? DEFAULT_TASKS_TAB;
  const q = opts.q ?? "";
  const limit = opts.limit ?? 100;
  const tabDef = TASKS_TABS.find((t) => t.tab === tab) ?? TASKS_TABS[0]!;
  const projects = snap.data?.projects ?? [];

  const latest = tab === "completed" || tab === "failed" || tab === "canceled" || tab === "all";
  const query = useQuery({
    queryKey: ["board", "tasks", selectedProject, tab, limit],
    queryFn: () =>
      clients.board.listBoardTasks({
        scope: projectScope(selectedProject),
        states: tabDef.states,
        includeAll: tabDef.includeAll,
        latest,
        limit,
      }),
    refetchInterval: tasksRefetchIntervalMs(tab),
  });

  const refresh = () => {
    void qc.invalidateQueries({ queryKey: ["board"] });
    void qc.invalidateQueries({ queryKey: ["snapshot"] });
  };

  const createMut = useMutation({
    mutationFn: (input: { project: string; text: string; labels?: string; forActor?: string; needs?: string }) =>
      clients.board.createBoardTask({
        project: input.project,
        text: input.text,
        labels: input.labels ? parseLabelInput(input.labels) : {},
        forActor: (input.forActor ?? "").trim(),
        needs: input.needs ? parseTaskNeeds(input.needs) : [],
      }),
    onSuccess: refresh,
  });

  const unblockMut = useMutation({
    mutationFn: (id: bigint) => clients.board.unblockBoardTask({ id }),
    onSuccess: refresh,
  });

  const reopenMut = useMutation({
    mutationFn: (id: bigint) => clients.board.reopenBoardTask({ id }),
    onSuccess: refresh,
  });

  const cancelMut = useMutation({
    mutationFn: (input: { id: bigint; reason?: string }) =>
      clients.board.cancelBoardTask({ id: input.id, reason: input.reason?.trim() || "canceled" }),
    onSuccess: refresh,
  });

  const allTasks: BoardThreadSummary[] = useMemo(
    () => orderBoardTasksForDisplay(query.data?.tasks ?? [], latest),
    [query.data?.tasks, latest],
  );
  const tasks = useMemo(() => filterSearchRows(allTasks, q, taskSearchText), [allTasks, q]);

  const canUnblock = (state: BoardTaskState) => state === BoardTaskState.BLOCKED;
  const canReopen = canReopenBoardTask;

  return {
    selectedProject,
    projects,
    tab,
    tabs: TASKS_TABS,
    now: Number(snap.data?.now ?? Date.now()),
    allTasks,
    tasks,
    query,
    create: createMut,
    unblock: unblockMut,
    reopen: reopenMut,
    cancel: cancelMut,
    canUnblock,
    canReopen,
    refetch: () => query.refetch(),
  };
}
