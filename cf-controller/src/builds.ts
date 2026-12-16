import { create } from "@bufbuild/protobuf";
import {
	BuildSchema,
	ManagedArtifactSchema,
	type Build,
	type Resources,
} from "./gen/hotbed/v1/hotbed_pb.ts";
import { ErrorCode, hotbedError } from "./errors.ts";
import {
	COMPILED_BUILD_NUMBER,
	COMPILED_BUILD_SHA256SUMS,
	COMPILED_GIT_COMMIT,
	formatControllerVersion,
	parseSha256Sums,
} from "./version.ts";

export const SUPPORTED_PLATFORMS = [
	{ os: "linux", arch: "amd64" },
	{ os: "linux", arch: "arm64" },
	{ os: "darwin", arch: "arm64" },
] as const;

export interface CachedRelease {
	buildNumber: number;
	tag: string;
	fetchedAt: number;
	assets: Record<
		string,
		{
			sha256: string;
			downloadUrl: string;
			apiUrl: string;
			// Test binaries have no upstream. Keep them with their metadata so
			// a cold Durable Object can still serve the build it advertises (#17793).
			mockContentBase64?: string;
		}
	>;
}

export interface BuildsEnv {
	TEST_HARNESS?: string;
	UPDATES_REPO?: string;
	UPDATES_API_BASE?: string;
	UPDATES_DOWNLOAD_BASE?: string;
	GITHUB_TOKEN?: string;
	BUILDS_BUCKET?: R2Bucket;
	CONTROLLER_BUILD_NUMBER?: string;
	CONTROLLER_GIT_COMMIT?: string;
	CONTROLLER_BUILD_SHA256SUMS?: string;
}

export interface TestBuildConfig {
	updatesRepo?: string;
	updatesApiBase?: string;
	updatesDownloadBase?: string;
	updatesToken?: string;
	controllerBuild?: number;
	controllerCommit?: string;
	controllerSha256Sums?: string;
	mockBuild?: {
		number: number;
		assets: Record<string, { sha256: string; contentBase64: string; downloadUrl?: string }>;
	};
	clearBuild?: boolean;
}

export interface MetaKV {
	get(key: string): string | null;
	set(key: string, value: string): void;
}

// A cold test DO loses instance fields between worker and CLI requests.
// Persist only the simulated deployment, never a token, mock binary or
// one-shot cache invalidation. Production neither reads nor writes this key.
const TEST_DEPLOYMENT_KEY = "test_build_deployment";
const TEST_DEPLOYMENT_FIELDS = [
	"controllerBuild",
	"controllerCommit",
	"controllerSha256Sums",
	"updatesRepo",
	"updatesApiBase",
	"updatesDownloadBase",
] as const;
type TestDeployment = Pick<TestBuildConfig, (typeof TEST_DEPLOYMENT_FIELDS)[number]>;

const RELEASE_CACHE_KEY = "github_latest_release";
const REFRESH_TTL_MS = 2 * 60_000;
const FAILURE_COOLDOWN_MS = 15_000;
const DEFAULT_API_BASE = "https://api.github.com";
const DEFAULT_DOWNLOAD_BASE = "https://github.com";

export const GUESTD_ARCHES = ["amd64", "arm64"] as const;

export function assetName(os: string, arch: string): string {
	return `hotbed-${os}-${arch}`;
}

export function guestdAssetName(arch: string): string {
	return `hotbed-guestd-linux-${arch}`;
}

export function isSupportedPlatform(os: string, arch: string): boolean {
	return SUPPORTED_PLATFORMS.some((p) => p.os === os && p.arch === arch);
}

/**
 * The OS whose build a node runs. A worker reports it (Resources.os); one
 * built before that field (build 293 and older) is told apart by its kernel,
 * which a Mac worker reports as "Darwin <release>" (internal/worker/host_darwin.go).
 * Handing a Mac the Linux binary replaces its hotbed CLI with one it cannot run.
 */
export function nodeOS(res: Resources | undefined): string {
	if (res?.os) return res.os;
	return res?.kernel.startsWith("Darwin ") ? "darwin" : "linux";
}

export interface PublicBuildAsset {
	url: string;
	sha256: string;
}

export interface PublicBuildManifest {
	buildNumber: number;
	preferAuthProxy: boolean;
	assets: Record<string, PublicBuildAsset>;
}

/**
 * Resolves direct download URLs and SHA-256 checksums for the controller's
 * baked build at the edge (zero DO wakeups, zero network calls).
 *
 * When BUILDS_BUCKET is bound and UPDATES_REPO is unset (R2-backed local or
 * Worker releases), assets are served directly from the Worker's edge at
 * `<origin>/builds/public/<build>/<asset>`. Otherwise, when UPDATES_REPO is
 * set, public GitHub Release URLs are emitted (with preferAuthProxy when
 * GITHUB_TOKEN is configured).
 */
export function bakedPublicBuilds(env: BuildsEnv, origin?: string): PublicBuildManifest {
	const pinned = parsePositiveBuild(env.CONTROLLER_BUILD_NUMBER) || COMPILED_BUILD_NUMBER;
	const sumsText = env.CONTROLLER_BUILD_SHA256SUMS ?? COMPILED_BUILD_SHA256SUMS;
	const repo = (env.UPDATES_REPO ?? "").trim();
	const cleanOrigin = (origin ?? "").trim().replace(/\/+$/, "");
	const useR2Public = Boolean(env.BUILDS_BUCKET && !repo && cleanOrigin);
	const preferAuthProxy = Boolean((env.GITHUB_TOKEN ?? "").trim()) || useR2Public;
	if (pinned <= 0 || !sumsText.trim() || (!repo && !useR2Public)) {
		return { buildNumber: pinned, preferAuthProxy, assets: {} };
	}
	const downloadBase = (env.UPDATES_DOWNLOAD_BASE ?? DEFAULT_DOWNLOAD_BASE)
		.trim()
		.replace(/\/+$/, "");
	const sums = parseSha256Sums(sumsText);
	const assets: Record<string, PublicBuildAsset> = {};
	for (const p of SUPPORTED_PLATFORMS) {
		const name = assetName(p.os, p.arch);
		const sha256 = sums.get(name);
		if (!sha256) continue;
		assets[`${p.os}-${p.arch}`] = {
			url: useR2Public
				? `${cleanOrigin}/builds/public/${pinned}/${name}`
				: `${downloadBase}/${repo}/releases/download/build-${pinned}/${name}`,
			sha256,
		};
	}
	return { buildNumber: pinned, preferAuthProxy, assets };
}

const ARTIFACT_SEGMENT_RE = /^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$/;

/**
 * Normalizes and validates a relative artifact path under /artifacts/ (such as
 * `cladefs/cladefs-a880968f/machined-linux-amd64`), returning the validated
 * relative key or null if invalid.
 */
export function normalizeArtifactKey(rawPath: string): string | null {
	const trimmed = rawPath.replace(/^\/+/, "");
	if (!trimmed) return null;
	const parts = trimmed.split("/");
	if (parts.length < 2 || parts.length > 4) return null;
	for (const seg of parts) {
		if (!ARTIFACT_SEGMENT_RE.test(seg) || seg === "." || seg === "..") {
			return null;
		}
	}
	return parts.join("/");
}

/**
 * Serves one of the controller's compiled client/worker binaries for the
 * pinned build directly from BUILDS_BUCKET at the edge (zero DO wakeups), for
 * unauthenticated `/worker-setup.sh` bootstraps.
 */
export async function servePublicBuildAsset(
	buildNum: number,
	name: string,
	env: BuildsEnv,
	method: string,
): Promise<Response> {
	if (method !== "GET" && method !== "HEAD") {
		return new Response("Method Not Allowed", {
			status: 405,
			headers: { Allow: "GET, HEAD" },
		});
	}
	const pinned = parsePositiveBuild(env.CONTROLLER_BUILD_NUMBER) || COMPILED_BUILD_NUMBER;
	const sumsText = env.CONTROLLER_BUILD_SHA256SUMS ?? COMPILED_BUILD_SHA256SUMS;
	const isPublicPlatformAsset = SUPPORTED_PLATFORMS.some((p) => assetName(p.os, p.arch) === name);
	if (pinned <= 0 || buildNum !== pinned || !isPublicPlatformAsset || !sumsText.trim()) {
		return new Response("Not Found", { status: 404 });
	}
	const sha256 = parseSha256Sums(sumsText).get(name);
	if (!sha256 || !env.BUILDS_BUCKET) {
		return new Response("Not Found", { status: 404 });
	}
	const r2Key = `builds/${buildNum}/${name}`;
	if (method === "HEAD") {
		const head = await env.BUILDS_BUCKET.head(r2Key);
		if (!head) return new Response("Not Found", { status: 404 });
		return new Response(null, {
			status: 200,
			headers: {
				"Content-Type": "application/octet-stream",
				"Content-Length": String(head.size),
				"Cache-Control": "public, max-age=31536000, immutable",
				ETag: `"${sha256}"`,
			},
		});
	}
	const obj = await env.BUILDS_BUCKET.get(r2Key);
	if (!obj) return new Response("Not Found", { status: 404 });
	return new Response(obj.body, {
		status: 200,
		headers: {
			"Content-Type": "application/octet-stream",
			"Content-Length": String(obj.size),
			"Cache-Control": "public, max-age=31536000, immutable",
			ETag: `"${sha256}"`,
		},
	});
}

function parsePositiveBuild(raw: string | undefined): number {
	const trimmed = (raw ?? "").trim();
	if (!/^\d+$/.test(trimmed)) return 0;
	const n = Number(trimmed);
	return Number.isSafeInteger(n) && n > 0 ? n : 0;
}

interface GitHubRelease {
	tag_name?: string;
	draft?: boolean;
	assets?: Array<{ name?: string; url?: string; browser_download_url?: string }>;
}

export class BuildDistributor {
	private readonly env: BuildsEnv;
	private readonly kv: MetaKV;
	private readonly waitUntil?: (promise: Promise<unknown>) => void;
	private memCache: CachedRelease | null = null;
	private readonly deployment: TestDeployment = {};
	private updatesTokenOverride?: string;
	// Only the resolved release and the last failure time live on the instance:
	// an in-flight fetch Promise shared across concurrent DO requests makes
	// workerd throw when another request awaits it (cf-controller/AGENTS.md).
	private lastFailedAt = 0;

	constructor(env: BuildsEnv, kv: MetaKV, waitUntil?: (promise: Promise<unknown>) => void) {
		this.env = env;
		this.kv = kv;
		this.waitUntil = waitUntil;
		if (env.TEST_HARNESS === "1") {
			const saved = kv.get(TEST_DEPLOYMENT_KEY);
			if (saved) this.deployment = JSON.parse(saved) as TestDeployment;
		}
	}

	setTestConfig(cfg: TestBuildConfig): void {
		for (const field of TEST_DEPLOYMENT_FIELDS) {
			if (cfg[field] !== undefined) Object.assign(this.deployment, { [field]: cfg[field] });
		}
		if (this.env.TEST_HARNESS === "1") {
			this.kv.set(TEST_DEPLOYMENT_KEY, JSON.stringify(this.deployment));
		}
		if (cfg.updatesToken !== undefined) this.updatesTokenOverride = cfg.updatesToken;
		this.lastFailedAt = 0;
		if (cfg.clearBuild) {
			this.memCache = null;
			this.kv.set(RELEASE_CACHE_KEY, "");
		}
		if (cfg.mockBuild) {
			const assets: CachedRelease["assets"] = {};
			for (const [name, a] of Object.entries(cfg.mockBuild.assets)) {
				assets[name] = {
					sha256: a.sha256,
					downloadUrl: a.downloadUrl ?? "",
					apiUrl: "",
					mockContentBase64: a.contentBase64,
				};
			}
			const rel: CachedRelease = {
				buildNumber: cfg.mockBuild.number,
				tag: `build-${cfg.mockBuild.number}`,
				fetchedAt: Date.now(),
				assets,
			};
			this.memCache = rel;
			this.kv.set(RELEASE_CACHE_KEY, JSON.stringify(rel));
		}
	}

	/** Build number compiled into or configured on this controller deployment (0 for dev). */
	pinnedBuildNumber(): number {
		if (this.deployment.controllerBuild !== undefined) {
			return this.deployment.controllerBuild > 0 ? this.deployment.controllerBuild : 0;
		}
		const fromEnv = parsePositiveBuild(this.env.CONTROLLER_BUILD_NUMBER);
		if (fromEnv > 0) return fromEnv;
		return COMPILED_BUILD_NUMBER;
	}

	/** Git commit SHA compiled into or configured on this controller deployment. */
	controllerCommit(): string {
		if (this.deployment.controllerCommit !== undefined) {
			return this.deployment.controllerCommit.trim();
		}
		if (this.env.CONTROLLER_GIT_COMMIT !== undefined) {
			return this.env.CONTROLLER_GIT_COMMIT.trim();
		}
		return COMPILED_GIT_COMMIT;
	}

	private bakedSha256Sums(): string {
		if (this.deployment.controllerSha256Sums !== undefined) {
			return this.deployment.controllerSha256Sums;
		}
		if (this.env.CONTROLLER_BUILD_SHA256SUMS !== undefined) {
			return this.env.CONTROLLER_BUILD_SHA256SUMS;
		}
		return COMPILED_BUILD_SHA256SUMS;
	}

	private updatesRepo(): string {
		return (this.deployment.updatesRepo ?? this.env.UPDATES_REPO ?? "").trim();
	}

	private updatesApiBase(): string {
		return (this.deployment.updatesApiBase ?? this.env.UPDATES_API_BASE ?? DEFAULT_API_BASE)
			.trim()
			.replace(/\/+$/, "");
	}

	private updatesDownloadBase(): string {
		return (
			this.deployment.updatesDownloadBase ??
			this.env.UPDATES_DOWNLOAD_BASE ??
			DEFAULT_DOWNLOAD_BASE
		)
			.trim()
			.replace(/\/+$/, "");
	}

	private updatesToken(): string {
		return (this.updatesTokenOverride ?? this.env.GITHUB_TOKEN ?? "").trim();
	}

	private directAssetUrl(repo: string, buildNum: number, name: string): string {
		if (!repo) return "";
		return `${this.updatesDownloadBase()}/${repo}/releases/download/build-${buildNum}/${name}`;
	}

	/** Release constructed directly from build-time stamped SHA256SUMS (zero network calls). */
	private bakedRelease(): CachedRelease | null {
		const pinned = this.pinnedBuildNumber();
		if (pinned <= 0) return null;
		const sumsText = this.bakedSha256Sums();
		if (!sumsText.trim()) return null;
		const sums = parseSha256Sums(sumsText);
		const repo = this.updatesRepo();
		const assets: CachedRelease["assets"] = {};
		for (const p of SUPPORTED_PLATFORMS) {
			const name = assetName(p.os, p.arch);
			const sha = sums.get(name);
			if (!sha) continue;
			assets[name] = {
				sha256: sha,
				downloadUrl: this.directAssetUrl(repo, pinned, name),
				apiUrl: "",
			};
		}
		for (const arch of GUESTD_ARCHES) {
			const name = guestdAssetName(arch);
			const sha = sums.get(name);
			if (!sha) continue;
			assets[name] = {
				sha256: sha,
				downloadUrl: this.directAssetUrl(repo, pinned, name),
				apiUrl: "",
			};
		}
		if (Object.keys(assets).length === 0) return null;
		return {
			buildNumber: pinned,
			tag: `build-${pinned}`,
			fetchedAt: 0,
			assets,
		};
	}

	getCachedRelease(): CachedRelease | null {
		const pinned = this.pinnedBuildNumber();
		if (pinned > 0) {
			const baked = this.bakedRelease();
			if (baked) return baked;
		}
		let rel = this.memCache;
		if (!rel) {
			const raw = this.kv.get(RELEASE_CACHE_KEY);
			if (raw) {
				try {
					rel = JSON.parse(raw) as CachedRelease;
					this.memCache = rel;
				} catch {
					rel = null;
				}
			}
		}
		if (pinned > 0 && rel && rel.buildNumber !== pinned) {
			return null;
		}
		return rel;
	}

	currentBuildNumber(): number {
		const pinned = this.pinnedBuildNumber();
		if (pinned > 0) return pinned;
		return this.getCachedRelease()?.buildNumber ?? 0;
	}

	versionString(): string {
		return formatControllerVersion(this.currentBuildNumber(), this.controllerCommit());
	}

	/** The build a node with these resources follows. */
	buildForNode(res: Resources | undefined): Build | undefined {
		return this.buildFor(nodeOS(res), res?.arch ?? "");
	}

	buildFor(os: string, arch: string): Build | undefined {
		const rel = this.getCachedRelease();
		if (!rel || rel.buildNumber <= 0) return undefined;
		const name = assetName(os, arch);
		const asset = rel.assets[name];
		if (!asset) return undefined;
		// Private repos (configured with GITHUB_TOKEN) require authenticated /builds/ proxying.
		const downloadUrl = this.updatesToken() ? "" : asset.downloadUrl || "";
		// hotbed-guestd runs in the worker's VMs, Linux whatever the worker's
		// own OS (a Mac's are machined's).
		let guestd;
		if (arch) {
			const gName = guestdAssetName(arch);
			const gAsset = rel.assets[gName];
			if (gAsset) {
				guestd = create(ManagedArtifactSchema, {
					url: this.updatesToken() ? "" : gAsset.downloadUrl || "",
					sha256: gAsset.sha256,
					version: `build-${rel.buildNumber}`,
					path: `/builds/${rel.buildNumber}/${gName}`,
				});
			}
		}
		return create(BuildSchema, {
			number: BigInt(rel.buildNumber),
			sha256: asset.sha256,
			path: `/builds/${rel.buildNumber}/${name}`,
			downloadUrl,
			guestd,
		});
	}

	needsImmediateRefresh(nowMs: number): boolean {
		if (this.pinnedBuildNumber() <= 0) return false;
		if (this.getCachedRelease() !== null) return false;
		if (!this.updatesRepo()) return false;
		if (this.lastFailedAt > 0 && nowMs - this.lastFailedAt < FAILURE_COOLDOWN_MS) {
			return false;
		}
		return true;
	}

	needsBackgroundRefresh(): boolean {
		if (!this.updatesRepo()) return false;
		const pinned = this.pinnedBuildNumber();
		if (pinned > 0) return this.getCachedRelease() === null;
		return true;
	}

	async ensureLoaded(nowMs: number): Promise<CachedRelease | null> {
		if (!this.needsImmediateRefresh(nowMs)) {
			return this.getCachedRelease();
		}
		return this.refreshIfStale(nowMs, false);
	}

	async refreshIfStale(nowMs: number, force = false): Promise<CachedRelease | null> {
		try {
			const rel = await this.doRefresh(nowMs, force);
			this.lastFailedAt = 0;
			return rel;
		} catch (err) {
			this.lastFailedAt = nowMs;
			throw err;
		}
	}

	private async doRefresh(nowMs: number, force: boolean): Promise<CachedRelease | null> {
		const pinned = this.pinnedBuildNumber();
		const repo = this.updatesRepo();

		if (pinned > 0) {
			const baked = this.bakedRelease();
			if (baked) return baked;
			const cached = this.getCachedRelease();
			if (!force && cached && cached.buildNumber === pinned) return cached;
			if (!repo) return cached;

			const rel = await this.fetchPinnedRelease(repo, pinned, nowMs);
			if (rel) {
				this.memCache = rel;
				this.kv.set(RELEASE_CACHE_KEY, JSON.stringify(rel));
				return rel;
			}
			return cached;
		}

		if (!repo) return this.getCachedRelease();
		const cached = this.getCachedRelease();
		if (!force && cached && nowMs - cached.fetchedAt < REFRESH_TTL_MS) {
			return cached;
		}
		const next = await this.fetchLatestRelease(repo, nowMs);
		if (!next) return cached;
		this.memCache = next;
		this.kv.set(RELEASE_CACHE_KEY, JSON.stringify(next));
		return next;
	}

	private async fetchPinnedRelease(
		repo: string,
		buildNum: number,
		nowMs: number,
	): Promise<CachedRelease | null> {
		const token = this.updatesToken();
		const apiBase = this.updatesApiBase();
		if (!token && apiBase === DEFAULT_API_BASE) {
			// Public GitHub release: fetch SHA256SUMS directly without hitting the rate-limited REST API.
			const sumsUrl = this.directAssetUrl(repo, buildNum, "SHA256SUMS");
			const sumsRes = await fetchFollowingRedirectWithoutAuth(sumsUrl, {
				Accept: "application/octet-stream",
				"User-Agent": "hotbed-cf-controller",
			});
			if (!sumsRes.ok) {
				throw hotbedError(
					ErrorCode.Internal,
					`fetch SHA256SUMS for build-${buildNum}: HTTP ${sumsRes.status}`,
				);
			}
			const sums = parseSha256Sums(await sumsRes.text());
			const assets: CachedRelease["assets"] = {};
			for (const p of SUPPORTED_PLATFORMS) {
				const name = assetName(p.os, p.arch);
				const sha = sums.get(name);
				if (!sha) continue;
				assets[name] = {
					sha256: sha,
					downloadUrl: this.directAssetUrl(repo, buildNum, name),
					apiUrl: "",
				};
			}
			for (const arch of GUESTD_ARCHES) {
				const name = guestdAssetName(arch);
				const sha = sums.get(name);
				if (!sha) continue;
				assets[name] = {
					sha256: sha,
					downloadUrl: this.directAssetUrl(repo, buildNum, name),
					apiUrl: "",
				};
			}
			if (Object.keys(assets).length === 0) return null;
			return {
				buildNumber: buildNum,
				tag: `build-${buildNum}`,
				fetchedAt: nowMs,
				assets,
			};
		}

		const headers = this.apiHeaders(token);
		const res = await fetch(`${apiBase}/repos/${repo}/releases/tags/build-${buildNum}`, {
			headers,
		});
		if (!res.ok) {
			throw hotbedError(
				ErrorCode.Internal,
				`fetch GitHub release build-${buildNum} for ${repo}: HTTP ${res.status}`,
			);
		}
		const rel = (await res.json()) as GitHubRelease;
		return this.parseGitHubRelease(rel, buildNum, token, nowMs);
	}

	private async fetchLatestRelease(repo: string, nowMs: number): Promise<CachedRelease | null> {
		const token = this.updatesToken();
		const apiBase = this.updatesApiBase();
		const headers = this.apiHeaders(token);
		const res = await fetch(`${apiBase}/repos/${repo}/releases?per_page=10`, {
			headers,
		});
		if (!res.ok) {
			throw hotbedError(
				ErrorCode.Internal,
				`fetch GitHub releases for ${repo}: HTTP ${res.status}`,
			);
		}
		const releases = (await res.json()) as GitHubRelease[];

		let bestNum = 0;
		let bestRel: GitHubRelease | null = null;
		for (const r of releases) {
			if (r.draft || !r.tag_name) continue;
			const m = /^build-(\d+)$/.exec(r.tag_name);
			if (!m) continue;
			const num = Number(m[1]);
			if (num > bestNum) {
				bestNum = num;
				bestRel = r;
			}
		}
		if (!bestRel || bestNum <= 0) return null;
		return this.parseGitHubRelease(bestRel, bestNum, token, nowMs);
	}

	private apiHeaders(token: string): Record<string, string> {
		const headers: Record<string, string> = {
			Accept: "application/vnd.github+json",
			"User-Agent": "hotbed-cf-controller",
			"X-GitHub-Api-Version": "2022-11-28",
		};
		if (token) headers.Authorization = `Bearer ${token}`;
		return headers;
	}

	private async parseGitHubRelease(
		rel: GitHubRelease,
		buildNum: number,
		token: string,
		nowMs: number,
	): Promise<CachedRelease | null> {
		const sumsAsset = (rel.assets ?? []).find((a) => a.name === "SHA256SUMS");
		if (!sumsAsset) return null;

		const sumsHeaders: Record<string, string> = {
			Accept: "application/octet-stream",
			"User-Agent": "hotbed-cf-controller",
		};
		const useApi = Boolean(token && sumsAsset.url);
		if (useApi) sumsHeaders.Authorization = `Bearer ${token}`;
		const sumsUrl = useApi ? (sumsAsset.url ?? "") : (sumsAsset.browser_download_url ?? "");
		const sumsRes = await fetchFollowingRedirectWithoutAuth(sumsUrl, sumsHeaders);
		if (!sumsRes.ok) {
			throw hotbedError(
				ErrorCode.Internal,
				`fetch SHA256SUMS for ${rel.tag_name ?? `build-${buildNum}`}: HTTP ${sumsRes.status}`,
			);
		}
		const sums = parseSha256Sums(await sumsRes.text());

		const assets: CachedRelease["assets"] = {};
		for (const a of rel.assets ?? []) {
			if (!a.name) continue;
			const sha = sums.get(a.name);
			if (!sha) continue;
			assets[a.name] = {
				sha256: sha,
				downloadUrl: a.browser_download_url ?? "",
				apiUrl: a.url ?? "",
			};
		}

		return {
			buildNumber: buildNum,
			tag: rel.tag_name ?? `build-${buildNum}`,
			fetchedAt: nowMs,
			assets,
		};
	}

	async serveAsset(buildNum: number, name: string, method = "GET"): Promise<Response> {
		const rel = this.getCachedRelease();
		if (!rel || rel.buildNumber !== buildNum || !rel.assets[name]) {
			return new Response(
				`the controller hands out only its own build's binaries; it runs ${this.versionString()}`,
				{ status: 404 },
			);
		}
		const asset = rel.assets[name];
		if (asset.mockContentBase64 !== undefined) {
			const mockBytes = Uint8Array.from(atob(asset.mockContentBase64), (c) => c.charCodeAt(0));
			return new Response(method === "HEAD" ? null : mockBytes, {
				status: 200,
				headers: {
					"Content-Type": "application/octet-stream",
					"Content-Length": String(mockBytes.byteLength),
					"Cache-Control": "private, max-age=31536000, immutable",
					ETag: `"${asset.sha256}"`,
				},
			});
		}
		const r2Key = `builds/${buildNum}/${name}`;

		// 1. Serve from R2 cache if configured.
		if (this.env.BUILDS_BUCKET) {
			if (method === "HEAD") {
				const head = await this.env.BUILDS_BUCKET.head(r2Key);
				if (head) {
					return new Response(null, {
						status: 200,
						headers: {
							"Content-Type": "application/octet-stream",
							"Content-Length": String(head.size),
							"Cache-Control": "private, max-age=31536000, immutable",
							ETag: `"${asset.sha256}"`,
						},
					});
				}
			} else {
				const obj = await this.env.BUILDS_BUCKET.get(r2Key);
				if (obj) {
					return new Response(obj.body, {
						status: 200,
						headers: {
							"Content-Type": "application/octet-stream",
							"Content-Length": String(obj.size),
							"Cache-Control": "private, max-age=31536000, immutable",
							ETag: `"${asset.sha256}"`,
						},
					});
				}
			}
		}

		// 2. Proxy stream from GitHub Releases (and populate R2 asynchronously if bound and sized).
		const token = this.updatesToken();
		const useApi = Boolean(token && asset.apiUrl);
		const headers: Record<string, string> = {
			Accept: "application/octet-stream",
			"User-Agent": "hotbed-cf-controller",
		};
		if (useApi) headers.Authorization = `Bearer ${token}`;
		const url = useApi ? asset.apiUrl : asset.downloadUrl;
		if (!url) {
			return new Response(`no upstream URL for build ${buildNum} asset ${name}`, { status: 404 });
		}
		const upstream = await fetchFollowingRedirectWithoutAuth(url, headers);
		if (!upstream.ok || !upstream.body) {
			return new Response(`upstream build asset error: HTTP ${upstream.status}`, { status: 502 });
		}

		const contentLength = Number(upstream.headers.get("Content-Length") ?? "");
		if (this.env.BUILDS_BUCKET && Number.isSafeInteger(contentLength) && contentLength > 0) {
			const [forClient, forR2] = upstream.body.tee();
			const fixed = new FixedLengthStream(contentLength);
			const putTask = Promise.all([
				forR2.pipeTo(fixed.writable),
				this.env.BUILDS_BUCKET.put(r2Key, fixed.readable),
			]).catch(() => {});
			if (this.waitUntil) {
				this.waitUntil(putTask);
			} else {
				void putTask;
			}
			return new Response(forClient, {
				status: 200,
				headers: {
					"Content-Type": "application/octet-stream",
					"Cache-Control": "private, max-age=31536000, immutable",
					ETag: `"${asset.sha256}"`,
				},
			});
		}

		return new Response(upstream.body, {
			status: 200,
			headers: {
				"Content-Type": "application/octet-stream",
				"Cache-Control": "private, max-age=31536000, immutable",
				ETag: `"${asset.sha256}"`,
			},
		});
	}

	/**
	 * Serves a managed system artifact (such as `cladefs/<tag>/<asset>`) from
	 * BUILDS_BUCKET under `artifacts/<key>`.
	 */
	async serveArtifact(rawPath: string, method = "GET"): Promise<Response> {
		if (method !== "GET" && method !== "HEAD") {
			return new Response("Method Not Allowed", {
				status: 405,
				headers: { Allow: "GET, HEAD" },
			});
		}
		const key = normalizeArtifactKey(rawPath);
		if (!key || !this.env.BUILDS_BUCKET) {
			return new Response("Not Found", { status: 404 });
		}
		const r2Key = `artifacts/${key}`;
		if (method === "HEAD") {
			const head = await this.env.BUILDS_BUCKET.head(r2Key);
			if (!head) return new Response("Not Found", { status: 404 });
			const headers: Record<string, string> = {
				"Content-Type": "application/octet-stream",
				"Content-Length": String(head.size),
				"Cache-Control": "private, max-age=31536000, immutable",
			};
			if (head.httpEtag) headers.ETag = head.httpEtag;
			return new Response(null, { status: 200, headers });
		}
		const obj = await this.env.BUILDS_BUCKET.get(r2Key);
		if (!obj) return new Response("Not Found", { status: 404 });
		const headers: Record<string, string> = {
			"Content-Type": "application/octet-stream",
			"Content-Length": String(obj.size),
			"Cache-Control": "private, max-age=31536000, immutable",
		};
		if (obj.httpEtag) headers.ETag = obj.httpEtag;
		return new Response(obj.body, { status: 200, headers });
	}
}

async function fetchFollowingRedirectWithoutAuth(
	url: string,
	headers: Record<string, string>,
): Promise<Response> {
	let currentUrl = url;
	let currentHeaders = headers;
	for (let hops = 0; hops < 5; hops++) {
		const res = await fetch(currentUrl, { headers: currentHeaders, redirect: "manual" });
		if (res.status >= 300 && res.status < 400) {
			const loc = res.headers.get("Location");
			if (!loc) return res;
			await res.body?.cancel();
			currentUrl = new URL(loc, currentUrl).toString();
			const stripped: Record<string, string> = {};
			for (const [k, v] of Object.entries(currentHeaders)) {
				if (k.toLowerCase() !== "authorization") stripped[k] = v;
			}
			currentHeaders = stripped;
			continue;
		}
		return res;
	}
	return fetch(currentUrl, { headers: currentHeaders, redirect: "follow" });
}
