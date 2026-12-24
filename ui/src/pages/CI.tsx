import { keepPreviousData, useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Link } from "@tanstack/react-router";
import { Clock, Play, Plus, Trash2 } from "lucide-react";
import { useMemo, useState } from "react";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Checkbox } from "@/components/ui/checkbox";
import { Dialog, DialogContent, DialogFooter, DialogHeader, DialogTitle, DialogTrigger } from "@/components/ui/dialog";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table";
import { Textarea } from "@/components/ui/textarea";
import { clients, type CIRun, type CIWorkflow } from "../api";
import { PageTitle } from "../components/PageTitle";
import { Card, Empty, StatTile } from "../components/Panel";
import { ProjectTag } from "../components/ProjectTag";
import { SessionLink } from "../components/SessionLink";
import { formatCIETA, durationMs, liveElapsedMs, useNow } from "../lib/ciTiming";
import { bytes, hhmm } from "../lib/format";
import { useProject } from "../lib/project";

const SAMPLE_WORKFLOW = `name: CI
on: [push, pull_request]
jobs:
  build:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v4
      - name: Build
        run: go build ./...
  test:
    needs: build
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v4
      - name: Test
        run: go test -race ./...
`;

export function ciStatusVariant(status: string, conclusion: string): "default" | "secondary" | "destructive" | "outline" {
  const s = conclusion || status;
  if (s === "failure") return "destructive";
  if (s === "running" || s === "queued") return "default";
  if (s === "success") return "secondary";
  return "outline";
}

export function CIPage() {
  const [project] = useProject();
  const qc = useQueryClient();
  const [open, setOpen] = useState(false);
  const [regOpen, setRegOpen] = useState(false);
  const [regName, setRegName] = useState("ci");
  const [repo, setRepo] = useState("");
  const [wfFile, setWfFile] = useState(".github/workflows/ci.yml");
  const [wfYaml, setWfYaml] = useState(SAMPLE_WORKFLOW);
  const [ref, setRef] = useState("refs/heads/main");
  const [jobFilter, setJobFilter] = useState("");
  const [keepOnFail, setKeepOnFail] = useState(true);
  const [gcMsg, setGcMsg] = useState("");

  const wfQ = useQuery({
    queryKey: ["ci-workflows", project ?? ""],
    queryFn: () =>
      clients.ci.listCIWorkflows({
        project: project ?? "",
        all: project === null,
      }),
    refetchInterval: (q) => (q.state.status === "error" ? false : 30_000),
    placeholderData: keepPreviousData,
  });
  const wfData = wfQ.data;

  const runsQ = useQuery({
    queryKey: ["ci-runs", project ?? ""],
    queryFn: () =>
      clients.ci.listCIRuns({
        project: project ?? "",
        all: project === null,
        limit: 50,
      }),
    refetchInterval: (q) =>
      q.state.status === "error"
        ? false
        : q.state.data?.runs.some((r) => r.status === "running" || r.status === "queued")
          ? 2500
          : 15_000,
    placeholderData: keepPreviousData,
  });
  const data = runsQ.data;

  const registerMut = useMutation({
    mutationFn: () =>
      clients.ci.registerCIWorkflow({
        name: regName.trim(),
        project: project ?? "",
        repo: repo.trim(),
        workflowFile: wfFile.trim(),
        workflowYaml: wfYaml,
        defaultRef: ref.trim() || "refs/heads/main",
        keepOnFail,
      }),
    onSuccess: async () => {
      setRegOpen(false);
      await qc.invalidateQueries({ queryKey: ["ci-workflows"] });
    },
  });

  const triggerMut = useMutation({
    mutationFn: (wf: CIWorkflow) =>
      clients.ci.triggerCIWorkflow({
        name: wf.name,
        project: wf.project,
        event: "workflow_dispatch",
      }),
    onSuccess: async () => {
      await Promise.all([
        qc.invalidateQueries({ queryKey: ["ci-runs"] }),
        qc.invalidateQueries({ queryKey: ["ci-workflows"] }),
      ]);
    },
  });

  const unregisterMut = useMutation({
    mutationFn: (wf: CIWorkflow) =>
      clients.ci.unregisterCIWorkflow({
        name: wf.name,
        project: wf.project,
      }),
    onSuccess: async () => {
      await qc.invalidateQueries({ queryKey: ["ci-workflows"] });
    },
  });

  const startMut = useMutation({
    mutationFn: () =>
      clients.ci.startCIRun({
        project: project ?? "",
        repo: repo.trim(),
        workflowFile: wfFile.trim(),
        workflowYaml: wfYaml,
        ref: ref.trim() || "refs/heads/main",
        jobFilter: jobFilter.trim(),
        keepOnFail,
      }),
    onSuccess: async () => {
      setOpen(false);
      await qc.invalidateQueries({ queryKey: ["ci-runs"] });
    },
  });

  const gcMut = useMutation({
    mutationFn: () => clients.ci.sweepCIObjects({ dryRun: false, maxAgeDays: 14 }),
    onSuccess: (res) => {
      setGcMsg(
        `Swept ${res.deletedObjects} expired R2 objects (${bytes(Number(res.deletedBytes))}) out of ${res.scannedObjects} scanned.`,
      );
    },
  });

  const workflows: CIWorkflow[] = wfData?.workflows ?? [];
  const rawRuns = data?.runs;
  const runs: CIRun[] = rawRuns ?? [];
  const { active, passed, failed, p50 } = useMemo(() => {
    let activeCount = 0;
    let passedCount = 0;
    let failedCount = 0;
    const completedDurs: number[] = [];
    for (const r of rawRuns ?? []) {
      if (r.status === "running" || r.status === "queued") activeCount++;
      if (r.conclusion === "success") passedCount++;
      else if (r.conclusion === "failure") failedCount++;
      if (r.status === "completed" && r.durationMs > 0n) completedDurs.push(Number(r.durationMs));
    }
    completedDurs.sort((a, b) => a - b);
    return {
      active: activeCount,
      passed: passedCount,
      failed: failedCount,
      p50: completedDurs[Math.floor(completedDurs.length / 2)] ?? 0,
    };
  }, [rawRuns]);
  const nowMs = useNow(active > 0);
  const scopeLabel = project ?? "every project";

  return (
    <div className="space-y-6">
      <div className="flex flex-wrap items-start justify-between gap-3">
        <PageTitle
          title="CI Workflows"
          sub={`GitHub-compatible DAG workflows in ${scopeLabel}, running on hotbed copy-on-write workspaces with live streaming logs, eBPF profiling, surgical node reruns, and R2 archival with TTL expiration.`}
        />
        <div className="flex items-center gap-2">
          <Button variant="outline" size="sm" onClick={() => gcMut.mutate()} disabled={gcMut.isPending}>
            <Trash2 className="h-3.5 w-3.5" />
            Sweep Expired R2
          </Button>
          <Dialog open={regOpen} onOpenChange={setRegOpen}>
            <DialogTrigger render={<Button variant="outline" size="sm" />}>
              <Plus className="h-3.5 w-3.5" />
              Register Workflow
            </DialogTrigger>
            <DialogContent className="sm:max-w-xl">
              <DialogHeader>
                <DialogTitle>Register GitHub-Compatible CI Workflow</DialogTitle>
              </DialogHeader>
              <div className="space-y-3 py-2">
                <div className="grid grid-cols-2 gap-3">
                  <div className="space-y-1">
                    <Label htmlFor="ci-reg-name">Workflow Slug</Label>
                    <Input id="ci-reg-name" value={regName} onChange={(e) => setRegName(e.target.value)} placeholder="e.g. ci, nightly, hunt" />
                  </div>
                  <div className="space-y-1">
                    <Label htmlFor="ci-reg-file">Workflow File Path</Label>
                    <Input id="ci-reg-file" value={wfFile} onChange={(e) => setWfFile(e.target.value)} />
                  </div>
                </div>
                <div className="grid grid-cols-2 gap-3">
                  <div className="space-y-1">
                    <Label htmlFor="ci-reg-repo">Repo (optional, defaults to project repo)</Label>
                    <Input id="ci-reg-repo" value={repo} onChange={(e) => setRepo(e.target.value)} placeholder="e.g. cladefs" />
                  </div>
                  <div className="space-y-1">
                    <Label htmlFor="ci-reg-ref">Default Ref</Label>
                    <Input id="ci-reg-ref" value={ref} onChange={(e) => setRef(e.target.value)} />
                  </div>
                </div>
                <div className="space-y-1">
                  <Label htmlFor="ci-reg-yaml">Workflow YAML</Label>
                  <Textarea
                    id="ci-reg-yaml"
                    rows={11}
                    className="font-mono text-xs"
                    value={wfYaml}
                    onChange={(e) => setWfYaml(e.target.value)}
                  />
                </div>
                <label className="flex items-center gap-2 text-xs text-muted-foreground">
                  <Checkbox checked={keepOnFail} onCheckedChange={(v) => setKeepOnFail(Boolean(v))} />
                  Keep failed workspaces alive for live shell debugging
                </label>
                {registerMut.isError && <p className="text-xs text-destructive">{String(registerMut.error)}</p>}
              </div>
              <DialogFooter>
                <Button variant="outline" onClick={() => setRegOpen(false)}>
                  Cancel
                </Button>
                <Button onClick={() => registerMut.mutate()} disabled={registerMut.isPending || !regName.trim() || !wfYaml.trim()}>
                  Save Workflow
                </Button>
              </DialogFooter>
            </DialogContent>
          </Dialog>
          <Dialog open={open} onOpenChange={setOpen}>
            <DialogTrigger render={<Button size="sm" />}>
              <Play className="h-3.5 w-3.5" />
              Run Workflow
            </DialogTrigger>
            <DialogContent className="sm:max-w-xl">
              <DialogHeader>
                <DialogTitle>Start GitHub-Compatible CI Run</DialogTitle>
              </DialogHeader>
              <div className="space-y-3 py-2">
                <div className="grid grid-cols-2 gap-3">
                  <div className="space-y-1">
                    <Label htmlFor="ci-repo">Repo (optional, defaults to project repo)</Label>
                    <Input id="ci-repo" value={repo} onChange={(e) => setRepo(e.target.value)} placeholder="e.g. hotbed" />
                  </div>
                  <div className="space-y-1">
                    <Label htmlFor="ci-ref">Git Ref</Label>
                    <Input id="ci-ref" value={ref} onChange={(e) => setRef(e.target.value)} />
                  </div>
                </div>
                <div className="grid grid-cols-2 gap-3">
                  <div className="space-y-1">
                    <Label htmlFor="ci-file">Workflow Label</Label>
                    <Input id="ci-file" value={wfFile} onChange={(e) => setWfFile(e.target.value)} />
                  </div>
                  <div className="space-y-1">
                    <Label htmlFor="ci-job">Single Job Filter (optional)</Label>
                    <Input id="ci-job" value={jobFilter} onChange={(e) => setJobFilter(e.target.value)} placeholder="e.g. test" />
                  </div>
                </div>
                <div className="space-y-1">
                  <Label htmlFor="ci-yaml">Workflow YAML</Label>
                  <Textarea
                    id="ci-yaml"
                    rows={11}
                    className="font-mono text-xs"
                    value={wfYaml}
                    onChange={(e) => setWfYaml(e.target.value)}
                  />
                </div>
                <label className="flex items-center gap-2 text-xs text-muted-foreground">
                  <Checkbox checked={keepOnFail} onCheckedChange={(v) => setKeepOnFail(Boolean(v))} />
                  Keep failed workspaces alive for live shell debugging
                </label>
                {startMut.isError && <p className="text-xs text-destructive">{String(startMut.error)}</p>}
              </div>
              <DialogFooter>
                <Button variant="outline" onClick={() => setOpen(false)}>
                  Cancel
                </Button>
                <Button onClick={() => startMut.mutate()} disabled={startMut.isPending || !wfYaml.trim()}>
                  Start Run
                </Button>
              </DialogFooter>
            </DialogContent>
          </Dialog>
        </div>
      </div>

      {gcMsg && <p className="font-mono text-xs text-muted-foreground">{gcMsg}</p>}
      {(wfQ.isError || runsQ.isError || triggerMut.isError || unregisterMut.isError || gcMut.isError) && (
        <div className="rounded-xl border border-critical/40 bg-card px-4 py-2.5 font-mono text-[11.5px] text-critical">
          {wfQ.isError
            ? `Could not load CI workflows: ${String(wfQ.error)}`
            : runsQ.isError
              ? `Could not load CI runs: ${String(runsQ.error)}`
              : triggerMut.isError
                ? `Could not trigger workflow: ${String(triggerMut.error)}`
                : unregisterMut.isError
                  ? `Could not unregister workflow: ${String(unregisterMut.error)}`
                  : `Could not sweep expired R2 objects: ${String(gcMut.error)}`}
        </div>
      )}

      <div className="grid grid-cols-2 gap-3 sm:grid-cols-4">
        <StatTile label="Registered Workflows" value={workflows.length} foot={`${workflows.reduce((s, w) => s + w.matrixJobCount, 0)} matrix jobs`} />
        <StatTile label="Runs" value={runs.length} foot={`${passed} passed, ${failed} failed`} />
        <StatTile label="Active" value={active} tone="ember" foot="live DAGs on fleet" />
        <StatTile label="Median Duration" value={p50 > 0 ? durationMs(p50) : "—"} foot="p50 completed wall time" />
      </div>

      <Card title="Registered Workflows" sub="Registered GitHub Actions workflows ready for manual triggers or automatic cron schedules.">
        {workflows.length === 0 ? (
          <Empty>
            No registered CI workflows in {scopeLabel}. Register one with{" "}
            <span className="font-mono">hotbed ci register ci -p PROJECT --workflow .github/workflows/ci.yml</span>.
          </Empty>
        ) : (
          <Table>
            <TableHeader>
              <TableRow>
                <TableHead>Workflow</TableHead>
                <TableHead>Triggers</TableHead>
                <TableHead>Jobs</TableHead>
                <TableHead>Next Schedule</TableHead>
                <TableHead>Last Run</TableHead>
                <TableHead className="text-right">Actions</TableHead>
              </TableRow>
            </TableHeader>
            <TableBody>
              {workflows.map((wf) => (
                <TableRow key={`${wf.project}/${wf.name}`}>
                  <TableCell>
                    <div className="flex items-center gap-2">
                      <span className="font-medium">{wf.workflowName || wf.name}</span>
                      <span className="font-mono text-xs text-muted-foreground">{wf.name}</span>
                      {project === null && wf.project && <ProjectTag name={wf.project} />}
                      {wf.paused && <Badge variant="outline">paused</Badge>}
                    </div>
                    <div className="font-mono text-[11px] text-muted-foreground">{wf.workflowFile}</div>
                  </TableCell>
                  <TableCell>
                    <div className="flex flex-wrap gap-1">
                      {wf.pushBranches.length > 0 && (
                        <Badge variant="outline" className="font-mono text-[10px]">
                          push:{wf.pushBranches.join(",")}
                        </Badge>
                      )}
                      {wf.pushTags.length > 0 && (
                        <Badge variant="outline" className="font-mono text-[10px]">
                          tag:{wf.pushTags.join(",")}
                        </Badge>
                      )}
                      {wf.pullRequest && (
                        <Badge variant="outline" className="font-mono text-[10px]">
                          PR
                        </Badge>
                      )}
                      {wf.crons.map((c) => (
                        <Badge key={c} variant="secondary" className="font-mono text-[10px]">
                          <Clock className="mr-1 h-2.5 w-2.5" />
                          {c}
                        </Badge>
                      ))}
                      {wf.workflowDispatch && (
                        <Badge variant="outline" className="font-mono text-[10px]">
                          manual
                        </Badge>
                      )}
                    </div>
                  </TableCell>
                  <TableCell className="font-mono text-xs">
                    {wf.jobCount} jobs ({wf.matrixJobCount} cells)
                    <div className="max-w-xs truncate text-[10px] text-muted-foreground">{wf.jobKeys.join(", ")}</div>
                    {wf.excludeJobs.length > 0 && (
                      <div className="mt-0.5 text-[10px] text-amber-600 dark:text-amber-400">
                        excluded: {wf.excludeJobs.join(", ")}
                      </div>
                    )}
                  </TableCell>
                  <TableCell className="font-mono text-xs text-muted-foreground">
                    {wf.nextAt > 0n ? hhmm(Number(wf.nextAt)) : "—"}
                  </TableCell>
                  <TableCell>
                    {wf.lastRunId ? (
                      <Link to="/ci/$id" params={{ id: wf.lastRunId }} className="inline-flex items-center gap-1.5 hover:underline">
                        <Badge variant={ciStatusVariant(wf.lastRunStatus, wf.lastRunConclusion)}>
                          {wf.lastRunConclusion || wf.lastRunStatus || "run"}
                        </Badge>
                        <span className="font-mono text-xs text-primary">{wf.lastRunId}</span>
                      </Link>
                    ) : (
                      <span className="text-xs text-muted-foreground">—</span>
                    )}
                  </TableCell>
                  <TableCell className="text-right">
                    <div className="inline-flex items-center gap-1.5">
                      <Button
                        size="sm"
                        variant="outline"
                        onClick={() => triggerMut.mutate(wf)}
                        disabled={triggerMut.isPending}
                      >
                        <Play className="h-3 w-3" />
                        Run
                      </Button>
                      <Button
                        size="sm"
                        variant="ghost"
                        onClick={() => unregisterMut.mutate(wf)}
                        disabled={unregisterMut.isPending}
                        aria-label={`Unregister ${wf.name}`}
                      >
                        <Trash2 className="h-3.5 w-3.5 text-muted-foreground" />
                      </Button>
                    </div>
                  </TableCell>
                </TableRow>
              ))}
            </TableBody>
          </Table>
        )}
      </Card>

      <Card title="Recent Workflow Runs" sub="Click any run to inspect its interactive DAG, rerun individual nodes or matrix cells, or debug live workspaces.">
        {runs.length === 0 ? (
          <Empty>
            No CI runs in {scopeLabel} yet. Start one with{" "}
            <span className="font-mono">hotbed ci run --workflow .github/workflows/ci.yml</span> or the Run Workflow button above.
          </Empty>
        ) : (
          <Table>
            <TableHeader>
              <TableRow>
                <TableHead>Run</TableHead>
                <TableHead>Workflow</TableHead>
                <TableHead>Status</TableHead>
                <TableHead>Jobs</TableHead>
                <TableHead>Session</TableHead>
                <TableHead>Ref</TableHead>
                <TableHead className="text-right">Elapsed</TableHead>
                <TableHead className="text-right">ETA / Ended</TableHead>
                <TableHead className="text-right">Started</TableHead>
              </TableRow>
            </TableHeader>
            <TableBody>
              {runs.map((r) => {
                const elapsed = liveElapsedMs(r.status, r.startedAt, r.durationMs, nowMs);
                const eta = formatCIETA({
                  status: r.status,
                  elapsedMs: elapsed,
                  estimatedTotalMs: Number(r.estimatedDurationMs),
                  endedAt: Number(r.endedAt),
                  nowMs,
                });
                const isRunning = r.status === "running";
                return (
                  <TableRow key={r.id}>
                    <TableCell className="font-mono text-xs">
                      <Link to="/ci/$id" params={{ id: r.id }} className="text-primary hover:underline">
                        {r.id}
                      </Link>
                    </TableCell>
                    <TableCell>
                      <div className="flex items-center gap-2">
                        <Link to="/ci/$id" params={{ id: r.id }} className="font-medium hover:underline">
                          {r.workflowName}
                        </Link>
                        {project === null && r.project && <ProjectTag name={r.project} />}
                      </div>
                    </TableCell>
                    <TableCell>
                      <Badge variant={ciStatusVariant(r.status, r.conclusion)}>{r.conclusion || r.status}</Badge>
                    </TableCell>
                    <TableCell className="font-mono text-xs text-muted-foreground">
                      {r.jobsTotal > 0 ? (
                        <div>
                          <span>
                            {r.jobsCompleted}/{r.jobsTotal}
                          </span>
                          {r.jobsRunning > 0 && <span className="ml-1.5 text-primary">{r.jobsRunning} run</span>}
                          {r.jobsFailed > 0 && <span className="ml-1.5 text-destructive">{r.jobsFailed} fail</span>}
                          {r.jobsSkipped > 0 && <span className="ml-1.5 text-amber-600 dark:text-amber-400">{r.jobsSkipped} skip</span>}
                        </div>
                      ) : (
                        "—"
                      )}
                    </TableCell>
                    <TableCell>{r.sessionId ? <SessionLink id={r.sessionId} /> : <span className="text-muted-foreground">—</span>}</TableCell>
                    <TableCell className="font-mono text-xs text-muted-foreground">
                      {r.ref.replace(/^refs\/heads\//, "")}
                      {r.sha ? ` @${r.sha.slice(0, 7)}` : ""}
                    </TableCell>
                    <TableCell className="text-right font-mono text-xs">
                      <div>{elapsed > 0 ? durationMs(elapsed) : "—"}</div>
                      {isRunning && eta.progress !== null && (
                        <div className="ml-auto mt-1 h-1 w-20 overflow-hidden rounded-full bg-muted">
                          <div
                            className={`h-full transition-all ${eta.over ? "bg-amber-500" : "bg-primary"}`}
                            style={{ width: `${Math.round(eta.progress * 100)}%` }}
                          />
                        </div>
                      )}
                    </TableCell>
                    <TableCell className="text-right font-mono text-xs">
                      <div className={eta.over ? "text-amber-600 dark:text-amber-400" : isRunning ? "text-foreground" : "text-muted-foreground"}>
                        {eta.label}
                      </div>
                      {eta.sub && <div className="text-[10px] text-muted-foreground">{eta.sub}</div>}
                    </TableCell>
                    <TableCell className="text-right font-mono text-xs text-muted-foreground">
                      {r.startedAt > 0n ? hhmm(Number(r.startedAt)) : "—"}
                    </TableCell>
                  </TableRow>
                );
              })}
            </TableBody>
          </Table>
        )}
      </Card>
    </div>
  );
}
