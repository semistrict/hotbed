import { clone, create } from "@bufbuild/protobuf";
import type { ServiceImpl } from "@connectrpc/connect";
import {
	ActorKind,
	BenchmarkCaseSchema,
	BenchmarkCompareRowSchema,
	BenchmarkCompareVerdict,
	BenchmarkDirection,
	BenchmarkEnvironmentSchema,
	BenchmarkGitSchema,
	BenchmarkRunSchema,
	BenchmarkService,
	BenchmarkSessionSchema,
	BenchmarkUnmatchedMetricSchema,
	CompareBenchmarksResponseSchema,
	DeleteBenchmarkResponseSchema,
	ListBenchmarksResponseSchema,
	StampSchema,
	type BenchmarkCase,
	type BenchmarkCompareRow,
	type BenchmarkMetric,
	type BenchmarkRun,
	type BenchmarkUnmatchedMetric,
} from "../gen/hotbed/v1/hotbed_pb.ts";
import { getCaller, ORIGIN_KEY } from "../connect-adapter.ts";
import type { ControllerContext } from "../context.ts";
import { ErrorCode, hotbedError } from "../errors.ts";
import { canonicalRemote } from "../gitops.ts";
import { listedProject } from "../project-scope.ts";
import { buildBenchmarkSummary } from "../store/benchmarks.ts";

const SLUG_RE = /^[a-z0-9][a-z0-9._-]{0,127}$/;
const KIND_RE = /^[a-z0-9][a-z0-9._-]{0,63}$/;
const TAG_RE = /^[a-z0-9][a-z0-9._-]{0,63}$/;
const MAX_TITLE_RUNES = 240;
const MAX_PROSE_BYTES = 256 * 1024;
const MAX_EXTRA_JSON_BYTES = 512 * 1024;
const MAX_CASES = 1000;

function validateProse(name: string, val: string): string {
	const bytes = new TextEncoder().encode(val).byteLength;
	if (bytes > MAX_PROSE_BYTES) {
		throw hotbedError(ErrorCode.InvalidArgs, `${name} is ${bytes} bytes (max ${MAX_PROSE_BYTES})`);
	}
	return val;
}

function validateExtraJson(ctx: string, raw: string): string {
	const trimmed = raw.trim();
	if (!trimmed) return "";
	const bytes = new TextEncoder().encode(trimmed).byteLength;
	if (bytes > MAX_EXTRA_JSON_BYTES) {
		throw hotbedError(
			ErrorCode.InvalidArgs,
			`${ctx}.extra_json is ${bytes} bytes (max ${MAX_EXTRA_JSON_BYTES})`,
		);
	}
	try {
		JSON.parse(trimmed);
	} catch (err) {
		throw hotbedError(
			ErrorCode.InvalidArgs,
			`${ctx}.extra_json must be valid JSON: ${err instanceof Error ? err.message : String(err)}`,
		);
	}
	return trimmed;
}

function normalizeTags(raw: string[]): string[] {
	const seen = new Set<string>();
	const out: string[] = [];
	for (const t of raw) {
		const norm = t.trim().toLowerCase();
		if (!norm) continue;
		if (!TAG_RE.test(norm)) {
			throw hotbedError(
				ErrorCode.InvalidArgs,
				`tag "${t}" must be lowercase kebab-case (letters, digits, '.', '_', '-'; max 64 chars)`,
			);
		}
		if (!seen.has(norm)) {
			seen.add(norm);
			out.push(norm);
		}
	}
	return out;
}

function slugifyTitle(recordedAtMs: number, title: string): string {
	const d = new Date(recordedAtMs);
	const y = d.getUTCFullYear();
	const mo = String(d.getUTCMonth() + 1).padStart(2, "0");
	const day = String(d.getUTCDate()).padStart(2, "0");
	const datePrefix = `${y}-${mo}-${day}`;
	const base = title
		.trim()
		.toLowerCase()
		.replace(/[^a-z0-9]+/g, "-")
		.replace(/^-+|-+$/g, "")
		.slice(0, 72)
		.replace(/-+$/g, "");
	return base ? `${datePrefix}-${base}` : `${datePrefix}-bench`;
}

function validateCases(cases: BenchmarkCase[]): void {
	if (cases.length === 0) {
		throw hotbedError(
			ErrorCode.InvalidArgs,
			"benchmark run must include at least one case",
		).withSuggestion(
			'pass structured JSON with --file run.json / stdin, or pass --metric "name=value unit [lower|higher|info]"',
		);
	}
	if (cases.length > MAX_CASES) {
		throw hotbedError(
			ErrorCode.InvalidArgs,
			`benchmark run has ${cases.length} cases (max ${MAX_CASES})`,
		);
	}
	const seenCases = new Set<string>();
	for (let ci = 0; ci < cases.length; ci++) {
		const c = cases[ci];
		const cctx = `cases[${ci}]`;
		c.suite = c.suite.trim();
		c.name = c.name.trim();
		if (!c.suite) {
			throw hotbedError(ErrorCode.InvalidArgs, `${cctx}.suite must be non-empty`);
		}
		if (!c.name) {
			throw hotbedError(ErrorCode.InvalidArgs, `${cctx}.name must be non-empty`);
		}
		const ckey = `${c.suite}\0${c.name}`;
		if (seenCases.has(ckey)) {
			throw hotbedError(ErrorCode.InvalidArgs, `${cctx}: duplicate case (${c.suite} / ${c.name})`);
		}
		seenCases.add(ckey);

		const hasAnyData =
			c.metrics.length > 0 ||
			c.breakdown.length > 0 ||
			c.hotspots.length > 0 ||
			c.histograms.length > 0 ||
			c.series.length > 0 ||
			c.counters.length > 0 ||
			c.extraJson.trim().length > 0;
		if (!hasAnyData) {
			throw hotbedError(
				ErrorCode.InvalidArgs,
				`${cctx} (${c.suite}/${c.name}) must contain at least one metric, breakdown, hotspot, histogram, series, counter, or extra_json`,
			);
		}
		if (c.extraJson) {
			c.extraJson = validateExtraJson(cctx, c.extraJson);
		}

		const seenMetrics = new Set<string>();
		for (let mi = 0; mi < c.metrics.length; mi++) {
			const m = c.metrics[mi];
			const mctx = `${cctx}.metrics[${mi}]`;
			m.name = m.name.trim();
			m.unit = m.unit.trim();
			if (!m.name) {
				throw hotbedError(ErrorCode.InvalidArgs, `${mctx}.name must be non-empty`);
			}
			if (seenMetrics.has(m.name)) {
				throw hotbedError(
					ErrorCode.InvalidArgs,
					`${mctx}: duplicate metric "${m.name}" in ${c.suite}/${c.name}`,
				);
			}
			seenMetrics.add(m.name);
			if (!Number.isFinite(m.value)) {
				throw hotbedError(ErrorCode.InvalidArgs, `${mctx}.value must be a finite number`);
			}
			if (!m.unit) {
				throw hotbedError(ErrorCode.InvalidArgs, `${mctx}.unit must be non-empty`);
			}
			if (m.direction === BenchmarkDirection.UNSPECIFIED) {
				m.direction = BenchmarkDirection.INFORMATIONAL;
			}
			for (let si = 0; si < m.samples.length; si++) {
				if (!Number.isFinite(m.samples[si])) {
					throw hotbedError(
						ErrorCode.InvalidArgs,
						`${mctx}.samples[${si}] must be a finite number`,
					);
				}
			}
			if (m.expected) {
				for (const [k, v] of [
					["min", m.expected.min],
					["max", m.expected.max],
					["target", m.expected.target],
					["gate_abs", m.expected.gateAbs],
					["gate_pct", m.expected.gatePct],
				] as const) {
					if (v !== undefined && !Number.isFinite(v)) {
						throw hotbedError(
							ErrorCode.InvalidArgs,
							`${mctx}.expected.${k} must be a finite number`,
						);
					}
				}
			}
			if (m.extraJson) {
				m.extraJson = validateExtraJson(mctx, m.extraJson);
			}
		}

		for (let bi = 0; bi < c.breakdown.length; bi++) {
			const p = c.breakdown[bi];
			p.phase = p.phase.trim();
			if (!p.phase) {
				throw hotbedError(
					ErrorCode.InvalidArgs,
					`${cctx}.breakdown[${bi}].phase must be non-empty`,
				);
			}
			if (!Number.isFinite(p.meanUs) || p.meanUs < 0) {
				throw hotbedError(
					ErrorCode.InvalidArgs,
					`${cctx}.breakdown[${bi}].mean_us must be a non-negative finite number`,
				);
			}
			for (const [k, v] of [
				["p50_us", p.p50Us],
				["p99_us", p.p99Us],
				["max_us", p.maxUs],
			] as const) {
				if (v !== undefined && (!Number.isFinite(v) || v < 0)) {
					throw hotbedError(
						ErrorCode.InvalidArgs,
						`${cctx}.breakdown[${bi}].${k} must be a non-negative finite number`,
					);
				}
			}
			if (
				p.sharePct !== undefined &&
				(!Number.isFinite(p.sharePct) || p.sharePct < 0 || p.sharePct > 100)
			) {
				throw hotbedError(
					ErrorCode.InvalidArgs,
					`${cctx}.breakdown[${bi}].share_pct must be in [0, 100]`,
				);
			}
		}
		for (let hi = 0; hi < c.hotspots.length; hi++) {
			const h = c.hotspots[hi];
			h.symbol = h.symbol.trim();
			if (!h.symbol) {
				throw hotbedError(
					ErrorCode.InvalidArgs,
					`${cctx}.hotspots[${hi}].symbol must be non-empty`,
				);
			}
			if (!Number.isFinite(h.selfPct) || h.selfPct < 0 || h.selfPct > 100) {
				throw hotbedError(
					ErrorCode.InvalidArgs,
					`${cctx}.hotspots[${hi}].self_pct must be in [0, 100]`,
				);
			}
			if (
				h.inclusivePct !== undefined &&
				(!Number.isFinite(h.inclusivePct) || h.inclusivePct < 0 || h.inclusivePct > 100)
			) {
				throw hotbedError(
					ErrorCode.InvalidArgs,
					`${cctx}.hotspots[${hi}].inclusive_pct must be in [0, 100]`,
				);
			}
		}
		for (let gi = 0; gi < c.histograms.length; gi++) {
			const hg = c.histograms[gi];
			hg.name = hg.name.trim();
			if (!hg.name) {
				throw hotbedError(
					ErrorCode.InvalidArgs,
					`${cctx}.histograms[${gi}].name must be non-empty`,
				);
			}
			for (let ki = 0; ki < hg.buckets.length; ki++) {
				const bk = hg.buckets[ki];
				if (bk.le !== undefined && !Number.isFinite(bk.le)) {
					throw hotbedError(
						ErrorCode.InvalidArgs,
						`${cctx}.histograms[${gi}].buckets[${ki}].le must be a finite number`,
					);
				}
				if (bk.count < 0n) {
					throw hotbedError(
						ErrorCode.InvalidArgs,
						`${cctx}.histograms[${gi}].buckets[${ki}].count must be non-negative`,
					);
				}
			}
		}
		for (let si = 0; si < c.series.length; si++) {
			const ser = c.series[si];
			ser.name = ser.name.trim();
			if (!ser.name) {
				throw hotbedError(ErrorCode.InvalidArgs, `${cctx}.series[${si}].name must be non-empty`);
			}
			for (let pi = 0; pi < ser.points.length; pi++) {
				const pt = ser.points[pi];
				if (!Number.isFinite(pt.x) || !Number.isFinite(pt.y)) {
					throw hotbedError(
						ErrorCode.InvalidArgs,
						`${cctx}.series[${si}].points[${pi}] coordinates must be finite numbers`,
					);
				}
			}
		}
		for (let cti = 0; cti < c.counters.length; cti++) {
			const ct = c.counters[cti];
			ct.name = ct.name.trim();
			if (!ct.name) {
				throw hotbedError(ErrorCode.InvalidArgs, `${cctx}.counters[${cti}].name must be non-empty`);
			}
			if (!Number.isFinite(ct.value)) {
				throw hotbedError(
					ErrorCode.InvalidArgs,
					`${cctx}.counters[${cti}].value must be a finite number`,
				);
			}
		}
	}
}

export function spreadPct(m: BenchmarkMetric): number | undefined {
	if (m.samples.length < 2 || m.value === 0) return undefined;
	let minV = Number.POSITIVE_INFINITY;
	let maxV = Number.NEGATIVE_INFINITY;
	for (const s of m.samples) {
		if (s < minV) minV = s;
		if (s > maxV) maxV = s;
	}
	return ((maxV - minV) / Math.abs(m.value)) * 100.0;
}

function classifyVerdict(
	direction: BenchmarkDirection,
	delta: number,
	deltaPct: number | undefined,
	baseSpread: number | undefined,
	candSpread: number | undefined,
): BenchmarkCompareVerdict {
	if (
		direction === BenchmarkDirection.INFORMATIONAL ||
		direction === BenchmarkDirection.UNSPECIFIED
	) {
		return BenchmarkCompareVerdict.INFORMATIONAL;
	}
	if (delta === 0 || (deltaPct !== undefined && Math.abs(deltaPct) < 0.05)) {
		return BenchmarkCompareVerdict.UNCHANGED;
	}
	const noiseFloor = Math.max(baseSpread ?? 0, candSpread ?? 0);
	if (noiseFloor > 0 && deltaPct !== undefined && Math.abs(deltaPct) <= noiseFloor) {
		return BenchmarkCompareVerdict.NOISY;
	}
	if (direction === BenchmarkDirection.HIGHER_IS_BETTER) {
		return delta > 0 ? BenchmarkCompareVerdict.IMPROVED : BenchmarkCompareVerdict.REGRESSED;
	}
	return delta < 0 ? BenchmarkCompareVerdict.IMPROVED : BenchmarkCompareVerdict.REGRESSED;
}

export function compareBenchmarkRuns(
	baseline: BenchmarkRun,
	candidate: BenchmarkRun,
	opts?: { suite?: string; caseName?: string },
): {
	warnings: string[];
	rows: BenchmarkCompareRow[];
	baselineOnly: BenchmarkUnmatchedMetric[];
	candidateOnly: BenchmarkUnmatchedMetric[];
} {
	const warnings: string[] = [];
	const be = baseline.environment;
	const ce = candidate.environment;
	const envChecks: Array<[string, unknown, unknown]> = [
		["host", be?.host, ce?.host],
		["arch", be?.arch, ce?.arch],
		["os", be?.os, ce?.os],
		["cpu_model", be?.cpuModel, ce?.cpuModel],
		["cpus", be?.cpus || undefined, ce?.cpus || undefined],
		["build_config", be?.buildConfig, ce?.buildConfig],
		["isolated_bench", be?.isolatedBench ?? false, ce?.isolatedBench ?? false],
		["filesystem", be?.filesystem, ce?.filesystem],
	];
	for (const [label, lv, rv] of envChecks) {
		if ((lv || rv) && lv !== rv) {
			warnings.push(
				`environment.${label} differs: ${JSON.stringify(lv ?? "")} vs ${JSON.stringify(rv ?? "")}`,
			);
		}
	}
	if (baseline.git?.dirty) {
		warnings.push(`baseline (${baseline.slug}) was recorded from a dirty git worktree`);
	}
	if (candidate.git?.dirty) {
		warnings.push(`candidate (${candidate.slug}) was recorded from a dirty git worktree`);
	}

	const suiteFilter = opts?.suite?.trim() || "";
	const caseFilter = opts?.caseName?.trim() || "";

	const indexRun = (run: BenchmarkRun) => {
		const map = new Map<string, { suite: string; caseName: string; metric: BenchmarkMetric }>();
		for (const c of run.cases) {
			if (suiteFilter && c.suite !== suiteFilter) continue;
			if (caseFilter && c.name !== caseFilter) continue;
			for (const m of c.metrics) {
				map.set(`${c.suite}\0${c.name}\0${m.name}`, {
					suite: c.suite,
					caseName: c.name,
					metric: m,
				});
			}
		}
		return map;
	};

	const bm = indexRun(baseline);
	const cm = indexRun(candidate);

	const rows: BenchmarkCompareRow[] = [];
	const baselineOnly: BenchmarkUnmatchedMetric[] = [];
	const candidateOnly: BenchmarkUnmatchedMetric[] = [];

	const allKeys = Array.from(new Set([...bm.keys(), ...cm.keys()])).sort();
	for (const key of allKeys) {
		const left = bm.get(key);
		const right = cm.get(key);
		if (left && !right) {
			baselineOnly.push(
				create(BenchmarkUnmatchedMetricSchema, {
					suite: left.suite,
					caseName: left.caseName,
					metric: left.metric.name,
					value: left.metric.value,
					unit: left.metric.unit,
					direction: left.metric.direction,
				}),
			);
			continue;
		}
		if (!left && right) {
			candidateOnly.push(
				create(BenchmarkUnmatchedMetricSchema, {
					suite: right.suite,
					caseName: right.caseName,
					metric: right.metric.name,
					value: right.metric.value,
					unit: right.metric.unit,
					direction: right.metric.direction,
				}),
			);
			continue;
		}
		if (!left || !right) continue;
		const a = left.metric;
		const b = right.metric;
		if (a.unit !== b.unit) {
			warnings.push(
				`unit mismatch for ${left.suite}/${left.caseName}/${a.name}: ${a.unit} vs ${b.unit}`,
			);
			continue;
		}
		const av = a.value;
		const bv = b.value;
		const delta = bv - av;
		const deltaPct = av !== 0 ? ((bv - av) / Math.abs(av)) * 100.0 : undefined;
		if (
			a.direction !== BenchmarkDirection.UNSPECIFIED &&
			b.direction !== BenchmarkDirection.UNSPECIFIED &&
			a.direction !== b.direction
		) {
			warnings.push(
				`direction mismatch for ${left.suite}/${left.caseName}/${a.name}: baseline vs candidate disagree`,
			);
		}
		const direction = a.direction !== BenchmarkDirection.UNSPECIFIED ? a.direction : b.direction;
		let speedup: number | undefined;
		if (av > 0 && bv > 0) {
			if (direction === BenchmarkDirection.HIGHER_IS_BETTER) {
				speedup = bv / av;
			} else if (direction === BenchmarkDirection.LOWER_IS_BETTER) {
				speedup = av / bv;
			}
		}
		const baseSpread = spreadPct(a);
		const candSpread = spreadPct(b);
		const verdict = classifyVerdict(direction, delta, deltaPct, baseSpread, candSpread);
		rows.push(
			create(BenchmarkCompareRowSchema, {
				suite: left.suite,
				caseName: left.caseName,
				metric: a.name,
				unit: a.unit,
				direction,
				baselineValue: av,
				candidateValue: bv,
				delta,
				...(deltaPct !== undefined ? { deltaPct } : {}),
				...(speedup !== undefined ? { speedup } : {}),
				...(baseSpread !== undefined ? { baselineSpreadPct: baseSpread } : {}),
				...(candSpread !== undefined ? { candidateSpreadPct: candSpread } : {}),
				baselineSamples: a.samples.length,
				candidateSamples: b.samples.length,
				verdict,
			}),
		);
	}

	return { warnings, rows, baselineOnly, candidateOnly };
}

export function createBenchmarkService(
	ctrl: ControllerContext,
): ServiceImpl<typeof BenchmarkService> {
	function cockpitUrlFor(origin: string, id: number): string {
		if (!origin || id <= 0) return "";
		return `${origin.replace(/\/+$/, "")}/benchmarks/${id}`;
	}

	function resolveTargetProject(opts: {
		project?: string;
		sessionId?: string;
		remote?: string;
		gitRepo?: string;
	}): string {
		if (opts.project?.trim()) {
			const name = opts.project.trim();
			ctrl.store.projects.get(name);
			return name;
		}
		if (opts.sessionId) {
			const sess = ctrl.store.sessions.tryGet(opts.sessionId);
			if (sess?.project) return sess.project;
		}
		const remoteRaw = opts.remote || opts.gitRepo || "";
		if (remoteRaw) {
			const remote = canonicalRemote(remoteRaw);
			if (remote) {
				const holding = ctrl.store.projects.holding(remote);
				if (holding.length === 1) return holding[0].name;
			}
		}
		throw hotbedError(
			ErrorCode.InvalidArgs,
			"could not determine which project to record this benchmark into",
		).withSuggestion(
			"pass -p PROJECT, start a session with hotbed session start, or run inside a registered repo checkout",
		);
	}

	function resolveOptionalProject(opts: {
		project?: string;
		sessionId?: string;
		remote?: string;
	}): string | undefined {
		if (opts.project?.trim()) return opts.project.trim();
		if (opts.sessionId) {
			const sess = ctrl.store.sessions.tryGet(opts.sessionId);
			if (sess?.project) return sess.project;
		}
		if (opts.remote) {
			const remote = canonicalRemote(opts.remote);
			if (remote) {
				const holding = ctrl.store.projects.holding(remote);
				if (holding.length === 1) return holding[0].name;
			}
		}
		return undefined;
	}

	function uniqueAutoSlug(project: string, recordedAtMs: number, title: string): string {
		const base = slugifyTitle(recordedAtMs, title);
		if (!ctrl.store.benchmarks.hasSlug(project, base)) return base;
		for (let i = 2; i < 10_000; i++) {
			const cand = `${base}-${i}`;
			if (!ctrl.store.benchmarks.hasSlug(project, cand)) return cand;
		}
		throw hotbedError(
			ErrorCode.Conflict,
			`could not derive a unique slug for "${title}" in project "${project}"`,
		).withSuggestion("pass --slug SLUG explicitly");
	}

	return {
		async recordBenchmark(req, ctx) {
			const caller = getCaller(ctx.values);
			const origin = ctx.values.get(ORIGIN_KEY);
			const now = ctrl.now();

			const data = req.data;
			const sessionId = req.sessionId.trim();
			const sess = sessionId ? ctrl.store.sessions.tryGet(sessionId) : null;
			if (sessionId && !sess) {
				throw hotbedError(ErrorCode.NotFound, `no session named "${sessionId}"`).withSuggestion(
					"run hotbed session start or pass a valid -s SESSION",
				);
			}

			const project = resolveTargetProject({
				project: req.project,
				sessionId,
				remote: req.remote,
				gitRepo: data?.git?.repo || data?.git?.remoteUrl,
			});

			const title = (req.title.trim() || data?.title.trim() || "").trim();
			if (!title) {
				throw hotbedError(ErrorCode.InvalidArgs, "benchmark title is required").withSuggestion(
					'pass --title "..." or set "title" in the JSON input',
				);
			}
			if (Array.from(title).length > MAX_TITLE_RUNES) {
				throw hotbedError(
					ErrorCode.InvalidArgs,
					`benchmark title is longer than ${MAX_TITLE_RUNES} characters`,
				);
			}

			const kind = (req.kind.trim() || data?.kind.trim() || "benchmark").toLowerCase();
			if (!KIND_RE.test(kind)) {
				throw hotbedError(
					ErrorCode.InvalidArgs,
					`benchmark kind "${kind}" must be lowercase kebab-case (e.g. benchmark, microbench, profile, e2e, simulation)`,
				);
			}

			const recordedAt = data && data.recordedAt > 0n ? Number(data.recordedAt) : now;

			const explicitSlug = (req.slug.trim() || data?.slug.trim() || "").toLowerCase();
			let slug: string;
			if (explicitSlug) {
				if (!SLUG_RE.test(explicitSlug)) {
					throw hotbedError(
						ErrorCode.InvalidArgs,
						`slug "${explicitSlug}" must be lowercase kebab-case (letters, digits, '.', '_', '-'; max 128 chars)`,
					);
				}
				slug = explicitSlug;
			} else {
				slug = uniqueAutoSlug(project, recordedAt, title);
			}

			const tags = normalizeTags([...(data?.tags ?? []), ...req.tags]);

			const description = validateProse("description", req.description || data?.description || "");
			const expectations = validateProse(
				"expectations",
				req.expectations || data?.expectations || "",
			);
			const interpretation = validateProse(
				"interpretation",
				req.interpretation || data?.interpretation || "",
			);
			const notes = validateProse("notes", req.notes || data?.notes || "");
			const command = (req.command || data?.command || "").trim();
			const commandId = (req.commandId || data?.commandId || "").trim();
			const ciRunId = (req.ciRunId || data?.ciRunId || "").trim();
			const baselineRef = (req.baselineRef || data?.baselineRef || "").trim();
			const extraJson = validateExtraJson("run", data?.extraJson || "");

			const cases = (data?.cases ?? []).map((c) => clone(BenchmarkCaseSchema, c));
			validateCases(cases);

			// Capture full git provenance.
			const git = data?.git ? clone(BenchmarkGitSchema, data.git) : create(BenchmarkGitSchema, {});
			if (git.commit) {
				git.commit = git.commit.trim().toLowerCase();
			}
			if (!git.repo && (git.remoteUrl || req.remote)) {
				git.repo = canonicalRemote(git.remoteUrl || req.remote);
			} else if (git.repo) {
				git.repo = canonicalRemote(git.repo) || git.repo;
			}
			if (req.pr > 0) git.pr = req.pr;
			if (req.boardTask > 0) git.boardTask = req.boardTask;

			// Capture environment metadata.
			const environment = data?.environment
				? clone(BenchmarkEnvironmentSchema, data.environment)
				: create(BenchmarkEnvironmentSchema, {});
			if (environment.extraJson) {
				environment.extraJson = validateExtraJson("environment", environment.extraJson);
			}

			// Capture full session provenance from the live/ended session and caller.
			const sessionCommandIds = new Set<string>();
			if (commandId) sessionCommandIds.add(commandId);
			if (sess) {
				for (const cid of ctrl.store.commands.idsForSession(sess.id)) {
					sessionCommandIds.add(cid);
				}
			}
			const model = req.model.trim() || sess?.model || "";
			const subagent = req.subagent.trim();
			const t3ThreadId = req.callerT3codeThreadId.trim() || sess?.t3codeThreadId || "";
			const t3ThreadUrl = req.callerT3codeThreadUrl.trim() || sess?.t3codeThreadUrl || "";
			const actorKind = sess ? ActorKind.AGENT : ActorKind.USER;

			const sessionInfo = create(BenchmarkSessionSchema, {
				sessionId: sess?.id ?? sessionId,
				agent: sess?.agent ?? "",
				model,
				subagent,
				actorKind,
				user: caller.login || "",
				host: environment.host || "",
				project: sess?.project || project,
				t3codeThreadId: t3ThreadId,
				t3codeThreadUrl: t3ThreadUrl,
				schedule: sess?.schedule ?? "",
				startedAt: sess?.startedAt ?? 0n,
				workspaceIds: sess ? [...sess.workspaceIds] : [],
				commandIds: Array.from(sessionCommandIds).slice(0, 50),
			});

			const recordedBy = create(StampSchema, {
				session: sess?.id ?? sessionId,
				host: environment.host || "",
				at: BigInt(now),
				actorKind,
				model,
				subagent,
				user: caller.login || "",
				t3codeThreadId: t3ThreadId,
			});

			let baselineId = 0;
			let baselineSlug = "";
			if (baselineRef) {
				const resolved = ctrl.store.benchmarks.tryResolveRef(baselineRef, project);
				if (resolved) {
					baselineId = resolved.id;
					baselineSlug = resolved.slug;
				}
			}

			const run = create(BenchmarkRunSchema, {
				slug,
				project,
				kind,
				title,
				tags,
				description,
				expectations,
				interpretation,
				notes,
				command,
				commandId,
				ciRunId,
				baselineId,
				baselineSlug,
				baselineRef,
				recordedAt: BigInt(recordedAt),
				updatedAt: BigInt(now),
				recordedBy,
				session: sessionInfo,
				git,
				environment,
				cases,
				extraJson,
			});

			const stored = ctrl.store.benchmarks.create(run);
			stored.cockpitUrl = cockpitUrlFor(origin, stored.id);
			return stored;
		},

		async listBenchmarks(req, ctx) {
			const origin = ctx.values.get(ORIGIN_KEY);
			const scope =
				req.scope.case === "project"
					? ({ case: "project", value: req.scope.value } as const)
					: req.scope.case === "allProjects"
						? ({ case: "allProjects", value: req.scope.value } as const)
						: ({ case: undefined, value: undefined } as const);

			const project = listedProject(ctrl, {
				scope,
				sessionId: req.sessionId,
				remote: req.remote,
			});

			const items = ctrl.store.benchmarks.list({
				project: project || undefined,
				kind: req.kind.trim().toLowerCase() || undefined,
				suite: req.suite.trim() || undefined,
				tags: req.tags,
				branch: req.branch.trim() || undefined,
				commit: req.commit.trim().toLowerCase() || undefined,
				host: req.host.trim() || undefined,
				bySession: req.bySession.trim() || undefined,
				isolatedOnly: req.isolatedOnly,
				query: req.query,
				limit: req.limit,
			});
			for (const item of items) {
				item.cockpitUrl = cockpitUrlFor(origin, item.id);
			}
			return create(ListBenchmarksResponseSchema, { benchmarks: items });
		},

		async getBenchmark(req, ctx) {
			const origin = ctx.values.get(ORIGIN_KEY);
			const project = resolveOptionalProject({
				project: req.project,
				sessionId: req.sessionId,
				remote: req.remote,
			});
			const run = ctrl.store.benchmarks.resolveRef(req.ref, project);
			run.cockpitUrl = cockpitUrlFor(origin, run.id);
			return run;
		},

		async compareBenchmarks(req, ctx) {
			const origin = ctx.values.get(ORIGIN_KEY);
			const project = resolveOptionalProject({
				project: req.project,
				sessionId: req.sessionId,
				remote: req.remote,
			});
			const baseline = ctrl.store.benchmarks.resolveRef(req.baseline, project);
			const candidate = ctrl.store.benchmarks.resolveRef(req.candidate, project);
			baseline.cockpitUrl = cockpitUrlFor(origin, baseline.id);
			candidate.cockpitUrl = cockpitUrlFor(origin, candidate.id);

			const cmp = compareBenchmarkRuns(baseline, candidate, {
				suite: req.suite,
				caseName: req.caseName,
			});

			return create(CompareBenchmarksResponseSchema, {
				baseline: buildBenchmarkSummary(baseline),
				candidate: buildBenchmarkSummary(candidate),
				warnings: cmp.warnings,
				rows: cmp.rows,
				baselineOnly: cmp.baselineOnly,
				candidateOnly: cmp.candidateOnly,
			});
		},

		async updateBenchmark(req, ctx) {
			const origin = ctx.values.get(ORIGIN_KEY);
			const project = resolveOptionalProject({
				project: req.project,
				sessionId: req.sessionId,
				remote: req.remote,
			});
			const run = ctrl.store.benchmarks.resolveRef(req.ref, project);

			let changed = false;
			if (req.title !== undefined) {
				const t = req.title.trim();
				if (!t) {
					throw hotbedError(ErrorCode.InvalidArgs, "title cannot be empty");
				}
				if (Array.from(t).length > MAX_TITLE_RUNES) {
					throw hotbedError(
						ErrorCode.InvalidArgs,
						`benchmark title is longer than ${MAX_TITLE_RUNES} characters`,
					);
				}
				run.title = t;
				changed = true;
			}
			if (req.description !== undefined) {
				run.description = validateProse("description", req.description);
				changed = true;
			}
			if (req.expectations !== undefined) {
				run.expectations = validateProse("expectations", req.expectations);
				changed = true;
			}
			if (req.interpretation !== undefined) {
				run.interpretation = validateProse("interpretation", req.interpretation);
				changed = true;
			}
			if (req.notes !== undefined) {
				run.notes = validateProse("notes", req.notes);
				changed = true;
			}
			if (req.baselineRef !== undefined) {
				const ref = req.baselineRef.trim();
				run.baselineRef = ref;
				if (!ref) {
					run.baselineId = 0;
					run.baselineSlug = "";
				} else {
					const resolved = ctrl.store.benchmarks.tryResolveRef(ref, run.project);
					if (resolved && resolved.id === run.id) {
						throw hotbedError(
							ErrorCode.InvalidArgs,
							`benchmark #${run.id} cannot use itself as its baseline`,
						);
					}
					run.baselineId = resolved?.id ?? 0;
					run.baselineSlug = resolved?.slug ?? "";
				}
				changed = true;
			}
			if (req.replaceTags) {
				run.tags = normalizeTags(req.tags);
				changed = true;
			} else if (req.tags.length > 0) {
				run.tags = normalizeTags([...run.tags, ...req.tags]);
				changed = true;
			}

			if (!changed) {
				throw hotbedError(
					ErrorCode.InvalidArgs,
					"specify at least one field to update (--title, --description, --expectations, --interpretation, --notes, --baseline, --tag, or --replace-tags)",
				);
			}

			run.updatedAt = BigInt(ctrl.now());
			const updated = ctrl.store.benchmarks.update(run);
			updated.cockpitUrl = cockpitUrlFor(origin, updated.id);
			return updated;
		},

		async deleteBenchmark(req) {
			const project = resolveOptionalProject({
				project: req.project,
				sessionId: req.sessionId,
				remote: req.remote,
			});
			const run = ctrl.store.benchmarks.resolveRef(req.ref, project);
			ctrl.store.benchmarks.delete(run.id);
			return create(DeleteBenchmarkResponseSchema, {
				id: run.id,
				slug: run.slug,
			});
		},
	};
}
