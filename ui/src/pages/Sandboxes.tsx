import { Link } from "@tanstack/react-router";
import { useState } from "react";
import { filterTableRows, Table, TableBody, TableCell, TableFilterBar, TableHead, TableHeader, TableRow } from "@/components/ui/table";
import { CommandState, type Snapshot } from "../api";
import { Meter } from "../components/charts/Bars";
import { PageTitle } from "../components/PageTitle";
import { Card, Empty, StatTile } from "../components/Panel";
import { ProjectTag } from "../components/ProjectTag";
import { SessionLink } from "../components/SessionLink";
import { StateBadge } from "../components/StateBadges";
import { nodeName } from "../lib/data";
import { ago, bytes, duration } from "../lib/format";
import { useProject, useScopedSnapshot } from "../lib/project";
import { d7Sandboxes, type D7Sandbox } from "../lib/sandboxes";
import { SESSION_IDLE_MS } from "../lib/sessions";

export function SandboxesPage() {
  const { data: s } = useScopedSnapshot();
  if (!s) return null;
  return <Sandboxes s={s} />;
}

function Sandboxes({ s }: { s: Snapshot }) {
  const now = Number(s.now);
  const { live, ended } = d7Sandboxes(s);

  const runningServers = live.filter((sb) => sb.serverCommand?.state === CommandState.RUNNING).length;
  const totalCpu = live.reduce((sum, sb) => sum + sb.cpuCores, 0);
  const totalMem = live.reduce((sum, sb) => sum + Number(sb.memoryBytes), 0);
  const totalSwap = live.reduce((sum, sb) => sum + Number(sb.swapBytes), 0);
  const totalDisk = live.reduce((sum, sb) => sum + Number(sb.diskBytes), 0);
  const abandoned = ended.filter((sb) => sb.endReason.startsWith("abandoned")).length;

  return (
    <div className="space-y-6">
      <PageTitle
        title="Sandboxes"
        sub="Sandboxes created by d7 (dockyard7) and their t3-serve daemons. Excluded from the main Commands list; hotbed abandons an untouched sandbox session after an hour."
      />

      <div className="grid grid-cols-2 gap-3 sm:grid-cols-3 xl:grid-cols-5">
        <StatTile label="Live sandboxes" value={live.length} tone="ember" foot={`${runningServers} t3-serve running`} />
        <StatTile label="CPU" value={totalCpu.toFixed(2)} unit="cores" foot="across live sandboxes" />
        <StatTile label="Memory" value={bytes(totalMem)} foot={totalSwap > 0 ? `+ ${bytes(totalSwap)} swap` : "no swap"} />
        <StatTile label="Disk" value={bytes(totalDisk)} foot="exclusive workspace bytes" />
        <StatTile label="Ended (24h)" value={ended.length} foot={`${abandoned} abandoned`} />
      </div>

      <Card title={`${live.length} live`} sub="Active d7 sandboxes, their workspaces, servers, and time left until hotbed idle abandonment">
        {live.length === 0 ? (
          <Empty>No live d7 sandboxes right now.</Empty>
        ) : (
          <LiveSandboxTable s={s} rows={live} now={now} />
        )}
      </Card>

      <Card title={`${ended.length} ended in the last day`} sub="Stopped by d7 or abandoned after an hour idle" delay={60}>
        {ended.length === 0 ? (
          <Empty>No ended d7 sandboxes in the last 24 hours.</Empty>
        ) : (
          <EndedSandboxTable rows={ended} now={now} />
        )}
      </Card>
    </div>
  );
}

function LiveSandboxTable({ s, rows, now }: { s: Snapshot; rows: D7Sandbox[]; now: number }) {
  const [project] = useProject();
  const [query, setQuery] = useState("");

  const filtered = filterTableRows(rows, query, (sb) => [
    sb.sessionId,
    sb.project,
    sb.activeWorkspace?.id ?? "",
    sb.activeWorkspace ? nodeName(s, sb.activeWorkspace.nodeId) : "",
    sb.serverCommand?.id ?? "",
    sb.serverCommand?.description ?? "",
    sb.serverCommand?.url ?? "",
  ]);

  const columns = [
    "state",
    "sandbox",
    ...(project ? [] : ["project"]),
    "workspace",
    "node",
    "server",
    "cpu / mem",
    "disk",
    "last active",
    "abandoned in",
  ];

  return (
    <>
      <TableFilterBar
        value={query}
        onChange={setQuery}
        placeholder="Filter sandboxes…"
        shown={filtered.length}
        total={rows.length}
      />
      {filtered.length === 0 ? (
        <Empty>No sandboxes match “{query.trim()}”.</Empty>
      ) : (
        <>
          <div className="space-y-2.5 md:hidden">
            {filtered.map((sb) => {
              const host = sb.activeWorkspace ? nodeName(s, sb.activeWorkspace.nodeId) : "";
              return (
                <div key={sb.sessionId} className="rounded-xl border border-border/70 bg-background/40 p-3 font-mono text-[11px]">
                  <div className="flex flex-wrap items-center justify-between gap-2">
                    <div className="flex flex-wrap items-center gap-2">
                      {sb.serverCommand ? (
                        <StateBadge state={sb.serverCommand.state} />
                      ) : (
                        <span className="rounded-md bg-muted px-1.5 py-0.5 text-[10.5px] text-muted-foreground">idle</span>
                      )}
                      {!project && sb.project && <ProjectTag name={sb.project} />}
                    </div>
                    {host && (
                      <Link to="/nodes/$hostname" params={{ hostname: host }} className="text-[10.5px] text-muted-foreground hover:text-primary">
                        {host}
                      </Link>
                    )}
                  </div>

                  <div className="mt-2">
                    <SessionLink id={sb.sessionId} className="max-w-full truncate" />
                  </div>

                  <div className="num mt-2 flex flex-wrap items-center gap-x-3 gap-y-1 text-[10.5px] text-muted-foreground">
                    {sb.activeWorkspace && (
                      <Link to="/workspaces/$id" params={{ id: sb.activeWorkspace.id }} className="hover:text-primary">
                        ws {sb.activeWorkspace.id}
                      </Link>
                    )}
                    {sb.serverCommand && (
                      <Link to="/commands/$id" params={{ id: sb.serverCommand.id }} className="text-foreground hover:text-primary">
                        {sb.serverCommand.id}
                      </Link>
                    )}
                    <span>{sb.cpuCores.toFixed(2)}c</span>
                    <span>
                      {bytes(Number(sb.memoryBytes))}
                      {sb.swapBytes > 0n && <span className="text-faint"> + {bytes(Number(sb.swapBytes))} swap</span>}
                    </span>
                    {sb.diskBytes > 0n && <span>{bytes(Number(sb.diskBytes))} disk</span>}
                  </div>

                  <div className="mt-2.5 flex items-center justify-between gap-3 border-t border-border/60 pt-2 text-[10.5px]">
                    <span className="text-faint">active {ago(sb.lastActiveAt, now)}</span>
                    {sb.idleLeftMs !== null && <IdleLeft left={sb.idleLeftMs} />}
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
                {filtered.map((sb) => {
                  const host = sb.activeWorkspace ? nodeName(s, sb.activeWorkspace.nodeId) : "";
                  return (
                    <TableRow key={sb.sessionId} className="border-border/60 align-top hover:bg-muted/60">
                      <TableCell className="px-2 py-2.5">
                        {sb.serverCommand ? (
                          <StateBadge state={sb.serverCommand.state} />
                        ) : (
                          <span className="rounded-md bg-muted px-1.5 py-0.5 text-[10.5px] text-muted-foreground">idle</span>
                        )}
                      </TableCell>
                      <TableCell className="max-w-[280px] px-2 py-2.5 whitespace-normal">
                        <SessionLink id={sb.sessionId} />
                      </TableCell>
                      {!project && (
                        <TableCell className="px-2 py-2.5">
                          <ProjectTag name={sb.project} />
                        </TableCell>
                      )}
                      <TableCell className="px-2 py-2.5">
                        {sb.activeWorkspace ? (
                          <Link
                            to="/workspaces/$id"
                            params={{ id: sb.activeWorkspace.id }}
                            className="text-foreground hover:text-primary"
                          >
                            {sb.activeWorkspace.id}
                          </Link>
                        ) : (
                          <span className="text-faint">—</span>
                        )}
                      </TableCell>
                      <TableCell className="px-2 py-2.5 text-muted-foreground">
                        {host ? (
                          <Link to="/nodes/$hostname" params={{ hostname: host }} className="hover:text-primary">
                            {host}
                          </Link>
                        ) : (
                          <span className="text-faint">—</span>
                        )}
                      </TableCell>
                      <TableCell className="px-2 py-2.5">
                        {sb.serverCommand ? (
                          <div className="space-y-0.5">
                            <Link to="/commands/$id" params={{ id: sb.serverCommand.id }} className="block text-foreground hover:text-primary">
                              {sb.serverCommand.id}
                            </Link>
                            {sb.serverCommand.url && (
                              <a
                                href={sb.serverCommand.url}
                                target="_blank"
                                rel="noreferrer"
                                className="block text-[10.5px] text-primary hover:underline"
                              >
                                {sb.serverCommand.url.replace(/^https?:\/\//, "")} ↗
                              </a>
                            )}
                          </div>
                        ) : (
                          <span className="text-faint">—</span>
                        )}
                      </TableCell>
                      <TableCell className="px-2 py-2.5 text-muted-foreground">
                        <div>{sb.cpuCores.toFixed(2)}c · {bytes(Number(sb.memoryBytes))}</div>
                        {sb.swapBytes > 0n && <div className="text-[10px] text-faint">+ {bytes(Number(sb.swapBytes))} swap</div>}
                      </TableCell>
                      <TableCell className="px-2 py-2.5 text-muted-foreground">
                        {sb.diskBytes > 0n ? bytes(Number(sb.diskBytes)) : <span className="text-faint">—</span>}
                      </TableCell>
                      <TableCell className="px-2 py-2.5 text-muted-foreground">
                        {sb.lastActiveAt > 0n ? ago(sb.lastActiveAt, now) : <span className="text-faint">—</span>}
                      </TableCell>
                      <TableCell className="w-40 px-2 py-2.5">
                        {sb.idleLeftMs !== null ? <IdleLeft left={sb.idleLeftMs} /> : <span className="text-faint">—</span>}
                      </TableCell>
                    </TableRow>
                  );
                })}
              </TableBody>
            </Table>
          </div>
        </>
      )}
    </>
  );
}

function EndedSandboxTable({ rows, now }: { rows: D7Sandbox[]; now: number }) {
  const [project] = useProject();
  const [query, setQuery] = useState("");

  const filtered = filterTableRows(rows, query, (sb) => [
    sb.sessionId,
    sb.project,
    sb.endReason,
  ]);

  const columns = ["sandbox", ...(project ? [] : ["project"]), "commands", "started", "ended", "reason"];

  return (
    <>
      <TableFilterBar
        value={query}
        onChange={setQuery}
        placeholder="Filter ended sandboxes…"
        shown={filtered.length}
        total={rows.length}
      />
      {filtered.length === 0 ? (
        <Empty>No ended sandboxes match “{query.trim()}”.</Empty>
      ) : (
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
          <TableBody className="num font-mono text-[11px] text-muted-foreground">
            {filtered.map((sb) => (
              <TableRow key={sb.sessionId} className="border-border/60 align-top hover:bg-muted/60">
                <TableCell className="max-w-[280px] px-2 py-2.5 whitespace-normal">
                  <SessionLink id={sb.sessionId} />
                </TableCell>
                {!project && (
                  <TableCell className="px-2 py-2.5">
                    <ProjectTag name={sb.project} />
                  </TableCell>
                )}
                <TableCell className="px-2 py-2.5">
                  {sb.endedCommands}
                  {sb.failedCommands > 0 && <span className="ml-1.5 text-critical">({sb.failedCommands} failed)</span>}
                </TableCell>
                <TableCell className="px-2 py-2.5">{sb.startedAt > 0n ? ago(sb.startedAt, now) : "—"}</TableCell>
                <TableCell className="px-2 py-2.5">{sb.endedAt !== undefined ? ago(sb.endedAt, now) : "—"}</TableCell>
                <TableCell className="px-2 py-2.5">
                  <span className={sb.endReason.startsWith("abandoned") ? "text-warning-ink" : "text-faint"}>
                    {sb.endReason || "ended"}
                  </span>
                </TableCell>
              </TableRow>
            ))}
          </TableBody>
        </Table>
      )}
    </>
  );
}

function IdleLeft({ left }: { left: number }) {
  const frac = 1 - left / SESSION_IDLE_MS;
  return (
    <div className="space-y-1" title="Hotbed abandons a session after 1h with no RPC or proxy activity">
      <div className="flex justify-between text-[10.5px]">
        <span className={left < 10 * 60_000 ? "text-warning-ink" : "text-muted-foreground"}>
          {left === 0 ? "due" : `${duration(left / 1000)} unless touched`}
        </span>
      </div>
      <Meter value={frac} />
    </div>
  );
}
