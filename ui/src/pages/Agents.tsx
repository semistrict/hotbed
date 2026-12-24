import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Link, useNavigate, useParams, useSearch } from "@tanstack/react-router";
import { ChevronRightIcon, Dices, Send } from "lucide-react";
import { useEffect, useMemo, useRef, useState } from "react";
import { Alert, AlertDescription } from "@/components/ui/alert";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Collapsible, CollapsibleContent, CollapsibleTrigger } from "@/components/ui/collapsible";
import { Input } from "@/components/ui/input";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Tabs, TabsList, TabsTrigger } from "@/components/ui/tabs";
import { Textarea } from "@/components/ui/textarea";
import {
  AGENT_ORDER_FROM_SLUG,
  clients,
  MemoryState,
  PersistentAgentState,
  placeBefore,
  type AgentOrderSlug,
  type ListAgentsResponse,
  type Memory,
  type MemoryBudget,
  type PersistentAgent,
  type Snapshot,
} from "../api";
import { PageTitle } from "../components/PageTitle";
import { Card, Empty } from "../components/Panel";
import { PersistentAgentAvatar } from "../components/PersistentAgentAvatar";
import { ProjectTag } from "../components/ProjectTag";
import { SessionLink } from "../components/SessionLink";
import { SortableList } from "../components/SortableList";
import { StampLine } from "../components/StampLine";
import { T3ThreadTag } from "../components/T3ThreadTag";
import { AGENT_TAB_STATES, type AgentTab } from "../lib/agents";
import { ago, kib } from "../lib/format";
import { resolvePersistentAgentAvatarSeed } from "../lib/persistentAgentAvatar";
import { useScopedSnapshot } from "../lib/project";
import { mergeLatestByRevision, useOptimisticReorder } from "../lib/rankedList";
import { who } from "../lib/stamps";

export interface AgentsSearch {
  tab?: AgentTab;
  sort?: AgentOrderSlug;
  q?: string;
}

const TABS: { tab: AgentTab; label: string; empty: string }[] = [
  {
    tab: "active",
    label: "Active",
    empty:
      "No active persistent agents yet. Turn a T3 Code session into one with `hotbed agent set --name ... -d ...`, or take over an existing role with `hotbed agent takeover REF`.",
  },
  { tab: "archived", label: "Archived", empty: "No archived persistent agents." },
  { tab: "all", label: "All", empty: "No persistent agents yet." },
];

const SORTS: { sort: AgentOrderSlug; label: string }[] = [
  { sort: "rank", label: "startup order" },
  { sort: "name", label: "name" },
  { sort: "newest", label: "newest" },
  { sort: "oldest", label: "oldest" },
  { sort: "updated", label: "recently changed" },
];

const STATE_TAG: Record<PersistentAgentState, { text: string; className: string }> = {
  [PersistentAgentState.UNSPECIFIED]: { text: "● active", className: "text-good-ink" },
  [PersistentAgentState.ACTIVE]: { text: "● active", className: "text-good-ink" },
  [PersistentAgentState.ARCHIVED]: { text: "⊘ archived", className: "text-faint" },
};

const ALL_PROJECTS = "__all__";

function randomSeed(): string {
  return `agent-${Math.random().toString(36).slice(2, 10)}`;
}

function useSettleAgents() {
  const qc = useQueryClient();
  return () =>
    Promise.all([
      qc.invalidateQueries({ queryKey: ["agents"] }),
      qc.invalidateQueries({ queryKey: ["agent"] }),
      qc.invalidateQueries({ queryKey: ["agent-messages"] }),
      qc.invalidateQueries({ queryKey: ["snapshot"] }),
    ]);
}

export function AgentsPage() {
  const { data: s } = useScopedSnapshot();
  if (!s) return null;
  return <AgentsView s={s} />;
}

export function AgentDetailPage() {
  const { id } = useParams({ from: "/agents/$id" });
  const navigate = useNavigate();
  const { data: s } = useScopedSnapshot();
  const detail = useQuery({
    queryKey: ["agent", id],
    queryFn: () => clients.agents.showAgent({ ref: id }),
    refetchInterval: (q) => (q.state.status === "error" ? false : 10_000),
  });
  const messages = useQuery({
    queryKey: ["agent-messages", id],
    queryFn: () => clients.agents.listAgentMessages({ ref: id, limit: 50 }),
    enabled: Boolean(detail.data),
    refetchInterval: (q) => (q.state.status === "error" ? false : 5000),
  });
  const agentMemories = useQuery({
    queryKey: ["agent-memories", id],
    queryFn: () => clients.memories.listMemories({ agent: id, states: [MemoryState.APPROVED] }),
    enabled: Boolean(detail.data),
    refetchInterval: (q) => (q.state.status === "error" ? false : 10_000),
  });
  if (!s) return null;
  return (
    <div className="space-y-6">
      <PageTitle
        title={detail.data ? detail.data.name : `Agent #${id}`}
        sub="Persistent agent identity, private memories, direct messaging, and revision history."
        right={
          <Link
            to="/agents"
            className="inline-block rounded-lg border border-border px-3 py-1.5 font-mono text-[11.5px] text-muted-foreground hover:border-border-strong hover:text-foreground"
          >
            ← all agents
          </Link>
        }
      />
      {detail.isError && (
        <Alert variant="destructive">
          <AlertDescription>{String(detail.error)}</AlertDescription>
        </Alert>
      )}
      {detail.data && (
        <AgentDetailCard
          agent={detail.data}
          messages={messages.data?.messages ?? []}
          messagesError={messages.isError ? messages.error : undefined}
          memories={agentMemories.data?.memories ?? []}
          memoriesError={agentMemories.isError ? agentMemories.error : undefined}
          memoryBudget={agentMemories.data?.budget}
          s={s}
          onDeleted={() => navigate({ to: "/agents" })}
        />
      )}
    </div>
  );
}

function AgentsView({ s }: { s: Snapshot }) {
  const search = useSearch({ from: "/agents" });
  const navigate = useNavigate({ from: "/agents" });
  const tab: AgentTab = search.tab ?? "active";
  const sort: AgentOrderSlug = search.sort ?? "rank";
  const [queryText, setQueryText] = useState(search.q ?? "");

  useEffect(() => {
    setQueryText(search.q ?? "");
  }, [search.q]);

  const setSearch = (patch: Partial<AgentsSearch>) => {
    navigate({
      search: (prev) => ({
        tab: patch.tab !== undefined ? (patch.tab === "active" ? undefined : patch.tab) : prev.tab,
        sort: patch.sort !== undefined ? (patch.sort === "rank" ? undefined : patch.sort) : prev.sort,
        q: patch.q !== undefined ? (patch.q || undefined) : prev.q,
      }),
      replace: true,
    });
  };

  // Persistent agents are visible across all projects by default (like Dockyard 7),
  // optionally narrowed when a specific project is selected in the top bar?
  // Show all projects by default and highlight the project tag; filter only if user searches.
  const listKey = ["agents", tab, sort, search.q ?? ""];
  const seenRef = useRef(new Map<number, PersistentAgent>());
  const reorder = useOptimisticReorder<"agents", ListAgentsResponse>({
    key: listKey,
    field: "agents",
    mutationKey: ["move-agent"],
    move: (id, beforeId) => clients.agents.moveAgent({ id, place: placeBefore(beforeId) }),
    invalidate: ["agents"],
  });

  const query = useQuery({
    queryKey: listKey,
    queryFn: () =>
      clients.agents.listAgents({
        states: AGENT_TAB_STATES[tab],
        query: search.q ?? "",
        order: AGENT_ORDER_FROM_SLUG[sort],
      }),
    refetchInterval: (q) => (reorder.moving || q.state.status === "error" ? false : 10_000),
  });

  const settle = useSettleAgents();
  const reorderable = tab === "active" && sort === "rank" && !(search.q ?? "").trim();

  const agents = useMemo(
    () => mergeLatestByRevision(seenRef.current, query.data?.agents ?? [], AGENT_TAB_STATES[tab]),
    [query.data?.agents, tab],
  );
  const currentTab = TABS.find((t) => t.tab === tab) ?? TABS[0]!;

  return (
    <div className="space-y-6">
      <PageTitle
        title="Persistent Agents"
        sub="Long-lived named T3 Code threads shared across every project. Turn a T3 Code session into a persistent agent with `hotbed agent set`, or take over an existing role with `hotbed agent takeover`."
      />

      <div className="flex flex-wrap items-center justify-between gap-3">
        <Tabs value={tab} onValueChange={(v) => setSearch({ tab: v as AgentTab })}>
          <TabsList>
            {TABS.map((t) => (
              <TabsTrigger key={t.tab} value={t.tab}>
                {t.label}
              </TabsTrigger>
            ))}
          </TabsList>
        </Tabs>

        <div className="flex flex-wrap items-center gap-2">
          <Input
            value={queryText}
            onChange={(e) => {
              const v = e.target.value;
              setQueryText(v);
              setSearch({ q: v });
            }}
            placeholder="Filter by name, slug, project, or thread…"
            className="h-8 w-64 font-mono text-[12px]"
          />
          <Select value={sort} onValueChange={(v) => setSearch({ sort: v as AgentOrderSlug })}>
            <SelectTrigger className="h-8 w-44 font-mono text-[11.5px]">
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              {SORTS.map((opt) => (
                <SelectItem key={opt.sort} value={opt.sort} className="font-mono text-[11.5px]">
                  sort: {opt.label}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
        </div>
      </div>

      {query.isError && (
        <Alert variant="destructive">
          <AlertDescription>{String(query.error)}</AlertDescription>
        </Alert>
      )}
      {reorder.error && (
        <Alert variant="destructive">
          <AlertDescription>{String(reorder.error)}</AlertDescription>
        </Alert>
      )}

      {!query.isPending && agents.length === 0 ? (
        <Card>
          <Empty>{currentTab.empty}</Empty>
        </Card>
      ) : (
        <SortableList
          items={agents}
          movable={reorderable}
          onMove={(id, before) => reorder.mutate({ id, before })}
          render={(agent, _i, { mover }) => (
            <AgentRow key={agent.id} agent={agent} s={s} handle={mover} onChanged={settle} />
          )}
        />
      )}
    </div>
  );
}

function AgentRow({
  agent,
  s,
  handle,
  onChanged,
}: {
  agent: PersistentAgent;
  s: Snapshot;
  handle?: React.ReactNode;
  onChanged: () => void;
}) {
  const now = Number(s.now);
  const st = STATE_TAG[agent.state] ?? STATE_TAG[PersistentAgentState.ACTIVE];
  const seed = resolvePersistentAgentAvatarSeed(agent);

  const archiveMut = useMutation({
    mutationFn: () => clients.agents.archiveAgent({ ref: String(agent.id), ifRevision: agent.revision }),
    onSuccess: onChanged,
  });
  const restoreMut = useMutation({
    mutationFn: () => clients.agents.restoreAgent({ ref: String(agent.id), ifRevision: agent.revision }),
    onSuccess: onChanged,
  });

  return (
    <div className="rounded-xl border border-border bg-card/80 p-4 transition-colors hover:border-border-strong">
      <div className="flex items-start gap-3">
        {handle && <div className="pt-1">{handle}</div>}
        <Link to="/agents/$id" params={{ id: String(agent.id) }} className="shrink-0">
          <PersistentAgentAvatar seed={seed} name={agent.name} size={36} className="rounded-lg" />
        </Link>
        <div className="min-w-0 flex-1 space-y-1.5">
          <div className="flex flex-wrap items-center justify-between gap-2">
            <div className="flex flex-wrap items-center gap-2">
              <Link
                to="/agents/$id"
                params={{ id: String(agent.id) }}
                className="text-[15px] font-semibold text-foreground hover:text-primary"
              >
                {agent.name}
              </Link>
              <code className="rounded bg-muted px-1.5 py-0.5 font-mono text-[11px] text-muted-foreground">
                {agent.slug}
              </code>
              <span className={`font-mono text-[11px] ${st.className}`}>{st.text}</span>
              {agent.project ? (
                <ProjectTag name={agent.project} />
              ) : (
                <Badge variant="outline" className="font-mono text-[10px]">
                  all projects
                </Badge>
              )}
              {agent.t3codeThreadId && (
                <T3ThreadTag id={agent.t3codeThreadId} url={agent.t3codeThreadUrl} className="font-mono text-[11px]" />
              )}
            </div>

            <div className="flex items-center gap-1.5">
              <Link
                to="/agents/$id"
                params={{ id: String(agent.id) }}
                className="rounded-md border border-border px-2 py-1 font-mono text-[11px] text-muted-foreground hover:border-border-strong hover:text-foreground"
              >
                Open / Send
              </Link>
              {agent.state === PersistentAgentState.ACTIVE ? (
                <Button
                  type="button"
                  variant="ghost"
                  size="sm"
                  className="h-7 px-2 font-mono text-[11px] text-muted-foreground"
                  disabled={archiveMut.isPending}
                  onClick={() => archiveMut.mutate()}
                >
                  Archive
                </Button>
              ) : (
                <Button
                  type="button"
                  variant="ghost"
                  size="sm"
                  className="h-7 px-2 font-mono text-[11px] text-good-ink"
                  disabled={restoreMut.isPending}
                  onClick={() => restoreMut.mutate()}
                >
                  Restore
                </Button>
              )}
            </div>
          </div>

          <p className="text-[13px] leading-relaxed text-foreground/85">{agent.description}</p>

          <div className="flex flex-wrap items-center gap-x-3 gap-y-1 font-mono text-[10.5px] text-muted-foreground">
            <span>#{agent.id}</span>
            <span>rev {String(agent.revision)}</span>
            <span>updated {ago(agent.updatedAt, now)}</span>
            {agent.created && <span>created by {who(agent.created)}</span>}
          </div>
          {(archiveMut.isError || restoreMut.isError) && (
            <p className="font-mono text-[11px] text-critical">
              {String(archiveMut.error ?? restoreMut.error)}
            </p>
          )}
        </div>
      </div>
    </div>
  );
}

function AgentDetailCard({
  agent,
  messages,
  messagesError,
  memories,
  memoriesError,
  memoryBudget,
  s,
  onDeleted,
}: {
  agent: PersistentAgent;
  messages: {
    id: number;
    senderSession: string;
    senderLogin: string;
    senderProject: string;
    senderT3codeThreadId: string;
    body: string;
    createdAt: bigint;
  }[];
  messagesError?: unknown;
  memories: Memory[];
  memoriesError?: unknown;
  memoryBudget?: MemoryBudget;
  s: Snapshot;
  onDeleted: () => void;
}) {
  const now = Number(s.now);
  const settle = useSettleAgents();
  const [editing, setEditing] = useState(false);
  const [name, setName] = useState(agent.name);
  const [slug, setSlug] = useState(agent.slug);
  const [description, setDescription] = useState(agent.description);
  const [avatarSeed, setAvatarSeed] = useState(agent.avatarSeed);
  const [project, setProject] = useState(agent.project || ALL_PROJECTS);

  const [msgText, setMsgText] = useState("");
  const [lastDelivery, setLastDelivery] = useState<string | null>(null);

  useEffect(() => {
    if (!editing) {
      setName(agent.name);
      setSlug(agent.slug);
      setDescription(agent.description);
      setAvatarSeed(agent.avatarSeed);
      setProject(agent.project || ALL_PROJECTS);
    }
  }, [agent, editing]);

  const seed = resolvePersistentAgentAvatarSeed({
    id: agent.id,
    slug: editing ? slug : agent.slug,
    name: editing ? name : agent.name,
    t3codeThreadId: agent.t3codeThreadId,
    avatarSeed: editing ? avatarSeed : agent.avatarSeed,
  });

  const sendMut = useMutation({
    mutationFn: () =>
      clients.agents.sendAgentMessage({
        ref: String(agent.id),
        body: msgText.trim(),
      }),
    onSuccess: (res) => {
      setMsgText("");
      setLastDelivery(`Sent message #${res.message?.id ?? "?"} (${res.delivery})`);
      void settle();
    },
  });

  const saveMut = useMutation({
    mutationFn: () =>
      clients.agents.editAgent({
        ref: String(agent.id),
        name: name.trim(),
        slug: slug.trim(),
        description: description.trim(),
        avatarSeed: avatarSeed.trim(),
        clearAvatarSeed: !avatarSeed.trim() && Boolean(agent.avatarSeed),
        global: project === ALL_PROJECTS,
        project: project === ALL_PROJECTS ? "" : project,
        ifRevision: agent.revision,
      }),
    onSuccess: () => {
      setEditing(false);
      void settle();
    },
  });

  const archiveMut = useMutation({
    mutationFn: () => clients.agents.archiveAgent({ ref: String(agent.id), ifRevision: agent.revision }),
    onSuccess: settle,
  });
  const restoreMut = useMutation({
    mutationFn: () => clients.agents.restoreAgent({ ref: String(agent.id), ifRevision: agent.revision }),
    onSuccess: settle,
  });
  const deleteMut = useMutation({
    mutationFn: () => clients.agents.deleteAgent({ ref: String(agent.id), ifRevision: agent.revision }),
    onSuccess: () => {
      void settle();
      onDeleted();
    },
  });

  const st = STATE_TAG[agent.state] ?? STATE_TAG[PersistentAgentState.ACTIVE];

  return (
    <div className="space-y-6">
      <Card>
        <div className="flex flex-wrap items-start gap-4">
          <PersistentAgentAvatar seed={seed} name={agent.name} size={56} className="rounded-xl" />
          <div className="min-w-64 flex-1 space-y-2">
            <div className="flex flex-wrap items-center gap-2">
              <h2 className="text-lg font-semibold text-foreground">{agent.name}</h2>
              <code className="rounded bg-muted px-1.5 py-0.5 font-mono text-[11.5px] text-muted-foreground">
                {agent.slug}
              </code>
              <span className={`font-mono text-[11.5px] ${st.className}`}>{st.text}</span>
              {agent.project ? (
                <ProjectTag name={agent.project} />
              ) : (
                <Badge variant="outline" className="font-mono text-[10.5px]">
                  all projects
                </Badge>
              )}
              {agent.t3codeThreadId && (
                <T3ThreadTag id={agent.t3codeThreadId} url={agent.t3codeThreadUrl} className="font-mono text-[11.5px]" />
              )}
            </div>
            <p className="text-[13.5px] leading-relaxed text-foreground/90">{agent.description}</p>
            <div className="flex flex-wrap items-center gap-x-4 gap-y-1 font-mono text-[11px] text-muted-foreground">
              <span>#{agent.id}</span>
              <span>rev {String(agent.revision)}</span>
              {agent.sessionId && (
                <span>
                  session <SessionLink id={agent.sessionId} />
                </span>
              )}
              {agent.previousT3codeThreadId && (
                <span>
                  prev thread <code className="text-foreground/80">{agent.previousT3codeThreadId}</code>
                </span>
              )}
              {agent.created && <StampLine verb="created" st={agent.created} now={now} />}
              {agent.edited && <StampLine verb="edited" st={agent.edited} now={now} />}
              {agent.archived && <StampLine verb="archived" st={agent.archived} now={now} />}
            </div>
          </div>

          <div className="flex flex-wrap items-center gap-2">
            <Button type="button" variant="outline" size="sm" onClick={() => setEditing((v) => !v)}>
              {editing ? "Cancel edit" : "Edit"}
            </Button>
            {agent.state === PersistentAgentState.ACTIVE ? (
              <Button
                type="button"
                variant="outline"
                size="sm"
                disabled={archiveMut.isPending}
                onClick={() => archiveMut.mutate()}
              >
                Archive
              </Button>
            ) : (
              <Button
                type="button"
                variant="outline"
                size="sm"
                disabled={restoreMut.isPending}
                onClick={() => restoreMut.mutate()}
              >
                Restore
              </Button>
            )}
            <Button
              type="button"
              variant="destructive"
              size="sm"
              disabled={deleteMut.isPending}
              onClick={() => {
                if (window.confirm(`Permanently delete persistent agent "${agent.name}"?`)) {
                  deleteMut.mutate();
                }
              }}
            >
              Delete
            </Button>
          </div>
        </div>

        {(archiveMut.isError || restoreMut.isError || deleteMut.isError) && (
          <Alert variant="destructive" className="mt-4">
            <AlertDescription>{String(archiveMut.error ?? restoreMut.error ?? deleteMut.error)}</AlertDescription>
          </Alert>
        )}

        {editing && (
          <div className="mt-5 space-y-3 border-t border-border pt-4">
            <div className="grid grid-cols-1 gap-3 sm:grid-cols-3">
              <div className="space-y-1">
                <label className="font-mono text-[11px] text-muted-foreground">Name</label>
                <Input value={name} onChange={(e) => setName(e.target.value)} maxLength={80} />
              </div>
              <div className="space-y-1">
                <label className="font-mono text-[11px] text-muted-foreground">Slug</label>
                <Input value={slug} onChange={(e) => setSlug(e.target.value)} className="font-mono text-[12px]" maxLength={64} />
              </div>
              <div className="space-y-1">
                <label className="font-mono text-[11px] text-muted-foreground">Avatar seed</label>
                <div className="flex gap-1.5">
                  <Input
                    value={avatarSeed}
                    onChange={(e) => setAvatarSeed(e.target.value)}
                    placeholder="default from name + thread"
                    className="font-mono text-[12px]"
                    maxLength={128}
                  />
                  <Button type="button" variant="outline" size="sm" onClick={() => setAvatarSeed(randomSeed())}>
                    <Dices className="size-3.5" />
                  </Button>
                </div>
              </div>
            </div>

            <div className="space-y-1">
              <label className="font-mono text-[11px] text-muted-foreground">Description</label>
              <Textarea value={description} onChange={(e) => setDescription(e.target.value)} rows={3} maxLength={1000} />
            </div>

            <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
              <div className="space-y-1">
                <label className="font-mono text-[11px] text-muted-foreground">Project</label>
                <Select value={project} onValueChange={(v) => setProject(v ?? ALL_PROJECTS)}>
                  <SelectTrigger className="font-mono text-[12px]">
                    <SelectValue />
                  </SelectTrigger>
                  <SelectContent>
                    <SelectItem value={ALL_PROJECTS} className="font-mono text-[12px]">
                      all projects (cross-project)
                    </SelectItem>
                    {s.projects.map((p) => (
                      <SelectItem key={p.name} value={p.name} className="font-mono text-[12px]">
                        {p.name}
                      </SelectItem>
                    ))}
                  </SelectContent>
                </Select>
              </div>
              <div className="space-y-1">
                <label className="font-mono text-[11px] text-muted-foreground">Handoff to another T3 Code thread</label>
                <p className="rounded-md border border-border/70 bg-muted/40 px-2.5 py-2 font-mono text-[11.5px] text-muted-foreground">
                  Run <code className="text-foreground">hotbed agent takeover {agent.slug}</code> from the new T3 Code session.
                </p>
              </div>
            </div>

            {saveMut.isError && (
              <Alert variant="destructive">
                <AlertDescription>{String(saveMut.error)}</AlertDescription>
              </Alert>
            )}

            <div className="flex justify-end gap-2">
              <Button type="button" variant="outline" size="sm" onClick={() => setEditing(false)}>
                Cancel
              </Button>
              <Button
                type="button"
                size="sm"
                disabled={saveMut.isPending || !name.trim() || !description.trim()}
                onClick={() => saveMut.mutate()}
              >
                {saveMut.isPending ? "Saving…" : "Save changes"}
              </Button>
            </div>
          </div>
        )}
      </Card>

      {agent.state === PersistentAgentState.ACTIVE && (
        <Card
          title="Send message"
          sub={
            agent.t3codeThreadId
              ? "Delivers directly to this agent's T3 Code thread via hotbed daemon (waking it if idle) and records a session event."
              : "Records a message and emits a session event to the agent's live Hotbed session."
          }
        >
          <div className="space-y-3">
            <Textarea
              value={msgText}
              onChange={(e) => setMsgText(e.target.value)}
              placeholder={`Message ${agent.name}…`}
              rows={3}
            />
            {sendMut.isError && (
              <Alert variant="destructive">
                <AlertDescription>{String(sendMut.error)}</AlertDescription>
              </Alert>
            )}
            <div className="flex items-center justify-between gap-2">
              <span className="font-mono text-[11px] text-muted-foreground">{lastDelivery ?? ""}</span>
              <Button
                type="button"
                size="sm"
                disabled={sendMut.isPending || !msgText.trim()}
                onClick={() => sendMut.mutate()}
              >
                <Send className="mr-1.5 size-3.5" />
                {sendMut.isPending ? "Sending…" : "Send message"}
              </Button>
            </div>
          </div>
        </Card>
      )}

      <Card
        title="Agent-scoped memories"
        sub={
          memoryBudget
            ? `Private working memories for ${agent.name} (${memoryBudget.count}/${memoryBudget.maxCount} · ${kib(memoryBudget.bytes)}/${kib(memoryBudget.maxBytes)}${memoryBudget.omitted > 0 ? ` · ${memoryBudget.omitted} omitted` : ""})`
            : `Private working memories scoped to ${agent.name} (survive compaction and takeover).`
        }
      >
        {memoriesError ? (
          <Alert variant="destructive">
            <AlertDescription>Could not load agent memories: {String(memoriesError)}</AlertDescription>
          </Alert>
        ) : memories.length === 0 ? (
          <Empty>
            No agent-scoped memories yet. This agent can save them with{" "}
            <code className="font-mono text-foreground">hotbed memory add --agent self --slug …</code>.
          </Empty>
        ) : (
          <div className="space-y-2">
            {memories.map((m) => (
              <div key={m.id} className="rounded-lg border border-border/70 bg-background/40 px-3 py-2">
                <div className="flex flex-wrap items-center gap-2 font-mono text-[11.5px]">
                  <Link
                    to="/memories/$id"
                    params={{ id: String(m.id) }}
                    className="font-semibold text-foreground hover:text-primary hover:underline"
                  >
                    {m.content?.slug ?? `#${m.id}`}
                  </Link>
                  <span className="text-[10.5px] text-faint">#{m.id}</span>
                  <span className="text-[10.5px] text-muted-foreground sm:ml-auto">updated {ago(m.updatedAt, now)}</span>
                </div>
                {m.content?.summary && <p className="mt-1 text-[12.5px] leading-snug text-foreground/85">{m.content.summary}</p>}
              </div>
            ))}
          </div>
        )}
      </Card>

      <Card title="Recent messages" sub="Messages routed to this persistent agent through Hotbed (`hotbed agent send` or Cockpit)">
        {messagesError ? (
          <Alert variant="destructive">
            <AlertDescription>Could not load recent messages: {String(messagesError)}</AlertDescription>
          </Alert>
        ) : messages.length === 0 ? (
          <Empty>No messages sent through Hotbed yet.</Empty>
        ) : (
          <div className="space-y-3">
            {messages.map((m) => (
              <div key={m.id} className="rounded-lg border border-border/70 bg-background/40 p-3">
                <div className="mb-1.5 flex flex-wrap items-center gap-2 font-mono text-[11px] text-muted-foreground">
                  <span className="text-foreground/85">#{m.id}</span>
                  <span>from {m.senderSession || m.senderLogin || "user"}</span>
                  {m.senderProject && <ProjectTag name={m.senderProject} />}
                  <span>{ago(m.createdAt, now)}</span>
                </div>
                <p className="whitespace-pre-wrap text-[13px] leading-relaxed text-foreground/90">{m.body}</p>
              </div>
            ))}
          </div>
        )}
      </Card>

      {agent.history.length > 0 && (
        <Collapsible>
          <CollapsibleTrigger className="group flex items-center gap-1.5 font-mono text-[12px] text-muted-foreground hover:text-foreground">
            <ChevronRightIcon className="size-3.5 transition-transform group-data-[panel-open]:rotate-90" />
            Revision history ({agent.history.length})
          </CollapsibleTrigger>
          <CollapsibleContent className="mt-3 space-y-2">
            {agent.history.map((c) => (
              <div
                key={String(c.seq)}
                className="flex flex-wrap items-baseline justify-between gap-2 rounded-lg border border-border/60 bg-card/50 px-3 py-2 font-mono text-[11.5px]"
              >
                <div className="flex flex-wrap items-center gap-2">
                  <span className="text-foreground">{c.what}</span>
                  {c.agent && (
                    <span className="text-muted-foreground">
                      rev {String(c.agent.revision)} · {c.agent.name} ({c.agent.slug})
                    </span>
                  )}
                </div>
                {c.by && <StampLine st={c.by} now={now} />}
              </div>
            ))}
          </CollapsibleContent>
        </Collapsible>
      )}
    </div>
  );
}
