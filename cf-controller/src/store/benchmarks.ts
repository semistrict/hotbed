import { create } from "@bufbuild/protobuf";
import {
	BenchmarkHeadlineMetricSchema,
	BenchmarkRunSchema,
	BenchmarkSummarySchema,
	type BenchmarkRun,
	type BenchmarkSummary,
} from "../gen/hotbed/v1/hotbed_pb.ts";
import { ErrorCode, hotbedError } from "../errors.ts";
import { num, str } from "../sql-values.ts";
import { marshal, unmarshal, type Row, type SqlKernel } from "./kernel.ts";
import type { ProjectStore } from "./projects.ts";

const MAX_HEADLINE_METRICS = 4;

/** Smallest string strictly greater than every string starting with prefix (BINARY collation). */
function prefixUpperBound(prefix: string): string | null {
	for (let i = prefix.length - 1; i >= 0; i--) {
		const code = prefix.charCodeAt(i);
		if (code < 0xffff) {
			return prefix.slice(0, i) + String.fromCharCode(code + 1);
		}
	}
	return null;
}

const BENCHMARK_SELECT = `SELECT b.id, p.name AS project, b.doc
	FROM benchmarks b JOIN projects p ON p.id = b.project_id`;

const SUMMARY_SELECT = `SELECT b.id, p.name AS project, b.tags_json, b.suites_json, b.summary_doc
	FROM benchmarks b JOIN projects p ON p.id = b.project_id`;

export interface ListBenchmarksFilter {
	project?: string;
	kind?: string;
	suite?: string;
	tags?: string[];
	branch?: string;
	commit?: string;
	host?: string;
	bySession?: string;
	isolatedOnly?: boolean;
	query?: string;
	limit?: number;
}

export function extractSuites(run: BenchmarkRun): string[] {
	const seen = new Set<string>();
	const out: string[] = [];
	for (const c of run.cases) {
		if (c.suite && !seen.has(c.suite)) {
			seen.add(c.suite);
			out.push(c.suite);
		}
	}
	return out;
}

export function buildBenchmarkSummary(run: BenchmarkRun): BenchmarkSummary {
	const suites = extractSuites(run);
	let metricCount = 0;
	const headlines = [];
	for (const c of run.cases) {
		metricCount += c.metrics.length;
		for (const m of c.metrics) {
			if (headlines.length < MAX_HEADLINE_METRICS) {
				headlines.push(
					create(BenchmarkHeadlineMetricSchema, {
						suite: c.suite,
						caseName: c.name,
						name: m.name,
						value: m.value,
						unit: m.unit,
						direction: m.direction,
					}),
				);
			}
		}
	}
	return create(BenchmarkSummarySchema, {
		id: run.id,
		slug: run.slug,
		project: run.project,
		kind: run.kind,
		title: run.title,
		tags: [...run.tags],
		suites,
		caseCount: run.cases.length,
		metricCount,
		hasDescription: run.description.trim().length > 0,
		hasExpectations: run.expectations.trim().length > 0,
		hasInterpretation: run.interpretation.trim().length > 0,
		baselineId: run.baselineId,
		baselineSlug: run.baselineSlug,
		baselineRef: run.baselineRef,
		recordedAt: run.recordedAt,
		updatedAt: run.updatedAt,
		commandId: run.commandId,
		ciRunId: run.ciRunId,
		session: run.session,
		git: run.git,
		environment: run.environment,
		headlineMetrics: headlines,
		cockpitUrl: run.cockpitUrl,
	});
}

export function buildSearchText(run: BenchmarkRun): string {
	const parts: string[] = [
		run.slug,
		run.title,
		run.kind,
		run.project,
		...run.tags,
		run.description,
		run.expectations,
		run.interpretation,
		run.notes,
		run.command,
		run.commandId,
		run.ciRunId,
		run.baselineRef,
		run.baselineSlug,
	];
	if (run.session) {
		parts.push(
			run.session.sessionId,
			run.session.agent,
			run.session.model,
			run.session.user,
			run.session.host,
			run.session.t3codeThreadId,
			run.session.schedule,
		);
	}
	if (run.git) {
		parts.push(
			run.git.repo,
			run.git.branch,
			run.git.commit,
			run.git.commitSubject,
			run.git.commitAuthor,
			run.git.describe,
		);
	}
	if (run.environment) {
		parts.push(
			run.environment.host,
			run.environment.arch,
			run.environment.os,
			run.environment.cpuModel,
			run.environment.filesystem,
			run.environment.buildConfig,
		);
	}
	for (const c of run.cases) {
		parts.push(c.suite, c.name, c.description);
		for (const m of c.metrics) {
			parts.push(m.name, m.unit);
		}
	}
	return parts.filter(Boolean).join("\n").toLowerCase();
}

export class BenchmarkStore {
	constructor(
		private readonly sql: SqlKernel,
		private readonly projects: ProjectStore,
	) {}

	private fromFullRow(r: Row): BenchmarkRun {
		const run = unmarshal(BenchmarkRunSchema, str(r.doc));
		run.id = num(r.id);
		run.project = str(r.project);
		return run;
	}

	private fromSummaryRow(r: Row): BenchmarkSummary {
		const sum = unmarshal(BenchmarkSummarySchema, str(r.summary_doc));
		sum.id = num(r.id);
		sum.project = str(r.project);
		return sum;
	}

	tryGetById(id: number): BenchmarkRun | null {
		const r = this.sql.first(`${BENCHMARK_SELECT} WHERE b.id = ?`, id);
		return r ? this.fromFullRow(r) : null;
	}

	getById(id: number): BenchmarkRun {
		const found = this.tryGetById(id);
		if (!found) {
			throw hotbedError(ErrorCode.NotFound, `no benchmark run #${id}`).withSuggestion(
				"hotbed bench ls",
			);
		}
		return found;
	}

	tryGetBySlug(slug: string, project?: string): BenchmarkRun | null {
		if (project) {
			const pid = this.projects.tryIdByName(project);
			if (pid === undefined) return null;
			const r = this.sql.first(
				`${BENCHMARK_SELECT} WHERE b.project_id = ? AND b.slug = ?`,
				pid,
				slug,
			);
			return r ? this.fromFullRow(r) : null;
		}
		const rows = this.sql.rows(
			`${BENCHMARK_SELECT} WHERE b.slug = ? ORDER BY b.recorded_at DESC, b.id DESC LIMIT 2`,
			slug,
		);
		if (rows.length === 0) return null;
		if (rows.length > 1) {
			throw hotbedError(
				ErrorCode.InvalidArgs,
				`benchmark slug "${slug}" exists in multiple projects`,
			).withSuggestion("pass -p PROJECT or use its numeric #ID");
		}
		return this.fromFullRow(rows[0]);
	}

	/** Resolve "#42", "42", or slug (scoped to project when given). */
	resolveRef(rawRef: string, project?: string): BenchmarkRun {
		const ref = rawRef.trim();
		if (!ref) {
			throw hotbedError(ErrorCode.InvalidArgs, "benchmark reference is required").withSuggestion(
				"pass a benchmark ID or slug (see hotbed bench ls)",
			);
		}
		const bare = ref.startsWith("#") ? ref.slice(1) : ref;
		if (/^\d+$/.test(bare)) {
			return this.getById(Number(bare));
		}
		const bySlug = this.tryGetBySlug(ref.toLowerCase(), project);
		if (bySlug) return bySlug;
		// Fall back to cross-project slug lookup if project-scoped lookup missed.
		if (project) {
			const anywhere = this.tryGetBySlug(ref.toLowerCase());
			if (anywhere) return anywhere;
		}
		throw hotbedError(ErrorCode.NotFound, `no benchmark run matching "${rawRef}"`).withSuggestion(
			"hotbed bench ls",
		);
	}

	tryResolveRef(rawRef: string, project?: string): BenchmarkRun | null {
		const ref = rawRef.trim();
		if (!ref) return null;
		const bare = ref.startsWith("#") ? ref.slice(1) : ref;
		if (/^\d+$/.test(bare)) {
			return this.tryGetById(Number(bare));
		}
		try {
			const norm = ref.toLowerCase();
			return this.tryGetBySlug(norm, project) ?? (project ? this.tryGetBySlug(norm) : null);
		} catch {
			return null;
		}
	}

	hasSlug(project: string, slug: string): boolean {
		const pid = this.projects.tryIdByName(project);
		if (pid === undefined) return false;
		const r = this.sql.first(
			"SELECT 1 AS ok FROM benchmarks WHERE project_id = ? AND slug = ?",
			pid,
			slug,
		);
		return r !== undefined;
	}

	create(run: BenchmarkRun): BenchmarkRun {
		return this.sql.tx(() => {
			const pid = this.projects.idByName(run.project);
			if (this.hasSlug(run.project, run.slug)) {
				throw hotbedError(
					ErrorCode.Conflict,
					`benchmark slug "${run.slug}" already exists in project "${run.project}"`,
				).withSuggestion("choose a different --slug or omit --slug to auto-generate one");
			}
			const suites = extractSuites(run);
			const searchText = buildSearchText(run);
			const summary = buildBenchmarkSummary(run);
			const id = this.sql.insert(
				`INSERT INTO benchmarks (
					project_id, slug, kind, title, recorded_at, updated_at,
					session_id, git_repo, git_branch, git_commit, env_host,
					isolated_bench, baseline_id, tags_json, suites_json,
					search_text, summary_doc, doc
				) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '', '')`,
				pid,
				run.slug,
				run.kind,
				run.title,
				Number(run.recordedAt),
				Number(run.updatedAt),
				run.session?.sessionId ?? "",
				run.git?.repo ?? "",
				run.git?.branch ?? "",
				(run.git?.commit ?? "").trim().toLowerCase(),
				run.environment?.host ?? "",
				run.environment?.isolatedBench ? 1 : 0,
				run.baselineId > 0 ? run.baselineId : null,
				JSON.stringify(run.tags),
				JSON.stringify(suites),
				searchText,
			);
			run.id = id;
			summary.id = id;
			// Marshal once with the assigned autoincrement ID.
			this.sql.exec(
				"UPDATE benchmarks SET summary_doc = ?, doc = ? WHERE id = ?",
				marshal(BenchmarkSummarySchema, summary),
				marshal(BenchmarkRunSchema, run),
				id,
			);
			return run;
		});
	}

	update(run: BenchmarkRun): BenchmarkRun {
		return this.sql.tx(() => {
			const suites = extractSuites(run);
			const searchText = buildSearchText(run);
			const summary = buildBenchmarkSummary(run);
			this.sql.exec(
				`UPDATE benchmarks SET
					title = ?, updated_at = ?, baseline_id = ?, tags_json = ?,
					suites_json = ?, search_text = ?, summary_doc = ?, doc = ?
				WHERE id = ?`,
				run.title,
				Number(run.updatedAt),
				run.baselineId > 0 ? run.baselineId : null,
				JSON.stringify(run.tags),
				JSON.stringify(suites),
				searchText,
				marshal(BenchmarkSummarySchema, summary),
				marshal(BenchmarkRunSchema, run),
				run.id,
			);
			return run;
		});
	}

	delete(id: number): void {
		this.sql.tx(() => {
			// Clear resolved baseline_id pointers on dependent runs while keeping their raw baseline_ref.
			const dependents = this.sql.rows(
				`${BENCHMARK_SELECT} WHERE b.baseline_id IS NOT NULL AND b.baseline_id = ?`,
				id,
			);
			for (const row of dependents) {
				const dep = this.fromFullRow(row);
				dep.baselineId = 0;
				dep.baselineSlug = "";
				const depSum = buildBenchmarkSummary(dep);
				this.sql.exec(
					"UPDATE benchmarks SET baseline_id = NULL, summary_doc = ?, doc = ? WHERE id = ?",
					marshal(BenchmarkSummarySchema, depSum),
					marshal(BenchmarkRunSchema, dep),
					dep.id,
				);
			}
			this.sql.exec("DELETE FROM benchmarks WHERE id = ?", id);
		});
	}

	list(filter: ListBenchmarksFilter): BenchmarkSummary[] {
		const conds: string[] = [];
		const args: unknown[] = [];

		if (filter.project) {
			const pid = this.projects.tryIdByName(filter.project);
			if (pid === undefined) return [];
			conds.push("b.project_id = ?");
			args.push(pid);
		}
		if (filter.kind) {
			conds.push("b.kind = ?");
			args.push(filter.kind);
		}
		if (filter.branch) {
			conds.push("b.git_branch != '' AND b.git_branch = ?");
			args.push(filter.branch);
		}
		if (filter.commit) {
			const prefix = filter.commit.trim().toLowerCase();
			if (prefix) {
				const upper = prefixUpperBound(prefix);
				if (upper !== null) {
					conds.push("b.git_commit != '' AND b.git_commit >= ? AND b.git_commit < ?");
					args.push(prefix, upper);
				} else {
					conds.push("b.git_commit != '' AND b.git_commit >= ?");
					args.push(prefix);
				}
			}
		}
		if (filter.host) {
			conds.push("b.env_host != '' AND b.env_host = ?");
			args.push(filter.host);
		}
		if (filter.bySession) {
			conds.push("b.session_id = ?");
			args.push(filter.bySession);
		}
		if (filter.isolatedOnly) {
			conds.push("b.isolated_bench = 1");
		}
		if (filter.query) {
			const terms = filter.query.trim().toLowerCase().split(/\s+/).filter(Boolean);
			for (const term of terms) {
				conds.push("instr(b.search_text, ?) > 0");
				args.push(term);
			}
		}

		const where = conds.length > 0 ? `WHERE ${conds.join(" AND ")}` : "";
		const limit = Math.min(Math.max(filter.limit && filter.limit > 0 ? filter.limit : 50, 1), 200);
		// Fetch extra rows when suite or tag post-filtering is active so we still return up to `limit`.
		const needsPostFilter = Boolean(filter.suite) || Boolean(filter.tags && filter.tags.length > 0);
		const sqlLimit = needsPostFilter ? Math.max(limit * 5, 500) : limit;

		const rows = this.sql.rows(
			`${SUMMARY_SELECT} ${where} ORDER BY b.recorded_at DESC, b.id DESC LIMIT ?`,
			...args,
			sqlLimit,
		);

		const out: BenchmarkSummary[] = [];
		const wantTags = (filter.tags ?? []).map((t) => t.trim().toLowerCase()).filter(Boolean);
		const wantSuite = filter.suite?.trim() ?? "";
		for (const r of rows) {
			if (wantSuite) {
				let suites: string[] = [];
				try {
					suites = JSON.parse(str(r.suites_json)) as string[];
				} catch {
					suites = [];
				}
				if (!suites.includes(wantSuite)) continue;
			}
			if (wantTags.length > 0) {
				let tags: string[] = [];
				try {
					tags = JSON.parse(str(r.tags_json)) as string[];
				} catch {
					tags = [];
				}
				const tagSet = new Set(tags);
				if (!wantTags.every((t) => tagSet.has(t))) continue;
			}
			out.push(this.fromSummaryRow(r));
			if (out.length >= limit) break;
		}
		return out;
	}
}
