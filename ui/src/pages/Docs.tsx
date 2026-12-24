import { Link, useNavigate, useSearch } from "@tanstack/react-router";
import {
  AlertTriangle,
  ArrowRight,
  BookOpen,
  Compass,
  Search,
  Sparkles,
  Terminal,
  Workflow,
} from "lucide-react";
import { useMemo, useState } from "react";
import { Alert, AlertDescription, AlertTitle } from "@/components/ui/alert";
import { Badge } from "@/components/ui/badge";
import { Input } from "@/components/ui/input";
import { Tabs, TabsList, TabsTrigger } from "@/components/ui/tabs";
import { CodeLines } from "../components/CodeLines";
import { CopyButton } from "../components/CopyButton";
import { PageTitle } from "../components/PageTitle";
import { Card, Empty } from "../components/Panel";
import { useAuthMe } from "../lib/auth";
import {
  ARCHITECTURE_PILLARS,
  BUILTIN_SKILLS,
  DOCS_TABS,
  LIFECYCLE_STAGES,
  QUICKSTART_STEPS,
  REFERENCE_GROUPS,
  WORKFLOW_GUIDES,
  type CockpitLinkItem,
  type CodeSnippet,
  type DocsTab,
} from "../lib/docsContent";

export interface DocsSearch {
  tab?: DocsTab;
  q?: string;
}

export function isDocsTab(v: unknown): v is DocsTab {
  return typeof v === "string" && (DOCS_TABS as readonly string[]).includes(v);
}

function currentOrigin(): string {
  if (typeof window !== "undefined" && window.location?.origin && window.location.origin !== "null") {
    return window.location.origin;
  }
  return "https://hotbed.example.com";
}

function SnippetBox({ snippet }: { snippet: CodeSnippet }) {
  return (
    <div className="overflow-hidden rounded-xl border border-border bg-background/70">
      <div className="flex items-center justify-between gap-2 border-b border-border/80 bg-muted/35 px-3 py-1.5">
        <span className="truncate font-mono text-[10.5px] text-muted-foreground">{snippet.label}</span>
        <CopyButton text={snippet.code} />
      </div>
      <div className="py-2.5 pr-3">
        <CodeLines
          code={snippet.code}
          language="bash"
          gutter={false}
          className="text-[11.5px]"
          lineClassName="pr-2"
        />
      </div>
      {snippet.note && (
        <div className="border-t border-border/70 bg-muted/20 px-3 py-1.5 text-[11px] text-muted-foreground">
          {snippet.note}
        </div>
      )}
    </div>
  );
}

function CockpitLinks({
  links,
  authenticated,
}: {
  links: readonly CockpitLinkItem[];
  authenticated: boolean;
}) {
  if (links.length === 0) return null;
  return (
    <div className="flex flex-wrap items-center gap-1.5">
      {links.map((item) =>
        authenticated ? (
          <Link
            key={item.to + item.label}
            to={item.to}
            className="inline-flex items-center gap-1 rounded-md border border-border bg-background/60 px-2 py-1 font-mono text-[10.5px] text-muted-foreground transition-colors hover:border-border-strong hover:text-foreground"
          >
            <span>{item.label}</span>
            <ArrowRight className="size-3 text-primary" />
          </Link>
        ) : (
          <a
            key={item.to + item.label}
            href={`/auth/login?return_to=${encodeURIComponent(item.to)}`}
            className="inline-flex items-center gap-1 rounded-md border border-border bg-background/60 px-2 py-1 font-mono text-[10.5px] text-muted-foreground transition-colors hover:border-border-strong hover:text-foreground"
          >
            <span>{item.label}</span>
            <ArrowRight className="size-3 text-faint" />
          </a>
        ),
      )}
    </div>
  );
}

function GettingStartedSection({
  origin,
  authenticated,
  onOpenWorkflows,
}: {
  origin: string;
  authenticated: boolean;
  onOpenWorkflows: () => void;
}) {
  return (
    <div className="space-y-6">
      {/* Architecture overview */}
      <div className="grid gap-3.5 md:grid-cols-3">
        {ARCHITECTURE_PILLARS.map((pillar, idx) => (
          <Card key={pillar.title} delay={idx * 40} className="h-full">
            <div className="eyebrow text-primary">{pillar.eyebrow}</div>
            <h2 className="mt-1.5 text-[15px] font-semibold tracking-tight text-foreground">{pillar.title}</h2>
            <p className="mt-2 text-[12.5px] leading-relaxed text-muted-foreground">{pillar.body}</p>
          </Card>
        ))}
      </div>

      {/* Honest trust-boundary notice matching README */}
      <Alert className="rounded-2xl border-warning/40 bg-card/80 px-4 py-3.5">
        <AlertTriangle className="size-4 text-warning-ink" />
        <AlertTitle className="text-[13px] font-semibold text-foreground">
          Alpha software · trusted code on machines you control
        </AlertTitle>
        <AlertDescription className="mt-1 text-[12px] leading-relaxed text-muted-foreground">
          Linux workspaces run inside Firecracker microVMs with passwordless <code className="font-mono text-foreground">sudo</code> inside the guest, while macOS <code className="font-mono text-foreground">host</code>-runtime workspaces run directly on the Mac with no VM boundary. Treat neither as a hardened multi-tenant sandbox — only run Hotbed for your own trusted code on machines you exclusively control.
        </AlertDescription>
      </Alert>

      {/* Step-by-step jump strip */}
      <div className="flex flex-wrap items-center gap-2">
        <span className="eyebrow mr-1">Steps</span>
        {QUICKSTART_STEPS.map((s) => (
          <a
            key={s.id}
            href={`#step-${s.id}`}
            className="inline-flex items-center gap-1.5 rounded-full border border-border bg-card/70 px-2.5 py-1 font-mono text-[10.5px] text-muted-foreground transition-colors hover:border-border-strong hover:text-foreground"
          >
            <span className="text-primary">{s.step}</span>
            <span>{s.title.split("(")[0]?.trim()}</span>
          </a>
        ))}
      </div>

      {/* Numbered Quickstart Cards */}
      <div className="space-y-4">
        {QUICKSTART_STEPS.map((step, idx) => {
          const snippets = step.snippets(origin);
          return (
            <div key={step.id} id={`step-${step.id}`} className="scroll-mt-20">
              <Card
                delay={idx * 30}
                title={
                  <span className="flex flex-wrap items-center gap-2.5">
                    <span className="inline-flex h-6 min-w-6 items-center justify-center rounded-md bg-ember-wash px-1.5 font-mono text-[11px] font-semibold text-primary">
                      {step.step}
                    </span>
                    <span className="text-[15px] font-semibold tracking-tight text-foreground">{step.title}</span>
                  </span>
                }
                sub={step.summary}
                right={<CockpitLinks links={step.links} authenticated={authenticated} />}
              >
                <div className="grid gap-4 lg:grid-cols-12">
                  <ul className="space-y-2 text-[12.5px] leading-relaxed text-muted-foreground lg:col-span-5">
                    {step.details.map((line) => (
                      <li key={line} className="flex gap-2">
                        <span className="mt-2 size-1.5 shrink-0 rounded-full bg-primary/70" aria-hidden />
                        <span>{line}</span>
                      </li>
                    ))}
                  </ul>
                  <div className="space-y-2.5 lg:col-span-7">
                    {snippets.map((snippet) => (
                      <SnippetBox key={snippet.label} snippet={snippet} />
                    ))}
                  </div>
                </div>
              </Card>
            </div>
          );
        })}
      </div>

      {/* CTA into real workflows */}
      <Card className="border-primary/25 bg-card/90">
        <div className="flex flex-col gap-3 sm:flex-row sm:items-center sm:justify-between">
          <div className="space-y-1">
            <div className="eyebrow text-primary">Next up</div>
            <h2 className="text-[15px] font-semibold text-foreground">
              See how Hotbed is actually used across daily multi-project T3 Code sessions
            </h2>
            <p className="text-[12.5px] text-muted-foreground">
              From offloading Rust and Go test suites off macOS to persistent Fixer agents, 30-minute Minder sweeps, and 4-round cross-model reviews.
            </p>
          </div>
          <button
            type="button"
            onClick={onOpenWorkflows}
            className="inline-flex shrink-0 items-center justify-center gap-2 rounded-lg bg-primary px-3.5 py-2 font-mono text-[11.5px] font-medium text-primary-foreground transition-opacity hover:opacity-90"
          >
            <Workflow className="size-3.5" />
            <span>Explore real workflows</span>
            <ArrowRight className="size-3.5" />
          </button>
        </div>
      </Card>
    </div>
  );
}

function WorkflowsSection({ authenticated }: { authenticated: boolean }) {
  return (
    <div className="space-y-6">
      {/* Framing + End-to-End Lifecycle Strip */}
      <Card
        title="How a T3 Code thread moves through Hotbed"
        sub="Distilled from real day-to-day usage across hotbed, cladefs, bouncer, flamingo, browsish, loopin, and tlx."
      >
        <div className="grid gap-3 sm:grid-cols-2 lg:grid-cols-5">
          {LIFECYCLE_STAGES.map((stage, idx) => (
            <div
              key={stage.step}
              className="relative flex flex-col rounded-xl border border-border bg-background/60 p-3"
            >
              <div className="flex items-center justify-between gap-2">
                <span className="font-mono text-[10.5px] font-semibold text-primary">{stage.step}</span>
                {idx < LIFECYCLE_STAGES.length - 1 && (
                  <ArrowRight className="hidden size-3.5 text-faint lg:block" aria-hidden />
                )}
              </div>
              <div className="mt-1 text-[13px] font-semibold text-foreground">{stage.label}</div>
              <p className="mt-1 text-[11.5px] leading-snug text-muted-foreground">{stage.detail}</p>
            </div>
          ))}
        </div>
      </Card>

      {/* Jump links for all 8 workflows */}
      <div className="flex flex-wrap items-center gap-2">
        <span className="eyebrow mr-1">Workflows</span>
        {WORKFLOW_GUIDES.map((wf) => (
          <a
            key={wf.id}
            href={`#workflow-${wf.id}`}
            className="inline-flex items-center gap-1.5 rounded-full border border-border bg-card/70 px-2.5 py-1 font-mono text-[10.5px] text-muted-foreground transition-colors hover:border-border-strong hover:text-foreground"
          >
            <span className="text-primary">{wf.number}</span>
            <span>{wf.category}</span>
          </a>
        ))}
      </div>

      {/* 8 Real-World Workflow Cards */}
      <div className="space-y-5">
        {WORKFLOW_GUIDES.map((wf, idx) => (
          <div key={wf.id} id={`workflow-${wf.id}`} className="scroll-mt-20">
            <Card
              delay={idx * 25}
              title={
                <div className="flex flex-wrap items-center gap-2">
                  <span className="inline-flex h-6 min-w-6 items-center justify-center rounded-md bg-ember-wash px-1.5 font-mono text-[11px] font-semibold text-primary">
                    {wf.number}
                  </span>
                  <span className="text-[15.5px] font-semibold tracking-tight text-foreground">{wf.title}</span>
                  <Badge variant="secondary" className="font-mono text-[10px] font-normal">
                    {wf.category}
                  </Badge>
                </div>
              }
              sub={wf.tagline}
              right={<CockpitLinks links={wf.links} authenticated={authenticated} />}
            >
              <div className="space-y-4">
                <div className="inline-flex flex-wrap items-center gap-1.5 rounded-lg border border-border/80 bg-muted/35 px-2.5 py-1 font-mono text-[10.5px] text-muted-foreground">
                  <Sparkles className="size-3 shrink-0 text-primary" />
                  <span className="text-foreground">In practice:</span>
                  <span>{wf.observedIn}</span>
                </div>

                <div className="grid gap-5 lg:grid-cols-12">
                  <div className="space-y-4 lg:col-span-6">
                    <div>
                      <div className="eyebrow mb-2">How it plays out</div>
                      <ol className="space-y-2 text-[12.5px] leading-relaxed text-muted-foreground">
                        {wf.howItWorks.map((point, i) => (
                          <li key={point} className="flex gap-2.5">
                            <span className="mt-0.5 shrink-0 font-mono text-[10.5px] text-primary">
                              {i + 1}.
                            </span>
                            <span>{point}</span>
                          </li>
                        ))}
                      </ol>
                    </div>

                    <div className="rounded-xl border border-border/80 bg-background/50 p-3">
                      <div className="eyebrow mb-2 text-sprout">Standing habits & guardrails</div>
                      <ul className="space-y-1.5 text-[12px] leading-relaxed text-muted-foreground">
                        {wf.habits.map((habit) => (
                          <li key={habit} className="flex gap-2">
                            <span className="mt-2 size-1.5 shrink-0 rounded-full bg-sprout" aria-hidden />
                            <span>{habit}</span>
                          </li>
                        ))}
                      </ul>
                    </div>
                  </div>

                  <div className="space-y-3 lg:col-span-6">
                    <div className="eyebrow">Commands used</div>
                    {wf.commands.map((cmd) => (
                      <SnippetBox key={cmd.label} snippet={cmd} />
                    ))}
                  </div>
                </div>
              </div>
            </Card>
          </div>
        ))}
      </div>
    </div>
  );
}

function ReferenceSection({
  authenticated,
  query,
  onQueryChange,
}: {
  authenticated: boolean;
  query: string;
  onQueryChange: (next: string) => void;
}) {
  const needle = query.trim().toLowerCase();

  const filteredGroups = useMemo(() => {
    if (!needle) return REFERENCE_GROUPS;
    return REFERENCE_GROUPS.map((group) => ({
      ...group,
      rows: group.rows.filter(
        (r) =>
          r.job.toLowerCase().includes(needle) ||
          r.command.toLowerCase().includes(needle) ||
          r.detail.toLowerCase().includes(needle) ||
          group.title.toLowerCase().includes(needle),
      ),
    })).filter((g) => g.rows.length > 0);
  }, [needle]);

  const filteredSkills = useMemo(() => {
    if (!needle) return BUILTIN_SKILLS;
    return BUILTIN_SKILLS.filter(
      (sk) => sk.name.toLowerCase().includes(needle) || sk.when.toLowerCase().includes(needle),
    );
  }, [needle]);

  return (
    <div className="space-y-6">
      <div className="relative max-w-md">
        <Search className="pointer-events-none absolute top-1/2 left-3 size-3.5 -translate-y-1/2 text-muted-foreground" />
        <Input
          value={query}
          onChange={(e) => onQueryChange(e.target.value)}
          placeholder="Filter commands, workflows, or skills…"
          aria-label="Filter CLI reference"
          className="h-9 rounded-lg border-border bg-card/80 pl-8 font-mono text-[12px]"
        />
      </div>

      {filteredGroups.length === 0 && filteredSkills.length === 0 ? (
        <Empty>No commands or built-in skills match “{query}”.</Empty>
      ) : (
        <>
          <div className="space-y-4">
            {filteredGroups.map((group) => (
              <Card key={group.id} title={group.title} sub={group.subtitle}>
                <div className="divide-y divide-border/80">
                  {group.rows.map((row) => (
                    <div
                      key={row.job}
                      className="flex flex-col gap-2 py-3 first:pt-0 last:pb-0 lg:grid lg:grid-cols-12 lg:items-start lg:gap-4"
                    >
                      <div className="lg:col-span-3">
                        <div className="text-[12.5px] font-medium text-foreground">{row.job}</div>
                        <p className="mt-0.5 text-[11.5px] leading-snug text-muted-foreground">{row.detail}</p>
                      </div>
                      <div className="flex items-start gap-2 rounded-lg border border-border bg-background/60 px-2.5 py-1.5 lg:col-span-7">
                        <code className="min-w-0 flex-1 overflow-x-auto font-mono text-[11px] whitespace-pre text-foreground">
                          {row.command}
                        </code>
                        <CopyButton text={row.command} className="shrink-0" />
                      </div>
                      <div className="flex lg:col-span-2 lg:justify-end">
                        {row.route && <CockpitLinks links={[row.route]} authenticated={authenticated} />}
                      </div>
                    </div>
                  ))}
                </div>
              </Card>
            ))}
          </div>

          {filteredSkills.length > 0 && (
            <Card
              title="Built-in Agent Skills"
              sub="Compiled into the hotbed binary, announced on every hotbed session start, and readable offline via hotbed skills get NAME."
              right={<CockpitLinks links={[{ to: "/skills", label: "Skills" }]} authenticated={authenticated} />}
            >
              <div className="divide-y divide-border/80">
                {filteredSkills.map((sk) => (
                  <div
                    key={sk.name}
                    className="flex flex-col gap-2 py-2.5 first:pt-0 last:pb-0 sm:flex-row sm:items-center sm:justify-between"
                  >
                    <div className="min-w-0 space-y-0.5">
                      <div className="flex flex-wrap items-center gap-2">
                        <code className="rounded bg-ember-wash px-1.5 py-0.5 font-mono text-[11px] font-medium text-primary">
                          {sk.name}
                        </code>
                        <span className="font-mono text-[10.5px] text-faint">hotbed skills get {sk.name}</span>
                      </div>
                      <p className="text-[12px] text-muted-foreground">{sk.when}</p>
                    </div>
                    <div className="flex shrink-0 items-center gap-2">
                      <CopyButton text={`hotbed skills get ${sk.name}`} label="Copy cmd" />
                      {sk.route && <CockpitLinks links={[sk.route]} authenticated={authenticated} />}
                    </div>
                  </div>
                ))}
              </div>
            </Card>
          )}
        </>
      )}
    </div>
  );
}

export function DocsPage() {
  const search = useSearch({ from: "/docs" });
  const navigate = useNavigate({ from: "/docs" });
  const { data: auth } = useAuthMe();
  const authenticated = Boolean(auth?.authenticated);
  const origin = useMemo(() => currentOrigin(), []);

  const tab: DocsTab = search.tab ?? "getting-started";
  const [queryInput, setQueryInput] = useState(search.q ?? "");

  const setTab = (next: DocsTab) => {
    void navigate({
      search: (prev) => ({
        ...prev,
        tab: next === "getting-started" ? undefined : next,
      }),
      replace: true,
    });
  };

  const handleQueryChange = (next: string) => {
    setQueryInput(next);
    void navigate({
      search: (prev) => ({
        ...prev,
        q: next.trim() ? next : undefined,
      }),
      replace: true,
    });
  };

  return (
    <div className="space-y-6">
      <PageTitle
        title="Documentation"
        sub="Getting started with Hotbed and the real multi-agent workflows used across daily T3 Code sessions."
        right={
          <Tabs
            value={tab}
            onValueChange={(v) => {
              if (isDocsTab(v)) setTab(v);
            }}
          >
            <TabsList className="h-9">
              <TabsTrigger value="getting-started" className="gap-1.5 font-mono text-[11.5px]">
                <Compass className="size-3.5" />
                <span>Getting Started</span>
              </TabsTrigger>
              <TabsTrigger value="workflows" className="gap-1.5 font-mono text-[11.5px]">
                <Workflow className="size-3.5" />
                <span>Workflows</span>
              </TabsTrigger>
              <TabsTrigger value="reference" className="gap-1.5 font-mono text-[11.5px]">
                <Terminal className="size-3.5" />
                <span>CLI & Map</span>
              </TabsTrigger>
            </TabsList>
          </Tabs>
        }
      />

      {tab === "getting-started" && (
        <GettingStartedSection
          origin={origin}
          authenticated={authenticated}
          onOpenWorkflows={() => setTab("workflows")}
        />
      )}

      {tab === "workflows" && <WorkflowsSection authenticated={authenticated} />}

      {tab === "reference" && (
        <ReferenceSection
          authenticated={authenticated}
          query={queryInput}
          onQueryChange={handleQueryChange}
        />
      )}

      <div className="flex flex-wrap items-center justify-between gap-2 border-t border-border pt-4 font-mono text-[11px] text-muted-foreground">
        <span className="inline-flex items-center gap-1.5">
          <BookOpen className="size-3.5 text-primary" />
          <span>Run hotbed --help or hotbed skills get hotbed for the live generated CLI reference.</span>
        </span>
        <CopyButton text="hotbed skills get hotbed/references/commands.md" label="Copy CLI ref cmd" />
      </div>
    </div>
  );
}
