import { ActiveD7Link } from "./ThreadDestination";
import { Link, Outlet, useNavigate, useRouterState } from "@tanstack/react-router";
import {
  Activity,
  BookOpen,
  BookText,
  Bot,
  Box,
  Brain,
  Building2,
  CalendarClock,
  ChevronsUpDown,
  Cpu,
  DatabaseZap,
  FolderKanban,
  Gauge,
  GitPullRequestDraft,
  Layers,
  ListChecks,
  LogOut,
  MessageCircleQuestion,
  MessageSquareText,
  Monitor,
  Moon,
  ScrollText,
  Server,
  SlidersHorizontal,
  Sun,
  Terminal,
  Workflow,
  type LucideIcon,
} from "lucide-react";
import { useEffect, useState, type ReactNode } from "react";
import { Alert, AlertDescription } from "@/components/ui/alert";
import { Badge } from "@/components/ui/badge";
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuGroup,
  DropdownMenuItem,
  DropdownMenuLabel,
  DropdownMenuRadioGroup,
  DropdownMenuRadioItem,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from "@/components/ui/dropdown-menu";
import { Select, SelectContent, SelectItem, SelectSeparator, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Separator } from "@/components/ui/separator";
import {
  Sidebar,
  SidebarContent,
  SidebarFooter,
  SidebarGroup,
  SidebarGroupContent,
  SidebarGroupLabel,
  SidebarHeader,
  SidebarInset,
  SidebarMenu,
  SidebarMenuBadge,
  SidebarMenuButton,
  SidebarMenuItem,
  SidebarProvider,
  SidebarRail,
  SidebarSeparator,
  SidebarTrigger,
  useSidebar,
} from "@/components/ui/sidebar";
import type { Snapshot } from "../api";
import { signOut, useAuthMe, useSwitchOrganization } from "../lib/auth";
import { useSnapshot } from "../lib/data";
import { isLive } from "../lib/live";
import { useProject, useScopedSnapshot } from "../lib/project";
import { d7Sandboxes, nonD7Commands } from "../lib/sandboxes";

interface NavItem {
  readonly to:
    | "/"
    | "/board"
    | "/tasks"
    | "/questions"
    | "/memories"
    | "/skills"
    | "/agents"
    | "/reviews"
    | "/sessions"
    | "/commands"
    | "/sandboxes"
    | "/schedules"
    | "/benchmarks"
    | "/ci"
    | "/cluster"
    | "/admin-explorer"
    | "/nodes"
    | "/logs"
    | "/settings"
    | "/org"
    | "/docs";
  readonly label: string;
  readonly icon: LucideIcon;
  readonly shared?: boolean;
}

// A project's work first, as the chosen project sees it; then the machines,
// which every project shares.
const WORKSPACE_NAV: readonly NavItem[] = [
  { to: "/", label: "Projects", icon: FolderKanban },
  { to: "/board", label: "Board", icon: MessageSquareText },
  { to: "/tasks", label: "Tasks", icon: ListChecks },
  { to: "/questions", label: "Questions", icon: MessageCircleQuestion },
  { to: "/memories", label: "Memories", icon: Brain },
  { to: "/skills", label: "Skills", icon: BookOpen },
  { to: "/agents", label: "Agents", icon: Bot },
  { to: "/reviews", label: "Reviews", icon: GitPullRequestDraft },
  { to: "/sessions", label: "Sessions", icon: Terminal },
  { to: "/commands", label: "Commands", icon: Cpu },
  { to: "/sandboxes", label: "Sandboxes", icon: Box },
  { to: "/schedules", label: "Schedules", icon: CalendarClock },
  { to: "/benchmarks", label: "Benchmarks", icon: Gauge },
  { to: "/ci", label: "CI", icon: Workflow },
];

const INFRA_NAV: readonly NavItem[] = [
  { to: "/cluster", label: "Cluster", icon: Activity, shared: true },
  { to: "/nodes", label: "Nodes", icon: Server, shared: true },
  { to: "/logs", label: "Logs", icon: ScrollText, shared: true },
  { to: "/admin-explorer", label: "Admin Explorer", icon: DatabaseZap, shared: true },
  { to: "/settings", label: "Settings", icon: SlidersHorizontal, shared: true },
  { to: "/org", label: "Organization", icon: Building2, shared: true },
  { to: "/docs", label: "Docs", icon: BookText, shared: true },
];

const ALL_NAV: readonly NavItem[] = [...WORKSPACE_NAV, ...INFRA_NAV];

export function isNavActive(pathname: string, to: NavItem["to"]): boolean {
  if (to === "/") {
    return pathname === "/" || pathname.startsWith("/workspaces");
  }
  return pathname === to || pathname.startsWith(`${to}/`);
}

export function routeTitle(pathname: string, orgsEnabled = true): string {
  if (pathname.startsWith("/workspaces")) return "Workspace";
  const found = ALL_NAV.find((n) => isNavActive(pathname, n.to));
  if (found?.to === "/org" && !orgsEnabled) return "Access & Tokens";
  return found?.label ?? "hotbed";
}

export function routeParent(pathname: string): NavItem["to"] | null {
  if (pathname === "/workspaces" || pathname.startsWith("/workspaces/")) return "/";
  for (const item of ALL_NAV) {
    if (item.to !== "/" && pathname.startsWith(`${item.to}/`)) return item.to;
  }
  return null;
}

type Theme = "system" | "light" | "dark";

const THEME_OPTIONS: readonly { value: Theme; label: string; icon: LucideIcon }[] = [
  { value: "system", label: "Auto", icon: Monitor },
  { value: "dark", label: "Dark", icon: Moon },
  { value: "light", label: "Light", icon: Sun },
];

function useTheme(): [Theme, (next: Theme) => void] {
  const [theme, setTheme] = useState<Theme>(() => {
    try {
      const saved = localStorage.getItem("hotbed-theme");
      return saved === "light" || saved === "dark" || saved === "system" ? saved : "system";
    } catch {
      return "system";
    }
  });
  useEffect(() => {
    const root = document.documentElement;
    if (theme === "system") root.removeAttribute("data-theme");
    else root.setAttribute("data-theme", theme);
    try {
      localStorage.setItem("hotbed-theme", theme);
    } catch {
      // Private windows refuse storage; the theme still applies for this visit.
    }
  }, [theme]);
  return [theme, setTheme];
}

function readInitialSidebarOpen(): boolean {
  if (typeof document === "undefined") return true;
  const match = document.cookie.match(/(?:^|;\s*)sidebar_state=(true|false)/);
  return match ? match[1] === "true" : true;
}

export function Shell() {
  const pathname = useRouterState({ select: (s) => s.location.pathname });
  const { data: auth, isFetched: authFetched } = useAuthMe();
  const [theme, setTheme] = useTheme();
  const [defaultOpen] = useState(readInitialSidebarOpen);

  const onDocs = isNavActive(pathname, "/docs");
  if (onDocs && authFetched && !auth?.authenticated) {
    return <PublicDocsShell theme={theme} setTheme={setTheme} />;
  }

  const snapshotEnabled = !onDocs || Boolean(auth?.authenticated);
  return (
    <SidebarProvider defaultOpen={defaultOpen}>
      <ShellFrame theme={theme} setTheme={setTheme} onDocs={onDocs} snapshotEnabled={snapshotEnabled} />
    </SidebarProvider>
  );
}

function PublicDocsShell({ theme, setTheme }: { theme: Theme; setTheme: (next: Theme) => void }) {
  const activeTheme = THEME_OPTIONS.find((o) => o.value === theme) ?? THEME_OPTIONS[0]!;
  const ActiveIcon = activeTheme.icon;

  return (
    <div className="flex min-h-dvh flex-col">
      <header className="sticky top-0 z-30 flex h-13 shrink-0 items-center gap-3 border-b border-border bg-background/85 px-4 backdrop-blur-md sm:h-12 sm:px-6 lg:px-8">
        <Link to="/docs" className="flex items-center gap-2.5">
          <Logo size={24} />
          <span className="display text-[21px] leading-none font-semibold italic">hotbed</span>
        </Link>
        <Badge variant="outline" className="font-mono text-[10px] text-muted-foreground">
          docs
        </Badge>

        <div className="ml-auto flex items-center gap-2">
          <DropdownMenu>
            <DropdownMenuTrigger
              render={
                <button
                  type="button"
                  aria-label={`Appearance (${activeTheme.label})`}
                  className="inline-flex h-8 items-center gap-1.5 rounded-lg border border-border bg-card/70 px-2.5 text-[12px] text-muted-foreground transition-colors hover:border-border-strong hover:text-foreground"
                />
              }
            >
              <ActiveIcon className="size-3.5" />
              <span className="hidden sm:inline">{activeTheme.label}</span>
            </DropdownMenuTrigger>
            <DropdownMenuContent align="end" sideOffset={6} className="w-40 font-sans">
              <AppearanceMenuSection theme={theme} setTheme={setTheme} />
            </DropdownMenuContent>
          </DropdownMenu>

          <a
            href="/auth/login?return_to=%2F"
            className="inline-flex h-8 items-center rounded-lg bg-primary px-3 font-mono text-[11px] font-medium text-primary-foreground transition-opacity hover:opacity-90"
          >
            Sign in
          </a>
        </div>
      </header>

      <main className="mx-auto w-full max-w-[1280px] flex-1 px-4 pt-5 pb-16 sm:px-6 sm:pt-7 lg:px-8">
        <Outlet />
      </main>
    </div>
  );
}

function ShellFrame({
  theme,
  setTheme,
  onDocs,
  snapshotEnabled,
}: {
  theme: Theme;
  setTheme: (next: Theme) => void;
  onDocs: boolean;
  snapshotEnabled: boolean;
}) {
  const { data: whole, isError, error } = useSnapshot(snapshotEnabled);
  const { data } = useScopedSnapshot(snapshotEnabled);
  const { data: auth } = useAuthMe();
  const pathname = useRouterState({ select: (s) => s.location.pathname });
  const { isMobile, state, setOpenMobile } = useSidebar();
  const online = whole?.nodes.filter((n) => n.online).length ?? 0;
  const orgsEnabled = Boolean(auth?.orgsEnabled);

  // Close the mobile navigation drawer whenever the route changes.
  useEffect(() => {
    setOpenMobile(false);
  }, [pathname, setOpenMobile]);

  const currentLabel = routeTitle(pathname, orgsEnabled);
  const parentTo = routeParent(pathname);
  const openQuestions = data?.openQuestions ?? 0;
  const controllerDotClass = isError
    ? "inline-block size-1.5 rounded-full bg-critical"
    : online === 0
      ? "inline-block size-1.5 rounded-full bg-muted-foreground/60"
      : "live-dot inline-block size-1.5 rounded-full bg-primary text-primary";

  return (
    <>
      <AppSidebar
        whole={whole}
        scoped={data}
        pathname={pathname}
        theme={theme}
        setTheme={setTheme}
        online={online}
        orgsEnabled={orgsEnabled}
        snapshotEnabled={snapshotEnabled}
      />

      <SidebarInset className="min-w-0 bg-transparent">
        <header className="sticky top-0 z-30 flex h-13 shrink-0 items-center gap-2 border-b border-border bg-background/80 px-3 backdrop-blur-md sm:h-12 sm:px-5 lg:px-7">
          <SidebarTrigger className="size-9 shrink-0 text-muted-foreground hover:text-foreground md:size-7" />
          <Separator orientation="vertical" className="mr-0.5 h-4 bg-border data-vertical:self-center" />

          <div className="flex min-w-0 items-center gap-2">
            {parentTo ? (
              <Link
                to={parentTo}
                className="truncate text-[13px] font-medium text-foreground underline-offset-4 transition-colors hover:text-primary hover:underline"
              >
                {currentLabel}
              </Link>
            ) : (
              <span className="truncate text-[13px] font-medium text-foreground">{currentLabel}</span>
            )}
          </div>

          <div className="ml-auto flex shrink-0 items-center gap-2">
            {(isMobile || state === "collapsed") && <ProjectPicker compact snapshotEnabled={snapshotEnabled} />}

            {openQuestions > 0 && pathname !== "/questions" && (
              <Link
                to="/questions"
                className="inline-flex h-7 items-center gap-1 rounded-full border border-primary/40 bg-ember-wash px-2 font-mono text-[10.5px] text-primary transition-colors hover:bg-primary/20 md:hidden"
                aria-label={`${openQuestions} questions waiting for you`}
              >
                <MessageCircleQuestion className="size-3.5" />
                <span>{openQuestions}</span>
              </Link>
            )}

            {whole && (
              <Link
                to="/nodes"
                className="hidden items-center gap-2 rounded-full border border-border bg-card/60 px-2.5 py-1 font-mono text-[10.5px] text-muted-foreground transition-colors hover:border-border-strong hover:text-foreground sm:inline-flex"
                title={
                  isError
                    ? `Lost connection to ${whole.controller} · ${online} of ${whole.nodes.length} nodes online`
                    : `${whole.controller} · ${online} of ${whole.nodes.length} nodes online`
                }
              >
                <span className={controllerDotClass} />
                <span className="max-w-36 truncate">{whole.controller}</span>
                <span className="text-faint">·</span>
                <span className="num text-foreground">
                  {online}/{whole.nodes.length}
                </span>
              </Link>
            )}
          </div>
        </header>

        <div className="mx-auto w-full max-w-[1440px] flex-1 px-3.5 pt-4 pb-16 sm:px-6 sm:pt-6 lg:px-8">
          {whole || onDocs ? (
            <>
              {isError && whole && (
                <Alert variant="destructive" className="mb-4 rounded-xl border-critical/40 bg-card px-4 py-2.5 font-mono text-[11.5px] text-critical">
                  <AlertDescription className="text-[11.5px] text-critical">
                    Lost connection to the controller — showing last snapshot ({String(error)})
                  </AlertDescription>
                </Alert>
              )}
              <ActiveD7Link.Provider value={whole?.d7LinkId ?? ""}><Outlet /></ActiveD7Link.Provider>
            </>
          ) : isError ? (
            <Alert variant="destructive" className="rounded-xl border-critical/40 bg-card p-6 font-mono text-[12px] text-critical">
              <AlertDescription className="text-[12px] text-critical">Cannot reach the controller: {String(error)}</AlertDescription>
            </Alert>
          ) : (
            <div className="py-24 text-center font-mono text-[12px] text-muted-foreground">warming up…</div>
          )}
        </div>
      </SidebarInset>
    </>
  );
}

function AppSidebar({
  whole,
  scoped,
  pathname,
  theme,
  setTheme,
  online,
  orgsEnabled,
  snapshotEnabled,
}: {
  whole: Snapshot | undefined;
  scoped: Snapshot | undefined;
  pathname: string;
  theme: Theme;
  setTheme: (next: Theme) => void;
  online: number;
  orgsEnabled: boolean;
  snapshotEnabled: boolean;
}) {
  const [project] = useProject(snapshotEnabled);
  const { setOpenMobile } = useSidebar();

  const infraNav = INFRA_NAV.map((item) =>
    item.to === "/org" && !orgsEnabled ? { ...item, label: "Access & Tokens" } : item,
  );

  const reviewsToDecide = scoped
    ? scoped.projects.filter((p) => project === null || p.name === project).reduce((sum, p) => sum + p.reviewsToDecide, 0)
    : 0;
  const liveSessions = scoped ? scoped.sessions.filter((x) => x.endedAt === undefined).length : 0;
  const liveCommands = scoped ? nonD7Commands(scoped).filter(isLive).length : 0;
  const liveSandboxes = scoped ? d7Sandboxes(scoped).live.length : 0;
  const logErrors = whole ? (whole.controllerLogs?.errors24h ?? 0) + whole.nodes.reduce((sum, n) => sum + (n.daemonLogs?.errors24h ?? 0), 0) : 0;
  const logWarns = whole ? (whole.controllerLogs?.warns24h ?? 0) + whole.nodes.reduce((sum, n) => sum + (n.daemonLogs?.warns24h ?? 0), 0) : 0;

  const badgeFor = (to: NavItem["to"]): { node: ReactNode; urgent?: boolean; tooltipSuffix?: string } => {
    if (to === "/tasks" && scoped && scoped.blockedBoardTasks > 0) {
      return {
        node: (
          <Badge className="h-4 min-w-4 px-1.5 font-mono text-[10px] leading-4" aria-label={`${scoped.blockedBoardTasks} blocked tasks`}>
            {scoped.blockedBoardTasks}
          </Badge>
        ),
        urgent: true,
        tooltipSuffix: ` (${scoped.blockedBoardTasks} blocked, ${scoped.openBoardTasks} open)`,
      };
    }
    if (to === "/tasks" && scoped && scoped.openBoardTasks > 0) {
      return {
        node: <span className="num font-mono text-[10.5px] text-muted-foreground">{scoped.openBoardTasks}</span>,
        tooltipSuffix: ` (${scoped.openBoardTasks} open)`,
      };
    }
    if (to === "/questions" && scoped && scoped.openQuestions > 0) {
      return {
        node: (
          <Badge className="h-4 min-w-4 px-1.5 font-mono text-[10px] leading-4" aria-label={`${scoped.openQuestions} waiting for you`}>
            {scoped.openQuestions}
          </Badge>
        ),
        urgent: true,
        tooltipSuffix: ` (${scoped.openQuestions} waiting)`,
      };
    }
    if (to === "/reviews" && reviewsToDecide > 0) {
      return {
        node: (
          <Badge variant="outline" className="h-4 min-w-4 border-primary/50 px-1.5 font-mono text-[10px] leading-4 text-primary" aria-label={`${reviewsToDecide} with findings to decide`}>
            {reviewsToDecide}
          </Badge>
        ),
        urgent: true,
        tooltipSuffix: ` (${reviewsToDecide} to decide)`,
      };
    }
    if (to === "/sessions" && liveSessions > 0) {
      return {
        node: <span className="num font-mono text-[10.5px] text-muted-foreground">{liveSessions}</span>,
        tooltipSuffix: ` (${liveSessions} live)`,
      };
    }
    if (to === "/commands" && liveCommands > 0) {
      return {
        node: <span className="num font-mono text-[10.5px] text-primary">{liveCommands}</span>,
        urgent: true,
        tooltipSuffix: ` (${liveCommands} live)`,
      };
    }
    if (to === "/sandboxes" && liveSandboxes > 0) {
      return {
        node: <span className="num font-mono text-[10.5px] text-muted-foreground">{liveSandboxes}</span>,
        tooltipSuffix: ` (${liveSandboxes} live)`,
      };
    }
    if (to === "/nodes" && whole) {
      return {
        node: (
          <span className="num font-mono text-[10.5px] text-muted-foreground">
            {online}/{whole.nodes.length}
          </span>
        ),
        tooltipSuffix: ` (${online}/${whole.nodes.length} online)`,
      };
    }
    if (to === "/logs" && logErrors > 0) {
      return {
        node: (
          <Badge
            variant="destructive"
            className="h-4 min-w-4 bg-[color-mix(in_oklab,var(--critical)_18%,transparent)] px-1.5 font-mono text-[10px] leading-4 text-critical"
            title={`${logErrors} errors, ${logWarns} warnings in the last 24h`}
          >
            {logErrors}
          </Badge>
        ),
        urgent: true,
        tooltipSuffix: ` (${logErrors} errors)`,
      };
    }
    if (to === "/logs" && logWarns > 0) {
      return {
        node: (
          <Badge
            variant="secondary"
            className="h-4 min-w-4 bg-[color-mix(in_oklab,var(--warning)_22%,transparent)] px-1.5 font-mono text-[10px] leading-4 text-warning-ink"
            title={`${logWarns} warnings in the last 24h`}
          >
            {logWarns}
          </Badge>
        ),
        tooltipSuffix: ` (${logWarns} warnings)`,
      };
    }
    return { node: null };
  };

  const renderNavItems = (items: readonly NavItem[]) =>
    items.map((item) => {
      const active = isNavActive(pathname, item.to);
      const badge = badgeFor(item.to);
      const Icon = item.icon;
      return (
        <SidebarMenuItem key={item.to}>
          <SidebarMenuButton
            isActive={active}
            tooltip={`${item.label}${badge.tooltipSuffix ?? ""}`}
            className="h-9 gap-2.5 rounded-lg px-2.5 text-[13px] text-muted-foreground transition-colors hover:bg-sidebar-accent/80 hover:text-foreground data-active:bg-ember-wash data-active:font-medium data-active:text-foreground data-active:[&_svg]:text-primary md:h-8 md:text-[12.5px]"
            render={<Link to={item.to} onClick={() => setOpenMobile(false)} />}
          >
            <Icon className="size-4 shrink-0" />
            <span>{item.label}</span>
          </SidebarMenuButton>
          {badge.node && <SidebarMenuBadge className="right-2 peer-data-[size=default]/menu-button:top-2 md:peer-data-[size=default]/menu-button:top-1.5">{badge.node}</SidebarMenuBadge>}
          {badge.urgent && (
            <span
              aria-hidden
              className="pointer-events-none absolute top-1 right-1 hidden size-1.5 rounded-full bg-primary group-data-[collapsible=icon]:block"
            />
          )}
        </SidebarMenuItem>
      );
    });

  return (
    <Sidebar collapsible="icon" className="border-r border-sidebar-border">
      <SidebarHeader className="gap-2.5 border-b border-sidebar-border/80 px-3 py-3 group-data-[collapsible=icon]:items-center group-data-[collapsible=icon]:px-2">
        <Link
          to="/"
          onClick={() => setOpenMobile(false)}
          className="flex items-center gap-2.5 px-0.5 py-0.5 group-data-[collapsible=icon]:justify-center group-data-[collapsible=icon]:px-0"
        >
          <Logo size={25} />
          <span className="display text-[22px] leading-none font-semibold italic group-data-[collapsible=icon]:hidden">hotbed</span>
        </Link>

        <div className="space-y-1.5 group-data-[collapsible=icon]:hidden">
          <OrgPicker />
          <ProjectPicker snapshotEnabled={snapshotEnabled} />
        </div>
      </SidebarHeader>

      <SidebarContent className="px-1 py-1.5 group-data-[collapsible=icon]:px-0">
        <SidebarGroup className="py-1.5 group-data-[collapsible=icon]:px-1.5">
          <SidebarGroupLabel className="eyebrow h-7 px-2 text-[10px] group-data-[collapsible=icon]:-mt-7">
            {project ? `Project · ${project}` : "Workspace"}
          </SidebarGroupLabel>
          <SidebarGroupContent>
            <SidebarMenu className="gap-0.5 group-data-[collapsible=icon]:items-center">{renderNavItems(WORKSPACE_NAV)}</SidebarMenu>
          </SidebarGroupContent>
        </SidebarGroup>

        <SidebarSeparator className="my-1" />

        <SidebarGroup className="py-1.5 group-data-[collapsible=icon]:px-1.5">
          <SidebarGroupLabel className="eyebrow h-7 px-2 text-[10px] group-data-[collapsible=icon]:-mt-7">Infrastructure</SidebarGroupLabel>
          <SidebarGroupContent>
            <SidebarMenu className="gap-0.5 group-data-[collapsible=icon]:items-center">{renderNavItems(infraNav)}</SidebarMenu>
          </SidebarGroupContent>
        </SidebarGroup>
      </SidebarContent>

      <SidebarFooter className="gap-2 border-t border-sidebar-border/80 p-2.5 group-data-[collapsible=icon]:items-center group-data-[collapsible=icon]:px-1.5">
        <AccountMenu theme={theme} setTheme={setTheme} />
      </SidebarFooter>

      <SidebarRail />
    </Sidebar>
  );
}

function Logo({ size = 26 }: { size?: number }) {
  return (
    <svg width={size} height={size} viewBox="0 0 32 32" aria-hidden className="shrink-0">
      <path d="M16 25c0-6 0-9 4.5-12.5" stroke="var(--sprout)" strokeWidth="2.4" strokeLinecap="round" fill="none" />
      <path d="M16 25c0-4-1.5-6.5-5.5-8.5" stroke="var(--sprout)" strokeWidth="2.4" strokeLinecap="round" fill="none" />
      <path d="M20.5 12.5c1.8-1.6 4.2-2 5.5-1.6-.3 1.6-1.8 3.4-4.4 3.9" fill="var(--sprout)" />
      <path d="M5 26h22" stroke="var(--primary)" strokeWidth="2.6" strokeLinecap="round" />
      <path d="M8 29.5h16" stroke="var(--primary)" strokeOpacity=".45" strokeWidth="1.6" strokeLinecap="round" />
    </svg>
  );
}

function AppearanceMenuSection({
  theme,
  setTheme,
}: {
  theme: Theme;
  setTheme: (next: Theme) => void;
}) {
  return (
    <DropdownMenuGroup>
      <DropdownMenuLabel>Appearance</DropdownMenuLabel>
      <DropdownMenuRadioGroup
        value={theme}
        onValueChange={(value) => {
          if (value === "system" || value === "dark" || value === "light") setTheme(value);
        }}
      >
        {THEME_OPTIONS.map(({ value, label, icon: Icon }) => (
          <DropdownMenuRadioItem key={value} value={value} className="text-[12.5px]">
            <Icon className="size-3.5 text-muted-foreground" />
            {label}
          </DropdownMenuRadioItem>
        ))}
      </DropdownMenuRadioGroup>
    </DropdownMenuGroup>
  );
}

/** Which organization the cockpit targets; switching moves to that org's ControllerDO. */
function OrgPicker() {
  const { data: auth } = useAuthMe();
  const switchOrg = useSwitchOrganization();
  const navigate = useNavigate();
  const [, chooseProject] = useProject();
  const { setOpenMobile } = useSidebar();
  if (!auth?.orgsEnabled || !auth.organization) return null;
  const orgs = auth.organizations.length > 0 ? auth.organizations : [auth.organization];
  const items = [
    ...orgs.map((o) => ({ value: o.id, label: o.name })),
    { value: "__manage__", label: "+ Manage organizations…" },
  ];

  return (
    <Select
      items={items}
      value={auth.organization.id}
      disabled={switchOrg.isPending}
      onValueChange={(val) => {
        if (!val) return;
        if (val === "__manage__") {
          setOpenMobile(false);
          void navigate({ to: "/org" });
          return;
        }
        if (val !== auth.organization?.id) {
          setOpenMobile(false);
          chooseProject(null);
          switchOrg.mutate(val);
        }
      }}
    >
      <SelectTrigger
        size="sm"
        aria-label="Organization"
        className="h-8 w-full justify-between gap-1.5 border-sidebar-border bg-card/70 px-2.5 font-mono text-[11.5px] text-foreground hover:border-border-strong"
      >
        <span className="flex min-w-0 items-center gap-2">
          <Building2 className="size-3.5 shrink-0 text-primary" />
          <SelectValue className="truncate" />
        </span>
      </SelectTrigger>
      <SelectContent className="min-w-48 font-mono text-[12px]">
        {orgs.map((o) => (
          <SelectItem key={o.id} value={o.id} className="text-[12px]">
            {o.name}
          </SelectItem>
        ))}
        <SelectSeparator />
        <SelectItem value="__manage__" className="text-[12px] text-muted-foreground">
          + Manage organizations…
        </SelectItem>
      </SelectContent>
    </Select>
  );
}

function AccountMenu({ theme, setTheme }: { theme: Theme; setTheme: (next: Theme) => void }) {
  const { data: auth } = useAuthMe();
  const navigate = useNavigate();
  const { isMobile, setOpenMobile } = useSidebar();

  if (!auth?.authenticated || !auth.orgsEnabled) {
    const activeTheme = THEME_OPTIONS.find((o) => o.value === theme) ?? {
      value: "system" as const,
      label: "Auto",
      icon: Monitor,
    };
    const ActiveIcon = activeTheme.icon;
    return (
      <SidebarMenu className="group-data-[collapsible=icon]:items-center">
        <SidebarMenuItem>
          <DropdownMenu>
            <DropdownMenuTrigger
              render={
                <SidebarMenuButton
                  className="h-8 gap-2.5 rounded-lg px-2.5 text-[12.5px] text-muted-foreground hover:bg-sidebar-accent/80 hover:text-foreground group-data-[collapsible=icon]:justify-center"
                  tooltip={`Appearance (${activeTheme.label})`}
                />
              }
            >
              <ActiveIcon className="size-4 shrink-0" />
              <span className="group-data-[collapsible=icon]:hidden">Appearance</span>
              <ChevronsUpDown className="ml-auto size-3.5 shrink-0 text-faint group-data-[collapsible=icon]:hidden" />
            </DropdownMenuTrigger>
            <DropdownMenuContent
              side={isMobile ? "top" : "right"}
              align="end"
              sideOffset={6}
              className="w-44 font-sans"
            >
              <AppearanceMenuSection theme={theme} setTheme={setTheme} />
            </DropdownMenuContent>
          </DropdownMenu>
        </SidebarMenuItem>
      </SidebarMenu>
    );
  }

  const orgName = auth.organization?.name ?? "";
  const initials = (auth.user.login || "U")
    .split(/[\s@._-]+/)
    .filter(Boolean)
    .slice(0, 2)
    .map((p) => p[0]?.toUpperCase() ?? "")
    .join("");

  return (
    <SidebarMenu className="group-data-[collapsible=icon]:items-center">
      <SidebarMenuItem>
        <DropdownMenu>
          <DropdownMenuTrigger
            render={
              <SidebarMenuButton
                size="lg"
                className="h-10 rounded-lg px-2 hover:bg-sidebar-accent/80 group-data-[collapsible=icon]:size-8! group-data-[collapsible=icon]:justify-center"
                tooltip={auth.user.login}
              />
            }
          >
            <span className="flex size-6 shrink-0 items-center justify-center rounded-md bg-ember-wash font-mono text-[10px] font-semibold text-primary">
              {initials}
            </span>
            <div className="grid min-w-0 flex-1 text-left leading-tight group-data-[collapsible=icon]:hidden">
              <span className="truncate text-[12px] font-medium text-foreground">{auth.user.login}</span>
              <span className="truncate font-mono text-[10px] text-muted-foreground">{orgName}</span>
            </div>
            <ChevronsUpDown className="ml-auto size-3.5 shrink-0 text-faint group-data-[collapsible=icon]:hidden" />
          </DropdownMenuTrigger>
          <DropdownMenuContent
            side={isMobile ? "top" : "right"}
            align="end"
            sideOffset={6}
            className="w-56 font-sans"
          >
            <DropdownMenuGroup>
              <DropdownMenuLabel className="font-normal">
                <div className="flex flex-col gap-0.5">
                  <span className="truncate text-[12.5px] font-medium text-foreground">{auth.user.login}</span>
                  <span className="truncate font-mono text-[10.5px] text-muted-foreground">{orgName}</span>
                </div>
              </DropdownMenuLabel>
            </DropdownMenuGroup>
            <DropdownMenuSeparator />
            <DropdownMenuItem
              onClick={() => {
                setOpenMobile(false);
                void navigate({ to: "/settings" });
              }}
            >
              <SlidersHorizontal className="size-4" />
              Organization Settings
            </DropdownMenuItem>
            <DropdownMenuItem
              onClick={() => {
                setOpenMobile(false);
                void navigate({ to: "/org" });
              }}
            >
              <Building2 className="size-4" />
              Organization & Access
            </DropdownMenuItem>
            <DropdownMenuSeparator />
            <AppearanceMenuSection theme={theme} setTheme={setTheme} />
            <DropdownMenuSeparator />
            <DropdownMenuItem variant="destructive" onClick={() => signOut()}>
              <LogOut className="size-4" />
              Sign out
            </DropdownMenuItem>
          </DropdownMenuContent>
        </DropdownMenu>
      </SidebarMenuItem>
    </SidebarMenu>
  );
}

const ALL_PROJECTS = "__all__";

/** Which project the cockpit shows: one, or every one. */
function ProjectPicker({ compact = false, snapshotEnabled = true }: { compact?: boolean; snapshotEnabled?: boolean }) {
  const { data } = useSnapshot(snapshotEnabled);
  const [project, choose] = useProject(snapshotEnabled);
  const { setOpenMobile } = useSidebar();
  if (!data) return null;
  const items = [
    { value: ALL_PROJECTS, label: "All projects" },
    ...data.projects.map((p) => ({
      value: p.name,
      label: p.openQuestions > 0 ? `${p.name} (${p.openQuestions} ?)` : p.name,
    })),
  ];

  return (
    <Select
      items={items}
      value={project ?? ALL_PROJECTS}
      onValueChange={(val) => {
        choose(!val || val === ALL_PROJECTS ? null : val);
        setOpenMobile(false);
      }}
    >
      <SelectTrigger
        size="sm"
        aria-label="Project"
        className={
          compact
            ? `h-7 max-w-36 gap-1.5 px-2 font-mono text-[11px] ${project ? "border-primary/50 bg-ember-wash text-foreground" : "border-border bg-card/70 text-foreground"}`
            : `h-8 w-full justify-between gap-1.5 px-2.5 font-mono text-[11.5px] text-foreground hover:border-border-strong ${project ? "border-primary/45 bg-ember-wash/70" : "border-sidebar-border bg-card/70"}`
        }
      >
        <span className="flex min-w-0 items-center gap-1.5">
          <Layers className={`size-3.5 shrink-0 ${project ? "text-primary" : "text-faint"}`} />
          <SelectValue className="truncate" />
        </span>
      </SelectTrigger>
      <SelectContent align={compact ? "end" : "start"} className="min-w-44 font-mono text-[12px]">
        <SelectItem value={ALL_PROJECTS} className="text-[12px]">
          All projects
        </SelectItem>
        {data.projects.length > 0 && <SelectSeparator />}
        {data.projects.map((p) => (
          <SelectItem key={p.name} value={p.name} className="text-[12px]">
            {p.name}
            {p.openQuestions > 0 ? ` (${p.openQuestions} ?)` : ""}
          </SelectItem>
        ))}
      </SelectContent>
    </Select>
  );
}
