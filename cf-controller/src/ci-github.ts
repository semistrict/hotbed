// GitHub webhook verification, ref glob matching, GitHub App RS256 JWT auth,
// and Commit Status / Check Runs API reporting for Hotbed CI.

import { timingSafeStringEqual } from "./auth.ts";
import { bytesToHex } from "./ids.ts";

export interface GitHubAnnotationInput {
	level?: string;
	title?: string;
	message?: string;
	file?: string;
	line?: number;
	col?: number;
}

export interface GitHubCheckRunInput {
	apiBase: string;
	token: string;
	owner: string;
	repo: string;
	checkRunId?: string;
	name: string;
	headSha: string;
	externalId: string;
	detailsUrl?: string;
	status: "queued" | "in_progress" | "completed";
	conclusion?: "success" | "failure" | "cancelled" | "skipped" | "neutral";
	startedAtMs?: number;
	completedAtMs?: number;
	title: string;
	summary: string;
	annotations?: GitHubAnnotationInput[];
	fetcher?: typeof fetch;
}

export interface GitHubCommitStatusInput {
	apiBase: string;
	token: string;
	owner: string;
	repo: string;
	sha: string;
	state: "pending" | "success" | "failure" | "error";
	context: string;
	description: string;
	targetUrl?: string;
	fetcher?: typeof fetch;
}

export function githubApiBaseForHost(host: string, apiUrlOverride = ""): string {
	const override = apiUrlOverride.trim().replace(/\/+$/, "");
	if (override) return override;
	const clean = host.trim().toLowerCase() || "github.com";
	return clean === "github.com" ? "https://api.github.com" : `https://${clean}/api/v3`;
}

/**
 * Normalizes a GitHub repository reference (`owner/repo`, `github.com/owner/repo`,
 * `https://github.com/owner/repo.git`, or `git@github.com:owner/repo.git`) into
 * `{ host, owner, repo, fullName }`.
 */
export function parseGitHubOwnerRepo(
	raw: string,
	defaultHost = "github.com",
): { host: string; owner: string; repo: string; fullName: string } | null {
	let s = raw.trim();
	if (!s) return null;
	let host = defaultHost.trim().toLowerCase() || "github.com";

	// git@host:owner/repo(.git)
	const scpMatch = /^[^@\s]+@([^:\s/]+):(.+)$/.exec(s);
	if (scpMatch) {
		host = scpMatch[1].toLowerCase();
		s = scpMatch[2];
	} else if (/^https?:\/\//i.test(s) || /^ssh:\/\//i.test(s)) {
		try {
			const u = new URL(s);
			if (u.host) host = u.host.toLowerCase();
			s = u.pathname;
		} catch {
			return null;
		}
	}

	s = s.replace(/^\/+|\/+$/g, "");
	if (s.endsWith(".git")) s = s.slice(0, -4);
	const parts = s.split("/").filter(Boolean);
	if (parts.length === 3 && (parts[0].includes(".") || parts[0].includes(":"))) {
		host = parts[0].toLowerCase();
		parts.shift();
	}
	if (parts.length !== 2) return null;
	const [owner, repo] = parts;
	if (!owner || !repo || /[\s*]/.test(owner) || /[\s*]/.test(repo)) return null;
	return { host, owner, repo, fullName: `${owner}/${repo}` };
}

/** Computes GitHub's `X-Hub-Signature-256` header value (`sha256=<hex>`). */
export async function signGitHubWebhookBody(secret: string, rawBody: string): Promise<string> {
	const key = await crypto.subtle.importKey(
		"raw",
		new TextEncoder().encode(secret),
		{ name: "HMAC", hash: "SHA-256" },
		false,
		["sign"],
	);
	const sig = await crypto.subtle.sign("HMAC", key, new TextEncoder().encode(rawBody));
	return `sha256=${bytesToHex(new Uint8Array(sig))}`;
}

/** Constant-time verification of GitHub's `X-Hub-Signature-256` header. */
export async function verifyGitHubWebhookSignature(
	secret: string,
	rawBody: string,
	signatureHeader: string,
): Promise<boolean> {
	if (!secret || !signatureHeader) return false;
	const trimmed = signatureHeader.trim();
	if (!/^sha256=[0-9a-fA-F]{64}$/.test(trimmed)) return false;
	const expected = await signGitHubWebhookBody(secret, rawBody);
	return timingSafeStringEqual(expected, trimmed.toLowerCase());
}

function globToRegExp(pattern: string): RegExp {
	let re = "^";
	for (let i = 0; i < pattern.length; i++) {
		const ch = pattern[i];
		if (ch === "*") {
			if (pattern[i + 1] === "*") {
				re += ".*";
				i++;
				// Collapse optional trailing slash after `**/` so `a/**/b` matches `a/b` too.
				if (pattern[i + 1] === "/") {
					re = re.slice(0, -2) + "(?:.*/)?";
					i++;
				}
			} else {
				re += "[^/]*";
			}
		} else if (ch === "?") {
			re += "[^/]";
		} else if ("\\^$.|+()[]{}".includes(ch)) {
			re += `\\${ch}`;
		} else {
			re += ch;
		}
	}
	re += "$";
	return new RegExp(re);
}

/**
 * Matches a branch or tag short name (e.g. `main`, `feature/foo`, `v1.2.3`)
 * against GitHub Actions `branches` / `tags` filter patterns (`*`, `**`, `?`, `!negation`).
 */
export function matchesGitHubRefPatterns(refName: string, patterns: readonly string[]): boolean {
	if (patterns.length === 0) return false;
	const hasPositive = patterns.some((p) => !p.startsWith("!"));
	let matched = !hasPositive;
	for (const raw of patterns) {
		const neg = raw.startsWith("!");
		const pat = neg ? raw.slice(1) : raw;
		if (!pat) continue;
		// Bare "*" is produced by ci-yaml.ts for unfiltered `on: push` and matches every branch/tag.
		const hit = pat === "*" && !neg ? true : globToRegExp(pat).test(refName);
		if (hit) matched = !neg;
	}
	return matched;
}

function toBase64Url(bytes: Uint8Array): string {
	let bin = "";
	for (let i = 0; i < bytes.byteLength; i++) {
		bin += String.fromCharCode(bytes[i]);
	}
	return btoa(bin).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");
}

function encodeDerLength(len: number): Uint8Array {
	if (len < 0x80) return new Uint8Array([len]);
	const bytes: number[] = [];
	let rem = len;
	while (rem > 0) {
		bytes.unshift(rem & 0xff);
		rem >>= 8;
	}
	return new Uint8Array([0x80 | bytes.length, ...bytes]);
}

function concatBytes(...parts: Uint8Array[]): Uint8Array {
	let total = 0;
	for (const p of parts) total += p.byteLength;
	const out = new Uint8Array(total);
	let offset = 0;
	for (const p of parts) {
		out.set(p, offset);
		offset += p.byteLength;
	}
	return out;
}

/**
 * Wraps PKCS#1 `RSAPrivateKey` DER bytes into a RFC 5208 PKCS#8 `PrivateKeyInfo`
 * envelope so WebCrypto `importKey("pkcs8", ...)` accepts GitHub App `.pem` downloads directly.
 */
function wrapPkcs1InPkcs8(pkcs1: Uint8Array): Uint8Array {
	// Version = 0
	const version = new Uint8Array([0x02, 0x01, 0x00]);
	// AlgorithmIdentifier: SEQUENCE { OID 1.2.840.113549.1.1.1 (rsaEncryption), NULL }
	const algId = new Uint8Array([
		0x30, 0x0d, 0x06, 0x09, 0x2a, 0x86, 0x48, 0x86, 0xf7, 0x0d, 0x01, 0x01, 0x01, 0x05, 0x00,
	]);
	const octetHeader = concatBytes(new Uint8Array([0x04]), encodeDerLength(pkcs1.byteLength));
	const body = concatBytes(version, algId, octetHeader, pkcs1);
	return concatBytes(new Uint8Array([0x30]), encodeDerLength(body.byteLength), body);
}

/** Parses a PKCS#1 (`RSA PRIVATE KEY`) or PKCS#8 (`PRIVATE KEY`) PEM into PKCS#8 DER bytes. */
export function parsePemPrivateKeyToPkcs8(pem: string): Uint8Array {
	const trimmed = pem.trim();
	const isPkcs1 = trimmed.includes("BEGIN RSA PRIVATE KEY");
	const isPkcs8 = trimmed.includes("BEGIN PRIVATE KEY");
	if (!isPkcs1 && !isPkcs8) {
		throw new Error("GitHub App private key must be a PEM-encoded RSA PRIVATE KEY or PRIVATE KEY");
	}
	const body = trimmed
		.replace(/-----BEGIN [A-Z0-9 ]+-----/g, "")
		.replace(/-----END [A-Z0-9 ]+-----/g, "")
		.replace(/\s+/g, "");
	const bin = atob(body);
	const der = new Uint8Array(bin.length);
	for (let i = 0; i < bin.length; i++) {
		der[i] = bin.charCodeAt(i);
	}
	return isPkcs1 ? wrapPkcs1InPkcs8(der) : der;
}

/** Mints a short-lived RS256 GitHub App JWT (`iss = appId`, valid for 9 minutes). */
export async function mintGitHubAppJWT(
	appId: string,
	privateKeyPem: string,
	nowSec = Math.floor(Date.now() / 1000),
): Promise<string> {
	const pkcs8 = parsePemPrivateKeyToPkcs8(privateKeyPem);
	const key = await crypto.subtle.importKey(
		"pkcs8",
		pkcs8 as unknown as BufferSource,
		{ name: "RSASSA-PKCS1-v1_5", hash: "SHA-256" },
		false,
		["sign"],
	);
	const enc = new TextEncoder();
	const header = toBase64Url(enc.encode(JSON.stringify({ alg: "RS256", typ: "JWT" })));
	const payload = toBase64Url(
		enc.encode(
			JSON.stringify({
				iat: nowSec - 60,
				exp: nowSec + 540,
				iss: appId.trim(),
			}),
		),
	);
	const signingInput = `${header}.${payload}`;
	const sig = new Uint8Array(
		await crypto.subtle.sign("RSASSA-PKCS1-v1_5", key, enc.encode(signingInput)),
	);
	return `${signingInput}.${toBase64Url(sig)}`;
}

/** Exchanges a GitHub App JWT for an installation access token. */
export async function getGitHubAppInstallationToken(opts: {
	apiBase: string;
	appId: string;
	installationId: string;
	privateKeyPem: string;
	fetcher?: typeof fetch;
}): Promise<{ token: string; expiresAtMs: number }> {
	const jwt = await mintGitHubAppJWT(opts.appId, opts.privateKeyPem);
	const doFetch = opts.fetcher ?? fetch;
	const res = await doFetch(
		`${opts.apiBase.replace(/\/+$/, "")}/app/installations/${encodeURIComponent(opts.installationId)}/access_tokens`,
		{
			method: "POST",
			headers: {
				Accept: "application/vnd.github+json",
				Authorization: `Bearer ${jwt}`,
				"User-Agent": "hotbed-cf-controller",
				"X-GitHub-Api-Version": "2022-11-28",
			},
		},
	);
	if (!res.ok) {
		const snippet = (await res.text()).trim().slice(0, 200);
		throw new Error(
			`GitHub App installation token failed (HTTP ${res.status})${snippet ? `: ${snippet}` : ""}`,
		);
	}
	const data = (await res.json()) as { token?: string; expires_at?: string };
	if (!data.token) {
		throw new Error("GitHub App installation token response missing token");
	}
	const parsedExp = data.expires_at ? Date.parse(data.expires_at) : Number.NaN;
	return {
		token: data.token,
		expiresAtMs: Number.isFinite(parsedExp) ? parsedExp : Date.now() + 55 * 60_000,
	};
}

/** Installs a repository webhook on GitHub and returns its numeric hook ID. */
export async function installGitHubRepoWebhook(opts: {
	apiBase: string;
	token: string;
	owner: string;
	repo: string;
	webhookUrl: string;
	secret: string;
	events?: string[];
	fetcher?: typeof fetch;
}): Promise<string> {
	const doFetch = opts.fetcher ?? fetch;
	const res = await doFetch(
		`${opts.apiBase.replace(/\/+$/, "")}/repos/${encodeURIComponent(opts.owner)}/${encodeURIComponent(opts.repo)}/hooks`,
		{
			method: "POST",
			headers: {
				Accept: "application/vnd.github+json",
				Authorization: `Bearer ${opts.token}`,
				"Content-Type": "application/json",
				"User-Agent": "hotbed-cf-controller",
				"X-GitHub-Api-Version": "2022-11-28",
			},
			body: JSON.stringify({
				name: "web",
				active: true,
				events: opts.events ?? ["push", "pull_request", "workflow_run", "check_run"],
				config: {
					url: opts.webhookUrl,
					content_type: "json",
					secret: opts.secret,
					insecure_ssl: "0",
				},
			}),
		},
	);
	if (!res.ok) {
		const snippet = (await res.text()).trim().slice(0, 240);
		throw new Error(
			`install GitHub webhook on ${opts.owner}/${opts.repo} failed (HTTP ${res.status})${snippet ? `: ${snippet}` : ""}`,
		);
	}
	const data = (await res.json()) as { id?: number | string };
	return data.id !== undefined ? String(data.id) : "";
}

/** Deletes a repository webhook on GitHub by hook ID. Treats 404 as already removed. */
export async function uninstallGitHubRepoWebhook(opts: {
	apiBase: string;
	token: string;
	owner: string;
	repo: string;
	hookId: string;
	fetcher?: typeof fetch;
}): Promise<boolean> {
	if (!opts.hookId) return false;
	const doFetch = opts.fetcher ?? fetch;
	const res = await doFetch(
		`${opts.apiBase.replace(/\/+$/, "")}/repos/${encodeURIComponent(opts.owner)}/${encodeURIComponent(opts.repo)}/hooks/${encodeURIComponent(opts.hookId)}`,
		{
			method: "DELETE",
			headers: {
				Accept: "application/vnd.github+json",
				Authorization: `Bearer ${opts.token}`,
				"User-Agent": "hotbed-cf-controller",
				"X-GitHub-Api-Version": "2022-11-28",
			},
		},
	);
	if (res.status === 404) return false;
	if (!res.ok) {
		const snippet = (await res.text()).trim().slice(0, 200);
		throw new Error(
			`delete GitHub webhook ${opts.hookId} on ${opts.owner}/${opts.repo} failed (HTTP ${res.status})${snippet ? `: ${snippet}` : ""}`,
		);
	}
	return true;
}

/** Fetches a raw file (e.g. `.github/workflows/ci.yml`) at a specific git ref/SHA from GitHub. */
export async function fetchGitHubFileAtRef(opts: {
	apiBase: string;
	token: string;
	owner: string;
	repo: string;
	path: string;
	ref: string;
	fetcher?: typeof fetch;
}): Promise<string | null> {
	const cleanPath = opts.path.replace(/^\/+/, "");
	if (!cleanPath) return null;
	const encodedPath = cleanPath.split("/").map(encodeURIComponent).join("/");
	const doFetch = opts.fetcher ?? fetch;
	const res = await doFetch(
		`${opts.apiBase.replace(/\/+$/, "")}/repos/${encodeURIComponent(opts.owner)}/${encodeURIComponent(opts.repo)}/contents/${encodedPath}?ref=${encodeURIComponent(opts.ref)}`,
		{
			method: "GET",
			headers: {
				Accept: "application/vnd.github.raw+json",
				Authorization: `Bearer ${opts.token}`,
				"User-Agent": "hotbed-cf-controller",
				"X-GitHub-Api-Version": "2022-11-28",
			},
		},
	);
	if (!res.ok) return null;
	return res.text();
}

/** Posts a GitHub Commit Status (works with OAuth tokens, PATs, or GitHub App tokens). */
export async function reportGitHubCommitStatus(opts: GitHubCommitStatusInput): Promise<void> {
	const doFetch = opts.fetcher ?? fetch;
	const body: Record<string, string> = {
		state: opts.state,
		context: opts.context.slice(0, 255),
		description: opts.description.slice(0, 140),
	};
	if (opts.targetUrl) body.target_url = opts.targetUrl;
	const res = await doFetch(
		`${opts.apiBase.replace(/\/+$/, "")}/repos/${encodeURIComponent(opts.owner)}/${encodeURIComponent(opts.repo)}/statuses/${encodeURIComponent(opts.sha)}`,
		{
			method: "POST",
			headers: {
				Accept: "application/vnd.github+json",
				Authorization: `Bearer ${opts.token}`,
				"Content-Type": "application/json",
				"User-Agent": "hotbed-cf-controller",
				"X-GitHub-Api-Version": "2022-11-28",
			},
			body: JSON.stringify(body),
		},
	);
	if (!res.ok) {
		const snippet = (await res.text()).trim().slice(0, 200);
		throw new Error(
			`GitHub commit status failed (HTTP ${res.status})${snippet ? `: ${snippet}` : ""}`,
		);
	}
}

/** Creates or updates a GitHub Check Run (requires a GitHub App installation token). */
export async function upsertGitHubCheckRun(opts: GitHubCheckRunInput): Promise<string> {
	const doFetch = opts.fetcher ?? fetch;
	const annotations = (opts.annotations ?? [])
		.filter((a) => Boolean(a.file && a.message))
		.slice(0, 50)
		.map((a) => {
			const line = Math.max(1, Number(a.line ?? 1));
			const low = (a.level ?? "").toLowerCase();
			const level = low === "error" ? "failure" : low === "warning" ? "warning" : "notice";
			return {
				path: a.file!,
				start_line: line,
				end_line: line,
				annotation_level: level,
				message: (a.message ?? "").slice(0, 64_000),
				...(a.title ? { title: a.title.slice(0, 255) } : {}),
			};
		});

	const payload: Record<string, unknown> = {
		name: opts.name.slice(0, 255),
		status: opts.status,
		external_id: opts.externalId,
		output: {
			title: opts.title.slice(0, 255),
			summary: opts.summary.slice(0, 65_000),
			...(annotations.length > 0 ? { annotations } : {}),
		},
	};
	if (!opts.checkRunId) {
		payload.head_sha = opts.headSha;
	}
	if (opts.detailsUrl) payload.details_url = opts.detailsUrl;
	if (opts.startedAtMs && opts.startedAtMs > 0) {
		payload.started_at = new Date(opts.startedAtMs).toISOString();
	}
	if (opts.status === "completed") {
		payload.conclusion = opts.conclusion ?? "failure";
		payload.completed_at = new Date(opts.completedAtMs || Date.now()).toISOString();
	}

	const base = `${opts.apiBase.replace(/\/+$/, "")}/repos/${encodeURIComponent(opts.owner)}/${encodeURIComponent(opts.repo)}/check-runs`;
	const url = opts.checkRunId ? `${base}/${encodeURIComponent(opts.checkRunId)}` : base;
	const method = opts.checkRunId ? "PATCH" : "POST";

	const res = await doFetch(url, {
		method,
		headers: {
			Accept: "application/vnd.github+json",
			Authorization: `Bearer ${opts.token}`,
			"Content-Type": "application/json",
			"User-Agent": "hotbed-cf-controller",
			"X-GitHub-Api-Version": "2022-11-28",
		},
		body: JSON.stringify(payload),
	});
	if (!res.ok) {
		const snippet = (await res.text()).trim().slice(0, 200);
		throw new Error(
			`GitHub check-run ${method} failed (HTTP ${res.status})${snippet ? `: ${snippet}` : ""}`,
		);
	}
	const data = (await res.json()) as { id?: number | string };
	return data.id !== undefined ? String(data.id) : (opts.checkRunId ?? "");
}

export interface GitHubExternalCheckRun {
	id: number;
	name: string;
	status: string;
	conclusion: string;
	appSlug: string;
	externalId: string;
}

export interface GitHubExternalWorkflowRun {
	id: number;
	name: string;
	path: string;
	event: string;
	status: string;
	conclusion: string;
}

export interface GitHubCommitCIState {
	workflowRuns: GitHubExternalWorkflowRun[];
	checkRuns: GitHubExternalCheckRun[];
}

export interface GitHubDedupMatch {
	kind: "running" | "green";
	reason: string;
}

const HOTBED_CHECK_EXTERNAL_ID_RE = /^ci-[0-9a-z]+\//i;
const GITHUB_ACTIVE_STATUSES = new Set([
	"queued",
	"in_progress",
	"pending",
	"waiting",
	"requested",
]);
const GITHUB_GREEN_CONCLUSIONS = new Set(["success", "skipped", "neutral"]);

export function normalizeGitHubWorkflowPath(raw: string): string {
	return raw
		.trim()
		.replace(/^\.?\//, "")
		.replace(/^\/+/, "")
		.toLowerCase();
}

/**
 * Returns true if a GitHub Check Run was created by Hotbed (or a non-GitHub-Actions
 * app) so Hotbed never suppresses itself or confuses unrelated third-party bots
 * with GitHub Actions runs.
 */
export function isHotbedOrNonActionsCheckRun(cr: {
	name?: string | null;
	externalId?: string | null;
	external_id?: string | null;
	appSlug?: string | null;
	app?: { slug?: string | null } | null;
}): boolean {
	const name = (cr.name ?? "").trim().toLowerCase();
	if (name.startsWith("hotbed /")) return true;
	const extId = (cr.externalId ?? cr.external_id ?? "").trim();
	if (extId && HOTBED_CHECK_EXTERNAL_ID_RE.test(extId)) return true;
	const slug = (cr.appSlug ?? cr.app?.slug ?? "").trim().toLowerCase();
	if (slug && slug !== "github-actions") return true;
	return false;
}

/**
 * Classifies a GitHub Actions workflow_run or check_run state into:
 * - `"running"` when queued/pending/in_progress on GitHub Actions
 * - `"green"` when completed with success/skipped/neutral
 * - `null` when failed, cancelled, timed_out, etc. (do not deduplicate)
 */
export function classifyGitHubCIState(
	status: string,
	conclusion: string,
): "running" | "green" | null {
	const st = status.trim().toLowerCase();
	const conc = conclusion.trim().toLowerCase();
	if (GITHUB_ACTIVE_STATUSES.has(st)) return "running";
	if (st === "completed" && GITHUB_GREEN_CONCLUSIONS.has(conc)) return "green";
	return null;
}

/**
 * Fetches GitHub Actions workflow runs and check runs for a specific commit SHA,
 * filtering out Hotbed's own check runs and non-Actions checks. Returns `null`
 * if neither endpoint succeeded.
 */
export async function fetchGitHubCommitCIState(opts: {
	apiBase: string;
	token: string;
	owner: string;
	repo: string;
	sha: string;
	fetcher?: typeof fetch;
}): Promise<GitHubCommitCIState | null> {
	const sha = opts.sha.trim();
	if (!sha) return null;
	const doFetch = opts.fetcher ?? fetch;
	const base = `${opts.apiBase.replace(/\/+$/, "")}/repos/${encodeURIComponent(opts.owner)}/${encodeURIComponent(opts.repo)}`;
	const headers = {
		Accept: "application/vnd.github+json",
		Authorization: `Bearer ${opts.token}`,
		"User-Agent": "hotbed-cf-controller",
		"X-GitHub-Api-Version": "2022-11-28",
	};

	const [runsRes, checksRes] = await Promise.all([
		doFetch(`${base}/actions/runs?head_sha=${encodeURIComponent(sha)}&per_page=100`, {
			method: "GET",
			headers,
		}).catch(() => null),
		doFetch(`${base}/commits/${encodeURIComponent(sha)}/check-runs?per_page=100`, {
			method: "GET",
			headers,
		}).catch(() => null),
	]);

	let anyOk = false;
	const workflowRuns: GitHubExternalWorkflowRun[] = [];
	const checkRuns: GitHubExternalCheckRun[] = [];

	if (runsRes?.ok) {
		anyOk = true;
		try {
			const data = (await runsRes.json()) as {
				workflow_runs?: Array<{
					id?: number;
					name?: string;
					path?: string;
					event?: string;
					status?: string;
					conclusion?: string | null;
				}>;
			};
			for (const wr of data.workflow_runs ?? []) {
				workflowRuns.push({
					id: Number(wr.id ?? 0),
					name: String(wr.name ?? ""),
					path: String(wr.path ?? ""),
					event: String(wr.event ?? ""),
					status: String(wr.status ?? ""),
					conclusion: String(wr.conclusion ?? ""),
				});
			}
		} catch {
			// ignore malformed JSON
		}
	}

	if (checksRes?.ok) {
		anyOk = true;
		try {
			const data = (await checksRes.json()) as {
				check_runs?: Array<{
					id?: number;
					name?: string;
					status?: string;
					conclusion?: string | null;
					external_id?: string | null;
					app?: { slug?: string | null } | null;
				}>;
			};
			for (const cr of data.check_runs ?? []) {
				if (isHotbedOrNonActionsCheckRun(cr)) continue;
				checkRuns.push({
					id: Number(cr.id ?? 0),
					name: String(cr.name ?? ""),
					status: String(cr.status ?? ""),
					conclusion: String(cr.conclusion ?? ""),
					appSlug: String(cr.app?.slug ?? ""),
					externalId: String(cr.external_id ?? ""),
				});
			}
		} catch {
			// ignore malformed JSON
		}
	}

	return anyOk ? { workflowRuns, checkRuns } : null;
}

/**
 * Checks whether a GitHub Actions workflow run for the same workflow file/name
 * and event is already active (`queued`/`in_progress`/`pending`) or green
 * (`completed` with `success`/`skipped`/`neutral`).
 */
export function matchGitHubWorkflowDeduplication(
	state: GitHubCommitCIState,
	opts: { workflowFile: string; workflowName: string; event: string },
): GitHubDedupMatch | null {
	const wantPath = normalizeGitHubWorkflowPath(opts.workflowFile);
	const wantName = opts.workflowName.trim().toLowerCase();
	const wantEvent = opts.event.trim().toLowerCase();

	const matching = state.workflowRuns.filter((wr) => {
		const wrPath = normalizeGitHubWorkflowPath(wr.path);
		const wrName = wr.name.trim().toLowerCase();
		const idMatch =
			wantPath && wrPath ? wrPath === wantPath : Boolean(wantName && wrName === wantName);
		if (!idMatch) return false;
		const wrEvent = wr.event.trim().toLowerCase();
		if (wantEvent && wrEvent && wrEvent !== wantEvent) return false;
		return true;
	});
	if (matching.length === 0) return null;

	// Prefer the most recent workflow run (highest id); also allow any active/green
	// run if GitHub Actions already ran or is running a rerun on this SHA.
	matching.sort((a, b) => b.id - a.id);
	const latest = matching[0]!;
	const kind = classifyGitHubCIState(latest.status, latest.conclusion);
	if (!kind) return null;
	const label = latest.name || opts.workflowName || opts.workflowFile || "workflow";
	return {
		kind,
		reason:
			kind === "green"
				? `Already green on GitHub Actions (${label}: ${latest.conclusion})`
				: `Already ${latest.status} on GitHub Actions (${label})`,
	};
}

/**
 * Checks whether a specific Hotbed CI job is already running or green on GitHub
 * Actions. Matches the latest GitHub Actions check run by job name first (so an
 * explicit check failure is never masked by a workflow run), falling back to a
 * matching active/green workflow run when check runs have not appeared yet.
 */
export function matchGitHubJobDeduplication(
	state: GitHubCommitCIState,
	opts: {
		workflowFile: string;
		workflowName: string;
		event: string;
		jobKey: string;
		jobName: string;
	},
): GitHubDedupMatch | null {
	const candidates = new Set<string>();
	const normJobName = opts.jobName.trim().toLowerCase();
	const normJobKey = opts.jobKey.trim().toLowerCase();
	const normWfName = opts.workflowName.trim().toLowerCase();
	if (normJobName) candidates.add(normJobName);
	if (normJobKey && (!normJobName || normJobKey === normJobName)) {
		candidates.add(normJobKey);
	}
	if (normWfName && normJobName) {
		candidates.add(`${normWfName} / ${normJobName}`);
	}

	const matchingChecks = state.checkRuns.filter((cr) =>
		candidates.has(cr.name.trim().toLowerCase()),
	);
	if (matchingChecks.length > 0) {
		matchingChecks.sort((a, b) => b.id - a.id);
		const latest = matchingChecks[0]!;
		const kind = classifyGitHubCIState(latest.status, latest.conclusion);
		if (!kind) return null;
		return {
			kind,
			reason:
				kind === "green"
					? `Already green on GitHub Actions (${latest.name}: ${latest.conclusion})`
					: `Already ${latest.status} on GitHub Actions (${latest.name})`,
		};
	}

	return matchGitHubWorkflowDeduplication(state, opts);
}
