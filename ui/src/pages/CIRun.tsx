import { queryOptions, useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Link, useNavigate, useParams, useSearch } from "@tanstack/react-router";
import { Cpu, Download, FastForward, RotateCcw, SlidersHorizontal, Square, Terminal } from "lucide-react";
import { useMemo, useState } from "react";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Checkbox } from "@/components/ui/checkbox";
import { Dialog, DialogContent, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table";
import { Tabs, TabsContent, TabsList, TabsTrigger } from "@/components/ui/tabs";
import { Textarea } from "@/components/ui/textarea";
import { CIRerunMode, clients, type CIJob } from "../api";
import { PageTitle } from "../components/PageTitle";
import { Card, Empty, StatTile } from "../components/Panel";
import { SessionLink } from "../components/SessionLink";
import { downloadCIArtifact } from "../lib/ciArtifacts";
import { durationMs, formatCIETA, liveElapsedMs, useNow } from "../lib/ciTiming";
import { bytes, hhmm } from "../lib/format";
import { ciStatusVariant } from "./CI";

export type CIRunTab = "dag" | "logs" | "blobs" | "annotations";

export interface CIRunSearch {
  tab?: CIRunTab;
  job?: string;
}

const INITIAL_CI_LOG_BYTES = 512 * 1024;
const MAX_CI_LOG_BYTES = 4 * 1024 * 1024;

export function isCIRunActive(data?: { run?: { status: string }; jobs?: ReadonlyArray<{ status: string }> }): boolean {
  if (!data) return false;
  if (data.run?.status === "running" || data.run?.status === "queued") return true;
  return (data.jobs ?? []).some((j) => j.status === "running" || j.status === "queued");
}

export function ciLogQueryKey(runId: string, jobId: string, attempt: number, status: string, maxBytes: number) {
  return ["ci-log", runId, jobId, attempt, status, maxBytes] as const;
}

export function ciRunQueryOptions(runId: string) {
  return queryOptions({
    queryKey: ["ci-run", runId] as const,
    queryFn: () => clients.ci.getCIRun({ runId }),
    refetchInterval: (q) => (q.state.status === "error" ? false : isCIRunActive(q.state.data) ? 1500 : 30_000),
  });
}

export function keepPreviousForSameJob<T>(
  prev: T | undefined,
  prevQuery: { queryKey: readonly unknown[] } | undefined,
  jobId: string,
  runId?: string,
): T | undefined {
  if (runId !== undefined && prevQuery?.queryKey[1] !== runId) return undefined;
  return prevQuery?.queryKey[2] === jobId ? prev : undefined;
}

export function CIRunPage() {
  const { id } = useParams({ from: "/ci/$id" });
  const search = useSearch({ from: "/ci/$id" });
  const navigate = useNavigate({ from: "/ci/$id" });
  const qc = useQueryClient();

  const tab: CIRunTab = search.tab ?? "dag";
  const [overrideTarget, setOverrideTarget] = useState<{ jobKey: string; jobId: string; label: string } | null>(null);
  const [overrideMode, setOverrideMode] = useState<CIRerunMode>(CIRerunMode.CI_RERUN_MODE_SINGLE);
  const [overrideCpus, setOverrideCpus] = useState("0");
  const [overrideMemGb, setOverrideMemGb] = useState("0");
  const [overrideArch, setOverrideArch] = useState("");
  const [overrideEnv, setOverrideEnv] = useState("");
  const [overrideStep, setOverrideStep] = useState("");
  const [overrideKeepWs, setOverrideKeepWs] = useState(true);

  const runQ = useQuery(ciRunQueryOptions(id));
  const data = runQ.data;

  const jobs = data?.jobs;
  const blobs = data?.blobs;
  const artifacts = data?.artifacts;
  const criticalPath = data?.perf?.criticalPath;
  const isRunActive = isCIRunActive(data);
  const nowMs = useNow(isRunActive);

  const [downloadingArtifact, setDownloadingArtifact] = useState<string | null>(null);
  const [artifactError, setArtifactError] = useState<string | null>(null);

  const critSet = useMemo(() => new Set(criticalPath ?? []), [criticalPath]);
  const { doneCount, runningCount, queuedCount, maxLayer, byLayer } = useMemo(() => {
    let done = 0;
    let running = 0;
    let queued = 0;
    let maxL = 0;
    const layers = new Map<number, Map<string, CIJob[]>>();
    for (const j of jobs ?? []) {
      if (j.status === "completed") done++;
      else if (j.status === "running") running++;
      else if (j.status === "queued") queued++;
      if (j.layer > maxL) maxL = j.layer;
      let keyMap = layers.get(j.layer);
      if (!keyMap) {
        keyMap = new Map();
        layers.set(j.layer, keyMap);
      }
      const list = keyMap.get(j.jobKey);
      if (list) list.push(j);
      else keyMap.set(j.jobKey, [j]);
    }
    return { doneCount: done, runningCount: running, queuedCount: queued, maxLayer: maxL, byLayer: layers };
  }, [jobs]);
  const blobsStoredBytes = useMemo(
    () => (blobs ?? []).reduce((acc, b) => acc + Number(b.bytesStored), 0),
    [blobs],
  );
  const artifactsStoredBytes = useMemo(
    () => (artifacts ?? []).reduce((acc, a) => acc + Number(a.sizeBytes), 0),
    [artifacts],
  );

  const jobList = jobs ?? [];
  const selectedJobId = search.job && jobList.some((j) => j.id === search.job) ? search.job : (jobList[0]?.id ?? "");
  const selectedJob = jobList.find((j) => j.id === selectedJobId);
  const selectedJobKey = `${selectedJobId}:${selectedJob?.attempt ?? 1}`;
  const [logLimits, setLogLimits] = useState<Record<string, number>>({});
  const logLimit = logLimits[selectedJobKey] ?? INITIAL_CI_LOG_BYTES;

  const logQ = useQuery({
    queryKey: ciLogQueryKey(id, selectedJobId, selectedJob?.attempt ?? 1, selectedJob?.status ?? "", logLimit),
    queryFn: () => clients.ci.getCILog({ runId: id, jobId: selectedJobId, afterOffset: 0n, maxBytes: logLimit }),
    enabled: tab === "logs" && Boolean(selectedJobId),
    refetchInterval: (q) => (q.state.status === "error" ? false : selectedJob?.status === "running" ? 1000 : false),
    placeholderData: (prev, prevQuery) => keepPreviousForSameJob(prev, prevQuery, selectedJobId, id),
  });
  const logData = logQ.data;

  const { data: hydratedOutputs } = useQuery({
    queryKey: ["ci-output", id, selectedJobId, selectedJob?.attempt ?? 1],
    queryFn: () => clients.ci.getCIOutput({ runId: id, jobId: selectedJobId }),
    enabled: tab === "logs" && Boolean(selectedJobId && selectedJob && Object.keys(selectedJob.outputs).length > 0),
    placeholderData: (prev, prevQuery) => keepPreviousForSameJob(prev, prevQuery, selectedJobId, id),
  });

  const rerunMut = useMutation({
    mutationFn: (opts: {
      mode: CIRerunMode;
      jobKey?: string;
      jobId?: string;
      env?: string[];
      stepOverrides?: string[];
      vmCpus?: number;
      vmMemoryBytes?: bigint;
      arch?: string;
      keepWorkspace?: boolean;
    }) =>
      clients.ci.rerunCINodes({
        runId: id,
        mode: opts.mode,
        jobKey: opts.jobKey ?? "",
        jobId: opts.jobId ?? "",
        env: opts.env ?? [],
        stepOverrides: opts.stepOverrides ?? [],
        vmCpus: opts.vmCpus ?? 0,
        vmMemoryBytes: opts.vmMemoryBytes ?? 0n,
        arch: opts.arch ?? "",
        keepOnFail: true,
        keepWorkspace: opts.keepWorkspace ?? false,
      }),
    onSuccess: async () => {
      setOverrideTarget(null);
      await qc.invalidateQueries({ queryKey: ["ci-run", id] });
    },
  });

  const cancelMut = useMutation({
    mutationFn: () => clients.ci.cancelCIRun({ runId: id }),
    onSuccess: async () => {
      await qc.invalidateQueries({ queryKey: ["ci-run", id] });
    },
  });

  if (!data?.run) {
    if (runQ.isError) {
      return (
        <div className="space-y-3">
          <div className="rounded-xl border border-critical/40 bg-card px-4 py-3 font-mono text-[12px] text-critical">
            Cannot load CI run {id}: {String(runQ.error)}
          </div>
          <Link
            to="/ci"
            className="inline-block rounded-lg border border-border px-3 py-1.5 font-mono text-[11.5px] text-muted-foreground hover:border-border-strong hover:text-foreground"
          >
            ← all CI runs
          </Link>
        </div>
      );
    }
    return (
      <Card>
        <Empty>Loading CI run {id}…</Empty>
      </Card>
    );
  }

  const run = data.run;
  const perf = data.perf;
  const blobList = blobs ?? [];
  const artifactList = artifacts ?? [];
  const annotations = data.annotations ?? [];

  const handleDownloadArtifact = async (name: string) => {
    setArtifactError(null);
    setDownloadingArtifact(name);
    try {
      await downloadCIArtifact(id, name, {
        getArtifact: (req) => clients.ci.getCIArtifact(req),
      });
    } catch (err) {
      setArtifactError(err instanceof Error ? err.message : String(err));
    } finally {
      setDownloadingArtifact(null);
    }
  };
  const liveWallMs = liveElapsedMs(run.status, run.startedAt, run.durationMs || perf?.wallClockMs || 0n, nowMs);
  const runETA = formatCIETA({
    status: run.status,
    elapsedMs: liveWallMs,
    estimatedTotalMs: Number(perf?.estimatedTotalMs || run.estimatedDurationMs || 0n),
    estimatedEndAt: Number(perf?.estimatedEndAt || 0n),
    endedAt: Number(run.endedAt),
    nowMs,
  });

  const setView = (next: Partial<CIRunSearch>) => {
    void navigate({ search: (prev) => ({ ...prev, ...next }), replace: true });
  };

  const submitOverrides = () => {
    if (!overrideTarget) return;
    const envLines = overrideEnv
      .split("\n")
      .map((l) => l.trim())
      .filter((l) => l.includes("="));
    const stepLines = overrideStep
      .split("\n")
      .map((l) => l.trim())
      .filter((l) => l.includes("="));
    const rawMemGb = Number(overrideMemGb);
    const memGb = Number.isFinite(rawMemGb) && rawMemGb > 0 ? rawMemGb : 0;
    const rawCpus = Number(overrideCpus);
    const vmCpus = Number.isFinite(rawCpus) && rawCpus > 0 ? Math.trunc(rawCpus) : 0;
    rerunMut.mutate({
      mode: overrideMode,
      jobKey: overrideTarget.jobKey,
      jobId: overrideTarget.jobId,
      env: envLines,
      stepOverrides: stepLines,
      vmCpus,
      vmMemoryBytes: memGb > 0 ? BigInt(Math.round(memGb * 1024 * 1024 * 1024)) : 0n,
      arch: overrideArch.trim(),
      keepWorkspace: overrideKeepWs,
    });
  };

  return (
    <div className="space-y-6">
      <div className="flex flex-wrap items-start justify-between gap-3">
        <div className="space-y-1.5">
          <PageTitle
            title={run.workflowName}
            sub={`${run.id} · ${run.project}/${run.repo || "—"} · ${run.ref}${run.sha ? ` @${run.sha.slice(0, 8)}` : ""}`}
          />
          <div className="flex flex-wrap items-center gap-2 text-xs">
            <Badge variant={ciStatusVariant(run.status, run.conclusion)}>{run.conclusion || run.status}</Badge>
            {run.sessionId && <SessionLink id={run.sessionId} />}
          </div>
        </div>
        <div className="flex flex-wrap items-center gap-2">
          <Button
            variant="outline"
            size="sm"
            onClick={() => rerunMut.mutate({ mode: CIRerunMode.CI_RERUN_MODE_FAILED })}
            disabled={rerunMut.isPending}
          >
            <RotateCcw className="h-3.5 w-3.5" />
            Rerun Failed Only
          </Button>
          {(run.status === "running" || run.status === "queued") && (
            <Button variant="destructive" size="sm" onClick={() => cancelMut.mutate()} disabled={cancelMut.isPending}>
              <Square className="h-3.5 w-3.5" />
              Cancel Run
            </Button>
          )}
        </div>
      </div>

      {(cancelMut.isError || (rerunMut.isError && overrideTarget === null)) && (
        <div className="rounded-xl border border-critical/40 bg-card px-4 py-2.5 font-mono text-[11.5px] text-critical">
          {cancelMut.isError ? `Cancel failed: ${String(cancelMut.error)}` : `Rerun failed: ${String(rerunMut.error)}`}
        </div>
      )}

      <div className="grid grid-cols-2 gap-3 sm:grid-cols-5">
        <StatTile
          label="Wall Clock"
          value={liveWallMs > 0 ? durationMs(liveWallMs) : "—"}
          foot={`${doneCount}/${jobList.length} done${runningCount > 0 ? ` · ${runningCount} running` : ""}${queuedCount > 0 ? ` · ${queuedCount} queued` : ""}`}
        />
        <StatTile
          label={run.status === "completed" ? "Finished" : "Estimated End"}
          value={runETA.label}
          tone={runETA.over ? "ember" : undefined}
          foot={
            runETA.sub
              ? `${runETA.sub}${perf && perf.estimatedTotalMs > 0n ? ` · est ${durationMs(perf.estimatedTotalMs)} total` : ""}`
              : run.startedAt > 0n
                ? `started ${hhmm(Number(run.startedAt))}`
                : "—"
          }
        />
        <StatTile
          label="Parallelism"
          value={perf ? `${perf.parallelismRatio.toFixed(2)}x` : "—"}
          foot={perf ? `total work ${durationMs(perf.totalJobWorkMs)}` : ""}
        />
        <StatTile
          label="Critical Path"
          value={perf && perf.criticalPathMs > 0n ? durationMs(perf.criticalPathMs) : "—"}
          foot={perf?.criticalPath.join(" → ") || "—"}
        />
        <StatTile
          label="R2 Archived Objects"
          value={artifactList.length + blobList.length}
          foot={`${artifactList.length > 0 ? `${artifactList.length} artifact${artifactList.length === 1 ? "" : "s"} · ` : ""}${bytes(blobsStoredBytes + artifactsStoredBytes)} stored (14d TTL)`}
        />
      </div>
      {run.status === "running" && runETA.progress !== null && (
        <div className="h-1.5 w-full overflow-hidden rounded-full bg-muted">
          <div
            className={`h-full transition-all ${runETA.over ? "bg-amber-500" : "bg-primary"}`}
            style={{ width: `${Math.round(runETA.progress * 100)}%` }}
          />
        </div>
      )}

      <Tabs value={tab} onValueChange={(v) => setView({ tab: v as CIRunTab })}>
        <TabsList>
          <TabsTrigger value="dag">DAG &amp; Node Reruns ({jobList.length})</TabsTrigger>
          <TabsTrigger value="logs">Logs &amp; Outputs</TabsTrigger>
          <TabsTrigger value="blobs">R2 Object Store ({artifactList.length + blobList.length})</TabsTrigger>
          <TabsTrigger value="annotations">Annotations ({annotations.length})</TabsTrigger>
        </TabsList>

        <TabsContent value="dag" className="space-y-4 pt-3">
          <Card
            title="Workflow DAG"
            sub="Rerun any individual node or matrix cell in place (reusing upstream outputs & artifacts from R2), or jump straight into Hotbed's native Command eBPF profiler and live Workspace shell."
          >
            <div className="flex gap-4 overflow-x-auto pb-2">
              {Array.from({ length: maxLayer + 1 }, (_, layer) => {
                const keyMap = byLayer.get(layer);
                if (!keyMap) return null;
                return (
                  <div key={layer} className="min-w-[260px] flex-1 space-y-3">
                    <div className="font-mono text-[11px] uppercase tracking-wider text-muted-foreground">
                      Stage {layer + 1}
                    </div>
                    {[...keyMap.entries()].map(([jobKey, legs]) => {
                      const primary = legs[0];
                      if (!primary) return null;
                      const isCrit = critSet.has(jobKey);
                      const aggConclusion = legs.some((l) => l.conclusion === "failure")
                        ? "failure"
                        : legs.some((l) => l.status === "running")
                          ? "running"
                          : primary.conclusion || primary.status;
                      return (
                        <div
                          key={jobKey}
                          className={`rounded-lg border p-3 ${isCrit ? "border-l-4 border-l-amber-500" : ""} ${
                            legs.some((l) => l.id === selectedJobId) ? "border-primary bg-muted/30" : "bg-card"
                          }`}
                        >
                          <div className="flex items-center justify-between gap-2">
                            <button
                              type="button"
                              className="text-left font-medium hover:underline"
                              onClick={() => setView({ job: primary.id, tab: "logs" })}
                            >
                              {jobKey}
                              {primary.attempt > 1 && (
                                <span className="ml-1.5 font-mono text-xs text-muted-foreground">#{primary.attempt}</span>
                              )}
                            </button>
                            <Badge variant={ciStatusVariant(primary.status, aggConclusion)}>{aggConclusion}</Badge>
                          </div>
                          <div className="mt-1 font-mono text-[11px] text-muted-foreground">
                            {primary.needs.length > 0 ? `needs: ${primary.needs.join(", ")}` : "root"}
                            {(() => {
                              if (legs.length > 1) {
                                const doneLegs = legs.filter((l) => l.status === "completed").length;
                                const runLegs = legs.filter((l) => l.status === "running").length;
                                return ` · ${doneLegs}/${legs.length} done${runLegs > 0 ? ` · ${runLegs} run` : ""}`;
                              }
                              const el = liveElapsedMs(primary.status, primary.startedAt, primary.durationMs, nowMs);
                              const est = Number(primary.estimatedDurationMs);
                              const jEta = formatCIETA({
                                status: primary.status,
                                elapsedMs: el,
                                estimatedTotalMs: est,
                                endedAt: Number(primary.endedAt),
                                nowMs,
                              });
                              if (primary.status === "running") {
                                return ` · ${durationMs(el)}${est > 0 ? ` · ${jEta.label}` : ""}`;
                              }
                              if (el > 0) return ` · ${durationMs(el)}`;
                              if (est > 0) return ` · ~${durationMs(est)} typ`;
                              return "";
                            })()}
                          </div>
                          <div className="mt-2.5 flex flex-wrap gap-1.5">
                            <Button
                              variant="outline"
                              size="sm"
                              className="h-7 px-2 text-xs"
                              onClick={() => rerunMut.mutate({ mode: CIRerunMode.CI_RERUN_MODE_SINGLE, jobKey })}
                              disabled={rerunMut.isPending}
                            >
                              <RotateCcw className="h-3 w-3" />
                              Node
                            </Button>
                            <Button
                              variant="outline"
                              size="sm"
                              className="h-7 px-2 text-xs"
                              onClick={() => rerunMut.mutate({ mode: CIRerunMode.CI_RERUN_MODE_DOWNSTREAM, jobKey })}
                              disabled={rerunMut.isPending}
                            >
                              <FastForward className="h-3 w-3" />
                              +Downstream
                            </Button>
                            <Button
                              variant="outline"
                              size="sm"
                              className="h-7 px-2 text-xs"
                              onClick={() => {
                                setOverrideMode(CIRerunMode.CI_RERUN_MODE_SINGLE);
                                setOverrideTarget({ jobKey, jobId: "", label: jobKey });
                              }}
                            >
                              <SlidersHorizontal className="h-3 w-3" />
                              Override
                            </Button>
                          </div>

                          {/* Matrix cells or single-job hotbed links */}
                          <div className="mt-2.5 space-y-2 border-t pt-2">
                            {legs.map((leg) => {
                              const legElapsed = liveElapsedMs(leg.status, leg.startedAt, leg.durationMs, nowMs);
                              const legEst = Number(leg.estimatedDurationMs);
                              const legETA = formatCIETA({
                                status: leg.status,
                                elapsedMs: legElapsed,
                                estimatedTotalMs: legEst,
                                endedAt: Number(leg.endedAt),
                                nowMs,
                              });
                              return (
                                <div key={leg.id} className="space-y-1 text-xs">
                                  <div className="flex flex-wrap items-center justify-between gap-1">
                                    <button
                                      type="button"
                                      className="flex min-w-0 items-center gap-1.5 truncate font-mono hover:underline"
                                      onClick={() => setView({ job: leg.id, tab: "logs" })}
                                    >
                                      {legs.length > 1 && (
                                        <Badge variant={ciStatusVariant(leg.status, leg.conclusion)} className="h-4 px-1 text-[10px]">
                                          {leg.conclusion || leg.status}
                                        </Badge>
                                      )}
                                      <span className="truncate">
                                        {legs.length > 1 ? leg.name : leg.id}
                                        {leg.attempt > 1 ? ` (#${leg.attempt})` : ""}
                                      </span>
                                    </button>
                                    <div className="flex items-center gap-1">
                                      <span
                                        className={`font-mono text-[10px] ${
                                          legETA.over ? "text-amber-600 dark:text-amber-400" : "text-muted-foreground"
                                        }`}
                                      >
                                        {leg.status === "running"
                                          ? `${durationMs(legElapsed)}${legEst > 0 ? ` · ${legETA.label}` : ""}`
                                          : legElapsed > 0
                                            ? durationMs(legElapsed)
                                            : legEst > 0
                                              ? `~${durationMs(legEst)} typ`
                                              : ""}
                                      </span>
                                      {leg.reusedFromRunId && (
                                        <Link
                                          to="/ci/$id"
                                          params={{ id: leg.reusedFromRunId }}
                                          className="inline-flex items-center gap-1 rounded border border-emerald-500/30 bg-emerald-500/10 px-1.5 py-0.5 font-mono text-[10px] text-emerald-700 hover:bg-emerald-500/20 dark:text-emerald-300"
                                          title={`Reused passing result from ${leg.reusedFromJobId || leg.reusedFromRunId} for this git SHA`}
                                        >
                                          reused {leg.reusedFromRunId}
                                        </Link>
                                      )}
                                      {leg.skipReason && (
                                        <span
                                          className="inline-flex max-w-[180px] items-center truncate rounded border border-amber-500/30 bg-amber-500/10 px-1.5 py-0.5 font-mono text-[10px] text-amber-700 dark:text-amber-300"
                                          title={`Skipped${leg.skippedBy ? ` by ${leg.skippedBy}` : ""}: ${leg.skipReason}`}
                                        >
                                          skip: {leg.skipReason}
                                        </span>
                                      )}
                                      {leg.commandId && (
                                        <Link
                                          to="/commands/$id"
                                          params={{ id: leg.commandId }}
                                          className="inline-flex items-center gap-1 rounded border px-1.5 py-0.5 font-mono text-[10px] hover:bg-muted"
                                          title="Open Hotbed Command page (live stream + eBPF flamegraph profiler)"
                                        >
                                          <Cpu className="h-3 w-3" />
                                          Perf/Cmd
                                        </Link>
                                      )}
                                      {leg.workspaceId && (
                                        <Link
                                          to="/workspaces/$id"
                                          params={{ id: leg.workspaceId }}
                                          className="inline-flex items-center gap-1 rounded border px-1.5 py-0.5 font-mono text-[10px] hover:bg-muted"
                                          title="Open live CoW Workspace to inspect files or attach shell"
                                        >
                                          <Terminal className="h-3 w-3" />
                                          Debug WS
                                        </Link>
                                      )}
                                      {legs.length > 1 && (
                                        <Button
                                          variant="ghost"
                                          size="sm"
                                          className="h-6 px-1.5 text-[10px]"
                                          title="Rerun ONLY this matrix cell"
                                          onClick={() => rerunMut.mutate({ mode: CIRerunMode.CI_RERUN_MODE_SINGLE, jobKey, jobId: leg.id })}
                                        >
                                          <RotateCcw className="h-3 w-3" />
                                        </Button>
                                      )}
                                    </div>
                                  </div>
                                  {leg.status === "running" && legETA.progress !== null && (
                                    <div className="h-1 w-full overflow-hidden rounded-full bg-muted">
                                      <div
                                        className={`h-full transition-all ${legETA.over ? "bg-amber-500" : "bg-primary"}`}
                                        style={{ width: `${Math.round(legETA.progress * 100)}%` }}
                                      />
                                    </div>
                                  )}
                                </div>
                              );
                            })}
                          </div>
                        </div>
                      );
                    })}
                  </div>
                );
              })}
            </div>
          </Card>

          {selectedJob && selectedJob.steps.length > 0 && (
            <Card title={`Steps — ${selectedJob.name}`} sub={`attempt #${selectedJob.attempt}`}>
              <Table>
                <TableHeader>
                  <TableRow>
                    <TableHead>#</TableHead>
                    <TableHead>Step</TableHead>
                    <TableHead>Conclusion</TableHead>
                    <TableHead className="text-right">Exit</TableHead>
                    <TableHead className="text-right">Duration</TableHead>
                  </TableRow>
                </TableHeader>
                <TableBody>
                  {selectedJob.steps.map((s) => (
                    <TableRow key={s.index}>
                      <TableCell className="font-mono text-xs">{s.index}</TableCell>
                      <TableCell className="font-medium">{s.name}</TableCell>
                      <TableCell>
                        <Badge variant={ciStatusVariant(s.status, s.conclusion)}>{s.conclusion || s.status}</Badge>
                      </TableCell>
                      <TableCell className="text-right font-mono text-xs">{s.exitCode}</TableCell>
                      <TableCell className="text-right font-mono text-xs">{durationMs(s.durationMs)}</TableCell>
                    </TableRow>
                  ))}
                </TableBody>
              </Table>
            </Card>
          )}
        </TabsContent>

        <TabsContent value="logs" className="space-y-4 pt-3">
          <Card
            title="Job Log Stream"
            sub={
              logData
                ? `Source: ${logData.source.toUpperCase()} · ${bytes(Number(logData.totalBytes))}${
                    logData.expiresAt > 0n ? ` · expires ${new Date(Number(logData.expiresAt)).toISOString().slice(0, 10)}` : ""
                  }`
                : "Select a job to stream live output or read archived logs from R2."
            }
            right={
              selectedJob?.commandId ? (
                <Link
                  to="/commands/$id"
                  params={{ id: selectedJob.commandId }}
                  className="font-mono text-xs text-primary hover:underline"
                >
                  Open Live Command + eBPF Flamegraph →
                </Link>
              ) : undefined
            }
          >
            <div className="mb-3 flex flex-wrap gap-1.5">
              {jobList.map((j) => (
                <Button
                  key={j.id}
                  variant={j.id === selectedJobId ? "default" : "outline"}
                  size="sm"
                  onClick={() => setView({ job: j.id })}
                >
                  {j.name}
                  {j.attempt > 1 ? ` #${j.attempt}` : ""}
                </Button>
              ))}
            </div>
            {selectedJob?.skipReason && (
              <div className="mb-3 rounded-md border border-amber-500/30 bg-amber-500/10 px-3 py-2 text-xs text-amber-800 dark:text-amber-200">
                <span className="font-semibold">Skipped</span>
                {selectedJob.skippedBy ? ` by ${selectedJob.skippedBy}` : ""}
                {selectedJob.skipId ? ` (${selectedJob.skipId})` : ""}: {selectedJob.skipReason}
              </div>
            )}
            {logQ.isError && (
              <div className="mb-3 rounded-md border border-critical/40 bg-critical/10 px-3 py-2 font-mono text-xs text-critical">
                Could not load job log: {String(logQ.error)}
              </div>
            )}
            <pre className="max-h-[520px] overflow-auto rounded-md border bg-muted/40 p-3 font-mono text-xs whitespace-pre-wrap break-words">
              {logData?.text || selectedJob?.summary || "(no log output yet)"}
            </pre>
            {logData && !logData.eof && logData.nextOffset > 0n && (
              <div className="mt-2 flex flex-wrap items-center justify-between gap-2 rounded-md border border-border bg-muted/30 px-3 py-1.5 font-mono text-xs text-muted-foreground">
                <span>
                  Showing first {bytes(Number(logData.nextOffset))}
                  {logData.totalBytes > logData.nextOffset ? ` of ${bytes(Number(logData.totalBytes))}` : ""}
                </span>
                <div className="flex items-center gap-2">
                  {logLimit < MAX_CI_LOG_BYTES && (
                    <Button
                      variant="outline"
                      size="sm"
                      className="h-6 px-2 font-mono text-xs"
                      onClick={() =>
                        setLogLimits((prev) => ({
                          ...prev,
                          [selectedJobKey]: Math.min(MAX_CI_LOG_BYTES, logLimit * 4),
                        }))
                      }
                    >
                      Load up to {bytes(Math.min(MAX_CI_LOG_BYTES, logLimit * 4))}
                    </Button>
                  )}
                  {selectedJob?.commandId && (
                    <Link
                      to="/commands/$id"
                      params={{ id: selectedJob.commandId }}
                      className="text-primary hover:underline"
                    >
                      Open full command output →
                    </Link>
                  )}
                </div>
              </div>
            )}

            {hydratedOutputs && Object.keys(hydratedOutputs.outputs).length > 0 && (
              <div className="mt-4 space-y-2">
                <div className="text-xs font-medium uppercase tracking-wider text-muted-foreground">
                  Job Outputs (hydrated from R2 when offloaded)
                </div>
                <Table>
                  <TableBody>
                    {Object.entries(hydratedOutputs.outputs).map(([k, v]) => (
                      <TableRow key={k}>
                        <TableCell className="w-48 font-mono text-xs font-medium">{k}</TableCell>
                        <TableCell className="font-mono text-xs break-all">
                          {v.length > 500 ? `${v.slice(0, 500)}… (${bytes(v.length)})` : v}
                        </TableCell>
                      </TableRow>
                    ))}
                  </TableBody>
                </Table>
              </div>
            )}
          </Card>
        </TabsContent>

        <TabsContent value="blobs" className="space-y-4 pt-3">
          <Card
            title="Uploaded Artifacts"
            sub={`Archives uploaded via actions/upload-artifact. Download here or run \`hotbed ci download ${id} NAME\`.`}
          >
            {artifactError && (
              <div className="mb-3 rounded border border-destructive/40 bg-destructive/10 px-3 py-2 text-xs text-destructive">
                {artifactError}
              </div>
            )}
            {artifactList.length === 0 ? (
              <Empty>No artifacts uploaded in this run.</Empty>
            ) : (
              <Table>
                <TableHeader>
                  <TableRow>
                    <TableHead>Artifact</TableHead>
                    <TableHead className="text-right">Size</TableHead>
                    <TableHead className="text-right">Uploaded</TableHead>
                    <TableHead className="text-right">Expires</TableHead>
                    <TableHead className="text-right">Action</TableHead>
                  </TableRow>
                </TableHeader>
                <TableBody>
                  {artifactList.map((a) => (
                    <TableRow key={a.name}>
                      <TableCell className="font-mono text-xs font-medium">{a.name}</TableCell>
                      <TableCell className="text-right font-mono text-xs">{bytes(Number(a.sizeBytes))}</TableCell>
                      <TableCell className="text-right font-mono text-xs text-muted-foreground">
                        {a.uploadedAt > 0n ? new Date(Number(a.uploadedAt)).toISOString().slice(0, 16).replace("T", " ") : "—"}
                      </TableCell>
                      <TableCell className="text-right font-mono text-xs text-muted-foreground">
                        {a.expiresAt > 0n ? new Date(Number(a.expiresAt)).toISOString().slice(0, 16).replace("T", " ") : "—"}
                      </TableCell>
                      <TableCell className="text-right">
                        <Button
                          size="sm"
                          variant="outline"
                          disabled={downloadingArtifact !== null}
                          onClick={() => void handleDownloadArtifact(a.name)}
                        >
                          <Download className="mr-1.5 h-3.5 w-3.5" />
                          {downloadingArtifact === a.name ? "Downloading…" : "Download .tar"}
                        </Button>
                      </TableCell>
                    </TableRow>
                  ))}
                </TableBody>
              </Table>
            )}
          </Card>

          <Card title="R2 Object Store Blobs" sub="Completed job logs and large outputs (>4 KiB) stored in R2 with automatic TTL expiration.">
            {blobList.length === 0 ? (
              <Empty>No R2 blobs archived for this run yet (live jobs stream via Command Durable Objects until completion).</Empty>
            ) : (
              <Table>
                <TableHeader>
                  <TableRow>
                    <TableHead>Kind</TableHead>
                    <TableHead>Job</TableHead>
                    <TableHead>Object Key</TableHead>
                    <TableHead className="text-right">Raw → Stored</TableHead>
                    <TableHead className="text-right">Expires</TableHead>
                  </TableRow>
                </TableHeader>
                <TableBody>
                  {blobList.map((b) => (
                    <TableRow key={b.objectKey}>
                      <TableCell>
                        <Badge variant="outline">{b.kind}</Badge>
                      </TableCell>
                      <TableCell className="font-mono text-xs">{b.jobId}</TableCell>
                      <TableCell className="font-mono text-xs">{b.objectKey}</TableCell>
                      <TableCell className="text-right font-mono text-xs">
                        {bytes(Number(b.bytesRaw))} → {bytes(Number(b.bytesStored))}
                      </TableCell>
                      <TableCell className="text-right font-mono text-xs text-muted-foreground">
                        {b.expiresAt > 0n ? new Date(Number(b.expiresAt)).toISOString().slice(0, 16).replace("T", " ") : "—"}
                      </TableCell>
                    </TableRow>
                  ))}
                </TableBody>
              </Table>
            )}
          </Card>
        </TabsContent>

        <TabsContent value="annotations" className="pt-3">
          <Card title="Workflow Annotations">
            {annotations.length === 0 ? (
              <Empty>No annotations emitted in this run.</Empty>
            ) : (
              <Table>
                <TableHeader>
                  <TableRow>
                    <TableHead>Level</TableHead>
                    <TableHead>Location</TableHead>
                    <TableHead>Message</TableHead>
                  </TableRow>
                </TableHeader>
                <TableBody>
                  {annotations.map((a, idx) => (
                    <TableRow key={idx}>
                      <TableCell>
                        <Badge variant={a.level === "error" ? "destructive" : "outline"}>{a.level}</Badge>
                      </TableCell>
                      <TableCell className="font-mono text-xs">
                        {a.file || "—"}:{a.line}
                      </TableCell>
                      <TableCell className="text-xs">
                        {a.title ? <b>{a.title}: </b> : null}
                        {a.message}
                      </TableCell>
                    </TableRow>
                  ))}
                </TableBody>
              </Table>
            )}
          </Card>
        </TabsContent>
      </Tabs>

      <Dialog open={overrideTarget !== null} onOpenChange={(o) => !o && setOverrideTarget(null)}>
        <DialogContent className="sm:max-w-lg">
          <DialogHeader>
            <DialogTitle>Surgical DAG Rerun &amp; Overrides — {overrideTarget?.label}</DialogTitle>
          </DialogHeader>
          <div className="space-y-3 py-2">
            <div className="flex gap-2">
              <Button
                variant={overrideMode === CIRerunMode.CI_RERUN_MODE_SINGLE ? "default" : "outline"}
                size="sm"
                onClick={() => setOverrideMode(CIRerunMode.CI_RERUN_MODE_SINGLE)}
              >
                Single Node Only
              </Button>
              <Button
                variant={overrideMode === CIRerunMode.CI_RERUN_MODE_DOWNSTREAM ? "default" : "outline"}
                size="sm"
                onClick={() => setOverrideMode(CIRerunMode.CI_RERUN_MODE_DOWNSTREAM)}
              >
                Node + Downstream
              </Button>
            </div>
            <div className="grid grid-cols-3 gap-2">
              <div className="space-y-1">
                <Label>VM vCPUs (0=default)</Label>
                <Input value={overrideCpus} onChange={(e) => setOverrideCpus(e.target.value)} />
              </div>
              <div className="space-y-1">
                <Label>VM RAM GB (0=default)</Label>
                <Input value={overrideMemGb} onChange={(e) => setOverrideMemGb(e.target.value)} />
              </div>
              <div className="space-y-1">
                <Label>Arch</Label>
                <Input value={overrideArch} onChange={(e) => setOverrideArch(e.target.value)} placeholder="amd64 / arm64" />
              </div>
            </div>
            <div className="space-y-1">
              <Label>Extra Env Vars (KEY=VALUE per line)</Label>
              <Textarea
                rows={3}
                className="font-mono text-xs"
                value={overrideEnv}
                onChange={(e) => setOverrideEnv(e.target.value)}
                placeholder={"GOFLAGS=-v\nRUST_LOG=debug"}
              />
            </div>
            <div className="space-y-1">
              <Label>Step Command Overrides (&lt;0-based-index&gt;=&lt;script&gt; per line)</Label>
              <Textarea
                rows={2}
                className="font-mono text-xs"
                value={overrideStep}
                onChange={(e) => setOverrideStep(e.target.value)}
                placeholder="1=go test -v ./internal/ci/..."
              />
            </div>
            <label className="flex items-center gap-2 text-xs text-muted-foreground">
              <Checkbox checked={overrideKeepWs} onCheckedChange={(v) => setOverrideKeepWs(Boolean(v))} />
              Keep workspace alive after completion for live `hotbed shell` debugging
            </label>
            {rerunMut.isError && <p className="font-mono text-xs text-destructive">{String(rerunMut.error)}</p>}
          </div>
          <DialogFooter>
            <Button
              variant="outline"
              onClick={() => {
                rerunMut.reset();
                setOverrideTarget(null);
              }}
            >
              Cancel
            </Button>
            <Button onClick={submitOverrides} disabled={rerunMut.isPending}>
              Rerun Now
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </div>
  );
}
