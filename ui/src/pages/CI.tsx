import { keepPreviousData, useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Link } from "@tanstack/react-router";
import { Play, Trash2 } from "lucide-react";
import { useState } from "react";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Checkbox } from "@/components/ui/checkbox";
import { Dialog, DialogContent, DialogFooter, DialogHeader, DialogTitle, DialogTrigger } from "@/components/ui/dialog";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table";
import { Textarea } from "@/components/ui/textarea";
import { clients, type CIRun } from "../api";
import { PageTitle } from "../components/PageTitle";
import { Card, Empty, StatTile } from "../components/Panel";
import { ProjectTag } from "../components/ProjectTag";
import { SessionLink } from "../components/SessionLink";
import { bytes, duration, hhmm } from "../lib/format";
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
  const [repo, setRepo] = useState("");
  const [wfFile, setWfFile] = useState(".github/workflows/ci.yml");
  const [wfYaml, setWfYaml] = useState(SAMPLE_WORKFLOW);
  const [ref, setRef] = useState("refs/heads/main");
  const [jobFilter, setJobFilter] = useState("");
  const [keepOnFail, setKeepOnFail] = useState(true);
  const [gcMsg, setGcMsg] = useState("");

  const { data } = useQuery({
    queryKey: ["ci-runs", project ?? ""],
    queryFn: () =>
      clients.ci.listCIRuns({
        project: project ?? "",
        all: project === null,
        limit: 50,
      }),
    refetchInterval: 2500,
    placeholderData: keepPreviousData,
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

  const runs: CIRun[] = data?.runs ?? [];
  const active = runs.filter((r) => r.status === "running" || r.status === "queued").length;
  const passed = runs.filter((r) => r.conclusion === "success").length;
  const failed = runs.filter((r) => r.conclusion === "failure").length;
  const completedDurs = runs
    .filter((r) => r.status === "completed" && r.durationMs > 0n)
    .map((r) => Number(r.durationMs))
    .sort((a, b) => a - b);
  const p50 = completedDurs[Math.floor(completedDurs.length / 2)] ?? 0;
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

      <div className="grid grid-cols-2 gap-3 sm:grid-cols-4">
        <StatTile label="Runs" value={runs.length} foot={`${passed} passed, ${failed} failed`} />
        <StatTile label="Active" value={active} tone="ember" foot="live DAGs on fleet" />
        <StatTile label="Median Duration" value={p50 > 0 ? duration(p50) : "—"} foot="p50 completed wall time" />
        <StatTile label="Storage" value="R2 + CoW" foot="14d TTL for archived logs & big outputs" />
      </div>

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
                <TableHead>Session</TableHead>
                <TableHead>Ref</TableHead>
                <TableHead className="text-right">Duration</TableHead>
                <TableHead className="text-right">Started</TableHead>
              </TableRow>
            </TableHeader>
            <TableBody>
              {runs.map((r) => (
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
                  <TableCell>{r.sessionId ? <SessionLink id={r.sessionId} /> : <span className="text-muted-foreground">—</span>}</TableCell>
                  <TableCell className="font-mono text-xs text-muted-foreground">
                    {r.ref.replace(/^refs\/heads\//, "")}
                    {r.sha ? ` @${r.sha.slice(0, 7)}` : ""}
                  </TableCell>
                  <TableCell className="text-right font-mono text-xs">{r.durationMs > 0n ? duration(Number(r.durationMs)) : "—"}</TableCell>
                  <TableCell className="text-right font-mono text-xs text-muted-foreground">
                    {r.startedAt > 0n ? hhmm(Number(r.startedAt)) : "—"}
                  </TableCell>
                </TableRow>
              ))}
            </TableBody>
          </Table>
        )}
      </Card>
    </div>
  );
}
