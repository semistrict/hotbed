import { BaseState, type Base, type Project, type Snapshot } from "../api";

/** A canonical remote as people say it: github.com/semistrict/hotbed → semistrict/hotbed. */
export function remoteName(remote: string): string {
  const parts = remote.split("/");
  return parts.length > 2 ? parts.slice(1).join("/") : remote;
}

/** The hotbed repos (by ID) a project holds: those whose remote it names. */
export function projectRepoIds(s: Snapshot, project: Project): Set<string> {
  return new Set(s.repos.filter((r) => project.repos.includes(r.remote)).map((r) => r.id));
}

/** The project holding a repo, if any. */
export function repoProject(s: Snapshot, repoId: string | null | undefined): string | null {
  if (!repoId) return null;
  const remote = s.repos.find((r) => r.id === repoId)?.remote;
  return s.projects.find((p) => remote !== undefined && p.repos.includes(remote))?.name ?? null;
}

/**
 * The cluster as one project sees it: its sessions and their workspaces,
 * commands and history; its bases, scheduled commands and base builds; the
 * feed's lines about any of those. The machines (nodes, their usage and the
 * cluster's totals) are everyone's and stay whole. Null, or a project the
 * snapshot lacks, is every project: the snapshot as it is.
 */
export function scope(s: Snapshot, name: string | null): Snapshot {
  const project = s.projects.find((p) => p.name === name);
  if (!project) return s;
  const repos = projectRepoIds(s, project);
  const sessionProject = new Map(s.sessions.map((x) => [x.id, x.project]));
  const sessions = s.sessions.filter((x) => x.project === project.name);
  // A command belongs to its project, or its session's; a base's build,
  // which no session has, to its repo's.
  const belongsTo = (directProject: string | null | undefined, sessionId: string, repoId: string | null) => {
    if (directProject) return directProject === project.name;
    const sp = sessionId ? sessionProject.get(sessionId) : "";
    if (sp) return sp === project.name;
    return Boolean(repoId) && repos.has(repoId!);
  };
  const workspaces = s.workspaces.filter((w) => w.project === project.name);
  const commands = s.commands.filter((c) => belongsTo(c.project, c.sessionId, c.repo));
  const history = s.history.filter((h) => belongsTo(h.project, h.sessionId, h.repoId));
  const workspaceIds = new Set(workspaces.map((w) => w.id));
  const commandIds = new Set([...commands.map((c) => c.id), ...history.map((h) => h.id)]);
  return {
    ...s,
    repos: s.repos.filter((r) => repos.has(r.id)),
    bases: s.bases.filter((b) => b.project === project.name),
    sessions,
    workspaces,
    commands,
    history,
    schedules: s.schedules.filter((sc) => sc.project === project.name),
    events: s.events.filter((e) => e.ref !== undefined && (e.ref.type === "command" ? commandIds.has(e.ref.id) : e.ref.type === "workspace" && workspaceIds.has(e.ref.id))),
    openQuestions: project.openQuestions,
    pendingMemories: s.globalPendingMemories + project.pendingMemories,
    openBoardTasks: project.openBoardTasks,
    blockedBoardTasks: project.blockedBoardTasks,
  };
}

/** The project a command belongs to: its session's, or its repo's when the session has none. */
export function commandProject(s: Snapshot, sessionId: string, repoId: string | null): string | null {
  if (sessionId) {
    const p = s.sessions.find((x) => x.id === sessionId)?.project;
    if (p) return p;
  }
  return repoProject(s, repoId);
}

/** How a project's bases stand, one place (node, and runtime when a node keeps bases in several) each. */
export interface BaseStandings {
  /** The newest generation of any of them. */
  generation: number;
  warm: string[];
  building: { place: string; progress: number }[];
  /** Places whose newest base failed to build. */
  failed: string[];
  /** Failed bases older than the newest of their place: superseded, kept as history. */
  earlierFailures: number;
}

/**
 * Bases summed up by where they are. A place lists once however many bases it
 * holds: a node rebuilds its base on every pull, and listing each failed
 * attempt named one node dozens of times.
 */
export function baseStandings(bases: readonly Base[], nodeName: (id: string) => string): BaseStandings {
  const runtimes = new Map<string, Set<string>>();
  for (const b of bases) runtimes.set(b.nodeId, (runtimes.get(b.nodeId) ?? new Set()).add(b.runtime));
  const place = (b: Base) => ((runtimes.get(b.nodeId)?.size ?? 0) > 1 && b.runtime ? `${nodeName(b.nodeId)} (${b.runtime})` : nodeName(b.nodeId));
  const byPlace = new Map<string, Base[]>();
  for (const b of bases) byPlace.set(place(b), [...(byPlace.get(place(b)) ?? []), b]);
  const out: BaseStandings = { generation: Math.max(0, ...bases.map((b) => b.generation)), warm: [], building: [], failed: [], earlierFailures: 0 };
  for (const [where, here] of [...byPlace.entries()].sort((a, b) => a[0].localeCompare(b[0]))) {
    const newest = here.reduce((a, b) => (b.generation > a.generation ? b : a));
    if (here.some((b) => b.state === BaseState.WARM)) out.warm.push(where);
    const building = here.find((b) => b.state === BaseState.BUILDING);
    if (building) out.building.push({ place: where, progress: building.progress });
    if (newest.state === BaseState.FAILED) out.failed.push(where);
    out.earlierFailures += here.filter((b) => b.state === BaseState.FAILED && b !== newest).length;
  }
  return out;
}
