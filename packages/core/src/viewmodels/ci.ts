import { keepPreviousData, useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useMemo } from "react";
import { CIRerunMode, useHotbedClients, type CIWorkflow } from "../api";
import { useNow } from "../lib/ciTiming";
import { useProject } from "../lib/project";

/** Whether a CI run detail response still has active (queued or running) work. */
export function isCIRunDetailActive(data: { run?: { status: string }; jobs: readonly { status: string }[] } | undefined): boolean {
  if (!data) return false;
  if (data.run?.status === "running" || data.run?.status === "queued") return true;
  return data.jobs.some((j) => j.status === "running" || j.status === "queued");
}

/** Shared view model for the CI runs and registered workflows screen (/ci). */
export function useCIRunsViewModel(limit = 50) {
  const clients = useHotbedClients();
  const [project] = useProject();
  const qc = useQueryClient();

  const workflowsQuery = useQuery({
    queryKey: ["ci-workflows", project ?? ""],
    queryFn: () =>
      clients.ci.listCIWorkflows({
        project: project ?? "",
        all: project === null,
      }),
    refetchInterval: 30_000,
    placeholderData: keepPreviousData,
  });

  const runsQuery = useQuery({
    queryKey: ["ci-runs", project ?? "", limit],
    queryFn: () =>
      clients.ci.listCIRuns({
        project: project ?? "",
        all: project === null,
        limit,
      }),
    refetchInterval: (q) => (q.state.data?.runs.some((r) => r.status === "running" || r.status === "queued") ? 2500 : 15_000),
    placeholderData: keepPreviousData,
  });

  const runs = runsQuery.data?.runs ?? [];
  const workflows = workflowsQuery.data?.workflows ?? [];
  const hasActive = runs.some((r) => r.status === "running" || r.status === "queued");
  const nowMs = useNow(hasActive);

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

  const cancelMut = useMutation({
    mutationFn: (runId: string) => clients.ci.cancelCIRun({ runId }),
    onSuccess: () => qc.invalidateQueries({ queryKey: ["ci-runs"] }),
  });

  const stats = useMemo(
    () => ({
      total: runs.length,
      running: runs.filter((r) => r.status === "running").length,
      queued: runs.filter((r) => r.status === "queued").length,
      failed: runs.filter((r) => r.conclusion === "failure").length,
      succeeded: runs.filter((r) => r.conclusion === "success").length,
    }),
    [runs],
  );

  return {
    project,
    runs,
    workflows,
    stats,
    nowMs,
    runsQuery,
    workflowsQuery,
    triggerWorkflow: triggerMut,
    cancelRun: cancelMut,
    refetch: () => Promise.all([runsQuery.refetch(), workflowsQuery.refetch()]),
  };
}

/** Shared view model for a single CI run (/ci/:id), its jobs, selected job logs, cancel, and rerun. */
export function useCIRunDetailViewModel(runId: string, selectedJobIdProp?: string, loadLog = true) {
  const clients = useHotbedClients();
  const qc = useQueryClient();

  const query = useQuery({
    queryKey: ["ci-run", runId],
    queryFn: () => clients.ci.getCIRun({ runId }),
    enabled: Boolean(runId),
    refetchInterval: (q) => (isCIRunDetailActive(q.state.data) ? 1500 : 30_000),
    placeholderData: keepPreviousData,
  });

  const jobs = query.data?.jobs ?? [];
  const run = query.data?.run ?? null;
  const isRunActive = isCIRunDetailActive(query.data);
  const nowMs = useNow(isRunActive);

  const selectedJobId =
    selectedJobIdProp && jobs.some((j) => j.id === selectedJobIdProp) ? selectedJobIdProp : (jobs[0]?.id ?? "");
  const selectedJob = jobs.find((j) => j.id === selectedJobId) ?? null;

  const logQuery = useQuery({
    queryKey: ["ci-log", runId, selectedJobId, selectedJob?.attempt ?? 1],
    queryFn: () => clients.ci.getCILog({ runId, jobId: selectedJobId, afterOffset: 0n, maxBytes: 512 * 1024 }),
    enabled: loadLog && Boolean(runId && selectedJobId),
    refetchInterval: selectedJob?.status === "running" ? 1500 : false,
    placeholderData: keepPreviousData,
  });

  const cancelMut = useMutation({
    mutationFn: () => clients.ci.cancelCIRun({ runId }),
    onSuccess: () => qc.invalidateQueries({ queryKey: ["ci-run", runId] }),
  });

  const rerunMut = useMutation({
    mutationFn: (opts: { mode?: CIRerunMode; jobId?: string; jobKey?: string }) =>
      clients.ci.rerunCINodes({
        runId,
        mode: opts.mode ?? CIRerunMode.CI_RERUN_MODE_FAILED,
        jobId: opts.jobId ?? "",
        jobKey: opts.jobKey ?? "",
        env: [],
        stepOverrides: [],
        vmCpus: 0,
        vmMemoryBytes: 0n,
        arch: "",
        keepOnFail: true,
        keepWorkspace: false,
      }),
    onSuccess: () => qc.invalidateQueries({ queryKey: ["ci-run", runId] }),
  });

  const logText = logQuery.data?.text ?? "";

  return {
    run,
    jobs,
    perf: query.data?.perf ?? null,
    isRunActive,
    nowMs,
    selectedJobId,
    selectedJob,
    logText,
    logQuery,
    query,
    cancel: cancelMut,
    rerun: rerunMut,
    refetch: () => Promise.all([query.refetch(), loadLog && selectedJobId ? logQuery.refetch() : Promise.resolve()]),
  };
}
