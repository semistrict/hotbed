import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useMemo, useRef, useState } from "react";
import {
  placeBefore,
  projectScope,
  QUESTION_ORDER_FROM_SLUG,
  QuestionState,
  useHotbedClients,
  type ListQuestionsResponse,
  type Question,
  type QuestionOrderSlug,
} from "../api";
import { useProject, useScopedSnapshot } from "../lib/project";
import {
  chooseOption,
  chooseOwnWords,
  draftAnswer,
  draftOf,
  draftReady,
  EMPTY_DRAFT,
  inOutbox,
  TAB_STATES,
  takesAnswer,
  type Draft,
  type QuestionTab,
} from "../lib/questions";
import { mergeLatestByRevision, useOptimisticReorder } from "../lib/rankedList";

export const QUESTION_TABS: readonly { tab: QuestionTab; label: string; empty: string }[] = [
  { tab: "inbox", label: "Inbox", empty: "No legacy hotbed questions wait for you. New questions use D7 questions." },
  { tab: "outbox", label: "Outbox", empty: "Every answer has been picked up by an agent." },
  { tab: "handled", label: "Handled", empty: "No agent has acknowledged an answer yet." },
  { tab: "deleted", label: "Deleted", empty: "No question has been deleted." },
  { tab: "all", label: "All", empty: "No questions yet." },
];

export const QUESTION_SORTS: readonly { sort: QuestionOrderSlug; label: string }[] = [
  { sort: "rank", label: "your order" },
  { sort: "newest", label: "newest" },
  { sort: "oldest", label: "oldest" },
  { sort: "updated", label: "recently changed" },
];

export interface QuestionsViewModelOptions {
  tab?: QuestionTab;
  sort?: QuestionOrderSlug;
}

/** Polling interval for the Questions list tab: terminal tabs (handled/deleted) poll slowly. */
export function questionListRefetchMs(tab: QuestionTab): number {
  return tab === "handled" || tab === "deleted" ? 15_000 : 3000;
}

/** Whether a single question is in a terminal state (handled or deleted) and needs slow polling. */
export function isQuestionTerminal(state: QuestionState | undefined): boolean {
  return state === QuestionState.HANDLED || state === QuestionState.DELETED;
}

/** Shared view model for the Questions inbox/outbox/handled/deleted/all screen. */
export function useQuestionsViewModel(opts: QuestionsViewModelOptions = {}) {
  const clients = useHotbedClients();
  const { data: s } = useScopedSnapshot();
  const [project] = useProject();

  const tab: QuestionTab = opts.tab ?? "inbox";
  const canRank = tab === "inbox";
  const availableSorts = useMemo(
    () => (canRank ? [...QUESTION_SORTS] : QUESTION_SORTS.filter((o) => o.sort !== "rank")),
    [canRank],
  );
  const sort: QuestionOrderSlug =
    opts.sort && (canRank || opts.sort !== "rank") ? opts.sort : canRank ? "rank" : "newest";

  const key = ["questions", project, tab, sort] as const;
  const move = useOptimisticReorder<"questions", ListQuestionsResponse>({
    key,
    field: "questions",
    mutationKey: ["move-question"],
    move: (id, before) => clients.questions.moveQuestion({ id, place: placeBefore(before) }),
    invalidate: ["questions"],
  });

  const list = useQuery({
    queryKey: key,
    queryFn: () =>
      clients.questions.listQuestions({
        scope: projectScope(project),
        states: TAB_STATES[tab],
        order: QUESTION_ORDER_FROM_SLUG[sort],
      }),
    refetchInterval: move.moving ? false : questionListRefetchMs(tab),
    placeholderData: (prev, prevQuery) => (prevQuery?.queryKey[1] === project ? prev : undefined),
  });

  // Skip duplicate outbox query while already viewing the outbox tab, fetch only
  // 1 row since only `total` is needed for the badge count, and back off when empty.
  const outbox = useQuery({
    queryKey: ["questions", project, "outbox", "count"],
    queryFn: () =>
      clients.questions.listQuestions({
        scope: projectScope(project),
        states: TAB_STATES.outbox,
        order: QUESTION_ORDER_FROM_SLUG.newest,
        limit: 1,
      }),
    enabled: tab !== "outbox",
    refetchInterval: (q) => ((q.state.data?.total ?? 0) > 0 ? 5000 : 15_000),
  });

  const seenRef = useRef<{ project: string | null; map: Map<number, Question> }>({ project, map: new Map() });
  const rawQuestions = list.data?.questions;
  const questions = useMemo(() => {
    if (seenRef.current.project !== project) {
      seenRef.current = { project, map: new Map() };
    }
    const inProject = project ? (q: Question) => q.project === project : undefined;
    return rawQuestions ? mergeLatestByRevision(seenRef.current.map, rawQuestions, TAB_STATES[tab], inProject) : [];
  }, [rawQuestions, tab, project]);

  const counts: Partial<Record<QuestionTab, number>> = {
    inbox: s?.openQuestions,
    outbox: tab === "outbox" ? list.data?.total : outbox.data?.total,
  };

  return {
    snapshot: s,
    project,
    now: Number(s?.now ?? Date.now()),
    tab,
    sort,
    canRank,
    availableSorts,
    movable: canRank && sort === "rank",
    questions,
    counts,
    emptyMessage: QUESTION_TABS.find((t) => t.tab === tab)?.empty ?? "No questions.",
    list,
    move,
    refetch: () => Promise.all([list.refetch(), tab !== "outbox" ? outbox.refetch() : Promise.resolve()]),
  };
}

/** Shared view model for a single Question detail view (e.g. /questions/:id Universal Link). */
export function useQuestionDetailViewModel(id: number) {
  const clients = useHotbedClients();
  const { data: s } = useScopedSnapshot();
  const query = useQuery({
    queryKey: ["questions", "one", String(id)],
    queryFn: () => clients.questions.getQuestion({ id }),
    enabled: Number.isFinite(id) && id > 0,
    refetchInterval: (q) => (isQuestionTerminal(q.state.data?.state) ? 30_000 : 3000),
  });

  return {
    snapshot: s,
    now: Number(s?.now ?? Date.now()),
    question: query.data ?? null,
    history: query.data?.history ?? [],
    query,
    refetch: () => query.refetch(),
  };
}

/** Shared state machine & mutations for answering, dismissing, reopening, and editing a question. */
export function useQuestionActions(q: Question) {
  const clients = useHotbedClients();
  const qc = useQueryClient();

  // Empty except while the form shows: changing an answer loads it, sending one clears it.
  const [draft, setDraft] = useState<Draft>(EMPTY_DRAFT);
  const [changing, setChanging] = useState(false);
  const [dismissOpen, setDismissOpen] = useState(false);
  const [dismissReason, setDismissReason] = useState("");

  const settle = () =>
    Promise.all([
      qc.invalidateQueries({ queryKey: ["questions"] }),
      qc.invalidateQueries({ queryKey: ["snapshot"] }),
    ]);

  const closeForm = () => {
    setChanging(false);
    setDraft(EMPTY_DRAFT);
    setDismissOpen(false);
    setDismissReason("");
  };

  // Refetch before closing the form, so it gives way to the question as changed, never as it was.
  const finish = async () => {
    await settle();
    closeForm();
  };

  const answerMut = useMutation({
    mutationFn: (d: Draft) => clients.questions.answerQuestion({ id: q.id, answer: draftAnswer(d) }),
    onSuccess: finish,
    onError: settle,
  });

  const dismissMut = useMutation({
    mutationFn: (reason?: string) =>
      clients.questions.dismissQuestion({ id: q.id, reason: (reason ?? dismissReason).trim() }),
    onSuccess: finish,
    onError: settle,
  });

  const reopenMut = useMutation({
    mutationFn: () => clients.questions.reopenQuestion({ id: q.id }),
    onSuccess: finish,
    onError: settle,
  });

  const canAnswer = takesAnswer(q.state, changing);
  const editingAnswer = canAnswer && q.state !== QuestionState.OPEN;
  const canChange = inOutbox(q.state) && !changing;
  const canDismiss = canAnswer && q.state !== QuestionState.DISMISSED;
  const canReopen =
    q.state === QuestionState.ANSWERED ||
    q.state === QuestionState.DISMISSED ||
    q.state === QuestionState.HANDLED ||
    q.state === QuestionState.DELETED;

  const multiSelect = Boolean(q.prompt?.multiSelect);

  const pickOption = (label: string) => {
    const res = chooseOption(draft, label, multiSelect);
    setDraft(res.draft);
    if (res.submit && !editingAnswer) {
      answerMut.mutate(res.draft);
    }
  };

  const toggleOwnWords = () => {
    setDraft((d) => chooseOwnWords(d, multiSelect));
  };

  const submitDraft = () => {
    if (!draftReady(draft)) return;
    answerMut.mutate(draft);
  };

  const startEditingAnswer = () => {
    setDraft(q.answer ? draftOf(q.answer) : EMPTY_DRAFT);
    setChanging(true);
  };

  // Only the last thing tried may show its error: one that worked since makes an older failure moot.
  const latest = [answerMut, dismissMut, reopenMut].reduce((a, b) => (b.submittedAt > a.submittedAt ? b : a));
  const error = latest.error;
  const busy = answerMut.isPending || dismissMut.isPending || reopenMut.isPending;

  return {
    draft,
    setDraft,
    ready: draftReady(draft),
    editingAnswer,
    canAnswer,
    canChange,
    canDismiss,
    canReopen,
    dismissOpen,
    setDismissOpen,
    dismissReason,
    setDismissReason,
    pickOption,
    toggleOwnWords,
    submitDraft,
    startEditingAnswer,
    cancelEditingAnswer: closeForm,
    answer: answerMut,
    dismiss: dismissMut,
    reopen: reopenMut,
    busy,
    error,
  };
}
