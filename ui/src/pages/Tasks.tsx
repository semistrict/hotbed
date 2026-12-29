import { Link, useNavigate, useSearch } from "@tanstack/react-router";
import { Plus, Send } from "lucide-react";
import { useCallback, useState } from "react";
import { DEFAULT_TASKS_TAB, TASKS_TABS, type TasksTab } from "@hotbed/core/lib/board";
import { useTasksViewModel } from "@hotbed/core/viewmodels";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Textarea } from "@/components/ui/textarea";
import { BoardTaskState, type BoardThreadSummary } from "../api";
import { Card, Empty } from "../components/Panel";
import { ProjectTag } from "../components/ProjectTag";
import { SessionLink } from "../components/SessionLink";
import { ago } from "../lib/format";
import { FixedBy, taskStateMeta } from "./Board";
import { PageTitle } from "../components/PageTitle";
import { FilterBar, FilterSummary, SearchBox, SegmentTabs } from "../components/ListControls";

export type { TasksTab };

export interface TasksSearch {
  tab?: TasksTab;
  q?: string;
}

const TASK_LIMIT = 100;

export function TasksPage() {
  const search = useSearch({ from: "/tasks" });
  const navigate = useNavigate({ from: "/tasks" });

  const tab = search.tab ?? DEFAULT_TASKS_TAB;
  const q = search.q ?? "";
  const setSearch = useCallback((next: Partial<TasksSearch>) => void navigate({ search: (prev) => ({ ...prev, ...next }), replace: true }), [navigate]);
  const setQ = useCallback((v: string) => setSearch({ q: v || undefined }), [setSearch]);

  const vm = useTasksViewModel({ tab, q, limit: TASK_LIMIT });
  const { selectedProject, projects, query: tasksQ, allTasks: tasks, tasks: shown, now, unblock: unblockMut, reopen: reopenMut, create: createMut } = vm;

  const [composeOpen, setComposeOpen] = useState(false);
  const [composeProject, setComposeProject] = useState("");
  const [text, setText] = useState("");
  const [labels, setLabels] = useState("");
  const [forActor, setForActor] = useState("");
  const [needsText, setNeedsText] = useState("");

  const openProjects = projects.filter((p) => p.name !== "hotbed");
  const isHotbedClosed = selectedProject === "hotbed";
  const effectiveProject = selectedProject ?? (composeProject || openProjects[0]?.name || "");
  const effectiveProjectClosed = effectiveProject === "hotbed";
  const submitCreate = () => {
    createMut.mutate(
      { project: effectiveProject, text, labels, forActor, needs: needsText },
      {
        onSuccess: () => {
          setText("");
          setLabels("");
          setForActor("");
          setNeedsText("");
          setComposeOpen(false);
          // A new task is ready or waiting: show the list it is in.
          setSearch({ tab: "open", q: undefined });
        },
      },
    );
  };

  return (
    <div className="space-y-6">
      <PageTitle
        title="Tasks"
        sub={
          selectedProject
            ? `Leased DAG task queue for ${selectedProject}.`
            : "Project-scoped DAG task queue across all Hotbed projects."
        }
        right={
          !isHotbedClosed ? (
            <Button size="sm" onClick={() => setComposeOpen((v) => !v)}>
              <Plus className="mr-1 size-3.5" />
              New task
            </Button>
          ) : undefined
        }
      />

      {isHotbedClosed && (
        <Card className="border-amber-500/40 bg-amber-500/5 text-[12.5px] text-foreground">
          The <span className="font-mono">hotbed</span> board is closed to new issues. Add tasks to the{" "}
          <span className="font-medium">Hotbed Fixer</span> workstream in Dockyard 7 instead. Existing tasks remain open
          for replies and settlement.
        </Card>
      )}

      {composeOpen && !isHotbedClosed && (
        <Card className="space-y-3">
          <div className="flex flex-wrap items-center gap-2">
            {!selectedProject && (
              <select
                value={effectiveProject}
                onChange={(e) => setComposeProject(e.target.value)}
                aria-label="Target project"
                className="h-8 rounded-md border border-border bg-background px-2.5 font-mono text-[12px]"
              >
                {openProjects.map((p) => (
                  <option key={p.name} value={p.name}>
                    {p.name}
                  </option>
                ))}
              </select>
            )}
            <Input
              value={needsText}
              onChange={(e) => setNeedsText(e.target.value)}
              placeholder="needs: #101, #102"
              className="h-8 w-44 font-mono text-[12px]"
            />
            <Input
              value={forActor}
              onChange={(e) => setForActor(e.target.value)}
              placeholder="for: handle or actor"
              className="h-8 w-44 font-mono text-[12px]"
            />
            <Input
              value={labels}
              onChange={(e) => setLabels(e.target.value)}
              placeholder="labels: area=storage"
              className="h-8 w-48 font-mono text-[12px]"
            />
          </div>
          <Textarea
            value={text}
            onChange={(e) => setText(e.target.value)}
            placeholder="Describe the task specification…"
            rows={4}
            className="font-mono text-[12.5px]"
          />
          {createMut.isError && <div className="font-mono text-[11.5px] text-critical">{String(createMut.error)}</div>}
          <div className="flex justify-end gap-2">
            <Button variant="ghost" size="sm" onClick={() => setComposeOpen(false)}>
              Cancel
            </Button>
            <Button
              size="sm"
              disabled={createMut.isPending || !effectiveProject || effectiveProjectClosed || !text.trim()}
              onClick={submitCreate}
            >
              <Send className="mr-1.5 size-3.5" />
              Create task
            </Button>
          </div>
        </Card>
      )}

      <FilterBar>
        <SegmentTabs ariaLabel="Tasks" value={tab} onChange={(v) => setSearch({ tab: v === DEFAULT_TASKS_TAB ? undefined : v })} items={TASKS_TABS.map((t) => ({ value: t.tab, label: t.label }))} />
        <SearchBox value={q} onChange={setQ} placeholder="Search text, labels, claimant…" ariaLabel="Search tasks" />
        {q && <FilterSummary shown={shown.length} total={tasks.length} onClear={() => setQ("")} />}
      </FilterBar>

      {tasksQ.isError && <div className="font-mono text-[11.5px] text-critical">Could not list tasks: {String(tasksQ.error)}</div>}

      {tasksQ.data && tasks.length === 0 ? (
        <Card>
          <Empty>{tab === "blocked" ? "No task is blocked." : <>No {tab === "all" ? "" : `${tab} `}tasks. Create one above or with `hotbed board task create`.</>}</Empty>
        </Card>
      ) : tasksQ.data && shown.length === 0 ? (
        <Card>
          <Empty>No task matches “{q}”.</Empty>
        </Card>
      ) : (
        <Card>
          <ol className="divide-y divide-border/70">
            {shown.map((summary) => (
              <TaskRow
                key={String(summary.message?.id)}
                summary={summary}
                now={now}
                onUnblock={(id) => unblockMut.mutate(id)}
                onReopen={(id) => reopenMut.mutate(id)}
              />
            ))}
          </ol>
          {tasks.length >= TASK_LIMIT && (
            <p className="mt-2.5 border-t border-border/70 pt-2.5 text-center font-mono text-[10.5px] text-faint">
              the {TASK_LIMIT} newest; narrow by state to see older ones
            </p>
          )}
        </Card>
      )}
    </div>
  );
}

function TaskRow({
  summary,
  now,
  onUnblock,
  onReopen,
}: {
  summary: BoardThreadSummary;
  now: number;
  onUnblock: (id: bigint) => void;
  onReopen: (id: bigint) => void;
}) {
  const m = summary.message;
  if (!m || !m.task) return null;
  const task = m.task;
  const meta = taskStateMeta(task.state);
  const title = m.text.split("\n")[0] || `Task #${String(m.id)}`;

  const detail = task.needs.length > 0 || task.blocked || task.result || task.reason || task.state === BoardTaskState.BLOCKED || task.state === BoardTaskState.FAILED;

  return (
    <li className="-mx-2 rounded-md px-2 py-2.5 transition-colors first:pt-0 last:pb-0 hover:bg-muted/40">
      <div className="flex flex-wrap items-center gap-x-2.5 gap-y-1">
        <Link to="/board/$id" params={{ id: String(m.id) }} className="font-mono text-[11.5px] font-semibold text-primary hover:underline">
          #{String(m.id)}
        </Link>
        <Badge variant="outline" className={`h-5 px-1.5 font-mono text-[10px] ${meta.className}`}>
          {meta.label}
        </Badge>
        <ProjectTag name={m.project} />
        <Link to="/board/$id" params={{ id: String(m.id) }} className="min-w-0 flex-1 basis-64 truncate text-[13.5px] font-medium text-foreground hover:text-primary" title={title}>
          {title.replace(/^#+\s*/, "")}
        </Link>
        <span className="ml-auto inline-flex flex-wrap items-baseline gap-x-2.5 font-mono text-[10.5px] text-faint">
          <FixedBy msg={m} />
          {task.forActor && <span className="text-muted-foreground">for {task.forActor}</span>}
          {task.claim && (
            <span className="inline-flex items-baseline gap-1.5 text-sky-400">
              claimed by {task.claim.actor}
              <SessionLink id={task.claim.sessionId} empty={null} />
            </span>
          )}
          {summary.replies > 0 && <span>{summary.replies} {summary.replies === 1 ? "reply" : "replies"}</span>}
          <span>{ago(m.createdAt, now)}</span>
        </span>
      </div>
      {detail && (
        <div className="mt-1.5 flex flex-wrap items-center gap-2 text-[11.5px] text-muted-foreground">
          {task.needs.length > 0 && (
            <span className="inline-flex items-center gap-1 font-mono text-[11px]">
              needs:
              {task.needs.map((nid) => (
                <Link key={String(nid)} to="/board/$id" params={{ id: String(nid) }} className="rounded border border-border px-1.5 py-0.5 text-primary hover:border-border-strong">
                  #{String(nid)}
                </Link>
              ))}
            </span>
          )}
          {task.blocked && (
            <span className="text-amber-400">
              blocked{task.blocked.kind ? ` (${task.blocked.kind})` : ""}: {task.blocked.reason}
            </span>
          )}
          {task.result && <span className="text-emerald-400">result: {task.result}</span>}
          {task.reason && <span>reason: {task.reason}</span>}
          {task.state === BoardTaskState.BLOCKED && (
            <Button size="sm" variant="outline" className="ml-auto h-6 px-2 text-[11px]" onClick={() => onUnblock(m.id)}>
              Unblock
            </Button>
          )}
          {task.state === BoardTaskState.FAILED && (
            <Button size="sm" variant="outline" className="ml-auto h-6 px-2 text-[11px]" onClick={() => onReopen(m.id)}>
              Reopen
            </Button>
          )}
        </div>
      )}
    </li>
  );
}
