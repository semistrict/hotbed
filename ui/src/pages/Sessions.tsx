import { Link, useNavigate, useSearch } from "@tanstack/react-router";
import { useCallback } from "react";
import { filterTableRows, Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table";
import { CommandState, WorkspaceState, type Session, type Snapshot } from "../api";
import { ProjectTag } from "../components/ProjectTag";
import { Meter } from "../components/charts/Bars";
import { Card, Empty, StatTile } from "../components/Panel";
import { nodeName } from "../lib/data";
import { ago, cmpBig, duration } from "../lib/format";
import { isLive } from "../lib/live";
import { useProject, useScopedSnapshot } from "../lib/project";
import { idleLeftMs, SESSION_IDLE_MS, SESSION_STATUS_LABEL, sessionState, sessionStatus, workspacesByNode, type SessionStatus } from "../lib/sessions";
import { facetCounts, FacetSelect, FilterBar, FilterBarEnd, FilterSummary, SearchBox, ShowMore, usePaged } from "../components/ListControls";
import { SessionStateLabel } from "../components/SessionLink";
import { PageTitle } from "../components/PageTitle";
import { PersistentAgentAvatar } from "../components/PersistentAgentAvatar";
import { T3ThreadTag } from "../components/T3ThreadTag";
import { useActiveAgentsByThread } from "../lib/agents";
import { resolvePersistentAgentAvatarSeed } from "../lib/persistentAgentAvatar";

export function SessionsPage() {
  const { data: s } = useScopedSnapshot();
  if (!s) return null;
  return <Sessions s={s} />;
}

export interface SessionsSearch {
  q?: string;
  status?: SessionStatus;
  agent?: string;
  model?: string;
}

const ENDED_PAGE = 25;

function Sessions({ s }: { s: Snapshot }) {
  const search = useSearch({ from: "/sessions" });
  const navigate = useNavigate({ from: "/sessions" });
  const setSearch = useCallback((next: Partial<SessionsSearch>) => void navigate({ search: (prev) => ({ ...prev, ...next }), replace: true }), [navigate]);
  const setQ = useCallback((v: string) => setSearch({ q: v || undefined }), [setSearch]);
  const q = search.q ?? "";

  const now = Number(s.now);
  const live = s.sessions.filter((x) => x.endedAt === undefined);
  const ended = s.sessions.filter((x) => x.endedAt !== undefined).sort((a, b) => cmpBig(b.endedAt ?? 0n, a.endedAt ?? 0n));
  const working = live.filter((x) => sessionState(s, x) === "working").length;
  const abandoned = ended.filter((x) => x.endReason.startsWith("abandoned")).length;
  const failedToday = s.history.filter((c) => c.state === CommandState.FAILED).length;

  const keep = (x: Session) =>
    (!search.status || sessionStatus(s, x) === search.status) && (!search.agent || x.agent === search.agent) && (!search.model || x.model === search.model);
  const shownLive = filterTableRows(live.filter(keep), q, (x) => sessionSearchText(s, x));
  const shownEnded = filterTableRows(ended.filter(keep), q, (x) => sessionSearchText(s, x));
  const filtering = q !== "" || Boolean(search.status || search.agent || search.model);
  const endedPage = usePaged(shownEnded, ENDED_PAGE, JSON.stringify(search));
  const statuses = facetCounts(s.sessions, (x) => sessionStatus(s, x)).map((f) => ({ ...f, value: f.value as SessionStatus, label: SESSION_STATUS_LABEL[f.value as SessionStatus] }));

  return (
    <div className="space-y-6">
      <PageTitle
        title="Sessions"
        sub="Everything an agent runs belongs to a session: its workspaces, one per repo, and every command it runs in them. A session nothing touches for an hour is abandoned."
      />
      <div className="grid grid-cols-2 gap-3 sm:grid-cols-3 xl:grid-cols-6">
        <StatTile label="Live" value={live.length} tone="ember" foot={`${working} working, ${live.length - working} idle`} />
        <StatTile label="Ended today" value={ended.length} foot={`${abandoned} abandoned`} />
        <StatTile label="Commands today" value={s.history.length} foot={`${failedToday} failed`} />
        <StatTile label="Running now" value={s.commands.filter(isLive).length} foot="across live sessions" />
        <StatTile label="Workspaces" value={s.workspaces.filter((w) => w.state !== WorkspaceState.RELEASED).length} foot="forks held by sessions" />
        <StatTile label="Agents" value={new Set(live.map((x) => x.agent)).size} foot="machines with live sessions" />
      </div>
      <FilterBar>
        <SearchBox value={q} onChange={setQ} placeholder="Search session, thread, node, workspace…" ariaLabel="Search sessions" />
        {filtering && (
          <FilterSummary
            shown={shownLive.length + shownEnded.length}
            total={s.sessions.length}
            onClear={() => setSearch({ q: undefined, status: undefined, agent: undefined, model: undefined })}
          />
        )}
        <FilterBarEnd>
          <FacetSelect label="state" allLabel="any state" value={search.status} items={statuses} onChange={(status) => setSearch({ status })} />
          <FacetSelect label="agent" allLabel="any agent" value={search.agent} items={facetCounts(s.sessions, (x) => x.agent)} onChange={(agent) => setSearch({ agent })} />
          <FacetSelect label="model" allLabel="any model" value={search.model} items={facetCounts(s.sessions, (x) => x.model)} onChange={(model) => setSearch({ model })} />
        </FilterBarEnd>
      </FilterBar>
      <Card title={`Live${filtering ? ` · ${shownLive.length} of ${live.length}` : ""}`} sub="Working sessions first, then idle ones by how soon they would be abandoned">
        {live.length === 0 ? (
          <Empty>No live sessions. An agent starts one with hotbed session start.</Empty>
        ) : shownLive.length === 0 ? (
          <Empty>No live session matches these filters.</Empty>
        ) : (
          <SessionTable s={s} sessions={[...shownLive].sort((a, b) => rank(s, a) - rank(s, b) || cmpBig(a.lastActiveAt, b.lastActiveAt))} now={now} mode="live" />
        )}
      </Card>
      <Card title={`Ended in the last day${filtering ? ` · ${shownEnded.length} of ${ended.length}` : ""}`} sub="Newest first: by their agent, abandoned, or at the end of their scheduled run" delay={60}>
        {ended.length === 0 ? (
          <Empty>None yet.</Empty>
        ) : shownEnded.length === 0 ? (
          <Empty>No ended session matches these filters.</Empty>
        ) : (
          <>
            <SessionTable s={s} sessions={endedPage.visible} now={now} mode="ended" />
            <ShowMore shown={endedPage.shown} total={endedPage.total} step={ENDED_PAGE} onMore={endedPage.more} />
          </>
        )}
      </Card>
    </div>
  );
}

/** What a session's search matches: its name, thread, project, who ran it, and where. */
function sessionSearchText(s: Snapshot, x: Session): string[] {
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

// Working first; then, idle ones least recently touched, which are abandoned soonest.
function rank(s: Snapshot, x: Session): number {
  return sessionState(s, x) === "working" ? 0 : 1;
}

/** A session's commands today: running now, ended, and how many of those failed. */
interface CommandCounts {
  running: number;
  finished: number;
  failed: number;
}

function commandCounts(s: Snapshot): Map<string, CommandCounts> {
  const counts = new Map<string, CommandCounts>();
  const of = (id: string) => {
    let c = counts.get(id);
    if (!c) counts.set(id, (c = { running: 0, finished: 0, failed: 0 }));
    return c;
  };
  for (const c of s.history) {
    const n = of(c.sessionId);
    n.finished++;
    if (c.state === CommandState.FAILED) n.failed++;
  }
  for (const c of s.commands) if (isLive(c)) of(c.sessionId).running++;
  return counts;
}

const NO_COMMANDS: CommandCounts = { running: 0, finished: 0, failed: 0 };

export function SessionTable({ s, sessions, now, mode }: { s: Snapshot; sessions: Session[]; now: number; mode?: "live" | "ended" }) {
  // Every project's sessions say whose they are.
  const [project] = useProject();
  const lastColumn = mode === "live" ? "abandoned in" : mode === "ended" ? "ended" : "abandoned in · ended";
  const columns = ["session", ...(project ? [] : ["project"]), "state", "agent", "workspaces", "commands", "failed", "started", "last active", lastColumn];
  const counts = commandCounts(s);
  return (
    <>
      <div className="space-y-2.5 md:hidden">
        {sessions.map((x) => {
          const { running, finished, failed } = counts.get(x.id) ?? NO_COMMANDS;
          return (
            <div key={x.id} className={`rounded-xl border border-border/70 bg-background/40 p-3 font-mono text-[11px] ${x.endedAt !== undefined ? "text-muted-foreground" : ""}`}>
              <div className="flex flex-wrap items-baseline justify-between gap-2">
                <div className="flex flex-wrap items-baseline gap-2">
                  <Link to="/sessions/$id" params={{ id: x.id }} className="display text-[17px] font-medium text-foreground hover:text-primary">
                    {x.id}
                  </Link>
                  {!project && <ProjectTag name={x.project} />}
                </div>
                <SessionStateLabel s={s} session={x} />
              </div>
              <SessionTags session={x} className="mt-1 text-[10.5px] text-muted-foreground" />
              <div className="num mt-2 flex flex-wrap items-center gap-x-3 gap-y-1 text-[10.5px] text-muted-foreground">
                <span>{x.agent}</span>
                {x.model && <span className="rounded bg-muted px-1 py-0.5 text-foreground">{x.model}</span>}
                <span>
                  {running > 0 && <span className="text-primary">{running} live · </span>}
                  {finished} cmds
                </span>
                {failed > 0 && <span className="text-critical">{failed} failed</span>}
                <span className="text-faint">active {ago(x.lastActiveAt, now)}</span>
              </div>
              {x.workspaces.length > 0 && <WorkspaceChips s={s} session={x} className="mt-2 text-[10px]" />}
              <div className="mt-2.5 border-t border-border/60 pt-2 text-[10.5px]">
                <SessionEnd session={x} now={now} running="scheduled run · not abandoned while running" />
              </div>
            </div>
          );
        })}
      </div>

      <div className="hidden md:block">
        <Table filterable={false} className="text-[12px]">
          <TableHeader className="eyebrow">
            <TableRow className="border-border hover:bg-transparent">
              {columns.map((h) => (
                <TableHead key={h} className="h-auto px-2 py-2 font-normal text-muted-foreground">
                  {h}
                </TableHead>
              ))}
            </TableRow>
          </TableHeader>
          <TableBody className="num font-mono text-[11px]">
            {sessions.map((x) => {
              const { running, finished, failed } = counts.get(x.id) ?? NO_COMMANDS;
              return (
                <TableRow key={x.id} className={`border-border/60 align-top hover:bg-muted/60 ${x.endedAt !== undefined ? "text-muted-foreground" : ""}`}>
                  <TableCell className="max-w-[260px] px-2 py-2.5 whitespace-normal">
                    <div className="flex flex-wrap items-baseline gap-x-2 gap-y-0.5">
                      <Link to="/sessions/$id" params={{ id: x.id }} className="display text-[16px] font-medium text-foreground hover:text-primary">
                        {x.id}
                      </Link>
                      <SessionTags session={x} className="text-[10.5px] text-muted-foreground" />
                    </div>
                  </TableCell>
                  {!project && (
                    <TableCell className="px-2 py-2.5">
                      <ProjectTag name={x.project} />
                    </TableCell>
                  )}
                  <TableCell className="px-2 py-2.5">
                    <SessionStateLabel s={s} session={x} />
                  </TableCell>
                  <TableCell className="px-2 py-2.5 text-muted-foreground">
                    {x.agent}
                    {x.model && <span className="ml-1.5 rounded bg-muted px-1 py-0.5 text-[10.5px] text-foreground">{x.model}</span>}
                  </TableCell>
                  <TableCell className="max-w-[280px] px-2 py-2.5 whitespace-normal">
                    <WorkspaceChips s={s} session={x} />
                  </TableCell>
                  <TableCell className="px-2 py-2.5">
                    {running > 0 && <span className="text-primary">{running} live · </span>}
                    {finished}
                  </TableCell>
                  <TableCell className={`px-2 py-2.5 ${failed > 0 ? "text-critical" : "text-faint"}`}>{failed}</TableCell>
                  <TableCell className="px-2 py-2.5 text-muted-foreground">{ago(x.startedAt, now)}</TableCell>
                  <TableCell className="px-2 py-2.5 text-muted-foreground">{ago(x.lastActiveAt, now)}</TableCell>
                  <TableCell className="w-44 px-2 py-2.5">
                    <SessionEnd session={x} now={now} running="not while its run lasts" />
                  </TableCell>
                </TableRow>
              );
            })}
          </TableBody>
        </Table>
      </div>
    </>
  );
}

/** What a session belongs to besides its project: a persistent agent, a schedule, a T3 Code thread. */
function SessionTags({ session: x, className }: { session: Session; className?: string }) {
  const agentsByThread = useActiveAgentsByThread();
  const ag = x.t3codeThreadId ? agentsByThread.get(x.t3codeThreadId) : undefined;
  if (!ag && !x.schedule && !x.t3codeThreadId) return null;
  return (
    <span className={`inline-flex flex-wrap items-center gap-2 ${className ?? ""}`}>
      {ag && (
        <Link
          to="/agents/$id"
          params={{ id: String(ag.id) }}
          className="inline-flex items-center gap-1 rounded border border-border px-1.5 py-0.5 text-foreground hover:border-primary/50 hover:text-primary"
          title={ag.description}
        >
          <PersistentAgentAvatar seed={resolvePersistentAgentAvatarSeed(ag)} name={ag.name} size={14} />
          <span>{ag.name}</span>
        </Link>
      )}
      {x.schedule && (
        <Link to="/schedules" className="hover:text-primary" title="a run of this scheduled command">
          ⟳ {x.schedule}
        </Link>
      )}
      {x.t3codeThreadId && <T3ThreadTag id={x.t3codeThreadId} url={x.t3codeThreadUrl} />}
    </span>
  );
}

/**
 * A session's workspaces, one chip per node: the workspace it holds there (or
 * how many), and after them how many it forked and released. Live ones link
 * to their page when there is just one on the node.
 */
function WorkspaceChips({ s, session, className }: { s: Snapshot; session: Session; className?: string }) {
  const groups = workspacesByNode(session);
  const held = groups.filter((g) => g.live.length > 0);
  const releasedOnly = groups.filter((g) => g.live.length === 0);
  const released = groups.reduce((n, g) => n + g.released, 0);
  const known = new Set(s.workspaces.map((w) => w.id));
  return (
    <div className={`flex flex-wrap items-center gap-1.5 ${className ?? ""}`}>
      {held.map((g) => {
        const name = nodeName(s, g.nodeId);
        const only = g.live.length === 1 ? g.live[0]! : undefined;
        const cls = "rounded border border-border-strong px-1.5 py-0.5 text-foreground";
        const label = g.live.length > 1 ? `${name} ×${g.live.length}` : name;
        const title = g.live.map((w) => w.id).join(", ");
        return only && known.has(only.id) ? (
          <Link key={g.nodeId} to="/workspaces/$id" params={{ id: only.id }} className={`${cls} hover:border-primary/50 hover:text-primary`} title={title}>
            {label}
          </Link>
        ) : (
          <span key={g.nodeId} className={cls} title={title}>
            {label}
          </span>
        );
      })}
      {released > 0 && (
        <span
          className="text-faint"
          title={groups
            .filter((g) => g.released > 0)
            .map((g) => `${nodeName(s, g.nodeId)} ×${g.released}`)
            .join(", ")}
        >
          {held.length > 0 ? `+${released} released` : `${released} released on ${releasedOnly.map((g) => nodeName(s, g.nodeId)).join(", ")}`}
        </span>
      )}
    </div>
  );
}

/** When a session ended and how, or how long a live one has before it is abandoned. */
function SessionEnd({ session: x, now, running }: { session: Session; now: number; running: string }) {
  if (x.endedAt !== undefined) {
    return (
      <span className={x.endReason.startsWith("abandoned") ? "text-warning-ink" : "text-faint"}>
        {ago(x.endedAt, now)} · {endedHow(x)}
      </span>
    );
  }
  if (x.scheduleRunning) return <span className="text-muted-foreground">{running}</span>;
  return <IdleLeft left={idleLeftMs(x, now)} />;
}

/** Why a session ended, in a word or two. */
function endedHow(x: Session): string {
  if (x.endReason.startsWith("abandoned")) return "abandoned";
  if (x.schedule) return x.endReason.replace(/^its scheduled /, "");
  return "by its agent";
}

/**
 * How long a live session has before it is abandoned. The bar is the hour of
 * idleness it may have, filling as it goes unused: full is abandoned.
 */
export function IdleLeft({ left }: { left: number }) {
  return (
    <div>
      <div className={`mb-1 text-[10.5px] ${left < 10 * 60_000 ? "text-warning-ink" : "text-muted-foreground"}`}>{duration(left / 1000)} unless touched</div>
      <Meter value={1 - left / SESSION_IDLE_MS} />
    </div>
  );
}
