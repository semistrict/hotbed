import { create } from "@bufbuild/protobuf";
import type { ServiceImpl } from "@connectrpc/connect";
import {
	CI_OUTPUT_INLINE_MAX_BYTES,
	CI_R2_OUTPUT_PREFIX,
	DEFAULT_CI_R2_PREFIX,
	DEFAULT_CI_TTL_DAYS,
	gunzipBytes,
	gzipBytes,
	sweepCIObjects,
} from "../ci-gc.ts";
import { signCIArtifactToken } from "../ci-artifacts-route.ts";
import { estimateRunTiming, medianDurationMs } from "../ci-timing.ts";
import {
	DEFAULT_CI_JOB_TIMEOUT_MINUTES,
	computeCriticalPath,
	computeDownstreamSet,
	computeUpstreamSet,
	formatMatrixLabel,
	interpolateMatrixExpr,
	parseWorkflowPlan,
	type ParsedWorkflow,
} from "../ci-yaml.ts";
import { getCaller } from "../connect-adapter.ts";
import type { ControllerContext } from "../context.ts";
import { parseCron } from "../cron.ts";
import { ErrorCode, codeOf, fromUnknownError, hotbedError } from "../errors.ts";
import { GC_BUCKET_NAME } from "../gc-schedule.ts";
import {
	CIAnnotationSchema,
	CIBlobSchema,
	CIJobSchema,
	CIPerfSummarySchema,
	CIRerunMode,
	CIRunDetailSchema,
	CIRunSchema,
	CIService,
	CIStepSchema,
	CIWorkflowSchema,
	CommandEstimateSchema,
	CommandState,
	CreateWorkspaceRequestSchema,
	DaemonLogLevel,
	GetCIBlobResponseSchema,
	GetCILogResponseSchema,
	GetCIOutputResponseSchema,
	ListCIRunsResponseSchema,
	ListCIWorkflowsResponseSchema,
	PlacementSchema,
	PutCIBlobResponseSchema,
	ReportCIJobResultResponseSchema,
	RunCommandRequestSchema,
	StopCommandRequestSchema,
	SweepCIObjectsResponseSchema,
	TtyMode,
	UnregisterCIWorkflowResponseSchema,
	type CIAnnotation,
	type CIBlob,
	type CIJob,
	type CIRun,
	type CIRunDetail,
	type CIStep,
	type CIWorkflow,
} from "../gen/hotbed/v1/hotbed_pb.ts";
import { canonicalRemote } from "../gitops.ts";
import { randomHex } from "../ids.ts";
import { hostedProject, listedProject } from "../project-scope.ts";
import { DEFAULT_VM_MEMORY_ESTIMATE_BYTES } from "../placement.ts";
import type { CIBlobRow, CIJobOverrides, CIJobRow, CIRunRow, CIWorkflowRow } from "../store/ci.ts";
import type { WorkspaceHelpers } from "./workspaces.ts";

const RESULT_MARKER = "::hotbed-ci-result::";
const DEFAULT_TTL_MS = DEFAULT_CI_TTL_DAYS * 86_400_000;
const WORKFLOW_SLUG_RE = /^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$/;
const MAX_CONCURRENT_JOBS_PER_RUN = 4;
const MAX_TOTAL_CONCURRENT_CI_JOBS = 16;
const MAX_LAUNCHES_PER_TICK = 1;
const LAUNCH_TIMEOUT_MS = 120_000;
const RETRY_BACKOFF_MS = 15_000;
const OUTPUT_EOF_GRACE_MS = 30_000;
// Minimum memory estimate after a recent VM SIGKILL/OOM kill so retries route
// away from small-RAM nodes (e.g. 8 GiB ubu2) onto larger hosts.
const OOM_ESCALATED_CI_VM_MEMORY_FLOOR_BYTES = 10n * 1024n * 1024n * 1024n;
const OOM_ESCALATED_CI_VM_MEMORY_CAP_BYTES = 64n * 1024n * 1024n * 1024n;
const VM_OOM_KILL_RE = /\b(SIGKILL|OOM|oom-kill|out of memory)\b/i;

export interface CIRunner {
	tickCI(): Promise<void>;
	settleCI(): Promise<void>;
	hasActiveWork(): boolean;
}

interface StoredStep {
	index?: number;
	step_id?: string;
	stepId?: string;
	name?: string;
	uses?: string;
	status?: string;
	conclusion?: string;
	exit_code?: number;
	exitCode?: number;
	started_at?: number;
	startedAt?: number;
	ended_at?: number;
	endedAt?: number;
	duration_ms?: number;
	durationMs?: number;
}

interface StoredAnnotation {
	level?: string;
	title?: string;
	message?: string;
	file?: string;
	line?: number;
	col?: number;
}

interface ExecResultEnvelope {
	run_id?: string;
	job_id?: string;
	attempt?: number;
	conclusion?: string;
	sha?: string;
	outputs?: Record<string, string>;
	steps?: Array<{
		index: number;
		step_id?: string;
		name: string;
		uses?: string;
		status: string;
		conclusion: string;
		exit_code: number;
		started_at: number;
		ended_at: number;
		duration_ms: number;
	}>;
	annotations?: Array<{
		level: string;
		title?: string;
		message: string;
		file?: string;
		line?: number;
		col?: number;
	}>;
	summary?: string;
	error_msg?: string;
}

export interface RunsOnPlacement {
	os: string;
	arch: string;
	runtime: string;
	baseImage: string;
}

/**
 * Maps a GitHub Actions `runs-on` label (or comma-joined label list) to Hotbed
 * workspace placement + optional runner base image preset.
 * - `macos*` / `darwin*` -> native macOS host runtime on darwin nodes (never a Linux VM)
 * - `ubuntu-24.04*` / `ubuntu-latest` -> Linux VM booted from the Ubuntu 24.04 runner base image
 */
export function placementFromRunsOn(runsOn: string): RunsOnPlacement {
	const low = runsOn.toLowerCase();
	if (low.includes("macos") || low.includes("darwin")) {
		const isIntel =
			low.includes("intel") ||
			low.includes("amd64") ||
			low.includes("x86_64") ||
			low.includes("macos-13");
		return {
			os: "darwin",
			arch: isIntel ? "amd64" : "arm64",
			runtime: "host",
			baseImage: "",
		};
	}
	const isArm = low.includes("arm64") || low.includes("aarch64") || low.includes("-arm");
	if (low.includes("ubuntu-24.04") || low.includes("ubuntu-latest")) {
		return {
			os: "",
			arch: isArm ? "arm64" : "amd64",
			runtime: "vm",
			baseImage: "ubuntu-24.04",
		};
	}
	if (isArm) {
		return { os: "", arch: "arm64", runtime: "", baseImage: "" };
	}
	if (low.includes("amd64") || low.includes("x86_64") || low.includes("ubuntu")) {
		return { os: "", arch: "amd64", runtime: "", baseImage: "" };
	}
	return { os: "", arch: "", runtime: "", baseImage: "" };
}

export function createCIService(
	ctrl: ControllerContext,
	ws: WorkspaceHelpers,
	gcBucket?: R2Bucket,
	artifactSecret = "",
): { impl: ServiceImpl<typeof CIService>; runner: CIRunner } {
	const launching = new Set<string>(); // jobId currently launching a workspace/command
	const retryAfter = new Map<string, number>(); // jobId -> earliest retry timestamp after NodesBusy/timeout
	let tickInFlight = false;
	let settleInFlight = false;

	function sanitizeKey(s: string): string {
		const cleaned = s.replace(/[^a-zA-Z0-9._-]+/g, "_").replace(/^[_.]+|[_.]+$/g, "");
		return cleaned || "item";
	}

	function resolveRepoUrl(projectName: string, repoId: string): string {
		if (!projectName || !repoId) return "";
		try {
			const p = ctrl.store.projects.get(projectName);
			const hosted = hostedProject(ctrl, p);
			return hosted.repos.find((r) => r.id === repoId)?.url ?? "";
		} catch {
			return "";
		}
	}

	function computeNextCronAt(crons: readonly string[], nowMs: number, paused: boolean): number {
		let earliest = 0;
		for (const expr of crons) {
			const parsed = parseCron(expr, nowMs);
			if (paused) continue;
			const next = parsed.next(nowMs);
			if (next !== null && (earliest === 0 || next < earliest)) {
				earliest = next;
			}
		}
		return paused ? 0 : earliest;
	}

	function parseEnvKV(entries: readonly string[]): Record<string, string> {
		const out: Record<string, string> = {};
		for (const kv of entries) {
			const eq = kv.indexOf("=");
			if (eq > 0) out[kv.slice(0, eq)] = kv.slice(eq + 1);
		}
		return out;
	}

	function parseStepOverrides(entries: readonly string[]): Record<number, string> {
		const out: Record<number, string> = {};
		for (const item of entries) {
			const eq = item.indexOf("=");
			if (eq > 0) {
				const idx = Number.parseInt(item.slice(0, eq), 10);
				if (Number.isFinite(idx) && idx >= 0) {
					out[idx] = item.slice(eq + 1);
				}
			}
		}
		return out;
	}

	function resolveProjectAndRepo(
		reqProject: string,
		reqRepo: string,
		sessionId: string,
		checkoutRemote: string,
	): { project: string; repo: string } {
		let project = reqProject.trim();
		if (!project && sessionId) {
			project = ctrl.store.sessions.tryGet(sessionId)?.project ?? "";
		}
		if (!project && checkoutRemote) {
			const match = ctrl.store.projects
				.list()
				.find((p) => p.repos.some((r) => r === checkoutRemote));
			if (match) project = match.name;
		}
		let repo = reqRepo.trim();
		if (project) {
			try {
				const p = ctrl.store.projects.get(project);
				const hosted = hostedProject(ctrl, p);
				if (hosted.repos.length > 0) {
					if (!repo) {
						repo = hosted.repos[0].id;
					} else {
						const byId = hosted.repos.find((r) => r.id === repo);
						if (byId) {
							repo = byId.id;
						} else {
							const canon = canonicalRemote(repo);
							const byRemote = hosted.repos.find((r) => canonicalRemote(r.url) === canon);
							if (byRemote) repo = byRemote.id;
						}
					}
				}
			} catch {
				// project may not exist yet
			}
		}
		if (!project && repo) {
			return { project: repo, repo };
		}
		if (!project) {
			throw hotbedError(
				ErrorCode.InvalidArgs,
				"project is required (pass -p/--project or run inside a project checkout)",
			);
		}
		return { project, repo };
	}

	function createRunSession(runId: string, project: string, wfName: string): string {
		const sessName = `${runId}`.slice(0, 32);
		try {
			ctrl.store.sessions.start(sessName, `ci:${wfName}`, project, { id: "", url: "" }, ctrl.now());
			return sessName;
		} catch (err) {
			if (codeOf(err) === ErrorCode.Conflict) {
				const alt = `${sessName}-${randomHex(2)}`;
				ctrl.store.sessions.start(alt, `ci:${wfName}`, project, { id: "", url: "" }, ctrl.now());
				return alt;
			}
			// If project isn't registered in projects table yet, allow session-less metadata runs.
			return "";
		}
	}

	function createJobSession(run: CIRunRow, job: CIJobRow): string {
		const base = `${run.id}-${sanitizeKey(job.jobKey)}-${randomHex(2)}`
			.toLowerCase()
			.replace(/[^a-z0-9-]+/g, "-")
			.replace(/-+/g, "-")
			.replace(/^-|-$/g, "")
			.slice(0, 32);
		try {
			ctrl.store.sessions.start(
				base,
				`ci:${run.workflowName}/${job.name}`,
				run.project,
				{ id: "", url: "" },
				ctrl.now(),
			);
			return base;
		} catch {
			return run.sessionId;
		}
	}

	async function putR2Gzipped(
		kind: string,
		runId: string,
		jobId: string,
		name: string,
		objectKey: string,
		rawBytes: Uint8Array,
		ttlMs = DEFAULT_TTL_MS,
	): Promise<CIBlobRow | null> {
		if (!gcBucket) return null;
		const nowMs = ctrl.now();
		const expiresAt = nowMs + ttlMs;
		const compressed = await gzipBytes(rawBytes);
		await gcBucket.put(objectKey, compressed, {
			httpMetadata: { contentType: "application/gzip" },
			customMetadata: {
				kind,
				runId,
				jobId,
				name,
				bytesRaw: String(rawBytes.byteLength),
				expiresAt: String(expiresAt),
			},
		});
		const row: CIBlobRow = {
			objectKey,
			kind,
			runId,
			jobId,
			name,
			bucket: GC_BUCKET_NAME,
			bytesRaw: rawBytes.byteLength,
			bytesStored: compressed.byteLength,
			contentType: "application/gzip",
			createdAt: nowMs,
			expiresAt,
		};
		ctrl.store.ci.upsertBlob(row);
		return row;
	}

	async function offloadLargeOutputs(
		runId: string,
		jobId: string,
		attempt: number,
		outputs: Record<string, string>,
	): Promise<Record<string, string>> {
		if (!gcBucket) return outputs;
		const out: Record<string, string> = {};
		const enc = new TextEncoder();
		for (const [k, v] of Object.entries(outputs)) {
			if (v.startsWith(CI_R2_OUTPUT_PREFIX)) {
				out[k] = v;
				continue;
			}
			const raw = enc.encode(v);
			if (raw.byteLength <= CI_OUTPUT_INLINE_MAX_BYTES) {
				out[k] = v;
				continue;
			}
			const key = `${DEFAULT_CI_R2_PREFIX}/${ctrl.clusterId}/outputs/${sanitizeKey(runId)}/${sanitizeKey(jobId)}-a${attempt}-${sanitizeKey(k)}.gz`;
			const blob = await putR2Gzipped("output", runId, jobId, k, key, raw);
			out[k] = blob ? `${CI_R2_OUTPUT_PREFIX}${blob.objectKey}` : v;
		}
		return out;
	}

	async function hydrateOutputs(outputs: Record<string, string>): Promise<Record<string, string>> {
		const out: Record<string, string> = {};
		const dec = new TextDecoder();
		for (const [k, v] of Object.entries(outputs)) {
			if (!v.startsWith(CI_R2_OUTPUT_PREFIX) || !gcBucket) {
				out[k] = v;
				continue;
			}
			const key = v.slice(CI_R2_OUTPUT_PREFIX.length);
			try {
				const obj = await gcBucket.get(key);
				if (!obj) {
					out[k] = v;
					continue;
				}
				const gz = new Uint8Array(await obj.arrayBuffer());
				const plain = await gunzipBytes(gz);
				out[k] = dec.decode(plain);
			} catch {
				out[k] = v;
			}
		}
		return out;
	}

	function parseJsonObject<T>(raw: string, fallback: T): T {
		if (!raw) return fallback;
		try {
			return JSON.parse(raw) as T;
		} catch {
			return fallback;
		}
	}

	async function buildNeedsPayload(
		runId: string,
		needs: string[],
	): Promise<Record<string, { result: string; outputs: Record<string, string> }>> {
		if (needs.length === 0) return {};
		const allJobs = ctrl.store.ci.listJobs(runId);
		const out: Record<string, { result: string; outputs: Record<string, string> }> = {};
		for (const depKey of needs) {
			const depLegs = allJobs.filter((j) => j.jobKey === depKey);
			let depResult = "success";
			const merged: Record<string, string> = {};
			for (const leg of depLegs) {
				const legOut = parseJsonObject<Record<string, string>>(leg.outputsJson, {});
				Object.assign(merged, legOut);
				if (leg.conclusion === "failure") depResult = "failure";
				else if (leg.conclusion === "cancelled" && depResult === "success") {
					depResult = "cancelled";
				}
			}
			out[depKey] = {
				result: depResult,
				outputs: await hydrateOutputs(merged),
			};
		}
		return out;
	}

	function encodeBase64Utf8(text: string): string {
		const bytes = new TextEncoder().encode(text);
		let bin = "";
		for (let i = 0; i < bytes.length; i++) {
			bin += String.fromCharCode(bytes[i]);
		}
		return btoa(bin);
	}

	function decodeBase64Utf8(b64: string): string {
		const bin = atob(b64.trim());
		const bytes = new Uint8Array(bin.length);
		for (let i = 0; i < bin.length; i++) {
			bytes[i] = bin.charCodeAt(i);
		}
		return new TextDecoder().decode(bytes);
	}

	function estimateJobMemoryBytes(
		run: CIRunRow,
		job: CIJobRow,
		overrides: CIJobOverrides,
		runtime: string,
	): { memoryBytes: bigint; source: string } {
		if (overrides.vmMemoryBytes && overrides.vmMemoryBytes > 0) {
			return { memoryBytes: BigInt(overrides.vmMemoryBytes), source: "given" };
		}
		const vmFloor = runtime !== "host" ? DEFAULT_VM_MEMORY_ESTIMATE_BYTES : 0n;
		const recent = ctrl.store.ci.recentCompletedJobCommandIds?.(
			run.project,
			run.workflowName,
			job.jobKey,
		);
		if (recent && recent.length > 0) {
			const exact = recent.filter((r) => r.name === job.name);
			const samples = exact.length > 0 ? exact : recent;
			let maxPeak = 0n;
			let oomKilled = false;
			let maxKilledNodeMem = 0n;
			for (const r of samples) {
				const fin = ctrl.store.commands.finished(r.commandId);
				const peak = fin?.peakMemoryBytes ?? 0n;
				if (peak > maxPeak) maxPeak = peak;
				if (fin?.failure === "oom" || (r.errorMsg && VM_OOM_KILL_RE.test(r.errorMsg))) {
					oomKilled = true;
					if (r.nodeId && ctrl.store.fleet?.get) {
						try {
							const nMem = ctrl.store.fleet.get(r.nodeId)?.node?.resources?.memoryBytes ?? 0n;
							if (nMem > maxKilledNodeMem) maxKilledNodeMem = nMem;
						} catch {
							// Node may have been retired since the historical run.
						}
					}
				}
			}
			if (oomKilled && runtime !== "host") {
				let escalated = OOM_ESCALATED_CI_VM_MEMORY_FLOOR_BYTES;
				if (maxPeak > 0n) {
					const bumpedPeak = (maxPeak * 3n) / 2n;
					if (bumpedPeak > escalated) escalated = bumpedPeak;
				}
				if (maxKilledNodeMem > 0n) {
					const aboveNode = maxKilledNodeMem + (1n << 30n);
					if (aboveNode > escalated) escalated = aboveNode;
				}
				if (escalated > OOM_ESCALATED_CI_VM_MEMORY_CAP_BYTES) {
					escalated = OOM_ESCALATED_CI_VM_MEMORY_CAP_BYTES;
				}
				return { memoryBytes: escalated, source: "history" };
			}
			if (maxPeak > 0n) {
				return {
					memoryBytes: maxPeak > vmFloor ? maxPeak : vmFloor,
					source: "history",
				};
			}
		}
		if (vmFloor > 0n) {
			return { memoryBytes: vmFloor, source: "default" };
		}
		return { memoryBytes: 0n, source: "" };
	}

	async function launchJob(run: CIRunRow, job: CIJobRow): Promise<void> {
		if (launching.has(job.id)) return;
		launching.add(job.id);
		const startedAt = ctrl.now();
		let jobSessionId = "";
		let createdWsId = "";
		try {
			const needs = parseJsonObject<string[]>(job.needsJson, []);
			const matrix = parseJsonObject<Record<string, string>>(job.matrixJson, {});
			const runEnv = parseJsonObject<Record<string, string>>(run.extraEnvJson, {});
			const overrides = parseJsonObject<CIJobOverrides>(job.overridesJson, {});
			const needsPayload = await buildNeedsPayload(run.id, needs);

			const inferred = placementFromRunsOn(job.runsOn);
			const runtime = overrides.vmCpus || overrides.vmMemoryBytes ? "vm" : inferred.runtime;
			const baseImage = runtime === "host" ? "" : inferred.baseImage;
			const repoUrl = resolveRepoUrl(run.project, run.repo);

			const memEst = estimateJobMemoryBytes(run, job, overrides, runtime);
			jobSessionId = createJobSession(run, job);
			const w = await ws.createWhenFree(
				create(CreateWorkspaceRequestSchema, {
					sessionId: jobSessionId,
					repo: run.repo,
					waitForCapacity: false,
					fresh: Boolean(baseImage),
					baseImage,
					noCapture: Boolean(baseImage) || runtime === "host",
					placement: create(PlacementSchema, {
						os: inferred.os,
						arch: overrides.arch || inferred.arch,
						runtime,
						vmCpus: overrides.vmCpus ?? 0,
						vmMemoryBytes: BigInt(overrides.vmMemoryBytes ?? 0),
						memoryEstimateBytes: memEst.memoryBytes,
					}),
				}),
				AbortSignal.timeout(LAUNCH_TIMEOUT_MS),
			);
			createdWsId = w.id;

			let artifactBaseURL = "";
			let artifactToken = "";
			if (gcBucket && artifactSecret) {
				const origin = (ctrl.store.meta.get("public_origin") ?? "").replace(/\/+$/, "");
				if (origin) {
					const safeRun = sanitizeKey(run.id);
					artifactBaseURL = `${origin}/ci-artifacts/${ctrl.clusterId}/${safeRun}`;
					artifactToken = await signCIArtifactToken(
						artifactSecret,
						ctrl.clusterId,
						safeRun,
						ctrl.now() + 24 * 3600_000,
					);
				}
			}

			const specPayload = {
				run_id: run.id,
				job_id: job.id,
				job_key: job.jobKey,
				attempt: job.attempt,
				repo: run.repo,
				repo_url: repoUrl,
				ref: run.ref,
				sha: run.sha,
				event: run.event,
				actor: run.actor,
				workflow_yaml: run.workflowYaml,
				work_dir: baseImage && run.repo ? `/work/${run.repo}` : "",
				matrix,
				needs: needsPayload,
				extra_env: { ...runEnv, ...overrides.extraEnv },
				step_overrides: overrides.stepOverrides ?? {},
				...(artifactBaseURL
					? { artifact_base_url: artifactBaseURL, artifact_token: artifactToken }
					: {}),
			};
			const specB64 = encodeBase64Utf8(JSON.stringify(specPayload));

			const execCmd = [
				"if [ -x /run/hotbed-tools/hotbed-guestd ]; then exec /run/hotbed-tools/hotbed-guestd __ci-exec;",
				'elif [ -n "$HOTBED_BIN" ] && [ -x "$HOTBED_BIN" ]; then exec "$HOTBED_BIN" __ci-exec;',
				"elif command -v hotbed-guestd >/dev/null 2>&1; then exec hotbed-guestd __ci-exec;",
				"else exec hotbed __ci-exec; fi",
			].join(" ");
			const cmdReq = create(RunCommandRequestSchema, {
				workspaceId: w.id,
				repo: baseImage ? "" : run.repo,
				args: ["sh", "-c", execCmd],
				env: [
					`HOTBED_CI_JOB_SPEC=${specB64}`,
					`HOTBED_CI_RUN_ID=${run.id}`,
					`HOTBED_CI_JOB_ID=${job.id}`,
				],
				description: `ci:${run.workflowName}/${job.name}`,
				attached: false,
				tty: TtyMode.OFF,
				placement: w.placement,
				...(memEst.memoryBytes > 0n
					? {
							estimate: create(CommandEstimateSchema, {
								memoryBytes: memEst.memoryBytes,
								source: memEst.source,
							}),
						}
					: {}),
			});
			const cmd = await ws.runCommandInternal(cmdReq);
			ctrl.store.ci.updateJob(job.id, {
				status: "running",
				startedAt,
				endedAt: 0,
				durationMs: 0,
				errorMsg: "",
				workspaceId: w.id,
				commandId: cmd.id,
				nodeId: w.nodeId,
			});
		} catch (err) {
			const msg = fromUnknownError(err).message;
			const code = codeOf(err);
			const retryable =
				code === ErrorCode.NodesBusy ||
				code === ErrorCode.WorkerUnreachable ||
				msg.includes("is offline") ||
				msg.includes("placement canceled") ||
				(err instanceof Error && (err.name === "AbortError" || err.name === "TimeoutError"));
			if (createdWsId) {
				try {
					await ctrl.releaseWorkspace(createdWsId);
				} catch {
					// best effort cleanup
				}
			}
			if (jobSessionId && jobSessionId !== run.sessionId) {
				try {
					await ctrl.endSession(
						jobSessionId,
						retryable ? "CI job waiting for capacity" : "CI job launch failed",
					);
				} catch {
					// best effort cleanup
				}
			}
			if (retryable) {
				// Back off before retrying on a future alarm so busy nodes never spin the DO.
				retryAfter.set(job.id, ctrl.now() + RETRY_BACKOFF_MS);
				ctrl.store.ci.updateJob(job.id, {
					status: "queued",
					errorMsg: `waiting for capacity: ${msg}`,
				});
			} else {
				const endedAt = ctrl.now();
				ctrl.store.ci.updateJob(job.id, {
					status: "completed",
					conclusion: "failure",
					endedAt,
					durationMs: Math.max(0, endedAt - startedAt),
					errorMsg: msg,
				});
				ctrl.store.daemonLogs.log(
					DaemonLogLevel.WARN,
					"ci job launch failed",
					{ runId: run.id, jobId: job.id, err: msg },
					endedAt,
				);
			}
		} finally {
			launching.delete(job.id);
		}
	}

	async function archiveCommandLogAndExtractResult(
		run: CIRunRow,
		job: CIJobRow,
	): Promise<{
		envelope: ExecResultEnvelope | null;
		logKey: string;
		bytesRaw: number;
		expiresAt: number;
	}> {
		if (!job.commandId) {
			return { envelope: null, logKey: "", bytesRaw: 0, expiresAt: 0 };
		}
		const stream = await ctrl.commands.readOutputChunks(job.commandId, 0);
		if (!stream.hasOutput || stream.chunks.length === 0) {
			return { envelope: null, logKey: "", bytesRaw: 0, expiresAt: 0 };
		}
		let totalLen = 0;
		for (const c of stream.chunks) totalLen += c.data.byteLength;
		const merged = new Uint8Array(totalLen);
		let off = 0;
		for (const c of stream.chunks) {
			merged.set(c.data, off);
			off += c.data.byteLength;
		}
		const fullText = new TextDecoder().decode(merged);
		let envelope: ExecResultEnvelope | null = null;
		const cleanLines: string[] = [];
		for (const line of fullText.split("\n")) {
			const idx = line.indexOf(RESULT_MARKER);
			if (idx >= 0) {
				const b64 = line.slice(idx + RESULT_MARKER.length).trim();
				try {
					envelope = JSON.parse(decodeBase64Utf8(b64)) as ExecResultEnvelope;
				} catch {
					// ignore malformed marker
				}
				continue;
			}
			cleanLines.push(line);
		}
		const cleanBytes = new TextEncoder().encode(cleanLines.join("\n"));
		const key = `${DEFAULT_CI_R2_PREFIX}/${ctrl.clusterId}/logs/${sanitizeKey(run.id)}/${sanitizeKey(job.id)}-a${job.attempt}.log.gz`;
		const blob = await putR2Gzipped(
			"log",
			run.id,
			job.id,
			`attempt-${job.attempt}`,
			key,
			cleanBytes,
		);
		return {
			envelope,
			logKey: blob?.objectKey ?? "",
			bytesRaw: cleanBytes.byteLength,
			expiresAt: blob?.expiresAt ?? 0,
		};
	}

	function jobDepsReady(
		job: CIJobRow,
		allJobs: CIJobRow[],
	): { ready: boolean; upstreamFailed: boolean; upstreamCancelled: boolean } {
		const needs = parseJsonObject<string[]>(job.needsJson, []);
		if (needs.length === 0) {
			return { ready: true, upstreamFailed: false, upstreamCancelled: false };
		}
		let upstreamFailed = false;
		let upstreamCancelled = false;
		for (const depKey of needs) {
			const depLegs = allJobs.filter((j) => j.jobKey === depKey);
			if (depLegs.length === 0) continue;
			for (const leg of depLegs) {
				if (leg.status !== "completed") {
					return { ready: false, upstreamFailed: false, upstreamCancelled: false };
				}
				if (leg.conclusion === "failure" || leg.conclusion === "skipped") {
					upstreamFailed = true;
				} else if (leg.conclusion === "cancelled") {
					upstreamCancelled = true;
				}
			}
		}
		return { ready: true, upstreamFailed, upstreamCancelled };
	}

	async function settleRun(run: CIRunRow): Promise<boolean> {
		// 1. Self-heal any interrupted pre-command launches, keep active CI sessions alive,
		// enforce job timeout-minutes (default 360m, board #16150), and settle finished commands.
		const jobs = ctrl.store.ci.listJobs(run.id);
		const nowMs = ctrl.now();
		let parsedPlan: ParsedWorkflow | null = null;
		const getPlan = (): ParsedWorkflow | null => {
			if (parsedPlan) return parsedPlan;
			try {
				parsedPlan = parseWorkflowPlan(run.workflowYaml, run.workflowName);
			} catch {
				parsedPlan = null;
			}
			return parsedPlan;
		};
		for (const job of jobs) {
			if (job.status === "running" && !job.commandId && !launching.has(job.id)) {
				ctrl.store.ci.updateJob(job.id, { status: "queued" });
				continue;
			}
			if (job.status !== "running" || !job.commandId) continue;
			const finished = ctrl.store.commands.finished(job.commandId);
			if (!finished) {
				// Keep the run and job sessions alive while the job is running.
				if (run.sessionId) {
					ctrl.store.sessions.touch(run.sessionId, nowMs);
				}
				if (job.workspaceId) {
					try {
						const wsRow = ctrl.store.workspaces.get(job.workspaceId);
						if (wsRow.session) ctrl.store.sessions.touch(wsRow.session, nowMs);
					} catch {
						// workspace record missing
					}
				}
				// Controller-side backstop for job timeout-minutes (+60s grace so
				// in-guest hotbed-guestd cancels cleanly and emits its result first).
				const timeoutMin =
					getPlan()?.jobs.get(job.jobKey)?.timeoutMinutes ?? DEFAULT_CI_JOB_TIMEOUT_MINUTES;
				const deadlineMs = timeoutMin * 60_000 + 60_000;
				if (job.startedAt > 0 && nowMs - job.startedAt >= deadlineMs) {
					try {
						await ws.stopCommandInternal(
							create(StopCommandRequestSchema, {
								id: job.commandId,
								internal: true,
								reason: `job exceeded timeout-minutes (${timeoutMin}m)`,
							}),
						);
					} catch {
						// best effort; will retry on next alarm tick
					}
				}
				continue;
			}

			// Wait for the worker's outputPusher to deliver the final chunks + EOF
			// to CommandDO before archiving the log and parsing ::hotbed-ci-result::
			// (board 16078). Bounded by OUTPUT_EOF_GRACE_MS so a dead worker or a
			// command that failed before starting never stalls the job forever.
			const output = await ctrl.commands.outputStatus(job.commandId);
			const endedAtMs = Number(finished.endedAt ?? 0n);
			const commandStarted =
				finished.exitCode !== undefined || finished.seconds > 0 || output.hasOutput;
			if (
				!output.eof &&
				commandStarted &&
				endedAtMs > 0 &&
				ctrl.now() - endedAtMs < OUTPUT_EOF_GRACE_MS
			) {
				continue;
			}

			const archived = await archiveCommandLogAndExtractResult(run, job);
			if (archived.envelope?.sha && !run.sha) {
				ctrl.store.ci.updateRun(run.id, { sha: archived.envelope.sha });
				run.sha = archived.envelope.sha;
			}
			let conclusion = "failure";
			if (finished.state === CommandState.SUCCEEDED) conclusion = "success";
			else if (finished.state === CommandState.CANCELLED) conclusion = "cancelled";
			if (archived.envelope?.conclusion) {
				conclusion = archived.envelope.conclusion;
			}

			const rawOutputs =
				archived.envelope?.outputs ?? parseJsonObject<Record<string, string>>(job.outputsJson, {});
			const offloadedOutputs = await offloadLargeOutputs(run.id, job.id, job.attempt, rawOutputs);
			const endedAt = Number(finished.endedAt ?? BigInt(ctrl.now()));
			const durationMs = job.startedAt > 0 ? Math.max(0, endedAt - job.startedAt) : 0;

			const patch: Partial<CIJobRow> = {
				status: "completed",
				conclusion,
				outputsJson: JSON.stringify(offloadedOutputs),
				logObjectKey: archived.logKey || job.logObjectKey,
				logBytesRaw: archived.bytesRaw || job.logBytesRaw,
				logExpiresAt: archived.expiresAt || job.logExpiresAt,
				endedAt,
				durationMs,
				errorMsg: archived.envelope?.error_msg || finished.reason || "",
			};
			if (archived.envelope?.steps) {
				patch.stepsJson = JSON.stringify(archived.envelope.steps);
			}
			if (archived.envelope?.annotations) {
				patch.annotationsJson = JSON.stringify(archived.envelope.annotations);
			}
			if (archived.envelope?.summary) {
				patch.summary = archived.envelope.summary;
			}
			ctrl.store.ci.updateJob(job.id, patch);

			// Release passed/skipped workspaces immediately; preserve failed workspaces when keep_on_fail is set for `hotbed shell` debugging!
			const shouldKeep =
				Boolean(job.keepWorkspace) ||
				Boolean(run.keepWorkspace) ||
				(conclusion === "failure" && Boolean(run.keepOnFail));
			if (job.workspaceId && !shouldKeep) {
				try {
					const wsRow = ctrl.store.workspaces.get(job.workspaceId);
					await ctrl.releaseWorkspace(job.workspaceId);
					if (wsRow.session && wsRow.session !== run.sessionId) {
						await ctrl.endSession(wsRow.session, "CI job completed");
					}
				} catch {
					// best effort cleanup
				}
			}
		}

		// 2. Skip queued DAG nodes whose upstream `needs:` failed/cancelled.
		const updatedJobs = ctrl.store.ci.listJobs(run.id);
		for (const job of updatedJobs) {
			if (job.status !== "queued" || launching.has(job.id)) continue;
			const deps = jobDepsReady(job, updatedJobs);
			if (!deps.ready) continue;
			if (deps.upstreamCancelled || deps.upstreamFailed) {
				const skipAt = ctrl.now();
				ctrl.store.ci.updateJob(job.id, {
					status: "completed",
					conclusion: "skipped",
					startedAt: skipAt,
					endedAt: skipAt,
					durationMs: 0,
				});
			}
		}

		// 3. Check if every node in the run has completed.
		const finalJobs = ctrl.store.ci.listJobs(run.id);
		const stillActive = finalJobs.some((j) => j.status === "queued" || j.status === "running");
		if (!stillActive && run.status === "running") {
			const endedAt = ctrl.now();
			let conclusion = "success";
			for (const j of finalJobs) {
				if (j.conclusion === "failure") {
					conclusion = "failure";
					break;
				}
				if (j.conclusion === "cancelled") conclusion = "cancelled";
			}
			ctrl.store.ci.updateRun(run.id, {
				status: "completed",
				conclusion,
				endedAt,
				durationMs: run.startedAt > 0 ? Math.max(0, endedAt - run.startedAt) : 0,
			});
			// End session automatically only when all jobs succeeded and no workspace was kept.
			if (
				run.sessionId &&
				conclusion === "success" &&
				!run.keepWorkspace &&
				!finalJobs.some((j) => Boolean(j.keepWorkspace))
			) {
				try {
					await ctrl.endSession(run.sessionId, "CI run succeeded");
				} catch {
					// best effort
				}
			}
			return false;
		}
		return true;
	}

	function dispatchRun(run: CIRunRow): boolean {
		// Dispatch queued DAG nodes whose `needs:` are now complete, paced asynchronously so DO alarms never block.
		const updatedJobs = ctrl.store.ci.listJobs(run.id);
		const nowForRetry = ctrl.now();
		const globalRunning = ctrl.store.ci.runningJobs().length + launching.size;
		let runningCount = updatedJobs.filter(
			(j) => j.status === "running" || launching.has(j.id),
		).length;
		const toLaunch: CIJobRow[] = [];
		for (const job of updatedJobs) {
			if (job.status !== "queued" || launching.has(job.id)) continue;
			const deps = jobDepsReady(job, updatedJobs);
			if (!deps.ready || deps.upstreamCancelled || deps.upstreamFailed) continue;
			if ((retryAfter.get(job.id) ?? 0) > nowForRetry) continue;
			if (
				globalRunning + toLaunch.length >= MAX_TOTAL_CONCURRENT_CI_JOBS ||
				runningCount >= MAX_CONCURRENT_JOBS_PER_RUN ||
				toLaunch.length >= MAX_LAUNCHES_PER_TICK
			) {
				continue;
			}
			toLaunch.push(job);
			runningCount++;
		}
		if (toLaunch.length === 0) return false;
		ctrl.waitUntil(
			(async () => {
				for (const j of toLaunch) {
					await launchJob(run, j);
				}
			})(),
		);
		return true;
	}

	async function advanceRun(run: CIRunRow, allowLaunch = true): Promise<void> {
		const stillActive = await settleRun(run);
		if (stillActive && allowLaunch) {
			dispatchRun(run);
		}
	}

	async function settleCI(): Promise<void> {
		if (settleInFlight) return;
		settleInFlight = true;
		try {
			const active = ctrl.store.ci.activeRuns();
			for (const run of active) {
				await settleRun(run);
			}
		} finally {
			settleInFlight = false;
		}
	}

	async function tickCI(): Promise<void> {
		if (tickInFlight) return;
		tickInFlight = true;
		try {
			const nowMs = ctrl.now();
			// 1. Fire any registered CI workflows whose scheduled cron slot is due.
			for (const wf of ctrl.store.ci.dueWorkflows(nowMs)) {
				const crons = parseJsonObject<string[]>(wf.cronsJson, []);
				let nextAt = 0;
				try {
					nextAt = computeNextCronAt(crons, nowMs + 1000, Boolean(wf.paused));
				} catch {
					nextAt = 0;
				}
				// Advance nextAt before launching so a slow/failing launch never double-fires.
				ctrl.store.ci.updateWorkflow(wf.id, { nextAt, updatedAt: nowMs });
				try {
					const plan = parseWorkflowPlan(wf.workflowYaml, wf.workflowFile || wf.name);
					const run = createAndLaunchRun({
						plan,
						rawYaml: wf.workflowYaml,
						project: wf.project,
						repo: wf.repo,
						workflowFile: wf.workflowFile,
						ref: wf.defaultRef || "refs/heads/main",
						sha: "",
						event: "schedule",
						actor: "schedule",
						jobFilter: "",
						excludeJobs: parseJsonObject<string[]>(wf.excludeJobsJson, []),
						extraEnv: {},
						keepOnFail: Boolean(wf.keepOnFail),
						keepWorkspace: false,
					});
					ctrl.store.ci.updateWorkflow(wf.id, {
						lastRunId: run.id,
						lastRunAt: nowMs,
						updatedAt: nowMs,
					});
				} catch (err) {
					ctrl.store.daemonLogs.log(
						DaemonLogLevel.WARN,
						"scheduled CI workflow failed to start",
						{ workflow: `${wf.project}/${wf.name}`, err: fromUnknownError(err).message },
						nowMs,
					);
				}
			}

			// 2. Settle finished jobs across all active runs first so freed global slots
			// are immediately available for dispatch in the same tick.
			const active = ctrl.store.ci.activeRuns();
			const remaining: CIRunRow[] = [];
			for (const run of active) {
				if (await settleRun(run)) {
					remaining.push(run);
				}
			}

			// 3. Fairly dispatch at most 1 new CI job per tick, prioritizing the active
			// run with the fewest currently running/launching jobs (tie-breaking by
			// createdAt) so older/longer runs cannot starve newer CI runs.
			if (remaining.length > 0) {
				const runLoad = new Map<string, number>();
				for (const j of ctrl.store.ci.runningJobs()) {
					runLoad.set(j.runId, (runLoad.get(j.runId) ?? 0) + 1);
				}
				for (const jobId of launching) {
					const slash = jobId.indexOf("/");
					if (slash > 0) {
						const rId = jobId.slice(0, slash);
						runLoad.set(rId, (runLoad.get(rId) ?? 0) + 1);
					}
				}
				remaining.sort((a, b) => {
					const diff = (runLoad.get(a.id) ?? 0) - (runLoad.get(b.id) ?? 0);
					return diff !== 0 ? diff : a.createdAt - b.createdAt;
				});
				for (const run of remaining) {
					if (dispatchRun(run)) break;
				}
			}
		} finally {
			tickInFlight = false;
		}
	}

	function toProtoRun(
		row: CIRunRow,
		meta?: {
			estimatedDurationMs?: number;
			counts?: { total: number; completed: number; running: number; failed: number };
		},
	): CIRun {
		return create(CIRunSchema, {
			id: row.id,
			project: row.project,
			repo: row.repo,
			workflowName: row.workflowName,
			workflowFile: row.workflowFile,
			ref: row.ref,
			sha: row.sha,
			event: row.event,
			actor: row.actor,
			status: row.status,
			conclusion: row.conclusion,
			sessionId: row.sessionId,
			keepOnFail: Boolean(row.keepOnFail),
			startedAt: BigInt(row.startedAt),
			endedAt: BigInt(row.endedAt),
			durationMs: BigInt(row.durationMs),
			createdAt: BigInt(row.createdAt),
			estimatedDurationMs: BigInt(meta?.estimatedDurationMs ?? 0),
			jobsTotal: meta?.counts?.total ?? 0,
			jobsCompleted: meta?.counts?.completed ?? 0,
			jobsRunning: meta?.counts?.running ?? 0,
			jobsFailed: meta?.counts?.failed ?? 0,
		});
	}

	function toProtoJob(row: CIJobRow, estimatedDurationMs = 0): CIJob {
		const needs = parseJsonObject<string[]>(row.needsJson, []);
		const matrix = parseJsonObject<Record<string, string>>(row.matrixJson, {});
		const outputs = parseJsonObject<Record<string, string>>(row.outputsJson, {});
		const rawSteps = parseJsonObject<StoredStep[]>(row.stepsJson, []);
		const steps: CIStep[] = rawSteps.map((s) =>
			create(CIStepSchema, {
				index: Number(s.index ?? 0),
				stepId: s.step_id ?? s.stepId ?? "",
				name: s.name ?? "",
				uses: s.uses ?? "",
				status: s.status ?? "",
				conclusion: s.conclusion ?? "",
				exitCode: Number(s.exit_code ?? s.exitCode ?? 0),
				startedAt: BigInt(Number(s.started_at ?? s.startedAt ?? 0)),
				endedAt: BigInt(Number(s.ended_at ?? s.endedAt ?? 0)),
				durationMs: BigInt(Number(s.duration_ms ?? s.durationMs ?? 0)),
			}),
		);
		return create(CIJobSchema, {
			id: row.id,
			runId: row.runId,
			jobKey: row.jobKey,
			name: row.name,
			attempt: row.attempt,
			layer: row.layer,
			status: row.status,
			conclusion: row.conclusion,
			runsOn: row.runsOn,
			needs,
			matrix,
			workspaceId: row.workspaceId,
			commandId: row.commandId,
			nodeId: row.nodeId,
			outputs,
			steps,
			summary: row.summary,
			logObjectKey: row.logObjectKey,
			logBytesRaw: BigInt(row.logBytesRaw),
			logExpiresAt: BigInt(row.logExpiresAt),
			keepWorkspace: Boolean(row.keepWorkspace),
			startedAt: BigInt(row.startedAt),
			endedAt: BigInt(row.endedAt),
			durationMs: BigInt(row.durationMs),
			errorMsg: row.errorMsg,
			estimatedDurationMs: BigInt(estimatedDurationMs),
		});
	}

	function toProtoBlob(row: CIBlobRow): CIBlob {
		return create(CIBlobSchema, {
			kind: row.kind,
			runId: row.runId,
			jobId: row.jobId,
			name: row.name,
			bucket: row.bucket,
			objectKey: row.objectKey,
			bytesRaw: BigInt(row.bytesRaw),
			bytesStored: BigInt(row.bytesStored),
			contentType: row.contentType,
			createdAt: BigInt(row.createdAt),
			expiresAt: BigInt(row.expiresAt),
		});
	}

	function buildRunDetail(runId: string): CIRunDetail {
		const run = ctrl.store.ci.getRun(runId);
		const jobs = ctrl.store.ci.listJobs(runId);
		const blobs = ctrl.store.ci.listRunBlobs(runId);
		const annotations: CIAnnotation[] = [];
		let totalWorkMs = 0;
		for (const j of jobs) {
			totalWorkMs += j.durationMs;
			const rawAnns = parseJsonObject<StoredAnnotation[]>(j.annotationsJson, []);
			for (const a of rawAnns) {
				annotations.push(
					create(CIAnnotationSchema, {
						jobId: j.id,
						level: a.level ?? "notice",
						title: a.title ?? "",
						message: a.message ?? "",
						file: a.file ?? "",
						line: Number(a.line ?? 0),
						col: Number(a.col ?? 0),
					}),
				);
			}
		}
		const crit = computeCriticalPath(
			jobs.map((j) => ({
				jobKey: j.jobKey,
				needs: parseJsonObject<string[]>(j.needsJson, []),
				durationMs: j.durationMs,
			})),
		);
		const nowMs = ctrl.now();
		const wallMs = run.durationMs > 0 ? run.durationMs : Math.max(0, nowMs - run.startedAt);
		const workflowMedianMs = medianDurationMs(
			ctrl.store.ci.recentCompletedRunDurations(run.project, run.workflowName, run.id),
		);
		const jobSamples = ctrl.store.ci.recentCompletedJobDurations(
			run.project,
			run.workflowName,
			run.id,
		);
		const timing = estimateRunTiming({
			runStatus: run.status,
			runStartedAt: run.startedAt,
			nowMs,
			jobs: jobs.map((j) => ({
				id: j.id,
				jobKey: j.jobKey,
				name: j.name,
				layer: j.layer,
				status: j.status,
				needs: parseJsonObject<string[]>(j.needsJson, []),
				startedAt: j.startedAt,
				durationMs: j.durationMs,
			})),
			jobSamples,
			workflowMedianMs,
			maxConcurrency: MAX_CONCURRENT_JOBS_PER_RUN,
		});
		const counts = {
			total: jobs.length,
			completed: jobs.filter((j) => j.status === "completed").length,
			running: jobs.filter((j) => j.status === "running").length,
			failed: jobs.filter((j) => j.conclusion === "failure").length,
		};
		const perf = create(CIPerfSummarySchema, {
			wallClockMs: BigInt(wallMs),
			totalJobWorkMs: BigInt(totalWorkMs),
			parallelismRatio: wallMs > 0 ? totalWorkMs / wallMs : 1,
			criticalPath: crit.path,
			criticalPathMs: BigInt(crit.ms),
			estimatedTotalMs: BigInt(timing.estimatedTotalMs),
			estimatedRemainingMs: BigInt(timing.estimatedRemainingMs),
			estimatedEndAt: BigInt(timing.estimatedEndAt),
		});
		return create(CIRunDetailSchema, {
			run: toProtoRun(run, {
				estimatedDurationMs: timing.estimatedTotalMs || workflowMedianMs,
				counts,
			}),
			jobs: jobs.map((j) => toProtoJob(j, timing.jobEstimatedMs.get(j.id) ?? 0)),
			annotations,
			blobs: blobs.map(toProtoBlob),
			perf,
		});
	}

	function toProtoWorkflow(row: CIWorkflowRow): CIWorkflow {
		const lastRun = row.lastRunId ? ctrl.store.ci.tryGetRun(row.lastRunId) : undefined;
		return create(CIWorkflowSchema, {
			name: row.name,
			project: row.project,
			repo: row.repo,
			workflowName: row.workflowName,
			workflowFile: row.workflowFile,
			defaultRef: row.defaultRef,
			pushBranches: parseJsonObject<string[]>(row.pushBranchesJson, []),
			pushTags: parseJsonObject<string[]>(row.pushTagsJson, []),
			pullRequest: Boolean(row.pullRequest),
			crons: parseJsonObject<string[]>(row.cronsJson, []),
			workflowDispatch: Boolean(row.workflowDispatch),
			paused: Boolean(row.paused),
			keepOnFail: Boolean(row.keepOnFail),
			jobCount: row.jobCount,
			matrixJobCount: row.matrixJobCount,
			jobKeys: parseJsonObject<string[]>(row.jobKeysJson, []),
			excludeJobs: parseJsonObject<string[]>(row.excludeJobsJson, []),
			nextAt: BigInt(row.nextAt),
			lastRunId: row.lastRunId,
			lastRunStatus: lastRun?.status ?? "",
			lastRunConclusion: lastRun?.conclusion ?? "",
			lastRunAt: BigInt(row.lastRunAt),
			createdAt: BigInt(row.createdAt),
			updatedAt: BigInt(row.updatedAt),
		});
	}

	function normalizeExcludeJobs(plan: ParsedWorkflow, rawList: readonly string[]): string[] {
		const seen = new Set<string>();
		const out: string[] = [];
		for (const item of rawList) {
			for (const part of item.split(",")) {
				const k = part.trim();
				if (!k || seen.has(k)) continue;
				if (!plan.jobs.has(k)) {
					throw hotbedError(
						ErrorCode.InvalidArgs,
						`excluded job "${k}" not found in workflow "${plan.name}" (jobs: ${plan.jobOrder.join(", ")})`,
					);
				}
				seen.add(k);
				out.push(k);
			}
		}
		return out;
	}

	function createAndLaunchRun(opts: {
		plan: ParsedWorkflow;
		rawYaml: string;
		project: string;
		repo: string;
		workflowFile: string;
		ref: string;
		sha: string;
		event: string;
		actor: string;
		jobFilter: string;
		excludeJobs?: readonly string[];
		extraEnv: Record<string, string>;
		keepOnFail: boolean;
		keepWorkspace: boolean;
	}): CIRunRow {
		const { plan } = opts;
		const filterKey = opts.jobFilter.trim();
		const allowedKeys = filterKey ? computeUpstreamSet(plan, filterKey) : new Set(plan.jobOrder);
		if (allowedKeys.size === 0) {
			throw hotbedError(
				ErrorCode.InvalidArgs,
				`job "${opts.jobFilter}" not found in workflow "${plan.name}"`,
			);
		}
		const excluded = normalizeExcludeJobs(plan, opts.excludeJobs ?? []);
		for (const ex of excluded) {
			if (ex !== filterKey) {
				allowedKeys.delete(ex);
			}
		}
		if (allowedKeys.size === 0) {
			throw hotbedError(
				ErrorCode.InvalidArgs,
				`all jobs in workflow "${plan.name}" were excluded (${excluded.join(", ")})`,
			);
		}

		const nowMs = ctrl.now();
		const runId = `ci-${randomHex(4)}`;
		const sessionId = createRunSession(runId, opts.project, plan.name);

		const runRow: CIRunRow = {
			id: runId,
			project: opts.project,
			repo: opts.repo,
			workflowName: plan.name,
			workflowFile: opts.workflowFile || "",
			workflowYaml: opts.rawYaml,
			ref: opts.ref || "refs/heads/main",
			sha: opts.sha || "",
			event: opts.event || "workflow_dispatch",
			actor: opts.actor || "hotbed",
			status: "running",
			conclusion: "",
			sessionId,
			keepOnFail: opts.keepOnFail ? 1 : 0,
			keepWorkspace: opts.keepWorkspace ? 1 : 0,
			extraEnvJson: JSON.stringify(opts.extraEnv),
			startedAt: nowMs,
			endedAt: 0,
			durationMs: 0,
			createdAt: nowMs,
		};
		ctrl.store.ci.insertRun(runRow);

		// Materialize every DAG node and matrix cell as a queued `ci_jobs` row.
		for (const jobKey of plan.jobOrder) {
			if (!allowedKeys.has(jobKey)) continue;
			const jDef = plan.jobs.get(jobKey)!;
			const combos = jDef.matrixCombos;
			for (let idx = 0; idx < combos.length; idx++) {
				const mat = combos[idx];
				const hasMatrix = Object.keys(mat).length > 0 && combos.length > 1;
				const jobId = hasMatrix ? `${runId}/${jobKey}-${idx}` : `${runId}/${jobKey}`;
				const interpolated = interpolateMatrixExpr(jDef.name, mat, combos.length);
				const displayName =
					hasMatrix && interpolated === jDef.name
						? `${jDef.name} (${formatMatrixLabel(mat)})`
						: interpolated;
				const resolvedRunsOn = jDef.runsOn
					.map((r) => interpolateMatrixExpr(r, mat, combos.length))
					.join(",");
				ctrl.store.ci.upsertJob({
					id: jobId,
					runId,
					jobKey,
					name: displayName,
					attempt: 1,
					layer: jDef.layer,
					status: "queued",
					conclusion: "",
					runsOn: resolvedRunsOn,
					needsJson: JSON.stringify(jDef.needs),
					matrixJson: JSON.stringify(mat),
					workspaceId: "",
					commandId: "",
					nodeId: "",
					outputsJson: "{}",
					stepsJson: "[]",
					annotationsJson: "[]",
					summary: "",
					logObjectKey: "",
					logBytesRaw: 0,
					logExpiresAt: 0,
					keepWorkspace: opts.keepWorkspace ? 1 : 0,
					overridesJson: "{}",
					startedAt: 0,
					endedAt: 0,
					durationMs: 0,
					errorMsg: "",
				});
			}
		}

		// Launch root DAG nodes asynchronously so the RPC returns immediately while workspaces spin up.
		if (opts.repo && ctrl.store.fleet.list().length > 0) {
			ctrl.waitUntil(advanceRun(runRow));
		}

		return ctrl.store.ci.getRun(runId);
	}

	const impl: ServiceImpl<typeof CIService> = {
		async startCIRun(req, ctx) {
			const caller = getCaller(ctx.values);
			const rawYaml = req.workflowYaml.trim();
			if (!rawYaml) {
				throw hotbedError(
					ErrorCode.InvalidArgs,
					"workflow_yaml is required (on CLI pass --workflow path/to/workflow.yml)",
				);
			}
			let plan: ParsedWorkflow;
			try {
				plan = parseWorkflowPlan(rawYaml, req.workflowFile || "workflow");
			} catch (err) {
				throw hotbedError(
					ErrorCode.InvalidArgs,
					`invalid workflow YAML: ${fromUnknownError(err).message}`,
				);
			}

			const { project, repo } = resolveProjectAndRepo(
				req.project,
				req.repo,
				req.sessionId,
				req.checkoutRemote,
			);

			const run = createAndLaunchRun({
				plan,
				rawYaml,
				project,
				repo,
				workflowFile: req.workflowFile || "",
				ref: req.ref || "refs/heads/main",
				sha: req.sha || "",
				event: req.event || "workflow_dispatch",
				actor: caller.login || "hotbed",
				jobFilter: req.jobFilter,
				excludeJobs: req.excludeJobs,
				extraEnv: parseEnvKV(req.env),
				keepOnFail: req.keepOnFail,
				keepWorkspace: req.keepWorkspace,
			});

			return toProtoRun(run);
		},

		listCIRuns(req) {
			const project = req.all
				? ""
				: listedProject(ctrl, {
						scope: req.project ? { case: "project", value: req.project } : { case: undefined },
						sessionId: req.sessionId,
						remote: req.checkoutRemote,
					});
			const rows = ctrl.store.ci.listRuns(project, req.limit);
			const countsByRun = ctrl.store.ci.listRunJobCounts(rows.map((r) => r.id));
			const medianCache = new Map<string, number>();
			const workflowMedian = (proj: string, wfName: string): number => {
				const k = `${proj}\0${wfName}`;
				const cached = medianCache.get(k);
				if (cached !== undefined) return cached;
				const m = medianDurationMs(ctrl.store.ci.recentCompletedRunDurations(proj, wfName));
				medianCache.set(k, m);
				return m;
			};
			return create(ListCIRunsResponseSchema, {
				runs: rows.map((r) =>
					toProtoRun(r, {
						estimatedDurationMs: workflowMedian(r.project, r.workflowName),
						counts: countsByRun.get(r.id),
					}),
				),
			});
		},

		getCIRun(req) {
			return buildRunDetail(req.runId);
		},

		async rerunCINodes(req) {
			const run = ctrl.store.ci.getRun(req.runId);
			const plan = parseWorkflowPlan(run.workflowYaml, run.workflowName);
			const existingJobs = ctrl.store.ci.listJobs(run.id);

			const mode =
				req.mode === CIRerunMode.CI_RERUN_MODE_UNSPECIFIED
					? CIRerunMode.CI_RERUN_MODE_SINGLE
					: req.mode;

			let targetLeg: CIJobRow | undefined;
			let targetKey = req.jobKey.trim();
			if (req.jobId.trim()) {
				targetLeg = existingJobs.find((j) => j.id === req.jobId.trim());
				if (!targetLeg) {
					throw hotbedError(ErrorCode.NotFound, `job "${req.jobId}" not found in run "${run.id}"`);
				}
				if (!targetKey) targetKey = targetLeg.jobKey;
			}

			let targetKeys = new Set<string>();
			if (mode === CIRerunMode.CI_RERUN_MODE_SINGLE) {
				if (!targetKey || !plan.jobs.has(targetKey)) {
					throw hotbedError(
						ErrorCode.InvalidArgs,
						`job "${targetKey}" does not exist in workflow "${plan.name}"`,
					);
				}
				targetKeys.add(targetKey);
			} else if (mode === CIRerunMode.CI_RERUN_MODE_DOWNSTREAM) {
				if (!targetKey || !plan.jobs.has(targetKey)) {
					throw hotbedError(
						ErrorCode.InvalidArgs,
						`job "${targetKey}" does not exist in workflow "${plan.name}"`,
					);
				}
				targetKeys = computeDownstreamSet(plan, [targetKey]);
			} else if (mode === CIRerunMode.CI_RERUN_MODE_FAILED) {
				const failedRoots: string[] = [];
				for (const k of plan.jobOrder) {
					const legs = existingJobs.filter((j) => j.jobKey === k);
					if (legs.some((l) => l.conclusion !== "success" && l.conclusion !== "skipped")) {
						failedRoots.push(k);
					}
				}
				if (failedRoots.length === 0) {
					throw hotbedError(ErrorCode.Conflict, `no failed jobs in run "${run.id}"`);
				}
				targetKeys = computeDownstreamSet(plan, failedRoots);
			}

			const overrides: CIJobOverrides = {
				extraEnv: parseEnvKV(req.env),
				stepOverrides: parseStepOverrides(req.stepOverrides),
				vmCpus: req.vmCpus > 0 ? req.vmCpus : undefined,
				vmMemoryBytes: req.vmMemoryBytes > 0n ? Number(req.vmMemoryBytes) : undefined,
				arch: req.arch.trim() || undefined,
			};

			// Reset ONLY the selected nodes (or single matrix cell!) to queued with incremented attempt,
			// preserving all untouched upstream/sibling nodes and their outputs!
			for (const job of existingJobs) {
				if (!targetKeys.has(job.jobKey)) continue;
				if (targetLeg && job.jobKey === targetLeg.jobKey && job.id !== targetLeg.id) {
					continue; // Preserve untouched sibling matrix legs!
				}
				ctrl.store.ci.updateJob(job.id, {
					attempt: job.attempt + 1,
					status: "queued",
					conclusion: "",
					workspaceId: "",
					commandId: "",
					nodeId: "",
					stepsJson: "[]",
					annotationsJson: "[]",
					summary: "",
					keepWorkspace: req.keepWorkspace ? 1 : 0,
					overridesJson: JSON.stringify(overrides),
					startedAt: 0,
					endedAt: 0,
					durationMs: 0,
					errorMsg: "",
				});
			}

			ctrl.store.ci.updateRun(run.id, {
				status: "running",
				conclusion: "",
				keepOnFail: req.keepOnFail ? 1 : 0,
			});

			const refreshedRun = ctrl.store.ci.getRun(run.id);
			if (refreshedRun.repo && ctrl.store.fleet.list().length > 0) {
				ctrl.waitUntil(advanceRun(refreshedRun));
			}
			return buildRunDetail(run.id);
		},

		async cancelCIRun(req) {
			const run = ctrl.store.ci.getRun(req.runId);
			const jobs = ctrl.store.ci.listJobs(run.id);
			const nowMs = ctrl.now();
			for (const job of jobs) {
				if (job.status === "running" && job.commandId) {
					try {
						await ws.stopCommandInternal(
							create(StopCommandRequestSchema, {
								id: job.commandId,
								internal: true,
								reason: "CI run cancelled",
							}),
						);
					} catch {
						// best effort
					}
				}
				if (job.workspaceId) {
					try {
						const wsRow = ctrl.store.workspaces.get(job.workspaceId);
						await ctrl.releaseWorkspace(job.workspaceId);
						if (wsRow.session && wsRow.session !== run.sessionId) {
							await ctrl.endSession(wsRow.session, "CI run cancelled");
						}
					} catch {
						// best effort
					}
				}
				if (job.status === "queued" || job.status === "running") {
					ctrl.store.ci.updateJob(job.id, {
						status: "completed",
						conclusion: "cancelled",
						endedAt: nowMs,
						durationMs: job.startedAt > 0 ? Math.max(0, nowMs - job.startedAt) : 0,
					});
				}
			}
			ctrl.store.ci.updateRun(run.id, {
				status: "completed",
				conclusion: "cancelled",
				endedAt: nowMs,
				durationMs: run.startedAt > 0 ? Math.max(0, nowMs - run.startedAt) : 0,
			});
			if (run.sessionId) {
				try {
					await ctrl.endSession(run.sessionId, "CI run cancelled");
				} catch {
					// best effort
				}
			}
			return toProtoRun(ctrl.store.ci.getRun(run.id));
		},

		async getCILog(req) {
			const jobs = ctrl.store.ci.listJobs(req.runId);
			if (jobs.length === 0) {
				throw hotbedError(ErrorCode.NotFound, `no jobs found for CI run "${req.runId}"`);
			}
			const job = req.jobId.trim()
				? jobs.find((j) => j.id === req.jobId.trim() || j.jobKey === req.jobId.trim())
				: jobs[0];
			if (!job) {
				throw hotbedError(
					ErrorCode.NotFound,
					`CI job "${req.jobId}" not found in run "${req.runId}"`,
				);
			}
			const afterOff = Math.max(0, Number(req.afterOffset));
			const maxBytes = req.maxBytes > 0 ? Math.min(req.maxBytes, 4 << 20) : 262144;

			// 1. Completed & archived in R2 Object Store -> stream & gunzip directly from R2!
			if (job.logObjectKey && gcBucket) {
				const obj = await gcBucket.get(job.logObjectKey);
				if (obj) {
					const gz = new Uint8Array(await obj.arrayBuffer());
					const plain = await gunzipBytes(gz);
					const slice = plain.subarray(afterOff, Math.min(plain.byteLength, afterOff + maxBytes));
					return create(GetCILogResponseSchema, {
						runId: job.runId,
						jobId: job.id,
						source: "r2",
						text: new TextDecoder().decode(slice),
						nextOffset: BigInt(afterOff + slice.byteLength),
						eof: afterOff + slice.byteLength >= plain.byteLength,
						totalBytes: BigInt(plain.byteLength),
						expiresAt: BigInt(job.logExpiresAt),
					});
				}
			}

			// 2. Live / ongoing job -> read fast streaming chunks directly from CommandDO!
			if (job.commandId) {
				const stream = await ctrl.commands.readOutputChunks(job.commandId, afterOff, maxBytes);
				let total = 0;
				const parts: Uint8Array[] = [];
				let nextOff = afterOff;
				let cut = false;
				for (const ch of stream.chunks) {
					if (total >= maxBytes) {
						cut = true;
						break;
					}
					if (ch.nextOffset - ch.offset !== ch.data.byteLength) {
						// A dropped-bytes marker stands for its whole range, which no
						// offset can split: it goes on a page of its own if it does not
						// fit this one, cut to the page should it alone be longer.
						if (total > 0 && total + ch.data.byteLength > maxBytes) {
							cut = true;
							break;
						}
						const note = ch.data.subarray(0, maxBytes);
						parts.push(note);
						total += note.byteLength;
						nextOff = ch.nextOffset;
						continue;
					}
					// The chunk holding afterOff starts before it.
					const data = ch.data.subarray(Math.max(0, nextOff - ch.offset));
					const take = data.subarray(0, Math.min(data.byteLength, maxBytes - total));
					parts.push(take);
					total += take.byteLength;
					nextOff = Math.max(nextOff, ch.offset) + take.byteLength;
					if (take.byteLength < data.byteLength) {
						cut = true;
						break;
					}
				}
				const merged = new Uint8Array(total);
				let pos = 0;
				for (const p of parts) {
					merged.set(p, pos);
					pos += p.byteLength;
				}
				return create(GetCILogResponseSchema, {
					runId: job.runId,
					jobId: job.id,
					source: "live",
					text: new TextDecoder().decode(merged),
					nextOffset: BigInt(nextOff),
					eof: stream.eof && !cut,
					totalBytes: BigInt(nextOff),
					expiresAt: 0n,
				});
			}

			return create(GetCILogResponseSchema, {
				runId: job.runId,
				jobId: job.id,
				source: "live",
				text: "",
				nextOffset: BigInt(afterOff),
				eof: job.status === "completed",
				totalBytes: 0n,
			});
		},

		async getCIOutput(req) {
			const job = ctrl.store.ci.getJob(req.jobId);
			if (job.runId !== req.runId) {
				throw hotbedError(
					ErrorCode.NotFound,
					`job "${req.jobId}" does not belong to run "${req.runId}"`,
				);
			}
			const rawOutputs = parseJsonObject<Record<string, string>>(job.outputsJson, {});
			const subset = req.name.trim()
				? Object.prototype.hasOwnProperty.call(rawOutputs, req.name.trim())
					? { [req.name.trim()]: rawOutputs[req.name.trim()] }
					: {}
				: rawOutputs;
			const hydrated = await hydrateOutputs(subset);
			return create(GetCIOutputResponseSchema, {
				runId: job.runId,
				jobId: job.id,
				outputs: hydrated,
			});
		},

		async sweepCIObjects(req) {
			const nowMs = ctrl.now();
			const res = await sweepCIObjects(gcBucket, {
				maxAgeDays: req.maxAgeDays > 0 ? req.maxAgeDays : DEFAULT_CI_TTL_DAYS,
				dryRun: req.dryRun,
				maxObjects: req.maxObjects > 0 ? req.maxObjects : undefined,
				nowMs,
			});
			if (!req.dryRun) {
				ctrl.store.ci.pruneExpiredBlobs(nowMs);
			}
			return create(SweepCIObjectsResponseSchema, {
				dryRun: res.dryRun,
				bucket: GC_BUCKET_NAME,
				prefix: res.prefix,
				maxAgeDays: res.maxAgeDays,
				scannedObjects: BigInt(res.scannedObjects),
				scannedBytes: BigInt(res.scannedBytes),
				deletedObjects: BigInt(res.deletedObjects),
				deletedBytes: BigInt(res.deletedBytes),
				truncated: res.truncated,
			});
		},

		async reportCIJobResult(req) {
			const job = ctrl.store.ci.getJob(req.jobId);
			const offloaded = await offloadLargeOutputs(
				req.runId || job.runId,
				job.id,
				req.attempt || job.attempt,
				req.outputs,
			);
			ctrl.store.ci.updateJob(job.id, {
				outputsJson: JSON.stringify(offloaded),
				stepsJson: JSON.stringify(
					req.steps.map((s) => ({
						index: s.index,
						step_id: s.stepId,
						name: s.name,
						uses: s.uses,
						status: s.status,
						conclusion: s.conclusion,
						exit_code: s.exitCode,
						started_at: Number(s.startedAt),
						ended_at: Number(s.endedAt),
						duration_ms: Number(s.durationMs),
					})),
				),
				annotationsJson: JSON.stringify(
					req.annotations.map((a) => ({
						level: a.level,
						title: a.title,
						message: a.message,
						file: a.file,
						line: a.line,
						col: a.col,
					})),
				),
				summary: req.summary,
				errorMsg: req.errorMsg,
			});
			return create(ReportCIJobResultResponseSchema, {});
		},

		async putCIBlob(req) {
			if (!gcBucket) {
				throw hotbedError(ErrorCode.Conflict, "R2 bucket (GC_BUCKET) is not configured");
			}
			const kind = req.kind || "artifact";
			const ttlMs = (req.ttlDays > 0 ? req.ttlDays : DEFAULT_CI_TTL_DAYS) * 86_400_000;
			const key = `${DEFAULT_CI_R2_PREFIX}/${ctrl.clusterId}/${sanitizeKey(kind)}/${sanitizeKey(req.runId)}/${sanitizeKey(req.name)}-${randomHex(3)}.gz`;
			const blob = await putR2Gzipped(kind, req.runId, req.jobId, req.name, key, req.data, ttlMs);
			if (!blob) {
				throw hotbedError(ErrorCode.Internal, "failed to store CI blob in R2");
			}
			return create(PutCIBlobResponseSchema, { blob: toProtoBlob(blob) });
		},

		async getCIBlob(req) {
			if (!gcBucket) {
				throw hotbedError(ErrorCode.Conflict, "R2 bucket (GC_BUCKET) is not configured");
			}
			const meta = req.objectKey
				? ctrl.store.ci.getBlobByKey(req.objectKey)
				: ctrl.store.ci.findBlob(req.kind || "artifact", req.runId, req.name);
			if (!meta) {
				throw hotbedError(ErrorCode.NotFound, `CI blob "${req.name || req.objectKey}" not found`);
			}
			const obj = await gcBucket.get(meta.objectKey);
			if (!obj) {
				throw hotbedError(
					ErrorCode.NotFound,
					`CI blob "${meta.objectKey}" expired or missing from R2`,
				);
			}
			const gz = new Uint8Array(await obj.arrayBuffer());
			const plain = await gunzipBytes(gz);
			return create(GetCIBlobResponseSchema, {
				blob: toProtoBlob(meta),
				data: plain,
			});
		},

		registerCIWorkflow(req) {
			const name = req.name.trim();
			if (!name || !WORKFLOW_SLUG_RE.test(name)) {
				throw hotbedError(
					ErrorCode.InvalidArgs,
					`workflow name "${name}" must match ${WORKFLOW_SLUG_RE.source}`,
				);
			}
			const { project, repo } = resolveProjectAndRepo(
				req.project,
				req.repo,
				req.sessionId,
				req.checkoutRemote,
			);
			const existing = ctrl.store.ci.tryGetWorkflow(project, name);
			const rawYaml = req.workflowYaml.trim() || existing?.workflowYaml || "";
			if (!rawYaml) {
				throw hotbedError(
					ErrorCode.InvalidArgs,
					"workflow_yaml is required (on CLI pass --workflow path/to/workflow.yml)",
				);
			}
			const workflowFile =
				req.workflowFile || existing?.workflowFile || `.github/workflows/${name}.yml`;
			let plan: ParsedWorkflow;
			try {
				plan = parseWorkflowPlan(rawYaml, workflowFile || name);
			} catch (err) {
				throw hotbedError(
					ErrorCode.InvalidArgs,
					`invalid workflow YAML: ${fromUnknownError(err).message}`,
				);
			}
			const excludeJobs = normalizeExcludeJobs(plan, req.excludeJobs);
			const nowMs = ctrl.now();
			let nextAt = 0;
			try {
				nextAt = computeNextCronAt(plan.triggers.crons, nowMs, req.paused);
			} catch (err) {
				throw hotbedError(
					ErrorCode.InvalidArgs,
					`invalid schedule cron in workflow: ${fromUnknownError(err).message}`,
				);
			}
			let matrixJobCount = 0;
			for (const j of plan.jobs.values()) {
				matrixJobCount += j.matrixCombos.length;
			}
			const id = `${project}/${name}`;
			ctrl.store.ci.upsertWorkflow({
				id,
				project,
				name,
				repo: repo || existing?.repo || "",
				workflowName: plan.name,
				workflowFile,
				workflowYaml: rawYaml,
				defaultRef: req.defaultRef || existing?.defaultRef || "refs/heads/main",
				pushBranchesJson: JSON.stringify(plan.triggers.pushBranches),
				pushTagsJson: JSON.stringify(plan.triggers.pushTags),
				pullRequest: plan.triggers.pullRequest ? 1 : 0,
				cronsJson: JSON.stringify(plan.triggers.crons),
				workflowDispatch: plan.triggers.workflowDispatch ? 1 : 0,
				paused: req.paused ? 1 : 0,
				keepOnFail: req.keepOnFail ? 1 : 0,
				jobCount: plan.jobOrder.length,
				matrixJobCount,
				jobKeysJson: JSON.stringify(plan.jobOrder),
				excludeJobsJson: JSON.stringify(excludeJobs),
				nextAt,
				lastRunId: existing?.lastRunId ?? "",
				lastRunAt: existing?.lastRunAt ?? 0,
				createdAt: existing?.createdAt ?? nowMs,
				updatedAt: nowMs,
			});
			return toProtoWorkflow(ctrl.store.ci.getWorkflow(project, name));
		},

		listCIWorkflows(req) {
			const project = req.all
				? ""
				: listedProject(ctrl, {
						scope: req.project ? { case: "project", value: req.project } : { case: undefined },
						sessionId: req.sessionId,
						remote: req.checkoutRemote,
					});
			const rows = ctrl.store.ci.listWorkflows(project);
			return create(ListCIWorkflowsResponseSchema, {
				workflows: rows.map(toProtoWorkflow),
			});
		},

		triggerCIWorkflow(req, ctx) {
			const caller = getCaller(ctx.values);
			const { project } = resolveProjectAndRepo(req.project, "", req.sessionId, req.checkoutRemote);
			const wf = ctrl.store.ci.getWorkflow(project, req.name.trim());
			const plan = parseWorkflowPlan(wf.workflowYaml, wf.workflowFile || wf.name);
			const nowMs = ctrl.now();
			const run = createAndLaunchRun({
				plan,
				rawYaml: wf.workflowYaml,
				project: wf.project,
				repo: wf.repo,
				workflowFile: wf.workflowFile,
				ref: req.ref.trim() || wf.defaultRef || "refs/heads/main",
				sha: req.sha.trim(),
				event: req.event.trim() || "workflow_dispatch",
				actor: caller.login || "hotbed",
				jobFilter: req.jobFilter,
				excludeJobs: [...parseJsonObject<string[]>(wf.excludeJobsJson, []), ...req.excludeJobs],
				extraEnv: parseEnvKV(req.env),
				keepOnFail: Boolean(wf.keepOnFail),
				keepWorkspace: req.keepWorkspace,
			});
			ctrl.store.ci.updateWorkflow(wf.id, {
				lastRunId: run.id,
				lastRunAt: nowMs,
				updatedAt: nowMs,
			});
			return toProtoRun(run);
		},

		unregisterCIWorkflow(req) {
			const { project } = resolveProjectAndRepo(req.project, "", req.sessionId, req.checkoutRemote);
			const name = req.name.trim();
			const deleted = ctrl.store.ci.deleteWorkflow(project, name);
			if (!deleted) {
				throw hotbedError(
					ErrorCode.NotFound,
					`registered CI workflow "${project}/${name}" not found`,
				);
			}
			return create(UnregisterCIWorkflowResponseSchema, { project, name });
		},
	};

	return {
		impl,
		runner: {
			tickCI,
			settleCI,
			hasActiveWork: () => ctrl.store.ci.hasActiveWork(),
		},
	};
}
