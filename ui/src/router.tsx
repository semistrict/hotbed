import { createRootRoute, createRoute, createRouter, lazyRouteComponent, redirect } from "@tanstack/react-router";
import type { CommandStateSlug } from "./api";
import { Shell } from "./components/Shell";
import type { DocsTab } from "./lib/docsContent";
import { REVIEWS_TABS, type ReviewsTab } from "./lib/reviews";
import { keepScrollWithinPage } from "./lib/scroll";
import type { SessionStatus } from "./lib/sessions";
import type { AgentsSearch } from "./pages/Agents";
import type { BenchmarkCompareSearch } from "./pages/BenchmarkCompare";
import type { BenchmarkDetailSearch } from "./pages/BenchmarkDetail";
import type { BenchmarksSearch } from "./pages/Benchmarks";
import type { BoardSearch } from "./pages/Board";
import type { CIRunSearch, CIRunTab } from "./pages/CIRun";
import type { DaemonLogsSearch } from "./pages/DaemonLogs";
import type { DocsSearch } from "./pages/Docs";
import type { MemoriesSearch } from "./pages/Memories";
import { NotFound } from "./pages/NotFound";
import type { QuestionsSearch } from "./pages/Questions";
import type { ReviewSearch, ReviewViewMode } from "./pages/Review";
import type { ReviewsSearch } from "./pages/Reviews";
import type { SessionsSearch } from "./pages/Sessions";
import type { SettingsSearch, SettingsTab } from "./pages/Settings";
import type { SkillsSearch } from "./pages/Skills";
import type { TasksSearch, TasksTab } from "./pages/Tasks";

const AdminAgentPage = lazyRouteComponent(() => import("./pages/AdminAgent"), "AdminAgentPage");
const AgentDetailPage = lazyRouteComponent(() => import("./pages/Agents"), "AgentDetailPage");
const AgentsPage = lazyRouteComponent(() => import("./pages/Agents"), "AgentsPage");
const BenchmarkComparePage = lazyRouteComponent(() => import("./pages/BenchmarkCompare"), "BenchmarkComparePage");
const BenchmarkDetailPage = lazyRouteComponent(() => import("./pages/BenchmarkDetail"), "BenchmarkDetailPage");
const BenchmarksPage = lazyRouteComponent(() => import("./pages/Benchmarks"), "BenchmarksPage");
const BoardPage = lazyRouteComponent(() => import("./pages/Board"), "BoardPage");
const BoardThreadPage = lazyRouteComponent(() => import("./pages/Board"), "BoardThreadPage");
const CIPage = lazyRouteComponent(() => import("./pages/CI"), "CIPage");
const CIRunPage = lazyRouteComponent(() => import("./pages/CIRun"), "CIRunPage");
const CommandPage = lazyRouteComponent(() => import("./pages/Command"), "CommandPage");
const CommandsPage = lazyRouteComponent(() => import("./pages/Commands"), "CommandsPage");
const DaemonLogsPage = lazyRouteComponent(() => import("./pages/DaemonLogs"), "DaemonLogsPage");
const DocsPage = lazyRouteComponent(() => import("./pages/Docs"), "DocsPage");
const MemoriesPage = lazyRouteComponent(() => import("./pages/Memories"), "MemoriesPage");
const MemoryDetailPage = lazyRouteComponent(() => import("./pages/Memories"), "MemoryDetailPage");
const NodePage = lazyRouteComponent(() => import("./pages/Node"), "NodePage");
const NodesPage = lazyRouteComponent(() => import("./pages/Nodes"), "NodesPage");
const OrganizationPage = lazyRouteComponent(() => import("./pages/Organization"), "OrganizationPage");
const OverviewPage = lazyRouteComponent(() => import("./pages/Overview"), "OverviewPage");
const ProjectsPage = lazyRouteComponent(() => import("./pages/Projects"), "ProjectsPage");
const QuestionDetailPage = lazyRouteComponent(() => import("./pages/Questions"), "QuestionDetailPage");
const QuestionsPage = lazyRouteComponent(() => import("./pages/Questions"), "QuestionsPage");
const ReviewPage = lazyRouteComponent(() => import("./pages/Review"), "ReviewPage");
const ReviewsPage = lazyRouteComponent(() => import("./pages/Reviews"), "ReviewsPage");
const SandboxesPage = lazyRouteComponent(() => import("./pages/Sandboxes"), "SandboxesPage");
const SchedulesPage = lazyRouteComponent(() => import("./pages/Schedules"), "SchedulesPage");
const SessionPage = lazyRouteComponent(() => import("./pages/Session"), "SessionPage");
const SessionsPage = lazyRouteComponent(() => import("./pages/Sessions"), "SessionsPage");
const SettingsPage = lazyRouteComponent(() => import("./pages/Settings"), "SettingsPage");
const SkillDetailPage = lazyRouteComponent(() => import("./pages/Skills"), "SkillDetailPage");
const SkillsPage = lazyRouteComponent(() => import("./pages/Skills"), "SkillsPage");
const TasksPage = lazyRouteComponent(() => import("./pages/Tasks"), "TasksPage");
const WorkspacePage = lazyRouteComponent(() => import("./pages/Workspace"), "WorkspacePage");

const DOCS_TABS: readonly DocsTab[] = ["getting-started", "workflows", "reference"];

function isDocsTab(v: unknown): v is DocsTab {
  return typeof v === "string" && (DOCS_TABS as readonly string[]).includes(v);
}

/** A free-text query param: its string, or undefined when absent or empty. */
function text(v: unknown): string | undefined {
  return typeof v === "string" && v ? v : undefined;
}

const root = createRootRoute({ component: Shell, notFoundComponent: NotFound });

// Projects are the cockpit's home: what sessions work on, what questions are
// about, and the repos and workspaces under them. The project chosen scopes
// every page but the machines' own.
const projects = createRoute({ getParentRoute: () => root, path: "/", component: ProjectsPage });
const board = createRoute({
  getParentRoute: () => root,
  path: "/board",
  component: BoardPage,
  validateSearch: (s: Record<string, unknown>): BoardSearch => ({
    q: typeof s.q === "string" && s.q ? s.q : undefined,
    label: typeof s.label === "string" && s.label ? s.label : undefined,
    by: typeof s.by === "string" && s.by ? s.by : undefined,
  }),
});
const boardThread = createRoute({
  getParentRoute: () => root,
  path: "/board/$id",
  component: BoardThreadPage,
});
const TASK_TABS: readonly TasksTab[] = ["open", "ready", "claimed", "blocked", "waiting", "completed", "failed", "canceled", "all"];
const tasks = createRoute({
  getParentRoute: () => root,
  path: "/tasks",
  component: TasksPage,
  validateSearch: (s: Record<string, unknown>): TasksSearch => ({
    tab: typeof s.tab === "string" && TASK_TABS.includes(s.tab as TasksTab) ? (s.tab as TasksTab) : undefined,
    q: text(s.q),
  }),
});
const SESSION_STATUSES: readonly SessionStatus[] = ["working", "idle", "abandoned", "scheduled", "ended"];
const sessions = createRoute({
  getParentRoute: () => root,
  path: "/sessions",
  component: SessionsPage,
  validateSearch: (s: Record<string, unknown>): SessionsSearch => ({
    q: text(s.q),
    status: typeof s.status === "string" && SESSION_STATUSES.includes(s.status as SessionStatus) ? (s.status as SessionStatus) : undefined,
    agent: text(s.agent),
    model: text(s.model),
  }),
});
const session = createRoute({ getParentRoute: () => root, path: "/sessions/$id", component: SessionPage });
const sandboxes = createRoute({ getParentRoute: () => root, path: "/sandboxes", component: SandboxesPage });
const reviews = createRoute({
  getParentRoute: () => root,
  path: "/reviews",
  component: ReviewsPage,
  validateSearch: (s: Record<string, unknown>): ReviewsSearch => ({
    tab: typeof s.tab === "string" && REVIEWS_TABS.includes(s.tab as ReviewsTab) ? (s.tab as ReviewsTab) : undefined,
    q: text(s.q),
    model: text(s.model),
  }),
});
const REVIEW_VIEWS: readonly ReviewViewMode[] = ["walkthrough", "files", "findings"];
const review = createRoute({
  getParentRoute: () => root,
  path: "/reviews/$id",
  component: ReviewPage,
  validateSearch: (s: Record<string, unknown>): ReviewSearch => ({
    view: typeof s.view === "string" && REVIEW_VIEWS.includes(s.view as ReviewViewMode) ? (s.view as ReviewViewMode) : undefined,
    step: positive(s.step),
    file: text(s.file),
  }),
});
const schedules = createRoute({ getParentRoute: () => root, path: "/schedules", component: SchedulesPage });
const benchmarks = createRoute({
  getParentRoute: () => root,
  path: "/benchmarks",
  component: BenchmarksPage,
  validateSearch: (s: Record<string, unknown>): BenchmarksSearch => ({
    q: text(s.q),
    kind: text(s.kind),
    suite: text(s.suite),
    host: text(s.host),
    branch: text(s.branch),
    isolated: s.isolated === true || s.isolated === "1" || s.isolated === "true" ? true : undefined,
  }),
});
const benchmarkCompare = createRoute({
  getParentRoute: () => root,
  path: "/benchmarks/compare",
  component: BenchmarkComparePage,
  validateSearch: (s: Record<string, unknown>): BenchmarkCompareSearch => ({
    baseline: text(s.baseline),
    candidate: text(s.candidate),
    suite: text(s.suite),
    q: text(s.q),
  }),
});
const benchmarkDetail = createRoute({
  getParentRoute: () => root,
  path: "/benchmarks/$id",
  component: BenchmarkDetailPage,
  validateSearch: (s: Record<string, unknown>): BenchmarkDetailSearch => ({
    suite: text(s.suite),
    q: text(s.q),
  }),
});
const ciRuns = createRoute({ getParentRoute: () => root, path: "/ci", component: CIPage });
const CI_RUN_TABS: readonly CIRunTab[] = ["dag", "logs", "blobs", "annotations"];
const ciRun = createRoute({
  getParentRoute: () => root,
  path: "/ci/$id",
  component: CIRunPage,
  validateSearch: (s: Record<string, unknown>): CIRunSearch => ({
    tab: typeof s.tab === "string" && CI_RUN_TABS.includes(s.tab as CIRunTab) ? (s.tab as CIRunTab) : undefined,
    job: typeof s.job === "string" && s.job ? s.job : undefined,
  }),
});
const TABS = ["inbox", "outbox", "handled", "deleted", "all"];
const SORTS = ["rank", "newest", "oldest", "updated"];
const questions = createRoute({
  getParentRoute: () => root,
  path: "/questions",
  component: QuestionsPage,
  validateSearch: (s: Record<string, unknown>): QuestionsSearch => ({
    tab: typeof s.tab === "string" && TABS.includes(s.tab) ? (s.tab as QuestionsSearch["tab"]) : undefined,
    sort: typeof s.sort === "string" && SORTS.includes(s.sort) ? (s.sort as QuestionsSearch["sort"]) : undefined,
  }),
});
const questionDetail = createRoute({ getParentRoute: () => root, path: "/questions/$id", component: QuestionDetailPage });
const MEMORY_TABS = ["active", "history", "all"];
const MEMORY_SCOPES = ["all", "global", "project", "agent"];
const MEMORY_SORTS = ["rank", "newest", "oldest", "updated", "slug"];
const memories = createRoute({
  getParentRoute: () => root,
  path: "/memories",
  component: MemoriesPage,
  validateSearch: (s: Record<string, unknown>): MemoriesSearch => ({
    tab:
      s.tab === "approved"
        ? "active"
        : typeof s.tab === "string" && MEMORY_TABS.includes(s.tab)
          ? (s.tab as MemoriesSearch["tab"])
          : undefined,
    scope: typeof s.scope === "string" && MEMORY_SCOPES.includes(s.scope) ? (s.scope as MemoriesSearch["scope"]) : undefined,
    sort: typeof s.sort === "string" && MEMORY_SORTS.includes(s.sort) ? (s.sort as MemoriesSearch["sort"]) : undefined,
    q: typeof s.q === "string" && s.q ? s.q : undefined,
  }),
});
const memoryDetail = createRoute({
  getParentRoute: () => root,
  path: "/memories/$id",
  component: MemoryDetailPage,
});
const SKILL_TABS = ["active", "archived", "all"];
const SKILL_SCOPES = ["all", "global", "project"];
const SKILL_SORTS = ["rank", "newest", "oldest", "updated", "name"];
const skills = createRoute({
  getParentRoute: () => root,
  path: "/skills",
  component: SkillsPage,
  validateSearch: (s: Record<string, unknown>): SkillsSearch => ({
    tab: typeof s.tab === "string" && SKILL_TABS.includes(s.tab) ? (s.tab as SkillsSearch["tab"]) : undefined,
    scope: typeof s.scope === "string" && SKILL_SCOPES.includes(s.scope) ? (s.scope as SkillsSearch["scope"]) : undefined,
    sort: typeof s.sort === "string" && SKILL_SORTS.includes(s.sort) ? (s.sort as SkillsSearch["sort"]) : undefined,
    q: typeof s.q === "string" && s.q ? s.q : undefined,
  }),
});
const skillDetail = createRoute({
  getParentRoute: () => root,
  path: "/skills/$id",
  component: SkillDetailPage,
});
const AGENT_TABS = ["active", "archived", "all"];
const AGENT_SORTS = ["rank", "name", "newest", "oldest", "updated"];
const agents = createRoute({
  getParentRoute: () => root,
  path: "/agents",
  component: AgentsPage,
  validateSearch: (s: Record<string, unknown>): AgentsSearch => ({
    tab: typeof s.tab === "string" && AGENT_TABS.includes(s.tab) ? (s.tab as AgentsSearch["tab"]) : undefined,
    sort: typeof s.sort === "string" && AGENT_SORTS.includes(s.sort) ? (s.sort as AgentsSearch["sort"]) : undefined,
    q: typeof s.q === "string" && s.q ? s.q : undefined,
  }),
});
const agentDetail = createRoute({
  getParentRoute: () => root,
  path: "/agents/$id",
  component: AgentDetailPage,
});
const overview = createRoute({ getParentRoute: () => root, path: "/cluster", component: OverviewPage });
const adminExplorer = createRoute({ getParentRoute: () => root, path: "/admin-explorer", component: AdminAgentPage });
const adminAgent = createRoute({
  getParentRoute: () => root,
  path: "/admin-agent",
  beforeLoad: () => {
    throw redirect({ to: "/admin-explorer" });
  },
});
const organization = createRoute({ getParentRoute: () => root, path: "/org", component: OrganizationPage });
const docs = createRoute({
  getParentRoute: () => root,
  path: "/docs",
  component: DocsPage,
  validateSearch: (s: Record<string, unknown>): DocsSearch => ({
    tab: isDocsTab(s.tab) ? s.tab : undefined,
    q: typeof s.q === "string" && s.q ? s.q : undefined,
  }),
});
const SETTINGS_TABS: readonly SettingsTab[] = ["freshen", "runtime", "vm", "system", "git", "cloud", "json"];
const settings = createRoute({
  getParentRoute: () => root,
  path: "/settings",
  component: SettingsPage,
  validateSearch: (s: Record<string, unknown>): SettingsSearch => ({
    scope: typeof s.scope === "string" && s.scope.trim() ? s.scope.trim() : undefined,
    tab: typeof s.tab === "string" && SETTINGS_TABS.includes(s.tab as SettingsTab) ? (s.tab as SettingsTab) : undefined,
  }),
});
const nodes = createRoute({ getParentRoute: () => root, path: "/nodes", component: NodesPage });
const node = createRoute({ getParentRoute: () => root, path: "/nodes/$hostname", component: NodePage });
const LOG_SINCELIST = ["15m", "1h", "24h", "7d", "all"];
const daemonLogs = createRoute({
  getParentRoute: () => root,
  path: "/logs",
  component: DaemonLogsPage,
  validateSearch: (s: Record<string, unknown>): DaemonLogsSearch => ({
    source: typeof s.source === "string" && s.source ? s.source : undefined,
    level: s.level === "warn" || s.level === "error" ? s.level : undefined,
    since: typeof s.since === "string" && LOG_SINCELIST.includes(s.since) ? (s.since as DaemonLogsSearch["since"]) : undefined,
  }),
});

// Workspaces live under Projects -> Repos; keep /workspaces redirecting cleanly
// and /workspaces/$id as the detail view.
const workspaces = createRoute({
  getParentRoute: () => root,
  path: "/workspaces",
  beforeLoad: () => {
    throw redirect({ to: "/" });
  },
});
const workspace = createRoute({
  getParentRoute: () => root,
  path: "/workspaces/$id",
  component: WorkspacePage,
  validateSearch: (s: Record<string, unknown>): { file?: string } => (typeof s.file === "string" ? { file: s.file } : {}),
});

export interface CommandsSearch {
  state?: CommandStateSlug | "live";
  node?: string;
  repo?: string;
  outcome?: "failed" | "succeeded";
}

const commands = createRoute({
  getParentRoute: () => root,
  path: "/commands",
  component: CommandsPage,
  validateSearch: (s: Record<string, unknown>): CommandsSearch => ({
    state: typeof s.state === "string" ? (s.state as CommandsSearch["state"]) : undefined,
    node: typeof s.node === "string" ? s.node : undefined,
    repo: typeof s.repo === "string" ? s.repo : undefined,
    outcome: s.outcome === "failed" || s.outcome === "succeeded" ? s.outcome : undefined,
  }),
});
/**
 * A command page's place: sample, the kept sample it shows (else its
 * overview); take, to take a sample as it opens, of pid if given.
 */
export interface CommandSearch {
  sample?: number;
  take?: true;
  pid?: number;
}

function positive(v: unknown): number | undefined {
  const n = typeof v === "number" ? v : typeof v === "string" ? Number(v) : NaN;
  return Number.isInteger(n) && n > 0 ? n : undefined;
}

const command = createRoute({
  getParentRoute: () => root,
  path: "/commands/$id",
  component: CommandPage,
  validateSearch: (s: Record<string, unknown>): CommandSearch => ({
    sample: positive(s.sample),
    take: s.take === true || s.take === "1" || s.take === "true" ? true : undefined,
    pid: positive(s.pid),
  }),
});

// History merged into Commands; redirect old links preserving repo/outcome filters.
const history = createRoute({
  getParentRoute: () => root,
  path: "/history",
  validateSearch: (s: Record<string, unknown>): Pick<CommandsSearch, "repo" | "outcome"> => ({
    repo: typeof s.repo === "string" ? s.repo : undefined,
    outcome: s.outcome === "failed" || s.outcome === "succeeded" ? s.outcome : undefined,
  }),
  beforeLoad: ({ search }) => {
    throw redirect({ to: "/commands", search });
  },
});

const routeTree = root.addChildren([projects, board, boardThread, tasks, sessions, session, sandboxes, questions, questionDetail, memories, memoryDetail, skills, skillDetail, agents, agentDetail, reviews, review, schedules, benchmarks, benchmarkCompare, benchmarkDetail, ciRuns, ciRun, overview, adminExplorer, adminAgent, organization, docs, settings, nodes, node, daemonLogs, workspaces, workspace, commands, command, history]);

export const router = createRouter({ routeTree, defaultPreload: "intent", scrollRestoration: true });
keepScrollWithinPage(router);

declare module "@tanstack/react-router" {
  interface Register {
    router: typeof router;
  }
}

export { command, commands, history, node, workspace };
