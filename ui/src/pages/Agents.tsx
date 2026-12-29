import { useQuery } from "@tanstack/react-query";
import { Link, useParams, useSearch, useNavigate } from "@tanstack/react-router";
import { ChevronRightIcon } from "lucide-react";
import { useEffect, useState } from "react";
import { Alert, AlertDescription } from "@/components/ui/alert";
import { Badge } from "@/components/ui/badge";
import { Collapsible, CollapsibleContent, CollapsibleTrigger } from "@/components/ui/collapsible";
import { Input } from "@/components/ui/input";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Tabs, TabsList, TabsTrigger } from "@/components/ui/tabs";
import {
  AGENT_ORDER_FROM_SLUG,
  clients,
  MemoryState,
  PersistentAgentState,
  type AgentOrderSlug,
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
import { StampLine } from "../components/StampLine";
import { T3ThreadTag } from "../components/T3ThreadTag";
import { AGENT_TAB_STATES, type AgentTab } from "../lib/agents";
import { ago, kib } from "../lib/format";
import { resolvePersistentAgentAvatarSeed } from "../lib/persistentAgentAvatar";
import { useScopedSnapshot } from "../lib/project";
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
    empty: "No historical active persistent agents. Persistent agents now live in Dockyard 7 workstreams.",
  },
  { tab: "archived", label: "Archived", empty: "No archived persistent agents." },
  { tab: "all", label: "All", empty: "No historical persistent agents." },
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

export function AgentsPage() {
  const { data: s } = useScopedSnapshot();
  if (!s) return null;
  return <AgentsView s={s} />;
}

export function AgentDetailPage() {
  const { id } = useParams({ from: "/agents/$id" });
  const { data: s } = useScopedSnapshot();
  const detail = useQuery({
    queryKey: ["agent", id],
    queryFn: () => clients.agents.showAgent({ ref: id }),
    refetchInterval: (q) => (q.state.status === "error" ? false : 30_000),
  });
  const messages = useQuery({
    queryKey: ["agent-messages", id],
    queryFn: () => clients.agents.listAgentMessages({ ref: id, limit: 50 }),
    enabled: Boolean(detail.data),
    refetchInterval: (q) => (q.state.status === "error" ? false : 30_000),
  });
  const agentMemories = useQuery({
    queryKey: ["agent-memories", id],
    queryFn: () => clients.memories.listMemories({ agent: id, states: [MemoryState.APPROVED] }),
    enabled: Boolean(detail.data),
    refetchInterval: (q) => (q.state.status === "error" ? false : 30_000),
  });
  if (!s) return null;
  return (
    <div className="space-y-6">
      <PageTitle
        title={detail.data ? detail.data.name : `Agent #${id}`}
        sub="Read-only historical Hotbed persistent agent record. Persistent agents have moved to Dockyard 7 workstreams."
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

  const listKey = ["agents", tab, sort, search.q ?? ""];
  const query = useQuery({
    queryKey: listKey,
    queryFn: () =>
      clients.agents.listAgents({
        states: AGENT_TAB_STATES[tab],
        query: search.q ?? "",
        order: AGENT_ORDER_FROM_SLUG[sort],
      }),
    refetchInterval: (q) => (q.state.status === "error" ? false : 30_000),
  });

  const agents = query.data?.agents ?? [];
  const currentTab = TABS.find((t) => t.tab === tab) ?? TABS[0]!;

  return (
    <div className="space-y-6">
      <PageTitle
        title="Persistent Agents (Read-only)"
        sub="Historical Hotbed persistent agents, messages, and agent-scoped memories. Creating, editing, or messaging Hotbed persistent agents is disabled; persistent agents now live in Dockyard 7 workstreams."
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

      {!query.isPending && agents.length === 0 ? (
        <Card>
          <Empty>{currentTab.empty}</Empty>
        </Card>
      ) : (
        <div className="space-y-3">
          {agents.map((agent) => (
            <AgentRow key={agent.id} agent={agent} s={s} />
          ))}
        </div>
      )}
    </div>
  );
}

function AgentRow({ agent, s }: { agent: PersistentAgent; s: Snapshot }) {
  const now = Number(s.now);
  const st = STATE_TAG[agent.state] ?? STATE_TAG[PersistentAgentState.ACTIVE];
  const seed = resolvePersistentAgentAvatarSeed(agent);

  return (
    <div className="rounded-xl border border-border bg-card/80 p-4 transition-colors hover:border-border-strong">
      <div className="flex items-start gap-3">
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

            <Link
              to="/agents/$id"
              params={{ id: String(agent.id) }}
              className="rounded-md border border-border px-2 py-1 font-mono text-[11px] text-muted-foreground hover:border-border-strong hover:text-foreground"
            >
              View history
            </Link>
          </div>

          <p className="text-[13px] leading-relaxed text-foreground/85">{agent.description}</p>

          <div className="flex flex-wrap items-center gap-x-3 gap-y-1 font-mono text-[10.5px] text-muted-foreground">
            <span>#{agent.id}</span>
            <span>rev {String(agent.revision)}</span>
            <span>updated {ago(agent.updatedAt, now)}</span>
            {agent.created && <span>created by {who(agent.created)}</span>}
          </div>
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
}) {
  const now = Number(s.now);
  const seed = resolvePersistentAgentAvatarSeed(agent);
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
        </div>
      </Card>

      <Card
        title="Historical agent-scoped memories"
        sub={
          memoryBudget
            ? `Read-only historical memories for ${agent.name} (${memoryBudget.count} entries · ${kib(memoryBudget.bytes)}). New coordinator notes live in Dockyard 7 workstreams.`
            : `Read-only historical memories scoped to ${agent.name}. New coordinator notes live in Dockyard 7 workstreams.`
        }
      >
        {memoriesError ? (
          <Alert variant="destructive">
            <AlertDescription>Could not load agent memories: {String(memoriesError)}</AlertDescription>
          </Alert>
        ) : memories.length === 0 ? (
          <Empty>No historical agent-scoped memories for this agent.</Empty>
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

      <Card title="Historical messages" sub="Read-only log of messages previously routed to this persistent agent through Hotbed.">
        {messagesError ? (
          <Alert variant="destructive">
            <AlertDescription>Could not load recent messages: {String(messagesError)}</AlertDescription>
          </Alert>
        ) : messages.length === 0 ? (
          <Empty>No historical messages recorded in Hotbed.</Empty>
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
