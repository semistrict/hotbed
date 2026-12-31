import { clone, create, toJsonString, type JsonValue } from "@bufbuild/protobuf";
import type { ServiceImpl } from "@connectrpc/connect";
import { isOrgAdminCaller } from "../auth.ts";
import {
	evalBoolExpr,
	evalExprTemplate,
	evalExprValue,
	evalJobIf,
	type JobIfContext,
} from "../ci-expr.ts";
import {
	classifyGitHubCIState,
	fetchGitHubCommitCIState,
	fetchGitHubFileAtRef,
	getGitHubAppInstallationToken,
	githubApiBaseForHost,
	installGitHubRepoWebhook,
	isHotbedOrNonActionsCheckRun,
	matchGitHubJobDeduplication,
	matchGitHubWorkflowDeduplication,
	matchesGitHubRefPatterns,
	parseGitHubOwnerRepo,
	parsePemPrivateKeyToPkcs8,
	uninstallGitHubRepoWebhook,
	upsertGitHubCheckRun,
	verifyGitHubWebhookSignature,
	type GitHubCommitCIState,
} from "../ci-github.ts";
import {
	CI_OUTPUT_INLINE_MAX_BYTES,
	CI_R2_OUTPUT_PREFIX,
	DEFAULT_CI_R2_PREFIX,
	DEFAULT_CI_TTL_DAYS,
	GzippedBodyTooLargeError,
	gzipBytes,
	readGzippedR2Bytes,
	readGzippedR2Slice,
	readGzippedR2Tail,
	sweepCIObjects,
} from "../ci-gc.ts";
import {
	signCIArtifactReadToken,
	signCIArtifactToken,
	signCICacheToken,
} from "../ci-artifacts-route.ts";
import { utf8SafePageLength } from "../settle.ts";
import { coverEvents, coveringJobs } from "../ci-covers.ts";
import {
	currentMembers,
	mergeGroup,
	reserveCheck,
	retryCompatibleChecks,
	splitChecks,
} from "../ci-merge.ts";
import {
	createStatusReporter,
	statusKey,
	type CommitStatus,
	type Published,
} from "../ci-status.ts";
import { estimateRunTiming, medianDurationMs } from "../ci-timing.ts";
import { ciStartFailure } from "../job-failures.ts";
import {
	DEFAULT_CI_JOB_TIMEOUT_MINUTES,
	canonicalJson,
	computeCriticalPath,
	computeDownstreamSet,
	computeUpstreamSet,
	defaultWorkflowDispatchInputs,
	expandDynamicMatrix,
	formatMatrixLabel,
	interpolateMatrixExpr,
	jobSpecHash,
	parseWorkflowPlan,
	resolveWorkflowDispatchInputs,
	stringifyWorkflowInputs,
	runsOpaqueAction,
	usesRunContext,
	type JobNeeds,
	type ParsedWorkflow,
} from "../ci-yaml.ts";
import { getCaller } from "../connect-adapter.ts";
import type { ControllerContext } from "../context.ts";
import { parseCron } from "../cron.ts";
import { ErrorCode, HotbedError, codeOf, fromUnknownError, hotbedError } from "../errors.ts";
import { GC_BUCKET_NAME } from "../gc-schedule.ts";
import {
	CIAnnotationSchema,
	CIArtifactSchema,
	CIBlobSchema,
	CIJobSchema,
	CIJobSkipSchema,
	CIMergeGroupSchema,
	CIMergeSpecSchema,
	CIMergeSpec_BundleSchema,
	CIPerfSummarySchema,
	CIRerunMode,
	CIRunDetailSchema,
	CIRunSchema,
	CIService,
	CIStepSchema,
	CIWebhookSchema,
	CIWorkflowSchema,
	CommandEstimateSchema,
	CommandState,
	CoveringCIJobSchema,
	CreateCIWebhookResponseSchema,
	CreateWorkspaceRequestSchema,
	DaemonLogLevel,
	DeleteCISkipResponseSchema,
	DeleteCIWebhookResponseSchema,
	FindCoveringCIJobsResponseSchema,
	GetCIArtifactResponseSchema,
	GetCIBlobResponseSchema,
	GetCILogResponseSchema,
	GetCIOutputResponseSchema,
	ListCIArtifactsResponseSchema,
	ListCIRunsResponseSchema,
	ListCISkipsResponseSchema,
	ListCIWebhooksResponseSchema,
	ListCIWorkflowsResponseSchema,
	PlacementSchema,
	PutCIBlobResponseSchema,
	ReportCIJobResultResponseSchema,
	RunCommandRequestSchema,
	SkipCIJobsResponseSchema,
	StopCommandRequestSchema,
	SweepCIObjectsResponseSchema,
	TtyMode,
	UnregisterCIWorkflowResponseSchema,
	UpdateCIWebhookResponseSchema,
	type CIAnnotation,
	type CIArtifact,
	type CIBlob,
	type CIJob,
	type CIJobSkip,
	type CIRun,
	type CIRunDetail,
	type CIStep,
	type CIWebhook,
	type CIWorkflow,
	type CoveringCIJob,
	type Session,
} from "../gen/hotbed/v1/hotbed_pb.ts";
import { canonicalRemote } from "../gitops.ts";
import { randomHex } from "../ids.ts";
import { configRepoOf, hostedOf, hostedProject, listedProject } from "../project-scope.ts";
import { CIMemoryQueue, DEFAULT_VM_MEMORY_ESTIMATE_BYTES } from "../placement.ts";
import { WorkspaceReleasedError, workspaceReleasedError } from "../store/index.ts";
import type {
	CIBlobRow,
	CIGithubWebhookRow,
	CIJobOverrides,
	CIJobRow,
	CIJobSkipRow,
	CIRunRow,
	CIWorkflowRow,
} from "../store/ci.ts";
import { resolveGitHubApiToken } from "./gitauth.ts";
import type { WorkspaceHelpers } from "./workspaces.ts";

// Capacity can disappear between placement and worker admission. CI cannot
// pass --queue-limit, and a busy build wave can outlast the 15m default
// (#18604). Bound that wait separately from the workflow execution timeout.
const CI_QUEUE_LIMIT_SECONDS = 60 * 60;
const CI_QUEUE_BACKSTOP_MS = (CI_QUEUE_LIMIT_SECONDS + 60) * 1000;

const RESULT_MARKER = "::hotbed-ci-result::";
const DEFAULT_TTL_MS = DEFAULT_CI_TTL_DAYS * 86_400_000;
const WORKFLOW_SLUG_RE = /^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$/;
const MAX_CONCURRENT_JOBS_PER_RUN = 16;
const MAX_CONCURRENT_SCHEDULED_JOBS_PER_RUN = 8;
// Cap concurrent scheduled CI jobs globally across all overlapping cron runs
// (e.g. Hunt + Nightly) so stacked nightly schedules cannot multiply fleet
// saturation and starve interactive sessions.
const MAX_TOTAL_CONCURRENT_SCHEDULED_CI_JOBS = 8;
const MAX_TOTAL_CONCURRENT_CI_JOBS = 32;
const MAX_LAUNCHES_PER_TICK = 12;
const MAX_SCHEDULED_LAUNCHES_PER_TICK = 2;
const LAUNCH_TIMEOUT_MS = 120_000;
const RETRY_BACKOFF_MS = 15_000;
const RETRY_BACKOFF_MAX_MS = 120_000;
/**
 * How many times a job is launched again after its workspace was released or
 * failed with a pre-execution infrastructure error before its command started,
 * before it fails as an infrastructure error.
 */
export const MAX_LOST_WORKSPACE_LAUNCHES = 3;

const WORKSPACE_FAILED_PREFIX = "its workspace failed: ";

/**
 * Reports whether a command failure reason (for a command that never started
 * executing) is a transient node/VM/storage infrastructure failure from
 * worker failWorkspaceLocked rather than a project setup-step error.
 */
export function isPreStartWorkspaceInfraFailure(reason: string): boolean {
	if (!reason.startsWith(WORKSPACE_FAILED_PREFIX)) return false;
	const detail = reason.slice(WORKSPACE_FAILED_PREFIX.length);
	return (
		detail.includes("could not start Firecracker VM") ||
		detail.includes("could not start VM") ||
		detail.includes("hotbed-guestd timed out") ||
		detail.includes("cladefs cell is wedged EBUSY") ||
		detail.includes("lost the cladefs cell") ||
		detail.includes("could not fork its base") ||
		detail.includes("could not fork") ||
		detail.includes("interrupted by a worker restart")
	);
}
/** The longest a CI job's session ID is (its random suffix included). */
const JOB_SESSION_ID_MAX = 32;
const OUTPUT_EOF_GRACE_MS = 30_000;
const VALID_WEBHOOK_REPORT_MODES = new Set(["auto", "status", "check_run", "none"]);
const MAX_PER_JOB_GITHUB_STATUSES = 30;
const ZERO_SHA = "0000000000000000000000000000000000000000";
const FULL_SHA_RE = /^[0-9a-f]{40}$/i;
const MAX_LOCAL_GIT_BUNDLE_BYTES = 16 * 1024 * 1024;
const GIT_BUNDLE_ARTIFACT_NAME = "__git_bundle__";
// Minimum memory estimate after a recent VM SIGKILL/OOM kill so retries route
// away from small-RAM nodes (e.g. 8 GiB ubu2) onto larger hosts.
const OOM_ESCALATED_CI_VM_MEMORY_FLOOR_BYTES = 10n * 1024n * 1024n * 1024n;
// Hard ceiling on automatic CI VM memory estimates (both normal history and
// OOM escalation) so runaway history can never monopolize a 40+ GiB node or
// deadlock placement (board #17444). Explicit overrides (--vm-mem) bypass this.
const AUTO_CI_VM_MEMORY_CAP_BYTES = 24n * 1024n * 1024n * 1024n;
// Never let an automatic CI memory estimate exceed 85% of the largest
// compatible node's usable RAM: requesting 100% makes a job permanently
// unplaceable whenever anything on that node holds >0 B (board #17444).
const MAX_AUTO_CI_VM_MEMORY_FRACTION_NUM = 85n;
const MAX_AUTO_CI_VM_MEMORY_FRACTION_DEN = 100n;
const CI_MEMORY_HISTORY_LIMIT = 5;
const VM_OOM_KILL_RE = /\b(SIGKILL|OOM|oom-kill|out of memory)\b/i;

// Bounds on persisted and returned CI job diagnostics so noisy runs (e.g.
// thousands of ::error:: lines or 188 KiB step summaries across a matrix)
// never bloat ControllerDO SQLite or push GetCIRun past ConnectRPC's 4 MiB
// default message limit.
export const MAX_JOB_ANNOTATIONS = 50;
export const MAX_RUN_DETAIL_ANNOTATIONS = 200;
export const MAX_ANNOTATION_MESSAGE_BYTES = 2 * 1024;
export const MAX_ANNOTATION_TITLE_BYTES = 256;
export const MAX_ANNOTATION_FILE_BYTES = 512;
export const MAX_JOB_SUMMARY_BYTES = 32 * 1024;
export const MAX_RUN_DETAIL_TOTAL_SUMMARY_BYTES = 256 * 1024;
export const MAX_JOB_ERROR_MSG_BYTES = 4 * 1024;

const ciDiagEncoder = new TextEncoder();
const ciDiagDecoder = new TextDecoder();
const RESULT_MARKER_BYTES = ciDiagEncoder.encode(RESULT_MARKER);
const EMPTY_BYTES = new Uint8Array(0);
const NEWLINE_BYTE = new Uint8Array([0x0a]);
// Page size for streaming CommandDO output into R2 gzip archival so archiving a
// 20-32 MiB CI log keeps ControllerDO peak memory ~4-6 MiB instead of >200 MiB.
export const CI_LOG_ARCHIVE_PAGE_BYTES = 2 * 1024 * 1024;
const CI_LOG_CARRY_FLUSH_BYTES = 256 * 1024;

function decodeBase64Utf8(b64: string): string {
	const bin = atob(b64.trim());
	const bytes = new Uint8Array(bin.length);
	for (let i = 0; i < bin.length; i++) {
		bytes[i] = bin.charCodeAt(i);
	}
	return ciDiagDecoder.decode(bytes);
}

function findMarkerBytes(buf: Uint8Array, from = 0): number {
	const mLen = RESULT_MARKER_BYTES.byteLength;
	const firstByte = RESULT_MARKER_BYTES[0]!;
	const limit = buf.byteLength - mLen;
	let pos = from;
	while (pos <= limit) {
		const idx = buf.indexOf(firstByte, pos);
		if (idx < 0 || idx > limit) return -1;
		let match = true;
		for (let i = 1; i < mLen; i++) {
			if (buf[idx + i] !== RESULT_MARKER_BYTES[i]) {
				match = false;
				break;
			}
		}
		if (match) return idx;
		pos = idx + 1;
	}
	return -1;
}

function concatBytes(a: Uint8Array, b: Uint8Array): Uint8Array {
	if (a.byteLength === 0) return b;
	if (b.byteLength === 0) return a;
	const out = new Uint8Array(a.byteLength + b.byteLength);
	out.set(a, 0);
	out.set(b, a.byteLength);
	return out;
}

function tryParseMarkerLine(line: Uint8Array): {
	matched: boolean;
	envelope: ExecResultEnvelope | null;
} {
	const idx = findMarkerBytes(line);
	if (idx < 0) return { matched: false, envelope: null };
	const b64 = ciDiagDecoder.decode(line.subarray(idx + RESULT_MARKER_BYTES.byteLength)).trim();
	try {
		return {
			matched: true,
			envelope: JSON.parse(decodeBase64Utf8(b64)) as ExecResultEnvelope,
		};
	} catch {
		// Malformed marker line is still stripped from the archived log.
		return { matched: true, envelope: null };
	}
}

/**
 * Streams raw CI command log chunks directly into a gzip CompressionStream while
 * stripping and parsing `::hotbed-ci-result::` marker lines at the byte level.
 * Avoids concatenating multi-MiB logs into a full Uint8Array + UTF-16 string +
 * `.split("\n")` array inside ControllerDO's 128 MiB Workers isolate.
 */
export async function extractCIResultAndStreamGzip(
	chunks: AsyncIterable<Uint8Array>,
	compress: boolean,
): Promise<{
	envelope: ExecResultEnvelope | null;
	bytesRaw: number;
	compressed: Uint8Array | null;
}> {
	let writer: WritableStreamDefaultWriter<Uint8Array> | null = null;
	let compressedPromise: Promise<ArrayBuffer> | null = null;
	if (compress) {
		const cs = new CompressionStream("gzip");
		writer = cs.writable.getWriter();
		compressedPromise = new Response(cs.readable).arrayBuffer();
	}

	let envelope: ExecResultEnvelope | null = null;
	let bytesRaw = 0;
	let carry: Uint8Array = EMPTY_BYTES;
	const overlapTail = RESULT_MARKER_BYTES.byteLength - 1;

	const emitRaw = async (data: Uint8Array): Promise<void> => {
		if (data.byteLength === 0) return;
		bytesRaw += data.byteLength;
		if (writer) await writer.write(data);
	};

	try {
		for await (const chunk of chunks) {
			if (chunk.byteLength === 0) continue;
			const firstNl = chunk.indexOf(0x0a);
			if (firstNl < 0) {
				carry = concatBytes(carry, chunk);
				if (carry.byteLength > CI_LOG_CARRY_FLUSH_BYTES && findMarkerBytes(carry) < 0) {
					const flushLen = carry.byteLength - overlapTail;
					await emitRaw(carry.subarray(0, flushLen));
					carry = carry.slice(flushLen);
				}
				continue;
			}

			// 1. Complete the carried line up to firstNl.
			const firstLine =
				carry.byteLength > 0
					? concatBytes(carry, chunk.subarray(0, firstNl))
					: chunk.subarray(0, firstNl);
			carry = EMPTY_BYTES;
			const firstMatch = tryParseMarkerLine(firstLine);
			if (firstMatch.matched) {
				if (firstMatch.envelope) envelope = firstMatch.envelope;
			} else {
				await emitRaw(firstLine);
				await emitRaw(NEWLINE_BYTE);
			}

			// 2. Process all complete lines in (firstNl, lastNl] via zero-copy fast path.
			const lastNl = chunk.lastIndexOf(0x0a);
			if (lastNl > firstNl) {
				const mid = chunk.subarray(firstNl + 1, lastNl + 1);
				let pos = 0;
				while (pos < mid.byteLength) {
					const hit = findMarkerBytes(mid, pos);
					if (hit < 0) {
						await emitRaw(pos === 0 ? mid : mid.subarray(pos));
						break;
					}
					const prevNl = hit > pos ? mid.lastIndexOf(0x0a, hit - 1) : -1;
					const lineStart = prevNl >= pos ? prevNl + 1 : pos;
					const lineEnd = mid.indexOf(0x0a, hit);
					if (lineStart > pos) {
						await emitRaw(mid.subarray(pos, lineStart));
					}
					const m = tryParseMarkerLine(mid.subarray(lineStart, lineEnd));
					if (m.envelope) envelope = m.envelope;
					pos = lineEnd + 1;
				}
			}

			// 3. Copy only the tiny trailing partial line so this page buffer can be GC'd.
			const tailStart = lastNl + 1;
			if (tailStart < chunk.byteLength) {
				carry = chunk.slice(tailStart);
			}
		}

		// Flush any trailing unterminated line at EOF.
		if (carry.byteLength > 0) {
			const tailMatch = tryParseMarkerLine(carry);
			if (tailMatch.matched) {
				if (tailMatch.envelope) envelope = tailMatch.envelope;
			} else {
				await emitRaw(carry);
			}
		}

		if (writer && compressedPromise) {
			await writer.close();
			const compressed = new Uint8Array(await compressedPromise);
			return { envelope, bytesRaw, compressed };
		}
		return { envelope, bytesRaw, compressed: null };
	} catch (err) {
		if (writer) {
			await writer.abort(err).catch(() => {});
		}
		if (compressedPromise) {
			await compressedPromise.catch(() => {});
		}
		throw err;
	}
}

export function truncateUtf8Text(text: string, maxBytes: number, suffix = ""): string {
	if (!text || maxBytes <= 0) return "";
	// Fast path: UTF-8 encodes each UTF-16 code unit in at most 3 bytes.
	if (text.length * 3 <= maxBytes) return text;
	const raw = ciDiagEncoder.encode(text);
	if (raw.byteLength <= maxBytes) return text;
	const suffixBytes = suffix ? ciDiagEncoder.encode(suffix) : new Uint8Array(0);
	if (suffixBytes.byteLength >= maxBytes) {
		const keep = utf8SafePageLength(suffixBytes, maxBytes, false);
		return ciDiagDecoder.decode(suffixBytes.subarray(0, keep));
	}
	const keep = utf8SafePageLength(raw, maxBytes - suffixBytes.byteLength, false);
	return `${ciDiagDecoder.decode(raw.subarray(0, keep))}${suffix}`;
}

export function boundJobSummary(summary: string, maxBytes = MAX_JOB_SUMMARY_BYTES): string {
	if (!summary || maxBytes <= 0) return "";
	if (summary.length * 3 <= maxBytes) return summary;
	const raw = ciDiagEncoder.encode(summary);
	if (raw.byteLength <= maxBytes) return summary;
	const suffix = `\n\n… (summary truncated from ${raw.byteLength} B to ${maxBytes} B; inspect the job log for full output)`;
	return truncateUtf8Text(summary, maxBytes, suffix);
}

export function boundJobErrorMsg(msg: string): string {
	return truncateUtf8Text(msg, MAX_JOB_ERROR_MSG_BYTES, "… (truncated)");
}

function boundStoredAnnotation(a: StoredAnnotation): StoredAnnotation {
	return {
		level: a.level ?? "notice",
		title: truncateUtf8Text(a.title ?? "", MAX_ANNOTATION_TITLE_BYTES, "…"),
		message: truncateUtf8Text(a.message ?? "", MAX_ANNOTATION_MESSAGE_BYTES, "… (truncated)"),
		file: truncateUtf8Text(a.file ?? "", MAX_ANNOTATION_FILE_BYTES, "…"),
		line: Number(a.line ?? 0),
		col: Number(a.col ?? 0),
	};
}

export function boundJobAnnotations(
	raw: readonly StoredAnnotation[],
	maxCount = MAX_JOB_ANNOTATIONS,
): StoredAnnotation[] {
	if (raw.length === 0) return [];
	const limit = Math.max(0, maxCount);
	const out: StoredAnnotation[] = [];
	const keep = Math.min(raw.length, limit);
	for (let i = 0; i < keep; i++) {
		out.push(boundStoredAnnotation(raw[i]!));
	}
	if (raw.length > limit) {
		out.push({
			level: "notice",
			title: "annotations truncated",
			message: `${raw.length - limit} additional annotations omitted (limit ${limit} per job); inspect the job log for full output`,
			file: "",
			line: 0,
			col: 0,
		});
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

export function collectRunDetailAnnotations(
	jobs: readonly { id: string; annotationsJson: string }[],
	maxTotal = MAX_RUN_DETAIL_ANNOTATIONS,
): CIAnnotation[] {
	const parsed: Array<{ jobId: string; anns: StoredAnnotation[] }> = [];
	let totalRaw = 0;
	for (const j of jobs) {
		const rawAnns = parseJsonObject<StoredAnnotation[]>(j.annotationsJson, []);
		if (rawAnns.length === 0) continue;
		parsed.push({ jobId: j.id, anns: rawAnns });
		totalRaw += rawAnns.length;
	}
	if (parsed.length === 0) return [];

	const quotas = new Map<string, number>();
	if (totalRaw <= maxTotal) {
		for (const p of parsed) quotas.set(p.jobId, p.anns.length);
	} else {
		// Fair water-filling quota so a single noisy job cannot starve other jobs'
		// annotations in GetCIRun while guaranteeing total <= maxTotal.
		const byLen = [...parsed].sort((a, b) => a.anns.length - b.anns.length);
		let remBudget = Math.max(0, maxTotal);
		for (let i = 0; i < byLen.length; i++) {
			const entry = byLen[i]!;
			const remJobs = byLen.length - i;
			const share = remBudget === 0 ? 0 : Math.max(1, Math.floor(remBudget / remJobs));
			const take = Math.min(entry.anns.length, Math.min(remBudget, share));
			quotas.set(entry.jobId, take);
			remBudget -= take;
		}
	}

	const annotations: CIAnnotation[] = [];
	let omitted = 0;
	let omittedJobs = 0;
	for (const p of parsed) {
		const take = quotas.get(p.jobId) ?? 0;
		for (let i = 0; i < take; i++) {
			const b = boundStoredAnnotation(p.anns[i]!);
			annotations.push(
				create(CIAnnotationSchema, {
					jobId: p.jobId,
					level: b.level ?? "notice",
					title: b.title ?? "",
					message: b.message ?? "",
					file: b.file ?? "",
					line: Number(b.line ?? 0),
					col: Number(b.col ?? 0),
				}),
			);
		}
		if (p.anns.length > take) {
			omitted += p.anns.length - take;
			omittedJobs++;
		}
	}
	if (omitted > 0) {
		annotations.push(
			create(CIAnnotationSchema, {
				jobId: "",
				level: "notice",
				title: "annotations truncated",
				message: `${omitted} additional annotations omitted across ${omittedJobs} job(s) (limit ${maxTotal} per run); inspect individual job logs for full output`,
				file: "",
				line: 0,
				col: 0,
			}),
		);
	}
	return annotations;
}

export function boundRunDetailSummaries(
	jobs: readonly { id: string; summary: string }[],
	maxTotalBytes = MAX_RUN_DETAIL_TOTAL_SUMMARY_BYTES,
	maxPerJobBytes = MAX_JOB_SUMMARY_BYTES,
): Map<string, string> {
	const out = new Map<string, string>();
	const entries: Array<{ id: string; summary: string; bytes: number }> = [];
	for (const j of jobs) {
		if (!j.summary) continue;
		entries.push({
			id: j.id,
			summary: j.summary,
			bytes: ciDiagEncoder.encode(j.summary).byteLength,
		});
	}
	if (entries.length === 0) return out;
	entries.sort((a, b) => a.bytes - b.bytes);
	let remBudget = Math.max(0, maxTotalBytes);
	for (let i = 0; i < entries.length; i++) {
		const entry = entries[i]!;
		const remJobs = entries.length - i;
		const cap = Math.min(maxPerJobBytes, Math.floor(remBudget / remJobs));
		if (cap <= 0) {
			out.set(entry.id, "");
			continue;
		}
		if (entry.bytes <= cap) {
			out.set(entry.id, entry.summary);
			remBudget -= entry.bytes;
		} else {
			const bounded = boundJobSummary(entry.summary, cap);
			out.set(entry.id, bounded);
			remBudget = Math.max(0, remBudget - ciDiagEncoder.encode(bounded).byteLength);
		}
	}
	return out;
}

export interface GitHubWebhookDeliveryInput {
	event: string;
	deliveryId: string;
	signature256: string;
	body: string;
	origin?: string;
}

export interface GitHubWebhookDeliveryResult {
	status: number;
	bodyJson: string;
	triggeredRuns?: number;
}

export interface CIRunner {
	openHead(f: import("../store/d7-events.ts").FailureRef): Promise<boolean>;
	tickCI(): Promise<void>;
	resumeStatusReports(): void;
	settleCI(): Promise<void>;
	onSessionPriorityChanged(sessionId: string, priority: number): void;
	hasActiveWork(): boolean;
	handleGitHubWebhook(
		webhookId: string,
		delivery: GitHubWebhookDeliveryInput,
	): Promise<GitHubWebhookDeliveryResult>;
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

/** The job a launch was for is no longer queued as it was. If it is queued still, it launches again. */
class LaunchSuperseded extends Error {
	constructor(reason: string) {
		super(`CI job is no longer queued (${reason})`);
	}
}

/** A large output that storage holds no more, or never could give back. */
class LostOutput extends HotbedError {
	constructor(name: string, why: string) {
		super(ErrorCode.NotFound, `CI output "${name}" is lost: ${why}`);
	}
}

/** Storage did not answer. It may the next time. */
class StorageUnavailable extends Error {}

interface ExecResultEnvelope {
	merge_conflict?: JsonValue;
	run_id?: string;
	job_id?: string;
	attempt?: number;
	conclusion?: string;
	sha?: string;
	outputs?: Record<string, string>;
	/** Whether an action read the run's context. Absent from a runner that does not say. */
	reads_run?: boolean;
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
	emulate?: "arm64";
	os: string;
	arch: string;
	runtime: string;
	baseImage: string;
}

// Default vCPU cap for scheduled or multi-job concurrent CI VMs when neither
// HOTBED_VM_CPUS nor --vm-cpus is set (mirrors worker defaultFreshenMaxVCPUs).
// Prevents each shard of a matrix (e.g. 20-shard madsim-soak) from booting a
// 48-vCPU VM on a 48-CPU host and spawning 48*N workers (#20846).
export const DEFAULT_SHARED_CI_VM_CPUS = 16;

// Only literal job env is available before placement. A rerun can replace
// the request, including for a run whose original value was invalid.
export function jobVMCpus(env: unknown, runtime: string): number | undefined {
	if (!env || typeof env !== "object" || !Object.hasOwn(env, "HOTBED_VM_CPUS")) return;
	const value = (env as Record<string, unknown>).HOTBED_VM_CPUS;
	if (runtime === "host")
		throw hotbedError(ErrorCode.InvalidArgs, "HOTBED_VM_CPUS requires a VM runner");
	const raw =
		typeof value === "number" && Number.isInteger(value)
			? String(value)
			: typeof value === "string"
				? value.trim()
				: "";
	if (!/^[1-9][0-9]*$/.test(raw))
		throw hotbedError(
			ErrorCode.InvalidArgs,
			"HOTBED_VM_CPUS must be a positive whole number of vCPUs, e.g. 8 or 16",
		);
	const cpus = Number(raw);
	if (!Number.isSafeInteger(cpus) || cpus > 256)
		throw hotbedError(ErrorCode.InvalidArgs, "HOTBED_VM_CPUS must be at most 256");
	return cpus;
}

/**
 * Returns the automatic default vCPU cap for a CI VM job when the caller did
 * not explicitly set HOTBED_VM_CPUS or --vm-cpus (#20846). Solo PR/push jobs
 * return 0 (unbounded, full host CPUs); scheduled runs and multi-job/matrix
 * fan-outs on the same architecture return DEFAULT_SHARED_CI_VM_CPUS so shards
 * share high-core hosts cleanly without 48*N oversubscription.
 */
export function defaultCIVMCpusCap(
	run: Pick<CIRunRow, "event">,
	job: Pick<CIJobRow, "jobKey" | "layer">,
	allJobs: readonly Pick<
		CIJobRow,
		"jobKey" | "layer" | "runsOn" | "overridesJson" | "status" | "conclusion"
	>[],
	runtime: string,
	targetArch: string,
): number {
	if (runtime !== "vm") return 0;
	if (run.event === "schedule") return DEFAULT_SHARED_CI_VM_CPUS;
	let sameKey = 0;
	let sameLayer = 0;
	for (const other of allJobs) {
		if (other.status === "completed" && other.conclusion === "skipped") continue;
		const otherInferred = placementFromRunsOn(other.runsOn);
		const otherOverrides = parseJsonObject<CIJobOverrides>(other.overridesJson, {});
		const otherRt =
			otherOverrides.vmCpus || otherOverrides.vmMemoryBytes ? "vm" : otherInferred.runtime;
		if (otherRt !== "vm") continue;
		const otherArch = otherOverrides.arch || otherInferred.arch;
		if (otherArch !== targetArch) continue;
		if (other.jobKey === job.jobKey) sameKey++;
		if (other.layer === job.layer) sameLayer++;
		if (sameKey >= 2 || sameLayer >= 2) return DEFAULT_SHARED_CI_VM_CPUS;
	}
	return 0;
}

// Only literal job env is available before placement. A rerun can replace
// the request, including for a run whose original value was invalid.
export function jobVMMemoryBytes(env: unknown, runtime: string): number | undefined {
	if (!env || typeof env !== "object" || !Object.hasOwn(env, "HOTBED_VM_MEMORY")) return;
	const value = (env as Record<string, unknown>).HOTBED_VM_MEMORY;
	if (runtime === "host")
		throw hotbedError(ErrorCode.InvalidArgs, "HOTBED_VM_MEMORY requires a VM runner");
	const match = typeof value === "string" && /^([1-9][0-9]*)([MG])$/i.exec(value.trim());
	if (!match)
		throw hotbedError(
			ErrorCode.InvalidArgs,
			"HOTBED_VM_MEMORY must be a positive whole number of MiB or GiB, e.g. 512M or 56G",
		);
	const bytes = Number(match[1]) * (match[2]!.toUpperCase() === "G" ? 2 ** 30 : 2 ** 20);
	if (bytes < 512 * 2 ** 20)
		throw hotbedError(ErrorCode.InvalidArgs, "HOTBED_VM_MEMORY must be at least 512M");
	if (!Number.isSafeInteger(bytes))
		throw hotbedError(ErrorCode.InvalidArgs, "HOTBED_VM_MEMORY is too large");
	return bytes;
}

/**
 * Maps a GitHub Actions `runs-on` label (or comma-joined label list) to Hotbed
 * workspace placement + optional runner base image preset.
 * - `macos*` / `darwin*` -> native macOS host runtime on darwin nodes (never a Linux VM)
 * - `ubuntu-24.04*` / `ubuntu-latest` -> Linux VM booted from the Ubuntu 24.04 runner base image
 */
export function placementFromRunsOn(runsOn: string): RunsOnPlacement {
	const low = runsOn.toLowerCase();
	// Placement always describes hardware. Only this explicit runner label
	// opts into emulation, including when native ARM nodes are unavailable.
	if (low.split(",").some((label) => label.trim() === "hotbed-emulated-arm64")) {
		return { os: "linux", arch: "amd64", runtime: "vm", baseImage: "", emulate: "arm64" };
	}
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
	if (low.includes("hotbed-falsim")) {
		return {
			os: "linux",
			arch: isArm ? "arm64" : "amd64",
			runtime: "vm",
			baseImage: "",
		};
	}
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

export function matchesCIJobSelector(
	selector: string,
	job: { id?: string; jobKey: string; name: string },
	placeholder = false,
): boolean {
	const sel = selector.trim();
	if (!sel) return false;
	if (job.id && sel === job.id) return true;
	const low = sel.toLowerCase();
	const keyLow = job.jobKey.toLowerCase();
	const nameLow = placeholder ? "" : job.name.toLowerCase();
	if (low === keyLow || (!placeholder && low === nameLow)) return true;
	if (!sel.includes("*") && !sel.includes("?")) return false;
	let re = "^";
	for (let i = 0; i < low.length; i++) {
		const ch = low[i];
		if (ch === "*") re += ".*";
		else if (ch === "?") re += ".";
		else if ("\\^$.|+()[]{}".includes(ch)) re += `\\${ch}`;
		else re += ch;
	}
	re += "$";
	const rx = new RegExp(re);
	return rx.test(keyLow) || (!placeholder && rx.test(nameLow));
}

/**
 * A new session ID for one launch of a CI job: the run's ID and the job's
 * key, cut to fit, and a random suffix that is never cut, so every launch
 * of every job has a session (and so workspaces) of its own. (Cutting the
 * whole ID once dropped the suffix of long keys: a relaunch collided with
 * the session its first launch had ended, fell back to the run's session,
 * and a sibling job's --fresh placement there released its workspace.)
 */
export function jobSessionId(runId: string, jobKey: string, suffix = randomHex(3)): string {
	const head = `${runId}-${jobKey}`
		.toLowerCase()
		.replace(/[^a-z0-9-]+/g, "-")
		.replace(/-+/g, "-")
		.replace(/^-/, "")
		.slice(0, JOB_SESSION_ID_MAX - suffix.length - 1)
		.replace(/-+$/, "");
	return `${head}-${suffix}`;
}

export function createCIService(
	ctrl: ControllerContext,
	ws: WorkspaceHelpers,
	gcBucket?: R2Bucket,
	artifactSecret = "",
): { impl: ServiceImpl<typeof CIService>; runner: CIRunner } {
	const launching = new Map<string, number>(); // jobId -> startedAtMs while launching a workspace/command
	const launchingAbort = new Map<string, AbortController>(); // jobId -> abort signal for in-flight launchJob
	const retryAfter = new Map<string, number>(); // jobId -> earliest retry timestamp after NodesBusy/timeout
	const resolvedMaxParallel = new Map<string, number>(); // `${runId}/${jobKey}` -> evaluated expression strategy.max-parallel
	const GITHUB_CI_DEDUP_CACHE_TTL_MS = 10_000;
	const GITHUB_ACTIONS_DEDUP_SKIP_BY = "github-actions";
	const githubCIStateCache = new Map<string, { fetchedAt: number; state: GitHubCommitCIState }>();

	function githubCIStateCacheKey(githubRepo: string, sha: string): string {
		return `${githubRepo.trim().toLowerCase()}@${sha.trim().toLowerCase()}`;
	}

	function shouldDedupWithGitHub(run: CIRunRow, job?: CIJobRow): boolean {
		return Boolean(
			run.webhookId && run.githubRepo && run.sha && !run.fresh && (!job || job.attempt === 1),
		);
	}

	function markJobDedupSkipped(job: CIJobRow, reason: string, nowMs: number): void {
		forgetRetries(job.id);
		const startedAt = job.startedAt > 0 ? job.startedAt : nowMs;
		ctrl.store.ci.updateJob(job.id, {
			status: "completed",
			conclusion: "skipped",
			workspaceId: "",
			commandId: "",
			nodeId: "",
			mergeGroup: "",
			reusable: 0,
			skippedBy: GITHUB_ACTIONS_DEDUP_SKIP_BY,
			skipReason: reason,
			summary: reason,
			startedAt,
			endedAt: nowMs,
			durationMs: Math.max(0, nowMs - startedAt),
		});
	}

	/**
	 * Synchronously marks a queued, launching, or running attempt-1 job as skipped
	 * because GitHub Actions is already covering it, aborts any in-flight placement,
	 * and stops/releases any already-launched command/workspace in waitUntil.
	 */
	function dedupSkipActiveJob(run: CIRunRow, job: CIJobRow, reason: string, nowMs: number): void {
		if (job.mergeGroup) {
			const group = mergeGroup(job);
			const others = currentMembers(ctrl.store.ci, job).filter((m) => m.id !== job.id);
			if (others.length > 0 && group) {
				const leader = ctrl.store.ci.getJob(group.members[0].jobId);
				if (group.members[0].jobId === job.id || leader.status === "queued") {
					splitChecks(ctrl.store.ci, others, `merge group member ${job.id} deduplicated`);
				}
			}
		}
		const prevStatus = job.status;
		const prevCommandId = job.commandId;
		const prevWorkspaceId = job.workspaceId;
		launchingAbort.get(job.id)?.abort();
		markJobDedupSkipped(job, reason, nowMs);
		if ((prevStatus === "running" && prevCommandId) || prevWorkspaceId) {
			ctrl.waitUntil(
				(async () => {
					if (prevStatus === "running" && prevCommandId) {
						try {
							await ws.stopCommandInternal(
								create(StopCommandRequestSchema, {
									id: prevCommandId,
									internal: true,
									reason: `CI job skipped: ${reason}`,
								}),
							);
						} catch {
							// best effort
						}
					}
					if (prevWorkspaceId) {
						try {
							const wsRow = ctrl.store.workspaces.get(prevWorkspaceId);
							await ctrl.releaseWorkspace(prevWorkspaceId, `CI job ${job.id} skipped: ${reason}`);
							if (wsRow.session && wsRow.session !== run.sessionId) {
								await ctrl.endSession(wsRow.session, `CI job skipped: ${reason}`);
							}
						} catch {
							// best effort
						}
					}
				})(),
			);
		}
	}

	async function getGitHubCommitCIStateForWebhook(
		webhook: CIGithubWebhookRow,
		sha: string,
		opts?: { forceRefresh?: boolean },
	): Promise<GitHubCommitCIState | null> {
		if (!sha || !webhook.githubRepo) return null;
		const parsed = parseGitHubOwnerRepo(webhook.githubRepo, webhook.githubHost || "github.com");
		if (!parsed) return null;
		const key = githubCIStateCacheKey(webhook.githubRepo, sha);
		const nowMs = ctrl.now();
		if (!opts?.forceRefresh) {
			const cached = githubCIStateCache.get(key);
			if (cached && nowMs - cached.fetchedAt < GITHUB_CI_DEDUP_CACHE_TTL_MS) {
				return cached.state;
			}
		}
		try {
			const auth = await resolveWebhookApiAuth(webhook, { preferApp: true });
			if (!auth) return null;
			const state = await fetchGitHubCommitCIState({
				apiBase: auth.apiBase,
				token: auth.token,
				owner: parsed.owner,
				repo: parsed.repo,
				sha,
			});
			// Only cache non-empty GitHub CI state: right after a push/PR webhook,
			// GitHub Actions takes ~1-3s to materialize its workflow_run/check_runs,
			// so caching an empty probe for 10s would mask newly-created runs.
			if (state && (state.workflowRuns.length > 0 || state.checkRuns.length > 0)) {
				if (githubCIStateCache.size >= 200) {
					const oldest = githubCIStateCache.keys().next().value;
					if (oldest) githubCIStateCache.delete(oldest);
				}
				githubCIStateCache.set(key, { fetchedAt: nowMs, state });
			}
			return state;
		} catch {
			return null;
		}
	}
	const sessionPriority = (sessionId: string): number =>
		sessionId ? (ctrl.capacityWaiters?.priorityOf(sessionId) ?? 0) : 0;
	const runPriority = (run: Pick<CIRunRow, "event" | "requestedSessionId">): number =>
		run.event === "schedule" ? 0 : sessionPriority(run.requestedSessionId);
	const memoryQueue = new CIMemoryQueue(sessionPriority);
	const retryCount = new Map<string, number>(); // jobId -> consecutive retryable launch failures
	const lostCount = new Map<string, number>(); // jobId -> launches whose workspace was released under them
	// Resolved GitHub App installation tokens cached by webhookId (never caches in-flight Promises).
	const appTokenCache = new Map<string, { token: string; expiresAtMs: number }>();
	const TICK_STALE_MS = 60_000;
	const LAUNCHING_STALE_MS = LAUNCH_TIMEOUT_MS + 30_000;
	let tickStartedAt = 0;
	let settleStartedAt = 0;

	/** Forgets job's launch backoff once a launch succeeds; keeps lostCount until the job settles. */
	function forgetLaunchBackoff(jobId: string): void {
		retryAfter.delete(jobId);
		retryCount.delete(jobId);
		memoryQueue.forget(jobId);
		ctrl.capacityWaiters?.delete(jobId);
	}

	/** Forgets job's launch retries and relaunch budget once it completes, skips, or reruns. */
	function forgetRetries(jobId: string): void {
		forgetLaunchBackoff(jobId);
		lostCount.delete(jobId);
	}

	function pruneStaleLaunching(nowMs: number): void {
		for (const [jobId, startedAt] of launching) {
			if (nowMs - startedAt >= LAUNCHING_STALE_MS) {
				launching.delete(jobId);
				launchingAbort.get(jobId)?.abort();
				launchingAbort.delete(jobId);
				ctrl.store.daemonLogs.log(
					DaemonLogLevel.WARN,
					"expired stale CI launching guard",
					{ jobId, ageMs: nowMs - startedAt },
					nowMs,
				);
			}
		}
	}

	function formatDurationShort(ms: number): string {
		if (!ms || ms <= 0) return "";
		const secs = Math.max(1, Math.round(ms / 1000));
		if (secs < 60) return `${secs}s`;
		const mins = Math.floor(secs / 60);
		const rem = secs % 60;
		return rem > 0 ? `${mins}m ${rem}s` : `${mins}m`;
	}

	function webhookPublicUrl(webhookId: string, originOverride = ""): string {
		const origin = (originOverride || ctrl.store.meta.get("public_origin") || "").replace(
			/\/+$/,
			"",
		);
		const orgSeg = ctrl.orgId.trim() || "default";
		const path = `/webhooks/github/${encodeURIComponent(orgSeg)}/${encodeURIComponent(webhookId)}`;
		return origin ? `${origin}${path}` : path;
	}

	function validateReportMode(raw: string): string {
		const mode = raw.trim().toLowerCase() || "auto";
		if (!VALID_WEBHOOK_REPORT_MODES.has(mode)) {
			throw hotbedError(
				ErrorCode.InvalidArgs,
				`report_mode "${raw}" must be one of: auto, status, check_run, none`,
			);
		}
		return mode;
	}

	function usesCheckRuns(webhook: CIGithubWebhookRow) {
		return (
			webhook.reportMode === "check_run" ||
			((!webhook.reportMode || webhook.reportMode === "auto") &&
				Boolean(webhook.appId && webhook.appInstallationId && webhook.appPrivateKeyPem))
		);
	}

	async function resolveWebhookApiAuth(
		webhook: CIGithubWebhookRow,
		opts?: { preferApp?: boolean },
	): Promise<{ mode: "check_run" | "status"; token: string; apiBase: string } | null> {
		const mode = webhook.reportMode || "auto";
		if (mode === "none" && !opts?.preferApp) return null;
		const parsed = parseGitHubOwnerRepo(webhook.githubRepo, webhook.githubHost || "github.com");
		if (!parsed) return null;
		const hasApp = Boolean(webhook.appId && webhook.appInstallationId && webhook.appPrivateKeyPem);
		const useApp = usesCheckRuns(webhook) || (opts?.preferApp && hasApp);
		if (useApp) {
			if (!hasApp) {
				throw new Error(
					`webhook ${webhook.id} uses report_mode=check_run but is missing app_id, app_installation_id, or app_private_key_pem`,
				);
			}
			const apiBase = githubApiBaseForHost(webhook.githubHost || parsed.host);
			const nowMs = ctrl.now();
			const cached = appTokenCache.get(webhook.id);
			if (cached && cached.expiresAtMs > nowMs + 120_000) {
				return { mode: "check_run", token: cached.token, apiBase };
			}
			const minted = await getGitHubAppInstallationToken({
				apiBase,
				appId: webhook.appId,
				installationId: webhook.appInstallationId,
				privateKeyPem: webhook.appPrivateKeyPem,
			});
			appTokenCache.set(webhook.id, minted);
			return { mode: "check_run", token: minted.token, apiBase };
		}
		if (mode === "none") return null;
		const cred = await resolveGitHubApiToken(
			ctrl,
			webhook.githubHost || parsed.host,
			parsed.owner,
			parsed.repo,
		);
		return { mode: "status", token: cred.token, apiBase: cred.apiBase };
	}

	function describeJobForGitHub(job: CIJobRow): {
		status: "queued" | "in_progress" | "completed";
		conclusion?: "success" | "failure" | "cancelled" | "skipped";
		commitState: "pending" | "success" | "failure" | "error";
		title: string;
		description: string;
	} {
		if (job.status === "completed") {
			const dur = formatDurationShort(job.durationMs);
			const durSuffix =
				(dur ? ` in ${dur}` : "") +
				(job.mergeGroup ? ` on merge ${mergeGroup(job)?.testedSha.slice(0, 8)}` : "");
			if (job.conclusion === "success") {
				if (job.reusedFromRunId) {
					return {
						status: "completed",
						conclusion: "success",
						commitState: "success",
						title: `Passed (reused from ${job.reusedFromRunId})`,
						description: `Passed (reused from ${job.reusedFromRunId})`,
					};
				}
				return {
					status: "completed",
					conclusion: "success",
					commitState: "success",
					title: `Passed${durSuffix}`,
					description: `Passed${durSuffix}`,
				};
			}
			if (job.conclusion === "skipped") {
				const title = job.skipReason ? `Skipped: ${job.skipReason}`.slice(0, 140) : "Skipped";
				return {
					status: "completed",
					conclusion: "skipped",
					commitState: "success",
					title,
					description: title,
				};
			}
			if (job.conclusion === "cancelled") {
				return {
					status: "completed",
					conclusion: "cancelled",
					commitState: "error",
					title: `Cancelled${durSuffix}`,
					description: `Cancelled${durSuffix}`,
				};
			}
			const errPart = job.errorMsg ? `: ${job.errorMsg}` : "";
			return {
				status: "completed",
				conclusion: "failure",
				commitState: "failure",
				title: `Failed${durSuffix}`,
				description: `Failed${durSuffix}${errPart}`.slice(0, 140),
			};
		}
		if (job.status === "running") {
			const where = job.nodeId ? ` on ${job.nodeId}` : "";
			return {
				status: "in_progress",
				commitState: "pending",
				title: `Running${where}`,
				description: `Running${where}`,
			};
		}
		return {
			status: "queued",
			commitState: "pending",
			title: "Queued on Hotbed",
			description: "Queued on Hotbed",
		};
	}

	function isUnexpandedDynamicMatrixPlaceholder(
		plan: ParsedWorkflow | null,
		runId: string,
		job: CIJobRow,
	): boolean {
		if (job.id !== `${runId}/${job.jobKey}` || job.matrixJson !== "{}") {
			return false;
		}
		if (plan?.jobs.get(job.jobKey)?.hasDynamicMatrix) {
			return true;
		}
		return /\$\{\{\s*(?:matrix|strategy)\./.test(job.name);
	}

	function githubJobs(run: CIRunRow) {
		const allJobs = ctrl.store.ci.listJobs(run.id);
		let plan: ParsedWorkflow | null = null;
		try {
			plan = parseWorkflowPlan(run.workflowYaml, run.workflowName);
		} catch {
			// Best-effort; placeholder fallback still checks template syntax.
		}
		const reportableJobs = allJobs.filter(
			(j) => !isUnexpandedDynamicMatrixPlaceholder(plan, run.id, j),
		);
		return { reportableJobs, plan, allJobs };
	}

	function commitStatuses(
		run: CIRunRow,
		published: ReadonlyMap<string, Published>,
	): CommitStatus[] {
		const { reportableJobs, plan, allJobs } = githubJobs(run);
		const allDedupSkipped =
			reportableJobs.length > 0 &&
			reportableJobs.every(
				(j) => j.conclusion === "skipped" && j.skippedBy === GITHUB_ACTIONS_DEDUP_SKIP_BY,
			);
		if (run.status === "completed" && allDedupSkipped) {
			// Never clutter a PR with Hotbed statuses for a run fully deduplicated
			// against GitHub Actions unless a pending status was already posted.
			if (published.size === 0) return [];
			const context = `hotbed / ${run.workflowName}`;
			const statuses: CommitStatus[] = [
				{
					context,
					state: "success",
					description: "Skipped: already covered by GitHub Actions",
				},
			];
			for (const job of reportableJobs) {
				const name = `${context} / ${job.name}`;
				if (!published.has(statusKey(name))) continue;
				const desc = describeJobForGitHub(job);
				statuses.push({
					context: name,
					state: "success",
					description: desc.description,
				});
			}
			return statuses;
		}
		let state: "pending" | "success" | "failure" | "error" = "pending";
		const runningCount = reportableJobs.filter((j) => j.status === "running").length;
		const queuedCount = reportableJobs.filter((j) => j.status === "queued").length;
		const doneCount = reportableJobs.filter((j) => j.status === "completed").length;
		let description =
			runningCount === 0 && doneCount === 0
				? `Queued on Hotbed (${queuedCount} ${queuedCount === 1 ? "job" : "jobs"})`
				: `${runningCount} running, ${queuedCount} queued (${doneCount}/${reportableJobs.length} done)`;
		const failed = reportableJobs.filter((j) => j.conclusion === "failure").length;
		if (failed > 0) {
			state = "failure";
			description = `${failed}/${reportableJobs.length} jobs failed`;
		} else if (run.status === "completed") {
			const dur = formatDurationShort(run.durationMs);
			if (run.conclusion === "success") {
				state = "success";
				const skippedCount = reportableJobs.filter((j) => j.conclusion === "skipped").length;
				const passedCount = reportableJobs.length - skippedCount;
				if (skippedCount > 0 && passedCount === 0) {
					description = `All ${skippedCount} jobs skipped`;
				} else if (skippedCount > 0) {
					description = `${passedCount} passed, ${skippedCount} skipped${dur ? ` in ${dur}` : ""}`;
				} else {
					description = `All ${reportableJobs.length} jobs passed${dur ? ` in ${dur}` : ""}`;
				}
			} else if (run.conclusion === "cancelled") {
				state = "error";
				description = `Cancelled${dur ? ` after ${dur}` : ""}`;
			} else {
				state = "failure";
				description = "Workflow failed";
			}
		}
		const context = `hotbed / ${run.workflowName}`;
		const statuses: CommitStatus[] = [{ context, state, description }];
		const huge = reportableJobs.length > MAX_PER_JOB_GITHUB_STATUSES;
		const dynamic = plan && [...plan.jobs.values()].some((j) => j.hasDynamicMatrix);
		const jobContext = (job: CIJobRow) => `${context} / ${job.name}`;
		const activeContexts = new Set(
			reportableJobs
				.filter((job) => job.status !== "queued" || job.attempt > 1)
				.map((job) => statusKey(jobContext(job))),
		);
		for (const job of reportableJobs) {
			const name = jobContext(job);
			const known = published.has(statusKey(name));
			// GitHub renders pending as running. Only publish a waiting job to
			// invalidate an existing context, including a pre-upgrade rerun.
			if (!known && job.status === "queued" && !activeContexts.has(statusKey(name))) continue;
			if (!known && job.conclusion === "cancelled" && !job.startedAt) continue;
			if (
				!known &&
				job.conclusion === "skipped" &&
				job.skippedBy === GITHUB_ACTIONS_DEDUP_SKIP_BY
			) {
				continue;
			}
			if (!known && huge && (!dynamic || plan?.jobs.get(job.jobKey)?.hasDynamicMatrix)) continue;
			const desc = describeJobForGitHub(job);
			statuses.push({
				context: name,
				state: desc.commitState,
				description: desc.description,
				matrixKey: plan?.jobs.get(job.jobKey)?.hasDynamicMatrix ? job.jobKey : undefined,
			});
		}
		// A successful workflow can explicitly skip or shrink its generated
		// matrix. Only retire pending legs of that same matrix, never failures.
		if (run.status === "completed" && state === "success") {
			const matrices = new Set(
				allJobs
					.filter((job) => plan?.jobs.get(job.jobKey)?.hasDynamicMatrix)
					.map((job) => job.jobKey),
			);
			for (const [key, old] of published) {
				if (
					old.state !== "pending" ||
					!old.matrixKey ||
					!matrices.has(old.matrixKey) ||
					activeContexts.has(key)
				)
					continue;
				statuses.push({
					context: old.context,
					state: "success",
					description: "Skipped: not in the replacement matrix",
				});
			}
		}
		return statuses;
	}

	const statusReporter = createStatusReporter(ctrl, resolveWebhookApiAuth, commitStatuses);

	async function syncCheckRuns(runId: string, jobIds?: string[]): Promise<void> {
		const run = ctrl.store.ci.tryGetRun(runId);
		if (!run || !run.webhookId || !run.githubRepo || !run.sha) return;
		const webhook = ctrl.store.ci.tryGetWebhook(run.webhookId);
		if (!webhook || webhook.reportMode === "none") return;
		const parsed = parseGitHubOwnerRepo(run.githubRepo, webhook.githubHost || "github.com");
		if (!parsed) return;

		let auth: { mode: "check_run" | "status"; token: string; apiBase: string } | null;
		try {
			auth = await resolveWebhookApiAuth(webhook);
		} catch (err) {
			const msg = fromUnknownError(err).message;
			ctrl.store.ci.updateWebhook(webhook.id, { lastError: msg, updatedAt: ctrl.now() });
			ctrl.store.daemonLogs.log(
				DaemonLogLevel.WARN,
				"ci github auth failed while reporting status",
				{ webhookId: webhook.id, runId: run.id, err: msg },
				ctrl.now(),
			);
			return;
		}
		if (auth?.mode !== "check_run") return;

		const origin = (ctrl.store.meta.get("public_origin") ?? "").replace(/\/+$/, "");
		const detailsUrl = origin ? `${origin}/ci/${encodeURIComponent(run.id)}` : "";
		const { reportableJobs } = githubJobs(run);
		const targets = jobIds?.length
			? reportableJobs.filter((j) => jobIds.includes(j.id))
			: reportableJobs;
		for (const job of targets) {
			if (
				!job.githubCheckRunId &&
				job.conclusion === "skipped" &&
				job.skippedBy === GITHUB_ACTIONS_DEDUP_SKIP_BY
			) {
				continue;
			}
			const desc = describeJobForGitHub(job);
			try {
				const anns = parseJsonObject<StoredAnnotation[]>(job.annotationsJson, []);
				const summaryParts: string[] = [];
				if (job.summary) summaryParts.push(job.summary);
				if (job.errorMsg && !job.summary.includes(job.errorMsg)) {
					summaryParts.push(`Error: ${job.errorMsg}`);
				}
				if (detailsUrl) {
					summaryParts.push(`[View live logs & flamegraphs in Hotbed Cockpit](${detailsUrl})`);
				}
				const checkRunId = await upsertGitHubCheckRun({
					apiBase: auth.apiBase,
					token: auth.token,
					owner: parsed.owner,
					repo: parsed.repo,
					checkRunId: job.githubCheckRunId || undefined,
					name: `${run.workflowName} / ${job.name}`,
					headSha: run.sha,
					externalId: job.id,
					detailsUrl: detailsUrl || undefined,
					status: desc.status,
					conclusion: desc.conclusion,
					startedAtMs: job.startedAt || undefined,
					completedAtMs: job.endedAt || undefined,
					title: desc.title,
					summary: summaryParts.join("\n\n") || desc.description,
					annotations: anns,
				});
				if (checkRunId && checkRunId !== job.githubCheckRunId) {
					ctrl.store.ci.updateJob(job.id, { githubCheckRunId: checkRunId });
				}
			} catch (err) {
				const msg = fromUnknownError(err).message;
				ctrl.store.ci.updateWebhook(webhook.id, { lastError: msg, updatedAt: ctrl.now() });
				ctrl.store.daemonLogs.log(
					DaemonLogLevel.WARN,
					"ci github check report failed",
					{ webhookId: webhook.id, runId: run.id, jobId: job.id, err: msg },
					ctrl.now(),
				);
			}
		}
	}

	function notifyFailure(filter: { jobId: string } | { runId: string }): void {
		if (
			!ctrl.questionBridge ||
			(!ctrl.questionBridge.connectedCount() && !ctrl.store.d7.events.enabled())
		)
			return;
		for (const failure of ctrl.store.ci.failuresForBridge(filter)) {
			ctrl.questionBridge.broadcastCIFailure(failure);
		}
	}

	function scheduleGitHubSync(run: CIRunRow, jobIds?: string[]): void {
		if (!run.webhookId || !run.githubRepo || !run.sha) return;
		const webhook = ctrl.store.ci.tryGetWebhook(run.webhookId);
		if (!webhook || webhook.reportMode === "none") return;
		if (usesCheckRuns(webhook)) ctrl.waitUntil(syncCheckRuns(run.id, jobIds));
		else statusReporter.enqueue(run, webhook);
	}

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

	/**
	 * Whether project holds the repo at remote, and its ID when the cluster has
	 * it (empty when not); undefined when it holds no such repo or does not exist.
	 */
	function heldRepo(project: string, remote: string): { id: string } | undefined {
		const canon = canonicalRemote(remote);
		try {
			const p = ctrl.store.projects.get(project);
			if (!p.repos.includes(canon)) return undefined;
			const { hosted } = hostedOf(p, ctrl.store.projects.listRepos(), configRepoOf(ctrl));
			return { id: hosted.repos.find((r) => canonicalRemote(r.url) === canon)?.id ?? "" };
		} catch {
			return undefined;
		}
	}

	function createRunSession(
		runId: string,
		project: string,
		wfName: string,
		parentSessionId = "",
	): string {
		const sessName = `${runId}`.slice(0, 32);
		try {
			ctrl.store.sessions.start(
				sessName,
				`ci:${wfName}`,
				project,
				{ id: "", url: "" },
				ctrl.now(),
				"",
				parentSessionId,
			);
			return sessName;
		} catch (err) {
			if (codeOf(err) === ErrorCode.Conflict) {
				const alt = `${sessName}-${randomHex(2)}`;
				ctrl.store.sessions.start(
					alt,
					`ci:${wfName}`,
					project,
					{ id: "", url: "" },
					ctrl.now(),
					"",
					parentSessionId,
				);
				return alt;
			}
			// If project isn't registered in projects table yet, allow session-less metadata runs.
			return "";
		}
	}

	/**
	 * Starts the session one launch of job runs in. Never the run's own: a
	 * workspace in a session another job places in is that job's to reuse
	 * or (--fresh) replace. A session that cannot start fails the launch.
	 */
	function startJobSession(id: string, run: CIRunRow, job: CIJobRow): Session {
		return ctrl.store.sessions.start(
			id,
			`ci:${run.workflowName}/${job.name}`,
			run.project,
			{ id: "", url: "" },
			ctrl.now(),
			"",
			run.event === "schedule" ? "" : run.requestedSessionId,
		);
	}

	/**
	 * The release that took a launch's workspace from under it, if one did:
	 * the error a call that needed it threw, or the row of the workspace it
	 * made (whose worker then said it had no such workspace).
	 */
	function workspaceLostUnder(err: unknown, wsId: string): WorkspaceReleasedError | null {
		if (err instanceof WorkspaceReleasedError) return err;
		if (!wsId) return null;
		try {
			const row = ctrl.store.workspaces.get(wsId);
			return row.released ? workspaceReleasedError(row) : null;
		} catch {
			return null;
		}
	}

	async function putR2Compressed(
		kind: string,
		runId: string,
		jobId: string,
		name: string,
		objectKey: string,
		compressed: Uint8Array,
		bytesRaw: number,
		ttlMs = DEFAULT_TTL_MS,
	): Promise<CIBlobRow | null> {
		if (!gcBucket) return null;
		const nowMs = ctrl.now();
		const expiresAt = nowMs + ttlMs;
		await gcBucket.put(objectKey, compressed, {
			httpMetadata: { contentType: "application/gzip" },
			customMetadata: {
				kind,
				runId,
				jobId,
				name,
				bytesRaw: String(bytesRaw),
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
			bytesRaw,
			bytesStored: compressed.byteLength,
			contentType: "application/gzip",
			createdAt: nowMs,
			expiresAt,
		};
		ctrl.store.ci.upsertBlob(row);
		return row;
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
		const compressed = await gzipBytes(rawBytes);
		return putR2Compressed(
			kind,
			runId,
			jobId,
			name,
			objectKey,
			compressed,
			rawBytes.byteLength,
			ttlMs,
		);
	}

	const R2_CONCURRENCY = 6;
	const MAX_CI_OUTPUT_HYDRATE_BYTES = 2 * 1024 * 1024;
	const MAX_CI_BLOB_RPC_BYTES = 3_500_000;

	async function runBounded<T>(
		items: readonly T[],
		concurrency: number,
		fn: (item: T) => Promise<void>,
	): Promise<void> {
		if (items.length === 0) return;
		let next = 0;
		const workers = Math.min(Math.max(1, concurrency), items.length);
		await Promise.all(
			Array.from({ length: workers }, async () => {
				while (next < items.length) {
					const idx = next++;
					await fn(items[idx]);
				}
			}),
		);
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
		const toUpload: Array<{ key: string; name: string; raw: Uint8Array; fallback: string }> = [];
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
			toUpload.push({ key, name: k, raw, fallback: v });
		}
		await runBounded(toUpload, R2_CONCURRENCY, async (item) => {
			const blob = await putR2Gzipped("output", runId, jobId, item.name, item.key, item.raw);
			out[item.name] = blob ? `${CI_R2_OUTPUT_PREFIX}${blob.objectKey}` : item.fallback;
		});
		return out;
	}

	/**
	 * Reads back what offloadLargeOutputs stored. It never answers with less:
	 * a job must not take a reference for the value, nor pass on it.
	 */
	async function hydrateOutputs(outputs: Record<string, string>): Promise<Record<string, string>> {
		const out: Record<string, string> = {};
		const dec = new TextDecoder();
		const toFetch: Array<{ name: string; key: string }> = [];
		for (const [k, v] of Object.entries(outputs)) {
			if (!v.startsWith(CI_R2_OUTPUT_PREFIX) || !gcBucket) {
				out[k] = v;
				continue;
			}
			toFetch.push({ name: k, key: v.slice(CI_R2_OUTPUT_PREFIX.length) });
		}
		await runBounded(toFetch, R2_CONCURRENCY, async ({ name, key }) => {
			try {
				const obj = await gcBucket!.get(key);
				if (!obj) throw new LostOutput(name, "expired or deleted");
				const src = obj.body ?? new Uint8Array(await obj.arrayBuffer());
				const plain = await readGzippedR2Bytes(src, MAX_CI_OUTPUT_HYDRATE_BYTES);
				out[name] = dec.decode(plain);
			} catch (err) {
				if (err instanceof LostOutput) throw err;
				if (err instanceof GzippedBodyTooLargeError) throw new LostOutput(name, err.message);
				throw new StorageUnavailable(
					`cannot read CI output "${name}": ${fromUnknownError(err).message}`,
				);
			}
		});
		return out;
	}

	function formatSkippedBy(rule: CIJobSkipRow): string {
		if (rule.sessionId) return rule.sessionId;
		if (rule.t3codeThreadId) return `thread:${rule.t3codeThreadId}`;
		return rule.actor || "hotbed";
	}

	function formatSkipSummary(rule: CIJobSkipRow): string {
		const whoParts: string[] = [];
		if (rule.sessionId) whoParts.push(`session ${rule.sessionId}`);
		if (rule.t3codeThreadId) whoParts.push(`thread ${rule.t3codeThreadId}`);
		if (rule.actor && whoParts.length === 0) whoParts.push(rule.actor);
		const who = whoParts.length > 0 ? ` (${whoParts.join(", ")})` : "";
		return `Skipped as unnecessary${who}: ${rule.reason}`;
	}

	function ruleMatchesJob(
		rule: CIJobSkipRow,
		workflowName: string,
		job: { id?: string; jobKey: string; name: string },
		placeholder = false,
	): boolean {
		if (rule.workflowName && rule.workflowName.toLowerCase() !== workflowName.toLowerCase()) {
			return false;
		}
		if (rule.allJobs) return true;
		const selectors = parseJsonObject<string[]>(rule.jobSelectorsJson, []);
		return selectors.some((sel) => matchesCIJobSelector(sel, job, placeholder));
	}

	function findMatchingSkipRule(
		rules: readonly CIJobSkipRow[],
		workflowName: string,
		job: { id?: string; jobKey: string; name: string },
		placeholder = false,
	): CIJobSkipRow | undefined {
		for (const rule of rules) {
			if (ruleMatchesJob(rule, workflowName, job, placeholder)) {
				return rule;
			}
		}
		return undefined;
	}

	function toProtoSkip(row: CIJobSkipRow): CIJobSkip {
		return create(CIJobSkipSchema, {
			id: row.id,
			project: row.project,
			repo: row.repo,
			sha: row.sha,
			treeSha: row.treeSha,
			workflowName: row.workflowName,
			allJobs: Boolean(row.allJobs),
			jobs: parseJsonObject<string[]>(row.jobSelectorsJson, []),
			reason: row.reason,
			actor: row.actor,
			sessionId: row.sessionId,
			t3codeThreadId: row.t3codeThreadId,
			createdAt: BigInt(row.createdAt),
		});
	}

	async function skipActiveJob(
		run: CIRunRow,
		job: CIJobRow,
		rule: CIJobSkipRow,
		nowMs: number,
	): Promise<void> {
		if (job.mergeGroup) {
			const group = mergeGroup(job);
			const others = currentMembers(ctrl.store.ci, job).filter((m) => m.id !== job.id);
			if (others.length > 0 && group) {
				const leader = ctrl.store.ci.getJob(group.members[0].jobId);
				if (group.members[0].jobId === job.id || leader.status === "queued") {
					splitChecks(ctrl.store.ci, others, `merge group member ${job.id} skipped`);
				}
			}
		}
		launchingAbort.get(job.id)?.abort();
		if (job.status === "running" && job.commandId) {
			try {
				await ws.stopCommandInternal(
					create(StopCommandRequestSchema, {
						id: job.commandId,
						internal: true,
						reason: `CI job skipped: ${rule.reason}`,
					}),
				);
			} catch {
				// best effort
			}
		}
		if (job.workspaceId) {
			try {
				const wsRow = ctrl.store.workspaces.get(job.workspaceId);
				await ctrl.releaseWorkspace(job.workspaceId, `CI job ${job.id} skipped: ${rule.reason}`);
				if (wsRow.session && wsRow.session !== run.sessionId) {
					await ctrl.endSession(wsRow.session, `CI job skipped: ${rule.reason}`);
				}
			} catch {
				// best effort
			}
		}
		forgetRetries(job.id);
		ctrl.store.ci.updateJob(job.id, {
			status: "completed",
			conclusion: "skipped",
			workspaceId: "",
			commandId: "",
			nodeId: "",
			mergeGroup: "",
			reusable: 0,
			skipReason: rule.reason,
			skippedBy: formatSkippedBy(rule),
			skipId: rule.id,
			summary: formatSkipSummary(rule),
			startedAt: nowMs,
			endedAt: nowMs,
			durationMs: 0,
			errorMsg: "",
		});
	}

	async function buildNeedsPayload(
		needs: string[],
		allJobs: readonly CIJobRow[],
	): Promise<JobNeeds> {
		if (needs.length === 0) return {};
		const entries = await Promise.all(
			needs.map(async (depKey) => {
				const depLegs = allJobs.filter((j) => j.jobKey === depKey);
				let depResult = "success";
				let allSkipped = depLegs.length > 0;
				const merged: Record<string, string> = {};
				for (const leg of depLegs) {
					const legOut = parseJsonObject<Record<string, string>>(leg.outputsJson, {});
					Object.assign(merged, legOut);
					if (leg.conclusion !== "skipped") allSkipped = false;
					if (leg.conclusion === "failure") depResult = "failure";
					else if (leg.conclusion === "cancelled" && depResult === "success") {
						depResult = "cancelled";
					}
				}
				if (allSkipped) depResult = "skipped";
				return [depKey, { result: depResult, outputs: await hydrateOutputs(merged) }] as const;
			}),
		);
		return Object.fromEntries(entries);
	}

	function encodeBase64Utf8(text: string): string {
		const bytes = new TextEncoder().encode(text);
		let bin = "";
		for (let i = 0; i < bytes.length; i++) {
			bin += String.fromCharCode(bytes[i]);
		}
		return btoa(bin);
	}

	function estimateJobMemoryBytes(
		run: CIRunRow,
		job: CIJobRow,
		overrides: CIJobOverrides,
		runtime: string,
		targetOs = "",
		targetArch = "",
	): { memoryBytes: bigint; source: string } {
		if (overrides.vmMemoryBytes && overrides.vmMemoryBytes > 0) {
			return { memoryBytes: BigInt(overrides.vmMemoryBytes), source: "given" };
		}
		const vmFloor = runtime !== "host" ? DEFAULT_VM_MEMORY_ESTIMATE_BYTES : 0n;
		const maxCompatibleNodeRam = (): bigint => {
			if (!ctrl.store.fleet?.list) return 0n;
			let maxCompatMem = 0n;
			for (const nr of ctrl.store.fleet.list()) {
				const res = nr.node?.resources;
				if (!res?.memoryBytes || ctrl.store.cloud?.isReserved(nr.node.id)) continue;
				if (targetOs && res.os && res.os !== targetOs) continue;
				if (targetArch && res.arch && res.arch !== targetArch) continue;
				if (res.memoryBytes > maxCompatMem) maxCompatMem = res.memoryBytes;
			}
			return maxCompatMem;
		};
		const capToFleet = (bytes: bigint): bigint => {
			let capped = bytes > AUTO_CI_VM_MEMORY_CAP_BYTES ? AUTO_CI_VM_MEMORY_CAP_BYTES : bytes;
			const maxCompatMem = maxCompatibleNodeRam();
			if (maxCompatMem > 0n) {
				const headroomCap =
					(maxCompatMem * MAX_AUTO_CI_VM_MEMORY_FRACTION_NUM) / MAX_AUTO_CI_VM_MEMORY_FRACTION_DEN;
				const fleetCap =
					vmFloor > 0n && headroomCap < vmFloor
						? maxCompatMem < vmFloor
							? maxCompatMem
							: vmFloor
						: headroomCap;
				if (capped > fleetCap) capped = fleetCap;
			}
			return capped;
		};
		const isMatrixLeg = job.matrixJson !== "" && job.matrixJson !== "{}";
		const recent = ctrl.store.ci.recentCompletedJobCommandIds?.(
			run.project,
			run.workflowName,
			job.jobKey,
			CI_MEMORY_HISTORY_LIMIT,
			isMatrixLeg ? job.name : undefined,
		);
		if (recent && recent.length > 0) {
			const exact = recent.filter((r) => r.name === job.name);
			// Matrix legs under the same jobKey (e.g. `test (clippy (core))` at 9.8 GiB vs
			// `test (scripts)` at 200 MiB) have unrelated footprints: never let one leg's
			// peak memory or OOM lock sibling legs out of smaller nodes (board #17013).
			const samples = exact.length > 0 ? exact : isMatrixLeg ? [] : recent;
			const allowOomEscalation = exact.length > 0;
			const peaks: bigint[] = [];
			let maxPeak = 0n;
			let oomKilled = false;
			let maxKilledNodeMem = 0n;
			// samples are ordered newest-first; count leading non-OOM runs so an
			// ancient OOM superseded by >=2 consecutive clean runs does not keep
			// multiplying memory by 1.5x forever (board #17444).
			let leadingClean = 0;
			let seenOom = false;
			const finishedById = ctrl.store.commands.finishedBatch
				? ctrl.store.commands.finishedBatch(samples.map((s) => s.commandId))
				: null;
			for (const r of samples) {
				const fin = finishedById
					? (finishedById.get(r.commandId) ?? null)
					: ctrl.store.commands.finished(r.commandId);
				const peak = fin?.peakMemoryBytes ?? 0n;
				if (peak > 0n) peaks.push(peak);
				if (peak > maxPeak) maxPeak = peak;
				const isOom =
					allowOomEscalation &&
					Boolean(fin?.failure === "oom" || (r.errorMsg && VM_OOM_KILL_RE.test(r.errorMsg)));
				if (isOom) {
					seenOom = true;
					if (leadingClean < 2) {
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
				} else if (!seenOom) {
					leadingClean++;
				}
			}
			if (oomKilled && runtime !== "host") {
				let escalated = OOM_ESCALATED_CI_VM_MEMORY_FLOOR_BYTES;
				if (maxPeak > 0n) {
					const bumpedPeak = (maxPeak * 3n) / 2n;
					if (bumpedPeak > escalated) escalated = bumpedPeak;
				}
				// Only bump above the killed node's RAM when the VM actually grew near
				// that node's memory (or peak wasn't recorded). A low-peak OOM on a
				// large node (e.g. 5.9 GiB peak on 18.5 GiB ubu1) is co-tenancy OOM,
				// not a job requiring >18.5 GiB (board #17011).
				if (maxKilledNodeMem > 0n && (maxPeak === 0n || maxPeak * 2n >= maxKilledNodeMem)) {
					const aboveNode = maxKilledNodeMem + (1n << 30n);
					if (aboveNode > escalated) escalated = aboveNode;
				}
				// Never let automatic OOM escalation reach 100% of the largest
				// compatible node's RAM; cap cleanly below node budget so it remains
				// schedulable even when other work/DAX holds headroom (board #17444).
				return { memoryBytes: capToFleet(escalated), source: "history" };
			}
			// Take the second-highest peak when >=3 samples exist (matching
			// WorkspaceStore.diskEstimate) so a single outlier spike never locks a
			// lightweight job out of smaller nodes (board #17444).
			const sortedPeaks = peaks.sort((a, b) => (a < b ? -1 : a > b ? 1 : 0));
			const effectivePeak =
				sortedPeaks.length >= 3
					? sortedPeaks[sortedPeaks.length - 2]
					: sortedPeaks.length > 0
						? sortedPeaks[sortedPeaks.length - 1]
						: 0n;
			if (effectivePeak > 0n) {
				const est = effectivePeak > vmFloor ? effectivePeak : vmFloor;
				return {
					memoryBytes: capToFleet(est),
					source: "history",
				};
			}
		}
		if (vmFloor > 0n) {
			return { memoryBytes: vmFloor, source: "default" };
		}
		return { memoryBytes: 0n, source: "" };
	}

	function resolveRunInputs(run: CIRunRow, plan: ParsedWorkflow | null): Record<string, unknown> {
		const stored = parseJsonObject<Record<string, unknown>>(run.inputsJson, {});
		if (Object.keys(stored).length > 0) return stored;
		if (run.event === "workflow_dispatch" && plan) {
			return defaultWorkflowDispatchInputs(plan);
		}
		return {};
	}

	function buildEventPayload(
		run: CIRunRow,
		runEnv: Record<string, string>,
		runInputs: Record<string, unknown> = {},
	): Record<string, unknown> {
		if (run.event === "pull_request") {
			const prNum = run.githubPrNumber || Number(runEnv.GITHUB_PR_NUMBER || 0);
			return {
				action: runEnv.GITHUB_EVENT_ACTION || "synchronize",
				number: prNum,
				pull_request: {
					number: prNum,
					draft: runEnv.GITHUB_PR_DRAFT === "true",
					base: {
						ref: runEnv.GITHUB_BASE_REF || "",
						sha: runEnv.GITHUB_BASE_SHA || "",
					},
					head: {
						ref: runEnv.GITHUB_HEAD_REF || "",
						sha: runEnv.GITHUB_HEAD_SHA || run.sha || "",
					},
				},
			};
		}
		if (run.event === "push") {
			return {
				ref: run.ref,
				before: runEnv.GITHUB_EVENT_BEFORE || "",
				after: run.sha || "",
			};
		}
		if (run.event === "workflow_dispatch" && Object.keys(runInputs).length > 0) {
			return {
				inputs: stringifyWorkflowInputs(runInputs),
			};
		}
		return {};
	}

	async function resolveJobGitHubToken(
		run: CIRunRow,
		repoUrl: string,
		runEnv: Record<string, string>,
	): Promise<string> {
		// Never expose org or installation tokens to untrusted fork pull requests.
		if (runEnv.GITHUB_PR_IS_FORK === "true") return "";
		if (run.webhookId) {
			try {
				const webhook = ctrl.store.ci.tryGetWebhook?.(run.webhookId);
				if (webhook) {
					const auth = await resolveWebhookApiAuth(webhook, { preferApp: true });
					if (auth?.token) return auth.token;
				}
			} catch {
				// Fall through to repo webhook / org git credential lookup.
			}
		}
		const parsed = parseGitHubOwnerRepo(run.githubRepo || repoUrl);
		if (!parsed) return "";
		// Prefer a short-lived GitHub App installation token if a webhook for this
		// repo has one configured, then fall back to stored org git credentials.
		try {
			const webhooks = ctrl.store.ci.listWebhooks?.(run.project) ?? [];
			for (const wh of webhooks) {
				if (!wh.appId || !wh.appInstallationId || !wh.appPrivateKeyPem) continue;
				const whParsed = parseGitHubOwnerRepo(wh.githubRepo, wh.githubHost || "github.com");
				if (
					whParsed &&
					whParsed.host === parsed.host &&
					whParsed.fullName.toLowerCase() === parsed.fullName.toLowerCase()
				) {
					try {
						const auth = await resolveWebhookApiAuth(wh, { preferApp: true });
						if (auth?.token) return auth.token;
					} catch {
						// Try next webhook or org git credential.
					}
				}
			}
		} catch {
			// Fall through to org git credential lookup.
		}
		try {
			const cred = await resolveGitHubApiToken(ctrl, parsed.host, parsed.owner, parsed.repo);
			return cred.token;
		} catch {
			return "";
		}
	}

	async function launchJob(
		run: CIRunRow,
		job: CIJobRow,
		plan: ParsedWorkflow | null,
	): Promise<void> {
		const startedAt = ctrl.now();
		pruneStaleLaunching(startedAt);
		if (launching.has(job.id)) return;
		launching.set(job.id, startedAt);
		const launchAc = new AbortController();
		launchingAbort.set(job.id, launchAc);
		const launchTimer = setTimeout(
			() => launchAc.abort(new DOMException("CI job launch timed out", "TimeoutError")),
			LAUNCH_TIMEOUT_MS,
		);
		let activeJobSessionId = "";
		let createdWsId = "";
		try {
			const needs = parseJsonObject<string[]>(job.needsJson, []);
			const matrix = parseJsonObject<Record<string, unknown>>(job.matrixJson, {});
			const runEnv = parseJsonObject<Record<string, string>>(run.extraEnvJson, {});
			const overrides = parseJsonObject<CIJobOverrides>(job.overridesJson, {});

			// Final GitHub Actions deduplication guard before creating a workspace
			// or booting a VM: if GitHub Actions is already running or green on this
			// commit/job, skip immediately (#19145).
			if (shouldDedupWithGitHub(run, job)) {
				const webhook = ctrl.store.ci.tryGetWebhook(run.webhookId);
				if (webhook) {
					const ghState = await getGitHubCommitCIStateForWebhook(webhook, run.sha);
					if (ghState) {
						const match = matchGitHubJobDeduplication(ghState, {
							workflowFile: run.workflowFile,
							workflowName: run.workflowName,
							event: run.event,
							jobKey: job.jobKey,
							jobName: job.name,
						});
						if (match) {
							markJobDedupSkipped(job, match.reason, ctrl.now());
							ctrl.waitUntil(settleRun(run));
							return;
						}
					}
				}
			}

			const allRunJobs = ctrl.store.ci.listJobs(run.id);
			const needsPayload = await buildNeedsPayload(needs, allRunJobs);

			const inferred = placementFromRunsOn(job.runsOn);
			const jobRawEnv = plan?.jobs.get(job.jobKey)?.rawJob.env;
			overrides.vmCpus ??= jobVMCpus(jobRawEnv, inferred.runtime);
			overrides.vmMemoryBytes ??= jobVMMemoryBytes(jobRawEnv, inferred.runtime);
			// Placement checks host capacity. The command also needs the same
			// shape for guest boot and the build tool memory budget (#18589).
			const vmSize = {
				vmCpus: overrides.vmCpus ?? 0,
				vmMemoryBytes: BigInt(overrides.vmMemoryBytes ?? 0),
			};
			const runtime = vmSize.vmCpus || vmSize.vmMemoryBytes ? "vm" : inferred.runtime;
			const baseImage = runtime === "host" ? "" : inferred.baseImage;
			const cleanWorkspace = Boolean(baseImage || inferred.emulate);
			const repoUrl = resolveRepoUrl(run.project, run.repo);

			const targetArch = overrides.arch || inferred.arch;
			const maxDefaultVmCpus =
				vmSize.vmCpus === 0 ? defaultCIVMCpusCap(run, job, allRunJobs, runtime, targetArch) : 0;
			const memEst = estimateJobMemoryBytes(run, job, overrides, runtime, inferred.os, targetArch);
			const plannedSessionId = jobSessionId(run.id, job.jobKey);
			let startedSession: Session | undefined;
			const ensureJobSession = (): Session => {
				if (!activeJobSessionId) {
					startedSession = startJobSession(plannedSessionId, run, job);
					activeJobSessionId = plannedSessionId;
				}
				return startedSession!;
			};
			const w = await ws.createWhenFree(
				create(CreateWorkspaceRequestSchema, {
					sessionId: plannedSessionId,
					repo: run.repo,
					waitForCapacity: false,
					fresh: cleanWorkspace,
					baseImage,
					noCapture: cleanWorkspace || runtime === "host",
					placement: create(PlacementSchema, {
						os: inferred.os,
						arch: overrides.arch || inferred.arch,
						runtime,
						...vmSize,
						memoryEstimateBytes: memEst.memoryBytes,
					}),
				}),
				{
					signal: launchAc.signal,
					ciWait: {
						queue: memoryQueue,
						jobId: job.id,
						now: ctrl.now(),
						scheduled: run.event === "schedule",
						sessionId: run.event === "schedule" ? "" : run.requestedSessionId,
						...(maxDefaultVmCpus > 0 ? { maxDefaultVmCpus } : {}),
					},
					lazySession: {
						project: run.project,
						ensure: ensureJobSession,
					},
				},
			);
			// Unit tests that stub ws.createWhenFree do not invoke lazySession.ensure;
			// record the job session once a workspace exists.
			if (!activeJobSessionId) {
				ensureJobSession();
			}
			createdWsId = w.id;

			let artifactBaseURL = "";
			let artifactToken = "";
			let cacheBaseURL = "";
			let cacheToken = "";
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
					if (run.project) {
						const cacheScope = `${sanitizeKey(run.project)}-trusted${inferred.emulate ? "-emulated-arm64" : ""}`;
						const cacheWritable = runEnv.GITHUB_PR_IS_FORK !== "true";
						cacheBaseURL = `${origin}/ci-cache/${ctrl.clusterId}/${cacheScope}`;
						cacheToken = await signCICacheToken(
							artifactSecret,
							ctrl.clusterId,
							cacheScope,
							cacheWritable,
							ctrl.now() + 24 * 3600_000,
						);
					}
				}
			}

			const runInputs = resolveRunInputs(run, plan);
			const eventPayload = buildEventPayload(run, runEnv, runInputs);
			const githubToken = await resolveJobGitHubToken(run, repoUrl, runEnv);
			const specPayload = {
				run_id: run.id,
				job_id: job.id,
				job_key: job.jobKey,
				attempt: job.attempt,
				repo: run.repo,
				repo_url: repoUrl,
				github_repository: run.githubRepo || "",
				ref: run.ref,
				sha: run.sha,
				event: run.event,
				event_payload: eventPayload,
				actor: run.actor,
				workflow_yaml: run.workflowYaml,
				work_dir: cleanWorkspace && run.repo ? `/work/${run.repo}` : "",
				matrix,
				needs: needsPayload,
				...(Object.keys(runInputs).length > 0 ? { inputs: runInputs } : {}),
				extra_env: { ...runEnv, ...overrides.extraEnv },
				step_overrides: overrides.stepOverrides ?? {},
				...(githubToken ? { secrets: { GITHUB_TOKEN: githubToken } } : {}),
				...(cacheBaseURL ? { cache_base_url: cacheBaseURL, cache_token: cacheToken } : {}),
				...(artifactBaseURL
					? {
							artifact_base_url: artifactBaseURL,
							artifact_token: artifactToken,
							...(run.bundleObjectKey
								? { git_bundle_url: `${artifactBaseURL}/${GIT_BUNDLE_ARTIFACT_NAME}` }
								: {}),
						}
					: {}),
			};
			const specB64 = encodeBase64Utf8(JSON.stringify(specPayload));
			let specEnv = `HOTBED_CI_JOB_SPEC=${specB64}`;
			const group = mergeGroup(job);
			if (group) {
				const spec = create(CIMergeSpecSchema, { group, jobSpecBase64: specB64 });
				for (const member of group.members) {
					const source = ctrl.store.ci.getRun(ctrl.store.ci.getJob(member.jobId).runId);
					if (!source.bundleObjectKey) continue;
					if (!artifactBaseURL || !artifactSecret)
						throw new Error("merge group requires CI artifact storage");
					const safeRun = sanitizeKey(source.id);
					const token = await signCIArtifactToken(
						artifactSecret,
						ctrl.clusterId,
						safeRun,
						ctrl.now() + 24 * 3600_000,
					);
					const url = new URL(`${safeRun}/${GIT_BUNDLE_ARTIFACT_NAME}`, artifactBaseURL).href;
					spec.bundles[member.jobId] = create(CIMergeSpec_BundleSchema, { url, token });
				}
				specEnv = `HOTBED_CI_MERGE_SPEC=${toJsonString(CIMergeSpecSchema, spec)}`;
			}

			const execCmd = [
				"if [ -x /run/hotbed-tools/hotbed-guestd ]; then exec /run/hotbed-tools/hotbed-guestd __ci-exec;",
				'elif [ -n "$HOTBED_BIN" ] && [ -x "$HOTBED_BIN" ]; then exec "$HOTBED_BIN" __ci-exec;',
				"elif command -v hotbed-guestd >/dev/null 2>&1; then exec hotbed-guestd __ci-exec;",
				"else exec hotbed __ci-exec; fi",
			].join(" ");
			let effectiveVmCpus = vmSize.vmCpus;
			if (effectiveVmCpus === 0 && runtime === "vm" && maxDefaultVmCpus > 0 && w.nodeId) {
				const chosenNodeCpus = ctrl.store.fleet?.tryGetActive?.(w.nodeId)?.hb?.resources?.cpus ?? 0;
				if (chosenNodeCpus > maxDefaultVmCpus) {
					effectiveVmCpus = maxDefaultVmCpus;
				}
			}
			const cmdReq = create(RunCommandRequestSchema, {
				workspaceId: w.id,
				vmCpus: effectiveVmCpus,
				vmMemoryBytes: vmSize.vmMemoryBytes,
				repo: cleanWorkspace ? "" : run.repo,
				args: inferred.emulate
					? ["/run/hotbed-tools/hotbed-guestd", "--emulate-arm64", "ci"]
					: ["sh", "-c", execCmd],
				env: [
					specEnv,
					`HOTBED_CI_RUN_ID=${run.id}`,
					`HOTBED_CI_JOB_ID=${job.id}`,
					// Only the controller can grant a workspace access to the PR cache.
					// Never let PR artifacts flow into release builds or across forks.
					...(baseImage &&
					run.event === "pull_request" &&
					runEnv.GITHUB_PR_IS_FORK === "false" &&
					run.clean &&
					!run.fresh &&
					!run.keepWorkspace &&
					(job.attempt === 1 || group) &&
					run.repo
						? [`HOTBED_CI_CACHE_REPO=${run.repo}`]
						: []),
				],
				// Soaks and I/O-bound tests can hold memory while waiting for minutes.
				// settleRun enforces timeout-minutes even if the runner hangs (#17956).
				limits: { keepIdle: true, queueLimitSeconds: BigInt(CI_QUEUE_LIMIT_SECONDS) },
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
			const jobCancelledDuringLaunch = (): boolean => {
				const latestRun = ctrl.store.ci.tryGetRun
					? ctrl.store.ci.tryGetRun(run.id)
					: ctrl.store.ci.getRun?.(run.id);
				if (latestRun && latestRun.status !== "running") return true;
				const latestJob = ctrl.store.ci.getJob?.(job.id);
				if (!latestJob?.status) return false;
				// Another hash, or none: something it needs has run again meanwhile.
				return latestJob.status !== "queued" || latestJob.specHash !== job.specHash;
			};
			if (group && currentMembers(ctrl.store.ci, job).length !== group.members.length)
				throw new Error("merge group changed during placement");
			if (jobCancelledDuringLaunch()) {
				throw new LaunchSuperseded("skipped, cancelled or changed during placement");
			}
			const cmd = await ws.runCommandInternal(cmdReq);
			if (jobCancelledDuringLaunch()) {
				try {
					await ws.stopCommandInternal(
						create(StopCommandRequestSchema, {
							id: cmd.id,
							internal: true,
							reason: "CI job was skipped or cancelled during launch",
						}),
					);
				} catch {
					// best effort cleanup
				}
				throw new LaunchSuperseded("skipped, cancelled or changed during launch");
			}
			if (group && !currentMembers(ctrl.store.ci, job).some((m) => m.id === job.id)) {
				// Cancellation or a rerun won the race with placement.
				throw new Error("merge group leader changed during launch");
			}
			forgetLaunchBackoff(job.id);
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
			scheduleGitHubSync(run, [job.id]);
		} catch (err) {
			const msg = fromUnknownError(err).message;
			const code = codeOf(err);
			const retryable =
				code === ErrorCode.NodesBusy ||
				code === ErrorCode.WorkerUnreachable ||
				err instanceof LaunchSuperseded ||
				err instanceof StorageUnavailable ||
				msg.includes("is offline") ||
				msg.includes("placement canceled") ||
				(err instanceof Error && (err.name === "AbortError" || err.name === "TimeoutError"));
			// Asked before this launch's own cleanup releases the workspace below.
			const lost = workspaceLostUnder(err, createdWsId);
			const lostLaunches = lost ? (lostCount.get(job.id) ?? 0) + 1 : 0;
			const relaunchLost = lost !== null && lostLaunches < MAX_LOST_WORKSPACE_LAUNCHES;
			if (createdWsId) {
				try {
					await ctrl.releaseWorkspace(createdWsId, `CI job ${job.id} failed to launch: ${msg}`);
				} catch {
					// best effort cleanup
				}
			}
			if (activeJobSessionId && activeJobSessionId !== run.sessionId) {
				try {
					await ctrl.endSession(
						activeJobSessionId,
						retryable
							? "CI job waiting for capacity"
							: relaunchLost
								? "CI job's workspace was released before it started"
								: "CI job launch failed",
					);
				} catch {
					// best effort cleanup
				}
			}
			// If the run or job was already skipped or cancelled while launching, preserve its completed state.
			const latestRun = ctrl.store.ci.tryGetRun
				? ctrl.store.ci.tryGetRun(run.id)
				: ctrl.store.ci.getRun?.(run.id);
			const latestJob = ctrl.store.ci.getJob?.(job.id);
			if (latestJob?.status === "completed" || (latestRun && latestRun.status !== "running")) {
				return;
			}
			if (job.mergeGroup) {
				const members = currentMembers(ctrl.store.ci, job);
				if (!(retryable || relaunchLost) || !members.some((m) => m.id === job.id)) {
					splitChecks(ctrl.store.ci, members, msg);
					return;
				}
			}
			if (relaunchLost) {
				// Its workspace was taken from under it before its command
				// started: nothing of the job ran, so launch it again, in a
				// new session and workspace, rather than fail it.
				lostCount.set(job.id, lostLaunches);
				retryAfter.set(job.id, ctrl.now() + RETRY_BACKOFF_MS);
				ctrl.store.ci.updateJob(job.id, {
					status: "queued",
					errorMsg: `${lost.message}; launching again (${lostLaunches} of ${MAX_LOST_WORKSPACE_LAUNCHES - 1} relaunches)`,
				});
				ctrl.store.daemonLogs.log(
					DaemonLogLevel.WARN,
					"ci job's workspace was released before it started; launching again",
					{ runId: run.id, jobId: job.id, workspace: lost.workspaceId, reason: lost.reason },
					ctrl.now(),
				);
			} else if (retryable) {
				// Exponentially back off before retrying on a future alarm so busy/offline
				// targets never spin the DO or starve placeable runs on other arches.
				const attempt = (retryCount.get(job.id) ?? 0) + 1;
				retryCount.set(job.id, attempt);
				const backoffMs = Math.min(
					RETRY_BACKOFF_MS * (1 << Math.min(attempt - 1, 3)),
					RETRY_BACKOFF_MAX_MS,
				);
				retryAfter.set(job.id, ctrl.now() + backoffMs);
				ctrl.store.ci.updateJob(job.id, {
					status: "queued",
					errorMsg: `waiting for capacity: ${msg}`,
				});
			} else {
				forgetRetries(job.id);
				const endedAt = ctrl.now();
				ctrl.store.ci.updateJob(job.id, {
					status: "completed",
					conclusion: "failure",
					endedAt,
					durationMs: Math.max(0, endedAt - startedAt),
					errorMsg: lost
						? `infrastructure error, not the job's: ${msg} (each of its ${lostLaunches} launches lost its workspace before it started)`
						: msg,
				});
				notifyFailure({ jobId: job.id });
				scheduleGitHubSync(run, [job.id]);
				ctrl.store.daemonLogs.log(
					DaemonLogLevel.WARN,
					"ci job launch failed",
					{ runId: run.id, jobId: job.id, err: msg },
					endedAt,
				);
			}
		} finally {
			clearTimeout(launchTimer);
			launchingAbort.delete(job.id);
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
		const firstPage = await ctrl.commands.readOutputChunks(
			job.commandId,
			0,
			CI_LOG_ARCHIVE_PAGE_BYTES,
		);
		if (!firstPage.hasOutput || firstPage.chunks.length === 0) {
			return { envelope: null, logKey: "", bytesRaw: 0, expiresAt: 0 };
		}
		async function* iterCommandLogChunks(): AsyncGenerator<Uint8Array> {
			let page = firstPage;
			let cursor = 0;
			for (;;) {
				for (const c of page.chunks) {
					if (c.nextOffset <= cursor) continue;
					if (c.offset < cursor && c.nextOffset - c.offset === c.data.byteLength) {
						yield c.data.subarray(cursor - c.offset);
					} else {
						yield c.data;
					}
					cursor = c.nextOffset;
				}
				if (!page.hasMore || page.eof) break;
				const nextPage = await ctrl.commands.readOutputChunks(
					job.commandId,
					cursor,
					CI_LOG_ARCHIVE_PAGE_BYTES,
				);
				if (!nextPage.hasOutput || nextPage.chunks.length === 0) break;
				const lastNext = nextPage.chunks[nextPage.chunks.length - 1]!.nextOffset;
				if (lastNext <= cursor) break;
				page = nextPage;
			}
		}

		const { envelope, bytesRaw, compressed } = await extractCIResultAndStreamGzip(
			iterCommandLogChunks(),
			Boolean(gcBucket),
		);
		const key = `${DEFAULT_CI_R2_PREFIX}/${ctrl.clusterId}/logs/${sanitizeKey(run.id)}/${sanitizeKey(job.id)}-a${job.attempt}.log.gz`;
		const blob = compressed
			? await putR2Compressed(
					"log",
					run.id,
					job.id,
					`attempt-${job.attempt}`,
					key,
					compressed,
					bytesRaw,
				)
			: null;
		return {
			envelope,
			logKey: blob?.objectKey ?? "",
			bytesRaw,
			expiresAt: blob?.expiresAt ?? 0,
		};
	}

	function jobDepsReady(
		job: CIJobRow,
		allJobs: readonly CIJobRow[],
	): {
		ready: boolean;
		upstreamFailed: boolean;
		upstreamCancelled: boolean;
		upstreamSkipped: boolean;
	} {
		const needs = parseJsonObject<string[]>(job.needsJson, []);
		if (needs.length === 0) {
			return {
				ready: true,
				upstreamFailed: false,
				upstreamCancelled: false,
				upstreamSkipped: false,
			};
		}
		let upstreamFailed = false;
		let upstreamCancelled = false;
		let upstreamSkipped = false;
		for (const depKey of needs) {
			const depLegs = allJobs.filter((j) => j.jobKey === depKey);
			if (depLegs.length === 0) continue;
			let depAllSkipped = true;
			for (const leg of depLegs) {
				if (leg.status !== "completed") {
					return {
						ready: false,
						upstreamFailed: false,
						upstreamCancelled: false,
						upstreamSkipped: false,
					};
				}
				if (leg.conclusion !== "skipped") {
					depAllSkipped = false;
				}
				if (leg.conclusion === "failure") {
					upstreamFailed = true;
				} else if (leg.conclusion === "cancelled") {
					upstreamCancelled = true;
				}
			}
			if (depAllSkipped) {
				upstreamSkipped = true;
			}
		}
		return { ready: true, upstreamFailed, upstreamCancelled, upstreamSkipped };
	}

	function toStringEnvMap(raw: unknown): Record<string, string> {
		if (!raw || typeof raw !== "object" || Array.isArray(raw)) return {};
		const out: Record<string, string> = {};
		for (const [k, v] of Object.entries(raw as Record<string, unknown>)) {
			if (typeof v === "string" || typeof v === "number" || typeof v === "boolean") {
				out[k] = String(v);
			}
		}
		return out;
	}

	async function buildJobEvalContext(
		run: CIRunRow,
		job: CIJobRow,
		plan: ParsedWorkflow | null,
		deps: { upstreamFailed: boolean; upstreamCancelled: boolean; upstreamSkipped: boolean },
		allJobs: readonly CIJobRow[],
	): Promise<JobIfContext> {
		const jobDef = plan?.jobs.get(job.jobKey);
		const needs = parseJsonObject<string[]>(job.needsJson, []);
		const needsPayload = await buildNeedsPayload(needs, allJobs);
		const matrix = parseJsonObject<Record<string, unknown>>(job.matrixJson, {});
		const runEnv = parseJsonObject<Record<string, string>>(run.extraEnvJson, {});
		const overrides = parseJsonObject<CIJobOverrides>(job.overridesJson, {});
		const env: Record<string, string> = {
			...toStringEnvMap(plan?.workflowEnv),
			...toStringEnvMap(jobDef?.rawJob.env),
			...runEnv,
			...overrides.extraEnv,
		};
		const refName = run.ref.replace(/^refs\/(heads|tags)\//, "");
		const runInputs = resolveRunInputs(run, plan);
		return {
			github: {
				event_name: run.event,
				ref: run.ref,
				ref_name: refName,
				sha: run.sha,
				actor: run.actor,
				repository: run.githubRepo || run.repo,
				workflow: run.workflowName,
			},
			needs: needsPayload,
			matrix,
			env,
			inputs: runInputs,
			upstreamFailed: deps.upstreamFailed,
			upstreamCancelled: deps.upstreamCancelled,
			upstreamSkipped: deps.upstreamSkipped,
		};
	}

	async function evaluateJobIfCondition(
		run: CIRunRow,
		job: CIJobRow,
		plan: ParsedWorkflow | null,
		deps: { upstreamFailed: boolean; upstreamCancelled: boolean; upstreamSkipped: boolean },
		allJobs: readonly CIJobRow[],
	): Promise<boolean | null> {
		const jobDef = plan?.jobs.get(job.jobKey);
		const ifExpr = jobDef?.ifExpr ?? "";
		if (!ifExpr) {
			return !deps.upstreamFailed && !deps.upstreamCancelled && !deps.upstreamSkipped;
		}
		const ctx = await buildJobEvalContext(run, job, plan, deps, allJobs);
		return evalJobIf(ifExpr, ctx);
	}

	/**
	 * Names what a queued job is about to execute, now that all it needs is
	 * known, and finds the pass of an earlier run that already covers it.
	 * Every job goes through here once, before it can launch.
	 */
	async function resolveJob(
		run: CIRunRow,
		plan: ParsedWorkflow,
		job: CIJobRow,
		allJobs: readonly CIJobRow[],
		decided: boolean,
	): Promise<{ specHash: string; pass?: CIJobRow }> {
		const def = plan.jobs.get(job.jobKey)!;
		const specHash = await jobSpecHash(plan, def, {
			runId: run.id,
			runsOn: job.runsOn,
			matrix: parseJsonObject<Record<string, unknown>>(job.matrixJson, {}),
			// A cell's ID ends in its index; an only cell's has none.
			index: Number(job.id.slice(`${run.id}/${job.jobKey}-`.length)),
			total: allJobs.filter((j) => j.jobKey === job.jobKey).length,
			runInputs: resolveRunInputs(run, plan),
			needs: await buildNeedsPayload(def.needs, allJobs),
			decided,
		});
		const canReuse =
			!run.fresh &&
			run.clean &&
			job.reusable &&
			// A rerun asks for the job itself, not for an earlier pass of it.
			job.attempt === 1 &&
			FULL_SHA_RE.test(run.sha.trim().toLowerCase());
		const pass = canReuse
			? ctrl.store.ci.findReusablePassingJob(run.project, run.repo, run.source, specHash)
			: undefined;
		return pass && (await outputsAtHand(pass)) ? { specHash, pass } : { specHash };
	}

	/** Whether the large outputs of a pass can be read back. If not, the job runs itself. */
	async function outputsAtHand(pass: CIJobRow): Promise<boolean> {
		try {
			await hydrateOutputs(parseJsonObject<Record<string, string>>(pass.outputsJson, {}));
			return true;
		} catch (err) {
			ctrl.store.daemonLogs.log(
				DaemonLogLevel.WARN,
				"cannot reuse a CI pass",
				{ pass: pass.id, error: fromUnknownError(err).message },
				ctrl.now(),
			);
			return false;
		}
	}

	function reusedPatch(pass: CIJobRow, now: number): Partial<CIJobRow> {
		return {
			status: "completed",
			conclusion: "success",
			nodeId: pass.nodeId,
			outputsJson: pass.outputsJson,
			stepsJson: pass.stepsJson,
			annotationsJson: pass.annotationsJson,
			summary: pass.summary || `Reused passing result from ${pass.runId} (${pass.sha.slice(0, 8)})`,
			logObjectKey: pass.logObjectKey,
			logBytesRaw: pass.logBytesRaw,
			logExpiresAt: pass.logExpiresAt,
			keepWorkspace: 0,
			reusedFromJobId: pass.id,
			reusedFromRunId: pass.runId,
			startedAt: now,
			endedAt: now,
			durationMs: pass.durationMs,
			errorMsg: "",
		};
	}

	function ruleSkippedPatch(rule: CIJobSkipRow, now: number): Partial<CIJobRow> {
		return {
			status: "completed",
			conclusion: "skipped",
			summary: formatSkipSummary(rule),
			keepWorkspace: 0,
			reusable: 0,
			skipReason: rule.reason,
			skippedBy: formatSkippedBy(rule),
			skipId: rule.id,
			startedAt: now,
			endedAt: now,
			durationMs: 0,
		};
	}

	/** The skip rules (`hotbed ci skip`) for the run's commit or tree. */
	function skipRulesFor(run: CIRunRow): readonly CIJobSkipRow[] {
		if (run.fresh || !(FULL_SHA_RE.test(run.sha) || FULL_SHA_RE.test(run.treeSha))) return [];
		return ctrl.store.ci.findMatchingSkips?.(run.project, run.repo, run.sha, run.treeSha) ?? [];
	}

	async function settleRun(run: CIRunRow): Promise<boolean> {
		// 1. Self-heal any interrupted pre-command launches, keep active CI sessions alive,
		// enforce job timeout-minutes (default 360m, board #16150), and settle finished commands.
		const jobs = ctrl.store.ci.listJobs(run.id);
		const changedGitHubJobs: string[] = [];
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
			if (job.status === "queued" && job.mergeGroup) {
				const leader = ctrl.store.ci.getJob(mergeGroup(job)!.members[0].jobId);
				if (leader.mergeGroup !== job.mergeGroup || leader.status === "completed") {
					// Another settle may already have delivered the result while
					// this pass was archiving an earlier sibling's output.
					const current = ctrl.store.ci.getJob(job.id);
					if (current.status === "queued" && current.mergeGroup === job.mergeGroup)
						splitChecks(ctrl.store.ci, [current], "merge group leader changed");
				}
			}
			if (job.status === "running" && !job.commandId && !launching.has(job.id)) {
				ctrl.store.ci.updateJob(job.id, { status: "queued" });
				continue;
			}
			if (job.status !== "running" || !job.commandId) continue;
			const recorded = ctrl.store.commands.finished(job.commandId);
			// Retirement revokes event delivery. Unlike a missed heartbeat, no
			// timeout or stop retry can get a terminal event from this worker.
			// Settle through the normal archival and DAG path, including jobs
			// stranded before this controller started (#17786).
			const retired = !recorded && job.nodeId && !ctrl.store.fleet.isMember(job.nodeId);
			if (!recorded && !retired) {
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
					// Keep the original execution backstop for missing reports and
					// long jobs. Only the worker can discount setup and base waits
					// from its capacity clock (#18579, #18604).
					const cmd = ws.viewCommandById(job.commandId);
					let reason = `job exceeded timeout-minutes (${timeoutMin}m)`;
					if (cmd?.state === CommandState.QUEUED && !cmd.startedAt) {
						// Bound stale queue reports even if the worker stops responding.
						const queuedAt = cmd.queuedAt ? Number(cmd.queuedAt) : job.startedAt;
						if (nowMs - queuedAt < CI_QUEUE_BACKSTOP_MS) continue;
						reason = `job timed out before execution: ${cmd.reason || "waiting for worker capacity"}`;
					} else if (cmd?.startedAt && nowMs - Number(cmd.startedAt) < deadlineMs) {
						continue;
					}
					try {
						await ws.stopCommandInternal(
							create(StopCommandRequestSchema, {
								id: job.commandId,
								internal: true,
								reason,
							}),
						);
					} catch {
						// best effort; will retry on next alarm tick
					}
				}
				continue;
			}

			const finished = recorded ?? {
				state: CommandState.FAILED,
				reason: `infrastructure error: node ${job.nodeId} was retired before reporting command completion`,
				endedAt: BigInt(nowMs),
				exitCode: undefined,
				seconds: 0,
			};

			// Wait for the worker's outputPusher to deliver the final chunks + EOF
			// to CommandDO before archiving the log and parsing ::hotbed-ci-result::
			// (board 16078). Bounded by OUTPUT_EOF_GRACE_MS so a dead worker or a
			// command that failed before starting never stalls the job forever.
			const output = await ctrl.commands.outputStatus(job.commandId);
			const endedAtMs = Number(finished.endedAt ?? 0n);
			const commandStarted =
				finished.exitCode !== undefined || finished.seconds > 0 || output.hasOutput;
			if (
				!retired &&
				!output.eof &&
				commandStarted &&
				endedAtMs > 0 &&
				ctrl.now() - endedAtMs < OUTPUT_EOF_GRACE_MS
			) {
				continue;
			}

			// If the workspace failed or was released due to a transient node/VM/storage
			// infrastructure error BEFORE a single byte of the job command ran, relaunch
			// cleanly on a fresh workspace (bounded by MAX_LOST_WORKSPACE_LAUNCHES) instead
			// of permanently failing the CI job red with an empty log.
			let preStartInfraExhausted = "";
			if (
				!job.mergeGroup &&
				!retired &&
				!commandStarted &&
				finished.state === CommandState.FAILED
			) {
				const liveBeforeRelaunch = ctrl.store.ci.getJob(job.id);
				if (
					liveBeforeRelaunch.status !== "running" ||
					liveBeforeRelaunch.attempt !== job.attempt ||
					liveBeforeRelaunch.commandId !== job.commandId
				) {
					continue;
				}
				const preStartLost = workspaceLostUnder(null, job.workspaceId);
				const preStartInfra = preStartLost
					? preStartLost.message
					: isPreStartWorkspaceInfraFailure(finished.reason)
						? finished.reason
						: "";
				if (preStartInfra) {
					const lostLaunches = (lostCount.get(job.id) ?? 0) + 1;
					if (lostLaunches < MAX_LOST_WORKSPACE_LAUNCHES) {
						lostCount.set(job.id, lostLaunches);
						retryAfter.set(job.id, ctrl.now() + RETRY_BACKOFF_MS);
						const staleWsId = job.workspaceId;
						const runSessionId = run.sessionId;
						ctrl.store.ci.updateJob(job.id, {
							status: "queued",
							workspaceId: "",
							commandId: "",
							nodeId: "",
							startedAt: 0,
							endedAt: 0,
							durationMs: 0,
							errorMsg: boundJobErrorMsg(
								`${preStartInfra}; launching again (${lostLaunches} of ${MAX_LOST_WORKSPACE_LAUNCHES - 1} relaunches)`,
							),
						});
						ctrl.store.daemonLogs.log(
							DaemonLogLevel.WARN,
							"ci job failed before starting due to workspace infrastructure error; launching again",
							{
								runId: run.id,
								jobId: job.id,
								workspace: staleWsId,
								nodeId: job.nodeId,
								reason: preStartInfra,
								relaunch: lostLaunches,
							},
							ctrl.now(),
						);
						if (staleWsId) {
							ctrl.waitUntil(
								(async () => {
									try {
										const wsRow = ctrl.store.workspaces.get(staleWsId);
										await ctrl.releaseWorkspace(
											staleWsId,
											`CI job ${job.id} relaunching after pre-start workspace failure`,
										);
										if (wsRow.session && wsRow.session !== runSessionId) {
											await ctrl.endSession(
												wsRow.session,
												"CI job's workspace failed before it started",
											);
										}
									} catch {
										// best effort cleanup
									}
								})(),
							);
						}
						continue;
					}
					preStartInfraExhausted = `infrastructure error, not the job's: ${preStartInfra} (each of its ${MAX_LOST_WORKSPACE_LAUNCHES} launches failed before the job started)`;
				}
			}

			const archived = await archiveCommandLogAndExtractResult(run, job);
			let conclusion = "failure";
			if (finished.state === CommandState.SUCCEEDED) conclusion = "success";
			else if (finished.state === CommandState.CANCELLED) conclusion = "cancelled";
			if (!retired && archived.envelope?.conclusion) {
				conclusion = archived.envelope.conclusion;
			}

			const rawOutputs =
				archived.envelope?.outputs ?? parseJsonObject<Record<string, string>>(job.outputsJson, {});
			const offloadedOutputs = await offloadLargeOutputs(run.id, job.id, job.attempt, rawOutputs);
			// Archiving and offloading yield to cancellation and in-place reruns.
			// Only the attempt that still owns this command can settle the job.
			const live = ctrl.store.ci.getJob(job.id);
			if (
				live.status !== "running" ||
				live.attempt !== job.attempt ||
				live.commandId !== job.commandId
			)
				continue;
			if (archived.envelope?.sha) {
				const resolved = archived.envelope.sha.trim().toLowerCase();
				if (resolved && !run.sha) {
					ctrl.store.ci.updateRun(run.id, { sha: resolved });
					run.sha = resolved;
				}
				if (resolved && !job.sha) {
					ctrl.store.ci.updateJob(job.id, { sha: resolved });
					job.sha = resolved;
				}
			}
			const endedAt = Number(finished.endedAt ?? BigInt(ctrl.now()));
			const durationMs = job.startedAt > 0 ? Math.max(0, endedAt - job.startedAt) : 0;
			// This settle has not released the job's workspace yet: one already
			// released was taken from under the running job (its node lost it,
			// its session ended), which is what cut its command short.
			const lostMidJob =
				conclusion === "success" ? null : workspaceLostUnder(null, job.workspaceId);

			const patch: Partial<CIJobRow> = {
				status: "completed",
				conclusion,
				outputsJson: JSON.stringify(offloadedOutputs),
				logObjectKey: archived.logKey || job.logObjectKey,
				logBytesRaw: archived.bytesRaw || job.logBytesRaw,
				logExpiresAt: archived.expiresAt || job.logExpiresAt,
				endedAt,
				durationMs,
				errorMsg: boundJobErrorMsg(
					preStartInfraExhausted
						? preStartInfraExhausted
						: retired
							? finished.reason
							: lostMidJob
								? `infrastructure error, not the job's: ${lostMidJob.message} while the job ran`
								: archived.envelope?.error_msg || finished.reason || "",
				),
			};
			const def = getPlan()?.jobs.get(job.jobKey);
			// A runner from before reads_run leaves its actions unknown.
			if (archived.envelope?.reads_run ?? (!def || runsOpaqueAction(def))) patch.reusable = 0;
			if (archived.envelope?.steps) {
				patch.stepsJson = JSON.stringify(archived.envelope.steps);
			}
			if (archived.envelope?.annotations) {
				patch.annotationsJson = JSON.stringify(boundJobAnnotations(archived.envelope.annotations));
			}
			if (archived.envelope?.summary) {
				patch.summary = boundJobSummary(archived.envelope.summary);
			}
			const group = mergeGroup(job);
			if (group) {
				const members = currentMembers(ctrl.store.ci, job);
				const leader = members.find((m) => m.id === job.id);
				if (!leader || leader.commandId !== job.commandId) continue;
				const result = archived.envelope;
				const testedSha =
					result?.job_id === job.id &&
					result.run_id === run.id &&
					result.attempt === job.attempt &&
					result.sha &&
					FULL_SHA_RE.test(result.sha)
						? result.sha
						: "";
				const passed = Boolean(
					testedSha &&
					finished.state === CommandState.SUCCEEDED &&
					result?.conclusion === "success",
				);
				ctrl.store.ci.recordMergeAttempt(
					run,
					{ ...job, ...patch, conclusion: passed ? "success" : "failure" },
					testedSha,
				);
				if (members.length === group.members.length && passed) {
					group.testedSha = testedSha;
					patch.mergeGroup = toJsonString(CIMergeGroupSchema, group);
					patch.startedAt = job.startedAt;
					patch.nodeId = job.nodeId;
					patch.summary = `Tested merge ${testedSha} of ${group.members.map((m) => m.ref).join(", ")}\n${patch.summary ?? ""}`;
					for (const m of members) ctrl.store.ci.updateJob(m.id, patch);
					for (const m of members) {
						if (m.id !== job.id) scheduleGitHubSync(ctrl.store.ci.getRun(m.runId), [m.id]);
					}
				} else {
					splitChecks(ctrl.store.ci, members, patch.errorMsg || "merge group did not pass intact");
					if (
						members.length === group.members.length &&
						job.attempt === 1 &&
						result?.merge_conflict &&
						result.job_id === job.id &&
						result.run_id === run.id &&
						result.attempt === job.attempt &&
						result.conclusion === "failure" &&
						finished.state === CommandState.FAILED
					) {
						retryCompatibleChecks(ctrl.store.ci, group, result.merge_conflict);
					}
				}
			} else {
				forgetRetries(job.id);
				ctrl.store.ci.updateJob(job.id, patch);
				if (conclusion === "failure") notifyFailure({ jobId: job.id });
			}
			changedGitHubJobs.push(job.id);

			// Release passed/skipped workspaces immediately; preserve failed workspaces when keep_on_fail is set for `hotbed shell` debugging!
			const shouldKeep =
				Boolean(job.keepWorkspace) ||
				Boolean(run.keepWorkspace) ||
				(!group && conclusion === "failure" && Boolean(run.keepOnFail));
			if (job.workspaceId && !shouldKeep) {
				const wsId = job.workspaceId;
				const runSessionId = run.sessionId;
				ctrl.waitUntil(
					(async () => {
						try {
							const wsRow = ctrl.store.workspaces.get(wsId);
							await ctrl.releaseWorkspace(wsId, `CI job ${job.id} completed (${conclusion})`);
							if (wsRow.session && wsRow.session !== runSessionId) {
								await ctrl.endSession(wsRow.session, "CI job completed");
							}
						} catch {
							// best effort cleanup
						}
					})(),
				);
			}
		}

		// 2. Evaluate job-level `if:` expressions, upstream failure/cancellation/skip
		// propagation (board #16994), and dynamic `fromJson(...)` matrix expansion
		// (board #17003) before workspace creation or node placement.
		// Loop to a fixed point so skipping or expanding an upstream job immediately
		// cascades in the same settle pass.
		const planForIf = getPlan();
		let ghStateFetched = false;
		let ghStateForRun: GitHubCommitCIState | null = null;
		const getRunGitHubState = async (): Promise<GitHubCommitCIState | null> => {
			if (ghStateFetched) return ghStateForRun;
			ghStateFetched = true;
			if (!shouldDedupWithGitHub(run)) return null;
			const webhook = ctrl.store.ci.tryGetWebhook(run.webhookId);
			if (!webhook) return null;
			ghStateForRun = await getGitHubCommitCIStateForWebhook(webhook, run.sha);
			return ghStateForRun;
		};
		// Resolving a job yields to cancellation, skips and reruns, of it and of
		// what it needs: the answer counts only if all of them stand as they did.
		const unchangedSince = (job: CIJobRow, seen: readonly CIJobRow[]): boolean => {
			const keys = planForIf ? computeUpstreamSet(planForIf, job.jobKey) : new Set<string>();
			const state = (rows: readonly CIJobRow[]) =>
				rows
					.filter((j) => j.id === job.id || (j.jobKey !== job.jobKey && keys.has(j.jobKey)))
					.map((j) => `${j.id}#${j.attempt} ${j.status} ${j.id === job.id ? j.specHash : ""}`)
					.sort()
					.join();
			return state(ctrl.store.ci.listJobs(run.id)) === state(seen);
		};
		let mutatedAny = true;
		while (mutatedAny) {
			mutatedAny = false;
			const updatedJobs = ctrl.store.ci.listJobs(run.id);
			for (const job of updatedJobs) {
				if (job.status !== "queued" || launching.has(job.id)) continue;
				if (shouldDedupWithGitHub(run, job)) {
					const ghState = await getRunGitHubState();
					if (ghState) {
						const isUnexpanded = isUnexpandedDynamicMatrixPlaceholder(planForIf, run.id, job);
						const match = isUnexpanded
							? matchGitHubWorkflowDeduplication(ghState, {
									workflowFile: run.workflowFile,
									workflowName: run.workflowName,
									event: run.event,
								})
							: matchGitHubJobDeduplication(ghState, {
									workflowFile: run.workflowFile,
									workflowName: run.workflowName,
									event: run.event,
									jobKey: job.jobKey,
									jobName: job.name,
								});
						if (match) {
							markJobDedupSkipped(job, match.reason, ctrl.now());
							changedGitHubJobs.push(job.id);
							mutatedAny = true;
							continue;
						}
					}
				}
				const deps = jobDepsReady(job, updatedJobs);
				if (!deps.ready) continue;
				if (!job.specHash) {
					try {
						await buildNeedsPayload(parseJsonObject<string[]>(job.needsJson, []), updatedJobs);
					} catch (err) {
						if (!(err instanceof LostOutput)) throw err;
						const endedAt = ctrl.now();
						ctrl.store.ci.updateJob(job.id, {
							status: "completed",
							conclusion: "failure",
							startedAt: endedAt,
							endedAt,
							errorMsg: err.message,
						});
						changedGitHubJobs.push(job.id);
						mutatedAny = true;
						continue;
					}
				}
				const cond = await evaluateJobIfCondition(run, job, planForIf, deps, updatedJobs);
				const shouldSkip =
					cond === false ||
					(cond === null &&
						(deps.upstreamCancelled || deps.upstreamFailed || deps.upstreamSkipped));
				if (shouldSkip) {
					const skipAt = ctrl.now();
					ctrl.store.ci.updateJob(job.id, {
						status: "completed",
						conclusion: "skipped",
						startedAt: skipAt,
						endedAt: skipAt,
						durationMs: 0,
					});
					changedGitHubJobs.push(job.id);
					mutatedAny = true;
					continue;
				}
				// Evaluate dynamic `strategy.max-parallel: ${{ ... }}` expressions once
				// upstream `needs:` are complete (using hydrated R2 outputs if needed).
				const jobDef = planForIf?.jobs.get(job.jobKey);
				let cachedEvalCtx: JobIfContext | undefined;
				const mpCacheKey = `${run.id}/${job.jobKey}`;
				if (typeof jobDef?.maxParallel === "string" && !resolvedMaxParallel.has(mpCacheKey)) {
					cachedEvalCtx = await buildJobEvalContext(run, job, planForIf, deps, updatedJobs);
					const evaluated = coercePositiveInt(evalExprValue(jobDef.maxParallel, cachedEvalCtx));
					if (evaluated !== undefined) {
						resolvedMaxParallel.set(mpCacheKey, evaluated);
					}
				}
				// Expand dynamic strategy.matrix (e.g. `include: ${{ fromJson(needs.changes.outputs.linux) }}`)
				// once upstream `needs:` are complete. The unexpanded placeholder always has
				// id `${run.id}/${job.jobKey}` and expanded legs always get `-0`, `-1`, ...
				// so a job is expanded at most once.
				if (
					jobDef?.hasDynamicMatrix &&
					job.id === `${run.id}/${job.jobKey}` &&
					job.matrixJson === "{}"
				) {
					const strategy =
						jobDef.rawJob.strategy &&
						typeof jobDef.rawJob.strategy === "object" &&
						!Array.isArray(jobDef.rawJob.strategy)
							? (jobDef.rawJob.strategy as Record<string, unknown>)
							: undefined;
					if (strategy) {
						const evalCtx =
							cachedEvalCtx ?? (await buildJobEvalContext(run, job, planForIf, deps, updatedJobs));
						const combos = expandDynamicMatrix(strategy, (expr) => evalExprValue(expr, evalCtx));
						if (combos !== null) {
							if (combos.length === 0) {
								const skipAt = ctrl.now();
								ctrl.store.ci.updateJob(job.id, {
									status: "completed",
									conclusion: "skipped",
									startedAt: skipAt,
									endedAt: skipAt,
									durationMs: 0,
								});
								changedGitHubJobs.push(job.id);
								mutatedAny = true;
								break;
							}
							const legs = combos.map((mat, i): CIJobRow => {
								const interpolated = interpolateMatrixExpr(jobDef.name, mat, combos.length, i);
								return {
									...job,
									id: `${run.id}/${job.jobKey}-${i}`,
									name:
										Object.keys(mat).length > 0 && interpolated === jobDef.name
											? `${jobDef.name} (${formatMatrixLabel(mat)})`
											: interpolated,
									runsOn: jobDef.runsOn
										.map((r) => interpolateMatrixExpr(r, mat, combos.length, i))
										.join(","),
									matrixJson: JSON.stringify(mat),
									githubCheckRunId: "",
									sha: run.sha.trim().toLowerCase() || job.sha,
								};
							});
							const others = updatedJobs.filter((j) => j.id !== job.id);
							const rules = skipRulesFor(run);
							const expandNow = ctrl.now();
							for (const leg of legs) {
								const { specHash, pass } = await resolveJob(
									run,
									planForIf!,
									leg,
									[...others, ...legs],
									cond !== null,
								);
								const rule = pass ? undefined : findMatchingSkipRule(rules, run.workflowName, leg);
								Object.assign(
									leg,
									{ specHash },
									pass && reusedPatch(pass, expandNow),
									rule && ruleSkippedPatch(rule, expandNow),
								);
							}
							if (unchangedSince(job, updatedJobs)) {
								ctrl.store.ci.deleteJob(job.id);
								for (const leg of legs) {
									ctrl.store.ci.upsertJob(leg);
									changedGitHubJobs.push(leg.id);
								}
							}
							mutatedAny = true;
							break;
						}
					}
				}
				if (job.specHash || !jobDef) continue;
				const { specHash, pass } = await resolveJob(
					run,
					planForIf!,
					job,
					updatedJobs,
					cond !== null && !isUnexpandedDynamicMatrixPlaceholder(planForIf, run.id, job),
				);
				if (!unchangedSince(job, updatedJobs)) continue;
				ctrl.store.ci.updateJob(job.id, {
					specHash,
					...(pass && reusedPatch(pass, ctrl.now())),
				});
				if (pass) {
					changedGitHubJobs.push(job.id);
					mutatedAny = true;
				}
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
			const runPrefix = `${run.id}/`;
			for (const k of resolvedMaxParallel.keys()) {
				if (k.startsWith(runPrefix)) resolvedMaxParallel.delete(k);
			}
			scheduleGitHubSync(run, changedGitHubJobs.length > 0 ? changedGitHubJobs : undefined);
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
		if (changedGitHubJobs.length > 0) {
			scheduleGitHubSync(run, changedGitHubJobs);
		}
		return true;
	}

	function resolveRunConcurrency(
		run: CIRunRow,
		plan?: ParsedWorkflow | null,
	): { group: string; cancelInProgress: boolean } | null {
		let p = plan;
		if (p === undefined) {
			try {
				p = parseWorkflowPlan(run.workflowYaml, run.workflowName);
			} catch {
				p = null;
			}
		}
		const conc = p?.concurrency;
		if (!conc) return null;
		const runEnv = parseJsonObject<Record<string, string>>(run.extraEnvJson, {});
		const runInputs = resolveRunInputs(run, p ?? null);
		const ctx: JobIfContext = {
			github: {
				event_name: run.event || "workflow_dispatch",
				ref: run.ref || "",
				ref_name: (run.ref || "").replace(/^refs\/heads\//, "").replace(/^refs\/tags\//, ""),
				sha: run.sha || "",
				actor: run.actor || "",
				repository: run.githubRepo || run.repo || "",
				workflow: run.workflowName || "",
			},
			needs: {},
			matrix: {},
			env: runEnv,
			inputs: runInputs,
			upstreamFailed: false,
			upstreamCancelled: false,
		};
		const group = evalExprTemplate(conc.group, ctx)?.trim();
		if (!group) return null;
		const cancelInProgress = evalBoolExpr(conc.cancelInProgress, ctx) ?? false;
		return { group, cancelInProgress };
	}

	/**
	 * Enforces GitHub Actions workflow-level `concurrency:` groups across active
	 * runs (board #17256):
	 * - `cancel-in-progress: true`: cancels all older active runs in the group.
	 * - `cancel-in-progress: false`: keeps the oldest active run executing,
	 *   cancels intermediate pending runs so at most 1 latest pending run waits,
	 *   and returns that pending run ID in `blockedRunIds` so it does not launch
	 *   jobs until the active run in its group completes.
	 */
	async function enforceConcurrencyForActiveRuns(
		activeRuns: readonly CIRunRow[],
	): Promise<{ active: CIRunRow[]; blockedRunIds: Set<string> }> {
		const groups = new Map<
			string,
			Array<{ run: CIRunRow; group: string; cancelInProgress: boolean }>
		>();
		for (const run of activeRuns) {
			const c = resolveRunConcurrency(run);
			if (!c) continue;
			const key = `${run.project}\0${c.group.toLowerCase()}`;
			let arr = groups.get(key);
			if (!arr) {
				arr = [];
				groups.set(key, arr);
			}
			arr.push({ run, group: c.group, cancelInProgress: c.cancelInProgress });
		}
		const cancelledIds = new Set<string>();
		const blockedRunIds = new Set<string>();
		for (const entries of groups.values()) {
			if (entries.length <= 1) continue;
			entries.sort((a, b) => a.run.createdAt - b.run.createdAt || a.run.id.localeCompare(b.run.id));
			const newest = entries[entries.length - 1];
			if (newest.cancelInProgress) {
				for (let i = 0; i < entries.length - 1; i++) {
					const stale = entries[i].run;
					cancelledIds.add(stale.id);
					try {
						await cancelRunInternal(
							stale.id,
							`Superseded by newer run ${newest.run.id} in concurrency group "${newest.group}"`,
						);
					} catch {
						// best effort
					}
				}
			} else {
				// Keep entries[0] running and entries[last] pending (blocked until entries[0] completes).
				// Cancel any intermediate queued runs between them (GitHub Actions concurrency semantics).
				for (let i = 1; i < entries.length - 1; i++) {
					const mid = entries[i].run;
					cancelledIds.add(mid.id);
					try {
						await cancelRunInternal(
							mid.id,
							`Superseded while queued by newer run ${newest.run.id} in concurrency group "${newest.group}"`,
						);
					} catch {
						// best effort
					}
				}
				blockedRunIds.add(newest.run.id);
			}
		}
		return {
			active: activeRuns.filter((r) => !cancelledIds.has(r.id)),
			blockedRunIds,
		};
	}

	function jobArch(job: CIJobRow): string {
		const overrides = parseJsonObject<CIJobOverrides>(job.overridesJson, {});
		return overrides.arch || placementFromRunsOn(job.runsOn).arch;
	}

	/**
	 * Fast synchronous pre-check before spending a MAX_LAUNCHES_PER_TICK slot:
	 * returns false when fleet nodes exist and NONE of the online, non-draining
	 * nodes can satisfy the job's required os/arch/runtime/node. This prevents
	 * jobs targeting an offline architecture (e.g. offline `mac` for darwin/arm64)
	 * from consuming every launch slot on every tick and starving placeable runs.
	 */
	function hasCapableOnlineNode(job: CIJobRow): boolean {
		if (!ctrl.store.fleet?.list || typeof ctrl.withOnline !== "function") return true;
		const rows = ctrl.store.fleet.list();
		if (rows.length === 0) return true;
		const overrides = parseJsonObject<CIJobOverrides>(job.overridesJson, {});
		const base = placementFromRunsOn(job.runsOn);
		const reqOS = base.os;
		const reqArch = overrides.arch || base.arch;
		const reqRuntime = base.runtime;
		for (const nr of rows) {
			const node = ctrl.withOnline(nr.node);
			// Minimal mock nodes in unit tests omit id/hostname/online; treat as capable.
			if (!node.id && !node.hostname) return true;
			if (!node.online || node.draining || node.reserved) continue;
			const res = node.resources;
			if (res) {
				if (reqOS && res.os && res.os !== reqOS) continue;
				if (reqArch && res.arch && res.arch !== reqArch) continue;
				if (reqRuntime && res.runtimes?.length > 0 && !res.runtimes.includes(reqRuntime)) continue;
			}
			return true;
		}
		return false;
	}

	// Give PRs first access to contested architectures, but return an aged
	// schedule to the normal fair queue even under continuous PR traffic.
	function deferToPRs(run: CIRunRow, nowMs: number): boolean {
		return run.event === "schedule" && nowMs - run.createdAt < 30 * 60_000;
	}

	interface DispatchTick {
		nowMs: number;
		runs: CIRunRow[];
		launched: Set<string>;
		pendingPRArches?: Set<string>;
		pendingPriorityByArch?: Map<string, number>;
		scheduledRunning: number;
	}

	function coercePositiveInt(val: unknown): number | undefined {
		const n =
			typeof val === "number" ? val : typeof val === "string" ? Number(val.trim()) : Number.NaN;
		return Number.isFinite(n) && n >= 1 ? Math.floor(n) : undefined;
	}

	function resolveJobMaxParallel(
		run: CIRunRow,
		job: CIJobRow,
		plan: ParsedWorkflow | null,
		allJobs: CIJobRow[],
	): number | undefined {
		const jobDef = plan?.jobs.get(job.jobKey);
		if (!jobDef || jobDef.maxParallel === undefined) return undefined;
		if (typeof jobDef.maxParallel === "number") return jobDef.maxParallel;
		const cacheKey = `${run.id}/${job.jobKey}`;
		const cached = resolvedMaxParallel.get(cacheKey);
		if (cached !== undefined) return cached;
		// Synchronous fallback (e.g. DO cold start between settleRun and dispatchRun)
		// using inline needs outputs, inputs, github, and env.
		const needs = parseJsonObject<string[]>(job.needsJson, []);
		const needsPayload: Record<string, { result: string; outputs: Record<string, string> }> = {};
		for (const depKey of needs) {
			const depLegs = allJobs.filter((j) => j.jobKey === depKey);
			let depResult = "success";
			let allSkipped = depLegs.length > 0;
			const merged: Record<string, string> = {};
			for (const leg of depLegs) {
				Object.assign(merged, parseJsonObject<Record<string, string>>(leg.outputsJson, {}));
				if (leg.conclusion !== "skipped") allSkipped = false;
				if (leg.conclusion === "failure") depResult = "failure";
				else if (leg.conclusion === "cancelled" && depResult === "success") {
					depResult = "cancelled";
				}
			}
			if (allSkipped) depResult = "skipped";
			needsPayload[depKey] = { result: depResult, outputs: merged };
		}
		const runEnv = parseJsonObject<Record<string, string>>(run.extraEnvJson, {});
		const overrides = parseJsonObject<CIJobOverrides>(job.overridesJson, {});
		const syncCtx: JobIfContext = {
			github: {
				event_name: run.event,
				ref: run.ref,
				ref_name: run.ref.replace(/^refs\/(heads|tags)\//, ""),
				sha: run.sha,
				actor: run.actor,
				repository: run.githubRepo || run.repo,
				workflow: run.workflowName,
			},
			needs: needsPayload,
			matrix: parseJsonObject<Record<string, unknown>>(job.matrixJson, {}),
			env: {
				...toStringEnvMap(plan?.workflowEnv),
				...toStringEnvMap(jobDef.rawJob.env),
				...runEnv,
				...overrides.extraEnv,
			},
			inputs: resolveRunInputs(run, plan),
			upstreamFailed: false,
			upstreamCancelled: false,
			upstreamSkipped: false,
		};
		const evaluated = coercePositiveInt(evalExprValue(jobDef.maxParallel, syncCtx));
		if (evaluated !== undefined) {
			resolvedMaxParallel.set(cacheKey, evaluated);
		}
		return evaluated;
	}

	function dispatchRun(run: CIRunRow, tick?: DispatchTick): boolean {
		// Eager starts (including cron runs, reruns and skips) don't
		// see competing workflows. Only admit scheduled jobs in the global pass.
		if (run.event === "schedule" && !tick) return false;
		// Dispatch queued DAG nodes whose `needs:` are now complete, paced asynchronously so DO alarms never block.
		const updatedJobs = ctrl.store.ci.listJobs(run.id);
		const nowForRetry = ctrl.now();
		pruneStaleLaunching(nowForRetry);
		const batchSet = tick?.launched ?? new Set<string>();
		const globalRunning = ctrl.store.ci.runningJobs().length + launching.size + batchSet.size;
		let runningCount = 0;
		const activeByJobKey = new Map<string, number>();
		for (const j of updatedJobs) {
			if (j.status === "running" || launching.has(j.id) || batchSet.has(j.id)) {
				runningCount++;
				if (j.mergeGroup && mergeGroup(j)?.members[0].jobId !== j.id) continue;
				activeByJobKey.set(j.jobKey, (activeByJobKey.get(j.jobKey) ?? 0) + 1);
			}
		}
		const toLaunch: CIJobRow[] = [];
		let parsedPlan: ParsedWorkflow | null | undefined;
		const getDispatchPlan = (): ParsedWorkflow | null => {
			if (parsedPlan !== undefined) return parsedPlan;
			try {
				parsedPlan = parseWorkflowPlan(run.workflowYaml, run.workflowName);
			} catch {
				parsedPlan = null;
			}
			return parsedPlan;
		};
		for (const job of updatedJobs) {
			if (job.status !== "queued") continue;
			if (job.mergeGroup && mergeGroup(job)?.members[0].jobId !== job.id) continue;
			const deps = jobDepsReady(job, updatedJobs);
			if (!deps.ready) continue;
			if (deps.upstreamCancelled || deps.upstreamFailed || deps.upstreamSkipped) {
				const ifExpr = getDispatchPlan()?.jobs.get(job.jobKey)?.ifExpr ?? "";
				if (!ifExpr) continue;
			}
			// Settling has yet to look for a pass of it.
			if (!job.specHash && getDispatchPlan()?.jobs.has(job.jobKey)) continue;
			// A busy PR keeps its place through retry backoff and asynchronous
			// placement. Sorting alone would let a smaller nightly job grab the
			// newly freed worker before the PR could retry. Empty arch matches all.
			if (run.event === "pull_request") tick?.pendingPRArches?.add(jobArch(job));
			if (tick?.pendingPRArches?.size && deferToPRs(run, tick.nowMs)) {
				const arch = jobArch(job);
				if (!arch || tick.pendingPRArches.has("") || tick.pendingPRArches.has(arch)) continue;
			}
			// A higher-priority session's CI job keeps its place on a contested arch
			// through retry backoff and asynchronous placement (#20245).
			const myPriority = runPriority(run);
			if (tick?.pendingPriorityByArch) {
				const arch = jobArch(job);
				if (myPriority > 0) {
					const prev = tick.pendingPriorityByArch.get(arch) ?? -Infinity;
					if (myPriority > prev) tick.pendingPriorityByArch.set(arch, myPriority);
				}
				const blockedBy = Math.max(
					tick.pendingPriorityByArch.get(arch) ?? -Infinity,
					tick.pendingPriorityByArch.get("") ?? -Infinity,
					arch === "" ? Math.max(...tick.pendingPriorityByArch.values(), -Infinity) : -Infinity,
				);
				if (blockedBy > myPriority) continue;
			}
			// Always yield scheduled background CI when an interactive human/agent
			// session is actively waiting for capacity on a matching architecture (#19101).
			if (run.event === "schedule" && ctrl.capacityWaiters.waitingFor(jobArch(job))) {
				continue;
			}
			if (launching.has(job.id) || batchSet.has(job.id)) continue;
			if ((retryAfter.get(job.id) ?? 0) > nowForRetry) continue;
			if (!hasCapableOnlineNode(job)) continue;
			const maxParallel = resolveJobMaxParallel(run, job, getDispatchPlan(), updatedJobs);
			if (maxParallel !== undefined && (activeByJobKey.get(job.jobKey) ?? 0) >= maxParallel) {
				continue;
			}
			const maxRunConcurrent =
				run.event === "schedule"
					? MAX_CONCURRENT_SCHEDULED_JOBS_PER_RUN
					: MAX_CONCURRENT_JOBS_PER_RUN;
			if (
				globalRunning + toLaunch.length >= MAX_TOTAL_CONCURRENT_CI_JOBS ||
				(run.event === "schedule" &&
					(tick?.scheduledRunning ?? 0) + toLaunch.length >=
						MAX_TOTAL_CONCURRENT_SCHEDULED_CI_JOBS) ||
				runningCount >= maxRunConcurrent ||
				toLaunch.length >= 1
			) {
				continue;
			}
			if (
				!reserveCheck(
					ctrl.store.ci,
					run,
					job,
					getDispatchPlan(),
					updatedJobs,
					nowForRetry,
					(id) => launching.has(id) || batchSet.has(id) || (retryAfter.get(id) ?? 0) > nowForRetry,
					tick?.runs,
				)
			)
				continue;
			toLaunch.push(job);
			batchSet.add(job.id);
			if (run.event === "schedule" && tick) tick.scheduledRunning++;
			runningCount++;
			activeByJobKey.set(job.jobKey, (activeByJobKey.get(job.jobKey) ?? 0) + 1);
		}
		if (toLaunch.length === 0) return false;
		for (const j of toLaunch) {
			ctrl.waitUntil(launchJob(run, j, getDispatchPlan()));
		}
		return true;
	}

	async function advanceRun(run: CIRunRow, allowLaunch = true): Promise<void> {
		const stillActive = await settleRun(run);
		if (stillActive && allowLaunch) {
			dispatchRun(run);
		}
	}

	async function settleCI(): Promise<void> {
		const nowMs = ctrl.now();
		if (settleStartedAt > 0 && nowMs - settleStartedAt < TICK_STALE_MS) return;
		if (settleStartedAt > 0) {
			ctrl.store.daemonLogs.log(
				DaemonLogLevel.WARN,
				"recovering stale CI settle lock",
				{ ageMs: nowMs - settleStartedAt },
				nowMs,
			);
		}
		const myStart = nowMs;
		settleStartedAt = myStart;
		try {
			pruneStaleLaunching(nowMs);
			const active = ctrl.store.ci.activeRuns();
			for (const run of active) {
				try {
					await settleRun(run);
				} catch (err) {
					ctrl.store.daemonLogs.log(
						DaemonLogLevel.WARN,
						"ci settleRun failed",
						{ runId: run.id, err: fromUnknownError(err).message },
						ctrl.now(),
					);
				}
			}
		} finally {
			if (settleStartedAt === myStart) settleStartedAt = 0;
		}
	}

	async function tickCI(): Promise<void> {
		const nowMs = ctrl.now();
		if (tickStartedAt > 0 && nowMs - tickStartedAt < TICK_STALE_MS) return;
		if (tickStartedAt > 0) {
			ctrl.store.daemonLogs.log(
				DaemonLogLevel.WARN,
				"recovering stale CI tick lock",
				{ ageMs: nowMs - tickStartedAt },
				nowMs,
			);
		}
		const myStart = nowMs;
		tickStartedAt = myStart;
		try {
			pruneStaleLaunching(nowMs);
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
					const ref = wf.defaultRef || "refs/heads/main";
					const { plan, rawYaml } = await registeredWorkflow(wf, ref, true, nowMs);
					// A push may have removed the schedule since this slot was queued.
					if (!plan.triggers.crons.length) continue;
					const run = await createAndLaunchRun({
						plan,
						rawYaml,
						project: wf.project,
						repo: wf.repo,
						workflowFile: wf.workflowFile,
						ref,
						sha: "",
						event: "schedule",
						actor: "schedule",
						jobFilter: "",
						excludeJobs: parseJsonObject<string[]>(wf.excludeJobsJson, []),
						extraEnv: {},
						keepOnFail: Boolean(wf.keepOnFail),
						keepWorkspace: false,
						fresh: true,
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
					ctrl.store.failureWatches.recordFailure(
						{ project: wf.project, workflow: wf.name },
						ciStartFailure(wf.defaultRef, wf.nextAt, nowMs, fromUnknownError(err).message),
					);
				}
			}

			// 2. Settle finished jobs across all active runs first so freed global slots
			// are immediately available for dispatch in the same tick.
			const active = ctrl.store.ci.activeRuns();
			const remaining: CIRunRow[] = [];
			for (const run of active) {
				try {
					if (await settleRun(run)) {
						remaining.push(run);
					}
				} catch (err) {
					ctrl.store.daemonLogs.log(
						DaemonLogLevel.WARN,
						"ci settleRun failed",
						{ runId: run.id, err: fromUnknownError(err).message },
						ctrl.now(),
					);
					remaining.push(run);
				}
			}

			// 3. Enforce workflow-level concurrency groups, then fairly dispatch up to
			// MAX_LAUNCHES_PER_TICK new CI jobs per tick in round-robin order
			// prioritizing active runs with the fewest running/launching jobs.
			if (remaining.length > 0) {
				const { active: surviving, blockedRunIds } =
					await enforceConcurrencyForActiveRuns(remaining);
				const dispatchable = surviving.filter((r) => !blockedRunIds.has(r.id));
				if (dispatchable.length > 0) {
					const scheduledRunIds = new Set(
						active.filter((r) => r.event === "schedule").map((r) => r.id),
					);
					const runLoad = new Map<string, number>();
					let scheduledRunning = 0;
					for (const j of ctrl.store.ci.runningJobs()) {
						runLoad.set(j.runId, (runLoad.get(j.runId) ?? 0) + 1);
						if (scheduledRunIds.has(j.runId)) scheduledRunning++;
					}
					for (const jobId of launching.keys()) {
						const slash = jobId.indexOf("/");
						if (slash > 0) {
							const rId = jobId.slice(0, slash);
							runLoad.set(rId, (runLoad.get(rId) ?? 0) + 1);
							if (scheduledRunIds.has(rId)) scheduledRunning++;
						}
					}
					// A round reaches schedules only after trying all PRs, so we
					// know which architectures they need without rereading job rows.
					const prioritizePRs =
						dispatchable.some((run) => deferToPRs(run, nowMs)) &&
						dispatchable.some((run) => run.event === "pull_request");
					const tick: DispatchTick = {
						nowMs,
						runs: dispatchable,
						launched: new Set(),
						pendingPRArches: prioritizePRs ? new Set() : undefined,
						pendingPriorityByArch: new Map(),
						scheduledRunning,
					};
					let scheduledLaunched = 0;
					for (let round = 0; round < MAX_LAUNCHES_PER_TICK; round++) {
						dispatchable.sort((a, b) => {
							const pDiff = runPriority(b) - runPriority(a);
							if (pDiff !== 0) return pDiff;
							if (prioritizePRs) {
								const priority = Number(deferToPRs(a, nowMs)) - Number(deferToPRs(b, nowMs));
								if (priority) return priority;
							}
							const diff = (runLoad.get(a.id) ?? 0) - (runLoad.get(b.id) ?? 0);
							return diff !== 0 ? diff : a.createdAt - b.createdAt;
						});
						let launchedAny = false;
						for (const run of dispatchable) {
							if (
								run.event === "schedule" &&
								(scheduledLaunched >= MAX_SCHEDULED_LAUNCHES_PER_TICK ||
									tick.scheduledRunning >= MAX_TOTAL_CONCURRENT_SCHEDULED_CI_JOBS)
							) {
								continue;
							}
							if (dispatchRun(run, tick)) {
								runLoad.set(run.id, (runLoad.get(run.id) ?? 0) + 1);
								if (run.event === "schedule") scheduledLaunched++;
								launchedAny = true;
								break;
							}
						}
						if (!launchedAny) break;
					}
				}
			}
		} finally {
			if (tickStartedAt === myStart) tickStartedAt = 0;
		}
	}

	function toProtoRun(
		row: CIRunRow,
		meta?: {
			estimatedDurationMs?: number;
			counts?: {
				total: number;
				completed: number;
				running: number;
				failed: number;
				reused?: number;
				skipped?: number;
			};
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
			treeSha: row.treeSha,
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
			webhookId: row.webhookId,
			githubRepo: row.githubRepo,
			githubPrNumber: row.githubPrNumber,
			clean: Boolean(row.clean),
			jobsReused: meta?.counts?.reused ?? 0,
			jobsSkipped: meta?.counts?.skipped ?? 0,
		});
	}

	function toProtoJob(row: CIJobRow, estimatedDurationMs = 0, summaryOverride?: string): CIJob {
		const needs = parseJsonObject<string[]>(row.needsJson, []);
		const rawMatrix = parseJsonObject<Record<string, unknown>>(row.matrixJson, {});
		const matrix: Record<string, string> = {};
		for (const [k, v] of Object.entries(rawMatrix)) {
			if (typeof v === "string" || typeof v === "number" || typeof v === "boolean") {
				matrix[k] = String(v);
			} else if (v !== null && v !== undefined) {
				matrix[k] = JSON.stringify(v);
			}
		}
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
			summary: summaryOverride !== undefined ? summaryOverride : boundJobSummary(row.summary),
			logObjectKey: row.logObjectKey,
			logBytesRaw: BigInt(row.logBytesRaw),
			logExpiresAt: BigInt(row.logExpiresAt),
			keepWorkspace: Boolean(row.keepWorkspace),
			startedAt: BigInt(row.startedAt),
			endedAt: BigInt(row.endedAt),
			durationMs: BigInt(row.durationMs),
			errorMsg: boundJobErrorMsg(row.errorMsg),
			estimatedDurationMs: BigInt(estimatedDurationMs),
			githubCheckRunId: row.githubCheckRunId,
			specHash: row.specHash,
			reusable: Boolean(row.reusable),
			reusedFromJobId: row.reusedFromJobId,
			reusedFromRunId: row.reusedFromRunId,
			mergeGroup: mergeGroup(row),
			skipReason: row.skipReason,
			skippedBy: row.skippedBy,
			skipId: row.skipId,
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

	const CI_ARTIFACT_DOWNLOAD_TOKEN_TTL_MS = 15 * 60_000;
	const COMPLETED_RUN_ARTIFACTS_CACHE_TTL_MS = 60_000;
	const COMPLETED_RUN_ARTIFACTS_CACHE_MAX = 200;
	const completedRunArtifactsCache = new Map<string, { cachedAtMs: number; items: CIArtifact[] }>();

	function cacheCompletedRunArtifacts(runId: string, nowMs: number, items: CIArtifact[]): void {
		completedRunArtifactsCache.delete(runId);
		if (completedRunArtifactsCache.size >= COMPLETED_RUN_ARTIFACTS_CACHE_MAX) {
			const oldest = completedRunArtifactsCache.keys().next().value;
			if (oldest !== undefined) completedRunArtifactsCache.delete(oldest);
		}
		completedRunArtifactsCache.set(runId, {
			cachedAtMs: nowMs,
			items: items.map((a) =>
				create(CIArtifactSchema, {
					runId: a.runId,
					name: a.name,
					sizeBytes: a.sizeBytes,
					uploadedAt: a.uploadedAt,
					expiresAt: a.expiresAt,
				}),
			),
		});
	}

	function artifactDownloadURL(safeRun: string, safeName: string): string {
		const path = `/ci-artifacts/${ctrl.clusterId}/${safeRun}/${safeName}`;
		const origin = (ctrl.store.meta.get("public_origin") ?? "").replace(/\/+$/, "");
		return origin ? `${origin}${path}` : path;
	}

	async function listRunArtifacts(
		runId: string,
		includeTokens: boolean,
		completedRun = false,
	): Promise<CIArtifact[]> {
		if (!gcBucket) return [];
		const nowMs = ctrl.now();
		if (!includeTokens && completedRun) {
			const cached = completedRunArtifactsCache.get(runId);
			if (cached && nowMs - cached.cachedAtMs < COMPLETED_RUN_ARTIFACTS_CACHE_TTL_MS) {
				return cached.items
					.filter((a) => a.expiresAt === 0n || Number(a.expiresAt) > nowMs)
					.map((a) => clone(CIArtifactSchema, a));
			}
		}
		const safeRun = sanitizeKey(runId);
		const prefix = `${DEFAULT_CI_R2_PREFIX}/${ctrl.clusterId}/artifacts/${safeRun}/`;
		let downloadToken = "";
		if (includeTokens && artifactSecret) {
			downloadToken = await signCIArtifactReadToken(
				artifactSecret,
				ctrl.clusterId,
				safeRun,
				nowMs + CI_ARTIFACT_DOWNLOAD_TOKEN_TTL_MS,
			);
		}
		const artifacts: CIArtifact[] = [];
		let cursor: string | undefined;
		for (let pageIdx = 0; pageIdx < 10; pageIdx++) {
			const page = await gcBucket.list({
				prefix,
				cursor,
				limit: 1000,
				include: ["customMetadata"],
			});
			for (const obj of page.objects) {
				if (!obj.key.startsWith(prefix) || !obj.key.endsWith(".tar")) continue;
				const safeName = obj.key.slice(prefix.length, -4);
				if (!safeName || safeName === GIT_BUNDLE_ARTIFACT_NAME) continue;
				const metaExp = Number(obj.customMetadata?.expiresAt ?? "0");
				if (metaExp > 0 && metaExp <= nowMs) continue;
				const displayName = obj.customMetadata?.name?.trim() || safeName;
				artifacts.push(
					create(CIArtifactSchema, {
						runId,
						name: displayName,
						sizeBytes: BigInt(obj.size),
						uploadedAt: BigInt(obj.uploaded.getTime()),
						expiresAt: metaExp > 0 ? BigInt(Math.floor(metaExp)) : 0n,
						downloadUrl: downloadToken ? artifactDownloadURL(safeRun, safeName) : "",
						downloadToken,
					}),
				);
			}
			if (!page.truncated || !page.cursor) break;
			cursor = page.cursor;
		}
		artifacts.sort((a, b) => a.name.localeCompare(b.name));
		if (completedRun) {
			cacheCompletedRunArtifacts(runId, nowMs, artifacts);
		}
		return artifacts;
	}

	async function buildRunDetail(runId: string): Promise<CIRunDetail> {
		const run = ctrl.store.ci.getRun(runId);
		const jobs = ctrl.store.ci.listJobs(runId);
		const blobs = ctrl.store.ci.listRunBlobs(runId);
		const annotations = collectRunDetailAnnotations(jobs);
		const boundedSummaries = boundRunDetailSummaries(jobs);
		let totalWorkMs = 0;
		for (const j of jobs) {
			totalWorkMs += j.durationMs;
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
			maxConcurrency:
				run.event === "schedule"
					? MAX_CONCURRENT_SCHEDULED_JOBS_PER_RUN
					: MAX_CONCURRENT_JOBS_PER_RUN,
		});
		const counts = {
			total: jobs.length,
			completed: jobs.filter((j) => j.status === "completed").length,
			running: jobs.filter((j) => j.status === "running").length,
			failed: jobs.filter((j) => j.conclusion === "failure").length,
			reused: jobs.filter((j) => Boolean(j.reusedFromJobId)).length,
			skipped: jobs.filter((j) => j.conclusion === "skipped").length,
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
		let artifacts: CIArtifact[] = [];
		try {
			artifacts = await listRunArtifacts(run.id, false, run.status === "completed");
		} catch {
			// Best effort: never fail GetCIRun if R2 listing transiently errors.
		}
		return create(CIRunDetailSchema, {
			run: toProtoRun(run, {
				estimatedDurationMs: timing.estimatedTotalMs || workflowMedianMs,
				counts,
			}),
			jobs: jobs.map((j) =>
				toProtoJob(j, timing.jobEstimatedMs.get(j.id) ?? 0, boundedSummaries.get(j.id) ?? ""),
			),
			annotations,
			blobs: blobs.map(toProtoBlob),
			perf,
			artifacts,
		});
	}

	function toProtoWorkflow(row: CIWorkflowRow, prefetchedLastRun?: CIRunRow | null): CIWorkflow {
		const lastRun =
			prefetchedLastRun !== undefined
				? (prefetchedLastRun ?? undefined)
				: row.lastRunId
					? ctrl.store.ci.tryGetRun(row.lastRunId)
					: undefined;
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

	function toProtoWebhook(row: CIGithubWebhookRow, originOverride = ""): CIWebhook {
		return create(CIWebhookSchema, {
			id: row.id,
			project: row.project,
			repo: row.repo,
			githubRepo: row.githubRepo,
			githubHost: row.githubHost,
			webhookUrl: webhookPublicUrl(row.id, originOverride),
			reportMode: row.reportMode,
			appId: row.appId,
			appInstallationId: row.appInstallationId,
			hasAppCredentials: Boolean(row.appId && row.appPrivateKeyPem),
			allowForkPrs: Boolean(row.allowForkPrs),
			githubHookId: row.githubHookId,
			active: Boolean(row.active),
			lastDeliveryAt: BigInt(row.lastDeliveryAt),
			lastDeliveryId: row.lastDeliveryId,
			lastEvent: row.lastEvent,
			lastError: row.lastError,
			createdAt: BigInt(row.createdAt),
			updatedAt: BigInt(row.updatedAt),
		});
	}

	async function tryAdoptActiveRunForSHA(opts: {
		plan: ParsedWorkflow;
		project: string;
		repo: string;
		sha: string;
		/** As for createAndLaunchRun. */
		mergeBase?: string;
		excludeJobs?: readonly string[];
		webhookId: string;
		githubRepo: string;
		githubPrNumber: number;
		githubDeliveryId: string;
	}): Promise<CIRunRow | null> {
		const normSha = opts.sha.trim().toLowerCase();
		if (!FULL_SHA_RE.test(normSha)) return null;
		const active = ctrl.store.ci.findActiveCleanRunForSHA(
			opts.project,
			opts.repo,
			opts.plan.name,
			normSha,
		);
		if (!active) return null;
		// Of one commit, but merged into another base (or into none): other files.
		if (!active.source || (active.source.split("+")[1] ?? "") !== (opts.mergeBase ?? ""))
			return null;
		// Never steal a run already attached to a different PR.
		if (
			opts.githubPrNumber > 0 &&
			active.githubPrNumber > 0 &&
			active.githubPrNumber !== opts.githubPrNumber
		) {
			return null;
		}
		const excluded = new Set(normalizeExcludeJobs(opts.plan, opts.excludeJobs ?? []));
		let activePlan: ParsedWorkflow;
		try {
			activePlan = parseWorkflowPlan(active.workflowYaml, active.workflowName);
		} catch {
			return null;
		}
		const activeInputs = parseJsonObject<Record<string, unknown>>(active.inputsJson, {});
		const shared = (p: ParsedWorkflow) => canonicalJson([p.workflowEnv, p.workflowDefaults]);
		if (Object.keys(activeInputs).length > 0 || shared(activePlan) !== shared(opts.plan)) {
			return null;
		}
		// The active run must hold every job of this one, defined the same, and
		// none may read what differs between the two events.
		const activeJobs = ctrl.store.ci.listJobs(active.id);
		for (const jobKey of opts.plan.jobOrder) {
			if (excluded.has(jobKey)) continue;
			const jDef = opts.plan.jobs.get(jobKey)!;
			const activeDef = activePlan.jobs.get(jobKey);
			const cells = activeJobs.filter((j) => j.jobKey === jobKey);
			if (
				!activeDef ||
				canonicalJson(activeDef.rawJob) !== canonicalJson(jDef.rawJob) ||
				usesRunContext(jDef.rawJob, opts.plan.workflowEnv, opts.plan.workflowDefaults) ||
				// Only a finished cell says whether its actions read the event.
				(runsOpaqueAction(jDef) &&
					!cells.every((j) => j.status === "completed" && Boolean(j.reusable))) ||
				// A dynamic matrix may have expanded into any number of cells.
				cells.length < (jDef.hasDynamicMatrix ? 1 : jDef.matrixCombos.length)
			) {
				return null;
			}
		}
		const patch: Partial<CIRunRow> = {};
		if (!active.webhookId) patch.webhookId = opts.webhookId;
		if (!active.githubRepo) patch.githubRepo = opts.githubRepo;
		if (opts.githubPrNumber > 0 && !active.githubPrNumber) {
			patch.githubPrNumber = opts.githubPrNumber;
		}
		if (opts.githubDeliveryId && !active.githubDeliveryId) {
			patch.githubDeliveryId = opts.githubDeliveryId;
		}
		if (Object.keys(patch).length > 0) {
			ctrl.store.ci.updateRun(active.id, patch);
		}
		const updated = ctrl.store.ci.getRun(active.id);
		if (patch.githubPrNumber) notifyFailure({ runId: updated.id });
		scheduleGitHubSync(updated);
		return updated;
	}

	async function createAndLaunchRun(opts: {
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
		hasCustomEnv?: boolean;
		rawInputs?: readonly string[];
		keepOnFail: boolean;
		keepWorkspace: boolean;
		fresh?: boolean;
		treeSha?: string;
		/** The base commit the checkout merges sha into, when that changes the tree. */
		mergeBase?: string;
		dirty?: boolean;
		localGitBundle?: Uint8Array;
		webhookId?: string;
		githubRepo?: string;
		githubPrNumber?: number;
		githubDeliveryId?: string;
		requestedSessionId?: string;
	}): Promise<CIRunRow> {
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

		const bundle = opts.localGitBundle;
		if (bundle && bundle.byteLength > MAX_LOCAL_GIT_BUNDLE_BYTES) {
			throw hotbedError(
				ErrorCode.InvalidArgs,
				`local git bundle (${bundle.byteLength} bytes) exceeds maximum ${MAX_LOCAL_GIT_BUNDLE_BYTES} bytes; push your branch first`,
			);
		}

		const nowMs = ctrl.now();
		const runId = `ci-${randomHex(4)}`;
		const event = opts.event || "workflow_dispatch";
		let resolvedInputs: Record<string, unknown> = {};
		let hasCustomInputs = false;
		try {
			const resolved = resolveWorkflowDispatchInputs(plan, event, opts.rawInputs ?? []);
			resolvedInputs = resolved.inputs;
			hasCustomInputs = resolved.hasCustomInputs;
		} catch (err) {
			throw hotbedError(ErrorCode.InvalidArgs, fromUnknownError(err).message);
		}
		const normSha = opts.sha.trim().toLowerCase();
		const hasCustomEnv = opts.hasCustomEnv ?? Object.keys(opts.extraEnv).length > 0;
		const isClean = !opts.dirty && !hasCustomEnv && !hasCustomInputs && event !== "schedule";
		const treeSha =
			FULL_SHA_RE.test(normSha) && opts.treeSha && FULL_SHA_RE.test(opts.treeSha)
				? opts.treeSha.toLowerCase()
				: "";

		let bundleObjectKey = "";
		if (bundle && bundle.byteLength > 0 && gcBucket) {
			bundleObjectKey = `${DEFAULT_CI_R2_PREFIX}/${ctrl.clusterId}/artifacts/${sanitizeKey(runId)}/${GIT_BUNDLE_ARTIFACT_NAME}.tar`;
			await gcBucket.put(bundleObjectKey, bundle, {
				httpMetadata: { contentType: "application/octet-stream" },
				customMetadata: {
					kind: "bundle",
					runId,
					name: GIT_BUNDLE_ARTIFACT_NAME,
					expiresAt: String(nowMs + 24 * 3600_000),
				},
			});
		}

		const requestedSessionId = event === "schedule" ? "" : (opts.requestedSessionId?.trim() ?? "");
		const sessionId = createRunSession(runId, opts.project, plan.name, requestedSessionId);

		const runRow: CIRunRow = {
			id: runId,
			project: opts.project,
			repo: opts.repo,
			workflowName: plan.name,
			workflowFile: opts.workflowFile || "",
			workflowYaml: opts.rawYaml,
			ref: opts.ref || "refs/heads/main",
			sha: normSha,
			treeSha,
			source: opts.mergeBase ? `${normSha}+${opts.mergeBase}` : treeSha || normSha,
			fresh: opts.fresh ? 1 : 0,
			event,
			actor: opts.actor || "hotbed",
			status: "running",
			conclusion: "",
			sessionId,
			requestedSessionId,
			keepOnFail: opts.keepOnFail ? 1 : 0,
			keepWorkspace: opts.keepWorkspace ? 1 : 0,
			extraEnvJson: JSON.stringify(opts.extraEnv),
			inputsJson: JSON.stringify(resolvedInputs),
			webhookId: opts.webhookId || "",
			githubRepo: opts.githubRepo || "",
			githubPrNumber: opts.githubPrNumber ?? 0,
			githubDeliveryId: opts.githubDeliveryId || "",
			clean: isClean ? 1 : 0,
			bundleObjectKey,
			startedAt: nowMs,
			endedAt: 0,
			durationMs: 0,
			createdAt: nowMs,
		};

		// Materialize every DAG node and matrix cell.
		const rows: CIJobRow[] = [];
		for (const jobKey of plan.jobOrder) {
			if (!allowedKeys.has(jobKey)) continue;
			const jDef = plan.jobs.get(jobKey)!;
			const combos = jDef.matrixCombos;
			for (let idx = 0; idx < combos.length; idx++) {
				const mat = combos[idx];
				const hasMatrix = Object.keys(mat).length > 0 && combos.length > 1;
				const interpolated = interpolateMatrixExpr(jDef.name, mat, combos.length, idx);
				rows.push({
					id: hasMatrix ? `${runId}/${jobKey}-${idx}` : `${runId}/${jobKey}`,
					runId,
					jobKey,
					name:
						hasMatrix && interpolated === jDef.name
							? `${jDef.name} (${formatMatrixLabel(mat)})`
							: interpolated,
					attempt: 1,
					layer: jDef.layer,
					status: "queued",
					conclusion: "",
					runsOn: jDef.runsOn
						.map((r) => interpolateMatrixExpr(r, mat, combos.length, idx))
						.join(","),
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
					githubCheckRunId: "",
					specHash: "",
					sha: normSha,
					reusable: isClean ? 1 : 0,
					mergeGroup: "",
					reusedFromJobId: "",
					reusedFromRunId: "",
					skipReason: "",
					skippedBy: "",
					skipId: "",
					startedAt: 0,
					endedAt: 0,
					durationMs: 0,
					errorMsg: "",
				});
			}
		}

		// Take what earlier passes already cover, down the DAG until a job has to
		// run, or its matrix is known only later. Settling goes on from there.
		let reusedJobs = 0;
		for (let progressed = true; progressed;) {
			progressed = false;
			for (const row of rows) {
				if (row.status !== "queued" || row.specHash) continue;
				if (isUnexpandedDynamicMatrixPlaceholder(plan, runId, row)) continue;
				const deps = jobDepsReady(row, rows);
				if (!deps.ready) continue;
				let resolved: Awaited<ReturnType<typeof resolveJob>>;
				try {
					if ((await evaluateJobIfCondition(runRow, row, plan, deps, rows)) !== true) continue;
					resolved = await resolveJob(runRow, plan, row, rows, true);
				} catch {
					continue; // Settling meets the same error, and says it or tries again.
				}
				const { specHash, pass } = resolved;
				row.specHash = specHash;
				if (!pass) continue;
				Object.assign(row, reusedPatch(pass, nowMs));
				reusedJobs++;
				progressed = true;
			}
		}

		// Then honor the skip rules (`hotbed ci skip`) for the commit or Git tree.
		const skipRules = skipRulesFor(runRow);
		for (const row of rows) {
			if (row.status !== "queued") continue;
			const rule = findMatchingSkipRule(
				skipRules,
				plan.name,
				row,
				plan.jobs.get(row.jobKey)!.hasDynamicMatrix,
			);
			if (rule) Object.assign(row, ruleSkippedPatch(rule, nowMs));
		}
		const totalJobs = rows.length;
		const skippedJobs = rows.filter((row) => row.skipId).length;

		// The run appears whole, with no await before its last job: a settle or
		// dispatch in between would act on a part of it.
		ctrl.store.ci.insertRun(runRow);
		for (const row of rows) ctrl.store.ci.upsertJob(row);

		// If every job in the run was satisfied from the SHA ledger or skip rules, complete immediately!
		if (totalJobs > 0 && reusedJobs + skippedJobs === totalJobs) {
			ctrl.store.ci.updateRun(runId, {
				status: "completed",
				conclusion: "success",
				endedAt: nowMs,
				durationMs: 0,
			});
			const completedRun = ctrl.store.ci.getRun(runId);
			scheduleGitHubSync(completedRun);
			if (completedRun.sessionId) {
				try {
					const endMsg =
						skippedJobs === totalJobs
							? "CI run completed (all jobs skipped)"
							: skippedJobs > 0
								? "CI run succeeded (reused & skipped)"
								: "CI run succeeded (reused by SHA)";
					await ctrl.endSession(completedRun.sessionId, endMsg);
				} catch {
					// best effort
				}
			}
			return completedRun;
		}

		// Claim the commit before cancelling older runs. Their cancellation must
		// never publish over this run, even while a dynamic matrix is unresolved.
		scheduleGitHubSync(runRow);
		const { blockedRunIds } = await enforceConcurrencyForActiveRuns(ctrl.store.ci.activeRuns());

		// Launch root DAG nodes asynchronously so the RPC returns immediately while workspaces spin up.
		if (
			runRow.event !== "schedule" &&
			opts.repo &&
			ctrl.store.fleet.list().length > 0 &&
			!blockedRunIds.has(runId)
		) {
			ctrl.waitUntil(advanceRun(runRow));
		}

		return ctrl.store.ci.getRun(runId);
	}

	/**
	 * Safely resets a single CI job for rerun—even while sibling jobs in the same run are still
	 * running—by stopping any in-flight command and releasing its workspace before re-queueing.
	 */
	async function resetJobForRerun(
		run: CIRunRow,
		job: CIJobRow,
		opts: { overrides?: CIJobOverrides; keepWorkspace?: boolean; reason: string },
	): Promise<void> {
		if (job.status === "running" && job.commandId) {
			try {
				await ws.stopCommandInternal(
					create(StopCommandRequestSchema, {
						id: job.commandId,
						internal: true,
						reason: opts.reason,
					}),
				);
			} catch {
				// best effort
			}
		}
		if (job.workspaceId) {
			try {
				const wsRow = ctrl.store.workspaces.get(job.workspaceId);
				await ctrl.releaseWorkspace(job.workspaceId, `CI job ${job.id}: ${opts.reason}`);
				if (wsRow.session && wsRow.session !== run.sessionId) {
					await ctrl.endSession(wsRow.session, opts.reason);
				}
			} catch {
				// best effort
			}
		}
		forgetRetries(job.id);
		const overrides = opts.overrides ?? {};
		// Another environment, script, architecture or size: a pass so made is not
		// one of the job as its workflow defines it.
		const overridden = Object.values(overrides).some((value) =>
			typeof value === "object" ? Object.keys(value).length > 0 : value !== undefined,
		);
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
			keepWorkspace: opts.keepWorkspace ? 1 : 0,
			overridesJson: JSON.stringify(overrides),
			logObjectKey: "",
			logBytesRaw: 0,
			logExpiresAt: 0,
			// What it needs may have run again too and say something else now.
			specHash: "",
			reusable: run.clean && !overridden ? 1 : 0,
			mergeGroup: "",
			reusedFromJobId: "",
			reusedFromRunId: "",
			skipReason: "",
			skippedBy: "",
			skipId: "",
			startedAt: 0,
			endedAt: 0,
			durationMs: 0,
			errorMsg: "",
		});
		releaseDependents(run, job.jobKey);
	}

	// Once a job runs again, those after it that are still to finish no longer
	// consume what their hashes say: queued ones are resolved anew, and what
	// running ones find is good for this run alone.
	function releaseDependents(run: CIRunRow, jobKey: string): void {
		let dependents: Set<string>;
		try {
			const plan = parseWorkflowPlan(run.workflowYaml, run.workflowName);
			dependents = computeDownstreamSet(plan, [jobKey]);
		} catch {
			return; // Without a plan no job is resolved, so none has a pass to look for.
		}
		for (const leg of ctrl.store.ci.listJobs(run.id)) {
			if (leg.jobKey === jobKey || !dependents.has(leg.jobKey)) continue;
			if (leg.status === "queued" && leg.specHash)
				ctrl.store.ci.updateJob(leg.id, { specHash: "", mergeGroup: "" });
			if (leg.status === "running") ctrl.store.ci.updateJob(leg.id, { reusable: 0 });
		}
	}

	async function cancelRunInternal(runId: string, reason = "CI run cancelled"): Promise<CIRunRow> {
		const run = ctrl.store.ci.getRun(runId);
		let dedupReason = "";
		if (shouldDedupWithGitHub(run)) {
			if (/\b(?:duplicate|github\s+actions?)\b/i.test(reason)) {
				dedupReason = reason;
			} else {
				const webhook = ctrl.store.ci.tryGetWebhook(run.webhookId);
				const ghState = webhook ? await getGitHubCommitCIStateForWebhook(webhook, run.sha) : null;
				if (ghState) {
					const match = matchGitHubWorkflowDeduplication(ghState, {
						workflowFile: run.workflowFile,
						workflowName: run.workflowName,
						event: run.event,
					});
					if (match) dedupReason = match.reason;
				}
			}
		}

		// Transition the run and every queued/running job to completed synchronously
		// BEFORE any async worker/session cleanup so a concurrent launchJob that
		// resumes from createWorkspace/runCommand sees the completed state immediately
		// and cleans up its own command/workspace instead of leaving an orphan running job.
		const nowMs = ctrl.now();
		const cancelledJobIds: string[] = [];
		const toStop: Array<{ jobId: string; commandId: string; workspaceId: string }> = [];
		const runSync = <T>(fn: () => T): T =>
			ctrl.store.kernel?.tx ? ctrl.store.kernel.tx(fn) : fn();
		runSync(() => {
			const jobs = ctrl.store.ci.listJobs(run.id);
			for (const job of jobs) {
				if ((job.status === "running" && job.commandId) || job.workspaceId) {
					toStop.push({
						jobId: job.id,
						commandId: job.status === "running" ? job.commandId : "",
						workspaceId: job.workspaceId,
					});
				}
				if (job.status === "queued" || job.status === "running") {
					launchingAbort.get(job.id)?.abort();
					if (dedupReason) {
						ctrl.store.ci.updateJob(job.id, {
							status: "completed",
							conclusion: "skipped",
							skippedBy: GITHUB_ACTIONS_DEDUP_SKIP_BY,
							skipReason: dedupReason,
							summary: dedupReason,
							endedAt: nowMs,
							durationMs: job.startedAt > 0 ? Math.max(0, nowMs - job.startedAt) : 0,
						});
					} else {
						ctrl.store.ci.updateJob(job.id, {
							status: "completed",
							conclusion: "cancelled",
							endedAt: nowMs,
							durationMs: job.startedAt > 0 ? Math.max(0, nowMs - job.startedAt) : 0,
						});
					}
					cancelledJobIds.push(job.id);
				}
			}
			ctrl.store.ci.updateRun(run.id, {
				status: "completed",
				conclusion: dedupReason ? "success" : "cancelled",
				endedAt: nowMs,
				durationMs: run.startedAt > 0 ? Math.max(0, nowMs - run.startedAt) : 0,
			});
		});
		// Not in the transaction: were it rolled back, the jobs would still be
		// queued, without their place in line.
		for (const id of cancelledJobIds) forgetRetries(id);

		for (const item of toStop) {
			if (item.commandId) {
				try {
					await ws.stopCommandInternal(
						create(StopCommandRequestSchema, {
							id: item.commandId,
							internal: true,
							reason,
						}),
					);
				} catch {
					// best effort
				}
			}
			if (item.workspaceId) {
				try {
					const wsRow = ctrl.store.workspaces.get(item.workspaceId);
					await ctrl.releaseWorkspace(item.workspaceId, `CI job ${item.jobId}: ${reason}`);
					if (wsRow.session && wsRow.session !== run.sessionId) {
						await ctrl.endSession(wsRow.session, reason);
					}
				} catch {
					// best effort
				}
			}
		}
		if (cancelledJobIds.length > 0) {
			scheduleGitHubSync(run, cancelledJobIds);
		}
		if (run.sessionId) {
			try {
				await ctrl.endSession(run.sessionId, reason);
			} catch {
				// best effort
			}
		}
		return ctrl.store.ci.getRun(run.id);
	}

	// A signed push normally includes the root tree. PRs supply only the head
	// commit. Resolve it once per delivery and never guess from a moving ref.
	/** What the webhook's repository answers at path of GitHub's API, or null without an answer. */
	async function githubRepoJson<T>(webhook: CIGithubWebhookRow, path: string): Promise<T | null> {
		const parsed = parseGitHubOwnerRepo(webhook.githubRepo, webhook.githubHost || "github.com");
		if (!parsed) return null;
		try {
			const auth = await resolveWebhookApiAuth(webhook, { preferApp: true });
			if (!auth) return null;
			const response = await fetch(
				`${auth.apiBase.replace(/\/+$/, "")}/repos/${parsed.fullName}/${path}`,
				{
					headers: {
						Authorization: `Bearer ${auth.token}`,
						"User-Agent": "hotbed-cf-controller",
						Accept: "application/vnd.github+json",
					},
				},
			);
			return response.ok ? await response.json<T>() : null;
		} catch {
			// Without an answer only runs of the exact commits share passes.
			return null;
		}
	}

	async function resolveTree(webhook: CIGithubWebhookRow, sha: string): Promise<string> {
		if (!FULL_SHA_RE.test(sha)) return "";
		const commit = await githubRepoJson<{ sha?: string; tree?: { sha?: string } }>(
			webhook,
			`git/commits/${sha}`,
		);
		return commit?.sha?.toLowerCase() === sha.toLowerCase() ? (commit.tree?.sha ?? "") : "";
	}

	/**
	 * Whether merging head into base, as a pull request's checkout does, yields
	 * head's own tree: base is already in head's history.
	 */
	async function headContainsBase(
		webhook: CIGithubWebhookRow,
		baseSha: string,
		headSha: string,
	): Promise<boolean> {
		if (baseSha === headSha) return true;
		// The second page has no commit or changed file of the comparison, only its summary.
		const comparison = await githubRepoJson<{ behind_by?: number }>(
			webhook,
			`compare/${baseSha}...${headSha}?per_page=1&page=2`,
		);
		return comparison?.behind_by === 0;
	}

	async function fetchWorkflowYamlFromGitHub(
		webhook: CIGithubWebhookRow,
		workflowFile: string,
		sha: string,
	): Promise<string | null> {
		if (!workflowFile || !sha) return null;
		const parsed = parseGitHubOwnerRepo(webhook.githubRepo, webhook.githubHost || "github.com");
		if (!parsed) return null;
		try {
			const auth = await resolveWebhookApiAuth(webhook, { preferApp: true });
			if (!auth) return null;
			return await fetchGitHubFileAtRef({
				apiBase: auth.apiBase,
				token: auth.token,
				owner: parsed.owner,
				repo: parsed.repo,
				path: workflowFile,
				ref: sha,
			});
		} catch {
			return null;
		}
	}

	async function registeredWorkflow(
		wf: CIWorkflowRow,
		ref: string,
		updateRegistration: boolean,
		nowMs: number,
	) {
		const file = wf.workflowFile || wf.name;
		const fetched = await fetchWorkflowYamlForRef(wf, ref);
		if (fetched.status === "ok") {
			const plan = parseWorkflowPlan(fetched.yaml, file);
			if (updateRegistration && fetched.yaml !== wf.workflowYaml)
				syncWorkflowFromPlan(wf, plan, fetched.yaml, nowMs);
			return { plan, rawYaml: fetched.yaml };
		}
		if (fetched.status === "failed") {
			ctrl.store.daemonLogs.log(
				DaemonLogLevel.WARN,
				"CI workflow could not refresh YAML from GitHub; falling back to stored registration",
				{ workflow: wf.project + "/" + wf.name, workflowFile: file, ref, reason: fetched.reason },
				nowMs,
			);
		}
		return { plan: parseWorkflowPlan(wf.workflowYaml, file), rawYaml: wf.workflowYaml };
	}

	function syncWorkflowFromPlan(
		wf: CIWorkflowRow,
		plan: ParsedWorkflow,
		rawYaml: string,
		nowMs: number,
	): void {
		let matrixJobCount = 0;
		for (const j of plan.jobs.values()) matrixJobCount += j.matrixCombos.length;
		const nextCronsJson = JSON.stringify(plan.triggers.crons);
		let nextAt: number | undefined;
		if (nextCronsJson !== wf.cronsJson) {
			try {
				nextAt = computeNextCronAt(plan.triggers.crons, nowMs + 1000, Boolean(wf.paused));
			} catch {
				nextAt = 0;
			}
		}
		ctrl.store.ci.updateWorkflow(wf.id, {
			workflowName: plan.name,
			workflowYaml: rawYaml,
			pushBranchesJson: JSON.stringify(plan.triggers.pushBranches),
			pushTagsJson: JSON.stringify(plan.triggers.pushTags),
			pullRequest: plan.triggers.pullRequest ? 1 : 0,
			cronsJson: nextCronsJson,
			workflowDispatch: plan.triggers.workflowDispatch ? 1 : 0,
			jobCount: plan.jobOrder.length,
			matrixJobCount,
			jobKeysJson: JSON.stringify(plan.jobOrder),
			...(nextAt !== undefined ? { nextAt } : {}),
			updatedAt: nowMs,
		});
	}

	/**
	 * Fetches a registered workflow's YAML from GitHub at `ref` (branch, tag, or
	 * SHA) so cron fires and manual dispatches never silently run a stale
	 * registration copy (#17505). Prefers a matching webhook's GitHub App token
	 * and falls back to the repo's GitHub remote URL + stored org credentials.
	 */
	async function fetchWorkflowYamlForRef(
		wf: CIWorkflowRow,
		ref: string,
	): Promise<
		| { status: "ok"; yaml: string }
		| { status: "unconfigured" }
		| { status: "failed"; reason: string }
	> {
		const workflowFile = wf.workflowFile.trim();
		const targetRef = ref.trim().replace(/^refs\/heads\//, "");
		if (!workflowFile || !targetRef) return { status: "unconfigured" };

		const webhook =
			wf.repo &&
			ctrl.store.ci.listWebhooks?.(wf.project).find((wh) => wh.active && wh.repo === wf.repo);
		if (webhook) {
			const yaml = await fetchWorkflowYamlFromGitHub(webhook, workflowFile, targetRef);
			if (yaml !== null) return { status: "ok", yaml };
		}
		try {
			const hosted = hostedProject(ctrl, ctrl.store.projects.get(wf.project));
			const repoObj = wf.repo
				? hosted.repos.find((r) => r.id === wf.repo)
				: hosted.repos.length === 1
					? hosted.repos[0]
					: undefined;
			const parsed = repoObj?.url ? parseGitHubOwnerRepo(repoObj.url) : null;
			if (parsed) {
				const cred = await resolveGitHubApiToken(ctrl, parsed.host, parsed.owner, parsed.repo);
				const yaml = await fetchGitHubFileAtRef({
					apiBase: cred.apiBase,
					token: cred.token,
					owner: parsed.owner,
					repo: parsed.repo,
					path: workflowFile,
					ref: targetRef,
				});
				if (yaml !== null) return { status: "ok", yaml };
				return { status: "failed", reason: "GitHub did not return the requested file" };
			}
		} catch (err) {
			return { status: "failed", reason: fromUnknownError(err).message };
		}
		return webhook
			? { status: "failed", reason: "Webhook could not retrieve the requested file" }
			: { status: "unconfigured" };
	}

	/**
	 * Whether a GitHub push webhook payload may have modified `workflowFile`.
	 * Returns true if the file appears in any commit's added/modified list, or
	 * if GitHub truncated/omitted the commit list (>= 20 commits).
	 */
	function pushPayloadTouchesFile(payload: Record<string, unknown>, workflowFile: string): boolean {
		const target = workflowFile.trim().replace(/^\/+/, "");
		if (!target) return false;
		const commits = payload.commits;
		if (!Array.isArray(commits) || commits.length === 0 || commits.length >= 20) {
			return true;
		}
		for (const c of commits) {
			if (!c || typeof c !== "object") continue;
			const cm = c as { added?: unknown; modified?: unknown };
			for (const list of [cm.added, cm.modified]) {
				if (!Array.isArray(list)) continue;
				for (const f of list) {
					if (typeof f === "string" && f.replace(/^\/+/, "") === target) return true;
				}
			}
		}
		return false;
	}

	async function handleGitHubWebhook(
		webhookId: string,
		delivery: GitHubWebhookDeliveryInput,
	): Promise<GitHubWebhookDeliveryResult> {
		const jsonRes = (
			status: number,
			body: Record<string, unknown>,
			triggeredRuns?: number,
		): GitHubWebhookDeliveryResult => ({
			status,
			bodyJson: JSON.stringify(body),
			...(triggeredRuns !== undefined ? { triggeredRuns } : {}),
		});
		const webhook = ctrl.store.ci.tryGetWebhook(webhookId);
		if (!webhook) {
			return jsonRes(404, { ok: false, error: `webhook "${webhookId}" not found` });
		}
		const validSig = await verifyGitHubWebhookSignature(
			webhook.secret,
			delivery.body,
			delivery.signature256,
		);
		if (!validSig) {
			return jsonRes(401, { ok: false, error: "invalid webhook signature" });
		}

		const nowMs = ctrl.now();
		if (delivery.origin && !ctrl.store.meta.get("public_origin")) {
			ctrl.store.meta.set("public_origin", delivery.origin.replace(/\/+$/, ""));
		}

		const event = delivery.event.trim().toLowerCase();
		const deliveryId = delivery.deliveryId.trim();
		ctrl.store.ci.updateWebhook(webhook.id, {
			lastDeliveryAt: nowMs,
			lastDeliveryId: deliveryId,
			lastEvent: event,
			lastError: "",
			updatedAt: nowMs,
		});

		if (!webhook.active) {
			return jsonRes(200, { ok: true, ignored: "webhook is paused" });
		}

		let payload: Record<string, unknown>;
		try {
			const parsed = JSON.parse(delivery.body) as unknown;
			if (!parsed || typeof parsed !== "object" || Array.isArray(parsed)) {
				throw new Error("payload must be a JSON object");
			}
			payload = parsed as Record<string, unknown>;
		} catch (err) {
			const msg = fromUnknownError(err).message;
			ctrl.store.ci.updateWebhook(webhook.id, { lastError: msg, updatedAt: ctrl.now() });
			return jsonRes(400, { ok: false, error: `invalid JSON payload: ${msg}` });
		}

		// Auto-capture GitHub App installation ID from incoming App webhook deliveries.
		const instObj =
			payload.installation && typeof payload.installation === "object"
				? (payload.installation as { id?: number | string })
				: undefined;
		if (instObj?.id !== undefined && webhook.appId && !webhook.appInstallationId) {
			const instId = String(instObj.id);
			ctrl.store.ci.updateWebhook(webhook.id, { appInstallationId: instId, updatedAt: ctrl.now() });
			webhook.appInstallationId = instId;
		}

		if (event === "ping") {
			return jsonRes(200, { ok: true, pong: true, webhookId: webhook.id });
		}

		const repoObj =
			payload.repository && typeof payload.repository === "object"
				? (payload.repository as { full_name?: string; default_branch?: string })
				: undefined;
		if (
			repoObj?.full_name &&
			repoObj.full_name.toLowerCase() !== webhook.githubRepo.toLowerCase()
		) {
			return jsonRes(403, {
				ok: false,
				error: `webhook is bound to ${webhook.githubRepo}, not ${repoObj.full_name}`,
			});
		}

		if (deliveryId) {
			const dup = ctrl.store.ci.findRunByDeliveryId(deliveryId);
			if (dup) {
				return jsonRes(200, { ok: true, duplicate: true, runId: dup.id });
			}
		}

		// Handle GitHub PR UI "Re-run" button on a Hotbed Check Run, and react to
		// external GitHub Actions check_run updates to drop duplicate queued jobs (#19145).
		if (event === "check_run") {
			const action = typeof payload.action === "string" ? payload.action : "";
			const cr =
				payload.check_run && typeof payload.check_run === "object"
					? (payload.check_run as {
							id?: number | string;
							name?: string;
							status?: string;
							conclusion?: string | null;
							head_sha?: string;
							external_id?: string | null;
							app?: { slug?: string | null } | null;
						})
					: undefined;
			if (action === "rerequested") {
				const crId = cr?.id !== undefined ? String(cr.id) : "";
				let job = crId ? ctrl.store.ci.findJobByCheckRunId(crId) : undefined;
				if (!job && cr?.external_id) {
					try {
						job = ctrl.store.ci.getJob(cr.external_id);
					} catch {
						job = undefined;
					}
				}
				if (!job) {
					return jsonRes(200, { ok: true, ignored: "check_run not owned by Hotbed" });
				}
				const run = ctrl.store.ci.tryGetRun(job.runId);
				if (!run || run.project !== webhook.project) {
					return jsonRes(200, { ok: true, ignored: "check_run belongs to another project" });
				}
				await resetJobForRerun(run, job, {
					keepWorkspace: Boolean(job.keepWorkspace),
					reason: "GitHub check_run rerequested",
				});
				ctrl.store.ci.updateRun(run.id, { status: "running", conclusion: "" });
				const refreshed = ctrl.store.ci.getRun(run.id);
				scheduleGitHubSync(refreshed, [job.id]);
				if (refreshed.repo && ctrl.store.fleet.list().length > 0) {
					ctrl.waitUntil(advanceRun(refreshed));
				}
				return jsonRes(200, { ok: true, rerun: { runId: run.id, jobId: job.id } }, 1);
			}
			if (
				cr &&
				cr.head_sha &&
				["created", "in_progress", "completed"].includes(action) &&
				!isHotbedOrNonActionsCheckRun(cr)
			) {
				const headSha = cr.head_sha.trim();
				githubCIStateCache.delete(githubCIStateCacheKey(webhook.githubRepo, headSha));
				const kind = classifyGitHubCIState(cr.status ?? "", cr.conclusion ?? "");
				if (!kind) {
					return jsonRes(200, { ok: true, ignored: `check_run.${action}` });
				}
				const eventState: GitHubCommitCIState = {
					workflowRuns: [],
					checkRuns: [
						{
							id: Number(cr.id ?? 0),
							name: String(cr.name ?? ""),
							status: String(cr.status ?? ""),
							conclusion: String(cr.conclusion ?? ""),
							appSlug: String(cr.app?.slug ?? ""),
							externalId: String(cr.external_id ?? ""),
						},
					],
				};
				const dedupSkippedJobs: string[] = [];
				const normSha = headSha.toLowerCase();
				for (const run of ctrl.store.ci.activeRuns()) {
					if (
						run.project !== webhook.project ||
						!shouldDedupWithGitHub(run) ||
						run.sha.toLowerCase() !== normSha
					) {
						continue;
					}
					const runSkipped: string[] = [];
					for (const job of ctrl.store.ci.listJobs(run.id)) {
						if ((job.status !== "queued" && job.status !== "running") || job.attempt > 1) continue;
						const match = matchGitHubJobDeduplication(eventState, {
							workflowFile: run.workflowFile,
							workflowName: run.workflowName,
							event: run.event,
							jobKey: job.jobKey,
							jobName: job.name,
						});
						if (!match) continue;
						dedupSkipActiveJob(run, job, match.reason, nowMs);
						dedupSkippedJobs.push(job.id);
						runSkipped.push(job.id);
					}
					if (runSkipped.length > 0) {
						const stillActive = await settleRun(ctrl.store.ci.getRun(run.id));
						if (stillActive) {
							scheduleGitHubSync(ctrl.store.ci.getRun(run.id), runSkipped);
						}
					}
				}
				return jsonRes(200, { ok: true, event: "check_run", action, dedupSkippedJobs });
			}
			return jsonRes(200, { ok: true, ignored: `check_run.${action}` });
		}

		// React to GitHub Actions workflow_run events to drop duplicate queued jobs (#19145).
		if (event === "workflow_run") {
			const action = typeof payload.action === "string" ? payload.action : "";
			const wr =
				payload.workflow_run && typeof payload.workflow_run === "object"
					? (payload.workflow_run as {
							id?: number | string;
							name?: string;
							path?: string;
							event?: string;
							status?: string;
							conclusion?: string | null;
							head_sha?: string;
						})
					: undefined;
			if (!wr?.head_sha || !["requested", "in_progress", "completed"].includes(action)) {
				return jsonRes(200, { ok: true, ignored: `workflow_run.${action}` });
			}
			const headSha = wr.head_sha.trim();
			githubCIStateCache.delete(githubCIStateCacheKey(webhook.githubRepo, headSha));
			const kind = classifyGitHubCIState(wr.status ?? "", wr.conclusion ?? "");
			if (!kind) {
				return jsonRes(200, { ok: true, ignored: `workflow_run.${action}` });
			}
			const eventState: GitHubCommitCIState = {
				workflowRuns: [
					{
						id: Number(wr.id ?? 0),
						name: String(wr.name ?? ""),
						path: String(wr.path ?? ""),
						event: String(wr.event ?? ""),
						status: String(wr.status ?? ""),
						conclusion: String(wr.conclusion ?? ""),
					},
				],
				checkRuns: [],
			};
			const dedupSkippedJobs: string[] = [];
			const normSha = headSha.toLowerCase();
			for (const run of ctrl.store.ci.activeRuns()) {
				if (
					run.project !== webhook.project ||
					!shouldDedupWithGitHub(run) ||
					run.sha.toLowerCase() !== normSha
				) {
					continue;
				}
				const match = matchGitHubWorkflowDeduplication(eventState, {
					workflowFile: run.workflowFile,
					workflowName: run.workflowName,
					event: run.event,
				});
				if (!match) continue;
				const runSkipped: string[] = [];
				for (const job of ctrl.store.ci.listJobs(run.id)) {
					if ((job.status !== "queued" && job.status !== "running") || job.attempt > 1) continue;
					dedupSkipActiveJob(run, job, match.reason, nowMs);
					dedupSkippedJobs.push(job.id);
					runSkipped.push(job.id);
				}
				if (runSkipped.length > 0) {
					const stillActive = await settleRun(ctrl.store.ci.getRun(run.id));
					if (stillActive) {
						scheduleGitHubSync(ctrl.store.ci.getRun(run.id), runSkipped);
					}
				}
			}
			return jsonRes(200, { ok: true, event: "workflow_run", action, dedupSkippedJobs });
		}

		const sender =
			payload.sender && typeof payload.sender === "object"
				? String((payload.sender as { login?: string }).login ?? "")
				: "";
		const workflows = ctrl.store.ci
			.listWorkflows(webhook.project)
			.filter((wf) => !wf.paused && (!webhook.repo || !wf.repo || wf.repo === webhook.repo));

		if (event === "push") {
			const deleted = Boolean(payload.deleted);
			const sha = typeof payload.after === "string" ? payload.after.trim() : "";
			const ref = typeof payload.ref === "string" ? payload.ref.trim() : "";
			if (deleted || !sha || sha === ZERO_SHA || !ref) {
				return jsonRes(200, { ok: true, ignored: "branch/tag deletion or empty push" });
			}
			const pusherName =
				payload.pusher && typeof payload.pusher === "object"
					? String((payload.pusher as { name?: string }).name ?? "")
					: "";
			const actor = sender || pusherName || "github";
			const isBranch = ref.startsWith("refs/heads/");
			const isTag = ref.startsWith("refs/tags/");
			const shortName = isBranch
				? ref.slice("refs/heads/".length)
				: isTag
					? ref.slice("refs/tags/".length)
					: ref;
			const isDefaultBranch = Boolean(
				isBranch && repoObj?.default_branch && shortName === repoObj.default_branch,
			);

			const head = payload.head_commit as { id?: string; tree_id?: string } | undefined;
			let treeSha =
				head?.id === sha && head.tree_id && FULL_SHA_RE.test(head.tree_id)
					? head.tree_id
					: undefined;
			const beforeSha = typeof payload.before === "string" ? payload.before.trim() : "";
			const triggeredRuns: string[] = [];
			const skippedWorkflows: Array<{ workflow: string; reason: string }> = [];
			let ghStateFetched = false;
			let ghCommitState: GitHubCommitCIState | null = null;
			const getDeliveryGitHubState = async (): Promise<GitHubCommitCIState | null> => {
				if (ghStateFetched) return ghCommitState;
				ghStateFetched = true;
				ghCommitState = await getGitHubCommitCIStateForWebhook(webhook, sha);
				return ghCommitState;
			};
			for (const wf of workflows) {
				const pushBranches = parseJsonObject<string[]>(wf.pushBranchesJson, []);
				const pushTags = parseJsonObject<string[]>(wf.pushTagsJson, []);
				const matched =
					(isBranch && matchesGitHubRefPatterns(shortName, pushBranches)) ||
					(isTag && matchesGitHubRefPatterns(shortName, pushTags));
				if (!matched) {
					// Keep schedule-only / workflow_dispatch-only registrations in sync
					// whenever a push to the default branch updates their YAML (#17505).
					if (
						isDefaultBranch &&
						wf.workflowFile &&
						pushPayloadTouchesFile(payload, wf.workflowFile)
					) {
						const fetchedYaml = await fetchWorkflowYamlFromGitHub(webhook, wf.workflowFile, sha);
						if (fetchedYaml && fetchedYaml !== wf.workflowYaml) {
							try {
								const refreshed = parseWorkflowPlan(fetchedYaml, wf.workflowFile || wf.name);
								syncWorkflowFromPlan(wf, refreshed, fetchedYaml, nowMs);
							} catch {
								// Leave stored registration intact if the edited YAML is invalid.
							}
						}
					}
					continue;
				}

				let rawYaml = wf.workflowYaml;
				let plan: ParsedWorkflow;
				const fetchedYaml = await fetchWorkflowYamlFromGitHub(webhook, wf.workflowFile, sha);
				if (fetchedYaml) {
					try {
						plan = parseWorkflowPlan(fetchedYaml, wf.workflowFile || wf.name);
						rawYaml = fetchedYaml;
						if (isDefaultBranch) {
							syncWorkflowFromPlan(wf, plan, rawYaml, nowMs);
						}
					} catch {
						plan = parseWorkflowPlan(wf.workflowYaml, wf.workflowFile || wf.name);
					}
				} else {
					plan = parseWorkflowPlan(wf.workflowYaml, wf.workflowFile || wf.name);
				}

				const wfExcludeJobs = parseJsonObject<string[]>(wf.excludeJobsJson, []);
				const adopted = await tryAdoptActiveRunForSHA({
					plan,
					project: wf.project,
					repo: wf.repo || webhook.repo,
					sha,
					excludeJobs: wfExcludeJobs,
					webhookId: webhook.id,
					githubRepo: webhook.githubRepo,
					githubPrNumber: 0,
					githubDeliveryId: triggeredRuns.length === 0 ? deliveryId : "",
				});
				if (!adopted) {
					const ghState = await getDeliveryGitHubState();
					const dedup = ghState
						? matchGitHubWorkflowDeduplication(ghState, {
								workflowFile: wf.workflowFile,
								workflowName: plan.name,
								event: "push",
							})
						: null;
					if (dedup) {
						skippedWorkflows.push({ workflow: wf.name, reason: dedup.reason });
						ctrl.store.daemonLogs.log(
							DaemonLogLevel.INFO,
							"skipped duplicate CI workflow already on GitHub Actions",
							{
								project: wf.project,
								workflow: wf.name,
								sha: sha.slice(0, 12),
								event: "push",
								reason: dedup.reason,
							},
							nowMs,
						);
						continue;
					}
				}
				const run =
					adopted ??
					(await createAndLaunchRun({
						plan,
						rawYaml,
						project: wf.project,
						repo: wf.repo || webhook.repo,
						workflowFile: wf.workflowFile,
						ref,
						sha,
						treeSha: (treeSha ??= await resolveTree(webhook, sha)),
						event: "push",
						actor,
						jobFilter: "",
						excludeJobs: wfExcludeJobs,
						extraEnv: beforeSha ? { GITHUB_EVENT_BEFORE: beforeSha } : {},
						hasCustomEnv: false,
						keepOnFail: Boolean(wf.keepOnFail),
						keepWorkspace: false,
						webhookId: webhook.id,
						githubRepo: webhook.githubRepo,
						githubPrNumber: 0,
						githubDeliveryId: triggeredRuns.length === 0 ? deliveryId : "",
					}));
				ctrl.store.ci.updateWorkflow(wf.id, {
					lastRunId: run.id,
					lastRunAt: nowMs,
					updatedAt: nowMs,
				});
				triggeredRuns.push(run.id);
			}
			return jsonRes(
				200,
				{
					ok: true,
					event: "push",
					ref,
					sha,
					triggeredRuns,
					...(skippedWorkflows.length > 0 ? { skippedWorkflows } : {}),
				},
				triggeredRuns.length,
			);
		}

		if (event === "pull_request") {
			const action = typeof payload.action === "string" ? payload.action : "";
			const pr =
				payload.pull_request && typeof payload.pull_request === "object"
					? (payload.pull_request as {
							number?: number;
							draft?: boolean;
							merged?: boolean;
							user?: { login?: string };
							head?: { sha?: string; ref?: string; repo?: { full_name?: string } | null };
							base?: { sha?: string; ref?: string; repo?: { full_name?: string } | null };
						})
					: undefined;
			const prNumber = Number(pr?.number ?? payload.number ?? 0);

			if (action === "closed") {
				if (!prNumber) {
					return jsonRes(400, {
						ok: false,
						error: "pull_request payload missing number",
					});
				}
				const merged = Boolean(pr?.merged);
				const reason = merged ? `PR #${prNumber} was merged` : `PR #${prNumber} was closed`;
				const webhookRepo = webhook.githubRepo.toLowerCase();
				const active = ctrl.store.ci.activeRunsForPR(webhook.project, "", prNumber);
				const cancelledRuns: string[] = [];
				for (const oldRun of active) {
					if (oldRun.githubRepo && webhookRepo && oldRun.githubRepo.toLowerCase() !== webhookRepo) {
						continue;
					}
					await cancelRunInternal(oldRun.id, reason);
					cancelledRuns.push(oldRun.id);
				}
				return jsonRes(200, {
					ok: true,
					event: "pull_request",
					action,
					merged,
					prNumber,
					cancelledRuns,
				});
			}

			if (!["opened", "synchronize", "reopened", "ready_for_review"].includes(action)) {
				return jsonRes(200, { ok: true, ignored: `pull_request.${action}` });
			}
			const sha = (pr?.head?.sha ?? "").trim();
			const baseBranch = (pr?.base?.ref ?? "").trim();
			const baseSha = (pr?.base?.sha ?? "").trim();
			if (!prNumber || !sha) {
				return jsonRes(400, {
					ok: false,
					error: "pull_request payload missing number or head.sha",
				});
			}

			const headRepoName = (pr?.head?.repo?.full_name ?? "").toLowerCase();
			const baseRepoName = (pr?.base?.repo?.full_name ?? webhook.githubRepo).toLowerCase();
			const isFork = !headRepoName || headRepoName !== baseRepoName;
			if (isFork && !webhook.allowForkPrs) {
				return jsonRes(200, {
					ok: true,
					ignored: "fork pull request blocked (enable --allow-fork-prs to run)",
					prNumber,
				});
			}

			const ref = `refs/pull/${prNumber}/merge`;
			const actor = sender || pr?.user?.login || "github";
			let treeSha: string | undefined;
			let mergeBase: string | undefined;
			const triggeredRuns: string[] = [];
			const skippedWorkflows: Array<{ workflow: string; reason: string }> = [];
			let ghStateFetched = false;
			let ghCommitState: GitHubCommitCIState | null = null;
			const getDeliveryGitHubState = async (): Promise<GitHubCommitCIState | null> => {
				if (ghStateFetched) return ghCommitState;
				ghStateFetched = true;
				ghCommitState = await getGitHubCommitCIStateForWebhook(webhook, sha);
				return ghCommitState;
			};

			for (const wf of workflows) {
				if (!wf.pullRequest) continue;

				let rawYaml = wf.workflowYaml;
				let plan: ParsedWorkflow;
				const fetchedYaml = await fetchWorkflowYamlFromGitHub(webhook, wf.workflowFile, sha);
				if (fetchedYaml) {
					try {
						plan = parseWorkflowPlan(fetchedYaml, wf.workflowFile || wf.name);
						rawYaml = fetchedYaml;
					} catch {
						plan = parseWorkflowPlan(wf.workflowYaml, wf.workflowFile || wf.name);
					}
				} else {
					plan = parseWorkflowPlan(wf.workflowYaml, wf.workflowFile || wf.name);
				}

				if (!plan.triggers.pullRequest || !plan.triggers.pullRequestTypes.includes(action)) {
					continue;
				}
				if (
					plan.triggers.pullRequestBranches.length > 0 &&
					baseBranch &&
					!matchesGitHubRefPatterns(baseBranch, plan.triggers.pullRequestBranches)
				) {
					continue;
				}

				// Cancel superseded in-progress runs for the same PR when new commits arrive
				// (skip cancelling any active run already testing this exact SHA).
				if (action === "synchronize") {
					const normSha = sha.toLowerCase();
					const stale = ctrl.store.ci.activeRunsForPR(wf.project, plan.name, prNumber);
					for (const oldRun of stale) {
						if (oldRun.sha.toLowerCase() === normSha) continue;
						await cancelRunInternal(
							oldRun.id,
							`Superseded by new commit ${sha.slice(0, 7)} on PR #${prNumber}`,
						);
					}
				}

				const wfExcludeJobs = parseJsonObject<string[]>(wf.excludeJobsJson, []);
				mergeBase ??=
					FULL_SHA_RE.test(baseSha) && !(await headContainsBase(webhook, baseSha, sha))
						? baseSha.toLowerCase()
						: "";
				const adopted = await tryAdoptActiveRunForSHA({
					plan,
					project: wf.project,
					repo: wf.repo || webhook.repo,
					sha,
					mergeBase,
					excludeJobs: wfExcludeJobs,
					webhookId: webhook.id,
					githubRepo: webhook.githubRepo,
					githubPrNumber: prNumber,
					githubDeliveryId: triggeredRuns.length === 0 ? deliveryId : "",
				});
				if (!adopted) {
					const ghState = await getDeliveryGitHubState();
					const dedup = ghState
						? matchGitHubWorkflowDeduplication(ghState, {
								workflowFile: wf.workflowFile,
								workflowName: plan.name,
								event: "pull_request",
							})
						: null;
					if (dedup) {
						skippedWorkflows.push({ workflow: wf.name, reason: dedup.reason });
						ctrl.store.daemonLogs.log(
							DaemonLogLevel.INFO,
							"skipped duplicate CI workflow already on GitHub Actions",
							{
								project: wf.project,
								workflow: wf.name,
								sha: sha.slice(0, 12),
								event: "pull_request",
								prNumber,
								reason: dedup.reason,
							},
							nowMs,
						);
						continue;
					}
				}
				const run =
					adopted ??
					(await createAndLaunchRun({
						plan,
						rawYaml,
						project: wf.project,
						repo: wf.repo || webhook.repo,
						workflowFile: wf.workflowFile,
						ref,
						sha,
						treeSha: (treeSha ??= await resolveTree(webhook, sha)),
						mergeBase,
						event: "pull_request",
						actor,
						jobFilter: "",
						excludeJobs: wfExcludeJobs,
						extraEnv: {
							GITHUB_BASE_REF: baseBranch,
							GITHUB_BASE_SHA: baseSha,
							GITHUB_HEAD_REF: pr?.head?.ref ?? "",
							GITHUB_HEAD_SHA: sha,
							GITHUB_PR_NUMBER: String(prNumber),
							GITHUB_EVENT_ACTION: action,
							GITHUB_PR_DRAFT: pr?.draft ? "true" : "false",
							GITHUB_PR_IS_FORK: isFork ? "true" : "false",
						},
						hasCustomEnv: false,
						keepOnFail: Boolean(wf.keepOnFail),
						keepWorkspace: false,
						webhookId: webhook.id,
						githubRepo: webhook.githubRepo,
						githubPrNumber: prNumber,
						githubDeliveryId: triggeredRuns.length === 0 ? deliveryId : "",
					}));
				ctrl.store.ci.updateWorkflow(wf.id, {
					lastRunId: run.id,
					lastRunAt: nowMs,
					updatedAt: nowMs,
				});
				triggeredRuns.push(run.id);
			}

			return jsonRes(
				200,
				{
					ok: true,
					event: "pull_request",
					action,
					prNumber,
					sha,
					triggeredRuns,
					...(skippedWorkflows.length > 0 ? { skippedWorkflows } : {}),
				},
				triggeredRuns.length,
			);
		}

		return jsonRes(200, { ok: true, ignored: `unsupported event "${event}"` });
	}

	function resolveJobInRun(
		rawRunId: string,
		rawJobRef: string,
		opts: { allowDefaultFirst: boolean },
	): CIJobRow {
		let runId = rawRunId.trim();
		let jobRef = rawJobRef.trim();
		let jobs = ctrl.store.ci.listJobs(runId);
		if (jobs.length === 0 && !jobRef && runId.includes("/")) {
			const slash = runId.indexOf("/");
			const candidateRun = runId.slice(0, slash);
			const candidateJob = runId.slice(slash + 1);
			const splitJobs = ctrl.store.ci.listJobs(candidateRun);
			if (splitJobs.length > 0) {
				runId = candidateRun;
				jobRef = candidateJob;
				jobs = splitJobs;
			}
		}
		if (jobs.length === 0) {
			throw hotbedError(ErrorCode.NotFound, `no jobs found for CI run "${runId}"`);
		}
		if (!jobRef) {
			if (opts.allowDefaultFirst) {
				return jobs[0];
			}
			throw hotbedError(ErrorCode.InvalidArgs, "job_id is required");
		}
		const prefixed = `${runId}/${jobRef}`;
		const job =
			jobs.find((j) => j.id === jobRef) ??
			jobs.find((j) => j.id === prefixed) ??
			jobs.find((j) => j.name === jobRef) ??
			jobs.find((j) => j.jobKey === jobRef);
		if (!job) {
			const prefix = `${runId}/`;
			const maxListed = 12;
			const listed = jobs.slice(0, maxListed).map((j) => {
				const shortId = j.id.startsWith(prefix) ? j.id.slice(prefix.length) : j.id;
				return j.name && j.name !== shortId && j.name !== j.jobKey
					? `${shortId} (${j.name})`
					: shortId;
			});
			const extra = jobs.length > maxListed ? `, ... (+${jobs.length - maxListed} more)` : "";
			throw hotbedError(
				ErrorCode.NotFound,
				`CI job "${jobRef}" not found in run "${runId}"`,
			).withSuggestion(`available jobs: ${listed.join(", ")}${extra}`);
		}
		return job;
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

			const extraEnv = parseEnvKV(req.env);
			const run = await createAndLaunchRun({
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
				extraEnv,
				hasCustomEnv: Object.keys(extraEnv).length > 0,
				rawInputs: req.inputs,
				keepOnFail: req.keepOnFail,
				keepWorkspace: req.keepWorkspace,
				fresh: req.fresh,
				treeSha: req.treeSha,
				dirty: req.dirty,
				localGitBundle: req.localGitBundle.byteLength > 0 ? req.localGitBundle : undefined,
				requestedSessionId: req.sessionId.trim(),
			});

			const counts = ctrl.store.ci.listRunJobCounts([run.id]).get(run.id);
			return toProtoRun(run, { counts });
		},

		listCIRuns(req) {
			let repoFilter = "";
			let inferredProject = "";
			const rawRepo = req.repo.trim();
			if (rawRepo) {
				const allRepos = ctrl.store.projects.listRepos();
				const canon = canonicalRemote(rawRepo);
				const found =
					allRepos.find((r) => r.id === rawRepo) ??
					allRepos.find((r) => r.aliasIds.includes(rawRepo)) ??
					allRepos.find((r) => canonicalRemote(r.url) === canon);
				if (!found) {
					throw hotbedError(ErrorCode.NotFound, `no repo ${rawRepo}`).withSuggestion(
						"hotbed repo ls",
					);
				}
				repoFilter = found.id;
				if (!req.all && !req.project) {
					const holding = ctrl.store.projects.holding(canonicalRemote(found.url));
					if (holding.length === 1) {
						inferredProject = holding[0].name;
					}
				}
			}
			const project = req.all
				? ""
				: req.project
					? ctrl.store.projects.get(req.project).name
					: inferredProject
						? inferredProject
						: repoFilter
							? ""
							: listedProject(ctrl, {
									scope: { case: undefined },
									sessionId: req.sessionId,
									remote: req.checkoutRemote,
								});
			const rows = ctrl.store.ci.listRuns(project, req.limit, req.sha, repoFilter);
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

		async getCIRun(req) {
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
			const failedRootKeys = new Set<string>();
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
				// Only match COMPLETED failed/cancelled jobs so "Rerun Failed Only" can safely run
				// mid-run while sibling jobs are still running or queued!
				for (const k of plan.jobOrder) {
					const legs = existingJobs.filter((j) => j.jobKey === k);
					if (
						legs.some(
							(l) =>
								l.status === "completed" &&
								(l.conclusion === "failure" || l.conclusion === "cancelled"),
						)
					) {
						failedRootKeys.add(k);
					}
				}
				if (failedRootKeys.size === 0) {
					throw hotbedError(ErrorCode.Conflict, `no failed jobs in run "${run.id}"`);
				}
				targetKeys = computeDownstreamSet(plan, [...failedRootKeys]);
			}

			const overrides: CIJobOverrides = {
				extraEnv: parseEnvKV(req.env),
				stepOverrides: parseStepOverrides(req.stepOverrides),
				vmCpus: req.vmCpus > 0 ? req.vmCpus : undefined,
				vmMemoryBytes: req.vmMemoryBytes > 0n ? Number(req.vmMemoryBytes) : undefined,
				arch: req.arch.trim() || undefined,
			};

			if (
				overrides.arch &&
				overrides.arch !== "amd64" &&
				existingJobs.some(
					(j) =>
						targetKeys.has(j.jobKey) &&
						(!targetLeg || j.jobKey !== targetLeg.jobKey || j.id === targetLeg.id) &&
						placementFromRunsOn(j.runsOn).emulate,
				)
			) {
				throw hotbedError(ErrorCode.InvalidArgs, "hotbed-emulated-arm64 requires an amd64 worker");
			}

			// Reset ONLY the selected nodes (or single matrix cell!) to queued with incremented attempt,
			// cleanly stopping any targeted running job while preserving all untouched/running siblings!
			const rerunJobIds: string[] = [];
			for (const job of existingJobs) {
				if (!targetKeys.has(job.jobKey)) continue;
				if (targetLeg && job.jobKey === targetLeg.jobKey && job.id !== targetLeg.id) {
					continue; // Preserve untouched sibling matrix legs!
				}
				if (mode === CIRerunMode.CI_RERUN_MODE_FAILED) {
					if (failedRootKeys.has(job.jobKey)) {
						// For failed root jobKeys, only reset legs that actually failed/cancelled
						// (leave passing, running, or queued sibling matrix legs untouched!).
						if (
							job.status !== "completed" ||
							(job.conclusion !== "failure" && job.conclusion !== "cancelled")
						) {
							continue;
						}
					} else if (job.status !== "completed") {
						// Downstream job still queued/running does not need resetting.
						continue;
					}
				}
				await resetJobForRerun(run, job, {
					overrides,
					keepWorkspace: req.keepWorkspace,
					reason: `CI node rerun (${job.id})`,
				});
				rerunJobIds.push(job.id);
			}

			completedRunArtifactsCache.delete(run.id);
			ctrl.store.ci.updateRun(run.id, {
				status: "running",
				conclusion: "",
				keepOnFail: req.keepOnFail ? 1 : 0,
			});

			const refreshedRun = ctrl.store.ci.getRun(run.id);
			if (rerunJobIds.length > 0) {
				scheduleGitHubSync(refreshedRun, rerunJobIds);
			}
			if (refreshedRun.repo && ctrl.store.fleet.list().length > 0) {
				ctrl.waitUntil(advanceRun(refreshedRun));
			}
			return buildRunDetail(run.id);
		},

		async cancelCIRun(req) {
			const cancelled = await cancelRunInternal(req.runId, "CI run cancelled");
			return toProtoRun(cancelled);
		},

		async getCILog(req) {
			const job = resolveJobInRun(req.runId, req.jobId, { allowDefaultFirst: true });
			const afterOff = Math.max(0, Number(req.afterOffset));
			const maxBytes = req.maxBytes > 0 ? Math.min(req.maxBytes, 4 << 20) : 262144;
			const tailLines = req.tail;
			if (tailLines < 0) {
				throw hotbedError(ErrorCode.InvalidArgs, "tail must be non-negative");
			}
			if (tailLines > 0 && afterOff > 0) {
				throw hotbedError(ErrorCode.InvalidArgs, "cannot combine --tail with --after-offset");
			}
			const requestedSource = req.source.trim().toLowerCase();
			if (requestedSource !== "" && requestedSource !== "live" && requestedSource !== "r2") {
				throw hotbedError(
					ErrorCode.InvalidArgs,
					`invalid CI log source "${req.source}" (expected "live" or "r2")`,
				);
			}

			let commandId = job.commandId;
			if (!commandId && job.mergeGroup && job.status === "queued") {
				const owner = ctrl.store.ci.getJob(mergeGroup(job)!.members[0].jobId);
				if (owner.mergeGroup === job.mergeGroup) commandId = owner.commandId;
			}

			const readR2Page = async (obj: R2ObjectBody) => {
				const metaRaw = Number(obj.customMetadata?.bytesRaw ?? 0);
				const knownTotalBytes =
					Number.isFinite(metaRaw) && metaRaw > 0 ? metaRaw : Math.max(0, job.logBytesRaw);
				const src = obj.body ?? new Uint8Array(await obj.arrayBuffer());
				if (tailLines > 0) {
					const { text, totalBytes, eof } = await readGzippedR2Tail(src, tailLines, maxBytes);
					return {
						totalBytes,
						response: create(GetCILogResponseSchema, {
							runId: job.runId,
							jobId: job.id,
							source: "r2",
							text,
							nextOffset: BigInt(totalBytes),
							eof,
							totalBytes: BigInt(totalBytes),
							expiresAt: BigInt(job.logExpiresAt),
						}),
					};
				}
				const { slice, start, totalBytes, eof } = await readGzippedR2Slice(
					src,
					afterOff,
					maxBytes,
					knownTotalBytes,
				);
				return {
					totalBytes,
					response: create(GetCILogResponseSchema, {
						runId: job.runId,
						jobId: job.id,
						source: "r2",
						text: ciDiagDecoder.decode(slice),
						nextOffset: BigInt(start + slice.byteLength),
						eof,
						totalBytes: BigInt(totalBytes),
						expiresAt: BigInt(job.logExpiresAt),
					}),
				};
			};

			const readLivePage = async (cmdId: string) => {
				if (tailLines > 0) {
					const res = await ctrl.commands.getOutputLines(cmdId, tailLines, maxBytes);
					const text = res.lines.length > 0 ? `${res.lines.join("\n")}\n` : "";
					const byteLen = new TextEncoder().encode(text).byteLength;
					return {
						hasOutput: res.hasOutput,
						hasBytes: byteLen > 0,
						response: create(GetCILogResponseSchema, {
							runId: job.runId,
							jobId: job.id,
							source: "live",
							text,
							nextOffset: BigInt(byteLen),
							eof: res.eof,
							totalBytes: BigInt(byteLen),
							expiresAt: 0n,
						}),
					};
				}
				// Ask for at least 4 bytes so a 2..4-byte UTF-8 sequence starting at
				// afterOff can complete intact even when maxBytes < 4 (#16599).
				const readBudget = Math.max(maxBytes, 4);
				const stream = await ctrl.commands.readOutputChunks(cmdId, afterOff, readBudget);
				let total = 0;
				let floorBytes = 0;
				const parts: Uint8Array[] = [];
				let nextOff = afterOff;
				let hasMoreChunks = Boolean(stream.hasMore);
				for (const ch of stream.chunks) {
					const targetLimit = floorBytes === 0 ? readBudget : maxBytes;
					if (total >= targetLimit) {
						hasMoreChunks = true;
						break;
					}
					if (ch.nextOffset - ch.offset !== ch.data.byteLength) {
						// A dropped-bytes marker stands for its whole range, which no
						// offset can split: it goes on a page of its own if it does not
						// fit this one, cut to the page should it alone be longer.
						if (total > 0 && total + ch.data.byteLength > maxBytes) {
							hasMoreChunks = true;
							break;
						}
						const note = ch.data.subarray(0, utf8SafePageLength(ch.data, maxBytes, true));
						parts.push(note);
						total += note.byteLength;
						floorBytes = total;
						nextOff = ch.nextOffset;
						continue;
					}
					// Keep the normal bytes after floorBytes strictly contiguous in
					// offset space so trimming a trailing partial UTF-8 sequence
					// always adjusts nextOff accurately.
					if (total > floorBytes && ch.offset > nextOff) {
						hasMoreChunks = true;
						break;
					}
					// The chunk holding afterOff starts before it.
					const data = ch.data.subarray(Math.max(0, nextOff - ch.offset));
					if (data.byteLength === 0) continue;
					const take = data.subarray(0, Math.min(data.byteLength, targetLimit - total));
					parts.push(take);
					total += take.byteLength;
					nextOff = Math.max(nextOff, ch.offset) + take.byteLength;
					if (take.byteLength < data.byteLength) {
						hasMoreChunks = true;
						break;
					}
				}
				const merged = new Uint8Array(total);
				let pos = 0;
				for (const p of parts) {
					merged.set(p, pos);
					pos += p.byteLength;
				}
				const contBytes = merged.subarray(floorBytes);
				const contLimit = Math.max(0, maxBytes - floorBytes);
				const contEof = stream.eof && !hasMoreChunks;
				const safeContLen = utf8SafePageLength(contBytes, contLimit, contEof);
				const droppedTail = contBytes.byteLength - safeContLen;
				const page = merged.subarray(0, floorBytes + safeContLen);
				const finalNextOff = nextOff - droppedTail;
				const cut = hasMoreChunks || droppedTail > 0;
				return {
					hasOutput: stream.hasOutput,
					hasBytes: page.byteLength > 0,
					response: create(GetCILogResponseSchema, {
						runId: job.runId,
						jobId: job.id,
						source: "live",
						text: new TextDecoder().decode(page),
						nextOffset: BigInt(finalNextOff),
						eof: stream.eof && !cut,
						totalBytes: BigInt(finalNextOff),
						expiresAt: 0n,
					}),
				};
			};

			// Pinned "r2" source: stay strictly in archived R2 byte coordinates (#16597).
			if (requestedSource === "r2") {
				if (job.logObjectKey && gcBucket) {
					const obj = await gcBucket.get(job.logObjectKey);
					if (obj) {
						return (await readR2Page(obj)).response;
					}
				}
				throw hotbedError(
					ErrorCode.NotFound,
					`archived R2 log for CI job "${job.id}" is not available`,
				);
			}

			// Pinned "live" source: stay strictly in CommandDO offset coordinates even
			// after settlement publishes the shorter R2 archive (#16597).
			if (requestedSource === "live") {
				if (!commandId) {
					if (afterOff > 0) {
						throw hotbedError(
							ErrorCode.NotFound,
							`live log stream for CI job "${job.id}" is not available; restart from offset 0${job.logObjectKey ? ' with source "r2"' : ""}`,
						);
					}
					return create(GetCILogResponseSchema, {
						runId: job.runId,
						jobId: job.id,
						source: "live",
						text: "",
						nextOffset: 0n,
						eof: job.status === "completed",
						totalBytes: 0n,
					});
				}
				const live = await readLivePage(commandId);
				if (!live.hasOutput && afterOff > 0) {
					throw hotbedError(
						ErrorCode.NotFound,
						`live log stream for CI job "${job.id}" is no longer available; restart from offset 0${job.logObjectKey ? ' with source "r2"' : ""}`,
					);
				}
				return live.response;
			}

			// Auto source (""): prefer archived R2 when available, unless an unpinned
			// caller supplies a live cursor past the archived byte length (e.g. past a
			// compaction marker) while CommandDO still holds unread live output (#16597).
			if (job.logObjectKey && gcBucket) {
				if (job.logBytesRaw > 0 && afterOff > job.logBytesRaw && commandId) {
					const live = await readLivePage(commandId);
					if (live.hasOutput && live.hasBytes) {
						return live.response;
					}
				}
				const obj = await gcBucket.get(job.logObjectKey);
				if (obj) {
					const page = await readR2Page(obj);
					if (afterOff > page.totalBytes && commandId) {
						const live = await readLivePage(commandId);
						if (live.hasOutput && live.hasBytes) {
							return live.response;
						}
					}
					return page.response;
				}
			}

			if (commandId) {
				const live = await readLivePage(commandId);
				return live.response;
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
			const job = resolveJobInRun(req.runId, req.jobId, { allowDefaultFirst: false });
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

		async listCIArtifacts(req) {
			const run = ctrl.store.ci.getRun(req.runId);
			const artifacts = await listRunArtifacts(run.id, true, run.status === "completed");
			return create(ListCIArtifactsResponseSchema, {
				runId: run.id,
				artifacts,
			});
		},

		async getCIArtifact(req) {
			const run = ctrl.store.ci.getRun(req.runId);
			const rawName = req.name.trim();
			if (!rawName) {
				throw hotbedError(ErrorCode.InvalidArgs, "artifact name is required");
			}
			if (!gcBucket) {
				throw hotbedError(ErrorCode.Conflict, "R2 bucket (GC_BUCKET) is not configured");
			}
			if (!artifactSecret) {
				throw hotbedError(
					ErrorCode.Conflict,
					"CI_ARTIFACT_SECRET is not configured on this controller",
				);
			}
			const safeRun = sanitizeKey(run.id);
			const safeName = sanitizeKey(rawName);
			if (!safeName || safeName === GIT_BUNDLE_ARTIFACT_NAME) {
				throw hotbedError(
					ErrorCode.NotFound,
					`CI artifact "${rawName}" not found for run "${run.id}"`,
				).withSuggestion(`run \`hotbed ci artifacts ${run.id}\` to list available artifacts`);
			}
			const r2Key = `${DEFAULT_CI_R2_PREFIX}/${ctrl.clusterId}/artifacts/${safeRun}/${safeName}.tar`;
			const head = await gcBucket.head(r2Key);
			const nowMs = ctrl.now();
			const metaExp = Number(head?.customMetadata?.expiresAt ?? "0");
			if (!head || (metaExp > 0 && metaExp <= nowMs)) {
				throw hotbedError(
					ErrorCode.NotFound,
					`CI artifact "${rawName}" not found for run "${run.id}"`,
				).withSuggestion(`run \`hotbed ci artifacts ${run.id}\` to list available artifacts`);
			}
			const downloadToken = await signCIArtifactReadToken(
				artifactSecret,
				ctrl.clusterId,
				safeRun,
				nowMs + CI_ARTIFACT_DOWNLOAD_TOKEN_TTL_MS,
			);
			const displayName = head.customMetadata?.name?.trim() || rawName;
			return create(GetCIArtifactResponseSchema, {
				artifact: create(CIArtifactSchema, {
					runId: run.id,
					name: displayName,
					sizeBytes: BigInt(head.size),
					uploadedAt: BigInt(head.uploaded.getTime()),
					expiresAt: metaExp > 0 ? BigInt(Math.floor(metaExp)) : 0n,
					downloadUrl: artifactDownloadURL(safeRun, safeName),
					downloadToken,
				}),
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
					boundJobAnnotations(
						req.annotations.map((a) => ({
							level: a.level,
							title: a.title,
							message: a.message,
							file: a.file,
							line: a.line,
							col: a.col,
						})),
					),
				),
				summary: boundJobSummary(req.summary),
				errorMsg: boundJobErrorMsg(req.errorMsg),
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
			if (meta.bytesRaw > MAX_CI_BLOB_RPC_BYTES) {
				throw hotbedError(
					ErrorCode.InvalidArgs,
					`CI blob "${meta.name || meta.objectKey}" is ${meta.bytesRaw} bytes, exceeding GetCIBlob RPC limit (${MAX_CI_BLOB_RPC_BYTES} bytes)`,
				).withSuggestion("download large CI logs via GetCILog pagination or artifacts via HTTP");
			}
			const obj = await gcBucket.get(meta.objectKey);
			if (!obj) {
				throw hotbedError(
					ErrorCode.NotFound,
					`CI blob "${meta.objectKey}" expired or missing from R2`,
				);
			}
			const src = obj.body ?? new Uint8Array(await obj.arrayBuffer());
			let plain: Uint8Array;
			try {
				plain = await readGzippedR2Bytes(src, MAX_CI_BLOB_RPC_BYTES);
			} catch (err) {
				if (err instanceof GzippedBodyTooLargeError) {
					throw hotbedError(
						ErrorCode.InvalidArgs,
						`CI blob "${meta.name || meta.objectKey}" exceeds GetCIBlob RPC limit (${MAX_CI_BLOB_RPC_BYTES} bytes)`,
					).withSuggestion("download large CI logs via GetCILog pagination or artifacts via HTTP");
				}
				throw err;
			}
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
			const lastRunIds = rows.map((r) => r.lastRunId).filter(Boolean);
			const lastRuns = ctrl.store.ci.getRunsBatch
				? ctrl.store.ci.getRunsBatch(lastRunIds)
				: undefined;
			return create(ListCIWorkflowsResponseSchema, {
				workflows: rows.map((row) =>
					toProtoWorkflow(row, lastRuns ? (lastRuns.get(row.lastRunId) ?? null) : undefined),
				),
			});
		},

		async triggerCIWorkflow(req, ctx) {
			const caller = getCaller(ctx.values);
			const { project } = resolveProjectAndRepo(req.project, "", req.sessionId, req.checkoutRemote);
			const wf = ctrl.store.ci.getWorkflow(project, req.name.trim());
			const nowMs = ctrl.now();
			const defaultRef = wf.defaultRef || "refs/heads/main";
			const ref = req.ref.trim() || defaultRef;
			const sha = req.sha.trim();
			const { plan, rawYaml } = await registeredWorkflow(
				wf,
				req.localGitBundle.byteLength ? "" : sha || ref,
				!sha && ref === defaultRef,
				nowMs,
			);
			const extraEnv = parseEnvKV(req.env);
			const run = await createAndLaunchRun({
				plan,
				rawYaml,
				project: wf.project,
				repo: wf.repo,
				workflowFile: wf.workflowFile,
				ref,
				sha,
				event: req.event.trim() || "workflow_dispatch",
				actor: caller.login || "hotbed",
				jobFilter: req.jobFilter,
				excludeJobs: [...parseJsonObject<string[]>(wf.excludeJobsJson, []), ...req.excludeJobs],
				extraEnv,
				hasCustomEnv: Object.keys(extraEnv).length > 0,
				rawInputs: req.inputs,
				keepOnFail: Boolean(wf.keepOnFail),
				keepWorkspace: req.keepWorkspace,
				fresh: req.fresh,
				treeSha: req.treeSha,
				dirty: req.dirty,
				localGitBundle: req.localGitBundle.byteLength > 0 ? req.localGitBundle : undefined,
				requestedSessionId: req.sessionId.trim(),
			});
			ctrl.store.ci.updateWorkflow(wf.id, {
				lastRunId: run.id,
				lastRunAt: nowMs,
				updatedAt: nowMs,
			});
			const counts = ctrl.store.ci.listRunJobCounts([run.id]).get(run.id);
			return toProtoRun(run, { counts });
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

		async createCIWebhook(req, ctx) {
			const caller = getCaller(ctx.values);
			if (!isOrgAdminCaller(caller)) {
				throw hotbedError(
					ErrorCode.NotAuthorized,
					"only organization admins may create CI webhooks",
				);
			}
			const { project, repo } = resolveProjectAndRepo(
				req.project,
				req.repo,
				req.sessionId,
				req.checkoutRemote,
			);
			const reportMode = validateReportMode(req.reportMode);
			let projectFirstRemote = "";
			try {
				projectFirstRemote = ctrl.store.projects.get(project).repos[0] ?? "";
			} catch {
				projectFirstRemote = "";
			}
			const rawRepo =
				req.githubRepo.trim() ||
				resolveRepoUrl(project, repo) ||
				projectFirstRemote ||
				req.checkoutRemote.trim();
			const parsed = parseGitHubOwnerRepo(rawRepo, req.githubHost || "github.com");
			if (!parsed) {
				throw hotbedError(
					ErrorCode.InvalidArgs,
					`github_repo "${rawRepo}" must be a valid "owner/repo" (pass --github-repo owner/repo or attach a GitHub repo to the project)`,
				);
			}
			const githubHost = (req.githubHost.trim() || parsed.host || "github.com").toLowerCase();
			const appId = req.appId.trim();
			const appInstallationId = req.appInstallationId.trim();
			const appPrivateKeyPem = req.appPrivateKeyPem.trim();
			if (appPrivateKeyPem) {
				try {
					parsePemPrivateKeyToPkcs8(appPrivateKeyPem);
				} catch (err) {
					throw hotbedError(
						ErrorCode.InvalidArgs,
						`invalid app_private_key_pem: ${fromUnknownError(err).message}`,
					);
				}
			}
			if (reportMode === "check_run" && (!appId || !appPrivateKeyPem)) {
				throw hotbedError(
					ErrorCode.InvalidArgs,
					"report_mode=check_run requires --app-id and --app-private-key-file (GitHub Checks API requires a GitHub App)",
				);
			}
			const secret = req.secret.trim() || `whsec_${randomHex(24)}`;
			if (/[\r\n\0]/.test(secret) || secret.length < 12) {
				throw hotbedError(
					ErrorCode.InvalidArgs,
					"webhook secret must be at least 12 characters with no control characters",
				);
			}
			const id = `ghw_${randomHex(6)}`;
			const url = webhookPublicUrl(id);
			let githubHookId = "";
			if (req.install) {
				if (!/^https?:\/\//i.test(url)) {
					throw hotbedError(
						ErrorCode.InvalidArgs,
						`cannot auto-install webhook on GitHub: controller public origin is not known yet (got "${url}")`,
					);
				}
				const cred = await resolveGitHubApiToken(ctrl, githubHost, parsed.owner, parsed.repo);
				try {
					githubHookId = await installGitHubRepoWebhook({
						apiBase: cred.apiBase,
						token: cred.token,
						owner: parsed.owner,
						repo: parsed.repo,
						webhookUrl: url,
						secret,
					});
				} catch (err) {
					throw hotbedError(ErrorCode.Internal, fromUnknownError(err).message);
				}
			}
			const nowMs = ctrl.now();
			const row: CIGithubWebhookRow = {
				id,
				project,
				repo,
				githubRepo: parsed.fullName,
				githubHost,
				secret,
				reportMode,
				appId,
				appInstallationId,
				appPrivateKeyPem,
				allowForkPrs: req.allowForkPrs ? 1 : 0,
				githubHookId,
				active: 1,
				lastDeliveryAt: 0,
				lastDeliveryId: "",
				lastEvent: "",
				lastError: "",
				createdAt: nowMs,
				updatedAt: nowMs,
			};
			ctrl.store.ci.insertWebhook(row);
			return create(CreateCIWebhookResponseSchema, {
				webhook: toProtoWebhook(row),
				secret,
			});
		},

		listCIWebhooks(req) {
			const project = req.all
				? ""
				: listedProject(ctrl, {
						scope: req.project ? { case: "project", value: req.project } : { case: undefined },
						sessionId: req.sessionId,
						remote: req.checkoutRemote,
					});
			const rows = ctrl.store.ci.listWebhooks(project);
			return create(ListCIWebhooksResponseSchema, {
				webhooks: rows.map((r) => toProtoWebhook(r)),
			});
		},

		getCIWebhook(req) {
			const row = ctrl.store.ci.getWebhook(req.id.trim());
			return toProtoWebhook(row);
		},

		updateCIWebhook(req, ctx) {
			const caller = getCaller(ctx.values);
			if (!isOrgAdminCaller(caller)) {
				throw hotbedError(
					ErrorCode.NotAuthorized,
					"only organization admins may update CI webhooks",
				);
			}
			const existing = ctrl.store.ci.getWebhook(req.id.trim());
			const patch: Partial<CIGithubWebhookRow> = { updatedAt: ctrl.now() };
			if (req.active !== undefined) {
				patch.active = req.active ? 1 : 0;
			}
			if (req.allowForkPrs !== undefined) {
				patch.allowForkPrs = req.allowForkPrs ? 1 : 0;
			}
			if (req.reportMode.trim()) {
				patch.reportMode = validateReportMode(req.reportMode);
			}
			if (req.appId.trim()) {
				patch.appId = req.appId.trim();
				appTokenCache.delete(existing.id);
			}
			if (req.appInstallationId.trim()) {
				patch.appInstallationId = req.appInstallationId.trim();
				appTokenCache.delete(existing.id);
			}
			if (req.appPrivateKeyPem.trim()) {
				const pem = req.appPrivateKeyPem.trim();
				try {
					parsePemPrivateKeyToPkcs8(pem);
				} catch (err) {
					throw hotbedError(
						ErrorCode.InvalidArgs,
						`invalid app_private_key_pem: ${fromUnknownError(err).message}`,
					);
				}
				patch.appPrivateKeyPem = pem;
				appTokenCache.delete(existing.id);
			}
			let newSecret = "";
			if (req.secret.trim()) {
				const s = req.secret.trim();
				if (/[\r\n\0]/.test(s) || s.length < 12) {
					throw hotbedError(
						ErrorCode.InvalidArgs,
						"webhook secret must be at least 12 characters with no control characters",
					);
				}
				patch.secret = s;
				newSecret = s;
			} else if (req.rotateSecret) {
				newSecret = `whsec_${randomHex(24)}`;
				patch.secret = newSecret;
			}
			const nextMode = patch.reportMode ?? existing.reportMode;
			const nextAppId = patch.appId ?? existing.appId;
			const nextPem = patch.appPrivateKeyPem ?? existing.appPrivateKeyPem;
			if (nextMode === "check_run" && (!nextAppId || !nextPem)) {
				throw hotbedError(
					ErrorCode.InvalidArgs,
					"report_mode=check_run requires --app-id and --app-private-key-file",
				);
			}
			ctrl.store.ci.updateWebhook(existing.id, patch);
			const updated = ctrl.store.ci.getWebhook(existing.id);
			return create(UpdateCIWebhookResponseSchema, {
				webhook: toProtoWebhook(updated),
				secret: newSecret,
			});
		},

		async deleteCIWebhook(req, ctx) {
			const caller = getCaller(ctx.values);
			if (!isOrgAdminCaller(caller)) {
				throw hotbedError(
					ErrorCode.NotAuthorized,
					"only organization admins may delete CI webhooks",
				);
			}
			const existing = ctrl.store.ci.getWebhook(req.id.trim());
			let uninstalledFromGithub = false;
			if (req.uninstall && existing.githubHookId) {
				const parsed = parseGitHubOwnerRepo(
					existing.githubRepo,
					existing.githubHost || "github.com",
				);
				if (parsed) {
					const cred = await resolveGitHubApiToken(
						ctrl,
						existing.githubHost || parsed.host,
						parsed.owner,
						parsed.repo,
					);
					try {
						uninstalledFromGithub = await uninstallGitHubRepoWebhook({
							apiBase: cred.apiBase,
							token: cred.token,
							owner: parsed.owner,
							repo: parsed.repo,
							hookId: existing.githubHookId,
						});
					} catch (err) {
						throw hotbedError(ErrorCode.Internal, fromUnknownError(err).message);
					}
				}
			}
			appTokenCache.delete(existing.id);
			ctrl.store.ci.deleteWebhook(existing.id);
			return create(DeleteCIWebhookResponseSchema, {
				id: existing.id,
				uninstalledFromGithub,
			});
		},

		async skipCIJobs(req, ctx) {
			const caller = getCaller(ctx.values);
			const reason = req.reason.trim();
			if (!reason) {
				throw hotbedError(ErrorCode.InvalidArgs, "--reason is required when skipping CI jobs");
			}
			const selectors: string[] = [];
			const seenSel = new Set<string>();
			for (const raw of req.jobs) {
				const s = raw.trim();
				if (!s) continue;
				const k = s.toLowerCase();
				if (seenSel.has(k)) continue;
				seenSel.add(k);
				selectors.push(s);
			}
			if (req.allJobs && selectors.length > 0) {
				throw hotbedError(ErrorCode.InvalidArgs, "cannot combine --all with --job");
			}
			if (!req.allJobs && selectors.length === 0) {
				throw hotbedError(ErrorCode.InvalidArgs, "pass --all or at least one --job selector");
			}

			const runId = req.runId.trim();
			const targetRun = runId ? ctrl.store.ci.getRun(runId) : undefined;
			let project = "";
			let repo = "";
			let sha = req.sha.trim().toLowerCase();
			let treeSha = req.treeSha.trim().toLowerCase();
			let workflowName = req.workflow.trim();

			if (targetRun) {
				// A skip targeting an explicit --run always belongs to that run's project/repo,
				// never an unrelated ambient HOTBED_PROJECT/HOTBED_REPO from the caller's shell.
				project = targetRun.project;
				repo = targetRun.repo || req.repo.trim();
				if (!sha) sha = targetRun.sha;
				if (!treeSha) treeSha = targetRun.treeSha;
				if (!workflowName) workflowName = targetRun.workflowName;
			} else {
				const resolved = resolveProjectAndRepo(
					req.project,
					req.repo,
					req.sessionId,
					req.checkoutRemote,
				);
				project = resolved.project;
				repo = resolved.repo;
			}

			if (sha && !FULL_SHA_RE.test(sha)) {
				throw hotbedError(
					ErrorCode.InvalidArgs,
					`sha "${req.sha}" must be a full 40-character hex commit SHA`,
				);
			}
			if (treeSha && !FULL_SHA_RE.test(treeSha)) {
				throw hotbedError(
					ErrorCode.InvalidArgs,
					`tree_sha "${req.treeSha}" must be a full 40-character hex Git tree SHA`,
				);
			}
			if (!targetRun && !sha && !treeSha) {
				throw hotbedError(
					ErrorCode.InvalidArgs,
					"sha, tree_sha, or --run is required (run inside a clean git checkout or pass --sha / --run)",
				);
			}
			if (workflowName) {
				const reg = ctrl.store.ci.tryGetWorkflow(project, workflowName);
				if (reg) workflowName = reg.workflowName;
			}

			const sessionId = req.sessionId.trim();
			const t3codeThreadId = sessionId
				? (ctrl.store.sessions.tryGet(sessionId)?.t3codeThreadId ?? "")
				: "";

			const nowMs = ctrl.now();
			const rule: CIJobSkipRow = {
				id: `ciskip-${randomHex(4)}`,
				project,
				repo,
				sha,
				treeSha,
				workflowName,
				allJobs: req.allJobs ? 1 : 0,
				jobSelectorsJson: JSON.stringify(selectors),
				reason,
				actor: caller.login || "hotbed",
				sessionId,
				t3codeThreadId,
				createdAt: nowMs,
			};

			// When targeting an explicit --run, fail hard on typos if nothing in that run matches
			// and there are no unexpanded dynamic matrix placeholders that could match later.
			if (targetRun && !req.allJobs) {
				let targetPlan: ParsedWorkflow | null = null;
				try {
					targetPlan = parseWorkflowPlan(targetRun.workflowYaml, targetRun.workflowName);
				} catch {
					targetPlan = null;
				}
				const targetJobs = ctrl.store.ci.listJobs(targetRun.id);
				const hasDynamicPlaceholder = targetJobs.some(
					(j) =>
						j.status === "queued" &&
						isUnexpandedDynamicMatrixPlaceholder(targetPlan, targetRun.id, j),
				);
				const anyMatch = targetJobs.some((j) =>
					ruleMatchesJob(
						rule,
						targetRun.workflowName,
						j,
						isUnexpandedDynamicMatrixPlaceholder(targetPlan, targetRun.id, j),
					),
				);
				if (!anyMatch && !hasDynamicPlaceholder) {
					const avail = [
						...new Set(
							targetJobs.map((j) => (j.name !== j.jobKey ? `${j.jobKey} (${j.name})` : j.jobKey)),
						),
					];
					throw hotbedError(
						ErrorCode.InvalidArgs,
						`no job in run "${targetRun.id}" matched ${selectors.join(", ")} (available: ${avail.join(", ")})`,
					);
				}
			}

			ctrl.store.ci.insertSkip(rule);

			// Apply immediately to the targeted run (if active) and any active runs matching this commit/tree.
			const runsById = new Map<string, CIRunRow>();
			if (targetRun && targetRun.status === "running") {
				runsById.set(targetRun.id, targetRun);
			}
			if (sha || treeSha) {
				for (const r of ctrl.store.ci.activeRuns()) {
					if (r.fresh) continue;
					if (r.project !== project) continue;
					if (repo && r.repo && r.repo !== repo) continue;
					if (workflowName && r.workflowName.toLowerCase() !== workflowName.toLowerCase()) {
						continue;
					}
					const sourceMatch = (sha && r.sha === sha) || (treeSha && r.treeSha === treeSha);
					if (sourceMatch) runsById.set(r.id, r);
				}
			}

			const skippedJobIds: string[] = [];
			const affectedRunIds: string[] = [];
			for (const run of runsById.values()) {
				let runPlan: ParsedWorkflow | null = null;
				try {
					runPlan = parseWorkflowPlan(run.workflowYaml, run.workflowName);
				} catch {
					runPlan = null;
				}
				const jobs = ctrl.store.ci.listJobs(run.id);
				const matchedJobs: CIJobRow[] = [];
				for (const job of jobs) {
					if (job.status !== "queued" && job.status !== "running") continue;
					const placeholder = isUnexpandedDynamicMatrixPlaceholder(runPlan, run.id, job);
					if (!ruleMatchesJob(rule, run.workflowName, job, placeholder)) continue;
					matchedJobs.push(job);
				}
				await Promise.all(matchedJobs.map((job) => skipActiveJob(run, job, rule, nowMs)));
				const runSkipped = matchedJobs.map((job) => job.id);
				skippedJobIds.push(...runSkipped);
				if (runSkipped.length > 0) {
					affectedRunIds.push(run.id);
					const stillActive = await settleRun(ctrl.store.ci.getRun(run.id));
					scheduleGitHubSync(ctrl.store.ci.getRun(run.id), runSkipped);
					if (stillActive && run.repo && ctrl.store.fleet.list().length > 0) {
						dispatchRun(ctrl.store.ci.getRun(run.id));
					}
				}
			}

			return create(SkipCIJobsResponseSchema, {
				skip: toProtoSkip(rule),
				skippedJobIds,
				affectedRunIds,
			});
		},

		listCISkips(req) {
			const project = req.all
				? ""
				: listedProject(ctrl, {
						scope: req.project ? { case: "project", value: req.project } : { case: undefined },
						sessionId: req.sessionId,
						remote: req.checkoutRemote,
					});
			const rows = ctrl.store.ci.listSkips(project, req.limit, req.sha);
			return create(ListCISkipsResponseSchema, {
				skips: rows.map(toProtoSkip),
			});
		},

		deleteCISkip(req) {
			const id = req.id.trim();
			if (!id) {
				throw hotbedError(ErrorCode.InvalidArgs, "skip ID is required");
			}
			const deleted = ctrl.store.ci.deleteSkip(id);
			if (!deleted) {
				throw hotbedError(ErrorCode.NotFound, `CI skip "${id}" not found`);
			}
			return create(DeleteCISkipResponseSchema, { id });
		},

		findCoveringCIJobs(req) {
			if (req.args.length === 0) {
				throw hotbedError(ErrorCode.InvalidArgs, "no command to look for").withSuggestion(
					"hotbed ci covers -- go vet ./...",
				);
			}
			// The command runs in the repo named, or else in the checkout's when the
			// project holds it. The checkout's workflow files are that repo's: hotbed
			// run sends its synced checkout's with the repo named, the CLI's hook the
			// checkout's it runs in with none named. A checkout of a repo the project
			// does not hold says nothing about the project's workflows.
			const resolved = resolveProjectAndRepo(
				req.project,
				req.repo,
				req.sessionId,
				req.checkoutRemote,
			);
			const { project } = resolved;
			let repo = resolved.repo;
			let checkoutWorkflows: Record<string, string> = req.repo ? req.checkoutWorkflows : {};
			if (!req.repo && req.checkoutRemote) {
				const held = heldRepo(project, req.checkoutRemote);
				if (held) {
					repo = held.id || repo;
					checkoutWorkflows = req.checkoutWorkflows;
				}
			}
			// CI runs a workflow by itself only through an active webhook, with the
			// webhook handler's own repo match (handleGitHubWebhook).
			const hooks = ctrl.store.ci
				.listWebhooks(project)
				.filter((h) => h.active && (!h.repo || !repo || h.repo === repo));
			const jobs: CoveringCIJob[] = [];
			for (const wf of ctrl.store.ci.listWorkflows(project)) {
				if (wf.paused || (repo && wf.repo && wf.repo !== repo)) continue;
				if (!hooks.some((h) => !h.repo || !wf.repo || h.repo === wf.repo)) continue;
				// As the webhook reads it at the pushed commit, falling back on the
				// registered copy, as it does when the commit lacks the file. A
				// checkout's copies are those in .github/workflows: one registered
				// elsewhere cannot be read from it, so what CI runs of it is unknown
				// here, and it is left out.
				if (!/^\.github\/workflows\/[^/]+\.ya?ml$/.test(wf.workflowFile)) continue;
				const yaml = checkoutWorkflows[wf.workflowFile] ?? wf.workflowYaml;
				let plan: ParsedWorkflow;
				try {
					plan = parseWorkflowPlan(yaml, wf.workflowFile || wf.name);
				} catch {
					continue; // CI cannot run what it cannot parse either
				}
				const events = coverEvents(plan.triggers, {
					pullRequest: Boolean(wf.pullRequest),
					pushBranches: parseJsonObject<string[]>(wf.pushBranchesJson, []),
				});
				const exclude = parseJsonObject<string[]>(wf.excludeJobsJson, []);
				for (const job of coveringJobs(plan, events, req.args, exclude)) {
					jobs.push(
						create(CoveringCIJobSchema, {
							workflow: wf.name,
							workflowName: plan.name,
							...job,
							workflowChanged: yaml !== wf.workflowYaml,
						}),
					);
				}
			}
			return create(FindCoveringCIJobsResponseSchema, { project, repo, jobs });
		},
	};

	function onSessionPriorityChanged(sessionId: string, priority: number): void {
		if (!sessionId) return;
		let wake = false;
		for (const run of ctrl.store.ci.activeRuns()) {
			if (run.requestedSessionId !== sessionId) continue;
			wake = true;
			for (const job of ctrl.store.ci.listJobs(run.id)) {
				if (job.status !== "queued") continue;
				retryAfter.delete(job.id);
				retryCount.delete(job.id);
				if (priority <= 0) {
					ctrl.capacityWaiters?.delete(job.id);
				}
			}
		}
		if (wake) {
			ctrl.waitUntil(tickCI());
		}
	}

	return {
		impl,
		runner: {
			tickCI,
			resumeStatusReports: () => statusReporter.resume(),
			settleCI,
			onSessionPriorityChanged,
			hasActiveWork: () => ctrl.store.ci.hasActiveWork(),
			handleGitHubWebhook,
			async openHead(f) {
				const run = ctrl.store.ci.tryGetRun(f.runId);
				const hook = run && ctrl.store.ci.tryGetWebhook(run.webhookId);
				if (!hook || !run.githubPrNumber) return false;
				const pr = await githubRepoJson<{
					state: string;
					head?: { sha: string };
					html_url: string;
				}>(hook, "pulls/" + run.githubPrNumber);
				if (!pr) throw new Error("GitHub unavailable");
				return pr.state === "open" && pr.head?.sha === f.headSha && pr.html_url === f.url;
			},
		},
	};
}
